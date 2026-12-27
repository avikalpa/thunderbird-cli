package main

import (
	"context"
	"fmt"
	"log"
	"mime"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// `tb read --thread` asks the search index which folders hold mail with the
// conversation's subject and opens those. The index is only a guide: the
// messages and their reply headers are read from the mail files, and whenever
// the index cannot be relied on every folder in scope is read instead.

type threadMessage struct {
	summary  MailSummary
	body     string
	expunged bool
}

// folderPlan is which of the folders in scope to open for a conversation.
type folderPlan struct {
	open []Mailbox
	// listed holds the Message-IDs the index places in those folders. Each one
	// has to turn up there, or the index is wrong about something.
	listed map[string]bool
	// changed names the folders opened because they changed after indexing.
	changed map[string]bool
	// distrust says why the index cannot choose the folders.
	distrust string
}

// planThread chooses the folders to open for the conversation of seed.
func planThread(profile Profile, boxes []Mailbox, seed MailSummary) folderPlan {
	no := func(format string, args ...any) folderPlan {
		return folderPlan{distrust: fmt.Sprintf(format, args...)}
	}
	subject := normalizeSubject(seed.Subject)
	words := subjectExpression(subject)
	// A search with nothing to match lists every message the index holds.
	if words == "" {
		return no("the subject has no word the search index can look up")
	}
	store, err := openStore()
	if err != nil {
		return no("the search index could not be opened (%v)", err)
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	count, err := store.CountMessages(ctx, profile.Name)
	if err != nil {
		return no("the search index could not be read (%v)", err)
	}
	if count == 0 {
		return no("the search index holds no mail for this profile")
	}
	stale, _, err := folderStates(ctx, store, profile, boxes)
	if err != nil {
		return no("the search index could not be read (%v)", err)
	}
	if len(stale) == len(boxes) {
		return no("the search index is out of date for every folder being read")
	}
	rows, err := store.Search(ctx, queryOptions{profile: profile.Name, ftsExpr: words})
	if err != nil {
		return no("the search index could not be searched (%v)", err)
	}

	changed := map[string]bool{}
	for _, name := range stale {
		changed[strings.TrimSuffix(name, " (unreadable)")] = true
	}
	inScope := map[string]bool{}
	for _, b := range boxes {
		inScope[b.Name] = true
	}
	plan := folderPlan{listed: map[string]bool{}, changed: changed}
	holds := map[string]bool{}
	seedListed := false
	for _, m := range rows {
		if normalizeSubject(m.Subject) != subject {
			continue
		}
		// The index keeps one folder for each message. A copy may sit in a
		// folder being read even when the one recorded does not.
		if !inScope[m.Folder] {
			return no("the search index places a message with this subject in %s, which is not among the folders being read", m.Folder)
		}
		id := bareMessageID(m.MessageID)
		seedListed = seedListed || id == bareMessageID(seed.MessageID)
		holds[m.Folder] = true
		plan.listed[id] = true
	}
	if !seedListed && !changed[seed.Folder] {
		return no("the search index does not list the message that matched")
	}
	for _, b := range boxes {
		if holds[b.Name] || changed[b.Name] {
			plan.open = append(plan.open, b)
		}
	}
	return plan
}

// subjectExpression matches every word of a subject. A dash or a bar standing
// alone is no word to the index, and asking for it would match nothing.
func subjectExpression(subject string) string {
	words := slices.DeleteFunc(strings.Fields(subject), func(w string) bool {
		return !strings.ContainsFunc(w, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) })
	})
	return ftsExpression(strings.Join(words, " "), "AND", false)
}

// threadReaders bounds the folders read at once.
const threadReaders = 4

// readSubject returns every message of boxes with the normalised subject, in
// the order of the folders, and names the folders it could not read to the end.
func readSubject(boxes []Mailbox, subject, accountEmail string, dirToAccount map[string]string, skips *skipTracker) (messages []threadMessage, unread []string) {
	found := make([][]threadMessage, len(boxes))
	errs := make([]error, len(boxes))
	slots := make(chan struct{}, threadReaders)
	var wg sync.WaitGroup
	for i, target := range boxes {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			account := accountEmail
			if account == "" {
				account = accountForPath(target.Path, dirToAccount)
			}
			decode := new(mime.WordDecoder)
			errs[i] = scanFolderWithExpunged(target.Path, target.Name, func(raw []byte) bool {
				head, ok := headerOf(raw)
				if !ok {
					return false
				}
				got, _ := decode.DecodeHeader(head.Get("Subject"))
				return normalizeSubject(strings.TrimSpace(got)) == subject
			}, func(summary MailSummary, body string, expunged bool) bool {
				if account != "" {
					summary.Account = account
				}
				found[i] = append(found[i], threadMessage{summary: summary, body: body, expunged: expunged})
				return true
			})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			skips.note("show", boxes[i].Name, err)
			unread = append(unread, boxes[i].Name)
		}
	}
	return slices.Concat(found...), unread
}

// conversation is what `tb read --thread` prints.
type conversation struct {
	// thread is linked to the message that matched by reply headers; unlinked
	// shares its subject and nothing else. Both are oldest first.
	thread, unlinked []MailSummary
	bodies           map[string]string
	// expunged marks Message-IDs whose only available copy is marked deleted
	// in its mail file and not yet compacted.
	expunged map[string]bool
	// fallback says why every folder was read although the index was asked.
	fallback string
	// unread names the folders that could not be read, so may hold more.
	unread []string
}

