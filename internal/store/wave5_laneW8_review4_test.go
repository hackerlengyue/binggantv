package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// TestWave5MergeRestoreKeepsDistinctSnapshotsUnderSharedLegacyKey covers Review #4 finding 1.
// Two backups can address different snapshots with the same legacy key while sharing a
// canonical key. A matching canonical key alone is not proof of identity: the merge must
// compare the canonicalized snapshots and preserve both, rehoming the distinct incoming row
// to a fresh #legacy slot instead of silently replacing the stored favorite.
func TestWave5MergeRestoreKeepsDistinctSnapshotsUnderSharedLegacyKey(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	const url = "https://shared.example/live.m3u8"
	newSnapshot := func(logo string) model.Channel {
		return model.Channel{
			model.KeyName:    "Shared Channel",
			model.KeyURL:     url,
			model.KeyTvgLogo: logo,
		}
	}
	// All four snapshots share one canonical key but are distinct records.
	base := newSnapshot("https://logo.example/base.png")
	canonicalKey := base.Clone().RecomputeKey()
	if canonicalKey == "" {
		t.Fatal("fixture has no canonical key")
	}
	if got := newSnapshot("https://logo.example/other.png").Clone().RecomputeKey(); got != canonicalKey {
		t.Fatalf("fixture snapshots must share a canonical key: %q != %q", got, canonicalKey)
	}
	legacyKey := "legacy-shared-key"
	if canonicalKey == legacyKey {
		t.Fatal("fixture legacy key must differ from the canonical key")
	}
	backup := func(first, second model.Channel) []byte {
		raw, err := json.Marshal(BackupPayload{
			Version:    currentBackupVersion,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs:    []*model.Config{},
			Favorites: []model.Favorite{
				{Key: canonicalKey, Channel: first, Seq: 0, CreatedAt: time.Unix(100, 0)},
				{Key: legacyKey, Channel: second, Seq: 1, CreatedAt: time.Unix(101, 0)},
			},
			UserProxies: []model.UserProxy{},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// The first backup lands its legacy-addressed snapshot under the shared legacy key. The
	// second backup addresses a DIFFERENT snapshot with that same key while sharing the
	// canonical key, so the pre-fix code overwrote the first one in place.
	if _, err := st.ImportBackup(backup(newSnapshot("https://logo.example/a1.png"), newSnapshot("https://logo.example/a2.png")), BackupRestoreMerge); err != nil {
		t.Fatalf("first merge = %v", err)
	}
	if _, err := st.ImportBackup(backup(newSnapshot("https://logo.example/b1.png"), newSnapshot("https://logo.example/b2.png")), BackupRestoreMerge); err != nil {
		t.Fatalf("second merge = %v", err)
	}

	favorites, err := st.ListFavorites()
	if err != nil {
		t.Fatal(err)
	}
	// The canonical slot is refreshed by the newer backup (b1 replaces a1 in place), while
	// both distinct legacy-keyed snapshots survive: the stored one stays at the legacy key
	// and the incoming one is rehomed to a fresh #legacy slot.
	if len(favorites) != 3 {
		t.Fatalf("favorites after both merges = %d (%+v), want 3", len(favorites), favorites)
	}
	logos := make(map[string]string, len(favorites))
	for _, fav := range favorites {
		logos[fav.Channel[model.KeyTvgLogo]] = fav.Key
	}
	if logos["https://logo.example/b1.png"] != canonicalKey {
		t.Fatalf("canonical snapshot was not refreshed in place: %+v", logos)
	}
	if logos["https://logo.example/a2.png"] != legacyKey {
		t.Fatalf("stored legacy snapshot was replaced: %+v", logos)
	}
	rehomedKey := canonicalKey + "#legacy:0"
	if logos["https://logo.example/b2.png"] != rehomedKey {
		t.Fatalf("incoming legacy snapshot was not rehomed under %q: %+v", rehomedKey, logos)
	}
	if _, ok := logos["https://logo.example/a1.png"]; ok {
		t.Fatalf("stale canonical snapshot survived: %+v", logos)
	}
}

// TestWave5CurrentBackupRestoreKeepsHeaderlessCheckpoint covers Review #4 finding 2. A current
// export can legitimately contain a headerless checkpoint for a URL that also has an X-Token=
// favorite. Because the export records its checkpoint identity version, the restore must not
// route the already-current checkpoint through the legacy re-key migration.
func TestWave5CurrentBackupRestoreKeepsHeaderlessCheckpoint(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	const rawURL = "https://checkpoint.example/live.m3u8"
	favCh := model.Channel{
		model.KeyName:       "Checkpoint Favorite",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	if _, err := src.ToggleFavorite(favCh); err != nil {
		t.Fatal(err)
	}
	headerlessID := "net:" + rawURL
	if err := src.SavePlaybackProgress(model.PlaybackProgress{
		ID: headerlessID, Kind: "network", PositionSec: 33, DurationSec: 60, UpdatedAt: time.Unix(1000, 0),
	}); err != nil {
		t.Fatal(err)
	}

	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("export = %v", err)
	}
	var exported BackupPayload
	if err := json.Unmarshal(raw, &exported); err != nil {
		t.Fatalf("decode export = %v", err)
	}
	if exported.CheckpointIdentityVersion != checkpointIdentityVersion {
		t.Fatalf("export checkpoint identity version = %d, want %d", exported.CheckpointIdentityVersion, checkpointIdentityVersion)
	}

	dbPath := filepath.Join(t.TempDir(), "restore.db")
	dst, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		dst.Close()
		t.Fatalf("restore = %v", err)
	}
	assertHeaderlessCheckpoint := func(st *Store) {
		t.Helper()
		progress, ok, err := st.GetPlaybackProgress(headerlessID)
		if err != nil || !ok || progress.PositionSec != 33 {
			t.Fatalf("headerless checkpoint = %+v, %v, %v; want position 33", progress, ok, err)
		}
		headerScopedID := headerlessID + "\x00" + favCh.RequestHeaderIdentity()
		if headerScopedID == headerlessID {
			t.Fatal("fixture favorite has no header identity")
		}
		if _, ok, err := st.GetPlaybackProgress(headerScopedID); err != nil || ok {
			t.Fatalf("headerless checkpoint was moved to the favorite's header-scoped ID: ok=%v err=%v", ok, err)
		}
	}
	assertHeaderlessCheckpoint(dst)
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}

	// The restore recorded the migration marker, so reopening must not re-key the row either.
	dst, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	assertHeaderlessCheckpoint(dst)
}

// TestWave5EquivalentDestinationSnapshotDoesNotBlockMigration covers Review #4 finding 3.
// With both X-Token= and X-Token: snapshots stored for one URL, only the first produces the
// bare legacy ID. Both converge on the same current ID, which must reconcile the rows by
// updated_at instead of blocking the migration.
func TestWave5EquivalentDestinationSnapshotDoesNotBlockMigration(t *testing.T) {
	const rawURL = "https://shared-token.example/live.m3u8"
	bareID := "net:" + rawURL
	equalsCh := model.Channel{
		model.KeyName:       "Shared Token",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	colonCh := equalsCh.Clone()
	colonCh[model.KeyHTTPHeader] = "X-Token:"
	identity := equalsCh.RequestHeaderIdentity()
	if identity == "" || colonCh.RequestHeaderIdentity() != identity {
		t.Fatalf("fixture identities must converge: equals=%q colon=%q", identity, colonCh.RequestHeaderIdentity())
	}
	if equalsCh.LegacyRequestHeaderIdentity() != "" || colonCh.LegacyRequestHeaderIdentity() != identity {
		t.Fatalf("fixture legacy identities = %q / %q, want %q / %q",
			equalsCh.LegacyRequestHeaderIdentity(), colonCh.LegacyRequestHeaderIdentity(), "", identity)
	}
	currentID := bareID + "\x00" + identity

	channelsJSON, err := json.Marshal([]model.Channel{equalsCh, colonCh})
	if err != nil {
		t.Fatal(err)
	}
	dbPath := seedProgressDB(t, bareID, func(st *Store) {
		if _, err := st.db.Exec(
			`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
			 VALUES ('cfg-shared-token', 'Shared Token', 'remote', ?, 1, 1)`,
			string(channelsJSON),
		); err != nil {
			t.Fatal(err)
		}
		// A newer checkpoint already sits at the shared destination ID; the migration must
		// reconcile by timestamp rather than refusing to run at all.
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'network', 99, 100, 2000)`,
			currentID,
		); err != nil {
			t.Fatal(err)
		}
	})
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	progress, ok, err := st.GetPlaybackProgress(currentID)
	if err != nil || !ok || progress.PositionSec != 99 {
		t.Fatalf("shared destination progress = %+v, %v, %v; want the newer position 99", progress, ok, err)
	}
	if _, ok, err := st.GetPlaybackProgress(bareID); err != nil || ok {
		t.Fatalf("bare legacy checkpoint was not migrated: ok=%v err=%v", ok, err)
	}
	list, err := st.ListPlaybackProgress()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != currentID {
		t.Fatalf("playback progress after reconciliation = %+v, want exactly %q", list, currentID)
	}
}

// TestWave5FusionCheckpointMigrates covers Review #4 finding 4. Network Fusion checkpoints use
// FusionIdentity plus the header fingerprint, so the legacy re-key must discover Fusion owners
// just like URL owners.
func TestWave5FusionCheckpointMigrates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
	}{
		{"explicit clear", "X-Token="},
		{"empty continuation", "X-Token=;flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{
				model.KeyName:        "Fusion",
				model.KeyURL:         "https://fusion.example/main.m3u8",
				model.KeyFusionVideo: "https://fusion.example/video.m3u8",
				model.KeyFusionAudio: "https://fusion.example/audio.m3u8",
				model.KeyHTTPHeader:  tc.header,
			}
			fusion := ch.FusionIdentity()
			if fusion == "" {
				t.Fatal("fixture has no Fusion identity")
			}
			legacyID := fusion
			if identity := ch.LegacyRequestHeaderIdentity(); identity != "" {
				legacyID += "\x00" + identity
			}
			currentID := fusion
			if identity := ch.RequestHeaderIdentity(); identity != "" {
				currentID += "\x00" + identity
			}
			if legacyID == currentID {
				t.Fatalf("fixture identities unexpectedly equal: %q", legacyID)
			}
			channelsJSON, err := json.Marshal([]model.Channel{ch})
			if err != nil {
				t.Fatal(err)
			}
			dbPath := seedProgressDB(t, legacyID, func(st *Store) {
				if _, err := st.db.Exec(
					`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
					 VALUES ('cfg-fusion', 'Fusion', 'remote', ?, 1, 1)`,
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
		})
	}
}

// TestWave5RepeatedMergeDoesNotDuplicateRehomedFavorite covers Review #4 finding 5. Rehoming
// the same incoming snapshot must reuse its existing #legacy slot, so retrying an identical
// merge updates the row instead of appending another copy.
func TestWave5RepeatedMergeDoesNotDuplicateRehomedFavorite(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	occupant := model.Channel{
		model.KeyName:  "Occupant",
		model.KeyURL:   "https://repeat.example/occupant.m3u8",
		model.KeyTvgID: "occupant-channel",
	}
	if _, err := st.ToggleFavorite(occupant); err != nil {
		t.Fatal(err)
	}
	occupantKey := occupant.Clone().RecomputeKey()
	incomingCanonical := model.Channel{
		model.KeyName:  "Incoming",
		model.KeyURL:   "https://repeat.example/incoming.m3u8",
		model.KeyTvgID: "incoming-canonical",
	}
	incomingLegacy := incomingCanonical.Clone()
	incomingLegacy[model.KeyTvgID] = "incoming-legacy"
	canonicalKey := incomingCanonical.Clone().RecomputeKey()
	if canonicalKey == "" || canonicalKey == occupantKey {
		t.Fatalf("fixture canonical keys not distinct: incoming=%q occupant=%q", canonicalKey, occupantKey)
	}
	raw, err := json.Marshal(BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs:    []*model.Config{},
		Favorites: []model.Favorite{
			{Key: canonicalKey, Channel: incomingCanonical, Seq: 0, CreatedAt: time.Unix(100, 0)},
			{Key: occupantKey, Channel: incomingLegacy, Seq: 1, CreatedAt: time.Unix(101, 0)},
		},
		UserProxies: []model.UserProxy{},
	})
	if err != nil {
		t.Fatal(err)
	}

	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge attempt %d = %v", attempt, err)
		}
		favorites, err := st.ListFavorites()
		if err != nil {
			t.Fatal(err)
		}
		if len(favorites) != 3 {
			t.Fatalf("favorites after merge attempt %d = %d (%+v), want 3", attempt, len(favorites), favorites)
		}
		byKey := make(map[string]model.Favorite, len(favorites))
		for _, fav := range favorites {
			byKey[fav.Key] = fav
		}
		rehomed, ok := byKey[canonicalKey+"#legacy:0"]
		if !ok || rehomed.Channel[model.KeyTvgID] != "incoming-legacy" {
			t.Fatalf("rehomed favorite missing after attempt %d: %+v", attempt, byKey)
		}
		if _, ok := byKey[canonicalKey+"#legacy:1"]; ok {
			t.Fatalf("retrying the merge appended a duplicate legacy slot: %+v", byKey)
		}
	}
}

// TestWave5NormalizeRootEmptySegmentBeforeTerminalDot covers Review #4 finding 6. Removing a
// terminal dot segment must append the trailing slash to the output buffer even when the only
// surviving segments are empty, so an empty root segment is not collapsed away.
func TestWave5NormalizeRootEmptySegmentBeforeTerminalDot(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"//%2E", "//"},
		{"/%2E", "/"},
		{"/a//.", "/a//"},
		{"/a/%2E", "/a/"},
		{"/a/b/.%2e", "/a/"},
	} {
		if got := cleanBackupEscapedPath(tc.in); got != tc.want {
			t.Fatalf("cleanBackupEscapedPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"https://epg.example//%2E", "https://epg.example//"},
		{"https://epg.example/%2E", "https://epg.example/"},
	} {
		got, err := NormalizeBackupEPGURL(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeBackupEPGURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}
