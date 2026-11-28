package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/preview"
)

func newRound55SettingsApp(t *testing.T) *app {
	t.Helper()
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(func() { a.shutdown() })
	return a
}

func TestRound55SettingsProbeMemoizationAndInvalidation(t *testing.T) {
	a := newRound55SettingsApp(t)
	a.settings.language = "简体中文"

	thumbDir := t.TempDir()
	epgDir := t.TempDir()
	a.previewMgr = preview.NewManager(thumbDir, "", 2, time.Second)
	a.epgMgr = epg.NewManager(epgDir, time.Hour)

	for _, name := range []string{strings.Repeat("a", 24) + ".jpg", strings.Repeat("b", 24) + ".jpg"} {
		if err := os.WriteFile(filepath.Join(thumbDir, name), []byte("jpegdata"), 0o600); err != nil {
			t.Fatalf("seed thumbnail %s: %v", name, err)
		}
	}
	epgName := "epg-" + strings.Repeat("a", 64) + ".xmltv"
	if err := os.WriteFile(filepath.Join(epgDir, epgName), []byte("guide"), 0o600); err != nil {
		t.Fatalf("seed EPG cache: %v", err)
	}

	origTTL := settingsProbeTTL
	t.Cleanup(func() { settingsProbeTTL = origTTL })
	settingsProbeTTL = 5 * time.Second
	resetSettingsProbeStats()

	a.settingsCategoryID = "cache"
	tt := ui.NewTester(a.settingsWindowView, 820, 660)
	tt.Frame()

	previewN, epgN, ffmpegN := settingsProbeSnapshot()
	if previewN != 1 || epgN != 1 || ffmpegN != 0 {
		t.Fatalf("first settings frame should probe preview/EPG once, got preview=%d epg=%d ffmpeg=%d", previewN, epgN, ffmpegN)
	}
	if !tt.HasText("2 张") || !tt.HasText("1 份") {
		t.Fatalf("expected cache stats 2 张 / 1 份, preview=%v epg=%v", tt.HasText("2 张"), tt.HasText("1 份"))
	}

	// Repeated Settings frames must reuse the memoized stats instead of walking disk again.
	tt.Frame()
	tt.Frame()
	if p, e, _ := settingsProbeSnapshot(); p != 1 || e != 1 {
		t.Fatalf("frames within TTL re-probed cache stats: preview=%d epg=%d", p, e)
	}

	// Once the TTL expires the next frame re-probes.
	settingsProbeTTL = 20 * time.Millisecond
	time.Sleep(40 * time.Millisecond)
	tt.Frame()
	settingsProbeTTL = origTTL
	if p, e, _ := settingsProbeSnapshot(); p != 2 || e != 2 {
		t.Fatalf("expired TTL should re-probe cache stats, got preview=%d epg=%d", p, e)
	}

	// Clearing the preview cache invalidates immediately, without waiting for the TTL.
	if err := tt.Click("清除预览图缓存"); err != nil {
		t.Fatalf("click 清除预览图缓存: %v", err)
	}
	tt.Frame()
	if p, _, _ := settingsProbeSnapshot(); p != 3 {
		t.Fatalf("clearing preview cache should force a fresh preview probe, got %d", p)
	}
	if !tt.HasText("0 张") {
		t.Fatal("preview cache stat still shows stale file count after clearing")
	}

	// Clearing the EPG cache invalidates its stats too.
	if err := tt.Click("清除 EPG 缓存"); err != nil {
		t.Fatalf("click 清除 EPG 缓存: %v", err)
	}
	tt.Frame()
	if _, e, _ := settingsProbeSnapshot(); e != 3 {
		t.Fatalf("clearing EPG cache should force a fresh EPG probe, got %d", e)
	}
	if !tt.HasText("0 份") {
		t.Fatal("EPG cache stat still shows stale file count after clearing")
	}

	// Clearing the logo cache invalidates all Settings probes.
	if err := tt.Click("清除台标缓存"); err != nil {
		t.Fatalf("click 清除台标缓存: %v", err)
	}
	tt.Frame()
	if p, e, _ := settingsProbeSnapshot(); p != 4 || e != 4 {
		t.Fatalf("clearing logo cache should invalidate cache probes, got preview=%d epg=%d", p, e)
	}

	// FFmpeg availability lookups are memoized on the Video page within the TTL.
	a.settingsCategoryID = "video"
	tt.Frame()
	if _, _, f := settingsProbeSnapshot(); f != 1 {
		t.Fatalf("video page should probe FFmpeg once, got %d", f)
	}
	tt.Frame()
	tt.Frame()
	if _, _, f := settingsProbeSnapshot(); f != 1 {
		t.Fatalf("video frames within TTL re-probed FFmpeg, got %d", f)
	}

	// Resetting settings invalidates every probe immediately.
	if err := tt.Click("恢复所有设置"); err != nil {
		t.Fatalf("click 恢复所有设置: %v", err)
	}
	if err := tt.Click("恢复默认"); err != nil {
		t.Fatalf("click 恢复默认: %v", err)
	}
	tt.Frame()
	if _, _, f := settingsProbeSnapshot(); f != 2 {
		t.Fatalf("resetting settings should invalidate FFmpeg lookup, got %d", f)
	}

	a.settingsCategoryID = "cache"
	tt.Frame()
	if p, e, _ := settingsProbeSnapshot(); p != 5 || e != 5 {
		t.Fatalf("resetting settings should invalidate cache stats, got preview=%d epg=%d", p, e)
	}
}

