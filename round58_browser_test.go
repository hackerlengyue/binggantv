package main

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/browser"
	"kankan/internal/model"
	"kankan/internal/store"
)

// round58BrowserApp returns a headless app with an in-memory store and a clean browser state.
func round58BrowserApp(t *testing.T) (*app, *store.Store) {
	t.Helper()
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	a.settings.language = "简体中文"
	t.Cleanup(func() { a.closeBrowserRuntime() })
	return a, db
}

// TestRound58BrowserTabsNavigationAndLimits covers tab creation/limit/switch/close and the
// address-bar normalization rules.
func TestRound58BrowserTabsNavigationAndLimits(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	if len(st.tabs) != 1 || st.activeTab() == nil {
		t.Fatalf("fresh browser state must hold one start tab, tabs=%d", len(st.tabs))
	}

	// Fill every tab slot, then reject the ninth cleanly.
	for i := 1; i < browser.MaxTabs; i++ {
		if tab := a.browserNewTab(st); tab == nil {
			t.Fatalf("new tab %d rejected below the limit", i)
		}
	}
	if len(st.tabs) != browser.MaxTabs {
		t.Fatalf("tabs = %d, want %d", len(st.tabs), browser.MaxTabs)
	}
	if got := a.browserNewTab(st); got != nil {
		t.Fatal("ninth tab must be rejected")
	}
	if msg, isErr := st.status(); !isErr || !strings.Contains(msg, fmt.Sprintf("%d", browser.MaxTabs)) {
		t.Fatalf("limit status = %q (error=%v), want the tab limit", msg, isErr)
	}
	if len(st.tabs) != browser.MaxTabs {
		t.Fatalf("rejected tab changed the tab count: %d", len(st.tabs))
	}

	// Switching and closing keep a valid active tab.
	target := st.tabs[2]
	a.browserActivateTab(st, target.id)
	if st.activeTabID != target.id {
		t.Fatalf("active tab = %q, want %q", st.activeTabID, target.id)
	}
	a.browserCloseTab(st, target.id)
	if len(st.tabs) != browser.MaxTabs-1 {
		t.Fatalf("tabs after close = %d, want %d", len(st.tabs), browser.MaxTabs-1)
	}
	if st.activeTab() == nil {
		t.Fatal("closing the active tab must select a neighbour")
	}

	tab := st.activeTab()

	// A bare host becomes https.
	tab.addressInput = "bilibili.com"
	a.browserSubmitAddress(st, tab)
	if tab.url != "https://bilibili.com" || tab.addressInput != "https://bilibili.com" {
		t.Fatalf("address bilibili.com -> url %q input %q", tab.url, tab.addressInput)
	}
	if msg, _ := st.status(); msg != "" {
		t.Fatalf("successful navigation left status %q", msg)
	}

	// Dangerous schemes are rejected and never replace the page.
	tab.addressInput = "javascript:alert(1)"
	a.browserSubmitAddress(st, tab)
	if tab.url != "https://bilibili.com" {
		t.Fatalf("javascript: navigated the tab to %q", tab.url)
	}
	if msg, isErr := st.status(); !isErr || !strings.Contains(msg, "javascript") {
		t.Fatalf("javascript: status = %q (error=%v), want a rejection message", msg, isErr)
	}

	// Empty input is a validation error, not a load.
	tab.addressInput = "   "
	a.browserSubmitAddress(st, tab)
	if msg, isErr := st.status(); !isErr || !strings.Contains(msg, "请输入") {
		t.Fatalf("empty address status = %q (error=%v)", msg, isErr)
	}
	if tab.url != "https://bilibili.com" {
		t.Fatalf("empty address changed the URL to %q", tab.url)
	}

	// Words become a search.
	tab.addressInput = "复仇者联盟"
	a.browserSubmitAddress(st, tab)
	if !strings.HasPrefix(tab.url, "https://www.bing.com/search?q=") {
		t.Fatalf("search phrase -> %q, want a Bing search URL", tab.url)
	}

	// Home clears the page.
	a.browserNavigateHome(st, tab)
	if tab.url != "" || tab.addressInput != "" || tab.title != "" {
		t.Fatalf("home did not clear the tab: %#v", *tab)
	}

	// Presets navigate exactly.
	preset := browser.DefaultPresets()[1]
	a.browserLoadURL(st, tab, preset.URL)
	if tab.url != preset.URL {
		t.Fatalf("preset navigation -> %q, want %q", tab.url, preset.URL)
	}

	// Closing every tab leaves one fresh start tab.
	for len(st.tabs) > 1 {
		a.browserCloseTab(st, st.tabs[0].id)
	}
	a.browserCloseTab(st, st.tabs[0].id)
	if len(st.tabs) != 1 || st.activeTab() == nil || st.activeTab().url != "" {
		t.Fatalf("closing all tabs must leave one start tab, tabs=%d", len(st.tabs))
	}
}

// TestRound58BrowserRuntimeLifecycle covers attach/cleanup without a native window.
func TestRound58BrowserRuntimeLifecycle(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	if _, ok := browserStates.Load(a); !ok {
		t.Fatal("browserState must register the window state")
	}
	a.attachBrowserWindow(nil)
	if st.hostWindow() != nil {
		t.Fatal("a headless attach must not store a host window")
	}
	if !st.bookmarksLoaded {
		t.Fatal("attach must load the bookmark list")
	}
	a.cleanupBrowserState()
	if _, ok := browserStates.Load(a); ok {
		t.Fatal("cleanupBrowserState must drop the window state")
	}
	fresh := a.browserState()
	if fresh == st {
		t.Fatal("reopening must create a fresh browser state")
	}
	if len(fresh.tabs) != 1 || fresh.activeTab() == nil {
		t.Fatalf("fresh state tabs = %d, want one start tab", len(fresh.tabs))
	}
}

