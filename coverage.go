package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Coverage: what a search result is entitled to claim.
//
// An empty result used to mean three different things that all printed the
// same: "the mail is not there", "the index had not caught up with a mailbox
// that holds it", and "the filter named something that matched no folder". A
// watcher waiting for a deadline-critical reply cannot tell those apart, so it
// reports "no reply" while the reply sits in the inbox. Every `tb q` result now
// states which of them it is.

const (
	outcomeMatch      = "match"
	outcomeNoMatch    = "no_match"
	outcomeUnverified = "coverage_unverified"

	coverageVerified   = "verified"
	coverageUnverified = "unverified"
	// coveragePartial: complete except for unreadable mail that the operator
	// has accepted by name.
	coveragePartial = "partial"
)

// errCoverageUnverified makes `tb q` exit 3 after printing its result: nothing
// matched, and tb cannot vouch that the search saw all of the mail in scope.
var errCoverageUnverified = errors.New("no match, and the search could not verify it covered all mail in scope")

type coverageJSON struct {
	// State is "verified" only when every folder in scope was indexed up to its
	// current on-disk contents with nothing unreadable in it, AND the local
	// mail store is known to be kept in step with the server (a running mail
	// client, or a sync that worked).
	State string `json:"state"`
	// Folders and FoldersCurrent count the folders in scope and how many of
	// them the index has fully caught up with.
	Folders        int      `json:"folders_in_scope"`
	FoldersCurrent int      `json:"folders_indexed_current"`
	StaleFolders   []string `json:"stale_folders,omitempty"`
	// Unreadable lists the folders in scope holding messages that could not be
	// parsed, which no search can find.
	Unreadable []unreadableFolder `json:"folders_with_unreadable_messages,omitempty"`
	// Ingest says what this call did to the index before searching.
	Ingest string `json:"ingest"`
	// ServerSync says whether the local mail store is known to match the
	// server: "mail client running", "synced", "skipped (--no-refresh)", or
	// "failed: ...".
	ServerSync string `json:"server_sync"`
	// Reasons lists everything that kept State from "verified".
	Reasons []string `json:"reasons,omitempty"`
}

// Seams for tests: a test host may well be running a mail client, and must
// never launch one.
var (
	mailClientRunningFn = mailClientRunning
	querySyncFn         = func(a *App, p Profile) error { return a.syncProfile(p) }
)

// folderSep joins a stored folder prefix to the folders beneath it.
const folderSep = string(os.PathSeparator)

// accountScope is an --account value resolved against prefs.js.
type accountScope struct {
	Requested string
	Label     string   // the account's primary identity, as results carry it
	Dirs      []string // absolute directories holding its folders
	RelDirs   []string // the same, relative to the profile, as the index stores folders
}

// resolveAccountScope turns any address that names an account (its login, its
// primary identity or any alias identity) into that account's folders. An
// address that names nothing is an error listing what does exist, never an
// empty result.
func resolveAccountScope(profile Profile, email string) (accountScope, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	scope := accountScope{Requested: email}
	if email == "" {
		return scope, nil
	}
	accounts, err := loadAccountInfos(profile)
	if err != nil {
		return scope, fmt.Errorf("read accounts from prefs.js: %w", err)
	}
	var known []string
	for _, acc := range accounts {
		names := append([]string{}, acc.Identities...)
		if strings.Contains(acc.UserName, "@") {
			names = append(names, acc.UserName)
		}
		matched := false
		for _, n := range names {
			if n == email {
				matched = true
			}
		}
		if acc.Label != "" {
			desc := acc.Label
			if len(acc.Identities) > 1 {
				desc += " (also " + strings.Join(acc.Identities[1:], ", ") + ")"
			}
			known = append(known, desc)
		}
		if !matched {
			continue
		}
		if scope.Label == "" {
			scope.Label = acc.Label
		}
		scope.Dirs = append(scope.Dirs, acc.Dir)
		rel, rErr := filepath.Rel(profile.AbsolutePath, acc.Dir)
		if rErr != nil {
			rel = acc.Dir
		}
		// Same form as the folder names the index stores (filepath.Rel, native
		// separators), or the prefix filter matches nothing on Windows.
		scope.RelDirs = append(scope.RelDirs, filepath.Clean(rel))
	}
	if len(scope.Dirs) == 0 {
		sort.Strings(known)
		return scope, fmt.Errorf("no account in profile %s is addressed as %s; accounts: %s", profile.Name, email, strings.Join(known, "; "))
	}
	scope.Dirs = uniqueStrings(scope.Dirs)
	scope.RelDirs = uniqueStrings(scope.RelDirs)
	return scope, nil
}

