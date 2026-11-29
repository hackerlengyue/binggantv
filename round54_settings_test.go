package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/store"
	"kankan/internal/subtitle"
)

func TestRound54SettingsBackupExportImportReplaceAndMerge(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true

	chA := model.Channel{
		model.KeyName:       "CCTV-1",
		model.KeyURL:        "http://127.0.0.1:8080/cctv1.m3u8",
		model.KeyGroupTitle: "央视",
	}
	chA.EnsureKey()
	chB := model.Channel{
		model.KeyName:       "CCTV-5",
		model.KeyURL:        "http://127.0.0.1:8080/cctv5.m3u8",
		model.KeyGroupTitle: "体育",
	}
	chB.EnsureKey()

	cfgA := &model.Config{
		ID:           "cfg-backup-a",
		Title:        "主配置 A",
		Type:         model.ConfigTypeLocal,
		Channels:     []model.Channel{chA},
		CategoryList: []string{"央视"},
		ChannelCount: 1,
		Selected:     true,
		Seq:          0,
	}
	cfgB := &model.Config{
		ID:           "cfg-backup-b",
		Title:        "备用配置 B",
		Type:         model.ConfigTypeLocal,
		Channels:     []model.Channel{chB},
		CategoryList: []string{"体育"},
		ChannelCount: 1,
		Selected:     false,
		Seq:          1,
	}
	if err := st.SaveConfig(cfgA); err != nil {
		t.Fatalf("SaveConfig(cfgA): %v", err)
	}
	if err := st.SaveConfig(cfgB); err != nil {
		t.Fatalf("SaveConfig(cfgB): %v", err)
	}
	if err := st.SelectConfig(cfgA.ID); err != nil {
		t.Fatalf("SelectConfig(cfgA): %v", err)
	}
	if _, err := st.ToggleFavorite(chA); err != nil {
		t.Fatalf("ToggleFavorite(chA): %v", err)
	}
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:   "proxy-backup-a",
		Name: "香港节点",
		Type: "HTTP",
		Host: "127.0.0.1",
		Port: "7890",
		Seq:  0,
	}); err != nil {
		t.Fatalf("SaveUserProxy(proxy-backup-a): %v", err)
	}

	a.settings.appearance = "深色"
	a.settings.defaultAspect = "4:3"
	a.settings.refreshInterval = 120
	a.settings.homePodMode = true
	a.settings.subProvider = "MTranServer"
	a.settings.subMTranURL = "http://127.0.0.1:18989"
	if err := a.persistUIState(); err != nil {
		t.Fatalf("persistUIState: %v", err)
	}
	a.reloadFromStore()

	backupPath := filepath.Join(t.TempDir(), "kankan-backup.json")
	if err := a.exportBackupToPath(backupPath); err != nil {
		t.Fatalf("exportBackupToPath: %v", err)
	}
	info, err := os.Stat(backupPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty backup file: stat=%v err=%v", info, err)
	}

	// Mutate both store and live app state with extra records & different settings.
	chExtra := model.Channel{
		model.KeyName:       "Extra HD",
		model.KeyURL:        "http://127.0.0.1:8080/extra.m3u8",
		model.KeyGroupTitle: "本地",
	}
	chExtra.EnsureKey()
	cfgExtra := &model.Config{
		ID:           "cfg-extra",
		Title:        "新增配置 Extra",
		Type:         model.ConfigTypeLocal,
		Channels:     []model.Channel{chExtra},
		CategoryList: []string{"本地"},
		ChannelCount: 1,
		Selected:     true,
		Seq:          2,
	}
	if err := st.SaveConfig(cfgExtra); err != nil {
		t.Fatalf("SaveConfig(cfgExtra): %v", err)
	}
	if err := st.SelectConfig(cfgExtra.ID); err != nil {
		t.Fatalf("SelectConfig(cfgExtra): %v", err)
	}
	if _, err := st.ToggleFavorite(chExtra); err != nil {
		t.Fatalf("ToggleFavorite(chExtra): %v", err)
	}
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:   "proxy-extra",
		Name: "备用代理",
		Type: "SOCKS5",
		Host: "127.0.0.1",
		Port: "1080",
		Seq:  1,
	}); err != nil {
		t.Fatalf("SaveUserProxy(proxy-extra): %v", err)
	}
	a.settings.appearance = "浅色"
	a.settings.defaultAspect = "16:9"
	a.settings.homePodMode = false
	a.settings.refreshInterval = 60
	if err := a.persistUIState(); err != nil {
		t.Fatalf("persistUIState(mutated): %v", err)
	}
	a.activeConfigID = cfgExtra.ID
	a.reloadFromStore()

	fusion := player.NewFusionSyncEngine(nil, nil)
	a.player.fusionEngine = fusion
	invalidations := 0
	a.invalidateAllFn = func() { invalidations++ }

	// Corrupt JSON must fail and leave live app state completely untouched.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{"version": 1, "configs": [broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.importBackupFromPath(corruptPath, store.BackupRestoreReplace); err == nil {
		t.Fatal("importBackupFromPath(corrupt) = nil, want error")
	}
	if len(a.configs) != 3 || len(a.favorites) != 2 || len(a.userProxies) != 2 ||
		a.activeConfigID != cfgExtra.ID || a.settings.appearance != "浅色" || a.settings.homePodMode {
		t.Fatalf("corrupt import mutated live app state: cfgs=%d favs=%d proxies=%d active=%q appearance=%q homePod=%v",
			len(a.configs), len(a.favorites), len(a.userProxies), a.activeConfigID, a.settings.appearance, a.settings.homePodMode)
	}
	if invalidations != 0 {
		t.Fatalf("corrupt import triggered %d invalidations, want 0", invalidations)
	}

	// Merge mode: preserves extra records while restoring backed-up records & settings.
	a.pendingToasts = nil
	if err := a.importBackupFromPath(backupPath, store.BackupRestoreMerge); err != nil {
		t.Fatalf("importBackupFromPath(Merge): %v", err)
	}
	if len(a.configs) != 3 {
		t.Fatalf("Merge configs len = %d, want 3", len(a.configs))
	}
	if len(a.favorites) != 2 || !a.favoriteKeys[chA.Key()] || !a.favoriteKeys[chExtra.Key()] {
		t.Fatalf("Merge favorites = %d (keys=%v), want both chA and chExtra", len(a.favorites), a.favoriteKeys)
	}
	if len(a.userProxies) != 2 {
		t.Fatalf("Merge userProxies len = %d, want 2", len(a.userProxies))
	}
	if a.settings.appearance != "深色" || a.settings.defaultAspect != "4:3" || !a.settings.homePodMode || a.settings.refreshInterval != 120 {
		t.Fatalf("Merge settings did not reload: appearance=%q aspect=%q homePod=%v refresh=%v",
			a.settings.appearance, a.settings.defaultAspect, a.settings.homePodMode, a.settings.refreshInterval)
	}
	if fusion.EffectiveOffsetMs() != -200 {
		t.Fatalf("Merge fusion EffectiveOffsetMs = %d, want -200", fusion.EffectiveOffsetMs())
	}
	if a.player.aspectIdx != 3 {
		t.Fatalf("Merge player.aspectIdx = %d, want 3 (4:3)", a.player.aspectIdx)
	}
	wantToast := "已恢复备份：2 个配置、1 个收藏、1 个代理"
	if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != wantToast {
		t.Fatalf("Merge toast = %+v, want %q", a.pendingToasts, wantToast)
	}
	if invalidations != 1 {
		t.Fatalf("Merge invalidations = %d, want 1", invalidations)
	}

	// Replace mode: wipes extra records and restores exclusively from backup, updating active config selection.
	a.pendingToasts = nil
	if err := a.importBackupFromPath(backupPath, store.BackupRestoreReplace); err != nil {
		t.Fatalf("importBackupFromPath(Replace): %v", err)
	}
	if len(a.configs) != 2 ||
		slices.IndexFunc(a.configs, func(c *model.Config) bool { return c.ID == cfgExtra.ID }) >= 0 {
		t.Fatalf("Replace configs = %d, expected cfg-extra removed", len(a.configs))
	}
	if a.activeConfigID != cfgA.ID {
		t.Fatalf("Replace activeConfigID = %q, want %q", a.activeConfigID, cfgA.ID)
	}
	if len(a.favorites) != 1 || !a.favoriteKeys[chA.Key()] || a.favoriteKeys[chExtra.Key()] {
		t.Fatalf("Replace favorites = %d (keys=%v), want only chA", len(a.favorites), a.favoriteKeys)
	}
	if len(a.userProxies) != 1 || a.userProxies[0].ID != "proxy-backup-a" {
		t.Fatalf("Replace userProxies = %+v, want only proxy-backup-a", a.userProxies)
	}
	if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != wantToast {
		t.Fatalf("Replace toast = %+v, want %q", a.pendingToasts, wantToast)
	}
	if invalidations != 2 {
		t.Fatalf("Replace invalidations = %d, want 2", invalidations)
	}

	// Verify General settings page renders the Backup & Restore group and buttons cleanly.
	a.settingsCategoryID = "general"
	v := ui.NewTester(a.settingsWindowView, 840, 720)
	v.Frame()
	for _, want := range []string{"数据备份与恢复", "导出备份 (.json)", "导入备份 (合并)", "导入备份 (覆盖)"} {
		if !v.HasText(want) {
			t.Fatalf("General settings missing %q; texts=%q", want, v.Texts())
		}
	}
}

