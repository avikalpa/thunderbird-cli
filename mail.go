package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-mbox"
	flag "github.com/spf13/pflag"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
	"regexp"
	"runtime"
	"text/tabwriter"
	"unicode"
	"unicode/utf8"
)

type App struct {
	Root string
}

type syncOptions struct {
	Timeout  time.Duration
	Headless bool
}

type Profile struct {
	Name         string
	Path         string
	AbsolutePath string
	IsRelative   bool
	Default      bool
}

type Mailbox struct {
	Name string
	Path string
	Size int64
}

type MailSummary struct {
	Profile   string
	Folder    string
	Subject   string
	From      string
	Date      string
	MessageID string
	Snippet   string
	When      time.Time
	Account   string
	Search    string
	FolderTag string
	// Signals used to tell mail addressed to a person from bulk mail. Stored
	// rather than scored at ingest so ranking can change without a re-ingest.
	ImportanceScore int
	ImportanceWhy   []string
	To              string // decoded To header (populated by parseMessageFull)
	Cc              string // decoded Cc header (populated by parseMessageFull)
	Recipients      string // To + Cc, decoded
	ListID          string // List-Id / List-Unsubscribe presence marks bulk mail
	InReplyTo       string
	References      string
	ReplyTo         string
	Attachments     []attachmentInfo
	// BodyMissing says why there is no body to show (parseMessageFull,
	// hydrateMessages).
	BodyMissing string
	// AlsoIn lists the other folders holding the same Message-ID, so a message
	// delivered to several accounts collapses to one result.
	AlsoIn []string
	Body   string // populated only on demand (tb q --body)
}

const (
	maxBodyBytes       = 1 << 20  // cap plain body read for simple messages
	maxMessageBytes    = 12 << 20 // cap total message read to avoid huge attachments
	maxPartBytes       = 2 << 20  // cap per MIME part when decoding bodies
	defaultMaxMessages = 0        // 0 = no cap; use --max-messages/--tail to bound scans
	defaultIndexTail   = 0        // 0 = full history; set --tail to bound indexing if desired
)

type ingestOptions struct {
	accountEmail string
	folderLike   string
	syncFirst    bool
	prune        bool
	maxMessages  int
	tailCount    int
	fullRescan   bool
}

// folderFingerprint records what tb has already ingested from a folder.
//
// The v2 form carries the ingested size as well as the mtime, which is what
// makes append-only incremental ingest possible. Older v1 values ("mtime:size")
// are treated as "unknown size" and simply force one full rescan.
func folderFingerprint(modTime time.Time, size int64) string {
	return fmt.Sprintf("v4|%d|%d", modTime.UnixNano(), size)
}

// fingerprintIngestedSize reports the size tb last ingested to, if known.
func fingerprintIngestedSize(fingerprint string) (int64, bool) {
	parts := strings.Split(fingerprint, "|")
	// Older fingerprints came from builds that could leave a folder partly
	// indexed, or (v3) skip unreadable messages without recording it. Treating
	// them as unknown forces one full rescan per folder after an upgrade.
	if len(parts) != 3 || parts[0] != "v4" {
		return 0, false
	}
	size, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || size < 0 {
		return 0, false
	}
	return size, true
}

