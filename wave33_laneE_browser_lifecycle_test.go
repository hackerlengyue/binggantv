package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func TestWave33LaneERendererCrashLimit(t *testing.T) {
	for _, reason := range []string{"exceeded memory limit", "terminated", "crashed"} {
		t.Run(reason, func(t *testing.T) {
			a := newApp()
			st := a.browserState()
			tab := a.browserEnsureTab(st)
			tab.url = "https://example.test/"
			gen := tab.viewGen
			for attempt := 1; attempt <= 2; attempt++ {
				action, _ := a.prepareBrowserCrashRecovery(st, tab, nil, gen, reason)
				if action != browserCrashReload {
					t.Fatalf("attempt %d: expected reload, got %v", attempt, action)
				}
				if tab.crashRetries != attempt || !tab.loading || tab.viewGen != gen {
					t.Fatalf("attempt %d: retries=%d loading=%v generation=%d", attempt, tab.crashRetries, tab.loading, tab.viewGen)
				}
			}
			a.browserRecoverWebView(st, tab, nil, gen, reason)
			if tab.loading || tab.attachErr != reason || tab.viewGen == gen {
				t.Fatalf("expected manual retry card: loading=%v error=%q generation=%d", tab.loading, tab.attachErr, tab.viewGen)
			}
			view := ui.NewTester(a.browserWindowView, 1080, 720)
			if err := view.Click("重试"); err != nil {
				t.Fatal(err)
			}
			if tab.crashRetries != 0 || tab.attachErr != "" {
				t.Fatal("manual retry did not clear the crash state")
			}
		})
	}
}

func TestWave33LaneEBackgroundNavigationStatus(t *testing.T) {
	a := &app{dispatchScopedFn: func(_ windowScope, fn func()) { fn() }}
	first, second := newBrowserTab(), newBrowserTab()
	st := &browserWindowState{tabs: []*browserTab{first, second}, activeTabID: second.id}
	fail := func(tab *browserTab, description string) {
		a.browserDidFailLoad(st, tab, nil, tab.viewGen, &mygo.LoadError{Code: -1, Description: description})
	}
	commit := func(tab *browserTab) {
		a.browserDidNavigate(st, tab, nil, tab.viewGen, "https://example.test/ok")
	}
	check := func(want string, wantErr bool) {
		t.Helper()
		got, isErr := st.status()
		if (want == "" && got != "") || !strings.Contains(got, want) || isErr != wantErr {
			t.Fatalf("status=(%q, %v), want %q, %v", got, isErr, want, wantErr)
		}
	}
	fail(second, "second failed")
	commit(first)
	check("second failed", true)
	st.setStatus("bookmark saved", false)
	check("bookmark saved", false)
	st.dismissStatus()
	check("second failed", true)
	commit(second)
	check("", false)
	fail(first, "first failed")
	check("", false)
	st.setStatus("bookmark saved", false)
	commit(second)
	check("bookmark saved", false)
	a.browserActivateTab(st, first.id)
	check("first failed", true)
	a.browserReloadPage(st, first, false)
	check("", false)
	fail(first, "failed again")
	a.browserCloseTab(st, first.id)
	check("", false)
}

func TestWave33LaneEMixedCrashBudget(t *testing.T) {
	a := &app{}
	tab := newBrowserTab()
	tab.url = "https://example.test/"
	st := &browserWindowState{tabs: []*browserTab{tab}, hostWin: &mygo.Window{}}
	wv := &mygo.WebView{} // Identity only. Native operations run outside the transition.
	gen := browserAdoptWebView(st, tab, wv)
	tab.crashRetries = 2
	tab.lastCrashAt = time.Now().Add(-browserCrashRetryWindow - time.Second)
	action, target := a.prepareBrowserCrashRecovery(st, tab, wv, gen, "browser-exited")
	if action != browserCrashRecreate || target != tab.url || tab.webView != nil || tab.crashRetries != 1 {
		t.Fatalf("first crash after quiet window: action=%v target=%q retries=%d", action, target, tab.crashRetries)
	}
	replacement := &mygo.WebView{}
	gen = browserAdoptWebView(st, tab, replacement)
	action, _ = a.prepareBrowserCrashRecovery(st, tab, replacement, gen, "terminated")
	if action != browserCrashReload || tab.webView != replacement {
		t.Fatalf("renderer crash should reload the replacement, action=%v", action)
	}
	if !a.applyBrowserNavigation(st, tab, replacement, gen, tab.stopGen, tab.url) ||
		!a.applyBrowserLoadFinished(st, tab, replacement, gen, tab.stopGen, "") {
		t.Fatal("recovery load did not complete")
	}
	action, _ = a.prepareBrowserCrashRecovery(st, tab, replacement, gen, "browser-exited")
	if action != browserCrashManualRetry || tab.webView != nil || tab.loading || tab.attachErr == "" {
		t.Fatalf("shared retry budget did not stop browser recreation, action=%v", action)
	}
	action, _ = a.prepareBrowserCrashRecovery(st, tab, replacement, gen, "crashed")
	if action != browserCrashIgnore {
		t.Fatal("late event from discarded view started another recovery")
	}
}
