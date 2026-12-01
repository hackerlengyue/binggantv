package store

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestSaveConfigRejectsExhaustedInsertRevision(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	existing := &model.Config{ID: "existing", Type: model.ConfigTypeLocal}
	if err := st.SaveConfig(existing); err != nil {
		t.Fatal(err)
	}
	if err := bumpConfigRevSeqTx(st.db, math.MaxInt64); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveConfig(&model.Config{ID: "new", Type: model.ConfigTypeLocal}); err == nil {
		t.Error("save assigned a revision after the sequence was exhausted")
	}
	if got, err := st.ListConfigs(); err != nil || len(got) != 1 || got[0].ID != existing.ID {
		t.Fatalf("configs after rejected insert = %+v, %v", got, err)
	}
	existing.Title = "Updated"
	if err := st.SaveConfig(existing); err != nil {
		t.Fatalf("update with a usable row revision: %v", err)
	}
	if got, err := st.GetConfig(existing.ID); err != nil || got.Title != existing.Title || got.Rev != 2 {
		t.Fatalf("updated config = %+v, %v", got, err)
	}
}

func TestStoreConfigsFavoritesAndSettings(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	ch1 := model.Channel{
		model.KeyName:       "CCTV-1",
		model.KeyURL:        "http://example.com/cctv1.m3u8",
		model.KeyGroupTitle: "央视",
		model.KeyTvgID:      "cctv1",
	}
	ch1.SetSubChannels([]model.Channel{
		{model.KeyName: "CCTV-1", model.KeyURL: "http://backup.example.com/cctv1.m3u8"},
	})

	cfg := &model.Config{
		Title:     "测试订阅",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/live.m3u",
		URLTvgs:   []string{"https://epg.aptv.app/"},
		Headers:   map[string]string{"User-Agent": "TestUA"},
		Channels:  []model.Channel{ch1},
		Selected:  true,
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	if cfg.ID == "" || cfg.RefreshInterval != model.DefaultRefreshIntervalMinutes {
		t.Fatalf("unexpected defaults: id=%q interval=%d", cfg.ID, cfg.RefreshInterval)
	}

	got, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if got.Title != "测试订阅" || got.ChannelCount != 1 || len(got.Channels) != 1 {
		t.Fatalf("unexpected config round-trip: %+v", got)
	}
	if got.Channels[0].SubChannelCount() != 1 || got.Channels[0].SubChannels()[0].URL() != "http://backup.example.com/cctv1.m3u8" {
		t.Fatalf("sub-channels lost on round-trip: %+v", got.Channels[0])
	}

	// Favorites are standalone snapshots.
	favAdded, err := st.ToggleFavorite(got.Channels[0])
	if err != nil || !favAdded {
		t.Fatalf("expected favorite added, got added=%v err=%v", favAdded, err)
	}
	if err := st.DeleteConfig(cfg.ID); err != nil {
		t.Fatalf("delete config: %v", err)
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 || favs[0].Channel.Name() != "CCTV-1" {
		t.Fatalf("favorite should survive config deletion: favs=%+v err=%v", favs, err)
	}

	// Settings reset does not touch favorites.
	if err := st.SetSetting("theme", "dark"); err != nil {
		t.Fatalf("set setting: %v", err)
	}
	val, ok, err := st.GetSetting("theme")
	if err != nil || !ok || val != "dark" {
		t.Fatalf("get setting failed: val=%q ok=%v err=%v", val, ok, err)
	}
	if err := st.ResetSettings(); err != nil {
		t.Fatalf("reset settings: %v", err)
	}
	_, ok, _ = st.GetSetting("theme")
	if ok {
		t.Fatal("expected setting cleared after ResetSettings")
	}
	favs, _ = st.ListFavorites()
	if len(favs) != 1 {
		t.Fatalf("ResetSettings must not affect favorites, got %d", len(favs))
	}
}

func TestStoreSaveAndSelectRejectsMissingAndArchived(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	c1 := &model.Config{ID: "c1", Title: "源一", Type: model.ConfigTypeLocal}
	if err := st.SaveAndSelectConfig(c1); err != nil {
		t.Fatalf("SaveAndSelectConfig c1: %v", err)
	}
	archived := &model.Config{ID: "c-arch", Title: "已归档源", Type: model.ConfigTypeLocal, Archive: true}
	if err := st.SaveAndSelectConfig(archived); err == nil {
		t.Fatal("expected SaveAndSelectConfig to reject archived config")
	}
	if err := st.SaveConfig(archived); err != nil {
		t.Fatalf("SaveConfig archived: %v", err)
	}

	// Selecting missing or archived config must fail WITHOUT clearing c1's selection.
	if err := st.SelectConfig("does-not-exist"); err == nil {
		t.Fatal("expected SelectConfig to reject missing config")
	}
	if err := st.SelectConfig(archived.ID); err == nil {
		t.Fatal("expected SelectConfig to reject archived config")
	}
	gotC1, err := st.GetConfig("c1")
	if err != nil || !gotC1.Selected {
		t.Fatalf("expected c1 to remain selected after rejected SelectConfig calls, got=%+v err=%v", gotC1, err)
	}

	// SaveAndSelectConfig atomically switches selection to c2.
	c2 := &model.Config{ID: "c2", Title: "源二", Type: model.ConfigTypeLocal}
	if err := st.SaveAndSelectConfig(c2); err != nil {
		t.Fatalf("SaveAndSelectConfig c2: %v", err)
	}
	gotC1, _ = st.GetConfig("c1")
	gotC2, _ := st.GetConfig("c2")
	if gotC1.Selected || !gotC2.Selected {
		t.Fatalf("expected atomic selection switch to c2, c1.Selected=%v c2.Selected=%v", gotC1.Selected, gotC2.Selected)
	}
}

func TestStoreFavoriteCanonicalKeyUpdateAndDeleteSetting(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	defer st.Close()

	orig := model.Channel{
		model.KeyName:       "CCTV-1",
		model.KeyURL:        "http://example.com/1.m3u8",
		model.KeyGroupTitle: "央视",
	}
	added, err := st.ToggleFavorite(orig)
	if err != nil || !added {
		t.Fatalf("ToggleFavorite add: added=%v err=%v", added, err)
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("ListFavorites: len=%d err=%v", len(favs), err)
	}
	oldKey := favs[0].Key

	// Edit name + URL via UpdateFavorite; canonical key must update and subsequent toggle must remove cleanly.
	edited := favs[0]
	edited.Channel = edited.Channel.Clone()
	edited.Channel[model.KeyName] = "CCTV-1 HD"
	edited.Channel[model.KeyURL] = "http://example.com/1-hd.m3u8"
	if err := st.UpdateFavorite(oldKey, edited); err != nil {
		t.Fatalf("UpdateFavorite: %v", err)
	}
	favs, err = st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("expected 1 favorite after update, got %d err=%v", len(favs), err)
	}
	if favs[0].Key == oldKey || favs[0].Key != favs[0].Channel.Key() {
		t.Fatalf("canonical key mismatch after update: row=%q channel=%q old=%q", favs[0].Key, favs[0].Channel.Key(), oldKey)
	}

	// ToggleFavorite with the edited channel must remove it cleanly.
	added, err = st.ToggleFavorite(favs[0].Channel)
	if err != nil || added {
		t.Fatalf("expected edited favorite to toggle off, added=%v err=%v", added, err)
	}
	favs, _ = st.ListFavorites()
	if len(favs) != 0 {
		t.Fatalf("expected 0 favorites after toggle off, got %d", len(favs))
	}

	// UpsertFavorite with mismatched explicit Key must still store under canonical key.
	mismatched := model.Favorite{
		Key: "stale-wrong-key",
		Channel: model.Channel{
			model.KeyName: "CCTV-2",
			model.KeyURL:  "http://example.com/2.m3u8",
		},
	}
	if err := st.UpsertFavorite(mismatched); err != nil {
		t.Fatalf("UpsertFavorite: %v", err)
	}
	favs, _ = st.ListFavorites()
	if len(favs) != 1 || favs[0].Key != favs[0].Channel.Key() {
		t.Fatalf("UpsertFavorite did not enforce canonical key: %+v", favs)
	}
	added, err = st.ToggleFavorite(favs[0].Channel)
	if err != nil || added {
		t.Fatalf("ToggleFavorite failed to remove UpsertFavorite record: added=%v err=%v", added, err)
	}

	// DeleteSetting removes only one key, leaving other kv_settings intact.
	_ = st.SetSetting("ui_state_v1", `{"a":1}`)
	_ = st.SetSetting("quick_play_history_v1", `[{"url":"http://x"}]`)
	if err := st.DeleteSetting("ui_state_v1"); err != nil {
		t.Fatalf("DeleteSetting: %v", err)
	}
	if _, ok, _ := st.GetSetting("ui_state_v1"); ok {
		t.Fatal("expected ui_state_v1 deleted")
	}
	if val, ok, _ := st.GetSetting("quick_play_history_v1"); !ok || val == "" {
		t.Fatalf("expected quick_play_history_v1 preserved, ok=%v val=%q", ok, val)
	}
}

// markLegacySchema lowers PRAGMA user_version so the next Open runs the startup migrations.
// Fixtures that insert pre-canonical rows behind the store's back must call it: a database
// already at storeSchemaVersion is opened with every migration pass (and ToggleFavorite's
// fallback favorite scan) skipped by design, which only a genuinely upgraded database may do.
func markLegacySchema(t *testing.T, st *Store) {
	t.Helper()
	if _, err := st.db.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatalf("mark legacy schema: %v", err)
	}
}

