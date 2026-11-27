package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	_ "github.com/ncruces/go-sqlite3/driver"

	"kankan/internal/model"
)

// Store persists configurations, favorites, and settings in pure-Go SQLite.
type Store struct {
	db *sql.DB
}

// DefaultDBPath returns the standard per-user database path for kankan.
func DefaultDBPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	appDir := filepath.Join(dir, "kankan")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(appDir, "kankan.db"), nil
}

// Open opens (or creates) a SQLite database at dbPath (or ":memory:").
func Open(dbPath string) (*Store, error) {
	dsn := dbPath
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
		dsn = "file:" + filepath.ToSlash(dbPath) + "?_txlock=immediate"
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single writer connection prevents SQLITE_BUSY under desktop concurrent refreshes.
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.init(dbPath == ":memory:"); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) init(inMemory bool) error {
	if !inMemory {
		if _, err := s.db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;`); err != nil {
			return fmt.Errorf("sqlite pragmas: %w", err)
		}
	}
	const schema = `
CREATE TABLE IF NOT EXISTS configs (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	config_type TEXT NOT NULL,
	remote_url TEXT NOT NULL DEFAULT '',
	username TEXT NOT NULL DEFAULT '',
	password TEXT NOT NULL DEFAULT '',
	epg_url TEXT NOT NULL DEFAULT '',
	url_tvgs_json TEXT NOT NULL DEFAULT '[]',
	catchup TEXT NOT NULL DEFAULT '',
	catchup_source TEXT NOT NULL DEFAULT '',
	headers_json TEXT NOT NULL DEFAULT '{}',
	meta_data_json TEXT NOT NULL DEFAULT '{}',
	extra_info TEXT NOT NULL DEFAULT '',
	channels_json TEXT NOT NULL DEFAULT '[]',
	category_list_json TEXT NOT NULL DEFAULT '[]',
	ban_category_list_json TEXT NOT NULL DEFAULT '[]',
	selected_category TEXT NOT NULL DEFAULT '',
	channel_count INTEGER NOT NULL DEFAULT 0,
	seq INTEGER NOT NULL DEFAULT 0,
	refresh_interval INTEGER NOT NULL DEFAULT 480,
	auto_refresh INTEGER NOT NULL DEFAULT 0,
	auto_refresh_preview INTEGER NOT NULL DEFAULT 0,
	no_preview INTEGER NOT NULL DEFAULT 0,
	hide_delay INTEGER NOT NULL DEFAULT 0,
	archive INTEGER NOT NULL DEFAULT 0,
	invalid INTEGER NOT NULL DEFAULT 0,
	exp_date TEXT NOT NULL DEFAULT '',
	merge_source_ids_json TEXT NOT NULL DEFAULT '[]',
	proxy_id TEXT NOT NULL DEFAULT '',
	selected INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS favorites (
	key TEXT PRIMARY KEY,
	channel_json TEXT NOT NULL,
	seq INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS kv_settings (
	k TEXT PRIMARY KEY,
	v TEXT NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}
	return nil
}

// NewID generates a random 16-char hex ID.
func NewID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	if prefix == "" {
		return hex.EncodeToString(b[:])
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

// SaveConfig inserts or updates a Config record.
func (s *Store) SaveConfig(cfg *model.Config) error {
	if cfg == nil {
		return errors.New("nil config")
	}
	if strings.TrimSpace(cfg.ID) == "" {
		cfg.ID = NewID("cfg")
	}
	cfg.NormalizeDefaults()
	cfg.UpdatedAt = time.Now()

	urlTvgsJSON := mustMarshalJSON(cfg.URLTvgs, "[]")
	headersJSON := mustMarshalJSON(cfg.Headers, "{}")
	metaJSON := mustMarshalJSON(cfg.MetaData, "{}")
	channelsJSON := mustMarshalJSON(cfg.Channels, "[]")
	catsJSON := mustMarshalJSON(cfg.CategoryList, "[]")
	banCatsJSON := mustMarshalJSON(cfg.BanCategoryList, "[]")
	mergeIDsJSON := mustMarshalJSON(cfg.MergeSourceIDs, "[]")

	const q = `
INSERT INTO configs (
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, selected, created_at, updated_at
) VALUES (
	?, ?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?,
	?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?
) ON CONFLICT(id) DO UPDATE SET
	title=excluded.title,
	config_type=excluded.config_type,
	remote_url=excluded.remote_url,
	username=excluded.username,
	password=excluded.password,
	epg_url=excluded.epg_url,
	url_tvgs_json=excluded.url_tvgs_json,
	catchup=excluded.catchup,
	catchup_source=excluded.catchup_source,
	headers_json=excluded.headers_json,
	meta_data_json=excluded.meta_data_json,
	extra_info=excluded.extra_info,
	channels_json=excluded.channels_json,
	category_list_json=excluded.category_list_json,
	ban_category_list_json=excluded.ban_category_list_json,
	selected_category=excluded.selected_category,
	channel_count=excluded.channel_count,
	seq=excluded.seq,
	refresh_interval=excluded.refresh_interval,
	auto_refresh=excluded.auto_refresh,
	auto_refresh_preview=excluded.auto_refresh_preview,
	no_preview=excluded.no_preview,
	hide_delay=excluded.hide_delay,
	archive=excluded.archive,
	invalid=excluded.invalid,
	exp_date=excluded.exp_date,
	merge_source_ids_json=excluded.merge_source_ids_json,
	proxy_id=excluded.proxy_id,
	selected=excluded.selected,
	updated_at=excluded.updated_at;
`
	_, err := s.db.Exec(q,
		cfg.ID, cfg.DisplayTitle(), string(cfg.Type), cfg.RemoteURL, cfg.Username, cfg.Password, cfg.EPGURL,
		urlTvgsJSON, cfg.Catchup, cfg.CatchupSource, headersJSON, metaJSON, cfg.ExtraInfo,
		channelsJSON, catsJSON, banCatsJSON, cfg.SelectedCategory,
		cfg.ChannelCount, cfg.Seq, cfg.RefreshInterval, boolToInt(cfg.AutoRefresh), boolToInt(cfg.AutoRefreshPreview),
		boolToInt(cfg.NoPreview), boolToInt(cfg.HideDelay), boolToInt(cfg.Archive), boolToInt(cfg.Invalid),
		cfg.ExpDate, mergeIDsJSON, cfg.ProxyID, boolToInt(cfg.Selected),
		cfg.CreatedAt.Unix(), cfg.UpdatedAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("save config %s: %w", cfg.ID, err)
	}
	return nil
}

// ListConfigs returns all configs ordered by seq ASC, created_at ASC.
func (s *Store) ListConfigs() ([]*model.Config, error) {
	const q = `
SELECT
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, selected, created_at, updated_at
FROM configs
ORDER BY seq ASC, created_at ASC;
`
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("list configs: %w", err)
	}
	defer rows.Close()

	var out []*model.Config
	for rows.Next() {
		cfg, err := scanConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, cfg)
	}
	return out, rows.Err()
}

// GetConfig loads one config by ID.
func (s *Store) GetConfig(id string) (*model.Config, error) {
	const q = `
SELECT
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, selected, created_at, updated_at
FROM configs WHERE id = ?;
`
	row := s.db.QueryRow(q, id)
	cfg, err := scanConfig(row)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// DeleteConfig removes a config by ID.
func (s *Store) DeleteConfig(id string) error {
	_, err := s.db.Exec(`DELETE FROM configs WHERE id = ?`, id)
	return err
}

// SelectConfig marks exactly one config as selected.
func (s *Store) SelectConfig(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`UPDATE configs SET selected = 0`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE configs SET selected = 1 WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ListFavorites returns all saved standalone favorites ordered by seq ASC, created_at DESC.
func (s *Store) ListFavorites() ([]model.Favorite, error) {
	rows, err := s.db.Query(`SELECT key, channel_json, seq, created_at FROM favorites ORDER BY seq ASC, created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.Favorite
	for rows.Next() {
		var fav model.Favorite
		var chJSON string
		var created int64
		if err := rows.Scan(&fav.Key, &chJSON, &fav.Seq, &created); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(chJSON), &fav.Channel)
		fav.CreatedAt = time.Unix(created, 0)
		out = append(out, fav)
	}
	return out, rows.Err()
}

// ToggleFavorite adds or removes a channel snapshot from favorites.
// Returns true if now favorited, false if removed.
func (s *Store) ToggleFavorite(ch model.Channel) (bool, error) {
	cp := ch.Clone()
	cp.EnsureKey()
	key := cp.Key()

	var exists int
	err := s.db.QueryRow(`SELECT COUNT(1) FROM favorites WHERE key = ?`, key).Scan(&exists)
	if err != nil {
		return false, err
	}
	if exists > 0 {
		if _, err := s.db.Exec(`DELETE FROM favorites WHERE key = ?`, key); err != nil {
			return false, err
		}
		return false, nil
	}
	data, err := json.Marshal(cp)
	if err != nil {
		return false, err
	}
	_, err = s.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, ?)`,
		key, string(data), time.Now().Unix(),
	)
	if err != nil {
		return false, err
	}
	return true, nil
}

// GetSetting reads a key from the isolated kv_settings table.
func (s *Store) GetSetting(key string) (string, bool, error) {
	var val string
	err := s.db.QueryRow(`SELECT v FROM kv_settings WHERE k = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// SetSetting writes a key to kv_settings.
func (s *Store) SetSetting(key, val string) error {
	_, err := s.db.Exec(
		`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		key, val,
	)
	return err
}

// ResetSettings clears only kv_settings without touching configs or favorites.
func (s *Store) ResetSettings() error {
	_, err := s.db.Exec(`DELETE FROM kv_settings`)
	return err
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanConfig(r rowScanner) (*model.Config, error) {
	var cfg model.Config
	var cfgType string
	var urlTvgsJSON, headersJSON, metaJSON, channelsJSON, catsJSON, banCatsJSON, mergeIDsJSON string
	var autoRefresh, autoRefreshPreview, noPreview, hideDelay, archive, invalid, selected int
	var createdUnix, updatedUnix int64

	err := r.Scan(
		&cfg.ID, &cfg.Title, &cfgType, &cfg.RemoteURL, &cfg.Username, &cfg.Password, &cfg.EPGURL,
		&urlTvgsJSON, &cfg.Catchup, &cfg.CatchupSource, &headersJSON, &metaJSON, &cfg.ExtraInfo,
		&channelsJSON, &catsJSON, &banCatsJSON, &cfg.SelectedCategory,
		&cfg.ChannelCount, &cfg.Seq, &cfg.RefreshInterval, &autoRefresh, &autoRefreshPreview,
		&noPreview, &hideDelay, &archive, &invalid, &cfg.ExpDate, &mergeIDsJSON,
		&cfg.ProxyID, &selected, &createdUnix, &updatedUnix,
	)
	if err != nil {
		return nil, err
	}
	cfg.Type = model.ConfigType(cfgType)
	_ = json.Unmarshal([]byte(urlTvgsJSON), &cfg.URLTvgs)
	_ = json.Unmarshal([]byte(headersJSON), &cfg.Headers)
	_ = json.Unmarshal([]byte(metaJSON), &cfg.MetaData)
	_ = json.Unmarshal([]byte(channelsJSON), &cfg.Channels)
	_ = json.Unmarshal([]byte(catsJSON), &cfg.CategoryList)
	_ = json.Unmarshal([]byte(banCatsJSON), &cfg.BanCategoryList)
	_ = json.Unmarshal([]byte(mergeIDsJSON), &cfg.MergeSourceIDs)

	cfg.AutoRefresh = autoRefresh != 0
	cfg.AutoRefreshPreview = autoRefreshPreview != 0
	cfg.NoPreview = noPreview != 0
	cfg.HideDelay = hideDelay != 0
	cfg.Archive = archive != 0
	cfg.Invalid = invalid != 0
	cfg.Selected = selected != 0
	cfg.CreatedAt = time.Unix(createdUnix, 0)
	cfg.UpdatedAt = time.Unix(updatedUnix, 0)
	if cfg.ChannelCount == 0 && len(cfg.Channels) > 0 {
		cfg.ChannelCount = len(cfg.Channels)
	}
	return &cfg, nil
}

func mustMarshalJSON(v any, fallback string) string {
	data, err := json.Marshal(v)
	if err != nil || string(data) == "null" {
		return fallback
	}
	return string(data)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
