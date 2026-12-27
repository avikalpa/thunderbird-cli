package main

// `tb mail quota` answers two questions before a mailbox starts refusing mail:
// how full is it, and what is taking the space.
//
// Everything here is read-only. Mailboxes are opened with EXAMINE, never
// SELECT, and only LIST, GETQUOTAROOT and FETCH of metadata items are sent, so
// no message is deleted, moved or marked.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/responses"
	"golang.org/x/net/html/charset"
)

const (
	exitCodeQuotaPartial = 3
	quotaCommandTimeout  = 15 * time.Minute
	quotaFetchBatch      = 1000
	// quotaDisagreement allows for rounding and for mail that arrives or
	// leaves between the quota reading and the sizing.
	quotaDisagreement = 10 << 20
)

var (
	errQuotaPartial = errors.New("some figures could not be read; see the problems listed above")
	errQuotaFailed  = errors.New("at least one account could not be read; see the errors above")
)

const (
	roleAll    = "All Mail"
	roleTrash  = "Trash"
	roleSpam   = "Spam"
	roleEvery  = "all folders"
	attrAll    = `\All`
	attrTrash  = `\Trash`
	attrJunk   = `\Junk`
	attrNoSel  = `\Noselect`
	attrAbsent = `\NonExistent`
)

type quotaOptions struct {
	Profile   string
	Account   string
	JSON      bool
	Breakdown bool
	Top       int
	// Progress is told how far a breakdown has got; nil is silent.
	Progress io.Writer
}

type quotaReport struct {
	Account string `json:"account"`
	Server  string `json:"server"`
	// Error is set when nothing about the account could be read.
	Error        string          `json:"error,omitempty"`
	Quota        *quotaUse       `json:"quota,omitempty"`
	QuotaNote    string          `json:"quota_note,omitempty"`
	Mailboxes    []quotaMailbox  `json:"mailboxes,omitempty"`
	OutsideBytes *int64          `json:"quota_outside_these_mailboxes_bytes,omitempty"`
	OutsideNote  string          `json:"outside_note,omitempty"`
	Problems     []string        `json:"problems,omitempty"`
	Breakdown    *quotaBreakdown `json:"breakdown,omitempty"`
}

type quotaUse struct {
	UsedBytes  int64   `json:"used_bytes"`
	LimitBytes int64   `json:"limit_bytes"`
	Percent    float64 `json:"percent"`
}

type quotaMailbox struct {
	Role     string   `json:"role"`
	Names    []string `json:"names,omitempty"`
	Messages int      `json:"messages"`
	Bytes    int64    `json:"bytes"`
	Error    string   `json:"error,omitempty"`
}

type quotaGroup struct {
	Name     string `json:"name"`
	Messages int    `json:"messages"`
	Bytes    int64  `json:"bytes"`
}

type quotaMessage struct {
	Mailbox     string   `json:"mailbox"`
	Date        string   `json:"date"`
	From        string   `json:"from"`
	Subject     string   `json:"subject"`
	Bytes       int64    `json:"bytes"`
	Attachments []string `json:"attachments,omitempty"`
}

type quotaBreakdown struct {
	Messages        int            `json:"messages"`
	Bytes           int64          `json:"bytes"`
	Folders         []quotaGroup   `json:"folders"`
	Senders         []quotaGroup   `json:"senders"`
	Years           []quotaGroup   `json:"years"`
	Sizes           []quotaGroup   `json:"larger_than"`
	WithAttachments quotaGroup     `json:"with_attachments"`
	AttachmentTypes []quotaGroup   `json:"attachment_types"`
	Unparsed        int            `json:"messages_with_unreadable_structure,omitempty"`
	Largest         []quotaMessage `json:"largest_messages"`
}

