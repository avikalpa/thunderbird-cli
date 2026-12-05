package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAliasAccountServerCredentials(t *testing.T) {
	dir := t.TempDir()
	prefs := `user_pref("mail.accountmanager.accounts", "account1,account2");
user_pref("mail.account.account1.server", "server1");
user_pref("mail.account.account1.identities", "id1,id2");
user_pref("mail.account.account2.server", "server2");
user_pref("mail.account.account2.identities", "id3");
user_pref("mail.identity.id1.useremail", "owner@example.test");
user_pref("mail.identity.id2.useremail", "alias1@example.test");
user_pref("mail.identity.id3.useremail", "other@example.test");
user_pref("mail.identity.id1.smtpServer", "smtp1");
user_pref("mail.identity.id2.smtpServer", "smtp1");
user_pref("mail.identity.id3.smtpServer", "smtp2");
user_pref("mail.server.server1.hostname", "mail.example.test");
user_pref("mail.server.server1.userName", "owner@example.test");
user_pref("mail.server.server2.hostname", "mail.example.test");
user_pref("mail.server.server2.userName", "other@example.test");
user_pref("mail.smtpserver.smtp1.hostname", "mail.example.test");
user_pref("mail.smtpserver.smtp1.username", "owner@example.test");
user_pref("mail.smtpserver.smtp2.hostname", "mail.example.test");
user_pref("mail.smtpserver.smtp2.username", "other@example.test");
`
	logins := `{"logins":[{"hostname":"imap://mail.example.test","encryptedUsername":"other@example.test","encryptedPassword":"other-secret"},{"hostname":"imap://mail.example.test","encryptedUsername":"owner@example.test","encryptedPassword":"owner-secret"},{"hostname":"smtp://mail.example.test","encryptedUsername":"other@example.test","encryptedPassword":"other-secret"},{"hostname":"smtp://mail.example.test","encryptedUsername":"owner@example.test","encryptedPassword":"owner-secret"}]}`
	for name, data := range map[string]string{"prefs.js": prefs, "logins.json": logins} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	original := decryptLoginSecret
	decryptLoginSecret = func(_ string, value string) (string, error) { return value, nil }
	defer func() { decryptLoginSecret = original }()
	for _, tc := range []struct{ from, user, secret string }{
		{"owner@example.test", "owner@example.test", "owner-secret"},
		{"alias1@example.test", "owner@example.test", "owner-secret"},
		{"other@example.test", "other@example.test", "other-secret"},
	} {
		t.Run(tc.from, func(t *testing.T) {
			account, err := resolveSendAccount(Profile{AbsolutePath: dir}, tc.from)
			if err != nil {
				t.Fatal(err)
			}
			for _, server := range []struct {
				scheme string
				cfg    serverConfig
			}{{"imap", account.Incoming}, {"smtp", account.Outgoing}} {
				if server.cfg.Username != tc.user {
					t.Fatalf("%s username = %q, want %q", server.scheme, server.cfg.Username, tc.user)
				}
				user, password, err := loadStoredLoginCredential(dir, server.scheme, server.cfg.Hostname, server.cfg.Username)
				if err != nil || user != tc.user || password != tc.secret {
					t.Fatalf("%s credential = %q, %q, %v", server.scheme, user, password, err)
				}
			}
		})
	}
}

func TestPostSendFailureExit(t *testing.T) {
	if os.Getenv("TB_TEST_POST_SEND_EXIT") == "1" {
		res := sendResult{MessageID: "<synthetic@example.test>"}
		exitSendCommand("compose", true, &postSendError{Result: res, Err: fmt.Errorf("message sent (Message-ID %s) but Sent copy failed", res.MessageID)})
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPostSendFailureExit$")
	cmd.Env = append(os.Environ(), "TB_TEST_POST_SEND_EXIT=1")
	out, err := cmd.Output()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != exitCodePostSendFailed {
		t.Fatalf("exit = %v, output %s", err, out)
	}
	var result struct {
		Delivered bool   `json:"delivered"`
		MessageID string `json:"message_id"`
		Error     string `json:"error"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	if !result.Delivered || result.MessageID != "<synthetic@example.test>" || !strings.Contains(result.Error, result.MessageID) {
		t.Fatalf("unexpected result: %+v", result)
	}
}
