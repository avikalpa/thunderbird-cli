package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap"
)

// quotaFakeIMAP is a scripted IMAP server. It records every command it is sent.
type quotaFakeIMAP struct {
	capabilities string
	password     string // LOGIN succeeds only with this
	list         []string
	quota        []string
	// boxes maps a mailbox name to one FETCH attribute list per message.
	boxes map[string][]string
	// ids maps a mailbox name to what each message's header reply holds: a
	// Message-ID, another header line, or nothing.
	ids map[string][]string
	// flags maps a mailbox name to the FLAGS of each message in a header reply.
	flags map[string][]string
	// headerItems records what each FETCH of headers asked for.
	headerItems []string
	// searches records each SEARCH; noSearch refuses them all.
	searches []string
	noSearch bool
	// dropFetches is how many FETCH commands still end in a lost connection.
	dropFetches int
	// onBreakdownFetch, when set, runs before the server answers a FETCH that
	// asks for envelopes; it can stall the breakdown.
	onBreakdownFetch func()

	mu       sync.Mutex
	commands []string
}

func (f *quotaFakeIMAP) start(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func (f *quotaFakeIMAP) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	fmt.Fprint(conn, "* OK ready\r\n")
	selected := ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
		if len(fields) < 2 {
			return
		}
		tag, verb, rest := fields[0], strings.ToUpper(fields[1]), ""
		if len(fields) == 3 {
			rest = fields[2]
		}
		f.mu.Lock()
		f.commands = append(f.commands, verb)
		f.mu.Unlock()
		ok := func() { fmt.Fprintf(conn, "%s OK done\r\n", tag) }
		switch verb {
		case "CAPABILITY":
			fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1 %s\r\n", f.capabilities)
			ok()
		case "LOGIN":
			if !strings.Contains(rest, strconv.Quote(f.password)) {
				fmt.Fprintf(conn, "%s NO [AUTHENTICATIONFAILED] Invalid credentials\r\n", tag)
				continue
			}
			ok()
		case "LIST":
			for _, l := range f.list {
				fmt.Fprintf(conn, "* LIST %s\r\n", l)
			}
			ok()
		case "GETQUOTAROOT":
			for _, l := range f.quota {
				fmt.Fprintf(conn, "* %s\r\n", l)
			}
			ok()
		case "EXAMINE":
			selected = strings.Trim(rest, `"`)
			msgs, found := f.boxes[selected]
			if !found {
				fmt.Fprintf(conn, "%s NO no such mailbox\r\n", tag)
				continue
			}
			fmt.Fprintf(conn, "* %d EXISTS\r\n* 0 RECENT\r\n* FLAGS (\\Seen)\r\n", len(msgs))
			fmt.Fprintf(conn, "%s OK [READ-ONLY] done\r\n", tag)
		case "FETCH":
			f.mu.Lock()
			drop := f.dropFetches > 0
			if drop {
				f.dropFetches--
			}
			f.mu.Unlock()
			if drop {
				return
			}
			seqs, items, _ := strings.Cut(rest, " ")
			if f.onBreakdownFetch != nil && strings.Contains(items, "ENVELOPE") {
				f.onBreakdownFetch()
			}
			set, err := imap.ParseSeqSet(seqs)
			if err != nil {
				fmt.Fprintf(conn, "%s BAD %v\r\n", tag, err)
				continue
			}
			if strings.Contains(items, "HEADER.FIELDS") {
				f.mu.Lock()
				f.headerItems = append(f.headerItems, seqs+" "+items)
				f.mu.Unlock()
			}
			for i, attrs := range f.boxes[selected] {
				if !set.Contains(uint32(i + 1)) {
					continue
				}
				if strings.Contains(items, "HEADER.FIELDS") {
					flags := ""
					if set := f.flags[selected]; strings.Contains(items, "FLAGS") {
						if i < len(set) {
							flags = set[i]
						}
						flags = "FLAGS (" + flags + ") "
					}
					header := "\r\n"
					if ids := f.ids[selected]; i < len(ids) && ids[i] != "" {
						line := ids[i]
						if strings.HasPrefix(line, "<") {
							line = "Message-ID: " + line
						}
						header = line + "\r\n\r\n"
					}
					fmt.Fprintf(conn, "* %d FETCH (%sBODY[HEADER.FIELDS (MESSAGE-ID DATE)] {%d}\r\n%s)\r\n", i+1, flags, len(header), header)
					continue
				}
				// Answer only what was asked for, as a real server does.
				size := strings.Join(strings.Fields(attrs)[:2], " ")
				switch {
				case !strings.Contains(items, "INTERNALDATE"):
					attrs = size
				case !strings.Contains(items, "ENVELOPE"):
					attrs, _, _ = strings.Cut(attrs, " ENVELOPE ")
				case !strings.Contains(items, "BODYSTRUCTURE"):
					attrs, _, _ = strings.Cut(attrs, " BODYSTRUCTURE ")
				}
				fmt.Fprintf(conn, "* %d FETCH (%s)\r\n", i+1, attrs)
			}
			ok()
		case "SEARCH":
			f.mu.Lock()
			f.searches = append(f.searches, rest)
			refuse := f.noSearch
			f.mu.Unlock()
			if refuse {
				fmt.Fprintf(conn, "%s NO search is not available\r\n", tag)
				continue
			}
			fmt.Fprintf(conn, "* SEARCH%s\r\n", f.search(selected, rest))
			ok()
		case "NOOP":
			ok()
		case "LOGOUT":
			fmt.Fprint(conn, "* BYE\r\n")
			ok()
			return
		default:
			fmt.Fprintf(conn, "%s BAD unexpected %s\r\n", tag, verb)
		}
	}
}

