package main

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/MoeForge/moego/json"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/source"
	"kankan/internal/subtitle"
)

// TestRound58MainCmdShortcutHint pins the platform-aware shortcut hint used by
// tooltips, so macOS never teaches Ctrl and other platforms never teach ⌘.
func TestRound58MainCmdShortcutHint(t *testing.T) {
	got := cmdShortcutHint("F")
	if runtime.GOOS == "darwin" {
		if got != "⌘F" {
			t.Fatalf("cmdShortcutHint(F) = %q, want ⌘F on darwin", got)
		}
		return
	}
	if got != "Ctrl+F" {
		t.Fatalf("cmdShortcutHint(F) = %q, want Ctrl+F on %s", got, runtime.GOOS)
	}
	if strings.Contains(got, "⌘") {
		t.Fatalf("non-darwin hint must not contain ⌘: %q", got)
	}
}

// TestRound58MainWindowHooksOptionalFallbacks verifies the new optional window
// hooks bind when present and degrade safely when absent.
func TestRound58MainWindowHooksOptionalFallbacks(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	// No hooks bound: settingsWindow falls back to the (absent) main window,
	// dispatchTo runs inline, and scope invalidation is a safe no-op.
	if got := a.settingsWindow(); got != nil {
		t.Fatalf("settingsWindow() = %v, want nil without hooks", got)
	}
	a.setPlayerWindowTitle("播放器标题")
	ran := false
	a.dispatchTo(winScopeSettings, func() { ran = true })
	if !ran {
		t.Fatal("dispatchTo fallback did not run the callback")
	}
	a.invalidateWindowScope(winScopeMain)

	var gotScope windowScope
	var gotTitle string
	a.setWindowHooks(windowHooks{
		settingsWin:     func() *mygo.Window { return nil },
		setPlayerTitle:  func(title string) { gotTitle = title },
		dispatchScoped:  func(scope windowScope, fn func()) { gotScope = scope; fn() },
		invalidateScope: func(scope windowScope) { gotScope = scope },
	})

	a.setPlayerWindowTitle("新标题")
	if gotTitle != "新标题" {
		t.Fatalf("setPlayerWindowTitle hook got %q", gotTitle)
	}
	ran = false
	a.dispatchTo(winScopePlayer, func() { ran = true })
	if !ran || gotScope != winScopePlayer {
		t.Fatalf("dispatchTo scope = %v ran=%v, want %v", gotScope, ran, winScopePlayer)
	}
	a.invalidateWindowScope(winScopeQuick)
	if gotScope != winScopeQuick {
		t.Fatalf("invalidateWindowScope scope = %v, want %v", gotScope, winScopeQuick)
	}
	// A hook that returns nil still falls back to the main window (nil here).
	if got := a.settingsWindow(); got != nil {
		t.Fatalf("settingsWindow() = %v, want nil fallback", got)
	}
}

// TestRound58MainProxyClientPool verifies identical proxy configs share one
// transport, the LRU stays bounded, and proxy changes or shutdown release pools.
func TestRound58MainProxyClientPool(t *testing.T) {
	a := &app{settings: defaultUISettings()}
	ch := model.Channel{model.KeyHTTPProxy: "127.0.0.1:7890"}

	c1, err := a.httpClientForChannel(nil, ch)
	if err != nil || c1 == nil {
		t.Fatalf("httpClientForChannel: client=%v err=%v", c1, err)
	}
	c2, err := a.httpClientForChannel(nil, ch)
	if err != nil || c2 == nil {
		t.Fatalf("httpClientForChannel second call: client=%v err=%v", c2, err)
	}
	if c1 != c2 {
		t.Fatal("identical proxy configs must reuse the pooled client")
	}
	if c1.Transport != c2.Transport {
		t.Fatal("identical proxy configs must share the pooled http.Transport")
	}
	if len(a.proxyClients) != 1 {
		t.Fatalf("pool size = %d, want 1", len(a.proxyClients))
	}

	// A different timeout shares the transport instead of allocating another one.
	proxyCfg := source.ProxyConfig{
		UseSystemProxy:  a.settings.useSystemHTTPProxy,
		UseCustomProxy:  true,
		CustomProxyType: "HTTP",
		CustomProxyAddr: "127.0.0.1:7890",
	}
	c3, err := a.pooledHTTPClient(proxyCfg, 3*time.Second)
	if err != nil || c3 == nil {
		t.Fatalf("pooledHTTPClient with timeout: client=%v err=%v", c3, err)
	}
	if c3 == c1 {
		t.Fatal("a different timeout must wrap a distinct client")
	}
	if c3.Transport != c1.Transport {
		t.Fatal("clients with different timeouts must share the pooled transport")
	}

	// The pool never grows past maxPooledProxyClients.
	for i := 0; i < maxPooledProxyClients+4; i++ {
		cfg := source.ProxyConfig{UseCustomProxy: true, CustomProxyType: "HTTP", CustomProxyAddr: fmt.Sprintf("127.0.0.%d:8080", i+1)}
		if _, err := a.pooledHTTPClient(cfg, 0); err != nil {
			t.Fatalf("fill pool entry %d: %v", i, err)
		}
	}
	if len(a.proxyClients) > maxPooledProxyClients {
		t.Fatalf("pool size = %d, want <= %d", len(a.proxyClients), maxPooledProxyClients)
	}

	// Proxy settings change clears the pool.
	a.closePooledProxyClients(false)
	if len(a.proxyClients) != 0 {
		t.Fatalf("pool not cleared on proxy change: %d entries", len(a.proxyClients))
	}

	// Shutdown closes the pool and refuses to retain new clients afterwards.
	a2 := newApp()
	if _, err := a2.httpClientForChannel(nil, ch); err != nil {
		t.Fatalf("seed pooled client: %v", err)
	}
	a2.shutdown()
	if !a2.proxyClientsClosed || len(a2.proxyClients) != 0 {
		t.Fatalf("shutdown pool state closed=%v entries=%d", a2.proxyClientsClosed, len(a2.proxyClients))
	}
	if c, err := a2.httpClientForChannel(nil, ch); err != nil || c == nil {
		t.Fatalf("client after shutdown: %v, err=%v", c, err)
	}
	if len(a2.proxyClients) != 0 {
		t.Fatalf("client retained after shutdown: %d entries", len(a2.proxyClients))
	}
}

