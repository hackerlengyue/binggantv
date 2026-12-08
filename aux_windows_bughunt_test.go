package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ncruces/go-sqlite3/driver"

	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

// TestAuxWindowsBughuntStalkerSessionPersistence covers a Stalker catalog fetch
// that negotiated a new endpoint/token: the pair must reach the live config and
// its SQLite row, empty refreshed values must not erase a working pair, and a
// connection edit that cleared the cache must win over a stale fetch.
func TestAuxWindowsBughuntStalkerSessionPersistence(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	t.Cleanup(a.shutdown)

	const portalEndpoint = "http://portal.example/portal.php"
	cfg := &model.Config{
		ID:        "stalker-portal",
		Type:      model.ConfigTypeStalker,
		Title:     "Portal",
		RemoteURL: portalEndpoint,
		Password:  "00:1A:79:00:00:01",
		MetaData:  map[string]string{"endpoint": portalEndpoint},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save stalker config: %v", err)
	}
	live := a.findConfigByID(cfg.ID)
	if live == nil {
		t.Fatal("saved config missing from memory")
	}

	// The fetch writes the refreshed pair into its request snapshot only; the
	// persistence step must copy it onto the live config and the row.
	snap := captureStalkerCatalogSnapshot(live)
	a.persistRefreshedStalkerSession(cfg.ID, snap, map[string]string{
		"endpoint": "http://portal.example/c/",
		"token":    "fresh-token",
	})
	stored, err := db.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	for _, got := range []map[string]string{live.MetaData, stored.MetaData} {
		if got["endpoint"] != "http://portal.example/c/" || got["token"] != "fresh-token" {
			t.Fatalf("refreshed session not persisted: %+v", got)
		}
	}
	if live.Rev != stored.Rev {
		t.Fatalf("live rev %d does not match stored rev %d after persistence", live.Rev, stored.Rev)
	}

	// A fetch that negotiated nothing must leave the session alone.
	snap = captureStalkerCatalogSnapshot(live)
	a.persistRefreshedStalkerSession(cfg.ID, snap, map[string]string{})
	if live.MetaData["endpoint"] != "http://portal.example/c/" || live.MetaData["token"] != "fresh-token" {
		t.Fatalf("empty refresh erased the session: %+v", live.MetaData)
	}

	// Clearing the pair (a portal/MAC edit) while the fetch was in flight makes
	// the stale result ineligible.
	snap = captureStalkerCatalogSnapshot(live)
	live.MetaData["endpoint"] = ""
	delete(live.MetaData, "token")
	a.persistRefreshedStalkerSession(cfg.ID, snap, map[string]string{
		"endpoint": "http://stale.example/c/",
		"token":    "stale-token",
	})
	if live.MetaData["endpoint"] == "http://stale.example/c/" || live.MetaData["token"] == "stale-token" {
		t.Fatalf("stale fetch resurrected a session cleared by a connection edit: %+v", live.MetaData)
	}
}

// saveStalkerBughuntConfig saves a Stalker config through the normal path and
// returns its live pointer.
func saveStalkerBughuntConfig(t *testing.T, a *app, id, portal, mac string) *model.Config {
	t.Helper()
	cfg := &model.Config{
		ID:        id,
		Type:      model.ConfigTypeStalker,
		Title:     "Portal",
		RemoteURL: portal,
		Password:  mac,
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save stalker config: %v", err)
	}
	live := a.findConfigByID(id)
	if live == nil {
		t.Fatalf("saved config %s missing from memory", id)
	}
	return live
}

// requireStalkerSessionCleared fails when either live memory or the SQLite row
// of id carries a cached Stalker session.
func requireStalkerSessionCleared(t *testing.T, live *model.Config, db *store.Store, id, step string) {
	t.Helper()
	stored, err := db.GetConfig(id)
	if err != nil {
		t.Fatalf("%s: read stored config: %v", step, err)
	}
	for name, got := range map[string]*model.Config{"live": live, "stored": stored} {
		if ep := got.MetaData["endpoint"]; ep != "" {
			t.Fatalf("%s: %s config kept a stale endpoint %q: %+v", step, name, ep, got.MetaData)
		}
		if tok := got.MetaData["token"]; tok != "" {
			t.Fatalf("%s: %s config kept a stale token %q: %+v", step, name, tok, got.MetaData)
		}
	}
}

