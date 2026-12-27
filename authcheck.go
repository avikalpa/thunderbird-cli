package main

import (
	"context"
	"fmt"
	"io"
	"net/mail"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

type authcheckResult struct {
	Mailbox string
	Headers string
}

func (a *App) authcheck(profileName, from, to, readAs, subject, body string, wait time.Duration, mailboxes []string) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	readAs = strings.TrimSpace(readAs)
	if from == "" {
		return fmt.Errorf("authcheck: --from is required")
	}
	if to == "" {
		return fmt.Errorf("authcheck: --to is required")
	}
	if readAs == "" {
		readAs = to
	}
	if subject == "" {
		stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
		toTag := strings.NewReplacer("@", "_at_", ".", "_", "+", "_plus_").Replace(strings.ToLower(to))
		subject = fmt.Sprintf("[tb-authcheck %s %s]", toTag, stamp)
	}
	if body == "" {
		body = fmt.Sprintf("Authentication check for %s via %s at %s", to, from, time.Now().UTC().Format(time.RFC3339))
	}
	if wait <= 0 {
		wait = 2 * time.Minute
	}

	fmt.Printf("Submitting authcheck message\n")
	fmt.Printf("From: %s\n", from)
	fmt.Printf("To: %s\n", to)
	fmt.Printf("Read-As: %s\n", readAs)
	fmt.Printf("Subject: %s\n", subject)
	sent, err := a.sendHeadlessly(profile, composeRequest{To: to, From: from, Subject: subject, Body: body})
	if err != nil {
		return fmt.Errorf("authcheck send: %w", err)
	}
	fmt.Printf("Message-ID: %s\n", sent.MessageID)

	reader, err := resolveSendAccount(profile, readAs)
	if err != nil {
		return &postSendError{Result: sent, Err: fmt.Errorf("message sent (Message-ID %s) but authcheck reader account %s failed: %w", sent.MessageID, readAs, err)}
	}
	if len(mailboxes) == 0 {
		mailboxes = defaultAuthcheckMailboxes(reader)
	}
	res, err := pollAuthHeaders(reader, subject, wait, mailboxes)
	if err != nil {
		return &postSendError{Result: sent, Err: fmt.Errorf("message sent (Message-ID %s) but authcheck failed: %w", sent.MessageID, err)}
	}
	fmt.Printf("Mailbox: %s\n", res.Mailbox)
	fmt.Print(res.Headers)
	return nil
}

func defaultAuthcheckMailboxes(account sendAccountConfig) []string {
	host := strings.ToLower(strings.TrimSpace(account.Incoming.Hostname))
	switch {
	case strings.Contains(host, "gmail.com"):
		return []string{"INBOX", "[Gmail]/All Mail", "[Gmail]/Spam"}
	case strings.Contains(host, "yahoo.com"):
		return []string{"INBOX", "Bulk", "Spam"}
	case strings.Contains(host, "office365.com"):
		return []string{"INBOX", "Junk Email", "Junk"}
	default:
		return []string{"INBOX", "Junk Mail", "Spam"}
	}
}

func pollAuthHeaders(account sendAccountConfig, subject string, wait time.Duration, mailboxes []string) (authcheckResult, error) {
	imapClient, cleanup, err := openAccountIMAP(account)
	if err != nil {
		return authcheckResult{}, err
	}
	defer cleanup()

	section := authcheckHeaderSection()
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		for _, mailbox := range mailboxes {
			mbox, err := imapClient.Select(mailbox, true)
			if err != nil {
				continue
			}
			crit := imap.NewSearchCriteria()
			crit.Header.Add("Subject", subject)
			ids, err := imapClient.Search(crit)
			if err == nil && len(ids) > 0 {
				seq := new(imap.SeqSet)
				seq.AddNum(ids[len(ids)-1])
				headers, err := fetchHeaderSection(imapClient, seq, section)
				if err != nil {
					return authcheckResult{}, err
				}
				return authcheckResult{Mailbox: mailbox, Headers: headers}, nil
			}

			headers, err := fetchRecentHeaders(imapClient, mbox.Messages, section, 1)
			if err != nil {
				return authcheckResult{}, err
			}
			matched := filterAuthHeaders(headers, subject, 1)
			if len(matched) > 0 {
				return authcheckResult{Mailbox: mailbox, Headers: matched[0]}, nil
			}
		}
		time.Sleep(10 * time.Second)
		_ = imapClient.Noop()
	}
	return authcheckResult{}, fmt.Errorf("authcheck: no message with subject %q arrived within %s", subject, wait)
}

func filterAuthHeaders(headers []string, subject string, limit int) []string {
	var matched []string
	wantSubject := strings.TrimSpace(subject)
	for i := len(headers) - 1; i >= 0; i-- {
		hdr := headers[i]
		parsed, err := mail.ReadMessage(strings.NewReader(hdr))
		if err != nil {
			continue
		}
		if wantSubject != "" && parsed.Header.Get("Subject") != wantSubject {
			continue
		}
		matched = append(matched, hdr)
		if limit > 0 && len(matched) >= limit {
			break
		}
	}
	return matched
}

