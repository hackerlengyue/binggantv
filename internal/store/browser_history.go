package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"binggantv/internal/model"
)

// MaxBrowserHistory caps the persistent browser_history table at 500 entries,
// pruning the oldest visits automatically on every insert.
const MaxBrowserHistory = 500

const (
	maxBrowserHistoryURLLen     = 2048
	maxBrowserHistoryTitleRunes = 256
)

var (
	errHistoryURLMalformed = errors.New("网页地址无效：格式错误")
	errHistoryURLTooLong   = errors.New("历史记录网址过长")
)

// browserHistorySecretQueryKeys lists query parameter names that carry tokens,
// session secrets, or credentials and must be stripped before persisting or
// displaying a history URL.
var browserHistorySecretQueryKeys = map[string]struct{}{
	"token":         {},
	"access_token":  {},
	"refresh_token": {},
	"id_token":      {},
	"auth_token":    {},
	"auth":          {},
	"key":           {},
	"api_key":       {},
	"apikey":        {},
	"password":      {},
	"passwd":        {},
	"pwd":           {},
	"secret":        {},
	"client_secret": {},
	"private_key":   {},
	"sig":           {},
	"signature":     {},
	"session":       {},
	"cookie":        {},
	"ticket":        {},
	"credential":    {},
}

// initBrowserHistoryTable creates the device-local browser_history table.
// Called unconditionally from initExtraTables so user_version remains unchanged.
func initBrowserHistoryTable(tx *sql.Tx) error {
	const schema = `
CREATE TABLE IF NOT EXISTS browser_history (
	id          TEXT PRIMARY KEY,
	url         TEXT NOT NULL UNIQUE,
	title       TEXT NOT NULL DEFAULT '',
	host        TEXT NOT NULL DEFAULT '',
	visit_count INTEGER NOT NULL DEFAULT 1,
	visited_at  INTEGER NOT NULL
);
`
	if _, err := tx.Exec(schema); err != nil {
		return fmt.Errorf("init browser_history schema: %w", err)
	}
	return nil
}

// isBrowserHistorySecretQueryKey reports whether a query parameter key is sensitive.
func isBrowserHistorySecretQueryKey(rawKey string) bool {
	decoded, err := url.QueryUnescape(rawKey)
	if err != nil {
		decoded = rawKey
	}
	_, secret := browserHistorySecretQueryKeys[strings.ToLower(strings.TrimSpace(decoded))]
	return secret
}

// scrubBrowserHistoryQuery removes sensitive query parameters (handling both '&'
// and ';' separators so semicolon smuggling cannot bypass stripping).
func scrubBrowserHistoryQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	parts := strings.FieldsFunc(rawQuery, func(r rune) bool {
		return r == '&' || r == ';'
	})
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		k, _, _ := strings.Cut(part, "=")
		if isBrowserHistorySecretQueryKey(k) {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, "&")
}

// SanitizeBrowserHistoryURL validates and scrubs a URL before persisting it to
// browser_history: enforces http/https via ValidateBookmarkURL, strips Basic Auth
// (u.User), strips fragments, removes secret query parameters, re-validates
// canonical round-trip, and caps length at 2048 bytes.
func SanitizeBrowserHistoryURL(raw string) (string, error) {
	normalized, err := model.ValidateBookmarkURL(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return "", errHistoryURLMalformed
	}
	u.User = nil
	u.Fragment = ""
	u.RawFragment = ""
	u.RawQuery = scrubBrowserHistoryQuery(u.RawQuery)
	model.NormalizeURLSchemeHost(u)
	cleaned := u.String()
	// Re-validate canonical form after stripping userinfo, fragment, and secret query keys.
	cleaned, err = model.ValidateBookmarkURL(cleaned)
	if err != nil {
		return "", errHistoryURLMalformed
	}
	if len(cleaned) > maxBrowserHistoryURLLen {
		return "", errHistoryURLTooLong
	}
	return cleaned, nil
}

// RedactBrowserDisplayURL strips userinfo, fragments, and sensitive query keys
// for defense-in-depth display rendering, even if raw cannot be parsed cleanly.
func RedactBrowserDisplayURL(raw string) string {
	cleaned := strings.TrimSpace(stripControlBytes(raw))
	if cleaned == "" {
		return ""
	}
	if u, err := url.Parse(cleaned); err == nil && u.Scheme != "" && u.Host != "" {
		cp := *u
		cp.User = nil
		cp.Fragment = ""
		cp.RawFragment = ""
		cp.RawQuery = scrubBrowserHistoryQuery(cp.RawQuery)
		return cp.String()
	}
	// Fallback for malformed URLs: strip credentials before '@' in the authority,
	// strip fragments, and scrub query params.
	if hash := strings.IndexByte(cleaned, '#'); hash >= 0 {
		cleaned = cleaned[:hash]
	}
	if schemeIdx := strings.Index(cleaned, "://"); schemeIdx >= 0 {
		prefix := cleaned[:schemeIdx+3]
		rest := cleaned[schemeIdx+3:]
		endAuth := strings.IndexAny(rest, "/?#")
		auth := rest
		tail := ""
		if endAuth >= 0 {
			auth = rest[:endAuth]
			tail = rest[endAuth:]
		}
		if at := strings.LastIndexByte(auth, '@'); at >= 0 {
			auth = auth[at+1:]
		}
		cleaned = prefix + auth + tail
	}
	if qIdx := strings.IndexByte(cleaned, '?'); qIdx >= 0 {
		scrubbed := scrubBrowserHistoryQuery(cleaned[qIdx+1:])
		if scrubbed == "" {
			cleaned = cleaned[:qIdx]
		} else {
			cleaned = cleaned[:qIdx+1] + scrubbed
		}
	}
	return cleaned
}