// openMigratedRevZeroStore creates a file-backed store whose one Stalker config
// still carries rev 0, the state a database migrated from before config
// revisions existed has (the rev column was added with DEFAULT 0). A raw
// SQLite handle stamps the revision after the first store handle closes, then
// the store is reopened over the same file.
func openMigratedRevZeroStore(t *testing.T, cfg *model.Config) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "migrated.db")
	first, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := first.SaveConfig(cfg); err != nil {
		_ = first.Close()
		t.Fatalf("save migrated config: %v", err)
	}
	if rev, err := first.GetConfigRev(cfg.ID); err != nil || rev <= 0 {
		_ = first.Close()
		t.Fatalf("saved revision = %d, %v; want a revision a pre-migration row would not have", rev, err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first store handle: %v", err)
	}
	raw, err := driver.Open(path)
	if err != nil {
		t.Fatalf("open raw sqlite handle: %v", err)
	}
	if _, err := raw.Exec(`UPDATE configs SET rev = 0 WHERE id = ?`, cfg.ID); err != nil {
		_ = raw.Close()
		t.Fatalf("reset migrated revision: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw sqlite handle: %v", err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestAuxWindowsBughuntStalkerStaleSessionRejectedAfterConnectionEdit covers a
// fetch that started with an empty endpoint/token while the user saved a new
// portal URL or MAC: the old snapshot's refreshed session must be refused even
// though its (empty) pair still equals the cleared cache.
func TestAuxWindowsBughuntStalkerStaleSessionRejectedAfterConnectionEdit(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	t.Cleanup(a.shutdown)

	const (
		id     = "stalker-conn-edit"
		oldURL = "http://old.example/portal.php"
		newURL = "http://new.example/portal.php"
		oldMAC = "00:1A:79:00:00:01"
		newMAC = "{{MAC_9qkv2m4z}}"
	)
	live := saveStalkerBughuntConfig(t, a, id, oldURL, oldMAC)
	// The fetch starts from a config with no cached session at all.
	snap := captureStalkerCatalogSnapshot(live)
	refreshed := map[string]string{
		"endpoint": "http://old.example/c/",
		"token":    "fresh-token",
	}

	// Save a different portal URL while the fetch is in flight; the edit form
	// clears the cached session with the connection change.
	meta := *live
	meta.RemoteURL = newURL
	meta.MetaData = cloneStringMap(live.MetaData)
	delete(meta.MetaData, "endpoint")
	delete(meta.MetaData, "token")
	if err := a.saveEditedStalkerConnection(live, &meta); err != nil {
		t.Fatalf("save edited portal URL: %v", err)
	}
	a.persistRefreshedStalkerSession(id, snap, refreshed)
	requireStalkerSessionCleared(t, live, db, id, "after URL edit")
	if live.RemoteURL != newURL {
		t.Fatalf("live URL after stale session = %q, want %q", live.RemoteURL, newURL)
	}
	if stored, err := db.GetConfig(id); err != nil || stored.RemoteURL != newURL {
		t.Fatalf("stored URL after stale session = %q, %v; want %q", stored.RemoteURL, err, newURL)
	}

	// Now edit only the MAC on the new URL: the snapshot (old MAC) must not
	// re-attach a session to the rebound client identity either.
	snap = captureStalkerCatalogSnapshot(live)
	meta = *live
	meta.Password = newMAC
	meta.MetaData = cloneStringMap(live.MetaData)
	delete(meta.MetaData, "endpoint")
	delete(meta.MetaData, "token")
	if err := a.saveEditedStalkerConnection(live, &meta); err != nil {
		t.Fatalf("save edited MAC: %v", err)
	}
	a.persistRefreshedStalkerSession(id, snap, refreshed)
	requireStalkerSessionCleared(t, live, db, id, "after MAC edit")
	if normalizeStalkerMAC(live.Password) != normalizeStalkerMAC(newMAC) {
		t.Fatalf("live MAC after stale session = %q, want %q", live.Password, newMAC)
	}
}

// TestAuxWindowsBughuntStalkerCommittedEditBeatsCatalogCallback covers the race
// where an async connection edit commits its row to SQLite first, then the
// catalog's UI completion drains before the edit's own completion: the catalog
// must not write the stale in-memory row (old URL, cleared session) over the
// committed edit, which must still apply to live memory afterwards.
func TestAuxWindowsBughuntStalkerCommittedEditBeatsCatalogCallback(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	t.Cleanup(a.shutdown)
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	const (
		id     = "stalker-async-edit"
		oldURL = "http://old.example/portal.php"
		newURL = "http://new.example/portal.php"
	)
	live := saveStalkerBughuntConfig(t, a, id, oldURL, "00:1A:79:00:00:01")
	snap := captureStalkerCatalogSnapshot(live)

	meta := *live
	meta.RemoteURL = newURL
	meta.MetaData = cloneStringMap(live.MetaData)
	delete(meta.MetaData, "endpoint")
	delete(meta.MetaData, "token")
	a.saveEditedStalkerConnectionAsync(live, &meta, false)

	// The writer commits SQLite first and queues its UI completion.
	var editDone func()
	select {
	case editDone = <-dispatchCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the async connection edit completion")
	}
	stored, err := db.GetConfig(id)
	if err != nil {
		t.Fatalf("read committed edit: %v", err)
	}
	if stored.RemoteURL != newURL {
		t.Fatalf("edit did not commit before the catalog callback: stored URL %q, want %q", stored.RemoteURL, newURL)
	}
	if live.RemoteURL != oldURL {
		t.Fatalf("live URL moved before the edit completion: %q, want %q", live.RemoteURL, oldURL)
	}

	// The catalog completion drains before the edit's UI callback. The stale
	// session must not revert the committed row or advance its revision.
	a.persistRefreshedStalkerSession(id, snap, map[string]string{
		"endpoint": "http://old.example/c/",
		"token":    "fresh-token",
	})
	stored, err = db.GetConfig(id)
	if err != nil {
		t.Fatalf("read row after stale catalog callback: %v", err)
	}
	if stored.RemoteURL != newURL {
		t.Fatalf("stale catalog callback reverted the committed URL: %q, want %q", stored.RemoteURL, newURL)
	}
	requireStalkerSessionCleared(t, live, db, id, "before edit completion")

	// The edit's completion now lands: its committed row must win in live
	// memory as well, with the connection change's session clearing intact.
	editDone()
	if live.RemoteURL != newURL {
		t.Fatalf("edit completion did not apply the new URL: %q, want %q", live.RemoteURL, newURL)
	}
	requireStalkerSessionCleared(t, live, db, id, "after edit completion")
	if fresh, err := db.GetConfig(id); err != nil || live.Rev != fresh.Rev {
		t.Fatalf("live rev %d does not match stored rev after edit completion: %v", live.Rev, err)
	}
}

// TestAuxWindowsBughuntStalkerSessionRefusedWhenStoreRowMoved covers a store
// row that moved in SQLite while live memory still holds the request-start
// state (a completed write whose UI application is pending, with no edit
// guard): the catalog completion must re-read the row and refuse to patch its
// stale metadata over it.
func TestAuxWindowsBughuntStalkerSessionRefusedWhenStoreRowMoved(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	t.Cleanup(a.shutdown)

	const (
		id     = "stalker-row-moved"
		oldURL = "http://old.example/portal.php"
		newURL = "http://moved.example/portal.php"
	)
	live := saveStalkerBughuntConfig(t, a, id, oldURL, "00:1A:79:00:00:01")
	snap := captureStalkerCatalogSnapshot(live)

	// A committed metadata write that live memory has not applied yet.
	moved := *live
	moved.RemoteURL = newURL
	moved.MetaData = cloneStringMap(live.MetaData)
	if _, err := db.UpdateConfigMetadata(&moved); err != nil {
		t.Fatalf("move stored row: %v", err)
	}

	a.persistRefreshedStalkerSession(id, snap, map[string]string{
		"endpoint": "http://old.example/c/",
		"token":    "fresh-token",
	})
	stored, err := db.GetConfig(id)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if stored.RemoteURL != newURL {
		t.Fatalf("stale session patch reverted the moved store row: %q, want %q", stored.RemoteURL, newURL)
	}
	requireStalkerSessionCleared(t, live, db, id, "after moved store row")
}

// TestAuxWindowsBughuntStalkerSessionRefusedAfterRevisionBump covers a background
// channel refresh that commits its full row between the catalog completion's
// GetConfig read and its metadata write: the revision moved while every editable
// metadata column stayed the same, so the session patch must match no row and
// be refused instead of bumping the revision and writing the stale session.
func TestAuxWindowsBughuntStalkerSessionRefusedAfterRevisionBump(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	t.Cleanup(a.shutdown)

	const id = "stalker-bg-rev"
	live := saveStalkerBughuntConfig(t, a, id, "http://portal.example/portal.php", "00:1A:79:00:00:01")
	snap := captureStalkerCatalogSnapshot(live)
	revBefore := snap.origin.Rev
	if revBefore <= 0 {
		t.Fatalf("snapshot revision = %d, want the live config's persisted revision", revBefore)
	}

	// The refresh lists a channel, which rewrites channels_json and rev but no
	// user-editable metadata column; it commits right after the catalog
	// completion read the row and before its metadata write runs.
	var refreshCommitted bool
	a.testBeforeStoreWrite = func() {
		a.testBeforeStoreWrite = nil
		stored, err := db.GetConfig(id)
		if err != nil {
			t.Fatalf("read stored config before background refresh: %v", err)
		}
		stored.Channels = []model.Channel{{
			model.KeyName: "Refreshed",
			model.KeyURL:  "https://example.test/refreshed.m3u8",
		}}
		prep, err := store.PrepareConfigSaveNormalized(stored)
		if err != nil {
			t.Fatalf("prepare background refresh: %v", err)
		}
		if _, err := db.SavePreparedConfigCAS(prep, stored.Rev); err != nil {
			t.Fatalf("commit background refresh: %v", err)
		}
		refreshCommitted = true
	}

	a.persistRefreshedStalkerSession(id, snap, map[string]string{
		"endpoint": "http://portal.example/c/",
		"token":    "fresh-token",
	})
	if !refreshCommitted {
		t.Fatal("background refresh did not commit before the session write")
	}

	stored, err := db.GetConfig(id)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	// The stale write matched no row: the revision stays at the one the refresh
	// committed, the refreshed channels survive, and neither the row nor live
	// memory carries the session.
	if stored.Rev != revBefore+1 {
		t.Fatalf("stored revision after refused session write = %d, want %d (only the background refresh)", stored.Rev, revBefore+1)
	}
	if len(stored.Channels) != 1 || stored.Channels[0].Name() != "Refreshed" {
		t.Fatalf("background refresh channels lost: %+v", stored.Channels)
	}
	requireStalkerSessionCleared(t, live, db, id, "after refused session write")
	if live.Rev != revBefore {
		t.Fatalf("live revision = %d, want %d (the refused write must not advance live memory)", live.Rev, revBefore)
	}
}

// TestAuxWindowsBughuntMigratedStalkerSessionPersistsAtRevZero covers a Stalker
// config migrated from before config revisions existed (rev 0) with no cached
// session: a VOD load that completes the portal handshake must persist the
// negotiated endpoint/token into BOTH live memory and SQLite, advancing the
// row to rev 1 instead of skipping persistence.
func TestAuxWindowsBughuntMigratedStalkerSessionPersistsAtRevZero(t *testing.T) {
	cfg := &model.Config{
		ID:        "stalker-migrated",
		Type:      model.ConfigTypeStalker,
		Title:     "Portal",
		RemoteURL: "http://portal.example/portal.php",
		Password:  "00:1A:79:00:00:01",
	}
	db := openMigratedRevZeroStore(t, cfg)
	a := newAppWithStore(db)
	t.Cleanup(a.shutdown)

	live := a.findConfigByID(cfg.ID)
	if live == nil {
		t.Fatal("migrated config missing from memory")
	}
	if live.Rev != 0 {
		t.Fatalf("migrated live revision = %d, want 0", live.Rev)
	}
	snap := captureStalkerCatalogSnapshot(live)
	if snap.origin.Rev != 0 {
		t.Fatalf("snapshot revision = %d, want 0", snap.origin.Rev)
	}

	a.persistRefreshedStalkerSession(cfg.ID, snap, map[string]string{
		"endpoint": "http://portal.example/c/",
		"token":    "fresh-token",
	})

	stored, err := db.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	for name, got := range map[string]*model.Config{"live": live, "stored": stored} {
		if got.MetaData["endpoint"] != "http://portal.example/c/" || got.MetaData["token"] != "fresh-token" {
			t.Fatalf("%s config did not persist the negotiated session: %+v", name, got.MetaData)
		}
	}
	if stored.Rev != 1 {
		t.Fatalf("stored revision = %d, want 1 after the migrated session write", stored.Rev)
	}
	if live.Rev != 1 {
		t.Fatalf("live revision = %d, want 1 after the migrated session write", live.Rev)
	}
}

// TestAuxWindowsBughuntMigratedStalkerSessionRevZeroBumpRejected covers the
// other half of the rev-0 contract: a concurrent full-row commit that bumps a
// migrated row 0 -> 1 before the session write must still reject the stale
// patch atomically, leaving both the row and live memory without the session.
func TestAuxWindowsBughuntMigratedStalkerSessionRevZeroBumpRejected(t *testing.T) {
	cfg := &model.Config{
		ID:        "stalker-migrated-cas",
		Type:      model.ConfigTypeStalker,
		Title:     "Portal",
		RemoteURL: "http://portal.example/portal.php",
		Password:  "00:1A:79:00:00:01",
	}
	db := openMigratedRevZeroStore(t, cfg)
	a := newAppWithStore(db)
	t.Cleanup(a.shutdown)

	live := a.findConfigByID(cfg.ID)
	if live == nil {
		t.Fatal("migrated config missing from memory")
	}
	if live.Rev != 0 {
		t.Fatalf("migrated live revision = %d, want 0", live.Rev)
	}
	snap := captureStalkerCatalogSnapshot(live)

	// A background full-row commit lands between the catalog completion's
	// GetConfig read and its metadata write, bumping the migrated row 0 -> 1.
	var bumped bool
	a.testBeforeStoreWrite = func() {
		a.testBeforeStoreWrite = nil
		stored, err := db.GetConfig(cfg.ID)
		if err != nil {
			t.Fatalf("read migrated config: %v", err)
		}
		prep, err := store.PrepareConfigSaveNormalized(stored)
		if err != nil {
			t.Fatalf("prepare background refresh: %v", err)
		}
		if _, err := db.SavePreparedConfigCAS(prep, stored.Rev); err != nil {
			t.Fatalf("commit background refresh: %v", err)
		}
		bumped = true
	}
	a.persistRefreshedStalkerSession(cfg.ID, snap, map[string]string{
		"endpoint": "http://portal.example/c/",
		"token":    "fresh-token",
	})
	if !bumped {
		t.Fatal("background revision bump did not commit before the session write")
	}

	stored, err := db.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if stored.Rev != 1 {
		t.Fatalf("stored revision = %d, want 1 (only the background bump)", stored.Rev)
	}
	requireStalkerSessionCleared(t, live, db, cfg.ID, "after rev-0 bump")
	if live.Rev != 0 {
		t.Fatalf("live revision = %d, want 0 (the refused write must not advance live memory)", live.Rev)
	}
}

// TestAuxWindowsBughuntConfigMetadataCheckedRevRequiresRevision covers the store
// contract behind the Stalker session write: a rev-checked metadata update whose
// snapshot revision no longer matches the row is refused atomically, even
// though every editable column still matches, and the row keeps the newer
// revision and the background commit's data.
func TestAuxWindowsBughuntConfigMetadataCheckedRevRequiresRevision(t *testing.T) {
	db := openMemoryStore(t)
	cfg := &model.Config{ID: "rev-cas", Title: "Before", Type: model.ConfigTypeRemote, RemoteURL: "https://example.test/list.m3u"}
	if err := db.SaveConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	origin, err := db.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("read origin: %v", err)
	}
	if origin.Rev <= 0 {
		t.Fatalf("stored revision = %d, want a persisted revision", origin.Rev)
	}

	// A background full-row commit (a channel refresh) advances the revision
	// without touching any user-editable metadata column.
	refreshed, err := db.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("read refresh base: %v", err)
	}
	refreshed.Channels = []model.Channel{{
		model.KeyName: "Refreshed",
		model.KeyURL:  "https://example.test/refreshed.m3u8",
	}}
	prep, err := store.PrepareConfigSaveNormalized(refreshed)
	if err != nil {
		t.Fatalf("prepare refresh: %v", err)
	}
	if _, err := db.SavePreparedConfigCAS(prep, refreshed.Rev); err != nil {
		t.Fatalf("commit background refresh: %v", err)
	}

	// The stale snapshot's metadata columns all still match the row, so only
	// the revision can reject this write.
	edit := *origin
	edit.Title = "Edited"
	if _, err := db.UpdateConfigMetadataCheckedRev(&edit, origin); !errors.Is(err, store.ErrConfigConflict) {
		t.Fatalf("stale revision write = %v, want ErrConfigConflict", err)
	}
	stored, err := db.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if stored.Rev != origin.Rev+1 {
		t.Fatalf("stored revision after refused write = %d, want %d (only the background refresh)", stored.Rev, origin.Rev+1)
	}
	if stored.Title != "Before" {
		t.Fatalf("refused write applied the stale title: %q", stored.Title)
	}
	if len(stored.Channels) != 1 || stored.Channels[0].Name() != "Refreshed" {
		t.Fatalf("background refresh channels lost: %+v", stored.Channels)
	}
}

// TestAuxWindowsBughuntConvertToXtreamSyncsNativeTitle covers the Add form's
// Xtream conversion: it rewrites the detected address into credentials, switches
// to the Xtream tab, and moves the config window's stored native title key so
// the OS title no longer says 添加订阅配置.
func TestAuxWindowsBughuntConvertToXtreamSyncsNativeTitle(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	m := &windowManager{app: a}
	registerWindowManager(a, m)
	t.Cleanup(func() { unregisterWindowManager(a) })

	a.addModalOpen = true
	a.addTabIndex = 0
	a.formURL = "http://portal.example:8080/get.php?username=alice&password=s3cret"
	a.convertAddFormToXtream(a.formURL)

	if a.addTabIndex != 4 {
		t.Fatalf("add tab = %d, want the Xtream tab", a.addTabIndex)
	}
	if a.formURL != "http://portal.example:8080" || a.formUsername != "alice" || a.formPassword != "s3cret" {
		t.Fatalf("converted form = %q / %q / %q", a.formURL, a.formUsername, a.formPassword)
	}
	if a.formTitle != "portal.example:8080" {
		t.Fatalf("converted title = %q", a.formTitle)
	}
	m.mu.Lock()
	key := m.configFormTitleKey
	m.mu.Unlock()
	if want := "添加 Xtream Codes"; key != want {
		t.Fatalf("config window title key = %q, want %q", key, want)
	}
}

// TestAuxWindowsBughuntBrowserHistorySwitchOnChange covers the 记录历史 switch:
// a user click must flip historyPaused and persist the device-local preference.
func TestAuxWindowsBughuntBrowserHistorySwitchOnChange(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	t.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	a.ensureBrowserPrefs(st)
	st.setShowHistory(true)
	tt := newUITester(t, a.browserWindowView, 1120, 720)
	tt.Frame()

	switchBounds := func() ui.Rect {
		t.Helper()
		info, ok := tt.AccessByRole(ui.RoleSwitch, "记录历史")
		if !ok {
			t.Fatalf("history switch missing: %v", tt.Texts())
		}
		return info.Bounds
	}
	pausedNow := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.historyPaused
	}

	tt.ClickAt(switchBounds().Center())
	tt.Frame()
	if !pausedNow() {
		t.Fatal("clicking the history switch did not pause recording")
	}
	if v, ok, err := db.GetSetting(browser.HistoryPausedSettingKey); err != nil || !ok || v != "1" {
		t.Fatalf("paused preference = %q, %v, %v", v, ok, err)
	}

	tt.ClickAt(switchBounds().Center())
	tt.Frame()
	if pausedNow() {
		t.Fatal("clicking the history switch again did not resume recording")
	}
	if v, ok, err := db.GetSetting(browser.HistoryPausedSettingKey); err != nil || !ok || v != "0" {
		t.Fatalf("resumed preference = %q, %v, %v", v, ok, err)
	}
}

