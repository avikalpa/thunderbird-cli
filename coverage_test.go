package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests pin one incident shape: a reply landed in a watched inbox, and a
// watcher asking `tb q` for it got an empty answer that looked authoritative.
// Three defects stacked up to produce that:
//
//  1. --no-refresh searched an index that had not looked at the inbox file for
//     two days, and said nothing about it;
//  2. an account carrying several identities got a random one of them as its
//     stored label on every ingest, and --account matched on that label, so
//     filtering by the alias the watcher knew matched nothing;
//  3. a date-bounded query with no in-window hit returned out-of-window hits as
//     if they were the answer.

const multiIdentityPrefs = `
user_pref("mail.accountmanager.accounts", "account1,account2");
user_pref("mail.account.account1.server", "server1");
user_pref("mail.account.account1.identities", "id1,id2,id3");
user_pref("mail.server.server1.directory-rel", "[ProfD]ImapMail/mail.example-1.test");
user_pref("mail.server.server1.userName", "primary@example.test");
user_pref("mail.identity.id1.useremail", "primary@example.test");
user_pref("mail.identity.id2.useremail", "alias@example.test");
user_pref("mail.identity.id3.useremail", "other-alias@example.test");
user_pref("mail.account.account2.server", "server2");
user_pref("mail.account.account2.identities", "id4");
user_pref("mail.server.server2.directory-rel", "[ProfD]ImapMail/mail.example.test");
user_pref("mail.identity.id4.useremail", "second@example.test");
`

func datedMessage(id, from, subject string, when time.Time) string {
	return fmt.Sprintf("From - %s\r\n"+
		"From: %s\r\n"+
		"To: alias@example.test\r\n"+
		"Subject: %s\r\n"+
		"Message-ID: <%s@example.test>\r\n"+
		"Date: %s\r\n"+
		"\r\n"+
		"body of %s\r\n\r\n", when.UTC().Format("Mon Jan _2 15:04:05 2006"), from, subject, id, when.UTC().Format(time.RFC1123Z), subject)
}

type queryFixture struct {
	app     *App
	profile string
	inbox   string
	second  string
}

