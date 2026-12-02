package store

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"

	"binggantv/internal/model"
)

// configRevSeqKey is the internal kv_settings key holding the persistent monotonic config
// revision sequence. It is never exported into a user backup and is preserved across
// replace restores: a config restored after its row was deleted must receive a rev higher
// than any rev previously issued for that ID, or a stale CAS write prepared before the
// restore would match the restored row and overwrite it.
const configRevSeqKey = "__internal_config_rev_seq"

// storeSchemaVersion is the PRAGMA user_version this build writes after its startup
// migrations complete. Version 4 separates playback state and marks a database whose configs
// table has every column (including the category_map_json derived cache), whose lookup
// indexes exist, whose favorite and recently-played keys were canonicalized, and whose config
// revision sequence was seeded, so a later Open can skip those passes entirely instead of
// rescanning every favorite row and the configs table on each launch.
// Bump it whenever init gains a migration, and make the new migration run for every stored
// version below the new value.
//
// The archive=1,selected=1 repair and its SQLite triggers are deliberately NOT a versioned
// migration: they run on every Open regardless of user_version. Another build sharing this
// database (for example a v4 build that does not know any newer marker) can reintroduce the
// split-brain pair at any time, and only the triggers stop it at the SQL layer. Keeping the
// constant at 4 also keeps user_version compatible with v4's favorite-marker logic: a v4
// restore of legacy keys lowers any version above 3 to legacyFavoritesPendingSchemaVersion,
// so this build and v4 both rerun their favorite repair on the next Open.
const storeSchemaVersion = 4

// legacyFavoritesPendingSchemaVersion marks a database whose favorites table may still hold
// pre-canonicalization keys after a restore. It must stay below 4: a version 4 build (this one
// included) treats user_version 4 as "every favorite key is already canonical" and skips its
// startup repair entirely, so a restore that leaves legacy keys has to write a marker those
// builds still consider pending. Every build at version 4 or later reruns its whole migration
// block for any stored version below its own, so 3 makes each of them repair the restored rows
// on the next Open.
const legacyFavoritesPendingSchemaVersion = 3

// prereleaseSchemaVersionV5 was briefly written by an intermediate build with the same
// table schema as v4. Leaving user_version at 5 breaks an older v4 backup restore (which
// only lowers user_version when it equals 4), so Open repairs favorite keys on a v5
// database and normalizes user_version back to 4 (or 3 if a collision left legacy keys).
const prereleaseSchemaVersionV5 = 5

// Store persists configurations, favorites, and settings in pure-Go SQLite.
type Store struct {
	db        *sql.DB
	path      string
	inMemory  bool
	closeOnce sync.Once
	closeErr  error
}

// IsInMemory reports whether this store was opened with ":memory:".
func (s *Store) IsInMemory() bool {
	return s == nil || s.inMemory
}

// SQLite creates sidecars itself. Restrict the containing directory before opening
// SQLite so a new sidecar is private even before its file mode is tightened.
func privateDBDir(dir string) error {
	if runtime.GOOS == "windows" {
		// A junction anywhere in a yet-to-be-created path would redirect both
		// directory creation and the protected ACL onto another directory tree.
		for parent := dir; filepath.Dir(parent) != parent; parent = filepath.Dir(parent) {
			info, err := os.Lstat(parent)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				return errors.New("database directory must be a real directory")
			}
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		if filepath.Dir(dir) == dir {
			return errors.New("database requires a private data directory")
		}
		// The protected DACL propagates to the sidecars SQLite creates.
		return restrictPathToCurrentUser(dir, true)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("database directory must be a real directory")
	}
	if info.Mode() == (os.ModeDir | 0o700) {
		return nil
	}
	if filepath.Dir(dir) == dir || info.Mode()&os.ModeSticky != 0 {
		return errors.New("database requires a private data directory")
	}
	return os.Chmod(dir, 0o700)
}

// The directory is private before these checks run. Use Lstat to reject links
// and special files, including sidecars SQLite might otherwise reuse.
func privateDBFile(path string) error {
	if runtime.GOOS == "windows" {
		// Legacy databases and sidecars can still have their original permissive ACLs.
		err := restrictPathToCurrentUser(path, false)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("database and sidecars must be regular files")
	}
	if info.Mode() != 0o600 {
		return os.Chmod(path, 0o600)
	}
	return nil
}

func tightenDBPermissions(dbPath string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := privateDBFile(dbPath + suffix); err != nil {
			return fmt.Errorf("secure database file %q: %w", filepath.Base(dbPath)+suffix, err)
		}
	}
	return nil
}

// tightenSidecarPermissions re-restricts this store's WAL/SHM sidecars to 0600 mid-session.
// tightenDBPermissions only runs on Open/Close, but SQLite creates -wal/-shm lazily on the
// first write and legitimately re-creates them if they are removed; a sidecar that appears
// (or is widened, e.g. by a backup tool or a permissive umask) after Open holds the same
// plaintext credentials as the database and would stay group/other-readable until the next
// restart. Callers run this after writing sensitive rows instead.
//
// On Unix this uses Lstat and changes the mode only on regular files. On Windows it
// reapplies the owner-only DACL through a handle that rejects reparse points.
func (s *Store) tightenSidecarPermissions() {
	if s == nil || s.inMemory {
		return
	}
	tightenSidecarPermissionsForPath(s.path)
}

func (s *Store) finishSensitiveWrite(err error) error {
	if err == nil {
		s.tightenSidecarPermissions()
	}
	return err
}

// tightenSidecarPermissionsForPath is the path-level half of tightenSidecarPermissions so
// callers holding only a path (and the tests) can use it without a Store.
func tightenSidecarPermissionsForPath(dbPath string) {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = privateDBFile(dbPath + suffix)
	}
}

func DefaultDBPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("user configuration directory must be absolute")
	}
	appDir := filepath.Join(dir, "kankan")
	if err := privateDBDir(appDir); err != nil {
		return "", err
	}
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
	if strings.HasPrefix(dbPath, "file:") {
		return nil, errors.New("database requires a filesystem path or :memory:")
	}
	inMem := dbPath == ":memory:"
	if !inMem {
		if runtime.GOOS == "windows" {
			// Validate the supplied components before FullPath can trim trailing
			// spaces/dots or resolve a device alias. A plain database filename is
			// never a named stream, device namespace or volume root.
			if !validWindowsDatabasePath(dbPath) {
				return nil, fmt.Errorf("invalid Windows database path %q", dbPath)
			}
		}
		abs, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("resolve db path: %w", err)
		}
		dbPath = abs
		if err := privateDBDir(filepath.Dir(dbPath)); err != nil {
			return nil, fmt.Errorf("secure db dir: %w", err)
		}
		if err := tightenDBPermissions(dbPath); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("create db file: %w", err)
		}
		if f != nil {
			var modeErr error
			if runtime.GOOS != "windows" {
				modeErr = f.Chmod(0o600)
			}
			if err := errors.Join(modeErr, f.Close()); err != nil {
				return nil, fmt.Errorf("secure new db file: %w", err)
			}
		}
	}
	var configure func(*sqlite3.Conn) error
	if !inMem {
		// A replacement connection must inherit the same timeout, sync and temp settings.
		configure = func(conn *sqlite3.Conn) error {
			return conn.Exec(`PRAGMA busy_timeout=5000; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA temp_store=MEMORY;`)
		}
	}
	db, err := driver.Open(dbPath, configure)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single writer connection prevents SQLITE_BUSY under desktop concurrent refreshes.
	db.SetMaxOpenConns(1)

	s := &Store{db: db, path: dbPath, inMemory: inMem}
	initErr := s.init()
	var permErr error
	if !inMem {
		permErr = tightenDBPermissions(dbPath)
	}
	if err := errors.Join(initErr, permErr); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database handle. For filesystem databases it first truncates
// the WAL so the on-disk file is compact and fully checkpointed on the next open.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.closeOnce.Do(func() { s.closeErr = s.close() })
	return s.closeErr
}

