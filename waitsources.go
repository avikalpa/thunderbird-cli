package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// waitIOTimeout is the longest silence tolerated from a mail or token server.
// It bounds silence, not the whole search, so a large folder that keeps
// answering is allowed to finish. A variable so tests need not wait it out.
var waitIOTimeout = 15 * time.Second

const (
	waitFetchBatch = 15
	// waitClockSkew widens the arrival-time window for a server whose clock is
	// ahead of or behind this machine's.
	waitClockSkew  = 10 * time.Minute
	waitLocalLimit = 500
)

func imapWaitSource(account sendAccountConfig, opts waitCodeOptions) waitSource {
	return waitSource{name: accountLabel(account), round: func(ctx context.Context, r *waitReporter) {
		imapWaitRound(ctx, account, opts, r)
	}}
}

// imapWaitRound searches each folder of one account once. A folder that fails
// does not stop the others.
func imapWaitRound(ctx context.Context, account sendAccountConfig, opts waitCodeOptions, r *waitReporter) {
	var c *client.Client
	var closeConn func()
	disconnect := func() {
		if closeConn != nil {
			closeConn()
			c, closeConn = nil, nil
		}
	}
	defer disconnect()
	connect := func() (err error) {
		c, closeConn, err = openAccountIMAPIdle(ctx, account, waitIOTimeout)
		return err
	}

	if err := connect(); err != nil {
		r.sourceFailed(err)
		return
	}
	folders, err := waitFolders(c, account, opts.Folder)
	if err != nil {
		r.sourceFailed(fmt.Errorf("list folders: %w", err))
		return
	}
	r.folders(folders)
	for _, box := range folders {
		if ctx.Err() != nil {
			return
		}
		if c == nil {
			if err := connect(); err != nil {
				r.sourceFailed(err)
				return
			}
		}
		if err := searchWaitFolder(c, box, opts, r); err != nil {
			r.folderFailed(box, err)
			// The connection may be gone; give the next folder a fresh one.
			disconnect()
			continue
		}
		r.searched(box)
	}
}

func mailboxHasAttr(m *imap.MailboxInfo, attrs ...string) bool {
	for _, have := range m.Attributes {
		for _, want := range attrs {
			if strings.EqualFold(have, want) {
				return true
			}
		}
	}
	return false
}

// waitFolders returns the folders to search, out of those the server says
// exist: the inbox, the usual spam and all-mail folders of the provider, and
// whatever the server itself marks as junk or all mail. With --folder, only
// that one.
func waitFolders(c *client.Client, account sendAccountConfig, only string) ([]string, error) {
	ch := make(chan *imap.MailboxInfo, 32)
	done := make(chan error, 1)
	go func() { done <- c.List("", "*", ch) }()
	var exist []*imap.MailboxInfo
	for m := range ch {
		if !mailboxHasAttr(m, imap.NoSelectAttr, `\NonExistent`) {
			exist = append(exist, m)
		}
	}
	if err := <-done; err != nil {
		return nil, err
	}

	find := func(want string) *imap.MailboxInfo {
		var loose *imap.MailboxInfo
		for _, m := range exist {
			if m.Name == want {
				return m
			}
			if loose == nil && strings.EqualFold(m.Name, want) {
				loose = m
			}
		}
		return loose
	}
	if only != "" {
		if m := find(only); m != nil {
			return []string{m.Name}, nil
		}
		if strings.EqualFold(only, "INBOX") {
			return []string{"INBOX"}, nil
		}
		return nil, nil
	}

	inbox := "INBOX" // always exists, listed or not
	if m := find(inbox); m != nil {
		inbox = m.Name
	}
	out, all := []string{inbox}, []string(nil)
	add := func(m *imap.MailboxInfo) {
		if strings.EqualFold(m.Name, "INBOX") || slices.Contains(out, m.Name) || slices.Contains(all, m.Name) {
			return
		}
		// All-mail folders are the largest, so they go last.
		if mailboxHasAttr(m, imap.AllAttr) || strings.HasSuffix(m.Name, "/All Mail") {
			all = append(all, m.Name)
			return
		}
		out = append(out, m.Name)
	}
	for _, want := range defaultAuthcheckMailboxes(account) {
		if m := find(want); m != nil {
			add(m)
		}
	}
	for _, m := range exist {
		if mailboxHasAttr(m, imap.JunkAttr, imap.AllAttr) {
			add(m)
		}
	}
	return append(out, all...), nil
}

