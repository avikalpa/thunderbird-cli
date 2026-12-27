package main

// The store guard: downloaded mail must not disappear without anyone being told.
//
// A mail client can delete or truncate the mailbox files it downloaded, for
// example while it rebuilds an account's folder list, and still exit cleanly.
// The server copies survive, but every search then answers from what is left,
// and a gap reads as "no such mail".
//
// So tb keeps a record of the offline mailboxes and their sizes, written before
// the mail client is started, and compares the files with it afterwards. The
// record is kept between runs: a sync that is killed half way, or a client that
// removes files on its own, is still caught by the next sync or search.
//
// A folder that is gone or has shrunk sharply is not yet a loss. Folders are
// deleted, moved and compacted every day. In order:
//
//   - the same bytes now sit under another name: the folder was moved;
//   - its account is no longer configured: the account was removed;
//   - the server no longer lists the folder: it was deleted or renamed;
//   - every message the server holds is still in the file: compaction, or the
//     mail was deleted there too;
//   - a local folder, which has no server copy, still holds every message that
//     was not marked deleted (compaction), or it is Trash or Junk.
//
// Anything else is missing mail, including every case tb cannot check: a server
// it cannot reach, a folder it cannot match to one on the server, or a local
// folder that has no server copy at all.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/utf7"
	"github.com/jackc/pgx/v5"
)

const (
	// A folder has shrunk sharply when it lost more than a quarter of its size
	// and at least this much, or is now empty.
	storeShrinkFloor = 64 << 10
	storeHeadBytes   = 4 << 10
	// storeServerTimeout bounds how long the server may stay silent while a
	// suspect folder is checked.
	storeServerTimeout = 30 * time.Second
	// storeIDBatch is small because a slow server says nothing while it
	// gathers headers, a third of a second for each message on some.
	storeIDBatch = 100
	// storeNotAsked marks a folder noticed by a command that may not use the
	// network. The next one that may settles it.
	storeNotAsked = "the server has not been asked yet"
)

// storeEntry is what the record holds about one mailbox file.
type storeEntry struct {
	// Size is the size last seen while the folder was whole. It is not lowered
	// while mail is missing.
	Size int64  `json:"size"`
	Head string `json:"head,omitempty"`
	// Live counts the messages not marked deleted. It is kept for local folders
	// only, where nothing else can tell compaction from loss. MTime says when to
	// count again: deleting a message rewrites its flags and not the size.
	Live  *int  `json:"live,omitempty"`
	MTime int64 `json:"mtime,omitempty"`
	// Loss is set while mail is missing from the folder.
	Loss *storeLoss `json:"loss,omitempty"`
}

// storeLoss is one folder whose downloaded mail is missing.
type storeLoss struct {
	Folder string    `json:"folder"`
	Was    int64     `json:"recorded_bytes"`
	Now    int64     `json:"bytes_now"`
	Gone   bool      `json:"gone"`
	Since  time.Time `json:"noticed"`
	Detail string    `json:"detail"`
}

func (l storeLoss) String() string {
	state := fmt.Sprintf("has shrunk from %s to %s", byteSize(l.Was), byteSize(l.Now))
	if l.Gone {
		state = fmt.Sprintf("is gone (was %s)", byteSize(l.Was))
	}
	return fmt.Sprintf("%s %s: %s", l.Folder, state, l.Detail)
}

const storeRepairHint = "Let the mail client download the folder again, then run `tb mail sync`. " +
	"If the mail was removed on purpose, run `tb mail store --accept <folder>`."

// storeLossError is what a sync returns when downloaded mail is missing.
type storeLossError struct{ losses []storeLoss }

func (e *storeLossError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "downloaded mail is missing from %d folder(s); searches of this profile are incomplete:", len(e.losses))
	for _, l := range e.losses {
		b.WriteString("\n  " + l.String())
	}
	b.WriteString("\n" + storeRepairHint)
	return b.String()
}

type storeRecord map[string]storeEntry // keyed by folder, as Mailbox.Name

var errStoreRecordDamaged = errors.New("the record of downloaded mailboxes is damaged and was started again")

type storeCheck struct {
	// askServer allows a suspect folder to be checked on the mail server.
	askServer bool
	// recheck asks again about folders already known to be missing mail, which
	// is how a repair is noticed.
	recheck bool
}