func (s *Store) close() error {
	if s.inMemory {
		return s.db.Close()
	}
	permErr := privateDBDir(filepath.Dir(s.path))
	if permErr == nil {
		permErr = tightenDBPermissions(s.path)
	}
	if permErr == nil {
		// A checkpoint failure is not fatal if SQLite closes cleanly.
		_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	closeErr := s.db.Close()
	if permErr != nil {
		return errors.Join(permErr, closeErr)
	}
	return errors.Join(closeErr, tightenDBPermissions(s.path))
}

func (s *Store) init() error {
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
	category_map_json TEXT NOT NULL DEFAULT '',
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

CREATE TABLE IF NOT EXISTS config_last_play (
	config_id TEXT PRIMARY KEY,
	last_play_json TEXT NOT NULL
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS delete_config_last_play AFTER DELETE ON configs BEGIN
	DELETE FROM config_last_play WHERE config_id = OLD.id;
END;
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
	// Schema changes, canonicalized rows and the version marker must become
	// visible together, including when another handle opens the same database.
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(schema); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}
	// Extra tables are created unconditionally: CREATE TABLE IF NOT EXISTS is a catalog lookup,
	// not a scan, and a database created by a build that predates one of them still needs it.
	if err := initExtraTables(tx); err != nil {
		return err
	}
	userVersion, err := schemaVersion(tx)
	if err != nil {
		return err
	}
	if userVersion < storeSchemaVersion {
		if err := ensureConfigColumns(tx); err != nil {
			return err
		}
	}
	// The archive/selection invariant is repaired and enforced on every open, even when
	// user_version is current: another build sharing this database does not run these
	// migrations and can still write the split-brain pair with its unpatched SQL. The triggers
	// make the invariant hold at the SQLite layer, and the idempotent repair cleans up rows a
	// pre-trigger build already left behind.
	if err := clearArchivedConfigSelection(tx); err != nil {
		return err
	}
	if err := ensureArchiveSelectionTriggers(tx); err != nil {
		return err
	}
	if userVersion == prereleaseSchemaVersionV5 {
		canonical, err := migrateFavoriteKeys(tx)
		if err != nil {
			return err
		}
		targetVersion := legacyFavoritesPendingSchemaVersion
		if canonical {
			targetVersion = storeSchemaVersion
		}
		if err := setSchemaVersion(tx, targetVersion); err != nil {
			return err
		}
		return tx.Commit()
	}
	if userVersion >= storeSchemaVersion {
		return tx.Commit()
	}
	if err := createIndexes(tx); err != nil {
		return err
	}
	canonical, err := migrateFavoriteKeys(tx)
	if err != nil {
		return err
	}
	if err := migrateCanonicalHistoryKeys(tx); err != nil {
		return err
	}
	if err := seedConfigRevSeq(tx); err != nil {
		return err
	}
	// A collision leaves a legacy row addressable under its stored key. Keep
	// the old version so toggles can find it and the next open retries migration.
	if canonical {
		if err := setSchemaVersion(tx, storeSchemaVersion); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// schemaVersion reads PRAGMA user_version, the migration state marker SQLite stores inside
// the database file itself (no extra table, no user-visible key).
func schemaVersion(tx *sql.Tx) (int, error) {
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	return version, nil
}

// setSchemaVersion records that every migration up to version has completed. PRAGMA does not
// accept bound parameters, so the version is formatted from an integer constant.
func setSchemaVersion(tx *sql.Tx, version int) error {
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
		return fmt.Errorf("record schema version: %w", err)
	}
	return nil
}

// createIndexes adds the lookup/order indexes used by the hot list, history, resume and
// bookmark queries. They are created after the tables exist so both fresh and upgraded
// databases get them; CREATE INDEX IF NOT EXISTS makes the call idempotent on every open.
func createIndexes(tx *sql.Tx) error {
	const indexes = `
CREATE INDEX IF NOT EXISTS idx_recently_play_order ON recently_play(played_at DESC, seq DESC);
CREATE INDEX IF NOT EXISTS idx_playback_progress_lookup ON playback_progress(kind, id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_favorites_order ON favorites(seq ASC, created_at DESC, key ASC);
CREATE INDEX IF NOT EXISTS idx_browser_bookmarks_active ON browser_bookmarks(is_removed, position ASC);
`
	if _, err := tx.Exec(indexes); err != nil {
		return fmt.Errorf("init indexes: %w", err)
	}
	return nil
}

// clearArchivedConfigSelection repairs databases written by builds that persisted the
// split-brain pair archive=1,selected=1 when a selected config was archived through
// SaveConfig. Every current write and read path treats an archived config as unselected
// (writeConfigRow forces the flag to 0 and SelectedConfigID filters on archive = 0), but the
// stored flag itself survived, so GetConfig and the list paths kept reporting the archived
// row as selected and a later unarchived save silently applied it. The statement is
// idempotent and runs on every open, never behind the version marker: a database that a v4
// build dirtied while user_version already said 4 must still be repaired.
func clearArchivedConfigSelection(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE configs SET selected = 0 WHERE archive != 0 AND selected != 0`); err != nil {
		return fmt.Errorf("clear archived config selection: %w", err)
	}
	return nil
}

// ensureArchiveSelectionTriggers installs the SQLite-level backstop for the archive/selection
// invariant. This build's Go writers already force selected=0 for archived rows, but an older
// build sharing the database does not: its unpatched SQL can archive a selected config with
// UPDATE configs SET archive=1, or insert archive=1,selected=1 directly. The triggers clear
// selected inside the same statement, so no reader — including the older build — ever observes
// the split-brain pair. CREATE TRIGGER IF NOT EXISTS makes the call idempotent, and the
// trigger bodies only modify selected (never rev or updated_at), so they cannot disturb the
// revision CAS or RETURNING contracts.
//
// Recursion is not a concern: the body sets selected=0, which makes the WHEN clause false. Even
// with PRAGMA recursive_triggers enabled the trigger can fire at most once more and then
// immediately terminates.
func ensureArchiveSelectionTriggers(tx *sql.Tx) error {
	specs := []struct {
		name string
		ddl  string
	}{
		{
			name: "configs_clear_selected_on_archive_insert",
			ddl: `CREATE TRIGGER configs_clear_selected_on_archive_insert
AFTER INSERT ON configs
WHEN NEW.archive != 0 AND NEW.selected != 0
BEGIN
	UPDATE configs SET selected = 0 WHERE rowid = NEW.rowid;
END`,
		},
		{
			name: "configs_clear_selected_on_archive_update",
			ddl: `CREATE TRIGGER configs_clear_selected_on_archive_update
AFTER UPDATE OF archive, selected ON configs
WHEN NEW.archive != 0 AND NEW.selected != 0
BEGIN
	UPDATE configs SET selected = 0 WHERE rowid = NEW.rowid;
END`,
		},
	}
	for _, spec := range specs {
		var existingSQL sql.NullString
		err := tx.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, spec.name).Scan(&existingSQL)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("inspect trigger %s: %w", spec.name, err)
		}
		if err == nil && existingSQL.Valid && strings.Contains(existingSQL.String, "WHERE rowid = NEW.rowid") {
			continue
		}
		if _, err := tx.Exec(`DROP TRIGGER IF EXISTS ` + spec.name); err != nil {
			return fmt.Errorf("drop stale trigger %s: %w", spec.name, err)
		}
		if _, err := tx.Exec(spec.ddl); err != nil {
			return fmt.Errorf("create trigger %s: %w", spec.name, err)
		}
	}
	return nil
}

// seedConfigRevSeq raises the persistent revision sequence to at least the highest rev
// currently persisted, so an upgraded database that predates the sequence can never hand a
// restored config a revision below one that was already issued.
func seedConfigRevSeq(tx *sql.Tx) error {
	var maxRev int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(rev), 0) FROM configs`).Scan(&maxRev); err != nil {
		return fmt.Errorf("seed config rev sequence: %w", err)
	}
	return bumpConfigRevSeqTx(tx, maxRev)
}

func ensureConfigColumns(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT name FROM pragma_table_info('configs')`)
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
		{"category_map_json", `ALTER TABLE configs ADD COLUMN category_map_json TEXT NOT NULL DEFAULT ''`},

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
		if _, err := tx.Exec(m.ddl); err != nil {
			return fmt.Errorf("add configs.%s column: %w", m.name, err)
		}
	}
	if existing["last_play_json"] {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO config_last_play SELECT id,last_play_json FROM configs;
			ALTER TABLE configs DROP COLUMN last_play_json`); err != nil {
			return fmt.Errorf("migrate config playback state: %w", err)
		}
	}
	// Empty legacy configs also need a row so a later refresh preserves a cleared last play.
	if _, err := tx.Exec(`INSERT OR IGNORE INTO config_last_play SELECT id,'' FROM configs`); err != nil {
		return err
	}
	return nil
}

// isSQLiteCorruptError reports whether err indicates a corrupted or non-SQLite database file.
func isSQLiteCorruptError(err error) bool {
	return errors.Is(err, sqlite3.CORRUPT) || errors.Is(err, sqlite3.NOTADB)
}

// Serialize the rare recovery path so two concurrent openers cannot quarantine
// a freshly recovered store based on the same stale corruption result.
var recoveryMu sync.RWMutex

// OpenOrRecover quarantines a corrupt SQLite database and its sidecars before
// opening a fresh database. It returns the quarantined database path.
func OpenOrRecover(path string) (*Store, string, error) {
	recoveryMu.RLock()
	st, err := Open(path)
	recoveryMu.RUnlock()
	if err == nil {
		return st, "", nil
	}
	if path == "" || path == ":memory:" || !isSQLiteCorruptError(err) {
		return nil, "", err
	}
	recoveryMu.Lock()
	defer recoveryMu.Unlock()
	if st, err = Open(path); err == nil || !isSQLiteCorruptError(err) {
		return st, "", err
	}
	backupPath, quarantineErr := quarantineDatabase(path)
	if quarantineErr != nil {
		return nil, backupPath, fmt.Errorf("quarantine corrupt db: %w (original: %w)", quarantineErr, err)
	}
	fresh, openErr := Open(path)
	return fresh, backupPath, openErr
}

