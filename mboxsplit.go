package main

import (
	"bytes"
	"io"
	"net/mail"
	"os"
	"strconv"
	"strings"
)

// Reading a conversation has to get through mailboxes of gigabytes to find a
// few messages. Splitting at the separator lines and looking at a message
// before decoding it costs little more than reading the file.

var separatorAfterLine = []byte("\nFrom ")

const splitChunk = 1 << 20

// splitMbox calls fn with each message of an mbox stream, from its "From "
// line up to the next one, until fn returns false. It finds the same
// boundaries as the mbox reader: every line that starts with "From ". What
// precedes the first one is skipped. A message larger than keep is cut there.
// The slice is valid only during the call.
func splitMbox(r io.Reader, keep int, fn func(raw []byte) bool) error {
	var (
		buf     []byte
		scanned int    // no separator begins before this offset of buf
		inside  bool   // buf starts at a message's "From " line
		long    []byte // the start of a message too large to hold
		chunk   = make([]byte, splitChunk)
		// A file that starts with its first separator has no line before it.
		atStart = true
	)
	emit := func(raw []byte) bool {
		if long != nil {
			raw, long = long, nil
		}
		return fn(raw[:min(len(raw), keep)])
	}
	for {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if atStart && (len(buf) >= 5 || err != nil) {
			atStart = false
			inside = bytes.HasPrefix(buf, separatorAfterLine[1:])
		}
		from := 0 // the current message starts here
		for !atStart {
			i := bytes.Index(buf[scanned:], separatorAfterLine)
			if i < 0 {
				break
			}
			next := scanned + i + 1
			if inside && !emit(buf[from:next]) {
				return nil
			}
			inside, from, scanned = true, next, next
		}
		// A separator may straddle two reads.
		scanned = max(scanned, len(buf)-len(separatorAfterLine)+1)
		if !atStart && !inside {
			from = scanned
		}
		if inside && len(buf)-from > keep {
			if long == nil {
				long = bytes.Clone(buf[from : from+keep])
			}
			from = scanned
		}
		if from > 0 {
			buf = append(buf[:0], buf[from:]...)
			scanned -= from
		}
		if err == io.EOF {
			if inside {
				emit(buf)
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// scanFolder parses the live (non-expunged) messages of the mbox file at path
// that want accepts, as the file holds them, and hands each to found until
// found returns false.
func scanFolder(path, name string, want func(raw []byte) bool, found func(MailSummary, string) bool) error {
	return scanFolderWithExpunged(path, name, want, func(summary MailSummary, body string, expunged bool) bool {
		if expunged {
			return true
		}
		return found(summary, body)
	})
}

// scanFolderWithExpunged parses every message of the mbox file at path that
// want accepts, including records carrying Thunderbird's expunged flag
// (X-Mozilla-Status bit 0x8), and reports that flag to found.
func scanFolderWithExpunged(path, name string, want func(raw []byte) bool, found func(MailSummary, string, bool) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return splitMbox(f, maxMessageBytes, func(raw []byte) bool {
		if !want(raw) {
			return true
		}
		expunged := isExpunged(raw)
		reader, _, err := newMailboxReader(bytes.NewReader(raw))
		if err != nil {
			return true
		}
		msg, err := reader.NextMessage()
		if err != nil {
			return true
		}
		summary, body, err := parseMessageFull(msg, name)
		if err != nil {
			return true
		}
		return found(summary, body, expunged)
	})
}

// rawHeader is the header block of a message as splitMbox hands it over,
// without its "From " line and with the empty line that ends it.
func rawHeader(raw []byte) []byte {
	start := bytes.IndexByte(raw, '\n') + 1
	for at := start; at < len(raw); {
		n := bytes.IndexByte(raw[at:], '\n')
		if n < 0 {
			break
		}
		line := raw[at : at+n]
		at += n + 1
		if len(line) == 0 || (len(line) == 1 && line[0] == '\r') {
			return raw[start:at]
		}
	}
	return raw[start:]
}

// headerOf parses the headers of a raw message and nothing else.
func headerOf(raw []byte) (mail.Header, bool) {
	msg, err := mail.ReadMessage(bytes.NewReader(rawHeader(raw)))
	if err != nil {
		return nil, false
	}
	return msg.Header, true
}

// isExpunged reports whether an mbox record carries Thunderbird's expunged
// flag (X-Mozilla-Status bit 0x8), meaning the message was deleted or moved
// and remains in the file only until the folder is compacted.
func isExpunged(raw []byte) bool {
	head, ok := headerOf(raw)
	if !ok {
		return false
	}
	status := strings.TrimSpace(head.Get("X-Mozilla-Status"))
	if status == "" {
		return false
	}
	flags, err := strconv.ParseUint(status, 16, 32)
	return err == nil && flags&0x8 != 0
}
