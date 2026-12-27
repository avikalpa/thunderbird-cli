package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Recovery of mail that lost its "From " separator lines.
//
// The messages are complete and on disk, but with nothing to say where one ends
// and the next begins no client or search can read them. Putting the lines back
// is a small edit to the only copy of that mail, so it is made like this:
//
//   - only the stretch before the first real separator is touched;
//   - a message is taken to start only where the line above cannot be mistaken
//     for part of its headers;
//   - the edit is a list of insertions (a separator before each message, a ">"
//     before each line that starts "From ") and nothing is removed or rewritten;
//   - the folder and its index are copied aside first;
//   - the new file replaces the old one only after removing the insertions from
//     it gives back the old bytes, and the mbox reader sees the planned messages;
//   - anything that leaves a message boundary in doubt is a refusal.

// maxUnseparatedBytes bounds the stretch held in memory. The rest of the folder
// is streamed, so the folder itself may be any size.
var maxUnseparatedBytes = 512 << 20

const (
	recoverNothing     = "nothing_to_recover"
	recoverRecoverable = "recoverable"
	recoverUnprovable  = "cannot_prove"
	recoverDone        = "recovered"
)

// Seams for tests: a damaged write and a folder that changes under the verb.
var (
	recoverAfterWriteFn = func(tmp string) error { return nil }
	recoverBeforeSwapFn = func(folder string) error { return nil }
)

var errNothingChanged = errors.New("nothing was changed")

type recoverRequest struct {
	Profile   string
	Folder    string
	BackupDir string
	Apply     bool
	JSON      bool
}

type recoveredMessage struct {
	Number       int    `json:"number"`
	Offset       int    `json:"offset"`
	Bytes        int    `json:"bytes"`
	Date         string `json:"date"`
	From         string `json:"from"`
	Subject      string `json:"subject"`
	MessageID    string `json:"message_id,omitempty"`
	EscapedLines int    `json:"escaped_lines,omitempty"`
	when         time.Time
}

// keptBlock is a header block that was read as part of a message's body, not as
// the start of another one: a pasted or attached message.
type keptBlock struct {
	Offset  int    `json:"offset"`
	Subject string `json:"subject"`
}

type recoverReport struct {
	Profile          string             `json:"profile"`
	Folder           string             `json:"folder"`
	Path             string             `json:"path"`
	State            string             `json:"state"`
	FileBytes        int64              `json:"file_bytes"`
	UnseparatedBytes int                `json:"unseparated_bytes"`
	FragmentBytes    int                `json:"unrecoverable_fragment_bytes"`
	MessageIDLines   int                `json:"message_id_lines"`
	EscapedLines     int                `json:"escaped_lines"`
	Messages         []recoveredMessage `json:"messages"`
	KeptInside       []keptBlock        `json:"header_blocks_kept_inside_a_message,omitempty"`
	Problems         []string           `json:"problems,omitempty"`
	Blockers         []string           `json:"apply_blocked_by,omitempty"`
	Backup           string             `json:"backup,omitempty"`
	Notes            []string           `json:"notes,omitempty"`
	Next             string             `json:"next,omitempty"`
}

// insertion is bytes added before the byte at Offset of the original file.
type insertion struct {
	Offset int
	Text   []byte
}

type recoveryPlan struct {
	stretch    []byte
	eol        string
	messages   []recoveredMessage
	kept       []keptBlock
	problems   []string
	fragment   int
	insertions []insertion
}

var (
	headerLineRe = regexp.MustCompile(`^([\x21-\x39\x3b-\x7e]+):`)
	// separatorRe is the shape mail programs write: "From <sender> <asctime>".
	separatorRe = regexp.MustCompile(`^From .*\b\d{1,2}:\d{2}(:\d{2})?\b.*\b\d{4}\s*$`)
	// quoteIntroRe matches the lines that announce a copy of another message.
	quoteIntroRe = regexp.MustCompile(`(?i)^(-{3,}|={3,}|_{3,})|forwarded message|original message|copy of the message|below this line`)
	// headerTalkRe matches a letter that is talking about mail headers, and so
	// may well be about to show one.
	headerTalkRe = regexp.MustCompile(`(?i)\bheaders?\b|return-path|delivered-to|received:|received line|envelope|message source`)
)

// Two servers' clocks may disagree a little, and a message may wait at one for a
// while.
const (
	hopClockSkew = 5 * time.Minute
	hopLongest   = 24 * time.Hour
)

// introLines is how far above a header block to look for words that say the
// lines below were copied.
const introLines = 5

// traceHeaders are written by delivery or by the mail client, never typed or
// pasted as part of a letter.
var traceHeaders = map[string]bool{
	"return-path": true, "received": true, "delivered-to": true,
	"x-mozilla-status": true, "x-uidl": true, "x-apparently-to": true,
}

