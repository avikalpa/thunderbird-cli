package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	// errWaitTimeout means every account and every existing folder was searched,
	// nothing was failing when the deadline came, and no matching sign-in code
	// had arrived. Exit code 1.
	errWaitTimeout = errors.New("timed out waiting for sign-in code")
	// errWaitSearchFailed means something in scope was not searched: an account,
	// a folder or a message. It must never be treated as "no code". Exit code 2.
	errWaitSearchFailed = errors.New("search failed while waiting for sign-in code")
	// errWaitStale means the local mail store is not known to be fresh enough to
	// vouch that no code arrived. Exit code 2.
	errWaitStale = errors.New("mail source is stale; cannot confirm no code arrived")
)

type waitCodeOptions struct {
	Profile   string
	Account   string
	To        string
	From      string
	Query     string
	Folder    string
	Mode      string // auto, imap, local
	Since     time.Time
	Timeout   time.Duration
	Interval  time.Duration
	CodeRegex *regexp.Regexp
}

var (
	contextualOTPRe    = regexp.MustCompile(`(?i)\b(?:sign[- ]?in\s+code|verification\s+code|security\s+code|login\s+code|one[- ]?time\s+(?:code|passcode|password)|passcode|otp|pin|code)\b[^A-Za-z0-9\r\n]{0,24}(?:is\s*[:=]?\s*)?([A-Za-z0-9]{4,10})\b`)
	codeKeywordRe      = regexp.MustCompile(`(?i)\b(?:sign[- ]?in\s+code|verification\s+code|security\s+code|login\s+code|one[- ]?time\s+(?:code|passcode|password)|passcode|otp|pin|code)\b`)
	standaloneLineRe   = regexp.MustCompile(`^\s*(\d{4,8})\s*$`)
	standaloneSixOTPRe = regexp.MustCompile(`\b(\d{6})\b`)
	standaloneOTPRe    = regexp.MustCompile(`\b(\d{6,8})\b`)
)

func hasDigit(s string) bool {
	for _, r := range s {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return false
}

// extractOTPCode pulls a one-time sign-in code from subject or body.
// If custom is provided, its first capture group (or full match) is returned.
func extractOTPCode(subject, body string, custom *regexp.Regexp) (string, bool) {
	if custom != nil {
		for _, src := range []string{subject, body} {
			if m := custom.FindStringSubmatch(src); len(m) > 0 {
				code := m[0]
				if len(m) > 1 && m[1] != "" {
					code = m[1]
				}
				// A pattern that can match nothing has not found a code.
				if code = strings.TrimSpace(code); code != "" {
					return code, true
				}
			}
		}
		return "", false
	}
	for _, src := range []string{subject, body} {
		for _, m := range contextualOTPRe.FindAllStringSubmatch(src, -1) {
			if len(m) > 1 && hasDigit(m[1]) {
				return strings.TrimSpace(m[1]), true
			}
		}
	}
	for _, src := range []string{subject, body} {
		lines := strings.Split(src, "\n")
		for i := 0; i < len(lines); i++ {
			if !codeKeywordRe.MatchString(lines[i]) {
				continue
			}
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == "" {
					continue
				}
				if m := standaloneLineRe.FindStringSubmatch(lines[j]); len(m) > 1 {
					return strings.TrimSpace(m[1]), true
				}
				break
			}
		}
	}
	for _, src := range []string{subject, body} {
		if m := standaloneSixOTPRe.FindStringSubmatch(src); len(m) > 1 {
			return strings.TrimSpace(m[1]), true
		}
	}
	for _, src := range []string{subject, body} {
		if m := standaloneOTPRe.FindStringSubmatch(src); len(m) > 1 {
			return strings.TrimSpace(m[1]), true
		}
	}
	return "", false
}