// TestAuxWindowsBughuntSeriesEpisodePickerEnterActivates covers Enter on the
// episode list: with a row chosen, Enter must play that episode, not stay dead.
func TestAuxWindowsBughuntSeriesEpisodePickerEnterActivates(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.disableVideoOpen = true
	cfg := &model.Config{ID: "catalog", Type: model.ConfigTypeXtream}
	a.setConfigs([]*model.Config{cfg})
	st := a.vodSeries()
	st.modalOpen, st.modalCfgID = true, cfg.ID
	st.modalSeries = source.SeriesItem{SeriesID: "series", Name: "Series"}
	entry := a.seriesInfoCacheEntryFor(cfg, st.modalSeries.SeriesID)
	entry.loaded = true
	episodes := []source.SeriesEpisode{
		{Season: 1, EpisodeNum: 1, Title: "First", Channel: model.Channel{model.KeyName: "First", model.KeyURL: "https://example.test/1.m3u8"}},
		{Season: 1, EpisodeNum: 2, Title: "Second", Channel: model.Channel{model.KeyName: "Second", model.KeyURL: "https://example.test/2.m3u8"}},
	}
	entry.info = &source.SeriesInfoResult{Series: st.modalSeries, Seasons: []source.SeriesSeason{{SeasonNumber: 1, Episodes: episodes}}}

	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountSeriesPickerModal), 920, 720)
	tt.Frame()
	if err := tt.Focus("播放 Second"); err != nil {
		t.Fatalf("focus episode row: %v", err)
	}
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if st.modalOpen {
		t.Fatalf("Enter left the episode picker open: %v", tt.Texts())
	}
	if a.player.channel.Name() != "Second" || a.player.playlistIdx != 1 {
		t.Fatalf("Enter played %q at %d, want Second at 1", a.player.channel.Name(), a.player.playlistIdx)
	}
}