// TestRound58MainSidebarPersistDebounce verifies rapid drag frames snapshot but
// never write until the debounce settles, and that flushing persists the newest width.
func TestRound58MainSidebarPersistDebounce(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()

	readWidth := func() float32 {
		raw, ok, err := st.GetSetting(kvKeyUIState)
		if err != nil || !ok {
			return -1
		}
		var dto persistedSettingsDTO
		if err := json.Unmarshal([]byte(raw), &dto); err != nil {
			t.Fatalf("decode ui state: %v", err)
		}
		return dto.SidebarWidth
	}

	a.sidebarWidth = 200
	if err := a.persistUIState(); err != nil {
		t.Fatalf("seed persistUIState: %v", err)
	}
	if got := readWidth(); got != clampSidebarWidth(200) {
		t.Fatalf("seeded width = %v", got)
	}

	// Twenty drag frames in one burst: nothing may reach SQLite yet.
	for i := 0; i < 20; i++ {
		a.sidebarWidth = clampSidebarWidth(float32(210 + i))
		a.scheduleSidebarWidthPersist()
	}
	if got := readWidth(); got != clampSidebarWidth(200) {
		t.Fatalf("drag burst wrote early: width=%v, want %v", got, clampSidebarWidth(200))
	}

	a.flushSidebarWidthPersist(false)
	want := clampSidebarWidth(229)
	if got := readWidth(); got != want {
		t.Fatalf("flush persisted width=%v, want %v", got, want)
	}

	// The timer path still flushes after the idle window.
	a.sidebarWidth = 235
	a.scheduleSidebarWidthPersist()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if readWidth() == clampSidebarWidth(235) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := readWidth(); got != clampSidebarWidth(235) {
		t.Fatalf("debounced width=%v, want %v", got, clampSidebarWidth(235))
	}
}

// TestRound58MainScopedToastRouting verifies notices addressed to Settings do not
// surface over Main, while legacy setNotice stays window-agnostic.
func TestRound58MainScopedToastRouting(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	a.setNoticeFor(winScopeSettings, "设置已保存", false)
	if len(a.pendingToasts) != 0 {
		t.Fatalf("scoped notice leaked into the global queue: %+v", a.pendingToasts)
	}
	if len(a.scopedNotices) != 1 || a.scopedNotices[0].scope != winScopeSettings {
		t.Fatalf("scoped notices = %+v", a.scopedNotices)
	}

	// Rendering the Main window must leave the Settings toast queued.
	ttMain := ui.NewTester(a.view, 900, 640)
	ttMain.Frame()
	if len(a.scopedNotices) != 1 {
		t.Fatalf("main window consumed a settings-scoped toast")
	}
	if ttMain.HasText("设置已保存") {
		t.Fatal("settings-scoped toast rendered in the main window")
	}

	// An explicit main-scope render keeps it too.
	ttMainFlush := ui.NewTester(func(c *ui.Context) { a.renderToastFor(c, winScopeMain) }, 480, 320)
	ttMainFlush.Frame()
	if len(a.scopedNotices) != 1 {
		t.Fatal("main-scope flush consumed the settings-scoped toast")
	}
	if ttMainFlush.HasText("设置已保存") {
		t.Fatal("main-scope flush displayed the settings-scoped toast")
	}

	// The Settings render drains it.
	ttSettings := ui.NewTester(func(c *ui.Context) { a.renderToastFor(c, winScopeSettings) }, 480, 320)
	ttSettings.Frame()
	if len(a.scopedNotices) != 0 {
		t.Fatalf("settings-scope flush left %d notices", len(a.scopedNotices))
	}
	if !ttSettings.HasText("设置已保存") {
		t.Fatalf("settings-scope flush did not display the toast, texts=%v", ttSettings.Texts())
	}

	// Backward compatibility: setNotice still queues globally and shows in Main.
	a.setNotice("全局提示", false)
	if len(a.pendingToasts) != 1 || len(a.scopedNotices) != 0 {
		t.Fatalf("global notice state pending=%d scoped=%d", len(a.pendingToasts), len(a.scopedNotices))
	}
	ttMain.Frame()
	if len(a.pendingToasts) != 0 {
		t.Fatal("main window did not flush the global notice")
	}
	if !ttMain.HasText("全局提示") {
		t.Fatalf("main window did not display the global notice, texts=%v", ttMain.Texts())
	}

	// winScopeAll intentionally keeps the legacy global queue.
	a.setNoticeFor(winScopeAll, "全部提示", false)
	if len(a.pendingToasts) != 1 {
		t.Fatal("winScopeAll must fall back to the global queue")
	}
	a.pendingToasts = nil
}

// TestRound58MainSettingsReloadStopsLiveASR verifies that reloading or resetting
// settings which disable realtime subtitles tears down an active ASR session.
func TestRound58MainSettingsReloadStopsLiveASR(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	cancelled := false
	a.player.subASRCancel = func() { cancelled = true }
	a.player.subSession = &subtitle.LiveASRSession{}
	a.player.subSessionFinite = true
	a.player.subtitleMode = 2
	a.settings.autoRealtimeSubtitle = false
	a.settings.subtitleSelection = "自动"

	a.syncSubtitleRuntimeFromSettings()
	if !cancelled || a.player.subASRCancel != nil || a.player.subSession != nil || a.player.subSessionFinite {
		t.Fatalf("live ASR not stopped: cancelled=%v cancel=%v session=%v", cancelled, a.player.subASRCancel, a.player.subSession)
	}
	if a.player.subtitleMode != 1 {
		t.Fatalf("subtitleMode = %d, want 1 (auto) after disabling realtime", a.player.subtitleMode)
	}

	a.player.subtitleMode = 2
	a.settings.subtitleSelection = "关闭"
	a.syncSubtitleRuntimeFromSettings()
	if a.player.subtitleMode != 0 {
		t.Fatalf("subtitleMode = %d, want 0 when subtitles are off", a.player.subtitleMode)
	}

	// A settings reload through the persisted DTO takes the same transition.
	a2 := newApp()
	defer a2.shutdown()
	a2.player.subASRCancel = func() {}
	a2.player.subSession = &subtitle.LiveASRSession{}
	a2.player.subtitleMode = 2
	dto := a2.toPersistedSettings()
	dto.AutoRealtimeSubtitle = false
	dto.SubtitleSelection = "自动"
	a2.applyPersistedSettings(dto)
	if a2.player.subSession != nil || a2.player.subASRCancel != nil {
		t.Fatalf("applyPersistedSettings left a live ASR session: %+v", a2.player.subSession)
	}
	if a2.player.subtitleMode >= 2 {
		t.Fatalf("subtitleMode = %d, want < 2 after reload disabling realtime", a2.player.subtitleMode)
	}
}

// TestRound58MainMemoryPressurePausesPreviews verifies the high-pressure handler
// cancels preview work, evicts decoded thumbnails, and warns the user.
func TestRound58MainMemoryPressurePausesPreviews(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.previewPaused = false
	a.thumbBitmaps = map[string]*ui.Bitmap{"thumb": nil}

	a.handleMemoryPressure()

	if !a.previewPaused {
		t.Fatal("handleMemoryPressure must pause preview fetching")
	}
	if len(a.thumbBitmaps) != 0 {
		t.Fatalf("thumbnail bitmap cache not evicted: %d entries", len(a.thumbBitmaps))
	}
	found := false
	for _, toast := range a.pendingToasts {
		if strings.Contains(toast.Title, "低内存提醒") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("missing low-memory notice, toasts=%+v", a.pendingToasts)
	}
}

