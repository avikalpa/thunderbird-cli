package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// holdIndexLock takes the write lock the way another tb process writing a large
// folder does, and returns the function that releases it.
func holdIndexLock(t *testing.T, path string) (release func()) {
	t.Helper()
	store, err := openSQLiteStore(path)
	if err != nil {
		t.Fatalf("openSQLiteStore(): %v", err)
	}
	var tx *sql.Tx
	if tx, err = store.db.BeginTx(context.Background(), nil); err != nil {
		t.Fatalf("take the write lock: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			_ = tx.Rollback()
			store.Close()
		})
	}
	t.Cleanup(release)
	return release
}

func openTestStore(t *testing.T, path string) *sqliteStore {
	t.Helper()
	store, err := openSQLiteStore(path)
	if err != nil {
		t.Fatalf("openSQLiteStore(): %v", err)
	}
	t.Cleanup(store.Close)
	return store
}

// Every kind of write has to outlast a lock held longer than the busy timeout.
func TestSQLiteWritesOutlastAnotherWriter(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "index.db")
	msg := MailSummary{Profile: "default", MessageID: "<m1@example.test>", Folder: "INBOX", Subject: "Invented notice"}
	writes := map[string]func(context.Context, *sqliteStore) error{
		"Upsert":  func(ctx context.Context, s *sqliteStore) error { return s.Upsert(ctx, []MailSummary{msg}) },
		"SetMeta": func(ctx context.Context, s *sqliteStore) error { return s.SetMeta(ctx, "last_scan.default", "now") },
		"PruneMissing": func(ctx context.Context, s *sqliteStore) error {
			return s.PruneMissing(ctx, "default", []string{msg.MessageID})
		},
	}
	stores := map[string]*sqliteStore{}
	for name := range writes {
		stores[name] = openTestStore(t, path)
	}

	release := holdIndexLock(t, path)
	timer := time.AfterFunc(7*time.Second, release)
	defer timer.Stop()

	var wg sync.WaitGroup
	for name, write := range writes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := write(context.Background(), stores[name]); err != nil {
				t.Errorf("%s while another process held the lock: %v", name, err)
			}
		}()
	}
	wg.Wait()
}