// quotaMeta is the per-message metadata the breakdown is computed from.
type quotaMeta struct {
	Mailbox     string
	When        time.Time
	From        string
	Subject     string
	Bytes       int64
	Attachments []quotaPart
	// Unparsed marks a message whose structure could not be read, so any
	// attachments it has are missing from the attachment figures.
	Unparsed bool
}

type quotaPart struct {
	Name  string
	Type  string
	Bytes int64
}

// mailQuota reports every IMAP account of the profile, or the one named. It
// returns errQuotaFailed when an account could not be read at all and
// errQuotaPartial when a figure is missing; the report is printed either way.
func (a *App) mailQuota(out io.Writer, opts quotaOptions) error {
	profile, err := a.resolveProfile(opts.Profile)
	if err != nil {
		return err
	}
	accounts, err := quotaAccounts(profile, opts.Account)
	if err != nil {
		return err
	}
	if opts.Top <= 0 {
		opts.Top = 10
	}
	if imap.CharsetReader == nil {
		imap.CharsetReader = charset.NewReaderLabel
	}

	var reports []quotaReport
	var failed, partial bool
	for i, account := range accounts {
		// Sizing and above all the breakdown can outlast the caller's patience,
		// so figures are written as they are known. The JSON document comes
		// only at the end; ahead of a breakdown they go to Progress instead.
		var early io.Writer
		switch {
		case !opts.JSON:
			early = out
			if i > 0 {
				fmt.Fprintln(out)
			}
		case opts.Breakdown:
			early = opts.Progress
		}
		if early == nil {
			early = io.Discard
		}
		report := readQuota(account, opts, early)
		failed = failed || report.Error != ""
		partial = partial || len(report.Problems) > 0
		reports = append(reports, report)
		if !opts.JSON {
			printQuotaRest(out, report)
		}
	}
	if opts.JSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"accounts": reports}); err != nil {
			return err
		}
	}
	switch {
	case failed:
		return errQuotaFailed
	case partial:
		return errQuotaPartial
	}
	return nil
}

// quotaAccounts lists the profile's IMAP accounts. Unlike resolveSendAccount it
// needs no outgoing server: reading an account must work even when sending
// from it was never set up.
func quotaAccounts(profile Profile, want string) ([]sendAccountConfig, error) {
	prefs, err := parsePrefs(filepath.Join(profile.AbsolutePath, "prefs.js"))
	if err != nil {
		return nil, fmt.Errorf("read prefs: %w", err)
	}
	want = strings.ToLower(strings.TrimSpace(want))
	var out []sendAccountConfig
	var known []string
	for _, accID := range splitCSV(prefs["mail.accountmanager.accounts"]) {
		serverID := prefs[fmt.Sprintf("mail.account.%s.server", accID)]
		if serverID == "" || !strings.EqualFold(prefs[fmt.Sprintf("mail.server.%s.type", serverID)], "imap") {
			continue
		}
		incoming := buildServerConfig(prefs, "mail.server", serverID)
		if incoming.Hostname == "" {
			continue
		}
		if incoming.Port == 0 {
			incoming.Port = defaultPort(incoming.Hostname, true)
		}

		var emails []string
		var smtpID string
		for _, id := range splitCSV(prefs[fmt.Sprintf("mail.account.%s.identities", accID)]) {
			if email := strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.useremail", id)]); email != "" {
				emails = append(emails, email)
			}
			if smtpID == "" {
				smtpID = strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.smtpServer", id)])
			}
		}
		label := incoming.Username
		if len(emails) > 0 {
			label = emails[0]
		}
		known = append(known, label)
		if want != "" && !containsFold(append(emails, incoming.Username), want) {
			continue
		}

		// The OAuth helpers read the login name, issuer and scope from the
		// outgoing side, so describe the incoming server there, borrowing the
		// SMTP server's OAuth settings only where IMAP records none.
		auth := serverConfig{Username: incoming.Username, Issuer: incoming.Issuer, Scope: incoming.Scope}
		if auth.Issuer == "" && smtpID != "" {
			smtp := buildServerConfig(prefs, "mail.smtpserver", smtpID)
			auth.Issuer, auth.Scope = smtp.Issuer, smtp.Scope
		}
		out = append(out, sendAccountConfig{
			Profile:  profile,
			Identity: identityConfig{Email: label},
			Incoming: incoming,
			Outgoing: auth,
		})
	}
	if len(out) == 0 {
		if want != "" {
			return nil, fmt.Errorf("no IMAP account matches %q; configured: %s", want, strings.Join(known, ", "))
		}
		return nil, fmt.Errorf("no IMAP accounts configured in this profile")
	}
	return out, nil
}

