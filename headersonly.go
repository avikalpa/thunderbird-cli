package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Folders with headers and no message bodies.
//
// An IMAP folder that is not kept for offline use (the client's default for
// Junk, Trash and Bin, and for most folders of a newly added account) has its
// headers in the folder's .msf summary and nothing, or only some of it, in the
// mailbox file. tb reads mailbox files, so those messages are not searched at
// all, and the folder must not count towards "nothing found".

// Folder flag bits, as the mail client stores them. tb only reads these: a flag
// is always set by the client, through its own named constants, and a client
// whose values differ from these is refused (see offline.go).
const (
	folderFlagMail       = 0x00000004
	folderFlagVirtual    = 0x00000020
	folderFlagNoSelect   = 0x01000000
	folderFlagKeptOnDisk = 0x08000000 // "Offline": keep message bodies
	folderFlagCheckNew   = 0x20000000
	folderFlagJunk       = 0x40000000
)

const (
	problemNoBodies   = "no_bodies"
	problemNotOffline = "not_kept_offline"
)

// headersOnlyFolder is a folder holding messages whose bodies may not be on
// disk, and which a search therefore did not see.
type headersOnlyFolder struct {
	Folder string `json:"folder"`
	// Messages is how many messages the client lists in the folder.
	Messages int `json:"messages"`
	// Problem is "no_bodies" (nothing on disk) or "not_kept_offline" (some
	// bodies may be on disk, but the client does not fetch new ones).
	Problem string `json:"problem"`
	// MayBeLeftoverOf names the folder beside it that holds mail, when this one
	// is only an index file and the client was not asked whether it lists it.
	// It still counts as a gap: such a file has often turned out to be real.
	MayBeLeftoverOf string `json:"may_be_leftover_of,omitempty"`
	// MarkedOffline means the folder is already marked, and the download has
	// not happened yet.
	MarkedOffline bool `json:"marked_for_offline_use"`
	// Accepted is set when TB_ACCEPT_HEADERS_ONLY names the folder.
	Accepted bool `json:"accepted,omitempty"`
}

func (h headersOnlyFolder) String() string {
	if h.Problem == problemNotOffline {
		return fmt.Sprintf("%s (%d listed, not kept offline)", h.Folder, h.Messages)
	}
	return fmt.Sprintf("%s (%d listed, no bodies)", h.Folder, h.Messages)
}

// offlineScan is what the profile says about its IMAP folders on disk.
type offlineScan struct {
	// Gaps hold messages a search may not have seen.
	Gaps []headersOnlyFolder
	// Unmarked list no messages now and are not kept offline, so mail that
	// arrives in them would be headers only.
	Unmarked []string
	// LocalOnly hold mail on disk that the client does not list on the server.
	// Marking such a folder could rewrite it, so tb leaves them alone.
	LocalOnly []string
	// Junk holds the junk folders missing a setting they need.
	Junk []junkGap
	// Unlisted are index files with no mailbox that the client, asked, does not
	// list as folders. They are not gaps.
	Unlisted []string
}

// imapAccountDirs returns the directories of the configured IMAP accounts.
// Folders left behind by a removed account are not synced by anyone and are not
// reported.
func imapAccountDirs(profile Profile) ([]string, error) {
	prefs, err := parsePrefs(filepath.Join(profile.AbsolutePath, "prefs.js"))
	if err != nil {
		return nil, err
	}
	imapRoot := filepath.Join(profile.AbsolutePath, "ImapMail")
	var out []string
	for _, acc := range splitCSV(prefs["mail.accountmanager.accounts"]) {
		server := prefs[fmt.Sprintf("mail.account.%s.server", acc)]
		dir := accountServerDir(profile, prefs, server)
		if dir == "" {
			continue
		}
		switch prefs[fmt.Sprintf("mail.server.%s.type", server)] {
		case "imap":
		case "":
			if !pathUnderDir(dir, imapRoot) {
				continue
			}
		default:
			continue
		}
		out = append(out, filepath.Clean(dir))
	}
	return uniqueStrings(out), nil
}

type folderRecord struct {
	flags    int64
	messages int64
}

