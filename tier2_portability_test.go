package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/store"
	"binggantv/internal/updater"
)

func TestShareDeepLinkConfigModalDefaultsToNoSecrets(t *testing.T) {
	a := newTestAppWithStore(t)
	cfg := &model.Config{
		ID:        "cfg-share",
		Title:     "分享源",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "http://panel.example.com:8080",
		Username:  "alice",
		Password:  "secret",
	}
	if err := a.store.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	a.reloadFromStore()

	a.openShareConfigDeepLink(a.findConfigByID("cfg-share"))
	if !a.shareLinkOpen || !a.shareLinkSecretCapable {
		t.Fatalf("share sheet not armed: open=%v secretCapable=%v", a.shareLinkOpen, a.shareLinkSecretCapable)
	}
	if a.shareIncludeSecrets {
		t.Fatal("share sheet must default to excluding secrets")
	}
	dl, err := model.ParseDeepLink(a.shareLinkURL)
	if err != nil {
		t.Fatalf("generated link does not parse: %v (%q)", err, a.shareLinkURL)
	}
	if dl.Type != model.ConfigTypeXtream || dl.Username != "" || dl.Password != "" {
		t.Fatalf("default link leaked credentials: %+v", dl)
	}

	tt := newUITester(t, a.view, 1080, 720)
	if !tt.HasText("分享链接") || !tt.HasText("包含账号密码与敏感请求头") || !tt.HasText("复制链接") {
		t.Fatalf("share sheet texts missing: %q", tt.Texts())
	}

	a.shareIncludeSecrets = true
	a.regenerateShareLink()
	dl, err = model.ParseDeepLink(a.shareLinkURL)
	if err != nil {
		t.Fatalf("secret link does not parse: %v", err)
	}
	if dl.Username != "alice" || dl.Password != "secret" {
		t.Fatalf("secret link lost credentials: %+v", dl)
	}

	a.closeShareLinkModal()
	if a.shareLinkOpen || a.shareLinkCfg != nil || a.shareLinkURL != "" || a.shareIncludeSecrets {
		t.Fatalf("share sheet state was not cleared: %+v", a)
	}
}

func lastNoticeTitle(a *app) string {
	if len(a.pendingToasts) == 0 {
		return ""
	}
	return a.pendingToasts[len(a.pendingToasts)-1].Title
}

func TestShareDeepLinkChannelRejectsLocalAndFusionAndClearsState(t *testing.T) {
	a := newTestAppWithStore(t)

	a.openShareChannelDeepLink(model.Channel{
		model.KeyName: "本地文件",
		model.KeyURL:  "file:///tmp/movie.mp4",
	})
	if a.shareLinkOpen || a.shareLinkChannel != nil || a.shareLinkCfg != nil || a.shareLinkErr != "" {
		t.Fatalf("failed share open leaked modal state: open=%v ch=%v err=%q", a.shareLinkOpen, a.shareLinkChannel, a.shareLinkErr)
	}
	if msg := lastNoticeTitle(a); !strings.Contains(msg, "本地文件") {
		t.Fatalf("notice did not explain local-file rejection: %q", msg)
	}

	// Non-Chinese locale must localize the error message without leaking Simplified Chinese.
	a.settings.language = "en"
	a.openShareChannelDeepLink(model.Channel{
		model.KeyName:     "融合频道",
		model.KeyURL:      "https://example.test/live.m3u8",
		model.KeyIsFusion: "1",
	})
	if a.shareLinkOpen || a.shareLinkChannel != nil {
		t.Fatalf("fusion channel left modal state behind: open=%v ch=%v", a.shareLinkOpen, a.shareLinkChannel)
	}
	if msg := lastNoticeTitle(a); !strings.Contains(msg, "Failed to create share link:") || !strings.Contains(msg, "This channel does not support share links") {
		t.Fatalf("English error notice was not localized: %q", msg)
	}
	a.settings.language = "zh-Hans"

	a.openShareChannelDeepLink(model.Channel{
		model.KeyName:       "新闻台",
		model.KeyURL:        "https://example.test/live.m3u8",
		model.KeyHTTPHeader: "X-Auth-Key: abc\nAccept: ok",
	})
	if !a.shareLinkOpen || !a.shareLinkSecretCapable {
		t.Fatalf("valid channel was rejected: open=%v secretCapable=%v", a.shareLinkOpen, a.shareLinkSecretCapable)
	}
	dl, err := model.ParseDeepLink(a.shareLinkURL)
	if err != nil || dl.Action != "play" {
		t.Fatalf("channel link = %q, err=%v", a.shareLinkURL, err)
	}
	if strings.Contains(dl.Headers, "X-Auth-Key") {
		t.Fatalf("credential header leaked by default: %q", dl.Headers)
	}
	if !strings.Contains(dl.Headers, "Accept: ok") {
		t.Fatalf("ordinary header missing: %q", dl.Headers)
	}
}

