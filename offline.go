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

// `tb mail offline`: report the folders whose bodies are not on disk and, with
// --apply, have the mail client keep them for offline use and download them.
//
// The folder flag is the client's state. tb never edits a summary file or
// folderCache.json; it asks a running client through Marionette, its
// remote-control port, which is open only when the client is started for it.

const defaultMarionetteAddr = "127.0.0.1:2828"

type offlineReport struct {
	Profile string              `json:"profile"`
	Gaps    []headersOnlyFolder `json:"folders_without_bodies"`
	// Unmarked folders list no messages now; mail arriving in them would be
	// headers only.
	Unmarked  []string `json:"empty_folders_not_kept_offline"`
	LocalOnly []string `json:"left_alone_local_only_mail"`
	// Applied is present only with --apply.
	Applied *offlineApplied `json:"applied,omitempty"`
	Next    string          `json:"next,omitempty"`
}

// offlineApplied is what the client reports it did. Paths are the client's.
type offlineApplied struct {
	Marked []string `json:"marked_for_offline_use"`
	Queued []string `json:"download_started"`
	// LeftAlone hold mail on disk that the client does not list.
	LeftAlone []string `json:"left_alone_local_only_mail"`
	Failed    []string `json:"failed"`
}

func runOfflineCLI(a *App, args []string) error {
	cmd := flag.NewFlagSet("offline", flag.ContinueOnError)
	profileName := cmd.String("profile", "", "profile name or path")
	account := cmd.String("account", "", "only this account")
	accountShort := cmd.String("ac", "", "alias for --account")
	apply := cmd.Bool("apply", false, "mark the folders for offline use and start the download (default: report only)")
	asJSON := cmd.Bool("json", false, "force JSON output (the default when stdout is not a terminal)")
	text := cmd.Bool("text", false, "force plain text output")
	addr := cmd.String("marionette", defaultMarionetteAddr, "address of the mail client's Marionette port, for --apply")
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
	scan, err := scanOfflineFolders(profile, scope)
	if err != nil {
		return err
	}
	report := offlineReport{
		Profile:   profile.Name,
		Gaps:      append([]headersOnlyFolder{}, scan.Gaps...),
		Unmarked:  append([]string{}, scan.Unmarked...),
		LocalOnly: append([]string{}, scan.LocalOnly...),
	}
	again := offlineCommand(*profileName, acct)
	switch {
	case *apply:
		applied, err := applyOffline(*addr, profile, scope, scan.LocalOnly)
		if err != nil {
			return err
		}
		report.Applied = &applied
		report.Next = again
	case len(report.Gaps) > 0 || len(report.Unmarked) > 0:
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
			if g.Accepted {
				note += " (accepted)"
			}
			fmt.Fprintf(w, "  %s%s\n", g, note)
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
	if r.Applied == nil {
		list("Empty now and not kept offline, so new mail there would be headers only", r.Unmarked)
		list("Left alone: they hold mail that is only on this computer", r.LocalOnly)
	} else {
		list("Marked for offline use", r.Applied.Marked)
		list("Download started", r.Applied.Queued)
		list("Left alone: they hold mail that is only on this computer", r.Applied.LeftAlone)
		list("Download could not be started", r.Applied.Failed)
		if len(r.Applied.Marked)+len(r.Applied.Queued) == 0 {
			fmt.Fprintln(w, "Nothing needed marking or downloading.")
		}
		fmt.Fprintln(w, "Downloads continue inside the client, which saves folder state from time to time and on exit.")
	}
	if r.Next != "" {
		fmt.Fprintf(w, "Next: %s\n", r.Next)
	}
}

// The first script only says which profile and IMAP accounts the client has
// open, so that tb can refuse a client that is running something else.
const offlineProbeScript = `
const {MailServices} = ChromeUtils.importESModule("resource:///modules/MailServices.sys.mjs");
return {
  profile: Services.dirsvc.get("ProfD", Ci.nsIFile).path,
  accounts: MailServices.accounts.allServers.filter(s => s.type == "imap").map(s => s.localPath.path),
};
`

// offlineApplyScript marks every IMAP folder of the chosen accounts, empty ones
// included, so a new account is covered before its first mail arrives.
const offlineApplyScript = `
const [accountDirs, leaveAlone] = arguments;
const {MailServices} = ChromeUtils.importESModule("resource:///modules/MailServices.sys.mjs");
const KEEP = 0x08000000, VIRTUAL = 0x20, NOSELECT = 0x01000000;
const out = {marked_for_offline_use: [], download_started: [], left_alone_local_only_mail: [], failed: []};
const onDisk = file => {
  if (!file.exists()) return 0;
  if (!file.isDirectory()) return file.fileSize;
  const cur = file.clone();
  cur.append("cur");
  return cur.exists() && cur.directoryEntries.hasMoreElements() ? 1 : 0;
};
for (const server of MailServices.accounts.allServers) {
  if (server.type != "imap" || !accountDirs.includes(server.localPath.path)) continue;
  for (const folder of server.rootFolder.descendants) {
    if (folder.flags & (VIRTUAL | NOSELECT)) continue;
    const path = folder.filePath.path;
    const kept = !!(folder.flags & KEEP);
    const listed = folder.getTotalMessages(false);
    const bytes = onDisk(folder.filePath);
    if (!kept && (leaveAlone.includes(path) || (listed <= 0 && bytes > 0))) {
      out.left_alone_local_only_mail.push(path);
      continue;
    }
    if (kept && !(listed > 0 && bytes == 0)) continue;
    if (!kept) {
      folder.setFlag(KEEP);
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

func applyOffline(addr string, profile Profile, scope accountScope, localOnly []string) (offlineApplied, error) {
	var applied offlineApplied
	m, err := dialMarionette(addr)
	var netErr *net.OpError
	if err != nil && !(errors.As(err, &netErr) && netErr.Op == "dial") {
		return applied, fmt.Errorf("%s: %w; nothing was changed", addr, err)
	}
	if err != nil {
		bin := findMailCommand()
		return applied, fmt.Errorf("no mail client is listening on %s (%w). Folders are marked by the client itself: close the running client, start it with `%s --marionette -remote-allow-system-access -profile %s`, run this again, then restart it without those two flags, which let any local program drive it",
			addr, err, strings.Join(bin, " "), shellWord(profile.AbsolutePath))
	}
	defer m.close()

	var probe struct {
		Profile  string   `json:"profile"`
		Accounts []string `json:"accounts"`
	}
	if err := m.run(offlineProbeScript, []any{}, &probe); err != nil {
		return applied, err
	}
	if !sameFile(probe.Profile, profile.AbsolutePath) {
		return applied, fmt.Errorf("the client on %s has another profile open (%s, not %s); nothing was changed", addr, probe.Profile, profile.AbsolutePath)
	}
	wanted := scope.Dirs
	if len(wanted) == 0 {
		if wanted, err = imapAccountDirs(profile); err != nil {
			return applied, err
		}
	}
	dirs := []string{}
	for _, have := range probe.Accounts {
		for _, w := range wanted {
			if sameFile(have, w) {
				dirs = append(dirs, have)
				break
			}
		}
	}
	if len(dirs) == 0 {
		return applied, fmt.Errorf("the client on %s has none of the IMAP accounts in scope; nothing was changed", addr)
	}
	keep := []string{}
	for _, name := range localOnly {
		keep = append(keep, filepath.Join(profile.AbsolutePath, name))
	}
	err = m.run(offlineApplyScript, []any{dirs, keep}, &applied)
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
	_ = conn.SetDeadline(time.Now().Add(marionetteTimeout))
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
