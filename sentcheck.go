package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// Exit codes of `tb mail sentcheck`. Only exitSentNotFound says anything about
// the message being absent.
const (
	exitSentNotFound = 1
	exitSentUnknown  = 2
)

// sentPollInterval is the pause between two looks at the Sent folder.
const sentPollInterval = 2 * time.Second

type sentcheckResult struct {
	Mailbox string
	Headers []string
}

// sentNotFoundError is the verdict of a search that ran to the end and matched
// nothing. Every other error from a sent check means nothing is known.
type sentNotFoundError struct{ msg string }

func (e *sentNotFoundError) Error() string { return e.msg }

// noMailboxError means the server has no folder of that name, so there was
// nothing to search.
type noMailboxError struct {
	mailbox  string
	sentLike []string
}

func (e *noMailboxError) Error() string {
	msg := fmt.Sprintf("mailbox %q does not exist on the server", e.mailbox)
	if len(e.sentLike) > 0 {
		return msg + "; name one of these with --mailbox: " + quotedList(e.sentLike)
	}
	return msg
}

func (a *App) sentcheck(profileName, from, subject, messageID, mailbox string, wait time.Duration, limit int) error {
	if isSyntheticMessageID(messageID) {
		return fmt.Errorf("this message has no Message-ID header (tb showed a local stand-in), so the server cannot find it by ID; select it by --subject instead")
	}
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	account, err := resolveSendAccount(profile, from)
	if err != nil {
		return err
	}
	res, err := pollSentMessages(account, subject, messageID, mailbox, wait, limit)
	if err != nil {
		return err
	}
	fmt.Printf("Mailbox: %s\n", res.Mailbox)
	for i, hdr := range res.Headers {
		if i > 0 {
			fmt.Println("---")
		}
		fmt.Print(hdr)
		if !strings.HasSuffix(hdr, "\n") {
			fmt.Println()
		}
	}
	return nil
}

// pollSentMessages looks for the message in the Sent folder until it appears or
// wait has passed. It returns a sentNotFoundError only when the last look
// searched the folder to the end.
func pollSentMessages(account sendAccountConfig, subject, messageID, mailbox string, wait time.Duration, limit int) (sentcheckResult, error) {
	if wait <= 0 {
		wait = 15 * time.Second
	}
	if limit <= 0 {
		limit = 1
	}
	if mailbox == "" {
		mailbox = sentMailboxName(account.Identity.SentFolder)
		if mailbox == "" {
			if directSendProvider(account) == "google" {
				mailbox = "[Gmail]/Sent Mail"
			} else {
				mailbox = "Sent"
			}
		}
	}

	// The wait, and time for a last search and for signing in. A server that
	// keeps talking without ever finishing is cut off here.
	ctx, cancel := context.WithTimeout(context.Background(), wait+3*waitIOTimeout)
	defer cancel()

	imapClient, cleanup, err := openAccountIMAPIdle(ctx, account, waitIOTimeout)
	if err != nil {
		var refused *signInError
		if errors.As(err, &refused) {
			return sentcheckResult{}, fmt.Errorf("sign-in failed for %s: %w", account.Identity.Email, err)
		}
		return sentcheckResult{}, fmt.Errorf("cannot reach the mail server of %s: %w", account.Identity.Email, err)
	}
	defer cleanup()

	deadline := time.Now().Add(wait)
	// failure is what first stopped a search since the last one that finished.
	// A dropped connection makes every later command fail with less to say.
	var failure error
	var searched uint32
	for {
		headers, total, err := searchSentOnce(imapClient, mailbox, subject, messageID, limit)
		var missing *noMailboxError
		switch {
		case errors.As(err, &missing):
			return sentcheckResult{}, err
		case err != nil:
			if failure == nil {
				failure = err
			}
		case len(headers) > 0:
			return sentcheckResult{Mailbox: mailbox, Headers: headers}, nil
		default:
			failure, searched = nil, total
		}
		left := time.Until(deadline)
		if left <= 0 || ctx.Err() != nil {
			break
		}
		time.Sleep(min(left, sentPollInterval))
	}
	if failure != nil {
		return sentcheckResult{}, fmt.Errorf("search of %q did not finish: %w", mailbox, failure)
	}

	matchDesc := fmt.Sprintf("subject %q", subject)
	if messageID != "" && subject != "" {
		matchDesc = fmt.Sprintf("subject %q and message-id %q", subject, messageID)
	} else if messageID != "" {
		matchDesc = fmt.Sprintf("message-id %q", messageID)
	}
	msg := fmt.Sprintf("no sent message with %s found in %q within %s (account %s, %d messages in the folder)",
		matchDesc, mailbox, wait, account.Identity.Email, searched)
	// Best effort: a second Sent folder is where a message looked for in the
	// wrong one would be.
	if _, others, err := listSentFolders(imapClient, mailbox); err == nil && len(others) > 0 {
		msg += "; not searched: " + quotedList(others)
	}
	return sentcheckResult{}, &sentNotFoundError{msg: msg}
}

