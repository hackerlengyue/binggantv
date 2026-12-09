package store

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
	"golang.org/x/text/unicode/norm"

	"binggantv/internal/browser"
	"binggantv/internal/model"
	"binggantv/internal/source"
)

// configRevSeqKey is the internal kv_settings key holding the persistent monotonic config
// revision sequence. It is never exported into a user backup and is preserved across
// replace restores: a config restored after its row was deleted must receive a rev higher
// than any rev previously issued for that ID, or a stale CAS write prepared before the
// restore would match the restored row and overwrite it.
const configRevSeqKey = "__internal_config_rev_seq"

// headerKeyMigrationVersionKey is an internal kv_settings marker recording that v4 databases
// have already re-keyed favorites and recently_play rows using the updated RequestHeaderIdentity
// semantics (explicit empty header clears and empty continuation delimiters). Keeping it in
// kv_settings lets PRAGMA user_version stay at 4 for backward compatibility with v4 backup
// restores while avoiding full table scans on already-migrated launches.
const (
	headerKeyMigrationVersionKey = "__internal_header_key_migration_v"
	// Version 2 also re-keys playback_progress rows whose network ID embeds the old header
	// identity, so databases migrated by the first build still get the new repair.
	headerKeyMigrationVersion = "2"
)

// uiStateRevKey is an internal kv_settings key holding the persistent UI-state revision. It is
// read, compared and incremented inside the same SQLite transaction as every settings write,
// proxy deletion, backup restore and settings reset. A process-local counter alone let a
// second Store handle on the same database restore a proxy selection that another handle had
// just deleted; the persisted revision makes the CAS visible to every handle.
const uiStateRevKey = "__internal_ui_state_rev"

// checkpointIdentityMigrationKey is an internal kv_settings marker recording that every
// playback_progress row written under the pre-upgrade request-header identity has already been
// re-keyed. It is deliberately independent of the favorite schema version: a restore that
// imports legacy favorite keys lowers PRAGMA user_version so the next Open repairs them, and
// that repair must not drag already-current checkpoints through the legacy re-key again.
const checkpointIdentityMigrationKey = "__internal_checkpoint_identity_migrated_v2"

const checkpointIdentityMigrationValue = "1"

// blockedLegacyProgressOwnersKey is an internal kv_settings JSON map recording
// legacyID -> canonicalID for destination-owned legacy playback_progress rows
// retained after a blocked relocation during a pre-v2 merge. Consulting it before
// catalogue current-ID claims prevents a retry of the same merge from treating
// the retained row as canonical and overwriting it.
const blockedLegacyProgressOwnersKey = "__internal_blocked_legacy_progress_owners_v1"

func isReservedSettingKey(key string) bool {
	return key == configRevSeqKey || key == headerKeyMigrationVersionKey ||
		key == uiStateRevKey || key == checkpointIdentityMigrationKey ||
		key == blockedLegacyProgressOwnersKey
}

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
	db         *sql.DB
	path       string
	inMemory   bool
	closeOnce  sync.Once
	closeErr   error
	settingsMu sync.Mutex
	// settingsVersion caches the persisted settings revision. SettingsVersion runs on every UI
	// drag frame, so it must not query SQLite; every settings/UI-state/proxy-delete/restore
	// mutation mirrors its committed revision here. Handles that opened the same database file
	// share one counter (see sharedSettingsVersion), so a mutation through one handle stays
	// visible to the others without a read. SaveUIStateIfCurrent still compares against the
	// revision persisted inside its write transaction, so a stale cache can only cause a
	// spurious conflict, never a lost update.
	settingsVersion *atomic.Uint64
	// settingsKey identifies the shared counter in settingsRevisionCache so Close can drop the
	// handle's reference. It is "" for in-memory stores, which never share a counter.
	settingsKey string
	// cleanLock holds an OS shared advisory lock on <path>.clean.lock for the lifetime of this
	// Store handle so neither another handle in this process (including case/symlink aliases) nor
	// another OS process can write a .clean stamp while this handle is open.
	cleanLock *cleanStampLock
}

// settingsRevisionEntry is one process-wide cached settings revision plus the number of open
// Store handles sharing it. fileInfo records the filesystem identity of the database file the
// entry was created for; os.SameFile compares it across path spellings (case aliases, symlinks,
// hard links), and a replaced file (OpenOrRecover quarantines and recreates it) has a different
// identity, so it never reuses the old database's counter.
type settingsRevisionEntry struct {
	version  *atomic.Uint64
	refs     int
	fileInfo os.FileInfo
}

// settingsRevisionCaches shares one cached revision between Store handles that opened the same
// database file in this process. Entries are matched by filesystem identity (os.SameFile), so
// every alias of one database (a case-insensitive path, a symlinked directory, a hard link)
// observes the same counter, and a database recreated at a previously used path (OpenOrRecover)
// gets its own entry. It is reference counted so Close can reclaim the entry once the last
// handle is gone. A later Open then creates a fresh counter and re-seeds it from the persisted
// SQLite revision.
var (
	settingsRevisionMu    sync.Mutex
	settingsRevisionCache = map[string]*settingsRevisionEntry{}
)

// settingsVersionCacheKey returns the fallback map address for a database path. Filesystem
// identity (os.SameFile over the opened file) is authoritative; this string only names the first
// entry created for a path. Best-effort EvalSymlinks resolves aliased directories; when the
// database file does not exist yet it resolves the parent directory and keeps the basename. Any
// failure keeps the absolute input path, which is always a usable key.
func settingsVersionCacheKey(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	dir, base := filepath.Split(path)
	if resolvedDir, err := filepath.EvalSymlinks(filepath.Clean(dir)); err == nil {
		return filepath.Join(resolvedDir, base)
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// settingsFileIdentity returns the FileInfo the settings-revision cache matches against. The
// file is opened and the stat is taken from that live handle: on Windows os.Stat stores only the
// path and defers reading the volume/file index until the first os.SameFile comparison
// (os/types_windows.go loadFileId). A file replaced between registration and comparison would
// then make both sides read the replacement's identity and reuse the old database's counter.
// File.Stat reads GetFileInformationByHandle from the handle immediately, so the identity always
// describes the file that existed when the cache entry was created. The opened file is closed at
// once; a permission failure falls back to os.Stat so an unreadable database still gets a stable
// key.
func settingsFileIdentity(path string) os.FileInfo {
	if f, err := os.Open(path); err == nil {
		info, statErr := f.Stat()
		_ = f.Close()
		if statErr == nil {
			return info
		}
	}
	if info, err := os.Stat(path); err == nil {
		return info
	}
	return nil
}

// sharedSettingsVersion returns the process-wide cached revision for path and takes one open
// handle reference on it. Every successful call must be paired with releaseSettingsVersion
// (Store.Close does this), which deletes the shared entry when the last handle closes.
//
// Lookup is by filesystem identity, not by path spelling: two aliases of one database (a
// case-insensitive path on macOS, a symlinked directory, or a hard link) share the same entry,
// while a distinct file that happens to reuse an old path (OpenOrRecover recreating the
// database) gets a fresh counter instead of mutating the replaced database's entry.
func sharedSettingsVersion(path string, inMemory bool) (*atomic.Uint64, string) {
	if inMemory {
		return &atomic.Uint64{}, ""
	}
	fallbackKey := settingsVersionCacheKey(path)
	info := settingsFileIdentity(path)
	settingsRevisionMu.Lock()
	defer settingsRevisionMu.Unlock()
	if info != nil {
		for key, entry := range settingsRevisionCache {
			if entry.fileInfo != nil && os.SameFile(entry.fileInfo, info) {
				entry.refs++
				return entry.version, key
			}
		}
	}
	key := fallbackKey
	if _, taken := settingsRevisionCache[key]; taken {
		// The normalized path already identifies a different file (a replaced database), or a
		// file whose identity could not be resolved. Give this file its own counter.
		for n := 1; ; n++ {
			candidate := fmt.Sprintf("%s#%d", fallbackKey, n)
			if _, exists := settingsRevisionCache[candidate]; !exists {
				key = candidate
				break
			}
		}
	}
	entry := &settingsRevisionEntry{version: &atomic.Uint64{}, refs: 1, fileInfo: info}
	settingsRevisionCache[key] = entry
	return entry.version, key
}

// hasActiveSettingsVersionForFile reports whether another open Store handle in this
// process is currently registered against the same database file inode (including via
// a hard link that may since have been unlinked).
func hasActiveSettingsVersionForFile(path string) bool {
	info := settingsFileIdentity(path)
	if info == nil {
		return false
	}
	settingsRevisionMu.Lock()
	defer settingsRevisionMu.Unlock()
	for _, entry := range settingsRevisionCache {
		if entry != nil && entry.refs > 0 && entry.fileInfo != nil && os.SameFile(entry.fileInfo, info) {
			return true
		}
	}
	return false
}

// releaseSettingsVersion drops one open-handle reference for key and removes the shared entry
// when the last handle closes. It returns the number of remaining open handles on key.
// Dropping the entry never loses a committed mutation: the next Open re-seeds from the
// persisted SQLite revision.
func releaseSettingsVersion(key string) int {
	if key == "" {
		return 0
	}
	settingsRevisionMu.Lock()
	defer settingsRevisionMu.Unlock()
	entry, ok := settingsRevisionCache[key]
	if !ok {
		return 0
	}
	entry.refs--
	if entry.refs <= 0 {
		delete(settingsRevisionCache, key)
		return 0
	}
	return entry.refs
}

// ErrSettingsConflict indicates persisted settings changed concurrently (for example due to
// a proxy deletion, backup restore, or newer settings write) since the caller read SettingsVersion.
var ErrSettingsConflict = errors.New("设置状态已被并发更新")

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
	if err := checkSingleHardLinkPath(path); err != nil {
		return err
	}
	if info.Mode() != 0o600 {
		return os.Chmod(path, 0o600)
	}
	return nil
}

func tightenDBPermissions(dbPath string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := privateDBFile(dbPath + suffix); err != nil {
			if suffix != "" && isSidecarAbsentErr(err) {
				continue
			}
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

func (s *Store) withTx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) withSensitiveTx(fn func(*sql.Tx) error) error {
	return s.finishSensitiveWrite(s.withTx(fn))
}

func (s *Store) withSettingsRevisionTx(fn func(*sql.Tx) error) error {
	var next uint64
	err := s.withSensitiveTx(func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		var err error
		next, err = bumpUIStateRevisionTx(tx)
		return err
	})
	if err != nil {
		return err
	}
	s.recordSettingsVersion(next)
	return nil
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

type openVerifyMode uint8

const (
	openVerifyNone openVerifyMode = iota
	openVerifyFull                // always run PRAGMA quick_check(1)
	openVerifyCleanFast           // consume clean-shutdown stamp; O(1) probe if valid, else full quick_check(1)
)

// Open opens (or creates) a SQLite database at dbPath (or ":memory:").
// Plain filesystem paths are passed directly without URI interpolation so filenames
// containing '?', '#', or '%' always open the exact requested file (ncruces/go-sqlite3
// defaults transaction mode to IMMEDIATE automatically).
// File-backed opens verify database readability via PRAGMA quick_check(1) so a damaged
// data page fails fast with sqlite3.CORRUPT instead of surfacing later during reads.
func Open(dbPath string) (*Store, error) {
	return openStore(dbPath, openVerifyFull)
}

func openStore(dbPath string, verifyMode openVerifyMode) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("empty db path")
	}
	if strings.HasPrefix(dbPath, "file:") {
		return nil, errors.New("database requires a filesystem path or :memory:")
	}
	inMem := dbPath == ":memory:"
	var canUseFastVerify bool
	var cleanLock *cleanStampLock
	var heldCleanLockEx bool
	var cleanStampRegistered bool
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
		// Acquire the OS advisory lock on <dbPath>.clean.lock and consume or clear the
		// clean-shutdown stamp BEFORE creating/opening the DB so neither a concurrent handle
		// (including case/symlink aliases) nor another OS process can recreate .clean while
		// this handle is opening or open. If LOCK_EX was acquired, hold it continuously
		// through startup verification below so a non-atomic EX->SH downgrade (Linux/Windows)
		// can never open a race window before verifyDatabaseFast completes.
		var lockErr error
		cleanLock, heldCleanLockEx, canUseFastVerify, lockErr = beginCleanStampOpen(dbPath, verifyMode)
		if lockErr != nil {
			return nil, fmt.Errorf("acquire clean shutdown lock: %w", lockErr)
		}
		cleanStampRegistered = true
		defer func() {
			if cleanStampRegistered {
				releaseCleanStampOpenWithoutStamp(cleanLock, dbPath)
			}
		}()
		// Re-validate the database and sidecars after acquiring .clean.lock so a
		// hard link, symlink, or permission change introduced between preflight
		// and lock acquisition (including while blocked waiting on .clean.lock)
		// is rejected before SQLite opens or mutates the file.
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

	settingsVersion, settingsKey := sharedSettingsVersion(dbPath, inMem)
	s := &Store{
		db:              db,
		path:            dbPath,
		inMemory:        inMem,
		settingsVersion: settingsVersion,
		settingsKey:     settingsKey,
		cleanLock:       cleanLock,
	}
	if !inMem && verifyMode != openVerifyNone {
		var verifyErr error
		if verifyMode == openVerifyCleanFast && canUseFastVerify {
			verifyErr = verifyDatabaseFast(s)
			if verifyErr != nil {
				// Fail closed: any fast-check error falls back immediately to full quick_check(1).
				verifyErr = verifyDatabaseReadable(s)
			}
		} else {
			verifyErr = verifyDatabaseReadable(s)
		}
		if verifyErr != nil {
			_ = db.Close()
			s.releaseSettingsVersionRef()
			return nil, verifyErr
		}
	}
	if !inMem && heldCleanLockEx && cleanLock != nil {
		// Clear any owned .clean stamp BEFORE releasing LOCK_EX, then downgrade to
		// LOCK_SH and clear once more to close Linux's non-atomic flock(2) EX->SH
		// downgrade window (Windows uses an atomic 2-byte LockFileEx protocol).
		removeCleanShutdownStamp(dbPath)
		if err := cleanLock.downgradeToShared(); err != nil {
			_ = db.Close()
			s.releaseSettingsVersionRef()
			return nil, fmt.Errorf("downgrade clean shutdown lock: %w", err)
		}
		removeCleanShutdownStamp(dbPath)
	}
	initErr := s.init()
	if initErr == nil {
		// Seed the cached revision from the database this handle just opened. A concurrent
		// mutation from another handle can land between this read and the store; that leaves
		// the cache one revision behind until the next CAS, which reads the authoritative
		// revision inside its write transaction and refreshes the cache again.
		rev, revErr := readUIStateRevision(db)
		if revErr != nil {
			initErr = fmt.Errorf("read settings revision: %w", revErr)
		} else {
			s.recordSettingsVersion(rev)
		}
	}
	var permErr error
	if !inMem {
		permErr = tightenDBPermissions(dbPath)
	}
	if err := errors.Join(initErr, permErr); err != nil {
		_ = db.Close()
		s.releaseSettingsVersionRef()
		return nil, err
	}
	cleanStampRegistered = false
	return s, nil
}

