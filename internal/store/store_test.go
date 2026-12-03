package store

import (
	"encoding/json"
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

func TestSaveConfigArchivingSelectedConfigClearsSelection(t *testing.T) {
	// assertArchivedUnselected verifies that every read path reports the archived config as
	// unselected and that no config is selected anymore. Before the writeConfigRow fix an
	// update that set archive=1 on the selected row kept selected=1, so the row was
	// archive=1,selected=1 while SelectedConfigID() (which filters archive = 0) returned "".
	assertArchivedUnselected := func(t *testing.T, st *Store, id string) {
		t.Helper()
		got, err := st.GetConfig(id)
		if err != nil {
			t.Fatalf("GetConfig(%s): %v", id, err)
		}
		if !got.Archive || got.Selected {
			t.Fatalf("GetConfig(%s) archive=%v selected=%v, want archive=true selected=false", id, got.Archive, got.Selected)
		}
		if selectedID, err := st.SelectedConfigID(); err != nil || selectedID != "" {
			t.Fatalf("SelectedConfigID() = %q, %v, want empty", selectedID, err)
		}
		summaries, err := st.ListConfigSummaries()
		if err != nil {
			t.Fatalf("ListConfigSummaries: %v", err)
		}
		if len(summaries) != 1 || summaries[0].ID != id || !summaries[0].Archive || summaries[0].Selected {
			t.Fatalf("ListConfigSummaries = %+v, want one archived unselected %s", summaries, id)
		}
		full, err := st.ListConfigs()
		if err != nil {
			t.Fatalf("ListConfigs: %v", err)
		}
		if len(full) != 1 || full[0].ID != id || !full[0].Archive || full[0].Selected {
			t.Fatalf("ListConfigs = %+v, want one archived unselected %s", full, id)
		}
	}

	newSelectedStore := func(t *testing.T) (*Store, *model.Config) {
		t.Helper()
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("open memory store: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		cfg := &model.Config{ID: "cfg-1", Title: "Selected", Type: model.ConfigTypeLocal}
		if err := st.SaveAndSelectConfig(cfg); err != nil {
			t.Fatalf("SaveAndSelectConfig: %v", err)
		}
		if selectedID, err := st.SelectedConfigID(); err != nil || selectedID != "cfg-1" {
			t.Fatalf("SelectedConfigID() = %q, %v, want cfg-1", selectedID, err)
		}
		return st, cfg
	}

	t.Run("SaveConfig", func(t *testing.T) {
		st, cfg := newSelectedStore(t)
		cfg.Archive = true
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig archived: %v", err)
		}
		if cfg.Selected {
			t.Fatal("SaveConfig must mirror archive=1,selected=0 onto the caller's config")
		}
		assertArchivedUnselected(t, st, "cfg-1")
	})

	t.Run("SavePreparedConfig", func(t *testing.T) {
		st, cfg := newSelectedStore(t)
		cfg.Archive = true
		prep, err := PrepareConfigSave(cfg)
		if err != nil {
			t.Fatalf("PrepareConfigSave: %v", err)
		}
		if err := st.SavePreparedConfig(prep); err != nil {
			t.Fatalf("SavePreparedConfig archived: %v", err)
		}
		assertArchivedUnselected(t, st, "cfg-1")
	})

	t.Run("InsertArchivedWithSelectedTrue", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("open memory store: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		cfg := &model.Config{ID: "cfg-arch", Title: "Archived", Type: model.ConfigTypeLocal, Archive: true, Selected: true}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig insert archived+selected: %v", err)
		}
		if cfg.Selected {
			t.Fatal("inserting archive=1 must not keep selected=1 in memory")
		}
		assertArchivedUnselected(t, st, "cfg-arch")
	})

	t.Run("PreservesSelectedForNonArchivedUpdate", func(t *testing.T) {
		st, cfg := newSelectedStore(t)
		cfg.Title = "Selected Updated"
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig non-archived update: %v", err)
		}
		if !cfg.Selected {
			t.Fatal("plain save of an existing selected config must not clear the caller's Selected flag")
		}
		got, err := st.GetConfig("cfg-1")
		if err != nil {
			t.Fatalf("GetConfig: %v", err)
		}
		if got.Archive || !got.Selected || got.Title != "Selected Updated" {
			t.Fatalf("non-archived update must stay selected: %+v", got)
		}
		if selectedID, err := st.SelectedConfigID(); err != nil || selectedID != "cfg-1" {
			t.Fatalf("SelectedConfigID() = %q, %v, want cfg-1", selectedID, err)
		}
	})
}