// searchSentOnce looks once. No headers and no error means the whole folder was
// searched and holds no match; total is how many messages it has.
func searchSentOnce(imapClient *client.Client, mailbox, subject, messageID string, limit int) (headers []string, total uint32, err error) {
	mbox, err := imapClient.Select(mailbox, true)
	if err != nil {
		exists, sentLike, listErr := listSentFolders(imapClient, mailbox)
		if listErr == nil && !exists {
			return nil, 0, &noMailboxError{mailbox: mailbox, sentLike: sentLike}
		}
		return nil, 0, fmt.Errorf("open mailbox: %w", err)
	}

	section := authcheckHeaderSection()
	crit := imap.NewSearchCriteria()
	if subject != "" {
		crit.Header.Add("Subject", subject)
	}
	if messageID != "" {
		crit.Header.Add("Message-ID", messageID)
	}
	ids, searchErr := imapClient.Search(crit)
	if searchErr == nil && len(ids) > 0 {
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		if len(ids) > limit {
			ids = ids[len(ids)-limit:]
		}
		for _, id := range ids {
			seq := new(imap.SeqSet)
			seq.AddNum(id)
			hdr, err := fetchHeaderSection(imapClient, seq, section)
			if err != nil {
				return nil, 0, fmt.Errorf("read a matching message: %w", err)
			}
			headers = append(headers, hdr)
		}
		return headers, mbox.Messages, nil
	}

	// Some servers do not yet search a message that was just filed, so the
	// newest headers are read as well.
	recent, err := fetchRecentHeaders(imapClient, mbox.Messages, section, limit)
	if err == nil {
		if matched := filterSentHeaders(recent, subject, messageID, limit); len(matched) > 0 {
			return matched, mbox.Messages, nil
		}
	}
	// The newest messages alone cannot show that an older one is absent.
	if searchErr != nil {
		return nil, 0, fmt.Errorf("server search: %w", searchErr)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read the newest messages: %w", err)
	}
	return nil, mbox.Messages, nil
}

// listSentFolders reports whether the server lists the mailbox, and which other
// folders it marks or names as holding sent mail.
func listSentFolders(imapClient *client.Client, mailbox string) (exists bool, others []string, err error) {
	boxes := make(chan *imap.MailboxInfo, 32)
	done := make(chan error, 1)
	go func() { done <- imapClient.List("", "*", boxes) }()
	for box := range boxes {
		switch {
		case box.Name == mailbox || (strings.EqualFold(mailbox, "INBOX") && strings.EqualFold(box.Name, "INBOX")):
			exists = true
		case mailboxHasAttr(box, imap.NoSelectAttr, `\NonExistent`):
		case mailboxHasAttr(box, imap.SentAttr) || namedSent(box.Name):
			others = append(others, box.Name)
		}
	}
	if err := <-done; err != nil {
		return false, nil, err
	}
	slices.Sort(others)
	return exists, others, nil
}

// namedSent reports whether "sent" is a word of the folder name, which it is not
// in "Presentations".
func namedSent(name string) bool {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return !unicode.IsLetter(r) })
	return slices.Contains(words, "sent")
}

func quotedList(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = fmt.Sprintf("%q", name)
	}
	return strings.Join(quoted, ", ")
}

func fetchRecentHeaders(imapClient *client.Client, total uint32, section *imap.BodySectionName, limit int) ([]string, error) {
	if total == 0 {
		return nil, nil
	}
	window := uint32(50)
	if limit > 0 {
		candidate := uint32(limit * 20)
		if candidate > window {
			window = candidate
		}
	}
	if window > total {
		window = total
	}
	start := total - window + 1
	seq := new(imap.SeqSet)
	seq.AddRange(start, total)
	msgs := make(chan *imap.Message, window)
	done := make(chan error, 1)
	go func() {
		done <- imapClient.Fetch(seq, []imap.FetchItem{section.FetchItem()}, msgs)
	}()
	var headers []string
	for msg := range msgs {
		if body := msg.GetBody(section); body != nil {
			data, err := io.ReadAll(body)
			if err != nil {
				return nil, fmt.Errorf("read sentcheck headers: %w", err)
			}
			headers = append(headers, string(data))
		}
	}
	if err := <-done; err != nil {
		return nil, err
	}
	return headers, nil
}

func filterSentHeaders(headers []string, subject, messageID string, limit int) []string {
	var matched []string
	wantSubject := strings.TrimSpace(subject)
	wantMessageID := strings.TrimSpace(messageID)
	for i := len(headers) - 1; i >= 0; i-- {
		hdr := headers[i]
		parsed, err := mail.ReadMessage(strings.NewReader(hdr))
		if err != nil {
			continue
		}
		if wantSubject != "" && parsed.Header.Get("Subject") != wantSubject {
			continue
		}
		if wantMessageID != "" && strings.TrimSpace(parsed.Header.Get("Message-ID")) != wantMessageID {
			continue
		}
		matched = append(matched, hdr)
		if limit > 0 && len(matched) >= limit {
			break
		}
	}
	return matched
}
