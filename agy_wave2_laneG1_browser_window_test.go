package main

import (
	"testing"
	"time"

	"github.com/egoist/mygo"
)

// laneG1Browser prepares a window with one active tab in the state a provisional reload leaves:
// loading with the sniffer guard set. The tab has no native view, so the tested paths reach
// native reads only through the package hooks. Its URL is the committed document's, as it is for
// a tab that was already displaying that page when the reload started.
func laneG1Browser(t *testing.T, rawURL string) (*app, *browserWindowState, *browserTab) {
	t.Helper()
	tab := &browserTab{id: "lane-g1", url: rawURL, committedURL: rawURL, addressInput: rawURL, loading: true, snifferReloading: true}
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	return &app{}, st, tab
}

// laneG1LiveBrowser is laneG1Browser with a live (fake) view committed at rawURL. Native calls
// are stubbed to identity, and find-stop flushing is pre-coalesced so no goroutine can outlive
// the hooks' restoration.
func laneG1LiveBrowser(t *testing.T, rawURL string) (*app, *browserWindowState, *browserTab) {
	t.Helper()
	a, st, tab := laneG1Browser(t, rawURL)
	st.hostWin = &mygo.Window{}
	tab.webView = &mygo.WebView{}
	tab.viewGen = 1
	st.findStopQueued = true
	origLoad := browserLoadPageURL
	origStopFind := browserStopFindInPage
	origAlive := browserWebViewAlive
	t.Cleanup(func() {
		browserLoadPageURL = origLoad
		browserStopFindInPage = origStopFind
		browserWebViewAlive = origAlive
	})
	browserLoadPageURL = func(*mygo.WebView, string) error { return nil }
	browserStopFindInPage = func(*mygo.WebView) {}
	browserWebViewAlive = func(wv *mygo.WebView) bool { return wv != nil }
	return a, st, tab
}

func laneG1DrainRequest(tab *browserTab) browserDrainRequest {
	return browserDrainRequest{
		tab:      tab,
		webView:  tab.webView,
		viewGen:  tab.viewGen,
		navGen:   tab.navGen,
		resetGen: tab.snifferResetGen,
		pageURL:  tab.url,
	}
}