func storeRecordKey(profile Profile) string {
	return "store_record|" + filepath.Clean(profile.AbsolutePath)
}

func loadStoreRecord(ctx context.Context, store messageStore, profile Profile) (storeRecord, error) {
	raw, err := store.GetMeta(ctx, storeRecordKey(profile))
	switch {
	case errors.Is(err, sql.ErrNoRows) || errors.Is(err, pgx.ErrNoRows):
		return storeRecord{}, nil // nothing recorded yet
	case err != nil:
		// A busy index is not an empty record: saving over it would forget what
		// is already known to be missing.
		return storeRecord{}, fmt.Errorf("cannot read the record of downloaded mailboxes: %w", err)
	}
	record := storeRecord{}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		return storeRecord{}, fmt.Errorf("%w: %v", errStoreRecordDamaged, err)
	}
	return record, nil
}

func saveStoreRecord(ctx context.Context, store messageStore, profile Profile, record storeRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if old, _ := store.GetMeta(ctx, storeRecordKey(profile)); old == string(raw) {
		return nil
	}
	return store.SetMeta(ctx, storeRecordKey(profile), string(raw))
}

// checkStore compares the mailbox files with the record, brings the record up
// to date and returns it with the folders that are missing mail. earlier holds
// what the caller saw before it did something that could remove mail; it counts
// even when the record could not be saved in between.
func (a *App) checkStore(profile Profile, earlier storeRecord, opts storeCheck) (storeRecord, []storeLoss) {
	ctx := context.Background()
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		log.Printf("warn: cannot check the downloaded mail: %v", err)
		return earlier, nil
	}

	record := storeRecord{}
	save := false
	store, err := openStore()
	if err != nil {
		log.Printf("warn: cannot keep a record of the downloaded mail, so a loss between runs will go unnoticed: %v", err)
	} else {
		defer store.Close()
		record, err = loadStoreRecord(ctx, store, profile)
		save = err == nil || errors.Is(err, errStoreRecordDamaged)
		if err != nil {
			log.Printf("warn: %v", err)
		}
	}
	for folder, was := range earlier {
		if have, ok := record[folder]; !ok || (have.Loss == nil && have.Size < was.Size) {
			record[folder] = was
		}
	}

	judge := storeJudge{profile: profile, askServer: opts.askServer}
	defer judge.close()
	a.compareStore(profile, record, boxes, &judge, opts.recheck)

	if save {
		if err := saveStoreRecord(ctx, store, profile, record); err != nil {
			log.Printf("warn: cannot save the record of the downloaded mail: %v", err)
		}
	}
	return record, record.losses()
}

func (r storeRecord) losses() []storeLoss {
	var out []storeLoss
	for _, e := range r {
		if e.Loss != nil {
			out = append(out, *e.Loss)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Folder < out[j].Folder })
	return out
}