func TestStoreAtomicDeleteArchiveAndLegacyFavoriteMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "atomic.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	c1 := &model.Config{ID: "c1", Title: "一", Type: model.ConfigTypeLocal}
	c2 := &model.Config{ID: "c2", Title: "二", Type: model.ConfigTypeLocal}
	if err := st.SaveAndSelectConfig(c1); err != nil {
		t.Fatalf("SaveAndSelectConfig c1: %v", err)
	}
	if err := st.SaveConfig(c2); err != nil {
		t.Fatalf("SaveConfig c2: %v", err)
	}

	// Inject a SQLite trigger that rejects fallback selection update: DeleteConfigAndReconcile must roll back entirely!
	if _, err := st.db.Exec(`CREATE TRIGGER fail_select_c2 BEFORE UPDATE OF selected ON configs WHEN NEW.id = 'c2' AND NEW.selected = 1 BEGIN SELECT RAISE(ABORT, 'blocked'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := st.DeleteConfigAndReconcile("c1"); err == nil {
		t.Fatal("expected DeleteConfigAndReconcile to fail on trigger")
	}
	gotC1, err := st.GetConfig("c1")
	if err != nil || !gotC1.Selected {
		t.Fatalf("rollback failed: c1 should still exist and stay selected, got=%+v err=%v", gotC1, err)
	}

	// Drop trigger and verify atomic delete + fallback selection succeeds.
	if _, err := st.db.Exec(`DROP TRIGGER fail_select_c2`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	nextID, err := st.DeleteConfigAndReconcile("c1")
	if err != nil || nextID != "c2" {
		t.Fatalf("DeleteConfigAndReconcile: nextID=%q err=%v", nextID, err)
	}
	gotC2, _ := st.GetConfig("c2")
	if !gotC2.Selected {
		t.Fatal("expected c2 persisted as selected")
	}

	// Archiving the last config clears selection; restoring it keeps it unselected until Apply.
	activeID, err := st.SetConfigArchiveAndReconcile("c2", true)
	if err != nil || activeID != "" {
		t.Fatalf("archive c2: activeID=%q err=%v", activeID, err)
	}
	activeID, err = st.SetConfigArchiveAndReconcile("c2", false)
	if err != nil || activeID != "" {
		t.Fatalf("unarchive c2: activeID=%q err=%v", activeID, err)
	}
	gotC2, _ = st.GetConfig("c2")
	if gotC2.Archive || gotC2.Selected {
		t.Fatalf("unarchived config must stay unselected until Apply, got archive=%v selected=%v", gotC2.Archive, gotC2.Selected)
	}

	// Legacy favorite row whose SQL key disagrees with canonical key is migrated on Open and toggled cleanly.
	if _, err := st.db.Exec(`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES ('legacy-key', '{"name":"CCTV-9","url":"http://legacy.example/9.m3u8"}', 0, 100)`); err != nil {
		t.Fatalf("insert legacy favorite: %v", err)
	}
	markLegacySchema(t, st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st2.Close()

	favs, err := st2.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("expected 1 migrated favorite, got %d err=%v", len(favs), err)
	}
	if favs[0].Key == "legacy-key" || favs[0].Key != favs[0].Channel.Key() || favs[0].Channel.EntryID() != favs[0].Key {
		t.Fatalf("legacy favorite not canonicalized: %+v", favs[0])
	}
	added, err := st2.ToggleFavorite(favs[0].Channel)
	if err != nil || added {
		t.Fatalf("toggling migrated legacy favorite must remove it, added=%v err=%v", added, err)
	}
	favs, _ = st2.ListFavorites()
	if len(favs) != 0 {
		t.Fatalf("expected 0 favorites after toggle, got %d", len(favs))
	}
}

func TestStoreSwappedLegacyFavoriteKeysAndStaleJSONMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "swapped.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()
	chA := model.Channel{model.KeyName: "Chan A", model.KeyURL: "http://a.example/1.m3u8"}
	chB := model.Channel{model.KeyName: "Chan B", model.KeyURL: "http://b.example/2.m3u8"}
	chC := model.Channel{model.KeyName: "Chan C", model.KeyURL: "http://c.example/3.m3u8"}
	keyA := chA.RecomputeKey()
	keyB := chB.RecomputeKey()
	keyC := chC.RecomputeKey()

	// Insert two legacy rows whose SQL keys are swapped (A stored under keyB, B stored under keyA),
	// plus row C whose SQL key is already canonical but embedded JSON key & entry-id are stale.
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 100), (?, ?, 1, 101), (?, ?, 2, 102)`,
		keyB, `{"name":"Chan A","url":"http://a.example/1.m3u8"}`,
		keyA, `{"name":"Chan B","url":"http://b.example/2.m3u8"}`,
		keyC, `{"name":"Chan C","url":"http://c.example/3.m3u8","key":"stale-key","entry-id":"stale-eid"}`,
	); err != nil {
		t.Fatalf("insert swapped fixtures: %v", err)
	}
	markLegacySchema(t, st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st2.Close()

	favs, err := st2.ListFavorites()
	if err != nil || len(favs) != 3 {
		t.Fatalf("expected all 3 distinct favorites preserved after swapped-key migration, got %d err=%v favs=%+v", len(favs), err, favs)
	}
	// Verify raw SQLite JSON for C was migrated (not escaped).
	var rawC string
	if err := st2.db.QueryRow(`SELECT channel_json FROM favorites WHERE key = ?`, keyC).Scan(&rawC); err != nil {
		t.Fatalf("query migrated row C: %v", err)
	}
	if rawC == "" || !containsSubstr(rawC, keyC) || containsSubstr(rawC, "stale-key") || containsSubstr(rawC, "stale-eid") {
		t.Fatalf("row C embedded JSON was not migrated cleanly: %s", rawC)
	}
}