// opensMessage reports whether a header block starting with this name can be
// taken to start there even with text directly above it. A client writes these
// at the top of what it saves, with no blank line owed to the message before;
// drafts and sent copies start at Message-ID. The block still has to pass as a
// whole message.
func opensMessage(name string) bool { return traceHeaders[name] || name == "message-id" }

// startsMessage reports whether a header block that follows other text can be
// taken to begin at this name. Letters end in lines such as "Subject: update" or
// "Date: Tuesday" often enough, and one directly above the next message's headers
// reads as their first line. So the first line has to be one that programs write
// and people do not.
func startsMessage(name string) bool {
	switch name {
	case "mime-version", "x-account-key", "x-identity-key":
		return true
	}
	return opensMessage(name)
}

// receivedAt is the time a "Received" line closes with.
func receivedAt(value string) (time.Time, bool) {
	at := strings.LastIndexByte(value, ';')
	if at < 0 {
		return time.Time{}, false
	}
	return parseDateFlexible(strings.TrimSpace(value[at+1:]))
}

// deliveryHops reports whether the block's first n lines, and the one after them,
// are one delivery stack: "Received" lines, each written after the one below it
// and soon after. A line copied into a letter has no such tie to what follows.
func (r headerRun) deliveryHops(n int) bool {
	if n >= len(r.order) || n >= len(r.received) {
		return false
	}
	for k := 0; k <= n; k++ {
		if r.order[k] != "received" {
			return false
		}
	}
	for k := 0; k < n; k++ {
		later, ok := receivedAt(r.received[k])
		earlier, ok2 := receivedAt(r.received[k+1])
		if d := later.Sub(earlier); !ok || !ok2 || d < -hopClockSkew || d > hopLongest {
			return false
		}
	}
	return true
}

// stamped reports whether the block's first line is one a delivery wrote. Of the
// names that start a message, "Received" is the one a letter may well end in; a
// real one closes with a semicolon and the time.
func (r headerRun) stamped() bool {
	if r.first != "received" {
		return true
	}
	_, ok := receivedAt(r.values["received"])
	return ok
}

// onceHeaders appear at most once in a message. Two that differ in one block mean
// the block holds lines from more than one place.
var onceHeaders = map[string]bool{
	"return-path": true, "message-id": true, "date": true, "from": true, "sender": true, "reply-to": true,
	"to": true, "cc": true, "bcc": true, "subject": true, "in-reply-to": true,
	"references": true, "mime-version": true, "content-type": true,
	"content-transfer-encoding": true,
}

var standardHeaders = map[string]bool{
	"return-path": true, "received": true, "received-spf": true, "delivered-to": true,
	"authentication-results": true, "dkim-signature": true, "domainkey-signature": true,
	"message-id": true, "date": true, "from": true, "sender": true, "reply-to": true,
	"to": true, "cc": true, "bcc": true, "subject": true, "mime-version": true,
	"in-reply-to": true, "references": true, "user-agent": true, "fcc": true,
	"importance": true, "priority": true, "precedence": true, "errors-to": true,
	"auto-submitted": true, "organization": true, "envelope-to": true, "delivery-date": true,
}

