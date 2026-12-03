package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// TestWave5MergeRestoreKeepsAllDistinctFavorites covers Review #3 finding 1. An incoming
// favorite that still carries a legacy key can collide with a canonical favorite already in
// the target. The merge must rehome the incoming legacy record instead of replacing the
// unrelated occupant, so all three distinct records survive.
func TestWave5MergeRestoreKeepsAllDistinctFavorites(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// The target holds one canonical favorite whose own key is the legacy key the incoming
	// backup uses for a different record.
	occupant := model.Channel{
		model.KeyName:  "Occupant",
		model.KeyURL:   "https://example.com/occupant.m3u8",
		model.KeyTvgID: "occupant-channel",
	}
	occupantKey := occupant.Clone().RecomputeKey()
	if occupantKey == "" {
		t.Fatal("occupant has no canonical key")
	}
	occupantJSON, err := json.Marshal(occupant)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 10)`,
		occupantKey, string(occupantJSON),
	); err != nil {
		t.Fatal(err)
	}

	// Two distinct incoming snapshots share the same canonical identity (same name and URL),
	// so the prepare pass keeps the second one under its legacy key. That legacy key is the
	// target occupant's canonical key.
	incomingCanonical := model.Channel{
		model.KeyName:  "Incoming",
		model.KeyURL:   "https://example.com/incoming.m3u8",
		model.KeyTvgID: "incoming-canonical",
	}
	incomingLegacy := incomingCanonical.Clone()
	incomingLegacy[model.KeyTvgID] = "incoming-legacy"
	canonicalKey := incomingCanonical.Clone().RecomputeKey()
	if canonicalKey == "" || canonicalKey == occupantKey {
		t.Fatalf("fixture canonical keys not distinct: incoming=%q occupant=%q", canonicalKey, occupantKey)
	}

	payload := BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs:    []*model.Config{},
		Favorites: []model.Favorite{
			{Key: canonicalKey, Channel: incomingCanonical, Seq: 0, CreatedAt: time.Unix(100, 0)},
			{Key: occupantKey, Channel: incomingLegacy, Seq: 1, CreatedAt: time.Unix(101, 0)},
		},
		UserProxies: []model.UserProxy{},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge restore = %v", err)
	}

	favorites, err := st.ListFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if len(favorites) != 3 {
		t.Fatalf("favorites after merge = %d (%+v), want all 3 distinct records", len(favorites), favorites)
	}
	byKey := make(map[string]model.Favorite, len(favorites))
	for _, fav := range favorites {
		byKey[fav.Key] = fav
	}
	if kept, ok := byKey[occupantKey]; !ok || kept.Channel[model.KeyTvgID] != "occupant-channel" {
		t.Fatalf("target occupant was overwritten: %+v", byKey)
	}
	if merged, ok := byKey[canonicalKey]; !ok || merged.Channel[model.KeyTvgID] != "incoming-canonical" {
		t.Fatalf("canonical incoming favorite missing or wrong: %+v", byKey)
	}
	legacyWS := canonicalKey + "#legacy:0"
	if rehomed, ok := byKey[legacyWS]; !ok || rehomed.Channel[model.KeyTvgID] != "incoming-legacy" {
		t.Fatalf("legacy incoming favorite was not rehomed under %q: %+v", legacyWS, byKey)
	}
}

// TestWave5SecondHandleCannotSaveDeletedProxySelection covers Review #3 finding 2. Another
// handle can delete a proxy and advance the persisted revision; a second handle that reads the
// post-deletion revision must still not persist a selection naming the removed proxy, because
// only the user_proxies table inside the write transaction is authoritative.
func TestWave5SecondHandleCannotSaveDeletedProxySelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	proxy, err := a.SaveUserProxy(model.UserProxy{ID: "proxy-gone", Type: "HTTP", Host: "127.0.0.1", Port: "8080"})
	if err != nil {
		t.Fatal(err)
	}
	selection := func(width float64) string {
		return `{"selectProxyID":"` + proxy.ID + `","useCustomProxy":true,"customProxyAddr":"` +
			proxy.URLString() + `","appearance":"深色","sidebarWidth":` + jsonNumber(width) + `}`
	}
	if err := a.SetSetting(uiStateSettingKey, selection(300)); err != nil {
		t.Fatal(err)
	}

	// Handle A deletes the proxy; handle B never observed that deletion in its local map.
	if err := a.DeleteUserProxy(proxy.ID); err != nil {
		t.Fatal(err)
	}
	postDeleteRev := b.SettingsVersion()

	next, err := b.SaveUIStateIfCurrent(postDeleteRev, selection(420))
	if err != nil {
		t.Fatalf("SaveUIStateIfCurrent after deletion = %v, want it to save a sanitized blob", err)
	}
	if next <= postDeleteRev {
		t.Fatalf("settings revision did not advance: before=%d after=%d", postDeleteRev, next)
	}
	assertProxySelectionCleared(t, a, 420)

	// The same guard applies to plain SetSetting writes from the second handle.
	if err := b.SetSetting(uiStateSettingKey, selection(480)); err != nil {
		t.Fatal(err)
	}
	assertProxySelectionCleared(t, a, 480)
}