func newQueryFixture(t *testing.T) queryFixture {
	t.Helper()
	t.Setenv("TB_SQLITE_PATH", filepath.Join(t.TempDir(), "index.db"))
	t.Setenv("TB_AUTO_REFRESH_MINUTES", "10")

	root := t.TempDir()
	profilePath := filepath.Join(root, "watch-profile")
	for _, d := range []string{"ImapMail/mail.example-1.test", "ImapMail/mail.example.test"} {
		if err := os.MkdirAll(filepath.Join(profilePath, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ini := "[Profile0]\nName=watch-profile\nIsRelative=1\nPath=watch-profile\nDefault=1\n"
	if err := os.WriteFile(filepath.Join(root, "profiles.ini"), []byte(ini), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profilePath, "prefs.js"), []byte(strings.TrimSpace(multiIdentityPrefs)), 0o644); err != nil {
		t.Fatal(err)
	}
	fx := queryFixture{
		app:     &App{Root: root},
		profile: "watch-profile",
		inbox:   filepath.Join(profilePath, "ImapMail", "mail.example-1.test", "INBOX"),
		second:  filepath.Join(profilePath, "ImapMail", "mail.example.test", "INBOX"),
	}
	old := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	writeMbox(t, fx.inbox, datedMessage("old", "Admissions <office@school.example>", "Fee waiver request received", old))
	writeMbox(t, fx.second, datedMessage("unrelated", "Shop <news@shop.example>", "Weekly deals", old))

	// Never launch a real client, and pretend none is running.
	origRunning, origSync := mailClientRunningFn, querySyncFn
	mailClientRunningFn = func(Profile) bool { return false }
	querySyncFn = func(*App, Profile) error { return nil }
	t.Cleanup(func() { mailClientRunningFn, querySyncFn = origRunning, origSync })
	return fx
}

func (fx queryFixture) ingest(t *testing.T) {
	t.Helper()
	profile, err := fx.app.resolveProfile(fx.profile)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := fx.app.ingestProfile(t.Context(), store, profile, ingestOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (fx queryFixture) query(t *testing.T, req queryRequest) (resultJSON, error) {
	t.Helper()
	req.Profile = fx.profile
	req.JSON = true
	if req.Limit == 0 {
		req.Limit = 10
	}
	var qErr error
	out := captureStdout(t, func() { qErr = fx.app.agentQuery(req) })
	var res resultJSON
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v (query error %v)", out, err, qErr)
	}
	return res, qErr
}

func appendMessage(t *testing.T, path, msg string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(msg); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// Make sure the mtime moves even on coarse-grained filesystems.
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, later, later)
}

// The reply arrives in the inbox file AFTER the last ingest. A --no-refresh
// watch query must still find it.
func TestQueryNoRefreshStillIndexesMailAlreadyOnDisk(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)

	arrived := time.Date(2026, 12, 9, 18, 15, 0, 0, time.UTC)
	appendMessage(t, fx.inbox, datedMessage("reply", "Admissions <office@school.example>", "RE: [SPAM:###] Fee waiver request", arrived))

	res, _ := fx.query(t, queryRequest{
		Query:     "",
		Sender:    "school.example",
		Since:     time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
		Till:      time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
		NoRefresh: true,
	})
	if res.Count != 1 || !strings.Contains(res.Messages[0].MessageID, "reply@") {
		t.Fatalf("watch query missed the reply already on disk: %+v", res)
	}
	if res.Outcome != outcomeMatch {
		t.Fatalf("outcome = %q", res.Outcome)
	}
	if res.Coverage == nil || !strings.HasPrefix(res.Coverage.Ingest, "caught up") {
		t.Fatalf("coverage should report the catch-up ingest: %+v", res.Coverage)
	}
}

// Filtering by an alias identity must search the folders of the account that
// alias belongs to, whatever label the index stored.
func TestQueryAccountFilterResolvesAliasIdentity(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)
	for _, addr := range []string{"alias@example.test", "other-alias@example.test", "primary@example.test", "PRIMARY@example.test"} {
		res, err := fx.query(t, queryRequest{Query: "fee waiver", Account: addr, NoRefresh: true})
		if err != nil && !errors.Is(err, errCoverageUnverified) {
			t.Fatalf("%s: %v", addr, err)
		}
		if res.Count != 1 {
			t.Fatalf("--account %s: got %d results, want the 1 message in that account's inbox", addr, res.Count)
		}
		if res.Messages[0].Account != "primary@example.test" {
			t.Fatalf("--account %s: label %q, want the account's primary identity", addr, res.Messages[0].Account)
		}
	}
	// The other account must not leak in.
	res, _ := fx.query(t, queryRequest{Query: "fee waiver", Account: "second@example.test", NoRefresh: true})
	if res.Count != 0 {
		t.Fatalf("second account returned another account's mail: %+v", res.Messages)
	}
}

// An address that names no account is an error, never an empty result.
func TestQueryUnknownAccountIsAnError(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)
	err := fx.app.agentQuery(queryRequest{Profile: fx.profile, Query: "fee", Account: "nobody@example.test", JSON: true, NoRefresh: true})
	if err == nil || !strings.Contains(err.Error(), "no account") || !strings.Contains(err.Error(), "alias@example.test") {
		t.Fatalf("want an error naming the real accounts and aliases, got %v", err)
	}
}

// Labels must be the same on every ingest, not whichever identity map order
// produced.
func TestAccountLabelsAreDeterministic(t *testing.T) {
	fx := newQueryFixture(t)
	profile, _ := fx.app.resolveProfile(fx.profile)
	for i := 0; i < 50; i++ {
		labels, err := loadAccountDirLabels(profile)
		if err != nil {
			t.Fatal(err)
		}
		if got := accountForPath(fx.inbox, labels); got != "primary@example.test" {
			t.Fatalf("iteration %d: label %q", i, got)
		}
		// mail.example.test must not claim mail.example-1.test or vice versa.
		if got := accountForPath(fx.second, labels); got != "second@example.test" {
			t.Fatalf("iteration %d: second label %q", i, got)
		}
	}
}