func containsSubstr(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexSubstr(s, sub) >= 0)
}

func indexSubstr(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestOpenLiteralSpecialCharsPath(t *testing.T) {
	dir := t.TempDir()
	dbName := "kan?kan#1%20.db"
	if runtime.GOOS == "windows" {
		// '?' is not a valid filename character on Windows NTFS; '#' and '%20'
		// still exercise SQLite URI escaping and fragment truncation.
		dbName = "kan#1%20.db"
	}
	dbPath := filepath.Join(dir, dbName)
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open special-char path: %v", err)
	}
	defer st.Close()
	cfg := &model.Config{ID: "sp-1", Title: "特殊文件名测试", Type: model.ConfigTypeBlank}
	if err := st.SaveAndSelectConfig(cfg); err != nil {
		t.Fatalf("save cfg: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected exact DB file %q to exist on disk: %v", dbPath, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "kan")); err == nil {
		t.Fatal("unexpected truncated DB file 'kan' created instead of literal path")
	}

	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen special-char path: %v", err)
	}
	defer st2.Close()
	got, err := st2.GetConfig("sp-1")
	if err != nil || got.Title != "特殊文件名测试" {
		t.Fatalf("expected persisted config in exact DB file, got %+v err=%v", got, err)
	}
}

func TestSaveConfigPreservesSelectionAndPreparedCAS(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	cfgA := &model.Config{ID: "a", Title: "Config A", Type: model.ConfigTypeBlank}
	cfgB := &model.Config{ID: "b", Title: "Config B", Type: model.ConfigTypeBlank}
	if err := st.SaveAndSelectConfig(cfgA); err != nil {
		t.Fatalf("save A: %v", err)
	}
	staleRevA := cfgA.Rev
	// Now activate B; A becomes unselected in SQLite while stale snapshot of A still has Selected=true.
	if err := st.SaveAndSelectConfig(cfgB); err != nil {
		t.Fatalf("save B: %v", err)
	}

	staleA := &model.Config{ID: "a", Title: "Config A Updated", Type: model.ConfigTypeBlank, Selected: true}
	if err := st.SaveConfig(staleA); err != nil {
		t.Fatalf("SaveConfig stale A: %v", err)
	}
	gotA, _ := st.GetConfig("a")
	gotB, _ := st.GetConfig("b")
	if gotA.Selected || !gotB.Selected {
		t.Fatalf("SaveConfig must preserve selection: got A.Selected=%v B.Selected=%v", gotA.Selected, gotB.Selected)
	}

	// CAS with staleRevA must fail with ErrConfigConflict because SaveConfig incremented rev.
	prepStale, err := PrepareConfigSave(&model.Config{ID: "a", Title: "Stale CAS", Type: model.ConfigTypeBlank, Selected: true})
	if err != nil {
		t.Fatalf("PrepareConfigSave: %v", err)
	}
	if _, err := st.SavePreparedConfigCAS(prepStale, staleRevA); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("expected ErrConfigConflict on stale rev, got %v", err)
	}

	// CAS with current rev succeeds and never flips Selected back to true.
	nextRev, err := st.SavePreparedConfigCAS(prepStale, gotA.Rev)
	if err != nil || nextRev != gotA.Rev+1 {
		t.Fatalf("SavePreparedConfigCAS failed: nextRev=%d err=%v", nextRev, err)
	}
	gotA2, _ := st.GetConfig("a")
	if gotA2.Selected || gotA2.Title != "Stale CAS" || gotA2.Rev != nextRev {
		t.Fatalf("unexpected A after CAS: %+v", gotA2)
	}
}