// loadFolderCache reads folderCache.json, the client's per-folder record of
// flags and counts, keyed by the path of each folder's summary file.
func loadFolderCache(profile Profile) (map[string]folderRecord, error) {
	raw, err := os.ReadFile(filepath.Join(profile.AbsolutePath, "folderCache.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries map[string]map[string]any
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("folderCache.json: %w", err)
	}
	num := func(v any) int64 {
		switch n := v.(type) {
		case float64:
			return int64(n)
		case string:
			i, _ := strconv.ParseInt(n, 10, 64)
			return i
		}
		return 0
	}
	out := make(map[string]folderRecord, len(entries))
	for path, e := range entries {
		total := num(e["totalMsgs"]) // -1 when the client never counted
		if total < 0 {
			total = 0
		}
		total += num(e["pendingMsgs"])
		out[filepath.Clean(path)] = folderRecord{
			flags:    num(e["flags"]),
			messages: max(total, num(e["serverTotal"]), 0),
		}
	}
	return out, nil
}

var (
	morkNumMsgsColumn = regexp.MustCompile(`\(([0-9A-F]+)=numMsgs\)`)
)

// summaryMessageCount reads the message count out of a .msf summary, for a
// folder the client has not yet written to folderCache.json (a new account).
// The format appends changes, so the last value wins.
func summaryMessageCount(msf string) int64 {
	raw, err := os.ReadFile(msf)
	if err != nil {
		return 0
	}
	col := morkNumMsgsColumn.FindSubmatch(raw)
	if col == nil {
		return 0
	}
	values := regexp.MustCompile(`\(\^`+string(col[1])+`=([0-9a-fA-F]+)\)`).FindAllSubmatch(raw, -1)
	if len(values) == 0 {
		return 0
	}
	n, err := strconv.ParseInt(string(values[len(values)-1][1]), 16, 64)
	if err != nil {
		return 0
	}
	return n
}

// localMailBytes is how much mail a folder holds on disk, for both the single
// file and the one-file-per-message stores.
func localMailBytes(box string) int64 {
	fi, err := os.Stat(box)
	if err != nil {
		return 0
	}
	if !fi.IsDir() {
		return fi.Size()
	}
	var total int64
	for _, sub := range []string{"cur", "new"} {
		entries, err := os.ReadDir(filepath.Join(box, sub))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if info, err := e.Info(); err == nil && !e.IsDir() {
				total += info.Size()
			}
		}
	}
	return total
}

// scanOfflineFolders looks at every folder summary of the IMAP accounts in
// scope. It reads folderCache.json once and a few summaries at most, so it is
// cheap enough to run on every search. It reads only.
func scanOfflineFolders(profile Profile, scope accountScope) (offlineScan, error) {
	return scanFolders(profile, scope, nil)
}

// scanFolders is scanOfflineFolders with, when a running client was asked, the
// client's own list of folders and their flags, which outrank the folder cache.
func scanFolders(profile Profile, scope accountScope, client *clientFolders) (offlineScan, error) {
	var scan offlineScan
	dirs, err := imapAccountDirs(profile)
	if errors.Is(err, fs.ErrNotExist) {
		return scan, nil // no prefs.js: no accounts to vouch for
	}
	if err != nil {
		return scan, err
	}
	cache, err := loadFolderCache(profile)
	if err != nil {
		return scan, err
	}
	checksAll, err := checkAllFolderDirs(profile)
	if err != nil {
		return scan, err
	}
	inScope := func(dir string) bool {
		if len(scope.Dirs) == 0 {
			return true
		}
		for _, d := range scope.Dirs {
			if filepath.Clean(d) == dir {
				return true
			}
		}
		return false
	}
	for _, dir := range dirs {
		if !inScope(dir) {
			continue
		}
		folders, err := readDiskFolders(profile, dir, cache)
		if err != nil {
			return scan, fmt.Errorf("read folders: %w", err)
		}
		classifyFolders(&scan, folders, client, client.covers(dir), checksAll[dir])
	}
	sort.Slice(scan.Gaps, func(i, j int) bool { return scan.Gaps[i].Folder < scan.Gaps[j].Folder })
	sort.Slice(scan.Junk, func(i, j int) bool { return scan.Junk[i].Folder < scan.Junk[j].Folder })
	sort.Strings(scan.Unmarked)
	sort.Strings(scan.LocalOnly)
	sort.Strings(scan.Unlisted)
	accepted := acceptedHeadersOnly()
	for i := range scan.Gaps {
		scan.Gaps[i].Accepted = accepted[filepath.Clean(scan.Gaps[i].Folder)]
	}
	for i := range scan.Junk {
		scan.Junk[i].Accepted = accepted[filepath.Clean(scan.Junk[i].Folder)]
	}
	return scan, nil
}

