package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
)

// Everything here runs on an invented profile in a temporary directory, with a
// shell script in place of the mail client and a scripted IMAP server.

const storeAccountDir = "ImapMail/mail.example.test"

type storeFixture struct {
	app     *App
	profile Profile
	server  *quotaFakeIMAP
}

// inventedMailbox returns n messages, each padded to size bytes of body.
func inventedMailbox(name string, n, size int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "From - Mon Mar  2 10:00:00 2026\r\n"+
			"From: Library <desk@library.example>\r\n"+
			"Subject: %s notice %d\r\n"+
			"Message-ID: <%s-%d@library.example>\r\n"+
			"Date: Mon, 02 Mar 2026 10:00:00 +0000\r\n\r\n%s\r\n\r\n",
			name, i, strings.ReplaceAll(name, " ", "-"), i, strings.Repeat("x", size))
	}
	return b.String()
}

func held(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fakeMessage(100, "02-Mar-2026", "desk@library.example", "", 0)
	}
	return out
}

// inventedIDs are the Message-IDs of inventedMailbox(name, n, ...).
func inventedIDs(name string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("<%s-%d@library.example>", strings.ReplaceAll(name, " ", "-"), i)
	}
	return out
}

func newStoreFixture(t *testing.T) storeFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in mail client is a shell script")
	}
	t.Setenv("TB_SQLITE_PATH", filepath.Join(t.TempDir(), "index.db"))
	t.Setenv("DISPLAY", ":99") // never start a display, the client is a script

	server := &quotaFakeIMAP{
		password: "right",
		list: []string{
			`(\HasNoChildren) "/" "INBOX"`,
			`(\HasNoChildren) "/" "Archive"`,
			`(\HasChildren) "/" "Work"`,
			`(\HasNoChildren) "/" "Work/Plans"`,
			`(\HasNoChildren \Trash) "/" "Trash"`,
		},
		boxes: map[string][]string{"INBOX": held(3), "Archive": held(40), "Work": held(0), "Work/Plans": held(2), "Trash": held(0)},
		ids:   map[string][]string{"INBOX": inventedIDs("Inbox", 3), "Archive": inventedIDs("Archive", 40), "Work/Plans": inventedIDs("Plans", 2)},
	}
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	profile, err := app.resolveProfile("test")
	if err != nil {
		t.Fatal(err)
	}
	prefs, err := os.OpenFile(filepath.Join(profile.AbsolutePath, "prefs.js"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(prefs, "user_pref(\"mail.server.server1.directory-rel\", \"[ProfD]%s\");\n", storeAccountDir)
	prefs.Close()

	fx := storeFixture{app: &app, profile: profile, server: server}
	fx.write(t, "INBOX", inventedMailbox("Inbox", 3, 200))
	fx.write(t, "Archive", inventedMailbox("Archive", 40, 4096))
	fx.write(t, "Work.sbd/Plans", inventedMailbox("Plans", 2, 200))

	origRunning, origSync := mailClientRunningFn, querySyncFn
	mailClientRunningFn = func(Profile) bool { return true }
	querySyncFn = func(*App, Profile) error { return nil }
	t.Cleanup(func() { mailClientRunningFn, querySyncFn = origRunning, origSync })
	return fx
}

func (fx storeFixture) path(folder string) string {
	return filepath.Join(fx.profile.AbsolutePath, storeAccountDir, filepath.FromSlash(folder))
}

func (fx storeFixture) write(t *testing.T, folder, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fx.path(folder)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fx.path(folder), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fx storeFixture) remove(t *testing.T, folder string) {
	t.Helper()
	if err := os.Remove(fx.path(folder)); err != nil {
		t.Fatal(err)
	}
}

// client installs a stand-in mail client that runs script in the account
// directory and exits.
func (fx storeFixture) client(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "betterbird")
	body := fmt.Sprintf("#!/bin/sh\ncd '%s' || exit 9\n%s\n", filepath.Join(fx.profile.AbsolutePath, storeAccountDir), script)
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("THUNDERBIRD_BIN", path)
}

