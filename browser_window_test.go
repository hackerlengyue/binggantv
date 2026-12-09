package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

func TestBrowserChannelForStreamPreservesCrossOriginOriginHeader(t *testing.T) {
	tr := i18n.Translator("en")

	// Cross-origin sniffed stream with Referrer-Policy: no-referrer omits Referer
	// but still preserves verified Origin in KeyHTTPHeader and round-trips through M3U export/parse.
	streams := browser.ParseSniffedJSON(
		`[{"url":"https://cdn.example.net/live/hls.m3u8","top":true,"refPolicy":"no-referrer"}]`,
		"https://player.example.com/watch/42",
		"Live Channel",
		"CustomBrowser/1.0",
	)
	if len(streams) != 1 {
		t.Fatalf("parsed %d streams, want 1", len(streams))
	}
	ch := browserChannelForStream(streams[0], tr)
	if got := ch[model.KeyHTTPReferrer]; got != "" {
		t.Fatalf("KeyHTTPReferrer = %q, want empty under no-referrer", got)
	}
	if got := ch[model.KeyHTTPHeader]; got != "Origin: https://player.example.com" {
		t.Fatalf("KeyHTTPHeader = %q, want %q", got, "Origin: https://player.example.com")
	}

	// Verify M3U export & re-parse preserves the Origin header cleanly.
	exported, n, skipped := m3u.ExportM3UWithStats(&model.PlaylistResult{Channels: []model.Channel{ch}})
	if n != 1 || skipped != 0 {
		t.Fatalf("ExportM3UWithStats = (%d, %d), want (1, 0)", n, skipped)
	}
	if !strings.Contains(exported, "Origin: https://player.example.com") {
		t.Fatalf("exported M3U dropped Origin header:\n%s", exported)
	}
	reparsed, err := m3u.ParseString(exported)
	if err != nil {
		t.Fatalf("m3u.Parse exported playlist failed: %v", err)
	}
	if len(reparsed.Channels) != 1 || reparsed.Channels[0][model.KeyHTTPHeader] != "Origin: https://player.example.com" {
		t.Fatalf("reparsed KeyHTTPHeader = %q, want %q", reparsed.Channels[0][model.KeyHTTPHeader], "Origin: https://player.example.com")
	}

	// Same-origin sniffed stream omits redundant Origin header.
	sameOrigin := browser.ParseSniffedJSON(
		`[{"url":"https://player.example.com/hls/live.m3u8","top":true}]`,
		"https://player.example.com/watch/42",
		"Same Origin",
		"CustomBrowser/1.0",
	)
	if len(sameOrigin) != 1 {
		t.Fatalf("parsed %d same-origin streams, want 1", len(sameOrigin))
	}
	sameCh := browserChannelForStream(sameOrigin[0], tr)
	if got := sameCh[model.KeyHTTPHeader]; got != "" {
		t.Fatalf("same-origin KeyHTTPHeader = %q, want empty", got)
	}
}

func TestBrowserHistoryAndUAPopoverSurfaceFocus(t *testing.T) {
	a, st, tab := wave20LaneBBrowser(t)
	host := &mygo.Window{}
	st.mu.Lock()
	st.hostWin = host
	st.mu.Unlock()

	origSurface := browserSurfaceFocus
	var focusedWins []*mygo.Window
	browserSurfaceFocus = func(win *mygo.Window) {
		focusedWins = append(focusedWins, win)
	}
	t.Cleanup(func() { browserSurfaceFocus = origSurface })

	// Opening History drawer must reclaim native surface focus; closing does not need to.
	a.browserToggleHistoryDrawer(st)
	if len(focusedWins) != 1 || focusedWins[0] != host {
		t.Fatalf("opening History drawer called browserSurfaceFocus %d times (%v), want 1 call with host", len(focusedWins), focusedWins)
	}
	a.browserToggleHistoryDrawer(st)
	if len(focusedWins) != 1 {
		t.Fatalf("closing History drawer unexpectedly called browserSurfaceFocus (%d)", len(focusedWins))
	}

	// Opening UA popover must reclaim native surface focus.
	a.browserToggleUAPopover(st, tab)
	if len(focusedWins) != 2 || focusedWins[1] != host {
		t.Fatalf("opening UA popover called browserSurfaceFocus %d times (%v), want 2 calls with host", len(focusedWins), focusedWins)
	}
	a.browserToggleUAPopover(st, tab)
	if len(focusedWins) != 2 {
		t.Fatalf("closing UA popover unexpectedly called browserSurfaceFocus (%d)", len(focusedWins))
	}
}

