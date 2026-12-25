package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAct is what the fake server does with a command.
type fakeAct int

const (
	actOK       fakeAct = iota
	actNo               // answer NO
	actDrop             // close the connection
	actStall            // say nothing until the client goes away
	actStallMid         // FETCH: send the first message, then say nothing
)

type fakeMail struct {
	arrived time.Time
	raw     string
}

type fakeBox struct {
	name, attr string
	mails      []fakeMail
}

// fakeIMAP is a scripted IMAP server. act is asked about GREETING, LOGIN, LIST,
// EXAMINE, SEARCH, DATES, FETCH and LOGOUT.
type fakeIMAP struct {
	boxes []fakeBox
	act   func(cmd, box string, session int) fakeAct
	// noHits makes SEARCH match nothing; otherwise it matches every message.
	noHits bool

	port     int
	mu       sync.Mutex
	sessions int
	log      []string
}

func startFake(t *testing.T, f *fakeIMAP) *fakeIMAP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			c.Close()
		}
	})
	f.port = ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			f.mu.Lock()
			f.sessions++
			n := f.sessions
			f.mu.Unlock()
			go f.serve(conn, n)
		}
	}()
	return f
}

func (f *fakeIMAP) logged() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

func (f *fakeIMAP) decide(cmd, box string, session int) fakeAct {
	f.mu.Lock()
	f.log = append(f.log, strings.TrimSpace(cmd+" "+box))
	f.mu.Unlock()
	if f.act == nil {
		return actOK
	}
	return f.act(cmd, box, session)
}

func fakeSeqs(set string) []int {
	var out []int
	for _, part := range strings.Split(set, ",") {
		lo, hi, ranged := strings.Cut(part, ":")
		a, _ := strconv.Atoi(lo)
		b := a
		if ranged {
			b, _ = strconv.Atoi(hi)
		}
		for i := min(a, b); i <= max(a, b); i++ {
			out = append(out, i)
		}
	}
	return out
}

func (f *fakeIMAP) serve(conn net.Conn, session int) {
	defer conn.Close()
	in := bufio.NewScanner(conn)
	stall := func() {
		for in.Scan() {
		}
	}
	switch f.decide("GREETING", "", session) {
	case actStall:
		stall()
		return
	case actDrop:
		return
	}
	fmt.Fprint(conn, "* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready\r\n")
	var box *fakeBox
	for in.Scan() {
		fields := strings.SplitN(in.Text(), " ", 3)
		if len(fields) < 2 {
			continue
		}
		tag, verb, rest := fields[0], strings.ToUpper(fields[1]), ""
		if len(fields) == 3 {
			rest = fields[2]
		}
		name, label := verb, ""
		if box != nil {
			label = box.name
		}
		switch verb {
		case "SELECT", "EXAMINE":
			name, label = "EXAMINE", strings.Trim(rest, `"`)
		case "FETCH":
			if !strings.Contains(rest, "BODY") {
				name = "DATES"
			}
		case "LOGIN", "LIST", "LOGOUT":
			label = ""
		}
		act := f.decide(name, label, session)
		switch act {
		case actNo:
			fmt.Fprintf(conn, "%s NO refused\r\n", tag)
			continue
		case actDrop:
			return
		case actStall:
			stall()
			return
		}
		switch verb {
		case "LIST":
			for _, b := range f.boxes {
				fmt.Fprintf(conn, "* LIST (%s) \"/\" \"%s\"\r\n", b.attr, b.name)
			}
		case "SELECT", "EXAMINE":
			box = nil
			for i := range f.boxes {
				if f.boxes[i].name == label {
					box = &f.boxes[i]
				}
			}
			if box == nil {
				fmt.Fprintf(conn, "%s NO no such mailbox\r\n", tag)
				continue
			}
			fmt.Fprintf(conn, "* %d EXISTS\r\n%s OK [READ-ONLY] selected\r\n", len(box.mails), tag)
			continue
		case "SEARCH":
			fmt.Fprint(conn, "* SEARCH")
			for i := range box.mails {
				if !f.noHits {
					fmt.Fprintf(conn, " %d", i+1)
				}
			}
			fmt.Fprint(conn, "\r\n")
		case "FETCH":
			set, _, _ := strings.Cut(rest, " ")
			for _, seq := range fakeSeqs(set) {
				m := box.mails[seq-1]
				date := m.arrived.Format("02-Jan-2006 15:04:05 -0700")
				if name == "DATES" {
					fmt.Fprintf(conn, "* %d FETCH (INTERNALDATE \"%s\")\r\n", seq, date)
					continue
				}
				f.mu.Lock()
				f.log = append(f.log, fmt.Sprintf("BODY %s %d", box.name, seq))
				f.mu.Unlock()
				// Answer under the section name that was asked for.
				section := "BODY[]"
				if _, after, ok := strings.Cut(rest, "BODY.PEEK["); ok {
					asked, _, _ := strings.Cut(after, "]")
					section = "BODY[" + asked + "]"
				}
				fmt.Fprintf(conn, "* %d FETCH (INTERNALDATE \"%s\" %s {%d}\r\n%s)\r\n", seq, date, section, len(m.raw), m.raw)
				if act == actStallMid {
					stall()
					return
				}
			}
		case "LOGOUT":
			fmt.Fprintf(conn, "* BYE\r\n%s OK bye\r\n", tag)
			return
		}
		fmt.Fprintf(conn, "%s OK done\r\n", tag)
	}
}