// compareStore updates record in place from the files on disk.
func (a *App) compareStore(profile Profile, record storeRecord, boxes []Mailbox, judge *storeJudge, recheck bool) {
	// Files the record has never seen are where a moved folder turns up.
	fresh := map[string]Mailbox{}
	for _, b := range boxes {
		// nstmp is the scratch file a compaction writes before renaming it.
		if strings.HasPrefix(filepath.Base(b.Name), "nstmp") {
			continue
		}
		if _, known := record[b.Name]; !known {
			fresh[b.Name] = b
		}
	}

	folders := make([]string, 0, len(record))
	for folder := range record {
		folders = append(folders, folder)
	}
	sort.Strings(folders)

	for _, folder := range folders {
		entry := record[folder]
		path := filepath.Join(profile.AbsolutePath, folder)
		now, mtime, gone := int64(0), int64(0), false
		switch info, err := os.Stat(path); {
		case err == nil:
			now, mtime = info.Size(), info.ModTime().UnixNano()
		case os.IsNotExist(err):
			gone = true
		default:
			log.Printf("warn: cannot check %s: %v", folder, err)
			continue
		}

		if entry.Loss == nil {
			sharp := (gone && entry.Size > 0) ||
				(!gone && now == 0 && entry.Size > 0) ||
				(now < entry.Size-entry.Size/4 && entry.Size-now >= storeShrinkFloor)
			if !sharp {
				if gone {
					delete(record, folder) // it never held anything
				} else {
					record[folder] = judge.describe(path, now, mtime, entry)
				}
				continue
			}
		} else if !recheck && !(judge.askServer && entry.Loss.Detail == storeNotAsked) {
			entry.Loss.Now, entry.Loss.Gone = now, gone
			continue
		}

		if gone {
			if to, ok := movedTo(entry, fresh); ok {
				log.Printf("info: %s was moved to %s", folder, to)
				// Recorded now, at the size that matched: the file may be
				// removed before anything looks at the store again.
				b := fresh[to]
				mtime := int64(0)
				if info, err := os.Stat(b.Path); err == nil {
					mtime = info.ModTime().UnixNano()
				}
				record[to] = judge.describe(b.Path, b.Size, mtime, entry)
				delete(record, folder)
				delete(fresh, to)
				continue
			}
		}

		whole, detail := judge.verdict(folder, path, entry, now, gone)
		if whole {
			if gone {
				log.Printf("info: %s: %s", folder, detail)
				delete(record, folder)
			} else {
				if entry.Loss != nil {
					log.Printf("info: %s is whole again: %s", folder, detail)
				}
				record[folder] = judge.describe(path, now, mtime, storeEntry{})
			}
			continue
		}
		since := time.Now().UTC().Truncate(time.Second)
		if entry.Loss != nil {
			since = entry.Loss.Since
		}
		entry.Loss = &storeLoss{Folder: folder, Was: entry.Size, Now: now, Gone: gone, Since: since, Detail: detail}
		record[folder] = entry
	}

	for name, b := range fresh {
		if info, err := os.Stat(b.Path); err == nil {
			record[name] = judge.describe(b.Path, info.Size(), info.ModTime().UnixNano(), storeEntry{})
		}
	}
}

// describe is the record of a folder as it stands. was is its previous entry.
func (j *storeJudge) describe(path string, size, mtime int64, was storeEntry) storeEntry {
	entry := storeEntry{Size: size, Head: mailboxHead(path)}
	if account, err := j.accountFor(path); err != nil || account == nil || account.imap {
		return entry
	}
	entry.MTime = mtime
	if was.Live != nil && was.Size == size && was.MTime == mtime {
		entry.Live = was.Live
	} else if box, err := readMailbox(path); err == nil {
		entry.Live = &box.live
	}
	return entry
}

// mailboxHead identifies a mailbox by its first bytes, so a moved file can be
// recognised under its new name.
func mailboxHead(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, storeHeadBytes))
	if err != nil || len(bytes.TrimSpace(head)) == 0 {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(head))
}

// movedTo looks for a new file holding what entry held: the same beginning, and
// no smaller. A little growth is mail that arrived after the move.
func movedTo(entry storeEntry, fresh map[string]Mailbox) (string, bool) {
	if entry.Head == "" {
		return "", false
	}
	names := make([]string, 0, len(fresh))
	for name := range fresh {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		b := fresh[name]
		if b.Size >= entry.Size && b.Size <= entry.Size+entry.Size/10 && mailboxHead(b.Path) == entry.Head {
			return name, true
		}
	}
	return "", false
}

// storeJudge decides whether a suspect folder is really missing mail. It signs
// in to each account at most once.
type storeJudge struct {
	profile   Profile
	askServer bool
	accounts  []storeAccount
	loaded    bool
	loadErr   error
	sessions  map[string]*storeSession
}

type storeAccount struct {
	dir  string
	imap bool
	cfg  sendAccountConfig
}

type storeSession struct {
	client  *client.Client
	cleanup func()
	folders []*imap.MailboxInfo
	err     error
}

func (j *storeJudge) close() {
	for _, s := range j.sessions {
		if s.cleanup != nil {
			s.cleanup()
		}
	}
}

