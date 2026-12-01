package main

// Round 70 fixes for the Config Center shell: the local/blank 刷新配置 action
// (BUG-173), its keyboard navigation (BUG-174), the deep-link add-config prefill
// (BUG-165, UI side), the favorites refresh revision (BUG-175), and the main.go
// strings that bypassed the dictionary (BUG-176).

import (
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/preview"
	"binggantv/internal/store"
)

// round70NoticeTitles returns the titles queued for window scope, in order.
func round70NoticeTitles(a *app, scope windowScope) []string {
	var titles []string
	for _, n := range a.scopedNotices {
		if n.scope == scope {
			titles = append(titles, n.toast.Title)
		}
	}
	return titles
}

// round70LastScopedNotice returns the newest notice queued for scope.
func round70LastScopedNotice(a *app, scope windowScope) string {
	titles := round70NoticeTitles(a, scope)
	if len(titles) == 0 {
		return ""
	}
	return titles[len(titles)-1]
}

// round70LocalConfigApp builds an app whose store holds one local config with the
// given channels, listed as a metadata-only summary exactly as a real start-up
// lists it, so refreshLocalConfigAssets must hydrate before it can see channels.
func round70LocalConfigApp(t *testing.T, cfg *model.Config) *app {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	// newTestAppWithStore already reloaded from the store. Strip the channels back out
	// and clear the loaded flag: that is the lazy summary the bug was silent about.
	listed := a.findConfigByID(cfg.ID)
	if listed == nil {
		t.Fatalf("config %q missing after reloadFromStore", cfg.ID)
	}
	listed.Channels = nil
	delete(a.channelsLoaded, cfg.ID)
	// refreshLocalConfigAssets reports to the Main window's own queue.
	return a
}

func round70ProbeChannels() []model.Channel {
	return []model.Channel{
		{model.KeyName: "新闻综合", model.KeyGroupTitle: "新闻", model.KeyURL: "https://media.example.test/news.m3u8"},
		{model.KeyName: "体育赛事", model.KeyGroupTitle: "体育", model.KeyURL: "https://media.example.test/sport.m3u8"},
	}
}

// TestRound70RefreshLocalConfigAssetsHydratesLazyConfig is the BUG-173 regression for
// the hydration half: a config listed as a summary carries no channels, so every step
// of the refresh loop returned early while the notice still claimed success.
func TestRound70RefreshLocalConfigAssetsHydratesLazyConfig(t *testing.T) {
	cfg := &model.Config{
		ID:       "cfg-local",
		Title:    "本地直播源",
		Type:     model.ConfigTypeLocal,
		Channels: round70ProbeChannels(),
		Selected: true,
	}
	a := round70LocalConfigApp(t, cfg)

	if got := len(a.findConfigByID(cfg.ID).Channels); got != 0 {
		t.Fatalf("fixture precondition failed: summary already holds %d channels", got)
	}

	a.refreshLocalConfigAssets(a.findConfigByID(cfg.ID))

	if got := len(a.findConfigByID(cfg.ID).Channels); got != len(cfg.Channels) {
		t.Fatalf("refresh did not hydrate the lazy config: got %d channels, want %d", got, len(cfg.Channels))
	}
	// The manual refresh must mark every channel for a recapture even though
	// AutoRefreshPreview defaults to false.
	extra := a.pagesExtra()
	if got := len(extra.manualPreviewKeys); got != len(cfg.Channels) {
		t.Fatalf("manual refresh queued %d preview keys, want %d", got, len(cfg.Channels))
	}
	if !a.settings.showPreview {
		t.Fatalf("fixture precondition: showPreview is off, so no preview key should be queued")
	}
	if notice := round70LastScopedNotice(a, winScopeMain); notice != a.locText("已刷新频道预览图") {
		t.Fatalf("notice = %q, want the refreshed-previews message", notice)
	}
}

