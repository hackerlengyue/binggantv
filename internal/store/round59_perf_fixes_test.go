package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"

	"kankan/internal/model"
)

// TestRound59MigrateFavoriteKeysKeepsDistinctCollidingFavorites covers the startup pass for
// two legacy rows that share a canonical deduplication key but carry different channel
// snapshots. The migration must never overwrite one with the other, and while such a row is
// left behind it must keep the legacy scan in ToggleFavorite alive and must not record the
// database as migrated (so the next launch retries instead of orphaning the row).
func TestRound59MigrateFavoriteKeysKeepsDistinctCollidingFavorites(t *testing.T) {
	seedCollision := func(t *testing.T) string {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "collide.db")
		raw, err := sql.Open("sqlite3", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		raw.SetMaxOpenConns(1)
		_, err = raw.Exec(`
CREATE TABLE favorites (key TEXT PRIMARY KEY, channel_json TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
INSERT INTO favorites (key, channel_json, seq, created_at) VALUES
	('legacy-a', '{"name":"同名频道","url":"http://dup.example/1.m3u8","group-title":"甲组"}', 0, 100),
	('legacy-b', '{"name":"同名频道","url":"http://dup.example/1.m3u8","group-title":"乙组"}', 1, 101);`)
		closeErr := raw.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatalf("seed legacy db: %v", err)
		}
		return dbPath
	}

	t.Run("different payloads are both preserved", func(t *testing.T) {
		st, err := Open(seedCollision(t))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		if st.favKeysCanonical {
			t.Fatal("a collision between different payloads must keep the fallback favorite scan enabled")
		}

		rows, err := st.db.Query(`SELECT key, channel_json FROM favorites ORDER BY key`)
		if err != nil {
			t.Fatalf("query favorites: %v", err)
		}
		defer rows.Close()
		keyByGroup := map[string]string{}
		var canonicalRows int
		var legacyKey string
		for rows.Next() {
			var key, chJSON string
			if err := rows.Scan(&key, &chJSON); err != nil {
				t.Fatalf("scan favorite: %v", err)
			}
			var ch model.Channel
			if err := json.Unmarshal([]byte(chJSON), &ch); err != nil {
				t.Fatalf("decode favorite %s: %v", key, err)
			}
			keyByGroup[ch[model.KeyGroupTitle]] = key
			if key == ch.RecomputeKey() {
				canonicalRows++
			} else {
				legacyKey = key
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate favorites: %v", err)
		}
		if len(keyByGroup) != 2 {
			t.Fatalf("both distinct payloads must survive, got groups %v", keyByGroup)
		}
		if canonicalRows != 1 {
			t.Fatalf("expected exactly one row under the canonical key, got %d", canonicalRows)
		}
		// ORDER BY key processes legacy-a first, so legacy-b keeps its original key.
		if legacyKey != "legacy-b" {
			t.Fatalf("preserved row key = %q, want legacy-b", legacyKey)
		}
		if _, ok := keyByGroup["甲组"]; !ok {
			t.Fatalf("first payload lost: %v", keyByGroup)
		}
		if _, ok := keyByGroup["乙组"]; !ok {
			t.Fatalf("second payload lost: %v", keyByGroup)
		}

		// The store must stay behind storeSchemaVersion so the next open re-runs the pass.
		var version int
		if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
			t.Fatalf("read user_version: %v", err)
		}
		if version != 0 {
			t.Fatalf("user_version = %d, want 0 while a favorite row is still non-canonical", version)
		}
	})

	t.Run("identical payloads are still deduplicated", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "dupe.db")
		raw, err := sql.Open("sqlite3", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		raw.SetMaxOpenConns(1)
		_, err = raw.Exec(`
CREATE TABLE favorites (key TEXT PRIMARY KEY, channel_json TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
INSERT INTO favorites (key, channel_json, seq, created_at) VALUES
	('legacy-a', '{"name":"同一天线","url":"http://same.example/1.m3u8"}', 0, 100),
	('legacy-b', '{"name":"同一天线","url":"http://same.example/1.m3u8"}', 1, 101);`)
		closeErr := raw.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatalf("seed legacy db: %v", err)
		}

		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		if !st.favKeysCanonical {
			t.Fatal("identical payloads collapse to one canonical row, so the store must be marked canonical")
		}
		var count int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM favorites`).Scan(&count); err != nil {
			t.Fatalf("count favorites: %v", err)
		}
		if count != 1 {
			t.Fatalf("duplicate legacy rows collapsed to %d rows, want 1", count)
		}
		var version int
		if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
			t.Fatalf("read user_version: %v", err)
		}
		if version != storeSchemaVersion {
			t.Fatalf("user_version = %d, want %d", version, storeSchemaVersion)
		}
	})
}

// TestRound59MigrateFavoriteKeysSeparatesHeaderClearedRows is the end-to-end version of the
// identity fix: two legacy favorites with the same name and URL, one carrying an explicit
// "Cookie:" clear and one carrying nothing, used to share a canonical key. The upgraded
// migration must now map them to two distinct canonical keys instead of collapsing them.
func TestRound59MigrateFavoriteKeysSeparatesHeaderClearedRows(t *testing.T) {
	base := model.Channel{model.KeyName: "同源频道", model.KeyURL: "http://hdr.example/1.m3u8"}
	inherits := base.Clone()
	inherits[model.KeyChannelKey] = "legacy-inherits"
	clears := base.Clone()
	clears[model.KeyHTTPHeader] = "Cookie:"
	clears[model.KeyChannelKey] = "legacy-clears"

	inheritsJSON, err := json.Marshal(inherits)
	if err != nil {
		t.Fatalf("marshal inherits: %v", err)
	}
	clearsJSON, err := json.Marshal(clears)
	if err != nil {
		t.Fatalf("marshal clears: %v", err)
	}
	if string(inheritsJSON) == string(clearsJSON) {
		t.Fatalf("fixtures must differ, both = %s", inheritsJSON)
	}

	dbPath := filepath.Join(t.TempDir(), "header-clear.db")
	raw, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	raw.SetMaxOpenConns(1)
	_, err = raw.Exec(`CREATE TABLE favorites (key TEXT PRIMARY KEY, channel_json TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL)`)
	if err == nil {
		_, err = raw.Exec(`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 100), (?, ?, 1, 101)`,
			"legacy-inherits", string(inheritsJSON), "legacy-clears", string(clearsJSON))
	}
	closeErr := raw.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("seed legacy db: %v", err)
	}

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if !st.favKeysCanonical {
		t.Fatal("the two rows have distinct identity now, so the migration must finish canonical")
	}
	rows, err := st.db.Query(`SELECT key, channel_json FROM favorites ORDER BY key`)
	if err != nil {
		t.Fatalf("query favorites: %v", err)
	}
	defer rows.Close()
	keys := make(map[string]string, 2)
	for rows.Next() {
		var key, chJSON string
		if err := rows.Scan(&key, &chJSON); err != nil {
			t.Fatalf("scan favorite: %v", err)
		}
		var ch model.Channel
		if err := json.Unmarshal([]byte(chJSON), &ch); err != nil {
			t.Fatalf("decode favorite %s: %v", key, err)
		}
		if key != ch.RecomputeKey() {
			t.Fatalf("row %s is not canonical after migration", key)
		}
		keys[ch[model.KeyHTTPHeader]] = key
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate favorites: %v", err)
	}
	if len(keys) != 2 {
		t.Fatalf("migrated favorites = %v, want both rows preserved", keys)
	}
	if keys[""] == keys["Cookie:"] || keys[""] == "" || keys["Cookie:"] == "" {
		t.Fatalf("header-cleared row and inherited row share key %q", keys[""])
	}
}

// TestRound59SchemaVersionSkipsCompletedMigrations pins the PRAGMA user_version contract:
// a fresh or upgraded database runs the four startup passes once and records the current
// storeSchemaVersion, and every later open skips them while keeping the full schema and
// index set intact.
func TestRound59SchemaVersionSkipsCompletedMigrations(t *testing.T) {
	indexNames := []string{
		"idx_recently_play_order",
		"idx_playback_progress_lookup",
		"idx_favorites_order",
		"idx_browser_bookmarks_active",
	}
	assertSchemaIntact := func(t *testing.T, st *Store) {
		t.Helper()
		var version int
		if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
			t.Fatalf("read user_version: %v", err)
		}
		if version != storeSchemaVersion {
			t.Fatalf("user_version = %d, want %d", version, storeSchemaVersion)
		}
		var missing []string
		for _, name := range indexNames {
			var n int
			if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name = ?`, name).Scan(&n); err != nil {
				t.Fatalf("look up index %s: %v", name, err)
			}
			if n != 1 {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			t.Fatalf("schema is missing indexes %v", missing)
		}
		for _, column := range []string{"merge_source_ids_json", "proxy_id", "rev", "channels_json"} {
			var n int
			if err := st.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('configs') WHERE name = ?`, column).Scan(&n); err != nil {
				t.Fatalf("look up configs.%s: %v", column, err)
			}
			if n != 1 {
				t.Fatalf("configs.%s column missing", column)
			}
		}
	}

	t.Run("fresh database is marked migrated", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "fresh.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		assertSchemaIntact(t, st)
		if !st.favKeysCanonical {
			t.Fatal("a freshly migrated database has no legacy favorite rows")
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		st2, err := Open(dbPath)
		if err != nil {
			t.Fatalf("re-Open: %v", err)
		}
		defer st2.Close()
		assertSchemaIntact(t, st2)
		if !st2.favKeysCanonical {
			t.Fatal("reopening a migrated database must keep the fast favorite path enabled")
		}
	})

	t.Run("reopen skips the favorite migration", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "reopen.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		// A row written behind the store's back after the database was marked migrated.
		if _, err := st.db.Exec(`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES ('foreign-key', '{"name":"外部行","url":"http://foreign.example/1.m3u8"}', 0, 100)`); err != nil {
			t.Fatalf("insert foreign favorite: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		st2, err := Open(dbPath)
		if err != nil {
			t.Fatalf("re-Open: %v", err)
		}
		defer st2.Close()
		if !st2.favKeysCanonical {
			t.Fatal("reopening a versioned database must not re-run the favorite migration")
		}
		var key string
		if err := st2.db.QueryRow(`SELECT key FROM favorites`).Scan(&key); err != nil {
			t.Fatalf("query favorites: %v", err)
		}
		if key != "foreign-key" {
			t.Fatalf("favorite key = %q, want the untouched foreign-key (migration must not run on reopen)", key)
		}
		assertSchemaIntact(t, st2)
	})

	t.Run("legacy database upgrades on first open", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy.db")
		raw, err := sql.Open("sqlite3", dbPath)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		raw.SetMaxOpenConns(1)
		_, err = raw.Exec(`
CREATE TABLE configs (id TEXT PRIMARY KEY, title TEXT NOT NULL, config_type TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
INSERT INTO configs (id, title, config_type, created_at, updated_at) VALUES ('cfg-old', 'Legacy', 'local', 1700000000, 1700000000);
CREATE TABLE favorites (key TEXT PRIMARY KEY, channel_json TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
INSERT INTO favorites (key, channel_json, seq, created_at) VALUES ('stale-key', '{"name":"旧频道","url":"http://legacy.example/1.m3u8"}', 0, 100);`)
		closeErr := raw.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatalf("seed legacy db: %v", err)
		}

		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open legacy db: %v", err)
		}
		defer st.Close()
		assertSchemaIntact(t, st)
		if !st.favKeysCanonical {
			t.Fatal("a legacy favorite row must be canonicalized by the upgrade")
		}
		var key string
		if err := st.db.QueryRow(`SELECT key FROM favorites`).Scan(&key); err != nil {
			t.Fatalf("query migrated favorite: %v", err)
		}
		if key == "stale-key" || key == "" {
			t.Fatalf("legacy favorite key = %q, want a canonical key", key)
		}
		var title string
		if err := st.db.QueryRow(`SELECT title FROM configs WHERE id = 'cfg-old'`).Scan(&title); err != nil {
			t.Fatalf("read legacy config: %v", err)
		}
		if strings.TrimSpace(title) != "Legacy" {
			t.Fatalf("legacy config title = %q", title)
		}
	})
}

// TestRound59ToggleFavoriteScanContract pins both halves of the ToggleFavorite change: a
// store whose rows are all canonical answers a primary-key miss without scanning, and the
// fallback scan still removes non-canonical rows while the migration reports them.
func TestRound59ToggleFavoriteScanContract(t *testing.T) {
	legacyCh := model.Channel{
		model.KeyName: "旧收藏",
		model.KeyURL:  "http://legacy.example/9.m3u8",
	}

	t.Run("canonical store treats a primary-key miss as not favorited", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		if !st.favKeysCanonical {
			t.Fatal("fresh store must be canonical")
		}
		legacyJSON, err := json.Marshal(legacyCh)
		if err != nil {
			t.Fatalf("marshal legacy channel: %v", err)
		}
		if _, err := st.db.Exec(`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES ('legacy-row-key', ?, 0, 100)`, string(legacyJSON)); err != nil {
			t.Fatalf("insert legacy favorite: %v", err)
		}
		// A row inserted outside the store API is not part of the contract; the O(1) path adds
		// the canonical row instead of decoding every favorite to discover it.
		added, err := st.ToggleFavorite(legacyCh)
		if err != nil || !added {
			t.Fatalf("ToggleFavorite = (added=%v, err=%v), want (true, nil)", added, err)
		}
		var count int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM favorites`).Scan(&count); err != nil {
			t.Fatalf("count favorites: %v", err)
		}
		if count != 2 {
			t.Fatalf("favorites = %d, want 2 (legacy row untouched, canonical row added)", count)
		}
	})

	t.Run("fallback scan still removes a non-canonical row", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()
		legacyJSON, err := json.Marshal(legacyCh)
		if err != nil {
			t.Fatalf("marshal legacy channel: %v", err)
		}
		if _, err := st.db.Exec(`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES ('legacy-row-key', ?, 0, 100)`, string(legacyJSON)); err != nil {
			t.Fatalf("insert legacy favorite: %v", err)
		}
		// Simulate a database the startup migration could not fully canonicalize.
		st.favKeysCanonical = false
		added, err := st.ToggleFavorite(legacyCh)
		if err != nil || added {
			t.Fatalf("ToggleFavorite = (added=%v, err=%v), want (false, nil)", added, err)
		}
		favs, err := st.ListFavorites()
		if err != nil || len(favs) != 0 {
			t.Fatalf("favorites after removal = %d err=%v, want 0", len(favs), err)
		}
	})
}