// mboxAppendOffset decides whether a folder only grew, so ingest can resume
// from where it stopped instead of re-reading the file.
//
// It requires the file to be larger than last time AND the previous end to sit
// exactly on an mbox message separator. A compacted or rewritten mbox will not
// satisfy the second condition, and falls back to a full rescan.
func mboxAppendOffset(path string, prevSize, currentSize int64) (int64, bool) {
	if prevSize <= 0 || currentSize <= prevSize {
		return 0, false
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if _, err := f.Seek(prevSize, io.SeekStart); err != nil {
		return 0, false
	}
	head := make([]byte, 5)
	if _, err := io.ReadFull(f, head); err != nil {
		return 0, false
	}
	if string(head) != "From " {
		return 0, false
	}
	return prevSize, true
}

func fingerprintKey(profile string, path string) string {
	return fmt.Sprintf("fp|%s|%s", profile, path)
}

func mailMain(args []string) {
	if len(args) == 0 {
		mailUsage()
		return
	}
	app := newApp()
	// Accept flags before OR after positionals (see reorderArgs).
	args = append([]string{args[0]}, reorderArgs(args[1:])...)
	switch args[0] {
	case "profiles":
		cmd := flag.NewFlagSet("profiles", flag.ExitOnError)
		cmd.Parse(args[1:])
		if err := app.printProfiles(); err != nil {
			log.Fatalf("profiles: %v", err)
		}
	case "read":
		// Alias for show.
		mailMain(append([]string{"show"}, args[1:]...))
		return
	case "send":
		// Alias for compose.
		mailMain(append([]string{"compose"}, args[1:]...))
		return
	case "offline":
		if err := runOfflineCLI(app, args[1:]); err != nil {
			log.Fatalf("offline: %v", err)
		}
	case "index":
		cmd := flag.NewFlagSet("index", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		folderLike := cmd.String("folder", "", "restrict to folders containing this name")
		account := cmd.String("account", "", "filter by account email")
		accountShort := cmd.String("ac", "", "alias for --account")
		tailCount := cmd.Int("tail", defaultIndexTail, "keep only last N messages per folder (0 = all)")
		cmd.Parse(args[1:])
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		if err := app.buildIndex(*profileName, *folderLike, acct, *tailCount); err != nil {
			log.Fatalf("index: %v", err)
		}
	case "folders":
		cmd := flag.NewFlagSet("folders", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		cmd.Parse(args[1:])
		if err := app.printFolders(*profileName); err != nil {
			log.Fatalf("folders: %v", err)
		}
	case "recent":
		cmd := flag.NewFlagSet("recent", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		limit := cmd.Int("limit", 20, "max messages to show")
		query := cmd.String("query", "", "substring filter against subject/from/body")
		account := cmd.String("account", "", "filter by account email")
		accountShort := cmd.String("ac", "", "alias for --account")
		raw := cmd.Bool("raw", false, "plain output with account and message-id; better for scripts")
		syncFirst := cmd.Bool("sync", false, "run Thunderbird/Betterbird sync before reading the mailbox tail")
		cmd.Parse(args[1:])
		pos := cmd.Args()
		folder := ""
		if len(pos) > 0 {
			folder = pos[0]
		}
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		if err := app.recent(folder, *profileName, acct, *limit, *query, *raw, *syncFirst); err != nil {
			log.Fatalf("recent: %v", err)
		}
	case "unified":
		cmd := flag.NewFlagSet("unified", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		limit := cmd.Int("limit", 20, "max messages to show")
		query := cmd.String("query", "", "substring filter against subject/from/body")
		account := cmd.String("account", "", "filter by account email")
		accountShort := cmd.String("ac", "", "alias for --account")
		raw := cmd.Bool("raw", false, "plain output with account and message-id; better for scripts")
		syncFirst := cmd.Bool("sync", false, "run Thunderbird/Betterbird sync before reading the unified inbox tail")
		oldest := cmd.Bool("oldest", false, "show oldest matches first instead of newest")
		ignoreAccountsCSV := cmd.String("ignore-account", "", "comma-separated account emails to ignore")
		ignoreFoldersCSV := cmd.String("ignore-folder", "", "comma-separated folder substrings to ignore")
		cmd.Parse(args[1:])
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		if err := app.unifiedInbox(*profileName, acct, *limit, *query, *raw, *syncFirst, *oldest, splitCSV(*ignoreAccountsCSV), splitCSV(*ignoreFoldersCSV)); err != nil {
			log.Fatalf("unified: %v", err)
		}
	case "search":
		cmd := flag.NewFlagSet("search", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		folderLike := cmd.String("folder", "", "restrict to folders containing this name")
		limit := cmd.Int("limit", 25, "max results across folders")
		since := cmd.String("since", "", "only include messages on/after YYYY-MM-DD")
		sinceShort := cmd.String("ds", "", "alias for --since")
		till := cmd.String("till", "", "only include messages on/before YYYY-MM-DD")
		tillShort := cmd.String("dt", "", "alias for --till")
		account := cmd.String("account", "", "filter by account email (accepts plus-addresses)")
		accountShort := cmd.String("ac", "", "alias for --account")
		recipient := cmd.String("to", "", "restrict to messages whose To/Cc contains this")
		raw := cmd.Bool("raw", false, "plain output (no table; LLM-friendly)")
		legacyNoFancy := cmd.Bool("no-fancy", false, "deprecated: use --raw")
		refresh := cmd.Bool("refresh", false, "incremental refresh (ingest changed folders) before searching")
		fullRescan := cmd.Bool("full-rescan", false, "force full rescan into the configured cache backend before searching")
		fuzzy := cmd.Bool("fuzzy", false, "fuzzy token match (all tokens must appear)")
		cmd.Parse(args[1:])
		pos := cmd.Args()
		if len(pos) < 1 {
			log.Fatalf("search: query required")
		}
		useRaw := *raw || *legacyNoFancy
		var sinceTime time.Time
		if *since != "" {
			t, err := time.Parse("2006-01-02", *since)
			if err != nil {
				log.Fatalf("search: bad --since date (use YYYY-MM-DD): %v", err)
			}
			sinceTime = t
		}
		if sinceTime.IsZero() && *sinceShort != "" {
			t, err := time.Parse("2006-01-02", *sinceShort)
			if err != nil {
				log.Fatalf("search: bad --ds date (use YYYY-MM-DD): %v", err)
			}
			sinceTime = t
		}
		var tillTime time.Time
		if *till != "" {
			t, err := time.Parse("2006-01-02", *till)
			if err != nil {
				log.Fatalf("search: bad --till date (use YYYY-MM-DD): %v", err)
			}
			tillTime = t.Add(24 * time.Hour) // inclusive
		}
		if tillTime.IsZero() && *tillShort != "" {
			t, err := time.Parse("2006-01-02", *tillShort)
			if err != nil {
				log.Fatalf("search: bad --dt date (use YYYY-MM-DD): %v", err)
			}
			tillTime = t.Add(24 * time.Hour)
		}
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		if err := app.searchWithRecipient(pos[0], *profileName, *folderLike, acct, *recipient, *limit, useRaw, sinceTime, tillTime, *refresh, *fullRescan, *fuzzy); err != nil {
			log.Fatalf("search: %v", err)
		}
	case "compose":
		cmd := flag.NewFlagSet("compose", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path (defaults to Thunderbird/Betterbird default)")
		to := cmd.String("to", "", "comma-separated recipients")
		cc := cmd.String("cc", "", "cc recipients")
		from := cmd.String("from", "", "sender email/identity")
		subject := cmd.String("subject", "", "subject")
		body := cmd.String("body", "", "body text")
		bodyFile := cmd.String("body-file", "", "read the body from this file ('-' reads stdin); avoids shell quoting for long messages")
		inReplyTo := cmd.String("in-reply-to", "", "Message-ID this message replies to; sets In-Reply-To (and References if unset)")
		references := cmd.String("references", "", "comma/space separated Message-ID chain for the References header")
		openComposer := cmd.Bool("open", true, "open Thunderbird compose window")
		sendNow := cmd.Bool("send", false, "auto-send headlessly via an isolated Betterbird/Thunderbird profile clone")
		verify := cmd.Duration("verify", 0, "after --send, poll the Sent mailbox this long to confirm the Message-ID landed (0 = skip)")
		asJSON := cmd.Bool("json", false, "emit JSON output; exit 3 means sent but a post-send step failed")
		cmd.Parse(args[1:])
		jsonOut := wantJSON(*asJSON)
		if *to == "" {
			exitSendCommand("compose", jsonOut, fmt.Errorf("--to is required"))
		}
		if !*openComposer && !*sendNow {
			exitSendCommand("compose", jsonOut, fmt.Errorf("nothing to do (set --open or --send)"))
		}
		messageBody := *body
		if *bodyFile != "" {
			if *body != "" {
				exitSendCommand("compose", jsonOut, fmt.Errorf("use either --body or --body-file, not both"))
			}
			loaded, err := readBodyFile(*bodyFile)
			if err != nil {
				exitSendCommand("compose", jsonOut, err)
			}
			messageBody = loaded
		}
		req := composeRequest{
			To:         *to,
			Cc:         *cc,
			From:       *from,
			Subject:    *subject,
			Body:       messageBody,
			InReplyTo:  *inReplyTo,
			References: *references,
		}
		if err := app.composeWithOptions(*profileName, req, *openComposer, *sendNow, *verify, jsonOut); err != nil {
			exitSendCommand("compose", jsonOut, err)
		}
	case "q", "ask":
		cmd := flag.NewFlagSet("q", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		account := cmd.String("account", "", "restrict to one account email")
		accountShort := cmd.String("ac", "", "alias for --account")
		limit := cmd.Int("limit", 10, "max results")
		since := cmd.String("since", "", "YYYY-MM-DD, YYYY-MM, today, yesterday, or an offset like 7d / 24h / 3mo")
		till := cmd.String("till", "", "upper bound, same formats as --since")
		today := cmd.Bool("today", false, "shorthand for --since today")
		asJSON := cmd.Bool("json", false, "force JSON output (the default when stdout is not a terminal)")
		text := cmd.Bool("text", false, "force human-readable output")
		includeAll := cmd.Bool("include-noise", false, "do not demote Trash/Junk copies")
		noRefresh := cmd.Bool("no-refresh", false, "do not launch the mail client to sync; mail already on disk is still indexed before searching")
		sender := cmd.String("from", "", "restrict to messages whose From contains this")
		recipient := cmd.String("to", "", "restrict to messages whose To/Cc contains this")
		attach := cmd.Bool("attachments", false, "list each message's attachments")
		withBody := cmd.Bool("body", false, "include message bodies, so no follow-up read is needed")
		bodyChars := cmd.Int("body-chars", 4000, "max body characters per message")
		thread := cmd.Bool("thread", false, "expand the top hit into its whole conversation, oldest first")
		important := cmd.Bool("important", false, "rank by importance (direct/thread/deadline up, bulk down)")
		cmd.Parse(args[1:])

		now := time.Now()
		sinceSpec := *since
		if *today && sinceSpec == "" {
			sinceSpec = "today"
		}
		sinceTime, err := parseTimeSpec(sinceSpec, now)
		if err != nil {
			log.Fatalf("q: --since: %v", err)
		}
		tillTime, err := endOfTimeSpec(*till, now)
		if err != nil {
			log.Fatalf("q: --till: %v", err)
		}
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		useJSON := wantJSON(*asJSON) || (!*text && !stdoutIsTerminal())
		if *text {
			useJSON = false
		}
		if err := app.agentQuery(queryRequest{
			Query:      strings.Join(cmd.Args(), " "),
			Profile:    *profileName,
			Account:    acct,
			Limit:      *limit,
			Since:      sinceTime,
			Till:       tillTime,
			JSON:       useJSON,
			IncludeAll: *includeAll,
			NoRefresh:  *noRefresh,
			Sender:     *sender,
			Recipient:  *recipient,
			Attach:     *attach,
			WithBody:   *withBody,
			BodyChars:  *bodyChars,
			Thread:     *thread,
			Important:  *important,
		}); err != nil {
			if errors.Is(err, errCoverageUnverified) {
				// The result is already printed; the exit code is for scripts.
				fmt.Fprintf(os.Stderr, "q: %v\n", err)
				os.Exit(3)
			}
			log.Fatalf("q: %v", err)
		}
	case "reply":
		cmd := flag.NewFlagSet("reply", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		account := cmd.String("account", "", "restrict thread lookup to one account")
		messageID := cmd.String("message-id", "", "reply to this exact message instead of resolving a thread")
		from := cmd.String("from", "", "sender identity; defaults to the account that received the message")
		body := cmd.String("body", "", "one-line reply body")
		bodyFile := cmd.String("body-file", "", "read the reply body from this file ('-' reads stdin)")
		send := cmd.Bool("send", false, "actually send; without this the reply is only printed")
		verify := cmd.Duration("verify", 0, "after --send, poll the Sent mailbox this long to confirm delivery")
		asJSON := cmd.Bool("json", false, "emit JSON output; exit 3 means sent but a post-send step failed")
		cmd.Parse(args[1:])
		jsonOut := wantJSON(*asJSON)
		if err := app.replyToThread(replyRequest{
			Query:     strings.Join(cmd.Args(), " "),
			Profile:   *profileName,
			Account:   *account,
			MessageID: *messageID,
			From:      *from,
			Body:      *body,
			BodyFile:  *bodyFile,
			Send:      *send,
			Verify:    *verify,
			JSON:      jsonOut,
		}); err != nil {
			exitSendCommand("reply", jsonOut, err)
		}
	case "credential", "credentials":
		// The subcommand is read from the parsed positionals, not from
		// args[1]: reorderArgs hoists flags ahead of positionals, so
		// `credential set --host x` arrives here as `credential --host x set`.
		cmd := flag.NewFlagSet("credential", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		scheme := cmd.String("scheme", "imap", "imap, smtp, pop3 or mailbox")
		host := cmd.String("host", "", "server hostname the credential belongs to")
		username := cmd.String("username", "", "login username")
		password := cmd.String("password", "", "password (prefer --password-stdin)")
		passwordStdin := cmd.Bool("password-stdin", false, "read the password from stdin; keeps it out of the process list and shell history")
		cmd.Parse(args[1:])
		sub := ""
		if pos := cmd.Args(); len(pos) > 0 {
			sub = pos[0]
		}
		switch sub {
		case "list", "":
			if err := app.listCredentials(*profileName); err != nil {
				log.Fatalf("credential: %v", err)
			}
		case "set":
			secret := *password
			if *passwordStdin {
				data, err := io.ReadAll(os.Stdin)
				if err != nil {
					log.Fatalf("credential: read password from stdin: %v", err)
				}
				secret = strings.TrimRight(string(data), "\r\n")
			}
			if err := app.setCredential(*profileName, *scheme, *host, *username, secret); err != nil {
				log.Fatalf("credential: %v", err)
			}
		default:
			log.Fatalf("credential: unknown subcommand %q (use list or set)", sub)
		}
	case "sentcheck":
		cmd := flag.NewFlagSet("sentcheck", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		from := cmd.String("from", "", "sender identity/account email")
		subject := cmd.String("subject", "", "exact or partial subject to match in Sent")
		messageID := cmd.String("message-id", "", "exact Message-ID to match in Sent")
		mailbox := cmd.String("mailbox", "", "sent mailbox override")
		wait := cmd.Duration("wait", 15*time.Second, "how long to poll IMAP for the sent copy")
		limit := cmd.Int("limit", 1, "maximum matching messages to print")
		var encoded [3]*string
		b64Flags := []struct {
			name  string
			value *string
		}{{"from", from}, {"message-id", messageID}, {"profile", profileName}}
		for i, f := range b64Flags {
			encoded[i] = cmd.String(f.name+"-b64", "", "--"+f.name+", base64url-encoded (printed for Windows shells)")
		}
		cmd.Parse(args[1:])
		for i, f := range b64Flags {
			if err := flagFromB64(f.name, f.value, *encoded[i]); err != nil {
				log.Fatalf("sentcheck: %v", err)
			}
		}
		if *subject == "" && *messageID == "" {
			log.Printf("sentcheck: one of --subject or --message-id is required")
			os.Exit(exitSentUnknown)
		}
		if err := app.sentcheck(*profileName, *from, *subject, *messageID, *mailbox, *wait, *limit); err != nil {
			var notFound *sentNotFoundError
			if errors.As(err, &notFound) {
				log.Printf("sentcheck: %v", err)
				os.Exit(exitSentNotFound)
			}
			log.Printf("sentcheck: could not check, so this does not show whether the message was sent: %v", err)
			os.Exit(exitSentUnknown)
		}
	case "status":
		cmd := flag.NewFlagSet("status", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		account := cmd.String("account", "", "check one account only")
		accountShort := cmd.String("ac", "", "alias for --account")
		recent := cmd.Int("recent", statusRecentDefault, "how many of each folder's newest messages to look for locally")
		asJSON := cmd.Bool("json", false, "force JSON output (the default when stdout is not a terminal)")
		text := cmd.Bool("text", false, "force human-readable output")
		cmd.Parse(args[1:])
		// Exit 1 means behind, so no failure here may end in log.Fatalf.
		if pos := cmd.Args(); len(pos) > 0 {
			log.Printf("status: unexpected argument %q (name an account with --account)", pos[0])
			os.Exit(exitStatusNotChecked)
		}
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		jsonOut := !*text && (wantJSON(*asJSON) || !stdoutIsTerminal())
		state, err := app.mailStatus(os.Stdout, statusOptions{Profile: *profileName, Account: acct, Recent: *recent, JSON: jsonOut})
		if err != nil {
			log.Printf("status: could not check: %v", err)
			if jsonOut {
				_ = json.NewEncoder(os.Stdout).Encode(statusReport{State: state, Recent: *recent, Error: err.Error(), Accounts: []statusAccount{}})
			}
		}
		switch state {
		case statusBehind:
			os.Exit(exitStatusBehind)
		case statusNotChecked:
			os.Exit(exitStatusNotChecked)
		}
	case "quota":
		cmd := flag.NewFlagSet("quota", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		account := cmd.String("account", "", "report one account only")
		accountShort := cmd.String("ac", "", "alias for --account")
		asJSON := cmd.Bool("json", false, "emit JSON output")
		breakdown := cmd.Bool("breakdown", false, "also list senders, years, attachments and the largest messages")
		top := cmd.Int("top", 10, "rows per breakdown list")
		cmd.Parse(args[1:])
		if pos := cmd.Args(); len(pos) > 0 {
			log.Fatalf("quota: unexpected argument %q (name an account with --account)", pos[0])
		}
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		err := app.mailQuota(os.Stdout, quotaOptions{Profile: *profileName, Account: acct, JSON: wantJSON(*asJSON), Breakdown: *breakdown, Top: *top, Progress: os.Stderr})
		if errors.Is(err, errQuotaPartial) {
			fmt.Fprintf(os.Stderr, "quota: %v\n", err)
			os.Exit(exitCodeQuotaPartial)
		}
		if err != nil {
			log.Fatalf("quota: %v", err)
		}
	case "authcheck":
		cmd := flag.NewFlagSet("authcheck", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		from := cmd.String("from", "", "sender identity email")
		to := cmd.String("to", "", "recipient address to send the test to")
		readAs := cmd.String("read-as", "", "account email to poll for the delivered message (defaults to --to)")
		subject := cmd.String("subject", "", "override subject; defaults to an auto-generated authcheck subject")
		body := cmd.String("body", "", "override message body")
		wait := cmd.Duration("wait", 2*time.Minute, "how long to wait for delivery before giving up")
		mailboxes := cmd.String("mailboxes", "", "comma-separated mailbox list to poll; defaults based on the reader account provider")
		cmd.Parse(args[1:])
		var boxes []string
		for _, box := range strings.Split(*mailboxes, ",") {
			box = strings.TrimSpace(box)
			if box != "" {
				boxes = append(boxes, box)
			}
		}
		if err := app.authcheck(*profileName, *from, *to, *readAs, *subject, *body, *wait, boxes); err != nil {
			exitSendCommand("authcheck", false, err)
		}
	case "recover":
		cmd := flag.NewFlagSet("recover", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		folder := cmd.String("folder", "", "the folder to recover, as the warning names it")
		apply := cmd.Bool("apply", false, "back the folder up and add the separator lines; without this nothing is written")
		backupDir := cmd.String("backup-dir", "", "where to put the backup (default: under the tb state directory)")
		asJSON := cmd.Bool("json", false, "force JSON output (the default when stdout is not a terminal)")
		text := cmd.Bool("text", false, "force human-readable output")
		cmd.Parse(args[1:])
		if *folder == "" && len(cmd.Args()) > 0 {
			*folder = cmd.Args()[0]
		}
		if err := app.recoverMail(recoverRequest{
			Profile:   *profileName,
			Folder:    *folder,
			BackupDir: *backupDir,
			Apply:     *apply,
			JSON:      !*text && (wantJSON(*asJSON) || !stdoutIsTerminal()),
		}); err != nil {
			log.Fatalf("recover: %v", err)
		}
	case "move":
		cmd := flag.NewFlagSet("move", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		account := cmd.String("account", "", "account email to operate against")
		accountShort := cmd.String("ac", "", "alias for --account")
		sourceMailbox := cmd.String("source-mailbox", "", "source mailbox/folder name")
		destMailbox := cmd.String("dest-mailbox", "", "destination mailbox/folder name")
		subject := cmd.String("subject", "", "exact subject to match")
		messageID := cmd.String("message-id", "", "exact Message-ID to match")
		limit := cmd.Int("limit", 1, "maximum matching messages to move")
		cmd.Parse(args[1:])
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		if err := app.moveMail(*profileName, acct, *sourceMailbox, *destMailbox, *subject, *messageID, *limit); err != nil {
			log.Fatalf("move: %v", err)
		}
	case "fetch":
		cmd := flag.NewFlagSet("fetch", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		folderLike := cmd.String("folder", "", "restrict to folders containing this name")
		account := cmd.String("account", "", "filter by account email")
		accountShort := cmd.String("ac", "", "alias for --account")
		syncFirst := cmd.Bool("sync", false, "run Thunderbird/Betterbird sync before ingest")
		prune := cmd.Bool("prune", false, "delete DB rows for this profile that are no longer present on disk")
		fullRescan := cmd.Bool("full", false, "force full rescan instead of incremental ingest")
		maxScan := cmd.Int("max-messages", 0, "optional cap per folder during ingest (0 = all)")
		tailCount := cmd.Int("tail", 0, "keep only last N messages per folder during ingest (0 = all)")
		cmd.Parse(args[1:])
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		if err := app.fetch(*profileName, *folderLike, acct, *syncFirst, *prune, *fullRescan, *maxScan, *tailCount); err != nil {
			log.Fatalf("fetch: %v", err)
		}
	case "sync":
		cmd := flag.NewFlagSet("sync", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		timeout := cmd.Duration("timeout", syncTimeout(), "how long to let Thunderbird/Betterbird fetch mail")
		headless := cmd.Bool("headless", false, "force Thunderbird/Betterbird -headless mode")
		cmd.Parse(args[1:])
		if err := app.sync(*profileName, syncOptions{Timeout: *timeout, Headless: *headless}); err != nil {
			log.Fatalf("sync: %v", err)
		}
	case "store":
		cmd := flag.NewFlagSet("store", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		var accept []string
		cmd.Func("accept", "stop reporting a folder as missing mail (repeatable)", func(v string) error {
			accept = append(accept, v)
			return nil
		})
		cmd.Parse(args[1:])
		if err := app.mailStore(os.Stdout, *profileName, accept); err != nil {
			log.Fatalf("store: %v", err)
		}
	case "help", "-h", "--help":
		mailUsage()
	case "wait-code":
		if err := runWaitCodeCLI(app, args[1:]); err != nil {
			if errors.Is(err, errWaitTimeout) {
				fmt.Fprintf(os.Stderr, "wait-code: %v\n", err)
				os.Exit(1)
			}
			fmt.Fprintf(os.Stderr, "wait-code: %v\n", err)
			os.Exit(2)
		}
	case "show":
		cmd := flag.NewFlagSet("show", flag.ExitOnError)
		profileName := cmd.String("profile", "", "profile name or path")
		folderLike := cmd.String("folder", "", "folder name/substring to search")
		query := cmd.String("query", "", "substring match against subject/from/body")
		messageID := cmd.String("message-id", "", "exact Message-ID match; more reliable than substring search when you already have a recent/raw hit")
		messageIDB64 := cmd.String("message-id-b64", "", "--message-id, base64url-encoded (printed for Windows shells)")
		profileB64 := cmd.String("profile-b64", "", "--profile, base64url-encoded (printed for Windows shells)")
		limit := cmd.Int("limit", 1, fmt.Sprintf("max messages to display; with --thread, of the conversation (then %d unless given, 0 for all)", readThreadLimit))
		account := cmd.String("account", "", "filter by account email")
		accountShort := cmd.String("ac", "", "alias for --account")
		thread := cmd.Bool("thread", false, "show the conversation of the first match (same subject, linked by reply headers), oldest first")
		saveAttach := cmd.String("save-attachments", "", "write the message's attachments into this directory")
		cmd.Parse(args[1:])
		if err := flagFromB64("message-id", messageID, *messageIDB64); err != nil {
			log.Fatalf("show: %v", err)
		}
		if err := flagFromB64("profile", profileName, *profileB64); err != nil {
			log.Fatalf("show: %v", err)
		}
		if *thread {
			given := false
			cmd.Visit(func(f *flag.Flag) { given = given || f.Name == "limit" })
			if !given {
				*limit = readThreadLimit
			}
		}
		if *messageID == "" && (*folderLike == "" || *query == "") {
			log.Fatalf("show: either --message-id, or both --folder and --query, are required")
		}
		acct := *account
		if acct == "" {
			acct = *accountShort
		}
		if *saveAttach != "" {
			if err := app.saveMessageAttachments(*profileName, *messageID, *folderLike, *query, acct, *saveAttach); err != nil {
				log.Fatalf("show: %v", err)
			}
			return
		}
		if err := app.showMail(*profileName, *folderLike, *query, *messageID, acct, *limit, *thread); err != nil {
			log.Fatalf("show: %v", err)
		}
	default:
		mailUsage()
	}
}

func mailUsage() {
	log.Println("Usage: tb mail <command> [options]")
	log.Println("Commands:")
	log.Println("  profiles                             list Thunderbird profiles from profiles.ini")
	log.Println("  folders [--profile name]             list mailboxes for a profile")
	log.Println("  recent [folder] [--profile p] [--account/--ac email] [--limit N] [--query q] [--raw] [--sync]  show newest messages from a folder (defaults to the inbox) before narrowing search terms")
	log.Println("  unified [--profile p] [--account/--ac email] [--limit N] [--query q] [--raw] [--sync] [--oldest] [--ignore-account a,b] [--ignore-folder x,y]  show a unified inbox list across accounts")
	log.Println("  search <query> [--since/--ds YYYY-MM-DD] [--till/--dt YYYY-MM-DD] [--account/--ac email] [--to addr] [--folder name] [--refresh] [--full-rescan] [--raw] [--fuzzy]")
	log.Println("  wait-code [--account email] [--to addr] [--from sender] [--query q] [--since spec] [--timeout 2m] [--interval 3s] [--mode auto|imap|local] [--code-regex re]")
	log.Println("  offline [--profile p] [--account/--ac email] [--apply] [--marionette host:port]  report folders without message bodies and junk folders not checked for new mail; --apply has the client fix and download them")
	log.Println("  index [--profile p] [--folder f] [--account/--ac email] [--tail N]   prebuild cache for faster search")
	log.Println("  fetch [--profile p] [--sync] [--prune] [--full] [--account/--ac email] [--folder f] [--max-messages N] [--tail N]  ingest mail into the configured cache backend")
	log.Println("  sync [--profile p] [--timeout 90s] [--headless]  run Thunderbird/Betterbird sync without requiring a cache backend")
	log.Println("  store [--profile p] [--accept <folder>]  check that downloaded mail is still on disk (exit 1 if some is missing)")
	log.Println("  show/read [... --save-attachments DIR]  extract attachments to disk")
	log.Println("  show/read [--folder <name> --query <text> | --message-id <id>] [--profile p] [--account/--ac email] [--limit N] [--thread]  print full messages or a whole thread")
	log.Println("  compose/send --to ... [--from a@b] [--subject s] [--body t | --body-file f] [--in-reply-to <id>] [--references <ids>] [--send --open=false] [--verify 30s]  open or headlessly send mail")
	log.Println("  sentcheck [--from a@b] [--subject s | --message-id id] [--profile p] [--mailbox Sent] [--wait 15s] [--limit N]  verify sent mail online via IMAP (exit 0 found, 1 not there, 2 could not check)")
	log.Println("  status [--profile p] [--account/--ac email] [--recent 50] [--json|--text]  is local mail current: server and index counts per folder; read-only (exit 0 current, 1 behind, 2 could not check)")
	log.Println("  quota [--account/--ac email] [--breakdown] [--top N] [--json]  show how full each IMAP account is and what takes the space; read-only")
	log.Println("  authcheck --from a@b --to c@d [--read-as x@y] [--wait 2m] [--mailboxes m1,m2]  send a test and print authentication headers from the receiving account")
	log.Println("  move [--profile p] --account a@b --source-mailbox Junk --dest-mailbox INBOX [--message-id <id> | --subject s] [--limit N]  move matching remote IMAP mail")
	log.Println("  recover --folder <name> [--apply]    recover mail that lost its separator lines; only reports unless --apply")
	log.Println("  reply <query> | --message-id <id>  --body-file f [--from a@b] [--send] [--verify 60s]  reply in the right thread; prints a dry run unless --send")
	log.Println("  credential set --scheme imap|smtp --host h --username u --password-stdin   store an account password in the profile (NSS-encrypted)")
	log.Println("  credential list                      show which hosts have stored credentials (never the secrets)")
}

func newApp() *App {
	root := os.Getenv("THUNDERBIRD_HOME")
	if strings.TrimSpace(root) != "" {
		return &App{Root: root}
	}
	return &App{Root: detectThunderbirdRoot()}
}

func detectThunderbirdRoot() string {
	home := os.Getenv("HOME")
	candidates := []string{
		filepath.Join(home, ".var", "app", "eu.betterbird.Betterbird", ".thunderbird"),
		filepath.Join(home, ".var", "app", "org.mozilla.Thunderbird", ".thunderbird"),
		filepath.Join(home, ".thunderbird"),
	}

	for _, root := range candidates {
		if _, err := os.Stat(filepath.Join(root, "profiles.ini")); err == nil {
			return root
		}
	}
	for _, root := range candidates {
		if st, err := os.Stat(root); err == nil && st.IsDir() {
			return root
		}
	}

	return candidates[0]
}

func indexPath(profile Profile) string {
	return filepath.Join(profile.AbsolutePath, ".tb-index.json")
}

func (a *App) printProfiles() error {
	profiles, err := a.loadProfiles()
	if err != nil {
		return err
	}
	if len(profiles) == 0 {
		fmt.Printf("No profiles found under %s\n", a.Root)
		return nil
	}
	fmt.Printf("%-12s %-8s %s\n", "Name", "Default", "Path")
	for _, p := range profiles {
		def := ""
		if p.Default {
			def = "yes"
		}
		fmt.Printf("%-12s %-8s %s\n", p.Name, def, p.AbsolutePath)
	}
	return nil
}

func (a *App) printFolders(profileName string) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return err
	}
	if len(boxes) == 0 {
		fmt.Printf("No mailboxes found under %s\n", profile.AbsolutePath)
		return nil
	}
	fmt.Printf("Mailboxes for %s (%s):\n", profile.Name, profile.AbsolutePath)
	for _, b := range boxes {
		fmt.Printf("- %s [%s]\n", b.Name, byteSize(b.Size))
	}
	return nil
}

func (a *App) recent(folder, profileName, accountEmail string, limit int, query string, raw bool, syncFirst bool) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	accountEmail = strings.ToLower(strings.TrimSpace(accountEmail))
	if syncFirst {
		// --sync was asked for explicitly. Continuing on failure would answer
		// from a stale cache while looking like fresh mail, which already
		// produced a false "no such email" conclusion.
		if err := a.syncProfile(profile); err != nil {
			return fmt.Errorf("sync profile %s: %w (re-run without --sync to search the existing cache)", profile.Name, err)
		}
	}
	a.logStoreLosses(profile, accountEmail)
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return err
	}
	dirToAccount, err := a.accountDirIndex(profile)
	if err != nil {
		return fmt.Errorf("account index: %w", err)
	}
	boxes, err = filterMailboxes(boxes, folder, a.canonicalAccount(profile, accountEmail), dirToAccount)
	if err != nil {
		return err
	}
	scope := folder
	if folder == "" {
		// No folder given: read the inbox(es) rather than refusing. Requiring a
		// positional folder made the most common lookup fail on first try.
		inboxes := inboxMailboxes(boxes)
		if len(inboxes) == 0 {
			return fmt.Errorf("no inbox folder found; name a folder explicitly (available: %s)", describeFolders(boxes, 8))
		}
		boxes = inboxes
		scope = "inbox"
	}
	var messages []MailSummary
	var skips skipTracker
	for _, box := range boxes {
		targetAccount := accountEmail
		if targetAccount == "" {
			targetAccount = accountForPath(box.Path, dirToAccount)
		}
		boxMessages, err := readMailboxRecent(box, limit, query)
		if err != nil {
			skips.note("recent", box.Name, err)
			continue
		}
		decorateMessages(boxMessages, profile.Name, targetAccount)
		messages = append(messages, boxMessages...)
	}
	skips.report()
	if len(messages) == 0 {
		// Name the folders actually read: an empty result must never be
		// confusable with having read the wrong mailbox.
		printNothingFound(fmt.Sprintf("No messages found in %s (%d folder(s): %s).", scope, len(boxes), describeFolders(boxes, 6)), profile, accountEmail, folder)
		return nil
	}
	sort.Slice(messages, func(i, j int) bool {
		if messages[i].When.IsZero() && messages[j].When.IsZero() {
			return messages[i].Date > messages[j].Date
		}
		if messages[i].When.IsZero() {
			return false
		}
		if messages[j].When.IsZero() {
			return true
		}
		return messages[i].When.After(messages[j].When)
	})
	if limit > 0 && len(messages) > limit {
		messages = messages[:limit]
	}
	if raw {
		for _, m := range messages {
			date := m.Date
			if !m.When.IsZero() {
				date = m.When.Format("2006-01-02 15:04")
			}
			fmt.Printf("%s | %s | %s | %s | %s | %s | %s\n",
				date,
				truncate(m.Account, 32),
				truncate(m.Folder, 36),
				truncate(m.From, 40),
				truncate(m.Subject, 60),
				truncate(m.MessageID, 72),
				truncate(m.Snippet, 120))
		}
		return nil
	}
	fmt.Printf("Recent from %s (profile %s, %d folder(s)):\n", scope, profile.Name, len(boxes))
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "DATE\tACCOUNT\tFOLDER\tFROM\tSUBJECT\tSNIPPET\n")
	fmt.Fprintf(w, "----\t-------\t------\t----\t-------\t-------\n")
	for _, m := range messages {
		date := m.Date
		if !m.When.IsZero() {
			date = m.When.Format("2006-01-02 15:04")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			date,
			truncate(m.Account, 24),
			truncate(m.Folder, 24),
			truncate(m.From, 40),
			truncate(m.Subject, 60),
			truncate(m.Snippet, 100))
	}
	return w.Flush()
}

func (a *App) unifiedInbox(profileName, accountEmail string, limit int, query string, raw bool, syncFirst bool, oldest bool, ignoreAccounts []string, ignoreFolders []string) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	accountEmail = strings.ToLower(strings.TrimSpace(accountEmail))
	ignoreAccounts = normalizeMailFilters(ignoreAccounts)
	ignoreFolders = normalizeMailFilters(ignoreFolders)

	if syncFirst {
		// --sync was asked for explicitly. Continuing on failure would answer
		// from a stale cache while looking like fresh mail, which already
		// produced a false "no such email" conclusion.
		if err := a.syncProfile(profile); err != nil {
			return fmt.Errorf("sync profile %s: %w (re-run without --sync to search the existing cache)", profile.Name, err)
		}
	}

	a.logStoreLosses(profile, accountEmail)
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return err
	}
	dirToAccount, err := a.accountDirIndex(profile)
	if err != nil {
		return fmt.Errorf("account index: %w", err)
	}
	boxes, err = filterMailboxes(boxes, "", a.canonicalAccount(profile, accountEmail), dirToAccount)
	if err != nil {
		return err
	}

	boxes = filterUnifiedInboxMailboxes(boxes, dirToAccount, ignoreAccounts, ignoreFolders)
	if len(boxes) == 0 {
		return fmt.Errorf("no inbox folders matched the current filters")
	}

	perBoxLimit := limit
	if perBoxLimit <= 0 {
		perBoxLimit = 50
	}
	if perBoxLimit < 50 {
		perBoxLimit = 50
	}

	var messages []MailSummary
	for _, box := range boxes {
		targetAccount := accountForPath(box.Path, dirToAccount)
		boxMessages, err := readMailboxRecent(box, perBoxLimit, query)
		if err != nil {
			log.Printf("warn: unified %s: %v", box.Name, err)
			continue
		}
		decorateMessages(boxMessages, profile.Name, targetAccount)
		messages = append(messages, boxMessages...)
	}
	if len(messages) == 0 {
		printNothingFound("No messages found.", profile, accountEmail, "")
		return nil
	}

	sort.Slice(messages, func(i, j int) bool {
		if messages[i].When.IsZero() && messages[j].When.IsZero() {
			if oldest {
				return messages[i].Date < messages[j].Date
			}
			return messages[i].Date > messages[j].Date
		}
		if messages[i].When.IsZero() {
			return oldest
		}
		if messages[j].When.IsZero() {
			return !oldest
		}
		if oldest {
			return messages[i].When.Before(messages[j].When)
		}
		return messages[i].When.After(messages[j].When)
	})
	if limit > 0 && len(messages) > limit {
		messages = messages[:limit]
	}

	if raw {
		for _, m := range messages {
			date := m.Date
			if !m.When.IsZero() {
				date = m.When.Format("2006-01-02 15:04")
			}
			fmt.Printf("%s | %s | %s | %s | %s | %s | %s\n",
				date,
				truncate(m.Account, 32),
				truncate(m.Folder, 36),
				truncate(m.From, 40),
				truncate(m.Subject, 60),
				truncate(m.MessageID, 72),
				truncate(m.Snippet, 120))
		}
		return nil
	}

	title := "Unified inbox"
	if oldest {
		title = "Unified inbox (oldest first)"
	}
	fmt.Printf("%s (profile %s):\n", title, profile.Name)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "DATE\tACCOUNT\tFOLDER\tFROM\tSUBJECT\tSNIPPET\n")
	fmt.Fprintf(w, "----\t-------\t------\t----\t-------\t-------\n")
	for _, m := range messages {
		date := m.Date
		if !m.When.IsZero() {
			date = m.When.Format("2006-01-02 15:04")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			date,
			truncate(m.Account, 24),
			truncate(m.Folder, 24),
			truncate(m.From, 40),
			truncate(m.Subject, 60),
			truncate(m.Snippet, 100))
	}
	return w.Flush()
}

// accountDirIndex maps each account's mail directory to ONE stable label: the
// account's primary identity (the first one Thunderbird lists).
//
// The old version inverted the identity->dirs map, so an account carrying
// several identities (an alias set beside the login address) got whichever
// identity Go's map iteration happened to visit last. The label changed from
// one ingest to the next, and an --account filter that matched on it returned
// nothing for mail that was sitting in the index.
func (a *App) accountDirIndex(profile Profile) (map[string]string, error) {
	return loadAccountDirLabels(profile)
}

// loadAccountDirLabels is accountDirIndex without the receiver, for callers
// that only hold a Profile.
func loadAccountDirLabels(p Profile) (map[string]string, error) {
	dirToAccount := map[string]string{}
	accounts, err := loadAccountInfos(p)
	if err != nil {
		return dirToAccount, err
	}
	for _, acc := range accounts {
		if acc.Label != "" {
			dirToAccount[acc.Dir] = acc.Label
		}
	}
	return dirToAccount, nil
}

// accountInfo is one configured mail account as tb needs it: where its folders
// live, the label results carry, and every address that may be used to name it.
type accountInfo struct {
	Dir        string
	Label      string
	Identities []string
	UserName   string
}

func loadAccountInfos(p Profile) ([]accountInfo, error) {
	prefs, err := parsePrefs(filepath.Join(p.AbsolutePath, "prefs.js"))
	if err != nil {
		return nil, err
	}
	var out []accountInfo
	for _, acc := range splitCSV(prefs["mail.accountmanager.accounts"]) {
		server := prefs[fmt.Sprintf("mail.account.%s.server", acc)]
		dir := accountServerDir(p, prefs, server)
		if dir == "" {
			continue
		}
		info := accountInfo{Dir: dir, UserName: strings.ToLower(strings.TrimSpace(prefs[fmt.Sprintf("mail.server.%s.userName", server)]))}
		for _, id := range splitCSV(prefs[fmt.Sprintf("mail.account.%s.identities", acc)]) {
			email := strings.ToLower(strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.useremail", id)]))
			if email != "" {
				info.Identities = append(info.Identities, email)
			}
		}
		info.Identities = uniqueStrings(info.Identities)
		switch {
		case len(info.Identities) > 0:
			info.Label = info.Identities[0]
		case strings.Contains(info.UserName, "@"):
			info.Label = info.UserName
		}
		out = append(out, info)
	}
	return out, nil
}

func accountServerDir(p Profile, prefs map[string]string, server string) string {
	dir := prefs[fmt.Sprintf("mail.server.%s.directory", server)]
	dirRel := prefs[fmt.Sprintf("mail.server.%s.directory-rel", server)]
	if relPath := resolveProfileRelativeDir(p.AbsolutePath, dirRel); relPath != "" {
		if dir == "" || !pathUsableForProfile(dir, p.AbsolutePath) {
			dir = relPath
		}
	}
	return dir
}

func filterMailboxes(boxes []Mailbox, folderLike, accountEmail string, dirToAccount map[string]string) ([]Mailbox, error) {
	accountEmail = strings.ToLower(strings.TrimSpace(accountEmail))
	if accountEmail != "" {
		var scoped []Mailbox
		for _, b := range boxes {
			if accountForPath(b.Path, dirToAccount) == accountEmail {
				scoped = append(scoped, b)
			}
		}
		boxes = scoped
		if len(boxes) == 0 {
			return nil, fmt.Errorf("no folders for account %s", accountEmail)
		}
	}
	if folderLike == "" {
		return boxes, nil
	}
	needle := strings.ToLower(folderLike)
	var filtered []Mailbox
	for _, b := range boxes {
		if strings.Contains(strings.ToLower(b.Name), needle) || strings.Contains(strings.ToLower(filepath.Base(b.Name)), needle) {
			filtered = append(filtered, b)
		}
	}
	if len(filtered) == 0 {
		// Substring matching fails on real folder names an operator half
		// remembers: "Sent Mail" against "Sent Items", "acme inbox" against
		// "ImapMail/mail.acme-1.example/INBOX". Fall back to requiring every token
		// somewhere in the path before declaring the folder absent.
		filtered = fuzzyMatchMailboxes(boxes, needle)
	}
	if len(filtered) == 0 {
		scope := ""
		if accountEmail != "" {
			scope = fmt.Sprintf(" in account %s", accountEmail)
		}
		return nil, fmt.Errorf("no folders match %q%s; available: %s", folderLike, scope, describeFolders(boxes, 8))
	}
	return filtered, nil
}

// fuzzyMatchMailboxes matches a mailbox when every token of the query appears
// somewhere in its path, in any order.
func fuzzyMatchMailboxes(boxes []Mailbox, needle string) []Mailbox {
	tokens := strings.FieldsFunc(needle, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(tokens) == 0 {
		return nil
	}
	var filtered []Mailbox
	for _, b := range boxes {
		name := strings.ToLower(b.Name)
		matchedAll := true
		for _, token := range tokens {
			if !strings.Contains(name, token) {
				matchedAll = false
				break
			}
		}
		if matchedAll {
			filtered = append(filtered, b)
		}
	}
	return filtered
}

// describeFolders renders a short folder list for messages that would otherwise
// leave the operator guessing which mailboxes were involved.
func describeFolders(boxes []Mailbox, max int) string {
	if len(boxes) == 0 {
		return "(none)"
	}
	names := make([]string, 0, len(boxes))
	for i, b := range boxes {
		if i >= max {
			names = append(names, fmt.Sprintf("... (+%d more)", len(boxes)-max))
			break
		}
		names = append(names, b.Name)
	}
	return strings.Join(names, ", ")
}

// skipTracker records folders that could not be read, deduplicating by folder.
//
// Thunderbird keeps non-mbox files (notably Yahoo's Trash) in the mail tree.
// A single such file used to emit one "invalid mbox format" warning per record
// — over twelve thousand lines for one folder — which trained operators to
// ignore tb's warnings entirely. Benign format failures are now summarised
// once; TB_VERBOSE=1 shows one line per affected folder.
type skipTracker struct {
	benign map[string]bool
	warned map[string]bool
}

// note records a per-mailbox read failure. Real errors are still reported, but
// only once per folder so a corrupt file cannot drown the output either.
func (s *skipTracker) note(scope, name string, err error) {
	first := !s.warned[name]
	if s.warned == nil {
		s.warned = map[string]bool{}
	}
	s.warned[name] = true

	if !errors.Is(err, mbox.ErrInvalidFormat) {
		if first {
			log.Printf("warn: %s %s: %v", scope, name, err)
		}
		return
	}
	if s.benign == nil {
		s.benign = map[string]bool{}
	}
	s.benign[name] = true
	if verboseEnabled() && first {
		log.Printf("warn: %s %s: %v", scope, name, err)
	}
}

// report prints the one-line summary that keeps suppression honest: the
// operator still learns that folders were skipped, and how to see which.
func (s *skipTracker) report() {
	if len(s.benign) == 0 || verboseEnabled() {
		return
	}
	log.Printf("info: skipped %d folder(s) that are not valid mbox files (set TB_VERBOSE=1 to list them)", len(s.benign))
}

func verboseEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TB_VERBOSE"))) {
	case "", "0", "false", "no":
		return false
	}
	return true
}

// inboxMailboxes keeps only inbox folders, used when a command defaults to
// "the inbox" rather than requiring an explicit folder name.
func inboxMailboxes(boxes []Mailbox) []Mailbox {
	var filtered []Mailbox
	for _, b := range boxes {
		if isUnifiedInboxMailbox(b) {
			filtered = append(filtered, b)
		}
	}
	return filtered
}

func filterUnifiedInboxMailboxes(boxes []Mailbox, dirToAccount map[string]string, ignoreAccounts []string, ignoreFolders []string) []Mailbox {
	var filtered []Mailbox
	for _, b := range boxes {
		if !isUnifiedInboxMailbox(b) {
			continue
		}
		account := strings.ToLower(strings.TrimSpace(accountForPath(b.Path, dirToAccount)))
		if account != "" && containsMailFilter(ignoreAccounts, account) {
			continue
		}
		name := strings.ToLower(b.Name)
		if containsMailFilter(ignoreFolders, name) {
			continue
		}
		filtered = append(filtered, b)
	}
	return filtered
}

func isUnifiedInboxMailbox(box Mailbox) bool {
	base := strings.ToLower(filepath.Base(box.Name))
	switch base {
	case "inbox":
		return true
	case "junk", "junk mail", "spam", "trash", "sent", "drafts", "archives":
		return false
	}
	name := strings.ToLower(box.Name)
	return strings.HasSuffix(name, "/inbox") || strings.Contains(name, "/inbox/")
}

func normalizeMailFilters(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.ToLower(strings.TrimSpace(v))
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func containsMailFilter(filters []string, value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, filter := range filters {
		if filter == "" {
			continue
		}
		if value == filter || strings.Contains(value, filter) {
			return true
		}
	}
	return false
}

func matchMessage(summary MailSummary, bodyText, queryLower, messageID string) bool {
	if messageID != "" {
		return strings.TrimSpace(summary.MessageID) == strings.TrimSpace(messageID)
	}
	blob := strings.ToLower(strings.Join([]string{summary.Subject, summary.From, bodyText}, " "))
	if strings.Contains(blob, queryLower) {
		return true
	}
	flatQuery := strings.Join(strings.Fields(queryLower), " ")
	if flatQuery == "" {
		return false
	}
	flatBlob := strings.Join(strings.Fields(blob), " ")
	return strings.Contains(flatBlob, flatQuery)
}

func (a *App) search(query, profileName, folderLike, accountEmail string, limit int, raw bool, since, till time.Time, refresh bool, fullRescan bool, fuzzy bool) error {
	return a.searchWithRecipient(query, profileName, folderLike, accountEmail, "", limit, raw, since, till, refresh, fullRescan, fuzzy)
}

func (a *App) searchWithRecipient(query, profileName, folderLike, accountEmail, recipient string, limit int, raw bool, since, till time.Time, refresh bool, fullRescan bool, fuzzy bool) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	accountEmail = strings.ToLower(strings.TrimSpace(accountEmail))
	store, err := openStore()
	if err != nil {
		return fmt.Errorf("open search store: %w", err)
	}
	defer store.Close()

	ctx := context.Background()
	if refresh && fullRescan {
		log.Printf("info: full rescan requested for profile %s", profile.Name)
	}

	// Auto-refresh: pick up newly arrived mail without the caller having to
	// remember --refresh. Window via TB_AUTO_REFRESH_MINUTES (0 disables).
	if !refresh && !fullRescan && autoRefreshWindow() > 0 {
		if ts, mErr := store.GetMeta(ctx, fmt.Sprintf("last_scan.%s", profile.Name)); mErr == nil && ts != "" {
			if last, pErr := time.Parse(time.RFC3339, ts); pErr == nil && time.Since(last) > autoRefreshWindow() {
				refresh = true
			}
		}
	}

	cacheCount, countErr := store.CountMessages(ctx, profile.Name)
	if countErr == nil && cacheCount == 0 && !refresh && !fullRescan {
		log.Printf("info: cache empty for profile %s, scanning mailbox files directly", profile.Name)
		return a.searchDirectWithRecipient(profile, query, folderLike, accountEmail, recipient, limit, raw, since, till, fuzzy)
	}

	if refresh || fullRescan {
		log.Printf("info: refreshing cache from profile %s", profile.Name)
		if err := a.ingestProfile(ctx, store, profile, ingestOptions{
			accountEmail: accountEmail,
			folderLike:   folderLike,
			syncFirst:    true,
			prune:        fullRescan, // prune only makes sense on full rescan
			fullRescan:   fullRescan,
			maxMessages:  0,
			tailCount:    0,
		}); err != nil {
			return fmt.Errorf("refresh: %w", err)
		}
	}

	acctScope, err := resolveAccountScope(profile, accountEmail)
	if err != nil {
		return err
	}
	hits, err := store.Search(ctx, queryOptions{
		query:          query,
		recipient:      recipient,
		folderPrefixes: acctScope.RelDirs,
		folderLike:     folderLike,
		since:          since,
		till:           till,
		limit:          limit,
		profile:        profile.Name,
	})
	if err != nil {
		log.Printf("warn: search store failed, scanning mailbox files directly: %v", err)
		return a.searchDirectWithRecipient(profile, query, folderLike, accountEmail, recipient, limit, raw, since, till, fuzzy)
	}
	var warnings []string
	gaps := headersOnlyWarnings(profile, profileName, accountEmail, folderLike)
	if boxes, bErr := a.listMailboxes(profile); bErr == nil {
		boxes = boxesInScope(boxes, acctScope)
		if folderLike != "" {
			var named []Mailbox
			for _, b := range boxes {
				if strings.Contains(strings.ToLower(b.Name), strings.ToLower(folderLike)) {
					named = append(named, b)
				}
			}
			boxes = named
		}
		warnings = unreadableWarnings(ctx, store, profile, boxes)
		warnings = append(warnings, a.storeLossWarnings(profile, acctScope)...)
		dirToAccount, _ := a.accountDirIndex(profile)
		warnings = append(warnings, staleAccountWarnings(boxes, dirToAccount, time.Now(), staleAccountThreshold)...)
	}
	if len(hits) == 0 {
		if !since.IsZero() || !till.IsZero() {
			// With --since, keep the outside-window hint near the window: the
			// 90 days before it, or anything after.
			var fbSince time.Time
			if !since.IsZero() {
				fbSince = since.Add(-90 * 24 * time.Hour)
			}
			fallbackHits, fallbackErr := store.Search(ctx, queryOptions{
				query:          query,
				recipient:      recipient,
				folderPrefixes: acctScope.RelDirs,
				folderLike:     folderLike,
				since:          fbSince,
				limit:          3,
				profile:        profile.Name,
			})
			if fallbackErr == nil && len(fallbackHits) > 0 {
				fmt.Println(onlyWhatWasRead("No matches in the requested date range.", gaps))
				scope := "outside the date filter"
				if !since.IsZero() {
					scope = "in the 90 days before --since (or after)"
				}
				fmt.Printf("Found %d matching message(s) %s. Best match: %s | %s | %s\n", len(fallbackHits), scope, fallbackHits[0].Date, fallbackHits[0].From, fallbackHits[0].Subject)
				fmt.Println("Tip: rerun without --since/--till or widen the date range.")
				for _, w := range append(warnings, gaps...) {
					fmt.Println(w)
				}
				return nil
			}
		}
		fmt.Println(onlyWhatWasRead("No matches.", gaps))
		for _, w := range append(warnings, gaps...) {
			fmt.Println(w)
		}
		return nil
	}
	// The hits are for stdout; a script parsing them must not meet these.
	for _, w := range append(warnings, gaps...) {
		log.Print(w)
	}
	return printWindowHits(hits, limit, raw, since, till)
}

// printWindowHits prints search hits and logs any the date window could not be
// applied to.
func printWindowHits(hits []MailSummary, limit int, raw bool, since, till time.Time) error {
	sortHits(hits, "")
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	if note := undatedNote(hits, since, till); note != "" {
		log.Printf("warn: %s", note)
	}
	return printSortedHits(hits, 0, raw)
}

func (a *App) searchDirect(profile Profile, query, folderLike, accountEmail string, limit int, raw bool, since, till time.Time, fuzzy bool) error {
	return a.searchDirectWithRecipient(profile, query, folderLike, accountEmail, "", limit, raw, since, till, fuzzy)
}

func (a *App) searchDirectWithRecipient(profile Profile, query, folderLike, accountEmail, recipient string, limit int, raw bool, since, till time.Time, fuzzy bool) error {
	boxes, dirToAccount, err := a.searchBoxes(profile, folderLike, accountEmail)
	if err != nil {
		return err
	}
	warnings := staleAccountWarnings(boxes, dirToAccount, time.Now(), staleAccountThreshold)
	// An address that names no account was refused by searchBoxes above.
	scope, _ := resolveAccountScope(profile, accountEmail)
	warnings = append(warnings, a.storeLossWarnings(profile, scope)...)
	gaps := headersOnlyWarnings(profile, profile.Name, accountEmail, folderLike)
	hits, err := directSearchMailboxesWithRecipient(profile.Name, boxes, dirToAccount, query, recipient, limit, since, till, fuzzy)
	if err != nil {
		return err
	}
	if len(hits) == 0 {
		if !since.IsZero() || !till.IsZero() {
			fallbackHits, fallbackErr := directSearchMailboxesWithRecipient(profile.Name, boxes, dirToAccount, query, recipient, 3, time.Time{}, time.Time{}, fuzzy)
			if fallbackErr == nil && len(fallbackHits) > 0 {
				fmt.Println(onlyWhatWasRead("No matches in the requested date range.", gaps))
				fmt.Printf("Found %d matching message(s) outside the date filter. Newest match: %s | %s | %s\n", len(fallbackHits), fallbackHits[0].Date, fallbackHits[0].From, fallbackHits[0].Subject)
				fmt.Println("Tip: rerun without --since/--till or widen the date range.")
				for _, w := range append(warnings, gaps...) {
					fmt.Println(w)
				}
				return nil
			}
		}
		fmt.Println(onlyWhatWasRead("No matches.", gaps))
		for _, w := range append(warnings, gaps...) {
			fmt.Println(w)
		}
		return nil
	}
	for _, w := range append(warnings, gaps...) {
		log.Print(w)
	}
	return printWindowHits(hits, limit, raw, since, till)
}

func (a *App) searchBoxes(profile Profile, folderLike, accountEmail string) ([]Mailbox, map[string]string, error) {
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return nil, nil, err
	}
	dirToAccount, err := a.accountDirIndex(profile)
	if err != nil {
		return nil, nil, fmt.Errorf("account index: %w", err)
	}
	boxes, err = filterMailboxes(boxes, folderLike, a.canonicalAccount(profile, accountEmail), dirToAccount)
	if err != nil {
		return nil, nil, err
	}
	return boxes, dirToAccount, nil
}

func (a *App) ingestProfile(ctx context.Context, store messageStore, profile Profile, opts ingestOptions) error {
	accountEmail := strings.ToLower(strings.TrimSpace(opts.accountEmail))
	if opts.syncFirst {
		// --sync was asked for explicitly. Continuing on failure would answer
		// from a stale cache while looking like fresh mail, which already
		// produced a false "no such email" conclusion.
		if err := a.syncProfile(profile); err != nil {
			return fmt.Errorf("sync profile %s: %w (re-run without --sync to search the existing cache)", profile.Name, err)
		}
		recordSync(ctx, store, profile)
	}

	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return err
	}

	fullRescan := opts.fullRescan
	if opts.prune && !fullRescan {
		fullRescan = true
		log.Printf("info: enabling full rescan because --prune was requested")
	}

	fpCache := map[string]string{}
	if !fullRescan {
		if m, err := store.GetMetaPrefix(ctx, fmt.Sprintf("fp|%s|", profile.Name)); err == nil {
			fpCache = m
		}
	}

	// Labels always come from the account's primary identity, whatever address
	// the caller scoped by, so one folder never ends up under two names.
	dirToAccount, _ := loadAccountDirLabels(profile)
	if accountEmail != "" {
		idx, err := a.loadAccountDirIndex(profile)
		if err != nil {
			return fmt.Errorf("account index: %w", err)
		}
		accountDirs := idx[accountEmail]
		if len(accountDirs) == 0 {
			return fmt.Errorf("account %s not found in prefs.js", accountEmail)
		}
		var scoped []Mailbox
		for _, b := range boxes {
			for _, d := range accountDirs {
				if pathUnderDir(b.Path, d) {
					scoped = append(scoped, b)
					break
				}
			}
		}
		boxes = scoped
		if len(boxes) == 0 {
			return fmt.Errorf("no folders for account %s", accountEmail)
		}
	}

	if opts.folderLike != "" {
		needle := strings.ToLower(opts.folderLike)
		var filtered []Mailbox
		for _, b := range boxes {
			if strings.Contains(strings.ToLower(b.Name), needle) || strings.Contains(strings.ToLower(filepath.Base(b.Name)), needle) {
				filtered = append(filtered, b)
			}
		}
		if len(filtered) == 0 {
			return fmt.Errorf("no folders match %q", opts.folderLike)
		}
		boxes = filtered
	}

	var keepIDs []string
	fullyScanned := map[string]bool{}
	var skips skipTracker
	var scannedBytes, totalBytes int64
	for _, b := range boxes {
		fi, err := os.Stat(b.Path)
		if err != nil {
			log.Printf("warn: stat %s: %v", b.Name, err)
			continue
		}
		totalBytes += fi.Size()
		fp := folderFingerprint(fi.ModTime(), fi.Size())
		fpKey := fingerprintKey(profile.Name, b.Path)
		prevFingerprint := fpCache[fpKey]
		if !fullRescan && fingerprintCurrent(prevFingerprint, fp) {
			// Unchanged folder; skip ingest.
			continue
		}

		targetAccount := accountForPath(b.Path, dirToAccount)

		// Resume from the previous end when the folder only grew. A 118MB
		// INBOX that gained 23KB of new mail costs 23KB of parsing, not 118MB.
		// Disabled for --full/--prune, which need every message to rebuild
		// keepIDs.
		var msgs []MailSummary
		var damage scanDamage
		offset, incremental := int64(0), false
		if !fullRescan {
			if prevSize, known := fingerprintIngestedSize(prevFingerprint); known {
				offset, incremental = mboxAppendOffset(b.Path, prevSize, fi.Size())
			}
		}
		if incremental {
			msgs, damage, err = scanMailboxFrom(b, offset, targetAccount, opts.maxMessages, opts.tailCount)
			if err != nil {
				// A bad offset must never mean silently missing mail.
				log.Printf("warn: incremental ingest of %s failed (%v); falling back to a full scan", b.Name, err)
				incremental = false
			} else {
				scannedBytes += fi.Size() - offset
			}
		}
		if !incremental {
			msgs, damage, err = searchMailbox(b, func(string) bool { return true }, 0, time.Time{}, time.Time{}, opts.maxMessages, targetAccount, opts.tailCount)
			scannedBytes += fi.Size()
		}
		if err != nil {
			skips.note("ingest", b.Name, err)
			continue
		}
		decorateMessages(msgs, profile.Name, targetAccount)
		if err := store.Upsert(ctx, msgs); err != nil {
			return err
		}
		for _, m := range msgs {
			if m.MessageID != "" {
				keepIDs = append(keepIDs, m.MessageID)
			}
		}
		// A capped read (--tail, --max-messages) did not see the whole folder;
		// recording its fingerprint would make the folder look fully indexed.
		if opts.maxMessages > 0 || opts.tailCount > 0 {
			continue
		}
		fullyScanned[fpKey] = true
		if err := store.SetMeta(ctx, fpKey, withDamage(fp, damage)); err != nil {
			log.Printf("warn: save fingerprint %s: %v", b.Name, err)
		}
	}
	skips.report()
	if scannedBytes > 0 && totalBytes > scannedBytes {
		log.Printf("info: ingest parsed %s of %s (resumed where the previous ingest stopped)", byteSize(scannedBytes), byteSize(totalBytes))
	}
	if opts.prune && fullRescan {
		if err := store.PruneMissing(ctx, profile.Name, keepIDs); err != nil {
			return err
		}
		// Prune removed every row it did not just read. Any folder outside
		// this run's scope, or read only partly, has lost rows while its
		// fingerprint still says "indexed". Clear those fingerprints so the
		// next query re-reads them instead of trusting a gutted index.
		if all, err := store.GetMetaPrefix(ctx, fmt.Sprintf("fp|%s|", profile.Name)); err == nil {
			for key, val := range all {
				if val != "" && !fullyScanned[key] {
					_ = store.SetMeta(ctx, key, "")
				}
			}
		}
	}
	_ = store.SetMeta(ctx, fmt.Sprintf("last_scan.%s", profile.Name), time.Now().UTC().Format(time.RFC3339))
	if fullRescan {
		_ = store.SetMeta(ctx, fmt.Sprintf("last_full_scan.%s", profile.Name), time.Now().UTC().Format(time.RFC3339))
	}
	return nil
}

// syncProfile syncs on behalf of a command that goes on to read the mail. Mail
// that has gone missing is warned about here and in that command's results; it
// does not stop the command, which still has the newly fetched mail to show.
func (a *App) syncProfile(profile Profile) error {
	lossErr, syncErr := a.guardedSync(profile, syncOptions{Timeout: syncTimeout()})
	if lossErr != nil {
		log.Printf("WARNING: %v", lossErr)
	}
	return syncErr
}

// guardedSync runs the mail client between two looks at the downloaded mail.
// The second look happens whether or not the client succeeded.
func (a *App) guardedSync(profile Profile, opts syncOptions) (lossErr, syncErr error) {
	before, _ := a.checkStore(profile, nil, storeCheck{})
	syncErr = a.runClientSync(profile, opts)
	if _, losses := a.checkStore(profile, before, storeCheck{askServer: true, recheck: true}); len(losses) > 0 {
		lossErr = &storeLossError{losses}
	}
	return lossErr, syncErr
}

func (a *App) runClientSync(profile Profile, opts syncOptions) error {
	if opts.Timeout <= 0 {
		opts.Timeout = syncTimeout()
	}
	baseCmd := findMailCommand()
	args := append(profileSelectArgs(profile), "-mail")
	env := os.Environ()
	if opts.Headless {
		args = append([]string{"-headless"}, args...)
	} else if !guiSessionAvailable() {
		// Order matters. Joining the session of an already-running mail client
		// is the only option that works for a Flatpak build, and it is what a
		// plain ssh shell needs; Xvfb is the fallback for when nothing is
		// running. Failing outright beats the old silent degrade to a
		// stale-cache read that made --sync look like it had worked.
		if session, ok := detectRunningMailSession(); ok {
			log.Printf("info: no display in this shell; joining the %s (%s)", session.Source, session.display())
			env = session.apply(env)
		} else if display, _, cleanup, err := startVirtualDisplay(); err == nil {
			defer cleanup()
			env = append(env, "DISPLAY="+display)
		} else if mailCommandUsesFlatpak(baseCmd) {
			return fmt.Errorf("cannot sync: no GUI session in this shell, no running Betterbird/Thunderbird to join, and no virtual display (%w). "+
				"Start the mail client on the desktop session, set THUNDERBIRD_BIN to a native binary, or install Xvfb", err)
		} else {
			log.Printf("info: no display available (%v); using -headless", err)
			args = append([]string{"-headless"}, args...)
		}
	}
	// Snapshot the mail tree so a timeout can be judged on evidence instead of
	// assumed to have worked.
	before := mailTreeFingerprint(profile)

	ctx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, baseCmd[0], append(baseCmd[1:], args...)...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	runErr := cmd.Run()
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if runErr != nil && !timedOut {
		return runErr
	}

	// A sync that touched nothing is the failure this whole release is about:
	// it used to print "assuming mail client had enough time to fetch" and
	// return success, so a profile that never opened (stale lock file, profile
	// chooser waiting on an invisible display) was indistinguishable from a
	// mailbox with no new mail.
	after := mailTreeFingerprint(profile)
	if before != after {
		return nil
	}
	if timedOut {
		return fmt.Errorf("sync ran for %s but did not modify the mail store — the client most likely never opened the profile. "+
			"Check for a stale %s/lock, and run `%s -profile %s -mail` on a real display to see any dialog it is waiting on",
			opts.Timeout, profile.AbsolutePath, baseCmd[0], profile.AbsolutePath)
	}
	log.Printf("info: sync completed without changing the mail store (no new mail, or nothing to fetch)")
	return nil
}

// profileSelectArgs selects a profile by absolute path when one is known.
//
// `-P <name>` silently falls back to the graphical profile manager when the
// name does not bind — which, on a headless host, means the client sits on an
// invisible "Choose User Profile" dialog forever while tb reports success.
// `-profile <path>` always binds.
func profileSelectArgs(profile Profile) []string {
	if strings.TrimSpace(profile.AbsolutePath) != "" {
		return []string{"-profile", profile.AbsolutePath}
	}
	return []string{"-P", profile.Name}
}

// mailTreeFingerprint summarises the size and mtime of a profile's mail stores.
// It is deliberately cheap: names, sizes and mtimes only, never contents.
func mailTreeFingerprint(profile Profile) string {
	if strings.TrimSpace(profile.AbsolutePath) == "" {
		return ""
	}
	h := sha256.New()
	for _, sub := range []string{"Mail", "ImapMail"} {
		root := filepath.Join(profile.AbsolutePath, sub)
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			fmt.Fprintf(h, "%s|%d|%d\n", path, info.Size(), info.ModTime().UnixNano())
			return nil
		})
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (a *App) sync(profileName string, opts syncOptions) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	lossErr, syncErr := a.guardedSync(profile, opts)
	if syncErr != nil {
		return errors.Join(syncErr, lossErr)
	}
	// Remember that the local store was brought in step with the server, so a
	// later search can say so instead of guessing.
	if store, err := openStore(); err == nil {
		recordSync(context.Background(), store, profile)
		store.Close()
	}
	return lossErr
}

func (a *App) compose(profileName string, req composeRequest, openComposer, sendNow bool, verifyWait time.Duration) error {
	return a.composeWithOptions(profileName, req, openComposer, sendNow, verifyWait, false)
}

func (a *App) composeWithOptions(profileName string, req composeRequest, openComposer, sendNow bool, verifyWait time.Duration, jsonOut bool) error {
	baseCmd := findMailCommand()
	var (
		profile Profile
		err     error
	)
	if profileName != "" || sendNow {
		profile, err = a.resolveProfile(profileName)
		if err != nil {
			return err
		}
	}
	composeArg, err := buildComposeArg(profile, req)
	if err != nil {
		return err
	}
	if !openComposer && sendNow {
		res, err := a.sendHeadlessly(profile, req)
		if err == nil {
			verifiedBox, verifyErr := a.verifySend(profile, req, res, verifyWait)
			if verifyErr != nil {
				if !jsonOut {
					reportSend(res)
				}
				return verifyErr
			}
			return finishHeadlessSend(res, verifiedBox, jsonOut)
		}
		if !errors.Is(err, errDirectSendUnsupported) {
			// The send may still have gone out; sendHeadlessly reports the
			// Message-ID in the error text when it did.
			return err
		}
		// The isolated-profile fallback drives the GUI composer, which has no
		// way to set In-Reply-To/References. Silently dropping them would send
		// an unthreaded reply that looks fine locally and opens a new ticket
		// on the receiving end, so refuse instead.
		if req.threaded() {
			return fmt.Errorf("direct send is unavailable for %q and the isolated-profile fallback cannot set In-Reply-To/References; "+
				"send without threading headers or use an identity that supports direct send (see tb features)", req.From)
		}
		if err := runIsolatedHeadlessSend(baseCmd, profile, composeArg); err != nil {
			var unknown *unknownDeliveryError
			if errors.As(err, &unknown) {
				unknown.From, unknown.Subject = req.From, req.Subject
			}
			return err
		}
		return &unknownDeliveryError{From: req.From, Subject: req.Subject}

	}
	args := []string{"-compose", composeArg}
	if sendNow {
		return fmt.Errorf("Thunderbird/Betterbird does not provide a supported CLI -send path; use --send --open=false for automated send")
	}
	if profileName != "" {
		args = append(profileSelectArgs(profile), args...)
	}
	cmd := exec.Command(baseCmd[0], append(baseCmd[1:], args...)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if openComposer {
		return cmd.Run()
	}
	return nil
}

type unknownDeliveryError struct {
	From, Subject string
	Cause         error
}

func (e *unknownDeliveryError) Error() string {
	msg := fmt.Sprintf("submission unconfirmed; delivery unknown; check Sent before retrying (from %s, subject %q)", e.From, e.Subject)
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}

type sendJSONResult struct {
	Delivered  bool     `json:"delivered"`
	MessageID  string   `json:"message_id,omitempty"`
	Transport  string   `json:"transport,omitempty"`
	Server     string   `json:"server,omitempty"`
	From       string   `json:"from,omitempty"`
	Recipients []string `json:"recipients,omitempty"`
	SentCopy   string   `json:"sent_copy,omitempty"`
	VerifiedIn string   `json:"verified_in,omitempty"`
	Error      string   `json:"error,omitempty"`
}

func finishHeadlessSend(res sendResult, verifiedBox string, jsonOut bool) error {
	if jsonOut {
		err := emitJSON(sendJSONResult{
			Delivered:  true,
			MessageID:  res.MessageID,
			Transport:  res.Transport,
			Server:     res.Server,
			From:       res.From,
			Recipients: res.Recipients,
			SentCopy:   res.SentCopy,
			VerifiedIn: verifiedBox,
		})
		if err != nil {
			return &postSendError{Result: res, Err: fmt.Errorf("message sent (Message-ID %s) but writing result failed: %w", res.MessageID, err)}
		}
		return nil
	}
	reportSend(res)
	if verifiedBox != "" {
		log.Printf("  verified:   Message-ID present in %s", verifiedBox)
	}
	return nil
}

func exitSendCommand(cmdName string, jsonOut bool, err error) {
	var unknown *unknownDeliveryError
	if errors.As(err, &unknown) {
		if jsonOut {
			if e := emitJSON(map[string]any{"delivered": "unknown", "transport": "isolated-profile", "error": err.Error()}); e != nil {
				log.Printf("%s: %v; output: %v", cmdName, err, e)
			}
		} else {
			log.Printf("%s: %v", cmdName, err)
		}
		os.Exit(4)
	}
	var postErr *postSendError
	if errors.As(err, &postErr) {
		if jsonOut {
			writeErr := emitJSON(sendJSONResult{
				Delivered:  true,
				MessageID:  postErr.Result.MessageID,
				Transport:  postErr.Result.Transport,
				Server:     postErr.Result.Server,
				From:       postErr.Result.From,
				Recipients: postErr.Result.Recipients,
				SentCopy:   postErr.Result.SentCopy,
				Error:      postErr.Error(),
			})
			if writeErr != nil {
				log.Printf("%s: message accepted (Message-ID %s); result output failed: %v; %v", cmdName, postErr.Result.MessageID, writeErr, err)
			}
		} else {
			log.Printf("%s: %v", cmdName, err)
		}
		os.Exit(exitCodePostSendFailed)
	}
	if jsonOut {
		_ = emitJSON(map[string]string{"error": err.Error()})
		os.Exit(1)
	}
	log.Fatalf("%s: %v", cmdName, err)
}

// reportSend prints the proof that a send happened. Headless send used to
// print nothing at all on success, so a caller checking a stale local Sent
// folder could conclude "silent no-op" and re-send a message that had already
// gone out.
func reportSend(res sendResult) {
	log.Printf("sent: %s -> %s", res.From, strings.Join(res.Recipients, ", "))
	log.Printf("  message-id: %s", res.MessageID)
	log.Printf("  transport:  %s via %s", res.Transport, res.Server)
	if res.SentCopy != "" {
		log.Printf("  sent copy:  %s", res.SentCopy)
	}
}

// verifySend confirms the message from the server side rather than from the
// local mbox cache, which lags and has already caused a duplicate send.
func (a *App) verifySend(profile Profile, req composeRequest, res sendResult, wait time.Duration) (string, error) {
	if wait <= 0 {
		return "", nil
	}
	account, err := resolveSendAccount(profile, req.From)
	if err != nil {
		return "", &postSendError{
			Result: res,
			Err:    fmt.Errorf("message sent (Message-ID %s) but verification could not resolve the account: %w", res.MessageID, err),
		}
	}
	check, err := pollSentMessages(account, "", res.MessageID, "", wait, 1)
	if err != nil {
		return "", &postSendError{
			Result: res,
			Err: fmt.Errorf("message sent (Message-ID %s) but not confirmed in the Sent mailbox within %s: %w; "+
				"do NOT re-send — re-check with: %s",
				res.MessageID, wait, err, sentcheckCommand(req.From, res.MessageID, a.profileSelector(profile), runtime.GOOS)),
		}
	}
	return check.Mailbox, nil
}

// readBodyFile loads a message body from disk, or from stdin when path is "-".
// Long bodies are quoting hell to pass as --body over ssh.
func readBodyFile(path string) (string, error) {
	if path == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", fmt.Errorf("read body from stdin: %w", err)
		}
		return string(data), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read --body-file: %w", err)
	}
	return string(data), nil
}

func (a *App) loadProfiles() ([]Profile, error) {
	path := filepath.Join(a.Root, "profiles.ini")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var profiles []Profile
	var current map[string]string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.Trim(line, "[]")
			if current != nil {
				profiles = append(profiles, mapToProfile(a.Root, current))
			}
			if strings.HasPrefix(strings.ToLower(section), "profile") {
				current = map[string]string{}
			} else {
				current = nil
			}
			continue
		}
		if current == nil {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		current[parts[0]] = parts[1]
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if current != nil {
		profiles = append(profiles, mapToProfile(a.Root, current))
	}
	return profiles, nil
}

// fetch ingests Thunderbird mailboxes into the configured cache backend (optionally syncing first).
func (a *App) fetch(profileName, folderLike, accountEmail string, syncFirst, prune, fullRescan bool, maxMessages, tailCount int) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	if syncFirst {
		// --sync was asked for explicitly. Continuing on failure would answer
		// from a stale cache while looking like fresh mail, which already
		// produced a false "no such email" conclusion.
		if err := a.syncProfile(profile); err != nil {
			return fmt.Errorf("sync profile %s: %w (re-run without --sync to search the existing cache)", profile.Name, err)
		}
	}
	store, err := openStore()
	if err != nil {
		return fmt.Errorf("open fetch store: %w", err)
	}
	defer store.Close()

	ctx := context.Background()
	return a.ingestProfile(ctx, store, profile, ingestOptions{
		accountEmail: strings.ToLower(strings.TrimSpace(accountEmail)),
		folderLike:   folderLike,
		syncFirst:    false,
		prune:        prune,
		fullRescan:   fullRescan,
		maxMessages:  maxMessages,
		tailCount:    tailCount,
	})
}

func mapToProfile(root string, kv map[string]string) Profile {
	p := Profile{
		Name:       kv["Name"],
		Path:       kv["Path"],
		IsRelative: kv["IsRelative"] == "1",
		Default:    kv["Default"] == "1",
	}
	if p.Name == "" {
		p.Name = filepath.Base(p.Path)
	}
	if p.IsRelative {
		p.AbsolutePath = filepath.Join(root, filepath.FromSlash(p.Path))
	} else {
		p.AbsolutePath = filepath.Clean(p.Path)
	}
	return p
}

func (a *App) resolveProfile(name string) (Profile, error) {
	profiles, err := a.loadProfiles()
	if err != nil {
		return Profile{}, fmt.Errorf("load profiles: %w", err)
	}
	if name == "" {
		// Honour the profiles.ini default only if it actually holds mail: a
		// fresh/empty "default" profile otherwise makes every search report
		// "No matches" while the real mail sits in another profile.
		var richest Profile
		var bestBytes int64
		for _, p := range profiles {
			if b := profileMailBytes(p); b > bestBytes {
				bestBytes, richest = b, p
			}
		}
		for _, p := range profiles {
			if p.Default {
				if bestBytes == 0 || profileMailBytes(p) > 0 {
					return p, nil
				}
				log.Printf("info: profile %q has no mail; using %q instead", p.Name, richest.Name)
				return richest, nil
			}
		}
		if bestBytes > 0 {
			return richest, nil
		}
		if len(profiles) > 0 {
			return profiles[0], nil
		}
		return Profile{}, fmt.Errorf("no profiles found in %s", filepath.Join(a.Root, "profiles.ini"))
	}
	needle := strings.ToLower(name)
	for _, p := range profiles {
		if strings.ToLower(p.Name) == needle || strings.ToLower(filepath.Base(p.Path)) == needle || strings.ToLower(filepath.Base(p.AbsolutePath)) == needle {
			return p, nil
		}
	}
	if filepath.IsAbs(name) {
		return Profile{Name: filepath.Base(name), Path: name, AbsolutePath: name}, nil
	}
	alt := filepath.Join(a.Root, name)
	if _, err := os.Stat(alt); err == nil {
		return Profile{Name: filepath.Base(name), Path: name, AbsolutePath: alt}, nil
	}
	return Profile{}, fmt.Errorf("profile %s not found", name)
}

// loadAccountDirIndex maps every address that names an account (each of its
// identities, and its server login when that is an address) to the account's
// mail directories. Any alias therefore scopes to the mailbox it is delivered
// into, which is what a caller filtering by "my address" means.
func (a *App) loadAccountDirIndex(p Profile) (map[string][]string, error) {
	accounts, err := loadAccountInfos(p)
	if err != nil {
		return nil, err
	}
	emailDirs := map[string][]string{}
	for _, acc := range accounts {
		names := append([]string{}, acc.Identities...)
		if strings.Contains(acc.UserName, "@") {
			names = append(names, acc.UserName)
		}
		for _, email := range uniqueStrings(names) {
			emailDirs[email] = append(emailDirs[email], acc.Dir)
		}
	}
	for k, dirs := range emailDirs {
		emailDirs[k] = uniqueStrings(dirs)
	}
	return emailDirs, nil
}

func resolveProfileRelativeDir(profilePath, dirRel string) string {
	if strings.HasPrefix(dirRel, "[ProfD]") {
		return filepath.Join(profilePath, filepath.FromSlash(strings.TrimPrefix(dirRel, "[ProfD]")))
	}
	if dirRel != "" {
		return filepath.Clean(dirRel)
	}
	return ""
}

func pathUsableForProfile(path, profilePath string) bool {
	path = filepath.Clean(path)
	profilePath = filepath.Clean(profilePath)
	if strings.HasPrefix(path, profilePath+string(os.PathSeparator)) {
		return true
	}
	_, err := os.Stat(path)
	return err == nil
}

func parsePrefs(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	re := regexp.MustCompile(`^user_pref\("([^"]+)",\s*(.+)\);$`)
	m := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		matches := re.FindStringSubmatch(line)
		if len(matches) == 3 {
			value := strings.TrimSpace(matches[2])
			if strings.HasPrefix(value, "\"") {
				unquoted, err := strconv.Unquote(value)
				if err == nil {
					m[matches[1]] = unquoted
					continue
				}
				m[matches[1]] = strings.Trim(value, "\"")
				continue
			}
			m[matches[1]] = value
		}
	}
	return m, nil
}

func (a *App) listMailboxes(p Profile) ([]Mailbox, error) {
	roots := []string{
		filepath.Join(p.AbsolutePath, "Mail"),
		filepath.Join(p.AbsolutePath, "ImapMail"),
	}
	var boxes []Mailbox
	for _, root := range roots {
		info, err := os.Stat(root)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		if !info.IsDir() {
			continue
		}
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return filepath.SkipDir
			}
			if d.IsDir() {
				if strings.HasSuffix(d.Name(), ".mozmsgs") {
					return filepath.SkipDir
				}
				return nil
			}
			base := d.Name()
			ext := filepath.Ext(base)
			// Thunderbird folder files have no extension, but a folder can be
			// NAMED with a dot ("Receipts.2026"). Skipping every dotted name
			// hid those folders from every search; sniff them instead.
			if ext != "" && ext != ".mbox" && !looksLikeMbox(path) && !hasSummaryFile(path) {
				return nil
			}
			if strings.HasSuffix(base, ".msf") || strings.HasSuffix(base, ".dat") || strings.HasSuffix(base, ".json") || strings.HasSuffix(base, ".db") || strings.HasSuffix(base, ".sqlite") {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			rel, err := filepath.Rel(p.AbsolutePath, path)
			if err != nil {
				rel = path
			}
			boxes = append(boxes, Mailbox{
				Name: rel,
				Path: path,
				Size: info.Size(),
			})
			return nil
		})
	}
	sort.Slice(boxes, func(i, j int) bool { return boxes[i].Name < boxes[j].Name })
	return boxes, nil
}

func findMailbox(boxes []Mailbox, name string) (Mailbox, bool) {
	needle := strings.ToLower(name)
	var fallback Mailbox
	for _, b := range boxes {
		base := strings.ToLower(filepath.Base(b.Name))
		rel := strings.ToLower(b.Name)
		if base == needle || rel == needle {
			return b, true
		}
		if strings.Contains(rel, needle) || strings.Contains(base, needle) {
			if fallback.Path == "" {
				fallback = b
			}
		}
	}
	if fallback.Path != "" {
		return fallback, true
	}
	return Mailbox{}, false
}

func findMailCommand() []string {
	if env := strings.TrimSpace(os.Getenv("THUNDERBIRD_BIN")); env != "" {
		if _, err := os.Stat(env); err == nil {
			return []string{env}
		}
	}
	if path, err := exec.LookPath("betterbird"); err == nil {
		return []string{path}
	}
	if path, err := exec.LookPath("thunderbird"); err == nil {
		return []string{path}
	}
	if flatpak, err := exec.LookPath("flatpak"); err == nil {
		id := strings.TrimSpace(os.Getenv("THUNDERBIRD_FLATPAK_ID"))
		if id == "" {
			id = "eu.betterbird.Betterbird"
		}
		return []string{flatpak, "run", id}
	}
	// Fallback; caller will fail if not present.
	return []string{"thunderbird"}
}

func syncTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("TB_SYNC_TIMEOUT"))
	if raw == "" {
		return 90 * time.Second
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 90 * time.Second
	}
	return d
}

func validateSyncEnvironment(baseCmd []string) error {
	if !mailCommandUsesFlatpak(baseCmd) {
		return nil
	}
	if guiSessionAvailable() {
		return nil
	}
	return fmt.Errorf("mail sync via Flatpak Betterbird/Thunderbird requires a real GUI session; set THUNDERBIRD_BIN to a native binary or run without --sync")
}

func mailCommandUsesFlatpak(baseCmd []string) bool {
	if len(baseCmd) == 0 {
		return false
	}
	return filepath.Base(baseCmd[0]) == "flatpak"
}

func guiSessionAvailable() bool {
	return strings.TrimSpace(os.Getenv("DISPLAY")) != "" ||
		strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != "" ||
		strings.TrimSpace(os.Getenv("MIR_SOCKET")) != ""
}

func syncCommandArgs(baseCmd []string, profile Profile) []string {
	args := append(profileSelectArgs(profile), "-mail")
	if !mailCommandUsesFlatpak(baseCmd) {
		return append([]string{"-headless"}, args...)
	}
	if guiSessionAvailable() {
		return args
	}
	return append([]string{"-headless"}, args...)
}

func runIsolatedHeadlessSend(baseCmd []string, profile Profile, composeArg string) error {
	clonedProfile, cleanup, err := cloneProfileForSend(profile)
	if err != nil {
		return err
	}

	if err := runAutomatedComposeSend(baseCmd, clonedProfile, composeArg); err != nil {
		return fmt.Errorf("headless send via isolated profile %s: %w", clonedProfile, err)
	}
	cleanup()
	return nil
}

func buildComposeArg(profile Profile, req composeRequest) (string, error) {
	var parts []string
	if profile.AbsolutePath != "" && req.From != "" {
		preselectID, err := composeIdentityID(profile, req.From)
		if err != nil {
			return "", err
		}
		if preselectID != "" {
			parts = append(parts, fmt.Sprintf("preselectid=%s", preselectID))
		} else {
			parts = append(parts, fmt.Sprintf("from=%s", req.From))
		}
	} else if req.From != "" {
		parts = append(parts, fmt.Sprintf("from=%s", req.From))
	}
	parts = append(parts, fmt.Sprintf("to=%s", req.To))
	if req.Cc != "" {
		parts = append(parts, fmt.Sprintf("cc=%s", req.Cc))
	}
	if req.Subject != "" {
		parts = append(parts, fmt.Sprintf("subject=%s", req.Subject))
	}
	if req.Body != "" {
		parts = append(parts, fmt.Sprintf("body=%s", req.Body))
	}
	return strings.Join(parts, ","), nil
}

// prefsPath is the profile's prefs.js.
func prefsPath(profile Profile) string {
	return filepath.Join(profile.AbsolutePath, "prefs.js")
}

func composeIdentityID(profile Profile, email string) (string, error) {
	prefs, err := parsePrefs(prefsPath(profile))
	if err != nil {
		return "", err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	for key, value := range prefs {
		if !strings.HasPrefix(key, "mail.identity.") || !strings.HasSuffix(key, ".useremail") {
			continue
		}
		if strings.ToLower(strings.TrimSpace(value)) != email {
			continue
		}
		return strings.TrimSuffix(strings.TrimPrefix(key, "mail.identity."), ".useremail"), nil
	}
	return "", nil
}

func runAutomatedComposeSend(baseCmd []string, clonedProfile, composeArg string) error {
	display, xvfb, cleanup, err := startVirtualDisplay()
	if err != nil {
		return err
	}
	defer cleanup()

	args := []string{
		"--new-instance",
		"--no-remote",
		"--profile", clonedProfile,
		"-compose", composeArg,
	}
	cmd := exec.Command(baseCmd[0], append(baseCmd[1:], args...)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	if err := cmd.Start(); err != nil {
		_ = xvfb.Process.Kill()
		_, _ = xvfb.Process.Wait()
		return err
	}
	defer func() {
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			_ = cmd.Process.Kill()
		}
		_, _ = cmd.Process.Wait()
	}()

	wid, err := waitForComposeWindow(display, 45*time.Second)
	if err != nil {
		return err
	}
	time.Sleep(2 * time.Second)
	if err := tryComposeSend(display, wid); err != nil {
		return err
	}
	closed, err := waitForComposeWindowGone(display, wid, 20*time.Second)
	if err != nil {
		return &unknownDeliveryError{Cause: err}
	}
	if !closed {
		return &unknownDeliveryError{Cause: fmt.Errorf("compose window %s remained open after automated send attempt", wid)}
	}
	time.Sleep(5 * time.Second)
	return nil
}

// startVirtualDisplay brings up an Xvfb server and returns its display name.
//
// It asks Xvfb to pick the display number itself via -displayfd rather than
// hardcoding :98 and waiting for /tmp/.X11-unix/X98 to appear. A leftover
// socket from a crashed Xvfb satisfies that check instantly, so tb used to hand
// the mail client a display number with no server behind it — the client then
// died with "Exiting due to channel error" while tb reported success.
func startVirtualDisplay() (string, *exec.Cmd, func(), error) {
	if _, err := exec.LookPath("Xvfb"); err != nil {
		return "", nil, nil, fmt.Errorf("Xvfb is required for unattended compose/send: %w", err)
	}
	readFD, writeFD, err := os.Pipe()
	if err != nil {
		return "", nil, nil, err
	}
	defer readFD.Close()

	// ExtraFiles[0] becomes fd 3 in the child.
	cmd := exec.Command("Xvfb", "-displayfd", "3", "-screen", "0", "1280x900x24")
	cmd.ExtraFiles = []*os.File{writeFD}
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		writeFD.Close()
		return "", nil, nil, err
	}
	writeFD.Close() // the child holds the only writer now

	cleanup := func() {
		if cmd.Process == nil {
			return
		}
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			_ = cmd.Process.Kill()
		}
		_, _ = cmd.Process.Wait()
	}

	type result struct {
		display string
		err     error
	}
	done := make(chan result, 1)
	go func() {
		buf := make([]byte, 32)
		n, err := readFD.Read(buf)
		if err != nil {
			done <- result{err: err}
			return
		}
		num := strings.TrimSpace(string(buf[:n]))
		if num == "" {
			done <- result{err: fmt.Errorf("Xvfb reported an empty display number")}
			return
		}
		done <- result{display: ":" + num}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			cleanup()
			return "", nil, nil, fmt.Errorf("Xvfb failed to report a display: %w", res.err)
		}
		return res.display, cmd, cleanup, nil
	case <-time.After(10 * time.Second):
		cleanup()
		return "", nil, nil, fmt.Errorf("timed out waiting for Xvfb to report a display number")
	}
}

