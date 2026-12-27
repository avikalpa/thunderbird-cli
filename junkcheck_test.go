package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	junkHealthy   = folderFlagMail | folderFlagJunk | folderFlagCheckNew | folderFlagKeptOnDisk
	junkUnchecked = folderFlagMail | folderFlagJunk | folderFlagKeptOnDisk
	junkAccount   = "ImapMail/imap.example.test/"
)

// junkProfile builds one IMAP account folder by folder.
type junkProfile struct {
	t     *testing.T
	dir   string
	cache map[string]cachedFolder
}

func newJunkProfile(t *testing.T, extraPrefs string) *junkProfile {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "p")
	if err := os.MkdirAll(filepath.Join(dir, junkAccount), 0o755); err != nil {
		t.Fatal(err)
	}
	prefs := `user_pref("mail.accountmanager.accounts", "account1");
user_pref("mail.account.account1.server", "server1");
user_pref("mail.server.server1.type", "imap");
user_pref("mail.server.server1.directory-rel", "[ProfD]ImapMail/imap.example.test");
` + extraPrefs
	if err := os.WriteFile(filepath.Join(dir, "prefs.js"), []byte(prefs), 0o644); err != nil {
		t.Fatal(err)
	}
	return &junkProfile{t: t, dir: dir, cache: map[string]cachedFolder{}}
}

// folder writes a summary, a mailbox unless mbox is "-", and a cache record
// unless flags is negative.
func (p *junkProfile) folder(name string, flags, listed int, mbox string) string {
	p.t.Helper()
	box := filepath.Join(p.dir, junkAccount, filepath.FromSlash(name))
	writeSummary(p.t, box, listed)
	if mbox != "-" {
		if err := os.WriteFile(box, []byte(mbox), 0o644); err != nil {
			p.t.Fatal(err)
		}
	}
	if flags >= 0 {
		p.cache[junkAccount+name] = cachedFolder{Flags: flags, TotalMsgs: listed, ServerTotal: listed}
		writeFolderCache(p.t, p.dir, p.cache)
	}
	return box
}

func (p *junkProfile) scan(client *clientFolders) offlineScan {
	p.t.Helper()
	scan, err := scanFolders(Profile{Name: "p", AbsolutePath: p.dir}, accountScope{}, client)
	if err != nil {
		p.t.Fatal(err)
	}
	return scan
}

const inventedMail = "From - x\nSubject: s\n\nb\n\n"

func TestScanReportsJunkFoldersMissingSettings(t *testing.T) {
	p := newJunkProfile(t, "")
	plain := folderFlagMail
	p.folder("Junk", junkHealthy, 1, inventedMail)
	p.folder("Spam", junkUnchecked, 0, "")
	p.folder("Bulk", folderFlagMail|folderFlagJunk, 0, "-")
	p.folder("Junk Mail", folderFlagMail|folderFlagCheckNew, 0, "") // by name only
	p.folder("Archive", folderFlagMail|folderFlagKeptOnDisk, 0, "")
	p.folder("Old.sbd/Spam", -1, 0, "")
	// A junk folder turned into a saved search, with and without a replacement.
	p.folder("Rebuilt.sbd/Spam", junkHealthy|folderFlagVirtual, 1, inventedMail)
	p.folder("Rebuilt.sbd/Spam-1", junkHealthy, 0, "-")
	p.folder("Alone.sbd/Spam", junkHealthy|folderFlagVirtual, 1, inventedMail)
	// Somebody's own saved search of that name is not a junk folder.
	p.folder("Searches.sbd/Junk", plain|folderFlagVirtual, 4, "-")

	a := junkAccount
	want := []junkGap{
		{Folder: a + "Alone.sbd/Spam", SavedSearch: true},
		{Folder: a + "Bulk", Lacks: []string{lacksCheckNew, lacksOffline}},
		{Folder: a + "Junk Mail", Lacks: []string{lacksOffline}},
		{Folder: a + "Old.sbd/Spam", SettingsUnknown: true},
		{Folder: a + "Spam", Lacks: []string{lacksCheckNew}},
	}
	scan := p.scan(nil)
	if !reflect.DeepEqual(scan.Junk, want) {
		t.Fatalf("got  %+v\nwant %+v", scan.Junk, want)
	}
	var notChecked []string
	for _, j := range scan.notCheckedJunk() {
		notChecked = append(notChecked, strings.TrimPrefix(j.Folder, a))
	}
	if !reflect.DeepEqual(notChecked, []string{"Alone.sbd/Spam", "Bulk", "Spam"}) {
		t.Fatalf("not checked: %v", notChecked)
	}
}

// "Check all folders" covers a folder that only has a junk name, never one the
// client itself regards as junk.
func TestCheckAllFoldersDoesNotCoverJunk(t *testing.T) {
	p := newJunkProfile(t, `user_pref("mail.server.default.check_all_folders_for_new", true);`+"\n")
	p.folder("Spam", folderFlagMail|folderFlagKeptOnDisk, 0, "")
	p.folder("Junk", junkUnchecked, 0, "")
	got := p.scan(nil).Junk
	if len(got) != 1 || got[0].Folder != junkAccount+"Junk" {
		t.Fatalf("%+v", got)
	}
}

