package main

import (
	"math/bits"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/browser"
	"binggantv/internal/player"
)

// walkthroughSplitTester mounts the split window itself so the test can read the
// window's signal projection beside the canonical split state.
func walkthroughSplitTester(t *testing.T, a *app, width, height float32) (*ui.Tester, *windowSignals) {
	t.Helper()
	var ws *windowSignals
	view := func() {
		a.mountWindowUI(windowSplit, func(w *windowSignals) {
			ws = w
			a.mountSplit(w)
		})()
	}
	tt := newUITester(t, view, width, height)
	if ws == nil {
		t.Fatal("split window signals were not mounted")
	}
	return tt, ws
}

// walkthroughRevision reads the app-wide revision of one change bit.
func walkthroughRevision(t *testing.T, a *app, change uiChange) uint64 {
	t.Helper()
	rev := a.ensureRevisionSignal()
	return rev.Peek()[bits.TrailingZeros32(uint32(change))]
}

// TestWalkthroughSplitSecondaryReleaseDoesNotSwap covers the split tile drag:
// a secondary-button release during a primary drag must not complete the drop,
// while a plain primary drag still swaps the tiles.
func TestWalkthroughSplitSecondaryReleaseDoesNotSwap(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	ch1 := splitNativeTestChannel("拖拽一号", 1)
	ch2 := splitNativeTestChannel("拖拽二号", 2)
	s.slots[0] = splitSlot{channel: &ch1, title: ch1.Name()}
	s.slots[1] = splitSlot{channel: &ch2, title: ch2.Name()}

	view, _ := walkthroughSplitTester(t, a, 960, 600)
	view.Frame()
	r0, ok := view.Find("画面 1")
	if !ok {
		t.Fatalf("tile 1 not found: %q", view.Texts())
	}
	r1, ok := view.Find("画面 2")
	if !ok {
		t.Fatalf("tile 2 not found: %q", view.Texts())
	}
	from := ui.Point{X: r0.X + 20, Y: r0.Y + 20}
	to := ui.Point{X: r1.X + 20, Y: r1.Y + 20}

	// Start a primary drag from tile 1, move over tile 2, then right-click and
	// release the secondary button while the primary button is still held.
	view.PressButton(from, 0, 1)
	view.MoveTo(ui.Point{X: (from.X + to.X) / 2, Y: (from.Y + to.Y) / 2})
	view.MoveTo(to)
	view.PressButton(to, 1, 1)
	view.ReleaseButton(to, 1)
	view.Frame()
	if got := s.slots[0].channel.Name(); got != ch1.Name() {
		t.Fatalf("secondary release swapped tile 1: got %q, want %q", got, ch1.Name())
	}
	if got := s.slots[1].channel.Name(); got != ch2.Name() {
		t.Fatalf("secondary release swapped tile 2: got %q, want %q", got, ch2.Name())
	}
	// Let go of the primary button: the suppressed drop must stay suppressed.
	view.ReleaseButton(to, 0)
	view.Frame()
	if got := s.slots[0].channel.Name(); got != ch1.Name() {
		t.Fatalf("primary release after a suppressed drag swapped tile 1: got %q", got)
	}

	// A drag of the primary button alone still swaps.
	view.Drag(from, to)
	view.Frame()
	if got := s.slots[0].channel.Name(); got != ch2.Name() {
		t.Fatalf("primary drag did not swap: tile 1 holds %q, want %q", got, ch2.Name())
	}
	if got := s.slots[1].channel.Name(); got != ch1.Name() {
		t.Fatalf("primary drag did not swap: tile 2 holds %q, want %q", got, ch1.Name())
	}
}

