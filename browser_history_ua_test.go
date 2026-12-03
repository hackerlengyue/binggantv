package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/browser"
)

func TestBrowserUASwitcherGlobalPerTabAndPersistence(t *testing.T) {
	db := openMemoryStore(t)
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
	tt := ui.NewTester(a.browserWindowView, 1120, 720)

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