func waitForComposeWindow(display string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		wid, err := xdotoolWindowSearch(display, "Write:")
		if err == nil && wid != "" {
			return wid, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return "", fmt.Errorf("timed out waiting for compose window on %s", display)
}

func waitForComposeWindowGone(display, wid string, timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		found, err := xdotoolWindowExists(display, wid)
		if err != nil {
			return false, err
		}
		if !found {
			return true, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false, nil
}

func tryComposeSend(display, wid string) error {
	if _, err := exec.LookPath("xdotool"); err != nil {
		return fmt.Errorf("xdotool is required for unattended compose/send: %w", err)
	}
	for _, args := range [][]string{
		{"key", "--window", wid, "ctrl+Return"},
		{"key", "--window", wid, "alt+s"},
		{"mousemove", "--window", wid, "40", "90", "click", "1"},
	} {
		cmd := exec.Command("xdotool", args...)
		cmd.Env = append(os.Environ(), "DISPLAY="+display)
		_ = cmd.Run()
		time.Sleep(2 * time.Second)
		found, err := xdotoolWindowExists(display, wid)
		if err != nil {
			return &unknownDeliveryError{Cause: err}
		}
		if !found {
			return nil
		}
	}
	return nil
}

func xdotoolWindowSearch(display, name string) (string, error) {
	cmd := exec.Command("xdotool", "search", "--name", name)
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	lines := strings.Fields(strings.TrimSpace(string(out)))
	if len(lines) == 0 {
		return "", fmt.Errorf("no windows found for %q", name)
	}
	return lines[len(lines)-1], nil
}

func xdotoolWindowExists(display, wid string) (bool, error) {
	cmd := exec.Command("xdotool", "getwindowname", wid)
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func cloneProfileForSend(profile Profile) (string, func(), error) {
	parent := filepath.Join(filepath.Dir(profile.AbsolutePath), ".tb-send")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", nil, fmt.Errorf("create send-profile root: %w", err)
	}
	dst, err := os.MkdirTemp(parent, "profile-")
	if err != nil {
		return "", nil, fmt.Errorf("create send-profile tempdir: %w", err)
	}
	cleanup := func() {
		_ = os.RemoveAll(dst)
	}
	if err := copyProfileTree(profile.AbsolutePath, dst); err != nil {
		cleanup()
		return "", nil, err
	}
	return dst, cleanup, nil
}

func copyProfileTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := d.Name()
		if shouldSkipProfilePath(rel, name, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		return copyProfileFile(path, target, info.Mode().Perm())
	})
}

