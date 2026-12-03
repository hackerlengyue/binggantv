package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// TestWave5Review5ReopenV2RestoreKeepsHeaderlessCheckpoint covers Review #5 finding 1. A v2
// restore that leaves a legacy favorite key behind must not make the next Open re-run the
// legacy checkpoint re-key: the already-current headerless checkpoint is not the legacy
// checkpoint of the X-Token= favorite, so reopening must leave it exactly where it was.
func TestWave5Review5ReopenV2RestoreKeepsHeaderlessCheckpoint(t *testing.T) {
	const rawURL = "https://reopen-v2.example/live.m3u8"
	favCh1 := model.Channel{
		model.KeyName:       "Reopen Favorite",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
		model.KeyTvgLogo:    "https://logo.example/a.png",
	}
	favCh2 := favCh1.Clone()
	favCh2[model.KeyTvgLogo] = "https://logo.example/b.png"
	favKey := favCh1.Clone().RecomputeKey()
	if favKey == "" {
		t.Fatal("fixture favorite has no canonical key")
	}
	headerlessID := "net:" + rawURL
	scopedID := headerlessID + "\x00" + favCh1.RequestHeaderIdentity()
	if scopedID == headerlessID {
		t.Fatal("fixture favorite has no header identity")
	}

	raw, err := json.Marshal(BackupPayload{
		Version:                   currentBackupVersion,
		ExportedAt:                time.Now().UTC(),
		Settings:                  map[string]string{},
		Configs:                   []*model.Config{},
		Favorites:                 []model.Favorite{{Key: favKey, Channel: favCh1, Seq: 0, CreatedAt: time.Unix(100, 0)}, {Key: "legacy-favorite-key", Channel: favCh2, Seq: 1, CreatedAt: time.Unix(101, 0)}},
		UserProxies:               []model.UserProxy{},
		PlaybackProgress:          []model.PlaybackProgress{{ID: headerlessID, Kind: "network", PositionSec: 33, DurationSec: 60, UpdatedAt: time.Unix(1000, 0)}},
		CheckpointIdentityVersion: checkpointIdentityVersion,
	})
	if err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "reopen-v2.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		st.Close()
		t.Fatalf("restore = %v", err)
	}
	assertHeaderless := func(stage string, st *Store) {
		t.Helper()
		progress, ok, err := st.GetPlaybackProgress(headerlessID)
		if err != nil || !ok || progress.PositionSec != 33 {
			t.Fatalf("%s: headerless checkpoint = %+v, %v, %v; want position 33", stage, progress, ok, err)
		}
		if _, ok, err := st.GetPlaybackProgress(scopedID); err != nil || ok {
			t.Fatalf("%s: headerless checkpoint was moved to %q: ok=%v err=%v", stage, scopedID, ok, err)
		}
	}
	assertHeaderless("after restore", st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	assertHeaderless("after reopen", st)
}