func waitSearchCriteria(opts waitCodeOptions) *imap.SearchCriteria {
	criteria := imap.NewSearchCriteria()
	if !opts.Since.IsZero() {
		// IMAP SINCE compares calendar dates only; subtract one day for timezone
		// skew and filter precisely on opts.Since afterwards.
		criteria.Since = opts.Since.Add(-24 * time.Hour)
	}
	criteria.Header = textproto.MIMEHeader{}
	if opts.To != "" {
		criteria.Header.Set("To", opts.To)
	}
	if opts.From != "" {
		criteria.Header.Set("From", opts.From)
	}
	return criteria
}

func waitFetch(c *client.Client, seqs []uint32, items []imap.FetchItem, each func(*imap.Message)) error {
	set := new(imap.SeqSet)
	set.AddNum(seqs...)
	ch := make(chan *imap.Message, len(seqs))
	done := make(chan error, 1)
	go func() { done <- c.Fetch(set, items, ch) }()
	for msg := range ch {
		each(msg)
	}
	return <-done
}

// waitArrivedSince drops the messages that arrived before the window, without
// downloading them.
func waitArrivedSince(c *client.Client, seqs []uint32, since time.Time) ([]uint32, error) {
	if since.IsZero() {
		return seqs, nil
	}
	cutoff := since.Add(-waitClockSkew)
	answered, old := map[uint32]bool{}, map[uint32]bool{}
	err := waitFetch(c, seqs, []imap.FetchItem{imap.FetchInternalDate}, func(m *imap.Message) {
		answered[m.SeqNum] = true
		if !m.InternalDate.IsZero() && m.InternalDate.Before(cutoff) {
			old[m.SeqNum] = true
		}
	})
	if err != nil {
		return nil, fmt.Errorf("fetch dates: %w", err)
	}
	var recent []uint32
	for _, seq := range seqs {
		if !answered[seq] {
			return nil, errors.New("fetch dates: the server left out a matching message")
		}
		if !old[seq] {
			recent = append(recent, seq)
		}
	}
	return recent, nil
}

// searchWaitFolder reads every matching message of one folder that is new
// enough, newest first. It returns nil only if all of them were read.
func searchWaitFolder(c *client.Client, box string, opts waitCodeOptions, r *waitReporter) error {
	if _, err := c.Select(box, true); err != nil {
		return fmt.Errorf("select: %w", err)
	}
	seqs, err := c.Search(waitSearchCriteria(opts))
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}
	if len(seqs) == 0 {
		return nil
	}
	if seqs, err = waitArrivedSince(c, seqs, opts.Since); err != nil {
		return err
	}
	slices.Sort(seqs)
	slices.Reverse(seqs)

	section := &imap.BodySectionName{Peek: true}
	items := []imap.FetchItem{imap.FetchInternalDate, section.FetchItem()}
	unread := 0
	for batch := range slices.Chunk(seqs, waitFetchBatch) {
		want := map[uint32]bool{}
		for _, seq := range batch {
			want[seq] = true
		}
		err := waitFetch(c, batch, items, func(msg *imap.Message) {
			if !want[msg.SeqNum] {
				return
			}
			body := msg.GetBody(section)
			if body == nil {
				return
			}
			summary, text, err := parseMessageFull(io.LimitReader(body, maxMessageBytes), box)
			if err != nil {
				return
			}
			summary.Body = text
			if summary.When.IsZero() {
				summary.When = msg.InternalDate
			}
			delete(want, msg.SeqNum)
			r.found(summary)
		})
		if err != nil {
			return fmt.Errorf("fetch: %w", err)
		}
		unread += len(want)
	}
	if unread > 0 {
		return fmt.Errorf("%d recent message(s) could not be read", unread)
	}
	return nil
}

func (a *App) localWaitSource(profile Profile, scope accountScope, opts waitCodeOptions) waitSource {
	return waitSource{name: "local mail store", round: func(ctx context.Context, r *waitReporter) {
		a.localWaitRound(ctx, profile, scope, opts, r)
	}}
}