// TestAuxWindowsBughuntEditConfigSwitchesFollowEditedType covers switching the
// edited config while the form stays open: the type badge, preview switches and
// refresh availability must follow the newly edited config instead of freezing
// the first one.
func TestAuxWindowsBughuntEditConfigSwitchesFollowEditedType(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "English"
	stalker := &model.Config{
		ID: "st", Type: model.ConfigTypeStalker, Title: "Portal",
		RemoteURL: "http://portal.example/portal.php", Password: "00:1A:79:00:00:01",
		MetaData: map[string]string{"endpoint": "http://portal.example/portal.php"},
	}
	remote := &model.Config{
		ID: "rm", Type: model.ConfigTypeRemote, Title: "Sub",
		RemoteURL: "https://example.com/list.m3u",
	}
	local := &model.Config{ID: "lc", Type: model.ConfigTypeLocal, Title: "Local"}
	a.setConfigs([]*model.Config{stalker, remote, local})
	a.openEditConfigModal(stalker)

	tt := newUITester(t, a.configFormWindowView, 900, 900)
	tt.Frame()
	if !tt.HasText("Stalker") {
		t.Fatalf("stalker type badge missing: %v", tt.Texts())
	}
	previewLabel := i18n.TForLang(i18n.LangEn, "关闭预览图")
	if tt.HasText(previewLabel) {
		t.Fatalf("stalker form showed a preview switch: %v", tt.Texts())
	}

	// The modal stays open while another config is edited; only the projected
	// type signal changes.
	a.openEditConfigModal(remote)
	tt.Frame()
	if got := i18n.TForLang(i18n.LangEn, "订阅配置"); !tt.HasText(got) {
		t.Fatalf("type badge did not follow the remote config, want %q: %v", got, tt.Texts())
	}
	if !tt.HasText(previewLabel) {
		t.Fatalf("remote form kept the stalker preview switches hidden: %v", tt.Texts())
	}

	// A local config cannot refresh: its auto-refresh switch must disappear even
	// though the form was built for a refreshable type.
	autoRefreshLabel := i18n.TForLang(i18n.LangEn, "自动刷新配置")
	if !tt.HasText(autoRefreshLabel) {
		t.Fatalf("remote form has no auto-refresh switch: %v", tt.Texts())
	}
	a.openEditConfigModal(local)
	tt.Frame()
	if got := i18n.TForLang(i18n.LangEn, "本地配置"); !tt.HasText(got) {
		t.Fatalf("type badge did not follow the local config, want %q: %v", got, tt.Texts())
	}
	if tt.HasText(autoRefreshLabel) {
		t.Fatalf("local form kept the auto-refresh switch: %v", tt.Texts())
	}
	if !tt.HasText(previewLabel) {
		t.Fatalf("local form lost its preview switches: %v", tt.Texts())
	}
}

