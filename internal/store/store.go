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
	db       *sql.DB
	path     string
	inMemory bool
}

// IsInMemory reports whether this store was opened with ":memory:".
func (s *Store) IsInMemory() bool {
	return s == nil || s.inMemory
}

// tightenDBPermissions restricts a filesystem SQLite database and its WAL/SHM/journal
// sidecars to owner-only read/write (0600) so plaintext credentials are not world-readable.
func tightenDBPermissions(dbPath string) {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return
	}
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			_ = os.Chmod(p, 0o600)
		}
	}
}

// DefaultDBPath returns the standard per-user database path for kankan.
func DefaultDBPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	appDir := filepath.Join(dir, "kankan")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(appDir, 0o700)
	return filepath.Join(appDir, "kankan.db"), nil
}

// Open opens (or creates) a SQLite database at dbPath (or ":memory:").
// Plain filesystem paths are passed directly without URI interpolation so filenames
// containing '?', '#', or '%' always open the exact requested file (ncruces/go-sqlite3
// defaults transaction mode to IMMEDIATE automatically).
func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("empty db path")
	}
	dsn := dbPath
	isFilePath := dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:")
	if isFilePath {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
		f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create db file: %w", err)
		}
		_ = f.Close()
		tightenDBPermissions(dbPath)
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single writer connection prevents SQLITE_BUSY under desktop concurrent refreshes.
	db.SetMaxOpenConns(1)

	inMem := dbPath == ":memory:"
	s := &Store{db: db, path: dbPath, inMemory: inMem}
	if err := s.init(inMem); err != nil {
		_ = db.Close()
		return nil, err
	}
	if isFilePath {
		tightenDBPermissions(dbPath)
	}
	return s, nil
}

// Close closes the underlying database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	err := s.db.Close()
	if !s.inMemory {
		tightenDBPermissions(s.path)
	}
	return err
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
	rev INTEGER NOT NULL DEFAULT 0,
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
	if err := s.ensureConfigColumns(); err != nil {
		return err
	}
	if err := s.initExtraTables(); err != nil {
		return err
	}
	return s.migrateFavoriteKeys()
}