func shouldSkipProfilePath(rel, name string, isDir bool) bool {
	base := strings.ToLower(name)
	if rel == "." {
		return false
	}
	if isDir {
		return true
	}
	if strings.Contains(rel, string(os.PathSeparator)) {
		return true
	}
	switch base {
	case "prefs.js",
		"user.js",
		"logins.json",
		"logins-backup.json",
		"key4.db",
		"cert9.db",
		"pkcs11.txt",
		"openpgp.sqlite",
		"permissions.sqlite",
		"compatibility.ini",
		"xulstore.json",
		"addonstartup.json.lz4",
		"addons.json",
		"extensions.json",
		"extension-preferences.json",
		"extension-settings.json",
		"handlers.json":
		return false
	}
	return true
}

func copyProfileFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func readMailboxRecent(box Mailbox, limit int, query string) ([]MailSummary, error) {
	f, err := os.Open(box.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader, _, err := newMailboxReader(f)
	if err != nil {
		return nil, err
	}
	query = strings.ToLower(query)
	var buf []MailSummary
	for {
		msgReader, err := reader.NextMessage()
		if err == io.EOF {
			break
		}
		if err != nil {
			return buf, err
		}
		summary, searchText, err := parseMessage(msgReader, box.Name)
		if err != nil {
			continue
		}
		if query != "" && !strings.Contains(searchText, query) {
			continue
		}
		buf = append(buf, summary)
		if query == "" && limit > 0 && len(buf) > limit {
			buf = buf[1:]
		}
		if query != "" && limit > 0 && len(buf) >= limit {
			break
		}
	}
	return buf, nil
}

type matcherFunc func(string) bool

func makeMatcher(q string, fuzzy bool) matcherFunc {
	if !fuzzy {
		q = strings.ToLower(q)
		return func(s string) bool {
			return strings.Contains(s, q)
		}
	}
	tokens := strings.Fields(strings.ToLower(q))
	return func(s string) bool {
		for _, t := range tokens {
			if !strings.Contains(s, t) {
				return false
			}
		}
		return true
	}
}

func makeSearchMatcher(q string, fuzzy bool) matcherFunc {
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(q)))
	if len(tokens) == 0 {
		return func(string) bool { return true }
	}
	return func(s string) bool {
		s = strings.ToLower(s)
		for _, token := range tokens {
			if !strings.Contains(s, token) {
				return false
			}
		}
		return true
	}
}