// TestRound59ScanConfigDecodesChannelsNoCopy checks the zero-copy channels_json decode across
// a round trip, including JSON metacharacters and a whitespace-only legacy column.
func TestRound59ScanConfigDecodesChannelsNoCopy(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ch := model.Channel{
		model.KeyName:       "频道 \"A\" \\ 测试",
		model.KeyURL:        "http://example.com/a.m3u8?x=1&y=%20",
		model.KeyGroupTitle: "高清",
		model.KeyTvgID:      "a.1",
		model.KeyHTTPHeader: "X-Token: abc:def;ghi",
		model.KeyChannelKey: "stored-key",
		model.KeyEntryID:    "entry-1",
	}
	cfg := &model.Config{
		ID:       "cfg-scan",
		Title:    "扫描配置",
		Type:     model.ConfigTypeRemote,
		Channels: []model.Channel{ch},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	got, err := st.GetConfig("cfg-scan")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if len(got.Channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(got.Channels))
	}
	for _, key := range []string{model.KeyName, model.KeyURL, model.KeyGroupTitle, model.KeyTvgID, model.KeyHTTPHeader, model.KeyEntryID} {
		if got.Channels[0][key] != ch[key] {
			t.Fatalf("channel[%s] = %q, want %q", key, got.Channels[0][key], ch[key])
		}
	}
	// SaveConfig re-canonicalizes the dedup key from the channel's identity, so the embedded
	// key must be the current recomputed one (the header identity keeps it distinct).
	if storedKey := got.Channels[0][model.KeyChannelKey]; len(storedKey) != 16 || storedKey != got.Channels[0].RecomputeKey() {
		t.Fatalf("stored channel key %q (len %d) is not the recomputed canonical key %q", storedKey, len(storedKey), got.Channels[0].RecomputeKey())
	}

	// Read again to make sure decoded strings are not aliased to a reused scan buffer.
	again, err := st.GetConfig("cfg-scan")
	if err != nil {
		t.Fatalf("GetConfig again: %v", err)
	}
	if again.Channels[0][model.KeyName] != ch[model.KeyName] {
		t.Fatalf("second read channel name = %q, want %q", again.Channels[0][model.KeyName], ch[model.KeyName])
	}

	// A whitespace-only channels_json (possible in a hand-edited legacy row) means no channels.
	if _, err := st.db.Exec(`UPDATE configs SET channels_json = '   ' WHERE id = 'cfg-scan'`); err != nil {
		t.Fatalf("blank channels_json: %v", err)
	}
	blank, err := st.GetConfig("cfg-scan")
	if err != nil {
		t.Fatalf("GetConfig after blanking channels_json: %v", err)
	}
	if len(blank.Channels) != 0 {
		t.Fatalf("blank channels_json decoded %d channels, want 0", len(blank.Channels))
	}
}