func TestBrowserHistorySearchBarEscapeTwoStep(t *testing.T) {
	a, st, _ := wave20LaneBBrowser(t)
	st.mu.Lock()
	st.hostWin = &mygo.Window{}
	st.mu.Unlock()

	origSurface := browserSurfaceFocus
	browserSurfaceFocus = func(*mygo.Window) {}
	t.Cleanup(func() { browserSurfaceFocus = origSurface })

	view := newUITester(t, a.browserWindowView, 1080, 720)
	view.Frame()

	// Open History drawer via Cmd+Y.
	view.Key(ui.Cmd, ui.KeyY)
	view.Frame()

	st.mu.Lock()
	open := st.showHistory
	st.mu.Unlock()
	if !open {
		t.Fatal("History drawer did not open on Cmd+Y")
	}

	// Type a search query into the History SearchBar.
	view.Type("cctv")
	view.Frame()

	st.mu.Lock()
	q := st.historyQuery
	st.mu.Unlock()
	if q != "cctv" {
		t.Fatalf("historyQuery = %q, want %q", q, "cctv")
	}

	// First Escape must clear the non-empty query and keep the History drawer open.
	view.Key(0, ui.KeyEscape)
	view.Frame()

	st.mu.Lock()
	q = st.historyQuery
	open = st.showHistory
	st.mu.Unlock()
	if q != "" {
		t.Fatalf("first Escape left historyQuery = %q, want empty", q)
	}
	if !open {
		t.Fatal("first Escape closed History drawer instead of only clearing query")
	}

	// Second Escape (with empty query) must close the History drawer.
	view.Key(0, ui.KeyEscape)
	view.Frame()

	st.mu.Lock()
	open = st.showHistory
	st.mu.Unlock()
	if open {
		t.Fatal("second Escape did not close History drawer when query was empty")
	}
}

func TestBrowserAddressBarFocusRaceAndErgonomics(t *testing.T) {
	a, st, tab := wave20LaneBBrowser(t)
	st.mu.Lock()
	st.hostWin = &mygo.Window{}
	tab.url = "https://example.com/initial"
	tab.addressInput = "https://example.com/initial"
	st.addressFocus = tab.id
	st.mu.Unlock()

	origSurface := browserSurfaceFocus
	browserSurfaceFocus = func(*mygo.Window) {}
	t.Cleanup(func() { browserSurfaceFocus = origSurface })

	view := newUITester(t, a.browserWindowView, 1080, 720)
	// First build mounts renderToolbarFor; st.addressFocus must NOT be cleared prematurely
	// during build before OnFocus(true) fires.
	view.Frame()

	st.mu.Lock()
	focusAfterMount := st.addressFocus
	st.mu.Unlock()
	if focusAfterMount != tab.id {
		t.Fatalf("st.addressFocus = %q after mount, want %q (must not be cleared prematurely)", focusAfterMount, tab.id)
	}

	// Simulate an async background sync tick while the user has typed into the address bar.
	rt := st.mountedUI()
	if rt == nil {
		t.Fatal("browserUI not mounted")
	}
	tabUI := rt.tabUIs[tab.id]
	if tabUI == nil {
		t.Fatal("tabUI missing")
	}
	tabUI.address.Set("https://typing.example")
	st.mu.Lock()
	tab.addressInput = "https://background-overwrite.example"
	st.mu.Unlock()
	rt.sync()
	if got := tabUI.address.Peek(); got != "https://typing.example" {
		t.Fatalf("rt.sync() clobbered focused address bar: got %q, want %q", got, "https://typing.example")
	}

	// Clicking the Clear (X) button when focused & non-empty clears the address bar and keeps focus.
	view.Frame()
	if err := view.Click("Clear"); err != nil {
		t.Fatalf("Clear button click failed: %v", err)
	}
	view.Frame()
	if got := tabUI.address.Peek(); got != "" {
		t.Fatalf("address bar after Clear click = %q, want empty", got)
	}
	if !view.Focused("Address bar") {
		t.Fatal("address bar lost focus after clicking Clear")
	}
}