// verdict reports whether the folder still holds all the mail it should, and
// says how it knows.
func (j *storeJudge) verdict(folder, path string, entry storeEntry, now int64, gone bool) (bool, string) {
	account, err := j.accountFor(path)
	switch {
	case err != nil:
		return false, fmt.Sprintf("the accounts could not be read (%v)", err)
	case account == nil:
		return true, "its account is no longer configured"
	case !account.imap:
		return localVerdict(account.dir, path, entry, now, gone)
	case !j.askServer:
		return false, storeNotAsked
	}

	session := j.session(account)
	if session.err != nil {
		return false, fmt.Sprintf("the server could not be asked (%v)", session.err)
	}
	rel, err := filepath.Rel(account.dir, path)
	if err != nil {
		return false, fmt.Sprintf("it could not be matched to a server folder (%v)", err)
	}
	remote, matches := matchServerFolder(rel, session.folders)
	switch {
	case matches == 0:
		return true, "the server no longer has this folder (deleted or renamed there)"
	case remote == nil:
		return false, "it could not be matched to one server folder"
	case hasAttr(remote, attrNoSel) || hasAttr(remote, attrAbsent):
		return true, "the server folder holds no messages"
	}
	copies, err := copiesOnDisk(account.dir, path, remote, session.folders)
	if err != nil {
		return false, fmt.Sprintf("the file could not be read (%v)", err)
	}
	// Counting a large file can outlast the server's patience, so one failure
	// is worth a fresh connection.
	held, err := examine(session.client, remote.Name)
	if err != nil {
		j.drop(account)
		if session = j.session(account); session.err != nil {
			return false, fmt.Sprintf("the server could not be asked (%v)", session.err)
		}
		if held, err = examine(session.client, remote.Name); err != nil {
			return false, fmt.Sprintf("the server could not be asked (%v)", err)
		}
	}
	// The last few arrivals may not be downloaded yet.
	enough := int(held) - int(held)/50
	most := 0
	for _, box := range copies {
		most = max(most, box.live)
	}
	if most < enough {
		return false, fmt.Sprintf("the server holds %d message(s), disk holds %d", held, most)
	}
	// Enough messages is not the same as the right ones. A downloaded folder
	// keeps mail that was since deleted or moved on the server, usually with no
	// flag to say so, and can hold a message twice.
	ids, err := j.serverMessages(account, remote.Name, held)
	if err != nil {
		return false, fmt.Sprintf("the server could not be asked (%v)", err)
	}
	found := 0
	for _, box := range copies {
		found = max(found, box.holds(ids))
	}
	if found >= enough {
		return true, fmt.Sprintf("disk holds %d of the server's %d message(s)", found, held)
	}
	return false, fmt.Sprintf("the server holds %d message(s), only %d of them are on disk", held, found)
}

// copiesOnDisk reads what the client has of one server folder. It can keep that
// folder in "Sent" or, after rebuilding its list, in "Sent-1", so each of those
// files is read and the best one answers. A suspect file that is gone adds none.
func copiesOnDisk(accountDir, path string, remote *imap.MailboxInfo, folders []*imap.MailboxInfo) ([]mailbox, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	base := numberedName.ReplaceAllString(filepath.Base(path), "")
	var copies []mailbox
	for _, e := range entries {
		if e.IsDir() || numberedName.ReplaceAllString(e.Name(), "") != base {
			continue
		}
		sibling := filepath.Join(filepath.Dir(path), e.Name())
		rel, err := filepath.Rel(accountDir, sibling)
		if err != nil {
			return nil, err
		}
		// "2026-1" may be a folder of its own.
		if same, _ := matchServerFolder(rel, folders); same != remote {
			continue
		}
		box, err := readMailbox(sibling)
		if err != nil {
			return nil, err
		}
		copies = append(copies, box)
	}
	return copies, nil
}

// serverMessages returns the identity of every message in the selected folder,
// as storeHeaders reads it. A batch that fails is asked for once more on a new
// connection.
func (j *storeJudge) serverMessages(account *storeAccount, folder string, total uint32) ([]string, error) {
	ids := make([]string, 0, total)
	for from := uint32(1); from <= total; from += storeIDBatch {
		to := min(from+storeIDBatch-1, total)
		batch, err := fetchIdentities(j.session(account).client, from, to)
		if err != nil {
			j.drop(account)
			session := j.session(account)
			if session.err != nil {
				return nil, session.err
			}
			if _, err := examine(session.client, folder); err != nil {
				return nil, err
			}
			if batch, err = fetchIdentities(session.client, from, to); err != nil {
				return nil, err
			}
		}
		ids = append(ids, batch...)
	}
	return ids, nil
}

