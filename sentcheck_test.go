package main

import (
	"errors"
	"flag"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSentcheckHelperProcess is the sentcheck command itself, run as a child so
// that the exit status is what a caller would see.
func TestSentcheckHelperProcess(t *testing.T) {
	if os.Getenv("TB_SENTCHECK_HELPER") != "1" {
		return
	}
	loadAccountIMAPCredential = func(_, _, _, user string) (string, string, error) {
		if os.Getenv("TB_NO_CREDENTIAL") == "1" {
			return "", "", errors.New("no stored credential")
		}
		return user, "secret", nil
	}
	if d, err := time.ParseDuration(os.Getenv("TB_WAIT_IO_TIMEOUT")); err == nil {
		waitIOTimeout = d
	}
	mailMain(append([]string{"sentcheck"}, flag.Args()...))
	os.Exit(0)
}

func runSentcheck(t *testing.T, home string, env []string, args ...string) waitRun {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestSentcheckHelperProcess$", "--"}, args...)...)
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "TB_SENTCHECK_HELPER=1", "THUNDERBIRD_HOME="+home)
	cmd.Env = append(cmd.Env, env...)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	kill := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	defer kill.Stop()
	err := cmd.Wait()
	run := waitRun{stdout: out.String(), stderr: errOut.String(), elapsed: time.Since(start)}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		run.exit = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("wait: %v", err)
	}
	return run
}

// verdict checks the exit status and what standard error says. Only a finished
// search may say that no sent message was found.
func verdict(t *testing.T, r waitRun, exit int, mentions ...string) {
	t.Helper()
	if r.exit != exit {
		t.Fatalf("exit %d, want %d; stdout:\n%s\nstderr:\n%s", r.exit, exit, r.stdout, r.stderr)
	}
	if got := strings.Contains(r.stderr, "no sent message"); got != (exit == 1) {
		t.Fatalf("exit %d with stderr:\n%s", exit, r.stderr)
	}
	for _, m := range mentions {
		if !strings.Contains(r.stderr, m) {
			t.Fatalf("stderr does not say %q:\n%s", m, r.stderr)
		}
	}
}

const sentSubject = "Acme notice"

func sentFolder(mails int) []fakeBox {
	box := fakeBox{name: "Sent"}
	for range mails {
		box.mails = append(box.mails, codeMail(time.Now(), ""))
	}
	return []fakeBox{{name: "INBOX"}, box}
}

func sentArgs(more ...string) []string {
	return append([]string{"--subject", sentSubject, "--wait", "1ms"}, more...)
}

func TestSentcheckFindsTheMessage(t *testing.T) {
	f := startFake(t, &fakeIMAP{boxes: sentFolder(1)})
	r := runSentcheck(t, fakeHome(t, f.port), nil, sentArgs()...)
	verdict(t, r, 0)
	if !strings.Contains(r.stdout, "Subject: "+sentSubject) {
		t.Fatalf("stdout:\n%s", r.stdout)
	}
}

func TestSentcheckNotFoundMeansTheFolderWasSearched(t *testing.T) {
	for name, mails := range map[string]int{"empty folder": 0, "other mail only": 3} {
		t.Run(name, func(t *testing.T) {
			f := startFake(t, &fakeIMAP{boxes: sentFolder(mails), noHits: true})
			// A different subject, so that reading the newest headers finds nothing either.
			r := runSentcheck(t, fakeHome(t, f.port), nil, "--subject", "Never written", "--wait", "1ms")
			verdict(t, r, 1, `found in "Sent"`, "alice@example.test")
			// However short the wait, the server was asked before the answer.
			if !slices.Contains(f.logged(), "SEARCH Sent") {
				t.Fatalf("no search ran: %q", f.logged())
			}
		})
	}
	t.Run("names the sent folders it did not search", func(t *testing.T) {
		boxes := append(sentFolder(0), fakeBox{name: "Sent Items"}, fakeBox{name: "Outgoing", attr: `\Sent`}, fakeBox{name: "Presentations"})
		f := startFake(t, &fakeIMAP{boxes: boxes})
		verdict(t, runSentcheck(t, fakeHome(t, f.port), nil, sentArgs()...), 1,
			`not searched: "Outgoing", "Sent Items"`)
	})
}

func TestSentcheckMissingMailbox(t *testing.T) {
	f := startFake(t, &fakeIMAP{boxes: []fakeBox{{name: "INBOX"}, {name: "Sent Items"}}})
	r := runSentcheck(t, fakeHome(t, f.port), nil, "--subject", sentSubject, "--wait", "15s")
	verdict(t, r, 2, `mailbox "Sent" does not exist`, `--mailbox: "Sent Items"`, "could not check")
	if r.elapsed > 5*time.Second {
		t.Fatalf("waited %v for a folder that is not there", r.elapsed)
	}
}

