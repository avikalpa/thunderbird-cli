package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/mail"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// `tb q` — one command that answers "find me the mail about X".
//
// The other search commands each solve part of the problem and leave the caller
// to compose them: pick a profile, pick folders, decide whether to refresh,
// decide whether to widen when nothing matched. An agent pays a round trip for
// every one of those decisions, and a wrong guess looks identical to "no such
// mail". `q` makes the decisions itself, then reports what it decided.

type queryStrategy struct {
	name    string
	ftsExpr string
	note    string
}

// queryRequest carries everything one `tb q` invocation needs. It is a struct
// because the option count crossed the point where positional arguments stop
// being readable.
type queryRequest struct {
	Query      string
	Profile    string
	Account    string
	Limit      int
	Since      time.Time
	Till       time.Time
	JSON       bool
	IncludeAll bool
	NoRefresh  bool
	Sender     string
	Recipient  string
	Attach     bool
	WithBody   bool
	BodyChars  int
	Thread     bool
	Important  bool
}

// agentQuery searches everything and widens until it finds something, saying
// which strategy produced the answer and what the search was able to cover.
func (a *App) agentQuery(req queryRequest) error {
	query, profileName := req.Query, req.Profile
	limit, since, till := req.Limit, req.Since, req.Till
	noRefresh := req.NoRefresh
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	// An --account that names no account is an error, not an empty result:
	// "no folders matched your filter" and "no mail matched" must never look
	// the same.
	acctScope, err := resolveAccountScope(profile, req.Account)
	if err != nil {
		return err
	}
	var notes []string
	if acctScope.MatchedPlusAddress {
		notes = append(notes, fmt.Sprintf("%s is a plus-address of account %s; searched that account's folders (use --to %s to filter recipients)", acctScope.Requested, acctScope.Label, acctScope.Requested))
	} else if acctScope.Label != "" && acctScope.Label != acctScope.Requested {
		notes = append(notes, fmt.Sprintf("%s is an identity of account %s; searched that account's folders", acctScope.Requested, acctScope.Label))
	}

	store, err := openStore()
	if err != nil {
		return fmt.Errorf("open search store: %w", err)
	}
	defer store.Close()
	ctx := context.Background()

	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return err
	}
	inScope := boxesInScope(boxes, acctScope)
	cov := coverageJSON{Folders: len(inScope)}
	dirToAccount, _ := a.accountDirIndex(profile)
	for _, st := range accountSyncStates(inScope, dirToAccount, time.Now(), staleAccountThreshold) {
		if st.Stale {
			cov.StaleAccounts = append(cov.StaleAccounts, st)
			notes = append(notes, fmt.Sprintf("account %s has not changed on disk in %s; verify it is syncing before treating no matches as unsent", st.Account, st.Age))
		}
	}

	cacheAge := ""
	cacheStale := true
	if ts, mErr := store.GetMeta(ctx, fmt.Sprintf("last_scan.%s", profile.Name)); mErr == nil && ts != "" {
		if last, pErr := time.Parse(time.RFC3339, ts); pErr == nil {
			cacheAge = time.Since(last).Round(time.Minute).String()
			cacheStale = autoRefreshWindow() <= 0 || time.Since(last) > autoRefreshWindow()
		}
	}

	// Server side: is the local mail store known to hold what the server has?
	serverOK := false
	switch {
	case mailClientRunningFn(profile):
		// The client fetches on its own. Launching it again would only raise
		// its window on someone's desktop.
		cov.ServerSync = "mail client running"
		serverOK = true
	case noRefresh || autoRefreshWindow() <= 0:
		cov.ServerSync = "skipped (--no-refresh)"
		if !noRefresh {
			cov.ServerSync = "skipped (TB_AUTO_REFRESH_MINUTES=0)"
		}
		if age, ok := lastSyncAge(ctx, store, profile); ok && age <= autoRefreshWindow() {
			cov.ServerSync += fmt.Sprintf("; last sync %s ago", age.Round(time.Minute))
			serverOK = true
		}
	default:
		if age, ok := lastSyncAge(ctx, store, profile); ok && age <= autoRefreshWindow() && !cacheStale {
			cov.ServerSync = fmt.Sprintf("synced %s ago", age.Round(time.Minute))
			serverOK = true
		} else if sErr := querySyncFn(a, profile); sErr != nil {
			cov.ServerSync = "failed: " + sErr.Error()
		} else {
			recordSync(ctx, store, profile)
			cov.ServerSync = "synced"
			serverOK = true
		}
	}
	if acctScope.Requested != "" && len(inScope) == 0 {
		cov.Reasons = append(cov.Reasons, fmt.Sprintf("account %s resolved to no folders on disk", acctScope.Requested))
	}
	if !serverOK {
		cov.Reasons = append(cov.Reasons, "the local mail store is not known to be in step with the server ("+cov.ServerSync+")")
	}

	// Downloaded mail that has gone missing is a hole in any answer.
	cov.addStoreLosses(a.storeLossesFor(profile, acctScope, !noRefresh))

	count, _ := store.CountMessages(ctx, profile.Name)
	if count == 0 {
		// A direct scan reads every folder in scope, so its coverage is complete
		// on the local side.
		notes = append(notes, "cache empty; scanned mailbox files directly")
		cov.Ingest = "none (cache empty; scanned mailbox files directly)"
		// The direct scan narrows by a raw-byte shortlist, which misses
		// encoded headers and bodies, and it only logs unreadable folders. It
		// cannot vouch for an empty answer.
		cov.Reasons = append(cov.Reasons, "cache empty: the direct file scan cannot see encoded headers or bodies; run `tb mail fetch` to build the index")
		cov.State = coverageUnverified
		cov.checkBodies(profile, acctScope, offlineCommand(profileName, req.Account))
		return a.queryDirect(profile, acctScope, req, notes, cov)
	}

	// Local side: bring the index up to the mailbox files before trusting it.
	// This is a metadata comparison, and unchanged folders cost one stat each,
	// so it runs on every query, --no-refresh included: that flag stops tb from
	// launching the mail client, never from reading mail already on disk.
	// Skipping this is how a reply delivered on the 9th stayed invisible to a
	// watcher until the 11th.
	stale, unreadable, fpErr := folderStates(ctx, store, profile, inScope)
	if fpErr != nil {
		cov.Reasons = append(cov.Reasons, fmt.Sprintf("could not read index fingerprints: %v", fpErr))
	}
	switch {
	case fpErr != nil:
		cov.Ingest = "skipped (fingerprints unreadable)"
	case len(stale) == 0:
		cov.Ingest = "index already current"
	default:
		caught := len(stale)
		var ingErr error
		// Twice: mail that lands while the first pass runs leaves a folder
		// changed again by the time it finishes.
		for attempt := 0; attempt < 2 && len(stale) > 0; attempt++ {
			ingErr = a.ingestProfile(ctx, store, profile, ingestOptions{accountEmail: acctScope.Requested})
			if ingErr != nil {
				break
			}
			stale, unreadable, fpErr = folderStates(ctx, store, profile, inScope)
			if fpErr != nil {
				break
			}
		}
		if ingErr != nil {
			cov.Ingest = fmt.Sprintf("failed: %v", ingErr)
			cov.Reasons = append(cov.Reasons, "ingest failed: "+ingErr.Error())
		} else {
			cov.Ingest = fmt.Sprintf("caught up %d changed folder(s)", caught)
			cacheAge = "0s"
		}
	}
	if fpErr == nil {
		cov.StaleFolders = stale
		// A folder that is stale and damaged is one folder short, not two.
		short := map[string]bool{}
		for _, name := range stale {
			short[strings.TrimSuffix(name, " (unreadable)")] = true
		}
		for _, u := range unreadable {
			short[u.Folder] = true
		}
		cov.FoldersCurrent = len(inScope) - len(short)
		if len(stale) > 0 {
			cov.Reasons = append(cov.Reasons, fmt.Sprintf("%d folder(s) in scope are not fully indexed", len(stale)))
		}
	}
	cov.State = coverageVerified
	if len(cov.Reasons) > 0 {
		cov.State = coverageUnverified
	}
	cov.addUnreadable(unreadable)
	cov.checkBodies(profile, acctScope, offlineCommand(profileName, req.Account))

	base := queryOptions{
		folderPrefixes: acctScope.RelDirs,
		sender:         req.Sender,
		recipient:      req.Recipient,
		profile:        profile.Name,
	}

	// A window with no search terms is a legitimate question ("what arrived
	// today"), so browse by time instead of demanding a query.
	if strings.TrimSpace(query) == "" {
		if since.IsZero() && till.IsZero() {
			return fmt.Errorf("give a query, a time window (--today, --since 7d), or both")
		}
		o := base
		o.since, o.till = since, till
		hits, sErr := store.Search(ctx, o)
		if sErr != nil {
			return fmt.Errorf("browse by time: %w", sErr)
		}
		notes = append(notes, "no search terms: listing everything in the requested window")
		var other []MailSummary
		if len(hits) == 0 {
			other = checkOtherAccounts(ctx, store, base, "", since, till, &cov)
		}
		return a.finishQuery(profile, req, hits, notes, cacheAge, "time-window", queryExtras{coverage: cov, otherAccounts: other})
	}

	// Progressive widening. Each step is strictly more permissive than the
	// last, and the one that produced the answer is reported so a caller can
	// judge how literal the match was. Widening never leaves the requested
	// account or date window.
	strategies := []queryStrategy{
		{name: "exact", ftsExpr: ftsExpression(query, "AND", false)},
		{name: "prefix", ftsExpr: ftsExpression(query, "AND", true),
			note: "no exact-token match; matched on token prefixes"},
		{name: "any-token", ftsExpr: ftsExpression(query, "OR", true),
			note: "no message contained every term; showing best partial matches"},
	}

	var hits []MailSummary
	used := ""
	for _, s := range strategies {
		if strings.TrimSpace(s.ftsExpr) == "" {
			continue
		}
		o := base
		o.ftsExpr, o.since, o.till, o.limit = s.ftsExpr, since, till, limit
		found, sErr := store.Search(ctx, o)
		if sErr != nil {
			notes = append(notes, fmt.Sprintf("store search failed (%v); scanned mailbox files directly", sErr))
			cov.State = coverageUnverified
			cov.Reasons = append(cov.Reasons, "the index search failed, and the direct file scan cannot see encoded headers or bodies")
			return a.queryDirect(profile, acctScope, req, notes, cov)
		}
		if len(found) > 0 {
			hits = found
			used = s.name
			if s.note != "" {
				notes = append(notes, s.note)
			}
			break
		}
	}

	// Date filters are the most common reason a correct query returns nothing,
	// so say what lies outside the window, but never AS the answer: a watcher
	// asking "did it arrive since Tuesday" must not be handed last month's
	// message as a match.
	var outside, extraOther []MailSummary
	if len(hits) == 0 && (!since.IsZero() || !till.IsZero()) {
		o := base
		o.ftsExpr, o.limit = ftsExpression(query, "AND", true), 3
		if found, sErr := store.Search(ctx, o); sErr == nil && len(found) > 0 {
			outside = found
			notes = append(notes, fmt.Sprintf("no match inside the requested date range; %d match(es) outside it are listed under outside_window, not as results", len(found)))
		}
	}

	if len(hits) == 0 {
		extraOther = checkOtherAccounts(ctx, store, base, ftsExpression(query, "AND", true), since, till, &cov)
	}

	return a.finishQuery(profile, req, hits, notes, cacheAge, used, queryExtras{coverage: cov, outside: outside, otherAccounts: extraOther})
}