func containsFold(list []string, want string) bool {
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), want) {
			return true
		}
	}
	return false
}

// readQuota writes the account line, the quota and each mailbox size to early
// as soon as each is known; printQuotaRest writes what remains.
func readQuota(account sendAccountConfig, opts quotaOptions, early io.Writer) quotaReport {
	report := quotaReport{
		Account: account.Identity.Email,
		Server:  fmt.Sprintf("%s:%d", account.Incoming.Hostname, account.Incoming.Port),
	}
	printQuotaAccount(early, report)
	progress := func(format string, args ...any) {
		if opts.Breakdown && opts.Progress != nil {
			fmt.Fprintf(opts.Progress, "%s: %s\n", report.Account, fmt.Sprintf(format, args...))
		}
	}
	c, cleanup, err := openAccountIMAP(account)
	if err != nil {
		if strings.HasPrefix(err.Error(), "connect IMAP") {
			report.Error = fmt.Sprintf("cannot connect: %v", err)
		} else {
			report.Error = fmt.Sprintf("sign-in failed: %v (open the mail client on this profile and sign in to this account again)", err)
		}
		return report
	}
	defer cleanup()
	c.Timeout = quotaCommandTimeout

	caps, err := c.Capability()
	if err != nil {
		report.Error = fmt.Sprintf("read server capabilities: %v", err)
		return report
	}
	// Gmail identifies itself with its own extension. Its labels appear as
	// folders, so adding folders up would count one message several times.
	gmail := caps["X-GM-EXT-1"]

	if !caps["QUOTA"] {
		report.QuotaNote = "the server does not report a quota (no IMAP QUOTA extension)"
	} else if use, err := getStorageQuota(c); err != nil {
		report.Problems = append(report.Problems, fmt.Sprintf("quota: %v", err))
	} else if use == nil {
		report.QuotaNote = "the server reports no storage limit for this account"
	} else {
		report.Quota = use
	}
	printQuotaFigure(early, report)

	boxes, err := listIMAPMailboxes(c)
	if err != nil {
		report.Problems = append(report.Problems, fmt.Sprintf("list mailboxes: %v", err))
		return report
	}

	var counted []string
	complete := true
	for _, group := range quotaGroups(boxes, gmail) {
		row := quotaMailbox{Role: group.role, Names: group.names}
		if len(group.names) == 0 {
			row.Error = group.missing
		}
		for i, name := range group.names {
			messages, bytes, err := mailboxSize(c, name)
			if err != nil {
				row.Error = fmt.Sprintf("cannot read %q: %v", name, err)
				break
			}
			row.Messages += messages
			row.Bytes += bytes
			if len(group.names) > 1 {
				progress("sized %q (%d messages), folder %d of %d", quotaText(name), messages, i+1, len(group.names))
			}
		}
		if row.Error != "" {
			complete = false
			report.Problems = append(report.Problems, fmt.Sprintf("%s: %s", row.Role, row.Error))
		} else {
			counted = append(counted, group.names...)
		}
		report.Mailboxes = append(report.Mailboxes, row)
		printQuotaRow(early, row)
	}

	if report.Quota != nil && complete {
		var sum int64
		for _, row := range report.Mailboxes {
			sum += row.Bytes
		}
		rest := report.Quota.UsedBytes - sum
		// Some plans report far less than the mail actually held. Say so
		// instead of presenting the figure as the room that is left.
		if rest < -quotaDisagreement {
			report.QuotaNote = "the server's used figure is smaller than the mail counted here; do not rely on it"
		}
		if rest > 0 {
			report.OutsideBytes = &rest
			if gmail {
				report.OutsideNote = "Google counts Drive and Photos against the same quota"
			}
		}
	}

	if opts.Breakdown {
		var metas []quotaMeta
		for i, name := range counted {
			got, err := mailboxMeta(c, name, func(read, total uint32) {
				progress("breakdown of %q: %d of %d messages", quotaText(name), read, total)
			})
			if err != nil {
				report.Problems = append(report.Problems, fmt.Sprintf("breakdown of %q: %v", name, err))
				break
			}
			metas = append(metas, got...)
			progress("breakdown of %q done, folder %d of %d", quotaText(name), i+1, len(counted))
		}
		report.Breakdown = summarizeQuota(metas, opts.Top)
	}
	return report
}