// readDiskFolders lists the folder summaries under one account directory.
func readDiskFolders(profile Profile, dir string, cache map[string]folderRecord) ([]diskFolder, error) {
	var out []diskFolder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			if strings.HasSuffix(d.Name(), ".mozmsgs") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".msf") {
			return nil
		}
		f := diskFolder{msf: path, box: strings.TrimSuffix(path, ".msf")}
		name, rErr := filepath.Rel(profile.AbsolutePath, f.box)
		if rErr != nil {
			name = f.box
		}
		f.name = name
		f.rec, f.known = cache[filepath.Clean(path)]
		f.onDisk = localMailBytes(f.box)
		_, sErr := os.Stat(f.box)
		f.bare = errors.Is(sErr, fs.ErrNotExist)
		out = append(out, f)
		return nil
	})
	return out, err
}

// classifyFolders sorts one account's folders into a scan. asked means the
// client has given its folder list for this account.
func classifyFolders(scan *offlineScan, folders []diskFolder, client *clientFolders, asked, checksAll bool) {
	listed := make([]bool, len(folders))
	for i := range folders {
		if !asked {
			continue
		}
		if flags, ok := client.flags[canonicalPath(folders[i].box)]; ok {
			folders[i].rec.flags, folders[i].known, listed[i] = flags, true, true
		}
	}
	for i, f := range folders {
		if asked && !listed[i] && f.bare {
			scan.Unlisted = append(scan.Unlisted, f.name)
			continue
		}
		leftoverOf := ""
		if !asked && f.bare {
			if o, ok := f.sibling(folders, func(o diskFolder) bool { return !o.bare }); ok {
				leftoverOf = o.name
			}
		}
		// A mailbox the client does not list is not a folder it could check.
		if !asked || listed[i] {
			if j, ok := junkSettings(f, folders, checksAll); ok {
				j.MayBeLeftoverOf = leftoverOf
				scan.Junk = append(scan.Junk, j)
			}
		}
		rec := f.rec
		if f.known && rec.flags&(folderFlagVirtual|folderFlagNoSelect) != 0 {
			continue
		}
		if f.onDisk == 0 && rec.messages == 0 {
			rec.messages = summaryMessageCount(f.msf)
		}
		marked := f.known && rec.flags&folderFlagKeptOnDisk != 0
		gap := headersOnlyFolder{Folder: f.name, Messages: int(rec.messages), MarkedOffline: marked, MayBeLeftoverOf: leftoverOf}
		switch {
		case rec.messages > 0 && f.onDisk == 0:
			gap.Problem = problemNoBodies
			scan.Gaps = append(scan.Gaps, gap)
		case !f.known:
			// No flags recorded and mail on disk: nothing to claim.
		case rec.messages > 0 && !marked:
			gap.Problem = problemNotOffline
			scan.Gaps = append(scan.Gaps, gap)
		case !marked && f.onDisk > 0:
			scan.LocalOnly = append(scan.LocalOnly, f.name)
		case !marked && rec.flags&folderFlagMail != 0:
			scan.Unmarked = append(scan.Unmarked, f.name)
		}
	}
}