func quarantineDatabase(path string) (string, error) {
	dir, err := os.MkdirTemp(filepath.Dir(path), filepath.Base(path)+".corrupt-*")
	if err != nil {
		return "", err
	}
	if err := privateDBDir(dir); err != nil {
		return "", errors.Join(fmt.Errorf("secure quarantine directory: %w", err), os.Remove(dir))
	}
	backupPath := filepath.Join(dir, filepath.Base(path))
	var moved []string
	rollback := func(moveErr error) (string, error) {
		var failures []error
		for i := len(moved) - 1; i >= 0; i-- {
			suffix := moved[i]
			original := path + suffix
			if _, err := os.Lstat(original); !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, fmt.Errorf("original path unavailable during quarantine rollback: %s", original))
				continue
			}
			if err := renameQuarantinedFile(backupPath+suffix, original); err != nil {
				failures = append(failures, fmt.Errorf("roll back quarantine of %s: %w", original, err))
			}
		}
		if len(failures) != 0 {
			return backupPath, errors.Join(moveErr, errors.Join(failures...))
		}
		_ = os.Remove(dir)
		return "", moveErr
	}

	// Keep the database at its original path until every sidecar has moved.
	sidecars := []string{"-wal", "-shm", "-journal"}
	for _, suffix := range append(sidecars, "") {
		info, err := os.Lstat(path + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return rollback(err)
		}
		if !info.Mode().IsRegular() {
			return rollback(fmt.Errorf("quarantine expected a regular file at %s", path+suffix))
		}
		if err := renameQuarantinedFile(path+suffix, backupPath+suffix); err != nil {
			return rollback(err)
		}
		moved = append(moved, suffix)
	}
	for _, suffix := range sidecars {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			// A concurrent writer may have created a sidecar. Restore the database
			// without replacing the new sidecar and stop recovery.
			return rollback(fmt.Errorf("sidecar remains after quarantine: %s", path+suffix))
		}
	}
	if err := tightenDBPermissions(backupPath); err != nil {
		return rollback(err)
	}
	return backupPath, nil
}

