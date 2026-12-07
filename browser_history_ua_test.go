package main

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

type browserHandoffTestTransport struct {
	lastCookie string
	idleCloses int
}

func (rt *browserHandoffTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.lastCookie = req.Header.Get("Cookie")
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func (rt *browserHandoffTestTransport) CloseIdleConnections() { rt.idleCloses++ }

func TestBrowserHandoffCookieTransportClonesRelaySettings(t *testing.T) {
	const origin = "https://media.example.com"
	upstream := &browserHandoffTestTransport{}
	base := &http.Transport{}
	base.RegisterProtocol("https", upstream)
	jar := &browserPlaybackCookieJar{cookies: []browserPlaybackCookie{{
		Name: "session", Value: "scoped", Domain: "media.example.com", Path: "/video",
		Secure: true, hostOnly: true,
	}}}
	client := browserHandoffCookieTransportWithJar(&http.Client{Transport: base}, jar, origin+"/video/master.m3u8")
	defer client.CloseIdleConnections()

	const startupTimeout = 2 * time.Second
	cloned, changed := source.CloneClientTransport(client, source.TransportCloneOptions{
		DisableCompression: true,
		Transform: func(tr *http.Transport) {
			tr.ResponseHeaderTimeout = startupTimeout
		},
	})
	if !changed {
		t.Fatal("cookie transport was not rebuilt")
	}
	defer cloned.CloseIdleConnections()
	wrapper, ok := cloned.Transport.(*browserHandoffCookieTransport)
	if !ok || wrapper.jar != jar || !source.IsRestrictedDialGuarded(cloned) {
		t.Fatal("cloned client lost its cookie wrapper, jar, or restricted dial guard")
	}
	inner := source.BaseHTTPTransport(wrapper)
	if inner == nil || inner.ResponseHeaderTimeout != startupTimeout || !inner.DisableCompression {
		t.Fatal("startup timeout and compression setting did not reach the cloned transport")
	}
	original := source.BaseHTTPTransport(client.Transport)
	if original.ResponseHeaderTimeout != 0 || original.DisableCompression {
		t.Fatal("cloning modified the startup transport")
	}
	blocking := source.HLSBlockingReloadClient(cloned)
	defer blocking.CloseIdleConnections()
	if got := source.BaseHTTPTransport(blocking.Transport).ResponseHeaderTimeout; got != 20*time.Second {
		t.Fatalf("blocking reload header timeout = %v, want 20s", got)
	}
	disabled, changed := source.WithDisabledCompression(client)
	if !changed || !source.BaseHTTPTransport(disabled.Transport).DisableCompression {
		t.Fatal("compression-only clone did not reach the cookie transport's base")
	}
	defer disabled.CloseIdleConnections()

	// Explicitly configured Cookie headers are overridden where the jar matches
	// and preserved where the jar has no matching cookie for that URL.
	for _, tt := range []struct{ url, wantCookie string }{
		{origin + "/video/segment.ts", "session=scoped"},
		{origin + "/audio/segment.ts", "session=explicit"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tt.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", "session=explicit")
		resp, err := cloned.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if upstream.lastCookie != tt.wantCookie {
			t.Errorf("Cookie for %s = %q, want %q", tt.url, upstream.lastCookie, tt.wantCookie)
		}
	}

	// Redirecting from /video/ (where the handoff injected session=scoped) to
	// /audio/ or another origin must never carry the handoff-injected cookie.
	for _, redirectTo := range []string{
		origin + "/audio/segment.ts",
		"https://other.example.com/video/segment.ts",
	} {
		var sawCookies []string
		hopRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sawCookies = append(sawCookies, req.Header.Get("Cookie"))
			if len(sawCookies) == 1 {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{redirectTo}},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
		})
		hopClient := &http.Client{Transport: wrapper.CloneWithBase(hopRT)}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/video/master.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hopClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if len(sawCookies) != 2 || sawCookies[0] != "session=scoped" || sawCookies[1] != "" {
			t.Errorf("redirect to %s saw cookies %q, want [session=scoped, \"\"]", redirectTo, sawCookies)
		}
	}
}

func TestBrowserHandoffCookieTransportClosesOnlyOwnedPool(t *testing.T) {
	shared := &browserHandoffTestTransport{}
	client := browserHandoffCookieTransportWithJar(&http.Client{Transport: shared}, &browserPlaybackCookieJar{}, "http://127.0.0.1/live")
	wrapper := client.Transport.(*browserHandoffCookieTransport)
	closeBrowserHandoffIdleConnections(client)
	if wrapper.ownsBase || shared.idleCloses != 0 {
		t.Fatal("startup cleanup closed the borrowed pool")
	}

	private := &browserHandoffTestTransport{}
	relay := &http.Client{Transport: wrapper.CloneWithBase(private)}
	relay.CloseIdleConnections()
	if private.idleCloses != 1 || shared.idleCloses != 0 {
		t.Fatalf("relay cleanup closed private %d and shared %d times, want 1 and 0", private.idleCloses, shared.idleCloses)
	}

	const publicURL = "https://media.example.com/live"
	guarded := browserHandoffCookieTransportWithJar(&http.Client{Transport: &http.Transport{}}, wrapper.jar, publicURL)
	defer guarded.CloseIdleConnections()
	guardedWrapper := guarded.Transport.(*browserHandoffCookieTransport)
	if !guardedWrapper.ownsBase || !source.IsRestrictedDialGuarded(guarded) {
		t.Fatal("public handoff does not own its newly guarded pool")
	}
	alreadyGuarded := &http.Client{Transport: guardedWrapper.Unwrap()}
	borrowed := browserHandoffCookieTransportWithJar(alreadyGuarded, wrapper.jar, publicURL)
	borrowedWrapper := borrowed.Transport.(*browserHandoffCookieTransport)
	if borrowedWrapper.ownsBase || borrowedWrapper.Unwrap() != alreadyGuarded.Transport {
		t.Fatal("preexisting guarded pool was not borrowed")
	}
}