func (fx storeFixture) sync(t *testing.T, script string) (lost []string, err error) {
	t.Helper()
	fx.client(t, script)
	err = fx.app.sync("test", syncOptions{Timeout: time.Minute})
	var loss *storeLossError
	if errors.As(err, &loss) {
		for _, l := range loss.losses {
			lost = append(lost, strings.TrimPrefix(l.Folder, storeAccountDir+"/"))
		}
	}
	return lost, err
}

func (fx storeFixture) query(t *testing.T, words string) (resultJSON, error) {
	t.Helper()
	q := queryFixture{app: fx.app, profile: "test"}
	return q.query(t, queryRequest{Query: words})
}

func TestSyncFailsNamingEveryMailboxTheClientDeleted(t *testing.T) {
	fx := newStoreFixture(t)
	original, err := os.ReadFile(fx.path("Archive"))
	if err != nil {
		t.Fatal(err)
	}

	lost, err := fx.sync(t, "rm Archive Work.sbd/Plans")
	if want := []string{"Archive", "Work.sbd/Plans"}; !slices.Equal(lost, want) {
		t.Fatalf("lost = %v (error %v), want %v", lost, err, want)
	}
	for _, part := range []string{"Archive is gone", "the server holds 40 message(s), disk holds 0", "Work.sbd/Plans is gone", "tb mail store --accept"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error does not say %q:\n%v", part, err)
		}
	}

	// A later sync that changes nothing must not forget.
	if lost, err = fx.sync(t, "true"); len(lost) != 2 {
		t.Fatalf("second sync: lost = %v (error %v), want both still reported", lost, err)
	}

	// A search says so too, whether or not it finds something.
	index := queryFixture{app: fx.app, profile: "test"}
	index.ingest(t)
	for _, words := range []string{"Inbox notice", "zeppelin"} {
		res, qErr := fx.query(t, words)
		if res.Coverage.State != coverageUnverified || len(res.Coverage.Missing) != 2 {
			t.Fatalf("%q: coverage %q with %d missing, want unverified with 2", words, res.Coverage.State, len(res.Coverage.Missing))
		}
		if !strings.Contains(strings.Join(res.Coverage.Reasons, "\n"), "the local mail store is incomplete") {
			t.Errorf("%q: reasons = %v", words, res.Coverage.Reasons)
		}
		if words == "zeppelin" && !errors.Is(qErr, errCoverageUnverified) {
			t.Errorf("empty answer over a hole returned %v, want exit 3", qErr)
		}
	}

	// The client downloads them again: the loss closes by itself.
	fx.write(t, "Archive", string(original))
	fx.write(t, "Work.sbd/Plans", inventedMailbox("Plans", 2, 200))
	if lost, err = fx.sync(t, "true"); err != nil {
		t.Fatalf("sync after repair: %v (lost %v)", err, lost)
	}
	index.ingest(t)
	res, qErr := fx.query(t, "Archive notice")
	if qErr != nil || res.Coverage.State != coverageVerified || len(res.Coverage.Missing) != 0 {
		t.Fatalf("after repair: state %q, missing %v, error %v", res.Coverage.State, res.Coverage.Missing, qErr)
	}
}

func TestSyncFailsWhenAMailboxShrinksBelowTheServer(t *testing.T) {
	for name, script := range map[string]string{
		"emptied":   ": > Archive",
		"truncated": "head -c 20000 Archive > t && mv t Archive",
	} {
		t.Run(name, func(t *testing.T) {
			fx := newStoreFixture(t)
			lost, err := fx.sync(t, script)
			if !slices.Equal(lost, []string{"Archive"}) || !strings.Contains(err.Error(), "has shrunk") {
				t.Fatalf("lost = %v, error %v", lost, err)
			}
		})
	}
}