func TestRound70DiskBackedRefreshOnlyInvalidatesTargetProbes(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "configs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if st.IsInMemory() {
		t.Fatal("expected a disk-backed store")
	}

	a := newApp()
	a.store = st
	a.settings.showPreview = true
	a.settings.showDelay = true
	dispatch := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { dispatch <- fn }

	channels := []model.Channel{
		{model.KeyName: "Target", model.KeyURL: "asset://missing/target"},
		{model.KeyName: "Other", model.KeyURL: "asset://missing/other"},
	}
	keys := make([]string, 0, len(channels))
	for i, ch := range channels {
		cfg := round70SeedConfig(t, st, &model.Config{
			ID: fmt.Sprintf("cfg-%d", i), Type: model.ConfigTypeLocal, Channels: []model.Channel{ch},
		})
		key := a.channelProbeCacheKey(cfg, ch)
		keys = append(keys, key)
		sum := sha256.Sum256([]byte(key))
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("%x.jpg", sum[:12])))
		if err != nil {
			t.Fatal(err)
		}
		encodeErr := jpeg.Encode(f, image.NewRGBA(image.Rect(0, 0, 4, 4)), nil)
		closeErr := f.Close()
		if encodeErr != nil || closeErr != nil {
			t.Fatalf("seed thumbnail for %q: encode=%v close=%v", key, encodeErr, closeErr)
		}
	}
	a.reloadFromStore()
	mgr := preview.NewManager(dir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	a.previewMgr = mgr
	for _, key := range keys {
		if _, ok := mgr.GetThumbnail(key); !ok || mgr.IsMemoryThumbnailStale(key, time.Hour) {
			t.Fatalf("expected fresh cached thumbnail for %q", key)
		}
		done := make(chan struct{})
		mgr.RequestLatency(context.Background(), nil, key, "asset://missing/latency", "", nil, func(preview.LatencyEntry) { close(done) })
		round70WaitDispatch(t, done, "latency seeding")
	}

	cfg := a.findConfigByID("cfg-0")
	if cfg == nil || cfg.AutoRefreshPreview {
		t.Fatal("expected persisted target config with automatic preview refresh disabled")
	}
	a.refreshLocalConfigAssets(cfg)
	for _, step := range []string{"config load", "probe invalidation"} {
		select {
		case finish := <-dispatch:
			finish()
		case <-time.After(5 * time.Second):
			t.Fatalf("disk-backed refresh did not publish %s to the dispatcher", step)
		}
	}

	target, other := keys[0], keys[1]
	if !mgr.IsMemoryThumbnailStale(target, time.Hour) || mgr.IsMemoryThumbnailStale(other, time.Hour) {
		t.Fatal("refresh should mark only the target thumbnail stale")
	}
	if _, ok := mgr.GetLatency(target); ok {
		t.Fatal("target latency survived the refresh")
	}
	if _, ok := mgr.GetLatency(other); !ok {
		t.Fatal("unrelated config's latency was invalidated")
	}
	armed := a.pagesExtra().manualPreviewKeys
	if _, ok := armed[target]; !ok || len(armed) != 1 {
		t.Fatalf("expected only the target key on the live app, got %v", armed)
	}

	a.settings.showDelay = false
	a.requestChannelProbeKeyed(cfg, channels[0], target, true, false, false, false)
	if _, ok := armed[target]; ok {
		t.Fatal("render-side probe did not consume the manual preview key")
	}
	if busy, _ := mgr.IsPendingOrCooling(target); !busy {
		t.Fatal("manual preview did not schedule a capture despite the existing cached frame")
	}
}

