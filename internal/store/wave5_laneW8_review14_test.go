package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// review14ChainRoutes builds the A -> B -> C request-header identity chain used by the
// Review #14 tests. Every route's pre-upgrade ID is the previous route's current ID, so a
// checkpoint written under the first legacy ID belongs to the next route's canonical ID.
func review14ChainRoutes(t *testing.T, rawURL string) ([]model.Channel, []string) {
	t.Helper()
	routes := []model.Channel{
		{model.KeyName: "Review 14 A", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token="},
		{model.KeyName: "Review 14 B", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token:\nY-Token="},
		{model.KeyName: "Review 14 C", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token:\nY-Token:\nZ-Token="},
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

func review14Open(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func review14Insert(t *testing.T, st *Store, id, kind string, position float64, updated int64) {
	t.Helper()
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, ?, ?, 600, ?)`,
		id, kind, position, updated,
	); err != nil {
		t.Fatal(err)
	}
}

func review14SaveOwners(t *testing.T, st *Store, owners map[string]string) {
	t.Helper()
	if err := saveBlockedLegacyProgressOwnersTx(st.db, owners); err != nil {
		t.Fatal(err)
	}
}

func review14LoadOwners(t *testing.T, st *Store) map[string]string {
	t.Helper()
	owners, err := loadBlockedLegacyProgressOwnersTx(st.db)
	if err != nil {
		t.Fatal(err)
	}
	return owners
}

func review14RequireOwners(t *testing.T, label string, st *Store, want map[string]string) {
	t.Helper()
	got := review14LoadOwners(t, st)
	if len(got) != len(want) {
		t.Fatalf("%s owners = %v; want %v", label, got, want)
	}
	for id, owner := range want {
		if got[id] != owner {
			t.Fatalf("%s owners = %v; want %v", label, got, want)
		}
	}
}

func review14RequireRow(t *testing.T, st *Store, id, kind string, position float64) {
	t.Helper()
	got, ok, err := st.GetPlaybackProgress(id)
	if err != nil || !ok || got.Kind != kind || got.PositionSec != position {
		t.Fatalf("checkpoint %q = %+v, present=%v, err=%v; want kind %q position %v", id, got, ok, err, kind, position)
	}
}

func review14RequireAbsent(t *testing.T, st *Store, id string) {
	t.Helper()
	got, ok, err := st.GetPlaybackProgress(id)
	if err != nil || ok {
		t.Fatalf("checkpoint %q = %+v, present=%v, err=%v; want no row", id, got, ok, err)
	}
}

func review14RequireProgressIDs(t *testing.T, st *Store, want ...string) {
	t.Helper()
	rows, err := st.ListPlaybackProgress()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(want) {
		t.Fatalf("stored checkpoints = %v; want exactly %v", progressIDs(rows), want)
	}
	got := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		got[row.ID] = struct{}{}
	}
	for _, id := range want {
		if _, ok := got[id]; !ok {
			t.Fatalf("stored checkpoints = %v; want %v", progressIDs(rows), want)
		}
	}
}

// review14Backup builds a backup envelope with the given generation, catalogue and checkpoint
// rows. Version 1 exercises the legacy re-key path; version 2 carries explicit ownership.
func review14Backup(t *testing.T, version int, cfgID, rawURL string, routes []model.Channel, progress []model.PlaybackProgress, owners map[string]string) []byte {
	t.Helper()
	payload := BackupPayload{
		Version:                     version,
		ExportedAt:                  time.Unix(1_700_000_000, 0).UTC(),
		Settings:                    map[string]string{},
		Configs:                     []*model.Config{},
		Favorites:                   []model.Favorite{},
		UserProxies:                 []model.UserProxy{},
		PlaybackProgress:            progress,
		BlockedLegacyProgressOwners: owners,
	}
	if cfgID != "" {
		payload.Configs = []*model.Config{{
			ID:        cfgID,
			Title:     cfgID,
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  routes,
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}}
	}
	if version >= 2 {
		payload.CheckpointIdentityVersion = checkpointIdentityVersion
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestWave5Review14AsymmetricOwnershipChainKeepsBothCheckpoints covers Review #14 finding 1.
// The destination retains A -> B while the exported backup retains A -> B and B -> C. Planning
// only the destination move collapsed A's checkpoint into B, where the distinct incoming B -> C
// row won the timestamp merge. Both checkpoints must relocate one hop each.
func TestWave5Review14AsymmetricOwnershipChainKeepsBothCheckpoints(t *testing.T) {
	const rawURL = "https://review14-chain.example/live.m3u8"
	routes, ids := review14ChainRoutes(t, rawURL)
	idA := "net:" + rawURL
	idB, idC := ids[0], ids[1]
	idD := ids[2]

	t.Run("two hop chain", func(t *testing.T) {
		st := review14Open(t)
		defer st.Close()
		review14Insert(t, st, idA, "network", 25, 100)
		review14SaveOwners(t, st, map[string]string{idA: idB})

		raw := review14Backup(t, currentBackupVersion, "cfg-r14-chain2", rawURL, []model.Channel{routes[0]},
			[]model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 25, DurationSec: 600, UpdatedAt: time.Unix(100, 0)},
				{ID: idB, Kind: "network", PositionSec: 40, DurationSec: 600, UpdatedAt: time.Unix(200, 0)},
			},
			map[string]string{idA: idB, idB: idC})
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireRow(t, st, idB, "network", 25)
		review14RequireRow(t, st, idC, "network", 40)
		review14RequireProgressIDs(t, st, idB, idC)
		review14RequireOwners(t, "after chain merge", st, nil)
	})

	t.Run("three hop chain", func(t *testing.T) {
		st := review14Open(t)
		defer st.Close()
		review14Insert(t, st, idA, "network", 10, 100)
		review14SaveOwners(t, st, map[string]string{idA: idB})

		raw := review14Backup(t, currentBackupVersion, "cfg-r14-chain3", rawURL, []model.Channel{routes[0]},
			[]model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 10, DurationSec: 600, UpdatedAt: time.Unix(100, 0)},
				{ID: idB, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(200, 0)},
				{ID: idC, Kind: "network", PositionSec: 30, DurationSec: 600, UpdatedAt: time.Unix(300, 0)},
			},
			map[string]string{idA: idB, idB: idC, idC: idD})
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireRow(t, st, idB, "network", 10)
		review14RequireRow(t, st, idC, "network", 20)
		review14RequireRow(t, st, idD, "network", 30)
		review14RequireProgressIDs(t, st, idB, idC, idD)
		review14RequireOwners(t, "after three hop merge", st, nil)
	})

	t.Run("reverse incoming order", func(t *testing.T) {
		st := review14Open(t)
		defer st.Close()
		review14Insert(t, st, idA, "network", 25, 100)
		review14SaveOwners(t, st, map[string]string{idA: idB})

		raw := review14Backup(t, currentBackupVersion, "cfg-r14-chain-rev", rawURL, []model.Channel{routes[0]},
			[]model.PlaybackProgress{
				{ID: idB, Kind: "network", PositionSec: 40, DurationSec: 600, UpdatedAt: time.Unix(200, 0)},
				{ID: idA, Kind: "network", PositionSec: 25, DurationSec: 600, UpdatedAt: time.Unix(100, 0)},
			},
			map[string]string{idA: idB, idB: idC})
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireRow(t, st, idB, "network", 25)
		review14RequireRow(t, st, idC, "network", 40)
		review14RequireProgressIDs(t, st, idB, idC)
		review14RequireOwners(t, "after reversed merge", st, nil)
	})

	t.Run("blocked downstream defers upstream move", func(t *testing.T) {
		st := review14Open(t)
		defer st.Close()
		review14Insert(t, st, idA, "network", 25, 100)
		review14Insert(t, st, idC, "local", 77, 1000)
		review14SaveOwners(t, st, map[string]string{idA: idB})

		raw := review14Backup(t, currentBackupVersion, "cfg-r14-chain-blocked", rawURL, []model.Channel{routes[0]},
			[]model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 25, DurationSec: 600, UpdatedAt: time.Unix(100, 0)},
				{ID: idB, Kind: "network", PositionSec: 40, DurationSec: 600, UpdatedAt: time.Unix(200, 0)},
			},
			map[string]string{idA: idB, idB: idC})
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		// C is blocked, so B cannot vacate its address and A must keep its own row.
		review14RequireRow(t, st, idA, "network", 25)
		review14RequireRow(t, st, idB, "network", 40)
		review14RequireRow(t, st, idC, "local", 77)
		review14RequireOwners(t, "after deferred merge", st, map[string]string{idA: idB, idB: idC})
	})
}

// TestWave5Review14SharedLegacyIDDistinctRoutes covers Review #14 finding 2. Two stores built
// from v1 backups can retain distinct routes under the same legacy row ID A, each blocked from
// its own canonical target (B1 vs B2). Overwriting A with the newer incoming route dropped the
// older route's checkpoint. Either side that can move must relocate before the shared address is
// written, and when both are blocked the merge must fail without touching the destination.
func TestWave5Review14SharedLegacyIDDistinctRoutes(t *testing.T) {
	const rawURL = "https://review14-shared.example/live.m3u8"
	destRoute := model.Channel{
		model.KeyName:       "Review 14 Shared Dest",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	srcRoute := model.Channel{
		model.KeyName:       "Review 14 Shared Src",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nZ-Token=",
	}
	legacyID, destTarget := networkProgressIDFixtures(t, destRoute)
	srcLegacy, srcTarget := networkProgressIDFixtures(t, srcRoute)
	if legacyID != srcLegacy {
		t.Fatalf("fixture routes must share one legacy ID: %q vs %q", legacyID, srcLegacy)
	}
	if destTarget == srcTarget || destTarget == legacyID || srcTarget == legacyID {
		t.Fatalf("fixture targets must be distinct canonical IDs: legacy=%q dest=%q src=%q", legacyID, destTarget, srcTarget)
	}

	// seedDestination builds a store whose legacy row is blocked from destTarget by a local row.
	seedDestination := func(t *testing.T, block bool) *Store {
		t.Helper()
		st := review14Open(t)
		progress := []model.PlaybackProgress{
			{ID: legacyID, Kind: "network", PositionSec: 10, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)},
		}
		if block {
			progress = append(progress, model.PlaybackProgress{ID: destTarget, Kind: "local", PositionSec: 77, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)})
		}
		if _, err := st.ImportBackup(review14Backup(t, 1, "cfg-r14-shared-dest", rawURL, []model.Channel{destRoute}, progress, nil), BackupRestoreReplace); err != nil {
			st.Close()
			t.Fatalf("seed destination = %v", err)
		}
		return st
	}
	// sourceBackup returns the exported current-generation backup of a store holding the second
	// route under the same legacy ID. The local blocker makes the seed pass record the ownership
	// edge while keeping the legacy row; an unblocked source then frees its canonical target so a
	// later merge has to relocate the retained row into it.
	sourceBackup := func(t *testing.T, block bool) []byte {
		t.Helper()
		st := review14Open(t)
		defer st.Close()
		progress := []model.PlaybackProgress{
			{ID: legacyID, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(2000, 0)},
			{ID: srcTarget, Kind: "local", PositionSec: 77, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)},
		}
		if _, err := st.ImportBackup(review14Backup(t, 1, "cfg-r14-shared-src", rawURL, []model.Channel{srcRoute}, progress, nil), BackupRestoreReplace); err != nil {
			t.Fatalf("seed source = %v", err)
		}
		if !block {
			if err := st.DeletePlaybackProgress(srcTarget); err != nil {
				t.Fatalf("clear source blocker = %v", err)
			}
		}
		raw, err := st.ExportBackup()
		if err != nil {
			t.Fatalf("export source = %v", err)
		}
		return raw
	}

	t.Run("both canonical targets blocked fails atomically", func(t *testing.T) {
		st := seedDestination(t, true)
		defer st.Close()
		review14RequireRow(t, st, legacyID, "network", 10)
		review14RequireRow(t, st, destTarget, "local", 77)
		review14RequireOwners(t, "before merge", st, map[string]string{legacyID: destTarget})

		summary, err := st.ImportBackup(sourceBackup(t, true), BackupRestoreMerge)
		if err == nil {
			t.Fatalf("merge of two distinctly-owned legacy rows succeeded with summary %+v; want a conflict", summary)
		}
		// The failed merge must roll back completely.
		review14RequireRow(t, st, legacyID, "network", 10)
		review14RequireRow(t, st, destTarget, "local", 77)
		review14RequireAbsent(t, st, srcTarget)
		review14RequireProgressIDs(t, st, legacyID, destTarget)
		review14RequireOwners(t, "after failed merge", st, map[string]string{legacyID: destTarget})
	})

	t.Run("unblocked destination relocates first", func(t *testing.T) {
		// Seed with the blocker so the v1 Replace keeps the legacy row and records its ownership,
		// then drop the blocker to leave the canonical target free for the merge to move into.
		st := seedDestination(t, true)
		defer st.Close()
		if err := st.DeletePlaybackProgress(destTarget); err != nil {
			t.Fatalf("clear destination blocker = %v", err)
		}
		review14RequireRow(t, st, legacyID, "network", 10)
		review14RequireAbsent(t, st, destTarget)
		review14RequireOwners(t, "before merge", st, map[string]string{legacyID: destTarget})

		if _, err := st.ImportBackup(sourceBackup(t, true), BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireRow(t, st, destTarget, "network", 10)
		review14RequireRow(t, st, legacyID, "network", 20)
		review14RequireRow(t, st, srcTarget, "local", 77)
		review14RequireOwners(t, "after merge", st, map[string]string{legacyID: srcTarget})
	})

	t.Run("unblocked incoming target relocates first", func(t *testing.T) {
		st := seedDestination(t, true)
		defer st.Close()
		review14RequireRow(t, st, legacyID, "network", 10)
		review14RequireOwners(t, "before merge", st, map[string]string{legacyID: destTarget})

		if _, err := st.ImportBackup(sourceBackup(t, false), BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireRow(t, st, legacyID, "network", 10)
		review14RequireRow(t, st, destTarget, "local", 77)
		review14RequireRow(t, st, srcTarget, "network", 20)
		review14RequireOwners(t, "after merge", st, map[string]string{legacyID: destTarget})
	})

	t.Run("both unblocked relocates both sides", func(t *testing.T) {
		st := seedDestination(t, true)
		defer st.Close()
		if err := st.DeletePlaybackProgress(destTarget); err != nil {
			t.Fatalf("clear destination blocker = %v", err)
		}
		review14RequireRow(t, st, legacyID, "network", 10)
		review14RequireAbsent(t, st, destTarget)
		review14RequireOwners(t, "before merge", st, map[string]string{legacyID: destTarget})

		if _, err := st.ImportBackup(sourceBackup(t, false), BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireAbsent(t, st, legacyID)
		review14RequireRow(t, st, destTarget, "network", 10)
		review14RequireRow(t, st, srcTarget, "network", 20)
		review14RequireProgressIDs(t, st, destTarget, srcTarget)
		review14RequireOwners(t, "after merge", st, nil)
	})
}

// TestWave5Review14OlderIncomingLocalDoesNotStrandV1Checkpoint covers Review #14 finding 3. An
// incoming local row that loses its timestamp upsert does not occupy the canonical address, so
// it must not block a newer v1 network move into that address.
func TestWave5Review14OlderIncomingLocalDoesNotStrandV1Checkpoint(t *testing.T) {
	const rawURL = "https://review14-v1-local.example/live.m3u8"
	routes, ids := review14ChainRoutes(t, rawURL)
	routeA := routes[0]
	idA, idB := "net:"+rawURL, ids[0]

	t.Run("losing local row does not block", func(t *testing.T) {
		st := review14Open(t)
		defer st.Close()
		review14Insert(t, st, idB, "network", 55, 200)

		raw := review14Backup(t, 1, "cfg-r14-v1-local", rawURL, []model.Channel{routeA},
			[]model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(400, 0)},
				{ID: idB, Kind: "local", PositionSec: 77, DurationSec: 600, UpdatedAt: time.Unix(100, 0)},
			}, nil)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireRow(t, st, idB, "network", 20)
		review14RequireAbsent(t, st, idA)
		review14RequireProgressIDs(t, st, idB)
		review14RequireOwners(t, "after merge", st, nil)
	})

	t.Run("winning local row still blocks", func(t *testing.T) {
		st := review14Open(t)
		defer st.Close()
		review14Insert(t, st, idB, "network", 55, 200)

		raw := review14Backup(t, 1, "cfg-r14-v1-local-new", rawURL, []model.Channel{routeA},
			[]model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(400, 0)},
				{ID: idB, Kind: "local", PositionSec: 77, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
			}, nil)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		// The newer local checkpoint keeps its address, so the network move stays blocked.
		review14RequireRow(t, st, idA, "network", 20)
		review14RequireRow(t, st, idB, "local", 77)
		review14RequireOwners(t, "after blocked merge", st, map[string]string{idA: idB})
	})
}

// TestWave5Review14ReplayedV2MergeDoesNotRecreateLegacyRow covers Review #14 finding 4. Once a
// v2 merge has relocated a retained legacy row to its canonical address and retired the
// ownership entry, replaying the same backup must merge into the canonical row instead of
// inserting the legacy copy again.
func TestWave5Review14ReplayedV2MergeDoesNotRecreateLegacyRow(t *testing.T) {
	const rawURL = "https://review14-replay.example/live.m3u8"
	_, ids := review14ChainRoutes(t, rawURL)
	idA := "net:" + rawURL
	idB := ids[0]

	raw := review14Backup(t, currentBackupVersion, "cfg-r14-replay", rawURL, nil,
		[]model.PlaybackProgress{
			{ID: idA, Kind: "network", PositionSec: 25, DurationSec: 600, UpdatedAt: time.Unix(100, 0)},
		},
		map[string]string{idA: idB})

	newStore := func(t *testing.T) *Store {
		t.Helper()
		st := review14Open(t)
		if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
			st.Close()
			t.Fatalf("replace = %v", err)
		}
		review14RequireRow(t, st, idA, "network", 25)
		review14RequireOwners(t, "after replace", st, map[string]string{idA: idB})
		return st
	}

	t.Run("second merge keeps one canonical row", func(t *testing.T) {
		st := newStore(t)
		defer st.Close()
		for attempt := 1; attempt <= 2; attempt++ {
			if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
				t.Fatalf("merge attempt %d = %v", attempt, err)
			}
			review14RequireRow(t, st, idB, "network", 25)
			review14RequireProgressIDs(t, st, idB)
			review14RequireOwners(t, "after merge attempt", st, nil)
		}
	})

	t.Run("replay updates an older canonical row", func(t *testing.T) {
		st := newStore(t)
		defer st.Close()
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("first merge = %v", err)
		}
		review14RequireRow(t, st, idB, "network", 25)

		newer := review14Backup(t, currentBackupVersion, "cfg-r14-replay-newer", rawURL, nil,
			[]model.PlaybackProgress{
				{ID: idA, Kind: "network", PositionSec: 50, DurationSec: 600, UpdatedAt: time.Unix(500, 0)},
			},
			map[string]string{idA: idB})
		for attempt := 1; attempt <= 2; attempt++ {
			if _, err := st.ImportBackup(newer, BackupRestoreMerge); err != nil {
				t.Fatalf("newer merge attempt %d = %v", attempt, err)
			}
			review14RequireRow(t, st, idB, "network", 50)
			review14RequireProgressIDs(t, st, idB)
			review14RequireOwners(t, "after newer merge", st, nil)
		}
	})

	t.Run("newer canonical row survives replay", func(t *testing.T) {
		st := newStore(t)
		defer st.Close()
		review14Insert(t, st, idB, "network", 90, 9000)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireRow(t, st, idB, "network", 90)
		review14RequireProgressIDs(t, st, idB)
		review14RequireOwners(t, "after merge", st, nil)
	})

	t.Run("local canonical target is not overwritten", func(t *testing.T) {
		st := newStore(t)
		defer st.Close()
		// Simulate a destination whose retained ownership was already retired and whose row was
		// removed, leaving only a local checkpoint at the canonical address.
		review14SaveOwners(t, st, nil)
		if _, err := st.db.Exec(`DELETE FROM playback_progress WHERE id = ?`, idA); err != nil {
			t.Fatal(err)
		}
		review14Insert(t, st, idB, "local", 77, 9000)

		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review14RequireRow(t, st, idA, "network", 25)
		review14RequireRow(t, st, idB, "local", 77)
		review14RequireOwners(t, "after blocked replay", st, map[string]string{idA: idB})
	})
}

// TestWave5Review14CrossBackupOwnershipCycleRejected covers Review #14 finding 5. Each backup
// passes validation alone, but their combined ownership graph loops. The merge must be rejected
// atomically instead of persisting a cycle that export later strips.
func TestWave5Review14CrossBackupOwnershipCycleRejected(t *testing.T) {
	const rawURL = "https://review14-cycle.example/live.m3u8"
	_, ids := review14ChainRoutes(t, rawURL)
	idA := "net:" + rawURL
	idB, idC := ids[0], ids[1]

	replace := func(t *testing.T, owners map[string]string, progress []model.PlaybackProgress) *Store {
		t.Helper()
		st := review14Open(t)
		if _, err := st.ImportBackup(review14Backup(t, currentBackupVersion, "cfg-r14-cycle-base", rawURL, nil, progress, owners), BackupRestoreReplace); err != nil {
			st.Close()
			t.Fatalf("replace = %v", err)
		}
		return st
	}
	network := func(id string, position float64, updated int64) model.PlaybackProgress {
		return model.PlaybackProgress{ID: id, Kind: "network", PositionSec: position, DurationSec: 600, UpdatedAt: time.Unix(updated, 0)}
	}

	t.Run("two-node cycle", func(t *testing.T) {
		st := replace(t, map[string]string{idA: idB}, []model.PlaybackProgress{network(idA, 25, 100)})
		defer st.Close()
		cycle := review14Backup(t, currentBackupVersion, "cfg-r14-cycle-b", rawURL, nil,
			[]model.PlaybackProgress{network(idB, 40, 200)}, map[string]string{idB: idA})
		if _, err := st.ImportBackup(cycle, BackupRestoreMerge); err == nil {
			t.Fatal("merge accepted a cycle-forming ownership pair")
		}
		review14RequireRow(t, st, idA, "network", 25)
		review14RequireAbsent(t, st, idB)
		review14RequireProgressIDs(t, st, idA)
		review14RequireOwners(t, "after rejected merge", st, map[string]string{idA: idB})
	})

	t.Run("three-node cycle", func(t *testing.T) {
		st := replace(t, map[string]string{idA: idB}, []model.PlaybackProgress{network(idA, 25, 100)})
		defer st.Close()
		chain := review14Backup(t, currentBackupVersion, "cfg-r14-cycle-chain", rawURL, nil,
			[]model.PlaybackProgress{network(idB, 40, 200)}, map[string]string{idB: idC})
		if _, err := st.ImportBackup(chain, BackupRestoreMerge); err != nil {
			t.Fatalf("acyclic chain merge = %v", err)
		}
		review14RequireRow(t, st, idA, "network", 25)
		review14RequireRow(t, st, idB, "network", 40)
		review14RequireOwners(t, "after chain merge", st, map[string]string{idA: idB, idB: idC})

		cycle := review14Backup(t, currentBackupVersion, "cfg-r14-cycle-close", rawURL, nil,
			[]model.PlaybackProgress{network(idC, 30, 300)}, map[string]string{idC: idA})
		if _, err := st.ImportBackup(cycle, BackupRestoreMerge); err == nil {
			t.Fatal("merge accepted a three-node cycle")
		}
		review14RequireRow(t, st, idA, "network", 25)
		review14RequireRow(t, st, idB, "network", 40)
		review14RequireAbsent(t, st, idC)
		review14RequireProgressIDs(t, st, idA, idB)
		review14RequireOwners(t, "after rejected cycle", st, map[string]string{idA: idB, idB: idC})
	})
}

// TestWave5Review14StartupMigrationRecordsBlockedOwnership covers Review #14 finding 6. The
// one-time startup re-key that cannot move a legacy checkpoint must persist its ownership, so a
// later v1 merge of the same checkpoint relocates the surviving row instead of duplicating it.
func TestWave5Review14StartupMigrationRecordsBlockedOwnership(t *testing.T) {
	const rawURL = "https://review14-startup.example/live.m3u8"
	routes, ids := review14ChainRoutes(t, rawURL)
	routeA := routes[0]
	idA, idB := "net:"+rawURL, ids[0]

	dbPath := filepath.Join(t.TempDir(), "startup-blocked.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// The checkpoint's only catalogue evidence is the recently-played snapshot: no config, no
	// last-play entry. The local checkpoint at B blocks the startup relocation.
	if err := st.RecordRecentlyPlayed("", routeA, 10); err != nil {
		st.Close()
		t.Fatal(err)
	}
	review14Insert(t, st, idA, "network", 42, 1000)
	review14Insert(t, st, idB, "local", 77, 1000)
	if _, err := st.db.Exec(
		`DELETE FROM kv_settings WHERE k IN (?, ?)`,
		headerKeyMigrationVersionKey, checkpointIdentityMigrationKey,
	); err != nil {
		st.Close()
		t.Fatal(err)
	}
	// storeSchemaVersion is the current user_version; SQLite does not bind PRAGMA values.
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
	// The blocked startup move must be recorded even though the checkpoint never moved.
	review14RequireOwners(t, "after startup migration", st, map[string]string{idA: idB})
	review14RequireRow(t, st, idA, "network", 42)
	review14RequireRow(t, st, idB, "local", 77)

	// Remove the catalogue evidence and the blocker: the merge can no longer discover A -> B
	// from the destination catalogue, only from the persisted ownership.
	if _, err := st.db.Exec(`DELETE FROM recently_play`); err != nil {
		t.Fatal(err)
	}
	if err := st.DeletePlaybackProgress(idB); err != nil {
		t.Fatal(err)
	}
	mergeRaw := review14Backup(t, 1, "cfg-r14-startup-merge", rawURL, []model.Channel{routeA},
		[]model.PlaybackProgress{
			{ID: idA, Kind: "network", PositionSec: 42, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)},
		}, nil)
	if _, err := st.ImportBackup(mergeRaw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge = %v", err)
	}
	review14RequireRow(t, st, idB, "network", 42)
	review14RequireAbsent(t, st, idA)
	review14RequireProgressIDs(t, st, idB)
	review14RequireOwners(t, "after merge", st, nil)
}
