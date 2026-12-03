package store

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// TestWave5Review6MergeV1CheckpointSparesDestinationRow covers Review #6 finding 1. A v1
// backup whose legacy checkpoint B migrates to C must be resolved before it is written: the
// destination may already store a *different* canonical checkpoint at B, and comparing the two
// timestamps at the legacy address overwrote or deleted it. The destination row at B must stay
// untouched while the incoming checkpoint lands at C.
func TestWave5Review6MergeV1CheckpointSparesDestinationRow(t *testing.T) {
	const rawURL = "https://review6-merge.example/live.m3u8"
	incoming := model.Channel{
		model.KeyName:       "Review 6 Incoming",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	legacyID, currentID := networkProgressIDFixtures(t, incoming)

	rawBackup := func() []byte {
		t.Helper()
		raw, err := json.Marshal(BackupPayload{
			Version:    1,
			ExportedAt: time.Now().UTC(),
			Settings:   map[string]string{},
			Configs: []*model.Config{{
				ID:        "cfg-review6-v1",
				Title:     "Review 6 V1",
				Type:      model.ConfigTypeRemote,
				RemoteURL: rawURL,
				Channels:  []model.Channel{incoming},
				CreatedAt: time.Unix(100, 0),
				UpdatedAt: time.Unix(100, 0),
			}},
			Favorites:   []model.Favorite{},
			UserProxies: []model.UserProxy{},
			PlaybackProgress: []model.PlaybackProgress{{
				ID: legacyID, Kind: "network", PositionSec: 42, DurationSec: 600,
				UpdatedAt: time.Unix(9000, 0),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	for _, tc := range []struct {
		name string
		dest model.Channel
	}{
		{"headerless destination route", model.Channel{model.KeyName: "Review 6 Destination", model.KeyURL: rawURL}},
		{"header-scoped destination route", model.Channel{model.KeyName: "Review 6 Destination", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token="}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if _, err := st.ToggleFavorite(tc.dest); err != nil {
				t.Fatal(err)
			}
			// Destination holds its own current checkpoint at the address the incoming legacy
			// ID uses.
			if _, err := st.db.Exec(
				`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
				 VALUES (?, 'network', 5, 100, 5000)`,
				legacyID,
			); err != nil {
				t.Fatal(err)
			}
			if _, err := st.ImportBackup(rawBackup(), BackupRestoreMerge); err != nil {
				t.Fatalf("merge restore = %v", err)
			}

			dest, ok, err := st.GetPlaybackProgress(legacyID)
			if err != nil || !ok || dest.PositionSec != 5 {
				t.Fatalf("destination checkpoint at %q = %+v, present=%v, err=%v; want it preserved at position 5",
					legacyID, dest, ok, err)
			}
			imported, ok, err := st.GetPlaybackProgress(currentID)
			if err != nil || !ok || imported.PositionSec != 42 {
				t.Fatalf("incoming checkpoint at %q = %+v, present=%v, err=%v; want the migrated position 42",
					currentID, imported, ok, err)
			}
		})
	}
}

// TestWave5Review6BlockedChainedMovePropagatesBackward covers Review #6 finding 2. With planned
// moves A -> B -> C and a local checkpoint at C, B -> C is blocked, so B stays a distinct
// checkpoint. A -> B must be blocked too instead of collapsing A and B into one row.
func TestWave5Review6BlockedChainedMovePropagatesBackward(t *testing.T) {
	const rawURL = "https://review6-chain.example/live.m3u8"
	routeA := model.Channel{
		model.KeyName:       "Review 6 Chain A",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token=",
	}
	routeB := model.Channel{
		model.KeyName:       "Review 6 Chain B",
		model.KeyURL:        rawURL,
		model.KeyHTTPHeader: "X-Token:\nY-Token=",
	}
	bareID := "net:" + rawURL
	idAfterA := bareID + "\x00" + routeA.RequestHeaderIdentity()
	idAfterB := bareID + "\x00" + routeB.RequestHeaderIdentity()
	if routeB.LegacyRequestHeaderIdentity() == "" || idAfterA != bareID+"\x00"+routeB.LegacyRequestHeaderIdentity() {
		t.Fatalf("fixture is not a move chain: B legacy identity = %q", routeB.LegacyRequestHeaderIdentity())
	}
	if idAfterB == idAfterA || idAfterB == bareID {
		t.Fatalf("fixture identities not distinct: bare=%q A=%q B=%q", bareID, idAfterA, idAfterB)
	}
	channelsJSON, err := json.Marshal([]model.Channel{routeA, routeB})
	if err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(t.TempDir(), "chain-block.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
		 VALUES ('cfg-review6-chain', 'Review 6 Chain', 'remote', ?, 1, 1)`,
		string(channelsJSON),
	); err != nil {
		st.Close()
		t.Fatal(err)
	}
	for _, row := range []struct {
		id       string
		kind     string
		position float64
		updated  int64
	}{
		{bareID, "network", 10, 1000},
		{idAfterA, "network", 20, 2000},
		{idAfterB, "local", 5, 5000},
	} {
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
			 VALUES (?, ?, ?, 100, ?)`,
			row.id, row.kind, row.position, row.updated,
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
	check := func(id, kind string, position float64) {
		t.Helper()
		progress, ok, err := st.GetPlaybackProgress(id)
		if err != nil || !ok || progress.Kind != kind || progress.PositionSec != position {
			t.Fatalf("progress at %q = %+v, present=%v, err=%v; want kind %q position %v",
				id, progress, ok, err, kind, position)
		}
	}
	check(bareID, "network", 10)
	check(idAfterA, "network", 20)
	check(idAfterB, "local", 5)
}

// TestWave5Review6SchemaV5MigratesWithHistorySnapshotOwners covers Review #6 finding 3. On a
// prerelease schema-v5 database the checkpoint migration ignored the pre-deduplication history
// snapshots, so an older X-Token= row that was the only ownership evidence for a bare
// checkpoint was erased by deduplication before the re-key looked for it.
func TestWave5Review6SchemaV5MigratesWithHistorySnapshotOwners(t *testing.T) {
	const rawURL = "https://review6-v5.example/live.m3u8"
	equalsCh := model.Channel{
		model.KeyName:       "Review 6 V5",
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

	dbPath := filepath.Join(t.TempDir(), "schema-v5.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		key      string
		chJSON   string
		seq      int64
		playedAt int64
	}{
		{"review6-v5-equals", string(equalsJSON), 0, 1000},
		{"review6-v5-colon", string(colonJSON), 1, 2000},
	} {
		if _, err := st.db.Exec(
			`INSERT INTO recently_play (key, config_id, channel_json, seq, played_at) VALUES (?, '', ?, ?, ?)`,
			row.key, row.chJSON, row.seq, row.playedAt,
		); err != nil {
			st.Close()
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec(
		`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at)
		 VALUES (?, 'network', 42.5, 100, 1000)`,
		legacyID,
	); err != nil {
		st.Close()
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`DELETE FROM kv_settings WHERE k IN (?, ?)`,
		headerKeyMigrationVersionKey, checkpointIdentityMigrationKey,
	); err != nil {
		st.Close()
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`PRAGMA user_version = 5`); err != nil {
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
	assertProgressMoved(t, st, legacyID, currentID)
}

// TestWave5Review6SettingsVersionPublishesMonotonicMax covers Review #6 finding 4. Committed
// revisions must be published with an atomic max: a late publish of an older revision cannot
// move SettingsVersion backward even when two handles commit out of publishing order.
func TestWave5Review6SettingsVersionPublishesMonotonicMax(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.recordSettingsVersion(9)
	st.recordSettingsVersion(4)
	if got := st.SettingsVersion(); got != 9 {
		t.Fatalf("SettingsVersion after out-of-order publish = %d, want the maximum 9", got)
	}
	st.recordSettingsVersion(9)
	if got := st.SettingsVersion(); got != 9 {
		t.Fatalf("equal revision moved the counter: %d", got)
	}
}

// TestWave5Review6SettingsVersionConcurrentWritesStayMonotonic is the end-to-end half of
// finding 4: while two handles write settings concurrently, a poller must never observe the
// revision move backward and both handles must end at the persisted revision.
func TestWave5Review6SettingsVersionConcurrentWritesStayMonotonic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings-monotonic.db")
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

	var successes atomic.Uint64
	var backward atomic.Bool
	stop := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		last := [2]uint64{}
		for {
			select {
			case <-stop:
				return
			default:
			}
			for i, st := range [2]*Store{a, b} {
				got := st.SettingsVersion()
				if got < last[i] {
					backward.Store(true)
				}
				last[i] = got
			}
			runtime.Gosched()
		}
	}()

	var wg sync.WaitGroup
	for _, st := range [2]*Store{a, b} {
		wg.Add(1)
		go func(st *Store) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				// A concurrent writer can lose the SQLite upgrade race; only successful
				// commits advance the persisted revision, so count those.
				if err := st.SetSetting("review6-monotonic", strconv.Itoa(i)); err == nil {
					successes.Add(1)
				}
			}
		}(st)
	}
	wg.Wait()
	close(stop)
	<-pollDone

	if backward.Load() {
		t.Fatal("SettingsVersion moved backward during concurrent writes")
	}
	want := successes.Load()
	if got := a.SettingsVersion(); got != want {
		t.Fatalf("first handle revision = %d, want the persisted %d", got, want)
	}
	if got := b.SettingsVersion(); got != want {
		t.Fatalf("second handle revision = %d, want the persisted %d", got, want)
	}
}

// TestWave5Review6SettingsVersionAliasesShareFileIdentity covers Review #6 finding 5. Two
// spellings of the same SQLite file (case aliases on a case-insensitive filesystem, hard links
// elsewhere) must share one cached revision counter, because they are the same database.
func TestWave5Review6SettingsVersionAliasesShareFileIdentity(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lower := filepath.Join(realDir, "store.db")
	if err := os.WriteFile(lower, []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	upperDir := filepath.Join(dir, "REAL")
	alias := filepath.Join(upperDir, "store.db")
	if _, err := os.Stat(upperDir); err != nil {
		// Case-sensitive filesystem: a hard link is the same underlying file identity.
		alias = filepath.Join(dir, "alias.db")
		if err := os.Link(lower, alias); err != nil {
			t.Skipf("filesystem supports neither case aliases nor hard links: %v", err)
		}
	}

	version, key := sharedSettingsVersion(lower, false)
	defer releaseSettingsVersion(key)
	version.Store(7)
	aliasVersion, aliasKey := sharedSettingsVersion(alias, false)
	defer releaseSettingsVersion(aliasKey)
	if aliasVersion != version || aliasKey != key {
		t.Fatalf("aliased path got an independent counter: key %q vs %q", aliasKey, key)
	}
	if got := aliasVersion.Load(); got != 7 {
		t.Fatalf("aliased counter value = %d, want the shared 7", got)
	}
}

// TestWave5Review6SettingsVersionReplacedFileGetsFreshCounter is the recovery half of finding 5:
// when the database file is replaced (OpenOrRecover quarantines and recreates it), the new file
// identity must receive a fresh cache entry instead of mutating the old database's counter.
func TestWave5Review6SettingsVersionReplacedFileGetsFreshCounter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("replacing an existing path with os.Rename is not supported on Windows")
	}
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

// TestWave5Review6MergeDeduplicatesDisplacedLegacyFavorite covers Review #6 finding 6. The
// destination stores favorite A under the address incoming favorite B occupies, while the same
// merge also writes the identical A at its canonical key. Relocating the displaced A to a
// #legacy slot duplicates it; it must be recognized as the record the incoming row already
// restores and dropped instead.
func TestWave5Review6MergeDeduplicatesDisplacedLegacyFavorite(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	favA := model.Channel{
		model.KeyName:  "Review 6 Favorite A",
		model.KeyURL:   "https://review6-favorites.example/a.m3u8",
		model.KeyTvgID: "review6-fav-a",
	}
	favB := model.Channel{
		model.KeyName:  "Review 6 Favorite B",
		model.KeyURL:   "https://review6-favorites.example/b.m3u8",
		model.KeyTvgID: "review6-fav-b",
	}
	keyA := favA.Clone().RecomputeKey()
	keyB := favB.Clone().RecomputeKey()
	if keyA == "" || keyB == "" || keyA == keyB {
		t.Fatalf("fixture canonical keys not distinct: A=%q B=%q", keyA, keyB)
	}
	// Destination holds A under the address B's incoming row uses.
	aJSON, err := json.Marshal(favA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 10)`,
		keyB, string(aJSON),
	); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Settings:   map[string]string{},
		Configs:    []*model.Config{},
		Favorites: []model.Favorite{
			{Key: keyA, Channel: favA, Seq: 0, CreatedAt: time.Unix(100, 0)},
			{Key: keyB, Channel: favB, Seq: 1, CreatedAt: time.Unix(101, 0)},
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
	if len(favorites) != 2 {
		t.Fatalf("favorites after merge = %d (%+v), want exactly A and B", len(favorites), favorites)
	}
	byKey := make(map[string]model.Favorite, len(favorites))
	for _, fav := range favorites {
		byKey[fav.Key] = fav
	}
	if fav, ok := byKey[keyA]; !ok || fav.Channel[model.KeyTvgID] != "review6-fav-a" {
		t.Fatalf("canonical favorite A missing: %+v", byKey)
	}
	if fav, ok := byKey[keyB]; !ok || fav.Channel[model.KeyTvgID] != "review6-fav-b" {
		t.Fatalf("favorite B missing at its key: %+v", byKey)
	}
}

// TestWave5Review6ReplaceRejectsUnsupportedCheckpointIdentityVersion covers Review #6 finding
// 8. A replace restore must validate checkpointIdentityVersion before touching any table; an
// unsupported generation would otherwise be accepted and recorded as fully migrated.
func TestWave5Review6ReplaceRejectsUnsupportedCheckpointIdentityVersion(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	keep := model.Channel{
		model.KeyName: "Review 6 Keep",
		model.KeyURL:  "https://review6-version.example/keep.m3u8",
	}
	if _, err := st.ToggleFavorite(keep); err != nil {
		t.Fatal(err)
	}

	for _, version := range []int{-1, checkpointIdentityVersion + 1} {
		raw, err := json.Marshal(BackupPayload{
			Version:                   currentBackupVersion,
			ExportedAt:                time.Now().UTC(),
			Settings:                  map[string]string{},
			Configs:                   []*model.Config{},
			Favorites:                 []model.Favorite{},
			UserProxies:               []model.UserProxy{},
			CheckpointIdentityVersion: version,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreReplace); err == nil {
			t.Fatalf("replace restore accepted unsupported checkpointIdentityVersion %d", version)
		}
		favorites, err := st.ListFavorites()
		if err != nil {
			t.Fatal(err)
		}
		if len(favorites) != 1 || favorites[0].Key != keep.Clone().RecomputeKey() {
			t.Fatalf("failed restore with version %d mutated the store: %+v", version, favorites)
		}
	}
}
