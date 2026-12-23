package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseAndPrintFullMessageHeaders(t *testing.T) {
	raw := "From: Sender <sender@example.test>\r\n" +
		"To: Alice <alice@example.test>\r\n" +
		"Cc: Bob <bob@example.test>\r\n" +
		"Reply-To: Desk <desk@example.test>\r\n" +
		"Subject: =?UTF-8?Q?Receipt_Check?=\r\n" +
		"Date: Mon, 21 Dec 2026 10:00:00 +0000\r\n" +
		"Message-ID: <hdr-1@example.test>\r\n" +
		"\r\n" +
		"Hello body.\r\n"
	sum, body, err := parseMessageFull(strings.NewReader(raw), "INBOX")
	if err != nil {
		t.Fatalf("parseMessageFull: %v", err)
	}
	if sum.To != "Alice <alice@example.test>" {
		t.Fatalf("To = %q", sum.To)
	}
	if sum.Cc != "Bob <bob@example.test>" {
		t.Fatalf("Cc = %q", sum.Cc)
	}
	if sum.ReplyTo != "Desk <desk@example.test>" {
		t.Fatalf("Reply-To = %q", sum.ReplyTo)
	}
	if !strings.Contains(body, "Hello body.") {
		t.Fatalf("body = %q", body)
	}
	out := captureStdout(t, func() {
		printFullMessage(sum, body)
	})
	for _, want := range []string{
		"From: Sender <sender@example.test>",
		"To: Alice <alice@example.test>",
		"Cc: Bob <bob@example.test>",
		"Reply-To: Desk <desk@example.test>",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("printFullMessage missing %q in:\n%s", want, out)
		}
	}
}

func TestStripPlusAddressAndScope(t *testing.T) {
	if got := stripPlusAddress("Alice+Tag@Example.Test"); got != "alice@example.test" {
		t.Fatalf("stripPlusAddress = %q", got)
	}
	if got := stripPlusAddress("plain@example.test"); got != "plain@example.test" {
		t.Fatalf("stripPlusAddress = %q", got)
	}

	fx := newQueryFixture(t)
	profile, err := fx.app.resolveProfile(fx.profile)
	if err != nil {
		t.Fatalf("resolveProfile: %v", err)
	}
	scope, err := resolveAccountScope(profile, "alias+otp@example.test")
	if err != nil {
		t.Fatalf("resolveAccountScope plus-address failed: %v", err)
	}
	if !scope.MatchedPlusAddress {
		t.Fatalf("expected MatchedPlusAddress=true, got %+v", scope)
	}
	if scope.Label != "primary@example.test" {
		t.Fatalf("scope.Label = %q, want primary@example.test", scope.Label)
	}
}