// getStorageQuota asks for the quota that covers INBOX. STORAGE is counted in
// units of 1024 octets (RFC 2087). A nil result means no storage limit is set.
func getStorageQuota(c *client.Client) (*quotaUse, error) {
	var use *quotaUse
	var parseErr error
	handler := responses.HandlerFunc(func(resp imap.Resp) error {
		name, fields, ok := imap.ParseNamedResp(resp)
		if !ok || (name != "QUOTA" && name != "QUOTAROOT") {
			return responses.ErrUnhandled
		}
		if name != "QUOTA" || len(fields) < 2 {
			return nil
		}
		list, ok := fields[1].([]interface{})
		if !ok {
			parseErr = fmt.Errorf("unreadable QUOTA response")
			return nil
		}
		for i := 0; i+2 < len(list); i += 3 {
			if !strings.EqualFold(fmt.Sprint(list[i]), "STORAGE") {
				continue
			}
			used, errUsed := strconv.ParseInt(fmt.Sprint(list[i+1]), 10, 64)
			limit, errLimit := strconv.ParseInt(fmt.Sprint(list[i+2]), 10, 64)
			if errUsed != nil || errLimit != nil {
				parseErr = fmt.Errorf("unreadable STORAGE figures")
				return nil
			}
			next := &quotaUse{UsedBytes: used * 1024, LimitBytes: limit * 1024}
			if limit > 0 {
				next.Percent = float64(used) / float64(limit) * 100
			}
			// With several quota roots, the fullest one is what bites first.
			if use == nil || next.Percent > use.Percent {
				use = next
			}
		}
		return nil
	})
	status, err := c.Execute(&imap.Command{Name: "GETQUOTAROOT", Arguments: []interface{}{"INBOX"}}, handler)
	if err != nil {
		return nil, err
	}
	if err := status.Err(); err != nil {
		return nil, err
	}
	return use, parseErr
}

func listIMAPMailboxes(c *client.Client) ([]*imap.MailboxInfo, error) {
	ch := make(chan *imap.MailboxInfo, 32)
	done := make(chan error, 1)
	go func() { done <- c.List("", "*", ch) }()
	var boxes []*imap.MailboxInfo
	for box := range ch {
		boxes = append(boxes, box)
	}
	return boxes, <-done
}

type quotaFolderGroup struct {
	role    string
	names   []string
	missing string
}