func fetchIdentities(c *client.Client, from, to uint32) ([]string, error) {
	section := &imap.BodySectionName{
		BodyPartName: imap.BodyPartName{Specifier: imap.HeaderSpecifier, Fields: []string{"Message-ID", "Date"}},
		Peek:         true,
	}
	var ids []string
	seen := map[uint32]bool{}
	err := fetchRange(c, from, to, []imap.FetchItem{section.FetchItem()}, func(msg *imap.Message) {
		// A server may volunteer flag changes in between; those carry no header.
		if header := msg.GetBody(section); header != nil && !seen[msg.SeqNum] {
			seen[msg.SeqNum] = true
			_, id := storeHeaders(header)
			ids = append(ids, id)
		}
	})
	return ids, err
}

// localVerdict judges a folder that has no server copy.
func localVerdict(accountDir, path string, entry storeEntry, now int64, gone bool) (bool, string) {
	rel, _ := filepath.Rel(accountDir, path)
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		switch strings.TrimSuffix(part, ".sbd") {
		case "Trash", "Junk":
			return true, "emptying Trash or Junk is routine"
		}
	}
	if !gone && entry.Live != nil {
		if box, err := readMailbox(path); err == nil && box.live >= *entry.Live {
			return true, "it holds every message that was not marked deleted"
		}
	}
	if !gone && entry.Live == nil && now >= entry.Size-entry.Size/10 {
		return true, "it is back to its recorded size"
	}
	return false, "it is a local folder, so there is no server copy to compare with"
}

// accountFor returns the configured account whose directory holds path, or nil.
func (j *storeJudge) accountFor(path string) (*storeAccount, error) {
	if !j.loaded {
		j.loaded = true
		j.accounts, j.loadErr = storeAccounts(j.profile)
	}
	if j.loadErr != nil {
		return nil, j.loadErr
	}
	var best *storeAccount
	for i := range j.accounts {
		acc := &j.accounts[i]
		if pathUnderDir(path, acc.dir) && (best == nil || len(acc.dir) > len(best.dir)) {
			best = acc
		}
	}
	return best, nil
}

func storeAccounts(profile Profile) ([]storeAccount, error) {
	prefs, err := parsePrefs(filepath.Join(profile.AbsolutePath, "prefs.js"))
	if err != nil {
		return nil, err
	}
	// A profile with no IMAP account is not an error here.
	configs, _ := quotaAccounts(profile, "")
	var out []storeAccount
	for _, acc := range splitCSV(prefs["mail.accountmanager.accounts"]) {
		server := prefs[fmt.Sprintf("mail.account.%s.server", acc)]
		dir := accountServerDir(profile, prefs, server)
		if dir == "" {
			continue
		}
		account := storeAccount{dir: dir, imap: strings.EqualFold(prefs[fmt.Sprintf("mail.server.%s.type", server)], "imap")}
		if account.imap {
			incoming := buildServerConfig(prefs, "mail.server", server)
			for _, cfg := range configs {
				if cfg.Incoming.Hostname == incoming.Hostname && cfg.Incoming.Username == incoming.Username {
					account.cfg = cfg
					break
				}
			}
		}
		out = append(out, account)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("prefs.js names no account directory")
	}
	return out, nil
}

func (j *storeJudge) drop(account *storeAccount) {
	if s := j.sessions[account.dir]; s != nil && s.cleanup != nil {
		s.cleanup()
	}
	delete(j.sessions, account.dir)
}

func (j *storeJudge) session(account *storeAccount) *storeSession {
	if s, ok := j.sessions[account.dir]; ok {
		return s
	}
	s := &storeSession{}
	if j.sessions == nil {
		j.sessions = map[string]*storeSession{}
	}
	j.sessions[account.dir] = s
	if account.cfg.Incoming.Hostname == "" {
		s.err = fmt.Errorf("the account has no usable server settings")
		return s
	}
	c, cleanup, err := openAccountIMAPIdle(context.Background(), account.cfg, storeServerTimeout)
	if err != nil {
		s.err = err
		return s
	}
	s.client, s.cleanup = c, cleanup
	c.Timeout = storeServerTimeout
	// A connection the server dropped is retried, not narrated.
	c.ErrorLog = log.New(io.Discard, "", 0)
	s.folders, s.err = listIMAPMailboxes(c)
	if s.err == nil && len(s.folders) == 0 {
		// Every account has an INBOX. An empty list must not read as "all
		// these folders were deleted".
		s.err = fmt.Errorf("the server listed no folders")
	}
	return s
}

var (
	hashedName = regexp.MustCompile(`^(.*)[0-9a-f]{8}$`)
	// numberedName is what the client appends when a file name is taken.
	numberedName = regexp.MustCompile(`-[0-9]+$`)
)

