package main

// `tb mail status` says whether local mail is current: for every account and
// folder, what the server holds, what the search index holds, and how many of
// the server's newest messages the index does not have.
//
// It is read-only. Folders are opened with EXAMINE, never SELECT, message
// headers are read with BODY.PEEK so nothing is marked read, no mail client is
// started, and the index is opened for reading only.
//
// What it may claim is narrow on purpose. "current" means every account and
// folder was compared to the end and none of the messages looked at is missing.
// Anything that could not be compared is "not_checked".

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/mail"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Exit codes of `tb mail status`; 0 means current. Behind outranks not checked:
// one missing message is enough to answer that local mail is not current.
const (
	exitStatusBehind     = 1
	exitStatusNotChecked = 2
)

const (
	statusCurrent    = "current"
	statusBehind     = "behind"
	statusNotChecked = "not_checked"
)

const (
	// statusRecentDefault is how many of each folder's newest arrivals are
	// looked for locally. Mail that has arrived since the last download is at
	// the end of its folder, so the end is what answers the question.
	statusRecentDefault = 50
	// statusBatch is small because a slow server says nothing while it gathers
	// headers.
	statusBatch = 100
	// statusGiveUp is how many folders in a row may fail, each after a new
	// connection, before the rest of the account is left unchecked.
	statusGiveUp = 3
	// statusDateReads is how many older messages may be read for their Date
	// before the search for a folder's newest one is narrowed to its last days.
	statusDateReads = 500
)

// statusServerTimeout bounds how long the server may stay silent. A variable
// for tests.
var statusServerTimeout = 60 * time.Second

type statusOptions struct {
	Profile string
	Account string
	Recent  int
	JSON    bool
}

type statusReport struct {
	State   string `json:"state"`
	Profile string `json:"profile,omitempty"`
	// IndexUpdated is when the mail files were last read into the index.
	IndexUpdated string `json:"index_updated,omitempty"`
	// Next is the command that brings a profile that is behind up to date.
	Next string `json:"next,omitempty"`
	// Recent is how many of each folder's newest messages were looked for.
	Recent   int             `json:"recent_window"`
	Error    string          `json:"error,omitempty"`
	Accounts []statusAccount `json:"accounts"`
}

type statusAccount struct {
	Account string `json:"account"`
	Server  string `json:"server,omitempty"`
	State   string `json:"state"`
	// SignIn is "ok", "failed", or "not_attempted" when the server was never
	// reached.
	SignIn  string         `json:"sign_in"`
	Error   string         `json:"error,omitempty"`
	Folders []statusFolder `json:"folders,omitempty"`
}

type statusFolder struct {
	Folder string       `json:"folder"`
	State  string       `json:"state"`
	Server *statusCount `json:"server,omitempty"`
	// Local is what the index files under this folder. It keeps one copy of
	// each Message-ID, so a folder of copies can show fewer than the server
	// without anything being missing.
	Local   *statusCount `json:"local_index,omitempty"`
	Checked int          `json:"recent_checked"`
	Missing int          `json:"recent_missing"`
	// Unmatched messages carry too little in their headers to be looked for.
	Unmatched int `json:"recent_unmatched,omitempty"`
	// FilesChanged: the mail files have changed since they were indexed, so
	// what is missing may already be downloaded.
	FilesChanged bool `json:"files_changed_since_indexed,omitempty"`
	// NewestUnknown is why the server's newest date could not be found. What
	// is missing was still compared.
	NewestUnknown string `json:"server_newest_unknown,omitempty"`
	Error         string `json:"error,omitempty"`
}

type statusCount struct {
	Messages int `json:"messages"`
	// Newest is the latest Date header of the whole folder, not only of the
	// messages looked for.
	Newest string `json:"newest,omitempty"`
}

// statusTarget is one mail account of the profile.
type statusTarget struct {
	label, dir string
	cfg        sendAccountConfig
	// cannot is why this account cannot be checked at all.
	cannot string
}