// quotaGroups decides which mailboxes to size. With an All Mail mailbox (Gmail)
// the report is All Mail, Trash and Spam, which do not overlap. Without one,
// every folder is counted once: Trash, Spam, and the rest together.
func quotaGroups(boxes []*imap.MailboxInfo, gmail bool) []quotaFolderGroup {
	var selectable []*imap.MailboxInfo
	for _, box := range boxes {
		if !hasAttr(box, attrNoSel) && !hasAttr(box, attrAbsent) {
			selectable = append(selectable, box)
		}
	}
	var seen []string
	for _, box := range selectable {
		seen = append(seen, box.Name)
	}
	sort.Strings(seen)
	missing := func(role string) string {
		return fmt.Sprintf("no %s mailbox on this server; it has: %s", role, strings.Join(seen, ", "))
	}

	taken := map[string]bool{}
	pick := func(attr string, fallbacks ...string) []string {
		var names []string
		for _, box := range selectable {
			if hasAttr(box, attr) {
				names = append(names, box.Name)
			}
		}
		if len(names) == 0 {
			for _, box := range selectable {
				if matchesFolderName(box, fallbacks) {
					names = append(names, box.Name)
				}
			}
		}
		for _, name := range names {
			taken[name] = true
		}
		return names
	}
	trash := pick(attrTrash, "Trash", "Bin", "Deleted Items", "Deleted Messages")
	spam := pick(attrJunk, "Spam", "Junk", "Junk Email", "Junk E-mail", "Junk Mail", "Bulk", "Bulk Mail")
	all := pick(attrAll)

	first := quotaFolderGroup{role: roleAll, names: all, missing: missing(roleAll)}
	if gmail {
		if len(all) == 0 {
			first.missing += " (Gmail hides it when \"Show in IMAP\" is off for All Mail)"
		}
	} else if len(all) == 0 {
		first = quotaFolderGroup{role: roleEvery, missing: "no other folders"}
		for _, box := range selectable {
			if !taken[box.Name] {
				first.names = append(first.names, box.Name)
			}
		}
	}
	return []quotaFolderGroup{
		first,
		{role: roleTrash, names: trash, missing: missing(roleTrash)},
		{role: roleSpam, names: spam, missing: missing(roleSpam)},
	}
}

func hasAttr(box *imap.MailboxInfo, attr string) bool {
	return containsFold(box.Attributes, attr)
}

// matchesFolderName accepts a conventional name at the top level or directly
// under INBOX, so that a user's own "Projects/Trash" is not taken for the bin.
func matchesFolderName(box *imap.MailboxInfo, names []string) bool {
	name := box.Name
	if d := box.Delimiter; d != "" {
		parts := strings.Split(name, d)
		if len(parts) == 2 && (strings.EqualFold(parts[0], "INBOX") || parts[0] == "[Gmail]") {
			name = parts[1]
		}
	}
	return containsFold(names, name)
}

// examine opens a mailbox read-only and returns its message count.
func examine(c *client.Client, name string) (uint32, error) {
	status, err := c.Select(name, true)
	if err != nil {
		return 0, err
	}
	return status.Messages, nil
}

// fetchRange runs one FETCH over a range of sequence numbers.
func fetchRange(c *client.Client, from, to uint32, items []imap.FetchItem, each func(*imap.Message)) error {
	set := new(imap.SeqSet)
	set.AddRange(from, to)
	if err := fetchSet(c, set, items, each); err != nil {
		return fmt.Errorf("fetch messages %d-%d: %w", from, to, err)
	}
	return nil
}

// fetchSet runs one FETCH over a set of sequence numbers.
func fetchSet(c *client.Client, set *imap.SeqSet, items []imap.FetchItem, each func(*imap.Message)) error {
	ch := make(chan *imap.Message, 100)
	done := make(chan error, 1)
	go func() { done <- c.Fetch(set, items, ch) }()
	for msg := range ch {
		each(msg)
	}
	return <-done
}

// fetchBatched runs FETCH over the whole mailbox in bounded ranges.
func fetchBatched(total uint32, fetch func(from, to uint32) error) error {
	for from := uint32(1); from <= total; from += quotaFetchBatch {
		if err := fetch(from, min(from+quotaFetchBatch-1, total)); err != nil {
			return err
		}
	}
	return nil
}