// TestRound58MainToolbarSearchShortcut verifies mod+f focuses the active toolbar
// search and switching to the aggregate-search tab focuses its box.
func TestRound58MainToolbarSearchShortcut(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.activeTab = "home"
	a.sidebarSel = "home"

	tt := ui.NewTester(a.view, 1000, 640)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyF)
	tt.Frame()
	if active, _ := tt.TextInputActive(); !active {
		t.Fatal("mod+f did not focus the home toolbar search")
	}

	if err := tt.Click("搜索"); err != nil {
		t.Fatalf("click sidebar search tab: %v", err)
	}
	tt.Frame()
	tt.Frame()
	if a.activeTab != "search" {
		t.Fatalf("sidebar selection did not switch to search tab: %q", a.activeTab)
	}
	if active, _ := tt.TextInputActive(); !active {
		t.Fatal("aggregate search box did not take focus after switching tabs")
	}
}

// newRound58AuditApp builds a headless app whose player accepts launches
// without opening a native window or touching the network.
func newRound58AuditApp(t *testing.T) *app {
	t.Helper()
	a := newApp()
	t.Cleanup(a.shutdown)
	a.settings.language = "简体中文"
	a.settings.defaultPlayer = "自动 1"
	a.disableVideoOpen = true
	return a
}

// TestRound58MainAuditSidebarPersistSerialized covers P0-1: an explicit save
// supersedes a pending debounced sidebar snapshot (even if that timer callback
// was already queued), and the shutdown flush commits synchronously and seals
// the persistence gate before the store closes.
func TestRound58MainAuditSidebarPersistSerialized(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()

	readDTO := func() persistedSettingsDTO {
		t.Helper()
		raw, ok, err := st.GetSetting(kvKeyUIState)
		if err != nil {
			t.Fatalf("read ui state: %v", err)
		}
		if !ok || strings.TrimSpace(raw) == "" {
			t.Fatal("ui state missing from store")
		}
		var dto persistedSettingsDTO
		if err := json.Unmarshal([]byte(raw), &dto); err != nil {
			t.Fatalf("decode ui state: %v", err)
		}
		return dto
	}

	a.sidebarWidth = 200
	if err := a.persistUIState(); err != nil {
		t.Fatalf("seed persistUIState: %v", err)
	}
	if got := readDTO().SidebarWidth; got != clampSidebarWidth(200) {
		t.Fatalf("seeded width = %v, want %v", got, clampSidebarWidth(200))
	}

	// A drag frame leaves a debounced snapshot pending.
	a.sidebarWidth = 210
	a.scheduleSidebarWidthPersist()
	a.uiPersistMu.Lock()
	staleGen := a.uiPersistGen
	timerPending := a.sidebarPersistTimer != nil
	a.uiPersistMu.Unlock()
	if !timerPending {
		t.Fatal("debounced sidebar timer was not scheduled")
	}

	// A newer explicit save of the live state must supersede that snapshot.
	a.sidebarWidth = 300
	a.collapsed = true
	if err := a.persistUIState(); err != nil {
		t.Fatalf("newer persistUIState: %v", err)
	}
	a.uiPersistMu.Lock()
	timerStillPending := a.sidebarPersistTimer != nil
	a.uiPersistMu.Unlock()
	if timerStillPending {
		t.Fatal("explicit persistUIState must cancel the pending debounce timer")
	}

	// Replaying the stale timer callback (as a goroutine that raced the explicit
	// save would) must not overwrite the newer blob with the stale width.
	a.flushSidebarWidthPersistFor(staleGen)
	got := readDTO()
	if got.SidebarWidth != clampSidebarWidth(300) || !got.SidebarCollapsed {
		t.Fatalf("stale debounce overwrote newer settings: width=%v collapsed=%v", got.SidebarWidth, got.SidebarCollapsed)
	}

	// Shutdown flush writes any pending width before returning, then seals the
	// gate so later drags or explicit saves cannot write after the store closes.
	a.sidebarWidth = 212
	a.scheduleSidebarWidthPersist()
	a.flushSidebarWidthPersist(true)
	if got := readDTO().SidebarWidth; got != clampSidebarWidth(212) {
		t.Fatalf("shutdown flush width = %v, want %v (write did not complete synchronously)", got, clampSidebarWidth(212))
	}

	a.sidebarWidth = 400
	if err := a.persistUIState(); err != nil {
		t.Fatalf("persistUIState after shutdown: %v", err)
	}
	a.scheduleSidebarWidthPersist()
	if got := readDTO().SidebarWidth; got == clampSidebarWidth(400) {
		t.Fatal("persistence gate leaked a write after shutdown flush")
	}
	if !a.isShuttingDown() {
		t.Fatal("flushSidebarWidthPersist(true) must mark the app as shutting down")
	}
}

// TestRound58MainAuditPendingToastQueueBounded covers P0-2: repeated identical
// background errors coalesce (global and per-window queues), and distinct
// notices stay capped with the oldest entries evicted.
func TestRound58MainAuditPendingToastQueueBounded(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	for i := 0; i < 100; i++ {
		a.setBackgroundNotice("后台自动刷新失败：连接超时", true)
	}
	if len(a.pendingToasts) != 1 {
		t.Fatalf("identical background errors did not coalesce: %d queued", len(a.pendingToasts))
	}
	if a.pendingToasts[0].Type != "error" {
		t.Fatalf("coalesced notice type = %q, want error", a.pendingToasts[0].Type)
	}

	a.pendingToasts = nil
	for i := 0; i < 100; i++ {
		a.setBackgroundNoticeFor(winScopeMain, "主窗口自动刷新失败", true)
	}
	if len(a.scopedNotices) != 1 {
		t.Fatalf("identical scoped background errors did not coalesce: %d queued", len(a.scopedNotices))
	}
	if a.scopedNotices[0].scope != winScopeMain {
		t.Fatalf("background notice scope = %v, want Main", a.scopedNotices[0].scope)
	}

	// Distinct notices stay hard-capped with the oldest entries evicted.
	a.pendingToasts = nil
	for i := 0; i < 200; i++ {
		a.setNotice(fmt.Sprintf("后台错误 %d", i), true)
	}
	if len(a.pendingToasts) != maxPendingToasts {
		t.Fatalf("global toast queue = %d entries, want cap %d", len(a.pendingToasts), maxPendingToasts)
	}
	if got := a.pendingToasts[len(a.pendingToasts)-1].Title; got != "后台错误 199" {
		t.Fatalf("newest toast = %q, want 后台错误 199", got)
	}
	if got := a.pendingToasts[0].Title; got != "后台错误 136" {
		t.Fatalf("oldest retained toast = %q, want 后台错误 136 (oldest evicted)", got)
	}

	a.scopedNotices = nil
	for i := 0; i < 200; i++ {
		a.setNoticeFor(winScopeMain, fmt.Sprintf("主窗口错误 %d", i), true)
	}
	if len(a.scopedNotices) != maxScopedNotices {
		t.Fatalf("scoped notice queue = %d entries, want cap %d", len(a.scopedNotices), maxScopedNotices)
	}
	if got := a.scopedNotices[len(a.scopedNotices)-1].toast.Title; got != "主窗口错误 199" {
		t.Fatalf("newest scoped notice = %q, want 主窗口错误 199", got)
	}
}

