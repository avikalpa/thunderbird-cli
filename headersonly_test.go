package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testInboxFlags = folderFlagMail | 0x1000 | folderFlagKeptOnDisk
	testJunkFlags  = folderFlagMail | 0x40000000
	junkFolder     = "ImapMail/mail.example-1.test/Junk"
)

// writeSummary writes the two parts of a Mork summary tb reads: the column
// dictionary and the message count, updated once as the client appends changes.
func writeSummary(t *testing.T, box string, messages int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(box), 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("// <!-- <mdb:mork:z v=\"1.4\"/> -->\n< <(a=c)> (80=ns:msg)(A2=numMsgs)>\n{1:^80 [1:^80(^A2=1)]}\n@$${1{@\n[1:^80(^A2=%x)]\n@$$}1}@\n", messages)
	if err := os.WriteFile(box+".msf", []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

type cachedFolder struct {
	Flags       int `json:"flags"`
	TotalMsgs   int `json:"totalMsgs"`
	PendingMsgs int `json:"pendingMsgs"`
	ServerTotal int `json:"serverTotal"`
}

// writeFolderCache records folders the way the client does, keyed by the
// absolute path of each summary file.
func writeFolderCache(t *testing.T, profileDir string, folders map[string]cachedFolder) {
	t.Helper()
	out := map[string]cachedFolder{}
	for name, f := range folders {
		out[filepath.Join(profileDir, filepath.FromSlash(name))+".msf"] = f
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "folderCache.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// withHeadersOnlyJunk gives the first account a junk folder the client has
// listed and never downloaded.
func (fx queryFixture) withHeadersOnlyJunk(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(fx.app.Root, fx.profile)
	writeSummary(t, filepath.Join(dir, junkFolder), 3)
	writeFolderCache(t, dir, map[string]cachedFolder{
		junkFolder: {Flags: testJunkFlags, TotalMsgs: 3, ServerTotal: 3},
	})
	return dir
}

func TestQueryReportsFoldersWithoutBodies(t *testing.T) {
	fx := newQueryFixture(t)
	mailClientRunningFn = func(Profile) bool { return true }
	fx.ingest(t)
	req := queryRequest{Query: "zebra"}

	res, err := fx.query(t, req)
	if err != nil || res.Outcome != outcomeNoMatch || res.Coverage.State != coverageVerified {
		t.Fatalf("control: %q %+v %v", res.Outcome, res.Coverage, err)
	}

	fx.withHeadersOnlyJunk(t)
	res, err = fx.query(t, req)
	if !errors.Is(err, errCoverageUnverified) || res.Outcome != outcomeUnverified {
		t.Fatalf("a folder without bodies must not give no_match: %q %v", res.Outcome, err)
	}
	want := []headersOnlyFolder{{Folder: junkFolder, Messages: 3, Problem: problemNoBodies}}
	if !reflect.DeepEqual(res.Coverage.HeadersOnly, want) {
		t.Fatalf("folders = %+v", res.Coverage.HeadersOnly)
	}
	if res.Coverage.Next != "tb mail offline --profile watch-profile" {
		t.Fatalf("next = %q", res.Coverage.Next)
	}
	if !strings.Contains(strings.Join(res.Coverage.Reasons, " "), junkFolder) {
		t.Fatalf("reasons = %q", res.Coverage.Reasons)
	}

	// Scoped to the other account, the junk folder is not in question.
	res, err = fx.query(t, queryRequest{Query: "zebra", Account: "second@example.test"})
	if err != nil || res.Outcome != outcomeNoMatch || res.Coverage.Next != "" {
		t.Fatalf("other account: %q %+v %v", res.Outcome, res.Coverage, err)
	}
	res, _ = fx.query(t, queryRequest{Query: "zebra", Account: "alias@example.test"})
	if res.Coverage.Next != "tb mail offline --profile watch-profile --account alias@example.test" {
		t.Fatalf("scoped next = %q", res.Coverage.Next)
	}

	// The operator may accept the gap by name; coverage is still not complete.
	t.Setenv("TB_ACCEPT_HEADERS_ONLY", junkFolder)
	res, err = fx.query(t, req)
	if err != nil || res.Outcome != outcomeNoMatch || res.Coverage.State != coveragePartial {
		t.Fatalf("accepted: %q %+v %v", res.Outcome, res.Coverage, err)
	}
	if len(res.Coverage.HeadersOnly) != 1 || !res.Coverage.HeadersOnly[0].Accepted {
		t.Fatalf("accepted folder must still be listed: %+v", res.Coverage.HeadersOnly)
	}
}

func TestQueryColdCacheReportsFoldersWithoutBodies(t *testing.T) {
	fx := newQueryFixture(t)
	fx.withHeadersOnlyJunk(t)
	res, err := fx.query(t, queryRequest{Query: "zebra"})
	if !errors.Is(err, errCoverageUnverified) || len(res.Coverage.HeadersOnly) != 1 || res.Coverage.Next == "" {
		t.Fatalf("cold cache: %+v %v", res.Coverage, err)
	}
}

func TestPlainTextSearchesNameTheNextCommand(t *testing.T) {
	fx := newQueryFixture(t)
	mailClientRunningFn = func(Profile) bool { return true }
	profile, err := fx.app.resolveProfile(fx.profile)
	if err != nil {
		t.Fatal(err)
	}
	fx.ingest(t)
	fx.withHeadersOnlyJunk(t)
	next := "Next: tb mail offline --profile watch-profile"

	out := captureStdout(t, func() {
		_ = fx.app.agentQuery(queryRequest{Profile: fx.profile, Query: "zebra", Limit: 5})
	})
	if !strings.Contains(out, next) || strings.Contains(out, "coverage verified") {
		t.Fatalf("q: %s", out)
	}

	check := func(label string, out string) {
		t.Helper()
		if !strings.Contains(out, "in the mail tb could read.") || !strings.Contains(out, junkFolder) || !strings.Contains(out, next) {
			t.Fatalf("%s: %s", label, out)
		}
	}
	check("cached search", captureStdout(t, func() {
		if err := fx.app.searchWithRecipient("zebra", fx.profile, "", "", "", 5, false, time.Time{}, time.Time{}, false, false, false); err != nil {
			t.Error(err)
		}
	}))
	check("direct search", captureStdout(t, func() {
		if err := fx.app.searchDirectWithRecipient(profile, "zebra", "", "", "", 5, false, time.Time{}, time.Time{}, false); err != nil {
			t.Error(err)
		}
	}))
	check("show", captureStdout(t, func() {
		if err := fx.app.showMail(fx.profile, "", "zebra", "", "", 5, false); err != nil {
			t.Error(err)
		}
	}))
}

// One account folder of every kind the classification has to tell apart.
func TestScanOfflineFolders(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "p")
	account := filepath.Join(dir, "ImapMail", "imap.example.test")
	removed := filepath.Join(dir, "ImapMail", "imap.removed.test")
	prefs := `user_pref("mail.accountmanager.accounts", "account1,account2");
user_pref("mail.account.account1.server", "server1");
user_pref("mail.server.server1.type", "imap");
user_pref("mail.server.server1.directory-rel", "[ProfD]ImapMail/imap.example.test");
user_pref("mail.account.account2.server", "server2");
user_pref("mail.server.server2.type", "none");
user_pref("mail.server.server2.directory-rel", "[ProfD]Mail/Local Folders");
`
	if err := os.MkdirAll(account, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prefs.js"), []byte(prefs), 0o644); err != nil {
		t.Fatal(err)
	}

	cache := map[string]cachedFolder{}
	folder := func(name string, rec *cachedFolder, listed int, mbox string) {
		t.Helper()
		box := filepath.Join(account, filepath.FromSlash(name))
		writeSummary(t, box, listed)
		if mbox != "" {
			if err := os.WriteFile(box, []byte(mbox), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if rec != nil {
			cache["ImapMail/imap.example.test/"+name] = *rec
		}
	}
	const mail = "From - x\nSubject: s\n\nb\n\n"
	plain := folderFlagMail
	kept := testInboxFlags
	folder("Complete", &cachedFolder{Flags: kept, TotalMsgs: 1}, 1, mail)
	folder("Pending", &cachedFolder{Flags: kept, TotalMsgs: 9}, 9, "")
	folder("Partial", &cachedFolder{Flags: plain, TotalMsgs: 4}, 4, mail)
	folder("Empty", &cachedFolder{Flags: plain}, 0, "")
	folder("LocalOnly", &cachedFolder{Flags: plain}, 0, mail)
	folder("ServerOnly", &cachedFolder{Flags: plain, TotalMsgs: -1, ServerTotal: 7}, 0, "")
	folder("Search", &cachedFolder{Flags: plain | folderFlagVirtual, TotalMsgs: 5}, 5, "")
	folder("Parent", &cachedFolder{Flags: plain | folderFlagNoSelect}, 0, "")
	folder("Parent.sbd/New", nil, 12, "")
	folder("Uncounted", &cachedFolder{Flags: plain, TotalMsgs: -1}, 2, "")
	// A cache entry whose folder is gone, and a folder of a removed account.
	cache["ImapMail/imap.example.test/Deleted"] = cachedFolder{Flags: plain, TotalMsgs: 3}
	writeSummary(t, filepath.Join(removed, "Junk"), 5)
	// The one-file-per-message store keeps a directory, not a file.
	folder("Maildir", &cachedFolder{Flags: kept, TotalMsgs: 1}, 1, "")
	if err := os.MkdirAll(filepath.Join(account, "Maildir", "cur"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(account, "Maildir", "cur", "1.eml"), []byte(mail), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFolderCache(t, dir, cache)

	scan, err := scanOfflineFolders(Profile{Name: "p", AbsolutePath: dir}, accountScope{})
	if err != nil {
		t.Fatal(err)
	}
	p := "ImapMail/imap.example.test/"
	want := offlineScan{
		Gaps: []headersOnlyFolder{
			{Folder: p + "Parent.sbd/New", Messages: 12, Problem: problemNoBodies},
			{Folder: p + "Partial", Messages: 4, Problem: problemNotOffline},
			{Folder: p + "Pending", Messages: 9, Problem: problemNoBodies, MarkedOffline: true},
			{Folder: p + "ServerOnly", Messages: 7, Problem: problemNoBodies},
			{Folder: p + "Uncounted", Messages: 2, Problem: problemNoBodies},
		},
		Unmarked:  []string{p + "Empty"},
		LocalOnly: []string{p + "LocalOnly"},
	}
	if !reflect.DeepEqual(scan, want) {
		t.Fatalf("got  %+v\nwant %+v", scan, want)
	}
}

func TestWaitCodeLocalStoreNamesFolderWithoutBodies(t *testing.T) {
	t.Setenv("TB_SQLITE_PATH", filepath.Join(t.TempDir(), "index.db"))
	t.Setenv("THUNDERBIRD_HOME", fakeHome(t, 1))
	app := newApp()
	account := filepath.Join(app.Root, "test.default", "ImapMail", "server1")
	if err := os.WriteFile(filepath.Join(account, "INBOX"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	writeSummary(t, filepath.Join(account, "Junk"), 2)
	orig := mailClientRunningFn
	mailClientRunningFn = func(Profile) bool { return true }
	t.Cleanup(func() { mailClientRunningFn = orig })

	_, err := app.waitCode(context.Background(), waitCodeOptions{
		Mode: "local", From: "acme.example.test", Since: time.Now().Add(-5 * time.Minute),
		Timeout: 3 * time.Second, Interval: 50 * time.Millisecond,
	})
	if !errors.Is(err, errWaitSearchFailed) || !strings.Contains(err.Error(), "Junk") {
		t.Fatalf("a folder without bodies was not searched, got %v", err)
	}
}

// fakeMarionette answers as the client's remote-control port does. It records
// the scripts it is sent; it does not run them.
type fakeMarionette struct {
	addr    string
	args    chan []any
	profile string
	flags   map[string]int64 // what the client calls its folder flags
	folders []map[string]any // the folders it lists
}

// lists adds a folder to the client's folder list.
func lists(path string, flags int) func(*fakeMarionette) {
	return func(f *fakeMarionette) {
		f.folders = append(f.folders, map[string]any{"path": path, "flags": flags})
	}
}

func clientFlagNames() map[string]int64 {
	return map[string]int64{"Mail": 0x4, "Virtual": 0x20, "ImapNoselect": 0x01000000,
		"Offline": 0x08000000, "CheckNew": 0x20000000, "Junk": 0x40000000}
}

func newFakeMarionette(t *testing.T, profileDir string, accounts []string, applied offlineApplied, options ...func(*fakeMarionette)) *fakeMarionette {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f := &fakeMarionette{addr: l.Addr().String(), args: make(chan []any, 8), profile: profileDir, flags: clientFlagNames()}
	for _, o := range options {
		o(f)
	}
	send := func(w io.Writer, v any) {
		raw, _ := json.Marshal(v)
		fmt.Fprintf(w, "%d:%s", len(raw), raw)
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			send(conn, map[string]any{"applicationType": "gecko", "marionetteProtocol": 3})
			r := bufio.NewReader(conn)
			for {
				head, err := r.ReadString(':')
				if err != nil {
					break
				}
				n, _ := strconv.Atoi(strings.TrimSuffix(head, ":"))
				buf := make([]byte, n)
				if _, err := io.ReadFull(r, buf); err != nil {
					break
				}
				var msg []any
				if json.Unmarshal(buf, &msg) != nil {
					break
				}
				var result any = map[string]any{}
				if msg[2] == "WebDriver:ExecuteScript" {
					params := msg[3].(map[string]any)
					if params["script"] == offlineProbeScript {
						result = map[string]any{"value": map[string]any{"profile": f.profile, "accounts": accounts, "flags": f.flags, "folders": f.folders}}
					} else {
						f.args <- params["args"].([]any)
						result = map[string]any{"value": applied}
					}
				}
				send(conn, []any{1, msg[1], nil, result})
			}
			conn.Close()
		}
	}()
	return f
}

func TestOfflineVerb(t *testing.T) {
	fx := newQueryFixture(t)
	dir := fx.withHeadersOnlyJunk(t)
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

	// Report by default: no port is contacted and nothing is written.
	report, err := run("--marionette", "127.0.0.1:1")
	if err != nil || len(report.Gaps) != 1 || report.Applied != nil {
		t.Fatalf("report: %+v %v", report, err)
	}
	if report.Next != "tb mail offline --profile watch-profile --apply" {
		t.Fatalf("next = %q", report.Next)
	}

	_, err = run("--apply", "--marionette", "127.0.0.1:1")
	if err == nil || !strings.Contains(err.Error(), "--marionette -remote-allow-system-access") {
		t.Fatalf("no client listening: %v", err)
	}

	first := filepath.Join(dir, "ImapMail", "mail.example-1.test")
	second := filepath.Join(dir, "ImapMail", "mail.example.test")
	junk := filepath.Join(dir, junkFolder)
	applied := offlineApplied{Marked: []string{junk}, Queued: []string{junk}, LeftAlone: []string{}, Failed: []string{}}

	other := newFakeMarionette(t, t.TempDir(), []string{first}, applied)
	_, err = run("--apply", "--marionette", other.addr)
	if err == nil || !strings.Contains(err.Error(), "another profile") || len(other.args) != 0 {
		t.Fatalf("a client with another profile must be refused before any change: %v", err)
	}

	client := newFakeMarionette(t, dir, []string{first, second}, applied)
	report, err = run("--apply", "--marionette", client.addr)
	if err != nil || report.Applied == nil || !reflect.DeepEqual(*report.Applied, applied) {
		t.Fatalf("apply: %+v %v", report.Applied, err)
	}
	if args := <-client.args; !reflect.DeepEqual(args[0], []any{first, second}) {
		t.Fatalf("accounts sent: %v", args[0])
	}

	if _, err = run("--apply", "--account", "second@example.test", "--marionette", client.addr); err != nil {
		t.Fatal(err)
	}
	if args := <-client.args; !reflect.DeepEqual(args[0], []any{second}) {
		t.Fatalf("--account must limit what is marked: %v", args[0])
	}
}
