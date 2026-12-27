package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Junk folders that are no longer checked, and index files left behind.
//
// The client's "check all folders" passes over junk folders, so new junk only
// reaches this computer when the folder itself is set to be checked for new
// mail, and only with its body when it is kept for offline use. A folder that
// loses either setting goes quiet without any error.
//
// A rebuilt folder list also leaves index files with no mailbox behind, which
// look on disk exactly like folders whose mail was never downloaded. The
// client's folder cache records both alike, so only the client's own folder
// list can tell them apart.

const (
	lacksCheckNew = "check_for_new_mail"
	lacksOffline  = "offline_download"
)

// junkGap is a junk folder missing a setting it needs to stay current.
type junkGap struct {
	Folder string   `json:"folder"`
	Lacks  []string `json:"lacks,omitempty"`
	// SavedSearch means the folder is flagged as a saved search, so the client
	// never fetches into it, and no real junk folder has replaced it.
	SavedSearch bool `json:"marked_as_saved_search,omitempty"`
	// SettingsUnknown means the client has not recorded the folder's settings.
	SettingsUnknown bool `json:"settings_unknown,omitempty"`
	// MayBeLeftoverOf names the folder beside it that holds mail, when this one
	// is only an index file and the client was not asked whether it lists it.
	MayBeLeftoverOf string `json:"may_be_leftover_of,omitempty"`
	Accepted        bool   `json:"accepted,omitempty"`
}

// notChecked is true when new mail for the folder does not reach this computer.
func (j junkGap) notChecked() bool {
	if j.SavedSearch {
		return true
	}
	for _, l := range j.Lacks {
		if l == lacksCheckNew {
			return true
		}
	}
	return false
}

// fixable is true when --apply can put the folder right.
func (j junkGap) fixable() bool { return !j.SavedSearch && !j.SettingsUnknown }

func (j junkGap) String() string {
	var what []string
	switch {
	case j.SavedSearch:
		what = append(what, "marked as a saved search")
	case j.SettingsUnknown:
		what = append(what, "settings not recorded yet")
	}
	for _, l := range j.Lacks {
		switch l {
		case lacksCheckNew:
			what = append(what, "not checked for new mail")
		case lacksOffline:
			what = append(what, "not kept for offline use")
		}
	}
	return fmt.Sprintf("%s (%s)", j.Folder, strings.Join(what, ", "))
}

var junkFolderNames = []string{"junk", "spam", "bulk", "bulk mail", "junk mail", "junk e-mail", "junk email"}

// The client makes "Spam-1" when the name "Spam" is already taken on disk.
var folderCopySuffix = regexp.MustCompile(`-[1-9][0-9]?$`)

func folderStem(box string) string {
	return folderCopySuffix.ReplaceAllString(filepath.Base(box), "")
}

func hasJunkName(box string) bool {
	name := strings.ToLower(folderStem(box))
	for _, n := range junkFolderNames {
		if name == n {
			return true
		}
	}
	return false
}

// diskFolder is one summary file of an account and what is recorded about it.
type diskFolder struct {
	msf, box, name string
	rec            folderRecord
	known          bool // the folder cache or the client gave its flags
	onDisk         int64
	bare           bool // an index file with no mailbox beside it
}

// sibling returns another folder of the same name beside f that satisfies ok.
func (f diskFolder) sibling(all []diskFolder, ok func(diskFolder) bool) (diskFolder, bool) {
	for _, o := range all {
		if o.box != f.box && filepath.Dir(o.box) == filepath.Dir(f.box) && folderStem(o.box) == folderStem(f.box) && ok(o) {
			return o, true
		}
	}
	return diskFolder{}, false
}

// junkSettings reports what a junk folder lacks. checksAll is the account's
// "check all folders" setting, which covers a folder the client does not itself
// regard as junk.
func junkSettings(f diskFolder, all []diskFolder, checksAll bool) (junkGap, bool) {
	flagged := f.known && f.rec.flags&folderFlagJunk != 0
	if !flagged && !hasJunkName(f.box) {
		return junkGap{}, false
	}
	j := junkGap{Folder: f.name}
	switch {
	case !f.known:
		j.SettingsUnknown = true
	case f.rec.flags&folderFlagNoSelect != 0:
		return j, false
	case f.rec.flags&folderFlagVirtual != 0:
		// A saved search carries no junk flag. A junk folder that does, and
		// has a real folder beside it, has been replaced.
		_, replaced := f.sibling(all, func(o diskFolder) bool { return !o.known || o.rec.flags&folderFlagVirtual == 0 })
		if !flagged || replaced {
			return j, false
		}
		j.SavedSearch = true
	default:
		if f.rec.flags&folderFlagCheckNew == 0 && (flagged || !checksAll) {
			j.Lacks = append(j.Lacks, lacksCheckNew)
		}
		if f.rec.flags&folderFlagKeptOnDisk == 0 {
			j.Lacks = append(j.Lacks, lacksOffline)
		}
		if len(j.Lacks) == 0 {
			return j, false
		}
	}
	return j, true
}

// canonicalPath resolves the directory of a mailbox path, so that the client's
// spelling of it and tb's compare equal even when the mailbox does not exist.
func canonicalPath(path string) string {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, filepath.Base(path))
}

// listJunkFolders is listFolders for junk folders.
func listJunkFolders(folders []junkGap, limit int) string {
	parts := make([]string, 0, limit+1)
	for i, f := range folders {
		if i >= limit {
			parts = append(parts, fmt.Sprintf("and %d more", len(folders)-limit))
			break
		}
		parts = append(parts, f.String())
	}
	return strings.Join(parts, ", ")
}

// addJunkNotChecked records junk folders whose new mail does not arrive and
// lowers the coverage state to match.
func (c *coverageJSON) addJunkNotChecked(folders []junkGap, next string) {
	var open, accepted []junkGap
	for _, f := range folders {
		if f.Accepted {
			accepted = append(accepted, f)
		} else {
			open = append(open, f)
		}
	}
	reason := func(list []junkGap) string {
		return fmt.Sprintf("%d junk folder(s) are not checked for new mail, so recent mail there may be missing: %s", len(list), listJunkFolders(list, 5))
	}
	if len(folders) > 0 {
		c.JunkNotChecked = append(c.JunkNotChecked, folders...)
		c.Next = next
	}
	if len(accepted) > 0 {
		c.Reasons = append(c.Reasons, reason(accepted))
		if c.State == coverageVerified {
			c.State = coveragePartial
		}
	}
	if len(open) > 0 {
		c.Reasons = append(c.Reasons, reason(open))
		c.State = coverageUnverified
	}
}

// notCheckedJunk picks the folders of a scan that a search has to own up to.
func (s offlineScan) notCheckedJunk() []junkGap {
	var out []junkGap
	for _, j := range s.Junk {
		if j.notChecked() {
			out = append(out, j)
		}
	}
	return out
}