// checkOtherAccounts runs an empty account-scoped search again without the
// account. The index holds one row per Message-ID, so a message delivered to
// two accounts is filed under whichever copy was ingested last; an empty
// account-scoped answer is only verified when no other account holds a match.
func checkOtherAccounts(ctx context.Context, store messageStore, base queryOptions, ftsExpr string, since, till time.Time, cov *coverageJSON) []MailSummary {
	if len(base.folderPrefixes) == 0 {
		return nil
	}
	o := base
	o.folderPrefixes = nil
	o.ftsExpr, o.since, o.till, o.limit = ftsExpr, since, till, 5
	found, err := store.Search(ctx, o)
	if err != nil || len(found) == 0 {
		return nil
	}
	cov.Reasons = append(cov.Reasons, fmt.Sprintf("%d match(es) are indexed under other accounts; tb keeps one copy per Message-ID, so this account may hold a copy too (see other_accounts)", len(found)))
	cov.State = coverageUnverified
	return found
}

// queryExtras is what a result carries besides its hits.
type queryExtras struct {
	coverage      coverageJSON
	outside       []MailSummary
	otherAccounts []MailSummary
	// readProfile is the --profile value the printed read commands carry.
	readProfile string
	// scanned holds the folders read when the hits came from the mail files
	// and not from the index.
	scanned []Mailbox
	// sameSubject holds what shares a thread's subject but not the thread.
	sameSubject []MailSummary
}