// readConversation collects the conversation of seed from the folders in boxes.
func readConversation(profile Profile, boxes []Mailbox, seed threadMessage, accountEmail string, dirToAccount map[string]string, skips *skipTracker) conversation {
	out := conversation{bodies: map[string]string{}, expunged: map[string]bool{}}
	var messages []threadMessage
	if subject := normalizeSubject(seed.summary.Subject); strings.TrimSpace(subject) != "" {
		plan := planThread(profile, boxes, seed.summary)
		switch {
		case plan.distrust != "":
			out.fallback = plan.distrust
			messages, out.unread = readSubject(boxes, subject, accountEmail, dirToAccount, skips)
		default:
			messages, out.unread = readSubject(plan.open, subject, accountEmail, dirToAccount, skips)
			for _, m := range messages {
				delete(plan.listed, bareMessageID(m.summary.MessageID))
			}
			delete(plan.listed, bareMessageID(seed.summary.MessageID))
			if len(plan.listed) == 0 {
				// A folder that could not be read was not opened for having
				// changed; the warning about it says what happened.
				for _, name := range out.unread {
					delete(plan.changed, name)
				}
				note := fmt.Sprintf("info: conversation read from %d of %d folder(s), chosen by the search index", len(plan.open), len(boxes))
				if len(plan.changed) > 0 {
					note += fmt.Sprintf("; %d of them changed since indexing", len(plan.changed))
				}
				log.Print(note)
				break
			}
			out.fallback = fmt.Sprintf("%d message(s) the search index lists are not in the folder it records", len(plan.listed))
			rest := slices.DeleteFunc(slices.Clone(boxes), func(b Mailbox) bool {
				return slices.ContainsFunc(plan.open, func(o Mailbox) bool { return o.Path == b.Path })
			})
			more, unread := readSubject(rest, subject, accountEmail, dirToAccount, skips)
			messages, out.unread = append(messages, more...), append(out.unread, unread...)
		}
	}
	all := make([]threadMessage, 0, len(messages)+1)
	all = append(all, seed)
	all = append(all, messages...)
	candidates := make([]MailSummary, 0, len(all))
	// Prefer live copies over expunged records of the same Message-ID.
	for _, m := range all {
		if m.expunged {
			continue
		}
		id := bareMessageID(m.summary.MessageID)
		if _, ok := out.bodies[id]; !ok {
			out.bodies[id] = m.body
			candidates = append(candidates, m.summary)
		}
		if seed.expunged && id == bareMessageID(seed.summary.MessageID) {
			seed = m
		}
	}
	for _, m := range all {
		if !m.expunged {
			continue
		}
		id := bareMessageID(m.summary.MessageID)
		if _, ok := out.bodies[id]; !ok {
			out.bodies[id] = m.body
			out.expunged[id] = true
			candidates = append(candidates, m.summary)
		}
	}
	out.thread, out.unlinked = threadOf(seed.summary, candidates)
	return out
}

// printThread prints a conversation oldest first. One longer than limit keeps
// the message that matched and the newest others. What the output leaves out,
// and why it took the long way, comes before any message, so that a reader who
// sees only the start knows. limit <= 0 is no limit.
func printThread(c conversation, matched string, limit int, profileName string) {
	thread, total := c.thread, len(c.thread)
	if limit > 0 && total > limit {
		thread = cutThread(thread, matched, limit)
		fmt.Printf("Thread cut: %d of %d messages of this conversation are printed (the one that matched and the newest), %d omitted. Raise --limit, or give --limit 0 for all.\n",
			len(thread), total, total-len(thread))
	}
	if len(c.unlinked) > 0 {
		fmt.Printf("%d other message(s) share the subject but no reply header links them to this conversation; they are listed after it.\n", len(c.unlinked))
	}
	if c.fallback != "" {
		fmt.Printf("Note: %s, so every folder in scope was read.\n", c.fallback)
	}
	if len(c.unread) > 0 {
		fmt.Printf("WARNING: could not read %s, so this conversation may be missing messages.\n", strings.Join(c.unread, ", "))
	}
	if (limit > 0 && total > limit) || len(c.unlinked) > 0 || c.fallback != "" || len(c.unread) > 0 {
		fmt.Println(strings.Repeat("-", 80))
	}
	for _, m := range thread {
		if c.expunged[bareMessageID(m.MessageID)] {
			fmt.Printf("Note: message is marked deleted in %q and not yet compacted; no live copy was found.\n", m.Folder)
		}
		printFullMessage(m, c.bodies[bareMessageID(m.MessageID)])
		fmt.Println(strings.Repeat("-", 80))
	}
	printUnlinked(c.unlinked, limit, profileName)
}

// printUnlinked lists the newest same-subject messages outside the
// conversation, each with the command that reads it.
func printUnlinked(unlinked []MailSummary, limit int, profileName string) {
	if len(unlinked) == 0 {
		return
	}
	fmt.Println("Same subject, not linked by reply headers (a reply from a client that writes none is here):")
	if limit > 0 && len(unlinked) > limit {
		fmt.Printf("  (the newest %d of %d; --limit 0 lists all)\n", limit, len(unlinked))
		unlinked = unlinked[len(unlinked)-limit:]
	}
	for _, m := range unlinked {
		fmt.Printf("  %s  %s  [%s]\n    %s\n", m.Date, m.From, m.Folder, readCommand(m.MessageID, profileName, runtime.GOOS))
	}
}
