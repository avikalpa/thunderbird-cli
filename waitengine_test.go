package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// waitArgs is the command line the tests share, with the given timeout.
func waitArgs(timeout string, more ...string) []string {
	return append([]string{"--from", "acme.example.test", "--timeout", timeout, "--interval", "50ms"}, more...)
}

func TestWaitCodeExit0PrintsOnlyTheCode(t *testing.T) {
	f := startFake(t, &fakeIMAP{boxes: []fakeBox{{name: "INBOX", mails: []fakeMail{codeMail(time.Now(), "482913")}}}})
	runWait(t, fakeHome(t, f.port), nil, waitArgs("10s", "--account", "alice@example.test")...).
		want(t, 0, "482913\n", 4*time.Second)
}

func TestWaitCodeExit1MeansEveryExistingFolderWasSearched(t *testing.T) {
	boxes := []fakeBox{
		{name: "INBOX"}, {name: "Spam"},
		{name: "Unwanted", attr: `\Junk`},
		{name: "Everything", attr: `\All`},
		{name: "Holder", attr: `\Noselect \Junk`},
		{name: "Archive"},
	}
	first := startFake(t, &fakeIMAP{boxes: boxes})
	second := startFake(t, &fakeIMAP{boxes: boxes})
	runWait(t, fakeHome(t, first.port, second.port), nil, waitArgs("1s")...).
		want(t, 1, "", time.Second+waitSlack, "timed out waiting")
	for i, f := range []*fakeIMAP{first, second} {
		var seen []string
		for _, line := range f.logged() {
			if box, ok := strings.CutPrefix(line, "EXAMINE "); ok && !slices.Contains(seen, box) {
				seen = append(seen, box)
			}
		}
		// "Junk Mail" does not exist here and must not be asked for.
		if want := []string{"INBOX", "Spam", "Unwanted", "Everything"}; !slices.Equal(seen, want) {
			t.Fatalf("account %d searched %q, want %q", i+1, seen, want)
		}
	}
}

func TestWaitCodeExit2NamesWhatWasNotSearched(t *testing.T) {
	unreadable := fakeMail{arrived: time.Now(), raw: "this is not a message\r\n"}
	cases := []struct {
		name  string
		act   func(string, string, int) fakeAct
		inbox []fakeMail
		args  []string
		env   []string
		want  []string
	}{
		{name: "inbox refused", act: on("EXAMINE", "INBOX", actNo), want: []string{"alice@example.test folder INBOX"}},
		{name: "connection dropped at a folder", act: on("EXAMINE", "Spam", actDrop), want: []string{"folder Spam"}},
		{name: "folder never answers", act: on("EXAMINE", "Spam", actStall), want: []string{"folder Spam: not reached"}},
		{name: "search refused", act: on("SEARCH", "Spam", actNo), want: []string{"folder Spam: search"}},
		{name: "silence longer than allowed", act: on("SEARCH", "Spam", actStall), env: []string{"TB_WAIT_IO_TIMEOUT=500ms"}, want: []string{"folder Spam: search"}},
		{name: "list refused", act: on("LIST", "", actNo), want: []string{"alice@example.test: list folders"}},
		{name: "sign-in refused", act: on("LOGIN", "", actNo), want: []string{"alice@example.test: IMAP login"}},
		{name: "recent message unreadable", inbox: []fakeMail{unreadable}, want: []string{"folder INBOX", "could not be read"}},
		{
			name: "folder that stops working after one good search",
			act: func(c, b string, session int) fakeAct {
				if c == "EXAMINE" && b == "Spam" && session > 1 {
					return actNo
				}
				return actOK
			},
			want: []string{"folder Spam"},
		},
		{
			name: "server that goes silent after one good search",
			act: func(c, _ string, session int) fakeAct {
				if c == "GREETING" && session > 1 {
					return actStall
				}
				return actOK
			},
			env:  []string{"TB_WAIT_IO_TIMEOUT=500ms"},
			want: []string{"alice@example.test: connect IMAP"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			boxes := plainBoxes("INBOX", "Spam", "Junk Mail")
			boxes[0].mails = tc.inbox
			f := startFake(t, &fakeIMAP{boxes: boxes, act: tc.act})
			runWait(t, fakeHome(t, f.port), tc.env, waitArgs("2s", tc.args...)...).
				want(t, 2, "", 2*time.Second+waitSlack, tc.want...)
		})
	}

	t.Run("one account unreachable", func(t *testing.T) {
		f := startFake(t, &fakeIMAP{boxes: plainBoxes("INBOX")})
		// Nothing listens on port 1.
		runWait(t, fakeHome(t, f.port, 1), nil, waitArgs("1s")...).
			want(t, 2, "", time.Second+waitSlack, "account2@example.test: connect IMAP")
	})
	t.Run("POP3 account beside IMAP ones", func(t *testing.T) {
		f := startFake(t, &fakeIMAP{boxes: plainBoxes("INBOX")})
		runWait(t, fakeHome(t, f.port, -110), nil, waitArgs("1s")...).
			want(t, 2, "", time.Second+waitSlack, "account2@example.test: POP3")
	})
	t.Run("folder that no account has ends at once", func(t *testing.T) {
		f := startFake(t, &fakeIMAP{boxes: plainBoxes("INBOX")})
		runWait(t, fakeHome(t, f.port), nil, waitArgs("10s", "--folder", "Nowhere")...).
			want(t, 2, "", 3*time.Second, "Nowhere")
	})
}