func TestBrowserHandoffRelayKeepsExplicitProxyWithSystemProxyDisabled(t *testing.T) {
	const target = "https://media.example.com/live"
	proxy := &url.URL{Scheme: "http", Host: "proxy.example.com:8080"}
	base := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	client := browserHandoffCookieTransportWithJar(base, &browserPlaybackCookieJar{}, target)
	defer client.CloseIdleConnections()
	opts := (&app{}).dlnaRelayStreamOptions(dlnaCastRelayTarget{
		URL: target, Client: client, ProxyURL: proxy.String(), DisableSystemProxy: true,
	})
	if opts.ProxyURL != "" {
		t.Fatal("relay options would replace the handoff client")
	}
	cloned, changed := source.CloneClientTransport(opts.HTTPClient, source.TransportCloneOptions{DisableSystemProxy: opts.DisableSystemProxy})
	if !changed {
		t.Fatal("cookie transport was not rebuilt")
	}
	defer cloned.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := source.ResolveStreamProbeProxy(cloned.Transport, req, "http")
	if err != nil || got == nil || got.String() != proxy.String() {
		t.Fatalf("cloned proxy route = %v, %v, want %v", got, err, proxy)
	}
}

func TestBrowserUASwitcherGlobalPerTabAndPersistence(t *testing.T) {
	db := openMemoryStore(t)
	rev := db.SettingsVersion()
	a := newAppWithStore(db)
	st := a.browserState()
	tab1 := a.browserEnsureTab(st)
	tab2 := a.browserNewTab(st)
	a.browserActivateTab(st, tab1.id)

	// Switch global UA to Mobile iPhone: persists to device-local browser_ua_v1 and updates both tabs.
	if err := a.browserApplyUserAgent(st, tab1, browser.UAPresetMobileIOS, "", false); err != nil {
		t.Fatalf("browserApplyUserAgent(mobile_ios): %v", err)
	}
	raw, _, err := db.GetSetting(browser.UASettingKey)
	if err != nil {
		t.Fatalf("GetSetting(browser_ua_v1): %v", err)
	}
	cfg := browser.ParseUAConfigJSON(raw)
	if cfg.Preset != browser.UAPresetMobileIOS {
		t.Fatalf("persisted UA preset = %q, want %q", cfg.Preset, browser.UAPresetMobileIOS)
	}
	if !strings.Contains(tab1.userAgent, "iPhone") || !strings.Contains(tab2.userAgent, "iPhone") {
		t.Fatalf("tabs did not inherit global UA: tab1=%q tab2=%q", tab1.userAgent, tab2.userAgent)
	}

	// Per-tab override on tab2 isolates tab2 from global changes without overwriting persisted global UA.
	if err := a.browserApplyUserAgent(st, tab2, browser.UAPresetDesktopChrome, "", true); err != nil {
		t.Fatalf("browserApplyUserAgent(tab2 desktop_chrome): %v", err)
	}
	if !tab2.uaOverrideEnabled || !strings.Contains(tab2.userAgent, "Chrome/134") {
		t.Fatalf("tab2 per-tab override failed: enabled=%v ua=%q", tab2.uaOverrideEnabled, tab2.userAgent)
	}
	if err := a.browserApplyUserAgent(st, tab1, browser.UAPresetMobileAndroid, "", false); err != nil {
		t.Fatalf("browserApplyUserAgent(global android): %v", err)
	}
	if !strings.Contains(tab1.userAgent, "Android 15") {
		t.Fatalf("tab1 did not update to Android: %q", tab1.userAgent)
	}
	if !strings.Contains(tab2.userAgent, "Chrome/134") || strings.Contains(tab2.userAgent, "Android 15") {
		t.Fatalf("tab2 per-tab override was overwritten by global switch: %q", tab2.userAgent)
	}

	// Invalid custom UA rejected with error message and leaves active UA intact.
	if err := a.browserApplyUserAgent(st, tab1, browser.UAPresetCustom, "Bad\r\nHeader", false); err == nil {
		t.Fatal("expected control-char custom UA to fail")
	}
	if st.uaDraftErr == "" {
		t.Fatal("expected inline validation error message on st.uaDraftErr")
	}

	// Valid literal custom UA persists and reloads into a fresh browser window state.
	if err := a.browserApplyUserAgent(st, tab1, browser.UAPresetCustom, "KanKanBrowser/2.0 [0-9]", false); err != nil {
		t.Fatalf("browserApplyUserAgent(custom): %v", err)
	}
	if tab1.userAgent != "KanKanBrowser/2.0 [0-9]" {
		t.Fatalf("tab1 custom UA = %q", tab1.userAgent)
	}
	a.closeBrowserRuntime()
	st2 := a.browserState()
	a.ensureBrowserPrefs(st2)
	if st2.uaPreset != browser.UAPresetCustom || st2.uaCustom != "KanKanBrowser/2.0 [0-9]" {
		t.Fatalf("reloaded UA prefs = (%q, %q)", st2.uaPreset, st2.uaCustom)
	}

	if got := db.SettingsVersion(); got != rev {
		t.Fatalf("browser UA advanced the UI settings revision: %d -> %d", rev, got)
	}

	// Pure Darwin default UA helper appends suffix once without double-appending.
	const suffix = "Version/18.0 Safari/605.1.15"
	bare := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)"
	if got := resolveDarwinDefaultUA(bare, suffix); got != bare+" "+suffix {
		t.Fatalf("resolveDarwinDefaultUA(bare) = %q", got)
	}
	if got := resolveDarwinDefaultUA(bare+" "+suffix, suffix); got != bare+" "+suffix {
		t.Fatalf("resolveDarwinDefaultUA(already has Safari/) = %q", got)
	}
}