// migrateFavoriteKeys transactionally canonicalizes any legacy favorite row whose SQL key
// disagrees with its channel's canonical key, aligns embedded KeyChannelKey/KeyEntryID, and
// reports whether every row is canonical afterwards.
//
// A legacy row whose canonical key is already taken by a row carrying a *different* channel
// snapshot is never overwritten: the two are distinct favorites that only happen to share a
// deduplication key (for example rows written before request-header identity distinguished
// them), so the newly processed row is left untouched under its legacy key and the pass
// reports false. Identical snapshots under two legacy keys are the same record and are
// deduplicated down to one row. Callers keep ToggleFavorite's fallback scan alive whenever
// the pass reports false.
func migrateFavoriteKeys(tx *sql.Tx) (bool, error) {
	type favMigrationRow struct {
		key       string
		canonical model.Channel // canonicalized channel; nil for corrupt/unparseable rows
		newKey    string        // non-empty when the row needs a write
		chJSON    string        // canonical JSON for that write
		seq       int
		createdAt int64
	}
	rows, err := tx.Query(`SELECT key, channel_json, seq, created_at FROM favorites ORDER BY key`)
	if err != nil {
		return false, fmt.Errorf("scan legacy favorites: %w", err)
	}
	byKey := make(map[string]*favMigrationRow)
	order := make([]string, 0)
	for rows.Next() {
		var oldKey, chJSON string
		var seq int
		var createdAt int64
		if err := rows.Scan(&oldKey, &chJSON, &seq, &createdAt); err != nil {
			_ = rows.Close()
			return false, err
		}
		row := &favMigrationRow{key: oldKey, seq: seq, createdAt: createdAt}
		var ch model.Channel
		if uErr := json.Unmarshal([]byte(chJSON), &ch); uErr == nil && len(ch) > 0 {
			origEmbeddedKey := ch[model.KeyChannelKey]
			origEntryID := ch[model.KeyEntryID]
			canonicalKey := ch.RecomputeKey()
			ch[model.KeyEntryID] = canonicalKey
			row.canonical = ch
			if oldKey != canonicalKey || origEmbeddedKey != canonicalKey || origEntryID != canonicalKey {
				data, mErr := json.Marshal(ch)
				if mErr != nil {
					_ = rows.Close()
					return false, mErr
				}
				row.newKey = canonicalKey
				row.chJSON = string(data)
			}
		}
		// Corrupt/unparseable rows stay in byKey as occupants (canonical == nil) so a
		// migration can never overwrite one; they are skipped instead of collapsing into a
		// blank favorite.
		byKey[oldKey] = row
		order = append(order, oldKey)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	// Compute the actual movable/droppable set iteratively (fixed-point): a relocating row
	// can vacate its current key only if its target is genuinely unoccupied (or itself
	// vacated by a row that moves/drops), or if it deduplicates into an identical snapshot
	// occupying its target. Any blocked row stays at its current key, which in turn blocks
	// upstream rows targeting it (e.g. A->B, B->C with C occupied keeps both A and B intact).
	leaving := make(map[string]bool, len(byKey))
	var refreshes []*favMigrationRow
	for _, key := range order {
		row := byKey[key]
		if row.newKey == "" {
			continue
		}
		if row.newKey == row.key {
			// Same key, stale embedded KeyChannelKey/KeyEntryID: rewrite the payload in place.
			refreshes = append(refreshes, row)
			continue
		}
		leaving[key] = true
	}

	for {
		changed := false
		// Track the first leaving row claiming each vacated/free target key in deterministic order.
		claimed := make(map[string]*favMigrationRow)
		for _, key := range order {
			if !leaving[key] {
				continue
			}
			row := byKey[key]
			target := row.newKey
			if occ, exists := byKey[target]; exists && !leaving[target] {
				// Target is held by a stationary or already-blocked row.
				if occ.canonical != nil && favoriteChannelsEqual(occ.canonical, row.canonical) {
					// Identical snapshot already owns target: this row can still drop.
					continue
				}
				leaving[key] = false
				changed = true
				continue
			}
			if first, taken := claimed[target]; taken {
				if first.canonical != nil && favoriteChannelsEqual(first.canonical, row.canonical) {
					// Duplicate of the row moving into target: this row can still drop.
					continue
				}
				leaving[key] = false
				changed = true
				continue
			}
			claimed[target] = row
		}
		if !changed {
			break
		}
	}

	canonical := true
	var moves, drops []*favMigrationRow
	claimed := make(map[string]*favMigrationRow)
	for _, key := range order {
		row := byKey[key]
		if row.newKey == "" || row.newKey == row.key {
			continue
		}
		if !leaving[key] {
			// Blocked by a distinct favorite occupying the canonical key (directly or via a chain).
			canonical = false
			continue
		}
		target := row.newKey
		if occ, exists := byKey[target]; exists && !leaving[target] {
			// Stationary identical occupant owns target; drop this duplicate legacy row.
			if occ.canonical != nil && favoriteChannelsEqual(occ.canonical, row.canonical) {
				drops = append(drops, row)
				continue
			}
			canonical = false
			continue
		}
		if _, taken := claimed[target]; taken {
			// Another leaving row with an identical snapshot already moves into target.
			drops = append(drops, row)
			continue
		}
		claimed[target] = row
		moves = append(moves, row)
	}
	if len(moves) == 0 && len(refreshes) == 0 && len(drops) == 0 {
		return canonical, nil
	}

	// Two-phase update: delete all vacated keys first so swapped legacy keys (A->B, B->A)
	// and chains (A->B->C) never collide on insert. Plain INSERT fails and rolls back the
	// transaction on any unexpected primary-key conflict instead of silently overwriting.
	for _, row := range drops {
		if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, row.key); err != nil {
			return false, err
		}
	}
	for _, row := range moves {
		if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, row.key); err != nil {
			return false, err
		}
	}
	for _, row := range moves {
		if _, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)`,
			row.newKey, row.chJSON, row.seq, row.createdAt,
		); err != nil {
			return false, err
		}
	}
	for _, row := range refreshes {
		if _, err := tx.Exec(`UPDATE favorites SET channel_json = ? WHERE key = ?`, row.chJSON, row.key); err != nil {
			return false, err
		}
	}
	return canonical, nil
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

// configRevSeqValueTx reads the persistent monotonic config revision sequence, never
// returning less than the highest rev currently persisted in configs. Callers that assign
// a restored config's rev must allocate above the returned value.
func configRevSeqValueTx(ex sqlExecer) (int64, error) {
	var seq, maxRev int64
	err := ex.QueryRow(`SELECT
		COALESCE((SELECT CAST(v AS INTEGER) FROM kv_settings WHERE k = ?), 0),
		COALESCE((SELECT MAX(rev) FROM configs), 0)`, configRevSeqKey).Scan(&seq, &maxRev)
	if err != nil {
		return 0, fmt.Errorf("read config rev sequence: %w", err)
	}
	return max(seq, maxRev), nil
}

// bumpConfigRevSeqTx raises the persistent revision sequence to at least rev. Every config
// write calls it after committing its new rev so a later replace-restore can allocate a
// revision strictly above anything already issued, even for rows that have since been
// deleted. It only ever moves the sequence forward.
func bumpConfigRevSeqTx(ex sqlExecer, rev int64) error {
	if _, err := ex.Exec(
		`INSERT INTO kv_settings (k, v) VALUES (?, ?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v
		WHERE CAST(kv_settings.v AS INTEGER) < CAST(excluded.v AS INTEGER)`,
		configRevSeqKey, strconv.FormatInt(rev, 10),
	); err != nil {
		return fmt.Errorf("persist config rev sequence: %w", err)
	}
	return nil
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
	Config          *model.Config
	AutoAssignSeq   bool
	urlTvgsJSON     string
	headersJSON     string
	metaJSON        string
	channelsJSON    string
	catsJSON        string
	banCatsJSON     string
	categoryMapJSON string
	lastPlayJSON    string
	mergeIDsJSON    string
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
		Config:          cfg,
		urlTvgsJSON:     mustMarshalJSON(cfg.URLTvgs, "[]"),
		headersJSON:     mustMarshalJSON(cfg.Headers, "{}"),
		metaJSON:        mustMarshalJSON(cfg.MetaData, "{}"),
		channelsJSON:    mustMarshalJSON(cfg.Channels, "[]"),
		catsJSON:        mustMarshalJSON(cfg.CategoryList, "[]"),
		banCatsJSON:     mustMarshalJSON(cfg.BanCategoryList, "[]"),
		categoryMapJSON: mustMarshalJSON(cfg.CategoryMap, "{}"),
		lastPlayJSON:    mustMarshalJSON(cfg.LastPlay, "{}"),
		mergeIDsJSON:    mustMarshalJSON(cfg.MergeSourceIDs, "[]"),
	}, nil
}

// UpdateConfigMetadata updates ONLY user-editable config metadata columns without touching
// channels_json, category_list_json, channel_count, or selected. Returns the new persisted rev.
func (s *Store) UpdateConfigMetadata(cfg *model.Config) (int64, error) {
	return s.updateConfigMetadata(cfg, nil)
}

// UpdateConfigMetadataChecked updates ONLY user-editable config metadata columns, and only
// while every column it overwrites still holds either the value the editor loaded (origin) or
// the value this save writes. A backup restore that changed a metadata column to a third value
// matches no row and returns ErrConfigConflict, so a stale edit form can never revert restored
// metadata. Concurrent changes this save does not contradict (a deleted proxy already unbound
// from the row, a channel refresh that left the metadata alone) still let it through.
func (s *Store) UpdateConfigMetadataChecked(cfg, origin *model.Config) (int64, error) {
	if origin == nil {
		return 0, errors.New("nil origin config")
	}
	if cfg == nil || strings.TrimSpace(cfg.ID) == "" || origin.ID != cfg.ID {
		return 0, errors.New("invalid config")
	}
	return s.updateConfigMetadata(cfg, origin)
}

// The editor holds decoded values. Equivalent map key order, JSON whitespace,
// or legacy null collections must not turn an unrelated edit into a conflict.
func checkMetadataCollections(tx *sql.Tx, cfg, origin *model.Config) error {
	var rawHeaders, rawMeta, rawMembers []byte
	err := tx.QueryRow(`SELECT headers_json, meta_data_json, merge_source_ids_json FROM configs WHERE id = ?`, cfg.ID).
		Scan(&rawHeaders, &rawMeta, &rawMembers)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConfigConflict
	}
	if err != nil {
		return err
	}
	var headers, meta map[string]string
	var members []string
	if json.Unmarshal(rawHeaders, &headers) != nil || (!maps.Equal(headers, origin.Headers) && !maps.Equal(headers, cfg.Headers)) {
		return ErrConfigConflict
	}
	if json.Unmarshal(rawMeta, &meta) != nil || (!maps.Equal(meta, origin.MetaData) && !maps.Equal(meta, cfg.MetaData)) {
		return ErrConfigConflict
	}
	if json.Unmarshal(rawMembers, &members) != nil || (!slices.Equal(members, origin.MergeSourceIDs) && !slices.Equal(members, cfg.MergeSourceIDs)) {
		return ErrConfigConflict
	}
	return nil
}

func (s *Store) updateConfigMetadata(cfg, origin *model.Config) (int64, error) {
	if cfg == nil || strings.TrimSpace(cfg.ID) == "" {
		return 0, errors.New("invalid config")
	}
	// Keep the proxy and metadata checks in the same transaction as the update.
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
	q := `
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
WHERE id = ?`
	args := []any{
		cfg.DisplayTitle(), cfg.RemoteURL, cfg.Username, cfg.Password, cfg.EPGURL,
		headersJSON, metaJSON, cfg.RefreshInterval,
		boolToInt(cfg.AutoRefresh), boolToInt(cfg.AutoRefreshPreview),
		boolToInt(cfg.NoPreview), boolToInt(cfg.HideDelay),
		mergeIDsJSON, strings.TrimSpace(cfg.ProxyID), now.Unix(), cfg.ID,
	}
	if origin != nil {
		if err := checkMetadataCollections(tx, cfg, origin); err != nil {
			return 0, err
		}
		// Each scalar column must still hold the value the form loaded, or the value being
		// written, and nothing else. A third value means another writer changed it after the
		// form opened: the UPDATE matches no row and the caller reports a conflict.
		q += `
	AND (title = ? OR title = ?)
	AND (remote_url = ? OR remote_url = ?)
	AND (username = ? OR username = ?)
	AND (password = ? OR password = ?)
	AND (epg_url = ? OR epg_url = ?)
	AND (refresh_interval = ? OR refresh_interval = ?)
	AND (auto_refresh = ? OR auto_refresh = ?)
	AND (auto_refresh_preview = ? OR auto_refresh_preview = ?)
	AND (no_preview = ? OR no_preview = ?)
	AND (hide_delay = ? OR hide_delay = ?)
	AND (proxy_id = ? OR proxy_id = ?)`
		args = append(args,
			cfg.DisplayTitle(), origin.DisplayTitle(),
			cfg.RemoteURL, origin.RemoteURL,
			cfg.Username, origin.Username,
			cfg.Password, origin.Password,
			cfg.EPGURL, origin.EPGURL,
			cfg.RefreshInterval, origin.RefreshInterval,
			boolToInt(cfg.AutoRefresh), boolToInt(origin.AutoRefresh),
			boolToInt(cfg.AutoRefreshPreview), boolToInt(origin.AutoRefreshPreview),
			boolToInt(cfg.NoPreview), boolToInt(origin.NoPreview),
			boolToInt(cfg.HideDelay), boolToInt(origin.HideDelay),
			strings.TrimSpace(cfg.ProxyID), strings.TrimSpace(origin.ProxyID),
		)
	}
	q += `
RETURNING rev;
`
	var newRev int64
	err = tx.QueryRow(q, args...).Scan(&newRev)
	if errors.Is(err, sql.ErrNoRows) {
		if origin != nil {
			// The row is gone, or a metadata column moved to a third value while the form
			// was open. Both mean this form is stale.
			return 0, ErrConfigConflict
		}
		return 0, fmt.Errorf("配置不存在：%s", cfg.ID)
	}
	if err != nil {
		return 0, fmt.Errorf("update config metadata %s: %w", cfg.ID, err)
	}
	if err := bumpConfigRevSeqTx(tx, newRev); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	// The committed WAL frames carry the source URL, Xtream credentials and headers.
	s.tightenSidecarPermissions()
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

// UpdateConfigLastPlay persists which channel was last played in a config (APTV Ch. 3.2).
// It writes only last_play_json, so the call is O(1) on a multi-megabyte playlist: channels_json,
// category columns, updated_at and rev are deliberately untouched. Leaving rev alone keeps an
// in-flight channel refresh (SavePreparedConfigCAS) from failing with ErrConfigConflict just
// because the user started a stream meanwhile. An empty channel clears the record.
func (s *Store) UpdateConfigLastPlay(configID string, ch model.Channel) error {
	id := strings.TrimSpace(configID)
	if id == "" {
		return errors.New("empty config id")
	}
	data := mustMarshalJSON(ch, "{}")
	res, err := s.db.Exec(`INSERT INTO config_last_play (config_id, last_play_json)
		SELECT id, ? FROM configs WHERE id = ?
		ON CONFLICT(config_id) DO UPDATE SET last_play_json = excluded.last_play_json`, data, id)
	if err != nil {
		return fmt.Errorf("update config last play %s: %w", id, err)
	}
	s.tightenSidecarPermissions()
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("配置不存在：%s", id)
	}
	return nil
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

	if expectedRev == math.MaxInt64 {
		return 0, errors.New("config revision exhausted")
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
	category_map_json=?,
	selected_category=?,
	channel_count=?,
	refresh_interval=?,
	auto_refresh=?,
	auto_refresh_preview=?,
	no_preview=?,
	hide_delay=?,
	selected=CASE WHEN archive != 0 THEN 0 ELSE selected END,
	invalid=?,
	exp_date=?,
	merge_source_ids_json=?,
	proxy_id=?,
	updated_at=?,
	rev = rev + 1
WHERE id = ? AND rev = ? RETURNING rev, archive;
`
	var nextRev int64
	var archive bool
	err = tx.QueryRow(q,
		cfg.DisplayTitle(), string(cfg.Type), cfg.RemoteURL, cfg.Username, cfg.Password, cfg.EPGURL,
		p.urlTvgsJSON, cfg.Catchup, cfg.CatchupSource, p.headersJSON, p.metaJSON, cfg.ExtraInfo,
		p.channelsJSON, p.catsJSON, p.banCatsJSON, p.categoryMapJSON, cfg.SelectedCategory,
		cfg.ChannelCount, cfg.RefreshInterval, boolToInt(cfg.AutoRefresh), boolToInt(cfg.AutoRefreshPreview),
		boolToInt(cfg.NoPreview), boolToInt(cfg.HideDelay), boolToInt(cfg.Invalid),
		cfg.ExpDate, p.mergeIDsJSON, cfg.ProxyID,
		cfg.UpdatedAt.Unix(),
		cfg.ID, expectedRev,
	).Scan(&nextRev, &archive)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrConfigConflict
	}
	if err != nil {
		return 0, fmt.Errorf("save prepared config %s: %w", cfg.ID, err)
	}
	if err := bumpConfigRevSeqTx(tx, nextRev); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	// Credential-bearing WAL frames were just committed; keep the sidecars owner-only
	// even if something widened them after Open.
	s.tightenSidecarPermissions()
	cfg.Rev = nextRev
	cfg.Archive = archive
	if archive {
		cfg.Selected = false
	}
	return nextRev, nil
}