func matchesWaitCriteria(m MailSummary, opts waitCodeOptions) bool {
	if !opts.Since.IsZero() && !m.When.IsZero() && m.When.Before(opts.Since) {
		return false
	}
	if opts.To != "" {
		wantTo := strings.ToLower(strings.TrimSpace(opts.To))
		if !recipientContainsAddress(m.Recipients, wantTo) {
			return false
		}
	}
	if opts.From != "" {
		wantFrom := strings.ToLower(strings.TrimSpace(opts.From))
		if !strings.Contains(strings.ToLower(m.From), wantFrom) {
			return false
		}
	}
	if opts.Query != "" {
		wantQ := strings.ToLower(strings.TrimSpace(opts.Query))
		blob := strings.ToLower(strings.Join([]string{m.Subject, m.From, m.Snippet, m.Body, m.Search}, " "))
		if !strings.Contains(blob, wantQ) {
			return false
		}
	}
	return true
}

// recipientContainsAddress checks whether a recipient header contains addr as
// a full address token so "user+a@example.test" never matches "user+ab@example.test".
func recipientContainsAddress(recipients, addr string) bool {
	addr = strings.ToLower(strings.TrimSpace(addr))
	if addr == "" {
		return true
	}
	lower := strings.ToLower(recipients)
	start := 0
	for {
		idx := strings.Index(lower[start:], addr)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(addr)
		leftOK := pos == 0 || !isAddrChar(lower[pos-1])
		rightOK := end == len(lower) || !isAddrChar(lower[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
}

func isAddrChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '-' || b == '+' || b == '@'
}

func findMatchingCode(msgs []MailSummary, opts waitCodeOptions) (string, bool) {
	sorted := make([]MailSummary, len(msgs))
	copy(sorted, msgs)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].When.After(sorted[j].When)
	})
	for _, m := range sorted {
		if !matchesWaitCriteria(m, opts) {
			continue
		}
		body := m.Body
		if body == "" {
			body = m.Snippet
		}
		if body == "" {
			body = m.Search
		}
		if code, ok := extractOTPCode(m.Subject, body, opts.CodeRegex); ok {
			return code, true
		}
	}
	return "", false
}

func accountLabel(sa sendAccountConfig) string {
	if sa.Identity.Email != "" {
		return sa.Identity.Email
	}
	if sa.Incoming.Username != "" {
		return sa.Incoming.Username
	}
	return sa.Incoming.Hostname
}

func runWaitCodeCLI(app *App, args []string) error {
	cmd := flag.NewFlagSet("wait-code", flag.ExitOnError)
	profileName := cmd.String("profile", "", "profile name or path")
	account := cmd.String("account", "", "account email (accepts plus-addresses)")
	accountShort := cmd.String("ac", "", "alias for --account")
	to := cmd.String("to", "", "recipient address to match (defaults to --account when set)")
	from := cmd.String("from", "", "sender substring/address to match")
	query := cmd.String("query", "", "optional substring filter against subject/from/body")
	folder := cmd.String("folder", "", "restrict to a specific folder")
	mode := cmd.String("mode", "auto", "poll mode: auto, imap, or local")
	since := cmd.String("since", "", "ignore messages older than this (default: 5m ago); accepts 5m, 1h, today, YYYY-MM-DD")
	timeout := cmd.Duration("timeout", 2*time.Minute, "maximum time to wait for a matching code")
	interval := cmd.Duration("interval", 3*time.Second, "poll interval")
	codeRegex := cmd.String("code-regex", "", "optional Go regex whose first capture group (or full match) is the code")
	cmd.Parse(args)

	acct := strings.TrimSpace(*account)
	if acct == "" {
		acct = strings.TrimSpace(*accountShort)
	}
	recip := strings.TrimSpace(*to)
	if recip == "" && acct != "" {
		recip = acct
	}
	if recip == "" && strings.TrimSpace(*from) == "" && strings.TrimSpace(*query) == "" {
		return fmt.Errorf("%w: specify at least one of --account, --to, --from, or --query", errWaitSearchFailed)
	}

	now := time.Now()
	sinceTime := now.Add(-5 * time.Minute)
	if strings.TrimSpace(*since) != "" {
		t, err := parseTimeSpec(*since, now)
		if err != nil {
			return fmt.Errorf("%w: --since: %v", errWaitSearchFailed, err)
		}
		sinceTime = t
	}

	var re *regexp.Regexp
	if strings.TrimSpace(*codeRegex) != "" {
		compiled, err := regexp.Compile(*codeRegex)
		if err != nil {
			return fmt.Errorf("%w: --code-regex: %v", errWaitSearchFailed, err)
		}
		re = compiled
	}

	opts := waitCodeOptions{
		Profile:   *profileName,
		Account:   acct,
		To:        recip,
		From:      strings.TrimSpace(*from),
		Query:     strings.TrimSpace(*query),
		Folder:    strings.TrimSpace(*folder),
		Mode:      strings.ToLower(strings.TrimSpace(*mode)),
		Since:     sinceTime,
		Timeout:   *timeout,
		Interval:  *interval,
		CodeRegex: re,
	}
	code, err := app.waitCode(context.Background(), opts)
	if err != nil {
		return err
	}
	// Exit 0 promises a code on stdout.
	if _, err := fmt.Println(code); err != nil {
		return fmt.Errorf("%w: print code: %v", errWaitSearchFailed, err)
	}
	return nil
}