// localWaitRound brings the index up to date and searches it. A folder counts
// as searched only if the index has read it.
func (a *App) localWaitRound(ctx context.Context, profile Profile, acctScope accountScope, opts waitCodeOptions, r *waitReporter) {
	store, err := openStore()
	if err != nil {
		r.sourceFailed(fmt.Errorf("open store: %w", err))
		return
	}
	defer store.Close()

	boxes, err := a.listMailboxes(profile)
	if err != nil {
		r.sourceFailed(fmt.Errorf("list mailboxes: %w", err))
		return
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
		r.fatal(errors.New("no folders in scope"))
		return
	}
	if !mailClientRunningFn(profile) {
		r.fatal(fmt.Errorf("%w: no running mail client for profile %s; local store cannot receive new mail during wait (use --mode imap for direct server polling)", errWaitStale, profile.Name))
		return
	}

	prefix := fmt.Sprintf("fp|%s|", profile.Name)
	before, err := store.GetMetaPrefix(ctx, prefix)
	if err != nil {
		r.sourceFailed(fmt.Errorf("read fingerprints: %w", err))
		return
	}
	stale, _, err := folderStates(ctx, store, profile, inScope)
	if err != nil {
		r.sourceFailed(fmt.Errorf("read fingerprints: %w", err))
		return
	}
	if len(stale) > 0 {
		if err := a.ingestProfile(ctx, store, profile, ingestOptions{accountEmail: acctScope.MatchedAddress}); err != nil {
			r.sourceFailed(fmt.Errorf("ingest: %w", err))
			return
		}
	}
	after, err := store.GetMetaPrefix(ctx, prefix)
	if err != nil {
		r.sourceFailed(fmt.Errorf("read fingerprints: %w", err))
		return
	}

	// A folder whose bodies are not on disk was not searched, whatever the
	// index says, and one with nothing on disk is not even a mailbox file.
	scan, err := scanOfflineFolders(profile, acctScope)
	if err != nil {
		r.sourceFailed(fmt.Errorf("check message bodies: %w", err))
		return
	}
	bodiless := map[string]headersOnlyFolder{}
	for _, g := range scan.Gaps {
		if !g.Accepted && strings.Contains(strings.ToLower(g.Folder), strings.ToLower(opts.Folder)) {
			bodiless[g.Folder] = g
		}
	}
	// A junk folder the client no longer checks gets no new mail to search.
	unchecked := map[string]junkGap{}
	for _, j := range scan.notCheckedJunk() {
		if _, dup := bodiless[j.Folder]; !dup && !j.Accepted && strings.Contains(strings.ToLower(j.Folder), strings.ToLower(opts.Folder)) {
			unchecked[j.Folder] = j
		}
	}
	names := make([]string, 0, len(inScope)+len(bodiless))
	listed := map[string]bool{}
	for _, b := range inScope {
		names = append(names, b.Name)
		listed[b.Name] = true
	}
	for _, g := range scan.Gaps {
		if _, ok := bodiless[g.Folder]; ok && !listed[g.Folder] {
			names = append(names, g.Folder)
		}
	}
	for _, j := range scan.Junk {
		if _, ok := unchecked[j.Folder]; ok && !listed[j.Folder] {
			names = append(names, j.Folder)
		}
	}
	r.folders(names)
	for name, j := range unchecked {
		r.folderFailed(name, fmt.Errorf("%s; run `tb mail offline`", j))
	}
	for name, g := range bodiless {
		r.folderFailed(name, fmt.Errorf("%s; run `tb mail offline`", g))
	}
	accepted := acceptedUnreadable()
	var indexed []string
	for _, b := range inScope {
		key := fingerprintKey(profile.Name, b.Path)
		stored := after[key]
		fi, err := os.Stat(b.Path)
		switch damage := fingerprintDamage(stored); {
		case bodiless[b.Name].Folder != "" || unchecked[b.Name].Folder != "":
			// Already reported; it must not count as searched.
		case err != nil:
			r.folderFailed(b.Name, err)
		// A folder written to while it was being read is caught next round.
		case stored == "" || (stored == before[key] && !fingerprintCurrent(stored, folderFingerprint(fi.ModTime(), fi.Size()))):
			r.folderFailed(b.Name, errors.New("could not be indexed"))
		case damage.any() && !accepted[filepath.Clean(b.Name)]:
			r.folderFailed(b.Name, fmt.Errorf("about %d message(s) could not be read", damage.Messages))
		default:
			indexed = append(indexed, b.Name)
		}
	}

	hits, err := store.Search(ctx, queryOptions{
		query:          opts.Query,
		sender:         opts.From,
		recipient:      opts.To,
		folderPrefixes: acctScope.RelDirs,
		folderLike:     opts.Folder,
		since:          opts.Since,
		limit:          waitLocalLimit,
		profile:        profile.Name,
	})
	if err != nil {
		r.sourceFailed(fmt.Errorf("search: %w", err))
		return
	}
	hydrateErr := a.hydrateMessages(profile, hits, 4000, true, false)
	for _, hit := range hits {
		r.found(hit)
	}
	switch {
	case hydrateErr != nil:
		r.sourceFailed(fmt.Errorf("read messages: %w", hydrateErr))
	case len(hits) >= waitLocalLimit:
		r.sourceFailed(fmt.Errorf("more than %d messages match; narrow --since or add filters", waitLocalLimit))
	default:
		for _, name := range indexed {
			r.searched(name)
		}
	}
}