// nextRankTx allocates an integer rank. Compact old ranks only when a legacy
// store already has an out-of-range or non-integer value, preserving list order.
func nextRankTx(tx *sql.Tx, table, tieOrder string) (int, error) {
	var maxRank any
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), -1) FROM ` + table).Scan(&maxRank); err != nil {
		return 0, err
	}
	if rank, ok := maxRank.(int64); ok && rank < math.MaxInt {
		return int(max(-1, rank) + 1), nil
	}
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`WITH ranks AS MATERIALIZED (
		SELECT rowid, ROW_NUMBER() OVER (ORDER BY seq ASC, ` + tieOrder + `) - 1 AS rank FROM ` + table + `
	) UPDATE ` + table + ` SET seq = (SELECT rank FROM ranks WHERE ranks.rowid = ` + table + `.rowid)`); err != nil {
		return 0, err
	}
	return count, nil
}

func assignPreparedConfigSeqTx(tx *sql.Tx, p *PreparedConfigSave) error {
	if !p.AutoAssignSeq {
		return nil
	}
	var seq int
	err := tx.QueryRow(`SELECT seq FROM configs WHERE id = ?`, p.Config.ID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		seq, err = nextRankTx(tx, "configs", "created_at ASC, id ASC")
	}
	if err != nil {
		return err
	}
	p.Config.Seq = seq
	return nil
}

// SavePreparedConfig inserts or updates a pre-marshaled Config without changing the currently selected config.
func (s *Store) SavePreparedConfig(p *PreparedConfigSave) error {
	return s.SavePreparedConfigWithDeps(p, nil)
}

// SavePreparedConfigWithDeps atomically verifies every expected upstream dependency state
// and inserts/updates a pre-marshaled Config without changing the currently selected config.
// A named proxy deleted while this save was being prepared is cleared inside the same
// transaction (clearMissingConfigProxyTx), and p.Config.ProxyID comes back as persisted.
// A failed save leaves the caller's Selected flag untouched; other fields such as Seq,
// ProxyID and Rev may already have been staged for the attempted write.
func (s *Store) SavePreparedConfigWithDeps(p *PreparedConfigSave, expectedDeps map[string]ExpectedDepState) error {
	if p == nil || p.Config == nil {
		return errors.New("nil prepared config")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := verifyExpectedDepsTx(tx, expectedDeps); err != nil {
		return err
	}
	if err := assignPreparedConfigSeqTx(tx, p); err != nil {
		return err
	}
	inserted, err := execSaveConfig(tx, p, false, false)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// A config row carries the source URL, Xtream credentials and per-channel headers, so its
	// WAL frames are credentials too.
	s.tightenSidecarPermissions()
	if p.Config.Archive || inserted {
		// writeConfigRow persisted selected=0: an archived config is never selected, and a
		// plain save never marks a newly inserted row selected. Publish that committed state
		// onto the caller's copy only now that the transaction committed: a failed save
		// (for example ErrConfigConflict) must leave Selected exactly as the caller passed it.
		p.Config.Selected = false
	}
	return nil
}

// SaveConfig inserts or updates a Config record without overwriting an existing row's selected flag.
func (s *Store) SaveConfig(cfg *model.Config) error {
	p, err := PrepareConfigSave(cfg)
	if err != nil {
		return err
	}
	if err := s.SavePreparedConfig(p); err != nil {
		return err
	}
	// SavePreparedConfigWithDeps re-tightens the WAL/SHM sidecars after its commit.
	return nil
}

// execSaveConfig writes the prepared config and reports whether the upsert created a new row.
// Plain callers publish selected=false onto a newly inserted config after commit because
// writeConfigRow persists a plain insert as selected=0, while forceSelected stages the
// selection for SaveAndSelectConfig without mutating the caller's Config before commit.
func execSaveConfig(ex sqlExecer, p *PreparedConfigSave, updateSelected, forceSelected bool) (bool, error) {
	cfg := p.Config
	// Both callers run this inside their write transaction, so the config row and the proxy
	// lookup below are atomic with DeleteUserProxyWithRevs: a prepared save whose named proxy
	// was deleted in the meantime is persisted (and handed back) following the global proxy.
	if err := clearMissingConfigProxyTx(ex, cfg); err != nil {
		return false, err
	}
	// The selected count is only published after commit, so detect an insert here: an existing
	// row keeps its stored selected flag on a plain save, a new row is persisted as selected=0.
	var probe int
	err := ex.QueryRow(`SELECT 1 FROM configs WHERE id = ?`, cfg.ID).Scan(&probe)
	inserted := errors.Is(err, sql.ErrNoRows)
	if err != nil && !inserted {
		return false, fmt.Errorf("inspect config %s: %w", cfg.ID, err)
	}
	// A newly inserted config must never reuse a revision number that was already issued.
	// Replace restores delete rows but keep the persistent sequence, so allocating the
	// insert rev above that mark is what makes a config recreated under the same ID (for
	// example by a refresh that re-saves a restored-away config) reject a stale CAS that
	// still carries the deleted row's old revision. The conflict path ignores this value
	// and keeps incrementing the stored row instead.
	revSeq, err := configRevSeqValueTx(ex)
	if err != nil {
		return false, err
	}
	insertRev := revSeq
	if revSeq < math.MaxInt64 {
		insertRev++
	} else {
		// The conflict path can still increment an existing row's own revision.
		var currentRev int64
		err := ex.QueryRow(`SELECT rev FROM configs WHERE id = ?`, cfg.ID).Scan(&currentRev)
		if errors.Is(err, sql.ErrNoRows) || currentRev == math.MaxInt64 {
			return false, errors.New("config revision exhausted")
		}
		if err != nil {
			return false, fmt.Errorf("read config %s revision: %w", cfg.ID, err)
		}
	}
	if err := writeConfigRow(ex, p, updateSelected, insertRev, false, forceSelected); err != nil {
		return false, err
	}
	return inserted, nil
}

func writeConfigRow(ex sqlExecer, p *PreparedConfigSave, updateSelected bool, revision int64, restore, forceSelected bool) error {
	cfg := p.Config
	const upsertConfig = `