// TestRound59ImportBackupDecodesSectionsOnce exercises the single-pass backup decode: every
// section is decoded from its own top-level slice, type errors inside any section still fail
// the import, optional sections may be omitted, and a full export round-trips.
func TestRound59ImportBackupDecodesSectionsOnce(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer src.Close()
	seedRichStore(t, src)

	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	var exported BackupPayload
	if err := json.Unmarshal(raw, &exported); err != nil {
		t.Fatalf("decode exported backup: %v", err)
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer dst.Close()
	summary, err := dst.ImportBackup(raw, BackupRestoreReplace)
	if err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	if summary.Configs != len(exported.Configs) ||
		summary.Favorites != len(exported.Favorites) ||
		summary.UserProxies != len(exported.UserProxies) ||
		summary.Settings != len(exported.Settings) ||
		summary.RecentlyPlayed != len(exported.RecentlyPlayed) ||
		summary.PlaybackProgress != len(exported.PlaybackProgress) {
		t.Fatalf("import summary %+v does not match exported sections (configs=%d favorites=%d proxies=%d settings=%d recent=%d progress=%d)",
			summary, len(exported.Configs), len(exported.Favorites), len(exported.UserProxies),
			len(exported.Settings), len(exported.RecentlyPlayed), len(exported.PlaybackProgress))
	}

	// The restored config keeps its channel payloads intact.
	restored, err := dst.GetConfig("cfg-remote-1")
	if err != nil {
		t.Fatalf("GetConfig restored: %v", err)
	}
	if len(restored.Channels) != 2 || restored.Channels[0][model.KeyName] != "CCTV-1 综合" {
		t.Fatalf("restored channels = %+v", restored.Channels)
	}

	// A type error inside one section still fails the whole import.
	badType := []byte(`{"version":1,"exportedAt":"2026-02-01T00:00:00Z","settings":{},"configs":[],"favorites":[],"userProxies":[],"playbackProgress":[{"id":"p1","positionSec":"nope"}]}`)
	if _, err := dst.ImportBackup(badType, BackupRestoreMerge); err == nil || !strings.Contains(err.Error(), "备份 JSON 解析失败") {
		t.Fatalf("ImportBackup(bad playbackProgress) error = %v, want a JSON decode failure", err)
	}

	// A wrong scalar type for version is reported by the same decode path.
	badVersion := []byte(`{"version":"1","exportedAt":"2026-02-01T00:00:00Z","settings":{},"configs":[],"favorites":[],"userProxies":[]}`)
	if _, err := dst.ImportBackup(badVersion, BackupRestoreMerge); err == nil || !strings.Contains(err.Error(), "备份 JSON 解析失败") {
		t.Fatalf("ImportBackup(string version) error = %v, want a JSON decode failure", err)
	}

	// Optional sections may be absent entirely.
	minimal := []byte(`{"version":1,"exportedAt":"2026-02-01T00:00:00Z","settings":{"theme":"light"},"configs":[],"favorites":[],"userProxies":[]}`)
	if _, err := dst.ImportBackup(minimal, BackupRestoreMerge); err != nil {
		t.Fatalf("ImportBackup without optional sections: %v", err)
	}
	if v, ok, err := dst.GetSetting("theme"); err != nil || !ok || v != "light" {
		t.Fatalf("setting after minimal import = (%q, %v, %v), want (light, true, nil)", v, ok, err)
	}
}
