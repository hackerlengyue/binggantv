package main

import (
	"encoding/json"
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

	tt := ui.NewTester(a.view, 1080, 720)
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

func TestShareDeepLinkChannelRejectsLocalAndFusion(t *testing.T) {
	a := newTestAppWithStore(t)

	a.openShareChannelDeepLink(model.Channel{
		model.KeyName: "本地文件",
		model.KeyURL:  "file:///tmp/movie.mp4",
	})
	if a.shareLinkOpen || !strings.Contains(a.shareLinkErr, "本地文件") {
		t.Fatalf("local channel was not rejected: open=%v err=%q", a.shareLinkOpen, a.shareLinkErr)
	}

	a.openShareChannelDeepLink(model.Channel{
		model.KeyName:     "融合频道",
		model.KeyURL:      "https://example.test/live.m3u8",
		model.KeyIsFusion: "1",
	})
	if a.shareLinkOpen || a.shareLinkErr == "" {
		t.Fatalf("fusion channel was not rejected: open=%v err=%q", a.shareLinkOpen, a.shareLinkErr)
	}

	a.openShareChannelDeepLink(model.Channel{
		model.KeyName:       "新闻台",
		model.KeyURL:        "https://example.test/live.m3u8",
		model.KeyHTTPHeader: "X-Token: abc\nX-Normal: ok",
	})
	if !a.shareLinkOpen || !a.shareLinkSecretCapable {
		t.Fatalf("valid channel was rejected: open=%v err=%q", a.shareLinkOpen, a.shareLinkErr)
	}
	dl, err := model.ParseDeepLink(a.shareLinkURL)
	if err != nil || dl.Action != "play" {
		t.Fatalf("channel link = %q, err=%v", a.shareLinkURL, err)
	}
	if strings.Contains(dl.Headers, "Token") {
		t.Fatalf("credential header leaked by default: %q", dl.Headers)
	}
	if !strings.Contains(dl.Headers, "X-Normal: ok") {
		t.Fatalf("ordinary header missing: %q", dl.Headers)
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
	if err := src.exportBackupToPathWithScope(path, store.BackupScope{Favorites: true}); err != nil {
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

	if err := dst.importBackupFromPathWithScope(path, store.BackupRestoreReplace, store.BackupScope{Favorites: true}); err != nil {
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
}

func TestUpdaterAboutFetchesAndRendersRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"tag_name": "v0.2.0",
			"name": "Cookie TV v0.2.0",
			"html_url": "https://github.com/hackerlengyue/binggantv/releases/tag/v0.2.0",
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
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("update check did not publish its result")
	}
	if a.updateCheckBusy || a.updateCheckErr != "" || a.updateCheckResult == nil {
		t.Fatalf("check state: busy=%v err=%q result=%+v", a.updateCheckBusy, a.updateCheckErr, a.updateCheckResult)
	}
	if !a.updateCheckResult.HasUpdate || a.updateCheckResult.Release.Version != "v0.2.0" {
		t.Fatalf("result = %+v", a.updateCheckResult)
	}

	tt := ui.NewTester(a.settingsWindowView, 1000, 1100)
	if !tt.HasText("发现新版本 v0.2.0（当前 v0.1.4）") ||
		!tt.HasText("前往下载") || !tt.HasText("更新说明") || !tt.HasText("New in this release") {
		t.Fatalf("About update card texts missing: %q", tt.Texts())
	}

	a.updateCheckResult = &updater.Result{Current: "0.1.4"}
	tt.Frame()
	if !tt.HasText("已是最新版本（v0.1.4）") {
		t.Fatalf("up-to-date text missing: %q", tt.Texts())
	}
}