// TestRound58BrowserBookmarkStarDrawerAndLimit covers the star toggle, the drawer delete action
// and the 100-entry limit.
func TestRound58BrowserBookmarkStarDrawerAndLimit(t *testing.T) {
	a, db := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	a.browserLoadURL(st, tab, "https://www.bilibili.com/video/BV1xx411c7mD")

	if a.browserIsBookmarked(st, tab.url) {
		t.Fatal("a fresh page must not be bookmarked")
	}
	a.browserToggleBookmark(st, tab)
	if !a.browserIsBookmarked(st, tab.url) {
		t.Fatal("star toggle did not bookmark the page")
	}
	list, err := db.ListBrowserBookmarks()
	if err != nil || len(list) != 1 {
		t.Fatalf("bookmarks = %v (err=%v), want one", list, err)
	}
	if list[0].Title != "www.bilibili.com" || list[0].URL != tab.url {
		t.Fatalf("stored bookmark = %#v", list[0])
	}
	if msg, _ := st.status(); !strings.Contains(msg, "已保存") {
		t.Fatalf("bookmark status = %q, want a saved notice", msg)
	}

	a.browserToggleBookmark(st, tab)
	if a.browserIsBookmarked(st, tab.url) {
		t.Fatal("second star toggle did not remove the bookmark")
	}
	if list, _ = db.ListBrowserBookmarks(); len(list) != 0 {
		t.Fatalf("bookmarks after unstar = %d, want 0", len(list))
	}

	// The drawer deletes by record id.
	a.browserToggleBookmark(st, tab)
	st.showBookmarks = true
	tt := ui.NewTester(a.browserWindowView, 1200, 820)
	tt.Frame()
	if !tt.HasText("已收藏 1 / 100") {
		t.Fatalf("bookmark drawer count missing, texts=%q", tt.Texts())
	}
	if err := tt.Click("删除书签"); err != nil {
		t.Fatalf("click drawer delete: %v", err)
	}
	tt.Frame()
	if list, _ = db.ListBrowserBookmarks(); len(list) != 0 {
		t.Fatalf("drawer delete left %d bookmarks", len(list))
	}
	if !tt.HasText("暂无书签") {
		t.Fatalf("empty drawer state missing, texts=%q", tt.Texts())
	}

	// The star action is wired in the toolbar.
	st.showBookmarks = false
	tab2 := a.browserNewTab(st)
	a.browserLoadURL(st, tab2, "https://star.example/page")
	tt.Frame()
	if err := tt.Click("添加书签"); err != nil {
		t.Fatalf("click star: %v", err)
	}
	tt.Frame()
	if !a.browserIsBookmarked(st, tab2.url) {
		t.Fatal("toolbar star did not bookmark the page")
	}
	if err := tt.Click("取消收藏"); err != nil {
		t.Fatalf("click unstar: %v", err)
	}
	tt.Frame()
	if a.browserIsBookmarked(st, tab2.url) {
		t.Fatal("toolbar unstar did not remove the bookmark")
	}

	// The 101st active bookmark is refused.
	tab3 := a.browserNewTab(st)
	for i := 0; i < store.MaxBrowserBookmarks; i++ {
		if _, err := db.UpsertBrowserBookmark(model.BrowserBookmark{
			URL:   fmt.Sprintf("https://limit.example/%d", i),
			Title: fmt.Sprintf("Limit %d", i),
		}); err != nil {
			t.Fatalf("seed bookmark %d: %v", i, err)
		}
	}
	a.refreshBrowserBookmarks(st)
	a.browserLoadURL(st, tab3, "https://limit.example/overflow")
	a.browserToggleBookmark(st, tab3)
	if a.browserIsBookmarked(st, tab3.url) {
		t.Fatal("the 101st bookmark must not be saved")
	}
	if msg, isErr := st.status(); !isErr || !strings.Contains(msg, "上限") {
		t.Fatalf("limit status = %q (error=%v), want the 100-bookmark notice", msg, isErr)
	}
	if list, _ = db.ListBrowserBookmarks(); len(list) != store.MaxBrowserBookmarks {
		t.Fatalf("active bookmarks = %d, want %d", len(list), store.MaxBrowserBookmarks)
	}
}

// TestRound58BrowserSnifferIngestFiltersAndActions covers classification, the three filters, and
// the three stream actions (play, add to config, copy).
func TestRound58BrowserSnifferIngestFiltersAndActions(t *testing.T) {
	a, db := round58BrowserApp(t)
	playerOpened := 0
	a.setWindowHooks(windowHooks{openPlayer: func() { playerOpened++ }})

	st := a.browserState()
	tab := st.activeTab()
	const pageURL = "https://www.bilibili.com/video/BV1xx411c7mD"
	a.browserLoadURL(st, tab, pageURL)

	raw := `[
		{"url":"https://cdn.example/live/index.m3u8","mime":"application/vnd.apple.mpegurl"},
		{"url":"https://cdn.example/seg/0001.ts"},
		{"url":"https://ads.doubleclick.net/vast/preroll.m3u8"},
		{"url":"/seg/relative.flv"},
		{"url":"https://cdn.example/app.js"}
	]`
	added := a.ingestSniffedJSON(st, tab, raw, pageURL, "示例视频", "Mozilla/5.0 Test")
	if added != 4 {
		t.Fatalf("ingest added %d streams, want 4", added)
	}
	if again := a.ingestSniffedJSON(st, tab, raw, pageURL, "示例视频", "Mozilla/5.0 Test"); again != 0 {
		t.Fatalf("duplicate ingest added %d streams, want 0", again)
	}

	streams := tab.collector.List()
	if len(streams) != 4 {
		t.Fatalf("collected streams = %d, want 4", len(streams))
	}
	kinds := make(map[string]int)
	for _, stream := range streams {
		kinds[string(stream.Kind)]++
		if stream.Referer != pageURL {
			t.Fatalf("stream %q referer = %q, want the page", stream.URL, stream.Referer)
		}
	}
	if kinds["primary"] != 2 || kinds["backup"] != 1 || kinds["ad"] != 1 {
		t.Fatalf("stream kinds = %v, want 2 primary / 1 backup / 1 ad", kinds)
	}
	relative := ""
	for _, stream := range streams {
		if strings.HasSuffix(stream.URL, "/seg/relative.flv") {
			relative = stream.URL
		}
	}
	if relative != "https://www.bilibili.com/seg/relative.flv" {
		t.Fatalf("relative stream resolved to %q", relative)
	}

	if got := browserFilterStreams(streams, "all"); len(got) != 4 {
		t.Fatalf("filter all = %d, want 4", len(got))
	}
	if got := browserFilterStreams(streams, "primary"); len(got) != 2 {
		t.Fatalf("filter primary = %d, want 2", len(got))
	}
	if got := browserFilterStreams(streams, "backup"); len(got) != 1 {
		t.Fatalf("filter backup = %d, want 1", len(got))
	}
	if got := browserFilterStreams(streams, "ad"); len(got) != 1 {
		t.Fatalf("filter ad = %d, want 1", len(got))
	}
	if got := browserPlayableCount(streams); got != 3 {
		t.Fatalf("playable count = %d, want 3", got)
	}

	// "Play in kankan" keeps the page's Referer and UA.
	a.browserPlayStream(streams[0])
	if playerOpened != 1 {
		t.Fatalf("player openings = %d, want 1", playerOpened)
	}
	if a.player.channel == nil {
		t.Fatal("play stream did not set the player channel")
	}
	if a.player.channel.URL() != streams[0].URL {
		t.Fatalf("player URL = %q, want %q", a.player.channel.URL(), streams[0].URL)
	}
	if a.player.channel[model.KeyHTTPReferrer] != pageURL {
		t.Fatalf("player referer = %q, want %q", a.player.channel[model.KeyHTTPReferrer], pageURL)
	}
	if a.player.channel[model.KeyHTTPUserAgent] != "Mozilla/5.0 Test" {
		t.Fatalf("player UA = %q", a.player.channel[model.KeyHTTPUserAgent])
	}

	// "Add to config" creates a blank writable config when none exists.
	if err := a.browserAddStreamToConfig(streams[0]); err != nil {
		t.Fatalf("add stream to config: %v", err)
	}
	if len(a.configs) != 1 {
		t.Fatalf("configs = %d, want one created blank config", len(a.configs))
	}
	cfg := a.configs[0]
	if !isConfigWritable(cfg) || cfg.Type != model.ConfigTypeBlank {
		t.Fatalf("created config = %#v, want a writable blank config", cfg)
	}
	persisted, err := db.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("reload created config: %v", err)
	}
	if len(persisted.Channels) != 1 {
		t.Fatalf("persisted channels = %d, want 1", len(persisted.Channels))
	}
	savedCh := persisted.Channels[0]
	if savedCh.URL() != streams[0].URL || savedCh[model.KeyHTTPReferrer] != pageURL {
		t.Fatalf("saved channel = %#v", savedCh)
	}

	// A second add lands in the same writable config.
	if err := a.browserAddStreamToConfig(streams[1]); err != nil {
		t.Fatalf("add second stream: %v", err)
	}
	if persisted, err = db.GetConfig(cfg.ID); err != nil || len(persisted.Channels) != 2 {
		t.Fatalf("second add channels = %d (err=%v), want 2", len(persisted.Channels), err)
	}

	// UI: filter pills, play/add/copy actions, manual sniff and clear.
	st.showSniffer = true
	tt := ui.NewTester(a.browserWindowView, 1240, 860)
	tt.Frame()
	if !tt.HasText("用 kankan 播放") || !tt.HasText("添加到配置") {
		t.Fatalf("sniffer cards missing actions, texts=%q", tt.Texts())
	}
	if err := tt.Click("备用线路"); err != nil {
		t.Fatalf("click backup filter: %v", err)
	}
	tt.Frame()
	if st.snifferFilter != "backup" {
		t.Fatalf("snifferFilter = %q, want backup", st.snifferFilter)
	}
	if !tt.HasText("cdn.example/seg/0001.ts") {
		t.Fatalf("backup filter did not show the ts stream, texts=%q", tt.Texts())
	}
	if err := tt.Click("全部"); err != nil {
		t.Fatalf("click all filter: %v", err)
	}
	tt.Frame()
	if st.snifferFilter != "all" {
		t.Fatalf("snifferFilter = %q, want all", st.snifferFilter)
	}

	if err := tt.Click("用 kankan 播放"); err != nil {
		t.Fatalf("click play card: %v", err)
	}
	if playerOpened != 2 {
		t.Fatalf("player openings = %d, want 2", playerOpened)
	}
	if err := tt.Click("添加到配置"); err != nil {
		t.Fatalf("click add card: %v", err)
	}
	if persisted, err = db.GetConfig(cfg.ID); err != nil || len(persisted.Channels) != 3 {
		t.Fatalf("UI add channels = %d (err=%v), want 3", len(persisted.Channels), err)
	}
	if err := tt.Click("拷贝链接"); err != nil {
		t.Fatalf("click copy card: %v", err)
	}
	if got := tt.Clipboard(); got != streams[0].URL {
		t.Fatalf("clipboard = %q, want %q", got, streams[0].URL)
	}

	// Manual sniff without a native page is a graceful no-op.
	if got := a.browserDrainSnifferNow(st); got != 0 {
		t.Fatalf("manual sniff added %d streams without a web view", got)
	}

	if err := tt.Click("清空"); err != nil {
		t.Fatalf("click clear: %v", err)
	}
	tt.Frame()
	if tab.collector.Count() != 0 {
		t.Fatalf("clear left %d streams", tab.collector.Count())
	}
	if !tt.HasText("暂无嗅探结果") {
		t.Fatalf("empty sniffer state missing, texts=%q", tt.Texts())
	}
}

