package store

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"binggantv/internal/model"
)

func seedSelectiveBackupStore(t *testing.T, st *Store, tag string) {
	t.Helper()
	cfg := &model.Config{
		ID:        "cfg-" + tag,
		Title:     "Config " + tag,
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://" + tag + ".example.test/list.m3u",
		Channels: []model.Channel{{
			model.KeyName: "Channel " + tag,
			model.KeyURL:  "https://" + tag + ".example.test/live.m3u8",
		}},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if _, err := st.ToggleFavorite(model.Channel{
		model.KeyName: "Favorite " + tag,
		model.KeyURL:  "https://" + tag + ".example.test/fav.m3u8",
	}); err != nil {
		t.Fatalf("ToggleFavorite: %v", err)
	}
	if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
		RecordID:   "bm-" + tag,
		Title:      "Bookmark " + tag,
		URL:        "https://" + tag + ".example.test/",
		ModifiedAt: time.Unix(1700000000, 0),
	}); err != nil {
		t.Fatalf("UpsertBrowserBookmark: %v", err)
	}
	themeValue := "light"
	if tag == "src" {
		themeValue = "dark"
	}
	if err := st.SetSetting("theme", themeValue); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
}

func decodeBackupPayload(t *testing.T, raw []byte) BackupPayload {
	t.Helper()
	var payload BackupPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode backup: %v", err)
	}
	return payload
}

func TestSelectiveBackupExportHonorsScope(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seedSelectiveBackupStore(t, st, "src")

	all, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	full := decodeBackupPayload(t, all)
	if len(full.Configs) != 1 || len(full.Favorites) != 1 || len(full.BrowserBookmarks) != 1 || full.Settings["theme"] != "dark" {
		t.Fatalf("full export lost sections: %+v", full)
	}

	configsOnly, err := st.ExportBackupWithScope(BackupScope{Configs: true})
	if err != nil {
		t.Fatalf("ExportBackupWithScope(configs): %v", err)
	}
	// The scope-restricted file must still pass the exact restore validator.
	if _, err := parseAndValidateBackup(configsOnly); err != nil {
		t.Fatalf("scoped export failed restore validation: %v", err)
	}
	payload := decodeBackupPayload(t, configsOnly)
	if len(payload.Configs) != 1 || len(payload.Favorites) != 0 || len(payload.BrowserBookmarks) != 0 || len(payload.Settings) != 0 {
		t.Fatalf("configs-only export leaked other sections: %+v", payload)
	}
	if payload.Version != currentBackupVersion {
		t.Fatalf("version = %d, want %d", payload.Version, currentBackupVersion)
	}

	settingsOnly, err := st.ExportBackupWithScope(BackupScope{Settings: true})
	if err != nil {
		t.Fatalf("ExportBackupWithScope(settings): %v", err)
	}
	payload = decodeBackupPayload(t, settingsOnly)
	if len(payload.Configs) != 0 || len(payload.Favorites) != 0 || len(payload.BrowserBookmarks) != 0 {
		t.Fatalf("settings-only export leaked other sections: %+v", payload)
	}
	if payload.Settings["theme"] != "dark" {
		t.Fatalf("settings-only export lost settings: %+v", payload.Settings)
	}
}

