package main

import "testing"

func TestPreferFolderMovesIndexedFolderFirst(t *testing.T) {
	boxes := []Mailbox{{Name: "Archive"}, {Name: "INBOX"}, {Name: "Sent"}}
	got := preferFolder(boxes, "Sent")
	want := []string{"Sent", "Archive", "INBOX"}
	for i, w := range want {
		if got[i].Name != w {
			t.Fatalf("position %d: got %q, want %q", i, got[i].Name, w)
		}
	}
}

func TestPreferFolderKeepsOrderWhenFolderUnknown(t *testing.T) {
	boxes := []Mailbox{{Name: "Archive"}, {Name: "INBOX"}}
	got := preferFolder(boxes, "Gone")
	if len(got) != 2 || got[0].Name != "Archive" || got[1].Name != "INBOX" {
		t.Fatalf("order changed for an unknown folder: %v", got)
	}
}