// search answers a SEARCH by sequence set, SENTSINCE and UNDELETED over the
// header replies of a mailbox. Like a real server it compares the day as the
// Date header writes it, and matches no message without one.
func (f *quotaFakeIMAP) search(box, criteria string) string {
	var set *imap.SeqSet
	var since time.Time
	undeleted := false
	fields := strings.Fields(strings.ReplaceAll(criteria, `"`, ""))
	for i := 0; i < len(fields); i++ {
		switch strings.ToUpper(fields[i]) {
		case "CHARSET":
			i++
		case "SENTSINCE":
			i++
			since, _ = time.Parse("2-Jan-2006", fields[i])
		case "UNDELETED":
			undeleted = true
		default:
			set, _ = imap.ParseSeqSet(fields[i])
		}
	}
	var out strings.Builder
	for i := range f.boxes[box] {
		if set != nil && !set.Contains(uint32(i+1)) {
			continue
		}
		if flags := f.flags[box]; undeleted && i < len(flags) && strings.Contains(flags[i], `\Deleted`) {
			continue
		}
		var header string
		if ids := f.ids[box]; i < len(ids) {
			header = ids[i]
		}
		_, value, found := strings.Cut(header, "Date: ")
		date, err := mail.ParseDate(value)
		if !found || err != nil {
			continue
		}
		year, month, day := date.Date()
		if time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Before(since) {
			continue
		}
		fmt.Fprintf(&out, " %d", i+1)
	}
	return out.String()
}

// fakeMessage renders the FETCH attributes of one message. An attachment size
// of zero means a plain text message.
func fakeMessage(size int, date, from, file string, fileSize int) string {
	user, host, _ := strings.Cut(from, "@")
	structure := `("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 12 1)`
	if fileSize > 0 {
		structure = fmt.Sprintf(`(%s("APPLICATION" "PDF" NIL NIL NIL "BASE64" %d NIL ("ATTACHMENT" ("FILENAME" %q))) "MIXED")`, structure, fileSize, file)
	}
	return fmt.Sprintf(`RFC822.SIZE %d INTERNALDATE "%s 10:00:00 +0000" ENVELOPE (NIL "subject" ((NIL NIL %q %q)) NIL NIL NIL NIL NIL NIL NIL) BODYSTRUCTURE %s`,
		size, date, user, host, structure)
}