func TestBrowserUAPopoverCachesDefaultUA(t *testing.T) {
	a, st, tab := wave20LaneBBrowser(t)
	st.mu.Lock()
	st.hostWin = &mygo.Window{}
	st.uaPreset = browser.UAPresetDefault
	st.darwinDefaultUA = ""
	st.windowsDefaultUA = ""
	st.defaultUA = ""
	st.mu.Unlock()

	origSurface := browserSurfaceFocus
	browserSurfaceFocus = func(*mygo.Window) {}
	t.Cleanup(func() { browserSurfaceFocus = origSurface })

	origLive := browserViewIsLive
	browserViewIsLive = func(wv *mygo.WebView) bool { return wv != nil }
	t.Cleanup(func() { browserViewIsLive = origLive })

	origGetUA := browserGetViewUserAgent
	uaCalls := 0
	browserGetViewUserAgent = func(wv *mygo.WebView) string {
		uaCalls++
		return "Mozilla/5.0 CachedDefaultUA/1.0"
	}
	t.Cleanup(func() { browserGetViewUserAgent = origGetUA })

	// Open the UA popover with a live view before mounting the headless UI watcher:
	// caches defaultUA once via browserGetViewUserAgent.
	fakeView := &mygo.WebView{}
	st.mu.Lock()
	tab.webView = fakeView
	tab.viewGen = 1
	st.mu.Unlock()
	a.browserToggleUAPopover(st, tab)
	if uaCalls != 1 {
		t.Fatalf("opening UA popover called browserGetViewUserAgent %d times, want 1", uaCalls)
	}

	// Clear fakeView before mounting headless UI so MyGo's native WebView surface
	// isn't queried via IsDestroyed(), then verify reactive uaRev ticks inside
	// renderUAPopoverBody do not re-query UA.
	st.mu.Lock()
	tab.webView = nil
	st.mu.Unlock()

	view := newUITester(t, a.browserWindowView, 1080, 720)
	view.Frame()

	rt := st.mountedUI()
	if rt == nil {
		t.Fatal("browserUI not mounted")
	}
	for range 5 {
		rt.sync()
		view.Frame()
	}

	// Even with a live view attached, effectiveUAString() must read st.defaultUA from memory
	// and never invoke browserGetViewUserAgent.
	st.mu.Lock()
	tab.webView = fakeView
	st.mu.Unlock()
	for range 5 {
		if got := rt.effectiveUAString(); got != "Mozilla/5.0 CachedDefaultUA/1.0" {
			t.Fatalf("effectiveUAString() = %q, want cached default UA", got)
		}
	}
	st.mu.Lock()
	tab.webView = nil
	st.mu.Unlock()
	if uaCalls != 1 {
		t.Fatalf("reactive uaRev ticks / effectiveUAString called browserGetViewUserAgent %d total times, want 1", uaCalls)
	}
}

func TestBrowserAddressBarCmdLThenClickPlacesCaret(t *testing.T) {
	a, st, tab := wave20LaneBBrowser(t)
	const initialURL = "https://example.com/watch"
	st.mu.Lock()
	st.hostWin = &mygo.Window{}
	tab.url = initialURL
	tab.addressInput = initialURL
	st.addressFocus = ""
	st.mu.Unlock()

	origSurface := browserSurfaceFocus
	browserSurfaceFocus = func(*mygo.Window) {}
	t.Cleanup(func() { browserSurfaceFocus = origSurface })

	view := newUITester(t, a.browserWindowView, 1080, 720)
	view.Frame()

	rt := st.mountedUI()
	if rt == nil {
		t.Fatal("browserUI not mounted")
	}
	tabUI := rt.tabUIs[tab.id]
	if tabUI == nil {
		t.Fatal("tabUI missing")
	}

	// 1. Focus the address bar via Cmd+L, then click inside it and type "x".
	// Clicking an already-focused address bar must place the caret instead of
	// re-selecting all text on mouse release.
	view.Key(ui.Cmd, ui.KeyL)
	view.Frame()
	if !view.Focused("Address bar") {
		t.Fatal("Cmd+L did not focus address bar")
	}

	if err := view.Click("Address bar"); err != nil {
		t.Fatalf("click on focused address bar failed: %v", err)
	}
	view.Frame()
	view.Type("x")
	view.Frame()

	got := tabUI.address.Peek()
	if got == "x" {
		t.Fatalf("clicking Cmd+L-focused address bar re-selected all text and replaced URL with %q", got)
	}
	if len(got) != len(initialURL)+1 || !strings.Contains(got, "x") {
		t.Fatalf("address bar after Cmd+L -> click -> type 'x' = %q, want %q with 'x' inserted", got, initialURL)
	}

	// 2. Move focus away from the address bar (click Bookmarks button), then
	// click the unfocused address bar: clicking an unfocused address bar must
	// still select all so typing replaces the URL.
	if err := view.Click("Bookmarks"); err != nil {
		t.Fatalf("click Bookmarks to blur address bar failed: %v", err)
	}
	view.Frame()
	if view.Focused("Address bar") {
		t.Fatal("address bar remained focused after clicking Bookmarks")
	}

	if err := view.Click("Address bar"); err != nil {
		t.Fatalf("click on unfocused address bar failed: %v", err)
	}
	view.Frame()
	view.Type("y")
	view.Frame()

	if got := tabUI.address.Peek(); got != "y" {
		t.Fatalf("clicking unfocused address bar then typing 'y' = %q, want %q (select-all)", got, "y")
	}
}