// TestRound58BrowserWindowRendersBothLanguages renders the start page, bookmarks drawer and
// sniffer drawer in Chinese and English and exercises the window shortcuts.
func TestRound58BrowserWindowRendersBothLanguages(t *testing.T) {
	for _, lang := range []string{"简体中文", "English"} {
		lang := lang
		t.Run(lang, func(t *testing.T) {
			a, _ := round58BrowserApp(t)
			a.settings.language = lang
			closed := 0
			a.setWindowHooks(windowHooks{closeBrowser: func() { closed++ }})

			st := a.browserState()
			st.showBookmarks = true
			tt := ui.NewTester(a.browserWindowView, 1240, 860)
			tt.Frame()
			if len(tt.Texts()) == 0 {
				t.Fatal("browser window rendered no texts")
			}
			if !tt.HasText("哔哩哔哩") || !tt.HasText("腾讯视频") {
				t.Fatalf("start page presets missing, texts=%q", tt.Texts())
			}
			emptyBookmarks := "暂无书签"
			if lang == "English" {
				emptyBookmarks = "No bookmarks yet"
				if !tt.HasText("Bookmarks") || !tt.HasText("Address bar") {
					t.Fatalf("English browser chrome missing, texts=%q", tt.Texts())
				}
			}
			if !tt.HasText(emptyBookmarks) {
				t.Fatalf("empty bookmark state %q missing, texts=%q", emptyBookmarks, tt.Texts())
			}

			// The sniffer drawer renders its filters and a classified card.
			st.showBookmarks = false
			st.showSniffer = true
			tab := st.activeTab()
			a.browserLoadURL(st, tab, "https://www.bilibili.com/video/BV1")
			a.ingestSniffedJSON(st, tab,
				`[{"url":"https://cdn.example/live/index.m3u8","mime":"application/vnd.apple.mpegurl"}]`,
				tab.url, "示例视频", "TestUA/1.0")
			tt.Frame()
			if !tt.HasText("HLS") || !tt.HasText("cdn.example/live/index.m3u8") {
				t.Fatalf("sniffed card missing, texts=%q", tt.Texts())
			}
			if !tt.HasText("全部") && !tt.HasText("All") {
				t.Fatalf("sniffer filters missing, texts=%q", tt.Texts())
			}

			// Esc closes an open drawer, then the window.
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			if st.showSniffer || st.showBookmarks {
				t.Fatal("Esc did not close the open drawer")
			}
			tt.Key(0, ui.KeyEscape)
			if closed != 1 {
				t.Fatalf("second Esc closed the window %d times, want 1", closed)
			}

			// Cmd+T opens a tab, Cmd+W closes it.
			before := len(st.tabs)
			tt.Key(ui.Cmd, ui.KeyT)
			tt.Frame()
			if len(st.tabs) != before+1 {
				t.Fatalf("Cmd+T tabs = %d, want %d", len(st.tabs), before+1)
			}
			tt.Key(ui.Cmd, ui.KeyW)
			tt.Frame()
			if len(st.tabs) != before {
				t.Fatalf("Cmd+W tabs = %d, want %d", len(st.tabs), before)
			}
		})
	}
}

// TestRound58BrowserNavigationPolicy pins the main-frame navigation policy of the untrusted page:
// ordinary web links work, everything that could reach the host or leak local data does not.
func TestRound58BrowserNavigationPolicy(t *testing.T) {
	allowed := []string{
		"http://example.com",
		"https://www.bilibili.com/video/BV1xx411c7mD?p=1#t=10",
		"  https://example.com/path  ",
		"https://www.bing.com/search?q=%E6%B5%8B%E8%AF%95",
		"http://192.168.1.10:8080/live.m3u8",
		"about:blank",
	}
	for _, raw := range allowed {
		if !shouldAllowBrowserNavigation(raw) {
			t.Errorf("shouldAllowBrowserNavigation(%q) = false, want true", raw)
		}
	}
	blocked := []string{
		"",
		"   ",
		"javascript:alert(1)",
		"JavaScript:alert(document.cookie)",
		"file:///etc/passwd",
		"data:text/html,<script>alert(1)</script>",
		"blob:https://example.com/6f2a1b",
		"tel:10086",
		"mailto:someone@example.com",
		"ftp://example.com/file",
		"chrome://settings",
		"about:config",
		"https://",
	}
	for _, raw := range blocked {
		if shouldAllowBrowserNavigation(raw) {
			t.Errorf("shouldAllowBrowserNavigation(%q) = true, want false", raw)
		}
	}
}

