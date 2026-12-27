package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// lostMail is a message as it lies in a folder that lost its separator lines.
// Everything in it is invented.
func lostMail(id, subject, body string, extra ...string) string {
	head := []string{
		"Received: from mx.school.example by inbox.example.test;",
		"\tMon, 2 Nov 2026 09:00:00 +0000",
		"Return-Path: <office@school.example>",
		"From: Office <office@school.example>",
		"To: alias@example.test",
		"Subject: " + subject,
		"Message-ID: <" + id + "@example.test>",
		"Date: Mon, 02 Nov 2026 09:00:00 +0000",
	}
	head = append(head, extra...)
	return strings.Join(head, "\r\n") + "\r\n\r\n" + body + "\r\n"
}

const keptSubject = "Newsletter"

func keptMail() string { return separated("kept", keptSubject) }

// recoverFixture is a profile whose Trash holds the given bytes, with a date in
// the past and an index file beside it.
func recoverFixture(t *testing.T, content ...string) queryFixture {
	t.Helper()
	fx := newQueryFixture(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	writeMbox(t, fx.trash(), content...)
	old := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(fx.trash(), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fx.trash()+".msf", []byte("invented index"), 0o600); err != nil {
		t.Fatal(err)
	}
	return fx
}

const trashName = "ImapMail/mail.example-1.test/Trash"

func (fx queryFixture) recover(t *testing.T, req recoverRequest) (recoverReport, error) {
	t.Helper()
	req.Profile, req.JSON = fx.profile, true
	if req.Folder == "" {
		req.Folder = filepath.FromSlash(trashName)
	}
	var rErr error
	out := captureStdout(t, func() { rErr = fx.app.recoverMail(req) })
	var rep recoverReport
	if out != "" {
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("decode %q: %v (%v)", out, err, rErr)
		}
	}
	return rep, rErr
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// snapshot is everything a refusal must leave alone.
func snapshot(t *testing.T, path string) func() {
	t.Helper()
	content := readFile(t, path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if !bytes.Equal(readFile(t, path), content) {
			t.Fatal("the folder was changed")
		}
		now, err := os.Stat(path)
		if err != nil || !now.ModTime().Equal(info.ModTime()) {
			t.Fatalf("the folder's date moved: %v", err)
		}
		if left, _ := filepath.Glob(path + ".tb-recover-*"); len(left) != 0 {
			t.Fatalf("temporary file left behind: %v", left)
		}
	}
}

func standardLost() []string {
	return []string{
		lostMail("one", "Scholarship decision", "From the office: you are in.\r\n>From an older note\r\nbye\r\n"),
		lostMail("two", "Interview slot", "Tuesday at ten.\r\n"),
		keptMail(),
	}
}

func recoveredSubjects(rep recoverReport) string {
	var out []string
	for _, m := range rep.Messages {
		out = append(out, m.Subject)
	}
	return strings.Join(out, "|")
}

func TestRecoverReportsWithoutWriting(t *testing.T) {
	fx := recoverFixture(t, standardLost()...)
	unchanged := snapshot(t, fx.trash())
	rep, err := fx.recover(t, recoverRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.State != recoverRecoverable || recoveredSubjects(rep) != "Scholarship decision|Interview slot" || rep.EscapedLines != 1 || rep.MessageIDLines != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.Backup != "" || !strings.Contains(rep.Next, "--apply") || len(rep.Blockers) != 0 {
		t.Fatalf("dry run = %+v", rep)
	}
	unchanged()
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_STATE_HOME"), "tb", "recover")); !os.IsNotExist(err) {
		t.Fatalf("dry run made a backup: %v", err)
	}
}

func TestRecoverAddsSeparatorsAndSearchFindsTheMail(t *testing.T) {
	for _, eol := range []string{"\r\n", "\n"} {
		t.Run(strings.ReplaceAll(strings.ReplaceAll(eol, "\r", "CR"), "\n", "LF"), func(t *testing.T) {
			content := standardLost()
			for i := range content {
				content[i] = strings.ReplaceAll(content[i], "\r\n", eol)
			}
			fx := recoverFixture(t, content...)
			fx.ingest(t)
			before := readFile(t, fx.trash())
			info, _ := os.Stat(fx.trash())

			rep, err := fx.recover(t, recoverRequest{Apply: true})
			if err != nil {
				t.Fatalf("%v: %+v", err, rep)
			}
			if rep.State != recoverDone || len(rep.Messages) != 2 {
				t.Fatalf("report = %+v", rep)
			}
			after := readFile(t, fx.trash())
			sep := "From - Mon Nov  2 09:00:00 2026" + eol
			// Taking out exactly what was added gives the original back.
			undone := strings.Replace(string(after), sep, "", 1)
			undone = strings.Replace(undone, eol+sep, "", 1)
			undone = strings.Replace(undone, eol+">From the office", eol+"From the office", 1)
			if undone != string(before) {
				t.Fatalf("edit is not only separators and escapes:\n%q", after)
			}
			now, _ := os.Stat(fx.trash())
			if !now.ModTime().Equal(info.ModTime()) || now.Mode() != info.Mode() {
				t.Fatalf("date or mode changed: %v %v", now.ModTime(), now.Mode())
			}
			if !bytes.Equal(readFile(t, filepath.Join(rep.Backup, "Trash")), before) {
				t.Fatal("backup is not the original")
			}
			if string(readFile(t, filepath.Join(rep.Backup, "Trash.msf"))) != "invented index" || string(readFile(t, fx.trash()+".msf")) != "invented index" {
				t.Fatal("index not backed up, or changed")
			}
			if !strings.Contains(string(readFile(t, filepath.Join(rep.Backup, "SHA256SUMS"))), "  Trash\n") {
				t.Fatal("no checksum")
			}
			if st, _ := os.Stat(rep.Backup); st.Mode().Perm() != 0o700 {
				t.Fatalf("backup is readable by others: %v", st.Mode())
			}

			for _, q := range []string{"scholarship", "interview", "newsletter"} {
				res, err := fx.query(t, queryRequest{Query: q, NoRefresh: true})
				if err != nil || res.Count != 1 {
					t.Fatalf("%s not found after recovery: %v %+v", q, err, res)
				}
				if len(res.Coverage.Unreadable) != 0 {
					t.Fatalf("still reported unreadable: %+v", res.Coverage)
				}
			}
			again, err := fx.recover(t, recoverRequest{Apply: true})
			if err != nil || again.State != recoverNothing || again.Backup != "" {
				t.Fatalf("second run: %v %+v", err, again)
			}
		})
	}
}

// Headers that are part of a message must not cut it in two.
func TestRecoverKeepsAttachedAndPastedMessagesWhole(t *testing.T) {
	inner := lostMail("inner", "Attached original", "inner body\r\n")
	multipart := lostMail("outer", "Forward with attachment",
		"--XX\r\nContent-Type: text/plain\r\n\r\nsee attached\r\n\r\n--XX\r\nContent-Type: message/rfc822\r\n\r\n"+inner+"\r\n--XX--\r\n",
		"MIME-Version: 1.0", "Content-Type: multipart/mixed; boundary=\"XX\"")
	whole := lostMail("whole", "Bare attachment", inner, "MIME-Version: 1.0", "Content-Type: message/rfc822")
	pasted := lostMail("pasted", "Inline forward", "look:\r\n\r\n-------- Forwarded Message --------\r\nSubject: Old news\r\nDate: Sun, 01 Nov 2026 08:00:00 +0000\r\nFrom: someone@school.example\r\n\r\nold text\r\n")
	fx := recoverFixture(t, multipart, whole, pasted, keptMail())
	rep, err := fx.recover(t, recoverRequest{Apply: true})
	if err != nil {
		t.Fatalf("%v: %+v", err, rep)
	}
	if got := recoveredSubjects(rep); got != "Forward with attachment|Bare attachment|Inline forward" {
		t.Fatalf("messages = %q", got)
	}
	if len(rep.KeptInside) != 3 {
		t.Fatalf("kept inside = %+v", rep.KeptInside)
	}
}

// A draft saved by the client starts at Message-ID, and may follow the message
// before it with no blank line. It is a message of its own.
func TestRecoverSplitsADraftThatFollowsText(t *testing.T) {
	draft := "Message-ID: <draft@example.test>\r\nDate: Mon, 02 Nov 2026 10:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nFrom: alias@example.test\r\nSubject: Unsent reply\r\n" +
		"X-Mozilla-Draft-Info: internal/draft\r\nContent-Type: text/plain\r\n\r\nnot sent yet\r\n"
	first := strings.TrimRight(lostMail("one", "First", "<html>hello</html>\r\n"), "\r\n") + "\r\n"
	fx := recoverFixture(t, first, draft, keptMail())
	rep, err := fx.recover(t, recoverRequest{Apply: true})
	if err != nil || recoveredSubjects(rep) != "First|Unsent reply" {
		t.Fatalf("%v: %+v", err, rep)
	}
}

// Some stored sent mail has no delivery header at its top and starts at
// MIME-Version. A header given twice with one value, or one that may repeat, is
// no sign of a join.
func TestRecoverSplitsAtOtherProgramWrittenFirstLines(t *testing.T) {
	sent := "MIME-Version: 1.0\r\nDate: Mon, 02 Nov 2026 10:00:00 +0000\r\n" +
		"Message-ID: <sent@example.test>\r\nSubject: Sent copy\r\nFrom: alias@example.test\r\n" +
		"MIME-Version: 1.0\r\nDKIM-Signature: a=1\r\nDKIM-Signature: a=2\r\n" +
		"Content-Type: text/plain\r\n\r\nsent\r\n"
	fx := recoverFixture(t, lostMail("one", "First", "hello\r\n"), sent, keptMail())
	rep, err := fx.recover(t, recoverRequest{Apply: true})
	if err != nil || recoveredSubjects(rep) != "First|Sent copy" {
		t.Fatalf("%v: %+v", err, rep)
	}
}

// A truncated file starts in the middle of a message. That part stays where it
// is; the whole messages after it are recovered.
func TestRecoverLeavesTheFragmentAndSaysSo(t *testing.T) {
	fragment := "the end of a lost letter\r\nFrom here on it was cut\r\n\r\n"
	fx := recoverFixture(t, fragment, lostMail("one", "Scholarship decision", "yes\r\n"), keptMail())
	rep, err := fx.recover(t, recoverRequest{Apply: true})
	if err != nil {
		t.Fatalf("%v: %+v", err, rep)
	}
	if rep.FragmentBytes != len(fragment) || len(rep.Messages) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	fx.ingest(t)
	res, err := fx.query(t, queryRequest{Query: "scholarship"})
	if res.Count != 1 || len(res.Coverage.Unreadable) != 1 {
		t.Fatalf("fragment should still be reported: %v %+v", err, res.Coverage)
	}
	if !strings.HasPrefix(string(readFile(t, fx.trash())), "the end of a lost letter\r\n>From here on") {
		t.Fatal("fragment was not left in place")
	}
}

// A folder with a dot in its name that lost its first separator is not even
// listed; its exact name still reaches it.
func TestRecoverReachesAnUnlistedDottedFolder(t *testing.T) {
	fx := recoverFixture(t, keptMail())
	name := "ImapMail/mail.example-1.test/Receipts.2026"
	path := filepath.Join(filepath.Dir(fx.inbox), "Receipts.2026")
	writeMbox(t, path, lostMail("one", "Receipt", "paid\r\n"))
	rep, err := fx.recover(t, recoverRequest{Folder: filepath.FromSlash(name), Apply: true})
	if err != nil || rep.State != recoverDone {
		t.Fatalf("%v: %+v", err, rep)
	}
}

const copiedReceived = "Received: from relay.example.test by edge.example.test; Mon, 2 Nov 2026 08:00:00 +0000"

// Words about headers, or a second delivery line, are only a doubt where they
// could have moved a boundary: inside a letter, or at the top of each message.
func TestRecoverIsNotPutOffByHeaderTalkInsideALetter(t *testing.T) {
	talk := "About the headers:\r\n\r\n" + copiedReceived + "\r\n\r\nas you see.\r\n1\r\n2\r\n3\r\n4\r\nbye\r\n"
	hops := "Received: from a.example.test by b.example.test; Mon, 2 Nov 2026 09:00:07 +0000\r\n" + lostMail("hops", "Two hops", "x\r\n")
	fx := recoverFixture(t, lostMail("one", "First", talk), lostMail("two", "Second", "x\r\n"), hops, keptMail())
	rep, err := fx.recover(t, recoverRequest{Apply: true})
	if err != nil || recoveredSubjects(rep) != "First|Second|Two hops" {
		t.Fatalf("%v: %+v", err, rep)
	}
}

func TestRecoverRefusesWhenABoundaryIsInDoubt(t *testing.T) {
	first := lostMail("one", "First", "hello\r\n")
	cases := map[string]struct {
		content []string
		want    string
	}{
		"multipart never closes": {
			[]string{lostMail("one", "Cut off", "--YY\r\nContent-Type: text/plain\r\n\r\nhalf", "MIME-Version: 1.0", "Content-Type: multipart/mixed; boundary=YY"), lostMail("two", "Next", "x\r\n")},
			"never closes",
		},
		"quoted copy in a bounce": {
			[]string{lostMail("one", "Failure notice", "--- Below this line is a copy of the message.\r\n"), lostMail("two", "Copy", "x\r\n")},
			"copy quoted inside",
		},
		"text runs into the headers": {
			[]string{first, "Regards: the office\r\n", lostMail("two", "Next", "x\r\n")},
			"cannot tell which",
		},
		"delivered headers with no Date": {
			[]string{first, "\r\nReturn-Path: <a@school.example>\r\nFrom: a@school.example\r\nSubject: undated\r\n\r\nbody\r\n"},
			"no From or no Date",
		},
		"plain message with no delivery header": {
			[]string{first, "\r\nFrom: a@school.example\r\nDate: Mon, 02 Nov 2026 09:00:00 +0000\r\nMessage-ID: <p@example.test>\r\n\r\nbody\r\n"},
			"no delivery or MIME header",
		},
		"no complete message": {
			[]string{"only the tail of something\r\n\r\n"},
			"no complete message",
		},
		"separator of an unknown shape": {
			[]string{first, "From somebody\r\n" + lostMail("two", "Next", "x\r\n")},
			"not shaped like a separator",
		},
		// A letter that ends in a line shaped like a header, directly above
		// the next message.
		"letter ends in another subject": {
			[]string{lostMail("one", "First", "hello\r\n\r\nSubject: update"), lostMail("two", "Second", "x\r\n")},
			`two different "subject:"`,
		},
		"letter ends in another date": {
			[]string{lostMail("one", "First", "hello\r\n\r\nDate: Tuesday"), lostMail("two", "Second", "x\r\n")},
			`two different "date:"`,
		},
		"letter ends in a subject the next message lacks": {
			[]string{lostMail("one", "First", "hello\r\n\r\nSubject: update"), strings.Replace(lostMail("two", "Second", "x\r\n"), "Subject: Second\r\n", "", 1)},
			`a line starting "subject:" may be the end`,
		},
		"letter ends in a name the next message lacks": {
			[]string{lostMail("one", "First", "hello\r\n\r\nCc: the whole office"), lostMail("two", "Second", "x\r\n")},
			`a line starting "cc:" may be the end`,
		},
		// A letter about mail trouble that ends in a header it copied: the
		// words before it give it away.
		"copied return path": {
			[]string{lostMail("one", "SPF trouble", "This is the envelope sender of the failing message:\r\n\r\nReturn-Path: <bounce@first.example.test>"), lostMail("two", "Second", "x\r\n")},
			`two different "return-path:"`,
		},
		"copied received line": {
			[]string{lostMail("one", "Delivery trouble", "This is the header copied from the log:\r\n\r\n"+copiedReceived), lostMail("two", "Second", "x\r\n")},
			"end in a header it copied",
		},
		"copied MIME line": {
			[]string{lostMail("one", "Delivery trouble", "This is the header copied from the log:\r\n\r\nMIME-Version: 1.0"), lostMail("two", "Second", "x\r\n")},
			"end in a header it copied",
		},
		"copied line after a colon": {
			[]string{lostMail("one", "Trouble", "Here is what I saw:\r\n\r\n"+copiedReceived), lostMail("two", "Second", "x\r\n")},
			"end in a header it copied",
		},
		// The same with nothing said about it: the other messages show where
		// one begins.
		"unannounced received line": {
			[]string{lostMail("one", "First", "hello\r\n\r\n"+copiedReceived), lostMail("two", "Second", "x\r\n")},
			`first 1 header line(s) may be the end`,
		},
		"unannounced return path with the same address": {
			[]string{lostMail("one", "First", "hello\r\n\r\nReturn-Path: <office@school.example>"), lostMail("two", "Second", "x\r\n")},
			`first 1 header line(s) may be the end`,
		},
		"two unannounced received lines": {
			[]string{lostMail("one", "First", "hello\r\n\r\n"+copiedReceived+"\r\n"+copiedReceived), lostMail("two", "Second", "x\r\n")},
			`first 2 header line(s) may be the end`,
		},
		"two letters end the same way": {
			[]string{lostMail("one", "First", "hello\r\n\r\n"+copiedReceived), lostMail("two", "Second", "x\r\n\r\n"+copiedReceived), lostMail("three", "Third", "x\r\n"), lostMail("four", "Fourth", "x\r\n")},
			`first 1 header line(s) may be the end`,
		},
		"letter ends in the word received": {
			[]string{lostMail("one", "First", "hello\r\n\r\nReceived: two forms; one receipt"), lostMail("two", "Second", "x\r\n")},
			`a line starting "received:" may be the end`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx := recoverFixture(t, append(tc.content, keptMail())...)
			unchanged := snapshot(t, fx.trash())
			rep, err := fx.recover(t, recoverRequest{Apply: true})
			if err == nil || rep.State != recoverUnprovable || !strings.Contains(strings.Join(rep.Problems, "; "), tc.want) {
				t.Fatalf("want %q, got %v %+v", tc.want, err, rep)
			}
			if rep.Backup != "" {
				t.Fatal("nothing should have been started")
			}
			unchanged()
		})
	}
}