func TestWaitCodeRecoveredFailureIsNoCode(t *testing.T) {
	f := startFake(t, &fakeIMAP{boxes: plainBoxes("INBOX", "Spam"), act: func(c, b string, session int) fakeAct {
		if c == "EXAMINE" && b == "Spam" && session <= 2 {
			return actDrop
		}
		return actOK
	}})
	runWait(t, fakeHome(t, f.port), nil, waitArgs("1500ms")...).want(t, 1, "", 1500*time.Millisecond+waitSlack)
}

func TestWaitCodeEndsAtTimeoutWhateverTheServerDoes(t *testing.T) {
	cases := []struct {
		cmd, box string
		exit     int
	}{
		{cmd: "GREETING", exit: 2},
		{cmd: "LOGIN", exit: 2},
		{cmd: "LIST", exit: 2},
		{cmd: "EXAMINE", box: "INBOX", exit: 2},
		{cmd: "SEARCH", box: "INBOX", exit: 2},
		{cmd: "DATES", box: "INBOX", exit: 2},
		{cmd: "FETCH", box: "INBOX", exit: 2},
		{cmd: "LOGOUT", exit: 1}, // everything had been searched
	}
	for _, tc := range cases {
		t.Run("silent at "+tc.cmd, func(t *testing.T) {
			boxes := []fakeBox{{name: "INBOX", mails: []fakeMail{codeMail(time.Now(), "")}}}
			f := startFake(t, &fakeIMAP{boxes: boxes, act: on(tc.cmd, tc.box, actStall)})
			runWait(t, fakeHome(t, f.port), nil, waitArgs("2s")...).want(t, tc.exit, "", 2*time.Second+waitSlack)
			if !slices.Contains(f.logged(), strings.TrimSpace(tc.cmd+" "+tc.box)) {
				t.Fatalf("the server never saw %s: %q", tc.cmd, f.logged())
			}
		})
	}
}

func TestWaitCodeNeverThrowsAwayACode(t *testing.T) {
	inbox := []fakeMail{codeMail(time.Now(), "482913"), codeMail(time.Now(), "")}
	cases := []struct {
		name    string
		act     func(string, string, int) fakeAct
		timeout string
	}{
		{name: "later folder never answers", act: on("EXAMINE", "Spam", actStall), timeout: "2s"},
		{name: "later search never answers", act: on("SEARCH", "Spam", actStall), timeout: "10s"},
		{name: "later folder drops the connection", act: on("EXAMINE", "Spam", actDrop), timeout: "10s"},
		{name: "later folder refused", act: on("EXAMINE", "Spam", actNo), timeout: "10s"},
		{name: "same folder stalls after the first message", act: on("FETCH", "INBOX", actStallMid), timeout: "10s"},
		{name: "silent at logout", act: on("LOGOUT", "", actStall), timeout: "10s"},
		{name: "timeout shorter than the settling time", act: on("SEARCH", "Spam", actStall), timeout: "600ms"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			boxes := plainBoxes("INBOX", "Spam")
			boxes[0].mails = inbox
			f := startFake(t, &fakeIMAP{boxes: boxes, act: tc.act})
			runWait(t, fakeHome(t, f.port), nil, waitArgs(tc.timeout)...).want(t, 0, "482913\n", 4*time.Second)
		})
	}
	t.Run("another account never answers", func(t *testing.T) {
		good := startFake(t, &fakeIMAP{boxes: []fakeBox{{name: "INBOX", mails: inbox}}})
		hung := startFake(t, &fakeIMAP{boxes: plainBoxes("INBOX"), act: on("GREETING", "", actStall)})
		runWait(t, fakeHome(t, good.port, hung.port), nil, waitArgs("10s")...).want(t, 0, "482913\n", 4*time.Second)
	})
}

func TestWaitCodeNewestCodeAcrossFoldersWins(t *testing.T) {
	boxes := plainBoxes("INBOX", "Spam")
	boxes[0].mails = []fakeMail{codeMail(time.Now().Add(-2*time.Minute), "111111")}
	boxes[1].mails = []fakeMail{codeMail(time.Now(), "222222")}
	f := startFake(t, &fakeIMAP{boxes: boxes})
	runWait(t, fakeHome(t, f.port), nil, waitArgs("10s")...).want(t, 0, "222222\n", 3*time.Second)
}