func recognisedHeader(name string) bool {
	if standardHeaders[name] {
		return true
	}
	for _, p := range []string{"x-", "arc-", "resent-", "list-", "content-"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// readUnseparated returns everything before the first real separator line.
func readUnseparated(r io.Reader) ([]byte, []string, error) {
	br := bufio.NewReaderSize(r, mboxBufferSize)
	var (
		stretch  []byte
		problems []string
		pending  []byte
		content  bool
	)
	for {
		line := pending
		pending = nil
		var err error
		if line == nil {
			line, err = br.ReadBytes('\n')
			if err != nil && err != io.EOF {
				return nil, nil, err
			}
		}
		if len(line) == 0 {
			return stretch, problems, nil
		}
		if bytes.HasPrefix(line, []byte("From ")) {
			next, err := br.ReadBytes('\n')
			if err != nil && err != io.EOF {
				return nil, nil, err
			}
			if headerLineRe.Match(next) {
				// The first line of a file needs no date to be a separator.
				if !content || separatorRe.Match(bytes.TrimRight(line, "\r\n")) {
					return stretch, problems, nil
				}
				if looksDelivered(next, br) {
					problems = append(problems, fmt.Sprintf("a line starting \"From \" at byte %d is followed by the headers of a message but is not shaped like a separator", len(stretch)))
				}
			}
			if len(next) > 0 {
				pending = next
			}
		}
		if len(bytes.TrimSpace(line)) > 0 {
			content = true
		}
		stretch = append(stretch, line...)
		if len(stretch) > maxUnseparatedBytes {
			return nil, nil, fmt.Errorf("more than %s lies before the first separator line; tb does not recover a stretch that large", byteSize(int64(maxUnseparatedBytes)))
		}
	}
}

// looksDelivered peeks at the header block that starts with first.
func looksDelivered(first []byte, br *bufio.Reader) bool {
	peek, _ := br.Peek(br.Size())
	if end := bytes.Index(peek, []byte("\n\n")); end >= 0 {
		peek = peek[:end]
	}
	if end := bytes.Index(peek, []byte("\n\r\n")); end >= 0 {
		peek = peek[:end]
	}
	seen := map[string]bool{}
	for _, l := range bytes.Split(append(append([]byte{}, first...), peek...), []byte("\n")) {
		if m := headerLineRe.FindSubmatch(l); m != nil {
			seen[strings.ToLower(string(m[1]))] = true
		}
	}
	return seen["from"] && seen["date"] && (seen["received"] || seen["return-path"])
}

type textLine struct {
	start int
	text  []byte // without the line ending
}

func splitLines(b []byte) []textLine {
	var out []textLine
	for start := 0; start < len(b); {
		end := bytes.IndexByte(b[start:], '\n')
		if end < 0 {
			end = len(b) - start
		} else {
			end++
		}
		out = append(out, textLine{start: start, text: bytes.TrimRight(b[start:start+end], "\r\n")})
		start += end
	}
	return out
}

// headerRun is consecutive header and continuation lines.
type headerRun struct {
	first    string
	order    []string // every header name as written, repeats included
	received []string // every "Received" value, in order
	names    map[string]bool
	values   map[string]string // unfolded, first occurrence
	conflict string            // a once-only header seen with two values
	end      int               // index of the first line after the run
}

func readHeaderRun(lines []textLine, i int) headerRun {
	run := headerRun{names: map[string]bool{}, values: map[string]string{}}
	var name, value string
	keep := func() {
		if name == "" {
			return
		}
		if name == "received" {
			run.received = append(run.received, value)
		}
		if !run.names[name] {
			run.names[name] = true
			run.values[name] = value
		} else if run.conflict == "" && onceHeaders[name] && run.values[name] != value {
			run.conflict = name
		}
		name = ""
	}
	for ; i < len(lines); i++ {
		t := lines[i].text
		if m := headerLineRe.FindSubmatch(t); m != nil {
			keep()
			name = strings.ToLower(string(m[1]))
			value = strings.TrimSpace(string(t[len(m[0]):]))
			if run.first == "" {
				run.first = name
			}
			run.order = append(run.order, name)
			continue
		}
		if run.first != "" && len(t) > 0 && (t[0] == ' ' || t[0] == '\t') {
			value += " " + strings.TrimSpace(string(t))
			continue
		}
		break
	}
	keep()
	run.end = i
	return run
}

func (r headerRun) trace() bool {
	for name := range r.names {
		if traceHeaders[name] {
			return true
		}
	}
	return false
}

// copiedIntro returns a line shortly above line i, and after the message that
// starts at byte from, that suggests the block at i begins with a copied line:
// one that talks of headers, or the line just above ending in a colon.
func copiedIntro(lines []textLine, i, from int) string {
	seen := 0
	for j := i - 1; j >= 0 && lines[j].start >= from && seen < introLines; j-- {
		t := strings.TrimSpace(string(lines[j].text))
		if t == "" {
			continue
		}
		if headerTalkRe.MatchString(t) || seen == 0 && strings.HasSuffix(t, ":") && !headerLineRe.MatchString(t) {
			return t
		}
		seen++
	}
	return ""
}

// shape is the two header names a block shows from position i.
func shape(order []string, i int) string {
	return strings.Join(order[i:min(i+2, len(order))], " ")
}

// joinedLead looks for lines at the top of a block that the folder's other
// messages say are not part of it: without them the block begins the way more of
// the others do than it does with them. It returns how many such lines there are.
func joinedLead(blocks []headerRun, n int) int {
	others := func(s string) int {
		count := 0
		for i, block := range blocks {
			if i != n && shape(block.order, 0) == s {
				count++
			}
		}
		return count
	}
	order := blocks[n].order
	own := others(shape(order, 0))
	for j := 1; j+1 < len(order); j++ {
		if startsMessage(order[j]) && others(shape(order, j)) > own && !blocks[n].deliveryHops(j) {
			return j
		}
	}
	return 0
}

// planRecovery finds where each message of an unseparated stretch starts.
func planRecovery(stretch []byte, fallback time.Time) recoveryPlan {
	plan := recoveryPlan{stretch: stretch, eol: "\n"}
	if i := bytes.IndexByte(stretch, '\n'); i > 0 && stretch[i-1] == '\r' {
		plan.eol = "\r\n"
	}
	lines := splitLines(stretch)
	problem := func(offset int, format string, args ...any) {
		plan.problems = append(plan.problems, fmt.Sprintf("byte %d: ", offset)+fmt.Sprintf(format, args...))
	}

	var (
		starts       []int
		blocks       []headerRun // the header block of each start
		toCompare    []int       // starts that follow text and passed so far
		open         string      // closing delimiter of the current message's multipart
		openAt       int
		embeddedBody = -1 // line where a message/* message's body starts
		lastText     string
	)
	for i := 0; i < len(lines); {
		line := lines[i]
		trimmed := strings.TrimRight(string(line.text), " \t")
		if open != "" && trimmed == open {
			open, lastText = "", ""
			i++
			continue
		}
		if !headerLineRe.Match(line.text) {
			if trimmed != "" {
				lastText = trimmed
				embeddedBody = -1
			}
			i++
			continue
		}
		run := readHeaderRun(lines, i)
		subject := run.values["subject"]
		mailLike := run.names["from"] && run.names["date"]
		strong := mailLike && (run.trace() || run.names["message-id"] && (run.names["mime-version"] || run.names["content-type"]))
		switch {
		case open != "" || i == embeddedBody:
			if strong {
				plan.kept = append(plan.kept, keptBlock{Offset: line.start, Subject: subject})
			}
		case strong:
			previous := 0
			if len(starts) > 0 {
				previous = starts[len(starts)-1]
			}
			blankBefore := i == 0 || len(bytes.TrimSpace(lines[i-1].text)) == 0
			// With nothing but blank lines above there is no message to take
			// a line from.
			afterText := len(bytes.TrimSpace(stretch[:line.start])) > 0
			switch {
			case run.conflict != "":
				problem(line.start, "the header block has two different %q lines, so it may take in the end of the message before", run.conflict+":")
			case !recognisedHeader(run.first):
				problem(line.start, "cannot tell which of these lines starts the message (the block begins with %q)", run.first+":")
			case !blankBefore && !opensMessage(run.first):
				problem(line.start, "headers follow text with no blank line, so the message may start later")
			case afterText && !(startsMessage(run.first) && run.stamped()):
				problem(line.start, "a line starting %q may be the end of the message before, not the first header of this one", run.first+":")
			case quoteIntroRe.MatchString(lastText):
				problem(line.start, "these headers may be a copy quoted inside the message before (it follows %q)", truncate(lastText, 60))
			case afterText && copiedIntro(lines, i, previous) != "":
				problem(line.start, "the message before may end in a header it copied (near %q), so this one may start later", truncate(copiedIntro(lines, i, previous), 60))
			case run.end < len(lines) && len(lines[run.end].text) > 0:
				problem(line.start, "the header block does not end in a blank line")
			case afterText:
				toCompare = append(toCompare, len(starts))
			}
			starts = append(starts, line.start)
			blocks = append(blocks, run)
			embeddedBody = -1
			mediaType, params, err := mime.ParseMediaType(run.values["content-type"])
			if err == nil && strings.HasPrefix(mediaType, "multipart/") && params["boundary"] != "" {
				open, openAt = "--"+params["boundary"]+"--", line.start
			}
			if err == nil && strings.HasPrefix(mediaType, "message/") {
				embeddedBody = run.end
				for embeddedBody < len(lines) && len(lines[embeddedBody].text) == 0 {
					embeddedBody++
				}
			}
		case (run.names["received"] || run.names["return-path"]) && (run.names["from"] || run.names["date"] || run.names["message-id"]) && !mailLike:
			problem(line.start, "a delivered message's headers with no From or no Date")
		case mailLike && run.names["message-id"]:
			problem(line.start, "headers with From, Date and Message-ID but no delivery or MIME header: a message of its own, or part of the one before")
		case mailLike:
			plan.kept = append(plan.kept, keptBlock{Offset: line.start, Subject: subject})
		}
		lastText = ""
		i = run.end
	}
	if open != "" {
		problem(openAt, "this message opens a MIME part that never closes, so where it ends is unknown")
	}
	for _, n := range toCompare {
		if j := joinedLead(blocks, n); j > 0 {
			problem(starts[n], "the first %d header line(s) may be the end of the message before: more messages here begin like the %q that follows", j, blocks[n].order[j]+":")
		}
	}
	if len(starts) == 0 {
		return plan
	}
	if len(bytes.TrimSpace(stretch[:starts[0]])) > 0 {
		plan.fragment = starts[0]
	}

	eol := plan.eol
	for n, start := range starts {
		end := len(stretch)
		if n+1 < len(starts) {
			end = starts[n+1]
		}
		m := recoveredMessage{Number: n + 1, Offset: start, Bytes: end - start}
		msg, err := mail.ReadMessage(bytes.NewReader(stretch[start:end]))
		if err != nil {
			problem(start, "the headers do not parse: %v", err)
			msg = &mail.Message{Header: mail.Header{}}
		}
		dec := new(mime.WordDecoder)
		m.From, _ = dec.DecodeHeader(msg.Header.Get("From"))
		m.Subject, _ = dec.DecodeHeader(msg.Header.Get("Subject"))
		m.Date = msg.Header.Get("Date")
		m.MessageID = strings.TrimSpace(msg.Header.Get("Message-Id"))
		m.when = fallback
		if t, ok := parseDateFlexible(m.Date); ok {
			m.when = t
		}
		if err == nil && strings.TrimSpace(m.From) == "" {
			problem(start, "the message has an empty From")
		}
		plan.messages = append(plan.messages, m)

		sep := "From - " + m.when.UTC().Format(time.ANSIC) + eol
		if start > 0 {
			sep = eol + sep
		}
		plan.insertions = append(plan.insertions, insertion{Offset: start, Text: []byte(sep)})
	}
	for _, l := range lines {
		if !bytes.HasPrefix(l.text, []byte("From ")) {
			continue
		}
		plan.insertions = append(plan.insertions, insertion{Offset: l.start, Text: []byte(">")})
		for n := len(plan.messages) - 1; n >= 0; n-- {
			if l.start >= plan.messages[n].Offset {
				plan.messages[n].EscapedLines++
				break
			}
		}
	}
	sort.Slice(plan.insertions, func(i, j int) bool { return plan.insertions[i].Offset < plan.insertions[j].Offset })
	return plan
}

// writeRecovered writes the stretch with its insertions, then the rest.
func writeRecovered(w io.Writer, plan recoveryPlan, rest io.Reader) error {
	at := 0
	for _, ins := range plan.insertions {
		if _, err := w.Write(plan.stretch[at:ins.Offset]); err != nil {
			return err
		}
		if _, err := w.Write(ins.Text); err != nil {
			return err
		}
		at = ins.Offset
	}
	if _, err := w.Write(plan.stretch[at:]); err != nil {
		return err
	}
	_, err := io.Copy(w, rest)
	return err
}

// proveReversible takes the insertions back out of the new file and requires
// what is left to be the backup, byte for byte.
func proveReversible(newPath, backupPath string, insertions []insertion) error {
	nf, err := os.Open(newPath)
	if err != nil {
		return err
	}
	defer nf.Close()
	bf, err := os.Open(backupPath)
	if err != nil {
		return err
	}
	defer bf.Close()
	n, b := bufio.NewReader(nf), bufio.NewReader(bf)
	at := 0
	for _, ins := range insertions {
		if _, err := io.CopyN(&matchWriter{want: b}, n, int64(ins.Offset-at)); err != nil {
			return fmt.Errorf("undoing the edit does not give the original bytes (before byte %d): %w", ins.Offset, err)
		}
		at = ins.Offset
		added := make([]byte, len(ins.Text))
		if _, err := io.ReadFull(n, added); err != nil || !bytes.Equal(added, ins.Text) {
			return fmt.Errorf("undoing the edit does not give the original bytes: the insertion at byte %d is not what was planned", ins.Offset)
		}
	}
	if _, err := io.Copy(&matchWriter{want: b}, n); err != nil {
		return fmt.Errorf("undoing the edit does not give the original bytes: %w", err)
	}
	if _, err := b.ReadByte(); err != io.EOF {
		return errors.New("undoing the edit does not give the original bytes: the new file is shorter")
	}
	return nil
}

// matchWriter fails unless what is written to it is the next bytes of want.
type matchWriter struct {
	want io.Reader
	buf  []byte
}

func (m *matchWriter) Write(p []byte) (int, error) {
	if cap(m.buf) < len(p) {
		m.buf = make([]byte, len(p))
	}
	got := m.buf[:len(p)]
	if _, err := io.ReadFull(m.want, got); err != nil || !bytes.Equal(got, p) {
		return 0, errors.New("bytes differ")
	}
	return len(p), nil
}

// comparable is a message as any mbox reader may hand it back: line endings,
// "From " quoting and trailing blank lines are the container's, not the mail's.
func comparable(b []byte) string {
	lines := splitLines(b)
	out := make([]string, len(lines))
	for i, l := range lines {
		t := string(l.text)
		if q := strings.TrimLeft(t, ">"); strings.HasPrefix(q, "From ") {
			t = q
		}
		out[i] = t
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

// proveReadable reads the new file the way tb does and requires the planned
// messages, in order, followed by exactly what was readable before.
func proveReadable(newPath, backupPath string, plan recoveryPlan) error {
	before, err := countMessages(backupPath, int64(len(plan.stretch)))
	if err != nil {
		return err
	}
	f, err := os.Open(newPath)
	if err != nil {
		return err
	}
	defer f.Close()
	reader, damage, err := newMailboxReader(f)
	if err != nil {
		return err
	}
	wantSkipped := int64(0)
	if plan.fragment > 0 {
		wantSkipped = int64(plan.fragment + len(plan.eol))
		for _, ins := range plan.insertions {
			if ins.Offset < plan.fragment {
				wantSkipped += int64(len(ins.Text))
			}
		}
	}
	if damage.Bytes != wantSkipped {
		return fmt.Errorf("the reader still skips %d bytes, expected %d", damage.Bytes, wantSkipped)
	}
	total := 0
	for {
		msg, err := reader.NextMessage()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if total < len(plan.messages) {
			got, err := io.ReadAll(msg)
			if err != nil {
				return err
			}
			m := plan.messages[total]
			if comparable(got) != comparable(plan.stretch[m.Offset:m.Offset+m.Bytes]) {
				return fmt.Errorf("the reader does not see message %d as it is in the original", m.Number)
			}
		}
		total++
	}
	if total != len(plan.messages)+before {
		return fmt.Errorf("the reader sees %d messages, expected %d recovered and %d already readable", total, len(plan.messages), before)
	}
	return nil
}

func countMessages(path string, offset int64) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}
	reader, _, err := newMailboxReader(f)
	if err != nil {
		return 0, err
	}
	n := 0
	for {
		if _, err := reader.NextMessage(); err == io.EOF {
			return n, nil
		} else if err != nil {
			return 0, err
		}
		n++
	}
}

// recoverFolder resolves --folder to exactly one mbox file of the profile. A
// verb that writes never settles for the first of several matches.
func (a *App) recoverFolder(profile Profile, name string) (Mailbox, error) {
	boxes, err := a.listMailboxes(profile)
	if err != nil {
		return Mailbox{}, err
	}
	want := filepath.Clean(filepath.FromSlash(name))
	for _, b := range boxes {
		if b.Name == want {
			return b, nil
		}
	}
	// A damaged folder with a dot in its name does not look like mbox, so it is
	// not listed. Its exact path inside the mail tree still names it.
	if parts := strings.Split(want, string(os.PathSeparator)); len(parts) > 1 && (parts[0] == "Mail" || parts[0] == "ImapMail") {
		path := filepath.Join(profile.AbsolutePath, want)
		switch filepath.Ext(path) {
		case ".msf", ".dat", ".json", ".db", ".sqlite":
		default:
			if info, err := os.Lstat(path); err == nil && !info.IsDir() {
				return Mailbox{Name: want, Path: path, Size: info.Size()}, nil
			}
		}
	}
	var matches []Mailbox
	for _, b := range boxes {
		if strings.Contains(strings.ToLower(b.Name), strings.ToLower(want)) {
			matches = append(matches, b)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return Mailbox{}, fmt.Errorf("no folder matches %q; `tb mail folders` lists them", name)
	}
	return Mailbox{}, fmt.Errorf("%q matches %d folders, name one exactly: %s", name, len(matches), describeFolders(matches, 10))
}

func (a *App) recoverMail(req recoverRequest) error {
	if strings.TrimSpace(req.Folder) == "" {
		return errors.New("--folder is required: use the folder name from the \"could not be read\" warning")
	}
	profile, err := a.resolveProfile(req.Profile)
	if err != nil {
		return err
	}
	box, err := a.recoverFolder(profile, req.Folder)
	if err != nil {
		return err
	}
	rep := recoverReport{Profile: profile.Name, Folder: box.Name, Path: box.Path, Messages: []recoveredMessage{}}
	err = runRecovery(profile, box, req, &rep)
	if rep.State == "" {
		return err
	}
	if req.JSON {
		if jErr := emitJSON(rep); jErr != nil {
			return jErr
		}
	} else {
		printRecoverReport(rep)
	}
	return err
}

// runRecovery fills rep. An error with rep.State set is reported after it.
func runRecovery(profile Profile, box Mailbox, req recoverRequest, rep *recoverReport) error {
	info, err := os.Lstat(box.Path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", box.Path)
	}
	rep.FileBytes = info.Size()

	f, err := os.Open(box.Path)
	if err != nil {
		return err
	}
	stretch, problems, err := readUnseparated(f)
	f.Close()
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(stretch)) == 0 {
		rep.State = recoverNothing
		rep.Notes = append(rep.Notes, "The folder starts at a separator line. A message that tb cannot parse for another reason is not something this verb repairs.")
		return nil
	}
	plan := planRecovery(stretch, info.ModTime())
	plan.problems = append(problems, plan.problems...)
	rep.UnseparatedBytes = len(stretch)
	rep.FragmentBytes = plan.fragment
	rep.KeptInside = plan.kept
	rep.Problems = plan.problems
	if plan.messages != nil {
		rep.Messages = plan.messages
	}
	for _, m := range plan.messages {
		rep.EscapedLines += m.EscapedLines
	}
	for _, l := range splitLines(stretch) {
		if len(l.text) >= 11 && strings.EqualFold(string(l.text[:11]), "Message-ID:") {
			rep.MessageIDLines++
		}
	}
	if len(plan.messages) == 0 {
		rep.Problems = append(rep.Problems, "no complete message was found before the first separator line")
		rep.FragmentBytes = len(stretch)
	}
	if rep.FragmentBytes > 0 && len(plan.messages) > 0 {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%s before the first message is not a whole message; it stays where it is and tb keeps reporting it as unreadable.", byteSize(int64(rep.FragmentBytes))))
	}

	msf := box.Path + ".msf"
	rep.Blockers = profileHolders(profile, []string{box.Path, msf}, true)

	if len(rep.Problems) > 0 {
		rep.State = recoverUnprovable
		return fmt.Errorf("cannot prove where every message starts; %w", errNothingChanged)
	}
	rep.State = recoverRecoverable
	if !req.Apply {
		rep.Next = fmt.Sprintf("tb mail recover --profile %s --folder %s --apply", shellQuote(profile.Name), shellQuote(box.Name))
		if len(rep.Blockers) > 0 {
			rep.Notes = append(rep.Notes, "Clear what blocks --apply first (close the mail client).")
		}
		return nil
	}
	return applyRecovery(profile, box, info, plan, req, rep)
}

// profileHolders lists what stops a write: anything that may be using the folder.
func profileHolders(profile Profile, files []string, checkProfileLock bool) []string {
	var out []string
	if mailClientRunningFn(profile) {
		out = append(out, "a mail client is running for this profile")
	}
	return append(out, fileHolders(profile, files, checkProfileLock)...)
}

func applyRecovery(profile Profile, box Mailbox, info os.FileInfo, plan recoveryPlan, req recoverRequest, rep *recoverReport) (err error) {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("refused: "+format+"; %w", append(args, errNothingChanged)...)
	}
	if len(rep.Blockers) > 0 {
		return refuse("%s", strings.Join(rep.Blockers, "; "))
	}
	// Held until the swap is done, so that a client started now finds the
	// profile taken.
	release, err := holdProfile(profile)
	if err != nil {
		return refuse("%v", err)
	}
	defer release()

	msf := box.Path + ".msf"
	dir, sum, err := backupFolder(profile, box, info, req.BackupDir)
	if err != nil {
		return refuse("backup failed: %v", err)
	}
	rep.Backup = dir
	backup := filepath.Join(dir, filepath.Base(box.Path))

	// A name with this extension is never listed as a folder.
	out, err := os.CreateTemp(filepath.Dir(box.Path), filepath.Base(box.Path)+".tb-recover-*.tmp")
	if err != nil {
		return refuse("%v", err)
	}
	tmp := out.Name()
	defer os.Remove(tmp) // a no-op once renamed
	defer out.Close()

	src, err := os.Open(backup)
	if err != nil {
		return refuse("%v", err)
	}
	defer src.Close()
	if _, err := src.Seek(int64(len(plan.stretch)), io.SeekStart); err != nil {
		return refuse("%v", err)
	}
	w := bufio.NewWriter(out)
	if err := writeRecovered(w, plan, src); err != nil {
		return refuse("write: %v", err)
	}
	if err := w.Flush(); err != nil {
		return refuse("write: %v", err)
	}
	if err := preserveOwnerAndMode(out, info); err != nil {
		return refuse("cannot keep the file's owner and permissions: %v", err)
	}
	if err := out.Sync(); err != nil {
		return refuse("write: %v", err)
	}
	if err := recoverAfterWriteFn(tmp); err != nil {
		return refuse("%v", err)
	}
	if err := proveReversible(tmp, backup, plan.insertions); err != nil {
		return refuse("%v", err)
	}
	if err := proveReadable(tmp, backup, plan); err != nil {
		return refuse("%v", err)
	}
	if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
		return refuse("cannot keep the file date: %v", err)
	}
	newSum, err := fileSHA256(tmp)
	if err != nil {
		return refuse("%v", err)
	}

	if err := recoverBeforeSwapFn(box.Path); err != nil {
		return refuse("%v", err)
	}
	now, err := fileSHA256(box.Path)
	if err != nil {
		return refuse("%v", err)
	}
	if now != sum {
		return refuse("the folder changed while it was being repaired")
	}
	// The profile lock is ours now, and looking at it again would drop it.
	if held := profileHolders(profile, []string{box.Path, msf}, false); len(held) > 0 {
		return refuse("%s", strings.Join(held, "; "))
	}
	if err := os.Rename(tmp, box.Path); err != nil {
		return refuse("%v", err)
	}
	rep.State = recoverDone
	syncDir(filepath.Dir(box.Path))
	if got, err := fileSHA256(box.Path); err != nil || got != newSum {
		return fmt.Errorf("the folder was replaced but does not read back as written; restore it from %s (%v)", backup, err)
	}

	rep.Blockers = nil
	rep.Notes = append(rep.Notes,
		fmt.Sprintf("To undo, with the mail client closed: cp -p %s %s", shellQuote(backup), shellQuote(box.Path)),
		"The mail client's own index was not changed and does not list the recovered messages; compacting the folder could drop them. Keep the backup.")
	if strings.HasPrefix(box.Name, "ImapMail"+string(os.PathSeparator)) {
		rep.Notes = append(rep.Notes, "Do not use Repair Folder on this IMAP folder: it downloads it again and keeps only what the server still has.")
	} else {
		rep.Notes = append(rep.Notes, "This is a local folder: Repair Folder in the client rebuilds its index from the file and lists the recovered messages.")
	}
	return nil
}

