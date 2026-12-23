package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/textproto"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap"
)

var (
	// errWaitTimeout means every poll succeeded against a fresh source and no
	// matching sign-in code arrived before the deadline. Exit code 1.
	errWaitTimeout = errors.New("timed out waiting for sign-in code")
	// errWaitSearchFailed means the search backend or IMAP connection failed.
	// It must never be treated as "no code". Exit code 2.
	errWaitSearchFailed = errors.New("search failed while waiting for sign-in code")
	// errWaitStale means the local mail store is not known to be fresh enough to
	// vouch that no code arrived. Exit code 2.
	errWaitStale = errors.New("mail source is stale; cannot confirm no code arrived")
)

type waitCodeOptions struct {
	Profile   string
	Account   string
	To        string
	From      string
	Query     string
	Folder    string
	Mode      string // auto, imap, local
	Since     time.Time
	Timeout   time.Duration
	Interval  time.Duration
	CodeRegex *regexp.Regexp
}

var (
	contextualOTPRe    = regexp.MustCompile(`(?i)\b(?:sign[- ]?in\s+code|verification\s+code|security\s+code|login\s+code|one[- ]?time\s+(?:code|passcode|password)|passcode|otp|pin|code)\b[^A-Za-z0-9\r\n]{0,24}(?:is\s*[:=]?\s*)?([A-Za-z0-9]{4,10})\b`)
	codeKeywordRe      = regexp.MustCompile(`(?i)\b(?:sign[- ]?in\s+code|verification\s+code|security\s+code|login\s+code|one[- ]?time\s+(?:code|passcode|password)|passcode|otp|pin|code)\b`)
	standaloneLineRe   = regexp.MustCompile(`^\s*(\d{4,8})\s*$`)
	standaloneSixOTPRe = regexp.MustCompile(`\b(\d{6})\b`)
	standaloneOTPRe    = regexp.MustCompile(`\b(\d{6,8})\b`)
)

func hasDigit(s string) bool {
	for _, r := range s {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return false
}

// extractOTPCode pulls a one-time sign-in code from subject or body.
// If custom is provided, its first capture group (or full match) is returned.
func extractOTPCode(subject, body string, custom *regexp.Regexp) (string, bool) {
	if custom != nil {
		for _, src := range []string{subject, body} {
			if m := custom.FindStringSubmatch(src); len(m) > 0 {
				if len(m) > 1 && m[1] != "" {
					return strings.TrimSpace(m[1]), true
				}
				return strings.TrimSpace(m[0]), true
			}
		}
		return "", false
	}
	for _, src := range []string{subject, body} {
		for _, m := range contextualOTPRe.FindAllStringSubmatch(src, -1) {
			if len(m) > 1 && hasDigit(m[1]) {
				return strings.TrimSpace(m[1]), true
			}
		}
	}
	for _, src := range []string{subject, body} {
		lines := strings.Split(src, "\n")
		for i := 0; i < len(lines); i++ {
			if !codeKeywordRe.MatchString(lines[i]) {
				continue
			}
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == "" {
					continue
				}
				if m := standaloneLineRe.FindStringSubmatch(lines[j]); len(m) > 1 {
					return strings.TrimSpace(m[1]), true
				}
				break
			}
		}
	}
	for _, src := range []string{subject, body} {
		if m := standaloneSixOTPRe.FindStringSubmatch(src); len(m) > 1 {
			return strings.TrimSpace(m[1]), true
		}
	}
	for _, src := range []string{subject, body} {
		if m := standaloneOTPRe.FindStringSubmatch(src); len(m) > 1 {
			return strings.TrimSpace(m[1]), true
		}
	}
	return "", false
}

