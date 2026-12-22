package main

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"
)

func TestExtractOTPCode(t *testing.T) {
	cases := []struct {
		name    string
		subject string
		body    string
		custom  string
		want    string
		wantOK  bool
	}{
		{
			name:    "numeric code in subject",
			subject: "Your Acme sign-in code is 516256",
			body:    "Enter it within 10 minutes.",
			want:    "516256",
			wantOK:  true,
		},
		{
			name:    "alphanumeric code in body",
			subject: "Your Acme sign-in code",
			body:    "Hi, Your Acme sign-in code is: LCN4DM\nOpen https://app.example.test/?login_challenge=01a291ca",
			want:    "LCN4DM",
			wantOK:  true,
		},
		{
			name:    "standalone six digits",
			subject: "Hello",
			body:    "Use 904312 to continue.",
			want:    "904312",
			wantOK:  true,
		},
		{
			name:    "skips word without digit",
			subject: "Your code is expired",
			body:    "Request a new verification code: 774411",
			want:    "774411",
			wantOK:  true,
		},
		{
			name:    "custom regex capture group",
			subject: "Token notice",
			body:    "KEY=[AB-12-CD]",
			custom:  `KEY=\[([A-Z0-9-]+)\]`,
			want:    "AB-12-CD",
			wantOK:  true,
		},
		{
			name:    "no code present",
			subject: "Weekly summary",
			body:    "Nothing to enter here.",
			wantOK:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var re *regexp.Regexp
			if tc.custom != "" {
				re = regexp.MustCompile(tc.custom)
			}
			got, ok := extractOTPCode(tc.subject, tc.body, re)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("extractOTPCode() = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestRecipientContainsAddress(t *testing.T) {
	if !recipientContainsAddress("Alice <alice+signup@example.test>, bob@example.test", "alice+signup@example.test") {
		t.Fatal("expected exact plus-address match")
	}
	if recipientContainsAddress("alice+signup2@example.test", "alice+signup@example.test") {
		t.Fatal("prefix of another plus-address must not match")
	}
	if recipientContainsAddress("alice@example.test", "alice+signup@example.test") {
		t.Fatal("base address must not match plus-address")
	}
}

func TestWaitForCodePollsUntilMatch(t *testing.T) {
	base := time.Now()
	calls := 0
	poll := func(context.Context) ([]MailSummary, error) {
		calls++
		if calls < 2 {
			return []MailSummary{
				{
					From:       "auth@acme.example.test",
					Recipients: "alice+other@example.test",
					Subject:    "Your code is 111111",
					When:       base.Add(time.Second),
				},
				{
					From:       "auth@acme.example.test",
					Recipients: "alice+flow1@example.test",
					Subject:    "Your code is 222222",
					When:       base.Add(-10 * time.Second),
				},
			}, nil
		}
		return []MailSummary{
			{
				From:       "auth@acme.example.test",
				Recipients: "alice+flow1@example.test",
				Subject:    "Your Acme sign-in code is 654321",
				When:       base.Add(2 * time.Second),
			},
		}, nil
	}
	code, err := waitForCode(context.Background(), poll, waitCodeOptions{
		To:       "alice+flow1@example.test",
		From:     "acme.example.test",
		Since:    base,
		Timeout:  500 * time.Millisecond,
		Interval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("waitForCode returned error: %v", err)
	}
	if code != "654321" {
		t.Fatalf("got code %q, want 654321", code)
	}
	if calls != 2 {
		t.Fatalf("expected 2 polls, got %d", calls)
	}
}

func TestWaitForCodeNeverTreatsFailureOrStaleAsNoCode(t *testing.T) {
	_, err := waitForCode(context.Background(), func(context.Context) ([]MailSummary, error) {
		return nil, errors.New("connection refused")
	}, waitCodeOptions{Timeout: 200 * time.Millisecond, Interval: 10 * time.Millisecond})
	if !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("expected errWaitSearchFailed, got %v", err)
	}

	_, err = waitForCode(context.Background(), func(context.Context) ([]MailSummary, error) {
		return nil, errWaitStale
	}, waitCodeOptions{Timeout: 200 * time.Millisecond, Interval: 10 * time.Millisecond})
	if !errors.Is(err, errWaitStale) {
		t.Fatalf("expected errWaitStale, got %v", err)
	}
}

func TestWaitForCodeTimeout(t *testing.T) {
	_, err := waitForCode(context.Background(), func(context.Context) ([]MailSummary, error) {
		return nil, nil
	}, waitCodeOptions{Timeout: 40 * time.Millisecond, Interval: 10 * time.Millisecond})
	if !errors.Is(err, errWaitTimeout) {
		t.Fatalf("expected errWaitTimeout, got %v", err)
	}
}