func jsonNumber(v float64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func assertProxySelectionCleared(t *testing.T, st *Store, wantWidth float64) {
	t.Helper()
	got, ok, err := st.GetSetting(uiStateSettingKey)
	if err != nil || !ok {
		t.Fatalf("settings after write = %q, %v, %v", got, ok, err)
	}
	var probe struct {
		SelectProxyID   string  `json:"selectProxyID"`
		UseCustomProxy  bool    `json:"useCustomProxy"`
		CustomProxyAddr string  `json:"customProxyAddr"`
		Appearance      string  `json:"appearance"`
		SidebarWidth    float64 `json:"sidebarWidth"`
	}
	if err := json.Unmarshal([]byte(got), &probe); err != nil {
		t.Fatalf("settings are not JSON: %q, %v", got, err)
	}
	if probe.SelectProxyID != "" || probe.UseCustomProxy || probe.CustomProxyAddr != "" {
		t.Fatalf("deleted proxy selection survived another handle's write: %+v (%s)", probe, got)
	}
	if probe.Appearance != "深色" || probe.SidebarWidth != wantWidth {
		t.Fatalf("unrelated members lost: %+v (%s)", probe, got)
	}
}

// TestWave5LastPlayOnlyCheckpointMigrates covers Review #3 finding 4: the header-key migration
// must discover playback owners from the Last Play snapshot (and from config/source-level
// header context) even when that snapshot is the only stored copy of the channel.
func TestWave5LastPlayOnlyCheckpointMigrates(t *testing.T) {
	headerCh := model.Channel{
		model.KeyName:       "Last Play",
		model.KeyURL:        "https://last-play.example/live.m3u8",
		model.KeyHTTPHeader: "X-Token=",
	}
	legacyID, currentID := networkProgressIDFixtures(t, headerCh)

	dbPath := seedProgressDB(t, legacyID, func(st *Store) {
		if _, err := st.db.Exec(
			`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
			 VALUES ('cfg-last-play', 'Last Play', 'remote', '[]', 1, 1)`,
		); err != nil {
			t.Fatal(err)
		}
		lastPlayJSON, err := json.Marshal(headerCh)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO config_last_play (config_id, last_play_json) VALUES ('cfg-last-play', ?)`,
			string(lastPlayJSON),
		); err != nil {
			t.Fatal(err)
		}
	})

	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	assertProgressMoved(t, st, legacyID, currentID)
}

// TestWave5AlternateRouteCheckpointMigrates covers the alternate-route half of Review #3
// finding 4: a checkpoint for a route stored only under KeySubChannels must still be re-keyed.
func TestWave5AlternateRouteCheckpointMigrates(t *testing.T) {
	sub := model.Channel{
		model.KeyName:       "Alt Route",
		model.KeyURL:        "https://alt-route.example/sub.m3u8",
		model.KeyHTTPHeader: "X-Token=",
	}
	parent := model.Channel{
		model.KeyName: "Alt Route Parent",
		model.KeyURL:  "https://alt-route.example/parent.m3u8",
	}
	parent.SetSubChannels([]model.Channel{sub})
	channelsJSON, err := json.Marshal([]model.Channel{parent})
	if err != nil {
		t.Fatal(err)
	}
	legacyID, currentID := networkProgressIDFixtures(t, sub)

	dbPath := seedProgressDB(t, legacyID, func(st *Store) {
		if _, err := st.db.Exec(
			`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
			 VALUES ('cfg-alt', 'Alt', 'remote', ?, 1, 1)`,
			string(channelsJSON),
		); err != nil {
			t.Fatal(err)
		}
	})

	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	assertProgressMoved(t, st, legacyID, currentID)
}

// TestWave5SourceHeaderContextCheckpointMigrates proves the migration derives IDs from the
// source-applied snapshot. The config-level header forces the snapshot to re-serialize the
// channel's header block ("X-Token=;flag" becomes the non-empty "X-Token: ; flag"), which is
// what the runtime fingerprints, so the pre-upgrade and current identities coincide and the
// raw legacy ID must not be re-keyed. A migration that ignored config/source-level headers
// would move the row to an ID the runtime never uses.
func TestWave5SourceHeaderContextCheckpointMigrates(t *testing.T) {
	ch := model.Channel{
		model.KeyName:       "Source Header",
		model.KeyURL:        "https://source-header.example/live.m3u8",
		model.KeyHTTPHeader: "X-Token=;flag",
	}
	headersJSON := `{"X-Playback":"1"}`
	legacyID, currentID := networkProgressIDFixtures(t, ch)
	if legacyID == currentID {
		t.Fatalf("fixture identities unexpectedly equal: %q", legacyID)
	}

	dbPath := seedProgressDB(t, legacyID, func(st *Store) {
		if _, err := st.db.Exec(
			`INSERT INTO configs (id, title, config_type, headers_json, channels_json, created_at, updated_at)
			 VALUES ('cfg-src', 'Src', 'remote', ?, '[]', 1, 1)`,
			headersJSON,
		); err != nil {
			t.Fatal(err)
		}
		lastPlayJSON, err := json.Marshal(ch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO config_last_play (config_id, last_play_json) VALUES ('cfg-src', ?)`,
			string(lastPlayJSON),
		); err != nil {
			t.Fatal(err)
		}
	})
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// The source-merged identity is the live one, so the raw legacy ID is not a runtime
	// checkpoint and remains untouched instead of being rewritten to the raw current ID.
	if _, ok, err := st.GetPlaybackProgress(legacyID); err != nil || !ok {
		t.Fatalf("source-context checkpoint disappeared: ok=%v err=%v", ok, err)
	}
	if _, ok, err := st.GetPlaybackProgress(currentID); err != nil || ok {
		t.Fatalf("source-context checkpoint was re-keyed to the raw current ID %q: ok=%v err=%v", currentID, ok, err)
	}
}