func matchesWaitCriteria(m MailSummary, opts waitCodeOptions) bool {
	if !opts.Since.IsZero() && !m.When.IsZero() && m.When.Before(opts.Since) {
		return false
	}
	if opts.To != "" {
		wantTo := strings.ToLower(strings.TrimSpace(opts.To))
		if !recipientContainsAddress(m.Recipients, wantTo) {
			return false
		}
	}
	if opts.From != "" {
		wantFrom := strings.ToLower(strings.TrimSpace(opts.From))
		if !strings.Contains(strings.ToLower(m.From), wantFrom) {
			return false
		}
	}
	if opts.Query != "" {
		wantQ := strings.ToLower(strings.TrimSpace(opts.Query))
		blob := strings.ToLower(strings.Join([]string{m.Subject, m.From, m.Snippet, m.Body, m.Search}, " "))
		if !strings.Contains(blob, wantQ) {
			return false
		}
	}
	return true
}

// recipientContainsAddress checks whether a recipient header contains addr as
// a full address token so "user+a@example.test" never matches "user+ab@example.test".
func recipientContainsAddress(recipients, addr string) bool {
	addr = strings.ToLower(strings.TrimSpace(addr))
	if addr == "" {
		return true
	}
	lower := strings.ToLower(recipients)
	start := 0
	for {
		idx := strings.Index(lower[start:], addr)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(addr)
		leftOK := pos == 0 || !isAddrChar(lower[pos-1])
		rightOK := end == len(lower) || !isAddrChar(lower[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
}

func isAddrChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '-' || b == '+' || b == '@'
}

func findMatchingCode(msgs []MailSummary, opts waitCodeOptions) (string, bool) {
	sorted := make([]MailSummary, len(msgs))
	copy(sorted, msgs)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].When.After(sorted[j].When)
	})
	for _, m := range sorted {
		if !matchesWaitCriteria(m, opts) {
			continue
		}
		body := m.Body
		if body == "" {
			body = m.Snippet
		}
		if body == "" {
			body = m.Search
		}
		if code, ok := extractOTPCode(m.Subject, body, opts.CodeRegex); ok {
			return code, true
		}
	}
	return "", false
}

func accountLabel(sa sendAccountConfig) string {
	if sa.Identity.Email != "" {
		return sa.Identity.Email
	}
	if sa.Incoming.Username != "" {
		return sa.Incoming.Username
	}
	return sa.Incoming.Hostname
}

func pollIMAPAccounts(
	pollCtx context.Context,
	sendAccts []sendAccountConfig,
	opts waitCodeOptions,
	pollOne func(context.Context, sendAccountConfig, []string, waitCodeOptions) ([]MailSummary, error),
) ([]MailSummary, error) {
	type acctResult struct {
		account string
		msgs    []MailSummary
		err     error
	}
	results := make([]acctResult, len(sendAccts))
	var wg sync.WaitGroup
	for i, sa := range sendAccts {
		wg.Add(1)
		go func(idx int, acct sendAccountConfig) {
			defer wg.Done()
			mailboxes := defaultAuthcheckMailboxes(acct)
			if opts.Folder != "" {
				mailboxes = []string{opts.Folder}
			}
			msgs, pErr := pollOne(pollCtx, acct, mailboxes, opts)
			results[idx] = acctResult{account: accountLabel(acct), msgs: msgs, err: pErr}
		}(i, sa)
	}
	wg.Wait()
	var all []MailSummary
	var failed []string
	for _, r := range results {
		if r.err != nil {
			msg := strings.TrimPrefix(r.err.Error(), errWaitSearchFailed.Error()+": ")
			failed = append(failed, fmt.Sprintf("%s: %s", r.account, msg))
			continue
		}
		all = append(all, r.msgs...)
	}
	if len(failed) > 0 {
		if _, ok := findMatchingCode(all, opts); ok {
			return all, nil
		}
		return nil, retryablePollError{
			err: fmt.Errorf("%w: %s", errWaitSearchFailed, strings.Join(failed, "; ")),
		}
	}
	return all, nil
}

// retryablePollError marks a transient or partial account failure during polling.
// waitForCode keeps polling until the deadline so a late code on a healthy
// account can still win, then returns the wrapped error (exit 2) if no code
// arrives and the failure persisted.
type retryablePollError struct {
	err error
}

func (e retryablePollError) Error() string { return e.err.Error() }
func (e retryablePollError) Unwrap() error { return e.err }

