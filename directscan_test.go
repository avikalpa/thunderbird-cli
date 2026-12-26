package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Until a profile is indexed, `tb q` scans the mail files itself. A caller cannot
// tell which of the two paths answered, so an option that only one of them
// honours hands out mail the caller asked to have filtered out. None of these
// tests ingests first, which is what selects the file scan.

func scanMessage(id, from, subject string, when time.Time, headers, body string) string {
	date := ""
	if !when.IsZero() {
		date = "Date: " + when.UTC().Format(time.RFC1123Z) + "\r\n"
	}
	return fmt.Sprintf("From - Sun Nov  1 09:00:00 2026\r\n"+
		"From: %s\r\nTo: alias@example.test\r\nSubject: %s\r\nMessage-ID: <%s@example.test>\r\n%s%s\r\n%s\r\n\r\n",
		from, subject, id, date, headers, body)
}

var scanDay = time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)

func subjects(msgs []messageJSON) []string {
	out := []string{}
	for _, m := range msgs {
		out = append(out, m.Subject)
	}
	return out
}

func wantSubjects(t *testing.T, res resultJSON, want ...string) {
	t.Helper()
	if got := subjects(res.Messages); !slices.Equal(got, want) {
		t.Fatalf("subjects %q, want %q (notes %q)", got, want, res.Notes)
	}
}

func hasNote(res resultJSON, parts ...string) bool {
	return slices.ContainsFunc(res.Notes, func(n string) bool {
		for _, p := range parts {
			if !strings.Contains(n, p) {
				return false
			}
		}
		return true
	})
}

func TestDirectScanFiltersBySender(t *testing.T) {
	fx := newQueryFixture(t)
	writeMbox(t, fx.inbox,
		scanMessage("v", "Billing <Billing@Vendor.example>", "Invoice one", scanDay, "", "due")+
			scanMessage("o", "Other <x@other.example>", "Invoice two", scanDay.Add(time.Hour), "", "due"))

	res, _ := fx.query(t, queryRequest{Query: "invoice", Sender: "vendor.EXAMPLE"})
	wantSubjects(t, res, "Invoice one")

	res, _ = fx.query(t, queryRequest{Query: "invoice", Sender: "nobody@example.test"})
	wantSubjects(t, res)
}

// The newest matches in a folder are not the sender's: a cap applied before the
// filter would return nothing.
func TestDirectScanFiltersBySenderBeforeTheLimit(t *testing.T) {
	fx := newQueryFixture(t)
	mbox := scanMessage("v", "billing@vendor.example", "Invoice from the vendor", scanDay, "", "due")
	for i := range 3 {
		mbox += scanMessage(fmt.Sprintf("o%d", i), "x@other.example", "Invoice noise", scanDay.Add(time.Duration(i+1)*time.Hour), "", "due")
	}
	writeMbox(t, fx.inbox, mbox)

	res, _ := fx.query(t, queryRequest{Query: "invoice", Sender: "vendor", Limit: 1})
	wantSubjects(t, res, "Invoice from the vendor")
}

func TestDirectScanRanksByImportance(t *testing.T) {
	fx := newQueryFixture(t)
	writeMbox(t, fx.inbox,
		scanMessage("p", "Person <person@people.example>", "Re: invoice deadline", scanDay, "In-Reply-To: <earlier@example.test>\r\n", "please pay today")+
			scanMessage("n", "newsletter@shop.example", "Invoice tips", scanDay.Add(time.Hour), "List-Unsubscribe: <mailto:u@shop.example>\r\n", "read more"))

	res, _ := fx.query(t, queryRequest{Query: "invoice", Important: true, Limit: 1})
	wantSubjects(t, res, "Re: invoice deadline")
	if len(res.Messages[0].ImportanceWhy) == 0 || !hasNote(res, "ranked by importance") {
		t.Fatalf("no importance reasons: %+v notes %q", res.Messages[0], res.Notes)
	}
}

// The conversation crosses folders and senders: --from picks the top hit, and the
// result has to say that it did not narrow the rest.
func TestDirectScanExpandsThread(t *testing.T) {
	fx := newQueryFixture(t)
	writeMbox(t, fx.inbox, scanMessage("r", "Clerk <clerk@office.example>", "Re: Locker request", scanDay.Add(time.Hour), "In-Reply-To: <q@example.test>\r\n", "approved"))
	writeMbox(t, fx.second,
		scanMessage("q", "me@example.test", "Locker request", scanDay, "", "may I have one")+
			scanMessage("x", "me@example.test", "Something else", scanDay, "", "unrelated"))

	res, _ := fx.query(t, queryRequest{Query: "approved", Thread: true, Sender: "clerk"})
	wantSubjects(t, res, "Locker request", "Re: Locker request")
	if !hasNote(res, "2-message thread") || !hasNote(res, "--from", "do not narrow") {
		t.Fatalf("notes %q", res.Notes)
	}
}