func openAccountIMAP(account sendAccountConfig) (*client.Client, func(), error) {
	return openAccountIMAPContext(context.Background(), account)
}

var loadAccountIMAPCredential = loadStoredLoginCredential

func openAccountIMAPContext(ctx context.Context, account sendAccountConfig) (*client.Client, func(), error) {
	return openAccountIMAPIdle(ctx, account, 0)
}

// imapLogoutTimeout bounds the goodbye: a server that never answers LOGOUT
// must not hold up a command that already has its result.
const imapLogoutTimeout = 2 * time.Second

func logoutWithin(imapClient *client.Client, limit time.Duration) {
	done := make(chan struct{})
	go func() {
		_ = imapClient.Logout()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
		_ = imapClient.Terminate()
	}
}

// signInError marks a failure after the server was reached: no usable stored
// credential, or one the server or token service refused.
type signInError struct{ err error }

func (e *signInError) Error() string { return e.err.Error() }
func (e *signInError) Unwrap() error { return e.err }

// openAccountIMAPIdle connects and signs in. A non-zero idle also bounds how
// long the mail server or the token server may stay silent.
func openAccountIMAPIdle(ctx context.Context, account sendAccountConfig, idle time.Duration) (*client.Client, func(), error) {
	imapClient, stop, err := dialIMAPIdle(ctx, account.Incoming, idle)
	if err != nil {
		addr := fmt.Sprintf("%s:%d", account.Incoming.Hostname, account.Incoming.Port)
		return nil, nil, fmt.Errorf("connect IMAP %s: %w", addr, err)
	}
	cleanup := func() {
		// The hook that closes the connection when ctx ends stays in place
		// through the logout.
		defer stop()
		if ctx.Err() != nil {
			_ = imapClient.Terminate()
			return
		}
		logoutWithin(imapClient, imapLogoutTimeout)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, nil, err
	}
	switch directSendProvider(account) {
	case "google", "yahoo", "microsoft":
		refreshToken, err := oauthRefreshToken(account)
		if err != nil {
			cleanup()
			return nil, nil, &signInError{err}
		}
		tokenCtx, cancelToken := ctx, context.CancelFunc(func() {})
		if idle > 0 {
			tokenCtx, cancelToken = context.WithTimeout(ctx, idle)
		}
		accessToken, err := refreshAccessTokenContext(tokenCtx, account, refreshToken)
		cancelToken()
		if err != nil {
			cleanup()
			return nil, nil, &signInError{err}
		}
		if err := imapClient.Authenticate(&xoauth2SASLClient{
			Username: account.Incoming.Username,
			Token:    accessToken,
		}); err != nil {
			cleanup()
			return nil, nil, &signInError{fmt.Errorf("IMAP auth for %s: %w", account.Incoming.Username, err)}
		}
	default:
		username, password, err := loadAccountIMAPCredential(account.Profile.AbsolutePath, "imap", account.Incoming.Hostname, account.Incoming.Username)
		if err != nil {
			cleanup()
			return nil, nil, &signInError{err}
		}
		if err := imapClient.Login(username, password); err != nil {
			cleanup()
			return nil, nil, &signInError{fmt.Errorf("IMAP login for %s: %w", username, err)}
		}
	}
	return imapClient, cleanup, nil
}

func authcheckHeaderSection() *imap.BodySectionName {
	return &imap.BodySectionName{
		Peek: true,
		BodyPartName: imap.BodyPartName{
			Specifier: imap.HeaderSpecifier,
			Fields: []string{
				"Authentication-Results",
				"ARC-Authentication-Results",
				"Received-SPF",
				"DKIM-Signature",
				"From",
				"To",
				"Subject",
				"Message-ID",
				// Threading headers: without them a --in-reply-to send cannot
				// be confirmed to have actually threaded.
				"In-Reply-To",
				"References",
				"Date",
				"Delivered-To",
				"Return-Path",
			},
		},
	}
}

func fetchHeaderSection(imapClient *client.Client, seq *imap.SeqSet, section *imap.BodySectionName) (string, error) {
	msgs := make(chan *imap.Message, 1)
	done := make(chan error, 1)
	go func() {
		done <- imapClient.Fetch(seq, []imap.FetchItem{section.FetchItem()}, msgs)
	}()
	var out strings.Builder
	for msg := range msgs {
		if body := msg.GetBody(section); body != nil {
			data, err := io.ReadAll(body)
			if err != nil {
				return "", fmt.Errorf("read authcheck headers: %w", err)
			}
			out.Write(data)
		}
	}
	if err := <-done; err != nil {
		return "", err
	}
	if out.Len() == 0 {
		return "", fmt.Errorf("authcheck: fetched message headers were empty")
	}
	return out.String(), nil
}