func listIMAPAccounts(profile Profile) ([]sendAccountConfig, error) {
	prefsPath := filepath.Join(profile.AbsolutePath, "prefs.js")
	prefs, err := parsePrefs(prefsPath)
	if err != nil {
		return nil, fmt.Errorf("read prefs: %w", err)
	}
	accountIDs := splitCSV(prefs["mail.accountmanager.accounts"])
	if len(accountIDs) == 0 {
		return nil, fmt.Errorf("no configured accounts in %s", prefsPath)
	}
	var out []sendAccountConfig
	seen := map[string]bool{}
	defaultAccount := strings.TrimSpace(prefs["mail.accountmanager.defaultaccount"])
	for _, accountID := range orderedAccounts(accountIDs, defaultAccount) {
		serverID := strings.TrimSpace(prefs[fmt.Sprintf("mail.account.%s.server", accountID)])
		if serverID == "" {
			continue
		}
		serverType := strings.ToLower(strings.TrimSpace(prefs[fmt.Sprintf("mail.server.%s.type", serverID)]))
		if serverType != "imap" {
			continue
		}
		incoming := buildServerConfig(prefs, "mail.server", serverID)
		if incoming.Hostname == "" {
			continue
		}
		if incoming.Port == 0 {
			incoming.Port = defaultPort(incoming.Hostname, true)
		}
		key := strings.ToLower(fmt.Sprintf("%s:%d:%s", incoming.Hostname, incoming.Port, incoming.Username))
		if seen[key] {
			continue
		}
		seen[key] = true
		var identity identityConfig
		var outgoing serverConfig
		if ids := splitCSV(prefs[fmt.Sprintf("mail.account.%s.identities", accountID)]); len(ids) > 0 {
			id := strings.TrimSpace(ids[0])
			identity = identityConfig{
				ID:         id,
				Email:      strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.useremail", id)]),
				FullName:   strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.fullName", id)]),
				SMTPServer: strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.smtpServer", id)]),
				SentFolder: strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.fcc_folder", id)]),
			}
			if identity.SMTPServer == "" {
				identity.SMTPServer = strings.TrimSpace(prefs["mail.smtp.defaultserver"])
			}
			if identity.SMTPServer != "" {
				outgoing = buildServerConfig(prefs, "mail.smtpserver", identity.SMTPServer)
				if outgoing.Port == 0 {
					outgoing.Port = defaultPort(outgoing.Hostname, false)
				}
			}
		}
		out = append(out, sendAccountConfig{
			Profile:  profile,
			Identity: identity,
			Incoming: incoming,
			Outgoing: outgoing,
		})
	}
	return out, nil
}