// The indexed path lists one row for copies of a message and names the other
// places, preferring the copy outside Trash unless --include-noise asks not to.
func TestDirectScanCollapsesCopies(t *testing.T) {
	fx := newQueryFixture(t)
	msg := scanMessage("p", "a@example.test", "Parcel", scanDay, "", "x")
	writeMbox(t, fx.inbox, msg)
	// Sorts before INBOX, so the scan meets the discarded copy first.
	writeMbox(t, filepath.Join(filepath.Dir(fx.inbox), "Deleted"), msg)

	for _, c := range []struct {
		includeAll bool
		first      string
	}{{false, "INBOX"}, {true, "Deleted"}} {
		res, _ := fx.query(t, queryRequest{Query: "parcel", IncludeAll: c.includeAll})
		wantSubjects(t, res, "Parcel")
		if m := res.Messages[0]; !strings.HasSuffix(m.Folder, c.first) || len(m.AlsoIn) != 1 {
			t.Fatalf("include-noise %v: folder %s also_in %q", c.includeAll, m.Folder, m.AlsoIn)
		}
	}
}

// A message without a date cannot be placed inside or outside a window. It is
// kept, and the result says the window was not applied to it.
func TestUndatedMessageInDateWindowIsReported(t *testing.T) {
	fx := newQueryFixture(t)
	writeMbox(t, fx.inbox,
		scanMessage("d", "a@example.test", "Receipt dated", scanDay, "", "x")+
			scanMessage("u", "a@example.test", "Receipt undated", time.Time{}, "", "x"))

	res, _ := fx.query(t, queryRequest{Query: "receipt", Since: scanDay.Add(-time.Hour)})
	if res.Count != 2 || !hasNote(res, "1 of these", "no readable date", "--since/--till") {
		t.Fatalf("count %d notes %q", res.Count, res.Notes)
	}
	if res.Scope.Since == "" {
		t.Fatal("scope does not name the window")
	}

	out := captureStdout(t, func() {
		logged := captureLog(t, func() {
			profile, err := fx.app.resolveProfile(fx.profile)
			if err != nil {
				t.Fatal(err)
			}
			if err := fx.app.searchDirect(profile, "receipt", "", "", 10, true, scanDay.Add(-time.Hour), time.Time{}, false); err != nil {
				t.Fatal(err)
			}
		})
		if !strings.Contains(logged, "no readable date") {
			t.Errorf("tb mail search: %q", logged)
		}
	})
	if !strings.Contains(out, "Receipt undated") {
		t.Fatalf("tb mail search: %q", out)
	}
}

// When the index search fails, the file scan answers instead. It has to apply the
// same options, and it cannot call its answer verified.
func TestFailedIndexSearchKeepsFiltersAndIsUnverified(t *testing.T) {
	fx := newQueryFixture(t)
	writeMbox(t, fx.inbox,
		scanMessage("v", "billing@vendor.example", "Invoice one", scanDay, "", "due")+
			scanMessage("o", "x@other.example", "Invoice two", scanDay.Add(time.Hour), "", "due"))
	fx.ingest(t)
	mailClientRunningFn = func(Profile) bool { return true }

	// An ordinary table where the full-text index was: MATCH on it is an error.
	db, err := sql.Open("sqlite", os.Getenv("TB_SQLITE_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		"DROP TABLE tb_messages_fts",
		"CREATE TABLE tb_messages_fts (subject, sender, snippet, search_text)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}

	res, _ := fx.query(t, queryRequest{Query: "invoice", Sender: "vendor"})
	wantSubjects(t, res, "Invoice one")
	if !hasNote(res, "store search failed") || res.Coverage.State != coverageUnverified {
		t.Fatalf("coverage %+v notes %q", res.Coverage, res.Notes)
	}

	// A time-window listing needs no full-text index, but expanding its top hit
	// does.
	res, _ = fx.query(t, queryRequest{Since: scanDay.Add(time.Minute), Thread: true})
	if res.Count != 1 || hasNote(res, "thread expansion failed") {
		t.Fatalf("count %d notes %q", res.Count, res.Notes)
	}
}

// The PostgreSQL store cannot run the full-text expression or the sender filter.
// Refusing sends the caller to the file scan; ignoring them returned everything.
func TestPostgresSearchRefusesWhatItCannotApply(t *testing.T) {
	for _, q := range []queryOptions{{ftsExpr: `"invoice"`}, {sender: "vendor"}} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%+v reached the database: %v", q, r)
				}
			}()
			if _, err := (&pgStore{}).Search(context.Background(), q); err == nil {
				t.Errorf("%+v: no error", q)
			}
		}()
	}
}

// The retry hint is pasted into a shell, and a Message-ID holds < and >.
func TestSentcheckCommandSurvivesAShell(t *testing.T) {
	from, id, profile := "me@example.test", "<"+hostileID+"@example.test>", "old mail $archive"
	command := sentcheckCommand(from, id, profile, "linux")
	args, ok := strings.CutPrefix(command, "tb mail sentcheck ")
	if !ok {
		t.Fatal(command)
	}
	cmd := exec.Command("sh", "-c", `printf '%s\n' `+args)
	cmd.Dir = t.TempDir()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	want := strings.Join([]string{"--from", from, "--message-id", id, "--profile", profile}, "\n") + "\n"
	if string(out) != want {
		t.Fatalf("shell read %q, want %q", out, want)
	}
}
