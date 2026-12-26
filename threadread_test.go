package main

import (
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// `tb read --thread` over a conversation of n messages in one folder, the reply
// headers chaining each to the one before. Message 2 alone says "refused".
func longThreadFixture(t *testing.T, n int) shellFixture {
	t.Helper()
	fx := newShellFixture(t)
	mbox := ""
	for i := 1; i <= n; i++ {
		word, headers, subject := "routine", "", "Claim status"
		if i == 2 {
			word = "refused"
		}
		if i > 1 {
			headers, subject = fmt.Sprintf("In-Reply-To: <m%d@example.test>\r\n", i-1), "Re: Claim status"
		}
		mbox += scanMessage(fmt.Sprintf("m%d", i), "clerk@office.example", subject, scanDay.Add(time.Duration(i)*time.Minute), headers, word)
	}
	writeMbox(t, fx.inbox, mbox)
	return fx
}

func (fx shellFixture) read(t *testing.T, args ...string) (ids []string, out string) {
	t.Helper()
	cmd := exec.Command(fx.tb, append([]string{"read", "--profile", fx.profile}, args...)...)
	cmd.Env = fx.env
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("tb read %v: %v\n%s", args, err, raw)
	}
	for _, m := range regexp.MustCompile(`(?m)^Message-ID: <([^@]+)@`).FindAllStringSubmatch(string(raw), -1) {
		ids = append(ids, m[1])
	}
	return ids, string(raw)
}

func numbered(from, to int) []string {
	var ids []string
	for i := from; i <= to; i++ {
		ids = append(ids, fmt.Sprintf("m%d", i))
	}
	return ids
}

// Asking for a thread used to print its oldest message alone, because --limit
// defaults to 1.
func TestReadThreadPrintsTheWholeConversation(t *testing.T) {
	fx := longThreadFixture(t, 12)
	for name, args := range map[string][]string{
		"by newest id":  {"--message-id", "<m12@example.test>", "--thread"},
		"by middle id":  {"--message-id", "<m7@example.test>", "--thread"},
		"by text match": {"--folder", "INBOX", "--query", "refused", "--thread"},
	} {
		t.Run(name, func(t *testing.T) {
			ids, out := fx.read(t, args...)
			if !slices.Equal(ids, numbered(1, 12)) || strings.Contains(out, "omitted") {
				t.Fatalf("got %v\n%s", ids, out)
			}
		})
	}
}

func TestReadThreadCutKeepsTheMatchAndTheNewest(t *testing.T) {
	fx := longThreadFixture(t, 12)
	ids, out := fx.read(t, "--message-id", "<m2@example.test>", "--thread", "--limit", "4")
	if want := []string{"m2", "m10", "m11", "m12"}; !slices.Equal(ids, want) {
		t.Fatalf("got %v, want %v\n%s", ids, want, out)
	}
	if !strings.HasPrefix(out, "Thread cut: 4 of 12 messages") || !strings.Contains(out, "8 omitted") {
		t.Fatalf("the cut is not announced:\n%s", out)
	}
	if ids, out := fx.read(t, "--message-id", "<m2@example.test>", "--thread", "--limit", "0"); len(ids) != 12 {
		t.Fatalf("--limit 0: %v\n%s", ids, out)
	}
}

// Without --limit a very long thread is still bounded, and says so.
func TestReadThreadDefaultBound(t *testing.T) {
	fx := longThreadFixture(t, 60)
	ids, out := fx.read(t, "--message-id", "<m2@example.test>", "--thread")
	want := append([]string{"m2"}, numbered(12, 60)...)
	if !slices.Equal(ids, want) || !strings.HasPrefix(out, "Thread cut: 50 of 60 messages") {
		t.Fatalf("got %v\n%.200s", ids, out)
	}
}

// Copies of one message in two folders are one message of the thread, and a
// folder scanned before the match contributes its part.
func TestReadThreadSpansFoldersOnce(t *testing.T) {
	fx := longThreadFixture(t, 3)
	writeMbox(t, fx.second,
		scanMessage("m1", "clerk@office.example", "Claim status", scanDay.Add(time.Minute), "", "routine")+
			scanMessage("m4", "clerk@office.example", "Re: Claim status", scanDay.Add(4*time.Minute), "In-Reply-To: <m3@example.test>\r\n", "closing note"))
	for _, id := range []string{"m1", "m3", "m4"} {
		ids, out := fx.read(t, "--message-id", "<"+id+"@example.test>", "--thread")
		if !slices.Equal(ids, numbered(1, 4)) {
			t.Fatalf("by %s: got %v\n%s", id, ids, out)
		}
	}
}