// checkAllFolderDirs names the account directories for which the client checks
// every folder, junk and trash excepted, for new mail.
func checkAllFolderDirs(profile Profile) (map[string]bool, error) {
	prefs, err := parsePrefs(filepath.Join(profile.AbsolutePath, "prefs.js"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, acc := range splitCSV(prefs["mail.accountmanager.accounts"]) {
		server := prefs[fmt.Sprintf("mail.account.%s.server", acc)]
		dir := accountServerDir(profile, prefs, server)
		value, set := prefs[fmt.Sprintf("mail.server.%s.check_all_folders_for_new", server)]
		if !set {
			value = prefs["mail.server.default.check_all_folders_for_new"]
		}
		if dir != "" && value == "true" {
			out[filepath.Clean(dir)] = true
		}
	}
	return out, nil
}

// acceptedHeadersOnly is the operator's list of folders known to lack bodies,
// which must not by themselves make every empty answer exit 3.
func acceptedHeadersOnly() map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Split(os.Getenv("TB_ACCEPT_HEADERS_ONLY"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			out[filepath.Clean(name)] = true
		}
	}
	return out
}

// offlineCommand is the next command for a search that met headers-only
// folders, repeating the profile and account the search was given.
func offlineCommand(profileName, account string) string {
	cmd := "tb mail offline"
	if profileName != "" {
		cmd += " --profile " + shellWord(profileName)
	}
	if account != "" {
		cmd += " --account " + shellWord(account)
	}
	return cmd
}

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

func shellWord(s string) string {
	if plainShellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// listFolders names folders in a sentence without letting a whole account
// flood it.
func listFolders(folders []headersOnlyFolder, limit int) string {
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

// addHeadersOnly records folders without bodies in a coverage block, lowers its
// state to match and sets the next command.
func (c *coverageJSON) addHeadersOnly(folders []headersOnlyFolder, next string) {
	if len(folders) == 0 {
		return
	}
	var open, accepted []headersOnlyFolder
	for _, f := range folders {
		if f.Accepted {
			accepted = append(accepted, f)
		} else {
			open = append(open, f)
		}
	}
	c.HeadersOnly = append(c.HeadersOnly, folders...)
	c.Next = next
	reason := func(list []headersOnlyFolder) string {
		return fmt.Sprintf("%d folder(s) list messages whose bodies are not all on disk, so those were not searched: %s", len(list), listFolders(list, 5))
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

// checkBodies adds the headers-only folders of the scope, and the junk folders
// that are not checked for new mail, to a coverage block.
// Not being able to look is itself a gap.
func (c *coverageJSON) checkBodies(profile Profile, scope accountScope, next string) {
	scan, err := scanOfflineFolders(profile, scope)
	if err != nil {
		c.Reasons = append(c.Reasons, fmt.Sprintf("could not check which folders have message bodies on disk: %v", err))
		c.State = coverageUnverified
		return
	}
	c.addHeadersOnly(scan.Gaps, next)
	c.addJunkNotChecked(scan.notCheckedJunk(), next)
}

// headersOnlyWarnings is the plain-text form for the commands that have no
// coverage block. folderLike narrows it the way it narrowed the search.
func headersOnlyWarnings(profile Profile, profileName, account, folderLike string) []string {
	scope, err := resolveAccountScope(profile, account)
	if err != nil {
		log.Printf("warn: could not resolve %s: %v", account, err)
		return nil
	}
	scan, err := scanOfflineFolders(profile, scope)
	if err != nil {
		return []string{fmt.Sprintf("WARNING: could not check which folders have message bodies on disk: %v", err)}
	}
	needle := strings.ToLower(folderLike)
	var gaps []headersOnlyFolder
	for _, g := range scan.Gaps {
		if strings.Contains(strings.ToLower(g.Folder), needle) {
			gaps = append(gaps, g)
		}
	}
	var junk []junkGap
	for _, j := range scan.notCheckedJunk() {
		if !j.Accepted && strings.Contains(strings.ToLower(j.Folder), needle) {
			junk = append(junk, j)
		}
	}
	var out []string
	if len(gaps) > 0 {
		out = append(out, fmt.Sprintf("WARNING: %d folder(s) list messages whose bodies are not all on disk; this search did not cover those: %s.\nNext: %s",
			len(gaps), listFolders(gaps, 5), offlineCommand(profileName, account)))
	}
	if len(junk) > 0 {
		out = append(out, fmt.Sprintf("WARNING: %d junk folder(s) are not checked for new mail, so recent mail there may be missing: %s.\nNext: %s",
			len(junk), listJunkFolders(junk, 5), offlineCommand(profileName, account)))
	}
	return out
}

// printNothingFound ends a listing or lookup that came up empty, followed by
// the folders it could not have seen into.
func printNothingFound(line string, profile Profile, account, folderLike string) {
	gaps := headersOnlyWarnings(profile, profile.Name, account, folderLike)
	fmt.Println(onlyWhatWasRead(line, gaps))
	for _, g := range gaps {
		fmt.Println(g)
	}
}

// onlyWhatWasRead qualifies a "nothing found" line when there is mail the
// search could not have seen.
func onlyWhatWasRead(line string, gaps []string) string {
	if len(gaps) == 0 {
		return line
	}
	return strings.TrimSuffix(line, ".") + " in the mail tb could read."
}