func (s *Store) ensureConfigColumns() error {
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info('configs')`)
	if err != nil {
		return fmt.Errorf("inspect configs columns: %w", err)
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan configs column name: %w", scanErr)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate configs columns: %w", err)
	}
	_ = rows.Close()

	migrations := []struct {
		name string
		ddl  string
	}{
		{"remote_url", `ALTER TABLE configs ADD COLUMN remote_url TEXT NOT NULL DEFAULT ''`},
		{"username", `ALTER TABLE configs ADD COLUMN username TEXT NOT NULL DEFAULT ''`},
		{"password", `ALTER TABLE configs ADD COLUMN password TEXT NOT NULL DEFAULT ''`},
		{"epg_url", `ALTER TABLE configs ADD COLUMN epg_url TEXT NOT NULL DEFAULT ''`},
		{"url_tvgs_json", `ALTER TABLE configs ADD COLUMN url_tvgs_json TEXT NOT NULL DEFAULT '[]'`},
		{"catchup", `ALTER TABLE configs ADD COLUMN catchup TEXT NOT NULL DEFAULT ''`},
		{"catchup_source", `ALTER TABLE configs ADD COLUMN catchup_source TEXT NOT NULL DEFAULT ''`},
		{"headers_json", `ALTER TABLE configs ADD COLUMN headers_json TEXT NOT NULL DEFAULT '{}'`},
		{"meta_data_json", `ALTER TABLE configs ADD COLUMN meta_data_json TEXT NOT NULL DEFAULT '{}'`},
		{"extra_info", `ALTER TABLE configs ADD COLUMN extra_info TEXT NOT NULL DEFAULT ''`},
		{"channels_json", `ALTER TABLE configs ADD COLUMN channels_json TEXT NOT NULL DEFAULT '[]'`},
		{"category_list_json", `ALTER TABLE configs ADD COLUMN category_list_json TEXT NOT NULL DEFAULT '[]'`},
		{"ban_category_list_json", `ALTER TABLE configs ADD COLUMN ban_category_list_json TEXT NOT NULL DEFAULT '[]'`},
		{"selected_category", `ALTER TABLE configs ADD COLUMN selected_category TEXT NOT NULL DEFAULT ''`},
		{"channel_count", `ALTER TABLE configs ADD COLUMN channel_count INTEGER NOT NULL DEFAULT 0`},
		{"seq", `ALTER TABLE configs ADD COLUMN seq INTEGER NOT NULL DEFAULT 0`},
		{"refresh_interval", `ALTER TABLE configs ADD COLUMN refresh_interval INTEGER NOT NULL DEFAULT 480`},
		{"auto_refresh", `ALTER TABLE configs ADD COLUMN auto_refresh INTEGER NOT NULL DEFAULT 0`},
		{"auto_refresh_preview", `ALTER TABLE configs ADD COLUMN auto_refresh_preview INTEGER NOT NULL DEFAULT 0`},
		{"no_preview", `ALTER TABLE configs ADD COLUMN no_preview INTEGER NOT NULL DEFAULT 0`},
		{"hide_delay", `ALTER TABLE configs ADD COLUMN hide_delay INTEGER NOT NULL DEFAULT 0`},
		{"archive", `ALTER TABLE configs ADD COLUMN archive INTEGER NOT NULL DEFAULT 0`},
		{"invalid", `ALTER TABLE configs ADD COLUMN invalid INTEGER NOT NULL DEFAULT 0`},
		{"exp_date", `ALTER TABLE configs ADD COLUMN exp_date TEXT NOT NULL DEFAULT ''`},
		{"merge_source_ids_json", `ALTER TABLE configs ADD COLUMN merge_source_ids_json TEXT NOT NULL DEFAULT '[]'`},
		{"proxy_id", `ALTER TABLE configs ADD COLUMN proxy_id TEXT NOT NULL DEFAULT ''`},
		{"selected", `ALTER TABLE configs ADD COLUMN selected INTEGER NOT NULL DEFAULT 0`},
		{"rev", `ALTER TABLE configs ADD COLUMN rev INTEGER NOT NULL DEFAULT 0`},
	}
	for _, m := range migrations {
		if existing[m.name] {
			continue
		}
		if _, err := s.db.Exec(m.ddl); err != nil {
			return fmt.Errorf("add configs.%s column: %w", m.name, err)
		}
	}
	return nil
}

// isSQLiteCorruptError reports whether err indicates a corrupted or non-SQLite database file.
func isSQLiteCorruptError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not a database") ||
		strings.Contains(msg, "database disk image is malformed") ||
		strings.Contains(msg, "sqlite_corrupt") ||
		strings.Contains(msg, "sqlite_notadb") ||
		strings.Contains(msg, "file is encrypted or is not a database")
}

// OpenOrRecover opens the SQLite store at path. If the existing file is corrupted or not
// a valid SQLite database, it quarantines the file (along with -wal/-shm sidecars) to a
// timestamped .corrupt backup and opens a fresh database, returning the backup path.
func OpenOrRecover(path string) (*Store, string, error) {
	st, err := Open(path)
	if err == nil {
		return st, "", nil
	}
	if path == "" || path == ":memory:" || !isSQLiteCorruptError(err) {
		return nil, "", err
	}
	if _, statErr := os.Stat(path); statErr != nil {
		return nil, "", err
	}
	backupPath := fmt.Sprintf("%s.corrupt-%s", path, time.Now().Format("20060102-150405"))
	if renErr := os.Rename(path, backupPath); renErr != nil {
		return nil, "", fmt.Errorf("quarantine corrupt db: %w (original: %w)", renErr, err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Rename(path+suffix, backupPath+suffix)
	}
	tightenDBPermissions(backupPath)
	fresh, openErr := Open(path)
	if openErr != nil {
		return nil, backupPath, openErr
	}
	return fresh, backupPath, nil
}

// migrateFavoriteKeys transactionally canonicalizes any legacy favorite row whose SQL key
// disagrees with its channel's canonical key, and aligns embedded KeyChannelKey/KeyEntryID.
func (s *Store) migrateFavoriteKeys() error {
	type legacyRow struct {
		oldKey    string
		newKey    string
		chJSON    string
		seq       int
		createdAt int64
	}
	rows, err := s.db.Query(`SELECT key, channel_json, seq, created_at FROM favorites`)
	if err != nil {
		return fmt.Errorf("scan legacy favorites: %w", err)
	}
	var fixes []legacyRow
	for rows.Next() {
		var oldKey, chJSON string
		var seq int
		var createdAt int64
		if err := rows.Scan(&oldKey, &chJSON, &seq, &createdAt); err != nil {
			_ = rows.Close()
			return err
		}
		var ch model.Channel
		if uErr := json.Unmarshal([]byte(chJSON), &ch); uErr != nil || len(ch) == 0 {
			// Skip corrupt/unparseable rows instead of collapsing them into a blank favorite.
			continue
		}
		origEmbeddedKey := ch[model.KeyChannelKey]
		origEntryID := ch[model.KeyEntryID]
		newKey := ch.RecomputeKey()
		ch[model.KeyEntryID] = newKey
		if oldKey != newKey || origEmbeddedKey != newKey || origEntryID != newKey {
			data, err := json.Marshal(ch)
			if err != nil {
				_ = rows.Close()
				return err
			}
			fixes = append(fixes, legacyRow{
				oldKey:    oldKey,
				newKey:    newKey,
				chJSON:    string(data),
				seq:       seq,
				createdAt: createdAt,
			})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if len(fixes) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Two-phase update: delete all old keys first so swapped legacy keys (A->B, B->A)
	// never delete a row inserted earlier in the same migration pass.
	for _, f := range fixes {
		if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, f.oldKey); err != nil {
			return err
		}
	}
	for _, f := range fixes {
		if _, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET channel_json=excluded.channel_json`,
			f.newKey, f.chJSON, f.seq, f.createdAt,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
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

// ErrConfigConflict indicates a config was concurrently modified or deleted before CAS save.
var ErrConfigConflict = errors.New("目标配置已被修改或删除")

// directProxyChoice is the config-form sentinel for "直连（不使用代理）" (main.proxyChoiceDirect).
// It never names a user_proxies row, so the referential guard below leaves it untouched.
const directProxyChoice = "__direct__"

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// clearMissingConfigProxyTx must run inside the write transaction that persists cfg. When cfg
// names a proxy that has no user_proxies row any more (DeleteUserProxyWithRevs removed it while
// this save was being prepared), it clears cfg.ProxyID so the row is written bound to the global
// proxy rather than to a dangling ID, and the caller gets back the binding that was persisted.
// "" (follow the global proxy), the direct sentinel, and IDs that still exist pass through.
// Because the check and the write share one transaction, no config save can resurrect a proxy
// that DeleteUserProxyWithRevs already removed.
func clearMissingConfigProxyTx(ex sqlExecer, cfg *model.Config) error {
	id := strings.TrimSpace(cfg.ProxyID)
	cfg.ProxyID = id
	if id == "" || id == directProxyChoice {
		return nil
	}
	var one int
	err := ex.QueryRow(`SELECT 1 FROM user_proxies WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		cfg.ProxyID = ""
		return nil
	}
	if err != nil {
		return fmt.Errorf("check config proxy %s: %w", id, err)
	}
	return nil
}

// PreparedConfigSave holds a normalized Config and its pre-marshaled JSON columns so heavy
// playlist normalization and serialization can happen off the UI thread.
type PreparedConfigSave struct {
	Config        *model.Config
	AutoAssignSeq bool
	urlTvgsJSON   string
	headersJSON   string
	metaJSON      string
	channelsJSON  string
	catsJSON      string
	banCatsJSON   string
	mergeIDsJSON  string
}

// PrepareConfigSave normalizes cfg once and pre-encodes all JSON columns for SQLite persistence.
func PrepareConfigSave(cfg *model.Config) (*PreparedConfigSave, error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	if strings.TrimSpace(cfg.ID) == "" {
		cfg.ID = NewID("cfg")
	}
	cfg.NormalizeDefaults()
	return PrepareConfigSaveNormalized(cfg)
}

// PrepareConfigSaveNormalized pre-encodes all JSON columns for a Config that has already been normalized,
// avoiding an extra O(N) pass on very large playlists.
func PrepareConfigSaveNormalized(cfg *model.Config) (*PreparedConfigSave, error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	if strings.TrimSpace(cfg.ID) == "" {
		cfg.ID = NewID("cfg")
	}
	cfg.UpdatedAt = time.Now()
	return &PreparedConfigSave{
		Config:       cfg,
		urlTvgsJSON:  mustMarshalJSON(cfg.URLTvgs, "[]"),
		headersJSON:  mustMarshalJSON(cfg.Headers, "{}"),
		metaJSON:     mustMarshalJSON(cfg.MetaData, "{}"),
		channelsJSON: mustMarshalJSON(cfg.Channels, "[]"),
		catsJSON:     mustMarshalJSON(cfg.CategoryList, "[]"),
		banCatsJSON:  mustMarshalJSON(cfg.BanCategoryList, "[]"),
		mergeIDsJSON: mustMarshalJSON(cfg.MergeSourceIDs, "[]"),
	}, nil
}

// UpdateConfigMetadata updates ONLY user-editable config metadata columns without touching
// channels_json, category_list_json, channel_count, or selected. Returns the new persisted rev.
func (s *Store) UpdateConfigMetadata(cfg *model.Config) (int64, error) {
	if cfg == nil || strings.TrimSpace(cfg.ID) == "" {
		return 0, errors.New("invalid config")
	}
	// The single UPDATE is wrapped in a transaction only so the proxy guard shares it: the
	// binding written here is checked against user_proxies atomically with the write.
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := clearMissingConfigProxyTx(tx, cfg); err != nil {
		return 0, err
	}
	headersJSON := mustMarshalJSON(cfg.Headers, "{}")
	metaJSON := mustMarshalJSON(cfg.MetaData, "{}")
	mergeIDsJSON := mustMarshalJSON(cfg.MergeSourceIDs, "[]")
	now := time.Now()
	const q = `
UPDATE configs SET
	title = ?,
	remote_url = ?,
	username = ?,
	password = ?,
	epg_url = ?,
	headers_json = ?,
	meta_data_json = ?,
	refresh_interval = ?,
	auto_refresh = ?,
	auto_refresh_preview = ?,
	no_preview = ?,
	hide_delay = ?,
	merge_source_ids_json = ?,
	proxy_id = ?,
	updated_at = ?,
	rev = rev + 1
WHERE id = ?
RETURNING rev;
`
	var newRev int64
	err = tx.QueryRow(q,
		cfg.DisplayTitle(), cfg.RemoteURL, cfg.Username, cfg.Password, cfg.EPGURL,
		headersJSON, metaJSON, cfg.RefreshInterval,
		boolToInt(cfg.AutoRefresh), boolToInt(cfg.AutoRefreshPreview),
		boolToInt(cfg.NoPreview), boolToInt(cfg.HideDelay),
		mergeIDsJSON, strings.TrimSpace(cfg.ProxyID), now.Unix(), cfg.ID,
	).Scan(&newRev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("配置不存在：%s", cfg.ID)
	}
	if err != nil {
		return 0, fmt.Errorf("update config metadata %s: %w", cfg.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	cfg.UpdatedAt = now
	cfg.Rev = newRev
	return newRev, nil
}

// GetConfigRev returns the current persisted rev for one config ID.
func (s *Store) GetConfigRev(id string) (int64, error) {
	var rev int64
	err := s.db.QueryRow(`SELECT rev FROM configs WHERE id = ?`, id).Scan(&rev)
	if err != nil {
		return 0, err
	}
	return rev, nil
}

// SelectedConfigID returns the ID of the currently selected non-archived config, or "".
func (s *Store) SelectedConfigID() (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM configs WHERE archive = 0 AND selected != 0 ORDER BY seq ASC, created_at ASC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

// ExpectedDepState describes the expected persisted state of one upstream dependency config
// when atomically committing a merge config refresh.
type ExpectedDepState struct {
	Exists  bool
	Archive bool
	Rev     int64
}

// SavePreparedConfigCAS atomically updates an existing Config using pre-marshaled JSON columns
// ONLY when its persisted rev matches expectedRev. It never modifies the selected flag and never
// resurrects a deleted configuration.
func (s *Store) SavePreparedConfigCAS(p *PreparedConfigSave, expectedRev int64) (int64, error) {
	return s.SavePreparedConfigCASWithDeps(p, expectedRev, nil)
}

func verifyExpectedDepsTx(tx *sql.Tx, expectedDeps map[string]ExpectedDepState) error {
	for depID, want := range expectedDeps {
		var archiveInt int
		var rev int64
		err := tx.QueryRow(`SELECT archive, rev FROM configs WHERE id = ?`, depID).Scan(&archiveInt, &rev)
		if errors.Is(err, sql.ErrNoRows) {
			if want.Exists {
				return ErrConfigConflict
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("check dep config %s: %w", depID, err)
		}
		if !want.Exists || (archiveInt != 0) != want.Archive || rev != want.Rev {
			return ErrConfigConflict
		}
	}
	return nil
}

// SavePreparedConfigCASWithDeps atomically verifies every expected upstream dependency state
// (existence, archive flag, and persisted rev) and updates the target config ONLY when its
// persisted rev matches expectedRev, all inside a single SQLite transaction.
func (s *Store) SavePreparedConfigCASWithDeps(p *PreparedConfigSave, expectedRev int64, expectedDeps map[string]ExpectedDepState) (int64, error) {
	if p == nil || p.Config == nil {
		return 0, errors.New("nil prepared config")
	}
	cfg := p.Config
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if err := verifyExpectedDepsTx(tx, expectedDeps); err != nil {
		return 0, err
	}
	if err := clearMissingConfigProxyTx(tx, cfg); err != nil {
		return 0, err
	}

	const q = `
UPDATE configs SET
	title=?,
	config_type=?,
	remote_url=?,
	username=?,
	password=?,
	epg_url=?,
	url_tvgs_json=?,
	catchup=?,
	catchup_source=?,
	headers_json=?,
	meta_data_json=?,
	extra_info=?,
	channels_json=?,
	category_list_json=?,
	ban_category_list_json=?,
	selected_category=?,
	channel_count=?,
	refresh_interval=?,
	auto_refresh=?,
	auto_refresh_preview=?,
	no_preview=?,
	hide_delay=?,
	archive=?,
	invalid=?,
	exp_date=?,
	merge_source_ids_json=?,
	proxy_id=?,
	updated_at=?,
	rev = rev + 1
WHERE id = ? AND rev = ?;
`
	res, err := tx.Exec(q,
		cfg.DisplayTitle(), string(cfg.Type), cfg.RemoteURL, cfg.Username, cfg.Password, cfg.EPGURL,
		p.urlTvgsJSON, cfg.Catchup, cfg.CatchupSource, p.headersJSON, p.metaJSON, cfg.ExtraInfo,
		p.channelsJSON, p.catsJSON, p.banCatsJSON, cfg.SelectedCategory,
		cfg.ChannelCount, cfg.RefreshInterval, boolToInt(cfg.AutoRefresh), boolToInt(cfg.AutoRefreshPreview),
		boolToInt(cfg.NoPreview), boolToInt(cfg.HideDelay), boolToInt(cfg.Archive), boolToInt(cfg.Invalid),
		cfg.ExpDate, p.mergeIDsJSON, cfg.ProxyID,
		cfg.UpdatedAt.Unix(),
		cfg.ID, expectedRev,
	)
	if err != nil {
		return 0, fmt.Errorf("save prepared config %s: %w", cfg.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, ErrConfigConflict
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	nextRev := expectedRev + 1
	cfg.Rev = nextRev
	return nextRev, nil
}

// SavePreparedConfig atomically persists a pre-marshaled Config without overwriting an existing row's selected flag.
// SavePreparedConfig inserts or updates a pre-marshaled Config without changing the currently selected config.
func (s *Store) SavePreparedConfig(p *PreparedConfigSave) error {
	return s.SavePreparedConfigWithDeps(p, nil)
}

// SavePreparedConfigWithDeps atomically verifies every expected upstream dependency state
// and inserts/updates a pre-marshaled Config without changing the currently selected config.
// A named proxy deleted while this save was being prepared is cleared inside the same
// transaction (clearMissingConfigProxyTx), and p.Config.ProxyID comes back as persisted.
func (s *Store) SavePreparedConfigWithDeps(p *PreparedConfigSave, expectedDeps map[string]ExpectedDepState) error {
	if p == nil || p.Config == nil {
		return errors.New("nil prepared config")
	}
	p.Config.Selected = false
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := verifyExpectedDepsTx(tx, expectedDeps); err != nil {
		return err
	}
	if p.AutoAssignSeq {
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(1) FROM configs WHERE id = ?`, p.Config.ID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			var nextSeq int
			if err := tx.QueryRow(`SELECT COALESCE(MAX(seq) + 1, 0) FROM configs`).Scan(&nextSeq); err != nil {
				return err
			}
			p.Config.Seq = nextSeq
		}
	}
	if err := execSaveConfig(tx, p, false); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveConfig inserts or updates a Config record without overwriting an existing row's selected flag.
func (s *Store) SaveConfig(cfg *model.Config) error {
	p, err := PrepareConfigSave(cfg)
	if err != nil {
		return err
	}
	return s.SavePreparedConfig(p)
}

func execSaveConfig(ex sqlExecer, p *PreparedConfigSave, updateSelected bool) error {
	cfg := p.Config
	// Both callers run this inside their write transaction, so the config row and the proxy
	// lookup below are atomic with DeleteUserProxyWithRevs: a prepared save whose named proxy
	// was deleted in the meantime is persisted (and handed back) following the global proxy.
	if err := clearMissingConfigProxyTx(ex, cfg); err != nil {
		return err
	}
	const qPreserveSelected = `
INSERT INTO configs (
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, selected, rev, created_at, updated_at
) VALUES (
	?, ?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?,
	?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, 1, ?, ?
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
	rev=configs.rev + 1,
	updated_at=excluded.updated_at
RETURNING rev;
`
	const qUpdateSelected = `
INSERT INTO configs (
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, selected, rev, created_at, updated_at
) VALUES (
	?, ?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?,
	?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, 1, ?, ?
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
	rev=configs.rev + 1,
	updated_at=excluded.updated_at
RETURNING rev;
`
	q := qPreserveSelected
	if updateSelected {
		q = qUpdateSelected
	}
	var newRev int64
	err := ex.QueryRow(q,
		cfg.ID, cfg.DisplayTitle(), string(cfg.Type), cfg.RemoteURL, cfg.Username, cfg.Password, cfg.EPGURL,
		p.urlTvgsJSON, cfg.Catchup, cfg.CatchupSource, p.headersJSON, p.metaJSON, cfg.ExtraInfo,
		p.channelsJSON, p.catsJSON, p.banCatsJSON, cfg.SelectedCategory,
		cfg.ChannelCount, cfg.Seq, cfg.RefreshInterval, boolToInt(cfg.AutoRefresh), boolToInt(cfg.AutoRefreshPreview),
		boolToInt(cfg.NoPreview), boolToInt(cfg.HideDelay), boolToInt(cfg.Archive), boolToInt(cfg.Invalid),
		cfg.ExpDate, p.mergeIDsJSON, cfg.ProxyID, boolToInt(cfg.Selected),
		cfg.CreatedAt.Unix(), cfg.UpdatedAt.Unix(),
	).Scan(&newRev)
	if err != nil {
		return fmt.Errorf("save config %s: %w", cfg.ID, err)
	}
	cfg.Rev = newRev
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
	proxy_id, selected, rev, created_at, updated_at
FROM configs
WHERE TRIM(id) <> ''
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
	proxy_id, selected, rev, created_at, updated_at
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

// DeleteConfigAndReconcile atomically deletes a config and reconciles persisted selection
// in a single transaction, returning the resulting active config ID (or "" if none usable).
func (s *Store) DeleteConfigAndReconcile(id string) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var wasSelected int
	_ = tx.QueryRow(`SELECT selected FROM configs WHERE id = ?`, id).Scan(&wasSelected)
	if _, err := tx.Exec(`DELETE FROM configs WHERE id = ?`, id); err != nil {
		return "", err
	}
	activeID, err := reconcileSelectionTx(tx, wasSelected != 0)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return activeID, nil
}

// SetConfigArchiveAndReconcile atomically toggles a config's archive status and reconciles
// persisted selection in a single transaction, returning the resulting active config ID.
func (s *Store) SetConfigArchiveAndReconcile(id string, archive bool) (string, error) {
	activeID, _, err := s.SetConfigArchiveAndReconcileWithRev(id, archive)
	return activeID, err
}

// SetConfigArchiveAndReconcileWithRev atomically toggles a config's archive status and reconciles
// persisted selection in a single transaction, returning both the resulting active config ID and
// the target config's updated rev column.
func (s *Store) SetConfigArchiveAndReconcileWithRev(id string, archive bool) (string, int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()

	var wasSelected int
	_ = tx.QueryRow(`SELECT selected FROM configs WHERE id = ?`, id).Scan(&wasSelected)
	var newRev int64
	err = tx.QueryRow(
		`UPDATE configs SET archive = ?, selected = CASE WHEN ? != 0 THEN 0 ELSE selected END, updated_at = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
		boolToInt(archive), boolToInt(archive), time.Now().Unix(), id,
	).Scan(&newRev)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, fmt.Errorf("配置不存在：%s", id)
	}
	if err != nil {
		return "", 0, err
	}
	// Only fall back to another usable config when the currently applied config was archived.
	// Deleting/archiving an unapplied config or unarchiving must never silently apply another config.
	activeID, err := reconcileSelectionTx(tx, archive && wasSelected != 0)
	if err != nil {
		return "", 0, err
	}
	if err := tx.Commit(); err != nil {
		return "", 0, err
	}
	return activeID, newRev, nil
}

// reconcileSelectionTx ensures at most one non-archived config is selected.
// When allowFallback is true and no config is selected, it picks the first usable non-archived config;
// otherwise an unselected state stays unselected until the user explicitly chooses Apply.
func reconcileSelectionTx(tx *sql.Tx, allowFallback bool) (string, error) {
	// Ensure archived configs are never marked selected.
	if _, err := tx.Exec(`UPDATE configs SET selected = 0 WHERE archive != 0 AND selected != 0`); err != nil {
		return "", err
	}
	var currentID string
	err := tx.QueryRow(`SELECT id FROM configs WHERE archive = 0 AND selected != 0 ORDER BY seq ASC, created_at ASC LIMIT 1`).Scan(&currentID)
	if err == nil && currentID != "" {
		// Enforce single selection invariant.
		if _, err := tx.Exec(`UPDATE configs SET selected = CASE WHEN id = ? THEN 1 ELSE 0 END`, currentID); err != nil {
			return "", err
		}
		return currentID, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if !allowFallback {
		return "", nil
	}
	var fallbackID string
	err = tx.QueryRow(`SELECT id FROM configs WHERE archive = 0 ORDER BY seq ASC, created_at ASC LIMIT 1`).Scan(&fallbackID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(`UPDATE configs SET selected = CASE WHEN id = ? THEN 1 ELSE 0 END`, fallbackID); err != nil {
		return "", err
	}
	return fallbackID, nil
}

// SavePreparedAndSelectConfig atomically persists a pre-marshaled Config and marks it as the
// sole selected config without re-normalizing or re-marshaling JSON on the caller.
func (s *Store) SavePreparedAndSelectConfig(p *PreparedConfigSave) error {
	return s.SavePreparedAndSelectConfigWithDeps(p, nil)
}

// SavePreparedAndSelectConfigWithDeps atomically verifies every expected upstream dependency
// state, inserts/updates the pre-marshaled Config, and marks it as the sole selected config
// in a single SQLite transaction. Returns ErrConfigConflict if any dependency changed, was
// archived, or was deleted before commit.
func (s *Store) SavePreparedAndSelectConfigWithDeps(p *PreparedConfigSave, expectedDeps map[string]ExpectedDepState) error {
	if p == nil || p.Config == nil {
		return errors.New("nil prepared config")
	}
	if p.Config.Archive {
		return errors.New("已归档的配置不能设为当前应用配置")
	}
	p.Config.Selected = true

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := verifyExpectedDepsTx(tx, expectedDeps); err != nil {
		return err
	}
	if p.AutoAssignSeq {
		var exists int
		if err := tx.QueryRow(`SELECT COUNT(1) FROM configs WHERE id = ?`, p.Config.ID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			var nextSeq int
			if err := tx.QueryRow(`SELECT COALESCE(MAX(seq) + 1, 0) FROM configs`).Scan(&nextSeq); err != nil {
				return err
			}
			p.Config.Seq = nextSeq
		}
	}
	if _, err := tx.Exec(`UPDATE configs SET selected = 0`); err != nil {
		return err
	}
	if err := execSaveConfig(tx, p, true); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveAndSelectConfig atomically saves cfg and marks it as the single selected config.
// Refuses to select an archived config.
func (s *Store) SaveAndSelectConfig(cfg *model.Config) error {
	if cfg == nil {
		return errors.New("nil config")
	}
	if cfg.Archive {
		return errors.New("已归档的配置不能设为当前应用配置")
	}
	cfg.Selected = true
	p, err := PrepareConfigSave(cfg)
	if err != nil {
		return err
	}
	return s.SavePreparedAndSelectConfig(p)
}

// SelectConfig marks exactly one non-archived existing config as selected.
// Passing an empty id clears all selections.
func (s *Store) SelectConfig(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if strings.TrimSpace(id) != "" {
		var archive int
		err := tx.QueryRow(`SELECT archive FROM configs WHERE id = ?`, id).Scan(&archive)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("配置不存在：%s", id)
		}
		if err != nil {
			return err
		}
		if archive != 0 {
			return errors.New("已归档的配置不能应用")
		}
	}

	if _, err := tx.Exec(`UPDATE configs SET selected = 0`); err != nil {
		return err
	}
	if strings.TrimSpace(id) != "" {
		if _, err := tx.Exec(`UPDATE configs SET selected = 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListFavorites returns all saved standalone favorites ordered deterministically by seq ASC, created_at DESC, key ASC.
func (s *Store) ListFavorites() ([]model.Favorite, error) {
	rows, err := s.db.Query(`SELECT key, channel_json, seq, created_at FROM favorites ORDER BY seq ASC, created_at DESC, key ASC`)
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
		if fav.Channel == nil {
			fav.Channel = model.Channel{}
		}
		// Enforce one canonical key & unique favorite-specific EntryID derived from current channel identity.
		canonicalKey := fav.Channel.RecomputeKey()
		fav.Key = canonicalKey
		fav.Channel[model.KeyEntryID] = canonicalKey
		fav.CreatedAt = time.Unix(created, 0)
		out = append(out, fav)
	}
	return out, rows.Err()
}

// DeleteFavorites removes every favorite whose key is listed in keys, in one SQLite transaction,
// and returns how many rows were deleted. Keys are trimmed and de-duplicated and blank ones are
// ignored, so an empty list is a no-op returning (0, nil). A key with no row is skipped, and every
// surviving row keeps its seq and created_at, so the order of what remains is untouched.
func (s *Store) DeleteFavorites(keys []string) (int, error) {
	uniq := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		uniq = append(uniq, k)
	}
	if len(uniq) == 0 {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	deleted := 0
	for _, k := range uniq {
		res, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, k)
		if err != nil {
			return 0, fmt.Errorf("delete favorite %s: %w", k, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		deleted += int(n)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}

// ToggleFavorite atomically adds or removes a channel snapshot from favorites.
// Returns true if now favorited, false if removed.
func (s *Store) ToggleFavorite(ch model.Channel) (bool, error) {
	cp := ch.Clone()
	rawKey := strings.TrimSpace(cp[model.KeyChannelKey])
	if cp.FusionIdentity() != "" || cp.RequestHeaderIdentity() != "" {
		rawKey = ""
	}
	key := cp.RecomputeKey()
	cp[model.KeyEntryID] = key

	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// Find any matching row by canonical key, raw key, or legacy row whose JSON resolves to canonical key.
	matchKeys := []string{}
	rows, err := tx.Query(`SELECT key, channel_json FROM favorites`)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var rowKey, chJSON string
		if err := rows.Scan(&rowKey, &chJSON); err != nil {
			_ = rows.Close()
			return false, err
		}
		if rowKey == key || (rawKey != "" && rowKey == rawKey) {
			matchKeys = append(matchKeys, rowKey)
			continue
		}
		var stored model.Channel
		if err := json.Unmarshal([]byte(chJSON), &stored); err == nil && stored != nil && stored.RecomputeKey() == key {
			matchKeys = append(matchKeys, rowKey)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	if len(matchKeys) > 0 {
		for _, mk := range matchKeys {
			if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, mk); err != nil {
				return false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}
	data, err := json.Marshal(cp)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, ?)`,
		key, string(data), time.Now().Unix(),
	); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// UpsertFavorite inserts or updates a standalone favorite record using one canonical key.
func (s *Store) UpsertFavorite(fav model.Favorite) error {
	return s.UpdateFavorite(fav.Key, fav)
}

// UpdateFavorite atomically updates a favorite record, keeping row key and embedded channel key/EntryID aligned.
func (s *Store) UpdateFavorite(oldKey string, fav model.Favorite) error {
	cp := fav.Channel.Clone()
	newKey := cp.RecomputeKey()
	cp[model.KeyEntryID] = newKey

	data, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	created := fav.CreatedAt.Unix()
	if fav.CreatedAt.IsZero() {
		created = time.Now().Unix()
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if oldKey != "" && oldKey != newKey {
		if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, oldKey); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET channel_json=excluded.channel_json, seq=excluded.seq, created_at=excluded.created_at`,
		newKey, string(data), fav.Seq, created,
	); err != nil {
		return err
	}
	return tx.Commit()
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

// DeleteSetting removes one key from kv_settings without touching other persisted keys.
func (s *Store) DeleteSetting(key string) error {
	_, err := s.db.Exec(`DELETE FROM kv_settings WHERE k = ?`, key)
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
		&cfg.ProxyID, &selected, &cfg.Rev, &createdUnix, &updatedUnix,
	)
	if err != nil {
		return nil, err
	}
	cfg.Type = model.ConfigType(cfgType)
	_ = json.Unmarshal([]byte(urlTvgsJSON), &cfg.URLTvgs)
	_ = json.Unmarshal([]byte(headersJSON), &cfg.Headers)
	_ = json.Unmarshal([]byte(metaJSON), &cfg.MetaData)
	if strings.TrimSpace(channelsJSON) != "" {
		if uErr := json.Unmarshal([]byte(channelsJSON), &cfg.Channels); uErr != nil {
			return nil, fmt.Errorf("decode config %s channels_json: %w", cfg.ID, uErr)
		}
	}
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