func TestRound55SettingsNamedProxyDeleteConfirmation(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:   "px-ui",
		Name: "香港线路",
		Type: "HTTP",
		Host: "127.0.0.1",
		Port: "7890",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	cfg := &model.Config{
		ID:      "cfg-px-ui",
		Title:   "代理源",
		Type:    model.ConfigTypeLocal,
		ProxyID: "px-ui",
		Channels: []model.Channel{
			{
				model.KeyName:          "CCTV-1",
				model.KeyURL:           "http://live.example/1.m3u8",
				model.KeySourceProxyID: "px-ui",
			},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("saveAndActivateConfig: %v", err)
	}
	a.reloadFromStore()
	if err := a.toggleFavorite(a.findConfigByID("cfg-px-ui").Channels[0]); err != nil {
		t.Fatalf("toggleFavorite: %v", err)
	}
	a.reloadFromStore()
	if len(a.favorites) != 1 || a.favorites[0].Channel[model.KeySourceProxyID] != "px-ui" {
		t.Fatalf("expected favorite bound to px-ui, got %+v", a.favorites)
	}

	a.settingsCategoryID = "advanced"
	tt := ui.NewTester(a.settingsWindowView, 900, 1500)
	tt.Frame()
	if !tt.HasText("香港线路") {
		t.Fatal("named proxy row missing from advanced settings")
	}

	// Clicking 删除 must only open the confirmation, never delete immediately.
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("click 删除: %v", err)
	}
	if _, ok := a.userProxyByID("px-ui"); !ok {
		t.Fatal("proxy deleted before the confirmation was answered")
	}
	if !tt.HasText("删除命名代理「香港线路」") {
		t.Fatal("expected delete confirmation dialog naming the proxy")
	}
	if a.findConfigByID("cfg-px-ui").ProxyID != "px-ui" {
		t.Fatal("clicking 删除 should not unbind configs before confirmation")
	}

	// Enter takes the default button, 取消: it must close the dialog without deleting.
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.settingsSubSheet != "" {
		t.Fatalf("Enter should cancel the delete confirmation, got %q", a.settingsSubSheet)
	}
	if _, ok := a.userProxyByID("px-ui"); !ok {
		t.Fatal("Enter on the delete confirmation must not delete the proxy")
	}

	// 取消 keeps the proxy and every binding intact.
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("re-open delete confirmation: %v", err)
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	tt.Frame()
	if _, ok := a.userProxyByID("px-ui"); !ok {
		t.Fatal("取消 must keep the named proxy")
	}
	if a.settingsSubSheet != "" {
		t.Fatalf("cancel should clear the pending delete state, got %q", a.settingsSubSheet)
	}
	if a.findConfigByID("cfg-px-ui").ProxyID != "px-ui" {
		t.Fatal("取消 must keep the config binding")
	}
	if a.favorites[0].Channel[model.KeySourceProxyID] != "px-ui" {
		t.Fatal("取消 must keep the favorite binding")
	}

	// 确认删除 removes the proxy and unbinds configs, channels, and favorites.
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("re-open delete confirmation: %v", err)
	}
	if err := tt.Click("确认删除"); err != nil {
		t.Fatalf("click 确认删除: %v", err)
	}
	tt.Frame()
	if _, ok := a.userProxyByID("px-ui"); ok {
		t.Fatal("confirmed deletion should remove the named proxy")
	}
	if a.settingsSubSheet != "" {
		t.Fatalf("confirm should clear the pending delete state, got %q", a.settingsSubSheet)
	}
	if got := a.findConfigByID("cfg-px-ui"); got.ProxyID != "" || got.Channels[0][model.KeySourceProxyID] != "" {
		t.Fatalf("config/channel still bound to deleted proxy: proxyID=%q channel=%+v", got.ProxyID, got.Channels[0])
	}
	if a.favorites[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("favorite still bound to deleted proxy: %+v", a.favorites[0].Channel)
	}
	stored, err := st.ListUserProxies()
	if err != nil {
		t.Fatalf("ListUserProxies: %v", err)
	}
	if len(stored) != 0 {
		t.Fatalf("deleted proxy still persisted: %+v", stored)
	}
	storedCfg, err := st.GetConfig("cfg-px-ui")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if storedCfg.ProxyID != "" || storedCfg.Channels[0][model.KeySourceProxyID] != "" {
		t.Fatalf("store still bound to deleted proxy: proxyID=%q channel=%+v", storedCfg.ProxyID, storedCfg.Channels[0])
	}
	storedFavs, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	if len(storedFavs) != 1 || storedFavs[0].Channel[model.KeySourceProxyID] != "" {
		t.Fatalf("stored favorite still bound to deleted proxy: %+v", storedFavs)
	}
}