// TestAgyWave2LaneG1LoadURLSupersedesProvisionalReload covers bug G1: an explicit load without a
// live view (headless or creating a fresh view) or to a same-document fragment URL must clear the
// guard so sniffing resumes, whereas a cross-document or same-URL reload on a live view must keep
// the guard until commit so a periodic drain cannot evaluate the outgoing document under the new
// navGen and refill the collector.
func TestAgyWave2LaneG1LoadURLSupersedesProvisionalReload(t *testing.T) {
	const (
		page     = "https://site.test/watch?v=2"
		fragment = "https://site.test/watch?v=2#part2"
		other    = "https://site.test/other"
	)
	origLoad := browserLoadPageURL
	origStopFind := browserStopFindInPage
	origAlive := browserWebViewAlive
	t.Cleanup(func() {
		browserLoadPageURL = origLoad
		browserStopFindInPage = origStopFind
		browserWebViewAlive = origAlive
	})
	browserLoadPageURL = func(*mygo.WebView, string) error { return nil }
	stopDone := make(chan struct{}, 8)
	browserStopFindInPage = func(*mygo.WebView) {
		stopDone <- struct{}{}
	}
	browserWebViewAlive = func(wv *mygo.WebView) bool { return wv != nil }

	for _, tc := range []struct {
		name           string
		hosted         bool
		liveView       bool
		current        string
		target         string
		wantGuardClear bool
	}{
		{name: "headless fragment URL", current: page, target: fragment, wantGuardClear: true},
		{name: "headless different URL", current: page, target: other, wantGuardClear: true},
		{name: "hosted fresh view no outgoing doc", hosted: true, current: page, target: page, wantGuardClear: true},
		{name: "hosted live view fragment URL", hosted: true, liveView: true, current: page, target: fragment, wantGuardClear: true},
		{name: "hosted live view identical fragment URL", hosted: true, liveView: true, current: fragment, target: fragment, wantGuardClear: true},
		{name: "hosted live view same URL keeps guard until commit", hosted: true, liveView: true, current: page, target: page, wantGuardClear: false},
		{name: "hosted live view cross-document keeps guard until commit", hosted: true, liveView: true, current: page, target: other, wantGuardClear: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, st, tab := laneG1Browser(t, tc.current)
			if tc.hosted {
				st.hostWin = &mygo.Window{}
			}
			if tc.liveView {
				tab.webView = &mygo.WebView{}
				tab.viewGen = 1
				// A cleanup is queued only for a view a search has evaluated
				// on; the fixture's live page carries the highlights a real
				// Find would have recorded this epoch for.
				st.findViewEpoch = map[*mygo.WebView]uint64{tab.webView: 1}
				st.findViewSeq = 1
			}
			if req := laneG1DrainRequest(tab); st.claimBrowserManualDrain(&req) {
				t.Fatal("provisional reload admitted a manual sniff")
			}
			if _, cancel, _, ok := st.beginBrowserDrain(laneG1DrainRequest(tab)); ok {
				cancel()
				t.Fatal("provisional reload admitted a periodic drain")
			}
			a.browserLoadURL(st, tab, tc.target)
			if tc.liveView {
				// Bound the wait: a skipped cleanup must fail promptly instead
				// of hanging the test's cleanup receive forever.
				select {
				case <-stopDone:
				case <-time.After(2 * time.Second):
					t.Fatal("a live view's explicit load did not clear its find highlights")
				}
			}
			if tc.wantGuardClear {
				if tab.snifferReloading {
					t.Fatal("explicit load left the provisional reload gating the sniffer")
				}
				req := laneG1DrainRequest(tab)
				if !st.claimBrowserManualDrain(&req) {
					t.Fatal("manual sniff stayed blocked after the load superseded the reload")
				}
				st.cancelBrowserDrain()
				_, cancel, seq, ok := st.beginBrowserDrain(laneG1DrainRequest(tab))
				if !ok {
					t.Fatal("periodic drain stayed blocked after the load superseded the reload")
				}
				cancel()
				st.finishBrowserDrain(seq)
				return
			}
			if !tab.snifferReloading {
				t.Fatal("cross-document load on a live view cleared the guard before commit")
			}
			if _, cancel, _, ok := st.beginBrowserDrain(laneG1DrainRequest(tab)); ok {
				cancel()
				t.Fatal("cross-document load on a live view admitted a periodic drain before commit")
			}
			if !a.applyBrowserNavigation(st, tab, tab.webView, tab.viewGen, tab.stopGen, tc.target) {
				t.Fatal("navigation commit was dropped")
			}
			if tab.snifferReloading {
				t.Fatal("navigation commit did not resume sniffing")
			}
		})
	}
}