// sanitizeBrowserHistoryTitle strips ASCII/Unicode control runes, trims spaces,
// and caps the result at maxBrowserHistoryTitleRunes.
func sanitizeBrowserHistoryTitle(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	s := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(s) <= maxBrowserHistoryTitleRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxBrowserHistoryTitleRunes {
			return strings.TrimSpace(s[:i])
		}
		count++
	}
	return s
}

func scanBrowserHistoryEntry(r rowScanner) (model.BrowserHistoryEntry, error) {
	var e model.BrowserHistoryEntry
	var visitedUnix int64
	if err := r.Scan(&e.ID, &e.URL, &e.Title, &e.Host, &e.VisitCount, &visitedUnix); err != nil {
		return model.BrowserHistoryEntry{}, err
	}
	e.VisitedAt = time.Unix(visitedUnix, 0)
	return e, nil
}

// RecordBrowserHistory sanitizes rawURL, upserts a visit in browser_history (bumping
// visit_count and visited_at on URL conflict while preserving an existing title when
// title is empty), and prunes the oldest rows beyond MaxBrowserHistory in one transaction.
func (s *Store) RecordBrowserHistory(rawURL, title string, visitedAt time.Time) error {
	if s == nil || s.db == nil {
		return errBookmarkStoreClosed
	}
	sanitizedURL, err := SanitizeBrowserHistoryURL(rawURL)
	if err != nil {
		return err
	}
	host := ""
	if u, parseErr := url.Parse(sanitizedURL); parseErr == nil {
		host = strings.TrimSpace(u.Hostname())
	}
	explicitTitle := sanitizeBrowserHistoryTitle(title)
	insertTitle := explicitTitle
	if insertTitle == "" {
		insertTitle = host
		if insertTitle == "" {
			insertTitle = sanitizedURL
		}
	}
	if visitedAt.IsZero() {
		visitedAt = time.Now()
	}
	visitedUnix := visitedAt.Unix()
	id := NewID("bhs")

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT INTO browser_history (id, url, title, host, visit_count, visited_at)
		 VALUES (?, ?, ?, ?, 1, ?)
		 ON CONFLICT(url) DO UPDATE SET
			title = CASE WHEN ? != '' THEN ? ELSE browser_history.title END,
			host = CASE WHEN excluded.host != '' THEN excluded.host ELSE browser_history.host END,
			visit_count = browser_history.visit_count + 1,
			visited_at = MAX(browser_history.visited_at, excluded.visited_at)`,
		id, sanitizedURL, insertTitle, host, visitedUnix,
		explicitTitle, explicitTitle,
	); err != nil {
		return fmt.Errorf("record browser history: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM browser_history
		 WHERE id NOT IN (
			SELECT id FROM browser_history
			ORDER BY visited_at DESC, id ASC
			LIMIT ?
		 )`,
		MaxBrowserHistory,
	); err != nil {
		return fmt.Errorf("prune browser history: %w", err)
	}
	return tx.Commit()
}

// UpdateBrowserHistoryTitle updates the title of an already-recorded URL in place
// without incrementing visit_count or changing visited_at. Empty titles are no-ops.
func (s *Store) UpdateBrowserHistoryTitle(rawURL, title string) error {
	if s == nil || s.db == nil {
		return errBookmarkStoreClosed
	}
	cleanTitle := sanitizeBrowserHistoryTitle(title)
	if cleanTitle == "" {
		return nil
	}
	sanitizedURL, err := SanitizeBrowserHistoryURL(rawURL)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		`UPDATE browser_history SET title = ? WHERE url = ?`,
		cleanTitle, sanitizedURL,
	)
	return err
}

// ListBrowserHistory returns recorded browser visits ordered newest-first
// (visited_at DESC, id ASC), capped at MaxBrowserHistory.
func (s *Store) ListBrowserHistory(limit int) ([]model.BrowserHistoryEntry, error) {
	if s == nil || s.db == nil {
		return nil, errBookmarkStoreClosed
	}
	if limit <= 0 || limit > MaxBrowserHistory {
		limit = MaxBrowserHistory
	}
	rows, err := s.db.Query(
		`SELECT id, url, title, host, visit_count, visited_at
		 FROM browser_history
		 ORDER BY visited_at DESC, id ASC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.BrowserHistoryEntry, 0)
	for rows.Next() {
		entry, scanErr := scanBrowserHistoryEntry(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// DeleteBrowserHistory removes one history entry by its ID.
func (s *Store) DeleteBrowserHistory(id string) error {
	if s == nil || s.db == nil {
		return errBookmarkStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("历史记录 ID 不能为空")
	}
	_, err := s.db.Exec(`DELETE FROM browser_history WHERE id = ?`, id)
	return err
}

// ClearBrowserHistory removes all rows from browser_history.
func (s *Store) ClearBrowserHistory() error {
	if s == nil || s.db == nil {
		return errBookmarkStoreClosed
	}
	_, err := s.db.Exec(`DELETE FROM browser_history`)
	return err
}