// TestRound58MainAuditAutoplayDoesNotInheritUnrelatedConfig covers P1-3:
// standalone favorites/recent entries launch with an empty config ID, while a
// config-backed recent entry keeps its stored ConfigID.
func TestRound58MainAuditAutoplayDoesNotInheritUnrelatedConfig(t *testing.T) {
	t.Run("standalone favorite", func(t *testing.T) {
		a := newRound58AuditApp(t)
		a.settings.playOnLaunch = true
		a.settings.launchPlaySource = "favorite"
		active := a.activeConfig()
		if active == nil {
			t.Fatal("demo app must expose an active config")
		}
		// An unrelated active config with a broken proxy must not block a
		// standalone favorite (and must not be recorded as its owner).
		active.ProxyID = "missing-proxy-for-audit"
		a.favorites = []model.Favorite{{
			Key:     "fav-standalone",
			Channel: model.Channel{model.KeyName: "独立收藏", model.KeyURL: "http://example.test/standalone.m3u8"},
		}}

		if !a.maybePlayOnLaunch() {
			t.Fatal("standalone favorite must autoplay despite the unrelated config's proxy")
		}
		if a.player.configID != "" {
			t.Fatalf("standalone favorite inherited unrelated config %q", a.player.configID)
		}
		if a.player.channel == nil || a.player.channel.Name() != "独立收藏" {
			t.Fatalf("player channel = %v, want 独立收藏", a.player.channel)
		}
		if _, err := a.resolveProxyURLForChannel(a.findConfigByID(a.player.configID), a.player.channel); err != nil {
			t.Fatalf("standalone favorite resolved an unrelated proxy: %v", err)
		}
	})

	t.Run("standalone recent keeps empty config id", func(t *testing.T) {
		a := newRound58AuditApp(t)
		a.settings.playOnLaunch = true
		a.settings.launchPlaySource = "recently"
		active := a.activeConfig()
		if active == nil {
			t.Fatal("demo app must expose an active config")
		}
		active.ProxyID = "missing-proxy-for-audit"
		a.recentPlayed = []model.RecentlyPlay{{
			ConfigID: "",
			Channel:  model.Channel{model.KeyName: "独立历史", model.KeyURL: "http://example.test/recent.m3u8"},
		}}

		if !a.maybePlayOnLaunch() {
			t.Fatal("standalone recent entry must autoplay despite the unrelated config's proxy")
		}
		if a.player.configID != "" {
			t.Fatalf("standalone recent entry inherited unrelated config %q", a.player.configID)
		}
	})

	t.Run("config backed recent preserves id", func(t *testing.T) {
		a := newRound58AuditApp(t)
		a.settings.playOnLaunch = true
		a.settings.launchPlaySource = "recently"
		cfg := a.activeConfig()
		if cfg == nil {
			t.Fatal("demo app must expose an active config")
		}
		a.recentPlayed = []model.RecentlyPlay{{
			ConfigID: cfg.ID,
			Channel:  model.Channel{model.KeyName: "配置历史", model.KeyURL: "http://example.test/backed.m3u8"},
		}}

		if !a.maybePlayOnLaunch() {
			t.Fatal("config-backed recent entry must autoplay")
		}
		if a.player.configID != cfg.ID {
			t.Fatalf("player configID = %q, want stored %q", a.player.configID, cfg.ID)
		}
	})
}

// TestRound58MainAuditLaunchIntentWinsOverDeferredAutoplay covers P1-4: an
// explicit cold-start file/URL intent (or any existing player session) stands
// down the deferred startup auto-play.
func TestRound58MainAuditLaunchIntentWinsOverDeferredAutoplay(t *testing.T) {
	a := newRound58AuditApp(t)
	a.settings.playOnLaunch = true
	a.settings.launchPlaySource = "favorite"
	a.favorites = []model.Favorite{{
		Key:     "fav-intent",
		Channel: model.Channel{model.KeyName: "启动收藏", model.KeyURL: "http://example.test/launch.m3u8"},
	}}

	// OnOpenURL/OnOpenFile mark the explicit launch intent before routing.
	a.noteLaunchIntent()
	if a.autoPlayOnLaunchIfIdle() {
		t.Fatal("deferred autoplay overrode an explicit launch intent")
	}
	if a.startupAutoPlayed {
		t.Fatal("suppressed autoplay must not consume the once-only latch")
	}
	if a.player.channel != nil {
		t.Fatalf("suppressed autoplay opened %v", a.player.channel)
	}

	// Without an intent (a fresh cold start) the deferred decision auto-plays.
	aRun := newRound58AuditApp(t)
	aRun.settings.playOnLaunch = true
	aRun.settings.launchPlaySource = "favorite"
	aRun.favorites = a.favorites
	if !aRun.autoPlayOnLaunchIfIdle() {
		t.Fatal("deferred autoplay did not run without an intent")
	}
	if aRun.player.channel == nil || aRun.player.channel.Name() != "启动收藏" {
		t.Fatalf("deferred autoplay channel = %v, want 启动收藏", aRun.player.channel)
	}

	// An existing session (even without the flag) suppresses autoplay.
	a2 := newRound58AuditApp(t)
	a2.settings.playOnLaunch = true
	a2.settings.launchPlaySource = "favorite"
	a2.favorites = a.favorites
	a2.player.sessionActive = true
	if a2.autoPlayOnLaunchIfIdle() {
		t.Fatal("autoplay must not clobber an existing player session")
	}
	if a2.startupAutoPlayed {
		t.Fatal("session-suppressed autoplay must not consume the latch")
	}

	// A player channel set before sessionActive flips is still an explicit launch.
	a3 := newRound58AuditApp(t)
	a3.settings.playOnLaunch = true
	a3.settings.launchPlaySource = "favorite"
	a3.favorites = a.favorites
	a3.player.channel = model.Channel{model.KeyName: "启动中", model.KeyURL: "http://example.test/starting.m3u8"}
	if !a3.hasPlayerSession() {
		t.Fatal("hasPlayerSession must see a pre-session player channel")
	}
	if a3.autoPlayOnLaunchIfIdle() {
		t.Fatal("autoplay must not replace a launch that is still starting")
	}

	// Explicit playback marks the intent too.
	a4 := newRound58AuditApp(t)
	ch := model.Channel{model.KeyName: "手动播放", model.KeyURL: "http://example.test/manual.m3u8"}
	a4.openChannelInPlayer(ch, []model.Channel{ch}, 0)
	if !a4.launchIntentHandled.Load() {
		t.Fatal("explicit playback did not mark the launch intent")
	}
}