func decorateMessages(msgs []MailSummary, profile string, account string) {
	for i := range msgs {
		msgs[i].Profile = profile
		if msgs[i].Account == "" && account != "" {
			msgs[i].Account = account
		}
		msgs[i].MessageID = cleanUTF8(msgs[i].MessageID)
		msgs[i].Folder = cleanUTF8(msgs[i].Folder)
		msgs[i].Date = cleanUTF8(msgs[i].Date)
		msgs[i].Subject = cleanUTF8(msgs[i].Subject)
		msgs[i].From = cleanUTF8(msgs[i].From)
		msgs[i].Snippet = cleanUTF8(msgs[i].Snippet)
		msgs[i].Search = cleanUTF8(msgs[i].Search)
		if msgs[i].Search == "" {
			msgs[i].Search = strings.ToLower(strings.Join([]string{msgs[i].Subject, msgs[i].From, msgs[i].Snippet}, " "))
		}
		msgs[i].Search = cleanUTF8(msgs[i].Search)
	}
}

func cleanUTF8(s string) string {
	if s == "" || utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func printHits(hits []MailSummary, limit int, raw bool) error {
	sortHits(hits, "")
	return printSortedHits(hits, limit, raw)
}

// sortHits orders results newest-first, but promotes messages whose subject or
// sender matched the query. Pure date ordering buries the obvious answer under
// unrelated recent mail whenever a common word appears in some newsletter body.
func sortHits(hits []MailSummary, query string) {
	score := relevanceScorer(query)
	sort.SliceStable(hits, func(i, j int) bool {
		si, sj := score(hits[i]), score(hits[j])
		if si != sj {
			return si > sj
		}
		if hits[i].When.IsZero() && hits[j].When.IsZero() {
			return hits[i].Date > hits[j].Date
		}
		if hits[i].When.IsZero() {
			return false
		}
		if hits[j].When.IsZero() {
			return true
		}
		return hits[i].When.After(hits[j].When)
	})
}

// relevanceScorer rates where a query's tokens matched. Subject and sender are
// what a person means by "the mail about X"; a body-only hit is weaker.
func relevanceScorer(query string) func(MailSummary) int {
	tokens := queryTokens(query)
	if len(tokens) == 0 {
		return func(MailSummary) int { return 0 }
	}
	return func(m MailSummary) int {
		subject := strings.ToLower(m.Subject)
		from := strings.ToLower(m.From)
		score := 0
		allSubject := true
		for _, t := range tokens {
			switch {
			case strings.Contains(subject, t):
				score += 3
			case strings.Contains(from, t):
				score += 2
			default:
				allSubject = false
			}
		}
		if allSubject {
			score += 4 // every token in the subject: almost certainly the one
		}
		return score
	}
}

func queryTokens(query string) []string {
	fields := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	var out []string
	for _, f := range fields {
		if len(f) > 1 {
			out = append(out, f)
		}
	}
	return out
}

func printSortedHits(hits []MailSummary, limit int, raw bool) error {
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}

	if raw {
		for _, h := range hits {
			date := h.Date
			if !h.When.IsZero() {
				date = h.When.Format("2006-01-02 15:04")
			}
			// Message-ID and the full folder path are NOT truncated: they are
			// identifiers, and a search result whose id has been shortened
			// cannot be fed back into `tb read`. Only the snippet is trimmed.
			fmt.Printf("%s | %s | %s | %s | %s | %s | %s\n",
				date,
				h.Account,
				h.Folder,
				h.From,
				h.Subject,
				h.MessageID,
				truncate(h.Snippet, 120))
		}
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "DATE\tFOLDER\tFROM\tSUBJECT\tSNIPPET\n")
	fmt.Fprintf(w, "----\t------\t----\t-------\t-------\n")
	for _, h := range hits {
		date := h.Date
		if !h.When.IsZero() {
			date = h.When.Format("2006-01-02 15:04")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			date,
			truncate(h.Folder, 24),
			truncate(h.From, 40),
			truncate(h.Subject, 60),
			truncate(h.Snippet, 120))
	}
	w.Flush()
	return nil
}

