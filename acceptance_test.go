package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSMTPAcceptanceCLI(t *testing.T) {
	if mode := os.Getenv("TB_ACCEPT_MODE"); mode != "" {
		decryptLoginSecret = func(_ string, s string) (string, error) { return s, nil }
		appendPasswordSentCopy = func(_ sendAccountConfig, _, _ string, _ []byte) error {
			if mode == "sent" {
				return fmt.Errorf("Sent copy unavailable")
			}
			if mode == "quit" {
				fmt.Fprintln(os.Stderr, "APPEND_CALLED")
			}
			return nil
		}
		os.Args = []string{"tb", "mail", "compose", "--profile", os.Getenv("TB_ACCEPT_PROFILE"), "--from", "sender@example.test", "--to", "recipient@example.test", "--subject", "Test", "--body", "Hello", "--open=false", "--send", "--json"}
		main()
		os.Exit(0)
	}
	for _, mode := range []string{"quit", "sent", "json", "binary"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "binary" && !nssDirectSendCompiled() {
				t.Skip("NSS direct send unavailable")
			}
			dir := t.TempDir()
			data := `{"logins":[{"hostname":"smtp://127.0.0.1","encryptedUsername":"sender","encryptedPassword":"secret"},{"hostname":"imap://imap.example.test","encryptedUsername":"sender","encryptedPassword":"secret"}]}`
			if err := os.WriteFile(filepath.Join(dir, "logins.json"), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			prefs := fmt.Sprintf(`user_pref("mail.accountmanager.accounts", "account1");
user_pref("mail.account.account1.server", "server1");
user_pref("mail.account.account1.identities", "id1");
user_pref("mail.identity.id1.useremail", "sender@example.test");
user_pref("mail.identity.id1.smtpServer", "smtp1");
user_pref("mail.server.server1.hostname", "imap.example.test");
user_pref("mail.server.server1.userName", "sender");
user_pref("mail.smtpserver.smtp1.hostname", "127.0.0.1");
user_pref("mail.smtpserver.smtp1.username", "sender");
user_pref("mail.smtpserver.smtp1.port", %d);
user_pref("mail.smtpserver.smtp1.try_ssl", 1);
`, ln.Addr().(*net.TCPAddr).Port)
			if err := os.WriteFile(filepath.Join(dir, "prefs.js"), []byte(prefs), 0600); err != nil {
				t.Fatal(err)
			}

			var count atomic.Int32
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					func() {
						defer conn.Close()
						r := bufio.NewReader(conn)
						fmt.Fprint(conn, "220 example.test ESMTP\r\n")
						for {
							line, err := r.ReadString('\n')
							if err != nil {
								return
							}
							cmd := strings.ToUpper(strings.TrimSpace(line))
							switch {
							case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
								fmt.Fprint(conn, "250 example.test\r\n")
							case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
								fmt.Fprint(conn, "250 OK\r\n")
							case cmd == "DATA":
								fmt.Fprint(conn, "354 continue\r\n")
								for {
									l, e := r.ReadString('\n')
									if e != nil {
										return
									}
									if l == ".\r\n" {
										break
									}
								}
								count.Add(1)
								fmt.Fprint(conn, "250 accepted\r\n")
							case cmd == "QUIT":
								if mode == "quit" {
									fmt.Fprint(conn, "421 closing\r\n")
								} else {
									fmt.Fprint(conn, "221 bye\r\n")
								}
								return
							default:
								fmt.Fprint(conn, "250 OK\r\n")
							}
						}
					}()
				}
			}()
			cmd := exec.Command(os.Args[0], "-test.run=^TestSMTPAcceptanceCLI$")
			cmd.Env = append(os.Environ(), "TB_ACCEPT_MODE="+mode, "TB_ACCEPT_PROFILE="+dir)
			if mode == "binary" {
				initTestNSS(t, dir)
				user, err := encryptNSSSecret(dir, "sender")
				if err != nil {
					t.Fatal(err)
				}
				secret, err := encryptNSSSecret(dir, "secret")
				if err != nil {
					t.Fatal(err)
				}
				logins, err := json.Marshal(map[string]any{"logins": []map[string]string{{"hostname": "smtp://127.0.0.1", "encryptedUsername": user, "encryptedPassword": secret}}})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "logins.json"), logins, 0600); err != nil {
					t.Fatal(err)
				}
				binary := filepath.Join(t.TempDir(), "tb")
				build := exec.Command("go", "build", "-o", binary, ".")
				if out, err := build.CombinedOutput(); err != nil {
					t.Fatalf("build: %v: %s", err, out)
				}
				cmd = exec.Command(binary, "mail", "compose", "--profile", dir, "--from", "sender@example.test", "--to", "recipient@example.test", "--subject", "Test", "--body", "Hello", "--open=false", "--send", "--json")
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if mode == "json" || mode == "binary" {
				reader, writer, e := os.Pipe()
				if e != nil {
					t.Fatal(e)
				}
				reader.Close()
				defer writer.Close()
				cmd.Stdout = writer
			}
			err = cmd.Run()
			e, ok := err.(*exec.ExitError)
			if !ok || e.ExitCode() != 3 {
				t.Fatalf("exit %v, stdout %s stderr %s", err, stdout.String(), stderr.String())
			}
			ln.Close()
			<-done
			if n := count.Load(); n != 1 {
				t.Fatalf("submissions = %d", n)
			}
			if mode == "quit" && !strings.Contains(stderr.String(), "APPEND_CALLED") {
				t.Fatal("QUIT failure skipped Sent append")
			}
			if mode == "json" || mode == "binary" {
				if !strings.Contains(stderr.String(), "Message-ID <") {
					t.Fatalf("missing message ID: %s", stderr.String())
				}
				return
			}
			var result struct {
				Delivered bool   `json:"delivered"`
				MessageID string `json:"message_id"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || !result.Delivered || result.MessageID == "" {
				t.Fatalf("result %s: %v", stdout.String(), err)
			}
		})
	}
}

func TestCredentialRequiresExactUsername(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "logins.json"), []byte(`{"logins":[{"hostname":"imap://mail.example.test","encryptedUsername":"other","encryptedPassword":"secret"}]}`), 0600)
	old := decryptLoginSecret
	decryptLoginSecret = func(_ string, s string) (string, error) { return s, nil }
	defer func() { decryptLoginSecret = old }()
	for _, user := range []string{"", "sender", "OTHER"} {
		if _, _, err := loadStoredLoginCredential(dir, "imap", "mail.example.test", user); err == nil {
			t.Fatalf("accepted username %q", user)
		}
	}
}

func TestUnknownDeliveryExit(t *testing.T) {
	if os.Getenv("TB_UNKNOWN_TEST") == "1" {
		exitSendCommand("compose", true, &unknownDeliveryError{From: "sender@example.test"})
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestUnknownDeliveryExit$")
	cmd.Env = append(os.Environ(), "TB_UNKNOWN_TEST=1")
	out, err := cmd.Output()
	e, ok := err.(*exec.ExitError)
	if !ok || e.ExitCode() != 4 {
		t.Fatalf("exit %v", err)
	}
	var v map[string]any
	if json.Unmarshal(out, &v) != nil || v["delivered"] != "unknown" {
		t.Fatalf("output %s", out)
	}
}

func TestOAuthQuitAfterAcceptance(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	count := make(chan int, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			count <- -1
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		fmt.Fprint(c, "220 example.test ESMTP\r\n")
		n := 0
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				break
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(cmd, "EHLO"):
				fmt.Fprint(c, "250-example.test\r\n250 AUTH XOAUTH2\r\n")
			case strings.HasPrefix(cmd, "AUTH"):
				fmt.Fprint(c, "235 authenticated\r\n")
			case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
				fmt.Fprint(c, "250 OK\r\n")
			case cmd == "DATA":
				fmt.Fprint(c, "354 continue\r\n")
				for {
					l, e := r.ReadString('\n')
					if e != nil || l == ".\r\n" {
						break
					}
				}
				n++
				fmt.Fprint(c, "250 accepted\r\n")
			case cmd == "QUIT":
				fmt.Fprint(c, "421 closing\r\n")
				count <- n
				return
			default:
				fmt.Fprint(c, "250 OK\r\n")
			}
		}
		count <- n
	}()
	account := sendAccountConfig{Identity: identityConfig{Email: "sender@example.test"}, Outgoing: serverConfig{Hostname: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Username: "sender", TrySSL: smtpTrySSLNever}}
	err = smtpSendXOAUTH2(account, "test-token", []byte("Subject: Test\r\n\r\nHello\r\n"), []string{"recipient@example.test"})
	var accepted *smtpAcceptedError
	if !errors.As(err, &accepted) {
		t.Fatalf("expected accepted warning, got %v", err)
	}
	if n := <-count; n != 1 {
		t.Fatalf("submissions = %d", n)
	}
}

func TestGUIFailureAfterSubmit(t *testing.T) {
	if os.Getenv("TB_GUI_TEST") != "" {
		err := runAutomatedComposeSend([]string{os.Getenv("TB_GUI_CLIENT")}, os.TempDir(), "to=recipient@example.test")
		exitSendCommand("compose", true, err)
		return
	}
	for _, mode := range []string{"error", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			xdotool := "#!/bin/sh\nif [ \"$1\" = search ]; then echo 123; exit 0; fi\n"
			if mode == "error" {
				xdotool += "if [ \"$1\" = key ]; then /bin/rm -- \"$0\"; fi\n"
			}
			xdotool += "exit 0\n"
			for name, script := range map[string]string{
				"Xvfb":    "#!/bin/sh\necho 99 >&3\nexec /bin/sleep 45\n",
				"client":  "#!/bin/sh\nexec /bin/sleep 45\n",
				"xdotool": xdotool,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestGUIFailureAfterSubmit$")
			cmd.Env = append(os.Environ(), "TB_GUI_TEST="+mode, "TB_GUI_CLIENT="+filepath.Join(dir, "client"), "PATH="+dir)
			out, err := cmd.Output()
			e, ok := err.(*exec.ExitError)
			if !ok || e.ExitCode() != 4 {
				t.Fatalf("exit %v output %s", err, out)
			}
			var result map[string]any
			if json.Unmarshal(out, &result) != nil || result["delivered"] != "unknown" {
				t.Fatalf("output %s", out)
			}
		})
	}
}

func initTestNSS(t *testing.T, dir string) {
	t.Helper()
	source := `#include <stdio.h>
extern int NSS_InitReadWrite(const char *);
extern int NSS_Shutdown(void);
extern void *PK11_GetInternalKeySlot(void);
extern int PK11_InitPin(void *, const char *, const char *);
extern void PK11_FreeSlot(void *);
typedef struct { unsigned int type; unsigned char *data; unsigned int len; } SECItem;
extern int PK11_Authenticate(void *, int, void *);
extern int PK11SDR_Encrypt(SECItem *, SECItem *, SECItem *, void *);
extern void SECITEM_FreeItem(SECItem *, int);
int main(int argc, char **argv) {
 if (argc != 2 || NSS_InitReadWrite(argv[1])) return 1;
 void *slot = PK11_GetInternalKeySlot();
 if (!slot || PK11_InitPin(slot, NULL, "")) return 2;
 if (PK11_Authenticate(slot, 1, NULL)) return 3;
 unsigned char value[] = "fixture"; SECItem key = {0}, input = {0, value, 7}, output = {0};
 if (PK11SDR_Encrypt(&key, &input, &output, NULL)) return 4;
 SECITEM_FreeItem(&output, 0);
 PK11_FreeSlot(slot); return NSS_Shutdown() != 0;
}`
	file := filepath.Join(t.TempDir(), "nss.c")
	bin := file + ".bin"
	if err := os.WriteFile(file, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cc", file, "-o", bin, "-lnss3", "-lnspr4").CombinedOutput(); err != nil {
		t.Fatalf("compile NSS fixture: %v: %s", err, out)
	}
	if out, err := exec.Command(bin, "sql:"+dir).CombinedOutput(); err != nil {
		t.Fatalf("initialize NSS fixture: %v: %s", err, out)
	}
}

func TestOAuthQuitStillFilesSent(t *testing.T) {
	oldRefresh, oldAccess, oldSMTP, oldAppend := oauthSendRefreshToken, oauthSendAccessToken, oauthSendSMTP, oauthSendAppend
	defer func() {
		oauthSendRefreshToken, oauthSendAccessToken, oauthSendSMTP, oauthSendAppend = oldRefresh, oldAccess, oldSMTP, oldAppend
	}()
	oauthSendRefreshToken = func(sendAccountConfig) (string, error) { return "refresh", nil }
	oauthSendAccessToken = func(sendAccountConfig, string) (string, error) { return "access", nil }
	oauthSendSMTP = func(sendAccountConfig, string, []byte, []string) error {
		return &smtpAcceptedError{err: errors.New("QUIT failed")}
	}
	for _, tc := range []struct {
		issuer     string
		wantAppend bool
		wantText   string
	}{
		{googleOAuthIssuer, true, "appended to"}, {microsoftOAuthIssuer, false, "Sent copy handled by the provider"},
	} {
		t.Run(tc.issuer, func(t *testing.T) {
			count := 0
			oauthSendAppend = func(sendAccountConfig, string, []byte) error { count++; return nil }
			account := sendAccountConfig{Identity: identityConfig{Email: "sender@example.test"}, Outgoing: serverConfig{Hostname: "smtp.example.test", Issuer: tc.issuer}}
			res, err := sendOAuthMessage(account, composeRequest{To: "recipient@example.test", Subject: "Test", Body: "Hello"})
			var post *postSendError
			if !errors.As(err, &post) || res.MessageID == "" || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("result %+v error %v", res, err)
			}
			if (count == 1) != tc.wantAppend {
				t.Fatalf("append calls %d", count)
			}
		})
	}
}