// TestAgyWave2LaneG1HistoryStepSupersedesProvisionalReload covers the history-step half of bug
// G1: Back/Forward without a live page and a same-document entry that settles must both resume
// sniffing, while a cross-document entry that is still loading (or a newer navigation epoch)
// keeps the guard.
func TestAgyWave2LaneG1HistoryStepSupersedesProvisionalReload(t *testing.T) {
	t.Run("no live page", func(t *testing.T) {
		original := browserHistoryAction
		t.Cleanup(func() { browserHistoryAction = original })
		for _, forward := range []bool{false, true} {
			name := "back"
			if forward {
				name = "forward"
			}
			t.Run(name, func(t *testing.T) {
				a, st, tab := laneG1Browser(t, "https://site.test/watch")
				var steps int
				browserHistoryAction = func(_ *mygo.WebView, gotForward bool) {
					if gotForward != forward {
						t.Errorf("history action forward=%v, want %v", gotForward, forward)
					}
					steps++
				}
				stopGen := tab.stopGen
				if forward {
					a.browserGoForward(st, tab)
				} else {
					a.browserGoBack(st, tab)
				}
				if steps != 1 || tab.stopGen != stopGen+1 {
					t.Fatalf("history step calls=%d stopGen=%d, want one step opening a new epoch", steps, tab.stopGen)
				}
				if tab.snifferReloading {
					t.Fatal("history step without a live page left the reload guard set")
				}
				req := laneG1DrainRequest(tab)
				if !st.claimBrowserManualDrain(&req) {
					t.Fatal("history step without a live page kept manual sniffing blocked")
				}
				st.cancelBrowserDrain()
			})
		}
	})

	t.Run("same-document entry settles", func(t *testing.T) {
		original := browserPageIsLoading
		t.Cleanup(func() { browserPageIsLoading = original })
		browserPageIsLoading = func(*mygo.WebView) bool { return false }

		a, st, tab := laneG1Browser(t, "https://site.test/watch?v=2#part2")
		tab.stopGen = 4
		a.applyBrowserHistorySettled(st, tab, nil, tab.viewGen, 4)
		if tab.snifferReloading || tab.loading {
			t.Fatalf("settled history entry reloading=%v loading=%v, want both cleared", tab.snifferReloading, tab.loading)
		}
		req := laneG1DrainRequest(tab)
		if !st.claimBrowserManualDrain(&req) {
			t.Fatal("settled history entry kept manual sniffing blocked")
		}
		st.cancelBrowserDrain()
		_, cancel, seq, ok := st.beginBrowserDrain(laneG1DrainRequest(tab))
		if !ok {
			t.Fatal("settled history entry kept periodic sniffing blocked")
		}
		cancel()
		st.finishBrowserDrain(seq)
	})

	t.Run("cross-document entry still loading stays guarded", func(t *testing.T) {
		original := browserPageIsLoading
		t.Cleanup(func() { browserPageIsLoading = original })
		browserPageIsLoading = func(*mygo.WebView) bool { return true }

		a, st, tab := laneG1Browser(t, "https://site.test/watch?v=2")
		tab.stopGen = 6
		a.applyBrowserHistorySettled(st, tab, nil, tab.viewGen, 6)
		if !tab.snifferReloading || !tab.loading {
			t.Fatalf("in-flight history load reloading=%v loading=%v, want both kept", tab.snifferReloading, tab.loading)
		}
		if req := laneG1DrainRequest(tab); st.claimBrowserManualDrain(&req) {
			t.Fatal("in-flight history load admitted a manual sniff")
		}
		if !a.applyBrowserNavigation(st, tab, nil, tab.viewGen, tab.stopGen, tab.url) {
			t.Fatal("history navigation commit was dropped")
		}
		if tab.snifferReloading {
			t.Fatal("history navigation commit did not resume sniffing")
		}
	})

	t.Run("stale refresh keeps a newer reload guarded even when live URL changed", func(t *testing.T) {
		origLoading := browserPageIsLoading
		origLiveURL := browserLivePageURL
		t.Cleanup(func() {
			browserPageIsLoading = origLoading
			browserLivePageURL = origLiveURL
		})
		browserPageIsLoading = func(*mygo.WebView) bool { return false }
		browserLivePageURL = func(*mygo.WebView) string { return "https://site.test/back" }

		a, st, tab := laneG1Browser(t, "https://site.test/watch")
		wv := &mygo.WebView{}
		tab.webView = wv
		tab.viewGen = 1
		tab.stopGen = 10
		// The refresh belongs to an older step (epoch 9); a reload started since opened epoch 10,
		// so the stale refresh must neither clear the newer reload's guard nor sync the old URL.
		a.applyBrowserHistorySettled(st, tab, wv, tab.viewGen, 9)
		if !tab.snifferReloading || !tab.loading {
			t.Fatalf("stale history refresh cleared a newer reload: reloading=%v loading=%v", tab.snifferReloading, tab.loading)
		}
		if tab.url != "https://site.test/watch" {
			t.Fatalf("stale history refresh synced URL to %q, want unchanged", tab.url)
		}
	})
}