// TestRound70RefreshLocalConfigAssetsNoticesMatchConfig keeps the notice honest: an
// empty config, a config with previews disabled, and a build with previews switched
// off altogether each report what actually happened instead of always claiming a
// preview refresh (BUG-173).
func TestRound70RefreshLocalConfigAssetsNoticesMatchConfig(t *testing.T) {
	tests := []struct {
		name        string
		channels    []model.Channel
		noPreview   bool
		showPreview bool
		wantKey     string
		wantKeys    int
	}{
		{
			name:        "config without channels",
			channels:    nil,
			showPreview: true,
			wantKey:     "当前配置暂无频道",
			wantKeys:    0,
		},
		{
			name:        "config with previews disabled",
			channels:    round70ProbeChannels(),
			noPreview:   true,
			showPreview: true,
			wantKey:     "当前配置已关闭预览图",
			wantKeys:    0,
		},
		{
			name:        "previews disabled in settings",
			channels:    round70ProbeChannels(),
			showPreview: false,
			wantKey:     "已在设置中关闭预览图",
			wantKeys:    0,
		},
		{
			name:        "previews available",
			channels:    round70ProbeChannels(),
			showPreview: true,
			wantKey:     "已刷新频道预览图",
			wantKeys:    2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &model.Config{
				ID:        "cfg-local",
				Title:     "本地直播源",
				Type:      model.ConfigTypeLocal,
				Channels:  tc.channels,
				NoPreview: tc.noPreview,
				Selected:  true,
			}
			a := round70LocalConfigApp(t, cfg)
			a.settings.showPreview = tc.showPreview
			a.settings.showDelay = false

			a.refreshLocalConfigAssets(a.findConfigByID(cfg.ID))

			if got, want := round70LastScopedNotice(a, winScopeMain), a.locText(tc.wantKey); got != want {
				t.Fatalf("notice = %q, want %q", got, want)
			}
			if got := len(a.pagesExtra().manualPreviewKeys); got != tc.wantKeys {
				t.Fatalf("queued %d manual preview keys, want %d", got, tc.wantKeys)
			}
		})
	}
}

// TestRound70RefreshLocalConfigAssetsReportsHydrationFailure proves the notice is a
// failure, not a success, when the store read behind the hydration fails.
func TestRound70RefreshLocalConfigAssetsReportsHydrationFailure(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	// A config the store has never seen, listed in memory only.
	a.setConfigs([]*model.Config{{ID: "cfg-ghost", Title: "幽灵配置", Type: model.ConfigTypeLocal, Selected: true}})
	a.activeConfigID = "cfg-ghost"
	a.store = openMemoryStore(t)

	a.refreshLocalConfigAssets(a.findConfigByID("cfg-ghost"))

	notice := round70LastScopedNotice(a, winScopeMain)
	if !strings.HasPrefix(notice, a.locText("刷新失败：读取配置失败：")) {
		t.Fatalf("notice = %q, want the load-failure prefix", notice)
	}
	if strings.Contains(notice, a.locText("已刷新频道预览图")) {
		t.Fatalf("a failed hydration must not report a successful refresh: %q", notice)
	}
	if len(a.pagesExtra().manualPreviewKeys) != 0 {
		t.Fatalf("a failed hydration must not queue preview keys")
	}
}

// TestRound70ManualPreviewKeyIsConsumedOnce pins the hand-off between the refresh
// action and the render path: requestChannelProbeKeyed must recapture the key the
// manual refresh armed even with AutoRefreshPreview off, and must consume it so the
// next frame returns to its normal automatic behaviour (BUG-173).
func TestRound70ManualPreviewKeyIsConsumedOnce(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.showPreview = true
	cfg := &model.Config{
		ID:       "cfg-local",
		Title:    "本地直播源",
		Type:     model.ConfigTypeLocal,
		Channels: round70ProbeChannels(),
		Selected: true,
	}
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	ch := cfg.Channels[0]
	key := a.channelProbeCacheKey(cfg, ch)
	if key == "" {
		t.Fatalf("fixture precondition: empty probe key")
	}
	extra := a.pagesExtra()
	extra.manualPreviewKeys = map[string]struct{}{key: {}}

	if !a.consumeManualPreviewKey(key) {
		t.Fatalf("armed key was not reported as a manual refresh")
	}
	if a.consumeManualPreviewKey(key) {
		t.Fatalf("manual refresh key must be consumed once, not stay armed")
	}
	if got := len(extra.manualPreviewKeys); got != 0 {
		t.Fatalf("%d manual keys survived the first consume, want 0", got)
	}
	if a.consumeManualPreviewKey("") {
		t.Fatalf("an empty key must never be reported as armed")
	}
	// A config whose previews are off must not schedule anything at all.
	a.settings.showPreview = true
	cfg.NoPreview = true
	extra.manualPreviewKeys = map[string]struct{}{key: {}}
	a.requestChannelProbeKeyed(cfg, ch, key, true, false, false, false)
	if _, still := extra.manualPreviewKeys[key]; !still {
		t.Fatalf("an unrenderable channel must leave its key armed for a later visible frame")
	}
}