func quotaProfile(t *testing.T, ports map[string]int) App {
	t.Helper()
	root := t.TempDir()
	profile := filepath.Join(root, "test.default")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	var accounts []string
	var prefs strings.Builder
	var logins []string
	i := 0
	for _, user := range []string{"first@example.test", "second@example.test"} {
		port, ok := ports[user]
		if !ok {
			continue
		}
		i++
		accounts = append(accounts, fmt.Sprintf("account%d", i))
		host := "127.0.0.1"
		fmt.Fprintf(&prefs, "user_pref(\"mail.account.account%d.server\", \"server%d\");\n", i, i)
		fmt.Fprintf(&prefs, "user_pref(\"mail.account.account%d.identities\", \"id%d\");\n", i, i)
		fmt.Fprintf(&prefs, "user_pref(\"mail.identity.id%d.useremail\", %q);\n", i, user)
		fmt.Fprintf(&prefs, "user_pref(\"mail.server.server%d.type\", \"imap\");\n", i)
		fmt.Fprintf(&prefs, "user_pref(\"mail.server.server%d.hostname\", %q);\n", i, host)
		fmt.Fprintf(&prefs, "user_pref(\"mail.server.server%d.port\", %d);\n", i, port)
		fmt.Fprintf(&prefs, "user_pref(\"mail.server.server%d.userName\", %q);\n", i, user)
		fmt.Fprintf(&prefs, "user_pref(\"mail.server.server%d.socketType\", %d);\n", i, socketTypePlain)
		logins = append(logins, fmt.Sprintf(`{"hostname":"imap://%s","encryptedUsername":%q,"encryptedPassword":"right"}`, host, user))
	}
	fmt.Fprintf(&prefs, "user_pref(\"mail.accountmanager.accounts\", %q);\n", strings.Join(accounts, ","))
	for name, data := range map[string]string{
		filepath.Join(profile, "prefs.js"):    prefs.String(),
		filepath.Join(profile, "logins.json"): `{"logins":[` + strings.Join(logins, ",") + `]}`,
		filepath.Join(root, "profiles.ini"):   "[Profile0]\nName=test\nIsRelative=1\nPath=test.default\nDefault=1\n",
	} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	original := decryptLoginSecret
	decryptLoginSecret = func(_ string, value string) (string, error) { return value, nil }
	t.Cleanup(func() { decryptLoginSecret = original })
	return App{Root: root}
}

func gmailLike() *quotaFakeIMAP {
	return &quotaFakeIMAP{
		capabilities: "QUOTA X-GM-EXT-1",
		password:     "right",
		list: []string{
			`(\HasNoChildren) "/" "INBOX"`,
			`(\Noselect \HasChildren) "/" "[Gmail]"`,
			`(\All \HasNoChildren) "/" "[Gmail]/All Mail"`,
			`(\HasNoChildren \Trash) "/" "[Gmail]/Bin"`,
			`(\HasNoChildren \Junk) "/" "[Gmail]/Spam"`,
			`(\HasNoChildren) "/" "A label"`,
		},
		quota: []string{`QUOTAROOT "INBOX" ""`, `QUOTA "" (STORAGE 12000 16000)`},
		boxes: map[string][]string{
			"[Gmail]/All Mail": {
				fakeMessage(6<<20, "01-Mar-2020", "big@example.test", "scan.pdf", 6<<20-500),
				fakeMessage(1000, "02-Mar-2021", "small@example.test", "", 0),
				fakeMessage(3000, "03-Mar-2021", "small@example.test", "", 0),
			},
			"[Gmail]/Bin":  {},
			"[Gmail]/Spam": {fakeMessage(2000, "04-Mar-2021", "spam@example.test", "", 0)},
		},
	}
}

func runQuota(t *testing.T, app App, opts quotaOptions) (quotaReportList, error) {
	t.Helper()
	opts.JSON = true
	var out bytes.Buffer
	err := app.mailQuota(&out, opts)
	var got quotaReportList
	if out.Len() > 0 {
		if jsonErr := json.Unmarshal(out.Bytes(), &got); jsonErr != nil {
			t.Fatalf("bad JSON: %v\n%s", jsonErr, out.String())
		}
	}
	return got, err
}

type quotaReportList struct {
	Accounts []quotaReport `json:"accounts"`
}