// Out-of-window matches are context, never results.
func TestQueryDoesNotWidenTheDateWindowIntoResults(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)
	res, _ := fx.query(t, queryRequest{
		Query:     "fee waiver",
		Since:     time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
		Till:      time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC),
		NoRefresh: true,
	})
	if res.Count != 0 || len(res.Messages) != 0 {
		t.Fatalf("out-of-window message returned as a result: %+v", res.Messages)
	}
	if len(res.OutsideWindow) != 1 {
		t.Fatalf("outside_window should carry the November message: %+v", res.OutsideWindow)
	}
}

// With no running client, no recent sync and --no-refresh, an empty answer
// must say it is unverified and exit non-zero; a verified empty answer must not.
func TestQueryEmptyResultDistinguishesUnverifiedFromVerified(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)

	res, err := fx.query(t, queryRequest{Query: "nonexistent-term", NoRefresh: true})
	if res.Outcome != outcomeUnverified || !errors.Is(err, errCoverageUnverified) {
		t.Fatalf("want coverage_unverified + errCoverageUnverified, got %q / %v", res.Outcome, err)
	}
	if res.Coverage == nil || len(res.Coverage.Reasons) == 0 {
		t.Fatalf("unverified result must say why: %+v", res.Coverage)
	}

	mailClientRunningFn = func(Profile) bool { return true }
	res, err = fx.query(t, queryRequest{Query: "nonexistent-term", NoRefresh: true})
	if res.Outcome != outcomeNoMatch || err != nil {
		t.Fatalf("with a live client and a current index: got %q / %v (%+v)", res.Outcome, err, res.Coverage)
	}
	if res.Coverage.FoldersCurrent != res.Coverage.Folders || res.Coverage.Folders != 2 {
		t.Fatalf("coverage counts wrong: %+v", res.Coverage)
	}
}

// A failed sync must not stop tb from indexing what is already on disk, and
// must leave the result marked unverified.
func TestQuerySyncFailureStillIngestsAndIsReported(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)
	querySyncFn = func(*App, Profile) error { return errors.New("client never opened the profile") }

	appendMessage(t, fx.inbox, datedMessage("late", "Admissions <office@school.example>", "Decision letter", time.Now()))
	res, err := fx.query(t, queryRequest{Query: "decision letter"})
	if res.Count != 1 {
		t.Fatalf("mail on disk must be found even when sync fails: %+v", res)
	}
	if res.Coverage.State != coverageUnverified || !strings.HasPrefix(res.Coverage.ServerSync, "failed") {
		t.Fatalf("sync failure must be visible: %+v", res.Coverage)
	}
	if err != nil {
		t.Fatalf("a match is still a match: %v", err)
	}
}

// Review round: each of these was a way to get "verified" while mail on disk
// was not in the answer.

func TestCappedIngestIsNotRecordedAsComplete(t *testing.T) {
	fx := newQueryFixture(t)
	appendMessage(t, fx.inbox, datedMessage("newest", "Shop <news@shop.example>", "Newest", time.Now()))
	profile, _ := fx.app.resolveProfile(fx.profile)
	store, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.app.ingestProfile(t.Context(), store, profile, ingestOptions{tailCount: 1}); err != nil {
		t.Fatal(err)
	}
	store.Close()
	mailClientRunningFn = func(Profile) bool { return true }
	res, _ := fx.query(t, queryRequest{Query: "fee waiver", NoRefresh: true})
	if res.Count != 1 {
		t.Fatalf("message outside the tail was never indexed: %+v (coverage %+v)", res, res.Coverage)
	}
}

func TestColdCacheDirectScanIsNotVerified(t *testing.T) {
	fx := newQueryFixture(t)
	mailClientRunningFn = func(Profile) bool { return true }
	res, err := fx.query(t, queryRequest{Query: "nonexistent-term", NoRefresh: true})
	if res.Outcome != outcomeUnverified || !errors.Is(err, errCoverageUnverified) {
		t.Fatalf("a direct raw-byte scan must not vouch for an empty result: %q / %v", res.Outcome, err)
	}
}