func TestWaitCodeReadsPastTheFirstBatchAndSkipsOldMail(t *testing.T) {
	mails := []fakeMail{codeMail(time.Now().Add(-3*time.Hour), "999999"), codeMail(time.Now(), "482913")}
	for range 2 * waitFetchBatch {
		mails = append(mails, codeMail(time.Now(), ""))
	}
	f := startFake(t, &fakeIMAP{boxes: []fakeBox{{name: "INBOX", mails: mails}}})
	runWait(t, fakeHome(t, f.port), nil, waitArgs("10s")...).want(t, 0, "482913\n", 4*time.Second)
	if slices.Contains(f.logged(), "BODY INBOX 1") {
		t.Fatal("a message that arrived before the window was downloaded")
	}
}

// A server that never answers LOGOUT must not hold up the other commands that
// share the connection code.
func TestOpenAccountIMAPBoundsLogout(t *testing.T) {
	f := startFake(t, &fakeIMAP{act: on("LOGOUT", "", actStall)})
	orig := loadAccountIMAPCredential
	loadAccountIMAPCredential = func(_, _, _, user string) (string, string, error) { return user, "secret", nil }
	defer func() { loadAccountIMAPCredential = orig }()
	_, cleanup, err := openAccountIMAP(sendAccountConfig{Incoming: serverConfig{
		Hostname: "127.0.0.1", Port: f.port, Username: "alice@example.test", SocketType: socketTypePlain,
	}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	cleanup()
	if took := time.Since(start); took > imapLogoutTimeout+time.Second {
		t.Fatalf("cleanup took %v", took)
	}
}

// Code that ignores the deadline altogether (a credential store, a disk) must
// not keep the command from ending.
func TestWaitForCodeEndsEvenIfNothingCooperates(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	opts := waitCodeOptions{Timeout: 200 * time.Millisecond, Interval: 10 * time.Millisecond}
	setups := map[string]func(context.Context) ([]waitSource, error){
		"setup hangs": func(context.Context) ([]waitSource, error) { <-block; return nil, nil },
		"search hangs": func(context.Context) ([]waitSource, error) {
			return []waitSource{{name: "stuck@example.test", round: func(context.Context, *waitReporter) { <-block }}}, nil
		},
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			_, err := waitForCode(context.Background(), opts, setup)
			if !errors.Is(err, errWaitSearchFailed) {
				t.Fatalf("got %v", err)
			}
			if took := time.Since(start); took > opts.Timeout+time.Second {
				t.Fatalf("took %v", took)
			}
		})
	}
}

func TestWaitCodeLocalStore(t *testing.T) {
	setup := func(t *testing.T, mbox string, running bool) (*App, waitCodeOptions) {
		t.Helper()
		t.Setenv("TB_SQLITE_PATH", filepath.Join(t.TempDir(), "index.db"))
		t.Setenv("THUNDERBIRD_HOME", fakeHome(t, 1))
		app := newApp()
		dir := filepath.Join(app.Root, "test.default", "ImapMail", "server1")
		if err := os.WriteFile(filepath.Join(dir, "INBOX"), []byte(mbox), 0o600); err != nil {
			t.Fatal(err)
		}
		orig := mailClientRunningFn
		mailClientRunningFn = func(Profile) bool { return running }
		t.Cleanup(func() { mailClientRunningFn = orig })
		return app, waitCodeOptions{
			Mode: "local", From: "acme.example.test", Since: time.Now().Add(-5 * time.Minute),
			Timeout: 10 * time.Second, Interval: 50 * time.Millisecond,
		}
	}
	message := func(code string) string {
		return fmt.Sprintf("From - x\nFrom: noreply@acme.example.test\nSubject: notice\nMessage-ID: <1@example.test>\nDate: %s\n\nYour sign-in code is: %s\n\n",
			time.Now().Format(time.RFC1123Z), code)
	}
	t.Run("code found", func(t *testing.T) {
		app, opts := setup(t, message("482913"), true)
		if code, err := app.waitCode(context.Background(), opts); err != nil || code != "482913" {
			t.Fatalf("got %q, %v", code, err)
		}
	})
	t.Run("searched and empty", func(t *testing.T) {
		app, opts := setup(t, "", true)
		opts.Timeout = 4 * time.Second
		if _, err := app.waitCode(context.Background(), opts); !errors.Is(err, errWaitTimeout) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("damaged folder is not no-code", func(t *testing.T) {
		app, opts := setup(t, "no separator line, so nothing here can be read\n", true)
		opts.Timeout = 4 * time.Second
		_, err := app.waitCode(context.Background(), opts)
		if !errors.Is(err, errWaitSearchFailed) || !strings.Contains(err.Error(), "INBOX") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no mail client running", func(t *testing.T) {
		app, opts := setup(t, message("482913"), false)
		if _, err := app.waitCode(context.Background(), opts); !errors.Is(err, errWaitStale) {
			t.Fatalf("got %v", err)
		}
	})
}
