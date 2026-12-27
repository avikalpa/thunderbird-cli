package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Output shaped for the tool's primary consumer: a coding agent, not a human
// at a terminal.
//
// The human-facing table truncates every column and omits the Message-ID
// entirely, which means a search result cannot be fed back into `tb read`
// without guessing at `--query` again. That single gap is responsible for most
// of the "search failed, hand-hold me" loops. JSON output fixes it by being
// complete, untruncated, and stable enough to address a message by identity.

// messageJSON is the stable wire shape. Field names are snake_case and are
// treated as API: renaming one breaks every caller that parses tb.
type messageJSON struct {
	MessageID string `json:"message_id"`
	Subject   string `json:"subject"`
	From      string `json:"from"`
	Account   string `json:"account"`
	Folder    string `json:"folder"`
	FolderTag string `json:"folder_tag,omitempty"`
	Date      string `json:"date"`
	DateRaw   string `json:"date_raw,omitempty"`
	Snippet   string `json:"snippet,omitempty"`
	Profile   string `json:"profile,omitempty"`
	// Body is present only when --body was requested.
	Body string `json:"body,omitempty"`
	// BodyMissing says why --body has nothing to include for this message.
	BodyMissing string `json:"body_missing,omitempty"`
	// Attachments is present only when --attachments was requested.
	Attachments []attachmentInfo `json:"attachments,omitempty"`
	// AlsoIn names the other account:folder pairs holding this same message.
	AlsoIn []string `json:"also_in,omitempty"`
	// Importance is present only when --important was requested, with the
	// reasons behind it so the ranking can be judged rather than trusted.
	Importance    *int     `json:"importance,omitempty"`
	ImportanceWhy []string `json:"importance_why,omitempty"`
	// Read is the exact command that retrieves this message in full. Emitting
	// it removes a whole class of malformed follow-up calls.
	Read string `json:"read,omitempty"`
}

// resultJSON wraps hits with the scope they were found in. An agent must be
// able to tell "no such mail" from "searched the wrong place" without asking a
// human, so the scope travels with the result.
type resultJSON struct {
	Query string `json:"query,omitempty"`
	// Outcome is "match", "no_match" (nothing matched and coverage is
	// verified, or "partial" by the operator's choice), or "coverage_unverified" (nothing matched, and tb cannot
	// vouch that it saw all the mail in scope). Automations must branch on
	// this, never on count alone.
	Outcome  string        `json:"outcome,omitempty"`
	Count    int           `json:"count"`
	Messages []messageJSON `json:"messages"`
	// OutsideWindow holds matches that fall outside the requested date range.
	// They are context, not results, and never counted.
	OutsideWindow []messageJSON `json:"outside_window,omitempty"`
	// OtherAccounts holds matches outside the requested account. The index
	// keeps one row per Message-ID, so one of these may also sit in the
	// requested account; their presence makes an empty result unverified.
	OtherAccounts []messageJSON `json:"other_accounts,omitempty"`
	// SameSubject holds messages that share the subject of a --thread result but
	// that no reply header connects to it. They are not part of the
	// conversation.
	SameSubject []messageJSON `json:"same_subject,omitempty"`
	Scope       scopeJSON     `json:"scope"`
	Coverage    *coverageJSON `json:"coverage,omitempty"`
	// Notes carry anything that changed the meaning of the result: a widened
	// search, a swapped profile, a stale cache.
	Notes []string `json:"notes,omitempty"`
}

type scopeJSON struct {
	Profile     string   `json:"profile"`
	Folders     int      `json:"folders_searched"`
	FolderNames []string `json:"folder_names,omitempty"`
	Account     string   `json:"account,omitempty"`
	Since       string   `json:"since,omitempty"`
	Till        string   `json:"till,omitempty"`
	CacheAge    string   `json:"cache_age,omitempty"`
}

func toMessageJSON(m MailSummary, readProfile string) messageJSON {
	date := m.Date
	if !m.When.IsZero() {
		date = m.When.Format(time.RFC3339)
	}
	out := messageJSON{
		MessageID: strings.TrimSpace(m.MessageID),
		Subject:   m.Subject,
		From:      m.From,
		Account:   m.Account,
		Folder:    m.Folder,
		FolderTag: m.FolderTag,
		Date:      date,
		Snippet:   m.Snippet,
		Profile:   m.Profile,
	}
	if !m.When.IsZero() && m.Date != "" {
		out.DateRaw = m.Date
	}
	if out.MessageID != "" {
		out.Read = readCommand(out.MessageID, readProfile, runtime.GOOS)
	}
	out.Body = m.Body
	out.BodyMissing = m.BodyMissing
	out.Attachments = m.Attachments
	out.AlsoIn = m.AlsoIn
	if len(m.ImportanceWhy) > 0 {
		score := m.ImportanceScore
		out.Importance = &score
		out.ImportanceWhy = m.ImportanceWhy
	}
	return out
}

