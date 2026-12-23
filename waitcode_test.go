package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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
			name:    "html style and script ignored",
			subject: "Sign in",
			body:    htmlToText(`<html><head><style>body { color:#333333; background:#111111; }</style><script>var n = 999999;</script></head><body><p>Use the code below to sign in:</p><p>482913</p></body></html>`),
			want:    "482913",
			wantOK:  true,
		},
		{
			name:    "four digit code on later line",
			subject: "Verify your account",
			body:    "Here is your 4-digit code to continue:\n\n4829\n\nExpires soon.",
			want:    "4829",
			wantOK:  true,
		},
		{
			name:    "four digit code in html paragraphs",
			subject: "Sign in",
			body:    htmlToText(`<html><body><p>Use the code below to sign in:</p><p>4829</p></body></html>`),
			want:    "4829",
			wantOK:  true,
		},
		{
			name:    "four digit code in html heading",
			subject: "Verify your account",
			body:    htmlToText(`<html><body><div>Here is your 4-digit code to continue:</div><h1>4829</h1></body></html>`),
			want:    "4829",
			wantOK:  true,
		},
		{
			name:    "prefers six digit standalone over earlier eight digit id",
			subject: "Notification",
			body:    "Request #12345678. Enter 482913 to continue.",
			want:    "482913",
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

func TestWaitForCodeTimeoutIncludesSince(t *testing.T) {
	cutoff := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	_, err := waitForCode(context.Background(), func(context.Context) ([]MailSummary, error) {
		return nil, nil
	}, waitCodeOptions{Since: cutoff, Timeout: 30 * time.Millisecond, Interval: 10 * time.Millisecond})
	if !errors.Is(err, errWaitTimeout) {
		t.Fatalf("expected errWaitTimeout, got %v", err)
	}
	if !strings.Contains(err.Error(), cutoff.Format(time.RFC3339)) {
		t.Fatalf("expected timeout error to include cutoff %s, got %v", cutoff.Format(time.RFC3339), err)
	}
}

func TestWaitCodeValidationErrorsWrapSearchFailed(t *testing.T) {
	app := &App{}
	if err := runWaitCodeCLI(app, nil); !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("no filters: expected errWaitSearchFailed, got %v", err)
	}
	if err := runWaitCodeCLI(app, []string{"--from", "a@example.test", "--since", "10minutes"}); !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("bad --since: expected errWaitSearchFailed, got %v", err)
	}
	if err := runWaitCodeCLI(app, []string{"--from", "a@example.test", "--code-regex", "["}); !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("bad --code-regex: expected errWaitSearchFailed, got %v", err)
	}
	dir := t.TempDir()
	profile := Profile{Name: "p1", AbsolutePath: dir}
	_, err := app.waitCode(context.Background(), waitCodeOptions{
		Profile: profile.AbsolutePath,
		From:    "a@example.test",
		Mode:    "bogus",
	})
	if !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("bogus --mode: expected errWaitSearchFailed, got %v", err)
	}
}