// finishQuery applies ranking, thread expansion and body hydration, then emits.
// Shared so a time-window browse and a keyword search behave identically.
func (a *App) finishQuery(profile Profile, req queryRequest, hits []MailSummary, notes []string, cacheAge, strategy string, extra queryExtras) error {
	if !req.IncludeAll {
		hits = demoteNoise(hits)
	}
	// The same message delivered to several accounts is one message.
	before := len(hits)
	hits = dedupeByMessageID(hits)
	if collapsed := before - len(hits); collapsed > 0 {
		notes = append(notes, fmt.Sprintf("collapsed %d duplicate copy(ies) across accounts (see also_in)", collapsed))
	}

	if req.Important {
		accounts := a.profileAccounts(profile)
		hits = rankByImportance(hits, accounts)
		notes = append(notes, "ranked by importance (direct/thread/deadline signals up, bulk down)")
	} else {
		sortHits(hits, req.Query)
	}

	threaded := false
	if req.Thread && len(hits) > 0 {
		expand := a.expandThread
		if extra.scanned != nil {
			// Nothing is in the index to expand from.
			expand = a.expandThreadDirect
		}
		top := hits[0]
		expanded, unlinked, tErr := expand(profile, top)
		if len(expanded) > 1 {
			threaded = true
			hits = expanded
			note := fmt.Sprintf("expanded the top hit into its %d-message thread", len(expanded))
			if set := narrowingFlags(req); set != "" {
				note += "; " + set + " chose the top hit and do not narrow the thread"
			}
			notes = append(notes, note)
			if req.Limit > 0 && len(hits) > req.Limit {
				hits = cutThread(hits, top.MessageID, req.Limit)
				notes = append(notes, fmt.Sprintf("--limit %d keeps the message that matched and the newest others of the thread, %d omitted; raise --limit to see them", req.Limit, len(expanded)-len(hits)))
			}
		} else if normalizeSubject(top.Subject) == "" {
			notes = append(notes, "the top hit has no subject to search by, so its thread was not expanded")
		} else if tErr == nil {
			notes = append(notes, "no other message is linked to the top hit by reply headers, so these results are search matches, not one conversation")
		}
		// What is already listed as a result is not listed twice.
		unlinked = slices.DeleteFunc(unlinked, func(m MailSummary) bool {
			return slices.ContainsFunc(hits, func(h MailSummary) bool { return sameMessageID(h.MessageID, m.MessageID) })
		})
		if total := len(unlinked); total > 0 {
			note := fmt.Sprintf("%d other message(s) share the subject, but no reply header links them to the thread; they are listed under same_subject, not as results", total)
			if req.Limit > 0 && total > req.Limit {
				unlinked = unlinked[total-req.Limit:]
				note += fmt.Sprintf(" (the newest %d only)", req.Limit)
			}
			notes = append(notes, note)
			extra.sameSubject = unlinked
		}
		if tErr != nil {
			notes = append(notes, fmt.Sprintf("thread expansion failed or is incomplete: %v", tErr))
		}
	}

	if !threaded && req.Limit > 0 && len(hits) > req.Limit {
		hits = hits[:req.Limit]
	}

	// A thread is not filtered by the window in the first place.
	if note := undatedNote(hits, req.Since, req.Till); note != "" && !threaded {
		notes = append(notes, note)
	}

	if req.WithBody || req.Attach {
		if err := a.hydrateMessages(profile, hits, req.BodyChars, req.WithBody, req.Attach); err != nil {
			notes = append(notes, fmt.Sprintf("message hydration incomplete: %v", err))
		}
	}
	if strategy != "" {
		notes = append(notes, "match strategy: "+strategy)
	}

	scope := scopeJSON{
		Profile:  profile.Name,
		Account:  req.Account,
		CacheAge: cacheAge,
	}
	// Report the real folder count. The cache query is not folder-scoped, so
	// reporting 0 here would understate the scope and make an empty result look
	// like it had searched nothing.
	if extra.scanned != nil {
		scope.Folders = len(extra.scanned)
		scope.FolderNames = folderNames(extra.scanned, 8)
	} else if boxes, bErr := a.listMailboxes(profile); bErr == nil {
		scope.Folders = len(boxes)
	}
	if !req.Since.IsZero() {
		scope.Since = req.Since.Format("2006-01-02 15:04")
	}
	if !req.Till.IsZero() {
		scope.Till = req.Till.Format("2006-01-02 15:04")
	}
	extra.readProfile = a.profileSelector(profile)
	return emitQueryResult(req.Query, hits, scope, notes, req.JSON, extra)
}