// TestAuxWindowsBughuntEditConfigRenameSurvivesChannelOnlyRefresh covers Edit
// Config's metadata save racing a channel-only auto-refresh: the refresh
// commits its full row (bumping rev) while the form is open, and Save must
// still persist the pending rename while keeping the refreshed channels.
func TestAuxWindowsBughuntEditConfigRenameSurvivesChannelOnlyRefresh(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	t.Cleanup(a.shutdown)
	a.settings.language = "English"

	cfg := &model.Config{
		ID:        "edit-refresh",
		Type:      model.ConfigTypeRemote,
		Title:     "Before",
		RemoteURL: "https://example.test/list.m3u",
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	live := a.findConfigByID(cfg.ID)
	if live == nil {
		t.Fatal("saved config missing from memory")
	}
	revBefore := live.Rev
	a.openEditConfigModal(live)
	a.editCfgTitle = "Renamed"

	// The auto-refresh commits between the form's baseline and the metadata
	// write, exactly where the save has already captured its origin snapshot.
	var refreshed bool
	a.testBeforeStoreWrite = func() {
		a.testBeforeStoreWrite = nil
		stored, err := db.GetConfig(cfg.ID)
		if err != nil {
			t.Fatalf("read config before auto-refresh: %v", err)
		}
		stored.Channels = []model.Channel{{
			model.KeyName: "Refreshed",
			model.KeyURL:  "https://example.test/refreshed.m3u8",
		}}
		prep, err := store.PrepareConfigSaveNormalized(stored)
		if err != nil {
			t.Fatalf("prepare auto-refresh: %v", err)
		}
		if _, err := db.SavePreparedConfigCAS(prep, stored.Rev); err != nil {
			t.Fatalf("commit channel-only auto-refresh: %v", err)
		}
		refreshed = true
	}
	a.saveEditedConfig()
	if !refreshed {
		t.Fatal("channel-only auto-refresh did not commit while the edit form was open")
	}

	stored, err := db.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if stored.Title != "Renamed" {
		t.Fatalf("stored title = %q, want the pending rename %q", stored.Title, "Renamed")
	}
	if len(stored.Channels) != 1 || stored.Channels[0].Name() != "Refreshed" {
		t.Fatalf("stored channels = %+v, want the auto-refresh result", stored.Channels)
	}
	if stored.Rev != revBefore+2 {
		t.Fatalf("stored revision = %d, want %d (auto-refresh + rename)", stored.Rev, revBefore+2)
	}
	if live.Title != "Renamed" {
		t.Fatalf("live title = %q, want %q", live.Title, "Renamed")
	}
	if len(live.Channels) != 1 || live.Channels[0].Name() != "Refreshed" {
		t.Fatalf("live channels = %+v, want the auto-refresh result", live.Channels)
	}
	if live.Rev != stored.Rev {
		t.Fatalf("live revision %d does not match stored revision %d", live.Rev, stored.Rev)
	}
}

// TestAuxWindowsBughuntScanModalKeepsOpenWhileSaving covers the fallback scanner
// modal's dismissal lock: Escape and a backdrop press must not close it while a
// save is writing, and a fresh Escape closes it once the save has finished.
func TestAuxWindowsBughuntScanModalKeepsOpenWhileSaving(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.scanModalOpen = true
	a.scanTemplate = "http://scan.example/ch(1-2).m3u8"
	token := a.beginScanSave()
	if token == 0 {
		t.Fatal("could not claim the scan save slot")
	}
	saveOpen := true
	defer func() {
		if saveOpen {
			a.endScanSave(token)
		}
	}()

	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountScanModal), 1080, 720)
	tt.Frame()
	if !tt.HasText("扫源工具") {
		t.Fatalf("scan modal not shown: %v", tt.Texts())
	}

	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !tt.HasText("扫源工具") {
		t.Fatalf("Escape dismissed the scan modal mid-save: %v", tt.Texts())
	}
	tt.ClickAt(ui.Point{X: 2, Y: 2})
	tt.Advance(400 * time.Millisecond)
	tt.Frame()
	if !tt.HasText("扫源工具") {
		t.Fatalf("backdrop press dismissed the scan modal mid-save: %v", tt.Texts())
	}

	a.endScanSave(token)
	saveOpen = false
	a.publishUI(changeScan)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Advance(400 * time.Millisecond)
	tt.Frame()
	if a.scanModalOpen {
		t.Fatal("Escape did not close the scanner after the save finished")
	}
	if tt.HasText("扫源工具") {
		t.Fatalf("scan modal content stayed mounted after close: %v", tt.Texts())
	}
}

