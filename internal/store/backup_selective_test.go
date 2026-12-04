package store

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"binggantv/internal/browser"
	"binggantv/internal/model"
)

func seedSelectiveBackupStore(t *testing.T, st *Store, tag string) {
	t.Helper()
	proxyID := "proxy-" + tag
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:       proxyID,
		Name:     "Proxy " + tag,
		Type:     "HTTP",
		Host:     tag + ".proxy.example.test",
		Port:     "8080",
		Username: "user-" + tag,
		Password: "secret-pass-" + tag,
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	ch := model.Channel{
		model.KeyName:          "Channel " + tag,
		model.KeyURL:           "https://" + tag + ".example.test/live.m3u8",
		model.KeySourceProxyID: proxyID,
	}
	cfg := &model.Config{
		ID:        "cfg-" + tag,
		Title:     "Config " + tag,
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://" + tag + ".example.test/list.m3u",
		ProxyID:   proxyID,
		Channels:  []model.Channel{ch.Clone()},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	favCh := model.Channel{
		model.KeyName:          "Favorite " + tag,
		model.KeyURL:           "https://" + tag + ".example.test/fav.m3u8",
		model.KeySourceProxyID: proxyID,
	}
	if _, err := st.ToggleFavorite(favCh); err != nil {
		t.Fatalf("ToggleFavorite: %v", err)
	}
	if err := st.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey:   "cal-" + tag,
		VideoDelayMs: 50,
		AudioDelayMs: -25,
		UpdatedAt:    time.Unix(1700001000, 0),
	}); err != nil {
		t.Fatalf("SaveFusionCalibration: %v", err)
	}
	recCh := model.Channel{
		model.KeyName:          "Recent " + tag,
		model.KeyURL:           "https://" + tag + ".example.test/recent.m3u8",
		model.KeySourceProxyID: proxyID,
	}
	if err := st.RecordRecentlyPlayed(cfg.ID, recCh, 20); err != nil {
		t.Fatalf("RecordRecentlyPlayed: %v", err)
	}
	if err := st.SavePlaybackProgress(model.PlaybackProgress{
		ID:          "prog-" + tag,
		Kind:        "network",
		PositionSec: 120,
		DurationSec: 600,
		UpdatedAt:   time.Unix(1700002000, 0),
	}); err != nil {
		t.Fatalf("SavePlaybackProgress: %v", err)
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
		t.Fatalf("SetSetting(theme): %v", err)
	}
	uiState := `{"selectProxyID":"` + proxyID + `","useCustomProxy":true,"customProxyAddr":"http://user-` + tag + `:secret-pass-` + tag + `@` + tag + `.proxy.example.test:8080"}`
	if err := st.SetSetting(uiStateSettingKey, uiState); err != nil {
		t.Fatalf("SetSetting(ui_state_v1): %v", err)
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

func TestSelectiveBackupExportHonorsAllEightSections(t *testing.T) {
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
	summary, err := InspectBackupSummary(all)
	if err != nil {
		t.Fatalf("InspectBackupSummary: %v", err)
	}
	wantFull := BackupRestoreSummary{
		Configs:            1,
		Favorites:          1,
		UserProxies:        1,
		Settings:           2,
		FusionCalibrations: 1,
		RecentlyPlayed:     1,
		PlaybackProgress:   1,
		BrowserBookmarks:   1,
	}
	if summary != wantFull {
		t.Fatalf("InspectBackupSummary = %+v, want %+v", summary, wantFull)
	}

	// Bookmarks-only export must NOT leak user_proxies (including credentials),
	// fusion_calibration, recently_play, playback_progress, configs, favorites, or settings.
	bmOnly, err := st.ExportBackupSelected(BackupSelection{BrowserBookmarks: true})
	if err != nil {
		t.Fatalf("ExportBackupSelected(bookmarks): %v", err)
	}
	if strings.Contains(string(bmOnly), "secret-pass-src") {
		t.Fatal("bookmarks-only export leaked proxy password")
	}
	if _, err := parseAndValidateBackup(bmOnly); err != nil {
		t.Fatalf("scoped export failed restore validation: %v", err)
	}
	bmSummary, err := InspectBackupSummary(bmOnly)
	if err != nil {
		t.Fatalf("InspectBackupSummary(bmOnly): %v", err)
	}
	if bmSummary != (BackupRestoreSummary{BrowserBookmarks: 1}) {
		t.Fatalf("bmOnly summary = %+v, want only BrowserBookmarks=1", bmSummary)
	}
	payload := decodeBackupPayload(t, bmOnly)
	if payload.Version != currentBackupVersion ||
		len(payload.Configs) != 0 || len(payload.Favorites) != 0 ||
		len(payload.UserProxies) != 0 || len(payload.Settings) != 0 ||
		len(payload.FusionCalibrations) != 0 || len(payload.RecentlyPlayed) != 0 ||
		len(payload.PlaybackProgress) != 0 || len(payload.BrowserBookmarks) != 1 {
		t.Fatalf("bookmarks-only export leaked sections: %+v", payload)
	}

	// Settings-only export must normalize cached named-proxy credentials out of ui_state_v1
	// and never serialize userProxies.
	settingsOnly, err := st.ExportBackupSelected(BackupSelection{Settings: true})
	if err != nil {
		t.Fatalf("ExportBackupSelected(settings): %v", err)
	}
	if strings.Contains(string(settingsOnly), "secret-pass-src") {
		t.Fatal("settings-only export leaked named-proxy credentials")
	}
	payload = decodeBackupPayload(t, settingsOnly)
	if len(payload.UserProxies) != 0 || len(payload.Configs) != 0 || payload.Settings["theme"] != "dark" {
		t.Fatalf("settings-only payload unexpected: %+v", payload)
	}
}

func TestSelectiveBackupRestorePreservesAllUnselectedTables(t *testing.T) {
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

	// Bookmarks-only Replace must preserve ALL 7 other tables (including user_proxies,
	// fusion_calibration, recently_play, playback_progress).
	sum, err := dst.ImportBackupSelected(raw, BackupRestoreReplace, BackupSelection{BrowserBookmarks: true})
	if err != nil {
		t.Fatalf("restore bookmarks: %v", err)
	}
	if sum != (BackupRestoreSummary{BrowserBookmarks: 1}) {
		t.Fatalf("bookmarks restore summary = %+v", sum)
	}
	if bms, _ := dst.ListBrowserBookmarks(); len(bms) != 1 || bms[0].Title != "Bookmark src" {
		t.Fatalf("bookmarks = %+v, want Bookmark src", bms)
	}
	if proxies, _ := dst.ListUserProxies(); len(proxies) != 1 || proxies[0].ID != "proxy-dst" {
		t.Fatalf("user_proxies wiped by bookmarks-only restore: %+v", proxies)
	}
	if cals, _ := dst.ListFusionCalibrations(); len(cals) != 1 || cals[0].ChannelKey != "cal-dst" {
		t.Fatalf("fusion_calibration wiped by bookmarks-only restore: %+v", cals)
	}
	if recents, _ := dst.ListRecentlyPlayed(10); len(recents) != 1 || recents[0].Channel.Name() != "Recent dst" {
		t.Fatalf("recently_play wiped by bookmarks-only restore: %+v", recents)
	}
	if progs, _ := dst.ListPlaybackProgress(); len(progs) != 1 || progs[0].ID != "prog-dst" {
		t.Fatalf("playback_progress wiped by bookmarks-only restore: %+v", progs)
	}
	if cfgs, _ := dst.ListConfigs(); len(cfgs) != 1 || cfgs[0].ID != "cfg-dst" {
		t.Fatalf("configs changed by bookmarks-only restore: %+v", cfgs)
	}
	if favs, _ := dst.ListFavorites(); len(favs) != 1 || favs[0].Channel.Name() != "Favorite dst" {
		t.Fatalf("favorites changed by bookmarks-only restore: %+v", favs)
	}
	if settings, _ := dst.ListSettings(); settings["theme"] != "light" {
		t.Fatalf("settings changed by bookmarks-only restore: %+v", settings)
	}
}

func TestSelectiveBackupReplaceUserProxiesScrubsDanglingReferences(t *testing.T) {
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

	beforeUIVer := dst.SettingsVersion()
	beforeRevSeq := readInternalKV(t, dst, configRevSeqKey)

	// Replace ONLY UserProxies: proxy-dst is removed, proxy-src is inserted.
	// Untouched configs, favorites, recently_play, and ui_state_v1 must have
	// their dangling proxy-dst references scrubbed atomically.
	sum, err := dst.ImportBackupSelected(raw, BackupRestoreReplace, BackupSelection{UserProxies: true})
	if err != nil {
		t.Fatalf("replace user proxies: %v", err)
	}
	if sum != (BackupRestoreSummary{UserProxies: 1}) {
		t.Fatalf("summary = %+v, want UserProxies=1", sum)
	}
	proxies, _ := dst.ListUserProxies()
	if len(proxies) != 1 || proxies[0].ID != "proxy-src" {
		t.Fatalf("proxies = %+v, want proxy-src", proxies)
	}
	cfgs, _ := dst.ListConfigs()
	if len(cfgs) != 1 || cfgs[0].ID != "cfg-dst" {
		t.Fatalf("configs = %+v, want cfg-dst preserved", cfgs)
	}
	if cfgs[0].ProxyID != "" {
		t.Fatalf("dangling config.ProxyID survived proxy Replace: %q", cfgs[0].ProxyID)
	}
	fullCfg, err := dst.GetConfig("cfg-dst")
	if err != nil {
		t.Fatal(err)
	}
	if len(fullCfg.Channels) != 1 || fullCfg.Channels[0][model.KeySourceProxyID] != "" {
		t.Fatalf("dangling channel source_proxy_id survived proxy Replace: %+v", fullCfg.Channels)
	}
	favs, _ := dst.ListFavorites()
	if len(favs) != 1 || favs[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("dangling favorite source_proxy_id survived proxy Replace: %+v", favs)
	}
	recents, _ := dst.ListRecentlyPlayed(10)
	if len(recents) != 1 || recents[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("dangling recently_play source_proxy_id survived proxy Replace: %+v", recents)
	}
	uiRaw, _, err := dst.GetSetting(uiStateSettingKey)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(uiRaw, "proxy-dst") || strings.Contains(uiRaw, "secret-pass-dst") {
		t.Fatalf("dangling ui_state_v1 proxy selection survived proxy Replace: %s", uiRaw)
	}
	if got := dst.SettingsVersion(); got <= beforeUIVer {
		t.Fatalf("ui_state_v1 revision did not advance after scrubbing dangling proxy selection: %d -> %d", beforeUIVer, got)
	}
	if afterRevSeq := readInternalKV(t, dst, configRevSeqKey); afterRevSeq == beforeRevSeq {
		t.Fatalf("__internal_config_rev_seq did not advance after scrubbing config proxy_id: %q", afterRevSeq)
	}
}

func TestSelectiveBackupSettingsUncheckedPreservesUserKVAndUpdatesInternalBookkeeping(t *testing.T) {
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

	beforeUserKV := userKVSettings(t, dst)
	beforeRev := dst.SettingsVersion()
	beforeConfigRevSeq := readInternalKV(t, dst, configRevSeqKey)

	// Restore Configs + PlaybackProgress with Settings unchecked.
	// User-facing kv_settings and SettingsVersion must stay untouched, while
	// internal bookkeeping (__internal_config_rev_seq, __internal_checkpoint_identity_migrated_v2)
	// must stay consistent with the mutated tables.
	if _, err := dst.ImportBackupSelected(raw, BackupRestoreReplace, BackupSelection{
		Configs:          true,
		PlaybackProgress: true,
	}); err != nil {
		t.Fatalf("restore configs+progress without settings: %v", err)
	}
	if afterUserKV := userKVSettings(t, dst); !reflect.DeepEqual(beforeUserKV, afterUserKV) {
		t.Fatalf("user kv_settings changed while Settings was unchecked:\nbefore=%v\nafter=%v", beforeUserKV, afterUserKV)
	}
	if got := dst.SettingsVersion(); got != beforeRev {
		t.Fatalf("settings revision changed while Settings was unchecked: %d -> %d", beforeRev, got)
	}
	if afterConfigRevSeq := readInternalKV(t, dst, configRevSeqKey); afterConfigRevSeq == "" || afterConfigRevSeq == beforeConfigRevSeq {
		t.Fatalf("__internal_config_rev_seq must advance when Configs is restored (before=%q after=%q)", beforeConfigRevSeq, afterConfigRevSeq)
	}
	if got := readInternalKV(t, dst, checkpointIdentityMigrationKey); got == "" {
		t.Fatal("__internal_checkpoint_identity_migrated_v2 was not recorded when PlaybackProgress was restored")
	}

	// Merge Configs only must keep user kv_settings and SettingsVersion untouched.
	if _, err := dst.ImportBackupSelected(raw, BackupRestoreMerge, BackupSelection{Configs: true}); err != nil {
		t.Fatalf("merge configs without settings: %v", err)
	}
	if afterUserKV := userKVSettings(t, dst); !reflect.DeepEqual(beforeUserKV, afterUserKV) {
		t.Fatalf("merge changed user kv_settings while Settings was unchecked:\nbefore=%v\nafter=%v", beforeUserKV, afterUserKV)
	}
	if got := dst.SettingsVersion(); got != beforeRev {
		t.Fatalf("merge changed settings revision while Settings was unchecked: %d -> %d", beforeRev, got)
	}
}

func TestSelectiveBackupConfigsOnlyResolvesAgainstDestinationProxies(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.SaveUserProxy(model.UserProxy{
		ID: "shared-proxy", Name: "Shared", Type: "HTTP", Host: "shared.example.test", Port: "8080",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.SaveUserProxy(model.UserProxy{
		ID: "missing-proxy", Name: "Missing", Type: "HTTP", Host: "missing.example.test", Port: "8080",
	}); err != nil {
		t.Fatal(err)
	}
	if err := src.SaveConfig(&model.Config{
		ID: "cfg-shared", Title: "Shared", Type: model.ConfigTypeRemote,
		RemoteURL: "https://a.example.test/list.m3u", ProxyID: "shared-proxy",
	}); err != nil {
		t.Fatal(err)
	}
	if err := src.SaveConfig(&model.Config{
		ID: "cfg-missing", Title: "Missing", Type: model.ConfigTypeRemote,
		RemoteURL: "https://b.example.test/list.m3u", ProxyID: "missing-proxy",
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.SaveUserProxy(model.UserProxy{
		ID: "shared-proxy", Name: "Dst Shared", Type: "HTTP", Host: "shared.example.test", Port: "8080",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := dst.ImportBackupSelected(raw, BackupRestoreReplace, BackupSelection{Configs: true}); err != nil {
		t.Fatalf("import configs only: %v", err)
	}
	cShared, err := dst.GetConfig("cfg-shared")
	if err != nil {
		t.Fatal(err)
	}
	if cShared.ProxyID != "shared-proxy" {
		t.Fatalf("existing destination proxy was wrongly scrubbed: %q", cShared.ProxyID)
	}
	cMissing, err := dst.GetConfig("cfg-missing")
	if err != nil {
		t.Fatal(err)
	}
	if cMissing.ProxyID != "" {
		t.Fatalf("missing proxy was not scrubbed: %q", cMissing.ProxyID)
	}
}

func TestSelectiveBackupReplacePreservesLastUpdateCheck(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SetSetting("theme", "dark"); err != nil {
		t.Fatal(err)
	}
	if err := src.SetSetting(lastUpdateCheckSettingKey, "1700000001"); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackupSelected(BackupSelection{Settings: true})
	if err != nil {
		t.Fatalf("ExportBackupSelected: %v", err)
	}
	var exported BackupPayload
	if err := json.Unmarshal(raw, &exported); err != nil {
		t.Fatalf("unmarshal exported backup: %v", err)
	}
	if _, leaked := exported.Settings[lastUpdateCheckSettingKey]; leaked {
		t.Fatalf("ExportBackupSelected leaked device-local %s into settings", lastUpdateCheckSettingKey)
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := dst.SetSetting("theme", "light"); err != nil {
		t.Fatal(err)
	}
	const dstLastCheck = "1700009999"
	if err := dst.SetSetting(lastUpdateCheckSettingKey, dstLastCheck); err != nil {
		t.Fatal(err)
	}

	if _, err := dst.ImportBackupSelected(raw, BackupRestoreReplace, BackupSelection{Settings: true}); err != nil {
		t.Fatalf("ImportBackupSelected replace settings: %v", err)
	}
	if got, ok, err := dst.GetSetting("theme"); err != nil || !ok || got != "dark" {
		t.Fatalf("expected replaced theme=dark, got %q (ok=%v err=%v)", got, ok, err)
	}
	if got, ok, err := dst.GetSetting(lastUpdateCheckSettingKey); err != nil || !ok || got != dstLastCheck {
		t.Fatalf("expected %s=%q preserved across Replace, got %q (ok=%v err=%v)",
			lastUpdateCheckSettingKey, dstLastCheck, got, ok, err)
	}
}

func userKVSettings(t *testing.T, st *Store) map[string]string {
	t.Helper()
	rows, err := st.db.Query(`SELECT k, v FROM kv_settings WHERE k NOT LIKE '__internal_%' ORDER BY k ASC`)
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

func readInternalKV(t *testing.T, st *Store, key string) string {
	t.Helper()
	v, _, _ := st.GetSetting(key)
	return v
}

var testDeviceLocalValues = map[string]string{
	browser.UASettingKey:            "local-agent",
	browser.HistoryPausedSettingKey: "1",
	searchHistorySettingKey:         `["local-search"]`,
	SplitPresetsSettingKey:          `{"version":1,"presets":[]}`,
	lastUpdateCheckSettingKey:       "1733212345",
}

func writeTestDeviceLocalSettings(t *testing.T, st *Store) {
	t.Helper()
	for key, value := range testDeviceLocalValues {
		var err error
		if key == searchHistorySettingKey {
			err = st.SetSearchHistory(value)
		} else {
			err = st.SaveDeviceLocalSetting(key, value)
		}
		if err != nil {
			t.Fatalf("write %s: %v", key, err)
		}
	}
}

func TestDeviceLocalSettingsDoNotAdvanceCAS(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rev := st.SettingsVersion()
	writeTestDeviceLocalSettings(t, st)
	if next, err := st.SaveUIStateIfCurrent(rev, `{"appearance":"深色"}`); err != nil || next != rev+1 {
		t.Fatalf("CAS after local writes returned revision %d and %v", next, err)
	}
}

func TestResetAndSelectedReplacePreserveDeviceLocalSettings(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	writeTestDeviceLocalSettings(t, st)
	if err := st.SetSetting("theme", "dark"); err != nil {
		t.Fatal(err)
	}
	settingsOnly := BackupSelection{Settings: true}
	var selected []byte
	for _, sel := range []BackupSelection{AllBackupSections(), settingsOnly} {
		raw, err := st.ExportBackupSelected(sel)
		if err != nil {
			t.Fatal(err)
		}
		var out BackupPayload
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(out.Settings, map[string]string{"theme": "dark"}) {
			t.Fatalf("unexpected settings in export: %v", out.Settings)
		}
		selected = raw
	}
	assertLocalValues := func() {
		t.Helper()
		for key, want := range testDeviceLocalValues {
			if got, ok, err := st.GetSetting(key); err != nil || !ok || got != want {
				t.Errorf("%s: got %q, present=%t, err=%v; want %q", key, got, ok, err, want)
			}
		}
	}
	if err := st.ResetSettings(); err != nil {
		t.Fatal(err)
	}
	assertLocalValues()
	if _, ok, err := st.GetSetting("theme"); err != nil || ok {
		t.Fatalf("reset didn't clear portable theme: present=%t, err=%v", ok, err)
	}
	if _, err := st.ImportBackupSelected(selected, BackupRestoreReplace, settingsOnly); err != nil {
		t.Fatal(err)
	}
	assertLocalValues()
}

func TestBackupImportDiscardsLegacySearchHistory(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode BackupRestoreMode
		sel  BackupSelection
	}{
		{"merge", BackupRestoreMerge, AllBackupSections()},
		{"replace", BackupRestoreReplace, AllBackupSections()},
		{"settings replace", BackupRestoreReplace, BackupSelection{Settings: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.SetSetting(uiStateSettingKey, `{"searchHistory":"[\"local history\"]"}`); err != nil {
				t.Fatal(err)
			}
			in := BackupPayload{Version: 1, ExportedAt: time.Now(), Settings: map[string]string{
				uiStateSettingKey: `{"appearance":"深色","searchHistory":"[\"incoming history\"]"}`,
			}}
			raw, err := json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.ImportBackupSelected(raw, tc.mode, tc.sel); err != nil {
				t.Fatal(err)
			}
			if got, err := st.SearchHistory(); err != nil || got != `["local history"]` {
				t.Fatalf("local history = %q, %v", got, err)
			}
			if got, _, err := st.GetSetting(uiStateSettingKey); err != nil || got != `{"appearance":"深色"}` {
				t.Fatalf("portable state = %q, %v", got, err)
			}
			exported, err := st.ExportBackup()
			if err != nil || strings.Contains(string(exported), "history") {
				t.Fatalf("history in export or export failed: %s, %v", exported, err)
			}
			in.Settings[uiStateSettingKey] = `{"searchHistory":"[]","unknownPreference":true}`
			raw, err = json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.ImportBackupSelected(raw, tc.mode, tc.sel); err == nil || !strings.Contains(err.Error(), "包含不支持的字段") {
				t.Fatalf("unknown field validation returned %v", err)
			}
		})
	}
}

func TestSelectiveBackupRecentlyPlayedLocalMediaRoundTripAndGuard(t *testing.T) {
	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	localCh := model.Channel{
		model.KeyName: "Local Episode",
		model.KeyURL:  "file:///tmp/local-clip.mp4",
	}
	localCfg := &model.Config{
		ID:       "cfg-local",
		Title:    "Local Playlist",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{localCh.Clone()},
	}
	if err := src.SaveConfig(localCfg); err != nil {
		t.Fatalf("SaveConfig(local): %v", err)
	}
	if err := src.RecordRecentlyPlayed(localCfg.ID, localCh, 20); err != nil {
		t.Fatalf("RecordRecentlyPlayed: %v", err)
	}

	// Export ONLY RecentlyPlayed (Configs deselected).
	histOnly, err := src.ExportBackupSelected(BackupSelection{RecentlyPlayed: true})
	if err != nil {
		t.Fatalf("ExportBackupSelected(RecentlyPlayed): %v", err)
	}
	sum, err := InspectBackupSummary(histOnly)
	if err != nil {
		t.Fatalf("InspectBackupSummary(histOnly): %v", err)
	}
	if sum != (BackupRestoreSummary{RecentlyPlayed: 1}) {
		t.Fatalf("summary = %+v, want only RecentlyPlayed=1", sum)
	}
	payload := decodeBackupPayload(t, histOnly)
	if len(payload.Configs) != 0 || len(payload.RecentlyPlayed) != 1 || payload.RecentlyPlayed[0].ConfigID != localCfg.ID {
		t.Fatalf("unexpected history-only payload: configs=%d recent=%+v", len(payload.Configs), payload.RecentlyPlayed)
	}

	// Restore into a store that already owns the local config.
	dstWithLocal, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dstWithLocal.Close()
	if err := dstWithLocal.SaveConfig(localCfg); err != nil {
		t.Fatalf("dst SaveConfig(local): %v", err)
	}
	if _, err := dstWithLocal.ImportBackupSelected(histOnly, BackupRestoreReplace, BackupSelection{RecentlyPlayed: true}); err != nil {
		t.Fatalf("ImportBackupSelected into store with local config: %v", err)
	}
	recents, err := dstWithLocal.ListRecentlyPlayed(10)
	if err != nil || len(recents) != 1 || recents[0].ConfigID != localCfg.ID || recents[0].Channel.URL() != localCh.URL() {
		t.Fatalf("restored recents = %+v, err=%v", recents, err)
	}

	// Restore into a fresh empty store without the owning local config must fail cleanly
	// so neither untrusted backups can smuggle file:// paths under arbitrary IDs nor
	// legitimate restores leave unplayable orphan rows.
	dstFresh, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dstFresh.Close()
	if _, err := dstFresh.ImportBackupSelected(histOnly, BackupRestoreReplace, BackupSelection{RecentlyPlayed: true}); err == nil {
		t.Fatal("expected history-only restore with local file:// row into fresh store without owning local config to fail")
	}
	if got, _ := dstFresh.ListRecentlyPlayed(10); len(got) != 0 {
		t.Fatalf("rejected fresh import mutated recently_play: %+v", got)
	}

	// Security guard 1: crafted history-only backup targeting an existing remote config in the destination store must be rejected.
	dstRemote, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dstRemote.Close()
	remoteCfg := &model.Config{
		ID:        "cfg-remote",
		Title:     "Remote Playlist",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://remote.example.test/list.m3u",
	}
	if err := dstRemote.SaveConfig(remoteCfg); err != nil {
		t.Fatalf("dst SaveConfig(remote): %v", err)
	}
	craftedRemoteRef, err := json.Marshal(BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		RecentlyPlayed: []model.RecentlyPlay{{
			ConfigID: remoteCfg.ID,
			Channel:  model.Channel{model.KeyName: "Smuggled", model.KeyURL: "file:///tmp/secret.mp4"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dstRemote.ImportBackupSelected(craftedRemoteRef, BackupRestoreReplace, BackupSelection{RecentlyPlayed: true}); err == nil {
		t.Fatal("expected crafted history-only backup referencing a destination remote config with file:// URL to be rejected")
	}
	if got, _ := dstRemote.ListRecentlyPlayed(10); len(got) != 0 {
		t.Fatalf("rejected import mutated recently_play: %+v", got)
	}

	// Security guard 2: crafted backup with configs present cannot attach file:// to an unknown or remote config ID.
	craftedWithConfigs, err := json.Marshal(BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		Configs:    []*model.Config{localCfg},
		RecentlyPlayed: []model.RecentlyPlay{{
			ConfigID: "cfg-unknown",
			Channel:  model.Channel{model.KeyName: "Smuggled", model.KeyURL: "file:///tmp/secret.mp4"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseAndValidateBackup(craftedWithConfigs); err == nil {
		t.Fatal("expected crafted backup with configs present and unknown configId file:// entry to be rejected")
	}

	// Security guard 3: crafted history-only backup with remote provider provenance on a file:// channel must be rejected.
	craftedProviderProvenance, err := json.Marshal(BackupPayload{
		Version:    currentBackupVersion,
		ExportedAt: time.Now().UTC(),
		RecentlyPlayed: []model.RecentlyPlay{{
			ConfigID: "cfg-local",
			Channel: model.Channel{
				model.KeyName:         "Smuggled Xtream",
				model.KeyURL:          "file:///tmp/secret.mp4",
				model.KeyXtreamServer: "https://panel.example.test",
				model.KeyStreamID:     "99",
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseAndValidateBackup(craftedProviderProvenance); err == nil {
		t.Fatal("expected crafted history-only backup with remote provider provenance and file:// URL to be rejected")
	}
}