// statusTargets lists every account that receives mail from a server,
// including those tb cannot check: leaving one out would let the answer read as
// if it covered them.
func statusTargets(profile Profile, want string) ([]statusTarget, error) {
	prefs, err := parsePrefs(filepath.Join(profile.AbsolutePath, "prefs.js"))
	if err != nil {
		return nil, fmt.Errorf("read prefs: %w", err)
	}
	// An error here means there is no IMAP account, which the loop reports.
	configs, _ := quotaAccounts(profile, "")
	want = strings.ToLower(strings.TrimSpace(want))
	var out []statusTarget
	var known []string
	for _, accID := range splitCSV(prefs["mail.accountmanager.accounts"]) {
		serverID := prefs[fmt.Sprintf("mail.account.%s.server", accID)]
		kind := strings.ToLower(prefs[fmt.Sprintf("mail.server.%s.type", serverID)])
		switch kind {
		case "none", "rss", "nntp", "im":
			// Local folders, feeds, news and chat hold no mailbox to fall
			// behind on.
			continue
		}
		if serverID == "" {
			continue
		}
		incoming := buildServerConfig(prefs, "mail.server", serverID)
		var names []string
		for _, id := range splitCSV(prefs[fmt.Sprintf("mail.account.%s.identities", accID)]) {
			if email := strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.useremail", id)]); email != "" {
				names = append(names, email)
			}
		}
		target := statusTarget{dir: accountServerDir(profile, prefs, serverID)}
		switch {
		case len(names) > 0:
			target.label = names[0]
		case incoming.Username != "":
			target.label = incoming.Username
		default:
			target.label = serverID
		}
		known = append(known, target.label)
		if incoming.Username != "" {
			names = append(names, incoming.Username)
		}
		if want != "" && !containsFold(names, want) && !containsFold(names, stripPlusAddress(want)) {
			continue
		}
		switch {
		case kind != "imap":
			if kind == "" {
				kind = "of no recorded type"
			}
			target.cannot = fmt.Sprintf("tb can only compare IMAP accounts with their server; this one is %s", kind)
		case target.dir == "":
			target.cannot = "the profile names no local directory for this account"
		default:
			target.cannot = "the account has no usable server settings"
			for _, cfg := range configs {
				if cfg.Incoming.Hostname == incoming.Hostname && cfg.Incoming.Username == incoming.Username {
					target.cfg, target.cannot = cfg, ""
					break
				}
			}
		}
		out = append(out, target)
	}
	if len(out) == 0 {
		if want != "" {
			return nil, fmt.Errorf("no mail account matches %q; configured: %s", want, strings.Join(known, ", "))
		}
		return nil, errors.New("no mail accounts configured in this profile")
	}
	return out, nil
}

// statusIndex is what the search index holds for one profile.
type statusIndex struct {
	ids          map[string]bool
	folders      map[string]*statusIndexFolder // keyed as Mailbox.Name
	fingerprints map[string]string
}

type statusIndexFolder struct {
	messages int
	newest   int64
	// standIns holds the Date of each message indexed without a Message-ID.
	standIns []int64
}

func (x *statusIndex) add(id, folder string, when int64) {
	id = strings.TrimSpace(id)
	x.ids[id] = true
	f := x.folders[folder]
	if f == nil {
		f = &statusIndexFolder{}
		x.folders[folder] = f
	}
	f.messages++
	f.newest = max(f.newest, when)
	if isSyntheticMessageID(id) && when > 0 {
		f.standIns = append(f.standIns, when)
	}
}

// loadStatusIndex reads the index without opening the store, which would
// create or migrate it.
func loadStatusIndex(ctx context.Context, profile Profile) (*statusIndex, error) {
	x := &statusIndex{ids: map[string]bool{}, folders: map[string]*statusIndexFolder{}, fingerprints: map[string]string{}}
	var err error
	switch backend := selectedStoreBackend(); backend {
	case storeBackendSQLite:
		err = x.readSQLite(ctx, profile, defaultSQLitePath())
	case storeBackendPostgres:
		err = x.readPostgres(ctx, profile, strings.TrimSpace(os.Getenv("TB_PG_DSN")))
	default:
		err = fmt.Errorf("unsupported store backend %q", backend)
	}
	if err != nil {
		return nil, fmt.Errorf("read the search index: %w", err)
	}
	return x, nil
}