// Close closes the underlying database handle. For filesystem databases it first truncates
// the WAL so the on-disk file is compact and fully checkpointed on the next open, and writes
// a fail-closed clean-shutdown stamp when this was the last open handle in the process.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		checkpointed, err := s.close()
		s.closeErr = err
		s.releaseSettingsVersionRef()
		if !s.inMemory {
			finishCleanStampClose(s.cleanLock, s.path, err == nil && checkpointed)
			s.cleanLock = nil
		}
	})
	return s.closeErr
}

// releaseSettingsVersionRef drops this handle's reference on the shared cached revision. It
// runs once, from Close (or from Open's failure paths), so the process-wide entry is reclaimed
// when the last handle on the database goes away.
func (s *Store) releaseSettingsVersionRef() int {
	if s == nil || s.settingsKey == "" {
		return 0
	}
	remaining := releaseSettingsVersion(s.settingsKey)
	s.settingsKey = ""
	return remaining
}

func (s *Store) close() (bool, error) {
	if s.inMemory {
		return false, s.db.Close()
	}
	permErr := privateDBDir(filepath.Dir(s.path))
	if permErr == nil {
		permErr = tightenDBPermissions(s.path)
	}
	checkpointed := false
	if permErr == nil {
		// A checkpoint failure is not fatal if SQLite closes cleanly,
		// but only a clean, non-busy TRUNCATE checkpoint qualifies for
		// the clean-shutdown fast-open stamp.
		var busy, logFrames, checkpointedFrames int
		if err := s.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointedFrames); err == nil {
			checkpointed = busy == 0 && (logFrames == -1 || logFrames == checkpointedFrames)
		}
	}
	closeErr := s.db.Close()
	if permErr != nil {
		return false, errors.Join(permErr, closeErr)
	}
	return checkpointed, errors.Join(closeErr, tightenDBPermissions(s.path))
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
	// Indexes are created before the schema-version branches return: an upgraded database
	// whose user_version already matches still needs an index for a table that a newer build
	// added (for example browser_bookmarks on a pre-bookmark v4 database). CREATE INDEX IF NOT
	// EXISTS is a catalog lookup, so this stays idempotent on every open.
	if err := createIndexes(tx); err != nil {
		return err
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
		// Deduplication drops rows whose snapshots are still the only ownership evidence for a
		// bare checkpoint, so pass the pre-deduplication snapshots into the checkpoint re-key
		// exactly like the v4 path below.
		historySnapshots, err := migrateCanonicalHistoryKeys(tx)
		if err != nil {
			return err
		}
		if err := migratePlaybackProgressHeaderKeys(tx, historySnapshots...); err != nil {
			return err
		}
		targetVersion := legacyFavoritesPendingSchemaVersion
		if canonical {
			targetVersion = storeSchemaVersion
			if err := recordHeaderKeyMigrationTx(tx); err != nil {
				return err
			}
		}
		if err := setSchemaVersion(tx, targetVersion); err != nil {
			return err
		}
		return tx.Commit()
	}
	if userVersion >= storeSchemaVersion {
		// Older v4 builds computed channel keys without explicit empty header clears
		// (e.g. "X-Token=") or empty continuation delimiters ("X-Token=;flag"), storing
		// those channels under the same key as a plain or differently-valued channel.
		// Repair those rows once per upgraded database while keeping user_version at 4
		// (or lowering to 3 on collision) for v4 restore compatibility.
		if err := migrateHeaderKeysOnCurrentSchema(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	canonical, err := migrateFavoriteKeys(tx)
	if err != nil {
		return err
	}
	historySnapshots, err := migrateCanonicalHistoryKeys(tx)
	if err != nil {
		return err
	}
	if err := migratePlaybackProgressHeaderKeys(tx, historySnapshots...); err != nil {
		return err
	}
	if err := seedConfigRevSeq(tx); err != nil {
		return err
	}
	// A collision leaves a legacy row addressable under its stored key. Keep
	// the old version so toggles can find it and the next open retries migration.
	if canonical {
		if err := recordHeaderKeyMigrationTx(tx); err != nil {
			return err
		}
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
CREATE INDEX IF NOT EXISTS idx_playback_progress_updated ON playback_progress(updated_at ASC);
CREATE INDEX IF NOT EXISTS idx_favorites_order ON favorites(seq ASC, created_at DESC, key ASC);
CREATE INDEX IF NOT EXISTS idx_browser_bookmarks_active ON browser_bookmarks(is_removed, position ASC);
CREATE INDEX IF NOT EXISTS idx_configs_selected_order ON configs(archive, seq, created_at, id) WHERE selected != 0;
CREATE INDEX IF NOT EXISTS idx_browser_history_recency ON browser_history(visited_at DESC, visited_at_ns DESC, visit_order DESC, id ASC);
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
//
// When a valid clean-shutdown stamp matches the on-disk database file (and no pending
// WAL/journal exists), OpenOrRecover uses an O(1) header/schema check instead of scanning
// every B-tree page with PRAGMA quick_check(1). Any missing/mismatched stamp, crash without
// Close(), non-empty WAL, or fast-check error falls back immediately to full
// verifyDatabaseReadable (PRAGMA quick_check(1)) and the quarantine recovery path.
func OpenOrRecover(path string) (*Store, string, error) {
	recoveryMu.RLock()
	st, err := openStore(path, openVerifyCleanFast)
	recoveryMu.RUnlock()
	if err == nil {
		return st, "", nil
	}
	if path == "" || path == ":memory:" || !isSQLiteCorruptError(err) {
		return nil, "", err
	}
	recoveryMu.Lock()
	defer recoveryMu.Unlock()
	if st, err = openStore(path, openVerifyFull); err == nil || !isSQLiteCorruptError(err) {
		return st, "", err
	}
	backupPath, quarantineErr := quarantineDatabase(path)
	if quarantineErr != nil {
		return nil, backupPath, fmt.Errorf("quarantine corrupt db: %w (original: %w)", quarantineErr, err)
	}
	fresh, openErr := openStore(path, openVerifyFull)
	return fresh, backupPath, openErr
}

const (
	cleanShutdownStampSuffix         = ".clean"
	cleanShutdownStampLockSuffix     = ".clean.lock"
	cleanShutdownStampVersion        = "v2"
	cleanShutdownStampLegacyV1       = "v1"
	maxCleanShutdownStampSize        = 256
	maxCleanShutdownSidecarNameBytes = 255
	// Any UTF-8 basename <= 60 bytes has maxAliasUTF8Len <= 240 (max 4x byte expansion
	// under NFD + case-folding + pre-NFD singletons), so 240 + len(".clean.lock") = 251 <= 255.
	cleanShutdownFastPathMaxBaseBytes = 60
	quarantineDirSuffix               = ".corrupt-*"
	// os.MkdirTemp formats a random uint32 in base 10 (at most 10 ASCII digits).
	quarantineDirMaxRandDigits = 10
	quarantineDirMaxOverhead   = len(".corrupt-") + quarantineDirMaxRandDigits
	quarantineFastPathMaxBytes = (maxCleanShutdownSidecarNameBytes - quarantineDirMaxOverhead) / 4
)

var (
	// errCleanLockUnsupported is returned by the fallback clean_lock_other.go implementation
	// on platforms without OS advisory file locking.
	errCleanLockUnsupported = errors.New("OS advisory file lock unsupported on this platform")

	// cleanStampMu serializes non-blocking stamp I/O and close-time lock upgrades/releases
	// within this process so two handles closing simultaneously do not both observe EWOULDBLOCK
	// and drop the final clean-shutdown stamp. Blocking OS lock acquisitions never hold this mutex.
	cleanStampMu sync.Mutex

	// Test observability counters and hooks for startup verification paths.
	fullQuickCheckRuns atomic.Int64
	fastVerifyRuns     atomic.Int64
	beforeLockSharedFn atomic.Pointer[func(string)]
)

func canonicalCaseFoldBase(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		minR := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < minR {
				minR = next
			}
		}
		b.WriteRune(minR)
	}
	return b.String()
}

func canonicalSidecarKey(base string, caseInsensitive, nfdInsensitive bool) string {
	key := base
	if nfdInsensitive {
		key = norm.NFD.String(key)
	}
	if caseInsensitive {
		key = canonicalCaseFoldBase(key)
		if nfdInsensitive {
			key = norm.NFD.String(key)
		}
	}
	return key
}

func maxAliasUTF8Len(key string, caseInsensitive, nfdInsensitive bool) int {
	if !caseInsensitive && !nfdInsensitive {
		return len(key)
	}
	total := 0
	for _, r := range key {
		m := utf8.RuneLen(r)
		if caseInsensitive {
			for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
				if fl := utf8.RuneLen(f); fl > m {
					m = fl
				}
			}
		}
		if nfdInsensitive {
			// Exact Unicode set of canonical-decomposition singletons whose
			// pre-NFD UTF-8 length exceeds NFD(c):
			// ';'(0x3b)->U+037E(2), '`'(0x60)->U+1FEF(3), '´'(0xb4)->U+1FFD(3),
			// 'K'(0x4b)->U+212A(3), 'Ω'(0x3a9)->U+2126(3), 'ι'(0x3b9)->U+1FBE(3),
			// and 3-byte CJK Unified Ideographs -> 4-byte CJK Compat (U+2F800..U+2FA1F).
			switch {
			case r == ';':
				if m < 2 {
					m = 2
				}
			case r == '`' || r == '´' || r == 'K' || r == 'k' || r == '\u03a9' || r == '\u03c9' || r == '\u03b9' || r == '\u0399':
				if m < 3 {
					m = 3
				}
			case m == 3 && r >= 0x3400 && r <= 0x9FFF:
				m = 4
			}
		}
		total += m
	}
	return total
}

