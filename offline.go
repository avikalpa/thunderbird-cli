package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	flag "github.com/spf13/pflag"
)

// `tb mail offline`: report the folders whose bodies are not on disk and the
// junk folders that are not checked for new mail and, with --apply, have the
// mail client keep them for offline use, check them and download them.
//
// The folder flag is the client's state. tb never edits a summary file or
// folderCache.json; it asks a running client through Marionette, its
// remote-control port, which is open only when the client is started for it.
// When that port answers, the report also asks the client which folders it
// lists, which changes nothing.

const defaultMarionetteAddr = "127.0.0.1:2828"

type offlineReport struct {
	Profile string              `json:"profile"`
	Gaps    []headersOnlyFolder `json:"folders_without_bodies"`
	// Unmarked folders list no messages now; mail arriving in them would be
	// headers only.
	Unmarked  []string `json:"empty_folders_not_kept_offline"`
	LocalOnly []string `json:"left_alone_local_only_mail"`
	// Junk lists the junk folders missing a setting they need.
	Junk []junkGap `json:"junk_folders_missing_settings"`
	// Unlisted index files are left over: the client does not list them.
	Unlisted []string `json:"index_files_not_listed_by_client"`
	// ClientAsked is set when a running client supplied its folder list. Without
	// it, a leftover index file cannot be told from a folder without bodies.
	ClientAsked bool     `json:"client_asked"`
	Notes       []string `json:"notes,omitempty"`
	// Applied is present only with --apply.
	Applied *offlineApplied `json:"applied,omitempty"`
	Next    string          `json:"next,omitempty"`
}

// offlineApplied is what the client reports it did. Paths are the client's.
type offlineApplied struct {
	Marked []string `json:"marked_for_offline_use"`
	Queued []string `json:"download_started"`
	// Checked are the junk folders now set to be checked for new mail.
	Checked []string `json:"set_to_check_for_new_mail"`
	// LeftAlone hold mail on disk that the client does not list.
	LeftAlone []string `json:"left_alone_local_only_mail"`
	Failed    []string `json:"failed"`
}

func runOfflineCLI(a *App, args []string) error {
	cmd := flag.NewFlagSet("offline", flag.ContinueOnError)
	profileName := cmd.String("profile", "", "profile name or path")
	account := cmd.String("account", "", "only this account")
	accountShort := cmd.String("ac", "", "alias for --account")
	apply := cmd.Bool("apply", false, "mark folders for offline use, set junk folders to be checked for new mail and start the download (default: report only)")
	asJSON := cmd.Bool("json", false, "force JSON output (the default when stdout is not a terminal)")
	text := cmd.Bool("text", false, "force plain text output")
	addr := cmd.String("marionette", defaultMarionetteAddr, "address of the mail client's Marionette port")
	if err := cmd.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if cmd.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", cmd.Arg(0))
	}
	acct := *account
	if acct == "" {
		acct = *accountShort
	}

	profile, err := a.resolveProfile(*profileName)
	if err != nil {
		return err
	}
	scope, err := resolveAccountScope(profile, acct)
	if err != nil {
		return err
	}
	client, clientErr := openMailClient(*addr, profile)
	if client != nil {
		defer client.close()
	}
	var notes []string
	var netErr *net.OpError
	listening := !(errors.As(clientErr, &netErr) && netErr.Op == "dial")
	switch {
	case clientErr == nil:
	case *apply && listening:
		return fmt.Errorf("%s: %w; nothing was changed", *addr, clientErr)
	case *apply:
		bin := findMailCommand()
		return fmt.Errorf("no mail client is listening on %s (%w). Folders are marked by the client itself: close the running client, start it with `%s --marionette -remote-allow-system-access -profile %s`, run this again, then restart it without those two flags, which let any local program drive it",
			*addr, clientErr, strings.Join(bin, " "), shellWord(profile.AbsolutePath))
	case listening:
		notes = append(notes, fmt.Sprintf("the client on %s was not asked: %v", *addr, clientErr))
	}
	var view *clientFolders
	if client != nil {
		view = client.folders
	}
	scan, err := scanFolders(profile, scope, view)
	if err != nil {
		return err
	}
	report := offlineReport{
		Profile:     profile.Name,
		Gaps:        append([]headersOnlyFolder{}, scan.Gaps...),
		Unmarked:    append([]string{}, scan.Unmarked...),
		LocalOnly:   append([]string{}, scan.LocalOnly...),
		Junk:        append([]junkGap{}, scan.Junk...),
		Unlisted:    append([]string{}, scan.Unlisted...),
		ClientAsked: client != nil,
		Notes:       notes,
	}
	fixable := len(report.Gaps) > 0 || len(report.Unmarked) > 0
	for _, j := range report.Junk {
		fixable = fixable || j.fixable()
	}
	again := offlineCommand(*profileName, acct)
	switch {
	case *apply:
		applied, err := client.apply(profile, scope, scan.LocalOnly)
		if err != nil {
			return err
		}
		report.Applied = &applied
		report.Next = again
	case fixable:
		report.Next = again + " --apply"
	}

	if wantJSON(*asJSON) || (!*text && !stdoutIsTerminal()) {
		if err := emitJSON(report); err != nil {
			return err
		}
	} else {
		printOfflineReport(os.Stdout, report)
	}
	if report.Applied != nil && len(report.Applied.Failed) > 0 {
		return fmt.Errorf("the client could not start %d download(s)", len(report.Applied.Failed))
	}
	return nil
}