// waitForCode polls until a matching message yields a code or the deadline
// passes. A non-retryable poll error immediately returns errWaitSearchFailed
// (or preserves errWaitStale) so callers never mistake a broken or stale search
// for "no code". Retryable partial-account errors keep polling until the
// deadline and only return errWaitSearchFailed if no code arrives.
func waitForCode(ctx context.Context, poll func(context.Context) ([]MailSummary, error), opts waitCodeOptions) (string, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	perPollTimeout := 15 * time.Second
	if timeout < perPollTimeout {
		perPollTimeout = timeout
	}
	deadline := time.Now().Add(timeout)
	timeoutErr := errWaitTimeout
	if !opts.Since.IsZero() {
		timeoutErr = fmt.Errorf("%w (since %s)", errWaitTimeout, opts.Since.Format(time.RFC3339))
	}
	completedFullPoll := false
	var lastErr error
	finish := func() (string, error) {
		if lastErr != nil {
			return "", lastErr
		}
		if !completedFullPoll {
			return "", fmt.Errorf("%w: search did not finish across all accounts and folders before timeout", errWaitSearchFailed)
		}
		return "", timeoutErr
	}
	for {
		rem := time.Until(deadline)
		if rem <= 0 || ctx.Err() != nil {
			return finish()
		}
		pollTimeout := perPollTimeout
		if rem < pollTimeout {
			pollTimeout = rem
		}
		pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
		msgs, err := poll(pollCtx)
		pollDeadlineHit := errors.Is(pollCtx.Err(), context.DeadlineExceeded) && !time.Now().Before(deadline)
		cancel()
		if err != nil {
			if errors.Is(err, errWaitStale) {
				return "", err
			}
			if pollDeadlineHit {
				if !completedFullPoll && lastErr == nil {
					var retryErr retryablePollError
					if errors.As(err, &retryErr) {
						lastErr = retryErr.err
					} else if errors.Is(err, errWaitSearchFailed) {
						lastErr = err
					} else {
						lastErr = fmt.Errorf("%w: %v", errWaitSearchFailed, err)
					}
				}
				return finish()
			}
			var retryErr retryablePollError
			if errors.As(err, &retryErr) {
				lastErr = retryErr.err
			} else {
				if errors.Is(err, errWaitSearchFailed) {
					return "", err
				}
				return "", fmt.Errorf("%w: %v", errWaitSearchFailed, err)
			}
		} else {
			completedFullPoll = true
			lastErr = nil
			if code, ok := findMatchingCode(msgs, opts); ok {
				return code, nil
			}
		}
		rem = time.Until(deadline)
		if rem <= 0 || rem <= interval {
			return finish()
		}
		select {
		case <-ctx.Done():
			return finish()
		case <-time.After(interval):
		}
	}
}