func TestRound54SettingsLastVisibleTabGuardAndFallback(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settingsCategoryID = "general"
	a.settingsSubSheet = "tabbar"

	v := ui.NewTester(a.settingsWindowView, 820, 720)
	v.Frame()

	// Disable 频道, 收藏, 配置 so only 搜索 remains visible.
	for _, lbl := range []string{"切换「频道」标签页", "切换「收藏」标签页", "切换「配置」标签页"} {
		if err := v.Click(lbl); err != nil {
			t.Fatalf("Click(%q): %v", lbl, err)
		}
	}
	if a.settings.showChannelTab || a.settings.showFavoriteTab || a.settings.showConfigTab || !a.settings.showSearchTab {
		t.Fatalf("unexpected tab visibility after hiding 3 tabs: ch=%v fav=%v cfg=%v search=%v",
			a.settings.showChannelTab, a.settings.showFavoriteTab, a.settings.showConfigTab, a.settings.showSearchTab)
	}
	if !v.HasText("至少保留一个可见标签页") {
		t.Fatalf("expected last-tab guard hint text; texts=%q", v.Texts())
	}

	// Attempting to click the final remaining tab switch must be blocked by Disabled(true).
	if r, ok := v.Find("切换「搜索」标签页"); ok {
		v.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	} else {
		t.Fatalf("could not locate final tab switch; texts=%q", v.Texts())
	}
	if !a.settings.showSearchTab {
		t.Fatal("last remaining visible tab switch was turned off; guard failed")
	}

	// firstVisibleTab() and resolveStartupTab() must fall back cleanly when showChannelTab == false.
	a.settings.defaultTab = "频道"
	if got := a.firstVisibleTab(); got != "search" {
		t.Fatalf("firstVisibleTab() = %q, want \"search\"", got)
	}
	if got := a.resolveStartupTab(); got != "search" {
		t.Fatalf("resolveStartupTab() = %q, want \"search\"", got)
	}

	// Re-enabling 收藏 unlocks 搜索 and shifts fallback to favorites.
	if err := v.Click("切换「收藏」标签页"); err != nil {
		t.Fatalf("re-enable 收藏: %v", err)
	}
	if !a.settings.showFavoriteTab {
		t.Fatal("expected showFavoriteTab re-enabled")
	}
	if got := a.firstVisibleTab(); got != "favorites" {
		t.Fatalf("firstVisibleTab() after enabling favorites = %q, want \"favorites\"", got)
	}
	if got := a.resolveStartupTab(); got != "favorites" {
		t.Fatalf("resolveStartupTab() after enabling favorites = %q, want \"favorites\"", got)
	}

	// With 2 tabs visible, 搜索 can now be toggled off while 收藏 becomes the guarded last tab.
	if err := v.Click("切换「搜索」标签页"); err != nil {
		t.Fatalf("toggle off 搜索 with 2 tabs visible: %v", err)
	}
	if a.settings.showSearchTab || !a.settings.showFavoriteTab {
		t.Fatalf("expected search=false fav=true, got search=%v fav=%v", a.settings.showSearchTab, a.settings.showFavoriteTab)
	}
	if r, ok := v.Find("切换「收藏」标签页"); ok {
		v.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	}
	if !a.settings.showFavoriteTab {
		t.Fatal("remaining 收藏 tab switch was turned off; guard failed")
	}
}