INSERT INTO configs (
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, category_map_json, selected, rev, created_at, updated_at
) VALUES (
	?, ?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?,
	?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?,
	?, ?, ?, ?, ?, ?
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
	category_map_json=excluded.category_map_json,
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
	selected=CASE
		WHEN excluded.archive != 0 THEN 0
		WHEN ? THEN excluded.selected
		ELSE configs.selected
	END,
	rev=CASE WHEN ? THEN excluded.rev ELSE configs.rev + 1 END,
	updated_at=excluded.updated_at
RETURNING rev;
`
	// An archived config is never selected, so even an insert must never persist the
	// split-brain pair archive=1,selected=1. Selection is only written by a save that is
	// allowed to change the active config (updateSelected); the ON CONFLICT arm enforces
	// the same rule by clearing selection whenever the incoming row is archived, regardless
	// of updateSelected. forceSelected stages SaveAndSelectConfig's selection for the SQL
	// write without mutating the caller's Config before the transaction commits.
	selectedVal := 0
	if updateSelected && !cfg.Archive && (forceSelected || cfg.Selected) {
		selectedVal = 1
	}
	var newRev int64
	err := ex.QueryRow(upsertConfig,
		cfg.ID, cfg.DisplayTitle(), string(cfg.Type), cfg.RemoteURL, cfg.Username, cfg.Password, cfg.EPGURL,
		p.urlTvgsJSON, cfg.Catchup, cfg.CatchupSource, p.headersJSON, p.metaJSON, cfg.ExtraInfo,
		p.channelsJSON, p.catsJSON, p.banCatsJSON, cfg.SelectedCategory,
		cfg.ChannelCount, cfg.Seq, cfg.RefreshInterval, boolToInt(cfg.AutoRefresh), boolToInt(cfg.AutoRefreshPreview),
		boolToInt(cfg.NoPreview), boolToInt(cfg.HideDelay), boolToInt(cfg.Archive), boolToInt(cfg.Invalid),
		cfg.ExpDate, p.mergeIDsJSON, cfg.ProxyID, p.categoryMapJSON,
		selectedVal, revision,
		cfg.CreatedAt.Unix(), cfg.UpdatedAt.Unix(), updateSelected, restore,
	).Scan(&newRev)
	if err != nil {
		return fmt.Errorf("save config %s: %w", cfg.ID, err)
	}
	// Only an explicit restore replaces existing playback state. A prepared source
	// refresh can carry a snapshot older than the most recent channel switch.
	if _, err := ex.Exec(`INSERT INTO config_last_play VALUES (?,?) ON CONFLICT(config_id)
		DO UPDATE SET last_play_json=excluded.last_play_json WHERE ?`, cfg.ID, p.lastPlayJSON, restore); err != nil {
		return err
	}
	if !restore {
		if err := bumpConfigRevSeqTx(ex, newRev); err != nil {
			return err
		}
	}
	// The persisted selected flag is deliberately not mirrored onto cfg here: callers publish
	// the committed state (false for archived rows and plain inserts, true for select-saves)
	// only after their outer transaction commits, so a rollback (for example
	// ErrConfigConflict) leaves the caller's Selected untouched.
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
	proxy_id, COALESCE(lp.last_play_json,''), category_map_json, selected, rev, created_at, updated_at
FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id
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

// ListConfigSummaries returns every config's metadata without selecting or unmarshaling
// channels_json, so a cold start can populate the config list without paying for megabytes
// of channel JSON. Channels is left nil, while ChannelCount, CategoryList, BanCategoryList,
// LastPlay, CategoryMap, Selected, Rev and all other metadata stay accurate. Callers that
// need channels must use ListConfigs or GetConfig.
func (s *Store) ListConfigSummaries() ([]*model.Config, error) {
	const q = `
SELECT
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, COALESCE(lp.last_play_json,''), category_map_json, selected, rev, created_at, updated_at
FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id
WHERE TRIM(id) <> ''
ORDER BY seq ASC, created_at ASC;
`
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, fmt.Errorf("list config summaries: %w", err)
	}
	defer rows.Close()

	out := make([]*model.Config, 0)
	for rows.Next() {
		cfg, err := scanConfigMetadata(rows)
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
	proxy_id, COALESCE(lp.last_play_json,''), category_map_json, selected, rev, created_at, updated_at
FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id WHERE id = ?;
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
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := deleteConfigTx(tx, id); err != nil {
		return err
	}
	return s.finishSensitiveWrite(tx.Commit())
}

func deleteConfigTx(tx *sql.Tx, id string) (bool, error) {
	var selected int
	err := tx.QueryRow(`DELETE FROM configs WHERE id=? RETURNING selected`, id).Scan(&selected)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(`UPDATE recently_play SET config_id='' WHERE config_id=?`, id)
	return selected != 0, err
}

// DeleteConfigAndReconcile atomically deletes a config and reconciles persisted selection
// in a single transaction, returning the resulting active config ID (or "" if none usable).
func (s *Store) DeleteConfigAndReconcile(id string) (string, error) {
	return s.DeleteConfigsAndReconcile([]string{id})
}

// DeleteConfigsAndReconcile applies the selection fallback once, after the entire batch.
func (s *Store) DeleteConfigsAndReconcile(ids []string) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	deletedSelected := false
	for _, id := range ids {
		selected, err := deleteConfigTx(tx, id)
		if err != nil {
			return "", err
		}
		deletedSelected = deletedSelected || selected
	}
	activeID, err := reconcileSelectionTx(tx, deletedSelected)
	if err != nil {
		return "", err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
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
	if err := bumpConfigRevSeqTx(tx, newRev); err != nil {
		return "", 0, err
	}
	// Only fall back to another usable config when the currently applied config was archived.
	// Deleting/archiving an unapplied config or unarchiving must never silently apply another config.
	activeID, err := reconcileSelectionTx(tx, archive && wasSelected != 0)
	if err != nil {
		return "", 0, err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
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
		if err := setConfigSelectionTx(tx, currentID); err != nil {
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
	if err := setConfigSelectionTx(tx, fallbackID); err != nil {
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

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := verifyExpectedDepsTx(tx, expectedDeps); err != nil {
		return err
	}
	if err := assignPreparedConfigSeqTx(tx, p); err != nil {
		return err
	}
	if err := clearOtherConfigSelectionsTx(tx, p.Config.ID); err != nil {
		return err
	}
	// The selection is staged for the SQL write; the caller's Config learns about it only
	// after commit, so a rejected save (ErrConfigConflict) leaves Selected untouched.
	if _, err := execSaveConfig(tx, p, true, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// A config row carries the source URL, Xtream credentials and per-channel headers, so its
	// WAL frames are credentials too.
	s.tightenSidecarPermissions()
	p.Config.Selected = !p.Config.Archive
	return nil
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

	if strings.TrimSpace(id) == "" {
		if _, err := tx.Exec(`UPDATE configs SET selected = 0 WHERE selected != 0`); err != nil {
			return err
		}
		return s.finishSensitiveWrite(tx.Commit())
	}

	var archive int
	err = tx.QueryRow(`SELECT archive FROM configs WHERE id = ?`, id).Scan(&archive)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("配置不存在：%s", id)
	}
	if err != nil {
		return err
	}
	if archive != 0 {
		return errors.New("已归档的配置不能应用")
	}

	if err := setConfigSelectionTx(tx, id); err != nil {
		return err
	}
	return s.finishSensitiveWrite(tx.Commit())
}

func clearOtherConfigSelectionsTx(tx *sql.Tx, id string) error {
	_, err := tx.Exec(`UPDATE configs SET selected = 0 WHERE selected != 0 AND id IS NOT ?`, id)
	return err
}

func setConfigSelectionTx(tx *sql.Tx, id string) error {
	if err := clearOtherConfigSelectionsTx(tx, id); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE configs SET selected = 1 WHERE id = ? AND selected != 1`, id)
	return err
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
		// The persisted key still addresses this row if legacy key migration failed.
		fav.Channel.RecomputeKey()
		fav.Channel[model.KeyEntryID] = fav.Key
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
	return deleted, s.finishSensitiveWrite(tx.Commit())
}