// TestRound70RefreshLocalConfigAssetsArchivedIsNoop keeps the archived guard.
func TestRound70RefreshLocalConfigAssetsArchivedIsNoop(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	cfg := &model.Config{ID: "cfg-arch", Title: "已归档", Type: model.ConfigTypeLocal, Archive: true}
	a.setConfigs([]*model.Config{cfg})

	a.refreshLocalConfigAssets(cfg)

	if got := round70NoticeTitles(a, winScopeMain); len(got) != 0 {
		t.Fatalf("an archived config must not report a refresh, got %q", got)
	}
	if a.previewPaused {
		t.Fatalf("an archived config must not resume previews")
	}
}

// TestRound70ConfigsListSelectionSurvivesArchivedRow is the BUG-174 regression: with
// 显示已归档 on, an archived config sitting between two normal ones trapped keyboard
// navigation because the highlight snapped back to the active config every frame.
func TestRound70ConfigsListSelectionSurvivesArchivedRow(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.activeTab = "configs"
	a.showArchivedConfigs = true
	// The collapsed sidebar keeps 配置甲's card away from the sidebar's own copy of the
	// name, so a click lands on the list row and not on the sidebar entry.
	a.collapsed = true
	a.setConfigs([]*model.Config{
		{ID: "cfg-a", Title: "配置甲", Type: model.ConfigTypeLocal, Selected: true},
		{ID: "cfg-arch", Title: "配置乙", Type: model.ConfigTypeLocal, Archive: true},
		{ID: "cfg-c", Title: "配置丙", Type: model.ConfigTypeLocal},
	})
	a.activeConfigID = "cfg-a"
	for _, cfg := range a.configs {
		_ = cfg
	}

	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	extra := a.pagesExtra()
	if extra.configsSelectedID != "cfg-a" {
		t.Fatalf("initial selection = %q, want cfg-a mirrored from the active config", extra.configsSelectedID)
	}

	// Focus the list by clicking the active row, then step down onto the archived row.
	if err := tt.Click("配置甲"); err != nil {
		t.Fatalf("click the first config row: %v", err)
	}
	tt.Key(0, ui.KeyDown)
	tt.Frame()

	if extra.configsSelectedID != "cfg-arch" {
		t.Fatalf("selection after Down = %q, want the archived row cfg-arch to stay chosen", extra.configsSelectedID)
	}
	if a.activeConfigID != "cfg-a" {
		t.Fatalf("an archived row must never be applied: activeConfigID = %q", a.activeConfigID)
	}

	// The next Down must reach the normal row below it — the part the bug prevented.
	tt.Key(0, ui.KeyDown)
	tt.Frame()
	if extra.configsSelectedID != "cfg-c" || a.activeConfigID != "cfg-c" {
		t.Fatalf("second Down: selection = %q active = %q, want both cfg-c", extra.configsSelectedID, a.activeConfigID)
	}

	// Stepping back up onto the archived row keeps it chosen without applying it.
	tt.Key(0, ui.KeyUp)
	tt.Frame()
	if extra.configsSelectedID != "cfg-arch" {
		t.Fatalf("selection after Up = %q, want cfg-arch", extra.configsSelectedID)
	}
	if a.activeConfigID != "cfg-c" {
		t.Fatalf("activeConfigID = %q, want cfg-c kept after returning to the archived row", a.activeConfigID)
	}
}

