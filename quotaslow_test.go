package main

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A breakdown of a very large mailbox on a slow server takes longer than the
// caller will wait. What is already known must be out by then.
func TestQuotaFigureIsPrintedBeforeTheBreakdown(t *testing.T) {
	server := gmailLike()
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	server.onBreakdownFetch = func() {
		once.Do(func() { close(reached) })
		<-release
	}
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	var out lockedBuffer
	done := make(chan error, 1)
	go func() { done <- app.mailQuota(&out, quotaOptions{Breakdown: true}) }()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the breakdown never started")
	}
	early := out.String()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first@example.test", "(75.0%)", "All Mail", "Trash", "Spam"} {
		if !strings.Contains(early, want) {
			t.Errorf("%q not printed before the breakdown; printed so far: %q", want, early)
		}
	}
}

// Progress names folders as they finish and counts through a large one; the
// JSON on stdout stays one document, with the headline figures sent ahead.
func TestQuotaBreakdownReportsProgress(t *testing.T) {
	server := gmailLike()
	var big []string
	for range 2*quotaFetchBatch + 500 {
		big = append(big, fakeMessage(1000, "02-Mar-2021", "small@example.test", "", 0))
	}
	server.boxes["[Gmail]/All Mail"] = big
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	var progress bytes.Buffer
	got, err := runQuota(t, app, quotaOptions{Breakdown: true, Progress: &progress})
	if err != nil {
		t.Fatal(err)
	}
	if b := got.Accounts[0].Breakdown; b == nil || b.Messages != len(big)+1 {
		t.Fatalf("breakdown = %+v", b)
	}
	last := -1
	for _, want := range []string{
		"first@example.test  (", "(75.0%)", "All Mail", "Trash", "Spam",
		`breakdown of "[Gmail]/All Mail": 1000 of 2500 messages`,
		`breakdown of "[Gmail]/All Mail": 2500 of 2500 messages`,
		`breakdown of "[Gmail]/All Mail" done, folder 1 of 3`,
		`breakdown of "[Gmail]/Spam" done, folder 3 of 3`,
	} {
		at := strings.Index(progress.String(), want)
		if at <= last {
			t.Fatalf("%q missing or out of order in:\n%s", want, progress.String())
		}
		last = at
	}

	// Without a breakdown the run is short, and JSON callers get no chatter.
	progress.Reset()
	if _, err := runQuota(t, app, quotaOptions{Progress: &progress}); err != nil || progress.Len() != 0 {
		t.Fatalf("err %v, progress %q", err, progress.String())
	}
}
