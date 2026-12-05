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
	"strconv"
	"strings"
	"testing"
)

func TestSMTPAcceptanceCLI(t *testing.T) {
	if mode := os.Getenv("TB_ACCEPT_MODE"); mode != "" {
		port, _ := strconv.Atoi(os.Getenv("TB_ACCEPT_PORT"))
		dir := os.Getenv("TB_ACCEPT_PROFILE")
		decryptLoginSecret = func(_ string, s string) (string, error) { return s, nil }
		appendPasswordSentCopy = func(_ sendAccountConfig, _, _ string, _ []byte) error {
			if mode == "sent" {
				return fmt.Errorf("Sent copy unavailable")
			}
			return nil
		}
		account := sendAccountConfig{Profile: Profile{AbsolutePath: dir}, Identity: identityConfig{Email: "sender@example.test"}, Outgoing: serverConfig{Hostname: "127.0.0.1", Port: port, Username: "sender", TrySSL: smtpTrySSLNever}, Incoming: serverConfig{Hostname: "imap.example.test", Username: "sender"}}
		res, err := sendPasswordMessage(account, composeRequest{To: "recipient@example.test", Subject: "Test", Body: "Hello"})
		if err == nil {
			err = finishHeadlessSend(res, "", true)
		}
		if err != nil {
			exitSendCommand("compose", true, err)
		}
		os.Exit(0)
	}
	for _, mode := range []string{"quit", "sent", "json"} {
		t.Run(mode, func(t *testing.T) {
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
			counts := make(chan int, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					counts <- -1
					return
				}
				defer conn.Close()
				r := bufio.NewReader(conn)
				fmt.Fprint(conn, "220 example.test ESMTP\r\n")
				count := 0
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						break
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
							if e != nil || l == ".\r\n" {
								break
							}
						}
						count++
						fmt.Fprint(conn, "250 accepted\r\n")
					case cmd == "QUIT":
						if mode == "quit" {
							fmt.Fprint(conn, "421 closing\r\n")
						} else {
							fmt.Fprint(conn, "221 bye\r\n")
						}
						counts <- count
						return
					default:
						fmt.Fprint(conn, "250 OK\r\n")
					}
				}
				counts <- count
			}()
			cmd := exec.Command(os.Args[0], "-test.run=^TestSMTPAcceptanceCLI$")
			cmd.Env = append(os.Environ(), "TB_ACCEPT_MODE="+mode, "TB_ACCEPT_PORT="+strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), "TB_ACCEPT_PROFILE="+dir)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if mode == "json" {
				f, e := os.OpenFile(os.DevNull, os.O_RDONLY, 0)
				if e != nil {
					t.Fatal(e)
				}
				defer f.Close()
				cmd.Stdout = f
			}
			err = cmd.Run()
			e, ok := err.(*exec.ExitError)
			if !ok || e.ExitCode() != 3 {
				t.Fatalf("exit %v, stdout %s stderr %s", err, stdout.String(), stderr.String())
			}
			if n := <-counts; n != 1 {
				t.Fatalf("submissions = %d", n)
			}
			if mode == "json" {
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