func TestBrowserHistoryRecordingPauseAndRestoreGuard(t *testing.T) {
	oldDebounce := browserHistoryTitleDebounce
	browserHistoryTitleDebounce = 0
	t.Cleanup(func() { browserHistoryTitleDebounce = oldDebounce })

	db := openMemoryStore(t)
	a := newAppWithStore(db)
	st := a.browserState()
	tab := a.browserEnsureTab(st)

	// 1. Committed navigation records sanitized http(s) URL; about:blank is ignored.
	if !a.applyBrowserNavigation(st, tab, nil, 0, 0, "https://user:pass@stream.example.com/watch?v=99&token=secret#frag") {
		t.Fatal("applyBrowserNavigation failed")
	}
	a.applyBrowserNavigation(st, tab, nil, 0, 0, "about:blank")
	// Reset to real page so title update targets it.
	a.applyBrowserNavigation(st, tab, nil, 0, 0, "https://stream.example.com/watch?v=99")
	a.applyBrowserTitle(st, tab, nil, 0, 0, "Evening Live")

	rows, err := db.ListBrowserHistory(10)
	if err != nil {
		t.Fatalf("ListBrowserHistory: %v", err)
	}
	if len(rows) != 1 || rows[0].URL != "https://stream.example.com/watch?v=99" || rows[0].Title != "Evening Live" || rows[0].VisitCount != 2 {
		t.Fatalf("history after nav+title = %+v", rows)
	}

	// 2. SPA route change records new path/query, while fragment-only change does not.
	a.browserSyncObservedURL(st, tab, nil, 0, "https://stream.example.com/watch?v=99#comments")
	rows, _ = db.ListBrowserHistory(10)
	if len(rows) != 1 || rows[0].VisitCount != 2 {
		t.Fatalf("fragment-only change should not record visit: %+v", rows)
	}
	a.browserSyncObservedURL(st, tab, nil, 0, "https://stream.example.com/watch?v=100")
	rows, _ = db.ListBrowserHistory(10)
	if len(rows) != 2 {
		t.Fatalf("SPA route change did not record visit: %+v", rows)
	}

	// 3. Pause recording persists browser_history_paused_v1 and blocks all writes.
	a.browserSetHistoryPaused(st, true)
	if v, _, _ := db.GetSetting(browser.HistoryPausedSettingKey); v != "1" {
		t.Fatalf("browser_history_paused_v1 = %q, want 1", v)
	}
	a.applyBrowserNavigation(st, tab, nil, 0, 0, "https://private.example.com/secret-page")
	a.applyBrowserTitle(st, tab, nil, 0, 0, "Private Title")
	rows, _ = db.ListBrowserHistory(10)
	if len(rows) != 2 {
		t.Fatalf("paused history unexpectedly recorded visit: %+v", rows)
	}

	// 4. Resume recording, but storeRestorePending must still block writes cleanly.
	a.browserSetHistoryPaused(st, false)
	a.storeRestorePending.Store(true)
	a.applyBrowserNavigation(st, tab, nil, 0, 0, "https://during-restore.example.com/")
	a.storeRestorePending.Store(false)
	rows, _ = db.ListBrowserHistory(10)
	if len(rows) != 2 {
		t.Fatalf("storeRestorePending did not block history write: %+v", rows)
	}
}

func TestBrowserHistoryDrawerAndUASwitcherUI(t *testing.T) {
	db := openMemoryStore(t)
	now := time.Now()
	if err := db.RecordBrowserHistory("https://news.example.com/live", "Morning News", now); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordBrowserHistory("https://sports.example.com/match?v=7", "Football Match", now.Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}

	a := newAppWithStore(db)
	st := a.browserState()
	tt := newUITester(t, a.browserWindowView, 1120, 720)

	// Open Bookmarks first, then Cmd+Y must open History and close Bookmarks (mutual exclusion).
	st.setShowBookmarks(true)
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyY)
	if !st.showHistory || st.showBookmarks || st.showSniffer {
		t.Fatalf("Cmd+Y drawer state: history=%v bookmarks=%v sniffer=%v", st.showHistory, st.showBookmarks, st.showSniffer)
	}
	if !tt.Focused("搜索历史标题或网址") {
		t.Fatal("Cmd+Y did not focus history search input")
	}

	// Filter history by query.
	st.historyQuery = "football"
	items := st.filteredBrowserHistoryItems(now)
	entryCount := 0
	for _, it := range items {
		if !it.isHeader {
			entryCount++
			if it.entry.Title != "Football Match" {
				t.Fatalf("unexpected filtered item: %+v", it.entry)
			}
		}
	}
	if entryCount != 1 {
		t.Fatalf("filtered entry count = %d, want 1", entryCount)
	}
	st.historyQuery = ""
	tt.Frame()

	// Cmd+Shift+U opens UA popover; Escape closes UA popover first, leaving History drawer open!
	tt.Key(ui.Cmd|ui.Shift, ui.KeyU)
	if !st.uaPopoverOpen {
		t.Fatal("Cmd+Shift+U did not open UA popover")
	}
	tt.Key(0, ui.KeyEscape)
	if st.uaPopoverOpen || !st.showHistory {
		t.Fatalf("first Escape should close UA popover only: uaOpen=%v showHistory=%v", st.uaPopoverOpen, st.showHistory)
	}

	// History clear confirmation popover: Escape closes confirm popover before closing drawer.
	st.historyClearConfirm = true
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	if st.historyClearConfirm || !st.showHistory {
		t.Fatalf("Escape should dismiss clear-confirm popover before drawer: confirm=%v showHistory=%v", st.historyClearConfirm, st.showHistory)
	}

	// Next Escape closes History drawer.
	tt.Key(0, ui.KeyEscape)
	if st.showHistory {
		t.Fatal("Escape did not close History drawer")
	}

	// Re-open History drawer, delete one entry, then clear remaining entries.
	tt.Key(ui.Cmd, ui.KeyY)
	a.browserDeleteHistoryEntry(st, st.history[0].ID)
	tt.Frame()
	if len(st.history) != 1 {
		t.Fatalf("after single delete, len(history) = %d, want 1", len(st.history))
	}
	a.browserClearHistory(st)
	tt.Frame()
	if len(st.history) != 0 {
		t.Fatalf("after clear, len(history) = %d, want 0", len(st.history))
	}
}