// TestAgyWave2LaneG1SyncObservedURLClearsReloadGuard covers the SPA half of bug G1: a page that
// advances itself to a new URL will never commit a document, so the advance must settle the
// guard; an observation that matches the tab must leave an in-flight reload alone.
func TestAgyWave2LaneG1SyncObservedURLClearsReloadGuard(t *testing.T) {
	const (
		old  = "https://site.test/watch?v=2#part1"
		next = "https://site.test/watch?v=2#part2"
	)
	a, st, tab := laneG1Browser(t, old)
	a.browserSyncObservedURL(st, tab, nil, tab.viewGen, next)
	if tab.snifferReloading {
		t.Fatal("SPA route advance left the reload guard set")
	}
	if tab.url != next || tab.addressInput != next {
		t.Fatalf("route advance url=%q address=%q, want %q", tab.url, tab.addressInput, next)
	}
	req := laneG1DrainRequest(tab)
	if !st.claimBrowserManualDrain(&req) {
		t.Fatal("SPA route advance kept manual sniffing blocked")
	}
	st.cancelBrowserDrain()

	// An observation that does not advance the tab leaves a reload guard intact.
	tab.snifferReloading = true
	tab.loading = true
	a.browserSyncObservedURL(st, tab, nil, tab.viewGen, next)
	if !tab.snifferReloading {
		t.Fatal("unchanged page URL cleared the reload guard")
	}
}

// TestAgyWave2LaneG1GenuineReloadStaysGuardedUntilCommit guards against over-clearing: a real
// cross-document reload must keep its guard until the navigation commits, so the outgoing
// document cannot refill the collector.
func TestAgyWave2LaneG1GenuineReloadStaysGuardedUntilCommit(t *testing.T) {
	const page = "https://site.test/watch?v=2"
	a, st, tab := laneG1Browser(t, page)
	st.mu.Lock()
	st.prepareBrowserReloadLocked(tab, true)
	st.mu.Unlock()
	if !tab.snifferReloading || !tab.loading {
		t.Fatalf("provisional reload reloading=%v loading=%v, want both set", tab.snifferReloading, tab.loading)
	}
	if req := laneG1DrainRequest(tab); st.claimBrowserManualDrain(&req) {
		t.Fatal("provisional reload admitted the outgoing document to a manual sniff")
	}
	if _, cancel, _, ok := st.beginBrowserDrain(laneG1DrainRequest(tab)); ok {
		cancel()
		t.Fatal("provisional reload admitted a periodic drain of the outgoing document")
	}

	original := browserPageIsLoading
	t.Cleanup(func() { browserPageIsLoading = original })
	browserPageIsLoading = func(*mygo.WebView) bool { return false }
	// A delayed refresh from before the reload opened this epoch must not lift its guard.
	a.applyBrowserHistorySettled(st, tab, nil, tab.viewGen, tab.stopGen-1)
	if !tab.snifferReloading {
		t.Fatal("a history refresh from before the reload cleared its guard")
	}

	if !a.applyBrowserNavigation(st, tab, nil, tab.viewGen, tab.stopGen, page) {
		t.Fatal("reload commit was dropped")
	}
	if tab.snifferReloading {
		t.Fatal("reload commit did not resume sniffing")
	}
	req := laneG1DrainRequest(tab)
	if !st.claimBrowserManualDrain(&req) {
		t.Fatal("committed reload kept manual sniffing blocked")
	}
	st.cancelBrowserDrain()
}