func TestQuotaReportsUsageAndSizesWithoutWriting(t *testing.T) {
	server := gmailLike()
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	got, err := runQuota(t, app, quotaOptions{Breakdown: true, Top: 5})
	if err != nil {
		t.Fatal(err)
	}
	r := got.Accounts[0]
	if r.Quota == nil || r.Quota.UsedBytes != 12000*1024 || r.Quota.LimitBytes != 16000*1024 || r.Quota.Percent != 75 {
		t.Fatalf("quota = %+v", r.Quota)
	}
	want := []quotaMailbox{
		{Role: roleAll, Messages: 3, Bytes: 6<<20 + 4000},
		{Role: roleTrash, Messages: 0, Bytes: 0},
		{Role: roleSpam, Messages: 1, Bytes: 2000},
	}
	for i, row := range r.Mailboxes {
		if row.Role != want[i].Role || row.Messages != want[i].Messages || row.Bytes != want[i].Bytes || row.Error != "" {
			t.Fatalf("row %d = %+v, want %+v", i, row, want[i])
		}
	}
	if r.OutsideBytes == nil || *r.OutsideBytes != 12000*1024-(6<<20+6000) {
		t.Fatalf("outside = %v", r.OutsideBytes)
	}
	b := r.Breakdown
	if b == nil || b.Messages != 4 || b.Senders[0].Name != "big@example.test" || b.WithAttachments.Messages != 1 {
		t.Fatalf("breakdown = %+v", b)
	}
	if len(b.Years) != 2 || b.Years[0].Name != "2020" || b.Years[1].Messages != 3 {
		t.Fatalf("years = %+v", b.Years)
	}
	if len(b.AttachmentTypes) != 1 || b.AttachmentTypes[0].Name != ".pdf" {
		t.Fatalf("attachment types = %+v", b.AttachmentTypes)
	}
	if b.Sizes[2].Name != "2 MiB" || b.Sizes[2].Messages != 1 || b.Sizes[0].Messages != 0 {
		t.Fatalf("sizes = %+v", b.Sizes)
	}
	if top := b.Largest[0]; top.Date != "2020-03-01" || len(top.Attachments) != 1 || top.Attachments[0] != "scan.pdf" {
		t.Fatalf("largest = %+v", top)
	}

	// The whole point of the verb: it may look, never touch.
	server.mu.Lock()
	defer server.mu.Unlock()
	allowed := map[string]bool{"CAPABILITY": true, "LOGIN": true, "LIST": true, "GETQUOTAROOT": true, "EXAMINE": true, "FETCH": true, "LOGOUT": true}
	for _, verb := range server.commands {
		if !allowed[verb] {
			t.Fatalf("sent %s; commands: %v", verb, server.commands)
		}
	}
}

func TestQuotaSignInFailureDoesNotHideOtherAccounts(t *testing.T) {
	bad := gmailLike()
	bad.password = "changed"
	good := gmailLike()
	app := quotaProfile(t, map[string]int{"first@example.test": bad.start(t), "second@example.test": good.start(t)})
	got, err := runQuota(t, app, quotaOptions{})
	if !errors.Is(err, errQuotaFailed) {
		t.Fatalf("err = %v", err)
	}
	if len(got.Accounts) != 2 || !strings.Contains(got.Accounts[0].Error, "sign-in failed") ||
		!strings.Contains(got.Accounts[0].Error, "Invalid credentials") {
		t.Fatalf("first = %+v", got.Accounts[0])
	}
	if got.Accounts[1].Error != "" || got.Accounts[1].Quota == nil {
		t.Fatalf("second = %+v", got.Accounts[1])
	}
}

func TestQuotaMissingMailboxIsNamed(t *testing.T) {
	server := gmailLike()
	server.list = server.list[:3] // All Mail only: no Bin, no Spam
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	got, err := runQuota(t, app, quotaOptions{})
	if !errors.Is(err, errQuotaPartial) {
		t.Fatalf("err = %v", err)
	}
	r := got.Accounts[0]
	if !strings.Contains(r.Mailboxes[1].Error, "no Trash mailbox") || !strings.Contains(r.Mailboxes[2].Error, "no Spam mailbox") ||
		!strings.Contains(r.Mailboxes[2].Error, "INBOX") {
		t.Fatalf("mailboxes = %+v", r.Mailboxes)
	}
	// With a part missing, the remainder cannot be computed.
	if r.OutsideBytes != nil {
		t.Fatalf("outside = %d", *r.OutsideBytes)
	}
}