func swapASCIICase(s string) (string, bool) {
	var b strings.Builder
	changed := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			if !changed {
				b.Grow(len(s))
				b.WriteString(s[:i])
				changed = true
			}
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z':
			if !changed {
				b.Grow(len(s))
				b.WriteString(s[:i])
				changed = true
			}
			b.WriteByte(c - 'A' + 'a')
		default:
			if changed {
				b.WriteByte(c)
			}
		}
	}
	if !changed {
		return s, false
	}
	return b.String(), true
}

// probeDirCaseInsensitive determines directory case-sensitivity empirically when
// OS metadata queries (pathconf _PC_CASE_SENSITIVE on Darwin or
// FileCaseSensitiveInfo on Windows) are indeterminate or unsupported on a mount
// (such as SMB, exFAT, FAT32, or FUSE). It prefers read-only Lstat/SameFile
// probing against an existing entry containing ASCII letters, falling back to a
// temporary probe file in dir before returning defaultInsensitive.
func probeDirCaseInsensitive(dir string, defaultInsensitive bool) bool {
	if entries, err := os.ReadDir(dir); err == nil {
		limit := min(len(entries), 64)
		for _, entry := range entries[:limit] {
			name := entry.Name()
			swapped, ok := swapASCIICase(name)
			if !ok {
				continue
			}
			fi1, err1 := os.Lstat(filepath.Join(dir, name))
			if err1 != nil {
				continue
			}
			fi2, err2 := os.Lstat(filepath.Join(dir, swapped))
			if err2 == nil {
				return os.SameFile(fi1, fi2)
			}
			if errors.Is(err2, os.ErrNotExist) {
				return false
			}
		}
	}
	tmp, err := os.CreateTemp(dir, ".kankan-case-probe-a*")
	if err == nil {
		tmpPath := tmp.Name()
		_ = tmp.Close()
		defer func() { _ = os.Remove(tmpPath) }()
		fi1, err1 := os.Lstat(tmpPath)
		if err1 == nil {
			if swapped, ok := swapASCIICase(filepath.Base(tmpPath)); ok {
				fi2, err2 := os.Lstat(filepath.Join(dir, swapped))
				if err2 == nil {
					return os.SameFile(fi1, fi2)
				}
				if errors.Is(err2, os.ErrNotExist) {
					return false
				}
			}
		}
	}
	return defaultInsensitive
}

func boundedSidecarBase(dbPath string, fastPathMaxBytes, suffixOverhead int, hashedPrefix string) (base string, hashed bool) {
	origBase := filepath.Base(dbPath)
	if len(origBase) <= fastPathMaxBytes {
		return origBase, false
	}
	dir := filepath.Dir(dbPath)
	caseInsensitive := dirIsCaseInsensitive(dir)
	nfdInsensitive := dirIsNFDInsensitive(dir)
	canonBase := origBase
	if caseInsensitive || nfdInsensitive {
		canonBase = canonicalOnDiskBase(dbPath)
	}
	key := canonicalSidecarKey(canonBase, caseInsensitive, nfdInsensitive)
	maxLen := maxAliasUTF8Len(key, caseInsensitive, nfdInsensitive)
	if len(origBase)+suffixOverhead <= maxCleanShutdownSidecarNameBytes && maxLen+suffixOverhead <= maxCleanShutdownSidecarNameBytes {
		return origBase, false
	}
	sum := sha256.Sum256([]byte(key))
	return hashedPrefix + hex.EncodeToString(sum[:16]), true
}

func cleanShutdownSidecarBase(dbPath string) string {
	base, hashed := boundedSidecarBase(dbPath, cleanShutdownFastPathMaxBaseBytes, len(cleanShutdownStampLockSuffix), ".kankan-clean-")
	if !hashed {
		return dbPath
	}
	return filepath.Join(filepath.Dir(dbPath), base)
}

func quarantineDirPattern(dbPath string) string {
	base, _ := boundedSidecarBase(dbPath, quarantineFastPathMaxBytes, quarantineDirMaxOverhead, ".kankan-corrupt-")
	return base + quarantineDirSuffix
}

func cleanShutdownStampPath(dbPath string) string {
	return cleanShutdownSidecarBase(dbPath) + cleanShutdownStampSuffix
}

func cleanShutdownStampLockPath(dbPath string) string {
	return cleanShutdownSidecarBase(dbPath) + cleanShutdownStampLockSuffix
}

// beginCleanStampOpen acquires the OS advisory lock on <dbPath>.clean.lock before SQLite opens.
// When LOCK_EX|LOCK_NB succeeds, no other handle or process has the DB open: it consumes/removes
// .clean and returns heldExclusive=true so openStore holds LOCK_EX continuously across SQLite
// open and startup verification before downgrading to LOCK_SH. Otherwise it waits for LOCK_SH,
// removes .clean unconditionally, and forces a full verification pass.
// Any open or lock acquisition error on platforms with advisory locking fails closed so an
// unlocked writer can never bypass the startup lock or race with clean-shutdown stamping.
func beginCleanStampOpen(dbPath string, verifyMode openVerifyMode) (*cleanStampLock, bool, bool, error) {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return nil, false, false, nil
	}
	lock, err := openCleanStampLock(cleanShutdownStampLockPath(dbPath))
	if err != nil {
		removeCleanShutdownStamp(dbPath)
		if errors.Is(err, errCleanLockUnsupported) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	acquiredEx, err := lock.tryLockExclusive()
	if err != nil {
		_ = lock.Close()
		removeCleanShutdownStamp(dbPath)
		if errors.Is(err, errCleanLockUnsupported) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	if acquiredEx {
		canUseFastVerify := false
		if verifyMode == openVerifyCleanFast {
			canUseFastVerify = consumeCleanShutdownStamp(dbPath)
		} else {
			removeCleanShutdownStamp(dbPath)
		}
		return lock, true, canUseFastVerify, nil
	}
	// Another handle or process already holds LOCK_SH or is finishing Close() under LOCK_EX.
	// Acquire blocking LOCK_SH outside cleanStampMu, remove .clean, and fail closed.
	if hook := beforeLockSharedFn.Load(); hook != nil && *hook != nil {
		(*hook)(dbPath)
	}
	if err := lock.lockShared(); err != nil {
		_ = lock.Close()
		removeCleanShutdownStamp(dbPath)
		if errors.Is(err, errCleanLockUnsupported) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	removeCleanShutdownStamp(dbPath)
	return lock, false, false, nil
}

// releaseCleanStampOpenWithoutStamp releases an open handle's OS advisory lock (e.g. when
// openStore fails or a test simulates an abrupt exit) without writing a clean-shutdown stamp.
func releaseCleanStampOpenWithoutStamp(lock *cleanStampLock, dbPath string) {
	cleanStampMu.Lock()
	defer cleanStampMu.Unlock()
	if dbPath != "" && dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		removeCleanShutdownStampLocked(dbPath)
	}
	if lock != nil {
		_ = lock.Close()
	}
}

// finishCleanStampClose upgrades this handle's LOCK_SH to LOCK_EX after db.Close() and writes a
// v2 clean-shutdown stamp ONLY when this close was clean (WAL truncated + nil close error) AND
// zero other handles or OS processes hold a lock on the same database.
func finishCleanStampClose(lock *cleanStampLock, dbPath string, eligible bool) {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		if lock != nil {
			_ = lock.Close()
		}
		return
	}
	cleanStampMu.Lock()
	defer cleanStampMu.Unlock()

	if lock == nil {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	defer func() {
		_ = lock.Close()
	}()
	if !eligible {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	acquiredEx, err := lock.tryUpgradeToExclusive()
	if err != nil || !acquiredEx {
		// Another handle or process still holds LOCK_SH (or owns LOCK_EX).
		// Do not write .clean.
		return
	}
	writeCleanShutdownStampLocked(dbPath)
}

func consumeCleanShutdownStamp(dbPath string) bool {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return false
	}
	cleanStampMu.Lock()
	defer cleanStampMu.Unlock()
	return consumeCleanShutdownStampLocked(dbPath)
}

func removeCleanShutdownStamp(dbPath string) {
	if dbPath == "" || dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return
	}
	cleanStampMu.Lock()
	defer cleanStampMu.Unlock()
	removeCleanShutdownStampLocked(dbPath)
}

func removeCleanShutdownStampLocked(dbPath string) {
	stampPath := cleanShutdownStampPath(dbPath)
	if !isOwnedCleanShutdownStamp(stampPath) {
		return
	}
	_ = os.Remove(stampPath)
}

func isSidecarAbsentErr(err error) bool {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENAMETOOLONG) {
		return true
	}
	if runtime.GOOS == "windows" {
		// NTFS returns ERROR_INVALID_NAME (123) when a single path component exceeds
		// 255 UTF-16 code units (e.g. 248-byte DB + "-journal") and
		// ERROR_FILENAME_EXCED_RANGE (206) when the path length limit is exceeded.
		const (
			winErrInvalidName        = syscall.Errno(123)
			winErrFilenameExcedRange = syscall.Errno(206)
		)
		return errors.Is(err, winErrInvalidName) || errors.Is(err, winErrFilenameExcedRange)
	}
	return false
}

func walOrJournalHasPendingState(dbPath string) bool {
	if walInfo, err := os.Lstat(dbPath + "-wal"); err == nil {
		if !walInfo.Mode().IsRegular() || walInfo.Size() != 0 {
			return true
		}
	} else if !isSidecarAbsentErr(err) {
		return true
	}
	if _, err := os.Lstat(dbPath + "-journal"); err == nil {
		return true
	} else if !isSidecarAbsentErr(err) {
		return true
	}
	return false
}

func parseCleanShutdownStamp(raw []byte) (int64, int64, string, bool) {
	if !bytes.HasSuffix(raw, []byte("\n")) {
		return 0, 0, "", false
	}
	line := string(raw[:len(raw)-1])
	fields := strings.Split(line, " ")
	if len(fields) != 4 || fields[0] != cleanShutdownStampVersion {
		return 0, 0, "", false
	}
	size, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || size <= 0 || strconv.FormatInt(size, 10) != fields[1] {
		return 0, 0, "", false
	}
	mtimeUnixNano, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || mtimeUnixNano == 0 || strconv.FormatInt(mtimeUnixNano, 10) != fields[2] {
		return 0, 0, "", false
	}
	hashHex := fields[3]
	if len(hashHex) != sha256.Size*2 || hashHex != strings.ToLower(hashHex) {
		return 0, 0, "", false
	}
	if _, err := hex.DecodeString(hashHex); err != nil {
		return 0, 0, "", false
	}
	return size, mtimeUnixNano, hashHex, true
}

// hashRegularDBFile computes the SHA-256 hex digest of dbPath after opening it
// without following symlinks (and without blocking on a swapped FIFO) and
// verifying via Lstat/SameFile that the handle refers to the exact regular file
// observed in lstatInfo.
func hashRegularDBFile(dbPath string, lstatInfo os.FileInfo) (int64, int64, string, error) {
	f, err := openRegularNoFollow(dbPath)
	if err != nil {
		return 0, 0, "", err
	}
	fInfo, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return 0, 0, "", statErr
	}
	if !fInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fInfo) {
		_ = f.Close()
		return 0, 0, "", errors.New("database file identity changed")
	}
	if !fileHasSingleHardLink(f) {
		_ = f.Close()
		return 0, 0, "", errors.New("database file has multiple hard links")
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	singleLinkAfter := fileHasSingleHardLink(f)
	closeErr := f.Close()
	if copyErr != nil {
		return 0, 0, "", copyErr
	}
	if !singleLinkAfter {
		return 0, 0, "", errors.New("database file acquired hard link during hash")
	}
	if closeErr != nil {
		return 0, 0, "", closeErr
	}
	if n != fInfo.Size() || n <= 0 {
		return 0, 0, "", errors.New("database file size changed during hash")
	}
	return fInfo.Size(), fInfo.ModTime().UnixNano(), hex.EncodeToString(h.Sum(nil)), nil
}

