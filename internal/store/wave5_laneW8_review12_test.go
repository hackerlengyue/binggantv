package store

import (
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// review12ChainRoutes builds the A -> B -> C -> D request-header identity chain shared by the
// Review #12 tests. Every route's pre-upgrade ID is the previous route's current ID, so a v1
// checkpoint written under the first legacy ID moves through the whole chain.
func review12ChainRoutes(t *testing.T, rawURL string) ([]model.Channel, []string) {
	t.Helper()
	routes := []model.Channel{
		{model.KeyName: "Review 12 Chain A", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token="},
		{model.KeyName: "Review 12 Chain B", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token:\nY-Token="},
		{model.KeyName: "Review 12 Chain C", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token:\nY-Token:\nZ-Token="},
	}
	currentIDs := make([]string, 0, len(routes))
	wantLegacy := "net:" + rawURL
	for i, route := range routes {
		legacyID, currentID := networkProgressIDFixtures(t, route)
		if legacyID != wantLegacy {
			t.Fatalf("route %d legacy ID = %q, want previous current ID %q", i, legacyID, wantLegacy)
		}
		currentIDs = append(currentIDs, currentID)
		wantLegacy = currentID
	}
	return routes, currentIDs
}

func review12V1Backup(t *testing.T, rawURL, cfgID string, route model.Channel, checkpointID string, position float64, updated time.Time) []byte {
	t.Helper()
	raw, err := json.Marshal(BackupPayload{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        cfgID,
			Title:     cfgID,
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  []model.Channel{route},
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:   []model.Favorite{},
		UserProxies: []model.UserProxy{},
		PlaybackProgress: []model.PlaybackProgress{{
			ID: checkpointID, Kind: "network", PositionSec: position, DurationSec: 600, UpdatedAt: updated,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func review12RequireProgress(t *testing.T, st *Store, id, kind string, position float64) {
	t.Helper()
	got, ok, err := st.GetPlaybackProgress(id)
	if err != nil || !ok || got.Kind != kind || got.PositionSec != position {
		t.Fatalf("checkpoint %q = %+v, present=%v, err=%v; want kind %q position %v", id, got, ok, err, kind, position)
	}
}

func review12RequireAbsent(t *testing.T, st *Store, id string) {
	t.Helper()
	got, ok, err := st.GetPlaybackProgress(id)
	if err != nil || ok {
		t.Fatalf("checkpoint %q = %+v, present=%v, err=%v; want no row", id, got, ok, err)
	}
}

func review12CheckOwners(t *testing.T, label string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s blocked legacy owners = %v; want %v", label, got, want)
	}
	for id, owner := range want {
		if got[id] != owner {
			t.Fatalf("%s blocked legacy owners = %v; want %v", label, got, want)
		}
	}
}

func review12RequireOwners(t *testing.T, st *Store, want map[string]string) {
	t.Helper()
	got, err := loadBlockedLegacyProgressOwnersTx(st.db)
	if err != nil {
		t.Fatal(err)
	}
	review12CheckOwners(t, "persisted", got, want)
}

func review12LoadOwners(t *testing.T, st *Store) map[string]string {
	t.Helper()
	got, err := loadBlockedLegacyProgressOwnersTx(st.db)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func review12OwnersWithout(base map[string]string, drop ...string) map[string]string {
	out := make(map[string]string, len(base))
	for id, owner := range base {
		out[id] = owner
	}
	for _, id := range drop {
		delete(out, id)
	}
	return out
}

// review12SeedBlockedMergeDestination seeds route B's catalogue entry and a destination legacy
// row at B (55, ts 4000) blocked by a local checkpoint at C. Callers then merge the v1 backup
// that moves legacy A to B (20, ts 5000) and observe the blocked merge.
func review12SeedBlockedMergeDestination(t *testing.T, st *Store, routeB model.Channel, idB, idC string) {
	t.Helper()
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
}

func review12RequireBlockedMergeState(t *testing.T, st *Store, idA, idB, idC string) {
	t.Helper()
	review12RequireProgress(t, st, idA, "network", 20)
	review12RequireProgress(t, st, idB, "network", 55)
	review12RequireProgress(t, st, idC, "local", 77)
}

// TestWave5Review12ThreeHopRelocationRespectsBlockedCheckpoint covers Review #12 finding 1. A
// destination legacy chain B -> C -> D whose tail is blocked by a local checkpoint at D must
// block A -> B as well; the retry must not overwrite C's newer row while D stays blocked. Once
// D is removed, the whole chain relocates as one batch instead of colliding.
func TestWave5Review12ThreeHopRelocationRespectsBlockedCheckpoint(t *testing.T) {
	const rawURL = "https://review12-threehop.example/live.m3u8"
	routes, currentIDs := review12ChainRoutes(t, rawURL)
	routeA, routeB, routeC := routes[0], routes[1], routes[2]
	idA := "net:" + rawURL
	idB, idC, idD := currentIDs[0], currentIDs[1], currentIDs[2]

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// The destination catalogue knows route C and owns the legacy row C -> D; a local
	// checkpoint at D blocks that relocation.
	if err := st.RecordRecentlyPlayed("", routeC, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, 'network', 65, 600, 4000), (?, 'local', 77, 600, 1000)`,
		idC, idD,
	); err != nil {
		t.Fatal(err)
	}

	mergeB := review12V1Backup(t, rawURL, "cfg-review12-threehop-b", routeB, idB, 55, time.Unix(5000, 0))
	if _, err := st.ImportBackup(mergeB, BackupRestoreMerge); err != nil {
		t.Fatalf("merge B -> C = %v", err)
	}
	// B's move is blocked by C's own blocked relocation, so every row keeps its position.
	review12RequireProgress(t, st, idB, "network", 55)
	review12RequireProgress(t, st, idC, "network", 65)
	review12RequireProgress(t, st, idD, "local", 77)

	mergeA := review12V1Backup(t, rawURL, "cfg-review12-threehop-a", routeA, idA, 20, time.Unix(5000, 0))
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := st.ImportBackup(mergeA, BackupRestoreMerge); err != nil {
			t.Fatalf("merge A -> B attempt %d = %v", attempt, err)
		}
		review12RequireProgress(t, st, idB, "network", 55)
		review12RequireProgress(t, st, idC, "network", 65)
		review12RequireProgress(t, st, idD, "local", 77)
	}

	// Removing the local blocker lets the whole chain relocate without overwriting itself.
	if err := st.DeletePlaybackProgress(idD); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(mergeA, BackupRestoreMerge); err != nil {
		t.Fatalf("merge A -> B after unblocking D = %v", err)
	}
	review12RequireProgress(t, st, idB, "network", 20)
	review12RequireProgress(t, st, idC, "network", 55)
	review12RequireProgress(t, st, idD, "network", 65)
	review12RequireAbsent(t, st, idA)
	review12RequireOwners(t, st, nil)
}

// TestWave5Review12CanonicalMergeRetiresRetainedLegacyRow covers Review #12 finding 2. A v2
// merge writing a canonical checkpoint onto a retained legacy address must either relocate the
// retained row to its canonical ID first, or refuse the write in the same transaction;
// otherwise a later v1 retry moves the canonical checkpoint to the wrong route. Review #15 P2
// tightened the second outcome: when the retained row's canonical target is blocked, the newer
// canonical checkpoint may no longer overwrite it and retire its ownership (that silently
// dropped the retained route's checkpoint), so the merge must abort atomically instead. An
// older canonical copy that loses the timestamp merge is still accepted and keeps the ownership.
func TestWave5Review12CanonicalMergeRetiresRetainedLegacyRow(t *testing.T) {
	const rawURL = "https://review12-canonical.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Review 12 Canonical A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Review 12 Canonical B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	idA, idB := networkProgressIDFixtures(t, routeA)
	legacyB, idC := networkProgressIDFixtures(t, routeB)
	if legacyB != idB {
		t.Fatalf("expected A -> B -> C chain, got A=%q B=%q legacyB=%q C=%q", idA, idB, legacyB, idC)
	}
	mergeV1 := review12V1Backup(t, rawURL, "cfg-review12-canonical-v1", routeA, idA, 20, time.Unix(5000, 0))
	v2Backup := func(position float64, updated int64) []byte {
		t.Helper()
		raw, err := json.Marshal(BackupPayload{
			Version:    currentBackupVersion,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-review12-canonical-v2",
				Title:     "Review 12 Canonical v2",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{routeA, routeB},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{
				{ID: idB, Kind: "network", PositionSec: position, DurationSec: 600, UpdatedAt: time.Unix(updated, 0)},
			},
			CheckpointIdentityVersion: checkpointIdentityVersion,
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	v2Raw := v2Backup(80, 8000)

	blockedStore := func(t *testing.T) *Store {
		t.Helper()
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		review12SeedBlockedMergeDestination(t, st, routeB, idB, idC)
		if _, err := st.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
			st.Close()
			t.Fatalf("blocked v1 merge = %v", err)
		}
		review12RequireBlockedMergeState(t, st, idA, idB, idC)
		return st
	}

	t.Run("blocked canonical merge rejects overwriting retained row", func(t *testing.T) {
		st := blockedStore(t)
		defer st.Close()
		before := review12LoadOwners(t, st)
		if before[idB] != idC {
			t.Fatalf("blocked merge owners = %v; want B (%q) retained for C (%q)", before, idB, idC)
		}

		// Review #15 P2: the newer canonical v2 row would silently replace the retained
		// legacy row of a different route while that route's canonical target stays blocked
		// by the local checkpoint at C, dropping that route's checkpoint and ownership. The
		// merge must abort atomically instead. An older canonical copy that loses the
		// timestamp merge is still accepted (next subtest).
		if _, err := st.ImportBackup(v2Raw, BackupRestoreMerge); err == nil {
			t.Fatal("v2 merge overwrote a blocked retained legacy row; want an atomic conflict")
		}
		// The rejected merge must roll back completely.
		review12RequireProgress(t, st, idA, "network", 20)
		review12RequireProgress(t, st, idB, "network", 55)
		review12RequireProgress(t, st, idC, "local", 77)
		review12CheckOwners(t, "after rejected v2 merge", review12LoadOwners(t, st), before)
	})

	t.Run("unblocked canonical merge relocates retained row", func(t *testing.T) {
		st := blockedStore(t)
		defer st.Close()
		before := review12LoadOwners(t, st)
		if before[idB] != idC {
			t.Fatalf("blocked merge owners = %v; want B (%q) retained for C (%q)", before, idB, idC)
		}

		if err := st.DeletePlaybackProgress(idC); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(v2Raw, BackupRestoreMerge); err != nil {
			t.Fatalf("v2 merge = %v", err)
		}
		review12RequireProgress(t, st, idB, "network", 80)
		review12RequireProgress(t, st, idC, "network", 55)
		review12CheckOwners(t, "after v2 merge", review12LoadOwners(t, st), review12OwnersWithout(before, idB))

		if _, err := st.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
			t.Fatalf("v1 retry after v2 merge = %v", err)
		}
		review12RequireProgress(t, st, idB, "network", 80)
		review12RequireProgress(t, st, idC, "network", 55)
	})

	t.Run("older canonical row keeps retained ownership", func(t *testing.T) {
		st := blockedStore(t)
		defer st.Close()
		before := review12LoadOwners(t, st)
		if before[idB] != idC {
			t.Fatalf("blocked merge owners = %v; want B (%q) retained for C (%q)", before, idB, idC)
		}

		// The incoming canonical row is older than the retained destination row, so the upsert
		// leaves B untouched; B is still a legacy address and must keep its recorded owner.
		if _, err := st.ImportBackup(v2Backup(30, 1000), BackupRestoreMerge); err != nil {
			t.Fatalf("older v2 merge = %v", err)
		}
		review12RequireProgress(t, st, idB, "network", 55)
		review12CheckOwners(t, "after older v2 merge", review12LoadOwners(t, st), before)

		if err := st.DeletePlaybackProgress(idC); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
			t.Fatalf("v1 retry after older v2 merge = %v", err)
		}
		review12RequireProgress(t, st, idB, "network", 20)
		review12RequireProgress(t, st, idC, "network", 55)
	})
}

// TestWave5Review12ExportRestorePreservesRetainedLegacyOwnership covers Review #12 finding 3.
// A backup exported after a blocked merge must carry the retained legacy ownership so a restore
// into a fresh store still recognizes B as a legacy row when the original v1 backup is retried.
func TestWave5Review12ExportRestorePreservesRetainedLegacyOwnership(t *testing.T) {
	const rawURL = "https://review12-export.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Review 12 Export A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Review 12 Export B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	idA, idB := networkProgressIDFixtures(t, routeA)
	legacyB, idC := networkProgressIDFixtures(t, routeB)
	if legacyB != idB {
		t.Fatalf("expected A -> B -> C chain, got A=%q B=%q legacyB=%q C=%q", idA, idB, legacyB, idC)
	}
	mergeV1 := review12V1Backup(t, rawURL, "cfg-review12-export-v1", routeA, idA, 20, time.Unix(5000, 0))

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	review12SeedBlockedMergeDestination(t, st, routeB, idB, idC)
	if _, err := st.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
		t.Fatalf("blocked v1 merge = %v", err)
	}
	review12RequireBlockedMergeState(t, st, idA, idB, idC)
	retainedOwners := review12LoadOwners(t, st)
	if retainedOwners[idB] != idC {
		t.Fatalf("blocked merge owners = %v; want B (%q) retained for C (%q)", retainedOwners, idB, idC)
	}

	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("export = %v", err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	ownersRaw, ok := envelope["blockedLegacyProgressOwners"]
	if !ok {
		t.Fatalf("exported backup is missing retained legacy ownership metadata: %.200s", raw)
	}
	var exportedOwners map[string]string
	if err := json.Unmarshal(ownersRaw, &exportedOwners); err != nil {
		t.Fatal(err)
	}
	review12CheckOwners(t, "exported", exportedOwners, retainedOwners)
	var exportedSettings map[string]string
	if err := json.Unmarshal(envelope["settings"], &exportedSettings); err != nil {
		t.Fatal(err)
	}
	if _, leaked := exportedSettings[blockedLegacyProgressOwnersKey]; leaked {
		t.Fatalf("internal key %q leaked into exported settings", blockedLegacyProgressOwnersKey)
	}

	for _, tc := range []struct {
		name string
		mode BackupRestoreMode
	}{
		{"replace", BackupRestoreReplace},
		{"merge", BackupRestoreMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer fresh.Close()
			if _, err := fresh.ImportBackup(raw, tc.mode); err != nil {
				t.Fatalf("restore = %v", err)
			}
			review12RequireBlockedMergeState(t, fresh, idA, idB, idC)
			review12CheckOwners(t, "restored", review12LoadOwners(t, fresh), retainedOwners)

			if _, err := fresh.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
				t.Fatalf("v1 retry after restore = %v", err)
			}
			review12RequireBlockedMergeState(t, fresh, idA, idB, idC)
		})
	}
}

// TestWave5Review12NoOpMigrationKeepsRetainedLegacyOwnership covers Review #12 finding 4. A
// migration that moved or deleted nothing must not erase the retained ownership of the rows it
// did not touch.
func TestWave5Review12NoOpMigrationKeepsRetainedLegacyOwnership(t *testing.T) {
	const rawURL = "https://review12-migration.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Review 12 Migration A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Review 12 Migration B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	idA, idB := networkProgressIDFixtures(t, routeA)
	legacyB, idC := networkProgressIDFixtures(t, routeB)
	if legacyB != idB {
		t.Fatalf("expected A -> B -> C chain, got A=%q B=%q legacyB=%q C=%q", idA, idB, legacyB, idC)
	}
	mergeV1 := review12V1Backup(t, rawURL, "cfg-review12-migration-v1", routeA, idA, 20, time.Unix(5000, 0))

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	review12SeedBlockedMergeDestination(t, st, routeB, idB, idC)
	if _, err := st.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
		t.Fatalf("blocked v1 merge = %v", err)
	}
	review12RequireBlockedMergeState(t, st, idA, idB, idC)
	retainedOwners := review12LoadOwners(t, st)
	if retainedOwners[idB] != idC {
		t.Fatalf("blocked merge owners = %v; want B (%q) retained for C (%q)", retainedOwners, idB, idC)
	}

	// Nothing exists at the source ID and the destination is already occupied, so this call
	// moves and deletes nothing.
	if err := st.MigratePlaybackProgress("missing-old-id", idB); err != nil {
		t.Fatalf("no-op migration = %v", err)
	}
	review12CheckOwners(t, "after no-op migration", review12LoadOwners(t, st), retainedOwners)
	review12RequireBlockedMergeState(t, st, idA, idB, idC)

	if _, err := st.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
		t.Fatalf("v1 retry after no-op migration = %v", err)
	}
	review12RequireBlockedMergeState(t, st, idA, idB, idC)

	// A migration that really moves a row still releases that row's ownership.
	movedID := idA + "-migrated"
	if err := st.MigratePlaybackProgress(idA, movedID); err != nil {
		t.Fatalf("migration = %v", err)
	}
	review12RequireProgress(t, st, movedID, "network", 20)
	review12RequireAbsent(t, st, idA)
	review12CheckOwners(t, "after real migration", review12LoadOwners(t, st), review12OwnersWithout(retainedOwners, idA))
}

// TestWave5Review12BlockedFallbackRecordsLegacyOwnership covers Review #12 finding 5. A blocked
// incoming network move written as a fallback at its own legacy ID must record that legacy
// ownership even when the destination held no row there yet, so unblocking later relocates the
// fallback instead of leaving a duplicate behind.
func TestWave5Review12BlockedFallbackRecordsLegacyOwnership(t *testing.T) {
	const rawURL = "https://review12-fallback.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Review 12 Fallback A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Review 12 Fallback B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	idA, idB := networkProgressIDFixtures(t, routeA)
	legacyB, idC := networkProgressIDFixtures(t, routeB)
	if legacyB != idB {
		t.Fatalf("expected A -> B -> C chain, got A=%q B=%q legacyB=%q C=%q", idA, idB, legacyB, idC)
	}
	mergeV1 := review12V1Backup(t, rawURL, "cfg-review12-fallback-v1", routeA, idA, 20, time.Unix(5000, 0))

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// No destination row exists at A: the blocked merge creates it as a fallback.
	review12SeedBlockedMergeDestination(t, st, routeB, idB, idC)
	if _, err := st.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
		t.Fatalf("blocked v1 merge = %v", err)
	}
	review12RequireBlockedMergeState(t, st, idA, idB, idC)
	review12RequireOwners(t, st, map[string]string{idA: idB, idB: idC})

	if err := st.DeletePlaybackProgress(idC); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(mergeV1, BackupRestoreMerge); err != nil {
		t.Fatalf("v1 retry after unblocking C = %v", err)
	}
	review12RequireAbsent(t, st, idA)
	review12RequireProgress(t, st, idB, "network", 20)
	review12RequireProgress(t, st, idC, "network", 55)
	review12RequireOwners(t, st, nil)
}