// TestRound58MainAuditRefreshFeedbackStaysInMain covers P1-5: refresh completion
// and error feedback is addressed to the Main window that started it, so a
// focused Settings window never consumes it.
func TestRound58MainAuditRefreshFeedbackStaysInMain(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"

	// Favorites refresh (headless, no store) completes with Main-scoped feedback.
	a.refreshFavoritesAsync()
	if len(a.pendingToasts) != 0 {
		t.Fatalf("main refresh feedback leaked into the global queue: %+v", a.pendingToasts)
	}
	if len(a.scopedNotices) != 1 || a.scopedNotices[0].scope != winScopeMain {
		t.Fatalf("favorites refresh notices = %+v, want one Main-scoped notice", a.scopedNotices)
	}

	// A config refresh that fails to resolve its proxy is Main-scoped too.
	bad := &model.Config{
		ID:        "cfg-audit-bad-proxy",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "http://example.test/list.m3u",
		ProxyID:   "missing-audit-proxy",
	}
	a.configs = append(a.configs, bad)
	a.refreshConfigAsync(bad)
	if len(a.pendingToasts) != 0 {
		t.Fatalf("config refresh error leaked into the global queue: %+v", a.pendingToasts)
	}
	foundErr := false
	for _, n := range a.scopedNotices {
		if n.scope == winScopeMain && n.toast.Type == "error" && strings.Contains(n.toast.Title, "刷新失败：") {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("config refresh error not queued for Main: %+v", a.scopedNotices)
	}

	// Settings must leave both Main notices queued and show neither.
	settingsView := ui.NewTester(func(c *ui.Context) { a.renderToastFor(c, winScopeSettings) }, 480, 320)
	settingsView.Frame()
	if len(a.scopedNotices) != 2 {
		t.Fatalf("settings render consumed Main-scoped refresh feedback: %d notices left", len(a.scopedNotices))
	}
	if settingsView.HasText("收藏列表已刷新") || settingsView.HasText("刷新失败：") {
		t.Fatalf("settings displayed Main refresh feedback: %q", settingsView.Texts())
	}

	// Main drains and shows them.
	mainView := ui.NewTester(func(c *ui.Context) { a.renderToastFor(c, winScopeMain) }, 480, 320)
	mainView.Frame()
	if len(a.scopedNotices) != 0 {
		t.Fatalf("main render left %d refresh notices queued", len(a.scopedNotices))
	}
	if !mainView.HasText("收藏列表已刷新") || !mainView.HasText("刷新失败：") {
		t.Fatalf("main render did not display refresh feedback, texts=%q", mainView.Texts())
	}
}

// TestRound58MainAuditNarrowToolbarKeepsBrowserAndSplit covers P1-6: at the
// 720x480 minimum with zero configs, the overflow menu still renders and offers
// the Browser and Split Screen commands hidden by the narrow layout.
func TestRound58MainAuditNarrowToolbarKeepsBrowserAndSplit(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.activeTab = "home"
	a.sidebarSel = "home"
	a.configs = nil
	a.activeConfigID = ""
	// 720 DIP - 240 DIP sidebar = 480 DIP of content, below the 540 DIP threshold.
	a.sidebarWidth = 240
	browserOpens, splitOpens := 0, 0
	a.setWindowHooks(windowHooks{
		openBrowser: func() { browserOpens++ },
		openSplit:   func() { splitOpens++ },
	})

	tt := ui.NewTester(a.view, 720, 480)
	tt.Frame()
	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("open narrow overflow menu without a config: %v", err)
	}
	tt.Frame()
	menu := tt.Menu()
	if !slices.Contains(menu, "嗅探浏览器") || !slices.Contains(menu, "多屏分屏") {
		t.Fatalf("narrow overflow menu = %q, want 嗅探浏览器 and 多屏分屏", menu)
	}
	if err := tt.ChooseMenuItem("嗅探浏览器"); err != nil {
		t.Fatalf("choose browser from overflow menu: %v", err)
	}
	tt.Frame()
	if browserOpens != 1 {
		t.Fatalf("browser opener called %d times, want 1", browserOpens)
	}

	if err := tt.Click("更多操作"); err != nil {
		t.Fatalf("reopen narrow overflow menu: %v", err)
	}
	tt.Frame()
	if err := tt.ChooseMenuItem("多屏分屏"); err != nil {
		t.Fatalf("choose split screen from overflow menu: %v", err)
	}
	tt.Frame()
	if splitOpens != 1 {
		t.Fatalf("split opener called %d times, want 1", splitOpens)
	}
}

// TestRound58MainAuditSidebarCheckmarkFocusContrast covers P1-7: only the config
// row that owns the focused sidebar selection may switch its checkmark to the
// primary foreground; focusing another row keeps the normal accent check.
func TestRound58MainAuditSidebarCheckmarkFocusContrast(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.activeConfigID = "cfg-1"

	a.sidebarSel = "home" // 频道 owns the focused highlight
	if a.sidebarConfigRowOwnsFocus("cfg-1", true) {
		t.Fatal("focus on 频道 must not recolor the active config checkmark")
	}
	a.sidebarSel = "cfg:cfg-2"
	if a.sidebarConfigRowOwnsFocus("cfg-1", true) {
		t.Fatal("focus on another config row must not recolor the active config checkmark")
	}
	a.sidebarSel = "cfg:cfg-1"
	if !a.sidebarConfigRowOwnsFocus("cfg-1", true) {
		t.Fatal("the focused active config row must use the primary foreground")
	}
	if a.sidebarConfigRowOwnsFocus("cfg-2", true) {
		t.Fatal("a non-active row must never use the primary foreground")
	}
	if a.sidebarConfigRowOwnsFocus("cfg-1", false) {
		t.Fatal("an unfocused sidebar must keep the normal accent checkmark")
	}
}

// round58HasHan reports whether s contains a Han character, i.e. an untranslated zh-Hans string
// leaked into a UI string.
func round58HasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

