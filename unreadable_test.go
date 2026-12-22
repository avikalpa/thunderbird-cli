package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A folder that lost its separator lines: every message before the first
// "From " line is on disk but cannot be parsed. tb used to skip them, record the
// folder as fully indexed, and answer "verified: no match" for any of them.

var damageTime = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

// unseparated is a message without its "From " line.
func unseparated(id, subject string) string {
	_, rest, _ := strings.Cut(datedMessage(id, "Lost <lost@school.example>", subject, damageTime), "\n")
	return rest
}

func separated(id, subject string) string {
	return datedMessage(id, "Kept <kept@school.example>", subject, damageTime)
}

func (fx queryFixture) trash() string { return filepath.Join(filepath.Dir(fx.inbox), "Trash") }

// rewrite replaces a folder's contents and makes sure its mtime moves.
func rewrite(t *testing.T, path string, msgs ...string) {
	t.Helper()
	writeMbox(t, path, msgs...)
	later := time.Now().Add(4 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

func damagedFixture(t *testing.T) queryFixture {
	t.Helper()
	fx := newQueryFixture(t)
	mailClientRunningFn = func(Profile) bool { return true }
	writeMbox(t, fx.trash(),
		unseparated("lost-one", "Scholarship decision"),
		unseparated("lost-two", "Interview slot"),
		separated("kept", "Newsletter"))
	fx.ingest(t)
	return fx
}

func wantUnreadable(t *testing.T, res resultJSON, messages int) unreadableFolder {
	t.Helper()
	if res.Coverage == nil || len(res.Coverage.Unreadable) != 1 {
		t.Fatalf("want one folder with unreadable messages: %+v", res.Coverage)
	}
	u := res.Coverage.Unreadable[0]
	if !strings.HasSuffix(u.Folder, "Trash") || u.Messages != messages || u.Bytes == 0 {
		t.Fatalf("unreadable = %+v, want %d message(s) in Trash", u, messages)
	}
	return u
}

func TestDamagedFolderIsNeverCalledComplete(t *testing.T) {
	fx := damagedFixture(t)
	// Twice: the count must survive a query that finds the index current.
	for range 2 {
		res, err := fx.query(t, queryRequest{Query: "scholarship"})
		if !errors.Is(err, errCoverageUnverified) || res.Outcome != outcomeUnverified || res.Coverage.State != coverageUnverified {
			t.Fatalf("empty answer over a damaged folder looked authoritative: %v %+v", err, res.Coverage)
		}
		wantUnreadable(t, res, 2)
		if res.Coverage.FoldersCurrent != res.Coverage.Folders-1 {
			t.Fatalf("damaged folder counted as indexed: %+v", res.Coverage)
		}
	}
	// The readable message behind the damage is found, and the result still
	// says the search was not complete.
	res, err := fx.query(t, queryRequest{Query: "newsletter", WithBody: true})
	if err != nil || res.Count != 1 {
		t.Fatalf("lost the readable message: %v %+v", err, res)
	}
	if !strings.Contains(res.Messages[0].Body, "body of Newsletter") {
		t.Fatalf("body of the message behind the damage was not read: %+v", res.Messages[0])
	}
	wantUnreadable(t, res, 2)
}

func TestRepairedFolderIsIndexedAgain(t *testing.T) {
	fx := damagedFixture(t)
	rewrite(t, fx.trash(),
		separated("lost-one", "Scholarship decision"),
		separated("lost-two", "Interview slot"),
		separated("kept", "Newsletter"))
	res, err := fx.query(t, queryRequest{Query: "scholarship"})
	if err != nil || res.Count != 1 {
		t.Fatalf("repaired message not indexed: %v %+v", err, res)
	}
	if res.Coverage.State != coverageVerified || len(res.Coverage.Unreadable) != 0 {
		t.Fatalf("repaired folder still reported damaged: %+v", res.Coverage)
	}
}

// New mail appended to a damaged folder must not let an append-only ingest drop
// the record of the damage.
func TestAppendToDamagedFolderKeepsTheCount(t *testing.T) {
	fx := damagedFixture(t)
	appendMessage(t, fx.trash(), separated("late", "Late arrival"))
	res, err := fx.query(t, queryRequest{Query: "late arrival"})
	if err != nil || res.Count != 1 {
		t.Fatalf("appended message missed: %v %+v", err, res)
	}
	wantUnreadable(t, res, 2)
}

func TestUnparsableHeadersAreCounted(t *testing.T) {
	fx := newQueryFixture(t)
	mailClientRunningFn = func(Profile) bool { return true }
	writeMbox(t, fx.trash(),
		"From - Mon Nov  2 09:00:00 2026\r\nthis line is not a header\r\n\r\nbody\r\n\r\n",
		separated("kept", "Newsletter"))
	fx.ingest(t)
	res, err := fx.query(t, queryRequest{Query: "scholarship"})
	if !errors.Is(err, errCoverageUnverified) {
		t.Fatalf("err = %v", err)
	}
	wantUnreadable(t, res, 1)

	// An append-only ingest of a clean folder counts new damage too.
	appendMessage(t, fx.inbox, "From - Mon Nov  2 09:00:00 2026\r\nalso not a header\r\n\r\nbody\r\n\r\n")
	res, _ = fx.query(t, queryRequest{Query: "scholarship"})
	if len(res.Coverage.Unreadable) != 2 {
		t.Fatalf("damage in appended mail not recorded: %+v", res.Coverage)
	}
}

func TestDamageOutsideTheAccountDoesNotTaintIt(t *testing.T) {
	fx := damagedFixture(t)
	res, err := fx.query(t, queryRequest{Query: "scholarship", Account: "second@example.test"})
	if err != nil || res.Coverage.State != coverageVerified || res.Outcome != outcomeNoMatch {
		t.Fatalf("another account's damage made this one unverified: %v %+v", err, res.Coverage)
	}
}

func TestAcceptedDamageIsPartialNotVerified(t *testing.T) {
	fx := damagedFixture(t)
	res, _ := fx.query(t, queryRequest{Query: "scholarship"})
	folder := wantUnreadable(t, res, 2).Folder

	t.Setenv("TB_ACCEPT_UNREADABLE", "some/other, "+folder)
	res, err := fx.query(t, queryRequest{Query: "scholarship"})
	if err != nil || res.Outcome != outcomeNoMatch || res.Coverage.State != coveragePartial {
		t.Fatalf("accepted damage: err %v, outcome %q, coverage %+v", err, res.Outcome, res.Coverage)
	}
	if !wantUnreadable(t, res, 2).Accepted {
		t.Fatal("accepted folder not marked")
	}
	// Acceptance covers the folder it names and no other.
	t.Setenv("TB_ACCEPT_UNREADABLE", "ImapMail/mail.example.test/Trash")
	res, err = fx.query(t, queryRequest{Query: "scholarship"})
	if !errors.Is(err, errCoverageUnverified) || res.Coverage.State != coverageUnverified {
		t.Fatalf("accepting another folder covered this one: %v %+v", err, res.Coverage)
	}
}

func TestPlainSearchWarnsAboutDamage(t *testing.T) {
	fx := damagedFixture(t)
	var err error
	out := captureStdout(t, func() {
		err = fx.app.search("scholarship", fx.profile, "", "", 10, true, time.Time{}, time.Time{}, false, false, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "No matches.") || !strings.Contains(out, "about 2 message(s)") || !strings.Contains(out, "Trash") {
		t.Fatalf("search said nothing about unreadable mail: %q", out)
	}
}

func TestIndexFromBeforeDamageTrackingIsRescanned(t *testing.T) {
	fx := damagedFixture(t)
	profile, _ := fx.app.resolveProfile(fx.profile)
	store, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(fx.trash())
	old := strings.Replace(folderFingerprint(fi.ModTime(), fi.Size()), "v4|", "v3|", 1)
	if err := store.SetMeta(t.Context(), fingerprintKey(profile.Name, fx.trash()), old); err != nil {
		t.Fatal(err)
	}
	store.Close()
	res, _ := fx.query(t, queryRequest{Query: "scholarship"})
	wantUnreadable(t, res, 2)
}

func TestMailboxReaderCountsTheUnseparatedStart(t *testing.T) {
	long := "X-Long: " + strings.Repeat("y", 3*mboxBufferSize) + "From not-a-separator\r\n"
	cases := []struct {
		name, in string
		messages int
		bytes    int
		readable int
	}{
		{"empty", "", 0, 0, 0},
		{"blank lines", "\r\n\r\n" + separated("a", "A"), 0, 0, 1},
		{"clean", separated("a", "A"), 0, 0, 1},
		{"damaged start", unseparated("a", "A") + separated("b", "B"), 1, len(unseparated("a", "A")), 1},
		{"long line", long + separated("b", "B"), 1, len(long), 1},
		{"nothing readable", unseparated("a", "A") + unseparated("b", "B"), 2, len(unseparated("a", "A") + unseparated("b", "B")), 0},
		{"no final newline", "junk", 1, 4, 0},
	}
	for _, c := range cases {
		msgs, damage, err := scanMailboxReader(strings.NewReader(c.in), Mailbox{Name: c.name}, func(string) bool { return true }, 0, time.Time{}, time.Time{}, 0, "", 0)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if damage.Messages != c.messages || damage.Bytes != int64(c.bytes) || len(msgs) != c.readable {
			t.Errorf("%s: damage %+v, %d readable; want %d message(s), %d bytes, %d readable", c.name, damage, len(msgs), c.messages, c.bytes, c.readable)
		}
	}
}

type failingReader struct{ r io.Reader }

func (f *failingReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		return n, errors.New("disk error")
	}
	return n, err
}

// A read that fails part way must not look like the end of the folder.
func TestReadErrorIsNotAnEndOfFolder(t *testing.T) {
	whole := separated("a", "A") + separated("b", "B")
	for _, cut := range []int{20, len(separated("a", "A")) + 80, len(whole)} {
		r := &failingReader{bytes.NewReader([]byte(whole[:cut]))}
		_, _, err := scanMailboxReader(r, Mailbox{Name: "x"}, func(string) bool { return true }, 0, time.Time{}, time.Time{}, 0, "", 0)
		if err == nil {
			t.Errorf("cut at %d: read error swallowed", cut)
		}
	}
}

func TestDottedFolderWithDamagedStartIsListed(t *testing.T) {
	fx := newQueryFixture(t)
	dotted := filepath.Join(filepath.Dir(fx.inbox), "Receipts.2026")
	writeMbox(t, dotted, unseparated("a", "A"))
	writeMbox(t, dotted+".msf", "summary")
	profile, _ := fx.app.resolveProfile(fx.profile)
	boxes, err := fx.app.listMailboxes(profile)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, b := range boxes {
		if strings.HasSuffix(b.Name, ".msf") {
			t.Fatalf("summary file listed as a folder: %s", b.Name)
		}
		found = found || strings.HasSuffix(b.Name, "Receipts.2026")
	}
	if !found {
		t.Fatal("damaged dotted folder is invisible to every search")
	}
}