func TestFavoriteCollisionPreservesOrderOnReload(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	oldest := model.Favorite{
		Channel:   model.Channel{model.KeyName: "Oldest", model.KeyURL: "http://old.example/1.m3u8"},
		CreatedAt: time.Unix(100, 0),
	}
	oldest.Key = oldest.Channel.RecomputeKey()
	middle := model.Favorite{
		Channel:   model.Channel{model.KeyName: "Middle", model.KeyURL: "http://mid.example/2.m3u8"},
		CreatedAt: time.Unix(200, 0),
	}
	middle.Key = middle.Channel.RecomputeKey()
	newest := model.Favorite{
		Channel:   model.Channel{model.KeyName: "Newest", model.KeyURL: "http://new.example/3.m3u8"},
		CreatedAt: time.Unix(300, 0),
	}
	newest.Key = newest.Channel.RecomputeKey()

	for _, f := range []model.Favorite{oldest, middle, newest} {
		if err := st.UpdateFavorite("", f); err != nil {
			t.Fatalf("seed fav %s: %v", f.Channel.Name(), err)
		}
	}

	// Edit newest into oldest's identity with updated logo; created_at (300) must be preserved so it stays first!
	edited := newest
	edited.Channel = newest.Channel.Clone()
	edited.Channel[model.KeyName] = "Oldest"
	edited.Channel[model.KeyURL] = "http://old.example/1.m3u8"
	edited.Channel[model.KeyTvgLogo] = "https://logo.example/edited.png"
	edited.Key = edited.Channel.RecomputeKey()
	if err := st.UpdateFavorite(newest.Key, edited); err != nil {
		t.Fatalf("UpdateFavorite collision: %v", err)
	}

	reloaded, err := st.ListFavorites()
	if err != nil || len(reloaded) != 2 {
		t.Fatalf("expected 2 favorites after collision, got %d err=%v", len(reloaded), err)
	}
	if reloaded[0].Key != oldest.Key || reloaded[0].Channel[model.KeyTvgLogo] != "https://logo.example/edited.png" || reloaded[0].CreatedAt.Unix() != 300 {
		t.Fatalf("expected collided newest favorite to remain first with updated snapshot & created_at=300, got %+v", reloaded)
	}
	if reloaded[1].Key != middle.Key {
		t.Fatalf("expected middle second, got %+v", reloaded[1])
	}
}