func TestRound54SettingsLiveSyncHomePodRecentlyMaxAndAspect43(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	fusion := player.NewFusionSyncEngine(nil, nil)
	a.player.fusionEngine = fusion
	a.settings.homePodMode = false
	a.settings.defaultAspect = "自动"
	a.settingsCategoryID = "video"

	// Tall viewport so both default aspect selector and HomePod switch are in view without scrolling.
	v := ui.NewTester(a.settingsWindowView, 840, 1280)
	v.Frame()

	// 1. Default aspect includes "4:3" and applies to aspectIdx == 3.
	if err := v.Click("自动"); err != nil {
		t.Fatalf("open default aspect dropdown: %v", err)
	}
	if !v.HasText("4:3") {
		t.Fatalf("default aspect options missing 4:3; texts=%q", v.Texts())
	}
	if err := v.Click("4:3"); err != nil {
		t.Fatalf("select 4:3 aspect: %v", err)
	}
	if a.settings.defaultAspect != "4:3" {
		t.Fatalf("defaultAspect = %q, want \"4:3\"", a.settings.defaultAspect)
	}
	a.player.applyPreferences(a.settings)
	if a.player.aspectIdx != 3 {
		t.Fatalf("player.aspectIdx = %d, want 3", a.player.aspectIdx)
	}

	// 2. Toggling HomePod mode (APTV Ch. 1.5 Lab) live-updates the attached FusionSyncEngine after confirmation.
	a.settingsCategoryID = "lab"
	v.Frame()
	if fusion.EffectiveOffsetMs() != 0 {
		t.Fatalf("initial EffectiveOffsetMs = %d, want 0", fusion.EffectiveOffsetMs())
	}
	if err := v.Click("切换 HomePod 模式"); err != nil {
		t.Fatalf("enable HomePod mode: %v", err)
	}
	v.Frame()
	if err := v.Click("确认开启"); err != nil {
		t.Fatalf("confirm HomePod mode: %v", err)
	}
	if !a.settings.homePodMode || fusion.EffectiveOffsetMs() != -200 {
		t.Fatalf("after enabling HomePod: mode=%v offset=%d, want true / -200", a.settings.homePodMode, fusion.EffectiveOffsetMs())
	}
	if err := v.Click("切换 HomePod 模式"); err != nil {
		t.Fatalf("disable HomePod mode: %v", err)
	}
	if a.settings.homePodMode || fusion.EffectiveOffsetMs() != 0 {
		t.Fatalf("after disabling HomePod: mode=%v offset=%d, want false / 0", a.settings.homePodMode, fusion.EffectiveOffsetMs())
	}

	// 3. Lowering recentlyMax trims a.recentPlayed immediately in settingsWindowView.
	a.settings.showRecently = true
	a.settings.recentlyMax = 5
	a.recentPlayed = make([]model.RecentlyPlay, 5)
	for i := range a.recentPlayed {
		a.recentPlayed[i] = model.RecentlyPlay{
			Key: "rec-" + string(rune('a'+i)),
			Channel: model.Channel{
				model.KeyName: "Ch",
				model.KeyURL:  "http://127.0.0.1/live.m3u8",
			},
		}
	}
	a.settingsCategoryID = "language"
	a.settingsSubSheet = "tabbar"
	vTab := ui.NewTester(a.settingsWindowView, 840, 720)
	vTab.Frame()

	// Step the "最近播放上限" InputNumber down 3 times (5 -> 4 -> 3 -> 2) via its Decrease control.
	decLabel := "Decrease"
	if _, ok := vTab.Find(decLabel); !ok {
		decLabel = "减少"
	}
	for range 3 {
		if err := vTab.Click(decLabel); err != nil {
			t.Fatalf("Click(%q) to decrease recentlyMax: %v (texts=%q)", decLabel, err, vTab.Texts())
		}
	}
	vTab.Frame()

	if a.settings.recentlyMax != 2 {
		t.Fatalf("recentlyMax = %v, want 2", a.settings.recentlyMax)
	}
	if len(a.recentPlayed) != 2 {
		t.Fatalf("len(a.recentPlayed) = %d, want 2", len(a.recentPlayed))
	}
}