func parseLegacyV1CleanShutdownStamp(raw []byte) bool {
	if !bytes.HasSuffix(raw, []byte("\n")) {
		return false
	}
	line := string(raw[:len(raw)-1])
	fields := strings.Split(line, " ")
	if len(fields) != 3 || fields[0] != cleanShutdownStampLegacyV1 {
		return false
	}
	size, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || size <= 0 || strconv.FormatInt(size, 10) != fields[1] {
		return false
	}
	mtimeUnixNano, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || mtimeUnixNano == 0 || strconv.FormatInt(mtimeUnixNano, 10) != fields[2] {
		return false
	}
	return true
}

func isOwnedCleanShutdownStampBytes(raw []byte) bool {
	if len(raw) == 0 || len(raw) > maxCleanShutdownStampSize {
		return false
	}
	if _, _, _, ok := parseCleanShutdownStamp(raw); ok {
		return true
	}
	return parseLegacyV1CleanShutdownStamp(raw)
}

// readOwnedCleanShutdownStamp reads stampPath only if it is a small regular file
// whose contents match our clean-shutdown stamp format (v1 or v2). Unrelated files
// such as a separate SQLite database named "<name>.clean" or user files return false.
func readOwnedCleanShutdownStamp(stampPath string) ([]byte, bool) {
	lstatInfo, err := os.Lstat(stampPath)
	if err != nil || !lstatInfo.Mode().IsRegular() {
		return nil, false
	}
	if lstatInfo.Size() <= 0 || lstatInfo.Size() > maxCleanShutdownStampSize {
		return nil, false
	}
	f, err := openRegularNoFollow(stampPath)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fInfo) {
		return nil, false
	}
	if fInfo.Size() <= 0 || fInfo.Size() > maxCleanShutdownStampSize {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxCleanShutdownStampSize+1))
	if err != nil || !isOwnedCleanShutdownStampBytes(raw) {
		return nil, false
	}
	return raw, true
}

func isOwnedCleanShutdownStamp(stampPath string) bool {
	_, ok := readOwnedCleanShutdownStamp(stampPath)
	return ok
}

func canOverwriteCleanShutdownStamp(stampPath string) bool {
	existing, err := os.Lstat(stampPath)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !existing.Mode().IsRegular() {
		return false
	}
	return isOwnedCleanShutdownStamp(stampPath)
}

// consumeCleanShutdownStampLocked consumes (removes) any owned clean-shutdown stamp for dbPath and
// reports whether the stamp matches the exact current DB file size, mtime, and SHA-256 digest
// with no pending WAL/journal state. Unrelated files at stampPath are left untouched.
// Caller must hold cleanStampMu.
func consumeCleanShutdownStampLocked(dbPath string) bool {
	stampPath := cleanShutdownStampPath(dbPath)
	raw, owned := readOwnedCleanShutdownStamp(stampPath)
	if !owned {
		return false
	}
	if err := os.Remove(stampPath); err != nil {
		return false
	}
	wantSize, wantMtime, wantHash, ok := parseCleanShutdownStamp(raw)
	if !ok {
		return false
	}
	if walOrJournalHasPendingState(dbPath) || hasActiveSettingsVersionForFile(dbPath) {
		return false
	}
	dbInfo, err := os.Lstat(dbPath)
	if err != nil || !dbInfo.Mode().IsRegular() {
		return false
	}
	// Fast O(1) reject before streaming SHA-256.
	if dbInfo.Size() != wantSize || dbInfo.ModTime().UnixNano() != wantMtime {
		return false
	}
	gotSize, gotMtime, gotHash, err := hashRegularDBFile(dbPath, dbInfo)
	if err != nil {
		return false
	}
	return gotSize == wantSize && gotMtime == wantMtime && gotHash == wantHash
}