func runWaitCodeCLI(app *App, args []string) error {
	cmd := flag.NewFlagSet("wait-code", flag.ExitOnError)
	profileName := cmd.String("profile", "", "profile name or path")
	account := cmd.String("account", "", "account email (accepts plus-addresses)")
	accountShort := cmd.String("ac", "", "alias for --account")
	to := cmd.String("to", "", "recipient address to match (defaults to --account when set)")
	from := cmd.String("from", "", "sender substring/address to match")
	query := cmd.String("query", "", "optional substring filter against subject/from/body")
	folder := cmd.String("folder", "", "restrict to a specific folder")
	mode := cmd.String("mode", "auto", "poll mode: auto, imap, or local")
	since := cmd.String("since", "", "ignore messages older than this (default: 5m ago); accepts 5m, 1h, today, YYYY-MM-DD")
	timeout := cmd.Duration("timeout", 2*time.Minute, "maximum time to wait for a matching code")
	interval := cmd.Duration("interval", 3*time.Second, "poll interval")
	codeRegex := cmd.String("code-regex", "", "optional Go regex whose first capture group (or full match) is the code")
	cmd.Parse(args)

	acct := strings.TrimSpace(*account)
	if acct == "" {
		acct = strings.TrimSpace(*accountShort)
	}
	recip := strings.TrimSpace(*to)
	if recip == "" && acct != "" {
		recip = acct
	}
	if recip == "" && strings.TrimSpace(*from) == "" && strings.TrimSpace(*query) == "" {
		return fmt.Errorf("%w: specify at least one of --account, --to, --from, or --query", errWaitSearchFailed)
	}

	now := time.Now()
	sinceTime := now.Add(-5 * time.Minute)
	if strings.TrimSpace(*since) != "" {
		t, err := parseTimeSpec(*since, now)
		if err != nil {
			return fmt.Errorf("%w: --since: %v", errWaitSearchFailed, err)
		}
		sinceTime = t
	}

	var re *regexp.Regexp
	if strings.TrimSpace(*codeRegex) != "" {
		compiled, err := regexp.Compile(*codeRegex)
		if err != nil {
			return fmt.Errorf("%w: --code-regex: %v", errWaitSearchFailed, err)
		}
		re = compiled
	}

	opts := waitCodeOptions{
		Profile:   *profileName,
		Account:   acct,
		To:        recip,
		From:      strings.TrimSpace(*from),
		Query:     strings.TrimSpace(*query),
		Folder:    strings.TrimSpace(*folder),
		Mode:      strings.ToLower(strings.TrimSpace(*mode)),
		Since:     sinceTime,
		Timeout:   *timeout,
		Interval:  *interval,
		CodeRegex: re,
	}
	code, err := app.waitCode(context.Background(), opts)
	if err != nil {
		return err
	}
	fmt.Println(code)
	return nil
}

func listIMAPAccounts(profile Profile) ([]sendAccountConfig, error) {
	prefsPath := filepath.Join(profile.AbsolutePath, "prefs.js")
	prefs, err := parsePrefs(prefsPath)
	if err != nil {
		return nil, fmt.Errorf("read prefs: %w", err)
	}
	accountIDs := splitCSV(prefs["mail.accountmanager.accounts"])
	if len(accountIDs) == 0 {
		return nil, fmt.Errorf("no configured accounts in %s", prefsPath)
	}
	var out []sendAccountConfig
	seen := map[string]bool{}
	defaultAccount := strings.TrimSpace(prefs["mail.accountmanager.defaultaccount"])
	for _, accountID := range orderedAccounts(accountIDs, defaultAccount) {
		serverID := strings.TrimSpace(prefs[fmt.Sprintf("mail.account.%s.server", accountID)])
		if serverID == "" {
			continue
		}
		serverType := strings.ToLower(strings.TrimSpace(prefs[fmt.Sprintf("mail.server.%s.type", serverID)]))
		if serverType != "imap" {
			continue
		}
		incoming := buildServerConfig(prefs, "mail.server", serverID)
		if incoming.Hostname == "" {
			continue
		}
		if incoming.Port == 0 {
			incoming.Port = defaultPort(incoming.Hostname, true)
		}
		key := strings.ToLower(fmt.Sprintf("%s:%d:%s", incoming.Hostname, incoming.Port, incoming.Username))
		if seen[key] {
			continue
		}
		seen[key] = true
		var identity identityConfig
		var outgoing serverConfig
		if ids := splitCSV(prefs[fmt.Sprintf("mail.account.%s.identities", accountID)]); len(ids) > 0 {
			id := strings.TrimSpace(ids[0])
			identity = identityConfig{
				ID:         id,
				Email:      strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.useremail", id)]),
				FullName:   strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.fullName", id)]),
				SMTPServer: strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.smtpServer", id)]),
				SentFolder: strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.fcc_folder", id)]),
			}
			if identity.SMTPServer == "" {
				identity.SMTPServer = strings.TrimSpace(prefs["mail.smtp.defaultserver"])
			}
			if identity.SMTPServer != "" {
				outgoing = buildServerConfig(prefs, "mail.smtpserver", identity.SMTPServer)
				if outgoing.Port == 0 {
					outgoing.Port = defaultPort(outgoing.Hostname, false)
				}
			}
		}
		out = append(out, sendAccountConfig{
			Profile:  profile,
			Identity: identity,
			Incoming: incoming,
			Outgoing: outgoing,
		})
	}
	return out, nil
}