func TestRecoverRefusesWhenAProofFails(t *testing.T) {
	damage := map[string]struct {
		break_ func(string) string
		want   string
	}{
		"a changed byte": {func(s string) string { return strings.Replace(s, "Tuesday", "Thursday", 1) }, "does not give the original bytes"},
		"a lost tail":    {func(s string) string { return s[:len(s)-4] }, "does not give the original bytes"},
		"extra bytes":    {func(s string) string { return s + "more" }, "does not give the original bytes"},
	}
	for name, tc := range damage {
		t.Run(name, func(t *testing.T) {
			fx := recoverFixture(t, standardLost()...)
			unchanged := snapshot(t, fx.trash())
			orig := recoverAfterWriteFn
			t.Cleanup(func() { recoverAfterWriteFn = orig })
			recoverAfterWriteFn = func(tmp string) error {
				return os.WriteFile(tmp, []byte(tc.break_(string(readFile(t, tmp)))), 0o600)
			}
			rep, err := fx.recover(t, recoverRequest{Apply: true})
			if err == nil || rep.State != recoverRecoverable || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v %+v", err, rep)
			}
			unchanged()
		})
	}
}

// The reader proof stands on its own: insertions that leave a "From " line
// unescaped still undo cleanly, and must be caught.
func TestReaderProofCatchesAnUnescapedLine(t *testing.T) {
	content := lostMail("one", "First", "hello\r\n\r\nFrom the start\r\n")
	plan := planRecovery([]byte(content), time.Now())
	var kept []insertion
	for _, ins := range plan.insertions {
		if string(ins.Text) != ">" {
			kept = append(kept, ins)
		}
	}
	if len(kept) == len(plan.insertions) {
		t.Fatal("fixture has no escape")
	}
	plan.insertions = kept
	dir := t.TempDir()
	backup, out := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	writeMbox(t, backup, content)
	var buf bytes.Buffer
	if err := writeRecovered(&buf, plan, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	writeMbox(t, out, buf.String())
	if err := proveReversible(out, backup, plan.insertions); err != nil {
		t.Fatal(err)
	}
	if err := proveReadable(out, backup, plan); err == nil {
		t.Fatal("a message cut in two passed")
	}
}

func TestRecoverRefusesWhileAClientRuns(t *testing.T) {
	fx := recoverFixture(t, standardLost()...)
	unchanged := snapshot(t, fx.trash())
	mailClientRunningFn = func(Profile) bool { return true }
	rep, err := fx.recover(t, recoverRequest{})
	if err != nil || len(rep.Blockers) == 0 {
		t.Fatalf("dry run should report the block: %v %+v", err, rep)
	}
	rep, err = fx.recover(t, recoverRequest{Apply: true})
	if err == nil || !strings.Contains(err.Error(), "mail client is running") || rep.Backup != "" {
		t.Fatalf("got %v %+v", err, rep)
	}
	unchanged()
}

// The client may start, or the folder change, after the first checks.
func TestRecoverRefusesAtTheLastMoment(t *testing.T) {
	cases := map[string]struct {
		happen func(t *testing.T, folder string)
		want   string
	}{
		"client started": {func(*testing.T, string) { mailClientRunningFn = func(Profile) bool { return true } }, "mail client is running"},
		"mail arrived":   {func(t *testing.T, folder string) { appendMessage(t, folder, separated("late", "Late")) }, "changed while"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx := recoverFixture(t, standardLost()...)
			orig := recoverBeforeSwapFn
			t.Cleanup(func() { recoverBeforeSwapFn = orig })
			var check func()
			recoverBeforeSwapFn = func(folder string) error {
				tc.happen(t, folder)
				content := readFile(t, folder)
				check = func() {
					if !bytes.Equal(readFile(t, folder), content) {
						t.Fatal("the folder was replaced")
					}
				}
				return nil
			}
			rep, err := fx.recover(t, recoverRequest{Apply: true})
			if err == nil || !strings.Contains(err.Error(), tc.want) || rep.State == recoverDone {
				t.Fatalf("got %v %+v", err, rep)
			}
			check()
			if left, _ := filepath.Glob(fx.trash() + ".tb-recover-*"); len(left) != 0 {
				t.Fatalf("temporary file left: %v", left)
			}
		})
	}
}

func TestRecoverRefusesABackupInsideTheProfile(t *testing.T) {
	fx := recoverFixture(t, standardLost()...)
	unchanged := snapshot(t, fx.trash())
	_, err := fx.recover(t, recoverRequest{Apply: true, BackupDir: filepath.Join(filepath.Dir(fx.inbox), "keep")})
	if err == nil || !strings.Contains(err.Error(), "inside the mail profile") {
		t.Fatal(err)
	}
	unchanged()
}

func TestRecoverNeedsOneExactFolder(t *testing.T) {
	fx := recoverFixture(t, standardLost()...)
	for folder, want := range map[string]string{
		"mail.example": "matches",
		"nowhere":      "no folder matches",
	} {
		if _, err := fx.recover(t, recoverRequest{Folder: folder}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", folder, err)
		}
	}
	if err := os.Symlink(fx.trash(), filepath.Join(filepath.Dir(fx.trash()), "Linked")); err != nil {
		t.Skip(err)
	}
	if _, err := fx.recover(t, recoverRequest{Folder: "Linked", Apply: true}); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatal(err)
	}
}