// TestRound70ConfigsListSelectionFollowsExternalActiveConfig keeps the mirror half of
// BUG-174's rule: when the active config moves outside the list, the row choice must
// follow it again rather than stay on a row the user stepped to earlier.
func TestRound70ConfigsListSelectionFollowsExternalActiveConfig(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.activeTab = "configs"
	a.showArchivedConfigs = true
	a.collapsed = true
	a.setConfigs([]*model.Config{
		{ID: "cfg-a", Title: "配置甲", Type: model.ConfigTypeLocal, Selected: true},
		{ID: "cfg-arch", Title: "配置乙", Type: model.ConfigTypeLocal, Archive: true},
		{ID: "cfg-c", Title: "配置丙", Type: model.ConfigTypeLocal},
	})
	a.activeConfigID = "cfg-a"
	for _, cfg := range a.configs {
		_ = cfg
	}

	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	extra := a.pagesExtra()

	// Move the row choice onto the archived row, as arrowing down does.
	extra.configsSelectedID = "cfg-arch"
	tt.Frame()
	if extra.configsSelectedID != "cfg-arch" {
		t.Fatalf("selection = %q, want cfg-arch kept while the active config did not move", extra.configsSelectedID)
	}

	// Now the active config moves from outside the list (sidebar, deep link, …).
	if err := a.selectConfig("cfg-c"); err != nil {
		t.Fatalf("selectConfig: %v", err)
	}
	tt.Frame()
	if extra.configsSelectedID != "cfg-c" {
		t.Fatalf("selection = %q, want it to follow the newly active config cfg-c", extra.configsSelectedID)
	}
}

func TestRound70ConfigsListNormalModeRestoresActiveAfterEdit(t *testing.T) {
	a := newApp()
	a.activeTab = "configs"
	a.collapsed = true
	a.setConfigs([]*model.Config{
		{ID: "cfg-a", Title: "Active Config", Type: model.ConfigTypeLocal, Selected: true},
		{ID: "cfg-b", Title: "Other Config", Type: model.ConfigTypeLocal},
	})
	a.activeConfigID = "cfg-a"
	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()

	a.configsEditMode = true
	a.pagesExtra().configsSelectedID = "cfg-b"
	tt.Frame()
	a.configsEditMode = false
	tt.Frame()
	if got := a.pagesExtra().configsSelectedID; got != "cfg-a" {
		t.Fatalf("normal-mode selection = %q, want the active config", got)
	}
	if err := tt.Click("Other Config"); err != nil {
		t.Fatal(err)
	}
	if got := a.activeConfigID; got != "cfg-b" {
		t.Fatalf("active config after click = %q, want cfg-b", got)
	}
}

// TestRound70ConfigsListSelectionHidesWithArchivedToggle proves the row choice gives
// way when 显示已归档 hides the row it named, instead of leaving the list unselected.
func TestRound70ConfigsListSelectionHidesWithArchivedToggle(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.activeTab = "configs"
	a.setConfigs([]*model.Config{
		{ID: "cfg-a", Title: "配置甲", Type: model.ConfigTypeLocal, Selected: true},
		{ID: "cfg-arch", Title: "配置乙", Type: model.ConfigTypeLocal, Archive: true},
	})
	a.activeConfigID = "cfg-a"
	for _, cfg := range a.configs {
		_ = cfg
	}

	tt := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	extra := a.pagesExtra()
	extra.configsSelectedID = "cfg-arch"
	a.showArchivedConfigs = false
	tt.Frame()

	if extra.configsSelectedID != "cfg-a" {
		t.Fatalf("selection = %q, want the hidden row to give way to the active config cfg-a", extra.configsSelectedID)
	}
}

// TestRound70DeepLinkPrefillsDisplaySwitches is the BUG-165 regression on the UI side:
// the parser produced AutoRefresh / RefreshInterval / DisablePreview / DisableDelay,
// and handleDeepLink dropped all four.
func TestRound70DeepLinkPrefillsDisplaySwitches(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"

	a.handleDeepLink("aptv://add?url=https://lists.example.test/live.m3u&title=订阅" +
		"&auto_refresh=0&refresh_interval=90&disable_preview=1&disable_delay=1")

	if !a.addModalOpen {
		t.Fatalf("the deep link did not open the add-config form")
	}
	if a.formAutoRefresh {
		t.Fatalf("formAutoRefresh = true, want the link's explicit auto_refresh=0")
	}
	if a.formRefreshMins != 90 {
		t.Fatalf("formRefreshMins = %v, want 90", a.formRefreshMins)
	}
	if !a.formNoPreview {
		t.Fatalf("formNoPreview = false, want the link's disable_preview=1")
	}
	if !a.formHideDelay {
		t.Fatalf("formHideDelay = false, want the link's disable_delay=1")
	}
}