func TestSavePreparedConfigCASWithDepsRejectsStaleDep(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	src := &model.Config{ID: "src-1", Title: "LocalSrc", Type: model.ConfigTypeLocal}
	mrg := &model.Config{ID: "mrg-1", Title: "MergeCfg", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{"src-1"}}
	if err := st.SaveConfig(src); err != nil {
		t.Fatalf("save src: %v", err)
	}
	if err := st.SaveConfig(mrg); err != nil {
		t.Fatalf("save mrg: %v", err)
	}
	staleDepRev := src.Rev

	// Advance src rev in SQLite (simulating committed batch add before merge commits).
	if err := st.SaveConfig(src); err != nil {
		t.Fatalf("advance src: %v", err)
	}

	prep, err := PrepareConfigSave(mrg)
	if err != nil {
		t.Fatalf("prepare mrg: %v", err)
	}
	_, err = st.SavePreparedConfigCASWithDeps(prep, mrg.Rev, map[string]ExpectedDepState{
		"src-1": {Exists: true, Archive: false, Rev: staleDepRev},
	})
	if !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("expected ErrConfigConflict on stale dep rev, got %v", err)
	}
	// With current dep rev, commit succeeds.
	origMrgRev := mrg.Rev
	nextRev, err := st.SavePreparedConfigCASWithDeps(prep, origMrgRev, map[string]ExpectedDepState{
		"src-1": {Exists: true, Archive: false, Rev: src.Rev},
	})
	if err != nil || nextRev != origMrgRev+1 {
		t.Fatalf("expected CAS with fresh dep rev to succeed, nextRev=%d err=%v", nextRev, err)
	}
}