// fetchAroundBadMessages reads a range, and when the reply cannot be parsed
// narrows it down to the message responsible. Old and malformed mail carries
// MIME structures the IMAP library rejects, and one of them must not cost the
// whole report: that message is read again with less asked of it.
func fetchAroundBadMessages(c *client.Client, from, to uint32, each func(*imap.Message)) error {
	full := []imap.FetchItem{imap.FetchEnvelope, imap.FetchInternalDate, imap.FetchRFC822Size, imap.FetchBodyStructure}
	err := fetchRange(c, from, to, full, each)
	if err == nil || c.State() != imap.SelectedState {
		return err
	}
	if from < to {
		mid := from + (to-from)/2
		if err := fetchAroundBadMessages(c, from, mid, each); err != nil {
			return err
		}
		return fetchAroundBadMessages(c, mid+1, to, each)
	}
	if fetchRange(c, from, to, full[:3], each) == nil {
		return nil
	}
	return fetchRange(c, from, to, full[1:3], each)
}

func mailboxSize(c *client.Client, name string) (int, int64, error) {
	total, err := examine(c, name)
	if err != nil {
		return 0, 0, err
	}
	// A server may send unsolicited FETCH updates; key by sequence number so
	// that they are not counted again.
	sizes := map[uint32]int64{}
	keep := func(m *imap.Message) {
		if _, ok := m.Items[imap.FetchRFC822Size]; ok {
			sizes[m.SeqNum] = int64(m.Size)
		}
	}
	err = fetchBatched(total, func(from, to uint32) error {
		return fetchRange(c, from, to, []imap.FetchItem{imap.FetchRFC822Size}, keep)
	})
	if err != nil {
		return 0, 0, err
	}
	var bytes int64
	for _, size := range sizes {
		bytes += size
	}
	if uint32(len(sizes)) < total {
		return len(sizes), bytes, fmt.Errorf("the server returned sizes for %d of %d messages", len(sizes), total)
	}
	return len(sizes), bytes, nil
}