// TestAgyWave2LaneG1FragmentCheckUsesCommittedDocument covers the Codex 6.2 High finding: a
// fragment URL on a document a cross-document load is still fetching is NOT a same-document
// navigation of the outgoing committed page, so it must not settle the provisional reload guard
// before the new document commits.
func TestAgyWave2LaneG1FragmentCheckUsesCommittedDocument(t *testing.T) {
	const (
		pageA = "https://site.test/a"
		pageB = "https://site.test/b"
	)
	a, st, tab := laneG1LiveBrowser(t, pageA)
	// Start from an idle committed A (no prior provisional reload) so the test
	// proves cross-document browserLoadURL arms the guard on its own.
	tab.snifferReloading = false
	tab.loading = false
	a.browserLoadURL(st, tab, pageB)
	if !tab.snifferReloading || tab.committedURL != pageA || tab.url != pageB {
		t.Fatalf("cross-document load reloading=%v committed=%q url=%q, want the guard kept on %q while loading %q",
			tab.snifferReloading, tab.committedURL, tab.url, pageA, pageB)
	}
	// The outgoing document A is still displayed and B has not committed. A fragment URL on B is
	// still a cross-document load from A, so it must not clear the guard the commit owns.
	a.browserLoadURL(st, tab, pageB+"#section")
	if !tab.snifferReloading {
		t.Fatal("fragment URL on an uncommitted document cleared the reload guard")
	}
	if tab.committedURL != pageA || tab.url != pageB+"#section" {
		t.Fatalf("fragment URL on an uncommitted document committed=%q url=%q, want committed %q",
			tab.committedURL, tab.url, pageA)
	}
	if _, cancel, _, ok := st.beginBrowserDrain(laneG1DrainRequest(tab)); ok {
		cancel()
		t.Fatal("fragment URL on an uncommitted document admitted a periodic drain of the outgoing page")
	}
	if !a.applyBrowserNavigation(st, tab, tab.webView, tab.viewGen, tab.stopGen, pageB+"#section") {
		t.Fatal("navigation commit was dropped")
	}
	if tab.snifferReloading {
		t.Fatal("navigation commit did not resume sniffing")
	}
	if tab.committedURL != pageB+"#section" {
		t.Fatalf("commit recorded committedURL=%q, want %q", tab.committedURL, pageB+"#section")
	}
	_, cancel, seq, ok := st.beginBrowserDrain(laneG1DrainRequest(tab))
	if !ok {
		t.Fatal("periodic drain stayed blocked after the fragment URL committed")
	}
	cancel()
	st.finishBrowserDrain(seq)
}

// TestAgyWave2LaneG1CancelledFirstLoadDoesNotCommitURL covers the Codex 6.2 Medium finding:
// a cancelled (-999) first load must never record its requested URL into committedURL, so a
// subsequent fragment request on that URL is not misclassified as same-document.
func TestAgyWave2LaneG1CancelledFirstLoadDoesNotCommitURL(t *testing.T) {
	const pageB = "https://site.test/b"
	origLoading := browserPageIsLoading
	origNav := browserNavStateOf
	t.Cleanup(func() {
		browserPageIsLoading = origLoading
		browserNavStateOf = origNav
	})
	browserPageIsLoading = func(*mygo.WebView) bool { return false }
	browserNavStateOf = func(*mygo.WebView) (bool, bool) { return false, false }

	a, st, tab := laneG1LiveBrowser(t, pageB)
	tab.committedURL = ""
	tab.snifferReloading = true
	tab.loading = true

	if !a.applyBrowserCancelledLoad(st, tab, tab.webView, tab.viewGen, tab.stopGen) {
		t.Fatal("cancelled load was dropped")
	}
	if tab.committedURL != "" {
		t.Fatalf("cancelled first load recorded committedURL=%q, want empty", tab.committedURL)
	}
	// A subsequent fragment navigation to pageB#section must NOT treat pageB as committed.
	a.browserLoadURL(st, tab, pageB+"#section")
	if !tab.snifferReloading {
		t.Fatal("fragment request after a cancelled first load bypassed the cross-document guard")
	}
	if tab.committedURL != "" {
		t.Fatalf("fragment request after a cancelled first load committed %q, want empty", tab.committedURL)
	}
}