func TestFailedMigrationLeavesLegacySchemaAndKeysIntact(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.db.Exec(`PRAGMA user_version=0;
		ALTER TABLE configs DROP COLUMN category_map_json;
		INSERT INTO favorites VALUES ('old', '{"name":"News","url":"https://example.com/news"}', 0, 0);
		CREATE TRIGGER stop_migration BEFORE INSERT ON kv_settings BEGIN SELECT RAISE(ABORT, 'test migration failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := st.init(); err == nil {
		t.Fatal("expected injected migration failure")
	}
	var cols, keys int
	if err := st.db.QueryRow(`SELECT (SELECT COUNT(*) FROM pragma_table_info('configs') WHERE name='category_map_json'),
		(SELECT COUNT(*) FROM favorites WHERE key='old')`).Scan(&cols, &keys); err != nil {
		t.Fatal(err)
	}
	if cols != 0 || keys != 1 {
		t.Errorf("partial migration persisted: new columns = %d, legacy keys = %d", cols, keys)
	}
	if _, err := st.db.Exec(`DROP TRIGGER stop_migration`); err != nil {
		t.Fatal(err)
	}
	if err := st.init(); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListFavorites()
	if err != nil || len(rows) != 1 || rows[0].Key != rows[0].Channel.Key() || rows[0].Key == "old" {
		t.Fatalf("retry favorites = %v, %v", rows, err)
	}
}

func TestCheckedConfigEditComparesJSONValues(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &model.Config{ID: "edit", Title: "Before", Type: model.ConfigTypeMerge}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE configs SET headers_json='{"Z": "last", "A": "first"}',
		meta_data_json='{"y":"2", "x":"1"}', merge_source_ids_json='[ "two", "one" ]' WHERE id='edit'`); err != nil {
		t.Fatal(err)
	}
	origin, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	edit := *origin
	edit.Title = "After"
	if _, err := st.UpdateConfigMetadataChecked(&edit, origin); err != nil {
		t.Fatalf("equivalent JSON blocked a title edit: %v", err)
	}
	for _, change := range []struct{ column, value string }{
		{"headers_json", `{"Z":"changed","A":"first"}`},
		{"meta_data_json", `{"y":"3","x":"1"}`},
		{"merge_source_ids_json", `["one","two"]`},
	} {
		fresh, err := st.GetConfig(cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec("UPDATE configs SET "+change.column+"=? WHERE id=?", change.value, cfg.ID); err != nil {
			t.Fatal(err)
		}
		next := *fresh
		next.Title = "Stale"
		if _, err := st.UpdateConfigMetadataChecked(&next, fresh); !errors.Is(err, ErrConfigConflict) {
			t.Errorf("changed %s: got %v", change.column, err)
		}
	}
}

func TestLastPlayMigrationAndZapWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "playlist.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	channels := make([]model.Channel, 10000)
	for i := range channels {
		channels[i] = model.Channel{model.KeyURL: fmt.Sprintf("https://stream.example/channel/%d", i)}
	}
	cfg := &model.Config{ID: "huge", Channels: channels}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`PRAGMA user_version=3; DROP TABLE config_last_play;
	ALTER TABLE configs ADD COLUMN last_play_json TEXT NOT NULL DEFAULT '';
	UPDATE configs SET last_play_json='{"url":"https://old.example"}'`); err != nil {
		t.Fatal(err)
	}
	if err := st.init(); err != nil {
		t.Fatal(err)
	}
	snap, err := st.GetConfig(cfg.ID)
	if err != nil || snap.LastPlay.URL() != "https://old.example" || snap.Rev != cfg.Rev {
		t.Fatalf("invalid migrated playback state: %v", err)
	}
	if _, err := st.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateConfigLastPlay(cfg.ID, channels[0]); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if n := info.Size(); n <= 32 || n > 16<<10 {
		t.Fatalf("one zap wrote %d WAL bytes", n)
	}
}

func TestDeleteConfigsAndReconcileAtomic(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, id := range []string{"a", "b", "c"} {
		if err := st.SaveConfig(&model.Config{ID: id, Channels: []model.Channel{{model.KeyURL: "https://example.com/" + id}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SelectConfig("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`CREATE TRIGGER fail_batch BEFORE DELETE ON configs WHEN OLD.id='b' BEGIN SELECT RAISE(ABORT,'stop');END`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteConfigsAndReconcile([]string{"a", "b"}); err == nil {
		t.Fatal("partial batch succeeded")
	}
	if id, err := st.SelectedConfigID(); err != nil || id != "a" {
		t.Fatalf("rollback selected %q, %v", id, err)
	}
	if _, err := st.db.Exec("DROP TRIGGER fail_batch"); err != nil {
		t.Fatal(err)
	}
	id, err := st.DeleteConfigsAndReconcile([]string{"a", "a", "absent", "b"})
	if err != nil || id != "c" {
		t.Fatalf("selection %q, %v", id, err)
	}
	var remaining int
	if err := st.db.QueryRow("SELECT count(*) FROM config_last_play").Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("playback rows %d, %v", remaining, err)
	}
}