// An index file with no mailbox looks the same on disk whether it is left over
// or its mail was never downloaded. Only the client's own list settles it.
func TestLeftoverIndexFiles(t *testing.T) {
	p := newJunkProfile(t, "")
	inbox := p.folder("INBOX-1", testInboxFlags, 1, inventedMail)
	p.folder("INBOX", testInboxFlags, 7, "-")
	sent := p.folder("Sent", testInboxFlags, 5, "-")
	p.folder("Spam", junkUnchecked, 0, "-")
	spam := p.folder("Spam-1", junkHealthy, 0, "")
	a := junkAccount

	// Not asked: still gaps, with the folder they may be left over from.
	scan := p.scan(nil)
	want := []headersOnlyFolder{
		{Folder: a + "INBOX", Messages: 7, Problem: problemNoBodies, MarkedOffline: true, MayBeLeftoverOf: a + "INBOX-1"},
		{Folder: a + "Sent", Messages: 5, Problem: problemNoBodies, MarkedOffline: true},
	}
	if !reflect.DeepEqual(scan.Gaps, want) || scan.Unlisted != nil {
		t.Fatalf("gaps = %+v unlisted = %v", scan.Gaps, scan.Unlisted)
	}
	if len(scan.Junk) != 1 || scan.Junk[0].MayBeLeftoverOf != a+"Spam-1" {
		t.Fatalf("junk = %+v", scan.Junk)
	}

	// Asked: what the client lists is real, the rest is left over.
	client := &clientFolders{
		accounts: []string{filepath.Join(p.dir, junkAccount)},
		flags: map[string]int64{
			canonicalPath(inbox): int64(testInboxFlags),
			canonicalPath(sent):  int64(testInboxFlags),
			canonicalPath(spam):  int64(junkHealthy),
		},
	}
	scan = p.scan(client)
	if !reflect.DeepEqual(scan.Unlisted, []string{a + "INBOX", a + "Spam"}) {
		t.Fatalf("unlisted = %v", scan.Unlisted)
	}
	if len(scan.Gaps) != 1 || scan.Gaps[0].Folder != a+"Sent" || len(scan.Junk) != 0 {
		t.Fatalf("gaps = %+v junk = %+v", scan.Gaps, scan.Junk)
	}

	// The client's flags outrank the folder cache.
	client.flags[canonicalPath(spam)] = int64(junkUnchecked)
	if got := p.scan(client).Junk; len(got) != 1 || got[0].Folder != a+"Spam-1" {
		t.Fatalf("junk by the client's flags = %+v", got)
	}

	// A client that lists nothing for the account settles nothing.
	client.flags = map[string]int64{}
	if scan = p.scan(client); scan.Unlisted != nil || len(scan.Gaps) != 2 {
		t.Fatalf("empty list: %+v", scan)
	}
}