func TestRound54SettingsASRModelDeleteButton(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)

	// Create a verified installed fixture for built-in "mandarin" model (>= 64 KiB weight).
	mandarinDir := filepath.Join(dir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30")
	if err := os.MkdirAll(mandarinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mandarinDir, "tokens.txt"), []byte("a 0\nb 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mandarinDir, "model.int8.onnx"), bytes.Repeat([]byte("w"), 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify fixture is recognized as installed before opening UI.
	installedBefore := false
	for _, m := range subtitle.BuiltinASRModels() {
		if m.ID == "mandarin" {
			installedBefore = m.Installed
		}
	}
	if !installedBefore {
		t.Fatal("expected mandarin fixture to report Installed=true")
	}

	a := newAppWithStore(openMemoryStore(t))
	a.settingsCategoryID = "ai"
	a.settingsSubSheet = "asr"
	invalidations := 0
	a.invalidateAllFn = func() { invalidations++ }

	v := ui.NewTester(a.settingsWindowView, 840, 720)
	v.Frame()
	if !v.HasText("已安装") || !v.HasText("删除") {
		t.Fatalf("expected 已安装 and 删除 in ASR sheet; texts=%q", v.Texts())
	}

	if err := v.Click("删除"); err != nil {
		t.Fatalf("Click(删除): %v", err)
	}
	v.Frame()
	if !a.asrDeleteConfirmOpen {
		t.Fatal("expected confirmation dialog before deleting ASR model")
	}
	// Cancelling must leave the model intact on disk.
	if err := v.Click("取消"); err != nil {
		t.Fatalf("Click(取消): %v", err)
	}
	v.Frame()
	if _, err := os.Stat(mandarinDir); err != nil {
		t.Fatalf("mandarin dir should survive cancel: err=%v", err)
	}
	// Re-click 删除 and confirm with 确认删除.
	if err := v.Click("删除"); err != nil {
		t.Fatalf("Click(删除) second time: %v", err)
	}
	v.Frame()
	if err := v.Click("确认删除"); err != nil {
		t.Fatalf("Click(确认删除): %v", err)
	}
	v.Frame()

	if _, err := os.Stat(mandarinDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mandarin dir still exists after clicking 删除: err=%v", err)
	}
	for _, m := range subtitle.BuiltinASRModels() {
		if m.ID == "mandarin" && m.Installed {
			t.Fatal("mandarin still reported as Installed after clicking 删除")
		}
	}
	if !strings.Contains(a.asrDownloadMsg, "已删除模型") {
		t.Fatalf("asrDownloadMsg = %q, want 已删除模型 notice", a.asrDownloadMsg)
	}
	if invalidations == 0 {
		t.Fatal("expected invalidateOtherWindows to be called after deleting ASR model")
	}
	if slices.Contains(v.Texts(), "删除") || slices.Contains(v.Texts(), "已安装") {
		t.Fatalf("expected 删除 button and 已安装 tag hidden after deletion; texts=%q", v.Texts())
	}
	if !v.HasText("已安装 0 / 8 个本地模型") {
		t.Fatalf("expected AI summary to update to 0 installed; texts=%q", v.Texts())
	}
}
