package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Both ways of answering `tb q --thread`: from the mail files, before anything is
// indexed, and from the index.
func onBothPaths(t *testing.T, run func(t *testing.T, mbox string, ingest bool) queryFixture, check func(t *testing.T, fx queryFixture), mbox string) {
	t.Helper()
	for name, ingest := range map[string]bool{"files": false, "index": true} {
		t.Run(name, func(t *testing.T) {
			check(t, run(t, mbox, ingest))
		})
	}
}

func threadFixture(t *testing.T, mbox string, ingest bool) queryFixture {
	t.Helper()
	fx := newQueryFixture(t)
	writeMbox(t, fx.inbox, mbox)
	if ingest {
		fx.ingest(t)
		mailClientRunningFn = func(Profile) bool { return true }
	}
	return fx
}

// A thread longer than --limit used to be cut to its oldest messages, which
// dropped the reply the search had matched.
func TestLongThreadKeepsTheMatchingMessage(t *testing.T) {
	mbox := ""
	for i := 1; i <= 12; i++ {
		word, headers, subject := "routine", "", "Claim status"
		if i == 2 {
			word = "refused"
		}
		if i > 1 {
			headers, subject = fmt.Sprintf("References: <m1@example.test>\r\nIn-Reply-To: <m%d@example.test>\r\n", i-1), "Re: Claim status"
		}
		mbox += scanMessage(fmt.Sprintf("m%d", i), "clerk@office.example", subject, scanDay.Add(time.Duration(i)*time.Hour), headers, word)
	}
	onBothPaths(t, threadFixture, func(t *testing.T, fx queryFixture) {
		res, _ := fx.query(t, queryRequest{Query: "refused", Thread: true, Limit: 4})
		var got []string
		for _, m := range res.Messages {
			got = append(got, m.MessageID)
		}
		// The match, then the newest, still oldest first.
		want := []string{"<m2@example.test>", "<m10@example.test>", "<m11@example.test>", "<m12@example.test>"}
		if !slices.Equal(got, want) {
			t.Fatalf("ids %q, want %q (notes %q)", got, want, res.Notes)
		}
		if !hasNote(res, "12-message thread") || !hasNote(res, "--limit 4", "8 omitted") {
			t.Fatalf("notes %q", res.Notes)
		}

		res, _ = fx.query(t, queryRequest{Query: "refused", Thread: true, Limit: 1})
		if res.Count != 1 || res.Messages[0].MessageID != "<m2@example.test>" || !hasNote(res, "11 omitted") {
			t.Fatalf("count %d notes %q", res.Count, res.Notes)
		}
	}, mbox)
}

// Automated mail reuses subjects. Sharing one does not make two orders a
// conversation.
func TestSharedSubjectIsNotAThread(t *testing.T) {
	mbox := scanMessage("a", "shop@one.example", "Delivery status", scanDay, "", "parcel for order alpha") +
		scanMessage("b", "shop@two.example", "Delivery status", scanDay.Add(time.Hour), "", "parcel for order beta")
	onBothPaths(t, threadFixture, func(t *testing.T, fx queryFixture) {
		res, _ := fx.query(t, queryRequest{Query: "alpha", Thread: true})
		wantSubjects(t, res, "Delivery status")
		if len(res.SameSubject) != 1 || res.SameSubject[0].MessageID != "<b@example.test>" {
			t.Fatalf("same_subject %+v", res.SameSubject)
		}
		if hasNote(res, "-message thread") || !hasNote(res, "no reply header links", "same_subject") {
			t.Fatalf("notes %q", res.Notes)
		}

		// Both match the search: they are results, and the note says they are
		// not one conversation.
		res, _ = fx.query(t, queryRequest{Query: "parcel", Thread: true})
		if res.Count != 2 || len(res.SameSubject) != 0 || !hasNote(res, "not one conversation") {
			t.Fatalf("count %d same_subject %+v notes %q", res.Count, res.SameSubject, res.Notes)
		}

		// Without --thread nothing is said about threads.
		res, _ = fx.query(t, queryRequest{Query: "alpha"})
		if len(res.SameSubject) != 0 || hasNote(res, "conversation") {
			t.Fatalf("same_subject %+v notes %q", res.SameSubject, res.Notes)
		}
	}, mbox)
}

// Replies to a message the profile does not hold still belong together, and a
// same-subject stranger stays outside.
func TestThreadFollowsReplyHeaders(t *testing.T) {
	mbox := scanMessage("s1", "a@example.test", "Re: Lease", scanDay, "In-Reply-To: <gone@example.test>\r\n", "first answer") +
		scanMessage("s2", "b@example.test", "Re: Lease", scanDay.Add(time.Hour), "References: <gone@example.test>\r\n", "second answer") +
		scanMessage("s3", "c@example.test", "Fwd: Lease", scanDay.Add(2*time.Hour), "In-Reply-To: <s2@example.test>\r\n", "third") +
		scanMessage("z", "d@example.test", "Lease", scanDay.Add(3*time.Hour), "In-Reply-To: <other@example.test>\r\n", "unrelated flat")
	onBothPaths(t, threadFixture, func(t *testing.T, fx queryFixture) {
		res, _ := fx.query(t, queryRequest{Query: "first", Thread: true})
		wantSubjects(t, res, "Re: Lease", "Re: Lease", "Fwd: Lease")
		if len(res.SameSubject) != 1 || res.SameSubject[0].MessageID != "<z@example.test>" || !hasNote(res, "3-message thread") {
			t.Fatalf("same_subject %+v notes %q", res.SameSubject, res.Notes)
		}
	}, mbox)
}

// `tb reply <query>` answers the newest message of the thread. A newer message
// that only shares the subject is someone else.
func TestReplyTargetIgnoresSharedSubject(t *testing.T) {
	fx := threadFixture(t,
		scanMessage("a", "shop@one.example", "Delivery status", scanDay, "", "order alpha")+
			scanMessage("b", "shop@two.example", "Delivery status", scanDay.Add(time.Hour), "", "order beta"), true)
	profile, err := fx.app.resolveProfile(fx.profile)
	if err != nil {
		t.Fatal(err)
	}
	target, err := fx.app.resolveReplyTarget(profile, replyRequest{Query: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if target.MessageID != "<a@example.test>" {
		t.Fatalf("reply would answer %s from %s", target.MessageID, target.From)
	}
}

func TestHeaderMessageIDs(t *testing.T) {
	for in, want := range map[string][]string{
		"<a@x.test> <b@x.test>":                  {"a@x.test", "b@x.test"},
		"a@x.test":                               {"a@x.test"},
		"Your message of Monday <a@x.test>":      {"a@x.test"},
		"your message of Monday, subject: Lease": nil,
		"":                                       nil,
	} {
		if got := headerMessageIDs(in); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The human-readable form keeps the unlinked messages apart too.
func TestSharedSubjectIsListedApartInText(t *testing.T) {
	fx := threadFixture(t,
		scanMessage("a", "shop@one.example", "Delivery status", scanDay, "", "order alpha")+
			scanMessage("b", "shop@two.example", "Delivery status", scanDay.Add(time.Hour), "", "order beta"), false)
	out := captureStdout(t, func() {
		captureLog(t, func() {
			_ = fx.app.agentQuery(queryRequest{Query: "alpha", Profile: fx.profile, Thread: true, NoRefresh: true, Limit: 10})
		})
	})
	results, apart, found := strings.Cut(out, "NOT linked to the thread")
	if !found || strings.Contains(results, "shop@two") || !strings.Contains(apart, "shop@two") {
		t.Fatalf("output:\n%s", out)
	}
}