// TestWalkthroughSplitPauseOthersTogglePublishes covers the zoom bar's
// "暂停后台画面" chip: flipping the canonical toggle on every path must
// republish so the chip's bound signal follows.
func TestWalkthroughSplitPauseOthersTogglePublishes(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	ch := splitNativeTestChannel("暂停后台", 1)
	s.slots[0] = splitSlot{channel: &ch, title: ch.Name()}

	view, ws := walkthroughSplitTester(t, a, 960, 600)
	view.Frame()

	// Unzoomed: the toggle used to return before publishing.
	a.toggleSplitPauseOthersOnZoom(s)
	view.Frame()
	if !s.pauseOthersOnZoom {
		t.Fatal("toggle did not flip the canonical pauseOthersOnZoom")
	}
	if !ws.split.pauseOthersOnZoom.Peek() {
		t.Fatal("unzoomed toggle did not publish: the chip still reads the old state")
	}

	// Zoomed on: the pause path used to return before publishing.
	if !a.enterSplitZoom(s, 0) {
		t.Fatal("enterSplitZoom(0) failed")
	}
	view.Frame()
	a.toggleSplitPauseOthersOnZoom(s)
	view.Frame()
	if s.pauseOthersOnZoom {
		t.Fatal("zoomed toggle did not turn background pause off")
	}
	if ws.split.pauseOthersOnZoom.Peek() {
		t.Fatal("zoomed toggle did not publish: the chip still reads the old state")
	}

	// The chip itself drives the canonical toggle.
	if err := view.Click("暂停后台画面"); err != nil {
		t.Fatalf("click 暂停后台画面: %v", err)
	}
	view.Frame()
	if !s.pauseOthersOnZoom {
		t.Fatal("chip click did not flip the canonical pauseOthersOnZoom")
	}
	if !ws.split.pauseOthersOnZoom.Peek() {
		t.Fatal("chip click did not publish the pauseOthersOnZoom signal")
	}
}

// TestWalkthroughSplitNarrowLayoutLabelFollowsProjection covers the narrow
// toolbar's layout button: its label must follow the window's layout signal,
// not the canonical field read at build time.
func TestWalkthroughSplitNarrowLayoutLabelFollowsProjection(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid

	view, _ := walkthroughSplitTester(t, a, 800, 600)
	view.Frame()
	if !view.HasText("4分屏") {
		t.Fatalf("narrow layout button missing its label: %q", view.Texts())
	}
	a.setSplitLayoutMode(splitLayout3x3)
	view.Frame()
	if !view.HasText("9分屏") {
		t.Fatalf("narrow layout label did not follow the layout change: %q", view.Texts())
	}
	if view.HasText("4分屏") {
		t.Fatalf("narrow layout label kept the old mode: %q", view.Texts())
	}
}

// TestWalkthroughSplitSwapWithMainPublishesActiveSlot covers the unzoomed
// "swap with main" path: the active-slot signal must follow the focus reset.
func TestWalkthroughSplitSwapWithMainPublishesActiveSlot(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	ch1 := splitNativeTestChannel("主画面", 1)
	ch2 := splitNativeTestChannel("次画面", 2)
	s.slots[0] = splitSlot{channel: &ch1, title: ch1.Name()}
	s.slots[1] = splitSlot{channel: &ch2, title: ch2.Name()}
	s.activeSlot = 0

	view, ws := walkthroughSplitTester(t, a, 960, 600)
	view.Frame()
	a.swapSplitSlotWithMain(1)
	view.Frame()
	if s.activeSlot != 0 {
		t.Fatalf("activeSlot after swap-with-main = %d, want 0", s.activeSlot)
	}
	if got := ws.split.activeSlot.Peek(); got != 0 {
		t.Fatalf("active-slot signal after swap-with-main = %d, want the published 0", got)
	}
	if got := s.slots[0].channel.Name(); got != ch2.Name() {
		t.Fatalf("swap did not move the former tile 2 into the main slot: %q", got)
	}
}

