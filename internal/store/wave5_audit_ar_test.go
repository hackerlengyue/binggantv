package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"binggantv/internal/model"
)

// TestWave5AuditARV1MergeRestoreRekeysPreexistingOrphanRow covers Pre-Review Audit AR finding
// P3-1 as refined by Codex Review #7 finding 1. A v1 merge restore that brings both a channel
// and its legacy checkpoint must still leave the checkpoint readable under the runtime identity.
// The preexisting unclaimed row at the legacy address is preserved: it may be the live
// checkpoint of a headerless route, and Review #7 forbids deleting a destination row unless its
// legacy ownership by the incoming checkpoint is established.
func TestWave5AuditARV1MergeRestoreRekeysPreexistingOrphanRow(t *testing.T) {
	const rawURL = "https://audit-ar.example/live.m3u8"
	ch := model.Channel{
		model.KeyName:       "Audit AR",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	legacyID, currentID := networkProgressIDFixtures(t, ch)

	dbPath := filepath.Join(t.TempDir(), "orphan-merge.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the orphan a startup migration leaves behind when no destination channel names
	// the checkpoint: seed the legacy row, clear both migration markers, and reopen so the
	// real startup migration runs and cannot find an owner.
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, 'network', 7, 100, 500)`,
		legacyID,
	); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`DELETE FROM kv_settings WHERE k IN (?, ?)`,
		headerKeyMigrationVersionKey, checkpointIdentityMigrationKey,
	); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`PRAGMA user_version = 4`); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, ok, err := st.GetPlaybackProgress(legacyID); err != nil || !ok {
		t.Fatalf("orphan legacy row did not survive startup migration: ok=%v err=%v", ok, err)
	}
	if _, ok, err := st.GetPlaybackProgress(currentID); err != nil || ok {
		t.Fatalf("orphan unexpectedly present at current ID: ok=%v err=%v", ok, err)
	}

	raw, err := json.Marshal(BackupPayload{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        "cfg-audit-ar",
			Title:     "Audit AR",
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  []model.Channel{ch},
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:   []model.Favorite{},
		UserProxies: []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{{
			ID: legacyID, Kind: "network", PositionSec: 42.5, DurationSec: 100,
			UpdatedAt: time.Unix(2000, 0),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge restore = %v", err)
	}
	// The restored checkpoint is readable under the runtime identity, and the preexisting
	// destination row at the legacy address is preserved as its own checkpoint.
	progress, ok, err := st.GetPlaybackProgress(currentID)
	if err != nil || !ok || progress.PositionSec != 42.5 {
		t.Fatalf("restored checkpoint at %q = %+v, ok=%v, err=%v; want position 42.5", currentID, progress, ok, err)
	}
	orphan, ok, err := st.GetPlaybackProgress(legacyID)
	if err != nil || !ok || orphan.PositionSec != 7 {
		t.Fatalf("preexisting destination row at %q = %+v, ok=%v, err=%v; want it preserved at position 7",
			legacyID, orphan, ok, err)
	}
}

// TestWave5AuditARV1MergeRestoreKeepsNewerPreexistingOrphanRow covers the other half of the
// Review #7 finding 1 contract: an incoming pre-v2 checkpoint older than the destination row at
// the same legacy address is not discarded. It is written at its canonical ID (where it has no
// owner yet), while the newer destination row stays untouched at the legacy address.
func TestWave5AuditARV1MergeRestoreKeepsNewerPreexistingOrphanRow(t *testing.T) {
	const rawURL = "https://audit-ar-newer.example/live.m3u8"
	ch := model.Channel{
		model.KeyName:       "Audit AR Newer",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	legacyID, currentID := networkProgressIDFixtures(t, ch)

	dbPath := filepath.Join(t.TempDir(), "orphan-newer.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, 'network', 7, 100, 3000)`,
		legacyID,
	); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	raw, err := json.Marshal(BackupPayload{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        "cfg-audit-ar-newer",
			Title:     "Audit AR Newer",
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  []model.Channel{ch},
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:   []model.Favorite{},
		UserProxies: []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{{
			ID: legacyID, Kind: "network", PositionSec: 42.5, DurationSec: 100,
			UpdatedAt: time.Unix(2000, 0),
		}},
	})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		_ = st.Close()
		t.Fatalf("merge restore = %v", err)
	}
	progress, ok, err := st.GetPlaybackProgress(legacyID)
	if err != nil || !ok || progress.PositionSec != 7 {
		_ = st.Close()
		t.Fatalf("older backup checkpoint replaced the newer destination row: %+v, ok=%v, err=%v", progress, ok, err)
	}
	restored, ok, err := st.GetPlaybackProgress(currentID)
	if err != nil || !ok || restored.PositionSec != 42.5 {
		_ = st.Close()
		t.Fatalf("older backup checkpoint was discarded instead of landing at %q: %+v, ok=%v, err=%v",
			currentID, restored, ok, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// The recorded migration marker must keep both rows exactly as the merge left them.
	st, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	progress, ok, err = st.GetPlaybackProgress(legacyID)
	if err != nil || !ok || progress.PositionSec != 7 {
		t.Fatalf("reopen changed the untouched destination row: %+v, ok=%v, err=%v", progress, ok, err)
	}
	restored, ok, err = st.GetPlaybackProgress(currentID)
	if err != nil || !ok || restored.PositionSec != 42.5 {
		t.Fatalf("reopen re-keyed the untouched destination row: %+v, ok=%v, err=%v", restored, ok, err)
	}
}

// TestWave5AuditARSettingsVersionSymlinkAliasShared covers Pre-Review Audit AR finding P3-2
// bug A: the process-wide SettingsVersion counter is keyed by the resolved database file, so
// two handles opened through different symlink aliases of one database share it.
func TestWave5AuditARSettingsVersionSymlinkAliasShared(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX symlinks")
	}
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	dataDir := filepath.Join(realDir, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(realDir, alias); err != nil {
		t.Fatal(err)
	}
	realPath := filepath.Join(dataDir, "alias.db")
	aliasPath := filepath.Join(alias, "data", "alias.db")

	a, err := Open(realPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(aliasPath)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	if err := a.SetSetting("audit-ar-symlink", "1"); err != nil {
		t.Fatal(err)
	}
	want := a.SettingsVersion()
	if want != 1 {
		t.Fatalf("settings revision after one write = %d, want 1", want)
	}
	if got := b.SettingsVersion(); got != want {
		t.Fatalf("symlink-aliased handle revision = %d, want the shared %d", got, want)
	}
	if err := b.SetSetting("audit-ar-symlink", "2"); err != nil {
		t.Fatal(err)
	}
	if got := a.SettingsVersion(); got != 2 {
		t.Fatalf("real-path handle revision after alias write = %d, want 2", got)
	}
}

// TestWave5AuditARSettingsVersionCacheReleasedOnClose covers Pre-Review Audit AR finding P3-2
// bug B: the shared cache is reference counted, reclaimed when the last handle closes, and a
// reopen re-seeds from the persisted SQLite revision instead of a stale in-memory counter.
func TestWave5AuditARSettingsVersionCacheReleasedOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings-cache-release.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	key := a.settingsKey
	if key == "" {
		_ = a.Close()
		t.Fatal("filesystem store has no shared settings cache key")
	}
	if err := a.SetSetting("audit-ar-release", "1"); err != nil {
		_ = a.Close()
		t.Fatal(err)
	}
	if got := a.SettingsVersion(); got != 1 {
		_ = a.Close()
		t.Fatalf("settings revision after one write = %d, want 1", got)
	}

	b, err := Open(path)
	if err != nil {
		_ = a.Close()
		t.Fatal(err)
	}
	settingsRevisionMu.Lock()
	entry, ok := settingsRevisionCache[key]
	refs := 0
	if ok {
		refs = entry.refs
	}
	settingsRevisionMu.Unlock()
	if !ok || refs != 2 {
		_ = a.Close()
		_ = b.Close()
		t.Fatalf("shared cache entry after two opens = present %v refs %d, want present with 2", ok, refs)
	}
	if err := b.SetSetting("audit-ar-release", "2"); err != nil {
		_ = a.Close()
		_ = b.Close()
		t.Fatal(err)
	}
	if a.SettingsVersion() != 2 || b.SettingsVersion() != 2 {
		_ = a.Close()
		_ = b.Close()
		t.Fatalf("handles diverged after second write: a=%d b=%d, want 2", a.SettingsVersion(), b.SettingsVersion())
	}

	if err := a.Close(); err != nil {
		_ = b.Close()
		t.Fatal(err)
	}
	settingsRevisionMu.Lock()
	entry, ok = settingsRevisionCache[key]
	refs = 0
	if ok {
		refs = entry.refs
	}
	settingsRevisionMu.Unlock()
	if !ok || refs != 1 {
		_ = b.Close()
		t.Fatalf("cache entry after first close = present %v refs %d, want present with 1", ok, refs)
	}
	if got := b.SettingsVersion(); got != 2 {
		_ = b.Close()
		t.Fatalf("surviving handle revision = %d, want 2", got)
	}

	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	settingsRevisionMu.Lock()
	_, ok = settingsRevisionCache[key]
	settingsRevisionMu.Unlock()
	if ok {
		t.Fatal("shared cache entry was not reclaimed when the last handle closed")
	}

	// OpenOrRecover must still open the healthy database and re-seed the fresh counter from the
	// persisted revision instead of relying on the reclaimed process-wide entry.
	c, backupPath, err := OpenOrRecover(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if backupPath != "" {
		t.Fatalf("healthy reopen quarantined the database: %q", backupPath)
	}
	if got := c.SettingsVersion(); got != 2 {
		t.Fatalf("reopened handle revision = %d, want the persisted 2", got)
	}
	if err := c.SetSetting("audit-ar-release", "3"); err != nil {
		t.Fatal(err)
	}
	if got := c.SettingsVersion(); got != 3 {
		t.Fatalf("reopened handle revision after write = %d, want 3", got)
	}
}