// TestAgyWave2LaneG1OutgoingTitleKeepsPendingLoad covers the Codex 6.2 Medium finding: while a
// cross-document load to B is in flight, a title-driven URL observation of the outgoing page A
// must neither restore A's URL nor clear the reload guard that B's commit owns.
func TestAgyWave2LaneG1OutgoingTitleKeepsPendingLoad(t *testing.T) {
	const (
		pageA = "https://site.test/a"
		pageB = "https://site.test/b"
	)
	a, st, tab := laneG1LiveBrowser(t, pageA)
	origLiveURL := browserLivePageURL
	t.Cleanup(func() { browserLivePageURL = origLiveURL })
	browserLivePageURL = func(*mygo.WebView) string { return pageA }

	a.browserLoadURL(st, tab, pageB)
	if !tab.snifferReloading || tab.url != pageB || tab.committedURL != pageA {
		t.Fatalf("cross-document load reloading=%v url=%q committed=%q, want the guard kept",
			tab.snifferReloading, tab.url, tab.committedURL)
	}
	// The outgoing page updates its title while B loads; the handler then syncs the live URL,
	// which still reads A (or one of A's fragments).
	if !a.applyBrowserTitle(st, tab, tab.webView, tab.viewGen, st.browserCallbackEpoch(tab), "A title") {
		t.Fatal("title update from the outgoing page was dropped")
	}
	a.browserSyncLivePageURL(st, tab, tab.webView, tab.viewGen)
	for _, observed := range []string{pageA, pageA + "#part2"} {
		a.browserSyncObservedURL(st, tab, tab.webView, tab.viewGen, observed)
	}
	if tab.url != pageB || tab.addressInput != pageB || tab.committedURL != pageA {
		t.Fatalf("outgoing page observation url=%q address=%q committed=%q, want pending %q kept",
			tab.url, tab.addressInput, tab.committedURL, pageB)
	}
	if !tab.snifferReloading {
		t.Fatal("outgoing page observation cleared the pending load's reload guard")
	}
	if _, cancel, _, ok := st.beginBrowserDrain(laneG1DrainRequest(tab)); ok {
		cancel()
		t.Fatal("outgoing page observation admitted a periodic drain before commit")
	}
	if !a.applyBrowserNavigation(st, tab, tab.webView, tab.viewGen, tab.stopGen, pageB) {
		t.Fatal("navigation commit was dropped")
	}
	if tab.snifferReloading || tab.url != pageB || tab.committedURL != pageB {
		t.Fatalf("commit reloading=%v url=%q committed=%q, want %q committed",
			tab.snifferReloading, tab.url, tab.committedURL, pageB)
	}
}

// TestAgyWave2LaneG1SameDocumentAdvancesStillSettle guards against over-correction: a route the
// committed page moves itself to, and a fragment navigation that supersedes a provisional
// reload, must still advance the committed URL and settle the guard so sniffing resumes.
func TestAgyWave2LaneG1SameDocumentAdvancesStillSettle(t *testing.T) {
	t.Run("SPA query advance", func(t *testing.T) {
		const (
			v1 = "https://site.test/watch?v=1"
			v2 = "https://site.test/watch?v=2"
		)
		a, st, tab := laneG1Browser(t, v1)
		a.browserSyncObservedURL(st, tab, nil, tab.viewGen, v2)
		if tab.snifferReloading {
			t.Fatal("SPA route advance left the reload guard set")
		}
		if tab.url != v2 || tab.committedURL != v2 {
			t.Fatalf("SPA route advance url=%q committed=%q, want %q", tab.url, tab.committedURL, v2)
		}
		req := laneG1DrainRequest(tab)
		if !st.claimBrowserManualDrain(&req) {
			t.Fatal("SPA route advance kept manual sniffing blocked")
		}
		st.cancelBrowserDrain()
	})

	t.Run("provisional reload superseded by a fragment", func(t *testing.T) {
		const page = "https://site.test/watch"
		a, st, tab := laneG1LiveBrowser(t, page)
		a.browserLoadURL(st, tab, page+"#part2")
		if tab.snifferReloading {
			t.Fatal("same-document fragment navigation left the reload guard set")
		}
		if tab.url != page+"#part2" || tab.committedURL != page+"#part2" {
			t.Fatalf("fragment advance url=%q committed=%q, want %q", tab.url, tab.committedURL, page+"#part2")
		}
		// A second fragment on the same document must still match the advanced committed URL.
		tab.snifferReloading = true
		tab.loading = true
		a.browserLoadURL(st, tab, page+"#part3")
		if tab.snifferReloading {
			t.Fatal("follow-up fragment navigation left the reload guard set")
		}
		if tab.committedURL != page+"#part3" {
			t.Fatalf("follow-up fragment committed=%q, want %q", tab.committedURL, page+"#part3")
		}
	})
}