func TestQuotaWithoutAllMailCountsEveryFolderOnce(t *testing.T) {
	server := &quotaFakeIMAP{
		password: "right",
		list: []string{
			`(\HasNoChildren) "." "INBOX"`,
			`(\HasNoChildren) "." "INBOX.Sent"`,
			`(\HasNoChildren) "." "INBOX.Trash"`,
			`(\HasNoChildren) "." "Junk"`,
			`(\HasNoChildren) "." "Projects.old.Trash"`,
		},
		boxes: map[string][]string{
			"INBOX":              {fakeMessage(100, "01-Mar-2020", "a@example.test", "", 0)},
			"INBOX.Sent":         {fakeMessage(200, "01-Mar-2020", "a@example.test", "", 0)},
			"INBOX.Trash":        {fakeMessage(400, "01-Mar-2020", "a@example.test", "", 0)},
			"Junk":               {fakeMessage(800, "01-Mar-2020", "a@example.test", "", 0)},
			"Projects.old.Trash": {fakeMessage(1600, "01-Mar-2020", "a@example.test", "", 0)},
		},
	}
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	got, err := runQuota(t, app, quotaOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := got.Accounts[0]
	if r.Quota != nil || !strings.Contains(r.QuotaNote, "does not report a quota") {
		t.Fatalf("quota = %+v note %q", r.Quota, r.QuotaNote)
	}
	if rows := r.Mailboxes; rows[0].Role != roleEvery || rows[0].Bytes != 1900 || rows[1].Bytes != 400 || rows[2].Bytes != 800 {
		t.Fatalf("mailboxes = %+v", rows)
	}
}

func TestQuotaGmailWithoutAllMailDoesNotAddUpLabels(t *testing.T) {
	server := gmailLike()
	server.list = append(server.list[:2:2], server.list[3:]...)
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	got, err := runQuota(t, app, quotaOptions{})
	if !errors.Is(err, errQuotaPartial) {
		t.Fatalf("err = %v", err)
	}
	row := got.Accounts[0].Mailboxes[0]
	if row.Role != roleAll || !strings.Contains(row.Error, "Show in IMAP") {
		t.Fatalf("row = %+v", row)
	}
}

func TestQuotaFlagsAnImplausibleUsedFigure(t *testing.T) {
	server := gmailLike()
	server.boxes["[Gmail]/All Mail"] = []string{fakeMessage(20<<20, "01-Mar-2020", "a@example.test", "", 0)}
	server.quota = []string{`QUOTAROOT "INBOX" ""`, `QUOTA "" (STORAGE 0 5368709120)`}
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	var out bytes.Buffer
	if err := app.mailQuota(&out, quotaOptions{}); err != nil {
		t.Fatal(err)
	}
	// The limit is past 32 bits, which large plans are.
	for _, want := range []string{"of 5120.00 GiB used", "do not rely on it"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
}

func TestQuotaBreakdownSurvivesAMalformedMessage(t *testing.T) {
	server := gmailLike()
	bad, _, _ := strings.Cut(fakeMessage(5000, "05-Mar-2021", "odd@example.test", "", 0), " BODYSTRUCTURE ")
	all := server.boxes["[Gmail]/All Mail"]
	server.boxes["[Gmail]/All Mail"] = []string{all[0], bad + ` BODYSTRUCTURE ("TEXT" "PLAIN")`, all[1], all[2]}
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	got, err := runQuota(t, app, quotaOptions{Breakdown: true})
	if err != nil {
		t.Fatal(err)
	}
	b := got.Accounts[0].Breakdown
	if b.Messages != 5 || b.Unparsed != 1 || b.WithAttachments.Messages != 1 {
		t.Fatalf("breakdown = %+v", b)
	}
	// The odd message keeps its sender and size.
	found := false
	for _, s := range b.Senders {
		found = found || (s.Name == "odd@example.test" && s.Bytes == 5000)
	}
	if !found {
		t.Fatalf("senders = %+v", b.Senders)
	}
}

func TestQuotaAccountFilter(t *testing.T) {
	server := gmailLike()
	port := server.start(t)
	app := quotaProfile(t, map[string]int{"first@example.test": port, "second@example.test": port})
	got, err := runQuota(t, app, quotaOptions{Account: "SECOND@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Accounts) != 1 || got.Accounts[0].Account != "second@example.test" {
		t.Fatalf("accounts = %+v", got.Accounts)
	}
	_, err = runQuota(t, app, quotaOptions{Account: "nobody@example.test"})
	if err == nil || !strings.Contains(err.Error(), "configured: first@example.test, second@example.test") {
		t.Fatalf("err = %v", err)
	}
}

func TestQuotaTextOutput(t *testing.T) {
	server := gmailLike()
	app := quotaProfile(t, map[string]int{"first@example.test": server.start(t)})
	var out bytes.Buffer
	if err := app.mailQuota(&out, quotaOptions{Breakdown: true}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(75.0%)", "[[Gmail]/All Mail]", "Drive and Photos", "by sender:", "files: scan.pdf"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
}
