package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These change sqliteBusyWait, so they must not run in parallel.

func TestSQLiteBusyWaitIsBounded(t *testing.T) {
	defer func(d time.Duration) { sqliteBusyWait = d }(sqliteBusyWait)
	sqliteBusyWait = time.Second

	path := filepath.Join(t.TempDir(), "index.db")
	store := openTestStore(t, path)
	holdIndexLock(t, path)

	err := store.SetMeta(context.Background(), "key", "value")
	if err == nil || !isSQLiteBusy(err) || !strings.Contains(err.Error(), "still locked by another process") {
		t.Fatalf("SetMeta() under a lock that is never released = %v, want the bounded busy error", err)
	}
}

// A caller with a deadline gets it back after at most one busy_timeout, not
// after the whole of sqliteBusyWait.
func TestSQLiteBusyWaitEndsWithTheContext(t *testing.T) {
	defer func(d time.Duration) { sqliteBusyWait = d }(sqliteBusyWait)
	sqliteBusyWait = time.Minute

	path := filepath.Join(t.TempDir(), "index.db")
	store := openTestStore(t, path)
	holdIndexLock(t, path)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := store.Upsert(ctx, []MailSummary{{Profile: "default", MessageID: "<m2@example.test>"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Upsert() past its deadline = %v, want context.DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("Upsert() returned %s after a 500ms deadline", took)
	}
}
