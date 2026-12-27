package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// statusMsg is one invented message. An empty id means no Message-ID header.
type statusMsg struct {
	id  string
	day int // day of March 2026, in the Date header
}

func (m statusMsg) date() string {
	return fmt.Sprintf("%02d Mar 2026 10:00:00 +0000", m.day)
}

// onServer is the header reply the fake server gives for the message.
func (m statusMsg) onServer() string {
	if m.id == "" {
		return "Date: " + m.date()
	}
	return "Message-ID: <" + m.id + "@example.test>\r\nDate: " + m.date()
}

func (m statusMsg) onDisk() string {
	id := ""
	if m.id != "" {
		id = "Message-ID: <" + m.id + "@example.test>\n"
	}
	return fmt.Sprintf("From - Sun Mar 01 10:00:00 2026\n%sDate: %s\nSubject: invented %d\nFrom: sender@example.test\n\nbody %d %s\n\n", id, m.date(), m.day, m.day, m.id)
}

type statusFixture struct {
	app     *App
	profile Profile
	server  *quotaFakeIMAP
}

const statusDir = "ImapMail/mail.example.test"

// newStatusFixture makes a profile with one IMAP account, its server and its
// mail files, not yet indexed.
func newStatusFixture(t *testing.T, onServer, onDisk map[string][]statusMsg) statusFixture {
	t.Helper()
	t.Setenv("TB_STORE", "")
	t.Setenv("TB_SQLITE_PATH", filepath.Join(t.TempDir(), "index.db"))
	server := &quotaFakeIMAP{password: "right"}
	server.holds(onServer)
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	profile, err := app.resolveProfile("test")
	if err != nil {
		t.Fatal(err)
	}
	fx := statusFixture{app: &app, profile: profile, server: server}
	fx.pref(t, `user_pref("mail.server.server1.directory-rel", "[ProfD]`+statusDir+`");`)
	for folder, msgs := range onDisk {
		fx.write(t, folder, msgs)
	}
	return fx
}

// serve_ sets the folders and messages the fake server holds.
func (f *quotaFakeIMAP) holds(folders map[string][]statusMsg) {
	// The server takes this lock for every command before it reads these.
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list, f.boxes, f.ids = []string{`(\Noselect \HasChildren) "/" "Holder"`}, map[string][]string{}, map[string][]string{}
	for name, msgs := range folders {
		f.list = append(f.list, fmt.Sprintf(`(\HasNoChildren) "/" %q`, name))
		f.boxes[name] = make([]string, len(msgs))
		for _, m := range msgs {
			f.ids[name] = append(f.ids[name], m.onServer())
		}
	}
}

func (fx statusFixture) pref(t *testing.T, line string) {
	t.Helper()
	prefs, err := os.OpenFile(filepath.Join(fx.profile.AbsolutePath, "prefs.js"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer prefs.Close()
	fmt.Fprintln(prefs, line)
}

func (fx statusFixture) write(t *testing.T, folder string, msgs []statusMsg) {
	t.Helper()
	var body strings.Builder
	for _, m := range msgs {
		body.WriteString(m.onDisk())
	}
	path := filepath.Join(fx.profile.AbsolutePath, statusDir, folder)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fx statusFixture) index(t *testing.T) {
	t.Helper()
	if err := fx.app.fetch("test", "", "", false, false, false, 0, 0); err != nil {
		t.Fatal(err)
	}
}

func (fx statusFixture) status(t *testing.T, opts statusOptions) statusReport {
	t.Helper()
	opts.Profile, opts.JSON = "test", true
	if opts.Recent == 0 {
		opts.Recent = statusRecentDefault
	}
	var out bytes.Buffer
	state, err := fx.app.mailStatus(&out, opts)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var report statusReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, out.String())
	}
	if report.State != state {
		t.Fatalf("returned %q, printed %q", state, report.State)
	}
	return report
}