func TestAccountSyncStatesAndWarnings(t *testing.T) {
	dir := t.TempDir()
	dirFresh := filepath.Join(dir, "fresh.example.test")
	dirStale := filepath.Join(dir, "stale.example.test")
	if err := os.MkdirAll(dirFresh, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirStale, 0o755); err != nil {
		t.Fatal(err)
	}
	freshBox := filepath.Join(dirFresh, "INBOX")
	staleBox := filepath.Join(dirStale, "INBOX")
	if err := os.WriteFile(freshBox, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleBox, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(freshBox, now.Add(-1*time.Hour), now.Add(-1*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(staleBox, now.Add(-72*time.Hour), now.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	boxes := []Mailbox{
		{Name: "fresh/INBOX", Path: freshBox},
		{Name: "stale/INBOX", Path: staleBox},
	}
	dirMap := map[string]string{
		dirFresh: "fresh@example.test",
		dirStale: "stale@example.test",
	}
	warns := staleAccountWarnings(boxes, dirMap, now, staleAccountThreshold)
	if len(warns) != 1 || !strings.Contains(warns[0], "stale@example.test") {
		t.Fatalf("unexpected warnings: %#v", warns)
	}
}

func TestSQLiteDateWindowSearchAndRecipientFilter(t *testing.T) {
	dir := t.TempDir()
	store, err := openSQLiteStore(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("openSQLiteStore: %v", err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	msgs := []MailSummary{
		{
			Profile:    "p1",
			MessageID:  "<m1@example.test>",
			Folder:     "INBOX",
			Subject:    "Your Acme sign-in code",
			From:       "Acme <auth@acme.example.test>",
			Recipients: "alice+one@example.test",
			Snippet:    "Your Acme sign-in code is: AB12CD",
			Search:     "Your Acme sign-in code is: AB12CD",
			When:       now.Add(-2 * time.Hour),
			Date:       now.Add(-2 * time.Hour).Format(time.RFC3339),
			Account:    "alice@example.test",
		},
		{
			Profile:    "p1",
			MessageID:  "<m2@example.test>",
			Folder:     "INBOX",
			Subject:    "Your Acme sign-in code",
			From:       "Acme <auth@acme.example.test>",
			Recipients: "alice+two@example.test",
			Snippet:    "Your Acme sign-in code is: EF34GH",
			Search:     "Your Acme sign-in code is: EF34GH",
			When:       now.Add(-1 * time.Hour),
			Date:       now.Add(-1 * time.Hour).Format(time.RFC3339),
			Account:    "alice@example.test",
		},
		{
			Profile:    "p1",
			MessageID:  "<m3@example.test>",
			Folder:     "INBOX",
			Subject:    "Old Acme sign-in code",
			From:       "Acme <auth@acme.example.test>",
			Recipients: "alice+one@example.test",
			Snippet:    "Your Acme sign-in code is: OLD999",
			Search:     "Your Acme sign-in code is: OLD999",
			When:       now.Add(-10 * 24 * time.Hour),
			Date:       now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
			Account:    "alice@example.test",
		},
	}
	if err := store.Upsert(context.Background(), msgs); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	hits, err := store.Search(context.Background(), queryOptions{
		profile:   "p1",
		query:     "Your Acme sign-in code",
		recipient: "alice+one@example.test",
		since:     now.Add(-24 * time.Hour),
		limit:     8,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 || hits[0].MessageID != "<m1@example.test>" {
		t.Fatalf("unexpected hits: %+v", hits)
	}

	// Prefix expression via date-window fast path
	hits, err = store.Search(context.Background(), queryOptions{
		profile: "p1",
		ftsExpr: ftsExpression("acm sign", "AND", true),
		since:   now.Add(-24 * time.Hour),
		limit:   8,
	})
	if err != nil {
		t.Fatalf("Search prefix: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("expected 2 prefix hits in window, got %d", len(hits))
	}
}

func TestSQLiteDateWindowMatchesDiacritics(t *testing.T) {
	dir := t.TempDir()
	store, err := openSQLiteStore(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("openSQLiteStore: %v", err)
	}
	defer store.Close()

	now := time.Now().UTC().Truncate(time.Second)
	msgs := []MailSummary{
		{
			Profile:   "p1",
			MessageID: "<accent1@example.test>",
			Folder:    "INBOX",
			Subject:   "Updated r\u00e9sum\u00e9 attached",
			From:      "hr@example.test",
			Snippet:   "See attached r\u00e9sum\u00e9",
			Search:    "Updated r\u00e9sum\u00e9 attached",
			When:      now.Add(-1 * time.Hour),
			Date:      now.Add(-1 * time.Hour).Format(time.RFC3339),
			Account:   "alice@example.test",
		},
	}
	if err := store.Upsert(context.Background(), msgs); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	hitsNoSince, err := store.Search(context.Background(), queryOptions{
		profile: "p1",
		query:   "resume",
		limit:   5,
	})
	if err != nil {
		t.Fatalf("Search without since: %v", err)
	}
	hitsWithSince, err := store.Search(context.Background(), queryOptions{
		profile: "p1",
		query:   "resume",
		since:   now.Add(-24 * time.Hour),
		limit:   5,
	})
	if err != nil {
		t.Fatalf("Search with since: %v", err)
	}
	if len(hitsNoSince) != 1 || len(hitsWithSince) != 1 {
		t.Fatalf("diacritic mismatch: without since=%d, with since=%d", len(hitsNoSince), len(hitsWithSince))
	}
}