func TestSentcheckCouldNotCheck(t *testing.T) {
	cases := []struct {
		name   string
		act    func(string, string, int) fakeAct
		mails  int
		noHits bool
		env    []string
		want   string
	}{
		{name: "sign-in refused", act: on("LOGIN", "", actNo), want: "sign-in failed for alice@example.test: IMAP login"},
		{name: "no stored credential", env: []string{"TB_NO_CREDENTIAL=1"}, want: "sign-in failed for alice@example.test: no stored credential"},
		{name: "server never greets", act: on("GREETING", "", actStall), env: []string{"TB_WAIT_IO_TIMEOUT=300ms"}, want: "cannot reach the mail server"},
		{name: "folder refused", act: on("EXAMINE", "Sent", actNo), want: `search of "Sent" did not finish: open mailbox`},
		{name: "folder refused and no folder list", act: func(c, _ string, _ int) fakeAct {
			if c == "EXAMINE" || c == "LIST" {
				return actNo
			}
			return actOK
		}, want: `search of "Sent" did not finish: open mailbox`},
		{name: "connection dropped at the folder", act: on("EXAMINE", "Sent", actDrop), want: "did not finish"},
		{name: "search refused", act: on("SEARCH", "Sent", actNo), mails: 2, want: "did not finish: server search"},
		{name: "search refused on an empty folder", act: on("SEARCH", "Sent", actNo), want: "did not finish: server search"},
		{name: "search never answers", act: on("SEARCH", "Sent", actStall), env: []string{"TB_WAIT_IO_TIMEOUT=300ms"}, want: "did not finish: server search"},
		{name: "newest headers refused", act: on("FETCH", "Sent", actNo), mails: 2, noHits: true, want: "did not finish: read the newest messages"},
		{name: "matching message refused", act: on("FETCH", "Sent", actNo), mails: 1, want: "did not finish: read a matching message"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startFake(t, &fakeIMAP{boxes: sentFolder(tc.mails), act: tc.act, noHits: tc.noHits})
			r := runSentcheck(t, fakeHome(t, f.port), tc.env, "--subject", "Never written", "--wait", "1ms")
			verdict(t, r, 2, tc.want, "could not check")
		})
	}
	t.Run("server unreachable", func(t *testing.T) {
		// Nothing listens on port 1.
		verdict(t, runSentcheck(t, fakeHome(t, 1), nil, sentArgs()...), 2, "cannot reach the mail server of alice@example.test")
	})
}

func TestSentcheckLastLookDecides(t *testing.T) {
	// only returns an act that applies to the nth look at the folder.
	only := func(nth int32, then fakeAct) func(string, string, int) fakeAct {
		var looks atomic.Int32
		return func(c, _ string, _ int) fakeAct {
			if c == "EXAMINE" && looks.Add(1) == nth {
				return then
			}
			return actOK
		}
	}
	t.Run("connection lost during the wait", func(t *testing.T) {
		f := startFake(t, &fakeIMAP{boxes: sentFolder(0), act: only(2, actDrop)})
		// The message could have been filed after the one look that worked.
		verdict(t, runSentcheck(t, fakeHome(t, f.port), nil, "--subject", sentSubject, "--wait", "300ms"), 2, "did not finish")
	})
	t.Run("one refusal, then a finished search", func(t *testing.T) {
		f := startFake(t, &fakeIMAP{boxes: sentFolder(0), act: only(1, actNo)})
		verdict(t, runSentcheck(t, fakeHome(t, f.port), nil, "--subject", sentSubject, "--wait", "300ms"), 1)
	})
}

func TestSentcheckFindsInTheNewestHeadersWhenSearchFails(t *testing.T) {
	f := startFake(t, &fakeIMAP{boxes: sentFolder(1), act: on("SEARCH", "Sent", actNo)})
	verdict(t, runSentcheck(t, fakeHome(t, f.port), nil, sentArgs()...), 0)
}

func TestSentcheckRefusedRequestsAreNotNotFound(t *testing.T) {
	f := startFake(t, &fakeIMAP{boxes: sentFolder(0)})
	home := fakeHome(t, f.port)
	verdict(t, runSentcheck(t, home, nil), 2, "one of --subject or --message-id")
	verdict(t, runSentcheck(t, home, nil, sentArgs("--from", "nobody@example.test")...), 2, "no configured identity")
	verdict(t, runSentcheck(t, home, nil, sentArgs("--profile", "no-such-profile")...), 2, "could not check")
	verdict(t, runSentcheck(t, home, nil, "--message-id", syntheticIDPrefix+"0123@localhost>"), 2, "no Message-ID header")
}
