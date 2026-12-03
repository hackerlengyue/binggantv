package store

import (
	"context"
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

// ErrBrowserHistoryIDRequired indicates a delete request without an entry ID.
var ErrBrowserHistoryIDRequired = errors.New("历史记录 ID 不能为空")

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
	visited_at  INTEGER NOT NULL,
	visited_at_ns INTEGER NOT NULL DEFAULT 0,
	visit_order INTEGER NOT NULL DEFAULT 0
);
`
	if _, err := tx.Exec(schema); err != nil {
		return fmt.Errorf("init browser_history schema: %w", err)
	}
	// Older v4 databases may already have the seconds-only history table.
	for _, col := range []string{"visited_at_ns", "visit_order"} {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('browser_history') WHERE name = ?)`, col).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec(`ALTER TABLE browser_history ADD COLUMN ` + col + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
			if col == "visit_order" {
				if _, err := tx.Exec(`UPDATE browser_history SET visit_order = rowid`); err != nil {
					return err
				}
			}
		}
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
	cleaned := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, raw))
	if cleaned == "" {
		return ""
	}
	if u, err := url.Parse(cleaned); err == nil && u.Host != "" {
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
	var visitedUnix, visitedNanos int64
	if err := r.Scan(&e.ID, &e.URL, &e.Title, &e.Host, &e.VisitCount, &visitedUnix, &visitedNanos); err != nil {
		return model.BrowserHistoryEntry{}, err
	}
	e.VisitedAt = time.Unix(visitedUnix, visitedNanos)
	return e, nil
}

const newerBrowserHistoryVisit = `(excluded.visited_at, excluded.visited_at_ns) >= (browser_history.visited_at, browser_history.visited_at_ns)`

// RecordBrowserHistory sanitizes rawURL, upserts a visit in browser_history (bumping
// visit_count and visited_at on URL conflict while preserving an existing title when
// title is empty), and prunes the oldest rows beyond MaxBrowserHistory in one transaction.
func (s *Store) RecordBrowserHistory(rawURL, title string, visitedAt time.Time, guard ...func() bool) error {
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
	id := NewID("bhs")

	return s.writeBrowserHistory(guard, func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`INSERT INTO browser_history (id, url, title, host, visit_count, visited_at, visited_at_ns, visit_order)
		 VALUES (?, ?, ?, ?, 1, ?, ?, (SELECT COALESCE(MAX(visit_order), 0) + 1 FROM browser_history))
		 ON CONFLICT(url) DO UPDATE SET
			title = CASE WHEN ? != '' AND `+newerBrowserHistoryVisit+` THEN excluded.title ELSE browser_history.title END,
			visit_count = browser_history.visit_count + 1,
			visited_at = CASE WHEN `+newerBrowserHistoryVisit+` THEN excluded.visited_at ELSE browser_history.visited_at END,
			visited_at_ns = CASE WHEN `+newerBrowserHistoryVisit+` THEN excluded.visited_at_ns ELSE browser_history.visited_at_ns END,
			visit_order = CASE WHEN `+newerBrowserHistoryVisit+` THEN excluded.visit_order ELSE browser_history.visit_order END`,
			id, sanitizedURL, insertTitle, host, visitedAt.Unix(), visitedAt.Nanosecond(), explicitTitle,
		); err != nil {
			return fmt.Errorf("record browser history: %w", err)
		}
		if _, err := tx.Exec(
			`DELETE FROM browser_history
		 WHERE id NOT IN (
			SELECT id FROM browser_history
			ORDER BY visited_at DESC, visited_at_ns DESC, visit_order DESC, id ASC
			LIMIT ?
		 )`,
			MaxBrowserHistory,
		); err != nil {
			return fmt.Errorf("prune browser history: %w", err)
		}
		return nil
	})
}

// UpdateBrowserHistoryTitle updates the title of an already-recorded URL in place
// without incrementing visit_count or changing visited_at. Empty titles are no-ops.
func (s *Store) UpdateBrowserHistoryTitle(rawURL, title string, guard ...func() bool) error {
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
	return s.writeBrowserHistory(guard, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE browser_history SET title = ? WHERE url = ?`, cleanTitle, sanitizedURL)
		return err
	})
}

// Check the session guard after acquiring SQLite's connection and again before
// committing. A pause while the connection is busy must cancel the queued write.
func (s *Store) writeBrowserHistory(guard []func() bool, write func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if len(guard) != 0 && !guard[0]() {
		return context.Canceled
	}
	if err := write(tx); err != nil {
		return err
	}
	if len(guard) != 0 && !guard[0]() {
		return context.Canceled
	}
	return tx.Commit()
}

// ListBrowserHistory returns recorded browser visits ordered newest-first
// (with ties broken by visit order), capped at MaxBrowserHistory.
func (s *Store) ListBrowserHistory(limit int) ([]model.BrowserHistoryEntry, error) {
	if s == nil || s.db == nil {
		return nil, errBookmarkStoreClosed
	}
	if limit <= 0 || limit > MaxBrowserHistory {
		limit = MaxBrowserHistory
	}
	rows, err := s.db.Query(
		`SELECT id, url, title, host, visit_count, visited_at, visited_at_ns
		 FROM browser_history
		 ORDER BY visited_at DESC, visited_at_ns DESC, visit_order DESC, id ASC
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
		return ErrBrowserHistoryIDRequired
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