func folderOf(t *testing.T, a statusAccount, name string) statusFolder {
	t.Helper()
	for _, f := range a.Folders {
		if f.Folder == name {
			return f
		}
	}
	t.Fatalf("no folder %q in %+v", name, a)
	return statusFolder{}
}

var (
	oldMail = []statusMsg{{"a", 1}, {"b", 2}, {"c", 3}}
	newMail = []statusMsg{{"a", 1}, {"b", 2}, {"c", 3}, {"d", 9}, {"e", 10}}
)

// A folder where nothing has arrived for a long time is current, not stale.
func TestStatusQuietAccountIsCurrent(t *testing.T) {
	folders := map[string][]statusMsg{"INBOX": oldMail, "Archive": nil}
	fx := newStatusFixture(t, folders, folders)
	fx.index(t)
	report := fx.status(t, statusOptions{})
	if report.State != statusCurrent || len(report.Accounts) != 1 || report.Accounts[0].SignIn != "ok" {
		t.Fatalf("%+v", report)
	}
	account := report.Accounts[0]
	if len(account.Folders) != 2 {
		t.Fatalf("a folder that cannot be opened was listed: %+v", account.Folders)
	}
	inbox := folderOf(t, account, "INBOX")
	want := statusCount{Messages: 3, Newest: "2026-03-03T10:00:00Z"}
	if inbox.State != statusCurrent || *inbox.Server != want || *inbox.Local != want || inbox.Checked != 3 || inbox.Missing != 0 || inbox.FilesChanged {
		t.Fatalf("%+v server %+v local %+v", inbox, inbox.Server, inbox.Local)
	}
}

func TestStatusReportsWhatTheIndexLacks(t *testing.T) {
	fx := newStatusFixture(t, map[string][]statusMsg{"INBOX": newMail}, map[string][]statusMsg{"INBOX": oldMail})
	fx.index(t)
	report := fx.status(t, statusOptions{})
	inbox := folderOf(t, report.Accounts[0], "INBOX")
	if report.Profile != "test" || report.IndexUpdated == "" || report.Next != "tb mail fetch --sync --profile test" {
		t.Fatalf("%+v", report)
	}
	if report.State != statusBehind || inbox.State != statusBehind || inbox.Missing != 2 || inbox.Checked != 5 || inbox.FilesChanged {
		t.Fatalf("%+v", inbox)
	}
	if inbox.Server.Messages != 5 || inbox.Server.Newest != "2026-03-10T10:00:00Z" || inbox.Local.Messages != 3 || inbox.Local.Newest != "2026-03-03T10:00:00Z" {
		t.Fatalf("server %+v local %+v", inbox.Server, inbox.Local)
	}

	// Downloaded and not yet indexed is still missing from the index, and the
	// report says the files have moved on.
	fx.write(t, "INBOX", newMail)
	report = fx.status(t, statusOptions{Account: "first@example.test"})
	if report.Next != "tb mail fetch --profile test --account first@example.test" {
		t.Fatalf("next %q", report.Next)
	}
	inbox = folderOf(t, report.Accounts[0], "INBOX")
	if inbox.Missing != 2 || !inbox.FilesChanged {
		t.Fatalf("%+v", inbox)
	}
	fx.index(t)
	if report := fx.status(t, statusOptions{}); report.State != statusCurrent {
		t.Fatalf("%+v", report)
	}
}

func TestStatusLooksOnlyAtTheNewestArrivals(t *testing.T) {
	fx := newStatusFixture(t, map[string][]statusMsg{"INBOX": newMail}, map[string][]statusMsg{"INBOX": newMail[3:]})
	fx.index(t)
	inbox := folderOf(t, fx.status(t, statusOptions{Recent: 2}).Accounts[0], "INBOX")
	if inbox.State != statusCurrent || inbox.Checked != 2 || inbox.Server.Messages != 5 {
		t.Fatalf("%+v", inbox)
	}
	fx.server.mu.Lock()
	defer fx.server.mu.Unlock()
	if len(fx.server.headerItems) != 1 || !strings.HasPrefix(fx.server.headerItems[0], "4:5 ") {
		t.Fatalf("fetched %v", fx.server.headerItems)
	}
}