// TestRound70DeepLinkLeavesUnspecifiedSwitchesAlone pins the other half: a link that
// omits a parameter must not overwrite the form's own default.
func TestRound70DeepLinkLeavesUnspecifiedSwitchesAlone(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	// A non-default baseline for every switch the prefill could touch.
	a.formAutoRefresh = true
	a.formRefreshMins = model.DefaultRefreshIntervalMinutes
	a.formNoPreview = false
	a.formHideDelay = false

	a.handleDeepLink("aptv://add?url=https://lists.example.test/live.m3u&title=订阅")

	if !a.formAutoRefresh {
		t.Fatalf("formAutoRefresh flipped off without an auto_refresh parameter")
	}
	if a.formRefreshMins != model.DefaultRefreshIntervalMinutes {
		t.Fatalf("formRefreshMins = %v, want the untouched default %d", a.formRefreshMins, model.DefaultRefreshIntervalMinutes)
	}
	if a.formNoPreview {
		t.Fatalf("formNoPreview flipped on without a disable_preview parameter")
	}
	if a.formHideDelay {
		t.Fatalf("formHideDelay flipped on without a disable_delay parameter")
	}
}

// TestRound70DeepLinkClampsRefreshInterval keeps a link's interval inside the range
// the form's 刷新间隔（分钟） field actually accepts.
func TestRound70DeepLinkClampsRefreshInterval(t *testing.T) {
	tests := []struct {
		query string
		want  float64
	}{
		{"refresh_interval=5", 30},
		{"refresh_interval=30", 30},
		{"refresh_interval=1440", 1440},
		{"refresh_interval=100000", 1440},
	}
	for _, tc := range tests {
		t.Run(tc.query, func(t *testing.T) {
			a := newApp()
			a.settings.language = "简体中文"
			a.formRefreshMins = model.DefaultRefreshIntervalMinutes

			a.handleDeepLink("aptv://add?url=https://lists.example.test/live.m3u&title=订阅&" + tc.query)

			if a.formRefreshMins != tc.want {
				t.Fatalf("formRefreshMins = %v, want %v", a.formRefreshMins, tc.want)
			}
		})
	}
}

// TestRound70DeepLinkNeverAppliesUntrustedProxy pins the deliberate omission: a link
// from another app may not point this config's traffic at a proxy the user never chose.
func TestRound70DeepLinkNeverAppliesUntrustedProxy(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"

	a.handleDeepLink("aptv://add?url=https://lists.example.test/live.m3u&title=订阅&proxy=http://attacker.example.test:8080")

	// The form resets to its own default; the point is that the link's proxy did not
	// select anything (no named proxy bound, no direct-route flip).
	if a.formProxyChoice == "http://attacker.example.test:8080" ||
		strings.Contains(a.formProxyChoice, "attacker") {
		t.Fatalf("formProxyChoice = %q: the link's proxy must never be applied", a.formProxyChoice)
	}
	if a.formProxyChoice != "" {
		t.Fatalf("formProxyChoice = %q, want the untouched form default", a.formProxyChoice)
	}
}

// TestRound70DeepLinkStalkerForcesNoPreview keeps the portal's forced NoPreview
// visible in the form, as applyFormOptionsToConfig would save it.
func TestRound70DeepLinkStalkerForcesNoPreview(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"

	a.handleDeepLink("aptv://stalker?url=http://portal.example.test&mac=00:1A:79:00:00:01&title=门户")

	if a.addTabIndex != 5 {
		t.Fatalf("addTabIndex = %d, want the Stalker tab 5", a.addTabIndex)
	}
	if !a.formNoPreview {
		t.Fatalf("formNoPreview = false, want a Stalker config forced to no preview")
	}
}

// round70DispatchInline binds a dispatcher that runs each callback on the caller's
// goroutine and reports when one arrives, so a test can wait for the async body
// refreshFavoritesAsync starts instead of polling for it.
func round70DispatchInline(a *app) <-chan struct{} {
	done := make(chan struct{}, 1)
	a.dispatchFn = func(fn func()) {
		fn()
		select {
		case done <- struct{}{}:
		default:
		}
	}
	return done
}

// round70WaitDispatch waits for the dispatcher to run a callback.
func round70WaitDispatch(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for the %s callback", what)
	}
}