func directSearchMailboxes(profile string, boxes []Mailbox, dirToAccount map[string]string, query string, limit int, since, till time.Time, fuzzy bool) ([]MailSummary, error) {
	return directSearchMailboxesWithRecipient(profile, boxes, dirToAccount, query, "", limit, since, till, fuzzy)
}

func directSearchMailboxesWithRecipient(profile string, boxes []Mailbox, dirToAccount map[string]string, query, recipient string, limit int, since, till time.Time, fuzzy bool) ([]MailSummary, error) {
	return directSearchMailboxesFiltered(profile, boxes, dirToAccount, query, "", recipient, limit, since, till, fuzzy)
}

func directSearchMailboxesFiltered(profile string, boxes []Mailbox, dirToAccount map[string]string, query, sender, recipient string, limit int, since, till time.Time, fuzzy bool) ([]MailSummary, error) {
	candidates, err := shortlistMailboxes(query, boxes)
	if err != nil {
		log.Printf("warn: direct search shortlist failed, scanning all candidate mailboxes: %v", err)
		candidates = boxes
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	match := makeSearchMatcher(query, fuzzy)
	senderLower := strings.ToLower(strings.TrimSpace(sender))
	recipLower := strings.ToLower(strings.TrimSpace(recipient))
	// A cap applied while scanning would count messages the filters then drop.
	filtering := senderLower != "" || recipLower != ""
	boxLimit := limit
	if filtering {
		boxLimit = 0
	}
	var hits []MailSummary
	for _, box := range candidates {
		account := accountForPath(box.Path, dirToAccount)
		boxHits, _, err := searchMailbox(box, match, boxLimit, since, till, 0, account, 0)
		if err != nil {
			log.Printf("warn: search %s: %v", box.Name, err)
			continue
		}
		if filtering {
			var filtered []MailSummary
			for _, h := range boxHits {
				if strings.Contains(strings.ToLower(h.From), senderLower) && strings.Contains(strings.ToLower(h.Recipients), recipLower) {
					filtered = append(filtered, h)
				}
			}
			if limit > 0 && len(filtered) > limit {
				filtered = filtered[len(filtered)-limit:]
			}
			boxHits = filtered
		}
		decorateMessages(boxHits, profile, account)
		hits = append(hits, boxHits...)
	}
	return hits, nil
}

func accountForPath(path string, dirToAccount map[string]string) string {
	// Longest matching directory wins, and a match must end on a path
	// separator: ImapMail/mail.example must not claim ImapMail/mail.example-1.
	// Map order is random, so first-match was also nondeterministic.
	best, bestLen := "", -1
	for dir, acct := range dirToAccount {
		if pathUnderDir(path, dir) && len(dir) > bestLen {
			best, bestLen = acct, len(dir)
		}
	}
	return best
}

// pathUnderDir reports whether path is dir itself or lies inside it.
func pathUnderDir(path, dir string) bool {
	path, dir = filepath.Clean(path), filepath.Clean(dir)
	return path == dir || strings.HasPrefix(path, dir+string(os.PathSeparator))
}

func findMailBinary() (string, error) {
	if env := strings.TrimSpace(os.Getenv("THUNDERBIRD_BIN")); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env, nil
		}
	}
	candidates := []string{"betterbird", "thunderbird"}
	for _, c := range candidates {
		if path, err := exec.LookPath(c); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("neither betterbird nor thunderbird found in PATH")
}