func TestStatusReadsALongFolderInBatches(t *testing.T) {
	var many []statusMsg
	for i := range 2*statusBatch + 7 {
		many = append(many, statusMsg{fmt.Sprintf("m%d", i), 1 + i%20})
	}
	fx := newStatusFixture(t, map[string][]statusMsg{"INBOX": many}, map[string][]statusMsg{"INBOX": many})
	fx.index(t)
	inbox := folderOf(t, fx.status(t, statusOptions{Recent: 1000}).Accounts[0], "INBOX")
	if inbox.State != statusCurrent || inbox.Checked != len(many) {
		t.Fatalf("%+v", inbox)
	}
}

func TestStatusIgnoresMessagesMarkedDeleted(t *testing.T) {
	fx := newStatusFixture(t, map[string][]statusMsg{"INBOX": newMail}, map[string][]statusMsg{"INBOX": oldMail})
	fx.server.flags = map[string][]string{"INBOX": {"", `\Seen`, "", `\Deleted`, `\Seen \Deleted`}}
	fx.index(t)
	inbox := folderOf(t, fx.status(t, statusOptions{}).Accounts[0], "INBOX")
	if inbox.State != statusCurrent || inbox.Checked != 3 {
		t.Fatalf("%+v", inbox)
	}
}

// Mail copied or imported into a folder arrives last with its old Date, so the
// folder's newest message can be further back than any of those looked for.
func TestStatusNewestDateCoversTheWholeFolder(t *testing.T) {
	msgs := []statusMsg{{"new", 20}, {"old1", 1}, {"old2", 2}, {"old3", 3}}
	folders := map[string][]statusMsg{"INBOX": msgs}
	fx := newStatusFixture(t, folders, folders)
	fx.index(t)
	inbox := folderOf(t, fx.status(t, statusOptions{Recent: 2}).Accounts[0], "INBOX")
	if inbox.State != statusCurrent || inbox.Checked != 2 || inbox.Server.Newest != "2026-03-20T10:00:00Z" {
		t.Fatalf("%+v server %+v", inbox, inbox.Server)
	}

	// One marked deleted is not the folder's newest.
	fx.server.flags = map[string][]string{"INBOX": {`\Deleted`}}
	inbox = folderOf(t, fx.status(t, statusOptions{Recent: 2}).Accounts[0], "INBOX")
	if inbox.Server.Newest != "2026-03-03T10:00:00Z" {
		t.Fatalf("server %+v", inbox.Server)
	}
}

// When an old batch is copied into a long folder, too much is dated after it to
// read, so the search narrows to the latest days first.
func TestStatusNarrowsBeforeReadingDates(t *testing.T) {
	msgs := []statusMsg{{"latest", 28}}
	for i := range statusDateReads + 100 {
		msgs = append(msgs, statusMsg{fmt.Sprintf("m%d", i), 10 + i%5})
	}
	msgs = append(msgs, statusMsg{"copied", 1})
	folders := map[string][]statusMsg{"INBOX": msgs}
	fx := newStatusFixture(t, folders, folders)
	fx.index(t)
	inbox := folderOf(t, fx.status(t, statusOptions{Recent: 1}).Accounts[0], "INBOX")
	if inbox.State != statusCurrent || inbox.Server.Newest != "2026-03-28T10:00:00Z" {
		t.Fatalf("%+v server %+v", inbox, inbox.Server)
	}
	fx.server.mu.Lock()
	defer fx.server.mu.Unlock()
	if len(fx.server.headerItems) != 2 || !strings.HasPrefix(fx.server.headerItems[1], "1 ") {
		t.Fatalf("fetched %v", fx.server.headerItems)
	}
}