// writeCleanShutdownStampLocked atomically records the current on-disk database file size,
// modification time, and SHA-256 digest after a clean WAL checkpoint and close. Any failure
// fails closed by removing any stale stamp so the next launch runs full PRAGMA quick_check(1).
// Unrelated non-stamp files at stampPath are never overwritten or deleted.
// Caller must hold cleanStampMu.
func writeCleanShutdownStampLocked(dbPath string) {
	stampPath := cleanShutdownStampPath(dbPath)
	if !canOverwriteCleanShutdownStamp(stampPath) {
		return
	}
	if walOrJournalHasPendingState(dbPath) || hasActiveSettingsVersionForFile(dbPath) {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	dbInfo, err := os.Lstat(dbPath)
	if err != nil || !dbInfo.Mode().IsRegular() || dbInfo.Size() <= 0 {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	size, mtimeUnixNano, hashHex, err := hashRegularDBFile(dbPath, dbInfo)
	if err != nil {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	// Fail closed if the file changed while hashing.
	afterInfo, err := os.Lstat(dbPath)
	if err != nil || !afterInfo.Mode().IsRegular() || !os.SameFile(dbInfo, afterInfo) ||
		afterInfo.Size() != size || afterInfo.ModTime().UnixNano() != mtimeUnixNano {
		removeCleanShutdownStampLocked(dbPath)
		return
	}

	dir := filepath.Dir(dbPath)
	tmp, err := os.CreateTemp(dir, ".kankan-clean-*.tmp")
	if err != nil {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	payload := fmt.Sprintf("%s %d %d %s\n", cleanShutdownStampVersion, size, mtimeUnixNano, hashHex)
	if _, err := tmp.WriteString(payload); err != nil {
		_ = tmp.Close()
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			removeCleanShutdownStampLocked(dbPath)
			return
		}
	}
	if err := tmp.Close(); err != nil {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	if err := privateDBFile(tmpPath); err != nil {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	if !canOverwriteCleanShutdownStamp(stampPath) {
		return
	}
	if err := os.Rename(tmpPath, stampPath); err != nil {
		removeCleanShutdownStampLocked(dbPath)
		return
	}
	cleanupTmp = false
}

// verifyDatabaseFast runs an O(1) header and schema readability probe when OpenOrRecover
// validated a clean-shutdown stamp for the exact on-disk database file. Any error causes
// openStore to fall back immediately to full verifyDatabaseReadable (PRAGMA quick_check(1)).
func verifyDatabaseFast(s *Store) error {
	if s == nil || s.db == nil {
		return errors.New("store is closed")
	}
	if s.inMemory {
		return nil
	}
	fastVerifyRuns.Add(1)
	var schemaVersion int64
	if err := s.db.QueryRow(`PRAGMA schema_version`).Scan(&schemaVersion); err != nil {
		return fmt.Errorf("database fast check schema_version: %w", err)
	}
	var masterCount int64
	if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&masterCount); err != nil {
		return fmt.Errorf("database fast check sqlite_master: %w", err)
	}
	if masterCount <= 0 {
		return errors.New("database fast check: empty schema")
	}
	return nil
}

// verifyDatabaseReadable runs SQLite's quick page check over the opened database.
// quick_check walks every b-tree page — including table pages no migration touched — but
// skips integrity_check's expensive index-content cross-check. It reports a malformed image
// as a result row instead of an error, so a row other than "ok" is converted into
// sqlite3.CORRUPT, the error code OpenOrRecover already treats as recoverable. The check is
// linear in the database size and only runs on the file-backed startup path.
func verifyDatabaseReadable(s *Store) error {
	if s == nil || s.db == nil {
		return errors.New("store is closed")
	}
	if s.inMemory {
		// An in-memory database is freshly created by this process and cannot carry damage
		// from a previous run; skip the scan so tests and ephemeral stores stay instant.
		return nil
	}
	fullQuickCheckRuns.Add(1)
	rows, err := s.db.Query(`PRAGMA quick_check(1)`)
	if err != nil {
		return fmt.Errorf("database quick check: %w", err)
	}
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			_ = rows.Close()
			return fmt.Errorf("database quick check: %w", err)
		}
		if line != "ok" {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("database quick check: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("database quick check: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("database quick check failed: %s: %w", strings.Join(problems, "; "), sqlite3.CORRUPT)
	}
	return nil
}

func quarantineDatabase(path string) (string, error) {
	// Clear any stale .clean marker, but NEVER unlink .clean.lock: unlinking the
	// lock sidecar would split lock inodes across processes if quarantine fails
	// (or another process already holds LOCK_SH on the original inode).
	removeCleanShutdownStamp(path)
	dir, err := os.MkdirTemp(filepath.Dir(path), quarantineDirPattern(path))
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
		if suffix != "" && isSidecarAbsentErr(err) {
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
		if _, err := os.Lstat(path + suffix); !isSidecarAbsentErr(err) {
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

func recordHeaderKeyMigrationTx(ex sqlExecer) error {
	if _, err := ex.Exec(
		`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		headerKeyMigrationVersionKey, headerKeyMigrationVersion,
	); err != nil {
		return fmt.Errorf("record header key migration: %w", err)
	}
	return nil
}

// checkpointIdentityMigrationRecordedTx reports whether the one-time playback_progress re-key
// has already completed for this database.
func checkpointIdentityMigrationRecordedTx(ex sqlExecer) (bool, error) {
	var marker string
	err := ex.QueryRow(`SELECT v FROM kv_settings WHERE k = ?`, checkpointIdentityMigrationKey).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read checkpoint identity migration marker: %w", err)
	}
	return marker == checkpointIdentityMigrationValue, nil
}

// recordCheckpointIdentityMigrationTx marks this database's playback_progress rows as already
// using the current request-header identity. The marker is deliberately independent of the
// favorite schema version: a restore that imported legacy favorite keys lowers user_version so
// the next Open repairs them, and that repair must never re-run the checkpoint re-key over
// already-current rows.
func recordCheckpointIdentityMigrationTx(ex sqlExecer) error {
	if _, err := ex.Exec(
		`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		checkpointIdentityMigrationKey, checkpointIdentityMigrationValue,
	); err != nil {
		return fmt.Errorf("record checkpoint identity migration: %w", err)
	}
	return nil
}

func loadBlockedLegacyProgressOwnersTx(q sqlExecer) (map[string]string, error) {
	var raw string
	err := q.QueryRow(`SELECT v FROM kv_settings WHERE k = ?`, blockedLegacyProgressOwnersKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read blocked legacy progress owners: %w", err)
	}
	var owners map[string]string
	if err := json.Unmarshal([]byte(raw), &owners); err != nil {
		return nil, nil
	}
	return owners, nil
}

func saveBlockedLegacyProgressOwnersTx(ex sqlExecer, owners map[string]string) error {
	if len(owners) == 0 {
		if _, err := ex.Exec(`DELETE FROM kv_settings WHERE k = ?`, blockedLegacyProgressOwnersKey); err != nil {
			return fmt.Errorf("clear blocked legacy progress owners: %w", err)
		}
		return nil
	}
	encoded, err := json.Marshal(owners)
	if err != nil {
		return fmt.Errorf("encode blocked legacy progress owners: %w", err)
	}
	if _, err := ex.Exec(
		`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		blockedLegacyProgressOwnersKey, string(encoded),
	); err != nil {
		return fmt.Errorf("save blocked legacy progress owners: %w", err)
	}
	return nil
}

func clearBlockedLegacyProgressOwnersTx(tx *sql.Tx, ids ...string) error {
	owners, err := loadBlockedLegacyProgressOwnersTx(tx)
	if err != nil || len(owners) == 0 {
		return err
	}
	changed := false
	for _, id := range ids {
		if _, ok := owners[id]; ok {
			delete(owners, id)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return saveBlockedLegacyProgressOwnersTx(tx, owners)
}

// ensureCheckpointIdentityMigrationTx records the dedicated checkpoint marker when an earlier
// build already completed the header-key pass (whose marker implies the same identity
// semantics) but predates the dedicated marker.
func ensureCheckpointIdentityMigrationTx(tx *sql.Tx) error {
	recorded, err := checkpointIdentityMigrationRecordedTx(tx)
	if err != nil || recorded {
		return err
	}
	return recordCheckpointIdentityMigrationTx(tx)
}

// migrateHeaderKeysOnCurrentSchema runs a one-time key migration for favorites and
// recently_play on upgraded v4 databases that predate headerKeyMigrationVersion, re-keying
// rows affected by explicit empty header clears and empty continuation delimiters without
// scanning those tables again on subsequent launches.
func migrateHeaderKeysOnCurrentSchema(tx *sql.Tx) error {
	var marker string
	err := tx.QueryRow(`SELECT v FROM kv_settings WHERE k = ?`, headerKeyMigrationVersionKey).Scan(&marker)
	if err == nil && marker == headerKeyMigrationVersion {
		return ensureCheckpointIdentityMigrationTx(tx)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read header key migration marker: %w", err)
	}
	canonical, err := migrateFavoriteKeys(tx)
	if err != nil {
		return err
	}
	historySnapshots, err := migrateCanonicalHistoryKeys(tx)
	if err != nil {
		return err
	}
	if err := migratePlaybackProgressHeaderKeys(tx, historySnapshots...); err != nil {
		return err
	}
	if !canonical {
		return setSchemaVersion(tx, legacyFavoritesPendingSchemaVersion)
	}
	return recordHeaderKeyMigrationTx(tx)
}

// channelNetworkProgressIDs derives the playback_progress ID (see
// app.currentPlaybackProgressID) a stored network channel snapshot would use under the current
// and the pre-upgrade request-header semantics. It returns ok=false for snapshots whose runtime
// ID cannot be derived from the snapshot alone (Stalker commands, local-file playback), leaving
// those rows untouched.
func channelNetworkProgressTarget(ch model.Channel) (prefix, target string, ok bool) {
	if ch == nil {
		return "", "", false
	}
	// Locality follows the player's playback target and is decided before any ID branch: local
	// playback keeps only the bare/local ID and persists kind "local", so it can never nominate
	// a network checkpoint owner — not even one for a MediaID.
	if channelLocalMediaRoute(ch) {
		return "", "", false
	}
	switch {
	case ch.MediaID() != "":
		return "media:", ch.MediaID(), true
	case ch.FusionIdentity() != "":
		// Network Fusion playback IDs are FusionIdentity plus the header fingerprint (see
		// app.currentPlaybackProgressID).
		return "", ch.FusionIdentity(), true
	case strings.TrimSpace(ch[model.KeyStalkerCmd]) != "":
		return "", "", false
	case strings.TrimSpace(ch.URL()) != "":
		return "net:", ch.URL(), true
	default:
		return "", "", false
	}
}

func channelNetworkProgressIDs(ch model.Channel) (legacyID, currentID string, ok bool) {
	prefix, target, ok := channelNetworkProgressTarget(ch)
	if !ok {
		return "", "", false
	}
	uaLit := ch[model.KeyHTTPUserAgentLiteral]
	httpHeader, httpUA, httpRef := ch[model.KeyHTTPHeader], ch[model.KeyHTTPUserAgent], ch[model.KeyHTTPReferrer]
	legacyHdr := model.LegacyRequestHeaderIdentityForParts(httpHeader, httpUA, httpRef, uaLit)
	currentHdr := model.RequestHeaderIdentityForParts(httpHeader, httpUA, httpRef, uaLit)
	if legacyHdr == "" {
		legacyID = prefix + target
	} else {
		legacyID = prefix + target + "\x00" + legacyHdr
	}
	if currentHdr == legacyHdr {
		currentID = legacyID
	} else if currentHdr == "" {
		currentID = prefix + target
	} else {
		currentID = prefix + target + "\x00" + currentHdr
	}
	return legacyID, currentID, true
}

// channelLocalMediaRoute reports whether a stored snapshot's playback target is local media.
// The player resolves an explicit Fusion video member as the playback target whenever the
// channel is a Fusion route (split or flagged), so the primary URL only decides locality when
// no explicit Fusion member is present. Local playback IDs never carry a network fingerprint.
func channelLocalMediaRoute(ch model.Channel) bool {
	if ch.FusionIdentity() != "" || strings.TrimSpace(ch[model.KeyIsFusion]) == "1" {
		if video := strings.TrimSpace(ch[model.KeyFusionVideo]); video != "" {
			return isBackupLocalMediaURL(video)
		}
	}
	return isBackupLocalMediaURL(ch.URL())
}

// progressOwnerScan collects the playback_progress ownership evidence in one catalogue.
type progressOwnerScan struct {
	owners        map[string]string
	ambiguous     map[string]struct{}
	liveUnchanged map[string]struct{}
	// claimedCurrent records every current (post-upgrade) progress ID a snapshot names. A row
	// stored at one of these IDs may be that route's live checkpoint, so a pre-v2 merge must
	// never treat it as another channel's legacy row.
	claimedCurrent map[string]struct{}
}

func newProgressOwnerScan() *progressOwnerScan {
	return &progressOwnerScan{
		owners:         make(map[string]string),
		ambiguous:      make(map[string]struct{}),
		liveUnchanged:  make(map[string]struct{}),
		claimedCurrent: make(map[string]struct{}),
	}
}

func (scan *progressOwnerScan) noteRoute(ch model.Channel) {
	legacyID, currentID, ok := channelNetworkProgressIDs(ch)
	if !ok {
		return
	}
	scan.claimedCurrent[currentID] = struct{}{}
	if legacyID == currentID {
		// This snapshot resolves to the same ID under both generations, so a row there is its
		// live checkpoint and must never be treated as another channel's legacy row.
		scan.liveUnchanged[legacyID] = struct{}{}
		return
	}
	if prior, exists := scan.owners[legacyID]; exists && prior != currentID {
		// Two snapshots place this old ID's checkpoint at different current IDs.
		scan.ambiguous[legacyID] = struct{}{}
		return
	}
	scan.owners[legacyID] = currentID
}

func (scan *progressOwnerScan) noteSnapshot(ch model.Channel) {
	if len(ch) == 0 {
		return
	}
	scan.noteRoute(ch)
	// Alternate routes are playable channels in their own right, so each stored route is a
	// candidate owner of its own progress ID. Skip JSON unmarshaling when no sub-channels exist.
	if ch[model.KeySubChannels] != "" {
		for _, sub := range ch.SubChannels() {
			scan.noteRoute(sub)
		}
	}
}

// noteRouteForIDs records ownership evidence for ch only when its legacy progress ID belongs to
// wanted, keeping memory bounded to the checkpoint IDs actually being resolved.
func (scan *progressOwnerScan) noteRouteForIDs(ch model.Channel, wanted map[string]struct{}) bool {
	if ch == nil {
		return false
	}
	return scan.noteRouteForIDsWithHeaders(ch, ch[model.KeyHTTPHeader], ch[model.KeyHTTPUserAgent], ch[model.KeyHTTPReferrer], wanted)
}

func (scan *progressOwnerScan) noteRouteForIDsWithHeaders(ch model.Channel, httpHeader, httpUA, httpRef string, wanted map[string]struct{}) bool {
	prefix, target, ok := channelNetworkProgressTarget(ch)
	if !ok {
		return false
	}
	uaLit := ch[model.KeyHTTPUserAgentLiteral]
	legacyHdr := model.LegacyRequestHeaderIdentityForParts(httpHeader, httpUA, httpRef, uaLit)
	// Probe wanted with a stack buffer so non-matching routes allocate nothing.
	var stackBuf [256]byte
	buf := append(stackBuf[:0], prefix...)
	buf = append(buf, target...)
	if legacyHdr != "" {
		buf = append(buf, '\x00')
		buf = append(buf, legacyHdr...)
	}
	if _, relevant := wanted[string(buf)]; !relevant {
		return false
	}
	legacyID := string(buf)
	currentHdr := model.RequestHeaderIdentityForParts(httpHeader, httpUA, httpRef, uaLit)
	var currentID string
	if currentHdr == legacyHdr {
		currentID = legacyID
	} else if currentHdr == "" {
		currentID = prefix + target
	} else {
		currentID = prefix + target + "\x00" + currentHdr
	}
	if legacyID == currentID {
		scan.liveUnchanged[legacyID] = struct{}{}
		return true
	}
	if prior, exists := scan.owners[legacyID]; exists && prior != currentID {
		scan.ambiguous[legacyID] = struct{}{}
		return true
	}
	scan.owners[legacyID] = currentID
	return true
}

func (scan *progressOwnerScan) noteSnapshotForIDsWithSource(ch model.Channel, cfg *model.Config, sctx *source.MergeSourceContext, wanted map[string]struct{}) bool {
	if len(ch) == 0 || len(wanted) == 0 {
		return false
	}
	matched := false
	source.ForEachMaterializedRouteHeaders(ch, cfg, sctx, func(route model.Channel, httpHeader, httpUA, httpRef string) {
		if scan.noteRouteForIDsWithHeaders(route, httpHeader, httpUA, httpRef, wanted) {
			matched = true
		}
	})
	return matched
}

func (scan *progressOwnerScan) noteSnapshotForIDs(ch model.Channel, wanted map[string]struct{}) bool {
	if len(ch) == 0 || len(wanted) == 0 {
		return false
	}
	matched := scan.noteRouteForIDs(ch, wanted)
	if ch[model.KeySubChannels] != "" {
		for _, sub := range ch.SubChannels() {
			if scan.noteRouteForIDs(sub, wanted) {
				matched = true
			}
		}
	}
	return matched
}

// scanProgressSnapshotsInTx feeds every stored channel snapshot to note. Ownership discovery
// mirrors app.currentPlaybackProgressID: every snapshot is first passed through
// source.SnapshotChannelWithSource, because the runtime fingerprints the channel after
// config/source-level headers and catchup defaults have been merged into it. The scan covers the
// config's channels and alternate routes, the Last Play snapshot (a checkpoint whose only copy
// of the channel lives in config_last_play), favorites and recently played routes alike.
func scanProgressSnapshotsInTx(tx *sql.Tx, note func(model.Channel)) error {
	const configQuery = `
SELECT config_type, remote_url, username, password, catchup, catchup_source,
       headers_json, meta_data_json, proxy_id, channels_json,
       COALESCE(lp.last_play_json,'')
FROM configs LEFT JOIN config_last_play lp ON lp.config_id = configs.id`
	rows, err := tx.Query(configQuery)
	if err != nil {
		return fmt.Errorf("scan playback progress channels: %w", err)
	}
	for rows.Next() {
		var cfgType, remoteURL, username, password, catchup, catchupSource string
		var headersJSON, metaJSON, proxyID string
		var channelsRaw []byte
		var lastPlayRaw string
		if err := rows.Scan(
			&cfgType, &remoteURL, &username, &password, &catchup, &catchupSource,
			&headersJSON, &metaJSON, &proxyID, &channelsRaw, &lastPlayRaw,
		); err != nil {
			_ = rows.Close()
			return err
		}
		cfg := &model.Config{
			Type:          model.ConfigType(cfgType),
			RemoteURL:     remoteURL,
			Username:      username,
			Password:      password,
			Catchup:       catchup,
			CatchupSource: catchupSource,
			ProxyID:       proxyID,
		}
		if strings.TrimSpace(headersJSON) != "" {
			if err := json.Unmarshal([]byte(headersJSON), &cfg.Headers); err != nil {
				cfg.Headers = nil
			}
		}
		if strings.TrimSpace(metaJSON) != "" {
			if err := json.Unmarshal([]byte(metaJSON), &cfg.MetaData); err != nil {
				cfg.MetaData = nil
			}
		}
		sctx := source.NewMergeSourceContext(cfg)
		snapshot := func(ch model.Channel) {
			if len(ch) == 0 {
				return
			}
			note(source.SnapshotChannelInPlaceWithContext(ch, cfg, sctx))
		}
		if trimmed := bytes.TrimSpace(channelsRaw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			dec := jsontext.NewDecoder(bytes.NewReader(trimmed))
			if tok, err := dec.ReadToken(); err == nil && tok.Kind() == jsontext.KindBeginArray {
				reusedCh := make(model.Channel, 16)
				for dec.PeekKind() != jsontext.KindEndArray {
					ch, ok, err := readStreamedChannelInto(dec, reusedCh)
					if err != nil {
						break
					}
					if ok {
						snapshot(ch)
					}
				}
			}
		}
		if strings.TrimSpace(lastPlayRaw) != "" {
			var lastPlay model.Channel
			if err := json.Unmarshal([]byte(lastPlayRaw), &lastPlay); err == nil {
				snapshot(lastPlay)
			}
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	reusedRowCh := make(model.Channel, 16)
	for _, table := range []string{"favorites", "recently_play"} {
		rows, err := tx.Query(`SELECT channel_json FROM ` + table)
		if err != nil {
			return fmt.Errorf("scan playback progress %s: %w", table, err)
		}
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				_ = rows.Close()
				return err
			}
			dec := jsontext.NewDecoder(strings.NewReader(raw))
			ch, ok, err := readStreamedChannelInto(dec, reusedRowCh)
			if err != nil || !ok {
				continue
			}
			note(ch)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

// progressMigrationOptions tunes one playback_progress re-key pass.
type progressMigrationOptions struct {
	// eligible restricts the move to these old row IDs (a restore only re-keys the rows it
	// introduced). nil means every stored row is eligible.
	eligible map[string]struct{}
	// extraSnapshots are nomination candidates that are no longer stored in the database, such
	// as recently played rows dropped by key deduplication.
	extraSnapshots []model.Channel
	// recordBlockedOwners persists every known network move that stays blocked, so a later retry
	// (for example after the blocking local checkpoint is deleted and the same pre-v2 backup is
	// merged again) can relocate the surviving legacy row instead of duplicating it. Both the
	// one-time Open migration and restores set it: the startup pass may be the only place that
	// ever derives the ownership, and a later merge cannot rediscover it once the catalogue
	// evidence is gone.
	recordBlockedOwners bool
}

// migratePlaybackProgressHeaderKeys re-keys every playback_progress row that was written under
// the pre-upgrade request-header identity. The old and new IDs differ only when a channel's
// headers contained an explicit empty header clear or an empty continuation delimiter, and a row
// is moved only when the stored channel snapshots nominate exactly one current owner for its old
// ID. An ID that a snapshot resolves to under both generations (typically the plain channel that
// shared the legacy key) and an ID that two snapshots relocate to different destinations are
// left untouched, so ambiguous progress is preserved rather than stolen.
//
// The completed pass is recorded in kv_settings independently of the favorite schema version, so
// a database whose legacy favorites still need repair never re-keys already-current checkpoints.
func migratePlaybackProgressHeaderKeys(tx *sql.Tx, extraSnapshots ...model.Channel) error {
	recorded, err := checkpointIdentityMigrationRecordedTx(tx)
	if err != nil || recorded {
		return err
	}
	// A blocked move is recorded in the same transaction as the completion marker: the startup
	// pass may be the only place that derives this ownership, and a later v1 merge must be able
	// to relocate the surviving legacy row even when the catalogue evidence has disappeared.
	if err := migratePlaybackProgressHeaderKeysFor(tx, progressMigrationOptions{
		extraSnapshots:      extraSnapshots,
		recordBlockedOwners: true,
	}); err != nil {
		return err
	}
	return recordCheckpointIdentityMigrationTx(tx)
}

// migratePlaybackProgressHeaderKeysFor is migratePlaybackProgressHeaderKeys over one catalogue.
func migratePlaybackProgressHeaderKeysFor(tx *sql.Tx, opts progressMigrationOptions) error {
	nomination := newProgressOwnerScan()
	for _, ch := range opts.extraSnapshots {
		nomination.noteSnapshot(ch)
	}
	if err := scanProgressSnapshotsInTx(tx, nomination.noteSnapshot); err != nil {
		return err
	}

	moves := make(map[string]string, len(nomination.owners))
	for legacyID, newID := range nomination.owners {
		if _, isAmbiguous := nomination.ambiguous[legacyID]; isAmbiguous {
			continue
		}
		// A snapshot that resolves to the old ID under both generations owns a live checkpoint
		// there; moving its row would steal progress the runtime still reads.
		if _, isLive := nomination.liveUnchanged[legacyID]; isLive {
			continue
		}
		if opts.eligible != nil {
			if _, ok := opts.eligible[legacyID]; !ok {
				continue
			}
		}
		moves[legacyID] = newID
	}
	blocked, err := applyPlaybackProgressMoves(tx, moves)
	if err != nil {
		return err
	}
	if !opts.recordBlockedOwners || len(blocked) == 0 {
		return nil
	}
	owners, err := loadBlockedLegacyProgressOwnersTx(tx)
	if err != nil {
		return err
	}
	if owners == nil {
		owners = make(map[string]string, len(blocked))
	}
	changed := false
	for id, owner := range blocked {
		if _, exists := owners[id]; exists {
			continue
		}
		owners[id] = owner
		changed = true
	}
	if !changed {
		return nil
	}
	return saveBlockedLegacyProgressOwnersTx(tx, owners)
}

type progressRowValue struct {
	kind      string
	position  any
	duration  any
	updatedAt int64
}

// applyPlaybackProgressMoves re-keys the network checkpoints named by moves in one pass. Every
// involved row is read before the first write, so moves that chain through each other (A -> B
// while B -> C) cannot overwrite B's row before B moves on. A destination holding a non-network
// checkpoint (a local row) blocks its move: both rows are preserved untouched.
//
// The returned map names every known move whose source really is a network checkpoint but that
// stayed blocked (old ID -> canonical ID). Callers that may retry the same move later (a restore
// import) persist it as retained legacy ownership; the one-time Open migration ignores it.
func applyPlaybackProgressMoves(tx *sql.Tx, moves map[string]string) (map[string]string, error) {
	if len(moves) == 0 {
		return nil, nil
	}
	involved := make(map[string]struct{}, len(moves)*2)
	for oldID, newID := range moves {
		involved[oldID] = struct{}{}
		involved[newID] = struct{}{}
	}
	rows, err := readPlaybackProgressRowsTx(tx, involved)
	if err != nil {
		return nil, err
	}

	// A move is executable only when its source row is a network checkpoint and its destination
	// is free, will itself move out, or holds a network row a newer checkpoint may merge into.
	moving := make(map[string]bool, len(moves))
	for oldID := range moves {
		row, ok := rows[oldID]
		moving[oldID] = ok && row.kind == "network"
	}
	for changed := true; changed; {
		changed = false
		for oldID, newID := range moves {
			if !moving[oldID] {
				continue
			}
			occupant, occupied := rows[newID]
			if _, plannedSource := moves[newID]; plannedSource {
				// The occupant's own move empties the destination before this row arrives. When
				// that move is blocked, the occupant stays a distinct checkpoint, so collapsing
				// another row into it would merge two records that must both survive.
				if occupied && !moving[newID] {
					moving[oldID] = false
					changed = true
				}
				continue
			}
			if occupied && occupant.kind != "network" {
				moving[oldID] = false
				changed = true
			}
		}
	}

	blocked := make(map[string]string)
	for oldID, newID := range moves {
		if moving[oldID] {
			continue
		}
		row, ok := rows[oldID]
		if !ok || row.kind != "network" {
			continue
		}
		blocked[oldID] = newID
	}

	oldIDs := make([]string, 0, len(moves))
	for oldID := range moves {
		if moving[oldID] {
			oldIDs = append(oldIDs, oldID)
		}
	}
	slices.Sort(oldIDs)
	if len(oldIDs) == 0 {
		return blocked, nil
	}

	// Build the final row for every destination. Occupants that stay put are seeded first; a
	// strictly newer checkpoint then overwrites their position, keeping the occupant's kind.
	destinations := make(map[string]progressRowValue, len(oldIDs))
	for _, oldID := range oldIDs {
		newID := moves[oldID]
		source := rows[oldID]
		merged, exists := destinations[newID]
		if !exists {
			if occupant, occupied := rows[newID]; occupied && !moving[newID] {
				merged = occupant
			} else {
				destinations[newID] = source
				continue
			}
		}
		if source.updatedAt > merged.updatedAt {
			merged.position = source.position
			merged.duration = source.duration
			merged.updatedAt = source.updatedAt
		}
		destinations[newID] = merged
	}

	for _, oldID := range oldIDs {
		if _, err := tx.Exec(`DELETE FROM playback_progress WHERE id = ?`, oldID); err != nil {
			return nil, fmt.Errorf("drop stale playback progress %q: %w", oldID, err)
		}
	}
	destIDs := make([]string, 0, len(destinations))
	for newID := range destinations {
		destIDs = append(destIDs, newID)
	}
	slices.Sort(destIDs)
	for _, newID := range destIDs {
		row := destinations[newID]
		if _, err := tx.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET
				kind=excluded.kind,
				position_sec=excluded.position_sec,
				duration_sec=excluded.duration_sec,
				updated_at=excluded.updated_at`,
			newID, row.kind, row.position, row.duration, row.updatedAt,
		); err != nil {
			return nil, fmt.Errorf("re-key playback progress %q: %w", newID, err)
		}
	}
	return blocked, nil
}

// readPlaybackProgressRowsTx snapshots the rows named by ids before any of them is written, so
// a restore can decide every outcome against the pre-restore state instead of rows an earlier
// statement of the same restore already changed.
func readPlaybackProgressRowsTx(tx *sql.Tx, ids map[string]struct{}) (map[string]progressRowValue, error) {
	rows := make(map[string]progressRowValue, len(ids))
	for id := range ids {
		var row progressRowValue
		err := tx.QueryRow(
			`SELECT kind, position_sec, duration_sec, updated_at FROM playback_progress WHERE id = ?`, id,
		).Scan(&row.kind, &row.position, &row.duration, &row.updatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read playback progress %q: %w", id, err)
		}
		rows[id] = row
	}
	return rows, nil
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
	clearInvalidAggregateRemoteURL(cfg)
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
	return s.updateConfigMetadata(cfg, nil, false)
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
	return s.updateConfigMetadata(cfg, origin, false)
}

// UpdateConfigMetadataCheckedRev is UpdateConfigMetadataChecked plus an atomic revision CAS:
// the UPDATE only matches while the row still holds origin.Rev, including a migrated row that
// still carries rev 0. A background write that committed a full row (a channel refresh, an
// archive) after the caller read the row advanced the revision without touching any editable
// column, so the column checks alone would let the stale write revert metadata the background
// commit's row does not carry; checking the revision in the same UPDATE makes that write match
// no row and return ErrConfigConflict. Callers that fold background state into a row they read
// themselves (the Stalker session write) use this. The Edit Config save deliberately does not:
// its user-owned form must survive a channel-only auto-refresh that bumped the revision.
func (s *Store) UpdateConfigMetadataCheckedRev(cfg, origin *model.Config) (int64, error) {
	if origin == nil {
		return 0, errors.New("nil origin config")
	}
	if cfg == nil || strings.TrimSpace(cfg.ID) == "" || origin.ID != cfg.ID {
		return 0, errors.New("invalid config")
	}
	return s.updateConfigMetadata(cfg, origin, true)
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

func (s *Store) updateConfigMetadata(cfg, origin *model.Config, checkRev bool) (int64, error) {
	if cfg == nil || strings.TrimSpace(cfg.ID) == "" {
		return 0, errors.New("invalid config")
	}
	headersJSON := mustMarshalJSON(cfg.Headers, "{}")
	metaJSON := mustMarshalJSON(cfg.MetaData, "{}")
	mergeIDsJSON := mustMarshalJSON(cfg.MergeSourceIDs, "[]")
	now := time.Now()
	var newRev int64
	// Keep the proxy and metadata checks in the same transaction as the update.
	if err := s.withSensitiveTx(func(tx *sql.Tx) error {
		if err := clearMissingConfigProxyTx(tx, cfg); err != nil {
			return err
		}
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
				return err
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
			if checkRev {
				q += `
	AND rev = ?`
				args = append(args, origin.Rev)
			}
		}
		q += `
RETURNING rev;
`
		err := tx.QueryRow(q, args...).Scan(&newRev)
		if errors.Is(err, sql.ErrNoRows) {
			if origin != nil {
				return ErrConfigConflict
			}
			return fmt.Errorf("配置不存在：%s", cfg.ID)
		}
		if err != nil {
			return fmt.Errorf("update config metadata %s: %w", cfg.ID, err)
		}
		return bumpConfigRevSeqTx(tx, newRev)
	}); err != nil {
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
	var nextRev int64
	var archive bool
	if err := s.withSensitiveTx(func(tx *sql.Tx) error {
		if err := verifyExpectedDepsTx(tx, expectedDeps); err != nil {
			return err
		}
		if err := clearMissingConfigProxyTx(tx, cfg); err != nil {
			return err
		}
		if expectedRev == math.MaxInt64 {
			return errors.New("config revision exhausted")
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
		err := tx.QueryRow(q,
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
			return ErrConfigConflict
		}
		if err != nil {
			return fmt.Errorf("save prepared config %s: %w", cfg.ID, err)
		}
		return bumpConfigRevSeqTx(tx, nextRev)
	}); err != nil {
		return 0, err
	}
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
	var inserted bool
	if err := s.withSensitiveTx(func(tx *sql.Tx) error {
		if err := verifyExpectedDepsTx(tx, expectedDeps); err != nil {
			return err
		}
		if err := assignPreparedConfigSeqTx(tx, p); err != nil {
			return err
		}
		var err error
		inserted, err = execSaveConfig(tx, p, false, false)
		return err
	}); err != nil {
		return err
	}
	if p.Config.Archive || inserted {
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

const configFullSelect = `
SELECT
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	channels_json, category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, COALESCE(lp.last_play_json,''), category_map_json, selected, rev, created_at, updated_at
FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id`

const configMetadataSelect = `
SELECT
	id, title, config_type, remote_url, username, password, epg_url,
	url_tvgs_json, catchup, catchup_source, headers_json, meta_data_json, extra_info,
	category_list_json, ban_category_list_json, selected_category,
	channel_count, seq, refresh_interval, auto_refresh, auto_refresh_preview,
	no_preview, hide_delay, archive, invalid, exp_date, merge_source_ids_json,
	proxy_id, COALESCE(lp.last_play_json,''), category_map_json, selected, rev, created_at, updated_at
FROM configs LEFT JOIN config_last_play lp ON lp.config_id=configs.id`

// ListConfigs returns all configs ordered by seq ASC, created_at ASC.
func (s *Store) ListConfigs() ([]*model.Config, error) {
	rows, err := s.db.Query(configFullSelect + ` WHERE TRIM(id) <> '' ORDER BY seq ASC, created_at ASC;`)
	if err != nil {
		return nil, fmt.Errorf("list configs: %w", err)
	}
	defer rows.Close()

	var out []*model.Config
	for rows.Next() {
		cfg, err := scanConfigRow(rows, true, nil)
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
	rows, err := s.db.Query(configMetadataSelect + ` WHERE TRIM(id) <> '' ORDER BY seq ASC, created_at ASC;`)
	if err != nil {
		return nil, fmt.Errorf("list config summaries: %w", err)
	}
	defer rows.Close()

	out := make([]*model.Config, 0)
	for rows.Next() {
		cfg, err := scanConfigRow(rows, false, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, cfg)
	}
	return out, rows.Err()
}

// GetConfig loads one config by ID.
func (s *Store) GetConfig(id string) (*model.Config, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is closed")
	}
	return scanConfigRow(s.db.QueryRow(configFullSelect+` WHERE configs.id = ?;`, id), true, nil)
}

// GetConfigMetadata loads one config's metadata by ID without selecting or unmarshaling
// channels_json. Channels is left nil, while ChannelCount, CategoryList, BanCategoryList,
// Headers, MetaData, LastPlay, CategoryMap, Selected, Rev and all other metadata match
// GetConfig, avoiding multi-megabyte channel JSON reads on UI-thread session checks.
func (s *Store) GetConfigMetadata(id string) (*model.Config, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is closed")
	}
	return scanConfigRow(s.db.QueryRow(configMetadataSelect+` WHERE configs.id = ?;`, id), false, nil)
}

// DeleteConfig removes a config by ID.
func (s *Store) DeleteConfig(id string) error {
	return s.withSensitiveTx(func(tx *sql.Tx) error {
		_, err := deleteConfigTx(tx, id)
		return err
	})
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
	var activeID string
	err := s.withSensitiveTx(func(tx *sql.Tx) error {
		deletedSelected := false
		for _, id := range ids {
			selected, err := deleteConfigTx(tx, id)
			if err != nil {
				return err
			}
			deletedSelected = deletedSelected || selected
		}
		var err error
		activeID, err = reconcileSelectionTx(tx, deletedSelected)
		return err
	})
	return activeID, err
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
	var activeID string
	var newRev int64
	err := s.withSensitiveTx(func(tx *sql.Tx) error {
		var wasSelected int
		_ = tx.QueryRow(`SELECT selected FROM configs WHERE id = ?`, id).Scan(&wasSelected)
		err := tx.QueryRow(
			`UPDATE configs SET archive = ?, selected = CASE WHEN ? != 0 THEN 0 ELSE selected END, updated_at = ?, rev = rev + 1 WHERE id = ? RETURNING rev`,
			boolToInt(archive), boolToInt(archive), time.Now().Unix(), id,
		).Scan(&newRev)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("配置不存在：%s", id)
		}
		if err != nil {
			return err
		}
		if err := bumpConfigRevSeqTx(tx, newRev); err != nil {
			return err
		}
		activeID, err = reconcileSelectionTx(tx, archive && wasSelected != 0)
		return err
	})
	if err != nil {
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
	if err := s.withSensitiveTx(func(tx *sql.Tx) error {
		if err := verifyExpectedDepsTx(tx, expectedDeps); err != nil {
			return err
		}
		if err := assignPreparedConfigSeqTx(tx, p); err != nil {
			return err
		}
		if err := clearOtherConfigSelectionsTx(tx, p.Config.ID); err != nil {
			return err
		}
		_, err := execSaveConfig(tx, p, true, true)
		return err
	}); err != nil {
		return err
	}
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
	return s.withSensitiveTx(func(tx *sql.Tx) error {
		if strings.TrimSpace(id) == "" {
			_, err := tx.Exec(`UPDATE configs SET selected = 0 WHERE selected != 0`)
			return err
		}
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
		return setConfigSelectionTx(tx, id)
	})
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

	deleted := 0
	err := s.withSensitiveTx(func(tx *sql.Tx) error {
		const deleteFavoritesChunkSize = 500
		args := make([]any, 0, min(len(uniq), deleteFavoritesChunkSize))
		var queryBuf strings.Builder
		for start := 0; start < len(uniq); start += deleteFavoritesChunkSize {
			chunk := uniq[start:min(start+deleteFavoritesChunkSize, len(uniq))]
			queryBuf.Reset()
			queryBuf.WriteString(`DELETE FROM favorites WHERE key IN (`)
			args = args[:0]
			for i, k := range chunk {
				if i > 0 {
					queryBuf.WriteByte(',')
				}
				queryBuf.WriteByte('?')
				args = append(args, k)
			}
			queryBuf.WriteByte(')')
			res, err := tx.Exec(queryBuf.String(), args...)
			if err != nil {
				return fmt.Errorf("delete favorites: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			deleted += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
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
				if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, entryID); err != nil {
					return false, err
				}
				return false, s.finishSensitiveWrite(tx.Commit())
			}
		}
	}

	// Both candidate keys are indexed. Verify each candidate row's stored channel
	// snapshot actually recomputes to key before deleting it: an unmigrated legacy
	// row (e.g. written by an older v4 build with "X-Token=" under the plain
	// channel's key) belongs to a different channel and must never be deleted here.
	if rawKey == "" {
		rawKey = key
	}
	candRows, err := tx.Query(`SELECT key, channel_json FROM favorites WHERE key IN (?, ?)`, key, rawKey)
	if err != nil {
		return false, err
	}
	var verifiedDelete []string
	mismatchedAtKey := false
	for candRows.Next() {
		var rowKey, chJSON string
		if err := candRows.Scan(&rowKey, &chJSON); err != nil {
			_ = candRows.Close()
			return false, err
		}
		var stored model.Channel
		if err := json.Unmarshal([]byte(chJSON), &stored); err == nil && stored != nil {
			if stored.RecomputeKey() == key {
				verifiedDelete = append(verifiedDelete, rowKey)
			} else if rowKey == key {
				mismatchedAtKey = true
			}
		} else if rowKey == key {
			mismatchedAtKey = true
		}
	}
	if err := candRows.Err(); err != nil {
		_ = candRows.Close()
		return false, err
	}
	if err := candRows.Close(); err != nil {
		return false, err
	}
	if len(verifiedDelete) > 0 {
		for _, dk := range verifiedDelete {
			if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, dk); err != nil {
				return false, err
			}
		}
		return false, s.finishSensitiveWrite(tx.Commit())
	}

	if mismatchedAtKey {
		// An unmigrated row for a different channel occupies our canonical key;
		// relocate it to its own canonical key so it is preserved and key is freed.
		canonical, err := migrateFavoriteKeys(tx)
		if err != nil {
			return false, err
		}
		if !canonical {
			if err := setSchemaVersion(tx, legacyFavoritesPendingSchemaVersion); err != nil {
				return false, err
			}
		}
	}

	var matchKeys []string
	// Another handle can restore legacy keys at any time. The version marker
	// and favorite rows are read from the same transaction.
	version, err := schemaVersion(tx)
	if err != nil {
		return false, err
	}
	if version != storeSchemaVersion || mismatchedAtKey {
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

	insertKey := key
	if mismatchedAtKey {
		// If a collision or corrupt row kept key occupied even after migration,
		// store the new favorite under a collision-free fallback key and mark
		// legacy favorites pending so subsequent toggles still find it.
		var occupied int
		err := tx.QueryRow(`SELECT 1 FROM favorites WHERE key = ?`, insertKey).Scan(&occupied)
		if err == nil {
			insertKey = key + "#fallback-" + NewID("")
			cp[model.KeyEntryID] = insertKey
			if version > legacyFavoritesPendingSchemaVersion {
				if err := setSchemaVersion(tx, legacyFavoritesPendingSchemaVersion); err != nil {
					return false, err
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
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
		insertKey, string(data), seq, time.Now().Unix(),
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

	return s.withSensitiveTx(func(tx *sql.Tx) error {
		if oldKey != "" && oldKey != newKey {
			if _, err := tx.Exec(`DELETE FROM favorites WHERE key = ?`, oldKey); err != nil {
				return err
			}
		}
		_, err := tx.Exec(
			`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET channel_json=excluded.channel_json, seq=excluded.seq, created_at=excluded.created_at`,
			newKey, string(data), fav.Seq, created,
		)
		return err
	})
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

// MergeOrUpdateFavoriteChecked updates or renames a favorite in ONE transaction, checking both
// ends of a rename. The source row must still match expected (channel fields, Seq, and non-zero
// CreatedAt). When the new identity belongs to a different existing favorite, that destination
// must still match destExpected, the snapshot the editor saw when it opened: a backup restore or
// another edit that changed it after the form opened therefore returns ErrFavoriteConflict instead
// of being clobbered. A destination that did not exist when the editor opened (destExpected nil)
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
	if _, expKey := canonicalFavoriteChannel(expected.Channel); expKey == "" {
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
	if !favoriteRowMatchesSnapshot(chJSON, storedSeq, storedCreated, &expected) {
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

const searchHistorySettingKey = "global_search_history_v1"

// SearchHistory reads device-local search history, migrating older UI state on demand.
func (s *Store) SearchHistory() (string, error) {
	raw, found, err := s.GetSetting(searchHistorySettingKey)
	if found || err != nil {
		return raw, err
	}
	migrated, err := migrateSearchHistory(s.db)
	if err != nil {
		return "", err
	}
	if migrated {
		s.tightenSidecarPermissions()
	}
	raw, _, err = s.GetSetting(searchHistorySettingKey)
	return raw, err
}

// migrateSearchHistory preserves any newer local value, including an explicit
// clear, and can run inside a restore before its settings rows are replaced.
func migrateSearchHistory(db sqlExecer) (bool, error) {
	var raw string
	err := db.QueryRow(`SELECT v FROM kv_settings WHERE k = ?
		AND NOT EXISTS (SELECT 1 FROM kv_settings WHERE k = ?)`, uiStateSettingKey, searchHistorySettingKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var legacy struct {
		SearchHistory string `json:"searchHistory"`
	}
	if json.Unmarshal([]byte(raw), &legacy) != nil || legacy.SearchHistory == "" {
		return false, nil
	}
	_, err = db.Exec(`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO NOTHING`,
		searchHistorySettingKey, legacy.SearchHistory)
	return err == nil, err
}

// SetSearchHistory writes local history without advancing the UI settings revision.
func (s *Store) SetSearchHistory(raw string) error {
	return s.SaveDeviceLocalSetting(searchHistorySettingKey, raw)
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

// SettingsVersion returns the current monotonic settings revision. The revision is persisted
// in kv_settings and read, compared and incremented inside the same SQLite transaction as
// every settings mutation, so it is shared by every Store handle on the same database. It is
// incremented whenever persisted settings change, including when DeleteUserProxy clears a
// deleted global proxy or ImportBackup restores kv_settings, so callers can pass the observed
// version to SaveUIStateIfCurrent to reject stale pre-deletion snapshots.
//
// The value is served from a cached atomic: this method runs on every UI drag frame, and every
// mutation path mirrors its committed revision into the cache (shared by all handles that
// opened the same database file in this process). A caller that needs the authoritative
// revision under concurrent processes goes through SaveUIStateIfCurrent, whose transaction
// reads the persisted value and refreshes the cache.
func (s *Store) SettingsVersion() uint64 {
	if s == nil || s.db == nil || s.settingsVersion == nil {
		return 0
	}
	return s.settingsVersion.Load()
}

// readUIStateRevision reads the persisted settings revision inside the caller's connection or
// transaction. A missing row is revision zero (a store that never changed its settings).
func readUIStateRevision(q interface {
	QueryRow(query string, args ...any) *sql.Row
}) (uint64, error) {
	var raw string
	err := q.QueryRow(`SELECT v FROM kv_settings WHERE k = ?`, uiStateRevKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	rev, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid settings revision: %w", err)
	}
	return rev, nil
}

// writeUIStateRevision stores rev inside the caller's transaction.
func writeUIStateRevision(ex sqlExecer, rev uint64) error {
	if _, err := ex.Exec(
		`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		uiStateRevKey, strconv.FormatUint(rev, 10),
	); err != nil {
		return fmt.Errorf("persist settings revision: %w", err)
	}
	return nil
}

// bumpUIStateRevisionTx reads and increments the persisted revision inside the caller's
// transaction, returning the new value.
func bumpUIStateRevisionTx(ex sqlExecer) (uint64, error) {
	rev, err := readUIStateRevision(ex)
	if err != nil {
		return 0, err
	}
	if rev == ^uint64(0) {
		return 0, errors.New("settings revision exhausted")
	}
	next := rev + 1
	if err := writeUIStateRevision(ex, next); err != nil {
		return 0, err
	}
	return next, nil
}

// recordSettingsVersion mirrors a committed revision into the cached counter. Publication is an
// atomic max, never a plain store: two handles committing concurrently can reach this method in
// the opposite order of their commits, and an older revision must not overwrite a newer one the
// other handle already published.
func (s *Store) recordSettingsVersion(rev uint64) {
	if s == nil || s.settingsVersion == nil {
		return
	}
	v := s.settingsVersion
	for cur := v.Load(); rev > cur; cur = v.Load() {
		if v.CompareAndSwap(cur, rev) {
			return
		}
	}
}

func (s *Store) cachedSettingsVersion() uint64 {
	if s == nil || s.settingsVersion == nil {
		return 0
	}
	return s.settingsVersion.Load()
}

// sanitizeProxyInUIStateTx uses the transaction's catalogue to decide whether
// the selected proxy has a named row. A named row supplies its own address,
// while a missing row requires clearing the selection and any cached fallback.
func sanitizeProxyInUIStateTx(tx *sql.Tx, raw string) (string, error) {
	selectedID, ok := effectiveSelectedProxyID(raw)
	if !ok || selectedID == "" || selectedID == directProxyChoice {
		return raw, nil
	}
	var one int
	err := tx.QueryRow(`SELECT 1 FROM user_proxies WHERE id = ?`, selectedID).Scan(&one)
	switch {
	case err == nil:
		cleaned, _, err := clearSelectedProxyAddr(raw, selectedID)
		return cleaned, err
	case errors.Is(err, sql.ErrNoRows):
		cleaned, _, err := clearDeletedGlobalProxyJSON(raw)
		return cleaned, err
	default:
		return "", err
	}
}

// SaveUIStateIfCurrent writes val to ui_state_v1 only if the persisted settings revision still
// equals expectedVersion. The comparison and the increment happen inside the same transaction
// as the write, so a concurrent proxy deletion, backup restore, or newer settings write from
// any Store handle advances the revision and makes this call leave kv_settings untouched,
// returning (currentVersion, ErrSettingsConflict). A snapshot that passes the revision check but
// still names a global proxy absent from user_proxies (another handle deleted it before this
// call read the revision) is written with selectProxyID, useCustomProxy and customProxyAddr
// cleared. For a named proxy that still exists, only the cached address is cleared.
func (s *Store) SaveUIStateIfCurrent(expectedVersion uint64, val string) (uint64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("store is closed")
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return s.cachedSettingsVersion(), err
	}
	defer tx.Rollback()
	current, err := readUIStateRevision(tx)
	if err != nil {
		return s.cachedSettingsVersion(), err
	}
	if current != expectedVersion {
		// The transaction just read the authoritative revision, so refresh the cached value
		// before reporting the conflict: the cache may be one commit behind after a mutation
		// by a handle in another process.
		s.recordSettingsVersion(current)
		return current, ErrSettingsConflict
	}
	persisted, err := sanitizeProxyInUIStateTx(tx, val)
	if err != nil {
		return current, err
	}
	if _, err := tx.Exec(
		`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		uiStateSettingKey, persisted,
	); err != nil {
		return current, err
	}
	if current == ^uint64(0) {
		return current, errors.New("settings revision exhausted")
	}
	next := current + 1
	if err := writeUIStateRevision(tx, next); err != nil {
		return current, err
	}
	if err := tx.Commit(); err != nil {
		return s.cachedSettingsVersion(), err
	}
	s.recordSettingsVersion(next)
	s.tightenSidecarPermissions()
	return next, nil
}

// SetSetting writes a key to kv_settings. Every write advances the persisted settings revision
// in the same transaction. For ui_state_v1, it is also serialized with DeleteUserProxyWithRevs
// and reconciles the selected proxy and its cached address with the current catalogue.
func (s *Store) SetSetting(key, val string) error {
	if isReservedSettingKey(key) {
		return fmt.Errorf("cannot set reserved settings key %q", key)
	}
	if key == uiStateSettingKey {
		s.settingsMu.Lock()
		defer s.settingsMu.Unlock()
	}
	return s.withSettingsRevisionTx(func(tx *sql.Tx) error {
		persisted := val
		if key == uiStateSettingKey {
			var err error
			persisted, err = sanitizeProxyInUIStateTx(tx, val)
			if err != nil {
				return err
			}
		}
		_, err := tx.Exec(
			`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
			key, persisted,
		)
		return err
	})
}

// SaveDeviceLocalSetting writes a device-local key that must never enter a backup payload.
// It deliberately does not advance the UI settings revision: the value is not part of
// ui_state_v1 and no persisted-settings compare-and-swap depends on it. The write shares
// settingsMu with ImportBackup, so a Replace restore can never delete the table between a
// local write and its commit, and ImportBackup preserves the value inside its transaction.
func (s *Store) SaveDeviceLocalSetting(key, val string) error {
	if s == nil || s.db == nil {
		return errors.New("store is closed")
	}
	if isReservedSettingKey(key) || isBackupSettingKey(key) {
		return fmt.Errorf("cannot store backup setting as device-local: %q", key)
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	return s.withSensitiveTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(
			`INSERT INTO kv_settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
			key, val,
		)
		return err
	})
}

// DeleteSetting removes one key from kv_settings without touching other persisted keys. The
// delete and the settings revision bump share one transaction.
func (s *Store) DeleteSetting(key string) error {
	if isReservedSettingKey(key) {
		return fmt.Errorf("cannot delete reserved settings key %q", key)
	}
	if key == uiStateSettingKey {
		s.settingsMu.Lock()
		defer s.settingsMu.Unlock()
	}
	return s.deleteSettings(key)
}

// ResetUIPreferences clears app preferences and shortcut overrides together.
func (s *Store) ResetUIPreferences() error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	return s.deleteSettings(uiStateSettingKey, shortcutsSettingKey)
}

func (s *Store) deleteSettings(keys ...string) error {
	return s.withSettingsRevisionTx(func(tx *sql.Tx) error {
		if slices.Contains(keys, uiStateSettingKey) {
			if _, err := migrateSearchHistory(tx); err != nil {
				return err
			}
		}
		for _, key := range keys {
			if _, err := tx.Exec(`DELETE FROM kv_settings WHERE k = ?`, key); err != nil {
				return err
			}
		}
		return nil
	})
}

// clearPortableSettings preserves the bookkeeping and device-local rows across
// both a settings reset and a backup Replace.
func clearPortableSettings(tx *sql.Tx) error {
	_, err := tx.Exec(`DELETE FROM kv_settings WHERE k NOT IN (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		configRevSeqKey, headerKeyMigrationVersionKey, uiStateRevKey,
		checkpointIdentityMigrationKey, blockedLegacyProgressOwnersKey,
		WebDAVLocalSettingKey, searchHistorySettingKey, browser.UASettingKey,
		browser.HistoryPausedSettingKey, SplitPresetsSettingKey, lastUpdateCheckSettingKey,
	)
	return err
}

// ResetSettings clears portable settings while preserving device-local state
// and the bookkeeping used by config, settings and playback migrations.
func (s *Store) ResetSettings() error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	return s.withSettingsRevisionTx(func(tx *sql.Tx) error {
		if _, err := migrateSearchHistory(tx); err != nil {
			return err
		}
		return clearPortableSettings(tx)
	})
}

type rowScanner interface {
	Scan(dest ...any) error
}

// scanConfigRow decodes one config row, optionally including channels_json.
// When includeChannels is true and rawForBackup is nil, channels_json is scanned as a byte slice
// and decoded with json.UnmarshalNoCopy so decoded strings view the driver-owned slice directly.
// When includeChannels is false, Channels stays nil and no channel JSON is read or unmarshaled.
// When rawForBackup is non-nil, damaged metadata columns surface errors instead of being skipped.
func scanConfigRow(r rowScanner, includeChannels bool, rawForBackup *[]byte) (*model.Config, error) {
	var cfg model.Config
	var cfgType string
	var urlTvgsJSON, headersJSON, metaJSON, catsJSON, banCatsJSON, mergeIDsJSON string
	var lastPlayJSON, catMapJSON string
	var channelsRaw []byte
	var autoRefresh, autoRefreshPreview, noPreview, hideDelay, archive, invalid, selected int
	var createdUnix, updatedUnix int64

	var err error
	if includeChannels {
		err = r.Scan(
			&cfg.ID, &cfg.Title, &cfgType, &cfg.RemoteURL, &cfg.Username, &cfg.Password, &cfg.EPGURL,
			&urlTvgsJSON, &cfg.Catchup, &cfg.CatchupSource, &headersJSON, &metaJSON, &cfg.ExtraInfo,
			&channelsRaw, &catsJSON, &banCatsJSON, &cfg.SelectedCategory,
			&cfg.ChannelCount, &cfg.Seq, &cfg.RefreshInterval, &autoRefresh, &autoRefreshPreview,
			&noPreview, &hideDelay, &archive, &invalid, &cfg.ExpDate, &mergeIDsJSON,
			&cfg.ProxyID, &lastPlayJSON, &catMapJSON, &selected, &cfg.Rev, &createdUnix, &updatedUnix,
		)
	} else {
		err = r.Scan(
			&cfg.ID, &cfg.Title, &cfgType, &cfg.RemoteURL, &cfg.Username, &cfg.Password, &cfg.EPGURL,
			&urlTvgsJSON, &cfg.Catchup, &cfg.CatchupSource, &headersJSON, &metaJSON, &cfg.ExtraInfo,
			&catsJSON, &banCatsJSON, &cfg.SelectedCategory,
			&cfg.ChannelCount, &cfg.Seq, &cfg.RefreshInterval, &autoRefresh, &autoRefreshPreview,
			&noPreview, &hideDelay, &archive, &invalid, &cfg.ExpDate, &mergeIDsJSON,
			&cfg.ProxyID, &lastPlayJSON, &catMapJSON, &selected, &cfg.Rev, &createdUnix, &updatedUnix,
		)
	}
	if err != nil {
		return nil, err
	}
	cfg.Type = model.ConfigType(cfgType)
	forBackup := rawForBackup != nil
	if forBackup {
		*rawForBackup = channelsRaw
	} else if includeChannels && len(bytes.TrimSpace(channelsRaw)) != 0 {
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