func TestBrowserChannelForStreamAudioOrigin(t *testing.T) {
	tr := i18n.Translator("en")

	// Companion audio on a different host from video with a verified cross-origin Origin
	// must set http-audio-origin alongside KeyHTTPHeader.
	withAudio := browser.ParseSniffedJSON(
		`[{"url":"https://video-cdn.example.net/v.m4s","audioUrl":"https://audio-cdn.example.org/a.m4s","top":true}]`,
		"https://player.example.com/watch/1",
		"Fusion Video",
		"CustomBrowser/1.0",
	)
	if len(withAudio) != 1 {
		t.Fatalf("parsed %d fusion streams, want 1", len(withAudio))
	}
	ch := browserChannelForStream(withAudio[0], tr)
	if got := ch[model.KeyHTTPHeader]; got != "Origin: https://player.example.com" {
		t.Fatalf("KeyHTTPHeader = %q, want %q", got, "Origin: https://player.example.com")
	}
	if got := ch["http-audio-origin"]; got != "https://player.example.com" {
		t.Fatalf("http-audio-origin = %q, want %q", got, "https://player.example.com")
	}

	// Without companion audio, http-audio-origin must not be set.
	noAudio := browser.ParseSniffedJSON(
		`[{"url":"https://video-cdn.example.net/v.m3u8","top":true}]`,
		"https://player.example.com/watch/1",
		"Video Only",
		"CustomBrowser/1.0",
	)
	if len(noAudio) != 1 {
		t.Fatalf("parsed %d video-only streams, want 1", len(noAudio))
	}
	if got := browserChannelForStream(noAudio[0], tr)["http-audio-origin"]; got != "" {
		t.Fatalf("video-only http-audio-origin = %q, want empty", got)
	}

	// When Origin is empty (same-origin video and audio), http-audio-origin must not be set.
	sameOrigin := browser.ParseSniffedJSON(
		`[{"url":"https://player.example.com/v.m4s","audioUrl":"https://player.example.com/a.m4s","top":true}]`,
		"https://player.example.com/watch/1",
		"Same Origin Fusion",
		"CustomBrowser/1.0",
	)
	if len(sameOrigin) != 1 {
		t.Fatalf("parsed %d same-origin fusion streams, want 1", len(sameOrigin))
	}
	if got := browserChannelForStream(sameOrigin[0], tr)["http-audio-origin"]; got != "" {
		t.Fatalf("same-origin fusion http-audio-origin = %q, want empty", got)
	}

	// Unverified iframe with companion audio has empty Origin, so http-audio-origin must not be set.
	unverified := browser.ParseSniffedJSON(
		`[{"url":"https://video-cdn.example.net/v.m4s","audioUrl":"https://audio-cdn.example.org/a.m4s","frame":"f1"}]`,
		"https://player.example.com/watch/1",
		"Unverified Fusion",
		"CustomBrowser/1.0",
	)
	if len(unverified) != 1 {
		t.Fatalf("parsed %d unverified fusion streams, want 1", len(unverified))
	}
	if got := browserChannelForStream(unverified[0], tr)["http-audio-origin"]; got != "" {
		t.Fatalf("unverified iframe http-audio-origin = %q, want empty", got)
	}
}

func TestBrowserHomePresetTilesLocalized(t *testing.T) {
	a, st, tab := wave20LaneBBrowser(t)
	st.mu.Lock()
	st.hostWin = &mygo.Window{}
	tab.url = ""
	tab.addressInput = ""
	st.mu.Unlock()

	view := newUITester(t, a.browserWindowView, 1080, 720)
	view.Frame()

	for _, want := range []string{"Bilibili", "Tencent Video", "iQIYI", "Youku", "Mango TV", "CCTV"} {
		if !view.HasText(want) {
			t.Errorf("start page missing localized preset tile %q", want)
		}
	}
	if view.HasText("哔哩哔哩") {
		t.Error("start page still rendered untranslated Chinese preset name \"哔哩哔哩\" in English UI")
	}
}