// TestRound58MainM3UExportDialogsLocalizedOnUiThread covers the three M3U export save dialogs:
// the selected-channel, config and favorites exports resolve the dialog's title, default
// filename and filter name in the UI language on the UI thread, before their workers start. A
// language change while the workers wait in the native dialog therefore cannot leak Chinese
// strings, and the race detector sees no worker read of a.settings.
func TestRound58MainM3UExportDialogsLocalizedOnUiThread(t *testing.T) {
	a := newRound58AuditApp(t)
	a.settings.language = "English"

	cfg := &model.Config{
		ID:    "cfg-r58-export",
		Title: "Demo Export",
		Channels: []model.Channel{
			{model.KeyName: "News", model.KeyURL: "http://example.test/news.m3u8"},
			{model.KeyName: "Sports", model.KeyURL: "http://example.test/sports.m3u8"},
		},
	}
	a.configs = []*model.Config{cfg}
	a.favorites = []model.Favorite{{
		Key:     "fav-r58-export",
		Channel: model.Channel{model.KeyName: "Fav", model.KeyURL: "http://example.test/fav.m3u8"},
	}}

	prevSave := a.testSaveM3UDialog
	t.Cleanup(func() { a.testSaveM3UDialog = prevSave })
	optsCh := make(chan mygo.SaveDialogOptions, 3)
	release := make(chan struct{})
	a.testSaveM3UDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		optsCh <- opts
		<-release
		return "", nil // canceled: the workers never build or write a file
	}

	a.exportSelectedChannelsM3UAsync(cfg, cfg.Channels)
	a.exportConfigM3UAsync(cfg)
	a.exportFavoritesM3UAsync()

	opts := make([]mygo.SaveDialogOptions, 0, 3)
	for i := 0; i < 3; i++ {
		select {
		case o := <-optsCh:
			opts = append(opts, o)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 3 export dialogs opened", i)
		}
	}

	// Every string was captured before the workers started: switching the language while they
	// wait in the dialog leaves the captured options alone and races nothing.
	stop := r58afMutateLanguage(&a.settings.language)
	close(release)
	stop()

	want := map[string]struct{ defaultName string }{
		"Export Selected Channels M3U": {"selected-channels.m3u"},
		"Export M3U Playlist":          {"Demo Export.m3u"},
		"Export Favorites List":        {"My Favorites.m3u"},
	}
	seen := make(map[string]bool, len(opts))
	for _, o := range opts {
		spec, ok := want[o.Title]
		if !ok {
			t.Fatalf("save dialog title = %q, want a localized export title", o.Title)
		}
		seen[o.Title] = true
		if o.DefaultPath != spec.defaultName {
			t.Errorf("%s default filename = %q, want %q", o.Title, o.DefaultPath, spec.defaultName)
		}
		if len(o.Filters) != 1 || o.Filters[0].Name != "M3U Playlist" {
			t.Errorf("%s filter = %#v, want one M3U Playlist filter", o.Title, o.Filters)
		}
		for _, s := range []string{o.Title, o.DefaultPath, o.Filters[0].Name} {
			if round58HasHan(s) {
				t.Errorf("save dialog string %q still contains Chinese", s)
			}
		}
	}
	for title := range want {
		if !seen[title] {
			t.Errorf("export dialog %q never opened", title)
		}
	}
}

// TestRound58MainMemoryPressureStopsASRBeforePreviews pins the APTV Ch. 8.6
// order: the live ASR capture (largest transient buffer) must stop before the
// preview manager is asked to cancel work, so the two spikes never stack.
func TestRound58MainMemoryPressureStopsASRBeforePreviews(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.previewPaused = false
	a.thumbBitmaps = map[string]*ui.Bitmap{"thumb": nil}

	pausedDuringASRStop := true
	thumbsDuringASRStop := -1
	a.player.subASRCancel = func() {
		pausedDuringASRStop = a.previewPaused
		thumbsDuringASRStop = len(a.thumbBitmaps)
	}
	a.player.subSession = &subtitle.LiveASRSession{}
	a.player.subSessionFinite = true

	a.handleMemoryPressure()

	if a.player.subASRCancel != nil {
		t.Fatal("handleMemoryPressure must cancel the live ASR session")
	}
	if a.player.subSession != nil || a.player.subSessionFinite {
		t.Fatalf("live ASR session not cleared: %+v", a.player.subSession)
	}
	if pausedDuringASRStop {
		t.Fatal("previews were paused before live ASR stopped (wrong APTV Ch. 8.6 order)")
	}
	if thumbsDuringASRStop != 1 {
		t.Fatalf("thumbnails evicted before live ASR stopped: %d at cancel time", thumbsDuringASRStop)
	}
	if !a.previewPaused || len(a.thumbBitmaps) != 0 {
		t.Fatalf("preview state not released: paused=%v thumbs=%d", a.previewPaused, len(a.thumbBitmaps))
	}
}

// TestRound58MainQuickPlayFingerprintDedup covers APTV Ch. 3.5: history dedupes
// on a URL-normalized fingerprint (never the display name), and legacy records
// loaded from SQLite get a fingerprint backfilled.
func TestRound58MainQuickPlayFingerprintDedup(t *testing.T) {
	// Cosmetic URL variants normalize to one identity; headers/proxies are part
	// of the identity because they can address a different stream.
	base := quickPlayFingerprint("HTTP://Example.TEST:80/live/stream.m3u8?b=2&a=1#frag", "", "", "")
	variant := quickPlayFingerprint("http://example.test/live/stream.m3u8?a=1&b=2", "", "", "")
	if base != variant {
		t.Fatalf("URL variants did not normalize: %q vs %q", base, variant)
	}
	if quickPlayFingerprint("https://example.test/live/stream.m3u8?a=1&b=2", "", "", "") == base {
		t.Fatal("scheme change must not dedupe")
	}
	if quickPlayFingerprint("http://example.test/other.m3u8?a=1&b=2", "", "", "") == base {
		t.Fatal("path change must not dedupe")
	}
	if quickPlayFingerprint("http://example.test/live/stream.m3u8?a=1&b=2", "X-Key: 1", "", "") == base {
		t.Fatal("header change must not dedupe")
	}
	if quickPlayFingerprint("http://example.test/live/stream.m3u8?a=1&b=2", "", "http://proxy.test:8080", "") == base {
		t.Fatal("proxy change must not dedupe")
	}

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	a.settings.language = "简体中文"

	a.recordQuickPlayHistory(quickPlayRecord{Name: "第一次", URL: "HTTP://Example.TEST:80/live/stream.m3u8?b=2&a=1#frag"})
	a.recordQuickPlayHistory(quickPlayRecord{Name: "第二次", URL: "http://example.test/live/stream.m3u8?a=1&b=2"})
	if len(a.quickPlayHistory) != 1 {
		t.Fatalf("normalized duplicate kept %d records, want 1: %+v", len(a.quickPlayHistory), a.quickPlayHistory)
	}
	if a.quickPlayHistory[0].Name != "第二次" {
		t.Fatalf("dedupe must keep the newest record, got %q", a.quickPlayHistory[0].Name)
	}
	if a.quickPlayHistory[0].ID == "" {
		t.Fatal("recorded history entry missing an ID")
	}
	if raw, ok, err := st.GetSetting(kvKeyQuickPlayHist); err != nil || !ok || !strings.Contains(raw, "第二次") {
		t.Fatalf("history not persisted: ok=%v err=%v raw=%q", ok, err, raw)
	}

	// A different header set is a different playback target.
	a.recordQuickPlayHistory(quickPlayRecord{Name: "带请求头", URL: "http://example.test/live/stream.m3u8?a=1&b=2", Headers: "X-Key: 1"})
	if len(a.quickPlayHistory) != 2 {
		t.Fatalf("header-distinct record deduped: %+v", a.quickPlayHistory)
	}
}