func TestShareDeepLinkLifecycleAndDeepCopy(t *testing.T) {
	a := newTestAppWithStore(t)
	orig := &model.Config{
		ID:        "cfg-life",
		Title:     "Life",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u",
		URLTvgs:   []string{"https://u:p@epg.example.test/a.xml"},
		Headers:   map[string]string{"X-Auth-Key": "k1", "X-Normal": "v1"},
	}
	a.openShareConfigDeepLink(orig)
	if !a.shareLinkOpen || !a.shareLinkSecretCapable {
		t.Fatalf("expected share sheet open and secret-capable")
	}
	// Mutate original maps/slices; snapshot must be isolated.
	orig.Headers["X-Normal"] = "mutated"
	orig.URLTvgs[0] = "https://mutated.example.test/b.xml"
	if a.shareLinkCfg.Headers["X-Normal"] != "v1" || a.shareLinkCfg.URLTvgs[0] != "https://u:p@epg.example.test/a.xml" {
		t.Fatalf("shareLinkCfg shallow-copied Headers/URLTvgs: %+v", a.shareLinkCfg)
	}

	// Main window close clears sensitive share state.
	a.shareIncludeSecrets = true
	a.regenerateShareLink()
	wm := &windowManager{app: a}
	wm.clearMainWindowTransientState(false, false)
	if a.shareLinkOpen || a.shareIncludeSecrets || a.shareLinkURL != "" || a.shareLinkCfg != nil {
		t.Fatalf("clearMainWindowTransientState leaked share modal state")
	}

	// Deleting the targeted config closes the share modal; deleting another leaves it open.
	a.openShareConfigDeepLink(orig)
	a.closeModalsForDeletedConfig("other-cfg")
	if !a.shareLinkOpen {
		t.Fatal("deleting unrelated config closed share modal")
	}
	a.closeModalsForDeletedConfig("cfg-life")
	if a.shareLinkOpen || a.shareLinkCfg != nil {
		t.Fatal("deleting targeted config left share modal open")
	}

	// Backup restore modal reconciliation closes the share modal.
	a.openShareConfigDeepLink(orig)
	a.reconcileRestoredModalState(store.BackupRestoreMerge, store.BackupSelection{Favorites: true}, "")
	if a.shareLinkOpen || a.shareLinkCfg != nil {
		t.Fatal("reconcileRestoredModalState left share modal open")
	}
}

func TestShareLinkProviderEPGAndHeadersRoundTrip(t *testing.T) {
	for _, typ := range []model.ConfigType{model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker} {
		t.Run(string(typ), func(t *testing.T) {
			a := newTestAppWithStore(t)
			cfg := &model.Config{
				Title: "Test provider", Type: typ, RemoteURL: "https://example.test/portal",
				EPGURL: "https://epg.example.test/guide.xml?token=demo",
			}
			if !a.configShareSecretCapable(cfg) {
				t.Fatal("secret EPG should enable credential opt-in")
			}
			cfg.URLTvgs, cfg.EPGURL = []string{cfg.EPGURL}, ""
			if !a.configShareSecretCapable(cfg) {
				t.Fatal("secret EPG from URLTvgs should enable credential opt-in")
			}
			cfg.URLTvgs = nil
			cfg.EPGURL = "https://epg.example.test/guide.xml"
			cfg.Headers = map[string]string{"Authorization": "Bearer demo", "Accept": "application/json", "User-Agent": "TV + App"}
			cfg.AutoRefresh, cfg.RefreshInterval, cfg.NoPreview, cfg.HideDelay = true, 90, true, true
			a.openShareConfigDeepLink(cfg)
			if !a.shareLinkOpen || !a.shareLinkSecretCapable || a.shareIncludeSecrets {
				t.Fatal("sensitive header should enable credential opt-in without selecting it")
			}

			raw := a.shareLinkURL
			a.closeShareLinkModal()
			a.handleDeepLink(raw)
			if a.formTitle != cfg.Title || a.formEPGURL != cfg.EPGURL || a.formUA != "TV + App" || a.formHeaders != "Accept: application/json" {
				t.Fatalf("unexpected imported form fields: title=%q epg=%q ua=%q headers=%q", a.formTitle, a.formEPGURL, a.formUA, a.formHeaders)
			}
			if !a.formAutoRefresh || a.formRefreshMins != 90 || !a.formNoPreview || !a.formHideDelay {
				t.Fatal("refresh or display settings were lost in the share round trip")
			}
		})
	}
}