func (a *App) waitCode(ctx context.Context, opts waitCodeOptions) (string, error) {
	profile, err := a.resolveProfile(opts.Profile)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errWaitSearchFailed, err)
	}
	acctScope, err := resolveAccountScope(profile, opts.Account)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errWaitSearchFailed, err)
	}
	mode := opts.Mode
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "imap", "local":
	default:
		return "", fmt.Errorf("%w: unknown --mode %q (use auto, imap, or local)", errWaitSearchFailed, mode)
	}

	var sendAccts []sendAccountConfig
	if mode == "imap" || mode == "auto" {
		lookup := acctScope.Label
		resolved := false
		if lookup != "" {
			if sa, sErr := resolveSendAccount(profile, lookup); sErr == nil && sa.Incoming.Hostname != "" {
				sendAccts = []sendAccountConfig{sa}
				resolved = true
			} else if mode == "imap" {
				if sErr != nil {
					return "", fmt.Errorf("%w: %v", errWaitSearchFailed, sErr)
				}
				return "", fmt.Errorf("%w: no IMAP server configured for account %s", errWaitSearchFailed, lookup)
			}
		} else if toBase := stripPlusAddress(opts.To); toBase != "" {
			if sa, sErr := resolveSendAccount(profile, toBase); sErr == nil && sa.Incoming.Hostname != "" {
				sendAccts = []sendAccountConfig{sa}
				resolved = true
			}
		}
		if !resolved && acctScope.Label == "" {
			accts, lErr := listIMAPAccounts(profile)
			if lErr == nil && len(accts) > 0 {
				sendAccts = accts
			} else if mode == "imap" {
				if lErr != nil {
					return "", fmt.Errorf("%w: %v", errWaitSearchFailed, lErr)
				}
				return "", fmt.Errorf("%w: no IMAP servers configured in profile %s", errWaitSearchFailed, profile.Name)
			}
		}
	}

	if len(sendAccts) > 0 {
		return waitForCode(ctx, func(pollCtx context.Context) ([]MailSummary, error) {
			return pollIMAPAccounts(pollCtx, sendAccts, opts, pollIMAPForCode)
		}, opts)
	}

	return waitForCode(ctx, func(ctx context.Context) ([]MailSummary, error) {
		return a.pollLocalForCode(ctx, profile, acctScope, opts)
	}, opts)
}

func (a *App) pollLocalForCode(ctx context.Context, profile Profile, acctScope accountScope, opts waitCodeOptions) ([]MailSummary, error) {
	store, err := openStore()
	if err != nil {
		return nil, fmt.Errorf("%w: open store: %v", errWaitSearchFailed, err)
	}
	defer store.Close()

	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return nil, fmt.Errorf("%w: list mailboxes: %v", errWaitSearchFailed, err)
	}
	inScope := boxesInScope(boxes, acctScope)
	if opts.Folder != "" {
		var filtered []Mailbox
		needle := strings.ToLower(opts.Folder)
		for _, b := range inScope {
			if strings.Contains(strings.ToLower(b.Name), needle) {
				filtered = append(filtered, b)
			}
		}
		inScope = filtered
	}
	if len(inScope) == 0 {
		return nil, fmt.Errorf("%w: no folders in scope", errWaitSearchFailed)
	}

	if !mailClientRunningFn(profile) {
		return nil, fmt.Errorf("%w: no running mail client for profile %s; local store cannot receive new mail during wait (use --mode imap for direct server polling)", errWaitStale, profile.Name)
	}

	stale, _, fpErr := folderStates(ctx, store, profile, inScope)
	if fpErr != nil {
		return nil, fmt.Errorf("%w: read fingerprints: %v", errWaitSearchFailed, fpErr)
	}
	if len(stale) > 0 {
		if ingErr := a.ingestProfile(ctx, store, profile, ingestOptions{accountEmail: acctScope.MatchedAddress}); ingErr != nil {
			return nil, fmt.Errorf("%w: ingest failed: %v", errWaitSearchFailed, ingErr)
		}
	}

	hits, err := store.Search(ctx, queryOptions{
		query:          opts.Query,
		sender:         opts.From,
		recipient:      opts.To,
		folderPrefixes: acctScope.RelDirs,
		folderLike:     opts.Folder,
		since:          opts.Since,
		limit:          20,
		profile:        profile.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errWaitSearchFailed, err)
	}
	if len(hits) > 0 {
		_ = a.hydrateMessages(profile, hits, 4000, true, false)
	}
	return hits, nil
}

