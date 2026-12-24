package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Everything a shell treats specially inside or outside quotes: a variable, a
// command substitution, backticks and both kinds of quote. A sender chooses the
// Message-ID, so the printed command must survive all of it.
const hostileID = "delivery$notice.$HOME$(touch${IFS}pwned)`touch${IFS}pwned2`'\"q"

func TestShellArg(t *testing.T) {
	for _, c := range []struct{ goos, in, want string }{
		{"linux", "<a$b@example.test>", `'<a$b@example.test>'`},
		{"darwin", "<it's@example.test>", `'<it'\''s@example.test>'`},
		{"windows", "<plain@example.test>", `"<plain@example.test>"`},
		{"windows", "<a$b'c@example.test>", `'<a$b''c@example.test>'`},
	} {
		if got := shellArg(c.in, c.goos); got != c.want {
			t.Errorf("shellArg(%q, %s) = %s, want %s", c.in, c.goos, got, c.want)
		}
	}
}

// shellFixture is a query fixture plus a built tb on PATH, so a printed command
// can be run exactly as a caller would paste it.
type shellFixture struct {
	queryFixture
	tb  string
	cwd string
	env []string
}

func newShellFixture(t *testing.T) shellFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("runs the printed command through a POSIX shell")
	}
	fx := newQueryFixture(t)
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "tb"), ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return shellFixture{queryFixture: fx, tb: filepath.Join(bin, "tb"), cwd: t.TempDir(), env: append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+t.TempDir(),
		"THUNDERBIRD_HOME="+fx.app.Root,
	)}
}

func (fx shellFixture) sh(t *testing.T, command string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir, cmd.Env = fx.cwd, fx.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", command, err, out)
	}
	// Nothing inside the Message-ID may have run.
	if left, _ := os.ReadDir(fx.cwd); len(left) != 0 {
		t.Fatalf("the Message-ID was executed by the shell: %s left %v", command, left)
	}
	return string(out)
}

func (fx shellFixture) hit(t *testing.T, query string) messageJSON {
	t.Helper()
	res, _ := fx.query(t, queryRequest{Query: query, NoRefresh: true, WithBody: true})
	if res.Count != 1 {
		t.Fatalf("q %q: %d hits, want 1: %+v", query, res.Count, res.Messages)
	}
	return res.Messages[0]
}

func rawMessage(id, subject, body string) string {
	when := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	return fmt.Sprintf("From - %s\r\n"+
		"From: Mail Delivery <postmaster@bank.example.test>\r\n"+
		"To: alias@example.test\r\n"+
		"Subject: %s\r\n"+
		"Message-ID: <%s@bank.example.test>\r\n"+
		"Date: %s\r\n"+
		"\r\n"+
		"%s", when.Format("Mon Jan _2 15:04:05 2006"), subject, id, when.Format(time.RFC1123Z), body)
}

func TestPrintedReadCommandOpensTheHit(t *testing.T) {
	fx := newShellFixture(t)
	appendMessage(t, fx.inbox, rawMessage(hostileID, "Cheque book dispatched", "Your parcel left the branch.\r\n\r\n"))
	fx.ingest(t)

	m := fx.hit(t, "cheque dispatched")
	if m.MessageID != "<"+hostileID+"@bank.example.test>" || !strings.Contains(m.Body, "parcel left") || m.BodyMissing != "" {
		t.Fatalf("hit: %+v", m)
	}
	out := fx.sh(t, m.Read)
	for _, want := range []string{"Subject: Cheque book dispatched", "Message-ID: " + m.MessageID, "parcel left the branch"} {
		if !strings.Contains(out, want) {
			t.Fatalf("%s: output lacks %q:\n%s", m.Read, want, out)
		}
	}
	// The same ID given to direct lookup without any shell.
	direct := exec.Command(fx.tb, "mail", "show", "--message-id", m.MessageID)
	direct.Env = fx.env
	if got, err := direct.CombinedOutput(); err != nil || !strings.Contains(string(got), "parcel left the branch") {
		t.Fatalf("direct lookup: %v\n%s", err, got)
	}
}

// A message stored with headers only: found, opened, and said to have no body.
func TestHeaderOnlyMessageSaysWhyThereIsNoBody(t *testing.T) {
	fx := newShellFixture(t)
	appendMessage(t, fx.inbox, rawMessage("headers$only", "Passbook courier notice", "\r\n"))
	fx.ingest(t)

	m := fx.hit(t, "passbook courier")
	if m.Body != "" || m.BodyMissing != bodyNotStored {
		t.Fatalf("body %q, body_missing %q", m.Body, m.BodyMissing)
	}
	out := fx.sh(t, m.Read)
	if !strings.Contains(out, "Subject: Passbook courier notice") || !strings.Contains(out, "("+bodyNotStored+")") {
		t.Fatalf("%s:\n%s", m.Read, out)
	}
}

// The index can list a message that has since left every mail file. The hit is
// still returned, so the command it prints must answer from the index and say
// that the message itself is gone.
func TestIndexedMessageNoLongerOnDisk(t *testing.T) {
	fx := newShellFixture(t)
	appendMessage(t, fx.inbox, rawMessage("gone$notice", "Debit card returned undelivered", "The courier could not find the address.\r\n\r\n"))
	fx.ingest(t)
	rewrite(t, fx.inbox, rawMessage("other", "Branch holiday list", "Closed on Sunday.\r\n\r\n"))

	m := fx.hit(t, "debit card undelivered")
	if m.Body != "" || m.BodyMissing != bodyNotOnDisk {
		t.Fatalf("body %q, body_missing %q", m.Body, m.BodyMissing)
	}
	out := fx.sh(t, m.Read)
	for _, want := range []string{
		"Subject: Debit card returned undelivered", "Message-ID: " + m.MessageID, "Folder: " + m.Folder,
		"(" + bodyNotOnDisk + ")", "not the stored message", "could not find the address",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("%s: output lacks %q:\n%s", m.Read, want, out)
		}
	}
	if threaded := fx.sh(t, m.Read+" --thread"); !strings.Contains(threaded, "("+bodyNotOnDisk+")") {
		t.Fatalf("--thread:\n%s", threaded)
	}

	// A read restricted to somewhere else must not borrow the index row, and
	// an ID the index has never seen still finds nothing.
	for _, command := range []string{
		m.Read + " --account second@example.test",
		"tb read --message-id '<never@bank.example.test>'",
	} {
		if got := fx.sh(t, command); !strings.Contains(got, "No matches in") || strings.Contains(got, "Debit card") {
			t.Fatalf("%s:\n%s", command, got)
		}
	}
}

func TestBodyMissingReasonForMessageWithoutText(t *testing.T) {
	raw := "Subject: scan\r\nContent-Type: application/pdf\r\n\r\nJVBERi0=\r\n"
	summary, body, err := parseMessageFull(strings.NewReader(raw), "INBOX")
	if err != nil || body != "" || summary.BodyMissing != bodyNoText {
		t.Fatalf("body %q, reason %q, err %v", body, summary.BodyMissing, err)
	}
}