// codeMail is a sign-in mail to alice that arrived at the given time.
func codeMail(arrived time.Time, code string) fakeMail {
	body := "Nothing to enter here."
	if code != "" {
		body = "Your sign-in code is: " + code
	}
	return fakeMail{arrived: arrived, raw: "From: Acme <noreply@acme.example.test>\r\n" +
		"To: alice@example.test\r\nSubject: Acme notice\r\n" +
		"Date: " + arrived.Format(time.RFC1123Z) + "\r\n\r\n" + body + "\r\n"}
}

func plainBoxes(names ...string) []fakeBox {
	var out []fakeBox
	for _, n := range names {
		out = append(out, fakeBox{name: n})
	}
	return out
}

// on makes the server do act for one command in one folder ("" for commands
// without a folder).
func on(cmd, box string, act fakeAct) func(string, string, int) fakeAct {
	return func(c, b string, _ int) fakeAct {
		if c == cmd && b == box {
			return act
		}
		return actOK
	}
}

// fakeHome builds a mail client home whose accounts point at the given ports:
// alice@example.test first, then account2@, account3@. A negative port makes a
// POP3 account.
func fakeHome(t *testing.T, ports ...int) string {
	t.Helper()
	home := t.TempDir()
	profile := filepath.Join(home, "test.default")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	var prefs strings.Builder
	var ids []string
	set := func(key string, value any) {
		if s, ok := value.(string); ok {
			value = strconv.Quote(s)
		}
		fmt.Fprintf(&prefs, "user_pref(%q, %v);\n", key, value)
	}
	for i, port := range ports {
		n := i + 1
		email := "alice@example.test"
		if i > 0 {
			email = fmt.Sprintf("account%d@example.test", n)
		}
		kind := "imap"
		if port < 0 {
			kind, port = "pop3", -port
		}
		ids = append(ids, fmt.Sprintf("account%d", n))
		set(fmt.Sprintf("mail.account.account%d.server", n), fmt.Sprintf("server%d", n))
		set(fmt.Sprintf("mail.account.account%d.identities", n), fmt.Sprintf("id%d", n))
		set(fmt.Sprintf("mail.identity.id%d.useremail", n), email)
		set(fmt.Sprintf("mail.identity.id%d.smtpServer", n), "smtp1")
		set(fmt.Sprintf("mail.server.server%d.type", n), kind)
		set(fmt.Sprintf("mail.server.server%d.hostname", n), "127.0.0.1")
		set(fmt.Sprintf("mail.server.server%d.port", n), port)
		set(fmt.Sprintf("mail.server.server%d.userName", n), email)
		set(fmt.Sprintf("mail.server.server%d.socketType", n), socketTypePlain)
		dir := fmt.Sprintf("ImapMail/server%d", n)
		set(fmt.Sprintf("mail.server.server%d.directory-rel", n), "[ProfD]"+dir)
		if err := os.MkdirAll(filepath.Join(profile, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	set("mail.accountmanager.accounts", strings.Join(ids, ","))
	set("mail.smtpserver.smtp1.hostname", "127.0.0.1")
	files := map[string]string{
		filepath.Join(home, "profiles.ini"): "[Profile0]\nName=test\nIsRelative=1\nPath=test.default\nDefault=1\n",
		filepath.Join(profile, "prefs.js"):  prefs.String(),
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// TestWaitCodeHelperProcess is the wait-code command itself, run as a child so
// that exit status, stdout and elapsed time are what a caller would see.
func TestWaitCodeHelperProcess(t *testing.T) {
	if os.Getenv("TB_WAIT_HELPER") != "1" {
		return
	}
	loadAccountIMAPCredential = func(_, _, _, user string) (string, string, error) {
		return user, "secret", nil
	}
	if d, err := time.ParseDuration(os.Getenv("TB_WAIT_IO_TIMEOUT")); err == nil {
		waitIOTimeout = d
	}
	mailMain(append([]string{"wait-code"}, flag.Args()...))
	os.Exit(0)
}

// waitSlack is what "ends at about --timeout" allows a child process. The
// command's own margin is a fraction of a second, which
// TestWaitForCodeEndsEvenIfNothingCooperates holds to; the rest absorbs a busy
// host starting and tearing down the process. A hang runs to 15 seconds or more.
const waitSlack = 2 * time.Second

type waitRun struct {
	stdout, stderr string
	exit           int
	elapsed        time.Duration
}

func runWait(t *testing.T, home string, env []string, args ...string) waitRun {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestWaitCodeHelperProcess$", "--"}, args...)...)
	// The race runtime otherwise sleeps a second at exit, which would be timed.
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "TB_WAIT_HELPER=1", "THUNDERBIRD_HOME="+home, "TB_SQLITE_PATH="+filepath.Join(t.TempDir(), "index.db"))
	cmd.Env = append(cmd.Env, env...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	start := time.Now()
	err := cmd.Start()
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	kill := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	defer kill.Stop()
	err = cmd.Wait()
	run := waitRun{stdout: out.String(), stderr: errOut.String(), elapsed: time.Since(start)}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		run.exit = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("wait: %v", err)
	}
	return run
}

func (r waitRun) want(t *testing.T, exit int, stdout string, within time.Duration, mentions ...string) {
	t.Helper()
	if r.exit != exit || r.stdout != stdout {
		t.Fatalf("exit %d stdout %q, want %d %q; stderr:\n%s", r.exit, r.stdout, exit, stdout, r.stderr)
	}
	if r.elapsed > within {
		t.Fatalf("took %v, want at most %v; stderr:\n%s", r.elapsed, within, r.stderr)
	}
	for _, m := range mentions {
		if !strings.Contains(r.stderr, m) {
			t.Fatalf("stderr does not name %q:\n%s", m, r.stderr)
		}
	}
}