// TestOpenClearsLegacyArchivedSelection covers databases written before the archive/selection
// invariant was enforced on write: SQLite could hold archive=1,selected=1 for a config that
// was selected and then archived through SaveConfig. SelectedConfigID already ignored such a
// row, but GetConfig and the list paths still reported Selected=true, and unarchiving it with
// a plain save activated it without an explicit selection. Opening the database must repair
// the row once, and that later save must not re-select it.
func TestOpenClearsLegacyArchivedSelection(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-archived-selected.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	cfg := &model.Config{ID: "legacy", Title: "Legacy", Type: model.ConfigTypeLocal}
	if err := st.SaveAndSelectConfig(cfg); err != nil {
		t.Fatalf("SaveAndSelectConfig: %v", err)
	}
	// Simulate a database written before the SQLite triggers existed: drop them, persist the
	// split-brain pair, and keep the current schema version. The repair must run on every open,
	// so it cannot depend on user_version being behind.
	for _, trigger := range []string{
		"configs_clear_selected_on_archive_insert",
		"configs_clear_selected_on_archive_update",
	} {
		if _, err := st.db.Exec(`DROP TRIGGER IF EXISTS ` + trigger); err != nil {
			t.Fatalf("drop trigger %s: %v", trigger, err)
		}
	}
	if _, err := st.db.Exec(`UPDATE configs SET archive = 1, selected = 1 WHERE id = ?`, cfg.ID); err != nil {
		t.Fatalf("seed split-brain row: %v", err)
	}
	if _, err := st.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, storeSchemaVersion)); err != nil {
		t.Fatalf("mark current schema version: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st, err = Open(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer st.Close()

	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != storeSchemaVersion {
		t.Fatalf("user_version after the unconditional repair = %d, want %d", version, storeSchemaVersion)
	}
	var triggerCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (
		'configs_clear_selected_on_archive_insert',
		'configs_clear_selected_on_archive_update')`).Scan(&triggerCount); err != nil {
		t.Fatalf("count archive-selection triggers: %v", err)
	}
	if triggerCount != 2 {
		t.Fatalf("archive-selection triggers after reopen = %d, want 2", triggerCount)
	}

	got, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if !got.Archive || got.Selected {
		t.Fatalf("GetConfig archive=%v selected=%v, want archive=true selected=false", got.Archive, got.Selected)
	}
	if selectedID, err := st.SelectedConfigID(); err != nil || selectedID != "" {
		t.Fatalf("SelectedConfigID() = %q, %v, want empty", selectedID, err)
	}
	summaries, err := st.ListConfigSummaries()
	if err != nil {
		t.Fatalf("ListConfigSummaries: %v", err)
	}
	if len(summaries) != 1 || summaries[0].ID != cfg.ID || !summaries[0].Archive || summaries[0].Selected {
		t.Fatalf("ListConfigSummaries = %+v, want one archived unselected %s", summaries, cfg.ID)
	}
	full, err := st.ListConfigs()
	if err != nil {
		t.Fatalf("ListConfigs: %v", err)
	}
	if len(full) != 1 || full[0].ID != cfg.ID || !full[0].Archive || full[0].Selected {
		t.Fatalf("ListConfigs = %+v, want one archived unselected %s", full, cfg.ID)
	}
	var storedSelected int
	if err := st.db.QueryRow(`SELECT selected FROM configs WHERE id = ?`, cfg.ID).Scan(&storedSelected); err != nil {
		t.Fatalf("read stored selection: %v", err)
	}
	if storedSelected != 0 {
		t.Fatalf("stored selected = %d, want 0 after the startup repair", storedSelected)
	}

	// Unarchiving through a plain save must not silently apply the config: the caller did not
	// select it, so neither the row nor SelectedConfigID may report it selected.
	got.Archive = false
	if err := st.SaveConfig(got); err != nil {
		t.Fatalf("SaveConfig unarchived: %v", err)
	}
	if got.Selected {
		t.Fatal("saving an unarchived config must not select it in memory")
	}
	final, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after unarchive: %v", err)
	}
	if final.Archive || final.Selected {
		t.Fatalf("after unarchive archive=%v selected=%v, want false/false", final.Archive, final.Selected)
	}
	if selectedID, err := st.SelectedConfigID(); err != nil || selectedID != "" {
		t.Fatalf("SelectedConfigID() after unarchive = %q, %v, want empty", selectedID, err)
	}
}

// TestArchiveSelectionTriggersConstrainOlderWriters pins the cross-version contract that keeps
// storeSchemaVersion at 4. A v4 build sharing this database knows nothing about the
// archive/selection repair, and its unpatched SQL can archive a selected config or insert
// archive=1,selected=1 directly. The SQLite triggers must clear selected inside the same
// statement, so no reader ever observes the split-brain pair, and the version marker must stay
// above legacyFavoritesPendingSchemaVersion so a v4 restore of legacy favorite keys still
// lowers it below 4 and makes both builds rerun the favorite repair on the next Open.
func TestArchiveSelectionTriggersConstrainOlderWriters(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cross-version.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	cfg := &model.Config{ID: "selected", Title: "Selected", Type: model.ConfigTypeLocal}
	if err := st.SaveAndSelectConfig(cfg); err != nil {
		t.Fatalf("SaveAndSelectConfig: %v", err)
	}

	var archive, selected int
	// A v4 build archives the selected config with its old unpatched statement; the trigger
	// must clear selected within that same statement.
	if _, err := st.db.Exec(`UPDATE configs SET archive = 1 WHERE id = ?`, cfg.ID); err != nil {
		t.Fatalf("old-writer archive update: %v", err)
	}
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = ?`, cfg.ID).Scan(&archive, &selected); err != nil {
		t.Fatalf("read archived row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("old-writer archive update left archive=%d selected=%d, want 1/0", archive, selected)
	}
	if selectedID, err := st.SelectedConfigID(); err != nil || selectedID != "" {
		t.Fatalf("SelectedConfigID() = %q, %v, want empty after the trigger cleared the row", selectedID, err)
	}

	// The old insert path was unguarded too: archive=1,selected=1 must not survive the insert.
	if _, err := st.db.Exec(`INSERT INTO configs (id, title, config_type, archive, selected, created_at, updated_at)
		VALUES (?, ?, ?, 1, 1, 100, 100)`, "legacy-insert", "Legacy", string(model.ConfigTypeLocal)); err != nil {
		t.Fatalf("old-writer split-brain insert: %v", err)
	}
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = 'legacy-insert'`).Scan(&archive, &selected); err != nil {
		t.Fatalf("read inserted row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("old-writer insert left archive=%d selected=%d, want 1/0", archive, selected)
	}

	// The trigger body clears selected, which makes the WHEN clause false, so the statement
	// terminates cleanly even with recursive triggers enabled (off is SQLite's default).
	if _, err := st.db.Exec(`PRAGMA recursive_triggers = ON`); err != nil {
		t.Fatalf("enable recursive triggers: %v", err)
	}
	if _, err := st.db.Exec(`UPDATE configs SET selected = 1 WHERE id = 'legacy-insert'`); err != nil {
		t.Fatalf("split-brain update with recursive triggers enabled: %v", err)
	}
	if _, err := st.db.Exec(`PRAGMA recursive_triggers = OFF`); err != nil {
		t.Fatalf("disable recursive triggers: %v", err)
	}
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = 'legacy-insert'`).Scan(&archive, &selected); err != nil {
		t.Fatalf("read recursive-trigger row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("recursive-trigger update left archive=%d selected=%d, want 1/0", archive, selected)
	}

	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != storeSchemaVersion {
		t.Fatalf("user_version after older-writer statements = %d, want %d", version, storeSchemaVersion)
	}

	// A v4 restore of legacy favorite keys lowers user_version only while it is above the
	// pending marker. Reproduce that restore against this database and require the marker.
	first := model.Channel{
		model.KeyName:    "共享频道",
		model.KeyURL:     "http://example.com/shared.m3u8",
		model.KeyTvgLogo: "https://logo.example/a.png",
	}
	second := model.Channel{
		model.KeyName:    "共享频道",
		model.KeyURL:     "http://example.com/shared.m3u8",
		model.KeyTvgLogo: "https://logo.example/b.png",
	}
	canonicalKey := first.Clone().RecomputeKey()
	raw, err := json.Marshal(BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Favorites: []model.Favorite{
			{Key: canonicalKey, Channel: first, Seq: 0, CreatedAt: time.Unix(1700000000, 0)},
			{Key: canonicalKey, Channel: second, Seq: 1, CreatedAt: time.Unix(1700000001, 0)},
		},
	})
	if err != nil {
		t.Fatalf("marshal backup: %v", err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version after legacy-favorite restore: %v", err)
	}
	if version != legacyFavoritesPendingSchemaVersion {
		t.Fatalf("user_version after legacy-favorite restore = %d, want %d", version, legacyFavoritesPendingSchemaVersion)
	}

	// The replace restore deletes every config row; the triggers must survive it and still
	// reject the old writer's split-brain insert afterwards.
	if _, err := st.db.Exec(`INSERT INTO configs (id, title, config_type, archive, selected, created_at, updated_at)
		VALUES (?, ?, ?, 1, 1, 100, 100)`, "post-restore-insert", "Legacy", string(model.ConfigTypeLocal)); err != nil {
		t.Fatalf("post-restore split-brain insert: %v", err)
	}
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = 'post-restore-insert'`).Scan(&archive, &selected); err != nil {
		t.Fatalf("read post-restore row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("post-restore insert left archive=%d selected=%d, want 1/0", archive, selected)
	}

	// Raw insert/update with a NULL id (valid in SQLite TEXT PRIMARY KEY) must still fire
	// both triggers via rowid targeting.
	res, err := st.db.Exec(`INSERT INTO configs (title, config_type, archive, selected, created_at, updated_at)
		VALUES ('NullIDInsert', ?, 1, 1, 100, 100)`, string(model.ConfigTypeLocal))
	if err != nil {
		t.Fatalf("null-id archived insert: %v", err)
	}
	nullInsertRowID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("null-id insert rowid: %v", err)
	}
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE rowid = ?`, nullInsertRowID).Scan(&archive, &selected); err != nil {
		t.Fatalf("read null-id insert row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("null-id insert left archive=%d selected=%d, want 1/0", archive, selected)
	}
	res, err = st.db.Exec(`INSERT INTO configs (title, config_type, archive, selected, created_at, updated_at)
		VALUES ('NullIDUpdate', ?, 0, 1, 100, 100)`, string(model.ConfigTypeLocal))
	if err != nil {
		t.Fatalf("null-id selected insert: %v", err)
	}
	nullUpdateRowID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("null-id update rowid: %v", err)
	}
	if _, err := st.db.Exec(`UPDATE configs SET archive = 1 WHERE rowid = ?`, nullUpdateRowID); err != nil {
		t.Fatalf("null-id archive update: %v", err)
	}
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE rowid = ?`, nullUpdateRowID).Scan(&archive, &selected); err != nil {
		t.Fatalf("read null-id update row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("null-id archive update left archive=%d selected=%d, want 1/0", archive, selected)
	}
}

// TestOpenReplacesStaleIDBasedArchiveTriggers verifies that reopening a database carrying the
// earlier WHERE id = NEW.id trigger definitions transactionally replaces them with rowid-based
// triggers so NULL-id rows are also constrained.
func TestOpenReplacesStaleIDBasedArchiveTriggers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stale_triggers.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("initial open: %v", err)
	}
	staleTriggers := `
DROP TRIGGER IF EXISTS configs_clear_selected_on_archive_insert;
DROP TRIGGER IF EXISTS configs_clear_selected_on_archive_update;
CREATE TRIGGER configs_clear_selected_on_archive_insert
AFTER INSERT ON configs
WHEN NEW.archive != 0 AND NEW.selected != 0
BEGIN
	UPDATE configs SET selected = 0 WHERE id = NEW.id;
END;
CREATE TRIGGER configs_clear_selected_on_archive_update
AFTER UPDATE OF archive, selected ON configs
WHEN NEW.archive != 0 AND NEW.selected != 0
BEGIN
	UPDATE configs SET selected = 0 WHERE id = NEW.id;
END;
`
	if _, err := st.db.Exec(staleTriggers); err != nil {
		t.Fatalf("seed stale triggers: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen with stale triggers: %v", err)
	}
	defer reopened.Close()

	res, err := reopened.db.Exec(`INSERT INTO configs (title, config_type, archive, selected, created_at, updated_at)
		VALUES ('StaleNullInsert', ?, 1, 1, 100, 100)`, string(model.ConfigTypeLocal))
	if err != nil {
		t.Fatalf("null-id insert after trigger upgrade: %v", err)
	}
	insertRowID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("insert rowid: %v", err)
	}
	var archive, selected int
	if err := reopened.db.QueryRow(`SELECT archive, selected FROM configs WHERE rowid = ?`, insertRowID).Scan(&archive, &selected); err != nil {
		t.Fatalf("read null-id insert row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("upgraded insert trigger left archive=%d selected=%d, want 1/0", archive, selected)
	}

	res, err = reopened.db.Exec(`INSERT INTO configs (title, config_type, archive, selected, created_at, updated_at)
		VALUES ('StaleNullUpdate', ?, 0, 1, 100, 100)`, string(model.ConfigTypeLocal))
	if err != nil {
		t.Fatalf("null-id selected insert: %v", err)
	}
	updateRowID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("update rowid: %v", err)
	}
	if _, err := reopened.db.Exec(`UPDATE configs SET archive = 1 WHERE rowid = ?`, updateRowID); err != nil {
		t.Fatalf("null-id archive update: %v", err)
	}
	if err := reopened.db.QueryRow(`SELECT archive, selected FROM configs WHERE rowid = ?`, updateRowID).Scan(&archive, &selected); err != nil {
		t.Fatalf("read null-id update row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("upgraded update trigger left archive=%d selected=%d, want 1/0", archive, selected)
	}
}

// TestOpenNormalizesPrereleaseV5AndSkipsPlaybackBackfillOnV4 verifies two startup invariants:
//  1. A database carrying prerelease user_version=5 (which older v4 restores would not lower)
//     runs favorite repair on Open and lowers user_version to 4 (or 3 on collision) so older
//     v4 restores work cleanly afterward.
//  2. Reopening an already-migrated v4 database does not re-run the legacy config_last_play
//     full-table backfill scan.
func TestOpenNormalizesPrereleaseV5AndSkipsPlaybackBackfillOnV4(t *testing.T) {
	t.Run("v5_clean_favorite_repair_lowers_to_4", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "v5_clean.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("initial open: %v", err)
		}
		ch := model.Channel{model.KeyName: "频道A", model.KeyURL: "http://example.com/a.m3u8"}
		chJSON, err := json.Marshal(ch)
		if err != nil {
			t.Fatalf("marshal channel: %v", err)
		}
		if _, err := st.db.Exec(`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 100)`, "legacy-key-a", string(chJSON)); err != nil {
			t.Fatalf("seed legacy favorite: %v", err)
		}
		if _, err := st.db.Exec(`PRAGMA user_version = 5`); err != nil {
			t.Fatalf("set prerelease v5: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}

		reopened, err := Open(dbPath)
		if err != nil {
			t.Fatalf("reopen v5 db: %v", err)
		}
		defer reopened.Close()

		var version int
		if err := reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
			t.Fatalf("read user_version: %v", err)
		}
		if version != storeSchemaVersion {
			t.Fatalf("user_version after clean v5 repair = %d, want %d", version, storeSchemaVersion)
		}
		favs, err := reopened.ListFavorites()
		if err != nil {
			t.Fatalf("ListFavorites: %v", err)
		}
		wantKey := ch.Clone().RecomputeKey()
		if len(favs) != 1 || favs[0].Key != wantKey {
			t.Fatalf("favorites after v5 repair = %+v, want single canonical key %q", favs, wantKey)
		}
	})

	t.Run("v5_colliding_favorites_lower_to_3", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "v5_collision.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("initial open: %v", err)
		}
		first := model.Channel{model.KeyName: "频道B", model.KeyURL: "http://example.com/b.m3u8", model.KeyTvgLogo: "https://logo.example/1.png"}
		second := model.Channel{model.KeyName: "频道B", model.KeyURL: "http://example.com/b.m3u8", model.KeyTvgLogo: "https://logo.example/2.png"}
		b1, _ := json.Marshal(first)
		b2, _ := json.Marshal(second)
		canon := first.Clone().RecomputeKey()
		if _, err := st.db.Exec(`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 100), (?, ?, 1, 101)`,
			canon, string(b1), "legacy-fallback-b", string(b2)); err != nil {
			t.Fatalf("seed colliding favorites: %v", err)
		}
		// Simulate an older v4 restore that left user_version=5 untouched because version != 4.
		if _, err := st.db.Exec(`PRAGMA user_version = 5`); err != nil {
			t.Fatalf("set prerelease v5: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}

		reopened, err := Open(dbPath)
		if err != nil {
			t.Fatalf("reopen colliding v5 db: %v", err)
		}
		defer reopened.Close()

		var version int
		if err := reopened.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
			t.Fatalf("read user_version: %v", err)
		}
		if version != legacyFavoritesPendingSchemaVersion {
			t.Fatalf("user_version after colliding v5 repair = %d, want %d", version, legacyFavoritesPendingSchemaVersion)
		}
	})

	t.Run("v4_reopen_skips_playback_state_backfill_scan", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "v4_no_backfill.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("initial open: %v", err)
		}
		cfg := &model.Config{ID: "cfg-v4", Title: "V4", Type: model.ConfigTypeLocal}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		// Remove the config_last_play row so a legacy backfill on v4 reopen would recreate it.
		if _, err := st.db.Exec(`DELETE FROM config_last_play WHERE config_id = ?`, cfg.ID); err != nil {
			t.Fatalf("delete config_last_play: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}

		reopened, err := Open(dbPath)
		if err != nil {
			t.Fatalf("reopen v4 db: %v", err)
		}
		defer reopened.Close()

		var count int
		if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM config_last_play WHERE config_id = ?`, cfg.ID).Scan(&count); err != nil {
			t.Fatalf("count config_last_play: %v", err)
		}
		if count != 0 {
			t.Fatalf("v4 reopen re-ran legacy config_last_play backfill (count=%d, want 0)", count)
		}
	})
}