// backupFolder copies the folder and its index outside the profile and returns
// the directory and the folder's checksum.
func backupFolder(profile Profile, box Mailbox, info os.FileInfo, parent string) (string, string, error) {
	if parent == "" {
		state := os.Getenv("XDG_STATE_HOME")
		if state == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", "", err
			}
			state = filepath.Join(home, ".local", "state")
		}
		parent = filepath.Join(state, "tb", "recover")
	}
	parent, err := filepath.Abs(parent)
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", "", err
	}
	// Inside the profile the client would list the copy as a folder.
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", "", err
	}
	realProfile, err := filepath.EvalSymlinks(profile.AbsolutePath)
	if err != nil {
		return "", "", err
	}
	if realParent == realProfile || pathUnderDir(realParent, realProfile) {
		return "", "", fmt.Errorf("%s is inside the mail profile", parent)
	}
	slug := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ' ' || r == ':' {
			return '-'
		}
		return r
	}, box.Name)
	dir, err := os.MkdirTemp(parent, time.Now().UTC().Format("20060102T150405Z")+"-"+truncateName(slug, 120)+"-")
	if err != nil {
		return "", "", err
	}

	var sums strings.Builder
	var folderSum string
	for _, src := range []string{box.Path, box.Path + ".msf"} {
		st, err := os.Stat(src)
		if errors.Is(err, os.ErrNotExist) && src != box.Path {
			continue
		}
		if err != nil {
			return "", "", err
		}
		dst := filepath.Join(dir, filepath.Base(src))
		sum, err := copyVerified(src, dst, st.ModTime())
		if err != nil {
			return "", "", err
		}
		if src == box.Path {
			folderSum = sum
		}
		fmt.Fprintf(&sums, "%s  %s\n", sum, filepath.Base(src))
	}
	if err := writeSynced(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String())); err != nil {
		return "", "", err
	}
	syncDir(dir)
	syncDir(parent)
	return dir, folderSum, nil
}