// A server that will not search leaves the newest date unsaid, not guessed, and
// the comparison stands.
func TestStatusNewestDateUnknownWhenSearchFails(t *testing.T) {
	fx := newStatusFixture(t, map[string][]statusMsg{"INBOX": newMail}, map[string][]statusMsg{"INBOX": oldMail})
	fx.server.noSearch = true
	fx.index(t)
	report := fx.status(t, statusOptions{Recent: 2})
	inbox := folderOf(t, report.Accounts[0], "INBOX")
	if report.State != statusBehind || inbox.Missing != 2 || inbox.Server.Messages != 5 || inbox.Server.Newest != "" || inbox.NewestUnknown == "" {
		t.Fatalf("%+v server %+v", inbox, inbox.Server)
	}
}

// The index keeps one copy of each Message-ID, so a label folder holding copies
// of indexed mail has none filed under it and is still not behind.
func TestStatusFindsACopyFiledElsewhere(t *testing.T) {
	fx := newStatusFixture(t, map[string][]statusMsg{"INBOX": oldMail, "Starred": oldMail[:1]}, map[string][]statusMsg{"INBOX": oldMail})
	fx.index(t)
	starred := folderOf(t, fx.status(t, statusOptions{}).Accounts[0], "Starred")
	if starred.State != statusCurrent || starred.Local.Messages != 0 || starred.Missing != 0 {
		t.Fatalf("%+v", starred)
	}
}

func TestStatusMessagesWithoutAnID(t *testing.T) {
	msgs := []statusMsg{{"a", 1}, {"", 2}}
	fx := newStatusFixture(t, map[string][]statusMsg{"INBOX": msgs}, map[string][]statusMsg{"INBOX": msgs})
	fx.index(t)
	if report := fx.status(t, statusOptions{}); report.State != statusCurrent {
		t.Fatalf("indexed under a stand-in: %+v", report.Accounts[0].Folders)
	}
	// One that cannot be tied to anything in the index is not called missing,
	// and the folder is not called current either.
	fx.server.holds(map[string][]statusMsg{"INBOX": append(slices.Clone(msgs), statusMsg{"", 8})})
	report := fx.status(t, statusOptions{})
	inbox := folderOf(t, report.Accounts[0], "INBOX")
	if report.State != statusNotChecked || inbox.State != statusNotChecked || inbox.Unmatched != 1 || inbox.Missing != 0 {
		t.Fatalf("%+v", inbox)
	}
}

func TestStatusNeverCallsAnUncheckedAccountCurrent(t *testing.T) {
	folders := map[string][]statusMsg{"INBOX": oldMail}
	fx := newStatusFixture(t, folders, folders)
	fx.index(t)
	// A second account whose password is refused, one over POP3, one whose
	// server is not there, and the local folders, which have no server.
	refused := &quotaFakeIMAP{password: "something else"}
	refused.holds(folders)
	port := refused.start(t)
	for i, kind := range map[int]string{2: "imap", 3: "pop3", 4: "imap", 5: "none"} {
		fx.pref(t, fmt.Sprintf(`user_pref("mail.account.account%d.server", "server%d");`, i, i))
		fx.pref(t, fmt.Sprintf(`user_pref("mail.account.account%d.identities", "id%d");`, i, i))
		fx.pref(t, fmt.Sprintf(`user_pref("mail.identity.id%d.useremail", "user%d@example.test");`, i, i))
		fx.pref(t, fmt.Sprintf(`user_pref("mail.server.server%d.type", %q);`, i, kind))
		fx.pref(t, fmt.Sprintf(`user_pref("mail.server.server%d.hostname", "127.0.0.1");`, i))
		fx.pref(t, fmt.Sprintf(`user_pref("mail.server.server%d.userName", "user%d@example.test");`, i, i))
		fx.pref(t, fmt.Sprintf(`user_pref("mail.server.server%d.socketType", %d);`, i, socketTypePlain))
		fx.pref(t, fmt.Sprintf(`user_pref("mail.server.server%d.directory-rel", "[ProfD]ImapMail/other%d");`, i, i))
	}
	fx.pref(t, fmt.Sprintf(`user_pref("mail.server.server2.port", %d);`, port))
	fx.pref(t, `user_pref("mail.server.server4.port", 1);`)
	fx.pref(t, `user_pref("mail.accountmanager.accounts", "account1,account2,account3,account4,account5");`)

	report := fx.status(t, statusOptions{})
	if report.State != statusNotChecked || len(report.Accounts) != 4 {
		t.Fatalf("%+v", report)
	}
	got := map[string]string{}
	for _, a := range report.Accounts {
		got[a.Account] = a.State + " " + a.SignIn
		if a.State != statusCurrent && a.Error == "" {
			t.Fatalf("no reason given: %+v", a)
		}
	}
	want := map[string]string{
		"first@example.test": "current ok",
		"user2@example.test": "not_checked failed",
		"user3@example.test": "not_checked not_attempted",
		"user4@example.test": "not_checked not_attempted",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v", got)
	}

	if one := fx.status(t, statusOptions{Account: "FIRST@example.test"}); one.State != statusCurrent || len(one.Accounts) != 1 {
		t.Fatalf("%+v", one)
	}
	// One missing message answers the question, whatever else went unchecked.
	fx.server.holds(map[string][]statusMsg{"INBOX": newMail})
	if report := fx.status(t, statusOptions{}); report.State != statusBehind {
		t.Fatalf("%+v", report)
	}
}

