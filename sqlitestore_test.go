package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSQLiteStoreRoundTrip(t *testing.T) {
	t.Parallel()

	store, err := openSQLiteStore(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("openSQLiteStore(): %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Date(2026, 3, 25, 12, 0, 0, 0, time.UTC)
	msgs := []MailSummary{
		{
			Profile:   "default",
			MessageID: "<m1@example.test>",
			Folder:    "INBOX",
			Subject:   "Ghostty packaging update",
			From:      "ops@example.test",
			Snippet:   "SQLite default backend landed",
			Search:    "Ghostty packaging update SQLite default backend landed",
			When:      now,
			Date:      now.Format(time.RFC3339),
			Account:   "ops@example.test",
		},
		{
			Profile:   "default",
			MessageID: "<m2@example.test>",
			Folder:    "Sent",
			Subject:   "Release plan",
			From:      "ops@example.test",
			Snippet:   "curl installer and tb update",
			Search:    "Release plan curl installer and tb update",
			When:      now.Add(-time.Hour),
			Date:      now.Add(-time.Hour).Format(time.RFC3339),
			Account:   "ops@example.test",
		},
	}
	if err := store.Upsert(ctx, msgs); err != nil {
		t.Fatalf("Upsert(): %v", err)
	}

	results, err := store.Search(ctx, queryOptions{
		query:   "SQLite backend",
		profile: "default",
		limit:   10,
	})
	if err != nil {
		t.Fatalf("Search(): %v", err)
	}
	if len(results) != 1 || results[0].MessageID != "<m1@example.test>" {
		t.Fatalf("Search() returned %#v", results)
	}

	if err := store.SetMeta(ctx, "last_scan", "2026-03-25T12:00:00Z"); err != nil {
		t.Fatalf("SetMeta(): %v", err)
	}
	val, err := store.GetMeta(ctx, "last_scan")
	if err != nil {
		t.Fatalf("GetMeta(): %v", err)
	}
	if val != "2026-03-25T12:00:00Z" {
		t.Fatalf("GetMeta() = %q", val)
	}

	if err := store.PruneMissing(ctx, "default", []string{"<m1@example.test>"}); err != nil {
		t.Fatalf("PruneMissing(): %v", err)
	}
	count, err := store.CountMessages(ctx, "default")
	if err != nil {
		t.Fatalf("CountMessages(): %v", err)
	}
	if count != 1 {
		t.Fatalf("CountMessages() = %d, want 1", count)
	}
}

func TestSQLiteURIPathKeepsShareNamesOutOfTheHost(t *testing.T) {
	for _, c := range []struct{ path, vol, want string }{
		{"/home/u/index.db", "", "/home/u/index.db"},
		{"C:/Users/u/index.db", "C:", "/C:/Users/u/index.db"},
		{"//server/share/index.db", "//server/share", "////server/share/index.db"},
	} {
		if got := sqliteURIPath(c.path, c.vol); got != c.want {
			t.Errorf("sqliteURIPath(%q, %q) = %q, want %q", c.path, c.vol, got, c.want)
		}
	}
}

// A plain JOIN lets the planner walk every message and rerun the full-text
// match for each one. Results stay correct, so only the plan shows the fault.
func TestSQLiteSearchDrivesFromFullTextIndex(t *testing.T) {
	t.Parallel()

	store, err := openSQLiteStore(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("openSQLiteStore(): %v", err)
	}
	defer store.Close()

	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, q := range map[string]queryOptions{
		"profile": {profile: "p1", limit: 20},
		"folders": {profile: "p1", folderPrefixes: []string{"INBOX"}, limit: 20},
		"account": {profile: "p1", account: "alice@example.test"},
		"window":  {profile: "p1", since: since, till: since.AddDate(1, 0, 0), limit: 20},
		"people":  {profile: "p1", sender: "bob", recipient: "alice"},
	} {
		q.ftsExpr = ftsExpression("invoice", "AND", false)
		query, args := searchSQL(q, q.ftsExpr)
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("%s: explain: %v", name, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatalf("%s: scan plan: %v", name, err)
			}
			plan = append(plan, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: plan rows: %v", name, err)
		}
		rows.Close()
		if len(plan) < 2 || !strings.HasPrefix(plan[0], "SCAN fts ") || !strings.HasPrefix(plan[1], "SEARCH m USING INTEGER PRIMARY KEY") {
			t.Errorf("%s: full-text index is not the outer loop:\n%s", name, strings.Join(plan, "\n"))
		}
	}
}

// A date window narrows what matches. It must not change how matches are
// ranked: the cap applies to the best matches, not to the newest ones.
func TestSQLiteSearchRanksBeforeCappingInDateWindow(t *testing.T) {
	t.Parallel()

	store, err := openSQLiteStore(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("openSQLiteStore(): %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	msg := func(id, subject, body string, age time.Duration) MailSummary {
		return MailSummary{
			Profile: "p1", MessageID: id, Folder: "INBOX", From: "bob@example.test",
			Subject: subject, Snippet: body, Search: body,
			When: now.Add(-age), Date: now.Add(-age).Format(time.RFC3339),
		}
	}
	filler := strings.Repeat("weekly notes about other things ", 40)
	msgs := []MailSummary{
		msg("<strong@example.test>", "Invoice invoice", "invoice invoice invoice", 48*time.Hour),
		msg("<outside@example.test>", "Invoice invoice", "invoice invoice invoice", 90*24*time.Hour),
	}
	for i := 0; i < 5; i++ {
		msgs = append(msgs, msg(fmt.Sprintf("<weak%d@example.test>", i), "Notes", filler+"invoice", time.Duration(i+1)*time.Hour))
	}
	if err := store.Upsert(context.Background(), msgs); err != nil {
		t.Fatalf("Upsert(): %v", err)
	}

	since, till := now.Add(-30*24*time.Hour), now
	for name, q := range map[string]queryOptions{
		"since": {since: since},
		"till":  {since: since, till: till},
	} {
		q.profile, q.query, q.limit = "p1", "invoice", 3
		hits, err := store.Search(context.Background(), q)
		if err != nil {
			t.Fatalf("%s: Search(): %v", name, err)
		}
		if len(hits) != 3 || hits[0].MessageID != "<strong@example.test>" {
			var ids []string
			for _, h := range hits {
				ids = append(ids, h.MessageID)
			}
			t.Errorf("%s: want the strongest match first of 3, got %v", name, ids)
		}
	}
}