func browserTestDispatcher(a *app) chan func() {
	updates := make(chan func(), 64)
	a.dispatchFn = func(fn func()) { updates <- fn }
	return updates
}

func waitBrowserTestJob(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("browser database queue did not advance")
	}
}

func waitBrowserTestQueue(t *testing.T, a *app) {
	t.Helper()
	done := make(chan struct{})
	if !a.queueBrowserStore(a.storeEpoch.Load(), func() func() {
		close(done)
		return nil
	}, nil) {
		t.Fatal("database queue rejected test barrier")
	}
	waitBrowserTestJob(t, done)
}

func flushBrowserTestUpdates(t *testing.T, a *app, updates chan func()) {
	t.Helper()
	for range 5 {
		waitBrowserTestQueue(t, a)
		if len(updates) == 0 {
			return
		}
		for len(updates) > 0 {
			(<-updates)()
		}
	}
	t.Fatal("browser updates failed to settle")
}

func blockBrowserTestQueue(t *testing.T, a *app) func() {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	if !a.queueBrowserStore(a.storeEpoch.Load(), func() func() {
		close(started)
		<-release
		return nil
	}, nil) {
		t.Fatal("database queue rejected test blocker")
	}
	waitBrowserTestJob(t, started)
	return unblock
}

func TestBrowserHistoryBlocksWritesDuringPreferenceLoadAndPause(t *testing.T) {
	db := openMemoryStore(t)
	if err := db.SetSetting(browser.HistoryPausedSettingKey, "1"); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(db)
	st := a.browserState()
	updates := browserTestDispatcher(a)
	a.ensureBrowserPrefs(st)
	waitBrowserTestQueue(t, a)
	a.recordBrowserHistoryVisit(st, "https://before-prefs.example/", "")
	a.browserSetHistoryPaused(st, false)
	flushBrowserTestUpdates(t, a, updates)
	if !st.prefsLoaded || !st.historyPaused {
		t.Fatal("saved pause was bypassed before the preference read published")
	}
	a.recordBrowserHistoryVisit(st, "https://paused.example/", "")
	a.browserSetHistoryPaused(st, false)
	flushBrowserTestUpdates(t, a, updates)
	unblock := blockBrowserTestQueue(t, a)
	a.recordBrowserHistoryVisit(st, "https://queued-before-pause.example/", "")
	a.browserSetHistoryPaused(st, true)
	a.browserSetHistoryPaused(st, false)
	a.recordBrowserHistoryVisit(st, "https://after-resume.example/", "")
	unblock()
	flushBrowserTestUpdates(t, a, updates)
	rows, err := db.ListBrowserHistory(0)
	if err != nil || len(rows) != 1 || rows[0].URL != "https://after-resume.example/" {
		t.Fatalf("history after pause/resume = %+v, %v", rows, err)
	}
}