func TestStatusSignsInAgainAfterADroppedConnection(t *testing.T) {
	folders := map[string][]statusMsg{"INBOX": oldMail, "Sent": oldMail[:1]}
	fx := newStatusFixture(t, folders, folders)
	fx.index(t)
	fx.server.dropFetches = 1
	if report := fx.status(t, statusOptions{}); report.State != statusCurrent {
		t.Fatalf("%+v", report.Accounts[0])
	}
	logins := 0
	fx.server.mu.Lock()
	defer fx.server.mu.Unlock()
	for _, verb := range fx.server.commands {
		if verb == "LOGIN" {
			logins++
		}
	}
	if logins != 2 {
		t.Fatalf("%d sign-ins", logins)
	}
}

func TestStatusNamesAFolderItCannotRead(t *testing.T) {
	folders := map[string][]statusMsg{"INBOX": oldMail}
	fx := newStatusFixture(t, folders, folders)
	fx.index(t)
	fx.server.list = append(fx.server.list, `(\HasNoChildren) "/" "Locked"`)
	report := fx.status(t, statusOptions{})
	locked := folderOf(t, report.Accounts[0], "Locked")
	if report.State != statusNotChecked || locked.State != statusNotChecked || locked.Server != nil || locked.Error == "" {
		t.Fatalf("%+v", locked)
	}
	if folderOf(t, report.Accounts[0], "INBOX").State != statusCurrent {
		t.Fatalf("one bad folder hid the others: %+v", report.Accounts[0])
	}
}

func TestStatusGivesUpOnAServerThatKeepsDropping(t *testing.T) {
	folders := map[string][]statusMsg{}
	for i := range statusGiveUp + 2 {
		folders[fmt.Sprintf("F%d", i)] = oldMail
	}
	fx := newStatusFixture(t, folders, folders)
	fx.index(t)
	fx.server.dropFetches = 1000
	account := fx.status(t, statusOptions{}).Accounts[0]
	if account.State != statusNotChecked || len(account.Folders) != statusGiveUp || !strings.Contains(account.Error, "2 folders were not tried") {
		t.Fatalf("%+v", account)
	}
}

