package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/emersion/go-mbox"
)

// Mail that is on disk but cannot be parsed.
//
// A folder can hold a stretch of mail with no "From " separator line (a
// truncated compaction leaves one at the start of the file), or a message whose
// headers do not parse. Those messages are not in the index and no search can
// find them, so tb counts them, records the count with the folder's
// fingerprint, and never calls coverage of that folder complete.

// scanDamage is the mail one scan of a folder could not read.
type scanDamage struct {
	// Messages is exact for messages whose headers do not parse. In a stretch
	// without separators there are no message boundaries, so it counts the
	// Message-ID header lines there (at least one) and is an estimate.
	Messages int
	Bytes    int64
}

func (d scanDamage) any() bool { return d.Messages > 0 || d.Bytes > 0 }

const mboxBufferSize = 64 << 10

// newMailboxReader is mbox.NewReader for a file that may not start at a
// message boundary. It consumes whatever precedes the first separator line,
// reports it as damage, and reads on from there. Every mbox read goes through
// it, so a damaged start never hides the good messages behind it.
func newMailboxReader(r io.Reader) (*mbox.Reader, scanDamage, error) {
	br := bufio.NewReaderSize(r, mboxBufferSize)
	damage, err := skipUnseparated(br)
	// mbox.NewReader keeps a bufio.Reader that is already large enough, so
	// nothing buffered here is lost.
	return mbox.NewReader(br), damage, err
}

func skipUnseparated(br *bufio.Reader) (scanDamage, error) {
	var (
		skipped     int64
		messages    int
		damaged     bool
		atLineStart = true
	)
	for {
		if atLineStart {
			head, err := br.Peek(5)
			if string(head) == "From " {
				break
			}
			if err != nil && err != io.EOF {
				return scanDamage{}, err
			}
			if len(head) == 0 {
				break
			}
		}
		chunk, err := br.ReadSlice('\n')
		skipped += int64(len(chunk))
		if atLineStart && len(bytes.TrimRight(chunk, "\r\n")) > 0 {
			damaged = true
			if len(chunk) >= 11 && strings.EqualFold(string(chunk[:11]), "Message-ID:") {
				messages++
			}
		}
		atLineStart = err != bufio.ErrBufferFull
		if err == io.EOF {
			break
		}
		if err != nil && err != bufio.ErrBufferFull {
			return scanDamage{}, err
		}
	}
	if !damaged {
		return scanDamage{}, nil // blank lines only
	}
	return scanDamage{Messages: max(messages, 1), Bytes: skipped}, nil
}

// messageMeter watches one message as it is parsed: how large it is, whether it
// holds anything but whitespace, and whether reading it failed. The parsers
// ignore read errors in a body, and a failed read must not count as a read
// folder.
type messageMeter struct {
	r       io.Reader
	n       int64
	content bool
	err     error
}

func (m *messageMeter) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	m.n += int64(n)
	if !m.content && len(bytes.TrimSpace(p[:n])) > 0 {
		m.content = true
	}
	if err != nil && err != io.EOF {
		m.err = err
	}
	return n, err
}

// The fingerprint of a folder with unreadable mail carries the counts:
// "v4|mtime|size|messages|bytes". One value means they cannot drift apart, and
// fingerprintIngestedSize does not accept the longer form, so the next change
// to a damaged folder is read in full. That is how a repair is picked up.

func withDamage(fingerprint string, d scanDamage) string {
	if !d.any() {
		return fingerprint
	}
	return fmt.Sprintf("%s|%d|%d", fingerprint, d.Messages, d.Bytes)
}

// fingerprintCurrent reports whether a stored fingerprint describes the folder
// as it is now, damaged or not.
func fingerprintCurrent(stored, now string) bool {
	return stored == now || strings.HasPrefix(stored, now+"|")
}

func fingerprintDamage(stored string) scanDamage {
	parts := strings.Split(stored, "|")
	if len(parts) != 5 {
		return scanDamage{}
	}
	messages, mErr := strconv.Atoi(parts[3])
	size, sErr := strconv.ParseInt(parts[4], 10, 64)
	if mErr != nil || sErr != nil {
		return scanDamage{}
	}
	return scanDamage{Messages: messages, Bytes: size}
}

// unreadableFolder is a folder in scope holding mail the search could not see.
type unreadableFolder struct {
	Folder   string `json:"folder"`
	Messages int    `json:"unreadable_messages"`
	Bytes    int64  `json:"unreadable_bytes"`
	// Accepted is set when TB_ACCEPT_UNREADABLE names the folder.
	Accepted bool `json:"accepted,omitempty"`
}

func (u unreadableFolder) String() string {
	return fmt.Sprintf("about %d message(s) (%s) in %s could not be read (tb mail recover --folder %s reports what can be recovered)", u.Messages, byteSize(u.Bytes), u.Folder, shellQuote(u.Folder))
}

// acceptedUnreadable is the operator's list of folders whose damage is known
// and must not, by itself, make every empty answer exit 3. It never makes
// coverage "verified".
func acceptedUnreadable() map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Split(os.Getenv("TB_ACCEPT_UNREADABLE"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			out[filepath.Clean(name)] = true
		}
	}
	return out
}

// addUnreadable records damaged folders in a coverage block and lowers its
// state to match.
func (c *coverageJSON) addUnreadable(folders []unreadableFolder) {
	accepted := acceptedUnreadable()
	for _, u := range folders {
		u.Accepted = accepted[filepath.Clean(u.Folder)]
		c.Unreadable = append(c.Unreadable, u)
		c.Reasons = append(c.Reasons, u.String())
		switch {
		case !u.Accepted:
			c.State = coverageUnverified
		case c.State == coverageVerified:
			c.State = coveragePartial
		}
	}
}

// unreadableWarnings is the plain-text form for the commands that have no
// coverage block.
func unreadableWarnings(ctx context.Context, store messageStore, profile Profile, boxes []Mailbox) []string {
	_, damaged, err := folderStates(ctx, store, profile, boxes)
	if err != nil {
		log.Printf("warn: could not read index fingerprints: %v", err)
		return nil
	}
	out := make([]string, 0, len(damaged))
	for _, u := range damaged {
		out = append(out, "WARNING: "+u.String()+"; this search did not cover them.")
	}
	return out
}
