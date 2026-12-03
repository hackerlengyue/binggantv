package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// TestWave5Review7MergeV1PreservesHeaderlessCheckpoint covers Review #7 finding 1. A headerless
// stream's checkpoint lives at the bare ID, which is also the pre-upgrade ID of an X-Token=
// route. After Recently Played (the only snapshot naming the headerless stream) is cleared, a v1
// merge must resolve its incoming row to the scoped canonical ID and compare timestamps there:
// the headerless checkpoint stays at the bare ID, and the scoped route receives the backup
// checkpoint whether the backup row is newer or older.
func TestWave5Review7MergeV1PreservesHeaderlessCheckpoint(t *testing.T) {
	const rawURL = "https://review7-headerless.example/live.m3u8"
	headerless := model.Channel{model.KeyName: "Review 7 Headerless", model.KeyURL: rawURL}
	scoped := model.Channel{
		model.KeyName:       "Review 7 Scoped",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	legacyID, currentID := networkProgressIDFixtures(t, scoped)
	if legacyID != "net:"+rawURL {
		t.Fatalf("fixture legacy ID = %q, want the bare headerless address", legacyID)
	}

	backup := func(updated time.Time) []byte {
		t.Helper()
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-review7-headerless",
				Title:     "Review 7 Headerless",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{scoped},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{{
				ID: legacyID, Kind: "network", PositionSec: 42, DurationSec: 600, UpdatedAt: updated,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	for _, tc := range []struct {
		name       string
		backupAt   time.Time
		savedAt    time.Time
		backupDesc string
	}{
		{"newer backup row", time.Unix(9000, 0), time.Unix(5000, 0), "newer"},
		{"older backup row", time.Unix(3000, 0), time.Unix(5000, 0), "older"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.SavePlaybackProgress(model.PlaybackProgress{
				ID: legacyID, Kind: "network", PositionSec: 11, DurationSec: 600, UpdatedAt: tc.savedAt,
			}); err != nil {
				t.Fatal(err)
			}
			if err := st.RecordRecentlyPlayed("", headerless, 10); err != nil {
				t.Fatal(err)
			}
			if err := st.ClearRecentlyPlayed(); err != nil {
				t.Fatal(err)
			}

			if _, err := st.ImportBackup(backup(tc.backupAt), BackupRestoreMerge); err != nil {
				t.Fatalf("merge restore = %v", err)
			}

			dest, ok, err := st.GetPlaybackProgress(legacyID)
			if err != nil || !ok || dest.Kind != "network" || dest.PositionSec != 11 {
				t.Fatalf("headerless checkpoint at %q = %+v, present=%v, err=%v; want the destination position 11 preserved",
					legacyID, dest, ok, err)
			}
			scopedProgress, ok, err := st.GetPlaybackProgress(currentID)
			if err != nil || !ok || scopedProgress.PositionSec != 42 {
				t.Fatalf("scoped checkpoint at %q = %+v, present=%v, err=%v; want the %s backup position 42",
					currentID, scopedProgress, ok, err, tc.backupDesc)
			}
		})
	}
}

// TestWave5Review7MergeV1BlocksChainedMoves covers Review #7 finding 2. Planned moves must be
// resolved for the whole batch: a blocked B -> C stays at B, so A -> B must be blocked too
// instead of collapsing the two incoming checkpoints into one. A destination row at B that the
// same merge supersedes must be deleted before any upsert writes B, or its later delete erases
// the checkpoint A just wrote there.
func TestWave5Review7MergeV1BlocksChainedMoves(t *testing.T) {
	const rawURL = "https://review7-chain.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Review 7 Chain A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Review 7 Chain B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	bareID := "net:" + rawURL
	idAfterA := bareID + "\x00" + routeA.RequestHeaderIdentity()
	idAfterB := bareID + "\x00" + routeB.RequestHeaderIdentity()
	if routeB.LegacyRequestHeaderIdentity() == "" || idAfterA != bareID+"\x00"+routeB.LegacyRequestHeaderIdentity() {
		t.Fatalf("fixture is not a move chain: B legacy identity = %q", routeB.LegacyRequestHeaderIdentity())
	}

	backup := func(t *testing.T) []byte {
		t.Helper()
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-review7-chain",
				Title:     "Review 7 Chain",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{routeA, routeB},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: bareID, Kind: "network", PositionSec: 20, DurationSec: 100, UpdatedAt: time.Unix(2000, 0)},
				{ID: idAfterA, Kind: "network", PositionSec: 30, DurationSec: 100, UpdatedAt: time.Unix(3000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("local blocker keeps both checkpoints", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'local', 5, 50, 5000)`,
			idAfterB,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(backup(t), BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}

		check := func(id, kind string, position float64) {
			t.Helper()
			progress, ok, err := st.GetPlaybackProgress(id)
			if err != nil || !ok || progress.Kind != kind || progress.PositionSec != position {
				t.Fatalf("progress at %q = %+v, present=%v, err=%v; want kind %q position %v",
					id, progress, ok, err, kind, position)
			}
		}
		check(bareID, "network", 20)
		check(idAfterA, "network", 30)
		check(idAfterB, "local", 5)
	})

	t.Run("superseded destination row is deleted before upserts", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		// An older destination checkpoint sits at B, the address A's incoming checkpoint moves
		// to and B's incoming checkpoint moves away from.
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'network', 7, 50, 1000)`,
			idAfterA,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(backup(t), BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}

		// A's checkpoint must survive the address handoff: B's incoming row is newer than the
		// destination row and vacates it before A's upsert lands.
		atB, ok, err := st.GetPlaybackProgress(idAfterA)
		if err != nil || !ok || atB.PositionSec != 20 {
			t.Fatalf("checkpoint at %q = %+v, present=%v, err=%v; want A's position 20", idAfterA, atB, ok, err)
		}
		atC, ok, err := st.GetPlaybackProgress(idAfterB)
		if err != nil || !ok || atC.PositionSec != 30 {
			t.Fatalf("checkpoint at %q = %+v, present=%v, err=%v; want B's position 30", idAfterB, atC, ok, err)
		}
	})
}

// TestWave5Review7MergeV1ProtectsNonNetworkCheckpoints covers Review #7 finding 3. Header-based
// moves apply only to incoming network rows, and a local destination checkpoint is protected
// both at its own address and at the canonical address a network row resolves to.
func TestWave5Review7MergeV1ProtectsNonNetworkCheckpoints(t *testing.T) {
	const rawURL = "https://review7-local.example/live.m3u8"
	ch := model.Channel{
		model.KeyName:       "Review 7 Local",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	legacyID, currentID := networkProgressIDFixtures(t, ch)

	backup := func(t *testing.T) []byte {
		t.Helper()
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-review7-local",
				Title:     "Review 7 Local",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{ch},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: legacyID, Kind: "local", PositionSec: 9, DurationSec: 90, UpdatedAt: time.Unix(9000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("incoming local row is not re-keyed", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.ImportBackup(backup(t), BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}
		local, ok, err := st.GetPlaybackProgress(legacyID)
		if err != nil || !ok || local.Kind != "local" || local.PositionSec != 9 {
			t.Fatalf("local checkpoint at %q = %+v, present=%v, err=%v; want it kept at its own ID",
				legacyID, local, ok, err)
		}
		if _, ok, err := st.GetPlaybackProgress(currentID); err != nil || ok {
			t.Fatalf("local checkpoint was re-keyed to %q: present=%v err=%v", currentID, ok, err)
		}
	})

	t.Run("destination local row survives a newer network row", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'local', 5, 50, 100)`,
			legacyID,
		); err != nil {
			t.Fatal(err)
		}
		// Same incoming row, now a newer network checkpoint.
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-review7-local-network",
				Title:     "Review 7 Local Network",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{ch},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: legacyID, Kind: "network", PositionSec: 42, DurationSec: 100, UpdatedAt: time.Unix(9000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}
		local, ok, err := st.GetPlaybackProgress(legacyID)
		if err != nil || !ok || local.Kind != "local" || local.PositionSec != 5 {
			t.Fatalf("destination local row at %q = %+v, present=%v, err=%v; want it preserved",
				legacyID, local, ok, err)
		}
		network, ok, err := st.GetPlaybackProgress(currentID)
		if err != nil || !ok || network.Kind != "network" || network.PositionSec != 42 {
			t.Fatalf("network checkpoint at %q = %+v, present=%v, err=%v; want position 42",
				currentID, network, ok, err)
		}
	})
}

// TestWave5Review7SettingsVersionReplacedFileGetsFreshCounter covers Review #7 finding 5. The
// cache entry must hold the identity of the file that existed when it was registered. On Windows
// os.Stat defers reading the volume/file index until os.SameFile first compares it, so
// registering a path, replacing the file, and registering it again let both sides lazily read
// the replacement and reuse the old database's counter. The identity is now captured from an
// opened handle at registration time. The replacement uses remove+rename so the test also runs
// on Windows, where renaming over an existing file is not supported.
func TestWave5Review7SettingsVersionReplacedFileGetsFreshCounter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	if err := os.WriteFile(path, []byte("old database"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldVersion, oldKey := sharedSettingsVersion(path, false)
	defer releaseSettingsVersion(oldKey)
	oldVersion.Store(7)

	replacement := filepath.Join(dir, "replacement.db")
	if err := os.WriteFile(replacement, []byte("new database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove old database: %v", err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Skipf("filesystem cannot replace a file in place: %v", err)
	}
	freshVersion, freshKey := sharedSettingsVersion(path, false)
	defer releaseSettingsVersion(freshKey)
	if freshVersion == oldVersion || freshKey == oldKey {
		t.Fatalf("replaced database reused the old counter (key %q)", freshKey)
	}
	if got := freshVersion.Load(); got != 0 {
		t.Fatalf("fresh counter = %d, want 0", got)
	}
	freshVersion.Store(2)
	if got := oldVersion.Load(); got != 7 {
		t.Fatalf("old counter was reset in place: %d, want 7", got)
	}
}

// TestWave5Review7SettingsFileIdentityIsEager pins the eager-capture contract of finding 5: the
// identity a registration stores must still describe the file that existed then, even after the
// path is replaced. A path-based lazy stat (the Windows os.Stat implementation) resolves both
// sides to the replacement and fails this check on Windows.
func TestWave5Review7SettingsFileIdentityIsEager(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.db")
	if err := os.WriteFile(path, []byte("old database"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldInfo := settingsFileIdentity(path)
	if oldInfo == nil {
		t.Fatal("settingsFileIdentity returned nil for an existing file")
	}
	replacement := filepath.Join(dir, "replacement.db")
	if err := os.WriteFile(replacement, []byte("new database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove old database: %v", err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Skipf("filesystem cannot replace a file in place: %v", err)
	}
	freshInfo := settingsFileIdentity(path)
	if freshInfo == nil {
		t.Fatal("settingsFileIdentity returned nil for the replacement file")
	}
	if os.SameFile(oldInfo, freshInfo) {
		t.Fatal("identity captured at registration changed after the path was replaced")
	}
}

// TestWave5Review8ChainedMergePreservesNewerUnownedCanonicalRow verifies Review #8 finding 1:
// in a v1 merge with moves A -> B -> C (incoming timestamps 2000 and 3000) and an unowned
// destination checkpoint at B with timestamp 2500, the destination row at B must not be deleted
// without positive ownership evidence for B -> C; incoming A compares timestamps at B and keeps 25.
func TestWave5Review8ChainedMergePreservesNewerUnownedCanonicalRow(t *testing.T) {
	const rawURL = "https://review8-chain.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Review 8 Chain A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Review 8 Chain B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	bareID := "net:" + rawURL
	idAfterA := bareID + "\x00" + routeA.RequestHeaderIdentity()
	idAfterB := bareID + "\x00" + routeB.RequestHeaderIdentity()

	raw, err := json.Marshal(BackupPayload{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        "cfg-review8-chain",
			Title:     "Review 8 Chain",
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  []model.Channel{routeA, routeB},
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:   []model.Favorite{},
		UserProxies: []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{
			{ID: bareID, Kind: "network", PositionSec: 20, DurationSec: 100, UpdatedAt: time.Unix(2000, 0)},
			{ID: idAfterA, Kind: "network", PositionSec: 30, DurationSec: 100, UpdatedAt: time.Unix(3000, 0)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, 'network', 25, 100, 2500)`,
		idAfterA,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge restore = %v", err)
	}

	atB, ok, err := st.GetPlaybackProgress(idAfterA)
	if err != nil || !ok || atB.PositionSec != 25 {
		t.Fatalf("checkpoint at B (%q) = %+v, ok=%v, err=%v; want preserved position 25", idAfterA, atB, ok, err)
	}
	atC, ok, err := st.GetPlaybackProgress(idAfterB)
	if err != nil || !ok || atC.PositionSec != 30 {
		t.Fatalf("checkpoint at C (%q) = %+v, ok=%v, err=%v; want position 30", idAfterB, atC, ok, err)
	}
}

// TestWave5Review8BlockedMovePreservesClaimedHeaderlessCheckpoint verifies Review #8 finding 2:
// when destination history claims the bare source address via a headerless route AND also holds
// an X-Token= route, a blocked v1 move for X-Token= must not overwrite the live headerless
// checkpoint at the bare address.
func TestWave5Review8BlockedMovePreservesClaimedHeaderlessCheckpoint(t *testing.T) {
	const rawURL = "https://review8-blocked.example/live.m3u8"
	headerless := model.Channel{
		model.KeyName: "Headerless",
		model.KeyURL:  rawURL,
	}
	eqRoute := model.Channel{
		model.KeyName:       "Eq Route",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	colonRoute := model.Channel{
		model.KeyName:       "Colon Route",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:",
	}
	bareID := "net:" + rawURL
	scopedID := bareID + "\x00" + eqRoute.RequestHeaderIdentity()
	if scopedID != bareID+"\x00"+colonRoute.RequestHeaderIdentity() {
		t.Fatalf("expected X-Token= and X-Token: to share canonical ID")
	}

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.RecordRecentlyPlayed("", headerless, 10); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordRecentlyPlayed("", eqRoute, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, 'network', 11, 100, 1000)`,
		bareID,
	); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(BackupPayload{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        "cfg-review8-blocked",
			Title:     "Review 8 Blocked",
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  []model.Channel{eqRoute, colonRoute},
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:   []model.Favorite{},
		UserProxies: []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{
			{ID: bareID, Kind: "network", PositionSec: 42, DurationSec: 100, UpdatedAt: time.Unix(2000, 0)},
			{ID: scopedID, Kind: "network", PositionSec: 99, DurationSec: 100, UpdatedAt: time.Unix(2000, 0)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge restore = %v", err)
	}
	atBare, ok, err := st.GetPlaybackProgress(bareID)
	if err != nil || !ok || atBare.PositionSec != 11 {
		t.Fatalf("headerless checkpoint at %q = %+v, ok=%v, err=%v; want preserved position 11", bareID, atBare, ok, err)
	}
	atScoped, ok, err := st.GetPlaybackProgress(scopedID)
	if err != nil || !ok || atScoped.PositionSec != 99 {
		t.Fatalf("scoped checkpoint at %q = %+v, ok=%v, err=%v; want position 99", scopedID, atScoped, ok, err)
	}
}

// TestWave5Review9LegacyOwnershipAllowsOwnedUpdateAndChainVacate verifies Review #9 finding 1:
// when the destination catalogue unambiguously maps a legacy address to the incoming route's
// current ID (and no destination route claims that legacy address as its current ID),
//  1. a blocked newer incoming checkpoint updates the destination's owned legacy row, and
//  2. in an A -> B -> C chain where destination only owns B -> C, the newer incoming B vacates
//     the destination's stale legacy row at B so A can be restored at B.
func TestWave5Review9LegacyOwnershipAllowsOwnedUpdateAndChainVacate(t *testing.T) {
	t.Run("blocked newer checkpoint updates destination-owned legacy row", func(t *testing.T) {
		const rawURL = "https://review9-blocked-owned.example/live.m3u8"
		route := model.Channel{
			model.KeyName:       "Owned Route",
			model.KeyURL:        rawURL,
			model.KeyHTTPHeader: "X-Token=",
		}
		legacyID, currentID := networkProgressIDFixtures(t, route)

		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.RecordRecentlyPlayed("", route, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'network', 15, 600, 1000), (?, 'local', 77, 600, 1000)`,
			legacyID, currentID,
		); err != nil {
			t.Fatal(err)
		}

		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-review9-owned",
				Title:     "Review 9 Owned",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{route},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: legacyID, Kind: "network", PositionSec: 88, DurationSec: 600, UpdatedAt: time.Unix(2000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}

		atLegacy, ok, err := st.GetPlaybackProgress(legacyID)
		if err != nil || !ok || atLegacy.PositionSec != 88 {
			t.Fatalf("owned legacy checkpoint at %q = %+v, ok=%v, err=%v; want updated position 88", legacyID, atLegacy, ok, err)
		}
		atCurrent, ok, err := st.GetPlaybackProgress(currentID)
		if err != nil || !ok || atCurrent.Kind != "local" || atCurrent.PositionSec != 77 {
			t.Fatalf("local blocker at %q = %+v, ok=%v, err=%v; want preserved local position 77", currentID, atCurrent, ok, err)
		}
	})

	t.Run("chained move vacates destination-owned stale legacy B so A lands at B", func(t *testing.T) {
		const rawURL = "https://review9-chain-owned.example/live.m3u8"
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
		idA, idB := networkProgressIDFixtures(t, routeA)
		legacyB, idC := networkProgressIDFixtures(t, routeB)
		if legacyB != idB {
			t.Fatalf("expected chained fixture A->B->C, got A=%q B=%q legacyB=%q C=%q", idA, idB, legacyB, idC)
		}

		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		// Destination owns B -> C (not A -> B) and holds a stale legacy row at B (ts=2500).
		if err := st.RecordRecentlyPlayed("", routeB, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'network', 55, 600, 2500)`,
			idB,
		); err != nil {
			t.Fatal(err)
		}

		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-review9-chain",
				Title:     "Review 9 Chain",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{routeA, routeB},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(2000, 0)},
				{ID: idB, Kind: "network", PositionSec: 90, DurationSec: 600, UpdatedAt: time.Unix(3000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}

		atB, ok, err := st.GetPlaybackProgress(idB)
		if err != nil || !ok || atB.PositionSec != 20 {
			t.Fatalf("checkpoint at B (%q) = %+v, ok=%v, err=%v; want incoming A position 20", idB, atB, ok, err)
		}
		atC, ok, err := st.GetPlaybackProgress(idC)
		if err != nil || !ok || atC.PositionSec != 90 {
			t.Fatalf("checkpoint at C (%q) = %+v, ok=%v, err=%v; want incoming B position 90", idC, atC, ok, err)
		}
	})
}

// TestWave5Review9AmbiguousV1CheckpointPreservesLiveHeaderless verifies Review #9 finding 2:
// when a v1 backup contains two distinct routes sharing a legacy ID (X-Token= and Y-Token=)
// plus a newer checkpoint at that shared legacy ID, merging must preserve an existing
// destination headerless checkpoint at that address.
func TestWave5Review9AmbiguousV1CheckpointPreservesLiveHeaderless(t *testing.T) {
	const rawURL = "https://review9-ambiguous.example/live.m3u8"
	routeX := model.Channel{
		model.KeyName:       "Route X",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeY := model.Channel{
		model.KeyName:       "Route Y",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "Y-Token=",
	}
	legacyX, curX := networkProgressIDFixtures(t, routeX)
	legacyY, curY := networkProgressIDFixtures(t, routeY)
	if legacyX != legacyY || curX == curY {
		t.Fatalf("expected shared legacy ID with distinct current IDs: X=(%q->%q) Y=(%q->%q)", legacyX, curX, legacyY, curY)
	}

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SavePlaybackProgress(model.PlaybackProgress{
		ID: legacyX, Kind: "network", PositionSec: 11, DurationSec: 600, UpdatedAt: time.Unix(1000, 0),
	}); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(BackupPayload{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        "cfg-review9-ambiguous",
			Title:     "Review 9 Ambiguous",
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  []model.Channel{routeX, routeY},
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:   []model.Favorite{},
		UserProxies: []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{
			{ID: legacyX, Kind: "network", PositionSec: 42, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge restore = %v", err)
	}

	atLegacy, ok, err := st.GetPlaybackProgress(legacyX)
	if err != nil || !ok || atLegacy.PositionSec != 11 {
		t.Fatalf("headerless checkpoint at %q = %+v, ok=%v, err=%v; want preserved position 11", legacyX, atLegacy, ok, err)
	}
	if _, ok, err := st.GetPlaybackProgress(curX); err != nil || ok {
		t.Fatalf("unexpected checkpoint moved to %q: ok=%v err=%v", curX, ok, err)
	}
	if _, ok, err := st.GetPlaybackProgress(curY); err != nil || ok {
		t.Fatalf("unexpected checkpoint moved to %q: ok=%v err=%v", curY, ok, err)
	}
}

// TestWave5Review10RelocatesDestinationOwnedLegacyRowOnCompetingWrite verifies Review #10 P2:
// when a pre-v2 merge writes a competing checkpoint to an address holding a destination-owned
// legacy row (B -> C), the destination row is relocated to C (winning by timestamp if newer,
// or saved even when the backup has no checkpoint for B/C) and B is vacated cleanly; if C is
// blocked by a local checkpoint, B is preserved and the competing write is blocked.
func TestWave5Review10RelocatesDestinationOwnedLegacyRowOnCompetingWrite(t *testing.T) {
	const rawURL = "https://review10-reloc.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Route A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Route B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	idA, idB := networkProgressIDFixtures(t, routeA)
	legacyB, idC := networkProgressIDFixtures(t, routeB)
	if legacyB != idB {
		t.Fatalf("expected A->B->C chain, got A=%q B=%q legacyB=%q C=%q", idA, idB, legacyB, idC)
	}

	t.Run("newer destination legacy B wins at C over older backup B while A lands at B", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.RecordRecentlyPlayed("", routeB, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'network', 55, 600, 4000)`,
			idB,
		); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-r10-1",
				Title:     "R10-1",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{routeA, routeB},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
				{ID: idB, Kind: "network", PositionSec: 90, DurationSec: 600, UpdatedAt: time.Unix(3000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}
		atB, ok, err := st.GetPlaybackProgress(idB)
		if err != nil || !ok || atB.PositionSec != 20 {
			t.Fatalf("B = %+v, ok=%v, err=%v; want 20", atB, ok, err)
		}
		atC, ok, err := st.GetPlaybackProgress(idC)
		if err != nil || !ok || atC.PositionSec != 55 {
			t.Fatalf("C = %+v, ok=%v, err=%v; want destination's newer 55", atC, ok, err)
		}
	})

	t.Run("backup with only A->B relocates destination legacy B to C", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.RecordRecentlyPlayed("", routeB, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'network', 55, 600, 4000)`,
			idB,
		); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-r10-2",
				Title:     "R10-2",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{routeA},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}
		atB, ok, err := st.GetPlaybackProgress(idB)
		if err != nil || !ok || atB.PositionSec != 20 {
			t.Fatalf("B = %+v, ok=%v, err=%v; want 20", atB, ok, err)
		}
		atC, ok, err := st.GetPlaybackProgress(idC)
		if err != nil || !ok || atC.PositionSec != 55 {
			t.Fatalf("C = %+v, ok=%v, err=%v; want relocated 55", atC, ok, err)
		}
	})

	t.Run("unchanged headerless backup row relocates destination legacy A to B", func(t *testing.T) {
		headerless := model.Channel{model.KeyName: "Headerless", model.KeyURL: rawURL}
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.RecordRecentlyPlayed("", routeA, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'network', 55, 600, 4000)`,
			idA,
		); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-r10-3",
				Title:     "R10-3",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{headerless},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}
		atA, ok, err := st.GetPlaybackProgress(idA)
		if err != nil || !ok || atA.PositionSec != 20 {
			t.Fatalf("A = %+v, ok=%v, err=%v; want headerless 20", atA, ok, err)
		}
		atB, ok, err := st.GetPlaybackProgress(idB)
		if err != nil || !ok || atB.PositionSec != 55 {
			t.Fatalf("B = %+v, ok=%v, err=%v; want relocated destination legacy 55", atB, ok, err)
		}
	})

	t.Run("blocked destination relocation preserves B and blocks competing A->B", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.RecordRecentlyPlayed("", routeB, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, 'network', 55, 600, 4000), (?, 'local', 77, 600, 1000)`,
			idB, idC,
		); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-r10-4",
				Title:     "R10-4",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{routeA},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge restore = %v", err)
		}
		atA, ok, err := st.GetPlaybackProgress(idA)
		if err != nil || !ok || atA.PositionSec != 20 {
			t.Fatalf("A = %+v, ok=%v, err=%v; want blocked incoming A preserved at A (20)", atA, ok, err)
		}
		atB, ok, err := st.GetPlaybackProgress(idB)
		if err != nil || !ok || atB.PositionSec != 55 {
			t.Fatalf("B = %+v, ok=%v, err=%v; want destination legacy B preserved (55)", atB, ok, err)
		}
		atC, ok, err := st.GetPlaybackProgress(idC)
		if err != nil || !ok || atC.Kind != "local" || atC.PositionSec != 77 {
			t.Fatalf("C = %+v, ok=%v, err=%v; want local C preserved (77)", atC, ok, err)
		}
	})
}

// TestWave5Review11RetryBlockedMergePreservesDestinationLegacyRow verifies Review #11 P2:
// importing a blocked-relocation v1 backup twice must preserve destination's legacy row B
// even though the first import added route A -> B to the destination catalogue. Removing the
// local blocker at C and re-importing must then relocate B -> C, write A -> B, and clear the
// persisted blocked-legacy-owner record.
func TestWave5Review11RetryBlockedMergePreservesDestinationLegacyRow(t *testing.T) {
	const rawURL = "https://review11-retry.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Route A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Route B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	idA, idB := networkProgressIDFixtures(t, routeA)
	legacyB, idC := networkProgressIDFixtures(t, routeB)
	if legacyB != idB {
		t.Fatalf("expected A->B->C chain, got A=%q B=%q legacyB=%q C=%q", idA, idB, legacyB, idC)
	}

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.RecordRecentlyPlayed("", routeB, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, 'network', 55, 600, 4000), (?, 'local', 77, 600, 1000)`,
		idB, idC,
	); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(BackupPayload{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        "cfg-r11-retry",
			Title:     "R11 Retry",
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  []model.Channel{routeA},
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:   []model.Favorite{},
		UserProxies: []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{
			{ID: idA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Merge #1 and Merge #2 (retry with identical backup bytes): B must stay at 55 both times.
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge attempt %d = %v", attempt, err)
		}
		atA, ok, err := st.GetPlaybackProgress(idA)
		if err != nil || !ok || atA.PositionSec != 20 {
			t.Fatalf("attempt %d: A = %+v, ok=%v, err=%v; want 20", attempt, atA, ok, err)
		}
		atB, ok, err := st.GetPlaybackProgress(idB)
		if err != nil || !ok || atB.PositionSec != 55 {
			t.Fatalf("attempt %d: B = %+v, ok=%v, err=%v; want destination 55 preserved", attempt, atB, ok, err)
		}
		atC, ok, err := st.GetPlaybackProgress(idC)
		if err != nil || !ok || atC.Kind != "local" || atC.PositionSec != 77 {
			t.Fatalf("attempt %d: C = %+v, ok=%v, err=%v; want local 77 preserved", attempt, atC, ok, err)
		}
	}

	// Internal bookkeeping key must not leak into ListSettings / ExportBackup.
	settings, err := st.ListSettings()
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := settings[blockedLegacyProgressOwnersKey]; leaked {
		t.Fatalf("internal key %q leaked into ListSettings", blockedLegacyProgressOwnersKey)
	}

	// Remove local blocker at C and merge again: B (55) now relocates to C, A (20) lands at B,
	// and the persisted legacy-owner record is cleared.
	if err := st.DeletePlaybackProgress(idC); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge after unblocking C = %v", err)
	}
	atB, ok, err := st.GetPlaybackProgress(idB)
	if err != nil || !ok || atB.PositionSec != 20 {
		t.Fatalf("after unblock: B = %+v, ok=%v, err=%v; want A moved to B (20)", atB, ok, err)
	}
	atC, ok, err := st.GetPlaybackProgress(idC)
	if err != nil || !ok || atC.Kind != "network" || atC.PositionSec != 55 {
		t.Fatalf("after unblock: C = %+v, ok=%v, err=%v; want B relocated to C (55)", atC, ok, err)
	}
	owners, err := loadBlockedLegacyProgressOwnersTx(st.db)
	if err != nil || len(owners) != 0 {
		t.Fatalf("persisted blocked legacy owners after relocation = %v, err=%v; want empty", owners, err)
	}
}