// TestAuxWindowsBughuntQuickPlayLabelsFollowResolvedLocale covers a live OS
// locale change under 跟随系统: ui.Field labels are plain strings, so the network
// tab must rebuild from the resolved language, not the stored setting.
func TestAuxWindowsBughuntQuickPlayLabelsFollowResolvedLocale(t *testing.T) {
	prevLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevLocale) })
	i18n.SetRuntimeSystemLocale("en-US")
	a := newApp()
	a.settings.language = i18n.FollowSystem
	tt := newUITester(t, a.quickPlayWindowView, 760, 620)
	tt.Frame()
	if want := i18n.TForLang(i18n.LangEn, "播放地址 *"); !tt.HasText(want) {
		t.Fatalf("quick play label missing in English, want %q: %v", want, tt.Texts())
	}

	i18n.SetRuntimeSystemLocale("ja-JP")
	a.publishUI(changeAppearance)
	tt.Frame()
	if want := i18n.TForLang(i18n.LangJa, "播放地址 *"); !tt.HasText(want) {
		t.Fatalf("quick play label did not follow the resolved locale, want %q: %v", want, tt.Texts())
	}
}

// TestAuxWindowsBughuntQuickPlayURLKeepsFocusAcrossLocaleChange covers a live OS
// locale change while the user is typing an address: the label must translate,
// but the focused input must stay mounted, keep the keyboard focus and the typed
// draft, and accept the rest of the address without another click.
func TestAuxWindowsBughuntQuickPlayURLKeepsFocusAcrossLocaleChange(t *testing.T) {
	prevLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevLocale) })
	i18n.SetRuntimeSystemLocale("en-US")
	a := newApp()
	t.Cleanup(a.shutdown)
	a.settings.language = i18n.FollowSystem
	tt := newUITester(t, a.quickPlayWindowView, 760, 620)
	tt.Frame()

	enLabel := i18n.TForLang(i18n.LangEn, "播放地址 *")
	jaLabel := i18n.TForLang(i18n.LangJa, "播放地址 *")
	if !tt.HasText(enLabel) {
		t.Fatalf("quick play address label missing in English, want %q: %v", enLabel, tt.Texts())
	}

	// Focus the address through its label, then type the address up to the
	// extension the user has not typed yet.
	if err := tt.Click(enLabel); err != nil {
		t.Fatalf("focus playback URL: %v", err)
	}
	const base = "https://example.test/stream"
	tt.Type(base)
	tt.Frame()
	if got := a.quickPlayURL; got != base {
		t.Fatalf("typed address = %q, want %q", got, base)
	}

	// The OS language flips mid-typing: only the labels translate.
	i18n.SetRuntimeSystemLocale("ja-JP")
	a.publishUI(changeAppearance)
	tt.Frame()
	if !tt.HasText(jaLabel) {
		t.Fatalf("address label did not follow the resolved locale, want %q: %v", jaLabel, tt.Texts())
	}
	info, ok := tt.AccessByRole(ui.RoleTextField, jaLabel)
	if !ok {
		t.Fatalf("address input lost its localized accessible name %q: %v", jaLabel, tt.AccessAll())
	}
	if !info.Focused {
		t.Fatalf("address input lost the keyboard focus across the locale change: %+v", info)
	}

	// The rest of the address lands in the still-focused input with no click.
	tt.Type(".m3u8")
	tt.Frame()
	const want = base + ".m3u8"
	if got := a.quickPlayURL; got != want {
		t.Fatalf("address after typing past the locale change = %q, want %q", got, want)
	}
	if info, ok := tt.AccessByRole(ui.RoleTextField, jaLabel); !ok || info.Value != want {
		t.Fatalf("address input after locale change = (%v, %q), want %q", ok, info.Value, want)
	}
}