// A downloaded folder keeps mail that has left the server folder, and can hold
// a message twice. Neither may stand in for live mail that a sync cut away,
// however well the number of messages on disk matches the server's.
func TestDeadAndRepeatedCopiesDoNotExcuseALoss(t *testing.T) {
	live := inventedMailbox("Archive", 20, 4096)
	old := inventedMailbox("Old", 20, 4096)
	flagged := strings.ReplaceAll(old, "From: Library", "X-Mozilla-Status: 0009\r\nFrom: Library")
	for name, extra := range map[string]string{
		"deleted, flagged":     flagged,
		"deleted, not flagged": old,
		"repeated":             live,
	} {
		t.Run(name, func(t *testing.T) {
			fx := newStoreFixture(t)
			// The server holds 40 live messages; the sync leaves 20 of them beside
			// 20 other entries.
			fx.write(t, "Archive", inventedMailbox("Archive", 40, 4096)+inventedMailbox("Old", 40, 4096))
			left := filepath.Join(t.TempDir(), "left")
			if err := os.WriteFile(left, []byte(live+extra), 0o600); err != nil {
				t.Fatal(err)
			}
			lost, err := fx.sync(t, fmt.Sprintf("cp '%s' Archive", left))
			if !slices.Equal(lost, []string{"Archive"}) || !strings.Contains(err.Error(), "the server holds 40 message(s)") {
				t.Fatalf("lost = %v, error %v", lost, err)
			}
		})
	}
}