func TestListIMAPAccountsMultiple(t *testing.T) {
	dir := t.TempDir()
	prefs := `user_pref("mail.accountmanager.accounts", "account1,account2,account3,account4");
user_pref("mail.accountmanager.defaultaccount", "account1");
user_pref("mail.smtp.defaultserver", "smtp1");
user_pref("mail.account.account1.server", "server1");
user_pref("mail.account.account1.identities", "id1");
user_pref("mail.identity.id1.useremail", "alice@example.test");
user_pref("mail.identity.id1.smtpServer", "smtp1");
user_pref("mail.server.server1.type", "imap");
user_pref("mail.server.server1.hostname", "imap1.example.test");
user_pref("mail.server.server1.port", 993);
user_pref("mail.server.server1.userName", "alice@example.test");
user_pref("mail.server.server1.oauth2.issuer", "login.yahoo.com");
user_pref("mail.smtpserver.smtp1.hostname", "smtp1.example.test");
user_pref("mail.smtpserver.smtp1.port", 465);
user_pref("mail.smtpserver.smtp1.username", "alice@example.test");
user_pref("mail.smtpserver.smtp1.oauth2.issuer", "login.yahoo.com");
user_pref("mail.account.account2.server", "server2");
user_pref("mail.account.account2.identities", "id2");
user_pref("mail.identity.id2.useremail", "bob@example.test");
user_pref("mail.server.server2.type", "imap");
user_pref("mail.server.server2.hostname", "imap2.example.test");
user_pref("mail.server.server2.port", 993);
user_pref("mail.server.server2.userName", "bob");
user_pref("mail.account.account3.server", "server1");
user_pref("mail.account.account4.server", "server4");
user_pref("mail.server.server4.type", "none");
user_pref("mail.server.server4.hostname", "Local Folders");
`
	if err := os.WriteFile(filepath.Join(dir, "prefs.js"), []byte(prefs), 0o600); err != nil {
		t.Fatalf("write prefs: %v", err)
	}
	accts, err := listIMAPAccounts(Profile{Name: "p1", AbsolutePath: dir})
	if err != nil {
		t.Fatalf("listIMAPAccounts: %v", err)
	}
	if len(accts) != 2 {
		t.Fatalf("expected 2 deduplicated IMAP accounts (excluding Local Folders), got %d: %+v", len(accts), accts)
	}
	if accts[0].Incoming.Hostname != "imap1.example.test" || accts[1].Incoming.Hostname != "imap2.example.test" {
		t.Fatalf("unexpected accounts: %+v", accts)
	}
	if accts[0].Outgoing.Username != "alice@example.test" {
		t.Fatalf("expected OAuth account Outgoing.Username populated, got %q", accts[0].Outgoing.Username)
	}
	if accts[1].Outgoing.Hostname != "smtp1.example.test" {
		t.Fatalf("expected default SMTP server fallback on account2, got %q", accts[1].Outgoing.Hostname)
	}
}

func TestPollLocalForCodeRejectsStoppedClient(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)
	profileDir := filepath.Join(dir, "profile")
	imapDir := filepath.Join(profileDir, "ImapMail", "imap.example.test")
	if err := os.MkdirAll(imapDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(imapDir, "INBOX"), []byte(""), 0o600); err != nil {
		t.Fatalf("write INBOX: %v", err)
	}
	store, err := openStore()
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	recordSync(context.Background(), store, Profile{Name: "p1", AbsolutePath: profileDir})
	store.Close()

	orig := mailClientRunningFn
	mailClientRunningFn = func(Profile) bool { return false }
	defer func() { mailClientRunningFn = orig }()

	app := &App{}
	_, err = app.pollLocalForCode(context.Background(), Profile{Name: "p1", AbsolutePath: profileDir}, accountScope{}, waitCodeOptions{
		From: "auth@example.test",
	})
	if !errors.Is(err, errWaitStale) {
		t.Fatalf("expected errWaitStale when mail client is not running, got %v", err)
	}
}

func TestPollIMAPAccountsPartialFailure(t *testing.T) {
	now := time.Now()
	good := sendAccountConfig{
		Identity: identityConfig{Email: "good@example.test"},
		Incoming: serverConfig{Hostname: "imap-good.example.test", Username: "good@example.test"},
	}
	bad := sendAccountConfig{
		Identity: identityConfig{Email: "bad@example.test"},
		Incoming: serverConfig{Hostname: "imap-bad.example.test", Username: "bad@example.test"},
	}
	opts := waitCodeOptions{
		From:  "noreply@service.test",
		Since: now.Add(-5 * time.Minute),
	}

	// Code found in healthy account must win over a failing account.
	msgs, err := pollIMAPAccounts(context.Background(), []sendAccountConfig{bad, good}, opts, func(_ context.Context, acct sendAccountConfig, _ []string, _ waitCodeOptions) ([]MailSummary, error) {
		if acct.Identity.Email == "bad@example.test" {
			return nil, fmt.Errorf("%w: connection refused", errWaitSearchFailed)
		}
		return []MailSummary{{
			From:    "Service <noreply@service.test>",
			Subject: "Your sign-in code",
			Body:    "Enter 482913 to sign in.",
			When:    now,
		}}, nil
	})
	if err != nil {
		t.Fatalf("expected code from healthy account to succeed despite bad account, got error: %v", err)
	}
	code, ok := findMatchingCode(msgs, opts)
	if !ok || code != "482913" {
		t.Fatalf("expected code 482913, got %q (ok=%v)", code, ok)
	}

	// No code found + failing account must return errWaitSearchFailed naming the bad account.
	_, err = pollIMAPAccounts(context.Background(), []sendAccountConfig{good, bad}, opts, func(_ context.Context, acct sendAccountConfig, _ []string, _ waitCodeOptions) ([]MailSummary, error) {
		if acct.Identity.Email == "bad@example.test" {
			return nil, fmt.Errorf("%w: connection refused", errWaitSearchFailed)
		}
		return nil, nil
	})
	if !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("expected errWaitSearchFailed, got %v", err)
	}
	if !strings.Contains(err.Error(), "bad@example.test") {
		t.Fatalf("expected error to name failing account, got %v", err)
	}
}