// mailboxMeta reads what the breakdown needs from one mailbox, calling batch
// after each part of a mailbox too large to read at once.
func mailboxMeta(c *client.Client, name string, batch func(read, total uint32)) ([]quotaMeta, error) {
	total, err := examine(c, name)
	if err != nil {
		return nil, err
	}
	bySeq := map[uint32]quotaMeta{}
	keep := func(m *imap.Message) {
		// Skip unsolicited updates, which carry no size.
		if _, ok := m.Items[imap.FetchRFC822Size]; !ok {
			return
		}
		meta := quotaMeta{Mailbox: name, When: m.InternalDate, Bytes: int64(m.Size), Unparsed: m.BodyStructure == nil}
		if m.Envelope != nil {
			meta.Subject = m.Envelope.Subject
			if len(m.Envelope.From) > 0 && m.Envelope.From[0] != nil {
				from := m.Envelope.From[0]
				meta.From = strings.ToLower(from.MailboxName + "@" + from.HostName)
			}
		}
		if m.BodyStructure != nil {
			meta.Attachments = attachmentParts(m.BodyStructure)
		}
		bySeq[m.SeqNum] = meta
	}
	err = fetchBatched(total, func(from, to uint32) error {
		err := fetchAroundBadMessages(c, from, to, keep)
		if err == nil && total > quotaFetchBatch {
			batch(to, total)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]quotaMeta, 0, len(bySeq))
	for _, meta := range bySeq {
		out = append(out, meta)
	}
	return out, nil
}

// attachmentParts lists the leaf parts that carry a file: anything named or
// marked as an attachment, and any non-text part. Sizes are as stored, that is,
// still transfer-encoded, which is what counts against the quota.
func attachmentParts(root *imap.BodyStructure) []quotaPart {
	var out []quotaPart
	root.Walk(func(_ []int, part *imap.BodyStructure) bool {
		if strings.EqualFold(part.MIMEType, "multipart") {
			return true
		}
		name, err := part.Filename()
		if err != nil {
			name = part.DispositionParams["filename"]
		}
		if name == "" && !strings.EqualFold(part.Disposition, "attachment") &&
			(part.MIMEType == "" || strings.EqualFold(part.MIMEType, "text")) {
			return true
		}
		kind := strings.ToLower(filepath.Ext(name))
		if kind == "" || len(kind) > 8 {
			kind = strings.ToLower(part.MIMEType + "/" + part.MIMESubType)
		}
		out = append(out, quotaPart{Name: name, Type: kind, Bytes: int64(part.Size)})
		return true
	})
	return out
}

func summarizeQuota(metas []quotaMeta, top int) *quotaBreakdown {
	b := &quotaBreakdown{WithAttachments: quotaGroup{Name: "with attachments"}}
	folders, senders, years, kinds := map[string]*quotaGroup{}, map[string]*quotaGroup{}, map[string]*quotaGroup{}, map[string]*quotaGroup{}
	add := func(groups map[string]*quotaGroup, name string, bytes int64) {
		g := groups[name]
		if g == nil {
			g = &quotaGroup{Name: name}
			groups[name] = g
		}
		g.Messages++
		g.Bytes += bytes
	}
	thresholds := []int64{10, 5, 2, 1}
	for _, mib := range thresholds {
		b.Sizes = append(b.Sizes, quotaGroup{Name: fmt.Sprintf("%d MiB", mib)})
	}
	for _, m := range metas {
		b.Messages++
		b.Bytes += m.Bytes
		from, year := m.From, "unknown"
		if from == "" {
			from = "(no sender)"
		}
		if !m.When.IsZero() {
			year = strconv.Itoa(m.When.Year())
		}
		if m.Unparsed {
			b.Unparsed++
		}
		add(folders, m.Mailbox, m.Bytes)
		add(senders, from, m.Bytes)
		add(years, year, m.Bytes)
		for i, mib := range thresholds {
			if m.Bytes > mib<<20 {
				b.Sizes[i].Messages++
				b.Sizes[i].Bytes += m.Bytes
			}
		}
		if len(m.Attachments) > 0 {
			b.WithAttachments.Messages++
			b.WithAttachments.Bytes += m.Bytes
		}
		// For attachment types the count is of files, not messages.
		for _, part := range m.Attachments {
			add(kinds, part.Type, part.Bytes)
		}
	}
	b.Folders = topGroups(folders, top)
	b.Senders = topGroups(senders, top)
	b.AttachmentTypes = topGroups(kinds, top)
	b.Years = topGroups(years, 0)
	sort.Slice(b.Years, func(i, j int) bool { return b.Years[i].Name < b.Years[j].Name })

	sort.Slice(metas, func(i, j int) bool { return metas[i].Bytes > metas[j].Bytes })
	for i := 0; i < len(metas) && i < top; i++ {
		m := metas[i]
		msg := quotaMessage{Mailbox: m.Mailbox, From: m.From, Subject: m.Subject, Bytes: m.Bytes}
		if !m.When.IsZero() {
			msg.Date = m.When.Format("2006-01-02")
		}
		for _, part := range m.Attachments {
			if part.Name != "" {
				msg.Attachments = append(msg.Attachments, part.Name)
			}
		}
		b.Largest = append(b.Largest, msg)
	}
	return b
}

// topGroups returns the largest groups by bytes; top <= 0 returns all of them.
func topGroups(groups map[string]*quotaGroup, top int) []quotaGroup {
	out := make([]quotaGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bytes != out[j].Bytes {
			return out[i].Bytes > out[j].Bytes
		}
		return out[i].Name < out[j].Name
	})
	if top > 0 && len(out) > top {
		out = out[:top]
	}
	return out
}

func formatQuotaBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// quotaText keeps text taken from a message on one line and free of terminal
// control sequences.
func quotaText(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return ' '
		}
		return r
	}, cleanUTF8(s))), " ")
}