func TestAccountScopedEmptyResultChecksOtherAccounts(t *testing.T) {
	fx := newQueryFixture(t)
	// The same message in both accounts; the second account's copy is
	// ingested last and owns the single index row.
	msg := datedMessage("both", "Admissions <office@school.example>", "Crossposted notice", time.Now())
	appendMessage(t, fx.inbox, msg)
	appendMessage(t, fx.second, msg)
	fx.ingest(t)
	mailClientRunningFn = func(Profile) bool { return true }
	for _, q := range []string{"crossposted", ""} {
		req := queryRequest{Query: q, Account: "alias@example.test", NoRefresh: true}
		if q == "" {
			req.Since = time.Now().Add(-time.Hour)
		}
		res, err := fx.query(t, req)
		if res.Count == 0 && (res.Outcome != outcomeUnverified || len(res.OtherAccounts) == 0 || !errors.Is(err, errCoverageUnverified)) {
			t.Fatalf("query %q: empty account-scoped result claimed %q with other_accounts=%d", q, res.Outcome, len(res.OtherAccounts))
		}
	}
}

func TestAutoRefreshZeroNeverLaunchesTheClient(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)
	t.Setenv("TB_AUTO_REFRESH_MINUTES", "0")
	calls := 0
	querySyncFn = func(*App, Profile) error { calls++; return nil }
	fx.query(t, queryRequest{Query: "fee"})
	fx.query(t, queryRequest{Query: "fee"})
	if calls != 0 {
		t.Fatalf("TB_AUTO_REFRESH_MINUTES=0 launched the client %d times", calls)
	}
}

func TestMessagesWithoutMessageIDAreAllIndexed(t *testing.T) {
	fx := newQueryFixture(t)
	noID := func(subject string) string {
		return "From - Mon Dec  7 10:00:00 2026\r\nFrom: a@example.test\r\nSubject: " + subject +
			"\r\nDate: Mon, 07 Dec 2026 10:00:00 +0000\r\n\r\nbody\r\n\r\n"
	}
	appendMessage(t, fx.inbox, noID("Alphaunique"))
	appendMessage(t, fx.inbox, noID("Betaunique"))
	fx.ingest(t)
	for _, q := range []string{"alphaunique", "betaunique"} {
		if res, _ := fx.query(t, queryRequest{Query: q, NoRefresh: true}); res.Count != 1 {
			t.Fatalf("%s: message without Message-ID lost from the index", q)
		}
	}
}

func TestDottedFolderNamesAreSearched(t *testing.T) {
	fx := newQueryFixture(t)
	dotted := filepath.Join(filepath.Dir(fx.inbox), "Receipts.2026")
	writeMbox(t, dotted, datedMessage("dotted", "Shop <billing@shop.example>", "Invoice zebracorn", time.Now()))
	fx.ingest(t)
	if res, _ := fx.query(t, queryRequest{Query: "zebracorn", NoRefresh: true}); res.Count != 1 {
		t.Fatalf("folder with a dot in its name was never searched")
	}
}