// rankByImportance orders a window of mail so what a person needs to act on
// surfaces above the newsletters, and records why on each message.
func rankByImportance(hits []MailSummary, accounts map[string]bool) []MailSummary {
	type scored struct {
		m MailSummary
		v importanceVerdict
	}
	list := make([]scored, 0, len(hits))
	for _, h := range hits {
		v := scoreImportance(h, accounts)
		h.ImportanceScore = v.Score
		h.ImportanceWhy = v.Reasons
		list = append(list, scored{m: h, v: v})
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].v.Score != list[j].v.Score {
			return list[i].v.Score > list[j].v.Score
		}
		return list[i].m.When.After(list[j].m.When)
	})
	out := make([]MailSummary, 0, len(list))
	for _, s := range list {
		out = append(out, s.m)
	}
	return out
}

// queryDirect answers from the mailbox files themselves, when the index is empty
// or cannot be searched. A caller cannot tell which path ran, so every option of
// the request applies here too: the filters in the scan, the rest in the
// finishQuery both paths share.
func (a *App) queryDirect(profile Profile, acctScope accountScope, req queryRequest, notes []string, cov coverageJSON) error {
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return err
	}
	boxes = boxesInScope(boxes, acctScope)
	dirToAccount, _ := a.accountDirIndex(profile)
	// Ranking by importance has to see every match, not the newest few in each
	// folder.
	perFolder := req.Limit
	if req.Important {
		perFolder = 0
	}
	hits, err := directSearchMailboxesFiltered(profile.Name, boxes, dirToAccount, req.Query, req.Sender, req.Recipient, perFolder, req.Since, req.Till, true)
	if err != nil {
		return err
	}
	if boxes == nil {
		boxes = []Mailbox{} // still a scan, of no folders
	}
	return a.finishQuery(profile, req, hits, notes, "", "", queryExtras{coverage: cov, scanned: boxes})
}