// TestRound58BrowserHomeDropsStaleViewCallbacks covers the Home race: destroying a tab's WebView
// ends its generation, so an already-queued navigation, title, load-finish or sniff answer can
// never restore the old URL or refill the collector.
func TestRound58BrowserHomeDropsStaleViewCallbacks(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	a.browserLoadURL(st, tab, "https://old.example/page")
	oldGen := browserAdoptWebView(st, tab, nil) // stands in for the view the page loads in
	tab.url = "https://old.example/page"
	tab.addressInput = tab.url

	staleReq := browserDrainRequest{
		tab:     tab,
		viewGen: oldGen,
		navGen:  tab.navGen,
		pageURL: "https://old.example/page",
		title:   "Old page",
	}
	stalePayload := `[{"url":"https://cdn.example/old.m3u8","mime":"application/vnd.apple.mpegurl"}]`
	oldEpoch := st.browserCallbackEpoch(tab)

	a.browserNavigateHome(st, tab)
	if tab.url != "" || tab.addressInput != "" || tab.title != "" || tab.webView != nil {
		t.Fatalf("home did not clear the tab: %#v", *tab)
	}
	if tab.viewGen == oldGen {
		t.Fatal("home must end the destroyed view's generation")
	}

	if a.applyBrowserNavigation(st, tab, nil, oldGen, oldEpoch, "https://old.example/page") {
		t.Fatal("a navigation queued by the destroyed view was applied after Home")
	}
	if tab.url != "" {
		t.Fatalf("a stale navigation restored the old URL %q", tab.url)
	}
	if a.applyBrowserTitle(st, tab, nil, oldGen, oldEpoch, "Old page") || tab.title != "" {
		t.Fatal("a stale title was applied after Home")
	}
	if a.applyBrowserLoadFinished(st, tab, nil, oldGen, oldEpoch) {
		t.Fatal("a stale load-finish was applied after Home")
	}
	if added, applied := a.applyBrowserDrainResult(st, browserDrainResult{request: staleReq, raw: stalePayload}); applied || added != 0 {
		t.Fatalf("stale drain applied=%v added=%d, want dropped", applied, added)
	}
	if tab.collector.Count() != 0 {
		t.Fatalf("a stale drain ingested %d streams after Home", tab.collector.Count())
	}

	// The replacement view's own callbacks do work, and the old view's still do not.
	newGen := browserAdoptWebView(st, tab, nil)
	if newGen <= oldGen {
		t.Fatalf("replacement view generation = %d, want past %d", newGen, oldGen)
	}
	newEpoch := st.browserCallbackEpoch(tab)
	if !a.applyBrowserNavigation(st, tab, nil, newGen, newEpoch, "https://new.example/watch") {
		t.Fatal("the replacement view's navigation was rejected")
	}
	if tab.url != "https://new.example/watch" || !tab.loading {
		t.Fatalf("navigation state: url=%q loading=%v, want the new URL and loading", tab.url, tab.loading)
	}
	if !a.applyBrowserTitle(st, tab, nil, newGen, newEpoch, "New page") || tab.title != "New page" {
		t.Fatal("the replacement view's title was rejected")
	}
	if !a.applyBrowserLoadFinished(st, tab, nil, newGen, newEpoch) || tab.loading {
		t.Fatal("the replacement view's finish did not clear loading")
	}
	if a.applyBrowserNavigation(st, tab, nil, oldGen, oldEpoch, "https://old.example/page") {
		t.Fatal("a callback of the replaced view was applied after a new view took over")
	}
	if tab.url == "https://old.example/page" {
		t.Fatalf("a replaced view's navigation overwrote the URL: %q", tab.url)
	}

	// A closed tab accepts nothing from its old view.
	a.browserCloseTab(st, tab.id)
	if a.applyBrowserNavigation(st, tab, nil, newGen, newEpoch, "https://closed.example/") {
		t.Fatal("a callback of a closed tab was applied")
	}
}

