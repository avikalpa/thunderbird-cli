package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

const elsewhere = "so every folder in scope was read"

// readBoth is read with what tb reports beside the messages.
func (fx shellFixture) readBoth(t *testing.T, id string) (ids []string, out, info string) {
	t.Helper()
	cmd := exec.Command(fx.tb, "read", "--profile", fx.profile, "--message-id", "<"+id+"@example.test>", "--thread")
	cmd.Env = fx.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("tb read: %v\n%s%s", err, raw, stderr.String())
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "Message-ID: <"); ok {
			ids = append(ids, strings.TrimSuffix(strings.TrimRight(rest, "\r"), "@example.test>"))
		}
	}
	return ids, string(raw), stderr.String()
}

func claim(id, replyTo string, minute int) string {
	subject, headers := "Claim - status", ""
	if replyTo != "" {
		subject, headers = "Re: "+subject, "In-Reply-To: <"+replyTo+"@example.test>\r\n"
	}
	return scanMessage(id, "clerk@office.example", subject, scanDay.Add(time.Duration(minute)*time.Minute), headers, "text of "+id)
}

// A conversation in one folder of a profile with a second, unrelated one.
func indexedThread(t *testing.T) shellFixture {
	t.Helper()
	fx := newShellFixture(t)
	writeMbox(t, fx.inbox, claim("m1", "", 1), claim("m2", "m1", 2))
	fx.ingest(t)
	return fx
}

func TestThreadReadOpensOnlyTheFoldersTheIndexNames(t *testing.T) {
	// The subject holds a dash on its own, which the index has no word for.
	ids, out, info := indexedThread(t).readBoth(t, "m2")
	if !slices.Equal(ids, []string{"m1", "m2"}) || strings.Contains(out, elsewhere) {
		t.Fatalf("got %v\n%s", ids, out)
	}
	if !strings.Contains(info, "read from 1 of 2 folder(s), chosen by the search index") {
		t.Fatalf("the index did not choose:\n%s", info)
	}
}

// Mail that arrived after the last indexing is in a folder the index does not
// name for the conversation.
func TestThreadReadOpensFoldersChangedSinceIndexing(t *testing.T) {
	fx := indexedThread(t)
	writeMbox(t, fx.second, claim("m3", "m2", 3))
	ids, out, info := fx.readBoth(t, "m1")
	if !slices.Equal(ids, []string{"m1", "m2", "m3"}) {
		t.Fatalf("got %v\n%s%s", ids, out, info)
	}
	if !strings.Contains(info, "1 of them changed since indexing") {
		t.Fatalf("not said:\n%s", info)
	}
}