// TestWalkthroughSplitHealthTickSkipsUnchangedLayout covers the 1s health poll:
// a tick that changes no layout state must not advance the layout revision,
// and the presets comparator keeps an unchanged cache from notifying.
func TestWalkthroughSplitHealthTickSkipsUnchangedLayout(t *testing.T) {
	a := splitNativeTestApp(t)
	s := a.splitState()
	s.layoutMode = splitLayoutGrid
	a.settings.splitLayoutMode = splitLayoutGrid
	ch := splitNativeTestChannel("健康巡检", 1)
	fake := newFakeNativePlayerSurface("test-native")
	s.slots[0] = splitSlot{
		channel:    &ch,
		title:      ch.Name(),
		startID:    nextSplitStartID(),
		nativeSurf: fake,
		nativeSnap: player.BackendSnapshot{State: "playing"},
	}

	view, _ := walkthroughSplitTester(t, a, 960, 600)
	view.Frame()
	layoutBefore := walkthroughRevision(t, a, changeSplitLayout)
	tilesBefore := walkthroughRevision(t, a, changeSplitTiles)
	view.Advance(splitLivePollInterval)
	tilesAfter := walkthroughRevision(t, a, changeSplitTiles)
	if tilesAfter == tilesBefore {
		t.Fatal("health tick did not publish the tiles")
	}
	if got := walkthroughRevision(t, a, changeSplitLayout); got != layoutBefore {
		t.Fatalf("health tick republished an unchanged layout: %d -> %d", layoutBefore, got)
	}

	// A tick that leaves the layout alone republishes only the tiles.
	s.activeSlot = 1
	s.pauseOthersOnZoom = true
	tilesBeforeSecond := walkthroughRevision(t, a, changeSplitTiles)
	view.Advance(splitLivePollInterval)
	if walkthroughRevision(t, a, changeSplitTiles) == tilesBeforeSecond {
		t.Fatal("the next health tick did not run")
	}
	if got := walkthroughRevision(t, a, changeSplitLayout); got != layoutBefore {
		t.Fatalf("health tick republished the layout for no tick-side change: %d -> %d", layoutBefore, got)
	}
	// The layout projection still follows an explicit setter's publish.
	a.toggleSplitGlobalMute()
	if got := walkthroughRevision(t, a, changeSplitLayout); got == layoutBefore {
		t.Fatal("explicit layout publishes were suppressed")
	}

	same := []splitPreset{{
		ID: "p1", Name: "预设", LayoutMode: splitLayoutGrid, ActiveSlot: 0, UpdatedAt: 7,
		Slots: []splitPresetSlotRef{{Slot: 0, ChannelKey: "k1", DisplayName: "一"}},
	}}
	clone := append([]splitPreset(nil), same...)
	clone[0].Slots = append([]splitPresetSlotRef(nil), same[0].Slots...)
	if !splitPresetsEqual(same, clone) {
		t.Fatal("splitPresetsEqual rejected an equal cache")
	}
	moved := clone[0]
	moved.Slots[0].ChannelKey = "k2"
	if splitPresetsEqual(same, []splitPreset{moved}) {
		t.Fatal("splitPresetsEqual accepted a changed slot reference")
	}
}

// TestWalkthroughBrowserSnifferFilterPillsFilterImmediately covers the sniffer
// drawer's filter pills: choosing one must re-filter the streams already
// collected, without waiting for the next capture.
func TestWalkthroughBrowserSnifferFilterPillsFilterImmediately(t *testing.T) {
	a := newApp()
	t.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	st.showSniffer = true
	tab := st.activeTab()
	const primaryURL = "https://cdn.example/primary/master.m3u8"
	const backupURL = "https://cdn.example/backup/seg.ts"
	tab.collector.Add(browser.SniffedStream{URL: primaryURL, Format: "hls", Kind: browser.StreamPrimary})
	tab.collector.Add(browser.SniffedStream{URL: backupURL, Format: "ts", Kind: browser.StreamBackup})

	tt := newUITester(t, a.browserWindowView, 1120, 720)
	tt.Frame()
	if !tt.HasText(primaryURL) || !tt.HasText(backupURL) {
		t.Fatalf("sniffer drawer missing streams: %q", tt.Texts())
	}

	if err := tt.Click("备用线路"); err != nil {
		t.Fatalf("click 备用线路: %v", err)
	}
	tt.Frame()
	if st.snifferFilter != "backup" {
		t.Fatalf("snifferFilter = %q, want backup", st.snifferFilter)
	}
	if tt.HasText(primaryURL) {
		t.Fatal("filter pill did not filter: the primary stream is still listed")
	}
	if !tt.HasText(backupURL) {
		t.Fatalf("filter pill hid the backup stream: %q", tt.Texts())
	}
	// The home page also shows a "全部" button, so switch filters through the
	// other pill instead.
	if err := tt.Click("当前视频源"); err != nil {
		t.Fatalf("click 当前视频源: %v", err)
	}
	tt.Frame()
	if !tt.HasText(primaryURL) {
		t.Fatalf("the primary filter hid the primary stream: %q", tt.Texts())
	}
	if tt.HasText(backupURL) {
		t.Fatal("the primary filter left the backup stream listed")
	}
}

