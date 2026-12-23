package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	_ "modernc.org/sqlite"
)

type sqliteStore struct {
	db   *sql.DB
	path string
}

func openSQLiteStore(path string) (*sqliteStore, error) {
	if err := mustMkdirParent(path); err != nil {
		return nil, err
	}
	// The busy timeout goes in the DSN so it applies before the first
	// statement (journal_mode included), not after it. _txlock=immediate makes
	// a writer take the lock when its transaction starts, so concurrent
	// writers queue on the timeout instead of failing at commit.
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store := &sqliteStore{db: db, path: path}
	if err := store.ensureSchema(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	if err := store.migrateColumns(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

func (s *sqliteStore) Info() StoreInfo {
	return StoreInfo{
		Backend:  storeBackendSQLite,
		Location: s.path,
	}
}

func (s *sqliteStore) ensureSchema(ctx context.Context) error {
	stmts := []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA synchronous=NORMAL;`,
		`PRAGMA temp_store=MEMORY;`,
		`CREATE TABLE IF NOT EXISTS tb_messages (
			rowid INTEGER PRIMARY KEY,
			profile TEXT NOT NULL,
			message_id TEXT NOT NULL,
			folder TEXT NOT NULL,
			subject TEXT,
			sender TEXT,
			snippet TEXT,
			search_text TEXT,
			when_ts INTEGER,
			date_str TEXT,
			account TEXT,
			UNIQUE(profile, message_id)
		);`,
		`CREATE TABLE IF NOT EXISTS tb_meta (
			key TEXT PRIMARY KEY,
			val TEXT
		);`,
		`CREATE INDEX IF NOT EXISTS tb_messages_when_idx ON tb_messages (profile, when_ts DESC);`,
		`CREATE INDEX IF NOT EXISTS tb_messages_folder_idx ON tb_messages (profile, folder);`,
		`CREATE INDEX IF NOT EXISTS tb_messages_account_idx ON tb_messages (profile, account);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS tb_messages_fts USING fts5(
			subject,
			sender,
			snippet,
			search_text,
			content='tb_messages',
			content_rowid='rowid',
			tokenize='unicode61 remove_diacritics 2'
		);`,
		`CREATE TRIGGER IF NOT EXISTS tb_messages_ai AFTER INSERT ON tb_messages BEGIN
			INSERT INTO tb_messages_fts(rowid, subject, sender, snippet, search_text)
			VALUES (new.rowid, new.subject, new.sender, new.snippet, new.search_text);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS tb_messages_ad AFTER DELETE ON tb_messages BEGIN
			INSERT INTO tb_messages_fts(tb_messages_fts, rowid, subject, sender, snippet, search_text)
			VALUES ('delete', old.rowid, old.subject, old.sender, old.snippet, old.search_text);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS tb_messages_au AFTER UPDATE ON tb_messages BEGIN
			INSERT INTO tb_messages_fts(tb_messages_fts, rowid, subject, sender, snippet, search_text)
			VALUES ('delete', old.rowid, old.subject, old.sender, old.snippet, old.search_text);
			INSERT INTO tb_messages_fts(rowid, subject, sender, snippet, search_text)
			VALUES (new.rowid, new.subject, new.sender, new.snippet, new.search_text);
		END;`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func (s *sqliteStore) Close() {
	_ = s.db.Close()
}

// migrateColumns adds columns introduced after the original schema. SQLite has
// no "ADD COLUMN IF NOT EXISTS", and the tool ships to machines with existing
// caches, so absence is checked first rather than relying on the error.
func (s *sqliteStore) migrateColumns(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(tb_messages)`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	dropEmptyMessageIDs(ctx, func(ctx context.Context) (bool, error) {
		var exists bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tb_messages WHERE message_id = '')`).Scan(&exists)
		return exists, err
	}, func(ctx context.Context) error {
		_, err := s.db.ExecContext(ctx, `DELETE FROM tb_messages WHERE message_id = ''`)
		return err
	})
	for col, ddl := range map[string]string{
		"recipients":  `ALTER TABLE tb_messages ADD COLUMN recipients TEXT`,
		"list_id":     `ALTER TABLE tb_messages ADD COLUMN list_id TEXT`,
		"in_reply_to": `ALTER TABLE tb_messages ADD COLUMN in_reply_to TEXT`,
		// Without these two, a reply falls back to guessing: References
		// collapses to just the parent id, and Reply-To silently becomes From,
		// which sends the answer to the wrong address for any sender that
		// distinguishes them.
		"references_hdr": `ALTER TABLE tb_messages ADD COLUMN references_hdr TEXT`,
		"reply_to":       `ALTER TABLE tb_messages ADD COLUMN reply_to TEXT`,
	} {
		if have[col] {
			continue
		}
		if _, err := s.db.ExecContext(ctx, ddl); err != nil {
			// Two tb processes creating the same fresh index race here; the
			// loser finds the column already added, which is the goal.
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return fmt.Errorf("add column %s: %w", col, err)
		}
	}
	return nil
}

func (s *sqliteStore) Upsert(ctx context.Context, msgs []MailSummary) error {
	if len(msgs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO tb_messages (profile, message_id, folder, subject, sender, snippet, search_text, when_ts, date_str, account, recipients, list_id, in_reply_to, references_hdr, reply_to)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(profile, message_id) DO UPDATE SET
	folder=excluded.folder,
	subject=excluded.subject,
	sender=excluded.sender,
	snippet=excluded.snippet,
	search_text=excluded.search_text,
	when_ts=excluded.when_ts,
	date_str=excluded.date_str,
	account=excluded.account,
	recipients=excluded.recipients,
	list_id=excluded.list_id,
	in_reply_to=excluded.in_reply_to,
	references_hdr=excluded.references_hdr,
	reply_to=excluded.reply_to
`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()
	for _, m := range msgs {
		whenUnix := int64(0)
		if !m.When.IsZero() {
			whenUnix = m.When.UTC().Unix()
		}
		if _, err := stmt.ExecContext(ctx,
			m.Profile,
			forceUTF8(m.MessageID),
			forceUTF8(m.Folder),
			forceUTF8(m.Subject),
			forceUTF8(m.From),
			forceUTF8(m.Snippet),
			forceUTF8(m.Search),
			whenUnix,
			forceUTF8(m.Date),
			forceUTF8(m.Account),
			forceUTF8(m.Recipients),
			forceUTF8(m.ListID),
			forceUTF8(m.InReplyTo),
			forceUTF8(m.References),
			forceUTF8(m.ReplyTo),
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("sqlite upsert msg=%s folder=%s: %w", m.MessageID, m.Folder, err)
		}
	}
	return tx.Commit()
}

const dateWindowFastScanLimit = 5000

func (s *sqliteStore) Search(ctx context.Context, q queryOptions) ([]MailSummary, error) {
	// The full-text match runs over whole posting lists before m.when_ts is
	// applied, so a narrow query containing a common word ("your", "code") with
	// --since can be slow even when only a few hundred messages fall inside the
	// date window. When the window is small enough to fit comfortably in memory,
	// scan via tb_messages_when_idx and match the query terms directly.
	matchExpr := q.ftsExpr
	if matchExpr == "" {
		matchExpr = ftsQuery(q.query)
	}
	if matchExpr != "" && (!q.since.IsZero() || !q.till.IsZero()) {
		if out, handled, err := s.searchDateWindow(ctx, q, matchExpr); err != nil {
			return nil, err
		} else if handled {
			return out, nil
		}
	}
	query, args := searchSQL(q, matchExpr)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MailSummary
	for rows.Next() {
		var (
			m        MailSummary
			whenUnix int64
		)
		if err := rows.Scan(&m.Profile, &m.MessageID, &m.Folder, &m.Subject, &m.From, &m.Snippet, &m.Search, &whenUnix, &m.Date, &m.Account,
			&m.Recipients, &m.ListID, &m.InReplyTo, &m.References, &m.ReplyTo); err != nil {
			return nil, err
		}
		if whenUnix > 0 {
			m.When = time.Unix(whenUnix, 0).UTC()
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// searchSQL builds the statement Search runs. An empty matchExpr lists messages
// by date without touching the full-text index.
func searchSQL(q queryOptions, matchExpr string) (string, []interface{}) {
	from := "tb_messages m"
	var (
		where []string
		args  []interface{}
	)
	add := func(v interface{}) string {
		args = append(args, v)
		return "?"
	}

	if matchExpr != "" {
		// CROSS JOIN pins the full-text index as the outer loop. With a plain
		// JOIN the planner may walk every message of the profile and run the
		// whole MATCH again for each one, which turns a search that takes
		// milliseconds into most of a minute on a large index.
		from = "tb_messages_fts fts CROSS JOIN tb_messages m ON m.rowid = fts.rowid"
		where = append(where, fmt.Sprintf("tb_messages_fts MATCH %s", add(matchExpr)))
	}
	if q.profile != "" {
		where = append(where, fmt.Sprintf("m.profile = %s", add(q.profile)))
	}
	if q.account != "" {
		where = append(where, fmt.Sprintf("m.account = %s", add(strings.ToLower(q.account))))
	}
	if q.sender != "" {
		where = append(where, fmt.Sprintf("LOWER(m.sender) LIKE '%%' || LOWER(%s) || '%%'", add(q.sender)))
	}
	if q.recipient != "" {
		where = append(where, fmt.Sprintf("LOWER(COALESCE(m.recipients,'')) LIKE '%%' || LOWER(%s) || '%%'", add(q.recipient)))
	}
	if q.messageID != "" {
		where = append(where, fmt.Sprintf("m.message_id = %s", add(q.messageID)))
	}
	if len(q.folderPrefixes) > 0 {
		var ors []string
		for _, pfx := range q.folderPrefixes {
			ors = append(ors, fmt.Sprintf("(m.folder = %s OR substr(m.folder, 1, %s) = %s)", add(pfx), add(utf8.RuneCountInString(pfx)+1), add(pfx+folderSep)))
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}
	if q.folderLike != "" {
		where = append(where, fmt.Sprintf("LOWER(m.folder) LIKE '%%' || LOWER(%s) || '%%'", add(q.folderLike)))
	}
	if !q.since.IsZero() {
		where = append(where, fmt.Sprintf("m.when_ts >= %s", add(q.since.UTC().Unix())))
	}
	if !q.till.IsZero() {
		where = append(where, fmt.Sprintf("m.when_ts < %s", add(q.till.UTC().Unix())))
	}
	query := `
SELECT m.profile, m.message_id, m.folder, m.subject, m.sender, m.snippet, m.search_text, m.when_ts, m.date_str, m.account,
       COALESCE(m.recipients,''), COALESCE(m.list_id,''), COALESCE(m.in_reply_to,''),
       COALESCE(m.references_hdr,''), COALESCE(m.reply_to,'')
FROM ` + from + "\n"
	if len(where) > 0 {
		query += "WHERE " + strings.Join(where, " AND ") + "\n"
	}
	order := "ORDER BY m.when_ts DESC, m.date_str DESC"
	if q.ftsExpr != "" || q.query != "" {
		order = "ORDER BY bm25(tb_messages_fts), m.when_ts DESC, m.date_str DESC"
	}
	query += order + "\n"
	if q.limit > 0 {
		query += fmt.Sprintf("LIMIT %d\n", q.limit)
	}
	return query, args
}

// searchDateWindow uses tb_messages_when_idx to bound a keyword search when the
// requested --since/--till window holds at most dateWindowFastScanLimit rows.
func (s *sqliteStore) searchDateWindow(ctx context.Context, q queryOptions, matchExpr string) ([]MailSummary, bool, error) {
	clauses, ok := parseFTSMatchExpr(matchExpr)
	if !ok {
		return nil, false, nil
	}
	var (
		where []string
		args  []interface{}
	)
	add := func(v interface{}) string {
		args = append(args, v)
		return "?"
	}
	if q.profile != "" {
		where = append(where, fmt.Sprintf("m.profile = %s", add(q.profile)))
	}
	if !q.since.IsZero() {
		where = append(where, fmt.Sprintf("m.when_ts >= %s", add(q.since.UTC().Unix())))
	}
	if !q.till.IsZero() {
		where = append(where, fmt.Sprintf("m.when_ts < %s", add(q.till.UTC().Unix())))
	}
	var count int64
	countQuery := "SELECT COUNT(*) FROM tb_messages m WHERE " + strings.Join(where, " AND ")
	if err := s.db.QueryRowContext(ctx, countQuery, args...).Scan(&count); err != nil {
		return nil, false, nil
	}
	if count > dateWindowFastScanLimit {
		return nil, false, nil
	}
	if count == 0 {
		return nil, true, nil
	}
	if q.account != "" {
		where = append(where, fmt.Sprintf("m.account = %s", add(strings.ToLower(q.account))))
	}
	if q.sender != "" {
		where = append(where, fmt.Sprintf("LOWER(m.sender) LIKE '%%' || LOWER(%s) || '%%'", add(q.sender)))
	}
	if q.recipient != "" {
		where = append(where, fmt.Sprintf("LOWER(COALESCE(m.recipients,'')) LIKE '%%' || LOWER(%s) || '%%'", add(q.recipient)))
	}
	if q.messageID != "" {
		where = append(where, fmt.Sprintf("m.message_id = %s", add(q.messageID)))
	}
	if len(q.folderPrefixes) > 0 {
		var ors []string
		for _, pfx := range q.folderPrefixes {
			ors = append(ors, fmt.Sprintf("(m.folder = %s OR substr(m.folder, 1, %s) = %s)", add(pfx), add(utf8.RuneCountInString(pfx)+1), add(pfx+folderSep)))
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}
	if q.folderLike != "" {
		where = append(where, fmt.Sprintf("LOWER(m.folder) LIKE '%%' || LOWER(%s) || '%%'", add(q.folderLike)))
	}
	query := `
SELECT m.profile, m.message_id, m.folder, m.subject, m.sender, m.snippet, m.search_text, m.when_ts, m.date_str, m.account,
       COALESCE(m.recipients,''), COALESCE(m.list_id,''), COALESCE(m.in_reply_to,''),
       COALESCE(m.references_hdr,''), COALESCE(m.reply_to,'')
FROM tb_messages m
WHERE ` + strings.Join(where, " AND ") + `
ORDER BY m.when_ts DESC, m.date_str DESC
`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []MailSummary
	for rows.Next() {
		var (
			m        MailSummary
			whenUnix int64
		)
		if err := rows.Scan(&m.Profile, &m.MessageID, &m.Folder, &m.Subject, &m.From, &m.Snippet, &m.Search, &whenUnix, &m.Date, &m.Account,
			&m.Recipients, &m.ListID, &m.InReplyTo, &m.References, &m.ReplyTo); err != nil {
			return nil, false, err
		}
		if whenUnix > 0 {
			m.When = time.Unix(whenUnix, 0).UTC()
		}
		blob := m.Subject + " " + m.From + " " + m.Snippet + " " + m.Search
		if !clauses.matches(blob) {
			continue
		}
		out = append(out, m)
		if q.limit > 0 && len(out) >= q.limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

type ftsTerm struct {
	tokens []string
	prefix bool
}

type ftsMatchClauses struct {
	isOr  bool
	terms []ftsTerm
}

func stripDiacriticsLower(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range norm.NFD.String(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func tokenizeUnicode61(s string) []string {
	return strings.FieldsFunc(stripDiacriticsLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// parseFTSMatchExpr parses the AND/OR quoted-token expressions produced by
// ftsExpression. Any expression outside that shape returns ok=false so the
// caller falls back to SQLite FTS5.
func parseFTSMatchExpr(expr string) (ftsMatchClauses, bool) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return ftsMatchClauses{}, false
	}
	var out ftsMatchClauses
	i := 0
	first := true
	for i < len(expr) {
		for i < len(expr) && unicode.IsSpace(rune(expr[i])) {
			i++
		}
		if i >= len(expr) {
			break
		}
		if !first {
			switch {
			case strings.HasPrefix(expr[i:], "AND ") || strings.HasPrefix(expr[i:], "AND\t"):
				if out.isOr {
					return ftsMatchClauses{}, false
				}
				i += 4
			case strings.HasPrefix(expr[i:], "OR ") || strings.HasPrefix(expr[i:], "OR\t"):
				if len(out.terms) > 1 && !out.isOr {
					return ftsMatchClauses{}, false
				}
				out.isOr = true
				i += 3
			default:
				return ftsMatchClauses{}, false
			}
			for i < len(expr) && unicode.IsSpace(rune(expr[i])) {
				i++
			}
		}
		if i >= len(expr) || expr[i] != '"' {
			return ftsMatchClauses{}, false
		}
		i++
		var sb strings.Builder
		closed := false
		for i < len(expr) {
			if expr[i] == '"' {
				if i+1 < len(expr) && expr[i+1] == '"' {
					sb.WriteByte('"')
					i += 2
					continue
				}
				i++
				closed = true
				break
			}
			sb.WriteByte(expr[i])
			i++
		}
		if !closed {
			return ftsMatchClauses{}, false
		}
		prefix := false
		if i < len(expr) && expr[i] == '*' {
			prefix = true
			i++
		}
		toks := tokenizeUnicode61(sb.String())
		if len(toks) == 0 {
			return ftsMatchClauses{}, false
		}
		out.terms = append(out.terms, ftsTerm{tokens: toks, prefix: prefix})
		first = false
	}
	if len(out.terms) == 0 {
		return ftsMatchClauses{}, false
	}
	return out, true
}

func (c ftsMatchClauses) matches(blob string) bool {
	words := tokenizeUnicode61(blob)
	if len(words) == 0 {
		return false
	}
	termHit := func(t ftsTerm) bool {
		n := len(t.tokens)
		if n == 0 || n > len(words) {
			return false
		}
		for start := 0; start <= len(words)-n; start++ {
			ok := true
			for j := 0; j < n; j++ {
				w := words[start+j]
				want := t.tokens[j]
				if t.prefix && j == n-1 {
					if !strings.HasPrefix(w, want) {
						ok = false
						break
					}
				} else if w != want {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		return false
	}
	if c.isOr {
		for _, t := range c.terms {
			if termHit(t) {
				return true
			}
		}
		return false
	}
	for _, t := range c.terms {
		if !termHit(t) {
			return false
		}
	}
	return true
}

func ftsQuery(q string) string {
	return ftsExpression(q, "AND", false)
}

// ftsExpression builds an FTS5 MATCH expression from a plain query.
//
// join is "AND" (every token must appear) or "OR" (any token, ranked by bm25).
// prefix appends the FTS5 prefix operator so "invoic" also matches "invoices" —
// exact-token-only matching is a common reason a search that should obviously
// hit returns nothing.
func ftsExpression(q, join string, prefix bool) string {
	tokens := strings.Fields(strings.TrimSpace(q))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		quoted := `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
		if prefix {
			quoted += "*"
		}
		out = append(out, quoted)
	}
	return strings.Join(out, " "+join+" ")
}

func (s *sqliteStore) CountMessages(ctx context.Context, profile string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tb_messages WHERE profile = ?`, profile).Scan(&n)
	return n, err
}

func (s *sqliteStore) SetMeta(ctx context.Context, key, val string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO tb_meta (key, val) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET val=excluded.val
`, key, val)
	return err
}

func (s *sqliteStore) GetMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT val FROM tb_meta WHERE key = ?`, key).Scan(&v)
	return v, err
}

func (s *sqliteStore) GetMetaPrefix(ctx context.Context, prefix string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, val FROM tb_meta WHERE key LIKE ?`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, val string
		if err := rows.Scan(&key, &val); err != nil {
			return nil, err
		}
		out[key] = val
	}
	return out, rows.Err()
}

func (s *sqliteStore) PruneMissing(ctx context.Context, profile string, keepIDs []string) error {
	if len(keepIDs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE IF NOT EXISTS tb_keep_ids (message_id TEXT PRIMARY KEY)`); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tb_keep_ids`); err != nil {
		_ = tx.Rollback()
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO tb_keep_ids(message_id) VALUES (?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, id := range keepIDs {
		if _, err := stmt.ExecContext(ctx, id); err != nil {
			stmt.Close()
			_ = tx.Rollback()
			return err
		}
	}
	stmt.Close()
	if _, err := tx.ExecContext(ctx, `
DELETE FROM tb_messages
WHERE profile = ?
  AND NOT EXISTS (
    SELECT 1 FROM tb_keep_ids k WHERE k.message_id = tb_messages.message_id
  )
`, profile); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func sqliteRuntimeAvailable() bool {
	path := defaultSQLitePath()
	if err := mustMkdirParent(path); err != nil {
		return false
	}
	f, err := os.CreateTemp(filepath.Dir(path), "tb-sqlite-check-*.db")
	if err != nil {
		return false
	}
	_ = f.Close()
	_ = os.Remove(f.Name())
	return true
}

// sqliteDSN builds the connection string for the index. Several tb processes
// share one index (a watcher, a timer, an interactive search), so every
// connection waits up to five seconds for a writer instead of failing at once.
func sqliteDSN(path string) string {
	// Clean first: "//tmp/x.db" would otherwise read as a URI with host "tmp".
	path = filepath.ToSlash(filepath.Clean(path))
	path = sqliteURIPath(path, filepath.VolumeName(path))
	return "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=busy_timeout(5000)&_txlock=immediate"
}

// sqliteURIPath shapes a cleaned, slash-separated path for a file: URI. vol is
// its Windows volume name, empty elsewhere.
func sqliteURIPath(path, vol string) string {
	switch {
	case vol == "":
		return path
	case strings.HasPrefix(path, "//"):
		// A share, //server/share. After "file:" its server name would read as
		// the URI's host; an empty host in front keeps it in the path.
		return "//" + path
	case !strings.HasPrefix(path, "/"):
		return "/" + path // file:/C:/...
	}
	return path
}