// TestRound70RefreshFavoritesAsyncBumpsRevision is the BUG-175 regression: replacing
// a.favorites without touching favoritesRev left every favorites projection and
// memoized favorite lookup on the previous list.
func TestRound70RefreshFavoritesAsyncBumpsRevision(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	done := round70DispatchInline(a)

	ch := model.Channel{model.KeyName: "收藏频道", model.KeyGroupTitle: "新闻", model.KeyURL: "https://media.example.test/fav.m3u8"}
	ch[model.KeyChannelKey] = ch.RecomputeKey()
	if added, err := st.ToggleFavorite(ch); err != nil || !added {
		t.Fatalf("seed favorite: added=%v err=%v", added, err)
	}
	a.favorites = nil
	a.rebuildFavoriteIndex()
	invalidateCalls := 0
	a.invalidateAllFn = func() { invalidateCalls++ }
	before := a.favoritesRev

	a.refreshFavoritesAsync()
	round70WaitDispatch(t, done, "refreshFavoritesAsync")

	if len(a.favorites) != 1 {
		t.Fatalf("refresh did not load the seeded favorite: %d entries", len(a.favorites))
	}
	if a.favoritesRev == before {
		t.Fatalf("favoritesRev stayed at %d, so per-window favorites projections never saw the new list", before)
	}
	if invalidateCalls == 0 {
		t.Fatalf("refresh did not ask the other windows to repaint")
	}
	if notice := round70LastScopedNotice(a, winScopeMain); notice != a.locText("收藏列表已刷新") {
		t.Fatalf("notice = %q, want the favorites-refreshed message", notice)
	}
}

// TestRound70RefreshFavoritesAsyncDropsStaleSnapshot keeps the existing guard: a
// favorite mutation that landed while the read was in flight wins over the snapshot.
func TestRound70RefreshFavoritesAsyncDropsStaleSnapshot(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	done := make(chan struct{}, 1)
	// The dispatcher runs the callback the read hands back. A favorite mutation landing
	// in that window is what startRev guards against, so it is modelled here: the rev
	// moves after startRev was captured and before the snapshot is applied. The seeding
	// above left a.favorites empty, so a favorite appearing means the stale snapshot won.
	a.dispatchFn = func(fn func()) {
		a.favoritesRev++
		fn()
		select {
		case done <- struct{}{}:
		default:
		}
	}

	ch := model.Channel{model.KeyName: "收藏频道", model.KeyGroupTitle: "新闻", model.KeyURL: "https://media.example.test/fav.m3u8"}
	ch[model.KeyChannelKey] = ch.RecomputeKey()
	if added, err := st.ToggleFavorite(ch); err != nil || !added {
		t.Fatalf("seed favorite: added=%v err=%v", added, err)
	}

	a.refreshFavoritesAsync()
	round70WaitDispatch(t, done, "refreshFavoritesAsync")

	if len(a.favorites) != 0 {
		t.Fatalf("stale snapshot was applied: %d favorites", len(a.favorites))
	}
}

// TestRound70BatchRefreshSummaryIsLocalized is the BUG-176 regression for the batch
// refresh summary: every branch was hardcoded zh-Hans in every language.
func TestRound70BatchRefreshSummaryIsLocalized(t *testing.T) {
	const english = "English"
	tests := []struct {
		name                    string
		succeeded, failed, skip int
		wantText                string
		wantErr                 bool
	}{
		{name: "all refreshed", succeeded: 3, wantText: "Refreshed all 3 configs"},
		{name: "only skipped", skip: 2, wantText: "Skipped 2 changed configs"},
		{name: "refreshed and skipped", succeeded: 2, skip: 1, wantText: "Refreshed 2 configs, 1 skipped"},
		{name: "all three", succeeded: 2, failed: 1, skip: 1, wantText: "Refreshed 2 configs, 1 failed, 1 skipped", wantErr: true},
		{name: "refreshed and failed", succeeded: 2, failed: 1, wantText: "Refreshed 2 configs, 1 failed", wantErr: true},
		{name: "failed and skipped", failed: 1, skip: 2, wantText: "1 configs failed to refresh, 2 skipped", wantErr: true},
		{name: "only failed", failed: 2, wantText: "2 configs failed to refresh", wantErr: true},
		{name: "nothing to report", wantText: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.settings.language = english

			got, isErr := a.formatBatchRefreshSummary(tc.succeeded, tc.failed, tc.skip)

			if got != tc.wantText {
				t.Fatalf("summary = %q, want %q", got, tc.wantText)
			}
			if isErr != tc.wantErr {
				t.Fatalf("isErr = %v, want %v", isErr, tc.wantErr)
			}
			if hasHan(got) {
				t.Fatalf("summary %q still contains zh-Hans text in %s", got, english)
			}
		})
	}
}