// TestWalkthroughBrowserSnifferDrawerFollowsActiveTab covers the drawer's
// "立即嗅探" state: switching from a start-page tab to a live page must enable
// it without remounting the drawer.
func TestWalkthroughBrowserSnifferDrawerFollowsActiveTab(t *testing.T) {
	a := newApp()
	t.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	a.browserEnsureTab(st)
	st.mu.Lock()
	first := st.activeTabLocked()
	second := newBrowserTab()
	st.tabs = append(st.tabs, second)
	st.activeTabID = first.id
	st.showSniffer = true
	st.mu.Unlock()
	first.url = ""

	tt := newUITester(t, a.browserWindowView, 1120, 720)
	tt.Frame()
	info, ok := tt.AccessNamed("立即嗅探")
	if !ok {
		t.Fatalf("立即嗅探 missing: %q", tt.Texts())
	}
	if !info.Disabled {
		t.Fatal("立即嗅探 is enabled on a start page")
	}

	second.url = "https://two.example/live"
	a.browserActivateTab(st, second.id)
	tt.Frame()
	info, ok = tt.AccessNamed("立即嗅探")
	if !ok {
		t.Fatalf("立即嗅探 missing after the tab switch: %q", tt.Texts())
	}
	if info.Disabled {
		t.Fatal("立即嗅探 stayed disabled after switching to a live tab")
	}
}

// TestWalkthroughBrowserPreviewCardFollowsActiveTab covers the headless preview
// card: switching between two view-less tabs must show the new tab and retry it.
func TestWalkthroughBrowserPreviewCardFollowsActiveTab(t *testing.T) {
	a := newApp()
	t.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	a.browserEnsureTab(st)
	st.mu.Lock()
	first := st.activeTabLocked()
	second := newBrowserTab()
	st.tabs = append(st.tabs, second)
	st.activeTabID = first.id
	st.mu.Unlock()
	const firstURL = "https://one.example/page"
	const secondURL = "https://two.example/page"
	first.url = firstURL
	first.title = "Tab One"
	second.url = secondURL
	second.title = "Tab Two"

	tt := newUITester(t, a.browserWindowView, 1120, 720)
	tt.Frame()
	if !tt.HasText(firstURL) {
		t.Fatalf("preview card missing the first tab: %q", tt.Texts())
	}
	a.browserActivateTab(st, second.id)
	tt.Frame()
	if tt.HasText(firstURL) {
		t.Fatalf("preview card still shows the previous tab: %q", tt.Texts())
	}
	if !tt.HasText(secondURL) {
		t.Fatalf("preview card missing the second tab: %q", tt.Texts())
	}

	if err := tt.Click("重试"); err != nil {
		t.Fatalf("click 重试: %v", err)
	}
	tt.Frame()
	if !strings.Contains(second.addressInput, "two.example") {
		t.Fatalf("retry loaded %q for the second tab, want its own address", second.addressInput)
	}
	if first.addressInput != "" {
		t.Fatalf("retry reloaded the inactive first tab: address %q", first.addressInput)
	}
}