func TestNonASCIIAccountDirectoryPrefix(t *testing.T) {
	fx := newQueryFixture(t)
	profile, _ := fx.app.resolveProfile(fx.profile)
	prefs := strings.ReplaceAll(strings.TrimSpace(multiIdentityPrefs), "mail.example-1.test", "bücher.example")
	if err := os.WriteFile(filepath.Join(profile.AbsolutePath, "prefs.js"), []byte(prefs), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(profile.AbsolutePath, "ImapMail", "bücher.example")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMbox(t, filepath.Join(dir, "INBOX"), datedMessage("umlaut", "A <a@example.test>", "Quixotic notice", time.Now()))
	fx.ingest(t)
	if res, _ := fx.query(t, queryRequest{Query: "quixotic", Account: "alias@example.test", NoRefresh: true}); res.Count != 1 {
		t.Fatalf("non-ASCII account directory matched nothing")
	}
}

func TestReplyIdentityPrefersTheAddressedAlias(t *testing.T) {
	fx := newQueryFixture(t)
	profile, _ := fx.app.resolveProfile(fx.profile)
	m := MailSummary{Account: "primary@example.test", Recipients: "Someone <alias@example.test>"}
	if got := replyIdentity(profile, m, ""); got != "alias@example.test" {
		t.Fatalf("reply to alias mail would go out from %q", got)
	}
	if got := replyIdentity(profile, m, "other-alias@example.test"); got != "other-alias@example.test" {
		t.Fatalf("explicit --account identity ignored: %q", got)
	}
	m.Recipients = "list@lists.example, xalias@example.test"
	if got := replyIdentity(profile, m, ""); got != "primary@example.test" {
		t.Fatalf("substring of another address matched: %q", got)
	}
}

// Editor verification round.

func TestLegacyV2FingerprintForcesOneRescan(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)
	profile, _ := fx.app.resolveProfile(fx.profile)
	store, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an index written by an older build: a v2 fingerprint over a
	// folder that the old build indexed only partly (row deleted here).
	fi, _ := os.Stat(fx.inbox)
	key := fingerprintKey(profile.Name, fx.inbox)
	_ = store.SetMeta(t.Context(), key, fmt.Sprintf("v2|%d|%d", fi.ModTime().UnixNano(), fi.Size()))
	if _, err := store.(*sqliteStore).db.Exec(`DELETE FROM tb_messages WHERE folder LIKE '%example-1.test%'`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	mailClientRunningFn = func(Profile) bool { return true }
	if res, _ := fx.query(t, queryRequest{Query: "fee waiver", NoRefresh: true}); res.Count != 1 {
		t.Fatalf("v2-fingerprinted folder was trusted instead of rescanned: %+v", res.Coverage)
	}
}

func TestScopedPruneInvalidatesFoldersItDidNotRead(t *testing.T) {
	fx := newQueryFixture(t)
	fx.ingest(t)
	profile, _ := fx.app.resolveProfile(fx.profile)
	store, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.app.ingestProfile(t.Context(), store, profile, ingestOptions{accountEmail: "second@example.test", prune: true}); err != nil {
		t.Fatal(err)
	}
	store.Close()
	mailClientRunningFn = func(Profile) bool { return true }
	res, err := fx.query(t, queryRequest{Query: "fee waiver", NoRefresh: true})
	if res.Count != 1 {
		t.Fatalf("scoped prune left a gutted folder looking indexed: %q / %v / %+v", res.Outcome, err, res.Coverage)
	}
}

func TestSyntheticMessageIDIsReadableEverywhere(t *testing.T) {
	fx := newQueryFixture(t)
	appendMessage(t, fx.inbox, "From - Mon Dec  7 10:00:00 2026\r\nFrom: a@example.test\r\nTo: alias@example.test\r\nSubject: Gammaunique\r\nDate: Mon, 07 Dec 2026 10:00:00 +0000\r\n\r\nthe gamma body\r\n\r\n")
	fx.ingest(t)
	mailClientRunningFn = func(Profile) bool { return true }
	res, err := fx.query(t, queryRequest{Query: "gammaunique", NoRefresh: true, WithBody: true})
	if err != nil || res.Count != 1 {
		t.Fatalf("query: %v %+v", err, res)
	}
	id := res.Messages[0].MessageID
	if !isSyntheticMessageID(id) {
		t.Fatalf("expected a synthetic id, got %q", id)
	}
	if !strings.Contains(res.Messages[0].Body, "gamma body") {
		t.Fatalf("body hydration could not find the message by its synthetic id")
	}
	profile, _ := fx.app.resolveProfile(fx.profile)
	if _, err := fx.app.findByMessageID(profile, id); err != nil {
		t.Fatalf("read by synthetic id: %v", err)
	}
}

// Second verification round.

func TestNoIDMessagesWithIdenticalHeadersStayDistinct(t *testing.T) {
	fx := newQueryFixture(t)
	hdr := "From - Mon Dec  7 10:00:00 2026\r\nFrom: cron@example.test\r\nTo: alias@example.test\r\nSubject: Nightly job\r\nDate: Mon, 07 Dec 2026 10:00:00 +0000\r\n\r\n"
	appendMessage(t, fx.inbox, hdr+"alphaword failed\r\n\r\n")
	appendMessage(t, fx.inbox, hdr+"betaword ok\r\n\r\n")
	fx.ingest(t)
	mailClientRunningFn = func(Profile) bool { return true }
	for _, q := range []string{"alphaword", "betaword"} {
		if res, _ := fx.query(t, queryRequest{Query: q, NoRefresh: true}); res.Count != 1 {
			t.Fatalf("%s: identical-header notice collapsed into its sibling (%q)", q, res.Outcome)
		}
	}
}

func TestReadBySyntheticIDScansFiles(t *testing.T) {
	fx := newQueryFixture(t)
	appendMessage(t, fx.inbox, "From - Mon Dec  7 10:00:00 2026\r\nFrom: a@example.test\r\nTo: alias@example.test\r\nSubject: Deltaunique\r\nDate: Mon, 07 Dec 2026 10:00:00 +0000\r\n\r\nthe delta body\r\n\r\n")
	fx.ingest(t)
	mailClientRunningFn = func(Profile) bool { return true }
	res, _ := fx.query(t, queryRequest{Query: "deltaunique", NoRefresh: true})
	if res.Count != 1 {
		t.Fatalf("not indexed: %+v", res)
	}
	id := res.Messages[0].MessageID
	// A fresh empty index forces the read path through the mailbox files.
	t.Setenv("TB_SQLITE_PATH", filepath.Join(t.TempDir(), "empty.db"))
	out := captureStdout(t, func() {
		if err := fx.app.showMail(fx.profile, "", "", id, "", 1, false); err != nil {
			t.Fatalf("read: %v", err)
		}
	})
	if !strings.Contains(out, "delta body") {
		t.Fatalf("read --message-id %s found nothing: %q", id, out)
	}
}

func TestLegacyEmptyMessageIDRowsAreDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	t.Setenv("TB_SQLITE_PATH", path)
	store, err := openSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO tb_messages (profile, message_id, folder) VALUES ('p', '', 'INBOX')`); err != nil {
		t.Fatal(err)
	}
	store.Close()
	store, err = openSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var n int
	_ = store.db.QueryRow(`SELECT count(*) FROM tb_messages WHERE message_id = ''`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d empty-id rows survived", n)
	}
}

func TestOpeningTheStoreDoesNotNeedTheWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	writer, err := openSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	tx, err := writer.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO tb_messages (profile, message_id, folder) VALUES ('p', '<held@example.test>', 'INBOX')`); err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	// While an ingest holds the write lock, a search must still open the store.
	reader, err := openSQLiteStore(path)
	if err != nil {
		t.Fatalf("open during a write transaction: %v", err)
	}
	reader.Close()
}