func networkProgressIDFixtures(t *testing.T, ch model.Channel) (legacyID, currentID string) {
	t.Helper()
	base := "net:" + ch.URL()
	legacyID, currentID = base, base
	if identity := ch.LegacyRequestHeaderIdentity(); identity != "" {
		legacyID += "\x00" + identity
	}
	if identity := ch.RequestHeaderIdentity(); identity != "" {
		currentID += "\x00" + identity
	}
	if legacyID == currentID {
		t.Fatalf("fixture channel has no pre-upgrade identity difference: %q", legacyID)
	}
	return legacyID, currentID
}

func seedProgressDB(t *testing.T, progressID string, seed func(*Store)) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "progress.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	seed(st)
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, 'network', 42.5, 100, 1000)`,
		progressID,
	); err != nil {
		t.Fatal(err)
	}
	// Simulate a database written by a build that predates BOTH markers: the favorite/header
	// migration marker and the independent checkpoint-identity marker. Clearing only the first
	// would let the recorded checkpoint marker suppress the re-key this helper asks the next
	// Open to perform.
	if _, err := st.db.Exec(
		`DELETE FROM kv_settings WHERE k IN (?, ?)`,
		headerKeyMigrationVersionKey, checkpointIdentityMigrationKey,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`PRAGMA user_version = 4`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func assertProgressMoved(t *testing.T, st *Store, legacyID, currentID string) {
	t.Helper()
	progress, ok, err := st.GetPlaybackProgress(currentID)
	if err != nil || !ok || progress.PositionSec != 42.5 {
		t.Fatalf("progress at new ID = %+v, %v, %v; want position 42.5", progress, ok, err)
	}
	if _, ok, err := st.GetPlaybackProgress(legacyID); err != nil || ok {
		t.Fatalf("legacy progress row still present at %q: ok=%v err=%v", legacyID, ok, err)
	}
}

// TestWave5RestoreMigratesRestoredCheckpoints covers Review #3 finding 5: a restore that
// records the migration marker must first re-key the restored playback_progress rows, or the
// next Open trusts "2" and leaves them unreachable forever.
func TestWave5RestoreMigratesRestoredCheckpoints(t *testing.T) {
	ch := model.Channel{
		model.KeyName:       "Restored",
		model.KeyURL:        "https://restore.example/live.m3u8",
		model.KeyHTTPHeader: "X-Token=",
	}
	legacyID, currentID := networkProgressIDFixtures(t, ch)
	payload := BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        "cfg-restored",
			Title:     "Restored",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://restore.example/list.m3u8",
			Channels:  []model.Channel{ch},
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:   []model.Favorite{},
		UserProxies: []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{{
			ID: legacyID, Kind: "network", PositionSec: 77, DurationSec: 120, UpdatedAt: time.Unix(1000, 0),
		}},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "restore.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("restore = %v", err)
	}
	assertRestoredProgress(t, st, legacyID, currentID)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// The marker recorded by the restore must now be trustworthy: reopening skips the
	// migration and the checkpoint is still readable under the current ID.
	st, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	assertRestoredProgress(t, st, legacyID, currentID)
}

func assertRestoredProgress(t *testing.T, st *Store, legacyID, currentID string) {
	t.Helper()
	progress, ok, err := st.GetPlaybackProgress(currentID)
	if err != nil || !ok || progress.PositionSec != 77 {
		t.Fatalf("restored progress at current ID = %+v, %v, %v; want position 77", progress, ok, err)
	}
	if _, ok, err := st.GetPlaybackProgress(legacyID); err != nil || ok {
		t.Fatalf("restored progress still at legacy ID %q: ok=%v err=%v", legacyID, ok, err)
	}
}

// TestWave5PlaybackProgressTrailingSpaceRoundTrip covers Review #3 finding 6: a fingerprint
// ending in an empty header value has a significant trailing space, and backup import must
// preserve it byte-for-byte or the restored checkpoint is unreachable.
func TestWave5PlaybackProgressTrailingSpaceRoundTrip(t *testing.T) {
	id := "net:https://space.example/live.m3u8\x00hdr:x-token: "
	if !strings.HasSuffix(id, " ") || strings.TrimSpace(id) == "" {
		t.Fatal("fixture ID does not end in a significant space")
	}
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SavePlaybackProgress(model.PlaybackProgress{
		ID: id, Kind: "network", PositionSec: 12.5, DurationSec: 60, UpdatedAt: time.Unix(1000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("restore = %v", err)
	}
	progress, ok, err := dst.GetPlaybackProgress(id)
	if err != nil || !ok || progress.PositionSec != 12.5 {
		t.Fatalf("progress at exact ID = %+v, %v, %v; want position 12.5", progress, ok, err)
	}
	if _, ok, err := dst.GetPlaybackProgress(strings.TrimSpace(id)); err != nil || ok {
		t.Fatalf("progress was stored under the trimmed ID: ok=%v err=%v", ok, err)
	}
	list, err := dst.ListPlaybackProgress()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != id {
		t.Fatalf("restored progress list = %+v, want the exact ID %q", list, id)
	}
}

// TestWave5NormalizeTerminalDotSegmentsKeepsTrailingSlash covers Review #3 finding 7: removing
// a terminal dot segment (including percent-encoded spellings) must preserve the trailing slash
// RFC 3986 §5.2.4 leaves behind, and must not collapse a preceding empty segment.
func TestWave5NormalizeTerminalDotSegmentsKeepsTrailingSlash(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"https://epg.example/a/%2E", "https://epg.example/a/"},
		{"https://epg.example/a/%2e", "https://epg.example/a/"},
		{"https://epg.example/a/b/.%2e", "https://epg.example/a/"},
		{"https://epg.example/a//.", "https://epg.example/a//"},
		{"https://epg.example/a///.", "https://epg.example/a///"},
		{"https://epg.example/a//..", "https://epg.example/a/"},
		{"https://epg.example/a/b/..", "https://epg.example/a/"},
		{"https://epg.example/a/b/.", "https://epg.example/a/b/"},
		{"https://epg.example/a/..", "https://epg.example/"},
		{"https://epg.example/feeds/a%2Fb/../guide.xml", "https://epg.example/feeds/guide.xml"},
	} {
		got, err := NormalizeBackupEPGURL(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeBackupEPGURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}
