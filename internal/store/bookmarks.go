package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	"binggantv/internal/model"
)

// MaxBrowserBookmarks caps the number of active (non-removed) web sniffer bookmarks, matching
// APTV's 100-entry limit for the built-in browser (APTV Ch. 9.4.3).
const MaxBrowserBookmarks = 100

// bookmarksPositionStep is the spacing used by ReorderBrowserBookmarks and for auto-appended
// bookmarks, so later manual inserts can land between two neighbours without a full reorder.
const bookmarksPositionStep = 1000.0

// ErrBookmarkLimitReached is returned when adding a new active bookmark would exceed MaxBrowserBookmarks.
var ErrBookmarkLimitReached = errors.New("网页书签数量已达上限（100 个）")

var errBookmarkStoreClosed = errors.New("store is closed")

// initBookmarksTable creates the browser_bookmarks table. It is called from initExtraTables so
// both new and upgraded databases get the table before any bookmark query runs.
func initBookmarksTable(tx *sql.Tx) error {
	const schema = `
CREATE TABLE IF NOT EXISTS browser_bookmarks (
	record_id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	url TEXT NOT NULL,
	icon_url TEXT NOT NULL DEFAULT '',
	position REAL NOT NULL DEFAULT 0,
	is_removed INTEGER NOT NULL DEFAULT 0,
	modified_at INTEGER NOT NULL,
	icon_modified_at INTEGER NOT NULL DEFAULT 0
);
`
	if _, err := tx.Exec(schema); err != nil {
		return fmt.Errorf("init browser_bookmarks schema: %w", err)
	}
	return normalizeStoredBookmarkURLs(tx)
}