func TestFormatShareDeepLinkResolvesNamedProxy(t *testing.T) {
	a := newTestAppWithStore(t)
	a.userProxies = []model.UserProxy{{
		ID: "proxy-1", Type: "HTTP", Host: "proxy.example.com", Port: "8080",
		Username: "puser", Password: "ppass",
	}}
	a.openShareConfigDeepLink(&model.Config{
		ID: "cfg-proxy-share", Title: "代理源", Type: model.ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u", ProxyID: "proxy-1",
	})
	if !a.shareLinkOpen {
		t.Fatalf("share sheet not armed: %q", a.shareLinkErr)
	}
	if !a.shareLinkSecretCapable {
		t.Fatal("proxy credentials should mark the link secret-capable")
	}
	rawURL, _ := urlQueryValue(a.shareLinkURL, "proxy")
	if rawURL != "http://proxy.example.com:8080" {
		t.Fatalf("proxy = %q, want userinfo stripped", rawURL)
	}
	a.shareIncludeSecrets = true
	a.regenerateShareLink()
	rawURL, _ = urlQueryValue(a.shareLinkURL, "proxy")
	if rawURL != "http://puser:ppass@proxy.example.com:8080" {
		t.Fatalf("proxy = %q, want userinfo kept", rawURL)
	}
}

func urlQueryValue(raw, key string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	v := u.Query().Get(key)
	return v, v != ""
}