// TestSavePreparedConfigWithDepsConflictLeavesSelectionIntact pins the rollback contract: a
// save that fails after the SQL would have archived the selected config (stale dependency
// revision) must not leak the archive-driven selected=0 back onto the caller's Config. The
// persisted row must stay selected, and the flag flips only after a later save commits.
func TestSavePreparedConfigWithDepsConflictLeavesSelectionIntact(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	selected := &model.Config{ID: "selected", Title: "Selected", Type: model.ConfigTypeLocal}
	if err := st.SaveAndSelectConfig(selected); err != nil {
		t.Fatalf("SaveAndSelectConfig: %v", err)
	}
	dep := &model.Config{ID: "dep", Title: "Dep", Type: model.ConfigTypeLocal}
	if err := st.SaveConfig(dep); err != nil {
		t.Fatalf("SaveConfig dep: %v", err)
	}
	depRev := dep.Rev

	archiveEdit := *selected
	archiveEdit.Archive = true
	p, err := PrepareConfigSave(&archiveEdit)
	if err != nil {
		t.Fatalf("PrepareConfigSave: %v", err)
	}
	if !p.Config.Selected {
		t.Fatal("precondition: the prepared config snapshot is selected")
	}
	err = st.SavePreparedConfigWithDeps(p, map[string]ExpectedDepState{
		dep.ID: {Exists: true, Archive: false, Rev: depRev + 1},
	})
	if !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("stale dependency revision: err = %v, want ErrConfigConflict", err)
	}
	if !p.Config.Selected {
		t.Fatal("rollback mutated the caller's Selected flag")
	}
	var archive, sel int
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = ?`, selected.ID).Scan(&archive, &sel); err != nil {
		t.Fatalf("read persisted config: %v", err)
	}
	if archive != 0 || sel != 1 {
		t.Fatalf("persisted archive=%d selected=%d after rollback, want 0/1", archive, sel)
	}
	if id, err := st.SelectedConfigID(); err != nil || id != selected.ID {
		t.Fatalf("SelectedConfigID() = %q, %v, want %s", id, err, selected.ID)
	}

	// The retry with a fresh dependency revision commits; only then does the caller's
	// snapshot learn that the archived config is no longer selected.
	if err := st.SavePreparedConfigWithDeps(p, map[string]ExpectedDepState{
		dep.ID: {Exists: true, Archive: false, Rev: depRev},
	}); err != nil {
		t.Fatalf("SavePreparedConfigWithDeps retry: %v", err)
	}
	if p.Config.Selected {
		t.Fatal("successful archive save must publish selected=false after commit")
	}
	if id, err := st.SelectedConfigID(); err != nil || id != "" {
		t.Fatalf("SelectedConfigID() after archive = %q, %v, want empty", id, err)
	}
}

// TestRestoreConfigInsertNeverPersistsArchivedSelected drives the restore insert directly
// with an archive=1,selected=1 snapshot and updateSelected=true, so the writeConfigRow insert
// guard is exercised on its own instead of being masked by a SaveConfig pre-clear. The row
// must never hold the split-brain pair, even before restore reconciliation runs.
func TestRestoreConfigInsertNeverPersistsArchivedSelected(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	cfg := &model.Config{ID: "restore-archived", Title: "Archived", Type: model.ConfigTypeLocal, Archive: true, Selected: true}
	p, err := PrepareConfigSave(cfg)
	if err != nil {
		t.Fatalf("PrepareConfigSave: %v", err)
	}
	if err := execRestoreConfig(st.db, p, true, 7); err != nil {
		t.Fatalf("execRestoreConfig: %v", err)
	}
	var archive, selected int
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = ?`, cfg.ID).Scan(&archive, &selected); err != nil {
		t.Fatalf("read restored row: %v", err)
	}
	if archive != 1 || selected != 0 {
		t.Fatalf("restored row archive=%d selected=%d, want archive=1 selected=0", archive, selected)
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

func TestPreV4UpgradeAddsConfigColumnsBeforeSelectedIndex(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &model.Config{ID: "legacy", Title: "Legacy playlist", Type: model.ConfigTypeLocal}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`PRAGMA user_version = 3;
		DROP INDEX idx_configs_selected_order;
		DROP TRIGGER configs_clear_selected_on_archive_insert;
		DROP TRIGGER configs_clear_selected_on_archive_update;
		ALTER TABLE configs DROP COLUMN archive;
		ALTER TABLE configs DROP COLUMN selected;
		ALTER TABLE configs DROP COLUMN seq;`); err != nil {
		t.Fatal(err)
	}
	if err := st.init(); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetConfig(cfg.ID); err != nil || got == nil || got.Title != cfg.Title {
		t.Fatalf("legacy config after upgrade = %+v, err=%v", got, err)
	}
	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != storeSchemaVersion {
		t.Fatalf("schema version after upgrade = %d, err=%v", version, err)
	}
	var index string
	if err := st.db.QueryRow(`SELECT name FROM pragma_index_list('configs') WHERE name='idx_configs_selected_order'`).Scan(&index); err != nil {
		t.Fatalf("missing selected-config index after upgrade: %v", err)
	}
}