func TestBrowserHistoryClearOrdersWritesAndDiscardsLoadedSnapshot(t *testing.T) {
	db := openMemoryStore(t)
	if err := db.RecordBrowserHistory("https://already-visited.example/", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(db)
	st := a.browserState()
	a.ensureBrowserPrefs(st)
	updates := browserTestDispatcher(a)
	a.refreshBrowserHistory(st)
	waitBrowserTestQueue(t, a)
	stale := <-updates

	unblock := blockBrowserTestQueue(t, a)
	a.recordBrowserHistoryVisit(st, "https://queued-before-clear.example/", "")
	a.browserClearHistory(st)
	stale()
	if len(st.history) != 0 {
		t.Fatalf("stale history read repopulated the drawer: %+v", st.history)
	}
	a.recordBrowserHistoryVisit(st, "https://post-clear.example/", "")
	unblock()
	flushBrowserTestUpdates(t, a, updates)
	rows, err := db.ListBrowserHistory(0)
	if err != nil || len(rows) != 1 || rows[0].URL != "https://post-clear.example/" ||
		len(st.history) != 1 || st.history[0].URL != rows[0].URL {
		t.Fatalf("clear ordering: DB = %+v, UI = %+v, error = %v", rows, st.history, err)
	}
}

func TestBrowserPrefsPersistInOrderAcrossWindowReopen(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	st := a.browserState()
	a.ensureBrowserPrefs(st)
	updates := browserTestDispatcher(a)
	unblock := blockBrowserTestQueue(t, a)
	tab := st.activeTab()
	for _, preset := range []string{browser.UAPresetMobileAndroid, browser.UAPresetMobileIOS} {
		if err := a.browserApplyUserAgent(st, tab, preset, "", false); err != nil {
			t.Fatal(err)
		}
	}
	a.browserSetHistoryPaused(st, false)
	a.browserSetHistoryPaused(st, true)
	a.closeBrowserRuntime()
	reopened := a.browserState()
	a.ensureBrowserPrefs(reopened)
	unblock()
	flushBrowserTestUpdates(t, a, updates)
	if !reopened.historyPaused || reopened.uaPreset != browser.UAPresetMobileIOS ||
		!strings.Contains(reopened.activeTab().userAgent, "iPhone") {
		t.Fatalf("reopened prefs: paused=%t, preset=%q, tab UA=%q",
			reopened.historyPaused, reopened.uaPreset, reopened.activeTab().userAgent)
	}
}

func TestBrowserPrefsDiscardOldEpochAndApplyToExistingTabs(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	st := a.browserState()
	normal := st.activeTab()
	override := a.browserNewTab(st)
	override.uaOverrideEnabled = true
	override.uaOverridePreset = browser.UAPresetDesktopChrome
	override.userAgent = browser.UAPresetByID(override.uaOverridePreset).UserAgent
	if err := db.SetSetting(browser.UASettingKey, `{"preset":"mobile_android"}`); err != nil {
		t.Fatal(err)
	}
	updates := browserTestDispatcher(a)
	a.ensureBrowserPrefs(st)
	waitBrowserTestQueue(t, a)
	stale := <-updates
	a.storeEpoch.Add(1)
	if err := db.SetSetting(browser.UASettingKey, `{"preset":"mobile_ios"}`); err != nil {
		t.Fatal(err)
	}
	a.ensureBrowserPrefs(st)
	waitBrowserTestQueue(t, a)
	(<-updates)()
	stale()
	if st.uaPreset != browser.UAPresetMobileIOS || !strings.Contains(normal.userAgent, "iPhone") ||
		!strings.Contains(override.userAgent, "Chrome/") {
		t.Fatalf("restored UA: preset=%q, new=%q, override=%q", st.uaPreset, normal.userAgent, override.userAgent)
	}
}

func TestBrowserDefaultUAColdSwitchAndCache(t *testing.T) {
	st := newBrowserWindowState()
	const native = "Native/1.0"
	const suffix = "Version/18.0 Safari/605.1.15"
	const custom = "Custom/2.0"
	current := custom
	var calls []string
	set := func(ua string) { calls = append(calls, ua); current = ua }
	get := func() string {
		if current == "" {
			return native
		}
		return current
	}
	if got := st.applyNativeBrowserUA("", suffix, set, get); got != native+" "+suffix ||
		len(calls) != 2 || calls[0] != "" {
		t.Fatalf("cold switch: UA %q, native calls %q", got, calls)
	}
	calls = nil
	if got := st.applyNativeBrowserUA(custom, suffix, set, get); got != custom || current != custom {
		t.Fatalf("custom switch: UA %q, native UA %q", got, current)
	}
	if got := st.applyNativeBrowserUA("", suffix, set, get); got != native+" "+suffix ||
		len(calls) != 2 || calls[1] != native+" "+suffix {
		t.Fatalf("cached switch: UA %q, native calls %q", got, calls)
	}
	if got := newBrowserWindowState().applyNativeBrowserUA("", suffix, set, func() string { return "" }); !strings.Contains(got, "Safari/") {
		t.Fatalf("default UA when WebKit does not report one = %q", got)
	}
}

func TestBrowserWindowsDefaultUACacheAndReset(t *testing.T) {
	st := newBrowserWindowState()
	tab := st.activeTabLocked()
	wv := &mygo.WebView{}
	tab.webView, tab.viewGen = wv, 1
	oldGet := browserGetViewUserAgent
	t.Cleanup(func() { browserGetViewUserAgent = oldGet })

	const defaultUA = "WebView2/1.0"
	const mobileUA = "Mobile/2.0"
	currentUA := ""
	reads := 0
	browserGetViewUserAgent = func(*mygo.WebView) string {
		reads++
		return currentUA
	}
	st.captureWindowsDefaultUA(tab, wv, 1)
	if ua, recreate := st.windowsBrowserUA(""); ua != "" || !recreate {
		t.Fatalf("reset before controller startup = (%q, %t), want a fresh view", ua, recreate)
	}
	currentUA, tab.userAgent = mobileUA, mobileUA
	st.captureWindowsDefaultUA(tab, wv, 1)
	if reads != 1 {
		t.Fatal("read UA from a view with an override")
	}
	if ua, recreate := st.windowsBrowserUA(mobileUA); ua != mobileUA || recreate {
		t.Fatalf("override = (%q, %t)", ua, recreate)
	}

	currentUA, tab.userAgent, tab.viewGen = defaultUA, "", 2
	st.captureWindowsDefaultUA(tab, wv, 1)
	if reads != 1 {
		t.Fatal("read UA for a stale view generation")
	}
	st.captureWindowsDefaultUA(tab, wv, 2)
	currentUA = mobileUA
	st.captureWindowsDefaultUA(tab, wv, 2)
	if ua, recreate := st.windowsBrowserUA(""); ua != defaultUA || recreate || reads != 2 {
		t.Fatalf("cached reset = (%q, %t), native reads = %d", ua, recreate, reads)
	}
}

func TestBrowserReloadReissuesUncommittedNavigation(t *testing.T) {
	st := newBrowserWindowState()
	tab := st.activeTabLocked()
	tab.webView = &mygo.WebView{}
	tab.viewGen = 1
	tab.url = "https://example.com/start"
	tab.loading = true
	origLoad := browserLoadPageURL
	origLive := browserViewIsLive
	origReload := browserReloadView
	t.Cleanup(func() {
		browserLoadPageURL = origLoad
		browserViewIsLive = origLive
		browserReloadView = origReload
	})
	browserViewIsLive = func(wv *mygo.WebView) bool { return wv != nil }
	loads := 0
	reloads := 0
	browserReloadView = func(wv *mygo.WebView, ignoreCache bool) {
		reloads++
		if wv != tab.webView || !ignoreCache {
			t.Errorf("native reload = (%p, bypass cache=%t)", wv, ignoreCache)
		}
	}
	browserLoadPageURL = func(wv *mygo.WebView, target string) error {
		loads++
		if wv != tab.webView || target != tab.url {
			t.Fatalf("reissued navigation = (%p, %q), want (%p, %q)", wv, target, tab.webView, tab.url)
		}
		return nil
	}
	a := &app{}
	a.browserReloadPage(st, tab, true)
	if loads != 1 || reloads != 0 || !tab.loading || tab.committedURL != "" {
		t.Fatalf("initial reload: loads=%d, reloads=%d, loading=%t, committed=%q", loads, reloads, tab.loading, tab.committedURL)
	}
	tab.committedURL = tab.url
	a.browserReloadPage(st, tab, true)
	if loads != 1 || reloads != 1 {
		t.Fatalf("committed reload: loads=%d, reloads=%d", loads, reloads)
	}
}

func TestBrowserUALiteralPlaybackAndBackup(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	const literal = "TestBrowser/[0-9]"
	ch := a.browserChannelFromStream(browser.SniffedStream{
		URL: "https://media.example/watch.m3u8", UserAgent: literal,
	})
	expression := model.Channel{model.KeyURL: ch.URL(), model.KeyHTTPUserAgent: literal}
	if ua, _, _ := a.resolveChannelHeaders(nil, expression); ua == literal {
		t.Fatal("existing channel expression stopped evaluating")
	}
	if ua, _, _ := a.resolveChannelHeaders(nil, ch); ua != literal {
		t.Fatalf("browser playback UA = %q, want %q", ua, literal)
	}
	ch[model.KeyHTTPHeader] = "User-Agent:"
	explicitClear := model.Channel{model.KeyURL: ch.URL(), model.KeyHTTPHeader: ch[model.KeyHTTPHeader]}
	if ua, _, _, cleared := a.resolveChannelHeadersWithClear(nil, ch); ua != literal || cleared {
		t.Fatalf("literal override after an explicit clear = (%q, cleared=%t)", ua, cleared)
	}
	if ch.RequestHeaderIdentity() == explicitClear.RequestHeaderIdentity() {
		t.Fatal("literal UA override and explicit clear share a request identity")
	}
	if _, err := db.ToggleFavorite(ch); err != nil {
		t.Fatal(err)
	}
	backup, err := db.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ImportBackup(backup, store.BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	favorites, err := db.ListFavorites()
	if err != nil || len(favorites) != 1 {
		t.Fatalf("restored favorites = %+v, %v", favorites, err)
	}
	if ua, _, _ := a.resolveChannelHeaders(nil, favorites[0].Channel); ua != literal {
		t.Fatalf("restored favorite UA = %q, want %q", ua, literal)
	}
}

func TestBrowserHistoryDrainRecordsNativeSPARouteOnce(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	st := a.browserState()
	tab := st.activeTab()
	tab.url, tab.committedURL = "https://spa.example/start", "https://spa.example/start"
	apply := func(href, native string) {
		t.Helper()
		_, ok := a.applyBrowserDrainResult(st, browserDrainResult{
			request: browserDrainRequest{tab: tab, pageURL: tab.url},
			drain:   browser.SnifferDrain{Page: browser.SnifferPage{Href: href}},
			liveURL: native,
		})
		if !ok {
			t.Fatalf("drain did not apply for %s", href)
		}
	}
	apply("https://spa.example/route", "https://spa.example/route")
	a.browserSyncObservedURL(st, tab, nil, 0, "https://spa.example/route")
	apply("https://spa.example/route#fragment", "https://spa.example/route#fragment")
	apply("https://spa.example/forged", "https://spa.example/route")
	a.browserSyncObservedURL(st, tab, nil, 0, "https://spa.example/route#fragment")
	rows, err := db.ListBrowserHistory(0)
	if err != nil || len(rows) != 1 || rows[0].URL != "https://spa.example/route" || rows[0].VisitCount != 1 {
		t.Fatalf("SPA history = %+v, %v", rows, err)
	}
}

func TestBrowserHistoryTitleRejectsSupersededTimerAndStoreEpoch(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	st := a.browserState()
	a.ensureBrowserPrefs(st)
	tab := st.activeTab()
	const url = "https://title.example/"
	a.recordBrowserHistoryVisit(st, url, "Original")
	epoch := st.prefsEpoch
	gen := tab.historyTitleGen
	tab.stopHistoryTitleTimerLocked()
	a.finishBrowserHistoryTitle(st, tab, epoch, gen, st.historyPauseGen, url, "Superseded")
	a.storeEpoch.Add(1)
	a.ensureBrowserPrefs(st)
	a.finishBrowserHistoryTitle(st, tab, epoch, tab.historyTitleGen, st.historyPauseGen, url, "Before restore")
	rows, err := db.ListBrowserHistory(0)
	if err != nil || len(rows) != 1 || rows[0].Title != "Original" {
		t.Fatalf("stale timer updated history: %+v, %v", rows, err)
	}
	a.finishBrowserHistoryTitle(st, tab, st.prefsEpoch, tab.historyTitleGen, st.historyPauseGen, url, "Current")
	rows, err = db.ListBrowserHistory(0)
	if err != nil || len(rows) != 1 || rows[0].Title != "Current" {
		t.Fatalf("current timer failed to update history: %+v, %v", rows, err)
	}
}

func TestBrowserEscapeFindBeforeCustomUAAndHistory(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	st := a.browserState()
	st.activeTab().url = "https://find.example/"
	st.setShowHistory(true)
	tt := newUITester(t, a.browserWindowView, 1120, 720)
	tt.Frame()
	a.browserOpenFind(st)
	tt.Frame()
	tt.Key(ui.Cmd|ui.Shift, ui.KeyU)
	if err := tt.Click("自定义 UA"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.Focused("自定义 UA") {
		t.Fatal("custom UA input did not receive focus")
	}
	tt.Key(0, ui.KeyEscape)
	if st.findOpen || !st.uaPopoverOpen || !st.showHistory {
		t.Fatal("first Escape must dismiss Find")
	}
	tt.Key(0, ui.KeyEscape)
	if st.uaPopoverOpen || !st.showHistory {
		t.Fatal("second Escape must dismiss UA")
	}
	if err := a.store.RecordBrowserHistory("https://history.example/", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	a.refreshBrowserHistory(st)
	st.historyClearConfirm = true
	tt.Frame()
	a.browserOpenFind(st)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	if st.findOpen || !st.historyClearConfirm {
		t.Fatal("Find must also precede the clear confirmation")
	}
	tt.Key(0, ui.KeyEscape)
	if st.historyClearConfirm || !st.showHistory {
		t.Fatal("next Escape must dismiss only the clear confirmation")
	}
	tt.Key(0, ui.KeyEscape)
	if st.showHistory {
		t.Fatal("Escape did not close history")
	}
}

func TestBrowserHistoryCalendarDaysAcrossMidnightDST(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2024, 9, 8, 12, 0, 0, 0, loc)
	for _, tc := range []struct {
		when         time.Time
		group, label string
	}{
		{time.Date(2024, 9, 8, 1, 5, 0, 0, loc), "今天", "01:05"},
		{time.Date(2024, 9, 7, 23, 30, 0, 0, loc), "昨天", "23:30"},
		{time.Date(2024, 9, 7, 0, 30, 0, 0, loc), "昨天", "00:30"},
		{time.Date(2024, 9, 6, 23, 30, 0, 0, loc), "更早", "09-06"},
	} {
		if group, label := browserHistoryGroupAndTime(tc.when.UTC(), now); group != tc.group || label != tc.label {
			t.Errorf("%s grouped as %s %s; want %s %s", tc.when, group, label, tc.group, tc.label)
		}
	}
}

func TestBrowserPrefsPersistenceFailureIsVisible(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	st := a.browserState()
	a.ensureBrowserPrefs(st)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	a.browserSetHistoryPaused(st, true)
	if !st.historyPaused || !st.statusErr {
		t.Fatalf("failed pause save: paused=%t, error=%t", st.historyPaused, st.statusErr)
	}
}

func TestBrowserPrefsReloadWithoutPaintAfterSettingsRestore(t *testing.T) {
	db := openMemoryStore(t)
	a := newAppWithStore(db)
	t.Cleanup(a.closeBrowserRuntime)
	st := a.browserState()
	a.ensureBrowserPrefs(st)
	if !st.prefsLoaded || st.historyPaused {
		t.Fatal("expected loaded, unpaused initial browser prefs")
	}
	rev := db.SettingsVersion()
	a.browserSetHistoryPaused(st, true)
	if paused, ok, err := db.GetSetting(browser.HistoryPausedSettingKey); err != nil || !ok || paused != "1" {
		t.Fatalf("could not persist browser pause: %q, %v", paused, err)
	}
	if got := db.SettingsVersion(); got != rev {
		t.Fatalf("browser pause advanced the UI settings revision: %d -> %d", rev, got)
	}
	st.mu.Lock()
	st.historyPaused = false
	st.mu.Unlock()
	sel := store.BackupSelection{Settings: true}
	raw, err := db.ExportBackupSelected(sel)
	if err != nil {
		t.Fatal(err)
	}
	jobs := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { jobs <- fn }
	a.storeRestorePending.Store(true)
	summary, err := a.restoreBackupWithSelection(db, raw, store.BackupRestoreReplace, sel)
	if err != nil {
		t.Fatal(err)
	}
	a.applyRestoredBackupStateWithSelection(store.BackupRestoreReplace, sel, summary)
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.browserPrefsReadyLocked(a.storeEpoch.Load())
	})
	st.mu.Lock()
	paused := st.historyPaused
	st.mu.Unlock()
	if !paused {
		t.Fatal("browser did not load the device-local pause preference")
	}
	a.recordBrowserHistoryVisit(st, "https://example.test/post-restore", "Ignored")
	if rows, err := db.ListBrowserHistory(10); err != nil || len(rows) > 0 {
		t.Fatalf("paused browser wrote a visit after restore: %v, %v", rows, err)
	}
}

func TestBrowserShortcutTooltipsAndArabicHistoryBidi(t *testing.T) {
	for _, tc := range []struct{ os, history, ua string }{
		{"darwin", "⌘Y", "⇧⌘U"}, {"windows", "Ctrl+Y", "Ctrl+Shift+U"}, {"linux", "Ctrl+Y", "Ctrl+Shift+U"},
	} {
		if got := browserShortcutTooltip("en", tc.os, "History", "Y", false); got != "History ("+tc.history+")" {
			t.Errorf("%s history tooltip = %q", tc.os, got)
		}
		if got := browserShortcutTooltip("ar", tc.os, "السجل", "Y", false); got != "السجل (\u2066"+tc.history+"\u2069)" {
			t.Errorf("%s Arabic history tooltip = %q", tc.os, got)
		}
		if got := browserShortcutTooltip("ar", tc.os, "وكيل المستخدم", "U", true); got != "وكيل المستخدم (\u2066"+tc.ua+"\u2069)" {
			t.Errorf("%s Arabic UA tooltip = %q", tc.os, got)
		}
	}
	a := newApp()
	a.settings.language = "ar"
	tr := i18n.Translator("ar")
	item := browserHistoryListItem{
		entry:     model.BrowserHistoryEntry{ID: "history", Title: "Test"},
		timeLabel: "01-02", displayURL: "https://example.test/q?a=1&b=2",
	}
	st := a.browserState()
	tt := newUITester(t, func() {
		a.renderBrowserHistoryRow(st, item, func() i18n.Lang { return i18n.LangAr })
	}, 580, 120)
	for _, value := range []string{item.timeLabel, item.displayURL} {
		if _, ok := tt.Find("\u2066" + value + "\u2069"); !ok {
			t.Errorf("history value %q missing LRI/PDI: %v", value, tt.Texts())
		}
	}
	const ua = "Mozilla/5.0 (X11; Linux)"
	if got := browserDisplayUA("ar", ua); got != "\u2066"+ua+"\u2069" {
		t.Errorf("UA display = %q", got)
	}
	if got := browserDisplayUA("ar", ""); got != tr("跟随系统默认") {
		t.Errorf("UA fallback = %q", got)
	}
	a.closeBrowserRuntime()
}

func TestBrowserHistoryFiltersLegacyURLsByRedactedDisplay(t *testing.T) {
	now := time.Now()
	state := &browserWindowState{history: []model.BrowserHistoryEntry{{
		URL:       "https://panel.example.test/series/account-name/fixture-password/9?page=7&token=" + "fixture-token",
		Title:     "Movie",
		Host:      "panel.example.test",
		VisitedAt: now,
	}}}
	for _, query := range []string{"account-name", "fixture-password", "fixture-token"} {
		state.historyQuery = query
		if got := state.filteredBrowserHistoryItems(now); len(got) != 0 {
			t.Errorf("search for a credential matched legacy history: %+v", got)
		}
	}
	state.historyQuery = "page=7"
	if got := state.filteredBrowserHistoryItems(now); len(got) != 2 {
		t.Fatalf("search for public query parameter returned %+v", got)
	}
	state.setStatus("failed at https://panel.example.test/?mac=fixture-mac", true)
	if msg, isErr := state.status(); !isErr || strings.Contains(msg, "fixture-mac") {
		t.Fatalf("browser error status = %q, %t", msg, isErr)
	}
}

func TestBrowserDrainRecordsNativeUAOnlyForCurrentPage(t *testing.T) {
	st := newBrowserWindowState()
	tab := st.activeTabLocked()
	tab.webView = &mygo.WebView{}
	tab.viewGen = 1
	req := browserDrainRequest{tab: tab, webView: tab.webView, viewGen: 1}
	st.recordBrowserDrainUA(req, "  Native WebView2 UA  ", true)
	if tab.userAgent != "  Native WebView2 UA  " || st.windowsDefaultUA != "Native WebView2 UA" {
		t.Fatalf("drain recorded tab UA %q and default UA %q", tab.userAgent, st.windowsDefaultUA)
	}
	st.recordBrowserDrainUA(req, "Later UA", true)
	if st.windowsDefaultUA != "Native WebView2 UA" {
		t.Fatal("later drain replaced the captured default")
	}
	st.windowsDefaultUA = ""
	tab.uaGen++
	st.recordBrowserDrainUA(req, "Stale UA", true)
	if tab.userAgent != "Later UA" || st.windowsDefaultUA != "" {
		t.Fatal("stale drain recorded a user agent after a UA change")
	}
	req.uaGen = tab.uaGen
	st.recordBrowserDrainUA(req, "Non-Windows UA", false)
	if tab.userAgent != "Non-Windows UA" || st.windowsDefaultUA != "" {
		t.Fatal("non-Windows drain wrote the WebView2 default")
	}
}

func TestBrowserUARecreationDefersBackgroundTabsAndClearsIndicators(t *testing.T) {
	st := newBrowserWindowState()
	active := st.activeTabLocked()
	background := &browserTab{id: "background"}
	st.tabs = append(st.tabs, background)
	for _, tab := range []*browserTab{active, background} {
		tab.url = "https://example.test/"
		tab.committedURL = tab.url
		tab.webView = &mygo.WebView{}
		tab.viewGen = 1
		tab.audible, tab.canGoBack, tab.canGoForward = true, true, true
		st.mu.Lock()
		target := st.detachBrowserViewForUALocked(tab, tab == active)
		st.mu.Unlock()
		if tab.webView != nil || tab.audible || tab.canGoBack || tab.canGoForward || tab.viewGen != 2 {
			t.Fatalf("retired view left stale tab state: %+v", tab)
		}
		if (target != "") != (tab == active) || tab.url != "https://example.test/" {
			t.Fatalf("active=%t, immediate target=%q, saved tab URL=%q", tab == active, target, tab.url)
		}
	}
}

func TestBrowserTabStatusScrubsCredentialsBeforePublishing(t *testing.T) {
	st := newBrowserWindowState()
	st.setStatus("old action", true)
	const password = "browser-test-pass"
	st.setTabStatus(st.tabs[0], "navigation failed for https://user:"+password+"@example.test/live?token=credential")
	msg, isErr := st.status()
	if !isErr || !strings.Contains(msg, "navigation failed") || strings.Contains(msg, password) || strings.Contains(msg, "credential") {
		t.Fatalf("unexpected tab navigation notice: %q, error=%t", msg, isErr)
	}
	st.setTabStatus(st.tabs[0], "")
	if msg, isErr := st.status(); msg != "" || isErr {
		t.Fatal("clearing the tab status left an error")
	}
}