// canonicalAccount maps any address of an account to the label tb tags that
// account's mail with. Unknown addresses come back unchanged.
func (a *App) canonicalAccount(profile Profile, email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return ""
	}
	if scope, err := resolveAccountScope(profile, email); err == nil && scope.Label != "" {
		return scope.Label
	}
	return email
}

// boxesInScope returns the folders an account scope covers (every folder when
// the scope is empty).
func boxesInScope(boxes []Mailbox, scope accountScope) []Mailbox {
	if len(scope.Dirs) == 0 {
		return boxes
	}
	var out []Mailbox
	for _, b := range boxes {
		for _, d := range scope.Dirs {
			if pathUnderDir(b.Path, d) {
				out = append(out, b)
				break
			}
		}
	}
	return out
}

// folderStates compares each folder's current size and mtime with what the
// index last ingested, and collects the unreadable mail recorded for each. It
// reads metadata only, so it is cheap enough to run on every query.
func folderStates(ctx context.Context, store messageStore, profile Profile, boxes []Mailbox) (stale []string, unreadable []unreadableFolder, err error) {
	fps, err := store.GetMetaPrefix(ctx, fmt.Sprintf("fp|%s|", profile.Name))
	if err != nil {
		return nil, nil, err
	}
	for _, b := range boxes {
		stored := fps[fingerprintKey(profile.Name, b.Path)]
		if d := fingerprintDamage(stored); d.any() {
			unreadable = append(unreadable, unreadableFolder{Folder: b.Name, Messages: d.Messages, Bytes: d.Bytes})
		}
		fi, statErr := os.Stat(b.Path)
		if statErr != nil {
			stale = append(stale, b.Name+" (unreadable)")
			continue
		}
		if !fingerprintCurrent(stored, folderFingerprint(fi.ModTime(), fi.Size())) {
			stale = append(stale, b.Name)
		}
	}
	return stale, unreadable, nil
}

// mailClientRunning reports whether Thunderbird or Betterbird is running for
// this profile. A running client keeps the local mail store in step with the
// server, which is what lets a search without --sync still be complete.
func mailClientRunning(profile Profile) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	self := os.Getpid()
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		exe := strings.ToLower(filepath.Base(args[0]))
		if !strings.Contains(exe, "thunderbird") && !strings.Contains(exe, "betterbird") {
			continue
		}
		if strings.Contains(strings.Join(args, " "), "-contentproc") {
			continue
		}
		// A client started with an explicit profile must be ours; one started
		// without a profile argument runs the default, which we accept.
		explicit := ""
		for i, a := range args {
			if (a == "-profile" || a == "--profile") && i+1 < len(args) {
				explicit = args[i+1]
			}
		}
		if explicit == "" || filepath.Clean(explicit) == filepath.Clean(profile.AbsolutePath) {
			return true
		}
	}
	return false
}

// lastSyncAge reports how long ago tb last ran a mail-client sync that worked
// for this profile.
func lastSyncAge(ctx context.Context, store messageStore, profile Profile) (time.Duration, bool) {
	ts, err := store.GetMeta(ctx, "last_sync."+profile.Name)
	if err != nil || ts == "" {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return 0, false
	}
	return time.Since(t), true
}

func recordSync(ctx context.Context, store messageStore, profile Profile) {
	_ = store.SetMeta(ctx, "last_sync."+profile.Name, time.Now().UTC().Format(time.RFC3339))
}