// leftoverNote does not say which of the two files is the live one: only the
// client's folder list can.
func leftoverNote(beside string) string {
	return " (only an index file, and " + beside + " beside it holds mail; the client was not asked which it lists)"
}

func printOfflineReport(w io.Writer, r offlineReport) {
	if len(r.Gaps) == 0 {
		fmt.Fprintln(w, "No folder lists messages that are missing their bodies on disk.")
	} else {
		if r.Applied != nil {
			fmt.Fprintln(w, "Before this run, searches did not cover all of:")
		} else {
			fmt.Fprintln(w, "Searches do not cover all of these folders:")
		}
		for _, g := range r.Gaps {
			note := ""
			if g.MarkedOffline {
				note += " (marked, not downloaded yet)"
			}
			if g.MayBeLeftoverOf != "" {
				note += leftoverNote(g.MayBeLeftoverOf)
			}
			if g.Accepted {
				note += " (accepted)"
			}
			fmt.Fprintf(w, "  %s%s\n", g, note)
		}
	}
	if len(r.Junk) > 0 {
		title := "Junk folders missing a setting, so new junk may never reach this computer"
		if r.Applied != nil {
			title = "Junk folders that were missing a setting before this run"
		}
		fmt.Fprintf(w, "%s (%d):\n", title, len(r.Junk))
		for _, j := range r.Junk {
			note := ""
			if j.MayBeLeftoverOf != "" {
				note += leftoverNote(j.MayBeLeftoverOf)
			}
			if j.Accepted {
				note += " (accepted)"
			}
			fmt.Fprintf(w, "  %s%s\n", j, note)
		}
	}
	list := func(title string, names []string) {
		if len(names) == 0 {
			return
		}
		fmt.Fprintf(w, "%s (%d):\n", title, len(names))
		for _, n := range names {
			fmt.Fprintf(w, "  %s\n", n)
		}
	}
	list("Leftover index files with no mail, which the client does not list (nothing to fetch; tb does not remove them)", r.Unlisted)
	if r.Applied == nil {
		list("Empty now and not kept offline, so new mail there would be headers only", r.Unmarked)
		list("Left alone: they hold mail that is only on this computer", r.LocalOnly)
	} else {
		list("Marked for offline use", r.Applied.Marked)
		list("Set to be checked for new mail", r.Applied.Checked)
		list("Download started", r.Applied.Queued)
		list("Left alone: they hold mail that is only on this computer", r.Applied.LeftAlone)
		list("Download could not be started", r.Applied.Failed)
		if len(r.Applied.Marked)+len(r.Applied.Checked)+len(r.Applied.Queued) == 0 {
			fmt.Fprintln(w, "Nothing needed marking or downloading.")
		}
		fmt.Fprintln(w, "Downloads continue inside the client, which saves folder state from time to time and on exit.")
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "Note: %s\n", n)
	}
	if r.Next != "" {
		fmt.Fprintf(w, "Next: %s\n", r.Next)
	}
}

// The first script only reads: which profile and IMAP accounts the client has
// open, so that tb can refuse a client that is running something else; what the
// client calls each folder flag tb uses; and the folders it lists.
const offlineProbeScript = `
const {MailServices} = ChromeUtils.importESModule("resource:///modules/MailServices.sys.mjs");
const F = Ci.nsMsgFolderFlags;
const servers = MailServices.accounts.allServers.filter(s => s.type == "imap");
const folders = [];
for (const server of servers) {
  for (const folder of server.rootFolder.descendants) folders.push({path: folder.filePath.path, flags: folder.flags});
}
return {
  profile: Services.dirsvc.get("ProfD", Ci.nsIFile).path,
  accounts: servers.map(s => s.localPath.path),
  flags: {Mail: F.Mail, Virtual: F.Virtual, ImapNoselect: F.ImapNoselect, Offline: F.Offline, CheckNew: F.CheckNew, Junk: F.Junk},
  folders,
};
`