// readCommand is the line that opens a search result. It names the profile the
// search used, so a hit held only in a non-default profile is found again.
func readCommand(messageID, profile, goos string) string {
	command := "tb read " + shellFlag("message-id", messageID, goos)
	if profile != "" {
		command += " " + shellFlag("profile", profile, goos)
	}
	return command
}

// sentcheckCommand is the line that asks the server again whether a message is in
// Sent, printed when a send could not be confirmed.
func sentcheckCommand(from, messageID, profile, goos string) string {
	command := "tb mail sentcheck " + shellFlag("from", from, goos) + " " + shellFlag("message-id", messageID, goos)
	if profile != "" {
		command += " " + shellFlag("profile", profile, goos)
	}
	return command
}

// shellFlag writes --name value so that the shell hands tb the value unchanged.
// A Message-ID is chosen by whoever sent the mail and may hold $, backticks or
// quotes, which a shell can expand or run.
//
// Windows has two shells and no quoting common to both: cmd.exe does not treat
// single quotes as quotes, and PowerShell expands $ inside double quotes. A
// value that double quotes cannot carry in both is printed base64-encoded under
// --name-b64, which neither shell has anything to interpret in.
func shellFlag(name, value, goos string) string {
	if goos != "windows" {
		return "--" + name + " '" + strings.ReplaceAll(value, "'", `'\''`) + "'"
	}
	if windowsQuotable(value) {
		return "--" + name + ` "` + value + `"`
	}
	return "--" + name + "-b64 " + base64.RawURLEncoding.EncodeToString([]byte(value))
}

// windowsQuotable reports whether cmd.exe and PowerShell both read "s" as s.
// Non-ASCII is refused because PowerShell takes typographic quotes for quotes,
// and a trailing backslash would escape the closing quote.
func windowsQuotable(s string) bool {
	for _, r := range s {
		if r < ' ' || r > '~' || strings.ContainsRune("\"$%!`", r) {
			return false
		}
	}
	return !strings.HasSuffix(s, `\`)
}

// flagFromB64 fills value from the --name-b64 spelling that shellFlag prints.
func flagFromB64(name string, value *string, encoded string) error {
	if encoded == "" {
		return nil
	}
	if *value != "" {
		return fmt.Errorf("give --%s or --%s-b64, not both", name, name)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return fmt.Errorf("--%s-b64: %w", name, err)
	}
	*value = string(raw)
	return nil
}

// profileSelector is a --profile value under which a later run of tb resolves to
// p again: its name where that is enough, else its directory.
func (a *App) profileSelector(p Profile) string {
	for _, s := range []string{p.Name, filepath.Base(p.AbsolutePath)} {
		if got, err := a.resolveProfile(s); err == nil && got.Name == p.Name && got.AbsolutePath == p.AbsolutePath {
			return s
		}
	}
	return p.AbsolutePath
}

func toMessagesJSON(msgs []MailSummary, readProfile string) []messageJSON {
	out := make([]messageJSON, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, toMessageJSON(m, readProfile))
	}
	return out
}

// emitJSON writes one JSON document to stdout. Indented because these results
// are read by a model as often as they are parsed by code, and indentation
// costs little next to the message bodies.
func emitJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// wantJSON reports whether output should be JSON. Explicit --json always wins;
// otherwise TB_JSON=1 turns it on globally so an agent can set it once per
// session instead of remembering the flag on every call.
func wantJSON(flagSet bool) bool {
	if flagSet {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TB_JSON"))) {
	case "", "0", "false", "no":
		return false
	}
	return true
}

// folderNames lists mailbox names for a scope report, bounded so the JSON stays
// readable when a short --folder matches everything.
func folderNames(boxes []Mailbox, max int) []string {
	out := make([]string, 0, len(boxes))
	for i, b := range boxes {
		if i >= max {
			out = append(out, fmt.Sprintf("... (+%d more)", len(boxes)-max))
			break
		}
		out = append(out, b.Name)
	}
	return out
}