// TestRound58MainQuickPlayFingerprintBackfill verifies records saved before the
// fingerprint field existed still dedupe on load, without dropping fields.
func TestRound58MainQuickPlayFingerprintBackfill(t *testing.T) {
	st := openMemoryStore(t)
	legacy := []quickPlayRecord{
		{ID: "qp-old", Name: "旧记录", URL: "HTTP://LEGACY.TEST:80/x.m3u8?b=2&a=1"},
		{ID: "qp-dup", Name: "重复记录", URL: "http://legacy.test/x.m3u8?a=1&b=2"},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy history: %v", err)
	}
	if err := st.SetSetting(kvKeyQuickPlayHist, string(raw)); err != nil {
		t.Fatalf("seed legacy history: %v", err)
	}

	a := newAppWithStore(st)
	defer a.shutdown()
	if len(a.quickPlayHistory) != 1 {
		t.Fatalf("legacy duplicate kept %d records, want 1: %+v", len(a.quickPlayHistory), a.quickPlayHistory)
	}
	got := a.quickPlayHistory[0]
	want := quickPlayFingerprint("http://legacy.test/x.m3u8?a=1&b=2", "", "", "")
	if got.Fingerprint != want {
		t.Fatalf("backfilled fingerprint = %q, want %q", got.Fingerprint, want)
	}
	if got.Name != "旧记录" {
		t.Fatalf("first legacy record not kept: %q", got.Name)
	}
}

// TestRound58MainLocalVideoRecordFields verifies APTV Ch. 3.5's local-video
// metadata (size + resume position) round-trips through JSON and the loader.
func TestRound58MainLocalVideoRecordFields(t *testing.T) {
	rec := localVideoRecord{Name: "电影.mp4", Path: "/media/电影.mp4", FileSizeBytes: 1234567, LastPlaybackPosition: 42.5}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal local video record: %v", err)
	}
	var back localVideoRecord
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal local video record: %v", err)
	}
	if back.FileSizeBytes != rec.FileSizeBytes || back.LastPlaybackPosition != rec.LastPlaybackPosition {
		t.Fatalf("local video fields lost: %+v", back)
	}

	// Zero metadata stays out of the JSON so legacy files keep their shape.
	zeroRaw, err := json.Marshal(localVideoRecord{Name: "a.mp4", Path: "/media/a.mp4"})
	if err != nil {
		t.Fatalf("marshal zero record: %v", err)
	}
	if strings.Contains(string(zeroRaw), "fileSizeBytes") || strings.Contains(string(zeroRaw), "lastPlaybackPosition") {
		t.Fatalf("zero metadata must be omitted: %s", zeroRaw)
	}

	st := openMemoryStore(t)
	hist := []localVideoRecord{
		{Name: "带进度", Path: "/media/resume.mp4", FileSizeBytes: 99, LastPlaybackPosition: 12.25},
	}
	histRaw, err := json.Marshal(hist)
	if err != nil {
		t.Fatalf("marshal history: %v", err)
	}
	if err := st.SetSetting(kvKeyLocalVideoHist, string(histRaw)); err != nil {
		t.Fatalf("seed local video history: %v", err)
	}
	a := newAppWithStore(st)
	defer a.shutdown()
	if len(a.localVideoHistory) != 1 {
		t.Fatalf("loaded %d local video records, want 1", len(a.localVideoHistory))
	}
	if got := a.localVideoHistory[0]; got.FileSizeBytes != 99 || got.LastPlaybackPosition != 12.25 {
		t.Fatalf("loader dropped local video metadata: %+v", got)
	}
}

// TestRound58MainFavoriteLookupFastPathAndMemo covers Perf #3: no favorites
// short-circuits without touching the snapshot machinery, lookups memoize per
// config generation, and revocation invalidates the cache.
func TestRound58MainFavoriteLookupFastPathAndMemo(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := a.activeConfig()
	if cfg == nil || len(cfg.Channels) == 0 {
		t.Fatal("demo app has no active config channels")
	}
	ch := cfg.Channels[0]

	a.favorites = nil
	a.rebuildFavoriteIndex()
	if a.isChannelFavorited(cfg, ch) {
		t.Fatal("empty favorite index reported a favorite")
	}
	if len(a.favoriteLookup) != 0 {
		t.Fatalf("fast path populated the lookup cache: %d entries", len(a.favoriteLookup))
	}

	target := source.SnapshotChannelWithSource(ch, cfg).RecomputeKey()
	a.favoriteKeys = map[string]bool{target: true, "unrelated": true}
	if !a.isChannelFavorited(cfg, ch) {
		t.Fatal("favorited channel not detected")
	}
	if len(a.favoriteLookup) != 1 {
		t.Fatalf("lookup cache entries = %d, want 1", len(a.favoriteLookup))
	}
	// A cache hit must not re-derive from the index.
	delete(a.favoriteKeys, target)
	if !a.isChannelFavorited(cfg, ch) {
		t.Fatal("memoized favorite lost on cache hit")
	}
	// Bumping the favorites generation invalidates the memoized answer.
	a.favoritesRev++
	if a.isChannelFavorited(cfg, ch) {
		t.Fatal("favoritesRev bump must invalidate the lookup cache")
	}
	// reconcile via rebuildFavoriteIndex reflects the new favorite set at once.
	a.favorites = []model.Favorite{{Key: target}}
	a.rebuildFavoriteIndex()
	if !a.isChannelFavorited(cfg, ch) {
		t.Fatal("rebuildFavoriteIndex did not refresh a now-favorited channel")
	}

	// The cache is bounded: hitting the cap clears it instead of growing forever.
	a.favoriteLookup = make(map[favoriteLookupCacheKey]bool, maxFavoriteLookupCache)
	for i := 0; i < maxFavoriteLookupCache; i++ {
		a.favoriteLookup[favoriteLookupCacheKey{chKey: fmt.Sprint(i)}] = false
	}
	a.isChannelFavorited(cfg, ch)
	if len(a.favoriteLookup) >= maxFavoriteLookupCache {
		t.Fatalf("favorite lookup cache not bounded: %d entries", len(a.favoriteLookup))
	}
}