func TestHTMLOnlySnippetAndPhraseMatch(t *testing.T) {
	raw := strings.Join([]string{
		"From: Updates <noreply@service.test>",
		"To: Alex <alex@example.test>",
		"Subject: Application status",
		"Date: Mon, 23 Dec 2026 10:00:00 +0000",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<table><tr><td>Hi Alex,</td></tr></table><p>Your application was declined.</p>",
	}, "\r\n")

	sum, searchText, err := parseMessage(strings.NewReader(raw), "INBOX")
	if err != nil {
		t.Fatalf("parseMessage: %v", err)
	}
	wantSnippet := "Hi Alex, Your application was declined."
	if sum.Snippet != wantSnippet {
		t.Fatalf("parseMessage snippet = %q, want %q", sum.Snippet, wantSnippet)
	}
	if !strings.Contains(searchText, "hi alex, your application was declined.") {
		t.Fatalf("expected flattened searchText for HTML-only mail, got %q", searchText)
	}

	fullSum, bodyText, err := parseMessageFull(strings.NewReader(raw), "INBOX")
	if err != nil {
		t.Fatalf("parseMessageFull: %v", err)
	}
	if fullSum.Snippet != wantSnippet {
		t.Fatalf("parseMessageFull snippet = %q, want %q", fullSum.Snippet, wantSnippet)
	}
	if !strings.Contains(bodyText, "Hi Alex,\nYour application was declined.") {
		t.Fatalf("expected parseMessageFull bodyText to preserve line breaks for OTP extraction, got %q", bodyText)
	}
	if !matchMessage(fullSum, bodyText, "alex, your application", "") {
		t.Fatalf("expected matchMessage to match phrase split across HTML blocks")
	}
}

func TestWaitForCodeLateCodeWithFailingAccount(t *testing.T) {
	now := time.Now()
	good := sendAccountConfig{
		Identity: identityConfig{Email: "good@example.test"},
		Incoming: serverConfig{Hostname: "imap-good.example.test", Username: "good@example.test"},
	}
	bad := sendAccountConfig{
		Identity: identityConfig{Email: "bad@example.test"},
		Incoming: serverConfig{Hostname: "imap-bad.example.test", Username: "bad@example.test"},
	}
	opts := waitCodeOptions{
		From:     "noreply@service.test",
		Since:    now.Add(-5 * time.Minute),
		Timeout:  500 * time.Millisecond,
		Interval: 10 * time.Millisecond,
	}

	// Code arrives on the third poll while the bad account keeps failing.
	attempt := 0
	code, err := waitForCode(context.Background(), func(pollCtx context.Context) ([]MailSummary, error) {
		attempt++
		cur := attempt
		return pollIMAPAccounts(pollCtx, []sendAccountConfig{bad, good}, opts, func(_ context.Context, acct sendAccountConfig, _ []string, _ waitCodeOptions) ([]MailSummary, error) {
			if acct.Identity.Email == "bad@example.test" {
				return nil, fmt.Errorf("%w: connection refused", errWaitSearchFailed)
			}
			if cur < 3 {
				return nil, nil
			}
			return []MailSummary{{
				From:    "Service <noreply@service.test>",
				Subject: "Your sign-in code",
				Body:    "Enter 739104 to sign in.",
				When:    now,
			}}, nil
		})
	}, opts)
	if err != nil {
		t.Fatalf("expected late code from healthy account to succeed, got error: %v", err)
	}
	if code != "739104" {
		t.Fatalf("got code %q, want 739104", code)
	}
	if attempt != 3 {
		t.Fatalf("expected 3 polls, got %d", attempt)
	}

	// If no code arrives and the bad account keeps failing, exit with errWaitSearchFailed naming it.
	_, err = waitForCode(context.Background(), func(pollCtx context.Context) ([]MailSummary, error) {
		return pollIMAPAccounts(pollCtx, []sendAccountConfig{good, bad}, opts, func(_ context.Context, acct sendAccountConfig, _ []string, _ waitCodeOptions) ([]MailSummary, error) {
			if acct.Identity.Email == "bad@example.test" {
				return nil, fmt.Errorf("%w: connection refused", errWaitSearchFailed)
			}
			return nil, nil
		})
	}, waitCodeOptions{
		From:     opts.From,
		Since:    opts.Since,
		Timeout:  60 * time.Millisecond,
		Interval: 10 * time.Millisecond,
	})
	if !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("expected errWaitSearchFailed after persistent failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "bad@example.test") {
		t.Fatalf("expected error to name bad@example.test, got %v", err)
	}

	// If a transient failure clears on a later poll and no code arrives, report timeout.
	transientPoll := 0
	_, err = waitForCode(context.Background(), func(pollCtx context.Context) ([]MailSummary, error) {
		transientPoll++
		cur := transientPoll
		return pollIMAPAccounts(pollCtx, []sendAccountConfig{good, bad}, opts, func(_ context.Context, acct sendAccountConfig, _ []string, _ waitCodeOptions) ([]MailSummary, error) {
			if acct.Identity.Email == "bad@example.test" && cur == 1 {
				return nil, fmt.Errorf("%w: temporary error", errWaitSearchFailed)
			}
			return nil, nil
		})
	}, waitCodeOptions{
		From:     opts.From,
		Since:    opts.Since,
		Timeout:  60 * time.Millisecond,
		Interval: 10 * time.Millisecond,
	})
	if !errors.Is(err, errWaitTimeout) {
		t.Fatalf("expected errWaitTimeout after transient failure recovered, got %v", err)
	}
}