// matchServerFolder finds the server folder a mailbox file belongs to. rel is
// the file relative to its account directory ("Work.sbd/Plans"). matches is 0
// only when no server folder could be this file; a nil folder with matches > 0
// means tb cannot tell which one it is.
func matchServerFolder(rel string, folders []*imap.MailboxInfo) (*imap.MailboxInfo, int) {
	local := strings.Split(filepath.ToSlash(rel), "/")
	for i := 0; i < len(local)-1; i++ {
		local[i] = strings.TrimSuffix(local[i], ".sbd")
	}
	// A server may keep every folder under a namespace such as "INBOX." that
	// the client does not show, so the end of the server name is what counts.
	find := func(same func(a, b string) bool) (found []*imap.MailboxInfo, whole []*imap.MailboxInfo) {
		for _, f := range folders {
			remote := []string{f.Name}
			if f.Delimiter != "" {
				remote = strings.Split(f.Name, f.Delimiter)
			}
			if len(remote) < len(local) {
				continue
			}
			tail := remote[len(remote)-len(local):]
			ok := true
			for i := range local {
				if !same(local[i], tail[i]) {
					ok = false
					break
				}
			}
			if ok {
				found = append(found, f)
				if len(remote) == len(local) {
					whole = append(whole, f)
				}
			}
		}
		return found, whole
	}
	for _, same := range []func(a, b string) bool{
		func(a, b string) bool {
			// Some profiles name files in IMAP's own encoding of the name.
			encoded, err := utf7.Encoding.NewEncoder().String(b)
			return a == b || (err == nil && a == encoded) || (strings.EqualFold(a, "INBOX") && strings.EqualFold(b, "INBOX"))
		},
		// The client replaces or drops characters a file name cannot hold.
		func(a, b string) bool { return plainName(a) != "" && plainName(a) == plainName(b) },
		// Or cuts the name there and appends a hash.
		func(a, b string) bool {
			if a == b {
				return true
			}
			m := hashedName.FindStringSubmatch(a)
			return m != nil && strings.HasPrefix(b, m[1]) && needsHash(b)
		},
	} {
		found, whole := find(same)
		switch {
		case len(whole) == 1:
			return whole[0], 1
		case len(found) == 1:
			return found[0], 1
		case len(found) > 1:
			return nil, len(found)
		}
	}
	if name := local[len(local)-1]; numberedName.MatchString(name) {
		// No folder has this name, so it may be "Sent-1" for "Sent".
		return matchServerFolder(filepath.Join(filepath.Dir(rel), numberedName.ReplaceAllString(name, "")), folders)
	}
	return nil, 0
}

// needsHash reports whether the client cannot use name as a file name as it is.
func needsHash(name string) bool {
	return len(name) > 55 || strings.ContainsAny(name, `\/:*?"<>|#`) ||
		strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.HasSuffix(name, "~") || strings.HasSuffix(name, " ")
}

// plainName keeps the letters and digits of a folder name.
func plainName(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
}

// mailbox is what one mailbox file holds, leaving out the messages marked
// deleted and waiting for compaction.
type mailbox struct {
	live int
	ids  map[string]int // messages per identity, as storeHeaders reads it
}

// holds counts how many of the server's messages are in the file.
func (m mailbox) holds(server []string) int {
	used := map[string]int{}
	found, unknown := 0, 0
	for _, id := range server {
		switch {
		case id == "":
			unknown++
		case used[id] < m.ids[id]:
			used[id]++
			found++
		}
	}
	// Some servers hold messages they send no headers for. Those cannot be
	// matched, so a copy that is left over stands for each.
	return found + min(unknown, m.live-found)
}

func readMailbox(path string) (mailbox, error) {
	box := mailbox{ids: map[string]int{}}
	f, err := os.Open(path)
	if err != nil {
		return box, err
	}
	defer f.Close()
	reader, _, err := newMailboxReader(f)
	if err != nil {
		return box, err
	}
	for {
		msg, err := reader.NextMessage()
		if err == io.EOF {
			return box, nil
		}
		if err != nil {
			return box, err
		}
		deleted, id := storeHeaders(msg)
		if _, err := io.Copy(io.Discard, msg); err != nil {
			return box, err
		}
		if !deleted {
			box.live++
			box.ids[id]++
		}
	}
}