// TestAuxWindowsBughuntScanAdvancedLabelsFollowResolvedLocale covers the same
// live locale change on the scanner's advanced labels: they translate in place
// instead of remounting the fields.
func TestAuxWindowsBughuntScanAdvancedLabelsFollowResolvedLocale(t *testing.T) {
	prevLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevLocale) })
	i18n.SetRuntimeSystemLocale("en-US")
	a := newApp()
	a.settings.language = i18n.FollowSystem
	a.scanAdvancedOpen = true
	tt := newUITester(t, a.scanWindowView, 900, 600)
	tt.Frame()
	if want := i18n.TForLang(i18n.LangEn, "并发数"); !tt.HasText(want) {
		t.Fatalf("scan label missing in English, want %q: %v", want, tt.Texts())
	}

	i18n.SetRuntimeSystemLocale("ja-JP")
	a.publishUI(changeAppearance)
	tt.Frame()
	if want := i18n.TForLang(i18n.LangJa, "并发数"); !tt.HasText(want) {
		t.Fatalf("scan label did not follow the resolved locale, want %q: %v", want, tt.Texts())
	}
}

// TestAuxWindowsBughuntScanAdvancedNumberDraftSurvivesLocaleChange covers a
// typed but uncommitted number under a live OS language change: field.Number
// owns its draft text and the focus, so the locale change must translate only
// the labels and leave both controls mounted. Enter into the still-focused
// input then commits what was typed.
func TestAuxWindowsBughuntScanAdvancedNumberDraftSurvivesLocaleChange(t *testing.T) {
	prevLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevLocale) })
	i18n.SetRuntimeSystemLocale("en-US")
	a := newApp()
	t.Cleanup(a.shutdown)
	a.settings.language = i18n.FollowSystem
	a.scanAdvancedOpen = true
	tt := newUITester(t, a.scanWindowView, 900, 600)
	tt.Frame()

	// Type into concurrency without committing: the draft lives inside the
	// field.Number widget itself, not in the bound signal.
	if err := tt.Click(i18n.TForLang(i18n.LangEn, "并发数")); err != nil {
		t.Fatalf("focus concurrency: %v", err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("27")
	tt.Frame()

	i18n.SetRuntimeSystemLocale("ja-JP")
	a.publishUI(changeAppearance)
	tt.Frame()
	for _, key := range []string{"并发数", "超时（秒）"} {
		if want := i18n.TForLang(i18n.LangJa, key); !tt.HasText(want) {
			t.Fatalf("label %q did not follow the resolved locale, want %q: %v", key, want, tt.Texts())
		}
	}
	// The locale change must not have remounted the input: Enter still reaches
	// its OnSubmit commit, proving both the draft and the focus survived.
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if got := a.scanConcurrency; got != 27 {
		t.Fatalf("concurrency draft after locale change = %v, want 27", got)
	}

	// The same for timeout, switching back to English.
	if err := tt.Click(i18n.TForLang(i18n.LangJa, "超时（秒）")); err != nil {
		t.Fatalf("focus timeout: %v", err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("27")
	tt.Frame()
	i18n.SetRuntimeSystemLocale("en-US")
	a.publishUI(changeAppearance)
	tt.Frame()
	if want := i18n.TForLang(i18n.LangEn, "并发数"); !tt.HasText(want) {
		t.Fatalf("label did not follow back to English, want %q: %v", want, tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if got := a.scanTimeout; got != 27 {
		t.Fatalf("timeout draft after locale change = %v, want 27", got)
	}
}