func TestResetUIPreferencesPreservesLegacySearchHistory(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const history = `["News","Sports"]`
	if err := st.SetSetting(uiStateSettingKey, `{"searchHistory":"[\"News\",\"Sports\"]"}`); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(shortcutsSettingKey, `{"main.focus_search":"alt+g"}`); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetUIPreferences(); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{uiStateSettingKey, shortcutsSettingKey} {
		if _, present, err := st.GetSetting(key); present || err != nil {
			t.Fatalf("setting %q after reset: present=%t err=%v", key, present, err)
		}
	}
	if got, err := st.SearchHistory(); err != nil || got != history {
		t.Fatalf("search history after reset = %q, err=%v", got, err)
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

// TestPlainSaveInsertPublishesPersistedSelection pins the caller-visible Selected flag for a
// plain SaveConfig insert: SQLite always persists a plain insert as selected=0, so the caller's
// config must mirror that after commit instead of keeping the Selected=true it was passed.
func TestPlainSaveInsertPublishesPersistedSelection(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	cfg := &model.Config{ID: "fresh", Title: "Fresh", Type: model.ConfigTypeLocal, Selected: true}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig insert: %v", err)
	}
	if cfg.Selected {
		t.Fatal("plain insert persisted selected=0 but kept Selected=true on the caller's config")
	}
	var archive, selected int
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = ?`, cfg.ID).Scan(&archive, &selected); err != nil {
		t.Fatalf("read inserted row: %v", err)
	}
	if archive != 0 || selected != 0 {
		t.Fatalf("inserted row archive=%d selected=%d, want 0/0", archive, selected)
	}
	if id, err := st.SelectedConfigID(); err != nil || id != "" {
		t.Fatalf("SelectedConfigID() = %q, %v, want empty", id, err)
	}
}

// TestPlainSaveInsertRollbackLeavesSelectionUntouched fails the save after the configs row was
// written (the config_last_play insert runs immediately after it inside writeConfigRow), so the
// rollback rather than the dependency check is what discards the write. The caller's Selected
// flag must survive that failure untouched.
func TestPlainSaveInsertRollbackLeavesSelectionUntouched(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	if _, err := st.db.Exec(`CREATE TRIGGER fail_config_last_play BEFORE INSERT ON config_last_play BEGIN SELECT RAISE(ABORT, 'injected rollback'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	cfg := &model.Config{ID: "fresh", Title: "Fresh", Type: model.ConfigTypeLocal, Selected: true}
	if err := st.SaveConfig(cfg); err == nil {
		t.Fatal("expected the injected rollback to fail the save")
	}
	if !cfg.Selected {
		t.Fatal("rolled-back plain insert mutated the caller's Selected flag")
	}
	if got, err := st.GetConfig("fresh"); err == nil {
		t.Fatalf("rolled-back config survived: %+v", got)
	}

	if _, err := st.db.Exec(`DROP TRIGGER fail_config_last_play`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig retry: %v", err)
	}
	if cfg.Selected {
		t.Fatal("committed plain insert must publish selected=false")
	}
	var archive, selected int
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = ?`, cfg.ID).Scan(&archive, &selected); err != nil {
		t.Fatalf("read stored row: %v", err)
	}
	if archive != 0 || selected != 0 {
		t.Fatalf("stored row archive=%d selected=%d, want 0/0", archive, selected)
	}
}

// TestRejectedSelectSaveLeavesCallerSelectionUntouched covers the two select-save entry points:
// neither may mutate the caller's Selected flag before the commit that actually persists the
// selection. The specific regression was setting Selected=true up front and then failing the
// save (stale dependency, or a rejected write), leaving the caller with a selected snapshot of
// an unselected database.
func TestRejectedSelectSaveLeavesCallerSelectionUntouched(t *testing.T) {
	t.Run("SavePreparedAndSelectConfigWithDeps", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		defer st.Close()

		dep := &model.Config{ID: "dep-1", Title: "Dep", Type: model.ConfigTypeLocal}
		if err := st.SaveConfig(dep); err != nil {
			t.Fatalf("SaveConfig dep: %v", err)
		}
		depRev := dep.Rev

		cfg := &model.Config{ID: "select-me", Title: "Select me", Type: model.ConfigTypeLocal}
		p, err := PrepareConfigSave(cfg)
		if err != nil {
			t.Fatalf("PrepareConfigSave: %v", err)
		}
		err = st.SavePreparedAndSelectConfigWithDeps(p, map[string]ExpectedDepState{
			dep.ID: {Exists: true, Archive: false, Rev: depRev + 1},
		})
		if !errors.Is(err, ErrConfigConflict) {
			t.Fatalf("stale dependency revision: err = %v, want ErrConfigConflict", err)
		}
		if p.Config.Selected {
			t.Fatal("rejected select save mutated the caller's Selected flag")
		}
		if got, err := st.GetConfig(cfg.ID); err == nil {
			t.Fatalf("rejected select save persisted a row: %+v", got)
		}

		// The retry with the current dependency revision commits, and only then does the
		// caller's snapshot learn that the config is the selected one.
		if err := st.SavePreparedAndSelectConfigWithDeps(p, map[string]ExpectedDepState{
			dep.ID: {Exists: true, Archive: false, Rev: depRev},
		}); err != nil {
			t.Fatalf("SavePreparedAndSelectConfigWithDeps retry: %v", err)
		}
		if !p.Config.Selected {
			t.Fatal("committed select save must publish Selected=true")
		}
		if id, err := st.SelectedConfigID(); err != nil || id != cfg.ID {
			t.Fatalf("SelectedConfigID() = %q, %v, want %s", id, err, cfg.ID)
		}
	})

	t.Run("SaveAndSelectConfig", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		defer st.Close()

		// Fail the insert itself so the save returns before any commit could publish selection.
		if _, err := st.db.Exec(`CREATE TRIGGER fail_config_insert BEFORE INSERT ON configs BEGIN SELECT RAISE(ABORT, 'injected rollback'); END;`); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		cfg := &model.Config{ID: "select-me", Title: "Select me", Type: model.ConfigTypeLocal}
		if err := st.SaveAndSelectConfig(cfg); err == nil {
			t.Fatal("expected the injected rollback to fail the save")
		}
		if cfg.Selected {
			t.Fatal("failed SaveAndSelectConfig mutated the caller's Selected flag")
		}

		if _, err := st.db.Exec(`DROP TRIGGER fail_config_insert`); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}
		if err := st.SaveAndSelectConfig(cfg); err != nil {
			t.Fatalf("SaveAndSelectConfig retry: %v", err)
		}
		if !cfg.Selected {
			t.Fatal("committed SaveAndSelectConfig must publish Selected=true")
		}
		if id, err := st.SelectedConfigID(); err != nil || id != cfg.ID {
			t.Fatalf("SelectedConfigID() = %q, %v, want %s", id, err, cfg.ID)
		}
	})
}

// TestSavePreparedConfigRollbackAfterRowWriteLeavesSelectionIntact fails the save after the
// configs upsert has already executed inside the transaction: the revision-sequence write that
// follows it in writeConfigRow is rejected by a trigger. The rollback must restore the selected
// row (archive=0, selected=1) and leave the caller's Selected flag alone. The older
// conflict-only test stops before writeConfigRow, so this covers the post-write path.
func TestSavePreparedConfigRollbackAfterRowWriteLeavesSelectionIntact(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	selected := &model.Config{ID: "selected", Title: "Selected", Type: model.ConfigTypeLocal}
	if err := st.SaveAndSelectConfig(selected); err != nil {
		t.Fatalf("SaveAndSelectConfig: %v", err)
	}
	if !selected.Selected {
		t.Fatal("precondition: SaveAndSelectConfig publishes Selected=true")
	}

	archiveEdit := *selected
	archiveEdit.Archive = true
	p, err := PrepareConfigSave(&archiveEdit)
	if err != nil {
		t.Fatalf("PrepareConfigSave: %v", err)
	}
	if !p.Config.Selected {
		t.Fatal("precondition: the prepared snapshot is selected")
	}

	trigger := fmt.Sprintf(`CREATE TRIGGER fail_rev_seq BEFORE UPDATE ON kv_settings WHEN OLD.k = '%s' BEGIN SELECT RAISE(ABORT, 'injected rollback'); END;`, configRevSeqKey)
	if _, err := st.db.Exec(trigger); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if err := st.SavePreparedConfigWithDeps(p, nil); err == nil {
		t.Fatal("expected the injected rollback to fail the save")
	}
	if !p.Config.Selected {
		t.Fatal("rollback after the config row write mutated the caller's Selected flag")
	}
	var archive, sel int
	if err := st.db.QueryRow(`SELECT archive, selected FROM configs WHERE id = ?`, selected.ID).Scan(&archive, &sel); err != nil {
		t.Fatalf("read persisted config: %v", err)
	}
	if archive != 0 || sel != 1 {
		t.Fatalf("persisted archive=%d selected=%d after rollback, want 0/1", archive, sel)
	}
	if id, err := st.SelectedConfigID(); err != nil || id != selected.ID {
		t.Fatalf("SelectedConfigID() = %q, %v, want %s", id, err, selected.ID)
	}

	if _, err := st.db.Exec(`DROP TRIGGER fail_rev_seq`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if err := st.SavePreparedConfigWithDeps(p, nil); err != nil {
		t.Fatalf("SavePreparedConfigWithDeps retry: %v", err)
	}
	if p.Config.Selected {
		t.Fatal("committed archive save must publish selected=false")
	}
	if id, err := st.SelectedConfigID(); err != nil || id != "" {
		t.Fatalf("SelectedConfigID() after archive = %q, %v, want empty", id, err)
	}
}

// TestRestoreLegacyFavoritesMarksSchemaPendingForOlderBuilds pins the migration marker written
// when a restore leaves pre-canonical favorite keys behind. The marker must remain below schema
// version 4: a version 4 build treats user_version 4 as fully migrated and skips the
// legacy-favorite repair, so a store that still holds legacy keys would never be repaired there.
func TestRestoreLegacyFavoritesMarksSchemaPendingForOlderBuilds(t *testing.T) {
	if legacyFavoritesPendingSchemaVersion >= 4 {
		t.Fatalf("legacy favorites marker %d must stay below schema version 4", legacyFavoritesPendingSchemaVersion)
	}
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()

	// Two distinct snapshots (different logos) under one canonical identity: the restore must
	// store the second under a fallback legacy key.
	first := model.Channel{
		model.KeyName:    "共享频道",
		model.KeyURL:     "http://example.com/shared.m3u8",
		model.KeyTvgLogo: "https://logo.example/a.png",
	}
	second := model.Channel{
		model.KeyName:    "共享频道",
		model.KeyURL:     "http://example.com/shared.m3u8",
		model.KeyTvgLogo: "https://logo.example/b.png",
	}
	canonicalKey := first.Clone().RecomputeKey()
	if got := second.Clone().RecomputeKey(); got != canonicalKey {
		t.Fatalf("fixture channels must share a canonical key: %q != %q", got, canonicalKey)
	}
	payload := BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Favorites: []model.Favorite{
			{Key: canonicalKey, Channel: first, Seq: 0, CreatedAt: time.Unix(1700000000, 0)},
			{Key: canonicalKey, Channel: second, Seq: 1, CreatedAt: time.Unix(1700000001, 0)},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal backup: %v", err)
	}
	summary, err := st.ImportBackup(raw, BackupRestoreReplace)
	if err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	if summary.Favorites != 2 {
		t.Fatalf("restored favorites = %d, want 2", summary.Favorites)
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 2 {
		t.Fatalf("ListFavorites: len=%d err=%v", len(favs), err)
	}
	legacy := 0
	for _, fav := range favs {
		if fav.Key != canonicalKey {
			legacy++
		}
	}
	if legacy != 1 {
		t.Fatalf("restored %d legacy favorite keys, want exactly 1 (favorites=%+v)", legacy, favs)
	}

	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != legacyFavoritesPendingSchemaVersion {
		t.Fatalf("user_version after a legacy-favorite restore = %d, want %d", version, legacyFavoritesPendingSchemaVersion)
	}
}