// Upgrade older active bookmarks that were stored with an explicit default
// port. Reuse backup reconciliation so collisions select the same winner as
// a restore, and retain the losing record as a tombstone.
func normalizeStoredBookmarkURLs(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT record_id, url FROM browser_bookmarks WHERE is_removed = 0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var updates []struct{ id, url string }
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		if normalized, err := model.ValidateBookmarkURL(raw); err == nil && raw != normalized {
			updates = append(updates, struct{ id, url string }{id, normalized})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(updates) == 0 {
		return nil
	}
	if err := reconcileBrowserBookmarksTx(tx); err != nil {
		return err
	}
	for _, update := range updates {
		if _, err := tx.Exec(`UPDATE browser_bookmarks SET url = ? WHERE record_id = ?`, update.url, update.id); err != nil {
			return err
		}
	}
	return nil
}

func sanitizeBookmarkPosition(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// normalizeBookmarkIconURL keeps only plain http/https icon URLs. Icons come from arbitrary
// pages and backups, so anything else (data:, javascript:, file:) is dropped rather than stored.
// The page validator is reused so icons share its port (no empty or >65535 port, no
// non-round-tripping IPv6 zone) and canonical-form invariants; a stored icon must always load.
func normalizeBookmarkIconURL(raw string) string {
	cleaned := strings.TrimSpace(stripControlBytes(raw))
	if cleaned == "" || strings.ContainsRune(cleaned, '\\') {
		return ""
	}
	normalized, err := model.ValidateBookmarkURL(cleaned)
	if err != nil {
		return ""
	}
	// Icon URLs never need credentials; ValidateBookmarkURL accepts userinfo, so drop it here.
	if u, err := url.Parse(normalized); err != nil || u.User != nil {
		return ""
	}
	return normalized
}

// stripControlBytes removes C0 control bytes (0x00–0x1F) and DEL (0x7F) without touching bytes
// >= 0x80, mirroring model.stripDeepLinkControls for values arriving from pages and backups.
func stripControlBytes(s string) string {
	i := 0
	for i < len(s) && s[i] >= 0x20 && s[i] != 0x7f {
		i++
	}
	if i == len(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	b.WriteString(s[:i])
	for ; i < len(s); i++ {
		if c := s[i]; c >= 0x20 && c != 0x7f {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// bookmarkDefaultTitle derives a readable title for a bookmark saved without one.
func bookmarkDefaultTitle(normalizedURL string) string {
	if u, err := url.Parse(normalizedURL); err == nil {
		if host := strings.TrimSpace(u.Hostname()); host != "" {
			return host
		}
	}
	return normalizedURL
}

func scanBrowserBookmark(r rowScanner) (model.BrowserBookmark, error) {
	var b model.BrowserBookmark
	var posRaw any
	var removed int
	var modifiedUnix, iconUnix int64
	if err := r.Scan(
		&b.RecordID, &b.Title, &b.URL, &b.IconURL, &posRaw,
		&removed, &modifiedUnix, &iconUnix,
	); err != nil {
		return model.BrowserBookmark{}, err
	}
	b.IconURL = normalizeBookmarkIconURL(b.IconURL)
	b.Position = sanitizeBookmarkPosition(decodeSQLiteFloat(posRaw))
	b.IsRemoved = removed != 0
	b.ModifiedAt = time.Unix(modifiedUnix, 0)
	if iconUnix != 0 {
		b.IconModifiedAt = time.Unix(iconUnix, 0)
	}
	return b, nil
}

const selectBrowserBookmarkColumns = `record_id, title, url, icon_url, position, is_removed, modified_at, icon_modified_at`

// ListBrowserBookmarks returns active bookmarks ordered by Position ASC, ModifiedAt DESC.
func (s *Store) ListBrowserBookmarks() ([]model.BrowserBookmark, error) {
	if s == nil || s.db == nil {
		return nil, errBookmarkStoreClosed
	}
	rows, err := s.db.Query(
		`SELECT ` + selectBrowserBookmarkColumns + ` FROM browser_bookmarks
		 WHERE is_removed = 0
		 ORDER BY position ASC, modified_at DESC, record_id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.BrowserBookmark, 0)
	for rows.Next() {
		b, err := scanBrowserBookmark(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// listBrowserBookmarksQuery returns every bookmark row, including removed tombstones, so a
// backup restores an explicitly deleted page as deleted instead of silently resurrecting it.
func listBrowserBookmarksQuery(q sqlQueryer) ([]model.BrowserBookmark, error) {
	rows, err := q.Query(
		`SELECT ` + selectBrowserBookmarkColumns + ` FROM browser_bookmarks
		 ORDER BY position ASC, modified_at DESC, record_id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]model.BrowserBookmark, 0)
	for rows.Next() {
		b, err := scanBrowserBookmark(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// UpsertBrowserBookmark validates and saves a bookmark, returning the persisted record. A
// blank RecordID gets a generated one; a blank Title defaults to the URL host; a zero Position
// keeps the stored position for an existing record and appends new records to the end.
// Active entries are deduplicated by normalized URL: saving the same page twice updates the
// already-stored record (and soft-deletes the supplied record if it was a different one)
// rather than creating a second tile. Adding a new active bookmark past MaxBrowserBookmarks
// fails with ErrBookmarkLimitReached; updating an existing record never does.
func (s *Store) UpsertBrowserBookmark(b model.BrowserBookmark) (model.BrowserBookmark, error) {
	if s == nil || s.db == nil {
		return model.BrowserBookmark{}, errBookmarkStoreClosed
	}
	normalizedURL, err := model.ValidateBookmarkURL(b.URL)
	if err != nil {
		return model.BrowserBookmark{}, err
	}
	b.URL = normalizedURL
	b.RecordID = strings.TrimSpace(b.RecordID)
	b.Title = strings.TrimSpace(stripControlBytes(b.Title))
	if b.Title == "" {
		b.Title = bookmarkDefaultTitle(normalizedURL)
	}
	b.IconURL = normalizeBookmarkIconURL(b.IconURL)
	useCurrentTime := b.ModifiedAt.IsZero()
	if useCurrentTime {
		b.ModifiedAt = time.Now()
	}
	b.ModifiedAt = time.Unix(b.ModifiedAt.Unix(), 0)
	if !b.IconModifiedAt.IsZero() {
		b.IconModifiedAt = time.Unix(b.IconModifiedAt.Unix(), 0)
	}
	b.Position = sanitizeBookmarkPosition(b.Position)

	tx, err := s.db.Begin()
	if err != nil {
		return model.BrowserBookmark{}, err
	}
	defer s.tightenSidecarPermissions()
	defer tx.Rollback()

	// An active row already holding this page wins over the supplied ID: the unique page is
	// updated in place, and a different supplied record becomes a tombstone so the list never
	// shows the same URL twice.
	targetID := b.RecordID
	var existingByURL string
	err = tx.QueryRow(
		`SELECT record_id FROM browser_bookmarks
		 WHERE url = ? AND is_removed = 0
		 ORDER BY position ASC, modified_at DESC, record_id ASC LIMIT 1`,
		b.URL,
	).Scan(&existingByURL)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.BrowserBookmark{}, err
	}
	if existingByURL != "" {
		if targetID != "" && targetID != existingByURL {
			if _, err := tx.Exec(
				`UPDATE browser_bookmarks SET is_removed = 1, modified_at = MAX(modified_at, ?)
				 WHERE record_id = ? AND is_removed = 0`,
				b.ModifiedAt.Unix(), targetID,
			); err != nil {
				return model.BrowserBookmark{}, err
			}
		}
		targetID = existingByURL
	}
	if targetID == "" {
		targetID = NewID("bmk")
	}

	var storedID string
	err = tx.QueryRow(`SELECT record_id FROM browser_bookmarks WHERE record_id = ?`, targetID).Scan(&storedID)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.BrowserBookmark{}, err
	}

	position := b.Position
	wasRemoved := false
	if exists {
		var removed int
		var posRaw any
		var modifiedUnix int64
		if err := tx.QueryRow(
			`SELECT is_removed, position, modified_at FROM browser_bookmarks WHERE record_id = ?`, targetID,
		).Scan(&removed, &posRaw, &modifiedUnix); err != nil {
			return model.BrowserBookmark{}, err
		}
		if useCurrentTime && b.ModifiedAt.Unix() <= modifiedUnix {
			b.ModifiedAt = time.Unix(modifiedUnix+1, 0)
		}
		wasRemoved = removed != 0
		if position == 0 {
			position = sanitizeBookmarkPosition(decodeSQLiteFloat(posRaw))
		}
	}
	// A new row, or reviving a tombstone, increases the active count, so both honor the limit.
	// An update of an already active row never does.
	if !exists || wasRemoved {
		var activeCount int
		if err := tx.QueryRow(`SELECT COUNT(1) FROM browser_bookmarks WHERE is_removed = 0`).Scan(&activeCount); err != nil {
			return model.BrowserBookmark{}, err
		}
		if activeCount >= MaxBrowserBookmarks {
			return model.BrowserBookmark{}, ErrBookmarkLimitReached
		}
	}
	if !exists && position == 0 {
		var next float64
		if err := tx.QueryRow(
			`SELECT COALESCE(MAX(position), 0) + ? FROM browser_bookmarks WHERE is_removed = 0`,
			bookmarksPositionStep,
		).Scan(&next); err != nil {
			return model.BrowserBookmark{}, err
		}
		position = sanitizeBookmarkPosition(next)
		if position == 0 {
			position = bookmarksPositionStep
		}
	}

	var iconUnix int64
	if !b.IconModifiedAt.IsZero() {
		iconUnix = b.IconModifiedAt.Unix()
	}
	if _, err := tx.Exec(
		`INSERT INTO browser_bookmarks (record_id, title, url, icon_url, position, is_removed, modified_at, icon_modified_at)
		 VALUES (?, ?, ?, ?, ?, 0, ?, ?)
		 ON CONFLICT(record_id) DO UPDATE SET
			title=excluded.title,
			url=excluded.url,
			icon_url=excluded.icon_url,
			position=excluded.position,
			is_removed=0,
			modified_at=excluded.modified_at,
			icon_modified_at=excluded.icon_modified_at`,
		targetID, b.Title, b.URL, b.IconURL, position, b.ModifiedAt.Unix(), iconUnix,
	); err != nil {
		return model.BrowserBookmark{}, fmt.Errorf("save browser bookmark %s: %w", targetID, err)
	}
	if err := tx.Commit(); err != nil {
		return model.BrowserBookmark{}, err
	}

	b.RecordID = targetID
	b.Position = position
	b.IsRemoved = false
	return b, nil
}

// RemoveBrowserBookmark soft-deletes one bookmark (is_removed=1) so the tombstone survives a sync.
func (s *Store) RemoveBrowserBookmark(recordID string) error {
	if s == nil || s.db == nil {
		return errBookmarkStoreClosed
	}
	id := strings.TrimSpace(recordID)
	if id == "" {
		return errors.New("书签 ID 不能为空")
	}
	defer s.tightenSidecarPermissions()
	res, err := s.db.Exec(
		`UPDATE browser_bookmarks SET is_removed = 1, modified_at = MAX(modified_at, ?)
		 WHERE record_id = ? AND is_removed = 0`,
		time.Now().Unix(), id,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("网页书签不存在或已删除：%s", id)
	}
	return nil
}

// RemoveBrowserBookmarkByURL soft-deletes the active bookmark for rawURL, if any.
func (s *Store) RemoveBrowserBookmarkByURL(rawURL string) error {
	if s == nil || s.db == nil {
		return errBookmarkStoreClosed
	}
	normalizedURL, err := model.ValidateBookmarkURL(rawURL)
	if err != nil {
		return err
	}
	defer s.tightenSidecarPermissions()
	_, err = s.db.Exec(
		`UPDATE browser_bookmarks SET is_removed = 1, modified_at = MAX(modified_at, ?)
		 WHERE url = ? AND is_removed = 0`,
		time.Now().Unix(), normalizedURL,
	)
	return err
}

// ReorderBrowserBookmarks assigns positions 1000, 2000, … in the given order. Blank and
// duplicate IDs are ignored, and removed records keep their stored position untouched.
func (s *Store) ReorderBrowserBookmarks(recordIDs []string) error {
	if s == nil || s.db == nil {
		return errBookmarkStoreClosed
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer s.tightenSidecarPermissions()
	defer tx.Rollback()

	seen := make(map[string]struct{}, len(recordIDs))
	position := 0.0
	now := time.Now().Unix()
	// A stale backup wins ties, and timestamps are stored at second precision.
	for _, raw := range recordIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		position += bookmarksPositionStep
		if _, err := tx.Exec(
			`UPDATE browser_bookmarks SET position = ?, modified_at = MAX(modified_at + 1, ?)
			 WHERE record_id = ? AND is_removed = 0`,
			position, now, id,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// IsBookmarkedURL reports whether rawURL is currently saved as an active bookmark.
func (s *Store) IsBookmarkedURL(rawURL string) (bool, error) {
	if s == nil || s.db == nil {
		return false, errBookmarkStoreClosed
	}
	normalizedURL, err := model.ValidateBookmarkURL(rawURL)
	if err != nil {
		return false, err
	}
	var one int
	err = s.db.QueryRow(
		`SELECT 1 FROM browser_bookmarks WHERE url = ? AND is_removed = 0 LIMIT 1`,
		normalizedURL,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