// TestWave5Review5HistoryDedupKeepsCheckpointOwner covers Review #5 finding 2 on the startup
// path. History key deduplication drops the older X-Token= snapshot, but that snapshot is the
// only evidence naming the bare checkpoint's current owner; the migration must read ownership
// from the pre-deduplication snapshots.
func TestWave5Review5HistoryDedupKeepsCheckpointOwner(t *testing.T) {
	const rawURL = "https://history-dedup.example/live.m3u8"
	equalsCh := model.Channel{
		model.KeyName:       "History Dedup",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	colonCh := equalsCh.Clone()
	colonCh[model.KeyHTTPHeader] = "X-Token:"
	if equalsCh.Clone().RecomputeKey() != colonCh.Clone().RecomputeKey() {
		t.Fatal("fixture snapshots must share a canonical history key")
	}
	legacyID := "net:" + rawURL
	currentID := legacyID + "\x00" + equalsCh.RequestHeaderIdentity()
	if currentID == legacyID {
		t.Fatal("fixture has no header identity")
	}
	equalsJSON, err := json.Marshal(equalsCh)
	if err != nil {
		t.Fatal(err)
	}
	colonJSON, err := json.Marshal(colonCh)
	if err != nil {
		t.Fatal(err)
	}

	dbPath := seedProgressDB(t, legacyID, func(st *Store) {
		for _, row := range []struct {
			key      string
			chJSON   string
			seq      int64
			playedAt int64
		}{
			{"history-equals", string(equalsJSON), 0, 1000},
			{"history-colon", string(colonJSON), 1, 2000},
		} {
			if _, err := st.db.Exec(
				`INSERT INTO recently_play (key, config_id, channel_json, seq, played_at) VALUES (?, '', ?, ?, ?)`,
				row.key, row.chJSON, row.seq, row.playedAt,
			); err != nil {
				t.Fatal(err)
			}
		}
	})
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	assertProgressMoved(t, st, legacyID, currentID)
}

// TestWave5Review5RestoreHistoryDedupKeepsCheckpointOwner is the restore half of Review #5
// finding 2: a pre-v2 merge restore deduplicates incoming history before inserting it, so the
// ownership evidence from the dropped snapshot must survive to the progress migration.
func TestWave5Review5RestoreHistoryDedupKeepsCheckpointOwner(t *testing.T) {
	const rawURL = "https://restore-dedup.example/live.m3u8"
	equalsCh := model.Channel{
		model.KeyName:       "Restore Dedup",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	colonCh := equalsCh.Clone()
	colonCh[model.KeyHTTPHeader] = "X-Token:"
	legacyID := "net:" + rawURL
	currentID := legacyID + "\x00" + equalsCh.RequestHeaderIdentity()

	raw, err := json.Marshal(BackupPayload{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs:    []*model.Config{},
		Favorites:  []model.Favorite{},
		RecentlyPlayed: []model.RecentlyPlay{
			{Key: "restore-equals", Channel: equalsCh, Seq: 0, PlayedAt: time.Unix(1000, 0)},
			{Key: "restore-colon", Channel: colonCh, Seq: 1, PlayedAt: time.Unix(2000, 0)},
		},
		UserProxies:      []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{{ID: legacyID, Kind: "network", PositionSec: 42.5, DurationSec: 100, UpdatedAt: time.Unix(1000, 0)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	st, err := Open(filepath.Join(t.TempDir(), "restore-dedup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("restore = %v", err)
	}
	assertProgressMoved(t, st, legacyID, currentID)
}

// TestWave5Review5ChainedLegacyCheckpointsBothSurvive covers Review #5 finding 3. Route A's
// current ID is route B's legacy ID, so the two moves form a chain. Both rows must be read
// before any write so B's checkpoint is not overwritten by A's before it moves to C.
func TestWave5Review5ChainedLegacyCheckpointsBothSurvive(t *testing.T) {
	const rawURL = "https://chain.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Chain A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Chain B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	bareID := "net:" + rawURL
	idAfterA := bareID + "\x00" + routeA.RequestHeaderIdentity()
	idAfterB := bareID + "\x00" + routeB.RequestHeaderIdentity()
	if idAfterA == bareID || idAfterB == idAfterA {
		t.Fatalf("fixture identities do not form a chain: bare=%q A=%q B=%q", bareID, idAfterA, idAfterB)
	}
	// Route B's legacy ID must be exactly route A's current ID.
	if routeB.LegacyRequestHeaderIdentity() == "" ||
		idAfterA != bareID+"\x00"+routeB.LegacyRequestHeaderIdentity() {
		t.Fatalf("fixture is not a chain: B legacy identity = %q", routeB.LegacyRequestHeaderIdentity())
	}

	channelsJSON, err := json.Marshal([]model.Channel{routeA, routeB})
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "chain.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
		 VALUES ('cfg-chain', 'Chain', 'remote', ?, 1, 1)`,
		string(channelsJSON),
	); err != nil {
		st.Close()
		t.Fatal(err)
	}
	for _, row := range []struct {
		id       string
		position float64
		updated  int64
	}{
		{bareID, 10, 1000},
		{idAfterA, 20, 2000},
	} {
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at) VALUES (?, 'network', ?, 100, ?)`,
			row.id, row.position, row.updated,
		); err != nil {
			st.Close()
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec(
		`DELETE FROM kv_settings WHERE k IN (?, ?)`,
		headerKeyMigrationVersionKey, checkpointIdentityMigrationKey,
	); err != nil {
		st.Close()
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`PRAGMA user_version = 4`); err != nil {
		st.Close()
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
	progressAt := func(id string) (model.PlaybackProgress, bool) {
		t.Helper()
		progress, ok, err := st.GetPlaybackProgress(id)
		if err != nil {
			t.Fatal(err)
		}
		return progress, ok
	}
	if progress, ok := progressAt(idAfterA); !ok || progress.PositionSec != 10 {
		t.Fatalf("route A checkpoint at its current ID = %+v, %v; want position 10", progress, ok)
	}
	if progress, ok := progressAt(idAfterB); !ok || progress.PositionSec != 20 {
		t.Fatalf("route B checkpoint at its current ID = %+v, %v; want position 20", progress, ok)
	}
	if _, ok := progressAt(bareID); ok {
		t.Fatalf("bare legacy checkpoint %q survived the chain migration", bareID)
	}
}

// TestWave5Review5MergeRestoreIgnoresDestinationNomination covers Review #5 finding 4. A merge
// restore of a pre-v2 backup that contains no snapshot for its checkpoint must not let a
// destination-only favorite nominate the move.
func TestWave5Review5MergeRestoreIgnoresDestinationNomination(t *testing.T) {
	const rawURL = "https://destination-nomination.example/live.m3u8"
	favCh := model.Channel{
		model.KeyName:       "Destination Favorite",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	headerlessID := "net:" + rawURL
	scopedID := headerlessID + "\x00" + favCh.RequestHeaderIdentity()

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.ToggleFavorite(favCh); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(BackupPayload{
		Version:          1,
		ExportedAt:       time.Now().UTC(),
		Settings:         map[string]string{},
		Configs:          []*model.Config{},
		Favorites:        []model.Favorite{},
		UserProxies:      []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{{ID: headerlessID, Kind: "network", PositionSec: 42.5, DurationSec: 100, UpdatedAt: time.Unix(1000, 0)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge restore = %v", err)
	}
	progress, ok, err := st.GetPlaybackProgress(headerlessID)
	if err != nil || !ok || progress.PositionSec != 42.5 {
		t.Fatalf("imported checkpoint = %+v, %v, %v; want it left at %q", progress, ok, err, headerlessID)
	}
	if _, ok, err := st.GetPlaybackProgress(scopedID); err != nil || ok {
		t.Fatalf("destination favorite stole the imported checkpoint: ok=%v err=%v", ok, err)
	}
}

// TestWave5Review5MergeReservesIncomingFavoriteKeys covers Review #5 finding 5. Relocating a
// legacy occupant onto a key that a later row of the same merge writes would lose one record;
// all incoming keys must be reserved before any relocation.
func TestWave5Review5MergeReservesIncomingFavoriteKeys(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	oldB := model.Channel{
		model.KeyName:    "Favorite B",
		model.KeyURL:     "https://reserve.example/b.m3u8",
		model.KeyTvgLogo: "https://logo.example/old.png",
	}
	newB := oldB.Clone()
	newB[model.KeyTvgLogo] = "https://logo.example/new.png"
	chA := model.Channel{
		model.KeyName: "Favorite A",
		model.KeyURL:  "https://reserve.example/a.m3u8",
	}
	keyA := chA.Clone().RecomputeKey()
	keyB := oldB.Clone().RecomputeKey()
	if keyA == "" || keyB == "" || keyA == keyB {
		t.Fatalf("fixture canonical keys not distinct: A=%q B=%q", keyA, keyB)
	}
	// The target stores a legacy snapshot B under the address key A while canonical B is free.
	oldBJSON, err := json.Marshal(oldB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 10)`,
		keyA, string(oldBJSON),
	); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs:    []*model.Config{},
		Favorites: []model.Favorite{
			{Key: keyA, Channel: chA, Seq: 0, CreatedAt: time.Unix(100, 0)},
			{Key: keyB, Channel: newB, Seq: 1, CreatedAt: time.Unix(101, 0)},
		},
		UserProxies: []model.UserProxy{},
	})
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
		t.Fatalf("favorites after merge = %d (%+v), want 3", len(favorites), favorites)
	}
	byKey := make(map[string]model.Favorite, len(favorites))
	for _, fav := range favorites {
		byKey[fav.Key] = fav
	}
	if fav, ok := byKey[keyA]; !ok || fav.Channel[model.KeyName] != "Favorite A" {
		t.Fatalf("incoming canonical A missing: %+v", byKey)
	}
	if fav, ok := byKey[keyB]; !ok || fav.Channel[model.KeyTvgLogo] != "https://logo.example/new.png" {
		t.Fatalf("incoming canonical B missing: %+v", byKey)
	}
	if fav, ok := byKey[keyB+"#legacy:0"]; !ok || fav.Channel[model.KeyTvgLogo] != "https://logo.example/old.png" {
		t.Fatalf("preserved legacy B missing: %+v", byKey)
	}
}

// TestWave5Review5FusionLocalPrimaryMigratesCheckpoint covers Review #5 finding 6. Locality must
// follow the player's playback target (the explicit Fusion video member when Fusion is active)
// and must be checked before the MediaID branch.
func TestWave5Review5FusionLocalPrimaryMigratesCheckpoint(t *testing.T) {
	t.Run("network fusion video with local primary", func(t *testing.T) {
		ch := model.Channel{
			model.KeyName:        "Fusion Local Primary",
			model.KeyURL:         "/tmp/primary.mp4",
			model.KeyFusionVideo: "https://fusion.example/video.m3u8",
			model.KeyFusionAudio: "https://fusion.example/audio.m3u8",
			model.KeyHTTPHeader:  "X-Token=",
		}
		fusion := ch.FusionIdentity()
		if fusion == "" {
			t.Fatal("fixture has no Fusion identity")
		}
		legacyID := fusion
		currentID := fusion + "\x00" + ch.RequestHeaderIdentity()
		if currentID == legacyID {
			t.Fatal("fixture has no header identity")
		}
		channelsJSON, err := json.Marshal([]model.Channel{ch})
		if err != nil {
			t.Fatal(err)
		}
		dbPath := seedProgressDB(t, legacyID, func(st *Store) {
			if _, err := st.db.Exec(
				`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
				 VALUES ('cfg-fusion-local', 'Fusion Local', 'remote', ?, 1, 1)`,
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

	t.Run("local fusion target skips media id", func(t *testing.T) {
		ch := model.Channel{
			model.KeyName:        "Fusion Local Target",
			model.KeyURL:         "https://fusion.example/main.m3u8",
			model.KeyFusionVideo: "/tmp/video.mp4",
			model.KeyFusionAudio: "/tmp/audio.mp4",
			model.KeyHTTPHeader:  "X-Token=",
			model.KeyMediaID:     "media-local-1",
			model.KeyIsFusion:    "1",
		}
		base := "media:" + ch.MediaID()
		legacyID := base
		currentID := base + "\x00" + ch.RequestHeaderIdentity()
		if currentID == legacyID {
			t.Fatal("fixture has no header identity")
		}
		channelsJSON, err := json.Marshal([]model.Channel{ch})
		if err != nil {
			t.Fatal(err)
		}
		dbPath := seedProgressDB(t, legacyID, func(st *Store) {
			if _, err := st.db.Exec(
				`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
				 VALUES ('cfg-fusion-media', 'Fusion Media', 'remote', ?, 1, 1)`,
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
		// A local Fusion target never yields a network checkpoint, so the row must stay put.
		if _, ok, err := st.GetPlaybackProgress(legacyID); err != nil || !ok {
			t.Fatalf("local fusion checkpoint disappeared: ok=%v err=%v", ok, err)
		}
		if _, ok, err := st.GetPlaybackProgress(currentID); err != nil || ok {
			t.Fatalf("local fusion checkpoint was re-keyed to the network media ID: ok=%v err=%v", ok, err)
		}
	})
}

// TestWave5Review5QuickPlayProxyTrailingSlashRestores covers Review #5 finding 7. Quick Play and
// channel proxies accept one optional trailing root slash, so export and restore must agree.
func TestWave5Review5QuickPlayProxyTrailingSlashRestores(t *testing.T) {
	history := `[{"id":"quick-1","name":"Quick","url":"https://quick.example/live.m3u8","httpProxy":"http://proxy.example:8080/"}]`
	proxyCh := model.Channel{
		model.KeyName:        "Proxy Channel",
		model.KeyURL:         "https://proxy-channel.example/live.m3u8",
		model.KeyHTTPProxy:   "http://proxy.example:8080/",
		model.KeySOCKS5Proxy: "socks5://proxy.example:1080/",
	}

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSetting(quickPlaySettingKey, history); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ToggleFavorite(proxyCh); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExportBackup(); err != nil {
		t.Fatalf("export with a trailing-slash proxy = %v", err)
	}

	raw, err := json.Marshal(BackupPayload{
		Version:     currentBackupVersion,
		ExportedAt:  time.Now().UTC(),
		Settings:    map[string]string{quickPlaySettingKey: history},
		Configs:     []*model.Config{},
		Favorites:   []model.Favorite{{Key: proxyCh.Clone().RecomputeKey(), Channel: proxyCh, Seq: 0, CreatedAt: time.Unix(100, 0)}},
		UserProxies: []model.UserProxy{},
	})
	if err != nil {
		t.Fatal(err)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("import with a trailing-slash proxy = %v", err)
	}
}

// TestWave5Review5LegacySlotHoleReusesExistingSlot covers Review #5 finding 8. A free
// #legacy:0 slot must not shadow the identical snapshot already stored in #legacy:1.
func TestWave5Review5LegacySlotHoleReusesExistingSlot(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	occupant := model.Channel{
		model.KeyName:  "Slot Occupant",
		model.KeyURL:   "https://slot.example/occupant.m3u8",
		model.KeyTvgID: "slot-occupant",
	}
	if _, err := st.ToggleFavorite(occupant); err != nil {
		t.Fatal(err)
	}
	occupantKey := occupant.Clone().RecomputeKey()

	incomingCanonical := model.Channel{
		model.KeyName:  "Slot Incoming",
		model.KeyURL:   "https://slot.example/incoming.m3u8",
		model.KeyTvgID: "slot-incoming-canonical",
	}
	incomingLegacy := incomingCanonical.Clone()
	incomingLegacy[model.KeyTvgID] = "slot-incoming-legacy"
	canonicalKey := incomingCanonical.Clone().RecomputeKey()
	if canonicalKey == "" || canonicalKey == occupantKey {
		t.Fatalf("fixture canonical keys not distinct: incoming=%q occupant=%q", canonicalKey, occupantKey)
	}
	// Occupy the first legacy slot with a different record so the first merge rehomes the
	// incoming legacy snapshot to #legacy:1.
	other := model.Channel{
		model.KeyName:  "Other Slot",
		model.KeyURL:   "https://slot.example/other.m3u8",
		model.KeyTvgID: "slot-other",
	}
	otherJSON, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 10)`,
		canonicalKey+"#legacy:0", string(otherJSON),
	); err != nil {
		t.Fatal(err)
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
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("first merge = %v", err)
	}
	if _, err := st.db.Exec(`DELETE FROM favorites WHERE key = ?`, canonicalKey+"#legacy:0"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("second merge = %v", err)
	}

	favorites, err := st.ListFavorites()
	if err != nil {
		t.Fatal(err)
	}
	byKey := make(map[string]model.Favorite, len(favorites))
	for _, fav := range favorites {
		byKey[fav.Key] = fav
	}
	if _, ok := byKey[canonicalKey+"#legacy:0"]; ok {
		t.Fatalf("repeated merge duplicated the rehomed favorite into the free slot: %+v", byKey)
	}
	rehomed, ok := byKey[canonicalKey+"#legacy:1"]
	if !ok || rehomed.Channel[model.KeyTvgID] != "slot-incoming-legacy" {
		t.Fatalf("rehomed favorite missing from #legacy:1: %+v", byKey)
	}
	if len(favorites) != 3 {
		t.Fatalf("favorites after repeated merge = %d (%+v), want 3", len(favorites), favorites)
	}
}

// TestWave5Review5ReKeyLeavesLocalDestinationRow covers Review #5 finding 9. A local
// destination checkpoint must never be overwritten or dropped, and its network source row must
// survive untouched.
func TestWave5Review5ReKeyLeavesLocalDestinationRow(t *testing.T) {
	ch := model.Channel{
		model.KeyName:       "Local Destination",
		model.KeyURL:        "https://local-destination.example/live.m3u8",
		model.KeyHTTPHeader: "X-Token=",
	}
	legacyID, currentID := networkProgressIDFixtures(t, ch)
	channelsJSON, err := json.Marshal([]model.Channel{ch})
	if err != nil {
		t.Fatal(err)
	}
	dbPath := seedProgressDB(t, legacyID, func(st *Store) {
		if _, err := st.db.Exec(
			`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
			 VALUES ('cfg-local-dest', 'Local Dest', 'remote', ?, 1, 1)`,
			string(channelsJSON),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at) VALUES (?, 'local', 5, 50, 9999)`,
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

	progress, ok, err := st.GetPlaybackProgress(legacyID)
	if err != nil || !ok || progress.Kind != "network" || progress.PositionSec != 42.5 {
		t.Fatalf("network source row = %+v, %v, %v; want it preserved at %q", progress, ok, err, legacyID)
	}
	local, ok, err := st.GetPlaybackProgress(currentID)
	if err != nil || !ok || local.Kind != "local" || local.PositionSec != 5 {
		t.Fatalf("local destination row = %+v, %v, %v; want it untouched at %q", local, ok, err, currentID)
	}
}

// TestWave5Review5NormalizeEPGURLRejectsEncodedTraversal covers Review #5 finding 10. A path
// normalization that leaves the URL unchanged must still pass the shared restore validation.
func TestWave5Review5NormalizeEPGURLRejectsEncodedTraversal(t *testing.T) {
	const raw = "https://example.test/a%2F..%2Fguide.xml"
	if err := ValidateBackupEPGURL(raw); err == nil {
		t.Fatal("fixture URL must be rejected by the restore validator")
	}
	if normalized, err := NormalizeBackupEPGURL(raw); err == nil {
		t.Fatalf("NormalizeBackupEPGURL(%q) = %q, nil; want the validator's error", raw, normalized)
	}
	// A URL whose literal dot segments normalize cleanly still round-trips.
	normalized, err := NormalizeBackupEPGURL("https://example.test/a/b/../guide.xml")
	if err != nil || normalized != "https://example.test/a/guide.xml" {
		t.Fatalf("NormalizeBackupEPGURL(clean) = %q, %v", normalized, err)
	}
}

// TestWave5Review5ExportEnvelopeVersion covers Review #5 finding 11. Exports emitting the
// checkpoint identity field advertise envelope version 2, while version 1 backups still restore.
func TestWave5Review5ExportEnvelopeVersion(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Version                   int `json:"version"`
		CheckpointIdentityVersion int `json:"checkpointIdentityVersion"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Version != 2 {
		t.Fatalf("exported envelope version = %d, want 2", envelope.Version)
	}
	if envelope.CheckpointIdentityVersion != checkpointIdentityVersion {
		t.Fatalf("exported checkpoint identity version = %d, want %d", envelope.CheckpointIdentityVersion, checkpointIdentityVersion)
	}
	if !strings.Contains(string(raw), `"version": 2`) {
		t.Fatalf("serialized backup does not advertise version 2: %.80s", raw)
	}

	legacy := `{"version": 1, "exportedAt": "2026-01-01T00:00:00Z", "settings": {}, "configs": [], "favorites": [], "userProxies": []}`
	if _, err := st.ImportBackup([]byte(legacy), BackupRestoreReplace); err != nil {
		t.Fatalf("version 1 backup no longer restores: %v", err)
	}
}

// TestWave5Review5SettingsVersionCachedAcrossHandles covers the cached-atomic optimization from
// Review #5. SettingsVersion must answer without touching this handle's SQLite connection while
// still observing a mutation committed by another handle on the same database.
func TestWave5Review5SettingsVersionCachedAcrossHandles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings-cache.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(path)
	if err != nil {
		a.Close()
		t.Fatal(err)
	}
	defer b.Close()

	proxy, err := a.SaveUserProxy(model.UserProxy{ID: "proxy-cache", Type: "HTTP", Host: "127.0.0.1", Port: "8080"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetSetting(uiStateSettingKey, `{"sidebarWidth":300}`); err != nil {
		t.Fatal(err)
	}
	ownRev := a.SettingsVersion()
	if ownRev == 0 {
		t.Fatal("settings revision did not advance")
	}
	// Take this handle's SQLite connection away: SettingsVersion must answer from the cache.
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}
	if got := a.SettingsVersion(); got != ownRev {
		t.Fatalf("cached settings revision = %d, want %d without SQLite access", got, ownRev)
	}

	if err := b.DeleteUserProxy(proxy.ID); err != nil {
		t.Fatal(err)
	}
	want := b.SettingsVersion()
	if want <= ownRev {
		t.Fatalf("second handle revision = %d, want > %d", want, ownRev)
	}
	if got := a.SettingsVersion(); got != want {
		t.Fatalf("first handle cached revision = %d, want the shared %d", got, want)
	}
}