func printQuotaAccount(out io.Writer, r quotaReport) {
	fmt.Fprintf(out, "%s  (%s)\n", r.Account, r.Server)
}

func printQuotaFigure(out io.Writer, r quotaReport) {
	if q := r.Quota; q != nil {
		fmt.Fprintf(out, "  quota: %s of %s used (%.1f%%), %s free\n",
			formatQuotaBytes(q.UsedBytes), formatQuotaBytes(q.LimitBytes), q.Percent, formatQuotaBytes(max(q.LimitBytes-q.UsedBytes, 0)))
	}
	if r.QuotaNote != "" {
		fmt.Fprintf(out, "  quota: %s\n", r.QuotaNote)
	}
}

func printQuotaRow(out io.Writer, row quotaMailbox) {
	if row.Error != "" {
		fmt.Fprintf(out, "  %-12s ERROR: %s\n", row.Role, quotaText(row.Error))
		return
	}
	names := strings.Join(row.Names, ", ")
	if len(row.Names) > 3 {
		names = fmt.Sprintf("%d folders", len(row.Names))
	}
	fmt.Fprintf(out, "  %-12s %7d messages  %10s  [%s]\n", row.Role, row.Messages, formatQuotaBytes(row.Bytes), quotaText(names))
}

// printQuotaRest writes what readQuota could only know at the end.
func printQuotaRest(out io.Writer, r quotaReport) {
	if r.Error != "" {
		fmt.Fprintf(out, "  ERROR: %s\n", quotaText(r.Error))
		return
	}
	// A note on a quota already printed comes from comparing it with the sizes.
	if r.Quota != nil && r.QuotaNote != "" {
		fmt.Fprintf(out, "  quota: %s\n", r.QuotaNote)
	}
	if r.OutsideBytes != nil {
		note := ""
		if r.OutsideNote != "" {
			note = " (" + r.OutsideNote + ")"
		}
		fmt.Fprintf(out, "  quota used outside these mailboxes: %s%s\n", formatQuotaBytes(*r.OutsideBytes), note)
	}
	for _, p := range r.Problems {
		fmt.Fprintf(out, "  problem: %s\n", quotaText(p))
	}
	if b := r.Breakdown; b != nil {
		printQuotaBreakdown(out, b)
	}
}

func printQuotaBreakdown(out io.Writer, b *quotaBreakdown) {
	fmt.Fprintf(out, "  breakdown of %d messages, %s\n", b.Messages, formatQuotaBytes(b.Bytes))
	section := func(title, unit string, groups []quotaGroup) {
		if len(groups) == 0 {
			return
		}
		fmt.Fprintf(out, "  %s:\n", title)
		for _, g := range groups {
			fmt.Fprintf(out, "    %10s  %7d %s  %s\n", formatQuotaBytes(g.Bytes), g.Messages, unit, quotaText(g.Name))
		}
	}
	section("by folder", "messages", b.Folders)
	section("by sender", "messages", b.Senders)
	section("by year received", "messages", b.Years)
	section("messages larger than", "messages", b.Sizes)
	section("attachments", "messages", []quotaGroup{b.WithAttachments})
	section("attachment types", "files", b.AttachmentTypes)
	if b.Unparsed > 0 {
		fmt.Fprintf(out, "  attachments of %d messages could not be read; they are counted everywhere else\n", b.Unparsed)
	}
	if len(b.Largest) > 0 {
		fmt.Fprintln(out, "  largest messages:")
		for _, m := range b.Largest {
			fmt.Fprintf(out, "    %10s  %s  %s  %s\n", formatQuotaBytes(m.Bytes), m.Date, quotaText(m.From), quotaText(m.Subject))
			if len(m.Attachments) > 0 {
				fmt.Fprintf(out, "                files: %s\n", quotaText(strings.Join(m.Attachments, ", ")))
			}
		}
	}
}