// ToggleFavorite atomically adds or removes a channel snapshot from favorites.
// Returns true if now favorited, false if removed.
func (s *Store) ToggleFavorite(ch model.Channel) (bool, error) {
	cp, key := canonicalFavoriteChannel(ch)
	rawKey := strings.TrimSpace(ch[model.KeyChannelKey])
	if cp.FusionIdentity() != "" || cp.RequestHeaderIdentity() != "" {
		rawKey = ""
	}

	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// ListFavorites exposes the persisted row key as the entry ID. Catalog
	// channels use that field too, so confirm the snapshot before trusting it.
	if entryID := ch[model.KeyEntryID]; entryID != "" {
		var data string
		err := tx.QueryRow(`SELECT channel_json FROM favorites WHERE key = ?`, entryID).Scan(&data)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		var stored model.Channel
		if err == nil && json.Unmarshal([]byte(data), &stored) == nil && stored != nil {
			snapshot, _ := canonicalFavoriteChannel(stored)
			if favoriteChannelsEqual(snapshot, cp) {
				key, rawKey = entryID, entryID
			}
		}
	}

	// Both candidate keys are indexed. Delete them in one statement and look
	// for unmigrated snapshots only when neither key matched.
	if rawKey == "" {
		rawKey = key
	}
	deleted, err := tx.Exec(`DELETE FROM favorites WHERE key IN (?, ?)`, key, rawKey)
	if err != nil {
		return false, err
	}
	count, err := deleted.RowsAffected()
	if err != nil {
		return false, err
	}
	if count > 0 {
		return false, s.finishSensitiveWrite(tx.Commit())
	}
	var matchKeys []string
	// Another handle can restore legacy keys at any time. The version marker
	// and favorite rows are read from the same transaction.
	version, err := schemaVersion(tx)
	if err != nil {
		return false, err
	}
	if version != storeSchemaVersion {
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
	}

	if len(matchKeys) > 0 {
		for _, mk := range matchKeys {
			if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, mk); err != nil {
				return false, err
			}
		}
		return false, s.finishSensitiveWrite(tx.Commit())
	}
	data, err := json.Marshal(cp)
	if err != nil {
		return false, err
	}
	// Append at the tail of the favorites order (APTV Ch. 3.3): seq is allocated from the
	// current maximum inside this transaction, so the first favorite is 0 and every later one
	// keeps a deterministic append order instead of colliding at 0.
	seq, err := nextRankTx(tx, "favorites", "created_at DESC, key ASC")
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)`,
		key, string(data), seq, time.Now().Unix(),
	); err != nil {
		return false, err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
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
	return s.finishSensitiveWrite(tx.Commit())
}

// ErrFavoriteConflict indicates a favorite was modified or restored by another action after
// the editor loaded it, so the pending edit must be reopened against the fresh row.
var ErrFavoriteConflict = errors.New("收藏已被其他操作修改或恢复，请重新打开编辑")

// ErrFavoriteNotFound indicates the favorite being edited no longer exists.
var ErrFavoriteNotFound = errors.New("该收藏已不存在")

// canonicalFavoriteChannel clones ch and aligns its dedup key and entry ID to its current
// identity, so two snapshots of the same favorite compare equal field by field.
func canonicalFavoriteChannel(ch model.Channel) (model.Channel, string) {
	cp := ch.Clone()
	key := cp.RecomputeKey()
	cp[model.KeyEntryID] = key
	return cp, key
}

// favoriteChannelsEqual reports whether two canonicalized channel snapshots are identical.
func favoriteChannelsEqual(a, b model.Channel) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		if bv, ok := b[k]; !ok || bv != av {
			return false
		}
	}
	return true
}

// UpdateFavoriteChecked atomically updates a favorite only while the stored row still
// matches the snapshot the editor started from, so a stale edit form can never overwrite a
// row that a backup restore (or another edit) changed while it was open.
//
// originalKey names the row being edited (the row key ListFavorites returns). expected
// must be the loaded snapshot: its channel is recanonicalized and compared field by field
// against the stored channel, and Seq plus CreatedAt (when set) must match too. A missing
// row returns ErrFavoriteNotFound; any snapshot mismatch returns ErrFavoriteConflict.
//
// A channel identity change renames the row. When a different favorite already occupies the
// new key, nothing is written and ErrFavoriteConflict is returned instead of clobbering it.
func (s *Store) UpdateFavoriteChecked(originalKey string, expected, updated model.Favorite) (model.Favorite, error) {
	originalKey = strings.TrimSpace(originalKey)
	if originalKey == "" {
		originalKey = strings.TrimSpace(expected.Key)
	}
	if originalKey == "" {
		return model.Favorite{}, ErrFavoriteNotFound
	}
	updCh, newKey := canonicalFavoriteChannel(updated.Channel)
	expCh, expKey := canonicalFavoriteChannel(expected.Channel)
	if expKey == "" {
		return model.Favorite{}, ErrFavoriteConflict
	}
	data, err := json.Marshal(updCh)
	if err != nil {
		return model.Favorite{}, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return model.Favorite{}, err
	}
	defer tx.Rollback()

	var chJSON string
	var storedSeq int
	var storedCreated int64
	err = tx.QueryRow(
		`SELECT channel_json, seq, created_at FROM favorites WHERE key = ?`, originalKey,
	).Scan(&chJSON, &storedSeq, &storedCreated)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Favorite{}, ErrFavoriteNotFound
	}
	if err != nil {
		return model.Favorite{}, err
	}

	var storedCh model.Channel
	if err := json.Unmarshal([]byte(chJSON), &storedCh); err != nil || storedCh == nil {
		// An undecodable stored row cannot match any editor snapshot.
		return model.Favorite{}, ErrFavoriteConflict
	}
	storedCh, storedKey := canonicalFavoriteChannel(storedCh)
	if storedKey != expKey || !favoriteChannelsEqual(storedCh, expCh) || storedSeq != expected.Seq {
		return model.Favorite{}, ErrFavoriteConflict
	}
	if !expected.CreatedAt.IsZero() && storedCreated != expected.CreatedAt.Unix() {
		return model.Favorite{}, ErrFavoriteConflict
	}

	// Keep the stored creation time when the caller did not supply one; editing a favorite
	// must never reorder the list.
	created := updated.CreatedAt.Unix()
	if updated.CreatedAt.IsZero() {
		created = storedCreated
		if created == 0 {
			created = time.Now().Unix()
		}
	}

	if newKey != originalKey {
		var existing int
		switch err := tx.QueryRow(`SELECT 1 FROM favorites WHERE key = ?`, newKey).Scan(&existing); {
		case err == nil:
			// A distinct favorite already owns the new identity: refuse rather than overwrite it.
			return model.Favorite{}, ErrFavoriteConflict
		case !errors.Is(err, sql.ErrNoRows):
			return model.Favorite{}, err
		}
		if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, originalKey); err != nil {
			return model.Favorite{}, err
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET channel_json=excluded.channel_json, seq=excluded.seq, created_at=excluded.created_at`,
		newKey, string(data), updated.Seq, created,
	); err != nil {
		return model.Favorite{}, err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return model.Favorite{}, err
	}

	updated.Key = newKey
	updated.Channel = updCh
	updated.CreatedAt = time.Unix(created, 0)
	return updated, nil
}

// MergeOrUpdateFavoriteChecked updates or renames a favorite in ONE transaction, checking both
// ends of a rename. The source row must still match expected (as UpdateFavoriteChecked requires).
// When the new identity belongs to a different existing favorite, that destination must still
// match destExpected, the snapshot the editor saw when it opened: a backup restore or another
// edit that changed it after the form opened therefore returns ErrFavoriteConflict instead of
// being clobbered. A destination that did not exist when the editor opened (destExpected nil)
// but exists now is a concurrent creation and is refused the same way.
func (s *Store) MergeOrUpdateFavoriteChecked(originalKey string, expected, updated model.Favorite, destExpected *model.Favorite) (model.Favorite, error) {
	originalKey = strings.TrimSpace(originalKey)
	if originalKey == "" {
		originalKey = strings.TrimSpace(expected.Key)
	}
	if originalKey == "" {
		return model.Favorite{}, ErrFavoriteNotFound
	}
	updCh, newKey := canonicalFavoriteChannel(updated.Channel)
	expCh, expKey := canonicalFavoriteChannel(expected.Channel)
	if expKey == "" {
		return model.Favorite{}, ErrFavoriteConflict
	}
	data, err := json.Marshal(updCh)
	if err != nil {
		return model.Favorite{}, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return model.Favorite{}, err
	}
	defer tx.Rollback()

	var chJSON string
	var storedSeq int
	var storedCreated int64
	err = tx.QueryRow(
		`SELECT channel_json, seq, created_at FROM favorites WHERE key = ?`, originalKey,
	).Scan(&chJSON, &storedSeq, &storedCreated)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Favorite{}, ErrFavoriteNotFound
	}
	if err != nil {
		return model.Favorite{}, err
	}

	var storedCh model.Channel
	if err := json.Unmarshal([]byte(chJSON), &storedCh); err != nil || storedCh == nil {
		// An undecodable stored row cannot match any editor snapshot.
		return model.Favorite{}, ErrFavoriteConflict
	}
	storedCh, storedKey := canonicalFavoriteChannel(storedCh)
	if storedKey != expKey || !favoriteChannelsEqual(storedCh, expCh) || storedSeq != expected.Seq {
		return model.Favorite{}, ErrFavoriteConflict
	}
	if !expected.CreatedAt.IsZero() && storedCreated != expected.CreatedAt.Unix() {
		return model.Favorite{}, ErrFavoriteConflict
	}

	// Keep the stored creation time when the caller did not supply one; editing a favorite
	// must never reorder the list.
	created := updated.CreatedAt.Unix()
	if updated.CreatedAt.IsZero() {
		created = storedCreated
		if created == 0 {
			created = time.Now().Unix()
		}
	}

	if newKey != originalKey {
		var destJSON string
		var destSeq int
		var destCreated int64
		destErr := tx.QueryRow(
			`SELECT channel_json, seq, created_at FROM favorites WHERE key = ?`, newKey,
		).Scan(&destJSON, &destSeq, &destCreated)
		switch {
		case destErr == nil:
			// The destination must be exactly the row the editor started from; a restored or
			// concurrently edited destination is never overwritten.
			if !favoriteRowMatchesSnapshot(destJSON, destSeq, destCreated, destExpected) {
				return model.Favorite{}, ErrFavoriteConflict
			}
		case errors.Is(destErr, sql.ErrNoRows):
			if destExpected != nil {
				// The destination the editor saw was removed while the form was open.
				return model.Favorite{}, ErrFavoriteConflict
			}
		default:
			return model.Favorite{}, destErr
		}
		if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, originalKey); err != nil {
			return model.Favorite{}, err
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET channel_json=excluded.channel_json, seq=excluded.seq, created_at=excluded.created_at`,
		newKey, string(data), updated.Seq, created,
	); err != nil {
		return model.Favorite{}, err
	}
	if err := s.finishSensitiveWrite(tx.Commit()); err != nil {
		return model.Favorite{}, err
	}

	updated.Key = newKey
	updated.Channel = updCh
	updated.CreatedAt = time.Unix(created, 0)
	return updated, nil
}

// favoriteRowMatchesSnapshot reports whether a stored favorite row still equals snap, the row
// an editor loaded. A nil snapshot never matches: the editor did not see that row.
func favoriteRowMatchesSnapshot(chJSON string, seq int, created int64, snap *model.Favorite) bool {
	if snap == nil {
		return false
	}
	var storedCh model.Channel
	if err := json.Unmarshal([]byte(chJSON), &storedCh); err != nil || storedCh == nil {
		return false
	}
	storedCh, storedKey := canonicalFavoriteChannel(storedCh)
	snapCh, snapKey := canonicalFavoriteChannel(snap.Channel)
	if storedKey == "" || storedKey != snapKey || seq != snap.Seq || !favoriteChannelsEqual(storedCh, snapCh) {
		return false
	}
	if !snap.CreatedAt.IsZero() && created != snap.CreatedAt.Unix() {
		return false
	}
	return true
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
	if key == configRevSeqKey {
		return fmt.Errorf("cannot set reserved settings key %q", key)
	}
	_, err := s.db.Exec(
		`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		key, val,
	)
	if err != nil {
		return err
	}
	// kv_settings holds the settings blob with proxy credentials and API keys, so the write's
	// WAL frames must not stay group/other-readable if the sidecar was widened mid-session.
	s.tightenSidecarPermissions()
	return nil
}