// storeStressChild is the body of one child process in the concurrency tests.
// Production concurrency is between separate tb processes (a watcher, a timer,
// an interactive search), so that is what these tests exercise. Concurrent
// open/close inside ONE process can deadlock inside the bundled SQLite 3.51.1
// itself, which tb never does.
func TestStoreStressChild(t *testing.T) {
	path := os.Getenv("TB_STRESS_CHILD_PATH")
	if path == "" {
		t.Skip("helper for the multi-process store tests")
	}
	mode := os.Getenv("TB_STRESS_CHILD_MODE")
	for i := 0; i < 10; i++ {
		st, err := openSQLiteStore(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if mode == "upsert" {
			id := fmt.Sprintf("<%d-%d@example.test>", os.Getpid(), i)
			if err := st.Upsert(t.Context(), []MailSummary{{Profile: "p", MessageID: id, Folder: "INBOX"}}); err != nil {
				t.Fatalf("upsert: %v", err)
			}
		}
		st.Close()
	}
}

func runStoreStress(t *testing.T, mode string, procs int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index.db")
	s, err := openSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	var cmds []*exec.Cmd
	var outs []*bytes.Buffer
	for i := 0; i < procs; i++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestStoreStressChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), "TB_STRESS_CHILD_PATH="+path, "TB_STRESS_CHILD_MODE="+mode)
		out := &bytes.Buffer{}
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds, outs = append(cmds, cmd), append(outs, out)
	}
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child %d (%s): %v\n%s", i, mode, err, outs[i])
		}
	}
}

func TestParallelStoreOpens(t *testing.T) { runStoreStress(t, "open", 16) }

func TestStoreOpensPathsWithSpacesAndNonASCII(t *testing.T) {
	base := t.TempDir()
	for _, path := range []string{
		filepath.Join(base, "my index", "bücher #1.db"),
		"/" + filepath.Join(base, "double-slash.db"), // "//tmp/..." must not become a URI host
	} {
		s, err := openSQLiteStore(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		s.Close()
		if _, err := os.Stat(filepath.Clean(path)); err != nil {
			t.Fatalf("index not created at %s: %v", path, err)
		}
	}
}

func TestConcurrentUpsertsWait(t *testing.T) { runStoreStress(t, "upsert", 8) }