func (a *App) buildFolderIndex(box Mailbox, accountLabel string, maxMessages int, tailCount int) (FolderIndex, error) {
	full, _, err := searchMailbox(box, func(string) bool { return true }, 0, time.Time{}, time.Time{}, maxMessages, accountLabel, tailCount)
	if err != nil {
		return FolderIndex{}, err
	}
	fi, err := os.Stat(box.Path)
	if err != nil {
		return FolderIndex{}, err
	}
	return FolderIndex{
		ModTime:  fi.ModTime().Unix(),
		Size:     fi.Size(),
		Messages: full,
		SavedAt:  time.Now().UTC(),
		Complete: true,
	}, nil
}

func searchMailbox(box Mailbox, match matcherFunc, limit int, since, till time.Time, maxMessages int, accountLabel string, tailCount int) ([]MailSummary, scanDamage, error) {
	f, err := os.Open(box.Path)
	if err != nil {
		return nil, scanDamage{}, err
	}
	defer f.Close()
	return scanMailboxReader(f, box, match, limit, since, till, maxMessages, accountLabel, tailCount)
}

// scanMailboxFrom reads only the messages appended after offset.
//
// mbox files grow by appending, so re-reading the whole file to pick up a few
// new messages means scanning megabytes to find kilobytes. The caller is
// responsible for proving the offset is still a valid message boundary.
func scanMailboxFrom(box Mailbox, offset int64, accountLabel string, maxMessages, tailCount int) ([]MailSummary, scanDamage, error) {
	f, err := os.Open(box.Path)
	if err != nil {
		return nil, scanDamage{}, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, scanDamage{}, err
	}
	return scanMailboxReader(f, box, func(string) bool { return true }, 0, time.Time{}, time.Time{}, maxMessages, accountLabel, tailCount)
}

func scanMailboxReader(r io.Reader, box Mailbox, match matcherFunc, limit int, since, till time.Time, maxMessages int, accountLabel string, tailCount int) ([]MailSummary, scanDamage, error) {
	reader, damage, err := newMailboxReader(r)
	if err != nil {
		return nil, damage, err
	}
	var hits []MailSummary
	seen := 0
	for {
		msgReader, err := reader.NextMessage()
		if err == io.EOF {
			break
		}
		if err != nil {
			// The file could not be read to its end. Returning the error keeps
			// the folder from being recorded as indexed.
			return hits, damage, err
		}
		seen++
		if maxMessages > 0 && seen > maxMessages && tailCount == 0 {
			break
		}
		meter := &messageMeter{r: msgReader}
		summary, searchText, parseErr := parseMessage(meter, box.Name)
		if parseErr != nil {
			_, _ = io.Copy(io.Discard, meter)
		}
		if meter.err != nil {
			return hits, damage, meter.err
		}
		if parseErr != nil {
			if meter.content {
				damage.Messages++
				damage.Bytes += meter.n
			}
			continue
		}
		if !since.IsZero() && !summary.When.IsZero() && summary.When.Before(since) {
			continue
		}
		if !till.IsZero() && !summary.When.IsZero() && summary.When.After(till) {
			continue
		}
		if accountLabel != "" {
			summary.Account = accountLabel
		}
		// Tag folder type for awareness (trash/spam).
		lower := strings.ToLower(box.Name)
		switch {
		case strings.Contains(lower, "trash") || strings.Contains(lower, "deleted"):
			summary.FolderTag = "trash"
		case strings.Contains(lower, "spam") || strings.Contains(lower, "junk"):
			summary.FolderTag = "spam"
		}
		summary.Search = searchText
		if match(searchText) {
			hits = append(hits, summary)
			if tailCount > 0 && len(hits) > tailCount {
				hits = hits[1:]
			}
			if tailCount == 0 && limit > 0 && len(hits) > limit {
				hits = hits[1:]
			}
		}
	}
	if damage.any() {
		log.Printf("warn: %s", unreadableFolder{Folder: box.Name, Messages: damage.Messages, Bytes: damage.Bytes})
	}
	return hits, damage, nil
}

func rawSearch(query string, boxes []Mailbox, limit int, noFancy bool) error {
	if len(boxes) == 0 {
		return fmt.Errorf("no folders match")
	}
	total := 0
	maxPerFile := limit
	if maxPerFile <= 0 {
		maxPerFile = 1000
	}
	patternArgs := buildRipgrepPattern(query)
	var linesOut []struct {
		Folder string
		Line   string
		Text   string
	}
	for _, b := range boxes {
		if limit > 0 && total >= limit {
			break
		}
		args := []string{"-n", "--no-heading", "--color", "never", "--max-count", fmt.Sprintf("%d", maxPerFile)}
		args = append(args, patternArgs...)
		args = append(args, b.Path)
		cmd := exec.Command("rg", args...)
		out, err := cmd.CombinedOutput()
		if err != nil && len(out) == 0 {
			log.Printf("warn: ripgrep %s: %v", b.Name, err)
			continue
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		for _, line := range lines {
			if line == "" {
				continue
			}
			total++
			if limit > 0 && total > limit {
				break
			}
			parts := strings.SplitN(line, ":", 2)
			if len(parts) != 2 {
				linesOut = append(linesOut, struct {
					Folder string
					Line   string
					Text   string
				}{Folder: b.Name, Line: "", Text: truncate(line, 160)})
				continue
			}
			linesOut = append(linesOut, struct {
				Folder string
				Line   string
				Text   string
			}{Folder: b.Name, Line: parts[0], Text: truncate(strings.TrimSpace(parts[1]), 160)})
		}
	}
	if total == 0 {
		fmt.Println("No matches.")
		return nil
	}

	if noFancy {
		for _, l := range linesOut {
			if l.Line != "" {
				fmt.Printf("%s:%s | %s\n", l.Folder, l.Line, l.Text)
			} else {
				fmt.Printf("%s | %s\n", l.Folder, l.Text)
			}
		}
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "Folder\tLine\tText\n")
	for _, l := range linesOut {
		fmt.Fprintf(w, "%s\t%s\t%s\n", truncate(l.Folder, 40), l.Line, l.Text)
	}
	w.Flush()
	return nil
}

func buildRipgrepPattern(q string) []string {
	// Prefer word-bounded, case-insensitive regex for simple tokens to avoid noisy base64 hits.
	if simpleWord(q) {
		pat := fmt.Sprintf("(?i)\\b%s\\b", regexp.QuoteMeta(q))
		return []string{"--pcre2", "--regexp", pat}
	}
	return []string{"--fixed-strings", "--ignore-case", q}
}

func simpleWord(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return len(s) > 0
}

func shortlistMailboxes(query string, boxes []Mailbox) ([]Mailbox, error) {
	query = strings.TrimSpace(query)
	if query == "" || len(boxes) == 0 {
		return boxes, nil
	}
	if _, err := exec.LookPath("rg"); err != nil {
		return boxes, nil
	}
	args := []string{"--files-with-matches", "--no-messages"}
	args = append(args, buildShortlistRipgrepPattern(query)...)
	for _, box := range boxes {
		args = append(args, box.Path)
	}
	cmd := exec.Command("rg", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("ripgrep shortlist: %w", err)
	}
	matched := map[string]struct{}{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		matched[filepath.Clean(line)] = struct{}{}
	}
	var filtered []Mailbox
	for _, box := range boxes {
		if _, ok := matched[filepath.Clean(box.Path)]; ok {
			filtered = append(filtered, box)
		}
	}
	return filtered, nil
}

func buildShortlistRipgrepPattern(q string) []string {
	tokens := uniqueStrings(strings.Fields(strings.TrimSpace(q)))
	if len(tokens) <= 1 {
		return buildRipgrepPattern(q)
	}
	args := []string{"--fixed-strings", "--ignore-case"}
	for _, token := range tokens {
		args = append(args, "-e", token)
	}
	return args
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func uniqueStrings(in []string) []string {
	m := map[string]struct{}{}
	var out []string
	for _, v := range in {
		if _, ok := m[v]; ok {
			continue
		}
		m[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func (a *App) showMail(profileName, folderLike, query, messageID, accountEmail string, limit int, thread bool) error {
	profile, err := a.resolveProfile(profileName)
	if err != nil {
		return err
	}
	accountEmail = strings.ToLower(strings.TrimSpace(accountEmail))
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return err
	}
	dirToAccount, err := a.accountDirIndex(profile)
	if err != nil {
		return fmt.Errorf("account index: %w", err)
	}
	boxes, err = filterMailboxes(boxes, folderLike, a.canonicalAccount(profile, accountEmail), dirToAccount)
	if err != nil {
		return err
	}

	if folderLike != "" && len(boxes) > 1 {
		// --folder is a substring filter, so a short name like "INBOX" fans out
		// across every account. Say so, or the first hit looks authoritative.
		log.Printf("info: --folder %q matched %d folders: %s", folderLike, len(boxes), describeFolders(boxes, 6))
	}
	// With --thread this first pass only finds the message that matches; the
	// conversation is collected afterwards, from all of these folders.
	searched := boxes
	restricted := folderLike != "" || accountEmail != ""
	var plan indexedReadPlan
	useIndex := false
	if messageID != "" {
		plan = planIndexedRead(profile, messageID, searched, query == "")
		useIndex = plan.hasIndexed && (plan.inScope || !restricted)
	}

	// needle lets a Message-ID read skip the full MIME decode of every message
	// that cannot be the one asked for; only a raw-byte hit is parsed.
	var needle []byte
	if messageID != "" && !isSyntheticMessageID(messageID) {
		needle = []byte(strings.Trim(strings.TrimSpace(messageID), "<>"))
	}
	queryLower := strings.ToLower(query)
	count := 0
	var skips skipTracker
	var seed *threadMessage
	var expungedMatches []threadMessage
	liveCopies := map[string]bool{}
	var movedNote string
	// A thread starts from one match; --limit then bounds the thread.
	enough := func() bool {
		if thread {
			return seed != nil
		}
		return limit > 0 && count >= limit
	}
	scanTargets := func(targets []Mailbox, onMatch func(foundIn string, opened int)) error {
		opened := 0
		for _, target := range targets {
			if enough() {
				break
			}
			opened++
			targetAccount := accountEmail
			if targetAccount == "" {
				targetAccount = accountForPath(target.Path, dirToAccount)
			}
			err := scanFolderWithExpunged(target.Path, target.Name, func(raw []byte) bool {
				return len(needle) == 0 || bytes.Contains(raw, needle)
			}, func(summary MailSummary, bodyText string, expunged bool) bool {
				if targetAccount != "" {
					summary.Account = targetAccount
				}
				if !matchMessage(summary, bodyText, queryLower, messageID) {
					return true
				}
				if expunged {
					expungedMatches = append(expungedMatches, threadMessage{summary: summary, body: bodyText, expunged: true})
					return true
				}
				liveCopies[copyKey(summary, bodyText)] = true
				if onMatch != nil {
					onMatch(target.Name, opened)
					onMatch = nil
				}
				if thread {
					seed = &threadMessage{summary: summary, body: bodyText}
				} else {
					count++
					if movedNote != "" {
						fmt.Println(movedNote)
						movedNote = ""
					}
					printFullMessage(summary, bodyText)
					fmt.Println(strings.Repeat("-", 80))
				}
				return !enough()
			})
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				return err
			}
			if err != nil {
				skips.note("show", target.Name, err)
			}
		}
		return nil
	}

	var scanNote string
	switch {
	case useIndex && plan.statesOK && query == "":
		if plan.inScope {
			if err := scanTargets(plan.first, nil); err != nil {
				return err
			}
		}
		if count == 0 && seed == nil {
			missingDesc := fmt.Sprintf("indexed folder %q no longer has it", plan.msg.Folder)
			if !plan.inScope {
				missingDesc = fmt.Sprintf("indexed folder %q is no longer present", plan.msg.Folder)
			}
			if err := scanTargets(plan.changed, func(foundIn string, opened int) {
				if plan.inScope {
					movedNote = fmt.Sprintf("Note: message no longer in indexed folder %q; found in %q after checking %d changed folder(s) (%d unchanged folder(s) skipped).",
						plan.msg.Folder, foundIn, opened, plan.skipped)
				} else {
					movedNote = fmt.Sprintf("Note: indexed folder %q is no longer present; found in %q after checking %d changed folder(s) (%d unchanged folder(s) skipped).",
						plan.msg.Folder, foundIn, opened, plan.skipped)
				}
			}); err != nil {
				return err
			}
			scanNote = fmt.Sprintf("%s; checked %d changed folder(s), skipped %d unchanged folder(s)",
				missingDesc, len(plan.changed), plan.skipped)
			if plan.skipped > 0 {
				scanNote += "; another copy in a skipped folder was not checked"
			}
		}
	case useIndex:
		ordered := make([]Mailbox, 0, len(plan.first)+len(plan.rest))
		ordered = append(ordered, plan.first...)
		ordered = append(ordered, plan.rest...)
		if err := scanTargets(ordered, nil); err != nil {
			return err
		}
	default:
		if err := scanTargets(boxes, nil); err != nil {
			return err
		}
	}

	// A deleted record is shown only when no live copy of that message matched;
	// a live match of another message does not hide it.
	for _, m := range expungedMatches {
		if liveCopies[copyKey(m.summary, m.body)] {
			continue
		}
		if thread {
			if seed == nil {
				seed = &m
			}
			break
		}
		if limit > 0 && count >= limit {
			break
		}
		count++
		fmt.Println(deletedInFileNote(m.summary.Folder, useIndex && plan.statesOK && query == "", len(plan.changed), plan.skipped))
		printFullMessage(m.summary, m.body)
		fmt.Println(strings.Repeat("-", 80))
	}

	var found conversation
	if seed != nil {
		found = readConversation(profile, searched, *seed, accountEmail, dirToAccount, &skips)
	}
	skips.report()
	missed := count == 0 && seed == nil
	if missed && useIndex {
		printIndexedOnlyMessage(plan.msg, scanNote)
		return nil
	}
	if missed {
		printNothingFound(fmt.Sprintf("No matches in %d folder(s): %s.", len(searched), describeFolders(searched, 6)), profile, accountEmail, folderLike)
		return nil
	}
	if seed != nil {
		if movedNote != "" {
			fmt.Println(movedNote)
		}
		printThread(found, seed.summary.MessageID, limit, profileName)
	}
	return nil
}

// copyKey identifies one message across the folders that hold a copy of it. The
// stand-in ID of a message without a Message-ID includes the folder name, so
// such a message is compared by what it says instead.
func copyKey(m MailSummary, body string) string {
	if !isSyntheticMessageID(m.MessageID) {
		return strings.TrimSpace(m.MessageID)
	}
	return strings.Join([]string{m.Date, m.From, m.To, m.Cc, m.Subject, body}, "\x00")
}

// readThreadLimit bounds `tb read --thread` when --limit is not given. A real
// conversation fits; a subject that automated mail repeats does not flood.
const readThreadLimit = 50

func parseMessage(r io.Reader, folderName string) (MailSummary, string, error) {
	msg, err := mail.ReadMessage(io.LimitReader(r, maxMessageBytes))
	if err != nil {
		return MailSummary{}, "", err
	}
	decode := new(mime.WordDecoder)
	subject, _ := decode.DecodeHeader(msg.Header.Get("Subject"))
	from, _ := decode.DecodeHeader(msg.Header.Get("From"))
	dateHeader := msg.Header.Get("Date")
	when := dateHeader
	var whenTime time.Time
	if t, ok := parseDateFlexible(dateHeader); ok {
		when = t.In(time.Local).Format("2006-01-02 15:04")
		whenTime = t
	}

	bodyBytes, _ := io.ReadAll(io.LimitReader(msg.Body, maxMessageBytes))
	plain, alt := extractText(msg.Header, bodyBytes)
	bodyText := plain
	if bodyText == "" {
		bodyText = alt
	}
	snippet := snippetFromBody(plain, alt)
	searchBody := bodyText
	if plain == "" {
		searchBody = strings.Join(strings.Fields(alt), " ")
	}
	searchText := strings.ToLower(strings.Join([]string{subject, from, dateHeader, searchBody}, " "))
	to, _ := decode.DecodeHeader(msg.Header.Get("To"))
	cc, _ := decode.DecodeHeader(msg.Header.Get("Cc"))
	return MailSummary{
		Folder:     folderName,
		Subject:    strings.TrimSpace(subject),
		From:       strings.TrimSpace(from),
		Date:       when,
		MessageID:  messageIDOrSynthetic(msg.Header, folderName, bodyBytes),
		Snippet:    snippet,
		When:       whenTime,
		Recipients: strings.TrimSpace(strings.TrimSuffix(to+", "+cc, ", ")),
		ListID:     firstNonEmptyHeader(msg.Header, "List-Id", "List-Unsubscribe", "Precedence"),
		InReplyTo:  strings.TrimSpace(msg.Header.Get("In-Reply-To")),
		References: strings.TrimSpace(msg.Header.Get("References")),
		ReplyTo:    strings.TrimSpace(msg.Header.Get("Reply-To")),
	}, searchText, nil
}

// firstNonEmptyHeader returns the first of the named headers that is present.
func firstNonEmptyHeader(h mail.Header, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(h.Get(n)); v != "" {
			return v
		}
	}
	return ""
}

func parseMessageFull(r io.Reader, folderName string) (MailSummary, string, error) {
	msg, err := mail.ReadMessage(io.LimitReader(r, maxMessageBytes))
	if err != nil {
		return MailSummary{}, "", err
	}
	decode := new(mime.WordDecoder)
	subject, _ := decode.DecodeHeader(msg.Header.Get("Subject"))
	from, _ := decode.DecodeHeader(msg.Header.Get("From"))
	to, _ := decode.DecodeHeader(msg.Header.Get("To"))
	cc, _ := decode.DecodeHeader(msg.Header.Get("Cc"))
	replyTo, _ := decode.DecodeHeader(msg.Header.Get("Reply-To"))
	dateHeader := msg.Header.Get("Date")
	when := dateHeader
	var whenTime time.Time
	if t, ok := parseDateFlexible(dateHeader); ok {
		when = t.In(time.Local).Format("2006-01-02 15:04")
		whenTime = t
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(msg.Body, maxMessageBytes))
	plain, alt := extractText(msg.Header, bodyBytes)
	bodyText := plain
	if bodyText == "" {
		bodyText = alt
	}
	var bodyMissing string
	if strings.TrimSpace(bodyText) == "" {
		bodyMissing = bodyNoText
		if len(bytes.TrimSpace(bodyBytes)) == 0 {
			bodyMissing = bodyNotStored
		}
	}
	toClean := strings.TrimSpace(to)
	ccClean := strings.TrimSpace(cc)
	replyToClean := strings.TrimSpace(replyTo)
	return MailSummary{
		Folder:     folderName,
		Subject:    strings.TrimSpace(subject),
		From:       strings.TrimSpace(from),
		To:         toClean,
		Cc:         ccClean,
		ReplyTo:    replyToClean,
		Recipients: strings.TrimSpace(strings.TrimSuffix(toClean+", "+ccClean, ", ")),
		Date:       when,
		MessageID:  messageIDOrSynthetic(msg.Header, folderName, bodyBytes),
		Snippet:    snippetFromBody(plain, alt),
		When:       whenTime,

		InReplyTo:  strings.TrimSpace(msg.Header.Get("In-Reply-To")),
		References: strings.TrimSpace(msg.Header.Get("References")),

		BodyMissing: bodyMissing,
	}, bodyText, nil
}

const (
	bodyNotStored = "no stored body: the mail file holds only this message's headers"
	bodyNoText    = "no text to show: the stored message has no readable plain-text or HTML part"
	bodyNotOnDisk = "no stored body: the search index lists this message, but it was not found in a mail file tb could read " +
		"(it may have been moved or deleted since it was indexed, or the file is damaged)"
)

func parseDateFlexible(dateHeader string) (time.Time, bool) {
	if dateHeader == "" {
		return time.Time{}, false
	}
	if t, err := mail.ParseDate(dateHeader); err == nil {
		return t, true
	}
	norm := normalizeTZOffset(dateHeader)
	if t, err := mail.ParseDate(norm); err == nil {
		return t, true
	}
	// Try without timezone if offset was invalid.
	noTZ := regexp.MustCompile(`([+-]\d{4})`).ReplaceAllString(norm, "")
	layouts := []string{
		"Mon, 2 Jan 2006 15:04:05",
		"2 Jan 2006 15:04:05",
		"Mon, 2 Jan 2006 15:04",
		"2 Jan 2006 15:04",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, strings.TrimSpace(noTZ)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func normalizeTZOffset(s string) string {
	re := regexp.MustCompile(`([+-])(\d{2})(\d{2})`)
	return re.ReplaceAllStringFunc(s, func(m string) string {
		sign := m[0:1]
		hh, _ := strconv.Atoi(m[1:3])
		mm, _ := strconv.Atoi(m[3:5])
		if hh > 23 {
			hh = 23
		}
		if mm > 59 {
			mm = 59
		}
		return fmt.Sprintf("%s%02d%02d", sign, hh, mm)
	})
}

func hasMissingDates(msgs []MailSummary) bool {
	for _, m := range msgs {
		if m.When.IsZero() {
			return true
		}
	}
	return false
}

func normalizeSubject(sub string) string {
	s := strings.ToLower(strings.TrimSpace(sub))
	for {
		switch {
		case strings.HasPrefix(s, "re:"):
			s = strings.TrimSpace(strings.TrimPrefix(s, "re:"))
		case strings.HasPrefix(s, "fwd:"):
			s = strings.TrimSpace(strings.TrimPrefix(s, "fwd:"))
		case strings.HasPrefix(s, "fw:"):
			s = strings.TrimSpace(strings.TrimPrefix(s, "fw:"))
		default:
			return s
		}
	}
}

func printFullMessage(m MailSummary, body string) {
	fmt.Printf("From: %s\n", m.From)
	if m.To != "" {
		fmt.Printf("To: %s\n", m.To)
	}
	if m.Cc != "" {
		fmt.Printf("Cc: %s\n", m.Cc)
	}
	// The index keeps To and Cc as one list, so do not call it either.
	if m.To == "" && m.Cc == "" && m.Recipients != "" {
		fmt.Printf("Recipients (To and Cc): %s\n", m.Recipients)
	}
	if m.ReplyTo != "" {
		fmt.Printf("Reply-To: %s\n", m.ReplyTo)
	}
	fmt.Printf("Subject: %s\n", m.Subject)
	fmt.Printf("Date: %s\n", m.Date)
	if m.Account != "" {
		fmt.Printf("Account: %s\n", m.Account)
	}
	fmt.Printf("Folder: %s\n", m.Folder)
	if m.MessageID != "" {
		fmt.Printf("Message-ID: %s\n", m.MessageID)
	}
	fmt.Println()
	if strings.TrimSpace(body) == "" && m.BodyMissing != "" {
		body = "(" + m.BodyMissing + ")"
	}
	fmt.Println(body)
}

func deletedInFileNote(folder string, checkedChanged bool, changedCount, skippedCount int) string {
	note := fmt.Sprintf("Note: message is marked deleted in %q and not yet compacted; no live copy was found", folder)
	if checkedChanged {
		note += fmt.Sprintf(" (checked %d changed folder(s), skipped %d unchanged folder(s)", changedCount, skippedCount)
		if skippedCount > 0 {
			note += "; another copy in a skipped folder was not checked"
		}
		note += ")"
	}
	return note + "."
}

// printIndexedOnlyMessage prints what the search index holds when no mail file
// holds the message, under an explicit label stating it is no longer in the
// mailbox. scanNote optionally records which folders were checked or skipped.
func printIndexedOnlyMessage(m MailSummary, scanNote string) {
	m.BodyMissing = bodyNotOnDisk
	if scanNote != "" {
		fmt.Printf("message no longer in mailbox; indexed text follows (%s)\n", scanNote)
	} else {
		fmt.Println("message no longer in mailbox; indexed text follows")
	}
	printFullMessage(m, "")
	if strings.TrimSpace(m.Search) != "" {
		fmt.Println("\nSearch index text (a lower-cased copy kept for searching, not the stored message):")
		fmt.Println(m.Search)
	}
	fmt.Println(strings.Repeat("-", 80))
}

func firstNonEmptyLine(body string) string {
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			return truncate(line, 160)
		}
	}
	return ""
}

func snippetFromBody(plain, alt string) string {
	if plain != "" {
		return firstNonEmptyLine(plain)
	}
	return truncate(strings.Join(strings.Fields(alt), " "), 160)
}

func extractText(h mail.Header, body []byte) (plain string, fallback string) {
	ctype := h.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ctype)
	if err != nil || mediaType == "" {
		mediaType = "text/plain"
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			return "", ""
		}
		mr := multipart.NewReader(bytes.NewReader(body), boundary)
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				break
			}
			partBody, _ := io.ReadAll(io.LimitReader(part, maxPartBytes))
			pPlain, pFallback := extractText(mail.Header(part.Header), partBody)
			if pPlain != "" && plain == "" {
				plain = pPlain
			}
			if pFallback != "" && fallback == "" {
				fallback = pFallback
			}
			if plain != "" && fallback != "" {
				continue
			}
		}
		return plain, fallback
	}

	disposition := strings.ToLower(h.Get("Content-Disposition"))
	if strings.Contains(disposition, "attachment") {
		return "", ""
	}

	if !strings.HasPrefix(mediaType, "text/plain") && !strings.HasPrefix(mediaType, "text/html") {
		return "", ""
	}

	ctEncoding := h.Get("Content-Transfer-Encoding")
	decoded, err := decodeBodyContent(ctEncoding, body)
	if err != nil {
		decoded = body
	}
	if cs, ok := params["charset"]; ok && !strings.EqualFold(cs, "utf-8") {
		if conv, err := convertCharset(decoded, cs); err == nil {
			decoded = conv
		}
	}
	text := string(decoded)
	if strings.HasPrefix(mediaType, "text/html") {
		return "", htmlToText(text)
	}
	return text, ""
}