// shellQuote makes a name safe to paste into a shell. Folder names come from
// the mail server.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func truncateName(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[len(s)-n:], "")
}

func copyVerified(src, dst string, modTime time.Time) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer out.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		return "", err
	}
	if err := out.Sync(); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	got, err := fileSHA256(dst)
	if err != nil {
		return "", err
	}
	if got != sum {
		return "", fmt.Errorf("the copy of %s does not read back the same", filepath.Base(src))
	}
	return sum, os.Chtimes(dst, modTime, modTime)
}

func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func syncDir(path string) {
	d, err := os.Open(path)
	if err != nil {
		return
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		log.Printf("warn: sync %s: %v", path, err)
	}
}

func printRecoverReport(rep recoverReport) {
	fmt.Printf("%s (profile %s, %s)\n", rep.Folder, rep.Profile, byteSize(rep.FileBytes))
	switch rep.State {
	case recoverNothing:
		fmt.Println("Nothing to recover: no mail lies before the first separator line.")
	case recoverDone:
		fmt.Printf("Recovered %d message(s); %d line(s) starting \"From \" were escaped. File date kept.\nBackup: %s\n", len(rep.Messages), rep.EscapedLines, rep.Backup)
	default:
		fmt.Printf("%s without separator lines: %d message(s) found, %d line(s) starting \"From \" to escape. Nothing was changed.\n", byteSize(int64(rep.UnseparatedBytes)), len(rep.Messages), rep.EscapedLines)
	}
	for _, m := range rep.Messages {
		fmt.Printf("  %3d  %s | %s | %s\n", m.Number, m.Date, m.From, m.Subject)
	}
	for _, k := range rep.KeptInside {
		fmt.Printf("  kept inside a message: headers at byte %d (%s)\n", k.Offset, k.Subject)
	}
	for _, p := range rep.Problems {
		fmt.Printf("Cannot prove: %s\n", p)
	}
	for _, b := range rep.Blockers {
		fmt.Printf("--apply is blocked: %s\n", b)
	}
	for _, n := range rep.Notes {
		fmt.Println(n)
	}
	if rep.Next != "" {
		fmt.Printf("To recover: %s\n", rep.Next)
	}
}