// offlineApplyScript marks every IMAP folder of the chosen accounts, empty ones
// included, so a new account is covered before its first mail arrives, and sets
// junk folders to be checked. Flags are only ever named, never numbered.
const offlineApplyScript = `
const [accountDirs, leaveAlone, junkNames] = arguments;
const {MailServices} = ChromeUtils.importESModule("resource:///modules/MailServices.sys.mjs");
const {Virtual, ImapNoselect, Offline, CheckNew, Junk} = Ci.nsMsgFolderFlags;
if (![Virtual, ImapNoselect, Offline, CheckNew, Junk].every(v => Number.isInteger(v) && v)) {
  throw new Error("this client does not name a folder flag tb needs");
}
const out = {marked_for_offline_use: [], set_to_check_for_new_mail: [], download_started: [], left_alone_local_only_mail: [], failed: []};
const onDisk = file => {
  if (!file.exists()) return 0;
  if (!file.isDirectory()) return file.fileSize;
  const cur = file.clone();
  cur.append("cur");
  return cur.exists() && cur.directoryEntries.hasMoreElements() ? 1 : 0;
};
const isJunk = folder => !!(folder.flags & Junk) ||
  junkNames.includes(folder.filePath.leafName.replace(/-[1-9][0-9]?$/, "").toLowerCase());
for (const server of MailServices.accounts.allServers) {
  if (server.type != "imap" || !accountDirs.includes(server.localPath.path)) continue;
  for (const folder of server.rootFolder.descendants) {
    if (folder.flags & (Virtual | ImapNoselect)) continue;
    const path = folder.filePath.path;
    const kept = !!(folder.flags & Offline);
    const listed = folder.getTotalMessages(false);
    const bytes = onDisk(folder.filePath);
    if (!kept && (leaveAlone.includes(path) || (listed <= 0 && bytes > 0))) {
      out.left_alone_local_only_mail.push(path);
      continue;
    }
    const check = isJunk(folder) && !(folder.flags & CheckNew);
    if (check) {
      folder.setFlag(CheckNew);
      out.set_to_check_for_new_mail.push(path);
    }
    if (kept && !(listed > 0 && bytes == 0)) continue;
    if (!kept) {
      folder.setFlag(Offline);
      out.marked_for_offline_use.push(path);
    }
    try {
      folder.downloadAllForOffline(null, null);
      out.download_started.push(path);
    } catch (e) {
      out.failed.push(path + ": " + e.name);
    }
  }
}
return out;
`

// clientFolders is what a running client says it lists.
type clientFolders struct {
	accounts []string
	flags    map[string]int64 // by canonical mailbox path
}

// covers is true when the client listed folders for this account. An account it
// names with no folder at all says nothing about which files are left over.
func (c *clientFolders) covers(dir string) bool {
	if c == nil {
		return false
	}
	for _, have := range c.accounts {
		if !sameFile(have, dir) {
			continue
		}
		root := dir
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			root = resolved
		}
		root += string(filepath.Separator)
		for path := range c.flags {
			if strings.HasPrefix(path, root) {
				return true
			}
		}
	}
	return false
}

// mailClient is a session with a client that has the wanted profile open.
type mailClient struct {
	m       *marionette
	addr    string
	folders *clientFolders
}

func (c *mailClient) close() { c.m.close() }

// openMailClient connects and reads. It refuses a client with another profile,
// or one whose folder flags differ from the values tb reads off the disk.
func openMailClient(addr string, profile Profile) (*mailClient, error) {
	m, err := dialMarionette(addr)
	if err != nil {
		return nil, err
	}
	var probe struct {
		Profile  string           `json:"profile"`
		Accounts []string         `json:"accounts"`
		Flags    map[string]int64 `json:"flags"`
		Folders  []struct {
			Path  string `json:"path"`
			Flags int64  `json:"flags"`
		} `json:"folders"`
	}
	if err := m.run(offlineProbeScript, []any{}, &probe); err != nil {
		m.close()
		return nil, err
	}
	if !sameFile(probe.Profile, profile.AbsolutePath) {
		m.close()
		return nil, fmt.Errorf("the client on %s has another profile open (%s, not %s)", addr, probe.Profile, profile.AbsolutePath)
	}
	for name, want := range map[string]int64{
		"Mail": folderFlagMail, "Virtual": folderFlagVirtual, "ImapNoselect": folderFlagNoSelect,
		"Offline": folderFlagKeptOnDisk, "CheckNew": folderFlagCheckNew, "Junk": folderFlagJunk,
	} {
		if probe.Flags[name] != want {
			m.close()
			return nil, fmt.Errorf("the client's folder flag %s is %#x and tb expects %#x", name, probe.Flags[name], want)
		}
	}
	view := &clientFolders{accounts: probe.Accounts, flags: map[string]int64{}}
	for _, f := range probe.Folders {
		view.flags[canonicalPath(f.Path)] = f.Flags
	}
	return &mailClient{m: m, addr: addr, folders: view}, nil
}

