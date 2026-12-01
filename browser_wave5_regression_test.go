package main

import (
	"testing"

	"github.com/egoist/mygo"

	"binggantv/internal/browser"
	"binggantv/internal/model"
)

func TestBrowserCancelledLoad(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		nativeLoading         bool
		advanceBeforeDispatch bool
		wantLoading           bool
	}{
		{name: "current cancellation"},
		{name: "old URL cancelled after replacement starts", nativeLoading: true, wantLoading: true},
		{name: "queued cancellation before replacement", advanceBeforeDispatch: true, wantLoading: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := browserPageIsLoading
			t.Cleanup(func() { browserPageIsLoading = original })
			browserPageIsLoading = func(*mygo.WebView) bool { return tc.nativeLoading }
			tab := &browserTab{id: "tab", url: "https://example.test/current", loading: true, viewGen: 1, stopGen: 1}
			st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
			var queued func()
			a := &app{dispatchScopedFn: func(_ windowScope, fn func()) { queued = fn }}
			failedURL := tab.url
			if tc.nativeLoading {
				failedURL = "https://example.test/old"
			}
			a.browserDidFailLoad(st, tab, nil, tab.viewGen, &mygo.LoadError{URL: failedURL, Code: -999})
			if queued == nil {
				t.Fatal("cancellation skipped the UI callback")
			}
			if tc.advanceBeforeDispatch {
				a.browserMarkLoading(st, tab)
			}
			queued()
			if tab.loading != tc.wantLoading || st.statusErr || st.statusMsg != "" {
				t.Fatalf("loading=%v, status=%q, error=%v; want loading=%v and no failure", tab.loading, st.statusMsg, st.statusErr, tc.wantLoading)
			}
		})
	}
}

func TestBrowserReconcilesNativeCancellationWithoutCallback(t *testing.T) {
	tab := &browserTab{id: "tab", loading: true, viewGen: 1, navGen: 2, stopGen: 1}
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	req := browserDrainRequest{tab: tab, viewGen: tab.viewGen, navGen: tab.navGen}
	original := browserPageIsLoading
	t.Cleanup(func() { browserPageIsLoading = original })
	busy := true
	browserPageIsLoading = func(*mygo.WebView) bool { return busy }
	var scope windowScope
	a := &app{dispatchQuietFn: func(fn func() windowScope) { scope = fn() }}

	a.reconcileBrowserLoad(st, req)
	if !tab.loading || scope != winScopeNone {
		t.Fatal("native load in progress should still be loading with no repaint")
	}
	busy = false
	a.reconcileBrowserLoad(st, req)
	if tab.loading || scope != winScopeBrowser {
		t.Fatal("native cancellation should clear loading and repaint the browser")
	}
}

func TestBrowserManualReloadClearsStreamsAndFind(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
	}{
		{name: "view-loading", live: true},
		{name: "headless-reload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const pageURL = "https://example.test/watch"
			tab := &browserTab{id: "active", url: pageURL, snifferAckID: "old-batch", snifferResetPending: true}
			st := &browserWindowState{
				tabs: []*browserTab{tab}, activeTabID: tab.id, findOpen: true, findQuery: "query",
				findActive: 2, findMatches: 5, findSearched: true,
			}
			a := &app{}
			a.ingestSniffedJSON(st, tab, `[{"url":"https://cdn.example.test/old.m3u8"}]`, pageURL, "", "")
			if tab.collector.Count() != 1 {
				t.Fatal("test did not seed a previous capture")
			}
			oldReq := browserDrainRequest{tab: tab, navGen: tab.navGen}
			if tc.live {
				st.mu.Lock()
				st.prepareBrowserReloadLocked(tab, true)
				st.mu.Unlock()
			} else {
				a.browserReloadPage(st, tab, true)
			}
			if tab.collector.Count() != 0 || tab.snifferAckID != "" || tab.snifferResetPending || st.browserDrainCurrent(oldReq) {
				t.Fatal("reload left capture state from the outgoing document")
			}
			if st.findActive != 0 || st.findMatches != 0 || st.findSearched || !st.findOpen || st.findQuery != "query" {
				t.Fatalf("reload find state is active=%d matches=%d searched=%v open=%v query=%q", st.findActive, st.findMatches, st.findSearched, st.findOpen, st.findQuery)
			}
			drain := browser.ParseSnifferDrain(`[{"url":"https://cdn.example.test/fresh.m3u8"}]`)
			if tc.live {
				outgoing := browserDrainRequest{tab: tab, navGen: tab.navGen}
				if st.browserDrainCurrent(outgoing) {
					t.Fatal("provisional reload can still capture the outgoing document")
				}
				if !a.applyBrowserNavigation(st, tab, nil, tab.viewGen, tab.stopGen, pageURL) {
					t.Fatal("current reload did not commit")
				}
			}
			res := browserDrainResult{request: browserDrainRequest{tab: tab, navGen: tab.navGen}, drain: drain}
			if added, applied := a.applyBrowserDrainResult(st, res); added != 1 || !applied {
				t.Fatalf("fresh capture added=%d applied=%v", added, applied)
			}
		})
	}
}

func TestBrowserPlaysHeaderlessFusionInBuiltinPlayer(t *testing.T) {
	const page = "https://page.example/show"
	streams := browser.ParseSniffedJSON(`[{
		"url":"https://cdn.example/film.m4s",
		"audioURL":"https://cdn.example/audio.m4s",
		"refPolicy":"no-referrer"
	}]`, page, "Film", "")
	if len(streams) != 1 {
		t.Fatalf("expected a playable split stream, got %+v", streams)
	}
	a := &app{settings: defaultUISettings()}
	a.settings.defaultPlayer = "IINA"
	a.openPlayerFn = func() { a.player.loadReqID++ } // Observe the selected channel before playback starts.
	a.browserPlayStream(streams[0])
	ch := a.player.channel
	if ch[model.KeyForceBuiltinPlayer] != "1" || ch[model.KeyFusionVideo] != streams[0].URL ||
		ch[model.KeyFusionAudio] != streams[0].AudioURL || ch[model.KeyFusionAudio] == "" ||
		ch[model.KeyHTTPHeader] != "" || ch[model.KeyHTTPReferrer] != "" || ch[model.KeyHTTPUserAgent] != "" {
		t.Fatalf("headerless Fusion channel %+v", ch)
	}
}