// DeleteSetting removes one key from kv_settings without touching other persisted keys.
func (s *Store) DeleteSetting(key string) error {
	if key == configRevSeqKey {
		return fmt.Errorf("cannot delete reserved settings key %q", key)
	}
	_, err := s.db.Exec(`DELETE FROM kv_settings WHERE k = ?`, key)
	return s.finishSensitiveWrite(err)
}

// ResetSettings clears only kv_settings without touching configs or favorites. The internal
// config revision sequence is preserved so resetting user settings can never let a stale CAS
// write match a config revision issued earlier.
func (s *Store) ResetSettings() error {
	_, err := s.db.Exec(`DELETE FROM kv_settings WHERE k <> ?`, configRevSeqKey)
	return s.finishSensitiveWrite(err)
}

type rowScanner interface {
	Scan(dest ...any) error
}

// scanConfig decodes one full config row. channels_json — by far the largest column — is
// scanned as a byte slice and decoded with json.UnmarshalNoCopy: the driver copies the column
// into that slice on Scan and nothing writes to it afterwards, so the decoded strings may view
// it directly. That removes the []byte(channelsJSON) copy and most of the per-string heap
// allocations of a multi-megabyte channel list.
func scanConfig(r rowScanner) (*model.Config, error) {
	return scanConfigRow(r, nil)
}

// A backup must surface damaged columns. Interactive reads can still display
// the usable parts of a config saved by an older release.
func scanConfigRow(r rowScanner, rawForBackup *[]byte) (*model.Config, error) {
	var cfg model.Config
	var cfgType string
	var urlTvgsJSON, headersJSON, metaJSON, catsJSON, banCatsJSON, mergeIDsJSON string
	var lastPlayJSON, catMapJSON string
	var channelsRaw []byte
	var autoRefresh, autoRefreshPreview, noPreview, hideDelay, archive, invalid, selected int
	var createdUnix, updatedUnix int64

	err := r.Scan(
		&cfg.ID, &cfg.Title, &cfgType, &cfg.RemoteURL, &cfg.Username, &cfg.Password, &cfg.EPGURL,
		&urlTvgsJSON, &cfg.Catchup, &cfg.CatchupSource, &headersJSON, &metaJSON, &cfg.ExtraInfo,
		&channelsRaw, &catsJSON, &banCatsJSON, &cfg.SelectedCategory,
		&cfg.ChannelCount, &cfg.Seq, &cfg.RefreshInterval, &autoRefresh, &autoRefreshPreview,
		&noPreview, &hideDelay, &archive, &invalid, &cfg.ExpDate, &mergeIDsJSON,
		&cfg.ProxyID, &lastPlayJSON, &catMapJSON, &selected, &cfg.Rev, &createdUnix, &updatedUnix,
	)
	if err != nil {
		return nil, err
	}
	cfg.Type = model.ConfigType(cfgType)
	forBackup := rawForBackup != nil
	if forBackup {
		*rawForBackup = channelsRaw
	} else if len(bytes.TrimSpace(channelsRaw)) != 0 {
		if uErr := json.UnmarshalNoCopy(channelsRaw, &cfg.Channels); uErr != nil {
			return nil, fmt.Errorf("decode config %s channels_json: %w", cfg.ID, uErr)
		}
	}
	for _, column := range []struct {
		name, raw string
		dest      any
	}{
		{"url_tvgs_json", urlTvgsJSON, &cfg.URLTvgs},
		{"headers_json", headersJSON, &cfg.Headers},
		{"meta_data_json", metaJSON, &cfg.MetaData},
		{"category_list_json", catsJSON, &cfg.CategoryList},
		{"ban_category_list_json", banCatsJSON, &cfg.BanCategoryList},
		{"merge_source_ids_json", mergeIDsJSON, &cfg.MergeSourceIDs},
	} {
		if column.raw != "" {
			if err := json.Unmarshal([]byte(column.raw), column.dest); err != nil && forBackup {
				return nil, fmt.Errorf("invalid stored %s", column.name)
			}
		}
	}
	if err := decodeConfigCaches(&cfg, lastPlayJSON, catMapJSON); err != nil && forBackup {
		return nil, err
	}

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

// scanConfigMetadata decodes one config row selected without channels_json. Channels stays
// nil and ChannelCount is taken verbatim from the row, so no channel JSON is ever decoded.
func scanConfigMetadata(r rowScanner) (*model.Config, error) {
	var cfg model.Config
	var cfgType string
	var urlTvgsJSON, headersJSON, metaJSON, catsJSON, banCatsJSON, mergeIDsJSON string
	var lastPlayJSON, catMapJSON string
	var autoRefresh, autoRefreshPreview, noPreview, hideDelay, archive, invalid, selected int
	var createdUnix, updatedUnix int64

	err := r.Scan(
		&cfg.ID, &cfg.Title, &cfgType, &cfg.RemoteURL, &cfg.Username, &cfg.Password, &cfg.EPGURL,
		&urlTvgsJSON, &cfg.Catchup, &cfg.CatchupSource, &headersJSON, &metaJSON, &cfg.ExtraInfo,
		&catsJSON, &banCatsJSON, &cfg.SelectedCategory,
		&cfg.ChannelCount, &cfg.Seq, &cfg.RefreshInterval, &autoRefresh, &autoRefreshPreview,
		&noPreview, &hideDelay, &archive, &invalid, &cfg.ExpDate, &mergeIDsJSON,
		&cfg.ProxyID, &lastPlayJSON, &catMapJSON, &selected, &cfg.Rev, &createdUnix, &updatedUnix,
	)
	if err != nil {
		return nil, err
	}
	cfg.Type = model.ConfigType(cfgType)
	_ = json.Unmarshal([]byte(urlTvgsJSON), &cfg.URLTvgs)
	_ = json.Unmarshal([]byte(headersJSON), &cfg.Headers)
	_ = json.Unmarshal([]byte(metaJSON), &cfg.MetaData)
	_ = json.Unmarshal([]byte(catsJSON), &cfg.CategoryList)
	_ = json.Unmarshal([]byte(banCatsJSON), &cfg.BanCategoryList)
	_ = json.Unmarshal([]byte(mergeIDsJSON), &cfg.MergeSourceIDs)
	decodeConfigCaches(&cfg, lastPlayJSON, catMapJSON)

	cfg.AutoRefresh = autoRefresh != 0
	cfg.AutoRefreshPreview = autoRefreshPreview != 0
	cfg.NoPreview = noPreview != 0
	cfg.HideDelay = hideDelay != 0
	cfg.Archive = archive != 0
	cfg.Invalid = invalid != 0
	cfg.Selected = selected != 0
	cfg.CreatedAt = time.Unix(createdUnix, 0)
	cfg.UpdatedAt = time.Unix(updatedUnix, 0)
	return &cfg, nil
}

// decodeConfigCaches decodes the two small per-config JSON caches. A corrupted value only
// loses playback/derived state, so it is dropped instead of failing the whole config read, and
// an empty column (a row written before the columns existed) leaves the field nil.
func decodeConfigCaches(cfg *model.Config, lastPlayJSON, catMapJSON string) error {
	var decodeErr error
	cfg.LastPlay = nil
	if raw := strings.TrimSpace(lastPlayJSON); raw != "" && raw != "null" {
		var lastPlay model.Channel
		if err := json.Unmarshal([]byte(raw), &lastPlay); err != nil {
			decodeErr = errors.New("invalid stored last_play_json")
		} else if len(lastPlay) > 0 {
			cfg.LastPlay = lastPlay
		}
	}
	cfg.CategoryMap = nil
	if raw := strings.TrimSpace(catMapJSON); raw != "" && raw != "null" {
		var catMap map[string]int
		if err := json.Unmarshal([]byte(raw), &catMap); err != nil {
			decodeErr = errors.New("invalid stored category_map_json")
		} else if len(catMap) > 0 {
			cfg.CategoryMap = catMap
		}
	}
	return decodeErr
}

func mustMarshalJSON(v any, fallback string) string {
	data, err := json.Marshal(v)
	if err != nil || string(data) == "null" {
		return fallback
	}
	// Marshal returns an owned slice. Publish it as an immutable string so
	// a large channels_json payload doesn't need a second full-sized copy.
	return unsafe.String(unsafe.SliceData(data), len(data))
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