func (c *mailClient) apply(profile Profile, scope accountScope, localOnly []string) (offlineApplied, error) {
	var applied offlineApplied
	wanted := scope.Dirs
	if len(wanted) == 0 {
		var err error
		if wanted, err = imapAccountDirs(profile); err != nil {
			return applied, err
		}
	}
	dirs := []string{}
	for _, have := range c.folders.accounts {
		for _, w := range wanted {
			if sameFile(have, w) {
				dirs = append(dirs, have)
				break
			}
		}
	}
	if len(dirs) == 0 {
		return applied, fmt.Errorf("the client on %s has none of the IMAP accounts in scope; nothing was changed", c.addr)
	}
	keep := []string{}
	for _, name := range localOnly {
		keep = append(keep, filepath.Join(profile.AbsolutePath, name))
	}
	err := c.m.run(offlineApplyScript, []any{dirs, keep, junkFolderNames}, &applied)
	return applied, err
}

func sameFile(a, b string) bool {
	ai, aErr := os.Stat(a)
	bi, bErr := os.Stat(b)
	if aErr != nil || bErr != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return os.SameFile(ai, bi)
}

// marionette is the few commands of the protocol tb needs. Each packet is a
// length, a colon and that many bytes of JSON.
type marionette struct {
	conn net.Conn
	r    *bufio.Reader
	id   int
}

const marionetteTimeout = 2 * time.Minute

func dialMarionette(addr string) (*marionette, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	m := &marionette{conn: conn, r: bufio.NewReader(conn)}
	// The port greets at once; do not hold up a report for one that does not.
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := m.packet(); err != nil { // the server's greeting
		conn.Close()
		return nil, fmt.Errorf("not a Marionette port: %w", err)
	}
	if _, err := m.command("WebDriver:NewSession", map[string]any{}); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := m.command("Marionette:SetContext", map[string]any{"value": "chrome"}); err != nil {
		conn.Close()
		return nil, err
	}
	return m, nil
}

// close ends the session and leaves the client running.
func (m *marionette) close() {
	_, _ = m.command("WebDriver:DeleteSession", map[string]any{})
	_ = m.conn.Close()
}

const marionetteMaxPacket = 8 << 20

func (m *marionette) packet() ([]byte, error) {
	head, err := m.r.ReadString(':')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSuffix(head, ":"))
	if err != nil || n < 0 || n > marionetteMaxPacket {
		return nil, fmt.Errorf("bad packet length %q", head)
	}
	buf := make([]byte, n)
	_, err = io.ReadFull(m.r, buf)
	return buf, err
}

func (m *marionette) command(name string, params any) (json.RawMessage, error) {
	m.id++
	msg, err := json.Marshal([]any{0, m.id, name, params})
	if err != nil {
		return nil, err
	}
	_ = m.conn.SetDeadline(time.Now().Add(marionetteTimeout))
	if _, err := fmt.Fprintf(m.conn, "%d:%s", len(msg), msg); err != nil {
		return nil, err
	}
	raw, err := m.packet()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var reply []json.RawMessage
	if err := json.Unmarshal(raw, &reply); err != nil || len(reply) != 4 {
		return nil, fmt.Errorf("%s: unexpected reply", name)
	}
	if string(reply[2]) != "null" {
		return nil, fmt.Errorf("%s: %s", name, reply[2])
	}
	return reply[3], nil
}

// run executes a script with the client's own privileges and decodes what it
// returns.
func (m *marionette) run(script string, args []any, into any) error {
	raw, err := m.command("WebDriver:ExecuteScript", map[string]any{"script": script, "args": args, "sandbox": "system"})
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, &struct {
		Value any `json:"value"`
	}{into})
}