func pollIMAPForCode(ctx context.Context, account sendAccountConfig, mailboxes []string, opts waitCodeOptions) ([]MailSummary, error) {
	imapClient, cleanup, err := openAccountIMAPContext(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errWaitSearchFailed, err)
	}
	defer cleanup()

	criteria := imap.NewSearchCriteria()
	if !opts.Since.IsZero() {
		// IMAP SINCE compares calendar dates only; subtract one day for timezone
		// skew and filter precisely on opts.Since in Go below.
		criteria.Since = opts.Since.Add(-24 * time.Hour)
	}
	if opts.To != "" {
		criteria.Header = textproto.MIMEHeader{}
		criteria.Header.Set("To", opts.To)
	}
	if opts.From != "" {
		if criteria.Header == nil {
			criteria.Header = textproto.MIMEHeader{}
		}
		criteria.Header.Set("From", opts.From)
	}

	var out []MailSummary
	var lastErr error
	searchedAny := false
	for i, box := range mailboxes {
		if err := ctx.Err(); err != nil {
			if _, ok := findMatchingCode(out, opts); ok {
				return out, nil
			}
			remaining := strings.Join(mailboxes[i:], ", ")
			return nil, fmt.Errorf("%w: folders not searched (%s): %v", errWaitSearchFailed, remaining, err)
		}
		if _, err := imapClient.Select(box, true); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				if _, ok := findMatchingCode(out, opts); ok {
					return out, nil
				}
				remaining := strings.Join(mailboxes[i:], ", ")
				return nil, fmt.Errorf("%w: folders not searched (%s): %v", errWaitSearchFailed, remaining, ctxErr)
			}
			lastErr = err
			continue
		}
		searchedAny = true
		seqs, err := imapClient.Search(criteria)
		if err != nil {
			return nil, fmt.Errorf("%w: IMAP SEARCH %s: %v", errWaitSearchFailed, box, err)
		}
		if len(seqs) == 0 {
			continue
		}
		// Fetch newest messages first, capped so a broad date window stays fast.
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] > seqs[j] })
		if len(seqs) > 15 {
			seqs = seqs[:15]
		}
		seqSet := new(imap.SeqSet)
		for _, s := range seqs {
			seqSet.AddNum(s)
		}
		section := &imap.BodySectionName{Peek: true}
		ch := make(chan *imap.Message, len(seqs))
		done := make(chan error, 1)
		go func() {
			done <- imapClient.Fetch(seqSet, []imap.FetchItem{section.FetchItem()}, ch)
		}()
		for msg := range ch {
			bodyReader := msg.GetBody(section)
			if bodyReader == nil {
				continue
			}
			raw, rErr := io.ReadAll(io.LimitReader(bodyReader, maxMessageBytes))
			if rErr != nil {
				continue
			}
			summary, bodyText, pErr := parseMessageFull(strings.NewReader(string(raw)), box)
			if pErr != nil {
				continue
			}
			summary.Body = bodyText
			out = append(out, summary)
		}
		if err := <-done; err != nil {
			return nil, fmt.Errorf("%w: IMAP FETCH %s: %v", errWaitSearchFailed, box, err)
		}
	}
	if err := ctx.Err(); err != nil {
		if _, ok := findMatchingCode(out, opts); ok {
			return out, nil
		}
		return nil, fmt.Errorf("%w: search interrupted before completion: %v", errWaitSearchFailed, err)
	}
	if !searchedAny && lastErr != nil {
		return nil, fmt.Errorf("%w: IMAP SELECT: %v", errWaitSearchFailed, lastErr)
	}
	return out, nil
}