func TestWaitForCodeNeverPollsWithExpiredContext(t *testing.T) {
	// Poll that errors immediately if given an expired context must still result in errWaitTimeout.
	polls := 0
	_, err := waitForCode(context.Background(), func(pollCtx context.Context) ([]MailSummary, error) {
		polls++
		if err := pollCtx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %v", errWaitSearchFailed, err)
		}
		time.Sleep(15 * time.Millisecond)
		return nil, nil
	}, waitCodeOptions{Timeout: 65 * time.Millisecond, Interval: 20 * time.Millisecond})
	if !errors.Is(err, errWaitTimeout) {
		t.Fatalf("expected errWaitTimeout, got %v (polls=%d)", err, polls)
	}
	if polls == 0 {
		t.Fatal("expected at least one poll")
	}

	// Poll that blocks until the overall wait deadline with no completed full poll must report search failed.
	_, err = waitForCode(context.Background(), func(pollCtx context.Context) ([]MailSummary, error) {
		<-pollCtx.Done()
		return nil, fmt.Errorf("%w: %v", errWaitSearchFailed, pollCtx.Err())
	}, waitCodeOptions{Timeout: 40 * time.Millisecond, Interval: 10 * time.Millisecond})
	if !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("expected errWaitSearchFailed when no poll completed before deadline, got %v", err)
	}

	// If one full poll already completed, a later poll cut off by the wait deadline reports timeout.
	pollNum := 0
	_, err = waitForCode(context.Background(), func(pollCtx context.Context) ([]MailSummary, error) {
		pollNum++
		if pollNum == 1 {
			return nil, nil
		}
		<-pollCtx.Done()
		return nil, fmt.Errorf("%w: %v", errWaitSearchFailed, pollCtx.Err())
	}, waitCodeOptions{Timeout: 55 * time.Millisecond, Interval: 10 * time.Millisecond})
	if !errors.Is(err, errWaitTimeout) {
		t.Fatalf("expected errWaitTimeout after an earlier complete poll, got %v", err)
	}

	// One healthy account and one hung account hitting the wait deadline must exit with errWaitSearchFailed naming the hung account.
	good := sendAccountConfig{Identity: identityConfig{Email: "good@example.test"}}
	hung := sendAccountConfig{Identity: identityConfig{Email: "hung@example.test"}}
	_, err = waitForCode(context.Background(), func(pollCtx context.Context) ([]MailSummary, error) {
		return pollIMAPAccounts(pollCtx, []sendAccountConfig{good, hung}, waitCodeOptions{}, func(ctx context.Context, acct sendAccountConfig, _ []string, _ waitCodeOptions) ([]MailSummary, error) {
			if acct.Identity.Email == "hung@example.test" {
				<-ctx.Done()
				return nil, fmt.Errorf("%w: %v", errWaitSearchFailed, ctx.Err())
			}
			return nil, nil
		})
	}, waitCodeOptions{Timeout: 50 * time.Millisecond, Interval: 10 * time.Millisecond})
	if !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("expected errWaitSearchFailed when hung account never finished, got %v", err)
	}
	if !strings.Contains(err.Error(), "hung@example.test") {
		t.Fatalf("expected error to name hung@example.test, got %v", err)
	}
}

func TestDialIMAPContextStopsSilentServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Stay completely silent (no IMAP greeting) until the client disconnects.
		buf := make([]byte, 1)
		_, _ = conn.Read(buf)
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	server := serverConfig{
		Hostname:   host,
		Port:       port,
		SocketType: socketTypePlain,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, stop, err := dialIMAPContextWithStop(ctx, server)
	elapsed := time.Since(start)
	if stop != nil {
		stop()
	}
	if err == nil {
		t.Fatal("expected error from silent IMAP server")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("dialIMAPContextWithStop hung past context deadline: %v", elapsed)
	}
	<-done
}

func TestRefreshAccessTokenContextTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	orig := providerConfigs["test-silent"]
	providerConfigs["test-silent"] = oauthProviderConfig{
		Name:          "test-silent",
		TokenEndpoint: srv.URL,
		ClientID:      "client-id",
	}
	defer func() {
		if orig.Name == "" {
			delete(providerConfigs, "test-silent")
		} else {
			providerConfigs["test-silent"] = orig
		}
	}()

	acct := sendAccountConfig{
		Incoming: serverConfig{Issuer: "test-silent"},
		Identity: identityConfig{Email: "user@example.test"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := refreshAccessTokenContext(ctx, acct, "dummy-refresh")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from silent token endpoint")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("refreshAccessTokenContext hung past context deadline: %v", elapsed)
	}
}

func TestPollIMAPForCodeReportsUnsearchedFoldersOnTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprint(conn, "* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready\r\n")
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			line := scanner.Text()
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			tag := fields[0]
			cmd := strings.ToUpper(fields[1])
			switch cmd {
			case "CAPABILITY":
				_, _ = fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n%s OK done\r\n", tag)
			case "LOGIN":
				_, _ = fmt.Fprintf(conn, "%s OK logged in\r\n", tag)
			case "SELECT", "EXAMINE":
				if strings.Contains(strings.ToUpper(line), "SPAM") {
					// Stall forever on Spam so context expires after INBOX succeeded.
					time.Sleep(5 * time.Second)
					return
				}
				_, _ = fmt.Fprintf(conn, "* 0 EXISTS\r\n%s OK [READ-ONLY] selected\r\n", tag)
			case "SEARCH":
				_, _ = fmt.Fprintf(conn, "* SEARCH\r\n%s OK search done\r\n", tag)
			case "LOGOUT":
				_, _ = fmt.Fprintf(conn, "* BYE\r\n%s OK bye\r\n", tag)
				return
			default:
				_, _ = fmt.Fprintf(conn, "%s OK\r\n", tag)
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	origLoader := loadAccountIMAPCredential
	loadAccountIMAPCredential = func(_, _, _, _ string) (string, string, error) {
		return "user@example.test", "secret", nil
	}
	defer func() { loadAccountIMAPCredential = origLoader }()

	acct := sendAccountConfig{
		Identity: identityConfig{Email: "user@example.test"},
		Incoming: serverConfig{
			Hostname:   host,
			Port:       port,
			Username:   "user@example.test",
			SocketType: socketTypePlain,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = pollIMAPForCode(ctx, acct, []string{"INBOX", "Spam"}, waitCodeOptions{From: "sender@example.test"})
	if !errors.Is(err, errWaitSearchFailed) {
		t.Fatalf("expected errWaitSearchFailed when Spam folder was not searched, got %v", err)
	}
	if !strings.Contains(err.Error(), "Spam") {
		t.Fatalf("expected error to name unsearched folder Spam, got %v", err)
	}
}