func TestSelectiveBackupRestorePreservesUnselectedSections(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	seedSelectiveBackupStore(t, src, "src")
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	seedSelectiveBackupStore(t, dst, "dst")

	// Configs only: favorites, bookmarks and settings stay exactly as they were.
	if _, err := dst.ImportBackupWithScope(raw, BackupRestoreReplace, BackupScope{Configs: true}); err != nil {
		t.Fatalf("restore configs: %v", err)
	}
	if cfgs, _ := dst.ListConfigs(); len(cfgs) != 1 || cfgs[0].ID != "cfg-src" {
		t.Fatalf("configs = %+v, want cfg-src", cfgs)
	}
	if favs, _ := dst.ListFavorites(); len(favs) != 1 || favs[0].Channel.Name() != "Favorite dst" {
		t.Fatalf("favorites changed by configs-only restore: %+v", favs)
	}
	if bms, _ := dst.ListBrowserBookmarks(); len(bms) != 1 || bms[0].Title != "Bookmark dst" {
		t.Fatalf("bookmarks changed by configs-only restore: %+v", bms)
	}
	if settings, _ := dst.ListSettings(); settings["theme"] != "light" {
		t.Fatalf("settings changed by configs-only restore: %+v", settings)
	}

	// Favorites only: configs, bookmarks and settings keep their destination values.
	if _, err := dst.ImportBackupWithScope(raw, BackupRestoreReplace, BackupScope{Favorites: true}); err != nil {
		t.Fatalf("restore favorites: %v", err)
	}
	if favs, _ := dst.ListFavorites(); len(favs) != 1 || favs[0].Channel.Name() != "Favorite src" {
		t.Fatalf("favorites = %+v, want Favorite src", favs)
	}
	if cfgs, _ := dst.ListConfigs(); len(cfgs) != 1 || cfgs[0].ID != "cfg-src" {
		t.Fatalf("configs changed by favorites-only restore: %+v", cfgs)
	}
	if bms, _ := dst.ListBrowserBookmarks(); len(bms) != 1 || bms[0].Title != "Bookmark dst" {
		t.Fatalf("bookmarks changed by favorites-only restore: %+v", bms)
	}

	// Settings only: catalogs and bookmarks stay untouched.
	if _, err := dst.ImportBackupWithScope(raw, BackupRestoreReplace, BackupScope{Settings: true}); err != nil {
		t.Fatalf("restore settings: %v", err)
	}
	if settings, _ := dst.ListSettings(); settings["theme"] != "dark" {
		t.Fatalf("settings = %+v, want theme src", settings)
	}
	if cfgs, _ := dst.ListConfigs(); len(cfgs) != 1 || cfgs[0].ID != "cfg-src" {
		t.Fatalf("configs changed by settings-only restore: %+v", cfgs)
	}
	if bms, _ := dst.ListBrowserBookmarks(); len(bms) != 1 || bms[0].Title != "Bookmark dst" {
		t.Fatalf("bookmarks changed by settings-only restore: %+v", bms)
	}

	// Bookmarks only: everything else is preserved.
	if _, err := dst.ImportBackupWithScope(raw, BackupRestoreReplace, BackupScope{Bookmarks: true}); err != nil {
		t.Fatalf("restore bookmarks: %v", err)
	}
	if bms, _ := dst.ListBrowserBookmarks(); len(bms) != 1 || bms[0].Title != "Bookmark src" {
		t.Fatalf("bookmarks = %+v, want Bookmark src", bms)
	}
	if settings, _ := dst.ListSettings(); settings["theme"] != "dark" {
		t.Fatalf("settings changed by bookmarks-only restore: %+v", settings)
	}
}

func TestSelectiveBackupSettingsUncheckedLeavesKVRowsUntouched(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	seedSelectiveBackupStore(t, src, "src")
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	seedSelectiveBackupStore(t, dst, "dst")

	before := allKVSettings(t, dst)
	beforeRev := dst.SettingsVersion()
	if _, err := dst.ImportBackupWithScope(raw, BackupRestoreReplace, BackupScope{Configs: true, Favorites: true, Bookmarks: true}); err != nil {
		t.Fatalf("restore without settings: %v", err)
	}
	after := allKVSettings(t, dst)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("kv_settings changed while Settings was unchecked:\nbefore=%v\nafter=%v", before, after)
	}
	if got := dst.SettingsVersion(); got != beforeRev {
		t.Fatalf("settings revision changed while Settings was unchecked: %d -> %d", beforeRev, got)
	}

	// Merge mode must honor the same rule.
	if _, err := dst.ImportBackupWithScope(raw, BackupRestoreMerge, BackupScope{Configs: true}); err != nil {
		t.Fatalf("merge without settings: %v", err)
	}
	if after := allKVSettings(t, dst); !reflect.DeepEqual(before, after) {
		t.Fatalf("merge changed kv_settings while Settings was unchecked:\nbefore=%v\nafter=%v", before, after)
	}
	if got := dst.SettingsVersion(); got != beforeRev {
		t.Fatalf("merge changed settings revision while Settings was unchecked: %d -> %d", beforeRev, got)
	}
}

func allKVSettings(t *testing.T, st *Store) map[string]string {
	t.Helper()
	rows, err := st.db.Query(`SELECT k, v FROM kv_settings ORDER BY k ASC`)
	if err != nil {
		t.Fatalf("read kv_settings: %v", err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatalf("scan kv_settings: %v", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate kv_settings: %v", err)
	}
	return out
}