// TestRound58BrowserDrainGenerationAndCancellation covers the sniff drain: results are only
// ingested while the page they came from is current, and a blocking evaluation is aborted by a
// tab switch/home/close cancel or by the drain timeout.
func TestRound58BrowserDrainGenerationAndCancellation(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	a.browserLoadURL(st, tab, "https://page.example/watch")
	gen := browserAdoptWebView(st, tab, nil)

	req := browserDrainRequest{
		tab:       tab,
		viewGen:   gen,
		navGen:    tab.navGen,
		pageURL:   tab.url,
		title:     "Watch",
		userAgent: "UA/1.0",
	}
	raw := `[{"url":"https://cdn.example/live/index.m3u8","mime":"application/vnd.apple.mpegurl"}]`

	added, applied := a.applyBrowserDrainResult(st, browserDrainResult{request: req, raw: raw})
	if !applied || added != 1 {
		t.Fatalf("current drain applied=%v added=%d, want true/1", applied, added)
	}
	streams := tab.collector.List()
	if len(streams) != 1 || streams[0].Referer != req.pageURL || streams[0].UserAgent != "UA/1.0" {
		t.Fatalf("drained stream = %#v, want the snapshot's page context", streams)
	}

	// Navigating starts a new page generation: the old snapshot is dropped whole.
	a.browserLoadURL(st, tab, "https://page.example/other")
	if added, applied := a.applyBrowserDrainResult(st, browserDrainResult{
		request: req,
		raw:     `[{"url":"https://cdn.example/old.m3u8","mime":"application/vnd.apple.mpegurl"}]`,
	}); applied || added != 0 {
		t.Fatalf("drain of the previous page applied=%v added=%d, want dropped", applied, added)
	}
	if tab.collector.Count() != 1 {
		t.Fatalf("streams = %d, want only the current page's", tab.collector.Count())
	}

	// A result is dropped when the tab is no longer the active one, even with the same view.
	current := browserDrainRequest{
		tab:     tab,
		viewGen: tab.viewGen,
		navGen:  tab.navGen,
		pageURL: tab.url,
	}
	a.browserNewTab(st)
	if added, applied := a.applyBrowserDrainResult(st, browserDrainResult{
		request: current,
		raw:     `[{"url":"https://cdn.example/background.m3u8","mime":"application/vnd.apple.mpegurl"}]`,
	}); applied || added != 0 {
		t.Fatalf("drain of a background tab applied=%v added=%d, want dropped", applied, added)
	}
	a.browserActivateTab(st, tab.id)

	// A drain waiting on a page that never answers returns as soon as the window cancels it.
	blocked := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		a.runBrowserDrainWith(st, current, func(wv *mygo.WebView, ctx context.Context) (any, error) {
			close(blocked)
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}()
	<-blocked
	st.cancelBrowserDrain()
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelBrowserDrain did not abort the drain in flight")
	}

	// The timeout bounds an evaluation that ignores the cancel it was given.
	oldTimeout := browserSnifferDrainTimeout
	browserSnifferDrainTimeout = 40 * time.Millisecond
	t.Cleanup(func() { browserSnifferDrainTimeout = oldTimeout })
	timedOut := make(chan struct{})
	go func() {
		defer close(timedOut)
		a.runBrowserDrainWith(st, current, func(wv *mygo.WebView, ctx context.Context) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}()
	select {
	case <-timedOut:
	case <-time.After(2 * time.Second):
		t.Fatal("the drain timeout did not end an unresponsive evaluation")
	}
}

// TestRound58BrowserMuteReappliedAfterHome covers the mute race: Home destroys the page but keeps
// the tab's mute setting, and a replacement view is muted as soon as it is created.
func TestRound58BrowserMuteReappliedAfterHome(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()

	var calls []bool
	oldSetMuted := browserSetViewMuted
	browserSetViewMuted = func(wv *mygo.WebView, muted bool) {
		calls = append(calls, muted)
	}
	t.Cleanup(func() { browserSetViewMuted = oldSetMuted })

	a.browserToggleMute(st, tab)
	if !tab.muted {
		t.Fatal("toggle did not mute the tab")
	}
	if len(calls) != 1 || !calls[0] {
		t.Fatalf("mute calls = %v, want one true call for the current page", calls)
	}

	first := browserAdoptWebView(st, tab, nil)
	if len(calls) != 2 || !calls[1] {
		t.Fatalf("a new view of a muted tab was not muted at creation, calls=%v", calls)
	}

	a.browserNavigateHome(st, tab)
	if !tab.muted {
		t.Fatal("home cleared the tab's persistent mute state")
	}
	second := browserAdoptWebView(st, tab, nil)
	if second <= first {
		t.Fatalf("view generation after home = %d, want past %d", second, first)
	}
	if len(calls) != 3 || !calls[2] {
		t.Fatalf("the replacement view after home was not muted, calls=%v", calls)
	}

	// Unmuting sticks too: the next view is created unmuted and needs no call.
	a.browserToggleMute(st, tab)
	if tab.muted {
		t.Fatal("second toggle did not unmute the tab")
	}
	before := len(calls)
	browserAdoptWebView(st, tab, nil)
	if len(calls) != before {
		t.Fatalf("an unmuted tab muted its new view, calls=%v", calls)
	}
}

// TestRound58BrowserReloadLoadingUntilFinishOrStop covers the reload action's loading state: a
// reload shows stop (not reload) until the page finishes, fails or is stopped, and a stale finish
// of the previous generation cannot end it early.
func TestRound58BrowserReloadLoadingUntilFinishOrStop(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	a.browserLoadURL(st, tab, "https://reload.example/live")
	gen := browserAdoptWebView(st, tab, nil)

	a.browserMarkLoading(st, tab)
	if !tab.loading {
		t.Fatal("starting a reload must leave the tab loading")
	}
	reloadEpoch := st.browserCallbackEpoch(tab)
	if a.applyBrowserLoadFinished(st, tab, nil, gen-1, reloadEpoch) {
		t.Fatal("a finish of the generation before the reload was applied")
	}
	if !tab.loading {
		t.Fatal("a stale finish cleared the reload state")
	}
	if a.applyBrowserLoadFinished(st, tab, nil, gen, reloadEpoch-1) {
		t.Fatal("a finish queued before the reload was applied after it")
	}
	if !tab.loading {
		t.Fatal("a pre-reload finish cleared the reload state")
	}
	if !a.applyBrowserLoadFinished(st, tab, nil, gen, reloadEpoch) || tab.loading {
		t.Fatal("the reload's own finish did not clear loading")
	}

	a.browserMarkLoading(st, tab)
	a.browserStopLoading(st, tab)
	if tab.loading {
		t.Fatal("stop did not clear the loading state")
	}

	// The toolbar's reload action becomes stop while a page loads, and pressing it stops.
	a.browserMarkLoading(st, tab)
	tt := ui.NewTester(a.browserWindowView, 1240, 860)
	tt.Frame()
	if !tt.HasText("停止加载") {
		t.Fatalf("loading page does not offer stop, texts=%q", tt.Texts())
	}
	if err := tt.Click("停止加载"); err != nil {
		t.Fatalf("click stop loading: %v", err)
	}
	tt.Frame()
	if tab.loading {
		t.Fatal("the stop action left the tab loading")
	}
	if !tt.HasText("刷新页面") {
		t.Fatalf("stopped page does not offer reload, texts=%q", tt.Texts())
	}
}

// TestRound58BrowserStaleCallbacksCannotUndoStop covers the Stop race: a commit, finish or title
// callback the page queued before Stop captured an older navigation epoch, so it can never restore
// the stopped page's URL, set loading again or overwrite a newer navigation. A link the live page
// starts itself does resume navigation, and an explicit Navigate opens a fresh epoch of its own.
func TestRound58BrowserStaleCallbacksCannotUndoStop(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	a.browserLoadURL(st, tab, "https://live.example/watch")
	gen := browserAdoptWebView(st, tab, nil)
	if !tab.loading {
		t.Fatal("the loaded page must be loading before the stop")
	}

	// The page reports events before the user presses Stop; their handlers are queued behind it.
	staleEpoch := st.browserCallbackEpoch(tab)

	a.browserStopLoading(st, tab)
	if tab.loading || !tab.stopped {
		t.Fatalf("stop state: loading=%v stopped=%v, want false/true", tab.loading, tab.stopped)
	}

	// A commit queued before Stop, even one delivered after it, cannot undo the stop.
	if a.applyBrowserNavigation(st, tab, nil, gen, staleEpoch, "https://live.example/redirected") {
		t.Fatal("a navigation queued before Stop was applied after it")
	}
	if tab.url != "https://live.example/watch" || tab.loading {
		t.Fatalf("a pre-Stop commit changed the stopped tab: url=%q loading=%v", tab.url, tab.loading)
	}
	lateEpoch := st.browserCallbackEpoch(tab)
	if a.applyBrowserNavigation(st, tab, nil, gen, lateEpoch, "https://live.example/late") {
		t.Fatal("a commit delivered after Stop undid it")
	}
	if a.applyBrowserTitle(st, tab, nil, gen, staleEpoch, "Old page") {
		t.Fatal("a title queued before Stop was applied after it")
	}
	if a.applyBrowserLoadFinished(st, tab, nil, gen, staleEpoch) {
		t.Fatal("a finish queued before Stop was applied after it")
	}
	if a.applyBrowserLoadFinished(st, tab, nil, gen, lateEpoch) {
		t.Fatal("a finish delivered after Stop cleared the stopped tab")
	}
	if tab.url != "https://live.example/watch" || tab.loading || tab.title != "" {
		t.Fatalf("stopped tab state: url=%q loading=%v title=%q", tab.url, tab.loading, tab.title)
	}

	// A link the live page starts itself resumes navigation, with an epoch of its own.
	st.beginBrowserUserNavigation(tab)
	clickEpoch := st.browserCallbackEpoch(tab)
	if !a.applyBrowserNavigation(st, tab, nil, gen, clickEpoch, "https://live.example/next") {
		t.Fatal("a user link click on the live page was rejected after Stop")
	}
	if tab.url != "https://live.example/next" || !tab.loading {
		t.Fatalf("user link state: url=%q loading=%v", tab.url, tab.loading)
	}

	// A callback of that page cannot land on a newer explicit navigation either.
	queuedEpoch := clickEpoch
	a.browserLoadURL(st, tab, "https://new.example/page")
	if a.applyBrowserNavigation(st, tab, nil, gen, queuedEpoch, "https://live.example/stale") {
		t.Fatal("a callback queued before a newer navigation was applied to it")
	}
	if tab.url != "https://new.example/page" || tab.loading {
		t.Fatalf("newer navigation was overwritten: url=%q loading=%v", tab.url, tab.loading)
	}

	// The newer navigation's own callbacks still apply.
	freshEpoch := st.browserCallbackEpoch(tab)
	if !a.applyBrowserTitle(st, tab, nil, gen, freshEpoch, "New page") || tab.title != "New page" {
		t.Fatal("the newer navigation's title was rejected")
	}
	if !a.applyBrowserLoadFinished(st, tab, nil, gen, freshEpoch) || tab.loading {
		t.Fatal("the newer navigation's finish was rejected")
	}
}

// TestRound58BrowserPollSkipsManualSniffOwnedSlot covers the drain ownership race: a background
// poll tick that fires while a manual sniff owns the drain slot skips instead of canceling the
// user's sniff before its own deadline, and the poll resumes once the manual sniff finishes.
func TestRound58BrowserPollSkipsManualSniffOwnedSlot(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	a.browserLoadURL(st, tab, "https://sniff.example/live")
	gen := browserAdoptWebView(st, tab, nil)

	manualEntered := make(chan struct{})
	release := make(chan struct{})
	manualDone := make(chan struct{})
	manualPayload := string(`[{"url":"https://cdn.example/manual.m3u8","mime":"application/vnd.apple.mpegurl"}]`)
	manualReq := browserDrainRequest{
		tab:     tab,
		viewGen: gen,
		navGen:  tab.navGen,
		pageURL: tab.url,
		title:   tab.title,
		manual:  true,
	}
	go func() {
		defer close(manualDone)
		a.runBrowserDrainWith(st, manualReq, func(wv *mygo.WebView, ctx context.Context) (any, error) {
			close(manualEntered)
			select {
			case <-release:
				return manualPayload, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	}()
	select {
	case <-manualEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the manual sniff never started")
	}
	if !st.manualDrainOwnsSlot() {
		t.Fatal("the manual sniff did not own the drain slot")
	}

	// The periodic poll fires while the manual sniff owns the slot: it must skip, not cancel.
	pollEntered := make(chan struct{}, 1)
	pollReq := manualReq
	pollReq.manual = false
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		a.runBrowserDrainWith(st, pollReq, func(wv *mygo.WebView, ctx context.Context) (any, error) {
			pollEntered <- struct{}{}
			return `[{"url":"https://cdn.example/poll.m3u8","mime":"application/vnd.apple.mpegurl"}]`, nil
		})
	}()
	select {
	case <-pollDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the polling drain did not skip a slot owned by a manual sniff")
	}
	select {
	case <-pollEntered:
		t.Fatal("the poll evaluated the page while a manual sniff owned the drain slot")
	default:
	}
	if !st.manualDrainOwnsSlot() {
		t.Fatal("the poll tick took the manual sniff's drain slot")
	}

	close(release)
	select {
	case <-manualDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the manual sniff did not finish")
	}
	deadline := time.Now().Add(2 * time.Second)
	for tab.collector.Count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	streams := tab.collector.List()
	if len(streams) != 1 || streams[0].URL != "https://cdn.example/manual.m3u8" {
		t.Fatalf("collector = %#v, want only the manual sniff's stream", streams)
	}

	// With the manual sniff done, the next background poll drains normally.
	a.runBrowserDrainWith(st, pollReq, func(wv *mygo.WebView, ctx context.Context) (any, error) {
		return `[{"url":"https://cdn.example/poll.m3u8","mime":"application/vnd.apple.mpegurl"}]`, nil
	})
	deadline = time.Now().Add(2 * time.Second)
	for tab.collector.Count() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if tab.collector.Count() != 2 {
		t.Fatalf("collector = %d streams after the poll resumed, want 2", tab.collector.Count())
	}
}

// TestRound58BrowserManualSniffDoesNotBlockUiThread covers the manual "sniff now" action: it
// starts a background evaluation instead of evaluating in the render pass, and its result still
// lands in the tab's collector.
func TestRound58BrowserManualSniffDoesNotBlockUiThread(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()

	// Headless, the manual action is a graceful no-op that never blocks the render pass.
	if got := a.browserDrainSnifferNow(st); got != 0 {
		t.Fatalf("headless manual sniff returned %d, want 0", got)
	}

	a.browserLoadURL(st, tab, "https://sniff.example/watch")
	gen := browserAdoptWebView(st, tab, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	oldEval := browserDrainEval
	browserDrainEval = func(wv *mygo.WebView, ctx context.Context) (any, error) {
		close(entered)
		<-release
		return `[{"url":"https://cdn.example/manual.m3u8","mime":"application/vnd.apple.mpegurl"}]`, nil
	}
	t.Cleanup(func() { browserDrainEval = oldEval })

	st.mu.Lock()
	req := browserDrainRequest{
		tab:     tab,
		viewGen: gen,
		navGen:  tab.navGen,
		pageURL: tab.url,
		title:   tab.title,
		manual:  true,
	}
	st.mu.Unlock()

	returned := make(chan struct{})
	go func() {
		a.startBrowserDrain(st, req)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("startBrowserDrain blocked the caller on a page evaluation")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the background drain never started")
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for tab.collector.Count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if tab.collector.Count() != 1 {
		t.Fatalf("manual sniff collected %d streams, want 1", tab.collector.Count())
	}
}

// TestRound58BrowserAddressBarTyping drives the address bar end to end in the tester.
func TestRound58BrowserAddressBarTyping(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	tab.addressInput = ""

	tt := ui.NewTester(a.browserWindowView, 1240, 860)
	tt.Frame()
	if err := tt.Click("地址栏"); err != nil {
		t.Fatalf("focus address bar: %v", err)
	}
	tt.Frame()
	tt.Type("bilibili.com")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if tab.url != "https://bilibili.com" {
		t.Fatalf("typed address -> %q, want https://bilibili.com", tab.url)
	}
	if tab.addressInput != "https://bilibili.com" {
		t.Fatalf("address bar after submit = %q", tab.addressInput)
	}
	if !tt.HasText("https://bilibili.com") {
		t.Fatalf("preview card missing the loaded URL, texts=%q", tt.Texts())
	}
}

func TestBrowserWebViewFillsViewport(t *testing.T) {
	// The tester uses the page's identity for layout and hit testing without a native window.
	var page ui.NativeWebView = (*mygo.WebView)(nil)
	drawerOpen := false
	const width, height, toolbar, status, drawer = 780, 520, 80, 24, 367
	tt := ui.NewTester(func(c *ui.Context) {
		c.Root().Background(ui.RGB(240, 240, 240))
		ui.Column(c).Fill().Children(func() {
			ui.Box(c).Height(toolbar).Shrink(0)
			layoutBrowserBody(c, func() {
				ui.Column(c).Fill().Clip().Children(func() {
					ui.WebView(c, page).Fill()
				})
			}, func() {
				if drawerOpen {
					ui.Box(c).Width(drawer).FillHeight().Shrink(0).Background(ui.RGB(220, 220, 220))
				}
			})
			ui.Box(c).Height(status).Shrink(0)
		})
	}, width, height)

	for _, open := range []bool{false, true, false} {
		drawerOpen = open
		tt.Frame()
		right := width
		if open {
			right -= drawer
		}
		for _, y := range []int{toolbar + 1, height - status - 1} {
			x := right - 1
			if got := tt.WebViewAt(float32(x), float32(y)); got != page {
				t.Fatalf("drawer open %v: web view missing at (%d, %d)", open, x, y)
			}
			if alpha := tt.Image().RGBAAt(x, y).A; alpha != 0 {
				t.Fatalf("drawer open %v: alpha = %d at (%d, %d), want a hole for the web view", open, alpha, x, y)
			}
		}
		for _, point := range [][2]float32{{20, toolbar - 1}, {20, height - status + 1}, {float32(right), height / 2}} {
			if got := tt.WebViewAt(point[0], point[1]); got != nil {
				t.Fatalf("drawer open %v: web view extends outside the viewport at %v", open, point)
			}
		}
	}
}

// TestRound58BrowserNarrowDrawerWrapsStreamCards covers the narrow drawer (P1-7): in a 780×520
// window with the 366-DIP sniffer drawer open, the long Russian filter pills and stream card
// actions flow onto further rows inside the drawer instead of clipping at the window edge.
func TestRound58BrowserNarrowDrawerWrapsStreamCards(t *testing.T) {
	a, _ := round58BrowserApp(t)
	a.settings.language = "Русский"
	st := a.browserState()
	st.showSniffer = true
	tab := st.activeTab()
	const pageURL = "https://www.bilibili.com/video/BV1xx411c7mD"
	a.browserLoadURL(st, tab, pageURL)
	a.ingestSniffedJSON(st, tab, `[
		{"url":"https://cdn.example/live/index.m3u8","mime":"application/vnd.apple.mpegurl"},
		{"url":"https://cdn.example/seg/0001.ts"},
		{"url":"https://ads.doubleclick.net/vast/preroll.m3u8"}
	]`, pageURL, "示例视频", "TestUA/1.0")

	const windowWidth float32 = 780
	const drawerLeft float32 = windowWidth - 367
	tt := ui.NewTester(a.browserWindowView, 780, 520)
	tt.Frame()

	insideDrawer := func(label string) ui.Rect {
		t.Helper()
		rect, ok := tt.Find(label)
		if !ok {
			t.Fatalf("%q is not rendered in the narrow window, texts=%q", label, tt.Texts())
		}
		if rect.W <= 0 || rect.H <= 0 {
			t.Fatalf("%q has no visible box: %#v", label, rect)
		}
		if rect.X < drawerLeft || rect.X+rect.W > windowWidth {
			t.Fatalf("%q clips out of the 366-DIP drawer: %#v", label, rect)
		}
		return rect
	}

	pills := []ui.Rect{
		insideDrawer("All"),
		insideDrawer("Текущий источник"),
		insideDrawer("Резервный источник"),
		insideDrawer("Фильтр рекламы"),
	}
	if pills[0].Y >= pills[3].Y {
		t.Fatalf("filter pills did not wrap in the 366-DIP drawer: %#v", pills)
	}

	actions := []ui.Rect{
		insideDrawer("Воспроизвести в kankan"),
		insideDrawer("Добавить в конфигурацию"),
		insideDrawer("Избранное"),
		insideDrawer("Copy URL"),
	}
	wrapped := false
	for _, rect := range actions[1:] {
		if rect.Y > actions[0].Y+0.5 {
			wrapped = true
		}
	}
	if !wrapped {
		t.Fatalf("stream card actions stayed on one line in the 366-DIP drawer: %#v", actions)
	}
}

// TestRound58BrowserHomeGridResponsiveColumns covers the responsive start-page grid (P1-7): a
// content area narrower than 560 DIP shows two cards per row, so a drawer or a narrow window
// never squeezes three preset or bookmark cards into clipping.
func TestRound58BrowserHomeGridResponsiveColumns(t *testing.T) {
	for _, tc := range []struct {
		contentWidth float32
		want         int
	}{
		{0, 3},
		{200, 2},
		{559, 2},
		{560, 3},
		{736, 3},
	} {
		if got := browserHomeGridColumns(tc.contentWidth); got != tc.want {
			t.Errorf("browserHomeGridColumns(%v) = %d, want %d", tc.contentWidth, got, tc.want)
		}
	}

	a, db := round58BrowserApp(t)
	st := a.browserState()
	for _, title := range []string{"Alpha", "Beta", "Gamma"} {
		if _, err := db.UpsertBrowserBookmark(model.BrowserBookmark{
			Title: title,
			URL:   "https://bm.example/" + strings.ToLower(title),
		}); err != nil {
			t.Fatalf("seed bookmark %q: %v", title, err)
		}
	}
	a.refreshBrowserBookmarks(st)

	presets := browser.DefaultPresets()
	tt := ui.NewTester(a.browserWindowView, 780, 520)
	st.showSniffer = true // the 366-DIP drawer leaves about 370 DIPs of content
	tt.Frame()
	find := func(label string) ui.Rect {
		t.Helper()
		rect, ok := tt.Find(label)
		if !ok {
			t.Fatalf("%q is not rendered on the start page, texts=%q", label, tt.Texts())
		}
		return rect
	}
	first, second, third := find(presets[0].Name), find(presets[1].Name), find(presets[2].Name)
	sameRow := func(a, b ui.Rect) bool { return math.Abs(float64(a.Y-b.Y)) < 0.5 }
	if !sameRow(first, second) {
		t.Fatalf("the first two presets are not on one row in the 2-column layout: %#v %#v", first, second)
	}
	if sameRow(second, third) {
		t.Fatalf("the third preset starts a new row in the 2-column layout: %#v %#v", second, third)
	}
	const drawerLeft float32 = 780 - 367
	for _, rect := range []ui.Rect{first, second, third} {
		if rect.X < 0 || rect.X+rect.W > drawerLeft {
			t.Fatalf("a preset label runs into the open drawer: %#v", rect)
		}
	}
	alpha, beta, gamma := find("Alpha"), find("Beta"), find("Gamma")
	if !sameRow(alpha, beta) {
		t.Fatalf("the first two bookmarks are not on one row in the 2-column layout: %#v %#v", alpha, beta)
	}
	if sameRow(beta, gamma) {
		t.Fatalf("the third bookmark starts a new row in the 2-column layout: %#v %#v", beta, gamma)
	}

	// Without a drawer the same 780-DIP window has room for three cards per row.
	st.showSniffer = false
	tt.Frame()
	first, second, third = find(presets[0].Name), find(presets[1].Name), find(presets[2].Name)
	if !sameRow(first, second) || !sameRow(second, third) {
		t.Fatalf("the 3-column layout does not keep three presets on one row: %#v %#v %#v", first, second, third)
	}
	alpha, beta, gamma = find("Alpha"), find("Beta"), find("Gamma")
	if !sameRow(alpha, beta) || !sameRow(beta, gamma) {
		t.Fatalf("the 3-column layout does not keep three bookmarks on one row: %#v %#v %#v", alpha, beta, gamma)
	}
}

// TestRound58BrowserStreamFavoriteAction covers the stream card's favorite action: it stores
// the sniffed stream as a favorite, flips its label, and removes it on a second click.
func TestRound58BrowserStreamFavoriteAction(t *testing.T) {
	a, db := round58BrowserApp(t)
	st := a.browserState()
	st.showSniffer = true
	tab := st.activeTab()
	const pageURL = "https://www.bilibili.com/video/BV1fav"
	a.browserLoadURL(st, tab, pageURL)
	a.ingestSniffedJSON(st, tab,
		`[{"url":"https://cdn.example/live/index.m3u8","mime":"application/vnd.apple.mpegurl"}]`,
		pageURL, "示例视频", "TestUA/1.0")
	streams := tab.collector.List()
	if len(streams) != 1 {
		t.Fatalf("collected streams = %d, want 1", len(streams))
	}
	channel := a.browserChannelFromStream(streams[0])
	if a.isChannelFavorited(nil, channel) {
		t.Fatal("a fresh sniffed stream must not be a favorite")
	}

	tt := ui.NewTester(a.browserWindowView, 1240, 860)
	tt.Frame()
	if err := tt.Click("收藏"); err != nil {
		t.Fatalf("click stream favorite: %v", err)
	}
	tt.Frame()
	favs, err := db.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("favorites = %v (err=%v), want one", favs, err)
	}
	if got := favs[0].Channel.URL(); got != streams[0].URL {
		t.Fatalf("favorite URL = %q, want %q", got, streams[0].URL)
	}
	if got := favs[0].Channel[model.KeyHTTPReferrer]; got != pageURL {
		t.Fatalf("favorite referer = %q, want the page", got)
	}
	if _, ok := tt.Find("取消收藏"); !ok {
		t.Fatalf("favorited card does not offer unfavorite, texts=%q", tt.Texts())
	}
	if !a.isChannelFavorited(nil, channel) {
		t.Fatal("the card action did not update the favorite index")
	}

	if err := tt.Click("取消收藏"); err != nil {
		t.Fatalf("click stream unfavorite: %v", err)
	}
	tt.Frame()
	if favs, err = db.ListFavorites(); err != nil || len(favs) != 0 {
		t.Fatalf("favorites after unfavorite = %v (err=%v), want none", favs, err)
	}
	if _, ok := tt.Find("取消收藏"); ok {
		t.Fatalf("unfavorited card still offers unfavorite, texts=%q", tt.Texts())
	}
	if _, ok := tt.Find("收藏"); !ok {
		t.Fatalf("unfavorited card lost its favorite action, texts=%q", tt.Texts())
	}
}

// TestRound58BrowserKeyboardShortcuts covers the standard browser shortcuts (P2-10): Cmd+L
// focuses and selects the address bar, Cmd+R reloads, Cmd+[ / Cmd+] walk the page history and
// Cmd+D toggles the page bookmark.
func TestRound58BrowserKeyboardShortcuts(t *testing.T) {
	a, db := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	tab.addressInput = ""

	var history []bool
	oldHistory := browserHistoryAction
	browserHistoryAction = func(wv *mygo.WebView, forward bool) { history = append(history, forward) }
	t.Cleanup(func() { browserHistoryAction = oldHistory })

	tt := ui.NewTester(a.browserWindowView, 1240, 860)
	tt.Frame()

	// Cmd+L selects the address, so typing replaces it.
	tt.Key(ui.Cmd, ui.KeyL)
	tt.Frame()
	tt.Type("example.org")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if tab.url != "https://example.org" {
		t.Fatalf("Cmd+L typed address -> %q, want https://example.org", tab.url)
	}

	// Cmd+D stars and unstars the active page.
	tt.Key(ui.Cmd, ui.KeyD)
	tt.Frame()
	if !a.browserIsBookmarked(st, tab.url) {
		t.Fatal("Cmd+D did not bookmark the active page")
	}
	if list, _ := db.ListBrowserBookmarks(); len(list) != 1 {
		t.Fatalf("bookmarks after Cmd+D = %d, want 1", len(list))
	}
	tt.Key(ui.Cmd, ui.KeyD)
	tt.Frame()
	if a.browserIsBookmarked(st, tab.url) {
		t.Fatal("second Cmd+D did not remove the bookmark")
	}

	// Cmd+R starts a fresh load of the page.
	navGen := tab.navGen
	tt.Key(ui.Cmd, ui.KeyR)
	tt.Frame()
	if tab.navGen <= navGen {
		t.Fatalf("Cmd+R did not reload: navGen %d -> %d", navGen, tab.navGen)
	}

	// Cmd+[ and Cmd+] walk the page history.
	tt.Key(ui.Cmd, ui.KeyBracketLeft)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyBracketRight)
	tt.Frame()
	if len(history) != 2 || history[0] != false || history[1] != true {
		t.Fatalf("history actions = %v, want back then forward", history)
	}

	// With no page open the history shortcuts are a safe no-op and Cmd+D does not star Home.
	a.browserNavigateHome(st, tab)
	history = nil
	tt.Key(ui.Cmd, ui.KeyBracketLeft)
	tt.Key(ui.Cmd, ui.KeyD)
	tt.Frame()
	if len(history) != 1 || history[0] != false {
		t.Fatalf("history actions on Home = %v, want one back", history)
	}
	if tab.url != "" {
		t.Fatalf("Home tab changed by a shortcut: %q", tab.url)
	}
}

// TestRound58BrowserCrossPageClearsStaleStreams covers the stale-collector rule: a same-site
// reload or sub-page keeps the streams sniffed on that site, while an address-bar entry, Home
// and a link or redirect to another site drop them.
func TestRound58BrowserCrossPageClearsStaleStreams(t *testing.T) {
	a, _ := round58BrowserApp(t)
	st := a.browserState()
	tab := st.activeTab()
	const payload = `[{"url":"https://cdn.example/live/index.m3u8","mime":"application/vnd.apple.mpegurl"}]`
	collect := func(pageURL string) {
		t.Helper()
		if added := a.ingestSniffedJSON(st, tab, payload, pageURL, "示例视频", "TestUA/1.0"); added != 1 {
			t.Fatalf("ingest on %q added %d streams, want 1", pageURL, added)
		}
		if tab.collector.Count() != 1 {
			t.Fatalf("collector = %d streams, want 1", tab.collector.Count())
		}
	}

	a.browserLoadURL(st, tab, "https://site-a.example/watch")
	collect(tab.url)
	// A same-site reload and a sub-page keep the site's streams.
	a.browserReload(st, tab)
	if tab.collector.Count() != 1 {
		t.Fatalf("a same-site reload dropped the streams: %d", tab.collector.Count())
	}
	a.browserLoadURL(st, tab, "https://site-a.example/other")
	if tab.collector.Count() != 1 {
		t.Fatalf("a same-site sub-page dropped the streams: %d", tab.collector.Count())
	}

	// A link or redirect that commits on another site clears the old page's streams.
	gen := browserAdoptWebView(st, tab, nil)
	epoch := st.browserCallbackEpoch(tab)
	if !a.applyBrowserNavigation(st, tab, nil, gen, epoch, "https://site-b.example/live") {
		t.Fatal("the cross-site commit was rejected")
	}
	if tab.collector.Count() != 0 {
		t.Fatalf("a cross-site navigation kept %d stale streams", tab.collector.Count())
	}

	// So does an explicit address-bar entry, even when it stays on the same site.
	collect(tab.url)
	tab.addressInput = "https://site-b.example/live"
	a.browserSubmitAddress(st, tab)
	if tab.collector.Count() != 0 {
		t.Fatalf("an address-bar navigation kept %d stale streams", tab.collector.Count())
	}

	// And Home drops them too.
	collect(tab.url)
	a.browserNavigateHome(st, tab)
	if tab.collector.Count() != 0 {
		t.Fatalf("Home kept %d stale streams", tab.collector.Count())
	}

	// A failed address entry clears nothing: the page stays and so do its streams.
	a.browserLoadURL(st, tab, "https://site-c.example/watch")
	collect(tab.url)
	tab.addressInput = "javascript:alert(1)"
	a.browserSubmitAddress(st, tab)
	if tab.collector.Count() != 1 {
		t.Fatalf("a rejected address entry dropped the streams: %d", tab.collector.Count())
	}
}

// TestRound58BrowserPageOrigin pins the site identity the stale-collector rule compares: scheme
// and host only, so a path or a port-less host stays one site.
func TestRound58BrowserPageOrigin(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://Site-A.example/watch", "https://site-a.example"},
		{"https://site-a.example/other?x=1#t", "https://site-a.example"},
		{"http://site-a.example/live", "http://site-a.example"},
		{"https://site-a.example:8443/live", "https://site-a.example:8443"},
		{"", ""},
		{"about:blank", ""},
		{"not a url", ""},
	} {
		if got := browserPageOrigin(tc.raw); got != tc.want {
			t.Errorf("browserPageOrigin(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// TestRound58BrowserDrainDispatchIsBrowserScoped covers the scoped dispatch (Perf #11): the
// drain result and the new-stream repaint dirty only the browser window.
func TestRound58BrowserDrainDispatchIsBrowserScoped(t *testing.T) {
	a, _ := round58BrowserApp(t)
	var scopes []windowScope
	a.setWindowHooks(windowHooks{dispatchScoped: func(scope windowScope, fn func()) {
		scopes = append(scopes, scope)
		fn()
	}})

	st := a.browserState()
	tab := st.activeTab()
	a.browserLoadURL(st, tab, "https://scope.example/live")
	gen := browserAdoptWebView(st, tab, nil)
	req := browserDrainRequest{
		tab:     tab,
		viewGen: gen,
		navGen:  tab.navGen,
		pageURL: tab.url,
	}
	a.runBrowserDrainWith(st, req, func(wv *mygo.WebView, ctx context.Context) (any, error) {
		return `[{"url":"https://cdn.example/scope.m3u8","mime":"application/vnd.apple.mpegurl"}]`, nil
	})
	if tab.collector.Count() != 1 {
		t.Fatalf("the drain collected %d streams, want 1", tab.collector.Count())
	}
	if len(scopes) < 2 {
		t.Fatalf("dispatches = %v, want the drain result and the stream repaint", scopes)
	}
	for _, scope := range scopes {
		if scope != winScopeBrowser {
			t.Fatalf("browser dispatch dirtied scope %#x, want winScopeBrowser (%#x)", scope, winScopeBrowser)
		}
	}
}