func TestSelectiveBackupRootScopeExportAndRestore(t *testing.T) {
	srcStore := openMemoryStore(t)
	src := newAppWithStore(srcStore)
	if err := srcStore.SaveConfig(&model.Config{
		ID: "cfg-src", Title: "Src Config", Type: model.ConfigTypeRemote,
		RemoteURL: "https://src.example.test/list.m3u",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcStore.ToggleFavorite(model.Channel{
		model.KeyName: "Src Favorite", model.KeyURL: "https://src.example.test/fav.m3u8",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcStore.UpsertBrowserBookmark(model.BrowserBookmark{
		RecordID: "bm-src", Title: "Src Bookmark", URL: "https://src.example.test/",
		ModifiedAt: time.Unix(1700000000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	if err := srcStore.SetSetting("theme", "dark"); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "favorites-only.json")
	if err := src.exportBackupToPathWithSelection(path, store.BackupSelection{Favorites: true}); err != nil {
		t.Fatalf("export favorites: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Configs   []json.RawMessage `json:"configs"`
		Favorites []json.RawMessage `json:"favorites"`
		Bookmarks []json.RawMessage `json:"browserBookmarks"`
		Settings  map[string]string `json:"settings"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode export: %v", err)
	}
	if len(payload.Configs) != 0 || len(payload.Bookmarks) != 0 || len(payload.Settings) != 0 {
		t.Fatalf("favorites-only export leaked sections: configs=%d bookmarks=%d settings=%v",
			len(payload.Configs), len(payload.Bookmarks), payload.Settings)
	}
	if len(payload.Favorites) != 1 {
		t.Fatalf("favorites = %d, want 1", len(payload.Favorites))
	}

	dstStore := openMemoryStore(t)
	dst := newAppWithStore(dstStore)
	if err := dstStore.SaveConfig(&model.Config{
		ID: "cfg-dst", Title: "Dst Config", Type: model.ConfigTypeRemote,
		RemoteURL: "https://dst.example.test/list.m3u",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := dstStore.ToggleFavorite(model.Channel{
		model.KeyName: "Dst Favorite", model.KeyURL: "https://dst.example.test/fav.m3u8",
	}); err != nil {
		t.Fatal(err)
	}
	if err := dstStore.SetSetting("theme", "light"); err != nil {
		t.Fatal(err)
	}
	dst.reloadFromStore()
	dst.activeConfigID = "cfg-dst"
	dst.player.sessionActive = true
	dst.player.configID = "cfg-dst"
	dst.player.channel = model.Channel{model.KeyName: "Live", model.KeyURL: "https://dst.example.test/live.m3u8"}

	// InspectBackupSummary pre-selects only non-empty sections in the scope modal.
	counts, err := store.InspectBackupSummary(raw)
	if err != nil {
		t.Fatalf("InspectBackupSummary: %v", err)
	}
	dst.openBackupRestoreScope(path, store.BackupRestoreReplace, counts)
	if !dst.backupScopeOpen || !dst.backupScopeSel.Favorites || dst.backupScopeSel.Configs || dst.backupScopeSel.Settings {
		t.Fatalf("openBackupRestoreScope did not pre-filter to non-empty sections: %+v", dst.backupScopeSel)
	}
	tt := newUITester(t, dst.settingsWindowView, 1000, 900)
	if !tt.HasText("备份范围") || !tt.HasText("命名代理") || !tt.HasText("音画同步校准") || !tt.HasText("1 项") {
		t.Fatalf("selective restore scope modal missing 8-section labels/counts: %q", tt.Texts())
	}
	// Sidebar shortcut must be suppressed while backupScopeOpen is true.
	prevCollapsed := dst.collapsed
	tt.Key(ui.Cmd, ui.KeyBackslash)
	if dst.collapsed != prevCollapsed {
		t.Fatal("toggleSidebar shortcut fired while backupScopeOpen was open")
	}
	dst.closeBackupScopeModal()

	if err := dst.importBackupFromPathWithSelection(path, store.BackupRestoreReplace, store.BackupSelection{Favorites: true}); err != nil {
		t.Fatalf("import favorites: %v", err)
	}
	if cfgs, _ := dstStore.ListConfigs(); len(cfgs) != 1 || cfgs[0].ID != "cfg-dst" {
		t.Fatalf("configs changed by favorites-only restore: %+v", cfgs)
	}
	if favs, _ := dstStore.ListFavorites(); len(favs) != 1 || favs[0].Channel.Name() != "Src Favorite" {
		t.Fatalf("favorites = %+v, want Src Favorite", favs)
	}
	if settings, _ := dstStore.ListSettings(); settings["theme"] != "light" {
		t.Fatalf("settings changed by favorites-only restore: %+v", settings)
	}
	// Narrow-scope Replace must NOT tear down activeConfigID or active player.
	if dst.activeConfigID != "cfg-dst" {
		t.Fatalf("favorites-only Replace cleared activeConfigID: %q", dst.activeConfigID)
	}
	if !dst.player.sessionActive || dst.player.configID != "cfg-dst" {
		t.Fatalf("favorites-only Replace tore down live player session")
	}
	if msg := lastNoticeTitle(dst); !strings.Contains(msg, "收藏 1") || strings.Contains(msg, "0 个配置") {
		t.Fatalf("scoped restore notice = %q, want scoped section summary", msg)
	}
}

// waitForUpdateCheck drains queued UI work until the in-flight update check
// publishes its result. The Settings frame can enqueue unrelated callbacks (for
// example the async ffmpeg probe), so a single receive is not enough.
func waitForUpdateCheck(t *testing.T, a *app, jobs <-chan func()) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for a.updateCheckBusy {
		select {
		case fn := <-jobs:
			fn()
		case <-deadline:
			t.Fatal("update check did not finish")
		}
	}
}

func TestUpdaterAboutFetchesAndRendersRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"tag_name": "V0.2.0",
			"name": "Cookie TV v0.2.0",
			"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/V0.2.0",
			"body": "New in this release",
			"draft": false,
			"prerelease": false,
			"published_at": "2026-12-01T10:00:00Z"
		}`))
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.settingsCategoryID = "about"
	a.updateCheckEndpoint = srv.URL
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

	a.startUpdateCheck()
	gen := a.updateCheckGen
	a.startUpdateCheck()
	if a.updateCheckGen != gen {
		t.Fatal("overlapping update check was started")
	}
	waitForUpdateCheck(t, a, jobs)
	if a.updateCheckBusy || a.updateCheckErr != "" || a.updateCheckResult == nil {
		t.Fatalf("check state: busy=%v err=%q result=%+v", a.updateCheckBusy, a.updateCheckErr, a.updateCheckResult)
	}
	if !a.updateCheckResult.HasUpdate || a.updateCheckResult.Release.Version != "V0.2.0" {
		t.Fatalf("result = %+v", a.updateCheckResult)
	}

	// Uppercase V-prefix must render as v0.2.0, not vV0.2.0 (P3 #15).
	tt := newUITester(t, a.settingsWindowView, 1000, 1100)
	if !tt.HasText("发现新版本 v0.2.0（当前 v"+desktopAppVersion+"）") ||
		!tt.HasText("前往下载") || !tt.HasText("更新说明") || !tt.HasText("New in this release") ||
		!tt.HasText("启动时自动检查更新") {
		t.Fatalf("About update card texts missing: %q", tt.Texts())
	}

	// Cooldown blocks immediate manual re-check after success, but cancel clears it (P2 #10).
	genAfterSuccess := a.updateCheckGen
	a.startUpdateCheck()
	if a.updateCheckGen != genAfterSuccess {
		t.Fatal("manual cooldown did not throttle immediate re-check after success")
	}
	a.cancelUpdateCheck()
	a.startUpdateCheck()
	if a.updateCheckGen == genAfterSuccess {
		t.Fatal("cancelUpdateCheck did not clear manual cooldown")
	}
	waitForUpdateCheck(t, a, jobs)

	a.updateCheckResult = &updater.Result{Current: "0.1.4"}
	// A result change reaches the retained Settings window through its settings
	// projection, exactly as the completion dispatched by startUpdateCheck does.
	a.publishUI(changeSettings)
	tt.Frame()
	if !tt.HasText("已是最新版本（v0.1.4）") {
		t.Fatalf("up-to-date text missing: %q", tt.Texts())
	}
}

func TestUpdaterRetryAfterErrorAndStartupThrottle(t *testing.T) {
	failOnce := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failOnce {
			failOnce = false
			_, _ = w.Write([]byte(`{"tag_name":"v0.2.0","html_url":"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0","draft":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"tag_name":"v0.2.0","html_url":"https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0"}`))
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.settings.language = "en"
	a.settings.checkUpdatesOnLaunch = true
	a.updateCheckEndpoint = srv.URL
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

	rev := a.store.SettingsVersion()

	// First check returns ErrNoStableRelease (localized in English) and clears cooldown.
	a.startUpdateCheck()
	waitForUpdateCheck(t, a, jobs)
	if a.updateCheckErr != "No stable release available" {
		t.Fatalf("updateCheckErr = %q, want localized English string", a.updateCheckErr)
	}

	// Immediate retry must succeed (not silently ignored by cooldown).
	genBeforeRetry := a.updateCheckGen
	a.startUpdateCheck()
	if a.updateCheckGen == genBeforeRetry {
		t.Fatal("retry after error was silently blocked by cooldown")
	}
	waitForUpdateCheck(t, a, jobs)
	if a.updateCheckErr != "" || a.updateCheckResult == nil || !a.updateCheckResult.HasUpdate {
		t.Fatalf("retry result unexpected: err=%q res=%+v", a.updateCheckErr, a.updateCheckResult)
	}

	gen := a.updateCheckGen
	a.startUpdateCheck()
	if a.updateCheckGen != gen || len(a.scopedNotices) != 1 {
		t.Fatal("manual update cooldown did not produce feedback")
	}
	if n := a.scopedNotices[0]; n.scope != winScopeSettings || n.toast.Type != "info" ||
		n.toast.Title != "Too many update checks. Try again later." {
		t.Fatalf("incorrect update cooldown feedback: %+v", n)
	}

	if got := a.store.SettingsVersion(); got != rev {
		t.Fatalf("update checks advanced the UI settings revision: %d -> %d", rev, got)
	}
	// last_update_check_v1 must have been persisted and NOT exported in user backups.
	tsRaw, ok, err := a.store.GetSetting(lastUpdateCheckSettingKey)
	if err != nil || !ok || strings.TrimSpace(tsRaw) == "" {
		t.Fatalf("last_update_check_v1 was not persisted: %q (ok=%v err=%v)", tsRaw, ok, err)
	}
	exported, err := a.store.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	if strings.Contains(string(exported), lastUpdateCheckSettingKey) {
		t.Fatal("device-local last_update_check_v1 leaked into backup export")
	}

	// Startup check within 24h must be throttled; after 25h it must run.
	now := time.Now()
	if a.maybeStartStartupUpdateCheck(now) {
		t.Fatal("startup check was not throttled within 24h")
	}
	if !a.maybeStartStartupUpdateCheck(now.Add(25 * time.Hour)) {
		t.Fatal("startup check did not run after 24h elapsed")
	}
	waitForUpdateCheck(t, a, jobs)
}

func TestShareDeepLinkXtreamRoutesRequireOptIn(t *testing.T) {
	a := newTestAppWithStore(t)
	for _, route := range []string{"live", "movie", "series"} {
		t.Run(route, func(t *testing.T) {
			endpoint := "https://example.test/panel/" + route + "/viewer/path-secret/42.ts?token=query-secret"
			ch := model.Channel{model.KeyName: route, model.KeyURL: endpoint,
				model.KeyHTTPUserAgent: "fixture [A-Z]", model.KeyHTTPUserAgentLiteral: "1"}
			a.openShareChannelDeepLink(ch)
			if !a.shareLinkOpen || !a.shareLinkSecretCapable || a.shareIncludeSecrets {
				t.Fatal("share modal did not expose an unchecked credential opt-in")
			}
			dl, err := model.ParseDeepLink(a.shareLinkURL)
			if err != nil || strings.Contains(dl.URL, "secret") || !dl.UserAgentLiteral {
				t.Fatalf("default link = %+v, %v", dl, err)
			}
			a.shareIncludeSecrets = true
			a.regenerateShareLink()
			dl, err = model.ParseDeepLink(a.shareLinkURL)
			if err != nil || dl.URL != endpoint {
				t.Fatalf("opt-in link = %+v, %v", dl, err)
			}
			a.disableVideoOpen = true
			a.handleDeepLink(a.shareLinkURL)
			if a.shareLinkOpen || a.shareIncludeSecrets || a.shareLinkURL != "" {
				t.Fatal("incoming playback link kept the opted-in share modal open")
			}
			if a.player.channel[model.KeyHTTPUserAgentLiteral] != "1" {
				t.Fatal("playback deep link lost literal UA")
			}
		})
	}
	cfg := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: "https://example.test/list?token=fixture-token"}
	if !a.configShareSecretCapable(cfg) {
		t.Fatal("remote query credential did not enable the opt-in")
	}
}

func TestConfigSwitchAndSelectedRestoreResetOnlyAffectedFilters(t *testing.T) {
	a := newTestAppWithStore(t)
	cfg := &model.Config{ID: "filters", Title: "Live", Type: model.ConfigTypeBlank, Selected: true}
	if err := a.store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.ToggleFavorite(model.Channel{
		model.KeyName: "News", model.KeyGroupTitle: "News", model.KeyURL: "https://example.test/news.m3u8",
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.store.SelectConfig(cfg.ID); err != nil {
		t.Fatal(err)
	}
	a.reloadFromStore()
	ex := a.pagesExtra()
	seed := func() {
		ex.homeSortMode, ex.homeFilterMask = homeSortName, homeFilterReachable
		a.favGroupFilter = "News"
	}
	a.setActiveConfigID("prior")
	seed()
	a.adoptActiveConfig(cfg.ID)
	if ex.hasHomeSortOrFilter() || a.favGroupFilter != "News" {
		t.Fatal("config switch did not reset just Home sort and filters")
	}
	path := filepath.Join(t.TempDir(), "filters.json")
	if err := a.exportBackupToPath(path); err != nil {
		t.Fatal(err)
	}
	for _, sel := range []store.BackupSelection{{Settings: true}, {Configs: true}, {Favorites: true}, {Configs: true, Favorites: true}} {
		seed()
		if err := a.importBackupFromPathWithSelection(path, store.BackupRestoreReplace, sel); err != nil {
			t.Fatal(err)
		}
		if a.activeConfigID != cfg.ID || ex.hasHomeSortOrFilter() == sel.Configs ||
			(a.favGroupFilter == "") != sel.Favorites {
			t.Fatalf("selection %+v restored config %q, home filter %t, favorite group %q",
				sel, a.activeConfigID, ex.hasHomeSortOrFilter(), a.favGroupFilter)
		}
	}
}

func TestShareDeepLinkRefererControlsCredentialOptIn(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := &model.Config{Type: model.ConfigTypeRemote, RemoteURL: "https://example.test/list.m3u"}
	ch := model.Channel{model.KeyURL: "https://example.test/channel.m3u8"}
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"https://ref.example.test/page?view=tv", false},
		{"https://ref.example.test/page?%6dac=fixture", true},
	} {
		cfg.Headers = map[string]string{"rEfErEr": tc.ref}
		ch[model.KeyHTTPReferrer] = tc.ref
		if got := a.configShareSecretCapable(cfg); got != tc.want {
			t.Errorf("config should offer credentials=%t for %q, got %t", tc.want, tc.ref, got)
		}
		if got := a.channelShareSecretCapable(ch); got != tc.want {
			t.Errorf("channel should offer credentials=%t for %q, got %t", tc.want, tc.ref, got)
		}
	}
}

func TestInlineUpdaterErrorScrubsCredentials(t *testing.T) {
	err := errors.New("failed at https://panel.example.test/live/demo-user/demo-pass/9?mac=fixture-mac")
	if got := updaterErrorText("en", err); strings.Contains(got, "demo-user") ||
		strings.Contains(got, "demo-pass") || strings.Contains(got, "fixture-mac") {
		t.Fatalf("inline updater error displayed credentials: %q", got)
	}
}

func TestUpdaterRateLimitErrorText(t *testing.T) {
	err := errors.Join(errors.New("HTTP 429"), updater.ErrRateLimited)
	if got := updaterErrorText("en", err); got != "Too many update checks. Try again later." {
		t.Fatalf("rate limit message = %q", got)
	}
}

func TestShareLinkSecretsErrorLeavesSwitchAndCopyRecovers(t *testing.T) {
	a := &app{settings: defaultUISettings()}
	a.settings.language = "zh-Hans"
	a.openShareConfigDeepLink(&model.Config{
		Type: model.ConfigTypeXtream, RemoteURL: "https://example.test",
		Username: "user\nname",
	})
	tt := newUITester(t, a.renderShareLinkModal, 720, 560)
	const secrets = "包含账号密码与敏感请求头"
	if err := tt.Click(secrets); err != nil {
		t.Fatal(err)
	}
	if a.shareLinkErr == "" || a.shareLinkURL != "" || !tt.HasText(secrets) || !tt.HasText("复制链接") {
		t.Fatalf("share controls disappeared after opt-in failed: %v", tt.Texts())
	}
	tt.SetClipboard("existing")
	if copyRect, ok := tt.Find("复制链接"); ok {
		tt.ClickAt(ui.Point{X: copyRect.X + copyRect.W/2, Y: copyRect.Y + copyRect.H/2})
	}
	if tt.Clipboard() != "existing" || len(a.pendingToasts) != 0 {
		t.Fatal("copy ran while link generation was failing")
	}
	if err := tt.Click(secrets); err != nil {
		t.Fatal(err)
	}
	if a.shareLinkErr != "" || a.shareLinkURL == "" {
		t.Fatal("turning off secrets did not regenerate the link")
	}
	tt.FailClipboard(errors.New("clipboard busy"))
	if err := tt.Click("复制链接"); err != nil {
		t.Fatal(err)
	}
	if tt.Clipboard() != "existing" || len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "error" ||
		lastNoticeTitle(a) != "无法写入剪贴板" {
		t.Fatalf("failed clipboard write produced %v", a.pendingToasts)
	}
	tt.FailClipboard(nil)
	if err := tt.Click("复制链接"); err != nil {
		t.Fatal(err)
	}
	if tt.Clipboard() != a.shareLinkURL || lastNoticeTitle(a) != "已复制分享链接" {
		t.Fatal("successful clipboard write did not copy and confirm")
	}
}

func TestUpdaterErrorsUseLocalizedCategories(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "Connection Timed Out"},
		{errors.Join(updater.ErrTransport, errors.New("raw transport detail")), "Could not connect to the server"},
		{&updater.HTTPStatusError{StatusCode: 502}, "The server returned HTTP 502"},
		{errors.Join(updater.ErrInvalidRelease, errors.New("invalid JSON syntax")), "Invalid release metadata"},
	} {
		if got := updaterErrorText("en", tc.err); got != tc.want {
			t.Errorf("updater error message = %q, want %q", got, tc.want)
		}
	}
}
