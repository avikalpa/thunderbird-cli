package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-sasl"
)

var errDirectSendUnsupported = errors.New("direct headless send unsupported for this account")

var decryptLoginSecret = decryptNSSSecret
var appendPasswordSentCopy = appendSentMessagePassword

const exitCodePostSendFailed = 3

type smtpAcceptedError struct{ err error }

func (e *smtpAcceptedError) Error() string { return e.err.Error() }
func (e *smtpAcceptedError) Unwrap() error { return e.err }

// postSendError marks a failure that happened after SMTP accepted the message
// (for example, reading the IMAP credential for Sent append, appending to Sent,
// or polling --verify). Callers use it to report delivery with a distinct exit
// code and JSON delivered=true so automation never re-sends a delivered message.
type postSendError struct {
	Result sendResult
	Err    error
}

func (e *postSendError) Error() string {
	return e.Err.Error()
}

func (e *postSendError) Unwrap() error {
	return e.Err
}

const (
	googleOAuthIssuer    = "accounts.google.com"
	yahooOAuthIssuer     = "login.yahoo.com"
	microsoftOAuthIssuer = "login.microsoftonline.com"
	authMethodPassword   = 3
	authMethodEncrypted  = 4
	smtpTrySSLAlwaysTLS  = 3
	smtpTrySSLStartTLS   = 2
	smtpTrySSLNever      = 1
	socketTypeAlwaysTLS  = 3
	socketTypeStartTLS   = 2
	socketTypePlain      = 1
)

var providerConfigs = map[string]oauthProviderConfig{
	googleOAuthIssuer: {
		Name:          "Google",
		Hostname:      "oauth://accounts.google.com",
		ClientID:      "406964657835-aq8lmia8j95dhl1a2bvharmfk3t1hgqj.apps.googleusercontent.com",
		ClientSecret:  "kSmqreRr0qwBWJgbf5Y-PjSU",
		TokenEndpoint: "https://www.googleapis.com/oauth2/v3/token",
	},
	yahooOAuthIssuer: {
		Name:          "Yahoo",
		Hostname:      "oauth://login.yahoo.com",
		ClientID:      "dj0yJmk9NUtCTWFMNVpTaVJmJmQ9WVdrOVJ6UjVTa2xJTXpRbWNHbzlNQS0tJnM9Y29uc3VtZXJzZWNyZXQmeD0yYw--",
		ClientSecret:  "f2de6a30ae123cdbc258c15e0812799010d589cc",
		TokenEndpoint: "https://api.login.yahoo.com/oauth2/get_token",
	},
	microsoftOAuthIssuer: {
		Name:          "Microsoft",
		Hostname:      "oauth://login.microsoftonline.com",
		ClientID:      "9e5f94bc-e8a4-4e73-b8be-63364c29d753",
		TokenEndpoint: "https://login.microsoftonline.com/common/oauth2/v2.0/token",
	},
}

type identityConfig struct {
	ID         string
	Email      string
	FullName   string
	SMTPServer string
	SentFolder string
}

type serverConfig struct {
	ID         string
	Hostname   string
	Port       int
	Username   string
	AuthMethod int
	TrySSL     int
	SocketType int
	Issuer     string
	Scope      string
}

type sendAccountConfig struct {
	Profile  Profile
	Identity identityConfig
	Incoming serverConfig
	Outgoing serverConfig
}

type loginStore struct {
	Logins []savedLogin `json:"logins"`
}

type savedLogin struct {
	Hostname          string `json:"hostname"`
	EncryptedUsername string `json:"encryptedUsername"`
	EncryptedPassword string `json:"encryptedPassword"`
	HTTPRealm         string `json:"httpRealm"`
	FormSubmitURL     string `json:"formSubmitURL"`
}

type googleTokenResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int    `json:"expires_in"`
	TokenType        string `json:"token_type"`
	RefreshToken     string `json:"refresh_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

type xoauth2SASLClient struct {
	Username string
	Token    string
}

type oauthProviderConfig struct {
	Name          string
	Hostname      string
	ClientID      string
	ClientSecret  string
	TokenEndpoint string
}

// composeRequest carries everything a single outgoing message needs. It exists
// so that adding a header (reply threading, and whatever comes next) does not
// mean threading another positional argument through five call sites.
type composeRequest struct {
	To         string
	Cc         string
	From       string
	Subject    string
	Body       string
	InReplyTo  string
	References string
}

// threaded reports whether this message claims a place in an existing thread.
// The isolated-profile fallback cannot honour those headers, so callers check
// this before degrading to it.
func (r composeRequest) threaded() bool {
	return strings.TrimSpace(r.InReplyTo) != "" || strings.TrimSpace(r.References) != ""
}

// sendResult is the evidence that a send actually happened. Headless send used
// to print nothing and return 0, which made a successful send indistinguishable
// from a no-op and caused a duplicate mail to a support ticket.
type sendResult struct {
	MessageID  string
	Transport  string
	Server     string
	From       string
	Recipients []string
	SentCopy   string
}

func (a *App) sendHeadlessly(profile Profile, req composeRequest) (sendResult, error) {
	account, err := resolveSendAccount(profile, req.From)
	if err != nil {
		return sendResult{}, err
	}
	switch directSendProvider(account) {
	case "google", "yahoo", "microsoft":
		return sendOAuthMessage(account, req)
	}
	if supportsPasswordDirectSend(account) {
		return sendPasswordMessage(account, req)
	}
	return sendResult{}, fmt.Errorf("%w: %s", errDirectSendUnsupported, account.Identity.Email)
}

func resolveSendAccount(profile Profile, from string) (sendAccountConfig, error) {
	prefsPath := filepath.Join(profile.AbsolutePath, "prefs.js")
	prefs, err := parsePrefs(prefsPath)
	if err != nil {
		return sendAccountConfig{}, fmt.Errorf("read prefs: %w", err)
	}

	accountIDs := splitCSV(prefs["mail.accountmanager.accounts"])
	if len(accountIDs) == 0 {
		return sendAccountConfig{}, fmt.Errorf("no configured accounts in %s", prefsPath)
	}

	identityID, accountID, err := pickIdentity(prefs, accountIDs, from)
	if err != nil {
		return sendAccountConfig{}, err
	}
	serverID := prefs[fmt.Sprintf("mail.account.%s.server", accountID)]
	if serverID == "" {
		return sendAccountConfig{}, fmt.Errorf("account %s has no incoming server", accountID)
	}

	identity := identityConfig{
		ID:         identityID,
		Email:      strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.useremail", identityID)]),
		FullName:   strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.fullName", identityID)]),
		SMTPServer: strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.smtpServer", identityID)]),
		SentFolder: strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.fcc_folder", identityID)]),
	}
	if identity.Email == "" {
		return sendAccountConfig{}, fmt.Errorf("identity %s has no useremail", identityID)
	}
	if identity.SMTPServer == "" {
		identity.SMTPServer = strings.TrimSpace(prefs["mail.smtp.defaultserver"])
	}
	if identity.SMTPServer == "" {
		return sendAccountConfig{}, fmt.Errorf("identity %s has no smtp server", identityID)
	}

	incoming := buildServerConfig(prefs, "mail.server", serverID)
	outgoing := buildServerConfig(prefs, "mail.smtpserver", identity.SMTPServer)
	if incoming.Hostname == "" {
		return sendAccountConfig{}, fmt.Errorf("incoming server %s has no hostname", incoming.ID)
	}
	if outgoing.Hostname == "" {
		return sendAccountConfig{}, fmt.Errorf("smtp server %s has no hostname", outgoing.ID)
	}
	if incoming.Port == 0 {
		incoming.Port = defaultPort(incoming.Hostname, true)
	}
	if outgoing.Port == 0 {
		outgoing.Port = defaultPort(outgoing.Hostname, false)
	}

	return sendAccountConfig{
		Profile:  profile,
		Identity: identity,
		Incoming: incoming,
		Outgoing: outgoing,
	}, nil
}

func pickIdentity(prefs map[string]string, accountIDs []string, from string) (identityID, accountID string, err error) {
	want := strings.ToLower(strings.TrimSpace(from))
	defaultAccount := strings.TrimSpace(prefs["mail.accountmanager.defaultaccount"])

	for _, accID := range orderedAccounts(accountIDs, defaultAccount) {
		identityIDs := splitCSV(prefs[fmt.Sprintf("mail.account.%s.identities", accID)])
		for _, id := range identityIDs {
			email := strings.ToLower(strings.TrimSpace(prefs[fmt.Sprintf("mail.identity.%s.useremail", id)]))
			if email == "" {
				continue
			}
			if want == "" {
				return id, accID, nil
			}
			if email == want {
				return id, accID, nil
			}
		}
	}
	if want != "" {
		return "", "", fmt.Errorf("no configured identity matches %q", from)
	}
	return "", "", fmt.Errorf("no usable Thunderbird/Betterbird identity found")
}

func orderedAccounts(accountIDs []string, defaultAccount string) []string {
	if defaultAccount == "" {
		return accountIDs
	}
	seen := map[string]struct{}{}
	out := []string{defaultAccount}
	seen[defaultAccount] = struct{}{}
	for _, accID := range accountIDs {
		if _, ok := seen[accID]; ok {
			continue
		}
		out = append(out, accID)
	}
	return out
}

func buildServerConfig(prefs map[string]string, prefix, id string) serverConfig {
	return serverConfig{
		ID:         id,
		Hostname:   strings.TrimSpace(prefs[fmt.Sprintf("%s.%s.hostname", prefix, id)]),
		Port:       atoiDefault(prefs[fmt.Sprintf("%s.%s.port", prefix, id)], 0),
		Username:   serverPrefUsername(prefs, prefix, id),
		AuthMethod: atoiDefault(prefs[fmt.Sprintf("%s.%s.authMethod", prefix, id)], 0),
		TrySSL:     atoiDefault(prefs[fmt.Sprintf("%s.%s.try_ssl", prefix, id)], 0),
		SocketType: atoiDefault(prefs[fmt.Sprintf("%s.%s.socketType", prefix, id)], 0),
		Issuer:     strings.TrimSpace(prefs[fmt.Sprintf("%s.%s.oauth2.issuer", prefix, id)]),
		Scope:      strings.TrimSpace(prefs[fmt.Sprintf("%s.%s.oauth2.scope", prefix, id)]),
	}
}

// serverPrefUsername reads the server login name from prefs.js. Thunderbird
// writes mail.server.<id>.userName (camelCase) for incoming servers and
// mail.smtpserver.<id>.username (lowercase) for SMTP servers.
func serverPrefUsername(prefs map[string]string, prefix, id string) string {
	keys := []string{"username", "userName"}
	if prefix == "mail.server" {
		keys = []string{"userName", "username"}
	}
	for _, key := range keys {
		if v := strings.TrimSpace(prefs[fmt.Sprintf("%s.%s.%s", prefix, id, key)]); v != "" {
			return v
		}
	}
	return ""
}

func directSendProvider(account sendAccountConfig) string {
	switch issuer := strings.ToLower(strings.TrimSpace(account.Outgoing.Issuer)); issuer {
	case googleOAuthIssuer:
		return "google"
	case yahooOAuthIssuer:
		return "yahoo"
	case microsoftOAuthIssuer:
		return "microsoft"
	}
	switch issuer := strings.ToLower(strings.TrimSpace(account.Incoming.Issuer)); issuer {
	case googleOAuthIssuer:
		return "google"
	case yahooOAuthIssuer:
		return "yahoo"
	case microsoftOAuthIssuer:
		return "microsoft"
	}
	return ""
}

func supportsPasswordDirectSend(account sendAccountConfig) bool {
	if directSendProvider(account) != "" || !nssDirectSendCompiled() {
		return false
	}
	return supportsStoredPasswordAuth(account.Outgoing.AuthMethod)
}

func supportsStoredPasswordAuth(authMethod int) bool {
	switch authMethod {
	case 0, authMethodPassword, authMethodEncrypted:
		return true
	default:
		return false
	}
}

func sendPasswordMessage(account sendAccountConfig, req composeRequest) (sendResult, error) {
	rawMsg, recipients, messageID, err := buildOutgoingMessage(account, req)
	if err != nil {
		return sendResult{}, err
	}
	res := sendResult{
		MessageID:  messageID,
		Transport:  "smtp+password",
		Server:     fmt.Sprintf("%s:%d", account.Outgoing.Hostname, account.Outgoing.Port),
		From:       account.Identity.Email,
		Recipients: recipients,
	}

	smtpUser, smtpPassword, err := loadStoredLoginCredential(account.Profile.AbsolutePath, "smtp", account.Outgoing.Hostname, account.Outgoing.Username)
	if err != nil {
		return sendResult{}, err
	}
	var quitErr error
	if err := smtpSendPassword(account, smtpUser, smtpPassword, rawMsg, recipients); err != nil {
		var accepted *smtpAcceptedError
		if !errors.As(err, &accepted) {
			return sendResult{}, err
		}
		quitErr = err
	}

	// Past this point the mail IS out. Any later failure must report the
	// Message-ID alongside the error so the caller never re-sends blind.
	imapUser, imapPassword, err := loadStoredLoginCredential(account.Profile.AbsolutePath, "imap", account.Incoming.Hostname, account.Incoming.Username)
	if err != nil {
		return res, &postSendError{
			Result: res,
			Err:    fmt.Errorf("message sent (Message-ID %s) but reading the IMAP credential failed: %w", messageID, err),
		}
	}
	sentBox := sentMailboxName(account.Identity.SentFolder)
	if err := appendPasswordSentCopy(account, imapUser, imapPassword, rawMsg); err != nil {
		return res, &postSendError{
			Result: res,
			Err:    fmt.Errorf("message sent (Message-ID %s) but failed to append to %q: %w", messageID, sentBox, err),
		}
	}
	res.SentCopy = fmt.Sprintf("appended to %s", sentBox)
	if quitErr != nil {
		return res, &postSendError{Result: res, Err: fmt.Errorf("message sent (Message-ID %s), but %w", messageID, quitErr)}
	}
	return res, nil
}

func loadStoredLoginCredential(profilePath, scheme, host, wantUsername string) (string, string, error) {
	store, err := loadLogins(profilePath)
	if err != nil {
		return "", "", err
	}

	wantHost := loginStoreHostname(scheme, host)
	wantUser := wantUsername
	if wantUser == "" {
		return "", "", fmt.Errorf("no stored %s credential for %s: configured username is blank", scheme, host)
	}
	type candidate struct {
		username string
		password string
	}
	var hostMatches []candidate

	for _, login := range store.Logins {
		if !strings.EqualFold(strings.TrimSpace(login.Hostname), wantHost) {
			continue
		}
		username, err := decryptLoginSecret(profilePath, login.EncryptedUsername)
		if err != nil {
			return "", "", fmt.Errorf("decrypt stored %s username for %s: %w", scheme, host, err)
		}
		password, err := decryptLoginSecret(profilePath, login.EncryptedPassword)
		if err != nil {
			return "", "", fmt.Errorf("decrypt stored %s password for %s: %w", scheme, host, err)
		}
		password = strings.TrimSpace(password)
		hostMatches = append(hostMatches, candidate{username: username, password: password})
		if username == wantUser {
			return username, password, nil
		}
	}

	if len(hostMatches) == 0 {
		return "", "", fmt.Errorf("no stored %s credential for %s", scheme, host)
	}
	return "", "", fmt.Errorf("no stored %s credential for %s matches %s", scheme, host, wantUsername)
}

func loginStoreHostname(scheme, host string) string {
	return fmt.Sprintf("%s://%s", strings.ToLower(strings.TrimSpace(scheme)), strings.ToLower(strings.TrimSpace(host)))
}

var oauthSendRefreshToken = oauthRefreshToken
var oauthSendAccessToken = refreshAccessToken
var oauthSendSMTP = smtpSendXOAUTH2
var oauthSendAppend = appendSentMessage

func sendOAuthMessage(account sendAccountConfig, req composeRequest) (sendResult, error) {
	refreshToken, err := oauthSendRefreshToken(account)
	if err != nil {
		return sendResult{}, err
	}
	accessToken, err := oauthSendAccessToken(account, refreshToken)
	if err != nil {
		return sendResult{}, err
	}
	rawMsg, recipients, messageID, err := buildOutgoingMessage(account, req)
	if err != nil {
		return sendResult{}, err
	}
	res := sendResult{
		MessageID:  messageID,
		Transport:  "smtp+oauth2",
		Server:     fmt.Sprintf("%s:%d", account.Outgoing.Hostname, account.Outgoing.Port),
		From:       account.Identity.Email,
		Recipients: recipients,
	}
	var quitErr error
	if err := oauthSendSMTP(account, accessToken, rawMsg, recipients); err != nil {
		var accepted *smtpAcceptedError
		if !errors.As(err, &accepted) {
			return sendResult{}, err
		}
		quitErr = err
	}

	// Past this point the mail IS out; report the Message-ID with any error.
	sentBox := sentMailboxName(account.Identity.SentFolder)
	if shouldAppendSentMessage(account) {
		if err := oauthSendAppend(account, accessToken, rawMsg); err != nil {
			return res, &postSendError{
				Result: res,
				Err:    fmt.Errorf("message sent (Message-ID %s) but failed to append to %q: %w", messageID, sentBox, err),
			}
		}
		res.SentCopy = fmt.Sprintf("appended to %s", sentBox)
	} else {
		res.SentCopy = "Sent copy handled by the provider"
	}
	if quitErr != nil {
		return res, &postSendError{Result: res, Err: fmt.Errorf("message sent (Message-ID %s), but %w; %s", messageID, quitErr, res.SentCopy)}
	}
	return res, nil
}

func oauthRefreshToken(account sendAccountConfig) (string, error) {
	provider, ok := oauthConfigForAccount(account)
	if !ok {
		return "", fmt.Errorf("%w: %s", errDirectSendUnsupported, account.Identity.Email)
	}
	profilePath := account.Profile.AbsolutePath
	store, err := loadLogins(profilePath)
	if err != nil {
		return "", err
	}
	want := strings.ToLower(strings.TrimSpace(account.Outgoing.Username))
	for _, login := range store.Logins {
		if login.Hostname != provider.Hostname {
			continue
		}
		decodedUser, err := decryptNSSSecret(profilePath, login.EncryptedUsername)
		if err != nil {
			return "", fmt.Errorf("decrypt %s OAuth username: %w", provider.Name, err)
		}
		if strings.ToLower(strings.TrimSpace(decodedUser)) != want {
			continue
		}
		refresh, err := decryptNSSSecret(profilePath, login.EncryptedPassword)
		if err != nil {
			return "", fmt.Errorf("decrypt %s refresh token for %s: %w", provider.Name, account.Outgoing.Username, err)
		}
		return strings.TrimSpace(refresh), nil
	}
	return "", fmt.Errorf("no %s OAuth token stored for %s", provider.Name, account.Outgoing.Username)
}

func loadLogins(profilePath string) (loginStore, error) {
	var store loginStore
	data, err := os.ReadFile(filepath.Join(profilePath, "logins.json"))
	if err != nil {
		return store, fmt.Errorf("read logins.json: %w", err)
	}
	if err := json.Unmarshal(data, &store); err != nil {
		return store, fmt.Errorf("parse logins.json: %w", err)
	}
	return store, nil
}

func refreshAccessToken(account sendAccountConfig, refreshToken string) (string, error) {
	return refreshAccessTokenContext(context.Background(), account, refreshToken)
}

func refreshAccessTokenContext(ctx context.Context, account sendAccountConfig, refreshToken string) (string, error) {
	provider, ok := oauthConfigForAccount(account)
	if !ok {
		return "", fmt.Errorf("%w: %s", errDirectSendUnsupported, account.Identity.Email)
	}
	form := url.Values{
		"client_id":     {provider.ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	if provider.ClientSecret != "" {
		form.Set("client_secret", provider.ClientSecret)
	}
	if scope := oauthScopeForAccount(account); scope != "" {
		form.Set("scope", scope)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("build %s token request: %w", provider.Name, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("refresh %s token: %w", provider.Name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read %s token response: %w", provider.Name, err)
	}
	var token googleTokenResponse
	if err := json.Unmarshal(body, &token); err != nil {
		return "", fmt.Errorf("decode %s token response: %w", provider.Name, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if token.Error != "" {
			return "", fmt.Errorf("refresh %s token: %s: %s", provider.Name, token.Error, token.ErrorDescription)
		}
		return "", fmt.Errorf("refresh %s token: %s", provider.Name, strings.TrimSpace(string(body)))
	}
	if token.AccessToken == "" {
		return "", fmt.Errorf("refresh %s token returned no access token", provider.Name)
	}
	return token.AccessToken, nil
}

func oauthConfigForAccount(account sendAccountConfig) (oauthProviderConfig, bool) {
	for _, issuer := range []string{account.Outgoing.Issuer, account.Incoming.Issuer} {
		if cfg, ok := providerConfigs[strings.ToLower(strings.TrimSpace(issuer))]; ok {
			return cfg, true
		}
	}
	return oauthProviderConfig{}, false
}

func shouldAppendSentMessage(account sendAccountConfig) bool {
	// Outlook/Office 365 stores a Sent copy server-side for SMTP submission,
	// so an explicit IMAP append creates duplicates.
	return directSendProvider(account) != "microsoft"
}

func oauthScopeForAccount(account sendAccountConfig) string {
	for _, scope := range []string{account.Outgoing.Scope, account.Incoming.Scope} {
		scope = strings.TrimSpace(scope)
		if scope != "" {
			return scope
		}
	}
	return ""
}

func buildOutgoingMessage(account sendAccountConfig, req composeRequest) ([]byte, []string, string, error) {
	toAddrs, err := parseAddressListCSV(req.To)
	if err != nil {
		return nil, nil, "", fmt.Errorf("parse --to: %w", err)
	}
	ccAddrs, err := parseAddressListCSV(req.Cc)
	if err != nil {
		return nil, nil, "", fmt.Errorf("parse --cc: %w", err)
	}
	fromAddr := &mail.Address{Name: account.Identity.FullName, Address: account.Identity.Email}
	recipients := flattenAddresses(toAddrs, ccAddrs)
	if len(recipients) == 0 {
		return nil, nil, "", fmt.Errorf("no recipients specified")
	}

	var buf bytes.Buffer
	writeHeader := func(name, value string) {
		if value == "" {
			return
		}
		buf.WriteString(name)
		buf.WriteString(": ")
		buf.WriteString(value)
		buf.WriteString("\r\n")
	}

	messageID := newMessageID(account.Identity.Email)
	inReplyTo := normalizeMessageIDList(req.InReplyTo)
	references := normalizeMessageIDList(req.References)
	// RFC 5322: a reply's References is the parent's References plus the
	// parent's Message-ID. With only --in-reply-to given, the parent ID alone
	// is the correct minimal chain, and it is what mail clients thread on.
	if references == "" {
		references = inReplyTo
	}

	writeHeader("Date", time.Now().Format(time.RFC1123Z))
	writeHeader("Message-ID", messageID)
	writeHeader("From", fromAddr.String())
	writeHeader("To", joinAddressHeader(toAddrs))
	if len(ccAddrs) > 0 {
		writeHeader("Cc", joinAddressHeader(ccAddrs))
	}
	if req.Subject != "" {
		writeHeader("Subject", mime.QEncoding.Encode("utf-8", req.Subject))
	}
	writeHeader("In-Reply-To", inReplyTo)
	writeHeader("References", references)
	writeHeader("MIME-Version", "1.0")
	writeHeader("Content-Type", `text/plain; charset="utf-8"`)
	writeHeader("Content-Transfer-Encoding", "quoted-printable")
	buf.WriteString("\r\n")

	qp := quotedprintable.NewWriter(&buf)
	if _, err := qp.Write([]byte(normalizeBody(req.Body))); err != nil {
		return nil, nil, "", fmt.Errorf("encode message body: %w", err)
	}
	if err := qp.Close(); err != nil {
		return nil, nil, "", fmt.Errorf("finalize message body: %w", err)
	}

	return buf.Bytes(), recipients, messageID, nil
}

// normalizeMessageIDList accepts Message-IDs however an operator pasted them —
// comma- or space-separated, with or without angle brackets — and returns the
// space-separated bracketed form RFC 5322 wants.
func normalizeMessageIDList(raw string) string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	var ids []string
	for _, field := range fields {
		id := strings.Trim(strings.TrimSpace(field), "<>")
		if id == "" {
			continue
		}
		ids = append(ids, "<"+id+">")
	}
	return strings.Join(ids, " ")
}

func parseAddressListCSV(value string) ([]*mail.Address, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	addrs, err := mail.ParseAddressList(value)
	if err != nil {
		return nil, err
	}
	return addrs, nil
}

func flattenAddresses(parts ...[]*mail.Address) []string {
	var out []string
	for _, group := range parts {
		for _, addr := range group {
			out = append(out, addr.Address)
		}
	}
	return out
}

func joinAddressHeader(addrs []*mail.Address) string {
	if len(addrs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		parts = append(parts, addr.String())
	}
	return strings.Join(parts, ", ")
}

func newMessageID(email string) string {
	domain := "localhost"
	if parts := strings.Split(strings.TrimSpace(email), "@"); len(parts) == 2 && parts[1] != "" {
		domain = parts[1]
	}
	return fmt.Sprintf("<%d.%d@%s>", time.Now().UnixNano(), os.Getpid(), domain)
}

func normalizeBody(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	return strings.ReplaceAll(body, "\n", "\r\n")
}

func smtpSendXOAUTH2(account sendAccountConfig, accessToken string, rawMsg []byte, recipients []string) error {
	addr := net.JoinHostPort(account.Outgoing.Hostname, strconv.Itoa(account.Outgoing.Port))
	client, err := dialSMTP(account.Outgoing)
	if err != nil {
		return fmt.Errorf("connect SMTP %s: %w", addr, err)
	}
	defer client.Close()

	if err := client.Auth(xoauth2SMTPAuth{
		Username: account.Outgoing.Username,
		Token:    accessToken,
	}); err != nil {
		return fmt.Errorf("SMTP auth for %s: %w", account.Outgoing.Username, err)
	}
	if err := client.Mail(account.Identity.Email); err != nil {
		return fmt.Errorf("SMTP MAIL FROM %s: %w", account.Identity.Email, err)
	}
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("SMTP RCPT TO %s: %w", rcpt, err)
		}
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}
	if _, err := wc.Write(rawMsg); err != nil {
		return fmt.Errorf("SMTP write message: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("SMTP finalize message: %w", err)
	}
	if err := client.Quit(); err != nil {
		return &smtpAcceptedError{err: fmt.Errorf("SMTP quit: %w", err)}
	}
	return nil
}

func smtpSendPassword(account sendAccountConfig, username, password string, rawMsg []byte, recipients []string) error {
	addr := net.JoinHostPort(account.Outgoing.Hostname, strconv.Itoa(account.Outgoing.Port))
	client, err := dialSMTP(account.Outgoing)
	if err != nil {
		return fmt.Errorf("connect SMTP %s: %w", addr, err)
	}
	defer client.Close()

	auth, err := passwordSMTPAuth(client, account.Outgoing, username, password)
	if err != nil {
		return err
	}
	if auth != nil {
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("SMTP auth for %s: %w", username, err)
		}
	}
	if err := client.Mail(account.Identity.Email); err != nil {
		return fmt.Errorf("SMTP MAIL FROM %s: %w", account.Identity.Email, err)
	}
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("SMTP RCPT TO %s: %w", rcpt, err)
		}
	}
	wc, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}
	if _, err := wc.Write(rawMsg); err != nil {
		return fmt.Errorf("SMTP write message: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("SMTP finalize message: %w", err)
	}
	if err := client.Quit(); err != nil {
		return &smtpAcceptedError{err: fmt.Errorf("SMTP quit: %w", err)}
	}
	return nil
}

func passwordSMTPAuth(client *smtp.Client, server serverConfig, username, password string) (smtp.Auth, error) {
	ok, ext := client.Extension("AUTH")
	if !ok {
		return nil, nil
	}
	mechanisms := strings.Fields(strings.ToUpper(ext))
	switch {
	case containsToken(mechanisms, "PLAIN"):
		return smtp.PlainAuth("", username, password, server.Hostname), nil
	case containsToken(mechanisms, "LOGIN"):
		return &loginSMTPAuth{Username: username, Password: password}, nil
	default:
		return nil, fmt.Errorf("SMTP server %s advertises unsupported AUTH mechanisms: %s", server.Hostname, ext)
	}
}

func containsToken(tokens []string, want string) bool {
	for _, token := range tokens {
		if token == want {
			return true
		}
	}
	return false
}

func dialSMTP(server serverConfig) (*smtp.Client, error) {
	addr := net.JoinHostPort(server.Hostname, strconv.Itoa(server.Port))
	switch server.TrySSL {
	case smtpTrySSLStartTLS:
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			return nil, err
		}
		client, err := smtp.NewClient(conn, server.Hostname)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if ok, _ := client.Extension("STARTTLS"); !ok {
			_ = client.Close()
			return nil, fmt.Errorf("server does not advertise STARTTLS")
		}
		if err := client.StartTLS(&tls.Config{ServerName: server.Hostname}); err != nil {
			_ = client.Close()
			return nil, err
		}
		return client, nil
	case smtpTrySSLNever:
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			return nil, err
		}
		client, err := smtp.NewClient(conn, server.Hostname)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		return client, nil
	default:
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: server.Hostname})
		if err != nil {
			return nil, err
		}
		client, err := smtp.NewClient(conn, server.Hostname)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		return client, nil
	}
}

func appendSentMessage(account sendAccountConfig, accessToken string, rawMsg []byte) error {
	mailbox := sentMailboxName(account.Identity.SentFolder)
	if mailbox == "" {
		if directSendProvider(account) == "google" {
			mailbox = "[Gmail]/Sent Mail"
		} else {
			mailbox = "Sent"
		}
	}

	imapClient, err := dialIMAP(account.Incoming)
	if err != nil {
		addr := net.JoinHostPort(account.Incoming.Hostname, strconv.Itoa(account.Incoming.Port))
		return fmt.Errorf("connect IMAP %s: %w", addr, err)
	}
	defer imapClient.Logout()

	if err := imapClient.Authenticate(&xoauth2SASLClient{
		Username: account.Incoming.Username,
		Token:    accessToken,
	}); err != nil {
		return fmt.Errorf("IMAP auth for %s: %w", account.Incoming.Username, err)
	}

	var buf bytes.Buffer
	buf.Write(rawMsg)
	if err := imapClient.Append(mailbox, nil, time.Now(), &buf); err != nil {
		return fmt.Errorf("append to %s: %w", mailbox, err)
	}
	return nil
}

func appendSentMessagePassword(account sendAccountConfig, username, password string, rawMsg []byte) error {
	mailbox := sentMailboxName(account.Identity.SentFolder)
	if mailbox == "" {
		mailbox = "Sent"
	}

	imapClient, err := dialIMAP(account.Incoming)
	if err != nil {
		addr := net.JoinHostPort(account.Incoming.Hostname, strconv.Itoa(account.Incoming.Port))
		return fmt.Errorf("connect IMAP %s: %w", addr, err)
	}
	defer imapClient.Logout()

	if err := imapClient.Login(username, password); err != nil {
		return fmt.Errorf("IMAP login for %s: %w", username, err)
	}

	var buf bytes.Buffer
	buf.Write(rawMsg)
	if err := imapClient.Append(mailbox, nil, time.Now(), &buf); err != nil {
		return fmt.Errorf("append to %s: %w", mailbox, err)
	}
	return nil
}

func dialIMAP(server serverConfig) (*client.Client, error) {
	return dialIMAPContext(context.Background(), server)
}

func dialIMAPContext(ctx context.Context, server serverConfig) (*client.Client, error) {
	imapClient, _, err := dialIMAPContextWithStop(ctx, server)
	return imapClient, err
}

// idleConn bounds silence rather than the whole exchange: every read and write
// must make progress within idle.
type idleConn struct {
	net.Conn
	idle time.Duration
}

func (c idleConn) Read(p []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.idle))
	return c.Conn.Read(p)
}

// Write also restarts the clock on a read already waiting for the reply.
func (c idleConn) Write(p []byte) (int, error) {
	_ = c.Conn.SetDeadline(time.Now().Add(c.idle))
	return c.Conn.Write(p)
}

// SetDeadline ignores the IMAP client clearing the deadline before a command.
func (c idleConn) SetDeadline(t time.Time) error {
	if t.IsZero() {
		return nil
	}
	return c.Conn.SetDeadline(t)
}

func dialIMAPContextWithStop(ctx context.Context, server serverConfig) (*client.Client, func(), error) {
	return dialIMAPIdle(ctx, server, 0)
}

// dialIMAPIdle connects with the connection closed when ctx ends, until the
// returned stop is called. A non-zero idle also limits silence from the server.
func dialIMAPIdle(ctx context.Context, server serverConfig, idle time.Duration) (*client.Client, func(), error) {
	addr := net.JoinHostPort(server.Hostname, strconv.Itoa(server.Port))
	dialer := &net.Dialer{Timeout: idle}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	if idle > 0 {
		conn = idleConn{Conn: conn, idle: idle}
	}
	unregister := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	stop := func() {
		unregister()
	}
	abort := func() {
		stop()
		_ = conn.Close()
	}
	switch {
	case server.SocketType == socketTypeStartTLS:
		imapClient, err := client.New(conn)
		if err != nil {
			abort()
			return nil, nil, err
		}
		if err := imapClient.StartTLS(&tls.Config{ServerName: server.Hostname}); err != nil {
			abort()
			return nil, nil, err
		}
		return imapClient, stop, nil
	case server.SocketType == socketTypePlain:
		imapClient, err := client.New(conn)
		if err != nil {
			abort()
			return nil, nil, err
		}
		return imapClient, stop, nil
	default:
		tlsConn := tls.Client(conn, &tls.Config{ServerName: server.Hostname})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			abort()
			return nil, nil, err
		}
		imapClient, err := client.New(tlsConn)
		if err != nil {
			stop()
			_ = tlsConn.Close()
			return nil, nil, err
		}
		return imapClient, stop, nil
	}
}

func sentMailboxName(uri string) string {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return ""
	}
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	path := strings.TrimPrefix(u.Path, "/")
	if path == "" && u.Opaque != "" {
		path = strings.TrimPrefix(u.Opaque, "/")
	}
	if path == "" {
		return ""
	}
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return path
	}
	return decoded
}

func defaultPort(host string, incoming bool) int {
	host = strings.ToLower(strings.TrimSpace(host))
	switch {
	case incoming && strings.Contains(host, "gmail.com"):
		return 993
	case !incoming && strings.Contains(host, "gmail.com"):
		return 465
	case incoming && strings.Contains(host, "office365.com"):
		return 993
	case !incoming && strings.Contains(host, "office365.com"):
		return 587
	case incoming && strings.Contains(host, "yahoo.com"):
		return 993
	case !incoming && strings.Contains(host, "yahoo.com"):
		return 465
	default:
		if incoming {
			return 993
		}
		return 465
	}
}

func atoiDefault(value string, fallback int) int {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return n
}

func (c *xoauth2SASLClient) Start() (string, []byte, error) {
	return "XOAUTH2", []byte(fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", c.Username, c.Token)), nil
}

func (c *xoauth2SASLClient) Next(challenge []byte) ([]byte, error) {
	if len(challenge) == 0 {
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected XOAUTH2 challenge: %s", strings.TrimSpace(string(challenge)))
}

type xoauth2SMTPAuth struct {
	Username string
	Token    string
}

type loginSMTPAuth struct {
	Username string
	Password string
	step     int
}

func (a xoauth2SMTPAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "XOAUTH2", []byte(fmt.Sprintf("user=%s\x01auth=Bearer %s\x01\x01", a.Username, a.Token)), nil
}

func (a xoauth2SMTPAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if len(fromServer) == 0 {
		return nil, sasl.ErrUnexpectedServerChallenge
	}
	return nil, fmt.Errorf("unexpected SMTP XOAUTH2 challenge: %s", strings.TrimSpace(string(fromServer)))
}

func (a *loginSMTPAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	a.step = 0
	return "LOGIN", nil, nil
}

func (a *loginSMTPAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch a.step {
	case 0:
		a.step++
		if strings.Contains(prompt, "password") {
			return []byte(a.Password), nil
		}
		return []byte(a.Username), nil
	default:
		a.step++
		return []byte(a.Password), nil
	}
}