// Real mail folds long headers, some has no Message-ID, and some servers send
// no headers at all for a message they hold. None of these may make a whole
// folder look incomplete.
func TestFoldedAndAbsentHeadersStillMatch(t *testing.T) {
	fx := newStoreFixture(t)
	mail := inventedMailbox("Archive", 4, 4096)
	mail = strings.Replace(mail, "Message-ID: <Archive-0@", "Message-Id:\r\n <Archive-0@", 1)
	mail = strings.Replace(mail, "Message-ID: <Archive-1@library.example>\r\n", "", 1)
	fx.server.boxes["Archive"] = held(4)
	fx.server.ids["Archive"] = []string{
		"<Archive-0@library.example>",
		"Date: Mon, 02 Mar 2026 10:00:00 +0000",
		"", // no headers from the server
		"<Archive-3@library.example>",
	}
	compacted := filepath.Join(t.TempDir(), "compacted")
	if err := os.WriteFile(compacted, []byte(mail), 0o600); err != nil {
		t.Fatal(err)
	}
	if lost, err := fx.sync(t, fmt.Sprintf("cp '%s' Archive", compacted)); err != nil {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

// A message the server will not describe excuses one copy, not the folder.
func TestMessagesWithoutHeadersExcuseOnlyThemselves(t *testing.T) {
	box := mailbox{live: 4, ids: map[string]int{"<a>": 1, "<old>": 3}}
	if found := box.holds([]string{"<a>", "", "<b>", "<c>"}); found != 2 {
		t.Fatalf("found = %d, want 2", found)
	}
}

func TestDroppedConnectionIsRetried(t *testing.T) {
	for drops, lostWant := range map[int]int{1: 0, 2: 1} {
		fx := newStoreFixture(t)
		fx.server.boxes["Archive"] = held(5)
		fx.server.dropFetches = drops
		compacted := filepath.Join(t.TempDir(), "compacted")
		if err := os.WriteFile(compacted, []byte(inventedMailbox("Archive", 5, 4096)), 0o600); err != nil {
			t.Fatal(err)
		}
		lost, err := fx.sync(t, fmt.Sprintf("cp '%s' Archive", compacted))
		if len(lost) != lostWant {
			t.Fatalf("%d drop(s): lost = %v, error %v", drops, lost, err)
		}
		if lostWant == 1 && !strings.Contains(err.Error(), "the server could not be asked") {
			t.Fatalf("error = %v", err)
		}
	}
}

func TestCompactionIsNotALoss(t *testing.T) {
	fx := newStoreFixture(t)
	fx.server.boxes["Archive"] = held(5)
	compacted := filepath.Join(t.TempDir(), "compacted")
	if err := os.WriteFile(compacted, []byte(inventedMailbox("Archive", 5, 4096)), 0o600); err != nil {
		t.Fatal(err)
	}
	if lost, err := fx.sync(t, fmt.Sprintf("cp '%s' Archive", compacted)); err != nil {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

func TestFolderDeletedOnTheServerIsNotALoss(t *testing.T) {
	fx := newStoreFixture(t)
	fx.server.list = slices.DeleteFunc(fx.server.list, func(l string) bool { return strings.Contains(l, `"Work/Plans"`) })
	if lost, err := fx.sync(t, "rm Work.sbd/Plans"); err != nil {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

func TestMovedFolderIsNotALossAndNeedsNoServer(t *testing.T) {
	fx := newStoreFixture(t)
	fx.server.password = "changed" // no sign-in: only the move rule can clear it
	if lost, err := fx.sync(t, "mkdir Trash.sbd && mv Archive Trash.sbd/Archive && mv Work.sbd Projects.sbd"); err != nil {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

// The scan that recognises a move must also record the new name. Otherwise the
// file is unguarded until the next scan, and a sync that removes it right after
// that scan goes unreported. The client renames a folder this way when it
// rebuilds its folder list.
func TestMovedMailboxIsGuardedUnderItsNewName(t *testing.T) {
	rename := func(t *testing.T, fx storeFixture) {
		t.Helper()
		if err := os.Rename(fx.path("Archive"), fx.path("Archive-1")); err != nil {
			t.Fatal(err)
		}
	}
	for name, run := range map[string]func(t *testing.T, fx storeFixture) ([]string, error){
		"noticed before a sync": func(t *testing.T, fx storeFixture) ([]string, error) {
			rename(t, fx)
			return fx.sync(t, "rm Archive-1")
		},
		"noticed during a sync": func(t *testing.T, fx storeFixture) ([]string, error) {
			if lost, err := fx.sync(t, "mv Archive Archive-1"); err != nil {
				t.Fatalf("rename: %v %v", lost, err)
			}
			fx.remove(t, "Archive-1")
			return fx.sync(t, "true")
		},
		"noticed by another command": func(t *testing.T, fx storeFixture) ([]string, error) {
			rename(t, fx)
			fx.app.checkStore(fx.profile, nil, storeCheck{})
			fx.remove(t, "Archive-1")
			return fx.sync(t, "true")
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newStoreFixture(t)
			if lost, err := fx.sync(t, "true"); err != nil {
				t.Fatalf("first sync: %v %v", lost, err)
			}
			lost, err := run(t, fx)
			if !slices.Equal(lost, []string{"Archive-1"}) || !strings.Contains(err.Error(), "the server holds 40 message(s)") {
				t.Fatalf("lost = %v, error %v", lost, err)
			}
		})
	}
}

// A local folder has no server copy, so what the record knows about it has to
// move with it.
func TestMovedLocalFolderKeepsItsMessageCount(t *testing.T) {
	fx := newStoreFixture(t)
	prefs := filepath.Join(fx.profile.AbsolutePath, "prefs.js")
	raw, err := os.ReadFile(prefs)
	if err != nil {
		t.Fatal(err)
	}
	local := strings.ReplaceAll(string(raw), `"imap"`, `"none"`)
	if local == string(raw) {
		t.Fatal("the fixture's account type was not changed")
	}
	if err := os.WriteFile(prefs, []byte(local), 0o600); err != nil {
		t.Fatal(err)
	}
	record, _ := fx.app.checkStore(fx.profile, nil, storeCheck{})
	was := record[storeAccountDir+"/Archive"]
	if was.Live == nil || *was.Live != 40 {
		t.Fatalf("before the move: %+v", was)
	}
	if err := os.Rename(fx.path("Archive"), fx.path("Kept")); err != nil {
		t.Fatal(err)
	}
	record, losses := fx.app.checkStore(fx.profile, nil, storeCheck{})
	now := record[storeAccountDir+"/Kept"]
	if len(losses) != 0 || now.Live == nil || *now.Live != 40 || now.Size != was.Size || now.Head != was.Head {
		t.Fatalf("after the move: %+v, losses %v", now, losses)
	}
}

func TestUnreachableServerDoesNotExcuseAMissingMailbox(t *testing.T) {
	fx := newStoreFixture(t)
	fx.server.password = "changed"
	lost, err := fx.sync(t, "rm Archive")
	if !slices.Equal(lost, []string{"Archive"}) || !strings.Contains(err.Error(), "the server could not be asked") {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
	// The next sync that reaches the server settles it.
	fx.server.password = "right"
	fx.server.list = slices.DeleteFunc(fx.server.list, func(l string) bool { return strings.Contains(l, `"Archive"`) })
	if lost, err := fx.sync(t, "true"); err != nil {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

func TestSmallShrinkIsNotALoss(t *testing.T) {
	fx := newStoreFixture(t)
	fx.server.password = "changed"
	// Under a quarter of Archive, and a small folder losing under 64 KiB.
	dir := t.TempDir()
	a, i := filepath.Join(dir, "a"), filepath.Join(dir, "i")
	for path, content := range map[string]string{a: inventedMailbox("Archive", 33, 4096), i: inventedMailbox("Inbox", 2, 200)} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if lost, err := fx.sync(t, fmt.Sprintf("cp '%s' Archive && cp '%s' INBOX", a, i)); err != nil {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

func TestSearchNoticesMailRemovedBetweenSyncs(t *testing.T) {
	fx := newStoreFixture(t)
	if lost, err := fx.sync(t, "true"); err != nil {
		t.Fatalf("first sync: %v %v", lost, err)
	}
	index := queryFixture{app: fx.app, profile: "test"}
	index.ingest(t)
	// A running client removes a folder on its own.
	fx.remove(t, "Archive")

	res, qErr := fx.query(t, "zeppelin")
	if !errors.Is(qErr, errCoverageUnverified) || len(res.Coverage.Missing) != 1 || !res.Coverage.Missing[0].Gone {
		t.Fatalf("missing = %+v, error %v", res.Coverage.Missing, qErr)
	}
	// The plain-text commands warn as well: tb search from the index and from
	// the mail files, and the lists.
	search := func() error {
		return fx.app.search("notice", "test", "", "", 10, true, time.Time{}, time.Time{}, false, false, false)
	}
	warns := func(name string, run func() error) {
		t.Helper()
		out := captureLog(t, func() {
			captureStdout(t, func() {
				if err := run(); err != nil {
					t.Error(err)
				}
			})
		})
		if !strings.Contains(out, "WARNING: the local mail store is incomplete") || !strings.Contains(out, "Archive is gone") {
			t.Errorf("%s did not warn:\n%s", name, out)
		}
	}
	warns("search", search)
	warns("recent", func() error { return fx.app.recent("", "test", "", 5, "", true, false) })
	warns("unified", func() error { return fx.app.unifiedInbox("test", "", 5, "", true, false, false, nil, nil) })
	t.Setenv("TB_SQLITE_PATH", filepath.Join(t.TempDir(), "fresh.db"))
	fx.app.checkStore(fx.profile, storeRecord{storeAccountDir + "/Archive": {Size: 1000}}, storeCheck{askServer: true})
	warns("search from the mail files", search)
}

// A sync that is killed while the client runs never reaches its second look.
// The record written before the client started is what catches the next one.
func TestRecordSurvivesAnInterruptedSync(t *testing.T) {
	fx := newStoreFixture(t)
	fx.app.checkStore(fx.profile, nil, storeCheck{}) // the first half of a sync
	fx.remove(t, "Archive")
	if lost, err := fx.sync(t, "true"); !slices.Equal(lost, []string{"Archive"}) {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

func TestFailingClientStillReportsWhatItDeleted(t *testing.T) {
	fx := newStoreFixture(t)
	lost, err := fx.sync(t, "rm Archive; exit 3")
	if len(lost) != 1 || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

// --sync on a read command still has fresh mail to show, so it warns and goes on.
func TestReadCommandSyncWarnsAndContinues(t *testing.T) {
	fx := newStoreFixture(t)
	fx.client(t, "rm Archive")
	var err error
	out := captureLog(t, func() { err = fx.app.syncProfile(fx.profile) })
	if err != nil || !strings.Contains(out, "Archive is gone") {
		t.Fatalf("error %v, log:\n%s", err, out)
	}
}

func TestAcceptStopsReportingOneFolder(t *testing.T) {
	fx := newStoreFixture(t)
	if _, err := fx.sync(t, "rm Archive Work.sbd/Plans"); err == nil {
		t.Fatal("expected a loss")
	}
	if err := fx.app.mailStore(io.Discard, "test", []string{"Archive"}); err == nil {
		t.Fatal("a short name must be refused, not silently ignored")
	}
	err := fx.app.mailStore(io.Discard, "test", []string{storeAccountDir + "/Archive"})
	var loss *storeLossError
	if !errors.As(err, &loss) || len(loss.losses) != 1 || !strings.HasSuffix(loss.losses[0].Folder, "Plans") {
		t.Fatalf("after accepting one folder: %v", err)
	}
	if err := fx.app.mailStore(io.Discard, "test", []string{storeAccountDir + "/Work.sbd/Plans"}); err != nil {
		t.Fatal(err)
	}
}

func TestRemovedAccountIsNotALoss(t *testing.T) {
	fx := newStoreFixture(t)
	fx.app.checkStore(fx.profile, nil, storeCheck{})
	other := "user_pref(\"mail.accountmanager.accounts\", \"account9\");\n" +
		"user_pref(\"mail.account.account9.server\", \"server9\");\n" +
		"user_pref(\"mail.server.server9.type\", \"none\");\n" +
		"user_pref(\"mail.server.server9.directory-rel\", \"[ProfD]Mail/Local Folders\");\n"
	if err := os.WriteFile(filepath.Join(fx.profile.AbsolutePath, "prefs.js"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(fx.profile.AbsolutePath, storeAccountDir)); err != nil {
		t.Fatal(err)
	}
	if _, losses := fx.app.checkStore(fx.profile, nil, storeCheck{askServer: true}); len(losses) != 0 {
		t.Fatalf("losses = %v", losses)
	}
}

func TestMatchServerFolder(t *testing.T) {
	t.Parallel()
	box := func(delim string, names ...string) (out []*imap.MailboxInfo) {
		for _, n := range names {
			out = append(out, &imap.MailboxInfo{Name: n, Delimiter: delim})
		}
		return out
	}
	long := "Minutes of the allotment committee and its two subcommittees"
	for _, tc := range []struct {
		name, rel string
		folders   []*imap.MailboxInfo
		want      string
		matches   int
	}{
		{"nested", "Work.sbd/Plans", box("/", "Work", "Work/Plans"), "Work/Plans", 1},
		{"inbox case", "Inbox", box("/", "INBOX"), "INBOX", 1},
		{"namespace", "Sent", box(".", "INBOX", "INBOX.Sent"), "INBOX.Sent", 1},
		{"whole name wins", "Sent", box("/", "Sent", "Old/Sent"), "Sent", 1},
		{"character a file cannot hold", "Q_A", box("/", "Q?A"), "Q?A", 1},
		{"second file", "[Gmail].sbd/Sent Mail-1", box("/", "[Gmail]/Sent Mail"), "[Gmail]/Sent Mail", 1},
		{"a name that ends in a number", "2026-1", box("/", "2026", "2026-1"), "2026-1", 1},
		{"encoded on disk", "Caf&AOk-", box("/", "Café"), "Café", 1},
		{"hashed", "Re1a2b3c4d", box("/", "Re: fees"), "Re: fees", 1},
		{"long name hashed", long[:47] + "0f9e8d7c", box("/", long), long, 1},
		{"two candidates", "Sent", box("/", "Home/Sent", "Old/Sent"), "", 2},
		{"gone", "Receipts", box("/", "INBOX", "Archive"), "", 0},
		{"same leaf, other parent", "Old.sbd/2020", box("/", "Projects/2020"), "", 0},
	} {
		got, matches := matchServerFolder(tc.rel, tc.folders)
		name := ""
		if got != nil {
			name = got.Name
		}
		if name != tc.want || matches != tc.matches {
			t.Errorf("%s: matchServerFolder(%q) = %q, %d; want %q, %d", tc.name, tc.rel, name, matches, tc.want, tc.matches)
		}
	}
}

// A local folder has no server to ask. Compaction drops only what was marked
// deleted; anything else that disappears is missing.
func TestLocalFolderCompactionIsNotALoss(t *testing.T) {
	fx := newStoreFixture(t)
	local := "user_pref(\"mail.accountmanager.accounts\", \"account9\");\n" +
		"user_pref(\"mail.account.account9.server\", \"server9\");\n" +
		"user_pref(\"mail.server.server9.type\", \"none\");\n" +
		"user_pref(\"mail.server.server9.directory-rel\", \"[ProfD]" + storeAccountDir + "\");\n"
	if err := os.WriteFile(filepath.Join(fx.profile.AbsolutePath, "prefs.js"), []byte(local), 0o600); err != nil {
		t.Fatal(err)
	}
	kept := inventedMailbox("Kept", 2, 200)
	dead := strings.ReplaceAll(inventedMailbox("Dead", 3, 40<<10), "From: Library", "X-Mozilla-Status: 0009\r\nFrom: Library")
	fx.write(t, "Archive", kept+dead)
	fx.write(t, "Trash", inventedMailbox("Trash", 3, 40<<10))
	check := func() []storeLoss {
		_, losses := fx.app.checkStore(fx.profile, nil, storeCheck{askServer: true})
		return losses
	}
	check()

	fx.write(t, "Archive", kept) // compacted
	fx.write(t, "Trash", "")     // emptied
	if losses := check(); len(losses) != 0 {
		t.Fatalf("losses = %v", losses)
	}
	fx.write(t, "Archive", inventedMailbox("Kept", 1, 200))
	fx.write(t, "Inbox-large", inventedMailbox("Large", 3, 40<<10))
	check()
	fx.write(t, "Inbox-large", inventedMailbox("Large", 1, 200))
	losses := check()
	if len(losses) != 1 || !strings.HasSuffix(losses[0].Folder, "Inbox-large") {
		t.Fatalf("losses = %v", losses)
	}
}

// The scratch file of a compaction comes and goes; it is never a folder.
func TestCompactionScratchFileIsIgnored(t *testing.T) {
	fx := newStoreFixture(t)
	fx.server.password = "changed"
	fx.write(t, "nstmp", inventedMailbox("Scratch", 3, 200))
	if lost, err := fx.sync(t, "rm nstmp"); err != nil {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

// An index that cannot be read must not be taken for an empty record.
func TestUnreadableRecordIsNotOverwritten(t *testing.T) {
	fx := newStoreFixture(t)
	store, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := loadStoreRecord(ctx, store, fx.profile); err == nil {
		t.Fatal("a failed read returned an empty record")
	}
	if record, err := loadStoreRecord(t.Context(), store, fx.profile); err != nil || len(record) != 0 {
		t.Fatalf("nothing recorded yet: %v, %v", record, err)
	}
}

// A client that has rebuilt its folder list keeps live mail in "Archive-1".
// Losing that file must not read as "the server has no such folder".
func TestNumberedMailboxIsCheckedAgainstItsServerFolder(t *testing.T) {
	fx := newStoreFixture(t)
	fx.write(t, "Archive-1", inventedMailbox("Archive", 40, 4096))
	fx.remove(t, "Archive")
	lost, err := fx.sync(t, "rm Archive-1")
	if !slices.Equal(lost, []string{"Archive-1"}) || !strings.Contains(err.Error(), "the server holds 40 message(s), disk holds 0") {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
	// The client fetches it again under the plain name: nothing is missing.
	fx.write(t, "Archive", inventedMailbox("Archive", 40, 4096))
	if lost, err := fx.sync(t, "true"); err != nil {
		t.Fatalf("lost = %v, error %v", lost, err)
	}
}

// --no-refresh keeps a search off the network. What it could not check is
// settled by the next search that may, without waiting for a sync.
func TestOfflineSearchLeavesTheVerdictForLater(t *testing.T) {
	fx := newStoreFixture(t)
	index := queryFixture{app: fx.app, profile: "test"}
	fx.app.checkStore(fx.profile, nil, storeCheck{})
	index.ingest(t)
	fx.server.boxes["Archive"] = held(5)
	fx.write(t, "Archive", inventedMailbox("Archive", 5, 4096))

	res, _ := index.query(t, queryRequest{Query: "Archive notice", NoRefresh: true})
	if len(res.Coverage.Missing) != 1 || res.Coverage.Missing[0].Detail != storeNotAsked {
		t.Fatalf("offline: missing = %+v", res.Coverage.Missing)
	}
	res, err := index.query(t, queryRequest{Query: "Archive notice"})
	if err != nil || len(res.Coverage.Missing) != 0 {
		t.Fatalf("online: missing = %+v, error %v", res.Coverage.Missing, err)
	}
}