func decodeBodyContent(encoding string, body []byte) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		r := base64.NewDecoder(base64.StdEncoding, bytes.NewReader(body))
		return io.ReadAll(io.LimitReader(r, maxPartBytes))
	case "quoted-printable":
		r := quotedprintable.NewReader(bytes.NewReader(body))
		return io.ReadAll(io.LimitReader(r, maxPartBytes))
	default:
		return body, nil
	}
}

func convertCharset(body []byte, cs string) ([]byte, error) {
	r, err := charset.NewReaderLabel(cs, bytes.NewReader(body))
	if err != nil {
		return body, err
	}
	return io.ReadAll(io.LimitReader(r, maxPartBytes))
}

func isSkippedHTMLTag(name string) bool {
	switch strings.ToLower(name) {
	case "style", "script":
		return true
	}
	return false
}

func isBlockHTMLTag(name string) bool {
	switch strings.ToLower(name) {
	case "br", "p", "div", "li", "tr", "td", "th", "h1", "h2", "h3", "h4", "h5", "h6",
		"section", "article", "header", "footer", "table", "blockquote", "pre", "hr":
		return true
	}
	return false
}

func htmlToText(htmlBody string) string {
	z := html.NewTokenizer(strings.NewReader(htmlBody))
	var b strings.Builder
	skipDepth := 0
	writeBreak := func() {
		if b.Len() == 0 {
			return
		}
		s := b.String()
		if s[len(s)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		switch tt {
		case html.StartTagToken:
			tn, _ := z.TagName()
			name := string(tn)
			if isSkippedHTMLTag(name) {
				skipDepth++
			} else if skipDepth == 0 && isBlockHTMLTag(name) {
				writeBreak()
			}
		case html.SelfClosingTagToken:
			tn, _ := z.TagName()
			if skipDepth == 0 && isBlockHTMLTag(string(tn)) {
				writeBreak()
			}
		case html.EndTagToken:
			tn, _ := z.TagName()
			name := string(tn)
			if isSkippedHTMLTag(name) && skipDepth > 0 {
				skipDepth--
			} else if skipDepth == 0 && isBlockHTMLTag(name) {
				writeBreak()
			}
		case html.TextToken:
			if skipDepth > 0 {
				continue
			}
			t := strings.TrimSpace(string(z.Text()))
			if t != "" {
				if b.Len() > 0 {
					s := b.String()
					if s[len(s)-1] != '\n' && s[len(s)-1] != ' ' {
						b.WriteByte(' ')
					}
				}
				b.WriteString(t)
			}
		}
	}
	rawLines := strings.Split(b.String(), "\n")
	var lines []string
	for _, line := range rawLines {
		words := strings.Fields(line)
		if len(words) > 0 {
			lines = append(lines, strings.Join(words, " "))
		}
	}
	return strings.Join(lines, "\n")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}

func byteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for n/div >= unit && exp < 5 {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

type indexedReadPlan struct {
	msg        MailSummary
	hasIndexed bool
	inScope    bool
	first      []Mailbox
	rest       []Mailbox
	changed    []Mailbox
	skipped    int
	statesOK   bool
}

// planIndexedRead looks up messageID once in the search index, splits boxes
// into the indexed folder and the rest, and (when checkStates is true) uses
// folder size/mtime fingerprints to find which other folders changed since
// indexing. Unchanged folders are safe to skip when the indexed folder no
// longer holds the message, avoiding a full mailbox scan for deleted mail.
func planIndexedRead(profile Profile, messageID string, boxes []Mailbox, checkStates bool) indexedReadPlan {
	store, err := openStore()
	if err != nil {
		return indexedReadPlan{}
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hits, err := store.Search(ctx, queryOptions{profile: profile.Name, messageID: strings.TrimSpace(messageID), limit: 1})
	if err != nil || len(hits) == 0 {
		return indexedReadPlan{}
	}
	plan := indexedReadPlan{
		msg:        hits[0],
		hasIndexed: true,
	}
	for _, b := range boxes {
		if !plan.inScope && b.Name == plan.msg.Folder {
			plan.inScope = true
			plan.first = append(plan.first, b)
		} else {
			plan.rest = append(plan.rest, b)
		}
	}
	if !checkStates {
		return plan
	}
	stale, _, err := folderStates(ctx, store, profile, plan.rest)
	if err != nil {
		return plan
	}
	staleSet := make(map[string]bool, len(stale))
	for _, name := range stale {
		staleSet[name] = true
	}
	for _, b := range plan.rest {
		if staleSet[b.Name] {
			plan.changed = append(plan.changed, b)
		}
	}
	plan.skipped = len(plan.rest) - len(plan.changed)
	plan.statesOK = true
	return plan
}

// preferFolder returns boxes with the mailbox named folder first.
func preferFolder(boxes []Mailbox, folder string) []Mailbox {
	for i, b := range boxes {
		if b.Name == folder {
			out := make([]Mailbox, 0, len(boxes))
			out = append(out, b)
			out = append(out, boxes[:i]...)
			return append(out, boxes[i+1:]...)
		}
	}
	return boxes
}

// hasSummaryFile reports whether the mail client keeps a summary (.msf) beside
// the file, which marks it as a folder even when its start is damaged.
func hasSummaryFile(path string) bool {
	_, err := os.Stat(path + ".msf")
	return err == nil
}

// looksLikeMbox reports whether a file is an mbox folder: empty, or starting
// with a "From " separator line.
func looksLikeMbox(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".msf", ".dat", ".json", ".db", ".sqlite", ".html", ".js", ".txt", ".log", ".bak", ".tmp", ".lock", ".wal", ".shm":
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 5)
	n, _ := io.ReadFull(f, head)
	return n == 0 || string(head[:n]) == "From "
}

// syntheticIDPrefix marks a Message-ID that tb made up for a message that
// has none. It never goes into an outgoing header.
const syntheticIDPrefix = "<tb-no-message-id-"

// messageIDOrSynthetic returns the Message-ID header, or for a message without
// one a stable stand-in derived from its raw headers and folder. The index keys
// rows by Message-ID, so every such message used to collapse into one row and
// all but the last became unfindable. It is computed here, in the parsers, so
// that index, read, body hydration and reply all agree on the same value.
func messageIDOrSynthetic(h mail.Header, folder string, body []byte) string {
	if id := strings.TrimSpace(h.Get("Message-Id")); id != "" {
		return h.Get("Message-Id")
	}
	// The body is part of the hash: repeated notices from one script can
	// share every header, and must not collapse into one row.
	hh := sha256.New()
	hh.Write([]byte(strings.Join([]string{folder, h.Get("Date"), h.Get("From"), h.Get("To"), h.Get("Subject")}, "\x00")))
	hh.Write([]byte{0})
	hh.Write(body)
	sum := hh.Sum(nil)
	return fmt.Sprintf("%s%x@localhost>", syntheticIDPrefix, sum[:12])
}

func isSyntheticMessageID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), syntheticIDPrefix)
}