// TestWalkthroughBrowserCustomUAErrorKeepsDraft covers the UA popover: a
// rejected custom User-Agent must leave the typed draft and the tab-only
// choice in place.
func TestWalkthroughBrowserCustomUAErrorKeepsDraft(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	tt := newUITester(t, a.browserWindowView, 1120, 720)
	tt.Frame()
	tt.Key(ui.Cmd|ui.Shift, ui.KeyU)
	tt.Frame()
	if !st.uaPopoverOpen {
		t.Fatal("Cmd+Shift+U did not open the UA popover")
	}
	if err := tt.Click("自定义 UA"); err != nil {
		t.Fatalf("select the custom preset: %v", err)
	}
	tt.Frame()
	draft := strings.Repeat("A", 520) // longer than MaxCustomUALen: rejected
	tt.Type(draft)
	tt.Frame()
	if err := tt.Click("仅应用于当前标签页"); err != nil {
		t.Fatalf("click 仅应用于当前标签页: %v", err)
	}
	tt.Frame()
	rt := st.mountedUI()
	if rt == nil {
		t.Fatal("browser UI is not mounted")
	}
	if !rt.uaDraftTabOnly.Peek() {
		t.Fatal("the tab-only box did not turn on")
	}
	if err := tt.Click("应用并刷新"); err != nil {
		t.Fatalf("click 应用并刷新: %v", err)
	}
	tt.Frame()
	if st.uaDraftErr == "" {
		t.Fatalf("an over-long User-Agent was not rejected: %q", tt.Texts())
	}
	if got := rt.uaDraftCustom.Peek(); got != draft {
		t.Fatalf("validation error overwrote the draft: %d bytes, want %d", len(got), len(draft))
	}
	if !rt.uaDraftTabOnly.Peek() {
		t.Fatal("validation error cleared the tab-only choice")
	}
	if info, ok := tt.AccessByRole(ui.RoleTextField, "自定义 UA"); !ok || info.Value != draft {
		t.Fatalf("custom UA field lost the draft: (%v, %q)", ok, info.Value)
	}
}

// TestWalkthroughBrowserSnifferCardsFollowEnrichment covers the sniffer card
// comparator: an in-place enrichment under the same key must count as a change.
func TestWalkthroughBrowserSnifferCardsFollowEnrichment(t *testing.T) {
	base := browser.SniffedStream{
		URL: "https://cdn.example/master.m3u8", Format: "hls",
		Kind: browser.StreamPrimary, MediaMode: "live",
	}
	before := []browserSnifferCard{{key: "k", stream: base}}
	after := []browserSnifferCard{{key: "k", stream: base}}
	if !sameBrowserSnifferCards(before, after) {
		t.Fatal("equal cards reported a change")
	}
	enriched := base
	enriched.Quality = "1080P"
	enriched.MediaMode = "vod"
	enriched.DurationSec = 95
	enriched.AudioURL = "https://cdn.example/audio.m4a"
	if sameBrowserSnifferCards(before, []browserSnifferCard{{key: "k", stream: enriched}}) {
		t.Fatal("in-place enrichment under the same key was not detected")
	}
}

// TestWalkthroughBrowserClosedTabUIProjectionPruned covers the per-tab signal
// map: the projection of a closed tab must not stay behind.
func TestWalkthroughBrowserClosedTabUIProjectionPruned(t *testing.T) {
	a := newApp()
	t.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	a.browserEnsureTab(st)
	st.mu.Lock()
	first := st.activeTabLocked()
	second := newBrowserTab()
	st.tabs = append(st.tabs, second)
	st.mu.Unlock()

	tt := newUITester(t, a.browserWindowView, 1120, 720)
	tt.Frame()
	rt := st.mountedUI()
	if rt == nil {
		t.Fatal("browser UI is not mounted")
	}
	if _, ok := rt.tabUIs[second.id]; !ok {
		t.Fatal("second tab has no projection before it closes")
	}
	a.browserCloseTab(st, second.id)
	tt.Frame()
	if _, ok := rt.tabUIs[second.id]; ok {
		t.Fatal("closed tab kept its signal projection")
	}
	if _, ok := rt.tabUIs[first.id]; !ok {
		t.Fatal("pruning dropped the open tab's projection")
	}
}