// treeSum fingerprints every file under dir by name, content and time.
func treeSum(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %x %d\n", path, sha256.Sum256(data), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestStatusChangesNothing(t *testing.T) {
	fx := newStatusFixture(t, map[string][]statusMsg{"INBOX": newMail}, map[string][]statusMsg{"INBOX": oldMail})
	fx.index(t)
	index := os.Getenv("TB_SQLITE_PATH")
	profileBefore := treeSum(t, fx.profile.AbsolutePath)
	indexBefore, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	fx.status(t, statusOptions{})
	// A window smaller than the folder also searches it.
	fx.status(t, statusOptions{Recent: 2})

	if after := treeSum(t, fx.profile.AbsolutePath); after != profileBefore {
		t.Fatalf("the profile changed:\n%s\n%s", profileBefore, after)
	}
	if after, err := os.ReadFile(index); err != nil || !bytes.Equal(after, indexBefore) {
		t.Fatalf("the index changed (%v)", err)
	}
	fx.server.mu.Lock()
	defer fx.server.mu.Unlock()
	for _, verb := range fx.server.commands {
		if !slices.Contains([]string{"CAPABILITY", "LOGIN", "LIST", "EXAMINE", "FETCH", "SEARCH", "NOOP", "LOGOUT"}, verb) {
			t.Fatalf("sent %s: %v", verb, fx.server.commands)
		}
	}
	for _, items := range fx.server.headerItems {
		if !strings.Contains(items, "BODY.PEEK[") {
			t.Fatalf("a fetch would mark mail read: %s", items)
		}
	}
}

func TestStatusWithoutAnIndexCreatesNone(t *testing.T) {
	folders := map[string][]statusMsg{"INBOX": oldMail}
	fx := newStatusFixture(t, folders, folders)
	state, err := fx.app.mailStatus(&bytes.Buffer{}, statusOptions{Profile: "test", Recent: 5})
	if state != statusNotChecked || err == nil || !strings.Contains(err.Error(), "tb mail fetch") {
		t.Fatalf("%q %v", state, err)
	}
	if _, err := os.Stat(os.Getenv("TB_SQLITE_PATH")); !os.IsNotExist(err) {
		t.Fatalf("an index was created: %v", err)
	}
}

// TestStatusHelperProcess is the status command itself, run as a child so that
// the exit status is what a caller would see.
func TestStatusHelperProcess(t *testing.T) {
	if os.Getenv("TB_STATUS_HELPER") != "1" {
		return
	}
	loadAccountIMAPCredential = func(_, _, _, user string) (string, string, error) {
		return user, "right", nil
	}
	mailMain(append([]string{"status"}, flag.Args()...))
	os.Exit(0)
}

func TestStatusExitCodesAndText(t *testing.T) {
	folders := map[string][]statusMsg{"INBOX": oldMail}
	fx := newStatusFixture(t, folders, folders)
	fx.index(t)
	run := func(want int, mentions []string, args ...string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestStatusHelperProcess$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "TB_STATUS_HELPER=1", "THUNDERBIRD_HOME="+fx.app.Root, "TB_JSON=")
		out, err := cmd.CombinedOutput()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != want {
			t.Fatalf("%v: exit %d, want %d\n%s", args, code, want, out)
		}
		for _, m := range mentions {
			if !strings.Contains(string(out), m) {
				t.Fatalf("%v does not say %q:\n%s", args, m, out)
			}
		}
	}
	// The child writes to a pipe, so it answers in JSON unless told otherwise.
	run(0, []string{`"state": "current"`, `"profile": "test"`})
	run(0, []string{"first@example.test", "INBOX", "local mail: current"}, "--text")
	run(2, []string{"no mail account matches"}, "--account", "nobody@example.test", "--text")
	run(2, []string{`"state":"not_checked"`}, "--account", "nobody@example.test")
	run(2, []string{"--recent must be at least 1"}, "--recent", "0")
	run(2, []string{"unexpected argument"}, "stray")
	run(2, nil, "--no-such-flag")
	run(2, []string{"profile"}, "--profile", "missing")
	fx.server.holds(map[string][]statusMsg{"INBOX": newMail})
	run(1, []string{"2 of 5", "local mail: behind", "next: tb mail fetch --sync"}, "--text")
}
