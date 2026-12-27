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

func TestShellFlag(t *testing.T) {
	for _, c := range []struct{ goos, in, want string }{
		{"linux", "<a$b@example.test>", `--message-id '<a$b@example.test>'`},
		{"darwin", "<it's@example.test>", `--message-id '<it'\''s@example.test>'`},
		{"windows", "<plain@example.test>", `--message-id "<plain@example.test>"`},
		{"windows", "<a$b@example.test>", "--message-id-b64 PGEkYkBleGFtcGxlLnRlc3Q-"},
	} {
		if got := shellFlag("message-id", c.in, c.goos); got != c.want {
			t.Errorf("shellFlag(%q, %s) = %s, want %s", c.in, c.goos, got, c.want)
		}
	}
}

// Whatever a sender puts in an ID, the Windows form is either plainly inside
// double quotes for both shells or has nothing in it for a shell to read.
func TestWindowsFlagSurvivesBothShells(t *testing.T) {
	for _, id := range []string{
		hostileID, "<a'&calc&'$@x>", "<%PATH%@x>", "<!v!@x>", `<a"&calc&"@x>`, "<a`b@x>",
		"<“;calc;”@x>", "<a\nb@x>", `trailing\`,
	} {
		got := shellFlag("message-id", id, "windows")
		encoded, ok := strings.CutPrefix(got, "--message-id-b64 ")
		if !ok || strings.Trim(encoded, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
			t.Fatalf("%q: %s", id, got)
		}
		var back string
		if err := flagFromB64("message-id", &back, encoded); err != nil || back != id {
			t.Fatalf("%q came back as %q (%v)", id, back, err)
		}
	}
	both := "given"
	if flagFromB64("profile", &both, "eA") == nil || flagFromB64("profile", new(string), "*") == nil {
		t.Fatal("a doubled or broken value was accepted")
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

// A hit held only in another profile must be opened from that profile.
func TestPrintedReadCommandKeepsTheProfile(t *testing.T) {
	fx := newShellFixture(t)
	name := "old mail $archive"
	inbox := filepath.Join(fx.app.Root, "archive-dir", "ImapMail", "mail.example-1.test", "INBOX")
	if err := os.MkdirAll(filepath.Dir(inbox), 0o755); err != nil {
		t.Fatal(err)
	}
	ini, err := os.OpenFile(filepath.Join(fx.app.Root, "profiles.ini"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(ini, "[Profile1]\nName=%s\nIsRelative=1\nPath=archive-dir\n", name)
	ini.Close()
	if err := os.WriteFile(filepath.Join(fx.app.Root, "archive-dir", "prefs.js"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	writeMbox(t, inbox, rawMessage("archived$notice", "Locker rent receipt", "Kept in the old profile.\r\n\r\n"))
	fx.profile = name
	fx.ingest(t)

	m := fx.hit(t, "locker rent")
	if out := fx.sh(t, m.Read); !strings.Contains(out, "Kept in the old profile") {
		t.Fatalf("%s:\n%s", m.Read, out)
	}
	// The line Windows would print uses only the encoded flags here, so any
	// shell can check that tb reads them back.
	encoded := readCommand(m.MessageID, name, "windows")
	if !strings.Contains(encoded, "--profile-b64 ") || !strings.Contains(encoded, "--message-id-b64 ") {
		t.Fatalf("windows form: %s", encoded)
	}
	if out := fx.sh(t, encoded); !strings.Contains(out, "Kept in the old profile") {
		t.Fatalf("%s:\n%s", encoded, out)
	}
}

// A profile given by directory, not listed in profiles.ini, must resolve again.
func TestProfileSelectorResolvesAgain(t *testing.T) {
	fx := newQueryFixture(t)
	for _, given := range []string{fx.profile, t.TempDir()} {
		p, err := fx.app.resolveProfile(given)
		if err != nil {
			t.Fatal(err)
		}
		again, err := fx.app.resolveProfile(fx.app.profileSelector(p))
		if err != nil || again.Name != p.Name || again.AbsolutePath != p.AbsolutePath {
			t.Fatalf("%s: %+v then %+v (%v)", given, p, again, err)
		}
	}
}

// The first search of a new or cleared index scans the files directly. It owes
// the same bodies, and the same reasons for having none.
func TestBodyOnFirstSearchBeforeIndexing(t *testing.T) {
	fx := newShellFixture(t)
	appendMessage(t, fx.inbox, rawMessage("headers$only", "Passbook courier notice", "\r\n"))
	appendMessage(t, fx.inbox, rawMessage("stored$body", "Cheque book dispatched", "Your parcel left the branch.\r\n\r\n"))

	res, _ := fx.query(t, queryRequest{Query: "passbook courier", NoRefresh: true, WithBody: true})
	if res.Count != 1 || res.Coverage.Ingest != "none (cache empty; scanned mailbox files directly)" {
		t.Fatalf("not the direct scan: %+v %+v", res.Coverage, res.Messages)
	}
	if m := res.Messages[0]; m.Body != "" || m.BodyMissing != bodyNotStored {
		t.Fatalf("body %q, body_missing %q", m.Body, m.BodyMissing)
	}
	if out := fx.sh(t, res.Messages[0].Read); !strings.Contains(out, "("+bodyNotStored+")") {
		t.Fatalf("%s:\n%s", res.Messages[0].Read, out)
	}
	res, _ = fx.query(t, queryRequest{Query: "cheque dispatched", NoRefresh: true, WithBody: true})
	if res.Count != 1 || !strings.Contains(res.Messages[0].Body, "parcel left") {
		t.Fatalf("stored body: %+v", res.Messages)
	}
}

// The index holds To and Cc as one list; a read answered from it must not call
// a copied recipient a direct one.
func TestIndexedOnlyReadDoesNotCallCcTo(t *testing.T) {
	fx := newShellFixture(t)
	appendMessage(t, fx.inbox, strings.Replace(rawMessage("copied$notice", "Statement dispatched", "Sent by post.\r\n\r\n"),
		"Subject:", "Cc: copied@example.test\r\nSubject:", 1))
	fx.ingest(t)
	rewrite(t, fx.inbox, rawMessage("other", "Branch holiday list", "Closed on Sunday.\r\n\r\n"))

	m := fx.hit(t, "statement dispatched")
	out := fx.sh(t, m.Read)
	if !strings.Contains(out, "Recipients (To and Cc): alias@example.test, copied@example.test\n") ||
		strings.Contains(out, "\nTo:") || strings.Contains(out, "\nCc:") {
		t.Fatalf("%s:\n%s", m.Read, out)
	}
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
		"message no longer in mailbox; indexed text follows",
		"Subject: Debit card returned undelivered", "Message-ID: " + m.MessageID, "Folder: " + m.Folder,
		"(" + bodyNotOnDisk + ")", "not the stored message", "could not find the address",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("%s: output lacks %q:\n%s", m.Read, want, out)
		}
	}
	if threaded := fx.sh(t, m.Read+" --thread"); !strings.Contains(threaded, "("+bodyNotOnDisk+")") ||
		!strings.Contains(threaded, "message no longer in mailbox; indexed text follows") {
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

func TestDeletedMessageSkipsUnchangedFolders(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	sent := filepath.Join(filepath.Dir(fx.inbox), "Sent")
	appendMessage(t, fx.inbox, rawMessage("deleted-alert", "Account alert notice", "Synthetic withdrawal alert for forty units.\r\n\r\n"))
	rewrite(t, archive, rawMessage("arch-1", "Old receipt", "Receipt text.\r\n\r\n"))
	rewrite(t, sent, rawMessage("sent-1", "Greeting", "Hello.\r\n\r\n"))
	fx.ingest(t)

	// Delete the message from its indexed folder without touching Archive or Sent.
	rewrite(t, fx.inbox, rawMessage("other", "Branch notice", "Closed on Sunday.\r\n\r\n"))

	m := fx.hit(t, "synthetic withdrawal alert")
	out := fx.sh(t, m.Read)
	for _, want := range []string{
		"message no longer in mailbox; indexed text follows",
		"checked 0 changed folder(s), skipped 3 unchanged folder(s)",
		"another copy in a skipped folder was not checked",
		"synthetic withdrawal alert for forty units",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("%s: output lacks %q:\n%s", m.Read, want, out)
		}
	}
}

func TestDeletedIndexedCopyStatesSkippedFolderCaveat(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	dup := rawMessage("dup-copy", "Shared receipt notice", "Duplicate copy text kept in both folders.\r\n\r\n")
	appendMessage(t, fx.inbox, dup)
	rewrite(t, archive, dup)
	fx.ingest(t)

	// Delete the indexed copy (whichever folder the index recorded) without
	// touching the other folder that still holds the duplicate.
	m := fx.hit(t, "duplicate copy text")
	indexedPath := fx.inbox
	if strings.HasSuffix(m.Folder, "/Archive") {
		indexedPath = archive
	}
	rewrite(t, indexedPath, rawMessage("other", "Branch notice", "Closed on Sunday.\r\n\r\n"))

	out := fx.sh(t, m.Read)
	for _, want := range []string{
		"message no longer in mailbox; indexed text follows",
		"another copy in a skipped folder was not checked",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("%s: output lacks %q:\n%s", m.Read, want, out)
		}
	}
}

func TestExpungedSourceRecordFallsThroughToMovedFolder(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	moved := rawMessage("expunged-move", "Courier update", "Live copy stored in Archive.\r\n\r\n")
	appendMessage(t, fx.inbox, moved)
	rewrite(t, archive, rawMessage("arch-1", "Old receipt", "Receipt text.\r\n\r\n"))
	fx.ingest(t)

	// Simulate a pre-compaction Thunderbird move: source keeps an expunged
	// record (X-Mozilla-Status: 0008), destination gets the live copy.
	expunged := strings.Replace(moved, "Subject:", "X-Mozilla-Status: 0008\r\nSubject:", 1)
	rewrite(t, fx.inbox, expunged)
	appendMessage(t, archive, moved)

	out := fx.sh(t, "tb read --message-id '<expunged-move@bank.example.test>' --profile 'watch-profile'")
	for _, want := range []string{
		`Note: message no longer in indexed folder "ImapMail/mail.example-1.test/INBOX"; found in "ImapMail/mail.example-1.test/Archive" after checking 1 changed folder(s)`,
		"Folder: ImapMail/mail.example-1.test/Archive",
		"Live copy stored in Archive.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expunged move read lacks %q:\n%s", want, out)
		}
	}
}

func TestMovedMessageCountsOnlyOpenedFolders(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	sent := filepath.Join(filepath.Dir(fx.inbox), "Sent")
	moved := rawMessage("opened-count", "Parcel dispatch note", "Found in first changed folder.\r\n\r\n")
	appendMessage(t, fx.inbox, moved)
	rewrite(t, archive, rawMessage("arch-1", "Old receipt", "Receipt text.\r\n\r\n"))
	rewrite(t, sent, rawMessage("sent-1", "Greeting", "Hello.\r\n\r\n"))
	fx.ingest(t)

	// Modify both Archive and Sent so there are two changed candidates; the
	// match sits in Archive, so the default read should stop after 1 folder.
	rewrite(t, fx.inbox, rawMessage("other", "Branch notice", "Closed on Sunday.\r\n\r\n"))
	appendMessage(t, archive, moved)
	appendMessage(t, sent, rawMessage("sent-2", "Followup", "Unrelated.\r\n\r\n"))

	out := fx.sh(t, "tb read --message-id '<opened-count@bank.example.test>' --profile 'watch-profile'")
	want := `after checking 1 changed folder(s) (1 unchanged folder(s) skipped).`
	if !strings.Contains(out, want) {
		t.Fatalf("expected opened count %q:\n%s", want, out)
	}
	if strings.Contains(out, "after checking 2 changed folder(s)") {
		t.Fatalf("move note overcounted unopened candidate folders:\n%s", out)
	}
}

func TestMovedMessageFoundInChangedFolder(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	sent := filepath.Join(filepath.Dir(fx.inbox), "Sent")
	moved := rawMessage("moved-notice", "Parcel tracking update", "Your parcel arrived at the depot.\r\n\r\n")
	appendMessage(t, fx.inbox, moved)
	rewrite(t, archive, rawMessage("arch-1", "Old receipt", "Receipt text.\r\n\r\n"))
	rewrite(t, sent, rawMessage("sent-1", "Greeting", "Hello.\r\n\r\n"))
	fx.ingest(t)

	// Move the message from INBOX to Archive without re-indexing; leave Sent
	// and the second account's INBOX untouched.
	rewrite(t, fx.inbox, rawMessage("other", "Branch notice", "Closed on Sunday.\r\n\r\n"))
	appendMessage(t, archive, moved)

	out := fx.sh(t, "tb read --message-id '<moved-notice@bank.example.test>' --profile 'watch-profile'")
	for _, want := range []string{
		`Note: message no longer in indexed folder "ImapMail/mail.example-1.test/INBOX"; found in "ImapMail/mail.example-1.test/Archive" after checking 1 changed folder(s) (2 unchanged folder(s) skipped).`,
		"Your parcel arrived at the depot.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("moved message read lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "message no longer in mailbox; indexed text follows") {
		t.Fatalf("moved message should be read from disk, not marked missing:\n%s", out)
	}
}

func TestDeletedMessageWhenIndexedFolderRemoved(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	appendMessage(t, fx.inbox, rawMessage("stay-1", "Branch notice", "Closed on Sunday.\r\n\r\n"))
	rewrite(t, archive, rawMessage("gone-folder-msg", "Archived reminder", "Synthetic reminder text for renewal.\r\n\r\n"))
	fx.ingest(t)

	if err := os.Remove(archive); err != nil {
		t.Fatalf("remove archive: %v", err)
	}

	m := fx.hit(t, "synthetic reminder renewal")
	out := fx.sh(t, m.Read)
	for _, want := range []string{
		"message no longer in mailbox; indexed text follows",
		"is no longer present",
		"skipped 2 unchanged folder(s)",
		"synthetic reminder text for renewal",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("%s: output lacks %q:\n%s", m.Read, want, out)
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

func TestExpungedOnlyMessageReadByID(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	original := rawMessage("expunged-only-id", "Local invoice", "Full Stored Body With Case.\r\n\r\n")
	appendMessage(t, fx.inbox, original)
	rewrite(t, archive, rawMessage("arch-1", "Old receipt", "Receipt text.\r\n\r\n"))
	fx.ingest(t)

	// Mark deleted without compacting; no other copy exists.
	expunged := strings.Replace(original, "Subject:", "X-Mozilla-Status: 0008\r\nSubject:", 1)
	rewrite(t, fx.inbox, expunged)

	out := fx.sh(t, "tb read --message-id '<expunged-only-id@bank.example.test>' --profile 'watch-profile'")
	for _, want := range []string{
		`Note: message is marked deleted in "ImapMail/mail.example-1.test/INBOX" and not yet compacted; no live copy was found`,
		"Full Stored Body With Case.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expunged-only --message-id read lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "message no longer in mailbox; indexed text follows") {
		t.Fatalf("expunged-only --message-id fell back to indexed text:\n%s", out)
	}
}

func TestExpungedOnlyMessageReadByQuery(t *testing.T) {
	fx := newShellFixture(t)
	original := rawMessage("expunged-only-query", "Deleted notice", "UniqueUncompactedQueryToken body.\r\n\r\n")
	expunged := strings.Replace(original, "Subject:", "X-Mozilla-Status: 0008\r\nSubject:", 1)
	rewrite(t, fx.inbox, expunged)

	out := fx.sh(t, "tb read --folder INBOX --query 'UniqueUncompactedQueryToken' --profile 'watch-profile'")
	for _, want := range []string{
		`Note: message is marked deleted in "ImapMail/mail.example-1.test/INBOX" and not yet compacted; no live copy was found.`,
		"UniqueUncompactedQueryToken body.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expunged-only --query read lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "No matches") {
		t.Fatalf("expunged-only --query returned no matches:\n%s", out)
	}
}

func TestExpungedEarlierMessageIncludedInThread(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	first := rawMessage("thread-first", "Project Schedule", "Earlier Deleted Message Body.\r\n\r\n")
	second := strings.Replace(
		rawMessage("thread-second", "Re: Project Schedule", "Later Live Reply Body.\r\n\r\n"),
		"Subject:",
		"In-Reply-To: <thread-first@bank.example.test>\r\nReferences: <thread-first@bank.example.test>\r\nSubject:",
		1,
	)
	rewrite(t, fx.inbox, first+second)
	rewrite(t, archive, rawMessage("arch-1", "Old receipt", "Receipt text.\r\n\r\n"))
	fx.ingest(t)

	// Mark the earlier message deleted without compacting; reply stays live.
	firstExpunged := strings.Replace(first, "Subject:", "X-Mozilla-Status: 0008\r\nSubject:", 1)
	rewrite(t, fx.inbox, firstExpunged+second)

	out := fx.sh(t, "tb read --message-id '<thread-second@bank.example.test>' --thread --profile 'watch-profile'")
	for _, want := range []string{
		`Note: message is marked deleted in "ImapMail/mail.example-1.test/INBOX" and not yet compacted; no live copy was found.`,
		"Earlier Deleted Message Body.",
		"Later Live Reply Body.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("thread read with expunged earlier message lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "so every folder in scope was read") {
		t.Fatalf("thread read fell back to scanning every folder in scope:\n%s", out)
	}
}

func markDeleted(raw string) string {
	return strings.Replace(raw, "Subject:", "X-Mozilla-Status: 0008\r\nSubject:", 1)
}

func withoutMessageID(t *testing.T, raw string) string {
	t.Helper()
	start := strings.Index(raw, "Message-ID:")
	if start < 0 {
		t.Fatalf("fixture has no Message-ID header:\n%s", raw)
	}
	end := start + strings.Index(raw[start:], "\n") + 1
	return raw[:start] + raw[end:]
}

// A live match must not hide a different message that only survives as a
// deleted record, while a moved message is still shown once, from its live copy.
func TestQueryShowsDeletedMessagesBesideLiveMatches(t *testing.T) {
	fx := newShellFixture(t)
	archive := filepath.Join(filepath.Dir(fx.inbox), "Archive")
	deleted := rawMessage("mixed-deleted", "Deleted notice", "SharedToken deleted body.\r\n\r\n")
	live := rawMessage("mixed-live", "Live notice", "SharedToken live body.\r\n\r\n")
	moved := rawMessage("mixed-moved", "Moved notice", "SharedToken moved body.\r\n\r\n")
	bare := withoutMessageID(t, rawMessage("mixed-bare", "Bare notice", "SharedToken bare body.\r\n\r\n"))
	rewrite(t, fx.inbox, markDeleted(deleted)+markDeleted(moved)+markDeleted(bare)+live)
	rewrite(t, archive, moved+bare)

	read := "tb read --folder 'mail.example-1.test' --query 'SharedToken' --profile 'watch-profile'"
	const label = "is marked deleted in"

	out := fx.sh(t, read+" --limit 10")
	for _, body := range []string{"deleted body.", "live body.", "moved body.", "bare body."} {
		if got := strings.Count(out, "SharedToken "+body); got != 1 {
			t.Fatalf("%q printed %d times, want once:\n%s", body, got, out)
		}
	}
	if got := strings.Count(out, label); got != 1 {
		t.Fatalf("%d deletion notes, want one for the deleted message:\n%s", got, out)
	}
	if strings.Index(out, "deleted body.") < strings.Index(out, label) {
		t.Fatalf("deleted message is printed without its note:\n%s", out)
	}

	// Live matches take the limit first: three fill it, so nothing deleted shows.
	out = fx.sh(t, read+" --limit 3")
	if strings.Contains(out, label) || strings.Contains(out, "deleted body.") {
		t.Fatalf("deleted message printed past the limit:\n%s", out)
	}
}