// withUncheckedJunk gives the first account a downloaded junk folder that the
// client no longer checks.
func (fx queryFixture) withUncheckedJunk(t *testing.T) {
	t.Helper()
	dir := filepath.Join(fx.app.Root, fx.profile)
	writeSummary(t, filepath.Join(dir, junkFolder), 0)
	if err := os.WriteFile(filepath.Join(dir, junkFolder), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFolderCache(t, dir, map[string]cachedFolder{junkFolder: {Flags: junkUnchecked}})
}

func TestSearchesReportJunkNotChecked(t *testing.T) {
	fx := newQueryFixture(t)
	mailClientRunningFn = func(Profile) bool { return true }
	fx.withUncheckedJunk(t)
	fx.ingest(t)
	req := queryRequest{Query: "zebra"}

	res, err := fx.query(t, req)
	if !errors.Is(err, errCoverageUnverified) || res.Coverage.State != coverageUnverified {
		t.Fatalf("an unchecked junk folder must not give no_match: %+v %v", res.Coverage, err)
	}
	want := []junkGap{{Folder: junkFolder, Lacks: []string{lacksCheckNew}}}
	if !reflect.DeepEqual(res.Coverage.JunkNotChecked, want) || res.Coverage.Next != "tb mail offline --profile watch-profile" {
		t.Fatalf("coverage = %+v", res.Coverage)
	}

	out := captureStdout(t, func() {
		if err := fx.app.searchWithRecipient("zebra", fx.profile, "", "", "", 5, false, time.Time{}, time.Time{}, false, false, false); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "not checked for new mail") || !strings.Contains(out, "in the mail tb could read.") {
		t.Fatalf("plain search: %s", out)
	}

	t.Setenv("TB_ACCEPT_HEADERS_ONLY", junkFolder)
	res, err = fx.query(t, req)
	if err != nil || res.Coverage.State != coveragePartial {
		t.Fatalf("accepted: %+v %v", res.Coverage, err)
	}
}

func TestWaitCodeLocalStoreNamesUncheckedJunk(t *testing.T) {
	t.Setenv("TB_SQLITE_PATH", filepath.Join(t.TempDir(), "index.db"))
	t.Setenv("THUNDERBIRD_HOME", fakeHome(t, 1))
	app := newApp()
	profile := filepath.Join(app.Root, "test.default")
	account := filepath.Join(profile, "ImapMail", "server1")
	for _, name := range []string{"INBOX", "Junk"} {
		if err := os.WriteFile(filepath.Join(account, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSummary(t, filepath.Join(account, "Junk"), 0)
	writeFolderCache(t, profile, map[string]cachedFolder{"ImapMail/server1/Junk": {Flags: junkUnchecked}})
	orig := mailClientRunningFn
	mailClientRunningFn = func(Profile) bool { return true }
	t.Cleanup(func() { mailClientRunningFn = orig })

	_, err := app.waitCode(context.Background(), waitCodeOptions{
		Mode: "local", From: "acme.example.test", Since: time.Now().Add(-5 * time.Minute),
		Timeout: 3 * time.Second, Interval: 50 * time.Millisecond,
	})
	if !errors.Is(err, errWaitSearchFailed) || !strings.Contains(err.Error(), "not checked for new mail") {
		t.Fatalf("an unchecked junk folder was not covered, got %v", err)
	}
}

func TestOfflineVerbJunkAndClientList(t *testing.T) {
	fx := newQueryFixture(t)
	fx.withUncheckedJunk(t)
	dir := filepath.Join(fx.app.Root, fx.profile)
	writeSummary(t, filepath.Join(dir, junkFolder+"-1"), 0) // left over, no mailbox
	account := filepath.Join(dir, "ImapMail", "mail.example-1.test")
	junk := filepath.Join(dir, junkFolder)
	cacheBefore, err := os.ReadFile(filepath.Join(dir, "folderCache.json"))
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (offlineReport, error) {
		t.Helper()
		var runErr error
		out := captureStdout(t, func() {
			runErr = runOfflineCLI(fx.app, append([]string{"--profile", fx.profile, "--json"}, args...))
		})
		var report offlineReport
		if out != "" {
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatalf("decode %q: %v", out, err)
			}
		}
		return report, runErr
	}
	applied := offlineApplied{Marked: []string{}, Checked: []string{junk}, Queued: []string{}, LeftAlone: []string{}, Failed: []string{}}

	// Without a client: the junk folder is reported and nothing is claimed
	// about which files are left over.
	report, err := run("--marionette", "127.0.0.1:1")
	if err != nil || report.ClientAsked || len(report.Unlisted) != 0 || report.Notes != nil {
		t.Fatalf("report: %+v %v", report, err)
	}
	if len(report.Junk) != 2 || report.Junk[0].Folder != junkFolder || report.Junk[1].MayBeLeftoverOf != junkFolder ||
		report.Next != "tb mail offline --profile watch-profile --apply" {
		t.Fatalf("report: %+v", report)
	}

	// With one listening: it is asked, and sent no script that changes anything.
	client := newFakeMarionette(t, dir, []string{account}, applied, lists(junk, junkUnchecked))
	report, err = run("--marionette", client.addr)
	if err != nil || !report.ClientAsked || report.Applied != nil || len(client.args) != 0 {
		t.Fatalf("asked: %+v %v", report, err)
	}
	if !reflect.DeepEqual(report.Unlisted, []string{junkFolder + "-1"}) {
		t.Fatalf("unlisted = %v", report.Unlisted)
	}

	// A client that numbers a flag differently is not trusted, either way.
	odd := newFakeMarionette(t, dir, []string{account}, applied, lists(junk, junkUnchecked),
		func(f *fakeMarionette) { f.flags["CheckNew"] = 0x20 })
	report, err = run("--marionette", odd.addr)
	if err != nil || report.ClientAsked || len(report.Notes) != 1 || !strings.Contains(report.Notes[0], "CheckNew") {
		t.Fatalf("odd client, report: %+v %v", report, err)
	}
	_, err = run("--apply", "--marionette", odd.addr)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") || len(odd.args) != 0 {
		t.Fatalf("odd client, apply: %v", err)
	}

	report, err = run("--apply", "--marionette", client.addr)
	if err != nil || report.Applied == nil || !reflect.DeepEqual(report.Applied.Checked, []string{junk}) {
		t.Fatalf("apply: %+v %v", report.Applied, err)
	}
	if args := <-client.args; len(args) != 3 || len(args[2].([]any)) != len(junkFolderNames) {
		t.Fatalf("args = %v", args)
	}

	cacheAfter, err := os.ReadFile(filepath.Join(dir, "folderCache.json"))
	if err != nil || string(cacheAfter) != string(cacheBefore) {
		t.Fatalf("tb must not write the client's folder cache: %v", err)
	}
}

// Flags are set by name. A number typed by hand once turned junk folders into
// saved searches.
func TestClientScriptsNumberNoFlag(t *testing.T) {
	number := regexp.MustCompile(`0x[0-9a-fA-F]+|(set|toggle|clear)Flag\([0-9]`)
	for name, script := range map[string]string{"probe": offlineProbeScript, "apply": offlineApplyScript} {
		if found := number.FindString(script); found != "" {
			t.Errorf("%s script numbers a flag: %q", name, found)
		}
	}
}