func BenchmarkFilteredBrowserHistoryItems_5k(b *testing.B) {
	now := time.Date(2026, 12, 9, 15, 30, 0, 0, time.UTC)
	entries := make([]model.BrowserHistoryEntry, 5000)
	hosts := []string{
		"www.bilibili.com",
		"v.qq.com",
		"tv.cctv.com",
		"www.iqiyi.com",
		"stream.example.net",
	}
	for i := range entries {
		host := hosts[i%len(hosts)]
		var visitedAt time.Time
		switch {
		case i < 200:
			visitedAt = now.Add(-time.Duration(i) * time.Minute)
		case i < 600:
			visitedAt = now.Add(-24*time.Hour - time.Duration(i)*time.Minute)
		default:
			visitedAt = now.Add(-time.Duration(48+i%720) * time.Hour)
		}
		entries[i] = model.BrowserHistoryEntry{
			ID:         fmt.Sprintf("hist-%d", i),
			URL:        fmt.Sprintf("https://%s/watch/channel-%d?page=%d&token=secret-%d", host, i, i%100, i),
			Title:      fmt.Sprintf("Live Channel %d — %s HD Stream", i, host),
			Host:       host,
			VisitCount: (i % 9) + 1,
			VisitedAt:  visitedAt,
		}
	}
	st := &browserWindowState{
		history:    entries,
		historyRev: 1,
	}
	// Warm up once before timing steady-state per-keystroke filtering.
	st.historyQuery = "warmup"
	_ = st.filteredBrowserHistoryItems(now)

	queries := []string{
		"cctv",
		"channel-42",
		"bilibili",
		"page=77",
		"no-match-xyz",
		"channel-1234",
		"iqiyi",
		"watch/channel-99",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink int
	for i := 0; i < b.N; i++ {
		st.historyQuery = queries[i%len(queries)]
		sink += len(st.filteredBrowserHistoryItems(now))
	}
	if sink == -1 {
		b.Fatal("unreachable")
	}
}

func TestBrowserHistorySearchIndexCacheInvalidation(t *testing.T) {
	day1 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)
	plus8 := time.FixedZone("UTC+8", 8*3600)
	day1Plus8 := day1.In(plus8)

	st := &browserWindowState{
		historyRev: 1,
		history: []model.BrowserHistoryEntry{{
			ID:        "h1",
			URL:       "https://tv.example.com/watch/1?page=5&token=secret-tok",
			Title:     "Alpha Stream",
			Host:      "tv.example.com",
			VisitedAt: day1.Add(-1 * time.Hour), // 11:00 UTC = 19:00 UTC+8
		}},
	}

	// Secret token must not match; public query param and title must match.
	st.historyQuery = "secret-tok"
	if got := st.filteredBrowserHistoryItems(day1); len(got) != 0 {
		t.Fatalf("redacted secret matched: %+v", got)
	}
	st.historyQuery = "alpha"
	got := st.filteredBrowserHistoryItems(day1)
	if len(got) != 2 || !got[0].isHeader || got[0].headerKey != "今天" || got[1].timeLabel != "11:00" {
		t.Fatalf("day1 UTC filtered = %+v, want 今天 + 11:00", got)
	}

	// Timezone change must refresh timeLabel without rebuilding stale time strings.
	gotTZ := st.filteredBrowserHistoryItems(day1Plus8)
	if len(gotTZ) != 2 || gotTZ[1].timeLabel != "19:00" {
		t.Fatalf("day1 UTC+8 filtered = %+v, want 19:00", gotTZ)
	}

	// Day rollover must refresh group header from 今天 to 昨天.
	gotDay2 := st.filteredBrowserHistoryItems(day2)
	if len(gotDay2) != 2 || gotDay2[0].headerKey != "昨天" {
		t.Fatalf("day2 filtered = %+v, want 昨天 header", gotDay2)
	}

	// Replacing slice without bumping historyRev must still invalidate index.
	st.history = []model.BrowserHistoryEntry{{
		ID:        "h2",
		URL:       "https://beta.example.org/live",
		Title:     "Beta Live",
		Host:      "beta.example.org",
		VisitedAt: day2,
	}}
	st.historyQuery = "beta"
	gotBeta := st.filteredBrowserHistoryItems(day2)
	if len(gotBeta) != 2 || gotBeta[1].entry.ID != "h2" {
		t.Fatalf("slice replacement without rev bump returned %+v, want h2", gotBeta)
	}

	// Clearing history must release cached index and return empty non-nil slice.
	st.history = nil
	st.historyRev++
	st.historyQuery = ""
	if gotEmpty := st.filteredBrowserHistoryItems(day2); gotEmpty == nil || len(gotEmpty) != 0 {
		t.Fatalf("cleared history returned %#v, want empty non-nil slice", gotEmpty)
	}
	if len(st.historySearchIndex) != 0 {
		t.Fatalf("historySearchIndex retained %d entries after clear", len(st.historySearchIndex))
	}
}
