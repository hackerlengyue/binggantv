package store

import (
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// review13ChainRoutes builds the A -> B -> C request-header identity chain used by the
// Review #13 tests. Each route's pre-upgrade ID is the previous route's current ID.
func review13ChainRoutes(t *testing.T, rawURL string) ([]model.Channel, []string) {
	t.Helper()
	routes := []model.Channel{
		{model.KeyName: "Review 13 A", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token="},
		{model.KeyName: "Review 13 B", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token:\nY-Token="},
		{model.KeyName: "Review 13 C", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token:\nY-Token:\nZ-Token="},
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

func review13Open(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func review13InsertProgress(t *testing.T, st *Store, id, kind string, position float64, updated int64) {
	t.Helper()
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, ?, ?, 600, ?)`,
		id, kind, position, updated,
	); err != nil {
		t.Fatal(err)
	}
}

func review13SaveOwners(t *testing.T, st *Store, owners map[string]string) {
	t.Helper()
	if err := saveBlockedLegacyProgressOwnersTx(st.db, owners); err != nil {
		t.Fatal(err)
	}
}

func review13Owners(t *testing.T, st *Store) map[string]string {
	t.Helper()
	owners, err := loadBlockedLegacyProgressOwnersTx(st.db)
	if err != nil {
		t.Fatal(err)
	}
	return owners
}

func review13RequireOwners(t *testing.T, label string, st *Store, want map[string]string) {
	t.Helper()
	got := review13Owners(t, st)
	if len(got) != len(want) {
		t.Fatalf("%s owners = %v; want %v", label, got, want)
	}
	for id, owner := range want {
		if got[id] != owner {
			t.Fatalf("%s owners = %v; want %v", label, got, want)
		}
	}
}

func review13RequireRow(t *testing.T, st *Store, id, kind string, position float64) {
	t.Helper()
	got, ok, err := st.GetPlaybackProgress(id)
	if err != nil || !ok || got.Kind != kind || got.PositionSec != position {
		t.Fatalf("checkpoint %q = %+v, present=%v, err=%v; want kind %q position %v", id, got, ok, err, kind, position)
	}
}

func review13RequireAbsent(t *testing.T, st *Store, id string) {
	t.Helper()
	got, ok, err := st.GetPlaybackProgress(id)
	if err != nil || ok {
		t.Fatalf("checkpoint %q = %+v, present=%v, err=%v; want no row", id, got, ok, err)
	}
}

func review13RequireProgressIDs(t *testing.T, st *Store, want ...string) {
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

func progressIDs(rows []model.PlaybackProgress) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

// review13V2Backup builds a current-generation backup carrying the given checkpoints and
// retained legacy ownership metadata.
func review13V2Backup(t *testing.T, cfgID, rawURL string, routes []model.Channel, progress []model.PlaybackProgress, owners map[string]string) []byte {
	t.Helper()
	raw, err := json.Marshal(BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs: []*model.Config{{
			ID:        cfgID,
			Title:     cfgID,
			Type:      model.ConfigTypeRemote,
			RemoteURL: rawURL,
			Channels:  routes,
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:                   []model.Favorite{},
		UserProxies:                 []model.UserProxy{},
		PlaybackProgress:            progress,
		CheckpointIdentityVersion:   checkpointIdentityVersion,
		BlockedLegacyProgressOwners: owners,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// review13V1Backup builds a pre-v2 backup whose checkpoints must pass through the legacy
// request-header re-key migration.
func review13V1Backup(t *testing.T, cfgID, rawURL string, routes []model.Channel, progress []model.PlaybackProgress) []byte {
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
			Channels:  routes,
			CreatedAt: time.Unix(100, 0),
			UpdatedAt: time.Unix(100, 0),
		}},
		Favorites:        []model.Favorite{},
		UserProxies:      []model.UserProxy{},
		PlaybackProgress: progress,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// review13RawBackup builds a current-generation backup from arbitrary checkpoint IDs with no
// channel catalogue, for ownership-metadata validation tests.
func review13RawBackup(t *testing.T, progress []model.PlaybackProgress, owners map[string]string) []byte {
	t.Helper()
	raw, err := json.Marshal(BackupPayload{
		Version:                     currentBackupVersion,
		ExportedAt:                  time.Now().UTC(),
		Settings:                    map[string]string{},
		Configs:                     []*model.Config{},
		Favorites:                   []model.Favorite{},
		UserProxies:                 []model.UserProxy{},
		PlaybackProgress:            progress,
		CheckpointIdentityVersion:   checkpointIdentityVersion,
		BlockedLegacyProgressOwners: owners,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestWave5Review13OlderIncomingOwnershipDoesNotRelabelNewerCheckpoint covers Review #13
// finding 1. A retained checkpoint exported at an old timestamp must not attach its legacy
// ownership to a newer canonical checkpoint the merge leaves in place.
func TestWave5Review13OlderIncomingOwnershipDoesNotRelabelNewerCheckpoint(t *testing.T) {
	const rawURL = "https://review13-relabel.example/live.m3u8"
	_, ids := review13ChainRoutes(t, rawURL)
	idB, idC := ids[1], ids[2]

	t.Run("older incoming retained row loses to newer canonical row", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()
		review13InsertProgress(t, st, idB, "network", 90, 9000)

		raw := review13V2Backup(t, "cfg-review13-relabel", rawURL, nil,
			[]model.PlaybackProgress{
				{ID: idB, Kind: "network", PositionSec: 55, DurationSec: 600, UpdatedAt: time.Unix(4000, 0)},
			},
			map[string]string{idB: idC},
		)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review13RequireRow(t, st, idB, "network", 90)
		review13RequireOwners(t, "after losing merge", st, nil)
	})

	t.Run("winning incoming retained row keeps ownership", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()
		review13InsertProgress(t, st, idB, "network", 10, 1000)

		raw := review13V2Backup(t, "cfg-review13-relabel-win", rawURL, nil,
			[]model.PlaybackProgress{
				{ID: idB, Kind: "network", PositionSec: 55, DurationSec: 600, UpdatedAt: time.Unix(4000, 0)},
			},
			map[string]string{idB: idC},
		)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review13RequireRow(t, st, idB, "network", 55)
		review13RequireOwners(t, "after winning merge", st, map[string]string{idB: idC})
	})

	t.Run("inserted incoming retained row keeps ownership", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()

		raw := review13V2Backup(t, "cfg-review13-relabel-insert", rawURL, nil,
			[]model.PlaybackProgress{
				{ID: idB, Kind: "network", PositionSec: 55, DurationSec: 600, UpdatedAt: time.Unix(4000, 0)},
			},
			map[string]string{idB: idC},
		)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review13RequireRow(t, st, idB, "network", 55)
		review13RequireOwners(t, "after inserting merge", st, map[string]string{idB: idC})
	})
}

// TestWave5Review13SameRetainedCheckpointMergeWritesSingleRow covers Review #13 finding 2.
// Merging an exported retained checkpoint into a destination that holds the same retained
// checkpoint must collapse the two copies into one canonical row instead of vacating the
// destination copy and re-inserting the incoming copy at the legacy address.
func TestWave5Review13SameRetainedCheckpointMergeWritesSingleRow(t *testing.T) {
	const rawURL = "https://review13-dedupe.example/live.m3u8"
	_, ids := review13ChainRoutes(t, rawURL)
	idB, idC := ids[1], ids[2]

	merge := func(t *testing.T, destDestinationPosition float64, incomingPosition float64, incomingUpdated int64, canonical *model.PlaybackProgress) *Store {
		t.Helper()
		st := review13Open(t)
		review13InsertProgress(t, st, idB, "network", destDestinationPosition, 4000)
		if canonical != nil {
			review13InsertProgress(t, st, idC, canonical.Kind, canonical.PositionSec, canonical.UpdatedAt.Unix())
		}
		review13SaveOwners(t, st, map[string]string{idB: idC})
		raw := review13V2Backup(t, "cfg-review13-dedupe", rawURL, nil,
			[]model.PlaybackProgress{
				{ID: idB, Kind: "network", PositionSec: incomingPosition, DurationSec: 600, UpdatedAt: time.Unix(incomingUpdated, 0)},
			},
			map[string]string{idB: idC},
		)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			st.Close()
			t.Fatalf("merge = %v", err)
		}
		return st
	}

	t.Run("newer incoming copy wins at canonical address", func(t *testing.T) {
		st := merge(t, 55, 90, 5000, nil)
		defer st.Close()
		review13RequireAbsent(t, st, idB)
		review13RequireRow(t, st, idC, "network", 90)
		review13RequireProgressIDs(t, st, idC)
		review13RequireOwners(t, "after dedupe", st, nil)
	})

	t.Run("newer destination copy wins at canonical address", func(t *testing.T) {
		st := merge(t, 55, 30, 3000, nil)
		defer st.Close()
		review13RequireAbsent(t, st, idB)
		review13RequireRow(t, st, idC, "network", 55)
		review13RequireProgressIDs(t, st, idC)
		review13RequireOwners(t, "after dedupe", st, nil)
	})

	t.Run("canonical target merges all copies by timestamp", func(t *testing.T) {
		canonical := &model.PlaybackProgress{ID: idC, Kind: "network", PositionSec: 40, DurationSec: 600, UpdatedAt: time.Unix(2500, 0)}
		st := merge(t, 55, 90, 5000, canonical)
		defer st.Close()
		review13RequireAbsent(t, st, idB)
		review13RequireRow(t, st, idC, "network", 90)
		review13RequireProgressIDs(t, st, idC)
		review13RequireOwners(t, "after dedupe", st, nil)
	})

	// An ownership chain links distinct routes whose IDs overlap across identity generations
	// (legacy A -> B, legacy B -> C). Each checkpoint must relocate one hop to its own canonical
	// address; collapsing the chain would merge two unrelated checkpoints at C.
	t.Run("ownership chain keeps distinct checkpoints separate", func(t *testing.T) {
		routes, idList := review13ChainRoutes(t, rawURL)
		legacyA, idChainB := "net:"+rawURL, idList[0]
		idChainC := idList[1]
		st := review13Open(t)
		defer st.Close()
		review13InsertProgress(t, st, legacyA, "network", 10, 1000)
		review13InsertProgress(t, st, idChainB, "network", 20, 2000)
		review13SaveOwners(t, st, map[string]string{legacyA: idChainB, idChainB: idChainC})
		raw := review13V2Backup(t, "cfg-review13-dedupe-chain", rawURL, []model.Channel{routes[0], routes[1]},
			[]model.PlaybackProgress{
				{ID: legacyA, Kind: "network", PositionSec: 11, DurationSec: 600, UpdatedAt: time.Unix(1500, 0)},
				{ID: idChainB, Kind: "network", PositionSec: 21, DurationSec: 600, UpdatedAt: time.Unix(2500, 0)},
			},
			map[string]string{legacyA: idChainB, idChainB: idChainC})
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review13RequireAbsent(t, st, legacyA)
		review13RequireRow(t, st, idChainB, "network", 11)
		review13RequireRow(t, st, idChainC, "network", 21)
		review13RequireProgressIDs(t, st, idChainB, idChainC)
		review13RequireOwners(t, "after chain dedupe", st, nil)
	})
}

// TestWave5Review13OlderIncomingLocalDoesNotBlockRetainedRelocation covers Review #13 finding
// 3. An incoming local checkpoint that loses its timestamp comparison to the destination's own
// network row does not occupy the address and must not block a safe retained relocation.
func TestWave5Review13OlderIncomingLocalDoesNotBlockRetainedRelocation(t *testing.T) {
	const rawURL = "https://review13-local.example/live.m3u8"
	routes, ids := review13ChainRoutes(t, rawURL)
	routeB := routes[1]
	idB, idC := ids[1], ids[2]

	t.Run("older incoming local row does not block", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()
		review13InsertProgress(t, st, idB, "network", 65, 4000)
		review13InsertProgress(t, st, idC, "network", 55, 2500)
		review13SaveOwners(t, st, map[string]string{idB: idC})

		raw := review13V2Backup(t, "cfg-review13-local-old", rawURL, []model.Channel{routeB},
			[]model.PlaybackProgress{
				{ID: idB, Kind: "network", PositionSec: 80, DurationSec: 600, UpdatedAt: time.Unix(8000, 0)},
				{ID: idC, Kind: "local", PositionSec: 77, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)},
			}, nil)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review13RequireRow(t, st, idB, "network", 80)
		// B's retained checkpoint (4000) must relocate to C and stay newer than C's old row.
		review13RequireRow(t, st, idC, "network", 65)
		review13RequireOwners(t, "after relocation", st, nil)
	})

	t.Run("newer incoming local row still blocks", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()
		review13InsertProgress(t, st, idB, "network", 65, 4000)
		review13InsertProgress(t, st, idC, "network", 55, 2500)
		review13SaveOwners(t, st, map[string]string{idB: idC})

		raw := review13V2Backup(t, "cfg-review13-local-new", rawURL, []model.Channel{routeB},
			[]model.PlaybackProgress{
				{ID: idB, Kind: "network", PositionSec: 10, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)},
				{ID: idC, Kind: "local", PositionSec: 77, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
			}, nil)
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("merge = %v", err)
		}
		review13RequireRow(t, st, idB, "network", 65)
		review13RequireRow(t, st, idC, "local", 77)
		review13RequireOwners(t, "after blocked merge", st, map[string]string{idB: idC})
	})
}

// TestWave5Review13ReplaceBlockedV1MoveRecordsOwnershipForRetry covers Review #13 finding 4.
// A v1 Replace whose legacy move stays blocked by a restored local checkpoint must persist the
// move ownership so the later retry relocates the surviving copy instead of duplicating it.
func TestWave5Review13ReplaceBlockedV1MoveRecordsOwnershipForRetry(t *testing.T) {
	const rawURL = "https://review13-replace.example/live.m3u8"
	routes, ids := review13ChainRoutes(t, rawURL)
	routeA := routes[0]
	legacyA, idB := "net:"+rawURL, ids[0]

	st := review13Open(t)
	defer st.Close()
	replaceRaw := review13V1Backup(t, "cfg-review13-replace", rawURL, []model.Channel{routeA},
		[]model.PlaybackProgress{
			{ID: legacyA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
			{ID: idB, Kind: "local", PositionSec: 77, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)},
		})
	if _, err := st.ImportBackup(replaceRaw, BackupRestoreReplace); err != nil {
		t.Fatalf("replace = %v", err)
	}
	review13RequireRow(t, st, legacyA, "network", 20)
	review13RequireRow(t, st, idB, "local", 77)
	review13RequireOwners(t, "after blocked replace migration", st, map[string]string{legacyA: idB})

	if err := st.DeletePlaybackProgress(idB); err != nil {
		t.Fatal(err)
	}
	retryRaw := review13V1Backup(t, "cfg-review13-replace-retry", rawURL, []model.Channel{routeA},
		[]model.PlaybackProgress{
			{ID: legacyA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(5000, 0)},
		})
	if _, err := st.ImportBackup(retryRaw, BackupRestoreMerge); err != nil {
		t.Fatalf("retry merge = %v", err)
	}
	review13RequireAbsent(t, st, legacyA)
	review13RequireRow(t, st, idB, "network", 20)
	review13RequireProgressIDs(t, st, idB)
	review13RequireOwners(t, "after retry relocation", st, nil)
}

// TestWave5Review13ImportRejectsUnsafeOwnershipMetadata covers Review #13 finding 5. Cyclic
// ownership and ownership declared for a non-network source row must be rejected before the
// restore starts; a local TARGET row remains a legitimate blocker.
func TestWave5Review13ImportRejectsUnsafeOwnershipMetadata(t *testing.T) {
	network := func(id string) model.PlaybackProgress {
		return model.PlaybackProgress{ID: id, Kind: "network", PositionSec: 10, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)}
	}
	local := func(id string) model.PlaybackProgress {
		return model.PlaybackProgress{ID: id, Kind: "local", PositionSec: 10, DurationSec: 600, UpdatedAt: time.Unix(1000, 0)}
	}

	cases := []struct {
		name     string
		progress []model.PlaybackProgress
		owners   map[string]string
	}{
		{
			name:     "two-node cycle",
			progress: []model.PlaybackProgress{network("net:cycle-a"), network("net:cycle-b")},
			owners:   map[string]string{"net:cycle-a": "net:cycle-b", "net:cycle-b": "net:cycle-a"},
		},
		{
			name:     "longer cycle",
			progress: []model.PlaybackProgress{network("net:cycle-a"), network("net:cycle-b"), network("net:cycle-c")},
			owners:   map[string]string{"net:cycle-a": "net:cycle-b", "net:cycle-b": "net:cycle-c", "net:cycle-c": "net:cycle-a"},
		},
		{
			name:     "local source row",
			progress: []model.PlaybackProgress{local("net:local-src")},
			owners:   map[string]string{"net:local-src": "net:target"},
		},
		{
			name:     "source row missing from backup",
			progress: []model.PlaybackProgress{network("net:other")},
			owners:   map[string]string{"net:absent-src": "net:target"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := review13Open(t)
			defer st.Close()
			if _, err := st.ImportBackup(review13RawBackup(t, tc.progress, tc.owners), BackupRestoreReplace); err == nil {
				t.Fatalf("import accepted unsafe ownership metadata %v", tc.owners)
			}
			review13RequireProgressIDs(t, st)
		})
	}

	t.Run("local target row remains valid", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()
		raw := review13RawBackup(t,
			[]model.PlaybackProgress{network("net:valid-src"), local("net:valid-target")},
			map[string]string{"net:valid-src": "net:valid-target"})
		if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
			t.Fatalf("import rejected a local target blocker: %v", err)
		}
		review13RequireRow(t, st, "net:valid-src", "network", 10)
		review13RequireRow(t, st, "net:valid-target", "local", 10)
		review13RequireOwners(t, "after replace", st, map[string]string{"net:valid-src": "net:valid-target"})
	})

	t.Run("acyclic chain remains valid", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()
		raw := review13RawBackup(t,
			[]model.PlaybackProgress{network("net:chain-a"), network("net:chain-b")},
			map[string]string{"net:chain-a": "net:chain-b", "net:chain-b": "net:chain-c"})
		if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
			t.Fatalf("import rejected an acyclic ownership chain: %v", err)
		}
		review13RequireOwners(t, "after replace", st, map[string]string{"net:chain-a": "net:chain-b", "net:chain-b": "net:chain-c"})
	})
}

// TestWave5Review13SameIDMigrationKeepsRetainedOwnership covers Review #13 finding 6. A
// same-ID migration moves no row, so it must not clear the retained legacy ownership; explicit
// duplicate cleanup must still retire the deleted row's ownership.
func TestWave5Review13SameIDMigrationKeepsRetainedOwnership(t *testing.T) {
	t.Run("same-ID update keeps ownership", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()
		review13InsertProgress(t, st, "net:same-id", "network", 20, 1000)
		review13SaveOwners(t, st, map[string]string{"net:same-id": "net:owner"})

		if err := st.MigratePlaybackProgress("net:same-id", "net:same-id"); err != nil {
			t.Fatalf("same-ID migration = %v", err)
		}
		review13RequireRow(t, st, "net:same-id", "network", 20)
		review13RequireOwners(t, "after same-ID migration", st, map[string]string{"net:same-id": "net:owner"})
	})

	t.Run("duplicate cleanup still retires ownership", func(t *testing.T) {
		st := review13Open(t)
		defer st.Close()
		review13InsertProgress(t, st, "net:keep", "network", 20, 2000)
		review13InsertProgress(t, st, "net:dup", "network", 30, 1000)
		review13SaveOwners(t, st, map[string]string{"net:keep": "net:owner", "net:dup": "net:owner"})

		if err := st.MigratePlaybackProgress("net:keep", "net:keep", "net:dup"); err != nil {
			t.Fatalf("same-ID duplicate cleanup = %v", err)
		}
		review13RequireAbsent(t, st, "net:dup")
		review13RequireOwners(t, "after duplicate cleanup", st, map[string]string{"net:keep": "net:owner"})
	})
}