// An index that cannot be relied on costs time, never messages.
func TestThreadReadFallsBackToEveryFolder(t *testing.T) {
	for name, tc := range map[string]struct {
		spoil func(t *testing.T, fx shellFixture)
		why   string
	}{
		"no index": {func(t *testing.T, fx shellFixture) {
			removeIndex(t)
		}, "holds no mail for this profile"},
		"damaged index": {func(t *testing.T, fx shellFixture) {
			removeIndex(t)
			if err := os.WriteFile(os.Getenv("TB_SQLITE_PATH"), bytes.Repeat([]byte("not a database "), 4096), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "search index could not"},
		"every folder changed": {func(t *testing.T, fx shellFixture) {
			later := time.Now().Add(time.Hour)
			for _, path := range []string{fx.inbox, fx.second} {
				if err := os.Chtimes(path, later, later); err != nil {
					t.Fatal(err)
				}
			}
		}, "out of date for every folder"},
		// The index files a message under one folder. Here it is gone from
		// that folder and its other copy is in one that did not change.
		"message no longer where listed": {func(t *testing.T, fx shellFixture) {
			writeMbox(t, fx.second, claim("m2", "m1", 2))
			fx.ingest(t)
			writeMbox(t, fx.inbox, claim("m1", "", 1), claim("m2", "m1", 2))
			fx.ingest(t)
			writeMbox(t, fx.inbox, claim("m1", "", 1))
		}, "not in the folder it records"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := indexedThread(t)
			tc.spoil(t, fx)
			ids, out, info := fx.readBoth(t, "m1")
			if want := []string{"m1", "m2"}; !slices.Equal(ids, want) {
				t.Fatalf("got %v, want %v\n%s%s", ids, want, out, info)
			}
			if !strings.Contains(out, tc.why) || !strings.Contains(out, elsewhere) {
				t.Fatalf("the full read is not announced (%q):\n%s%s", tc.why, out, info)
			}
		})
	}
}

func removeIndex(t *testing.T) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(os.Getenv("TB_SQLITE_PATH") + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

// Reply headers decide, with or without the index. What only shares the
// subject is listed, never silently dropped.
func TestThreadReadListsSameSubjectApart(t *testing.T) {
	for _, ingest := range []bool{false, true} {
		fx := newShellFixture(t)
		writeMbox(t, fx.inbox, claim("m1", "", 1), claim("m2", "m1", 2), claim("other", "", 3))
		if ingest {
			fx.ingest(t)
		}
		ids, out, _ := fx.readBoth(t, "m2")
		if !slices.Equal(ids, []string{"m1", "m2"}) || strings.Contains(out, "text of other") {
			t.Fatalf("index %v: got %v\n%s", ingest, ids, out)
		}
		for _, want := range []string{"1 other message(s) share the subject", "tb read --message-id '<other@example.test>'"} {
			if !strings.Contains(out, want) {
				t.Fatalf("index %v: %q missing\n%s", ingest, want, out)
			}
		}
	}
}

// The index cannot be asked for a subject without a word in it. Asking with
// nothing to match would list every message it holds.
func TestThreadReadDoesNotAskTheIndexForAWordlessSubject(t *testing.T) {
	fx := newShellFixture(t)
	writeMbox(t, fx.inbox, scanMessage("q1", "clerk@office.example", "- ???", scanDay, "", "text of q1"))
	fx.ingest(t)
	ids, out, info := fx.readBoth(t, "q1")
	if !slices.Equal(ids, []string{"q1"}) {
		t.Fatalf("got %v\n%s%s", ids, out, info)
	}
	if !strings.Contains(out, "no word the search index can look up") || !strings.Contains(out, elsewhere) {
		t.Fatalf("the index was asked:\n%s%s", out, info)
	}
}

// splitMbox has to cut where the mbox reader cuts, however the file arrives.
func TestSplitMboxMatchesTheMboxReader(t *testing.T) {
	long := strings.Repeat("x", 3*mboxBufferSize)
	for name, file := range map[string]string{
		"empty":       "",
		"plain":       "From a\nSubject: 1\n\nbody\n\nFrom b\nSubject: 2\n\nbody\n",
		"crlf":        "From a\r\nSubject: 1\r\n\r\nbody\r\n\r\nFrom b\r\nSubject: 2\r\n\r\nbody\r\n\r\n",
		"no blank":    "From a\nSubject: 1\n\nbody\nFrom b\n\n>From quoted\n",
		"long line":   "From a\nSubject: 1\n\n" + long + "From not a separator\nFrom b\n\nend",
		"bare prefix": "stray\nmore\nFrom a\nSubject: 1\n\nFrom b\nSubject: 2\n\nx\n",
	} {
		t.Run(name, func(t *testing.T) {
			read := func(r io.Reader) []string {
				reader, _, err := newMailboxReader(r)
				if err != nil {
					t.Fatal(err)
				}
				var out []string
				for {
					msg, err := reader.NextMessage()
					if err == io.EOF {
						return out
					}
					if err != nil {
						t.Fatal(err)
					}
					b, err := io.ReadAll(msg)
					if err != nil {
						t.Fatal(err)
					}
					out = append(out, string(b))
				}
			}
			want := read(strings.NewReader(file))
			for how, r := range map[string]io.Reader{
				"at once":     strings.NewReader(file),
				"half reads":  iotest.HalfReader(strings.NewReader(file)),
				"byte reads":  iotest.OneByteReader(strings.NewReader(file)),
				"eof in data": iotest.DataErrReader(strings.NewReader(file)),
			} {
				var got []string
				if err := splitMbox(r, maxMessageBytes, func(raw []byte) bool {
					got = append(got, read(bytes.NewReader(raw))...)
					return true
				}); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s: %d messages, want %d: %.80q != %.80q", how, len(got), len(want), got, want)
				}
			}
		})
	}
}

// A message too large to hold is cut, and the one after it is still found.
func TestSplitMboxCutsAnOversizeMessage(t *testing.T) {
	file := "From a\nSubject: big\n\n" + strings.Repeat("0123456789\n", 500_000) + "From b\nSubject: next\n\nshort\n"
	var got []string
	if err := splitMbox(strings.NewReader(file), 100, func(raw []byte) bool {
		got = append(got, string(raw))
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != file[:100] || got[1] != "From b\nSubject: next\n\nshort\n" {
		t.Fatalf("got %d: %.120q", len(got), got)
	}
}

// A folder that cannot be opened may hold the reply.
func TestThreadReadNamesAFolderItCouldNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	fx := indexedThread(t)
	writeMbox(t, fx.second, claim("m3", "m2", 3))
	if err := os.Chmod(fx.second, 0); err != nil {
		t.Fatal(err)
	}
	ids, out, info := fx.readBoth(t, "m2")
	if !slices.Equal(ids, []string{"m1", "m2"}) || !strings.HasPrefix(out, "WARNING: could not read ImapMail/mail.example.test/INBOX") {
		t.Fatalf("got %v\n%s%s", ids, out, info)
	}
	// It was also written after indexing, but it was not read for that.
	if strings.Contains(info, "changed since indexing") {
		t.Fatalf("an unreadable folder is reported as changed:\n%s", info)
	}
}