// storeLossesFor is what a search has to say: the folders in scope that are
// missing downloaded mail. A folder that disappeared since the last sync is
// checked here; one already known to be missing is reported as recorded.
func (a *App) storeLossesFor(profile Profile, scope accountScope, askServer bool) []storeLoss {
	_, losses := a.checkStore(profile, nil, storeCheck{askServer: askServer})
	if len(scope.Dirs) == 0 {
		return losses
	}
	var out []storeLoss
	for _, l := range losses {
		for _, d := range scope.Dirs {
			if pathUnderDir(filepath.Join(profile.AbsolutePath, l.Folder), d) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// addStoreLosses records missing folders in a coverage block: nothing searched
// over them is verified.
func (c *coverageJSON) addStoreLosses(losses []storeLoss) {
	for _, l := range losses {
		c.Missing = append(c.Missing, l)
		c.Reasons = append(c.Reasons, "the local mail store is incomplete: "+l.String())
	}
}

// storeLossWarnings is the plain-text form for the commands that have no
// coverage block.
func (a *App) storeLossWarnings(profile Profile, scope accountScope) []string {
	var out []string
	for _, l := range a.storeLossesFor(profile, scope, true) {
		out = append(out, "WARNING: the local mail store is incomplete, so this result may be missing mail: "+l.String())
	}
	if len(out) > 0 {
		out = append(out, "WARNING: "+storeRepairHint)
	}
	return out
}

// logStoreLosses is the warning for the commands that list mail.
func (a *App) logStoreLosses(profile Profile, accountEmail string) {
	// An address that names no account is reported by the command itself.
	scope, _ := resolveAccountScope(profile, accountEmail)
	for _, w := range a.storeLossWarnings(profile, scope) {
		log.Print(w)
	}
}

// mailStore implements `tb mail store`: check every folder again, after
// forgetting the ones named in accept.
func (a *App) mailStore(out io.Writer, profileName string, accept []string) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	if len(accept) > 0 {
		store, err := openStore()
		if err != nil {
			return err
		}
		defer store.Close()
		ctx := context.Background()
		record, err := loadStoreRecord(ctx, store, profile)
		if err != nil {
			return err
		}
		for _, folder := range accept {
			if entry, ok := record[folder]; !ok || entry.Loss == nil {
				return fmt.Errorf("%q is not a folder with missing mail; run `tb mail store` for the names", folder)
			}
			// The next check records the folder as it is now.
			delete(record, folder)
		}
		if err := saveStoreRecord(ctx, store, profile, record); err != nil {
			return err
		}
	}
	record, losses := a.checkStore(profile, nil, storeCheck{askServer: true, recheck: true})
	if len(losses) > 0 {
		return &storeLossError{losses}
	}
	fmt.Fprintf(out, "No downloaded mail is known to be missing (%d folder(s) on record).\n", len(record))
	return nil
}

// storeHeaders reads what the guard needs from a message's headers: the
// client's "expunged" flag, and an identity to find the message by. That is the
// Message-ID, or the Date for mail without one, or "" when there is neither.
// Either header may be folded.
func storeHeaders(msg io.Reader) (deleted bool, identity string) {
	lines := bufio.NewScanner(io.LimitReader(msg, mboxBufferSize))
	var id, date string
	var folding *string
	for lines.Scan() {
		line := strings.TrimRight(lines.Text(), "\r")
		if line == "" {
			break
		}
		if line[0] == ' ' || line[0] == '\t' {
			if folding != nil {
				*folding += " " + strings.TrimSpace(line)
			}
			continue
		}
		folding = nil
		name, value, _ := strings.Cut(line, ":")
		switch {
		case name == "X-Mozilla-Status":
			flags, err := strconv.ParseUint(strings.TrimSpace(value), 16, 32)
			deleted = err == nil && flags&0x8 != 0
		case strings.EqualFold(name, "Message-ID") && id == "":
			id, folding = strings.TrimSpace(value), &id
		case strings.EqualFold(name, "Date") && date == "":
			date, folding = strings.TrimSpace(value), &date
		}
	}
	if id = strings.TrimSpace(id); id != "" {
		return deleted, id
	}
	if date = strings.TrimSpace(date); date != "" {
		return deleted, "date:" + date
	}
	return deleted, ""
}