// TestRound58MainToolbarFilterStatsMemo covers Perf #2: the toolbar stats are
// computed once per config generation, not on every frame.
func TestRound58MainToolbarFilterStatsMemo(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	cfg := a.activeConfig()
	if cfg == nil || len(cfg.Channels) == 0 {
		t.Fatal("demo app has no active config channels")
	}

	first := a.toolbarFilterStatsFor(cfg)
	if first.totalVisible != len(cfg.Channels) {
		t.Fatalf("totalVisible = %d, want %d", first.totalVisible, len(cfg.Channels))
	}
	if len(first.opts) < 2 || first.opts[0].value != "" {
		t.Fatalf("filter options missing 全部频道 entry: %+v", first.opts)
	}

	// An in-place edit without a generation bump stays cached (the frame loop
	// must not rescan 20k channels because one row mutated).
	cfg.Channels[0][model.KeyGroupTitle] = "缓存外分组"
	if got := a.toolbarFilterStatsFor(cfg).groupCounts["缓存外分组"]; got != 0 {
		t.Fatalf("uncached group appeared without a rev bump: %d", got)
	}
	// The real mutation paths bump the config revision, which recomputes once.
	a.bumpConfigRev(cfg.ID)
	refreshed := a.toolbarFilterStatsFor(cfg)
	if refreshed.groupCounts["缓存外分组"] != 1 {
		t.Fatalf("group counts not recomputed after bump: %+v", refreshed.groupCounts)
	}

	// Banned groups are excluded from the visible totals.
	banned := cfg.BanCategoryList
	cfg.BanCategoryList = append(append([]string{}, banned...), "缓存外分组")
	a.bumpConfigRev(cfg.ID)
	if got := a.toolbarFilterStatsFor(cfg).groupCounts["缓存外分组"]; got != 0 {
		t.Fatalf("banned group counted as visible: %d", got)
	}
	cfg.BanCategoryList = banned
}

// TestRound58MainForegroundRefreshReport covers APTV Ch. 2.4: returning to the
// foreground flags a stale guide, reports (but cannot start) a guide refresh
// without a live player, and stays idle while another refresh owns the latch.
func TestRound58MainForegroundRefreshReport(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	now := time.Now()

	report := a.handleAppForeground(now)
	if !report.epgStale {
		t.Fatal("a fresh app without a guide cache must report stale EPG")
	}
	if report.epgRefresh {
		t.Fatal("headless app must not claim to start a guide refresh")
	}
	if report.dueRefresh != 0 {
		t.Fatalf("fresh demo configs must not be due: %d", report.dueRefresh)
	}

	a.settings.enableEPG = false
	if a.handleAppForeground(now).epgStale {
		t.Fatal("disabled EPG must not report staleness")
	}
	a.settings.enableEPG = true

	a.busyMessage = "刷新中"
	if got := a.handleAppForeground(now); got != (foregroundRefreshReport{}) {
		t.Fatalf("busy latch must make foreground refresh a no-op: %+v", got)
	}
	a.busyMessage = ""

	// Due auto-refresh configs are counted by the pure helper used by the pass.
	cfg := a.findConfigByID("cfg-3")
	if cfg == nil {
		t.Fatal("demo config cfg-3 missing")
	}
	cfg.AutoRefresh = true
	cfg.UpdatedAt = time.Time{}
	due := a.dueAutoRefreshConfigs(now)
	if !slices.Contains(due, cfg.ID) {
		t.Fatalf("due configs = %v, want %s", due, cfg.ID)
	}
}

// TestRound58MainDesktopShortcuts covers the APTV desktop shortcut layer:
// ⌘1..4 switch visible tabs, ⌘R refreshes the current surface, ⌘B / ⇧⌘M open
// companion windows through their hooks, ⌘N opens the add-config form, and a
// page modal suppresses all of them.
func TestRound58MainDesktopShortcuts(t *testing.T) {
	a := newRound58AuditApp(t)
	tt := ui.NewTester(a.view, 1000, 640)
	tt.Frame()

	tt.Key(ui.Cmd, ui.Key2)
	tt.Frame()
	if a.activeTab != "favorites" {
		t.Fatalf("mod+2 switched to %q, want favorites", a.activeTab)
	}

	tt.Key(ui.Cmd, ui.KeyR)
	tt.Frame()
	found := false
	for _, n := range a.scopedNotices {
		if strings.Contains(n.toast.Title, "收藏列表已刷新") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("mod+R did not refresh favorites: %+v", a.scopedNotices)
	}

	tt.Key(ui.Cmd, ui.Key3)
	tt.Frame()
	if a.activeTab != "configs" {
		t.Fatalf("mod+3 switched to %q, want configs", a.activeTab)
	}

	browserOpened := false
	a.openBrowserFn = func() { browserOpened = true }
	tt.Key(ui.Cmd, ui.KeyB)
	tt.Frame()
	if !browserOpened {
		t.Fatal("mod+B did not open the browser window hook")
	}

	splitOpened := false
	a.openSplitFn = func() { splitOpened = true }
	tt.Key(ui.Cmd|ui.Shift, ui.KeyM)
	tt.Frame()
	if !splitOpened {
		t.Fatal("mod+shift+M did not open the split window hook")
	}

	tt.Key(ui.Cmd, ui.Key1)
	tt.Frame()
	if a.activeTab != "home" {
		t.Fatalf("mod+1 switched to %q, want home", a.activeTab)
	}

	tt.Key(ui.Cmd, ui.KeyN)
	tt.Frame()
	if !a.addModalOpen {
		t.Fatal("mod+N did not open the add-config form")
	}

	// The open page modal owns the keys: tab switching and companion windows
	// must not fire underneath it.
	tt.Key(ui.Cmd, ui.Key3)
	tt.Frame()
	if a.activeTab != "home" {
		t.Fatalf("modal did not guard mod+3: activeTab=%q", a.activeTab)
	}
	browserOpened = false
	tt.Key(ui.Cmd, ui.KeyB)
	tt.Frame()
	if browserOpened {
		t.Fatal("modal did not guard mod+B")
	}

	a.closeAddConfigModal()
	tt.Frame()
	tt.Key(ui.Cmd, ui.Key3)
	tt.Frame()
	if a.activeTab != "configs" {
		t.Fatalf("after closing the modal mod+3 switched to %q, want configs", a.activeTab)
	}
}