func (x *statusIndex) readSQLite(ctx context.Context, profile Profile, path string) error {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("there is none yet at %s; run `tb mail fetch` first", path)
		}
		return err
	}
	location, _, _ := strings.Cut(sqliteDSN(path), "?")
	db, err := sql.Open("sqlite", location+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT message_id, folder, COALESCE(when_ts, 0) FROM tb_messages WHERE profile = ?`, profile.Name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, folder string
		var when int64
		if err := rows.Scan(&id, &folder, &when); err != nil {
			return err
		}
		x.add(id, folder, when)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	meta, err := db.QueryContext(ctx, `SELECT key, val FROM tb_meta`)
	if err != nil {
		return err
	}
	defer meta.Close()
	for meta.Next() {
		var key, val string
		if err := meta.Scan(&key, &val); err != nil {
			return err
		}
		x.fingerprints[key] = val
	}
	return meta.Err()
}

func (x *statusIndex) readPostgres(ctx context.Context, profile Profile, dsn string) error {
	if dsn == "" {
		return errors.New("TB_PG_DSN not set")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	rows, err := pool.Query(ctx, `SELECT message_id, folder, COALESCE(EXTRACT(EPOCH FROM when_ts), 0)::bigint FROM tb_messages WHERE profile = $1`, profile.Name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, folder string
		var when int64
		if err := rows.Scan(&id, &folder, &when); err != nil {
			return err
		}
		x.add(id, folder, when)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	meta, err := pool.Query(ctx, `SELECT key, val FROM tb_meta`)
	if err != nil {
		return err
	}
	defer meta.Close()
	for meta.Next() {
		var key, val string
		if err := meta.Scan(&key, &val); err != nil {
			return err
		}
		x.fingerprints[key] = val
	}
	return meta.Err()
}

// statusLocal is what is held locally for one server folder.
type statusLocal struct {
	messages int
	newest   int64
	changed  bool
}

// localFolders adds up the index rows of one account by server folder, and
// notes the folders whose mail files have changed since they were indexed. It
// also counts, by Date, the account's messages indexed without a Message-ID.
func (x *statusIndex) localFolders(profile Profile, dir string, boxes []Mailbox, folders []*imap.MailboxInfo) (map[string]statusLocal, map[int64]int) {
	out := map[string]statusLocal{}
	standIns := map[int64]int{}
	inAccount := func(name string) (string, bool) {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(profile.AbsolutePath, name)
		}
		return path, pathUnderDir(path, dir)
	}
	serverName := func(name string) (string, bool) {
		path, ok := inAccount(name)
		if !ok {
			return "", false
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return "", false
		}
		remote, _ := matchServerFolder(rel, folders)
		if remote == nil {
			return "", false
		}
		return remote.Name, true
	}
	for name, held := range x.folders {
		if _, ok := inAccount(name); ok {
			for _, when := range held.standIns {
				standIns[when]++
			}
		}
		if remote, ok := serverName(name); ok {
			local := out[remote]
			local.messages += held.messages
			local.newest = max(local.newest, held.newest)
			out[remote] = local
		}
	}
	for _, box := range boxes {
		remote, ok := serverName(box.Name)
		if !ok {
			continue
		}
		info, err := os.Stat(box.Path)
		if err == nil && fingerprintCurrent(x.fingerprints[fingerprintKey(profile.Name, box.Path)], folderFingerprint(info.ModTime(), info.Size())) {
			continue
		}
		// An empty file that was never indexed holds nothing to catch up on.
		if err == nil && info.Size() == 0 {
			continue
		}
		local := out[remote]
		local.changed = true
		out[remote] = local
	}
	return out, standIns
}

// statusMessage is one of a folder's newest messages on the server.
type statusMessage struct {
	// id is the Message-ID header, empty when there is none.
	id string
	// date is the Date header, zero when there is none that can be read.
	date    time.Time
	arrived time.Time
}

// firstRecent is the sequence number at which a folder's last recent arrivals
// begin.
func firstRecent(total uint32, recent int) uint32 {
	if uint64(total) > uint64(recent) {
		return total - uint32(recent) + 1
	}
	return 1
}

// newestOnServer opens a folder read-only and reads the identity of its last
// recent messages, leaving out those already marked deleted.
func newestOnServer(c *client.Client, folder string, recent int) (uint32, []statusMessage, error) {
	total, err := examine(c, folder)
	if err != nil || total == 0 {
		return total, nil, err
	}
	set := new(imap.SeqSet)
	set.AddRange(firstRecent(total, recent), total)
	out, err := readStatusMessages(c, set, int(total-firstRecent(total, recent)+1))
	return total, out, err
}

// readStatusMessages reads the identity of the messages in set, which names
// want of them, a batch at a time.
func readStatusMessages(c *client.Client, set *imap.SeqSet, want int) ([]statusMessage, error) {
	section := &imap.BodySectionName{
		BodyPartName: imap.BodyPartName{Specifier: imap.HeaderSpecifier, Fields: []string{"Message-ID", "Date"}},
		Peek:         true,
	}
	items := []imap.FetchItem{imap.FetchFlags, imap.FetchInternalDate, section.FetchItem()}
	var out []statusMessage
	seen := map[uint32]bool{}
	var readErr error
	for _, batch := range batchSeqSet(set, statusBatch) {
		err := fetchSet(c, batch, items, func(msg *imap.Message) {
			// A server may volunteer flag changes in between; those carry no
			// header.
			header := msg.GetBody(section)
			if header == nil || seen[msg.SeqNum] {
				return
			}
			seen[msg.SeqNum] = true
			raw, err := io.ReadAll(header)
			if err != nil {
				readErr = err
				return
			}
			if containsFold(msg.Flags, imap.DeletedFlag) {
				return
			}
			out = append(out, parseStatusMessage(raw, msg.InternalDate))
		})
		if err != nil {
			return nil, fmt.Errorf("fetch messages %s: %w", batch, err)
		}
	}
	if readErr != nil {
		return nil, readErr
	}
	if len(seen) < want {
		return nil, fmt.Errorf("the server returned headers for %d of %d messages", len(seen), want)
	}
	return out, nil
}

// batchSeqSet splits a set of fixed sequence numbers into sets of at most size
// messages.
func batchSeqSet(set *imap.SeqSet, size uint32) []*imap.SeqSet {
	var out []*imap.SeqSet
	var batch *imap.SeqSet
	room := uint32(0)
	for _, seq := range set.Set {
		for from := seq.Start; from <= seq.Stop; {
			if room == 0 {
				batch, room = new(imap.SeqSet), size
				out = append(out, batch)
			}
			to := min(from+room-1, seq.Stop)
			batch.AddRange(from, to)
			room -= to - from + 1
			from = to + 1
		}
	}
	return out
}

// newestInFolder is the latest Date in the whole of the open folder. The last
// arrivals do not settle it: a message copied or imported into a folder arrives
// last with its old Date, and a newer one then sits further back. So the server
// is asked which messages before them are dated late enough to be newer.
//
// SENTSINCE compares the day as the Date header writes it, without its time
// zone, so the latest instant can be written up to two days before the latest
// day: both searches below allow that much. Sequence numbers hold still here,
// since a server may not report a removal while it answers SEARCH or FETCH.
func newestInFolder(c *client.Client, total uint32, recent int, arrivals []statusMessage) (int64, error) {
	newest := newestDate(arrivals)
	first := firstRecent(total, recent)
	if first == 1 {
		return newest, nil
	}
	const daySeconds = 24 * 60 * 60
	var err error
	since := func(day int) []uint32 {
		if err != nil {
			return nil
		}
		older := new(imap.SeqSet)
		older.AddRange(1, first-1)
		var found []uint32
		found, err = c.Search(&imap.SearchCriteria{
			SeqNum:       older,
			SentSince:    time.Unix(int64(max(day, 0))*daySeconds, 0).UTC(),
			WithoutFlags: []string{imap.DeletedFlag},
		})
		return found
	}
	day := int(newest / daySeconds)
	found := since(day - 2)
	if len(found) > statusDateReads {
		// Far more is dated later than the last arrivals, as after an old
		// batch was copied in. Halve down to the latest day that has any.
		last := int(time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC).Unix() / daySeconds)
		start := max(day-2, 0)
		latest := start + sort.Search(last-start, func(i int) bool { return len(since(start+1+i)) == 0 })
		found = since(latest - 2)
	}
	if err != nil {
		return 0, fmt.Errorf("search by date: %w", err)
	}
	if len(found) == 0 {
		return newest, nil
	}
	set := new(imap.SeqSet)
	set.AddNum(found...)
	older, err := readStatusMessages(c, set, len(found))
	if err != nil {
		return 0, err
	}
	return max(newest, newestDate(older)), nil
}

func parseStatusMessage(raw []byte, arrived time.Time) statusMessage {
	m := statusMessage{arrived: arrived}
	// storeHeaders answers with the Message-ID, or "date:..." without one.
	if _, identity := storeHeaders(bytes.NewReader(raw)); identity != "" && !strings.HasPrefix(identity, "date:") {
		m.id = identity
	}
	if parsed, err := mail.ReadMessage(bytes.NewReader(raw)); err == nil {
		if t, ok := parseDateFlexible(parsed.Header.Get("Date")); ok {
			m.date = t
		}
	}
	return m
}

// newestDate is the latest Date among the messages, taking the arrival time of
// one that has no readable Date.
func newestDate(messages []statusMessage) int64 {
	var newest int64
	for _, m := range messages {
		t := m.date
		if t.IsZero() {
			t = m.arrived
		}
		if !t.IsZero() {
			newest = max(newest, t.Unix())
		}
	}
	return newest
}

// compare looks each message up and counts those the index does not have, and
// those that cannot be looked up.
//
// A Message-ID is looked for in the whole profile: the index keeps one copy of
// each, filed under whichever folder was read last.
func (x *statusIndex) compare(messages []statusMessage, standIns map[int64]int) (missing, unmatched int) {
	used := map[int64]int{}
	for _, m := range messages {
		if m.id != "" {
			if !x.ids[m.id] {
				missing++
			}
			continue
		}
		// Without a Message-ID the index holds a stand-in that the server
		// knows nothing about, so only the Date can tie the two together.
		// No equal Date is no proof of absence, since the two sides may read
		// the header differently: such a message is unmatched, not missing.
		if !m.date.IsZero() {
			if when := m.date.Unix(); used[when] < standIns[when] {
				used[when]++
				continue
			}
		}
		unmatched++
	}
	return missing, unmatched
}

func statusTime(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format(time.RFC3339)
}

// overall folds the states of the parts: any behind is behind, else any not
// checked is not checked. Nothing to fold is not checked either.
func overallStatus(states []string) string {
	out := statusCurrent
	if len(states) == 0 {
		out = statusNotChecked
	}
	for _, s := range states {
		switch s {
		case statusBehind:
			return statusBehind
		case statusNotChecked:
			out = statusNotChecked
		}
	}
	return out
}

type statusSession struct {
	cfg     sendAccountConfig
	client  *client.Client
	cleanup func()
}

func (s *statusSession) open() error {
	c, cleanup, err := openAccountIMAPIdle(context.Background(), s.cfg, statusServerTimeout)
	if err != nil {
		return err
	}
	c.Timeout = quotaCommandTimeout
	// A connection the server dropped is retried, not narrated.
	c.ErrorLog = log.New(io.Discard, "", 0)
	s.client, s.cleanup = c, cleanup
	return nil
}

func (s *statusSession) close() {
	if s.cleanup != nil {
		s.cleanup()
	}
	s.client, s.cleanup = nil, nil
}

// do runs read on the session. When it fails and the connection turns out to
// be gone, which large accounts do in the middle of a run, it signs in again
// and runs read once more.
func (s *statusSession) do(read func(*client.Client) error) error {
	if s.client == nil {
		if err := s.open(); err != nil {
			return err
		}
	}
	err := read(s.client)
	if err == nil || s.client.Noop() == nil {
		return err
	}
	s.close()
	if openErr := s.open(); openErr != nil {
		return fmt.Errorf("%v; signing in again failed: %w", err, openErr)
	}
	if err = read(s.client); err != nil && s.client.Noop() != nil {
		s.close()
	}
	return err
}

func checkStatus(profile Profile, target statusTarget, index *statusIndex, boxes []Mailbox, recent int) statusAccount {
	report := statusAccount{Account: target.label, State: statusNotChecked, SignIn: "not_attempted"}
	if target.cannot != "" {
		report.Error = target.cannot
		return report
	}
	report.Server = fmt.Sprintf("%s:%d", target.cfg.Incoming.Hostname, target.cfg.Incoming.Port)
	session := &statusSession{cfg: target.cfg}
	defer session.close()
	if err := session.open(); err != nil {
		var refused *signInError
		if errors.As(err, &refused) {
			report.SignIn = "failed"
			report.Error = fmt.Sprintf("sign-in failed: %v", err)
		} else {
			report.Error = fmt.Sprintf("cannot reach the server: %v", err)
		}
		return report
	}
	report.SignIn = "ok"

	var listed []*imap.MailboxInfo
	err := session.do(func(c *client.Client) error {
		var err error
		listed, err = listIMAPMailboxes(c)
		return err
	})
	if err != nil {
		report.Error = fmt.Sprintf("list folders: %v", err)
		return report
	}
	var selectable []*imap.MailboxInfo
	for _, box := range listed {
		if !hasAttr(box, attrNoSel) && !hasAttr(box, attrAbsent) {
			selectable = append(selectable, box)
		}
	}
	if len(selectable) == 0 {
		// Every account has an INBOX, so this is not an empty mailbox.
		report.Error = "the server listed no folders"
		return report
	}
	sort.Slice(selectable, func(i, j int) bool { return selectable[i].Name < selectable[j].Name })
	local, standIns := index.localFolders(profile, target.dir, boxes, selectable)

	var states []string
	failures := 0
	for i, box := range selectable {
		if failures >= statusGiveUp {
			report.Error = fmt.Sprintf("gave up after %d folders in a row failed; %d folders were not tried", failures, len(selectable)-i)
			states = append(states, statusNotChecked)
			break
		}
		held := local[box.Name]
		folder := statusFolder{
			Folder:       box.Name,
			State:        statusNotChecked,
			Local:        &statusCount{Messages: held.messages, Newest: statusTime(held.newest)},
			FilesChanged: held.changed,
		}
		var total uint32
		var messages []statusMessage
		var newest int64
		compared := false
		err := session.do(func(c *client.Client) error {
			t, m, err := newestOnServer(c, box.Name, recent)
			if err != nil {
				return err
			}
			total, messages, compared = t, m, true
			newest, err = newestInFolder(c, total, recent, messages)
			return err
		})
		if !compared {
			failures++
			folder.Error = err.Error()
		} else {
			failures = 0
			folder.Server = &statusCount{Messages: int(total), Newest: statusTime(newest)}
			if err != nil {
				folder.Server.Newest = ""
				folder.NewestUnknown = err.Error()
			}
			folder.Checked = len(messages)
			folder.Missing, folder.Unmatched = index.compare(messages, standIns)
			switch {
			case folder.Missing > 0:
				folder.State = statusBehind
			case folder.Unmatched == 0:
				folder.State = statusCurrent
			}
		}
		states = append(states, folder.State)
		report.Folders = append(report.Folders, folder)
	}
	report.State = overallStatus(states)
	return report
}

// mailStatus writes the report and returns the overall state. An error means
// nothing could be compared.
func (a *App) mailStatus(out io.Writer, opts statusOptions) (string, error) {
	if opts.Recent <= 0 {
		return statusNotChecked, errors.New("--recent must be at least 1")
	}
	profile, err := a.resolveProfile(opts.Profile)
	if err != nil {
		return statusNotChecked, err
	}
	targets, err := statusTargets(profile, opts.Account)
	if err != nil {
		return statusNotChecked, err
	}
	index, err := loadStatusIndex(context.Background(), profile)
	if err != nil {
		return statusNotChecked, err
	}
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return statusNotChecked, err
	}

	report := statusReport{Recent: opts.Recent, Profile: profile.Name, IndexUpdated: index.fingerprints["last_scan."+profile.Name]}
	var states []string
	for _, target := range targets {
		account := checkStatus(profile, target, index, boxes, opts.Recent)
		states = append(states, account.State)
		report.Accounts = append(report.Accounts, account)
		// A large profile takes a while, so each account is shown as soon as
		// it is known.
		if !opts.JSON {
			printStatusAccount(out, account)
		}
	}
	report.State = overallStatus(states)
	report.Next = statusNext(report, opts)
	if opts.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return statusNotChecked, err
		}
	} else {
		printStatusSummary(out, report)
	}
	return report.State, nil
}

// statusNext is a fetch when the client already holds what is missing, and a
// fetch with a sync when it may not.
func statusNext(r statusReport, opts statusOptions) string {
	if r.State != statusBehind {
		return ""
	}
	command := "tb mail fetch"
	for _, account := range r.Accounts {
		for _, f := range account.Folders {
			if f.State == statusBehind && !f.FilesChanged {
				command = "tb mail fetch --sync"
			}
		}
	}
	if opts.Profile != "" {
		command += " --profile " + shellWord(opts.Profile)
	}
	if opts.Account != "" && len(r.Accounts) == 1 {
		command += " --account " + shellWord(r.Accounts[0].Account)
	}
	return command
}

func printStatusAccount(out io.Writer, r statusAccount) {
	server := ""
	if r.Server != "" {
		server = "  (" + r.Server + ")"
	}
	fmt.Fprintf(out, "%s%s  %s\n", quotaText(r.Account), server, statusWord(r.State))
	if r.Error != "" {
		fmt.Fprintf(out, "  %s\n", quotaText(r.Error))
	}
	if len(r.Folders) == 0 {
		return
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "  state\tserver\tnewest\tindex\tnewest\tmissing\tfolder")
	day := func(c *statusCount) string {
		if c == nil || c.Newest == "" {
			return "-"
		}
		return c.Newest[:len("2006-01-02")]
	}
	for _, f := range r.Folders {
		count, missing := "-", "-"
		if f.Server != nil {
			count = fmt.Sprint(f.Server.Messages)
			missing = fmt.Sprintf("%d of %d", f.Missing, f.Checked)
		}
		name := quotaText(f.Folder)
		if f.Error != "" {
			name += ": " + quotaText(f.Error)
		}
		if f.Unmatched > 0 {
			name += fmt.Sprintf(" (%d without a Message-ID could not be matched)", f.Unmatched)
		}
		if f.FilesChanged {
			name += " (mail files changed since indexing)"
		}
		if f.NewestUnknown != "" {
			name += " (newest server date unknown: " + quotaText(f.NewestUnknown) + ")"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%d\t%s\t%s\t%s\n", statusWord(f.State), count, day(f.Server), f.Local.Messages, day(f.Local), missing, name)
	}
	_ = w.Flush()
}

func printStatusSummary(out io.Writer, r statusReport) {
	fmt.Fprintf(out, "\nlocal mail: %s (the %d newest messages of each folder were looked for in the index of profile %s, updated %s)\n",
		statusWord(r.State), r.Recent, quotaText(r.Profile), cmp.Or(r.IndexUpdated, "at an unknown time"))
	if r.Next != "" {
		fmt.Fprintf(out, "next: %s\n", r.Next)
	}
}

func statusWord(state string) string {
	return strings.ReplaceAll(state, "_", " ")
}