// narrowingFlags names the options of a request that narrow which mail matches.
func narrowingFlags(req queryRequest) string {
	var set []string
	for _, f := range []struct {
		name string
		on   bool
	}{
		{"--from", req.Sender != ""},
		{"--to", req.Recipient != ""},
		{"--account", req.Account != ""},
		{"--since", !req.Since.IsZero()},
		{"--till", !req.Till.IsZero()},
	} {
		if f.on {
			set = append(set, f.name)
		}
	}
	return strings.Join(set, "/")
}

// undatedNote says when a date window let through mail it could not place: a
// message with no readable date is neither inside nor outside it.
func undatedNote(hits []MailSummary, since, till time.Time) string {
	if since.IsZero() && till.IsZero() {
		return ""
	}
	n := 0
	for _, h := range hits {
		if h.When.IsZero() {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d of these result(s) have no readable date, so --since/--till was not applied to them", n)
}

// demoteNoise drops nothing but pushes trash/spam copies below real mail, so a
// duplicate sitting in Junk cannot outrank the original.
func demoteNoise(hits []MailSummary) []MailSummary {
	var primary, noise []MailSummary
	for _, h := range hits {
		if h.FolderTag == "trash" || h.FolderTag == "spam" {
			noise = append(noise, h)
			continue
		}
		primary = append(primary, h)
	}
	return append(primary, noise...)
}

func emitQueryResult(query string, hits []MailSummary, scope scopeJSON, notes []string, asJSON bool, extra queryExtras) error {
	cov := extra.coverage
	outcome := outcomeMatch
	if len(hits) == 0 {
		outcome = outcomeNoMatch
		if cov.State == coverageUnverified || cov.State == "" {
			outcome = outcomeUnverified
		}
	}
	var emitErr error
	if asJSON {
		res := resultJSON{
			Query:    query,
			Outcome:  outcome,
			Count:    len(hits),
			Messages: toMessagesJSON(hits, extra.readProfile),
			Scope:    scope,
			Coverage: &cov,
			Notes:    notes,
		}
		if len(extra.outside) > 0 {
			res.OutsideWindow = toMessagesJSON(extra.outside, extra.readProfile)
		}
		if len(extra.otherAccounts) > 0 {
			res.OtherAccounts = toMessagesJSON(extra.otherAccounts, extra.readProfile)
		}
		if len(extra.sameSubject) > 0 {
			res.SameSubject = toMessagesJSON(extra.sameSubject, extra.readProfile)
		}
		emitErr = emitJSON(res)
	} else {
		for _, n := range notes {
			log.Printf("info: %s", n)
		}
		switch {
		case len(hits) > 0:
			emitErr = printSortedHits(hits, 0, true)
			if cov.State != coverageVerified {
				fmt.Printf("\nWARNING: coverage %s: %s. Other matching mail may exist.\n", cov.State, strings.Join(cov.Reasons, "; "))
				if cov.Next != "" {
					fmt.Printf("Next: %s\n", cov.Next)
				}
			}
		case outcome == outcomeUnverified:
			fmt.Printf("NO MATCH, BUT COVERAGE IS UNVERIFIED for %q in profile %s: %s.\n", query, scope.Profile, strings.Join(cov.Reasons, "; "))
			if cov.Next == "" || len(cov.Reasons) > 1 {
				fmt.Println("Do not treat this as \"the mail is not there\". Re-run without --no-refresh, or run `tb mail fetch` first.")
			} else {
				fmt.Println("Do not treat this as \"the mail is not there\".")
			}
			if cov.Next != "" {
				fmt.Printf("Next: %s\n", cov.Next)
			}
		case cov.State == coveragePartial:
			fmt.Printf("No matches for %q in profile %s in the mail tb could read. Not covered, and accepted by name (TB_ACCEPT_UNREADABLE, TB_ACCEPT_HEADERS_ONLY): %s.\n", query, scope.Profile, strings.Join(cov.Reasons, "; "))
		default:
			fmt.Printf("No matches for %q in profile %s (coverage verified: %d/%d folders indexed current, %s).\n", query, scope.Profile, cov.FoldersCurrent, cov.Folders, cov.ServerSync)
			fmt.Println("Nothing was filtered out by folder: q searches every folder in scope, including Junk and Trash.")
		}
		if len(hits) == 0 && len(extra.otherAccounts) > 0 {
			fmt.Println("\nMatching mail indexed under OTHER accounts (NOT results):")
			_ = printSortedHits(extra.otherAccounts, 0, true)
		}
		if len(extra.sameSubject) > 0 {
			fmt.Println("\nSame subject, NOT linked to the thread by reply headers (NOT results):")
			_ = printSortedHits(extra.sameSubject, 0, true)
		}
		if len(hits) == 0 && len(extra.outside) > 0 {
			fmt.Println("\nOutside the requested date window (NOT results):")
			_ = printSortedHits(extra.outside, 0, true)
		}
	}
	if emitErr != nil {
		return emitErr
	}
	if outcome == outcomeUnverified {
		return errCoverageUnverified
	}
	return nil
}

// stdoutIsTerminal reports whether stdout is a terminal. When it is not, the
// caller is a script or an agent, so JSON is the better default.
func stdoutIsTerminal() bool {
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// hydrateBodies fills in message bodies for results already selected.
//
// "Find it, then show me what it says" was always two calls; the second was
// pure overhead because tb already knew exactly which file and message to open.
// Bodies are read from the mailbox files, bounded by maxChars so a long thread
// cannot blow up the response.
func (a *App) hydrateMessages(profile Profile, hits []MailSummary, maxChars int, wantBody, wantAttachments bool) error {
	if len(hits) == 0 {
		return nil
	}
	if maxChars <= 0 {
		maxChars = 4000
	}
	// Group the wanted ids by folder so each mailbox file is opened once.
	want := map[string]map[string]int{} // folder -> message-id -> index
	for i, h := range hits {
		id := strings.TrimSpace(h.MessageID)
		if id == "" {
			continue
		}
		if want[h.Folder] == nil {
			want[h.Folder] = map[string]int{}
		}
		want[h.Folder][id] = i
	}

	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return err
	}
	byName := map[string]Mailbox{}
	for _, b := range boxes {
		byName[b.Name] = b
	}

	var missing int
	for folder, ids := range want {
		box, ok := byName[folder]
		if !ok {
			missing += len(ids)
			continue
		}
		f, err := os.Open(box.Path)
		if err != nil {
			missing += len(ids)
			continue
		}
		reader, _, err := newMailboxReader(f)
		if err != nil {
			missing += len(ids)
			_ = f.Close()
			continue
		}
		remaining := len(ids)
		for remaining > 0 {
			msgReader, err := reader.NextMessage()
			if err != nil {
				break
			}
			raw, err := io.ReadAll(io.LimitReader(msgReader, maxMessageBytes))
			if err != nil {
				continue
			}
			summary, body, err := parseMessageFull(bytes.NewReader(raw), folder)
			if err != nil {
				continue
			}
			idx, wanted := ids[strings.TrimSpace(summary.MessageID)]
			if !wanted {
				continue
			}
			if wantBody {
				hits[idx].Body = truncate(strings.TrimSpace(body), maxChars)
				hits[idx].BodyMissing = summary.BodyMissing
			}
			if wantAttachments {
				if parsed, pErr := mail.ReadMessage(bytes.NewReader(raw)); pErr == nil {
					partBody, _ := io.ReadAll(io.LimitReader(parsed.Body, maxMessageBytes))
					hits[idx].Attachments = listAttachments(parsed.Header, partBody)
				}
			}
			delete(ids, strings.TrimSpace(summary.MessageID))
			remaining--
		}
		missing += remaining
		_ = f.Close()
	}
	if wantBody {
		// Whatever is still wanted was not read from its folder: say so on the
		// message itself rather than leaving the body silently absent.
		for _, ids := range want {
			for _, idx := range ids {
				hits[idx].BodyMissing = bodyNotOnDisk
			}
		}
	}
	if missing > 0 {
		return fmt.Errorf("%d message(s) could not be read from disk", missing)
	}
	return nil
}

// expandThread returns the conversation seed belongs to, oldest first — the
// shape you want when someone "replied back" and the whole exchange matters, not
// just the newest line. Candidates are the messages sharing its normalised
// subject; reply headers decide which of them are in the conversation, and the
// rest are returned apart.
func (a *App) expandThread(profile Profile, seed MailSummary) (thread, unlinked []MailSummary, err error) {
	store, err := openStore()
	if err != nil {
		return nil, nil, err
	}
	defer store.Close()

	subject := normalizeSubject(seed.Subject)
	if strings.TrimSpace(subject) == "" {
		return []MailSummary{seed}, nil, nil
	}
	candidates, err := store.Search(context.Background(), queryOptions{
		ftsExpr: ftsExpression(subject, "AND", false),
		profile: profile.Name,
		limit:   0,
	})
	if err != nil {
		return a.expandThreadDirect(profile, seed)
	}
	thread, unlinked = threadOf(seed, candidates)
	return thread, unlinked, nil
}

// expandThreadDirect is expandThread over the mail files. Like it, it covers the
// whole profile. With an error, the thread holds what could be read.
func (a *App) expandThreadDirect(profile Profile, seed MailSummary) (thread, unlinked []MailSummary, err error) {
	subject := normalizeSubject(seed.Subject)
	if strings.TrimSpace(subject) == "" {
		return []MailSummary{seed}, nil, nil
	}
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return nil, nil, err
	}
	dirToAccount, _ := a.accountDirIndex(profile)
	var candidates []MailSummary
	var unread []string
	for _, box := range boxes {
		account := accountForPath(box.Path, dirToAccount)
		msgs, _, err := searchMailbox(box, func(string) bool { return true }, 0, time.Time{}, time.Time{}, 0, account, 0)
		if err != nil {
			unread = append(unread, box.Name)
		}
		// Filtered folder by folder, so only one subject is kept in memory.
		msgs = slices.DeleteFunc(msgs, func(m MailSummary) bool { return normalizeSubject(m.Subject) != subject })
		decorateMessages(msgs, profile.Name, account)
		candidates = append(candidates, msgs...)
	}
	thread, unlinked = threadOf(seed, candidates)
	if len(unread) > 0 {
		return thread, unlinked, fmt.Errorf("could not read %s", strings.Join(unread, ", "))
	}
	return thread, unlinked, nil
}

// threadOf splits the candidates sharing seed's normalised subject, once each
// and oldest first, into those that reply headers connect to seed and those
// that they do not. A shared subject alone proves nothing: automated mail
// repeats it across unrelated matters. Two messages are connected when one names
// the other, or both name a third, held here or not.
func threadOf(seed MailSummary, candidates []MailSummary) (thread, unlinked []MailSummary) {
	subject := normalizeSubject(seed.Subject)
	// seed goes first: it is in its thread whatever the lookup returned.
	all := []MailSummary{seed}
	for _, c := range candidates {
		if normalizeSubject(c.Subject) == subject {
			all = append(all, c)
		}
	}

	parent := map[string]string{}
	var root func(string) string
	root = func(id string) string {
		p, ok := parent[id]
		if !ok || p == id {
			return id
		}
		parent[id] = root(p)
		return parent[id]
	}
	// Every copy of a message is linked before any is judged: one copy may
	// carry a header another lacks.
	for _, m := range all {
		own := bareMessageID(m.MessageID)
		for _, ref := range headerMessageIDs(m.InReplyTo + " " + m.References) {
			if a, b := root(own), root(ref); a != b {
				parent[a] = b
			}
		}
	}

	want := root(bareMessageID(seed.MessageID))
	seen := map[string]bool{}
	for _, m := range all {
		id := bareMessageID(m.MessageID)
		if seen[id] {
			continue
		}
		seen[id] = true
		if root(id) == want {
			thread = append(thread, m)
		} else {
			unlinked = append(unlinked, m)
		}
	}
	for _, list := range [][]MailSummary{thread, unlinked} {
		sort.SliceStable(list, func(i, j int) bool { return list[i].When.Before(list[j].When) })
	}
	return thread, unlinked
}

func bareMessageID(id string) string {
	return strings.Trim(strings.TrimSpace(id), "<>")
}

func sameMessageID(a, b string) bool { return bareMessageID(a) == bareMessageID(b) }

var bracketedID = regexp.MustCompile(`<([^<>\s]+)>`)

// headerMessageIDs lists the Message-IDs an In-Reply-To or References value
// names. Some clients write them without brackets; prose around an ID is not one.
func headerMessageIDs(value string) []string {
	var ids []string
	for _, m := range bracketedID.FindAllStringSubmatch(value, -1) {
		ids = append(ids, m[1])
	}
	if ids != nil {
		return ids
	}
	for _, f := range strings.Fields(value) {
		if strings.Contains(f, "@") {
			ids = append(ids, strings.Trim(f, "<>,;"))
		}
	}
	return ids
}

// cutThread keeps limit messages of a thread that is longer: the one that
// matched, then the newest of the others, in the thread's order.
func cutThread(thread []MailSummary, matched string, limit int) []MailSummary {
	at := slices.IndexFunc(thread, func(m MailSummary) bool { return sameMessageID(m.MessageID, matched) })
	if at < 0 || at >= len(thread)-limit {
		return thread[len(thread)-limit:]
	}
	return append([]MailSummary{thread[at]}, thread[len(thread)-limit+1:]...)
}

// findByMessageID resolves one message by its exact identifier, preferring the
// cache and falling back to scanning the mail store.
func (a *App) findByMessageID(profile Profile, id string) (MailSummary, error) {
	id = strings.TrimSpace(id)
	store, err := openStore()
	if err == nil {
		defer store.Close()
		hits, sErr := store.Search(context.Background(), queryOptions{
			profile: profile.Name,
			limit:   0,
		})
		if sErr == nil {
			for _, h := range hits {
				if strings.TrimSpace(h.MessageID) == id {
					return h, nil
				}
			}
		}
	}
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return MailSummary{}, err
	}
	dirToAccount, _ := a.accountDirIndex(profile)
	for _, box := range boxes {
		msgs, _, err := searchMailbox(box, func(string) bool { return true }, 0, time.Time{}, time.Time{}, 0,
			accountForPath(box.Path, dirToAccount), 0)
		if err != nil {
			continue
		}
		for _, m := range msgs {
			if strings.TrimSpace(m.MessageID) == id {
				return m, nil
			}
		}
	}
	return MailSummary{}, fmt.Errorf("no message with Message-ID %s in profile %s", id, profile.Name)
}

// dedupeByMessageID collapses the same message delivered to several accounts
// into one result, recording where else it lives instead of repeating it.
func dedupeByMessageID(hits []MailSummary) []MailSummary {
	seen := map[string]int{}
	var out []MailSummary
	for _, h := range hits {
		id := strings.TrimSpace(h.MessageID)
		if id == "" {
			out = append(out, h)
			continue
		}
		if idx, ok := seen[id]; ok {
			where := h.Folder
			if h.Account != "" {
				where = h.Account + ":" + h.Folder
			}
			out[idx].AlsoIn = append(out[idx].AlsoIn, where)
			continue
		}
		seen[id] = len(out)
		out = append(out, h)
	}
	return out
}