// TestRound70BatchRefreshSummaryStaysTraditionalChinese checks a non-English locale
// reaches its own dictionary rather than the en fallback or the zh-Hans source.
func TestRound70BatchRefreshSummaryStaysTraditionalChinese(t *testing.T) {
	a := newApp()
	a.settings.language = "繁體中文"

	got, isErr := a.formatBatchRefreshSummary(2, 0, 1)
	if isErr {
		t.Fatalf("a skipped-only batch must not report an error")
	}
	want := i18n.T(a.settings.language, "已刷新 %d 个配置，%d 个跳过")
	if got == want {
		// Tf-style formatting: translate then format.
		want = strings.Replace(want, "%d", "2", 1)
		want = strings.Replace(want, "%d", "1", 1)
	}
	if got == a.locText("已刷新 %d 个配置，%d 个跳过") {
		t.Fatalf("summary = %q, want the zh-Hant translation", got)
	}
	if got != "已重新整理 2 個設定檔，1 個略過" {
		t.Fatalf("summary = %q, want the zh-Hant translation", got)
	}
}

// TestRound70RefreshBusyMessagesAreLocalized covers the toolbar busy labels, which
// used to be composed from hardcoded zh-Hans fragments (BUG-176).
func TestRound70RefreshBusyMessagesAreLocalized(t *testing.T) {
	a := newApp()
	a.settings.language = "English"

	cfg := &model.Config{
		ID:       "cfg-local",
		Title:    "Local Playlist",
		Type:     model.ConfigTypeLocal,
		Channels: round70ProbeChannels(),
		Selected: true,
	}
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID
	a.invalidateAllFn = func() {}

	// refreshConfigAsync only runs for upstream configs, so exercise the busy label
	// composition the same way the batch path does.
	a.setRefreshBusyMessage(a.locText("刷新中") + " · " + cfg.DisplayTitle())
	if hasHan(a.busyMessage) {
		t.Fatalf("refresh busy label %q still contains zh-Hans text", a.busyMessage)
	}
	if !strings.Contains(a.busyMessage, "Local Playlist") {
		t.Fatalf("refresh busy label %q lost the config title", a.busyMessage)
	}

	for _, key := range []string{"正在刷新 %d 个配置...", "正在自动刷新 %d 个配置..."} {
		if msg := i18n.Tf(a.settings.language, key, 3); hasHan(msg) {
			t.Fatalf("batch busy label for %q = %q, want English", key, msg)
		}
	}
}

// TestRound70FilePickerStringsAreLocalized covers the dialog titles, filter names and
// error prefixes of the import and local-video pickers (BUG-176). They are checked
// through the dictionary because the dialogs themselves need a live window.
func TestRound70FilePickerStringsAreLocalized(t *testing.T) {
	a := newApp()
	a.settings.language = "English"

	for _, key := range []string{
		"选择直播源文件",
		"直播源列表",
		"选择本地视频文件",
		"视频文件",
		"打开文件对话框失败：",
		"保存失败：",
		"刷新中",
	} {
		if msg := a.locText(key); hasHan(msg) {
			t.Fatalf("%q translates to %q, which is still zh-Hans", key, msg)
		}
	}
}

// hasHan reports whether s contains a Han character, which every localized string in
// the non-Chinese dictionaries must have dropped.
func hasHan(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

// round70SeedConfig is a helper for tests that need a stored, refreshable config.
func round70SeedConfig(t *testing.T, st *store.Store, cfg *model.Config) *model.Config {
	t.Helper()
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save config %q: %v", cfg.ID, err)
	}
	return cfg
}