// TestWalkthroughQuickPlayNameSurvivesFieldEdits covers the channel-name input:
// typing a name and then editing another field must keep the typed name.
func TestWalkthroughQuickPlayNameSurvivesFieldEdits(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	tt := newUITester(t, a.quickPlayWindowView, 760, 620)
	tt.Frame()
	if err := tt.Click("频道名称"); err != nil {
		t.Fatalf("focus 频道名称: %v", err)
	}
	tt.Frame()
	tt.Type("我的频道")
	tt.Frame()
	if a.quickPlayName != "我的频道" {
		t.Fatalf("name edit did not commit: %q", a.quickPlayName)
	}
	// Another field commits and republishes the form; the name must survive.
	if err := tt.Click("HTTP 请求头"); err != nil {
		t.Fatalf("focus HTTP 请求头: %v", err)
	}
	tt.Frame()
	tt.Type("X-Test: 1")
	tt.Frame()
	if a.quickPlayName != "我的频道" {
		t.Fatalf("editing the headers dropped the channel name: %q", a.quickPlayName)
	}
	if info, ok := tt.AccessByRole(ui.RoleTextField, "频道名称"); !ok || info.Value != "我的频道" {
		t.Fatalf("form field lost the typed name: (%v, %q)", ok, info.Value)
	}
}

// TestWalkthroughQuickPlayImportPlaylistPublishesPrefilledForm covers the
// subscription banner: importing a playlist fills the config form and must
// republish it once the fields are in place.
func TestWalkthroughQuickPlayImportPlaylistPublishesPrefilledForm(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.ensureRevisionSignal()
	const playlistURL = "https://iptv.example/list.m3u8"
	before := walkthroughRevision(t, a, changeModal)
	a.importQuickPlayPlaylist(playlistURL)
	if !a.addModalOpen {
		t.Fatal("import did not open the config form")
	}
	if a.formURL != playlistURL {
		t.Fatalf("form URL = %q, want %q", a.formURL, playlistURL)
	}
	if got := walkthroughRevision(t, a, changeModal); got < before+2 {
		t.Fatalf("import published changeModal %d times, want the open and the prefill", got-before)
	}
}

// TestWalkthroughScanEnhancedCheckboxFollowsMode covers the scanner's enhanced
// checkbox: it must follow the canonical mode through the projection.
func TestWalkthroughScanEnhancedCheckboxFollowsMode(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.scanAdvancedOpen = true
	a.scanMode = 0
	const label = "增强模式（支持组播/RTSP 探测与分辨率/编码识别）"
	tt := newUITester(t, a.scanWindowView, 960, 640)
	tt.Frame()
	if !tt.HasText(label) {
		t.Fatalf("enhanced checkbox missing: %q", tt.Texts())
	}
	if tt.Checked(label) {
		t.Fatal("enhanced checkbox checked while scanMode is 0")
	}
	a.scanMode = 1
	a.publishUI(changeScan)
	tt.Frame()
	if !tt.Checked(label) {
		t.Fatal("enhanced checkbox did not follow the projected mode")
	}
	if err := tt.Click(label); err != nil {
		t.Fatalf("click the enhanced checkbox: %v", err)
	}
	tt.Frame()
	if a.scanMode != 0 {
		t.Fatalf("clicking the checkbox set scanMode = %d, want 0", a.scanMode)
	}
	if tt.Checked(label) {
		t.Fatal("enhanced checkbox stayed checked after the click")
	}
}

// TestWalkthroughLocalizedFieldLabels covers the resolved-locale field labels of
// the Quick Play and Scan forms.
func TestWalkthroughLocalizedFieldLabels(t *testing.T) {
	a := newApp()
	a.settings.language = "Русский"
	qp := newUITester(t, a.quickPlayWindowView, 760, 620)
	qp.Frame()
	for _, want := range []string{"URL потока *", "Название канала", "Заголовки HTTP", "HTTP-прокси", "Прокси SOCKS5"} {
		if !qp.HasText(want) {
			t.Fatalf("quick play label %q missing: %q", want, qp.Texts())
		}
	}

	b := newApp()
	b.settings.language = "Русский"
	b.scanAdvancedOpen = true
	scan := newUITester(t, b.scanWindowView, 960, 640)
	scan.Frame()
	for _, want := range []string{"Одновременные запросы", "Тайм-аут (с)"} {
		if !scan.HasText(want) {
			t.Fatalf("scan label %q missing: %q", want, scan.Texts())
		}
	}
}