// popAccountNames lists the POP3 accounts of a profile. They receive mail that
// no IMAP poll can see.
func popAccountNames(profile Profile) []string {
	prefs, err := parsePrefs(filepath.Join(profile.AbsolutePath, "prefs.js"))
	if err != nil {
		return nil
	}
	var out []string
	for _, accountID := range splitCSV(prefs["mail.accountmanager.accounts"]) {
		serverID := strings.TrimSpace(prefs["mail.account."+accountID+".server"])
		if serverID == "" || !strings.EqualFold(strings.TrimSpace(prefs["mail.server."+serverID+".type"]), "pop3") {
			continue
		}
		name := serverPrefUsername(prefs, "mail.server", serverID)
		if ids := splitCSV(prefs["mail.account."+accountID+".identities"]); len(ids) > 0 {
			if email := strings.TrimSpace(prefs["mail.identity."+strings.TrimSpace(ids[0])+".useremail"]); email != "" {
				name = email
			}
		}
		if name == "" {
			name = accountID
		}
		out = append(out, name)
	}
	return out
}

func (a *App) waitCode(ctx context.Context, opts waitCodeOptions) (string, error) {
	// Everything, including reading the profile, runs under --timeout.
	return waitForCode(ctx, opts, func(context.Context) ([]waitSource, error) {
		return a.waitSources(opts)
	})
}

// waitSources works out what has to be searched: the IMAP accounts in scope, or
// the local mail store when there is no server to ask.
func (a *App) waitSources(opts waitCodeOptions) ([]waitSource, error) {
	profile, err := a.resolveProfile(opts.Profile)
	if err != nil {
		return nil, err
	}
	acctScope, err := resolveAccountScope(profile, opts.Account)
	if err != nil {
		return nil, err
	}
	mode := opts.Mode
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "imap", "local":
	default:
		return nil, fmt.Errorf("unknown --mode %q (use auto, imap, or local)", mode)
	}

	var sendAccts []sendAccountConfig
	var unpollable []string
	if mode != "local" {
		lookup := acctScope.Label
		resolved := false
		if lookup != "" {
			if sa, sErr := resolveSendAccount(profile, lookup); sErr == nil && sa.Incoming.Hostname != "" {
				sendAccts = []sendAccountConfig{sa}
				resolved = true
			} else if mode == "imap" {
				if sErr != nil {
					return nil, sErr
				}
				return nil, fmt.Errorf("no IMAP server configured for account %s", lookup)
			}
		} else if toBase := stripPlusAddress(opts.To); toBase != "" {
			if sa, sErr := resolveSendAccount(profile, toBase); sErr == nil && sa.Incoming.Hostname != "" {
				sendAccts = []sendAccountConfig{sa}
				resolved = true
			}
		}
		if !resolved && acctScope.Label == "" {
			accts, lErr := listIMAPAccounts(profile)
			if lErr == nil && len(accts) > 0 {
				sendAccts = accts
				unpollable = popAccountNames(profile)
			} else if mode == "imap" {
				if lErr != nil {
					return nil, lErr
				}
				return nil, fmt.Errorf("no IMAP servers configured in profile %s", profile.Name)
			}
		}
	}

	if len(sendAccts) == 0 {
		return []waitSource{a.localWaitSource(profile, acctScope, opts)}, nil
	}
	var sources []waitSource
	for _, sa := range sendAccts {
		sources = append(sources, imapWaitSource(sa, opts))
	}
	for _, name := range unpollable {
		sources = append(sources, waitSource{name: name, round: func(_ context.Context, r *waitReporter) {
			r.sourceFailed(errors.New("POP3 account, which cannot be polled (--mode local searches the local store)"))
		}})
	}
	return sources, nil
}
