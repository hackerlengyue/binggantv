package main

// Built-in WebView stream-sniffer browser and browser-bookmark UI (APTV Ch. 3.6 & Ch. 9.4.3).
//
// The window is native Lobe MyGo UI around one mygo.WebView per tab. Each tab's page gets
// browser.SnifferPreloadScript injected into every frame, so media requests are recorded while
// the user browses; the window drains them through a context-bounded Page.EvalContext on a timer
// (and on demand) and classifies them in Go (browser.ParseSniffedJSON). A sniffed stream can then
// be played by kankan with the page's Referer/User-Agent, saved into a writable config as a
// channel, or copied.
//
// The pages are untrusted: an OnWillNavigate policy allows plain web pages on any site and keeps
// script, local-file, data, blob and app schemes out, and every page callback carries the WebView
// generation it came from so Home, a crash or a replacement view cannot be overwritten by a stale
// event.
//
// Window-specific state lives in browserStates, keyed by *app, so this file never touches the
// app struct: window.go calls attachBrowserWindow when the window opens and cleanupBrowserState
// (via closeBrowserRuntime) when it closes.

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	_ "image/png"
	"math"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

// Adaptive sniffer polling intervals: fast while a page is loading, recently navigated, audible
// without streams, or while the sniffer drawer is open; relaxed when settled and drawer closed.
// Event callbacks (DOMReady, DidFinishLoad, AudibleChanged, drawer open, tab switch) wake the
// poller immediately with a short coalescing gap so streams surface without waiting for a tick.
const (
	browserSnifferFastPollInterval = 450 * time.Millisecond
	browserSnifferIdlePollInterval = 2000 * time.Millisecond
	browserSnifferBurstWindow      = 8 * time.Second
	browserSnifferWakeMinGap       = 120 * time.Millisecond
	browserHistoryRefreshDelay     = 150 * time.Millisecond
	browserCrashRetryLimit         = 2
	browserCrashRetryWindow        = 30 * time.Second
	browserFindDebounce            = 100 * time.Millisecond
	browserWebViewInitTimeout      = 20 * time.Second
	browserWebView2RuntimeURL      = "https://go.microsoft.com/fwlink/p/?LinkId=2124703"
)

// browserSnifferDrainTimeout bounds one drain evaluation. A page that stopped answering (an
// unresponsive script, a hung renderer) would otherwise hold the drain goroutine forever; with
// the bound, the next poll of the active tab starts again. It is a variable so tests can shorten
// it.
var browserSnifferDrainTimeout = 2 * time.Second

// browserTab is one tab of the browser window: its page, address-bar draft and sniffed streams.
// webView is nil on the start page (a tab has no native page until it navigates) and in headless
// tests, where no native window exists.
//
// viewGen counts the tab's WebView generations: it grows whenever a view is created, destroyed or
// detected dead, so a page callback that was queued by an old view can tell it no longer belongs
// to the tab (and must not restore its URL or ingest its streams). navGen counts page
// navigations of the current view; a drain snapshot carries it so streams are only ingested while
// the page they came from is still the one displayed.
//
// stopGen is the navigation epoch of the current view: it grows on Stop, on an explicit Navigate,
// Reload or Home, and when the page starts a navigation of its own, so a page callback that was
// queued before one of those can prove it is stale instead of restoring the old URL or setting
// loading again. stopped marks a page the user stopped: until the page navigates itself or the
// app loads another page, a navigation commit that arrives from the stopped page (even one the
// platform delivers after Stop) is not applied.
// browserZoomMin, browserZoomMax, browserZoomDefault and browserZoomStep bound per-tab page zoom.
const (
	browserZoomMin     = 0.5
	browserZoomMax     = 2.0
	browserZoomDefault = 1.0
	browserZoomStep    = 0.1
)

type browserTab struct {
	id    string
	title string
	url   string
	// committedURL is the URL of the document the tab's live WebView has actually committed.
	// url may run ahead of it: browserLoadURL records the requested address before a
	// cross-document load commits, while the outgoing document is still displayed (and can still
	// report titles and URLs). Fragment detection and the outgoing-page URL sync compare against
	// this field so they describe the document the user is looking at, not the one requested.
	committedURL string
	addressInput string
	loading      bool
	muted        bool
	audible      bool
	canGoBack    bool
	canGoForward bool
	zoomFactor   float64
	stopped      bool
	stoppedURL   string
	webView      *mygo.WebView
	initTimer    *time.Timer
	historyTimer *time.Timer
	viewGen      uint64
	navGen       uint64
	stopGen      uint64
	lastNavAt    time.Time
	userAgent    string
	collector    *browser.StreamCollector
	collectorRev uint64
	navStatus    string
	attachErr    string
	crashRetries int
	lastCrashAt  time.Time

	snifferAckID        string
	snifferResetGen     uint64
	snifferResetPending bool
	snifferReloading    bool
	snifferPage         browser.SnifferPage
	// snifferBridge is the capability token of the page preload this tab injected: only a caller
	// holding it can drain, acknowledge or clear the page's capture queue. It is replaced with
	// every WebView, so the secret never outlives the document it guards.
	snifferBridge *browser.SnifferBridge

	// Memoized toolbar bookmark state, keyed by (url, st.bookmarkRev).
	bookmarkedURL string
	bookmarkedRev uint64
	bookmarked    bool

	// Memoized tab strip display title, keyed by (title, url, homeFallback).
	displayTitleSrc  string
	displayTitleURL  string
	displayTitleHome string
	displayTitleVal  string

	// Memoized playable and primary counts, keyed by (collectorRev, collectorTotal).

	// Memoized sorted sniffer drawer list and keys, keyed by (collectorRev, collectorTotal, filter).
	drawerCacheRev      uint64
	drawerCacheTotal    int
	drawerCacheFilter   string
	drawerCacheCards    []browserSnifferCard
	drawerCacheChanKeys []string
	drawerCacheChanLang i18n.Lang
	drawerCacheOK       bool
}

// browserWindowState holds everything one browser window shows. mu guards the tab list, the
// active tab, the host window, the drain in flight and the fields the polling goroutine reads
// (url/title/webView); the render pass runs on the UI thread and reads plain fields.
type browserWindowState struct {
	mu                sync.Mutex
	hostWin           *mygo.Window
	closed            bool
	tabs              []*browserTab
	activeTabID       string
	showBookmarks     bool
	showSniffer       bool
	snifferDrawerOpen atomic.Bool
	snifferFilter     string
	bookmarks         []model.BrowserBookmark
	bookmarkURLSet    map[string]struct{}
	bookmarkRev       uint64
	// bookmarkLoadSeq keeps earlier refreshes from publishing over newer ones.
	bookmarkLoadSeq    uint64
	bookmarksLoaded    bool
	bookmarkLoading    bool
	bookmarkWriting    bool
	bookmarkWriteEpoch uint64
	bookmarkErr        string
	statusMsg          string
	statusErr          bool
	pollStop           chan struct{}
	pollWake           chan struct{}
	drainSeq           uint64
	drainCancel        context.CancelFunc
	drainTab           *browserTab
	drainNavGen        uint64
	drainManual        bool
	drainManualPending bool
	drainManualTab     *browserTab
	drainManualClaim   uint64
	// addressHandle identifies the toolbar's address input across builds, so Cmd+L can put
	// the caret (and the selection) there from the keyboard shortcut pass.
	addressHandle ui.Handle
	addressFocus  string
	// Inline find-in-page bar state (Cmd+F).
	findOpen         bool
	findFocusPending bool
	findQuery        string
	findActive       int
	findMatches      int
	findSearched     bool
	findSeq          uint64
	findHandle       ui.Handle
	findTimer        *time.Timer
	findEvalMu       sync.Mutex
	findStops        map[*mygo.WebView]struct{}
	// findStopQueued collapses repeated stopBrowserFind calls into one waiter: closing the bar,
	// switching tabs and navigating all queue a stop, and without it each close would park another
	// goroutine on findEvalMu.
	findStopQueued bool
}

// browserStates keys per-window browser state by app, so this file needs no field on app.
var browserStates sync.Map // map[*app]*browserWindowState

var browserSurfaceFocus = focusBrowserNativeSurface

func newBrowserTab() *browserTab {
	return &browserTab{
		id:         store.NewID("btab"),
		zoomFactor: browserZoomDefault,
		collector:  browser.NewStreamCollector(),
	}
}

func newBrowserWindowState() *browserWindowState {
	st := &browserWindowState{snifferFilter: "all"}
	tab := newBrowserTab()
	st.tabs = []*browserTab{tab}
	st.activeTabID = tab.id
	return st
}

// browserState returns the live browser state of a, creating the start tab on first use.
func (a *app) browserState() *browserWindowState {
	if v, ok := browserStates.Load(a); ok {
		if st, ok := v.(*browserWindowState); ok {
			return st
		}
	}
	fresh := newBrowserWindowState()
	actual, _ := browserStates.LoadOrStore(a, fresh)
	return actual.(*browserWindowState)
}

// attachBrowserWindow stores the host window that builds this view. window.go calls it right
// after creating the window, before the first frame, so tabs can create their web views.
func (a *app) attachBrowserWindow(win *mygo.Window) {
	st := a.browserState()
	st.mu.Lock()
	st.hostWin = win
	st.mu.Unlock()
	a.browserEnsureTab(st)
	a.ensureBrowserBookmarks(st)
	if win != nil {
		a.startBrowserSnifferPolling(st)
	}
}

// closeBrowserRuntime tears the native side down: polling stops, every tab's web view is
// destroyed, and the host window reference is cleared. The state entry is dropped, so a later
// open starts from a clean start tab.
func (a *app) closeBrowserRuntime() {
	v, ok := browserStates.Load(a)
	if !ok {
		return
	}
	st, ok := v.(*browserWindowState)
	if !ok {
		browserStates.Delete(a)
		return
	}
	st.stopBrowserSnifferPolling()
	st.mu.Lock()
	st.bookmarkWriting = false
	st.bookmarkLoading = false
	st.closeBrowserFindLocked()
	tabs := st.tabs
	views := make([]*mygo.WebView, 0, len(tabs))
	for _, tab := range tabs {
		tab.stopWebViewInitTimerLocked()
		tab.stopHistoryTimerLocked()
		if tab.webView != nil {
			views = append(views, tab.webView)
			tab.webView = nil
			tab.snifferBridge = nil
		}
		// A callback queued by a page of the closing window is stale from here on.
		tab.viewGen++
		tab.navGen++
	}
	st.tabs = nil
	st.activeTabID = ""
	st.hostWin = nil
	st.mu.Unlock()
	for _, wv := range views {
		if !wv.IsDestroyed() {
			wv.Destroy()
		}
	}
	browserStates.Delete(a)
}

// cleanupBrowserState is the window-closed hook: it is closeBrowserRuntime under the name
// window.go's OnClosed handler expects.
func (a *app) cleanupBrowserState() {
	a.closeBrowserRuntime()
}

// closeBrowserWindow closes the native window through the shared hook, falling back to the
// attached host window when no window manager is present.
func (a *app) closeBrowserWindow() {
	a.dispatchMu.RLock()
	fn := a.closeBrowserFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
		return
	}
	if win := a.browserState().hostWindow(); win != nil {
		win.Close()
	}
}

// hostWindow returns the attached native window, or nil when the view runs headless.
func (st *browserWindowState) hostWindow() *mygo.Window {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.hostWin
}

func (st *browserWindowState) setStatus(msg string, isErr bool) {
	st.mu.Lock()
	st.statusMsg = msg
	st.statusErr = isErr
	st.mu.Unlock()
}

func (st *browserWindowState) status() (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.statusMsg != "" {
		return st.statusMsg, st.statusErr
	}
	if tab := st.activeTabLocked(); tab != nil {
		return tab.navStatus, tab.navStatus != ""
	}
	return "", false
}

// A new navigation error on the active tab supersedes older action feedback.
func (st *browserWindowState) setTabStatusLocked(tab *browserTab, msg string) {
	tab.navStatus = msg
	if st.activeTabLocked() == tab {
		st.statusMsg, st.statusErr = "", false
	}
}

func (st *browserWindowState) setTabStatus(tab *browserTab, msg string) {
	st.mu.Lock()
	st.setTabStatusLocked(tab, msg)
	st.mu.Unlock()
}

func (st *browserWindowState) dismissStatus() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.statusMsg != "" {
		st.statusMsg, st.statusErr = "", false
	} else if tab := st.activeTabLocked(); tab != nil {
		tab.navStatus = ""
	}
}

// activeTabLocked returns the selected tab; st.mu must be held.
func (st *browserWindowState) activeTabLocked() *browserTab {
	for _, tab := range st.tabs {
		if tab.id == st.activeTabID {
			return tab
		}
	}
	if len(st.tabs) > 0 {
		return st.tabs[0]
	}
	return nil
}

// activeTab returns the selected tab, or nil when the window has none.
func (st *browserWindowState) activeTab() *browserTab {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.activeTabLocked()
}

// hasTabLocked reports whether tab still belongs to this window, so a late page event never
// mutates a closed tab. st.mu must be held.
func (st *browserWindowState) hasTabLocked(tab *browserTab) bool {
	if tab == nil {
		return false
	}
	for _, t := range st.tabs {
		if t == tab {
			return true
		}
	}
	return false
}

// viewCurrent reports whether tab still shows the page view created as generation viewGen. Every
// WebView callback and every asynchronous drain result asks before it changes tab state: Home
// destroys the view (nil and a new generation), and a replacement view is another generation, so
// an answer that was queued by the old page is dropped instead of restoring its URL or refilling
// the collector.
func (st *browserWindowState) viewCurrent(tab *browserTab, wv *mygo.WebView, viewGen uint64) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.viewCurrentLocked(tab, wv, viewGen)
}

// viewCurrentLocked is viewCurrent with st.mu held.
func (st *browserWindowState) viewCurrentLocked(tab *browserTab, wv *mygo.WebView, viewGen uint64) bool {
	return !st.closed && st.hasTabLocked(tab) && tab.webView == wv && tab.viewGen == viewGen
}

// browserCallbackEpoch snapshots the tab's navigation epoch when a page event fires, before its
// handler is queued to the UI thread. Applying the callback later requires the epoch to be
// unchanged: Stop, an explicit Navigate/Reload/Home and a new page navigation all grow it, so a
// callback that was queued before one of those is dropped instead of undoing it.
func (st *browserWindowState) browserCallbackEpoch(tab *browserTab) uint64 {
	if tab == nil {
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return tab.stopGen
}

// beginBrowserUserNavigation records that the live page started a navigation of its own (a link
// click handled by OnWillNavigate, or a user history navigation MyGo does not report there): it
// clears a stop and opens a new navigation epoch, so late callbacks from the page it leaves
// cannot apply to the page it opens.
func (st *browserWindowState) beginBrowserUserNavigation(tab *browserTab) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	beginBrowserUserNavigationLocked(tab)
	tab.resetCrashBudgetLocked()
	st.mu.Unlock()
}

func beginBrowserUserNavigationLocked(tab *browserTab) {
	tab.stopped = false
	tab.stoppedURL = ""
	tab.stopGen++
}

// browserPageResumesStopLocked recognizes same-origin history navigation, including
// a return to the stopped URL in a newer epoch of the same document.
func browserPageResumesStopLocked(tab *browserTab, page browser.SnifferPage) bool {
	if !tab.stopped || !browser.SameOrigin(page.Href, tab.stoppedURL) {
		return false
	}
	previous := tab.snifferPage
	sameDocument := previous.Document != "" && previous.Document == page.Document
	if sameDocument && page.Epoch < previous.Epoch {
		return false
	}
	return page.Href != tab.stoppedURL || sameDocument && page.Epoch > previous.Epoch
}

// browserNavigationEpoch opens a fresh epoch for history or swipe commits
// that bypass OnWillNavigate after the user stopped the old page.
func (st *browserWindowState) browserNavigationEpoch(tab *browserTab, wv *mygo.WebView, viewGen uint64, rawURL string) (uint64, bool) {
	trimmedURL := strings.TrimSpace(rawURL)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.viewCurrentLocked(tab, wv, viewGen) {
		return 0, false
	}
	if tab.stopped && trimmedURL != "" && trimmedURL != tab.stoppedURL &&
		shouldAllowBrowserNavigation(trimmedURL) && !strings.EqualFold(trimmedURL, "about:blank") {
		beginBrowserUserNavigationLocked(tab)
	}
	return tab.stopGen, true
}

// callbackCurrentLocked reports whether a callback queued from wv at stopGen still describes the
// tab's current page and navigation epoch. The view generation catches Home and replaced views;
// the epoch catches Stop and a newer navigation of the same view.
func (st *browserWindowState) callbackCurrentLocked(tab *browserTab, wv *mygo.WebView, viewGen, stopGen uint64) bool {
	return st.viewCurrentLocked(tab, wv, viewGen) && tab.stopGen == stopGen
}

// manualDrainOwnsSlot reports whether a manual sniff currently owns the window's drain slot. The
// periodic screen poll checks it before draining so a poll tick never cancels the user's sniff
// before its own deadline.
func (st *browserWindowState) manualDrainOwnsSlot() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return (st.drainCancel != nil && st.drainManual) || st.drainManualPending
}

// manualDrainBusy reports whether a manual sniff is pending or running for tab.
func (st *browserWindowState) manualDrainBusy(tab *browserTab) bool {
	if tab == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.drainManualPending && st.drainManualTab == tab {
		return true
	}
	return st.drainCancel != nil && st.drainManual && st.drainTab == tab
}

// wakeBrowserSniffer nudges the background sniffer loop to drain the active tab promptly without
// waiting for the next polling interval. Safe from any goroutine and a no-op when headless.
func (st *browserWindowState) wakeBrowserSniffer() {
	if st == nil {
		return
	}
	st.mu.Lock()
	wake := st.pollWake
	st.mu.Unlock()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// setShowSniffer updates the sniffer drawer visibility and mirrors it into the atomic flag the
// background poller reads without racing with UI writes. When opened, it immediately wakes the
// sniffer loop so fresh streams appear right away.
func (st *browserWindowState) setShowSniffer(open bool) {
	st.showSniffer = open
	st.snifferDrawerOpen.Store(open)
	if open {
		st.showBookmarks = false
		st.wakeBrowserSniffer()
	}
}

// nextSnifferPollInterval picks an adaptive polling cadence: fast while the page is loading,
// recently navigated, audible without streams, or while the sniffer drawer is open; relaxed when
// steady and the drawer is closed.
func (st *browserWindowState) nextSnifferPollInterval() time.Duration {
	if st == nil {
		return browserSnifferIdlePollInterval
	}
	drawerOpen := st.snifferDrawerOpen.Load()
	st.mu.Lock()
	tab := st.activeTabLocked()
	if tab == nil || tab.webView == nil || tab.viewGen == 0 {
		st.mu.Unlock()
		return browserSnifferIdlePollInterval
	}
	loading := tab.loading
	audible := tab.audible
	recentlyNavigated := !tab.lastNavAt.IsZero() && time.Since(tab.lastNavAt) < browserSnifferBurstWindow
	collector := tab.collector
	st.mu.Unlock()
	if loading || drawerOpen || recentlyNavigated {
		return browserSnifferFastPollInterval
	}
	if audible && (collector == nil || collector.Count() == 0) {
		return browserSnifferFastPollInterval
	}
	return browserSnifferIdlePollInterval
}

// browserDrainManualKey tags a drain context as a user-initiated "sniff now" evaluation so the
// default evaluator forces a DOM and resource scan.
type browserDrainManualKey struct{}
type browserDrainAckKey struct{}
type browserDrainResetKey struct{}
type browserDrainBridgeKey struct{}

// snifferBridgeOrNew returns the tab's bridge, creating one for a tab that has no WebView yet (a
// headless tab in tests, or a tab whose view is about to be built). The secret is per tab, so two
// tabs never share a drain capability.
func (tab *browserTab) snifferBridgeOrNew() *browser.SnifferBridge {
	if tab == nil {
		return nil
	}
	if tab.snifferBridge == nil {
		tab.snifferBridge = browser.NewSnifferBridge()
	}
	return tab.snifferBridge
}

// browserDrainRequest snapshots what one drain started from: the tab and page it reads, the
// generations that must still match for its result to count, and the page context the streams it
// finds carry.
type browserDrainRequest struct {
	seq         uint64
	resetGen    uint64
	reset       bool
	tab         *browserTab
	webView     *mygo.WebView
	viewGen     uint64
	navGen      uint64
	pageURL     string
	title       string
	userAgent   string
	manual      bool
	manualClaim uint64
}

// browserDrainResult is one finished drain waiting to be applied on the UI thread.
type browserDrainResult struct {
	request browserDrainRequest
	drain   browser.SnifferDrain
	liveURL string
	err     error
}

// browserDrainEvalFunc evaluates the drain script of one page. Tests replace browserDrainEval to
// simulate a page that never answers.
type browserDrainEvalFunc func(wv *mygo.WebView, ctx context.Context) (any, error)

// errBrowserNoPage reports that a drain target has no live page left to evaluate.
var errBrowserNoPage = errors.New("没有可嗅探的页面")

// errBrowserDrainOversized reports that a page answered a drain with more text than the drain
// script is allowed to return, so the payload was discarded unparsed.
var errBrowserDrainOversized = errors.New("嗅探结果超出大小限制")

// errBrowserNoBridge reports that a drain request carried no sniffer bridge, so the script it
// would have evaluated could not be authenticated against the page's own preload.
var errBrowserNoBridge = errors.New("嗅探会话已失效")

// browserDrainPayloadLimit is the largest drain answer accepted from a page.
const browserDrainPayloadLimit = browser.SnifferDrainPayloadLimit

// browserDrainEval is the drain evaluation the window uses. It is context-bounded, so the
// sniffer goroutine returns even when the page stopped answering or its view was destroyed.
var browserDrainEval browserDrainEvalFunc = func(wv *mygo.WebView, ctx context.Context) (any, error) {
	if wv == nil || wv.IsDestroyed() {
		return nil, errBrowserNoPage
	}
	ackID, _ := ctx.Value(browserDrainAckKey{}).(string)
	manual, _ := ctx.Value(browserDrainManualKey{}).(bool)
	resetID, _ := ctx.Value(browserDrainResetKey{}).(string)
	bridge, _ := ctx.Value(browserDrainBridgeKey{}).(*browser.SnifferBridge)
	if !bridge.Validate() {
		// Without the page's own bridge nothing may be drained: the preload would answer an
		// unauthenticated caller with "[]" anyway, and a script without a secret must never be
		// evaluated against a page that is not ours.
		return nil, errBrowserNoBridge
	}
	script := bridge.DrainScript(manual, ackID, resetID)
	return wv.Page().EvalContext(ctx, script)
}

// browserNavStateOf reads a live WebView's back/forward availability on navigation transitions so
// the toolbar never crosses the native WebView bridge on every UI frame.
var browserNavStateOf = func(wv *mygo.WebView) (canGoBack, canGoForward bool) {
	if wv == nil || wv.IsDestroyed() {
		return false, false
	}
	page := wv.Page()
	return page.CanGoBack(), page.CanGoForward()
}

// browserRefreshNavButtons refreshes a tab's cached back/forward flags when wv is still current.
func (st *browserWindowState) browserRefreshNavButtons(tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	if tab == nil || !browserWebViewAlive(wv) {
		return
	}
	back, forward := browserNavStateOf(wv)
	st.mu.Lock()
	if st.viewCurrentLocked(tab, wv, viewGen) {
		tab.canGoBack = back
		tab.canGoForward = forward
	}
	st.mu.Unlock()
}

// browserHostWindowActive reports whether the browser host window is visible and not minimized.
// Periodic sniffer polling skips JS evaluation while hidden or minimized. Tests may replace this
// hook to verify hidden/minimized polling suppression headlessly.
var browserHostWindowActive = func(win *mygo.Window) bool {
	if win == nil {
		return true
	}
	return win.IsVisible() && !win.IsMinimized()
}

// browserLivePageURL reads the live WebView's current URL off the UI thread.
var browserLivePageURL = func(wv *mygo.WebView) string {
	if wv == nil || wv.IsDestroyed() {
		return ""
	}
	return strings.TrimSpace(wv.Page().URL())
}

var browserPageIsLoading = func(wv *mygo.WebView) bool {
	return wv != nil && !wv.IsDestroyed() && wv.Page().IsLoading()
}

// browserSetViewMuted applies a tab's persistent mute state to one of its pages. A view is muted
// as soon as it is created, so a muted tab stays silent when Home destroys its page and a later
// navigation builds a replacement.
var browserSetViewMuted = func(wv *mygo.WebView, muted bool) {
	if wv == nil || wv.IsDestroyed() {
		return
	}
	wv.Page().SetAudioMuted(muted)
}

// browserSetViewZoom applies a tab's persistent zoom factor to one of its pages.
var browserSetViewZoom = func(wv *mygo.WebView, factor float64) {
	if wv == nil || wv.IsDestroyed() {
		return
	}
	wv.Page().SetZoomFactor(factor)
}

// browserFindInPage runs a page find query. Tests replace it to verify find-bar wiring headlessly.
var browserFindInPage = func(wv *mygo.WebView, text string, opts mygo.FindOptions) (mygo.FindResult, error) {
	if wv == nil || wv.IsDestroyed() {
		return mygo.FindResult{}, nil
	}
	return wv.Page().FindInPage(text, opts)
}

// browserStopFindInPage clears active find highlights on a page.
var browserStopFindInPage = func(wv *mygo.WebView) {
	if wv == nil || wv.IsDestroyed() {
		return
	}
	wv.Page().StopFindInPage()
}

// browserFocusView returns keyboard focus to the live page.
var browserFocusView = func(wv *mygo.WebView) {
	if wv != nil && !wv.IsDestroyed() {
		wv.Focus()
	}
}

// browserUserAgentOf reads the page's user agent, which its sniffed streams carry, without
// touching a view that is gone.
func browserUserAgentOf(wv *mygo.WebView) string {
	if wv == nil || wv.IsDestroyed() {
		return ""
	}
	return wv.Page().UserAgent()
}

// snifferRequest snapshots the active tab and its page for a drain. ok is false when the window
// has no host, no active tab, or no live page to drain.
func (st *browserWindowState) snifferRequest() (browserDrainRequest, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.hostWin == nil {
		return browserDrainRequest{}, false
	}
	tab := st.activeTabLocked()
	if tab == nil || tab.webView == nil || tab.viewGen == 0 || tab.webView.IsDestroyed() {
		return browserDrainRequest{}, false
	}
	return browserDrainRequest{
		tab:       tab,
		resetGen:  tab.snifferResetGen,
		webView:   tab.webView,
		viewGen:   tab.viewGen,
		navGen:    tab.navGen,
		pageURL:   tab.url,
		title:     tab.title,
		userAgent: tab.userAgent,
	}, true
}

// beginBrowserDrain starts the cancellation scope of one drain, replacing (and canceling) a stale
// drain in flight. The returned sequence identifies it for finishBrowserDrain. ok is false when a
// background drain must stand down because a manual sniff owns the slot, or because a background
// drain for the exact same tab and navigation generation is already in flight.
func (st *browserWindowState) beginBrowserDrain(req browserDrainRequest) (context.Context, context.CancelFunc, uint64, bool) {
	st.mu.Lock()
	if !st.browserDrainCurrentLocked(req) {
		st.clearStaleManualDrainClaimLocked(req)
		st.mu.Unlock()
		return nil, nil, 0, false
	}
	if req.manual && (st.drainManualPending || req.manualClaim != 0) && !st.ownsManualDrainClaimLocked(req) {
		st.mu.Unlock()
		return nil, nil, 0, false
	}
	if !req.manual {
		if (st.drainCancel != nil && st.drainManual) || st.drainManualPending {
			st.mu.Unlock()
			return nil, nil, 0, false
		}
		if st.drainCancel != nil && st.drainTab == req.tab && st.drainNavGen == req.navGen {
			st.mu.Unlock()
			return nil, nil, 0, false
		}
	}
	prev := st.drainCancel
	st.drainSeq++
	seq := st.drainSeq
	ctx, cancel := context.WithTimeout(context.Background(), browserSnifferDrainTimeout)
	ctx = context.WithValue(ctx, browserDrainAckKey{}, req.tab.snifferAckID)
	ctx = context.WithValue(ctx, browserDrainBridgeKey{}, req.tab.snifferBridgeOrNew())
	if req.tab.snifferResetPending {
		ctx = context.WithValue(ctx, browserDrainResetKey{}, strconv.FormatUint(req.resetGen, 10))
	}
	st.drainCancel = cancel
	st.drainTab = req.tab
	st.drainNavGen = req.navGen
	st.drainManual = req.manual
	if req.manual {
		st.drainManualPending = false
		st.drainManualTab = nil
	}
	st.mu.Unlock()
	if prev != nil {
		prev()
	}
	return ctx, cancel, seq, true
}

func (st *browserWindowState) ownsManualDrainClaimLocked(req browserDrainRequest) bool {
	return req.manual && st.drainManualPending && st.drainManualTab == req.tab &&
		st.drainManualClaim == req.manualClaim
}

// clearStaleManualDrainClaimLocked releases the pending slot when its manual request can no longer
// start. The claim ID distinguishes canceled requests from later clicks on the same tab.
func (st *browserWindowState) clearStaleManualDrainClaimLocked(req browserDrainRequest) {
	if !st.ownsManualDrainClaimLocked(req) {
		return
	}
	st.drainManualPending = false
	st.drainManualTab = nil
}

// finishBrowserDrain clears the drain handle beginBrowserDrain installed, if it still is the
// current one.
func (st *browserWindowState) finishBrowserDrain(seq uint64) {
	st.mu.Lock()
	if st.drainSeq == seq {
		st.drainCancel = nil
		st.drainTab = nil
		st.drainNavGen = 0
		st.drainManual = false
	}
	st.mu.Unlock()
}

// cancelBrowserDrain aborts the drain in flight: its EvalContext returns at once instead of
// waiting on a page the window is leaving.
func (st *browserWindowState) cancelBrowserDrain() {
	st.mu.Lock()
	cancel := st.drainCancel
	st.drainCancel = nil
	st.drainTab = nil
	st.drainNavGen = 0
	st.drainManual = false
	st.drainManualPending = false
	st.drainManualTab = nil
	st.drainSeq++
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// cancelBrowserDrainFor aborts the drain in flight when it targets tab.
func (st *browserWindowState) cancelBrowserDrainFor(tab *browserTab) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	if st.drainManualPending && st.drainManualTab == tab {
		st.drainManualPending = false
		st.drainManualTab = nil
	}
	if st.drainTab != tab {
		st.mu.Unlock()
		return
	}
	cancel := st.drainCancel
	st.drainCancel = nil
	st.drainTab = nil
	st.drainNavGen = 0
	st.drainManual = false
	st.drainSeq++
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// startBrowserSnifferPolling starts the per-window adaptive drain loop once.
func (a *app) startBrowserSnifferPolling(st *browserWindowState) {
	st.mu.Lock()
	if st.closed || st.pollStop != nil {
		st.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	wake := make(chan struct{}, 1)
	st.pollStop = stop
	st.pollWake = wake
	st.mu.Unlock()
	appDone := a.baseContext().Done()
	go func() {
		timer := time.NewTimer(st.nextSnifferPollInterval())
		defer timer.Stop()
		var lastDrain time.Time
		resetTimer := func() {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(st.nextSnifferPollInterval())
		}
		for {
			select {
			case <-stop:
				return
			case <-appDone:
				return
			case <-wake:
				if gap := browserSnifferWakeMinGap - time.Since(lastDrain); gap > 0 {
					coalesce := time.NewTimer(gap)
					select {
					case <-stop:
						coalesce.Stop()
						return
					case <-appDone:
						coalesce.Stop()
						return
					case <-coalesce.C:
					}
				}
				if !st.manualDrainOwnsSlot() && browserHostWindowActive(st.hostWindow()) {
					lastDrain = time.Now()
					a.drainBrowserSniffer(st)
				}
				resetTimer()
			case <-timer.C:
				if !st.manualDrainOwnsSlot() && browserHostWindowActive(st.hostWindow()) {
					lastDrain = time.Now()
					a.drainBrowserSniffer(st)
				}
				resetTimer()
			}
		}
	}()
}

// stopBrowserSnifferPolling stops the drain ticker if it runs, and aborts a drain in flight.
func (st *browserWindowState) stopBrowserSnifferPolling() {
	st.mu.Lock()
	stop := st.pollStop
	st.closed = true
	st.pollStop = nil
	st.pollWake = nil
	st.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	st.cancelBrowserDrain()
}

// drainBrowserSniffer drains the active tab's page. It runs on the sniffer goroutine; the
// evaluation is bounded and cancelable, so one unresponsive page cannot stop the poller for the
// window (and a tab switch or Home aborts it immediately).
func (a *app) drainBrowserSniffer(st *browserWindowState) {
	req, ok := st.snifferRequest()
	if !ok {
		return
	}
	if runtime.GOOS == "darwin" {
		a.reconcileBrowserLoad(st, req)
	}
	a.runBrowserDrain(st, req)
}

// MyGo's WKWebView backend suppresses cancellation errors. Check the native
// loading state on the existing poll so a load with no callback can settle.
func (a *app) reconcileBrowserLoad(st *browserWindowState, req browserDrainRequest) {
	st.mu.Lock()
	loading := st.viewCurrentLocked(req.tab, req.webView, req.viewGen) && req.tab.navGen == req.navGen && req.tab.loading
	epoch := req.tab.stopGen
	st.mu.Unlock()
	if loading {
		a.dispatchQuiet(func() windowScope {
			if a.applyBrowserCancelledLoad(st, req.tab, req.webView, req.viewGen, epoch) {
				return winScopeBrowser
			}
			return winScopeNone
		})
	}
}

// startBrowserDrain runs one drain off the UI thread. The manual "sniff now" action uses it, so
// a page's evaluation never blocks a render pass.
func (a *app) startBrowserDrain(st *browserWindowState, req browserDrainRequest) {
	go a.runBrowserDrain(st, req)
}

// runBrowserDrain evaluates one drain with the window's evaluation and hands its payload to the
// UI thread.
func (a *app) runBrowserDrain(st *browserWindowState, req browserDrainRequest) {
	a.runBrowserDrainWith(st, req, browserDrainEval)
}

// runBrowserDrainWith is runBrowserDrain with the evaluation it uses, which tests replace.
func (a *app) runBrowserDrainWith(st *browserWindowState, req browserDrainRequest, eval browserDrainEvalFunc) {
	if !req.manual && !browserHostWindowActive(st.hostWindow()) {
		return
	}
	ctx, cancel, seq, ok := st.beginBrowserDrain(req)
	if !ok {
		return
	}
	req.seq = seq
	resetID, _ := ctx.Value(browserDrainResetKey{}).(string)
	req.reset = resetID != ""
	manualQueued := false
	defer func() {
		if !manualQueued {
			st.finishBrowserDrain(seq)
		}
	}()
	defer cancel()
	if req.userAgent == "" && req.webView != nil {
		if ua := browserUserAgentOf(req.webView); ua != "" {
			req.userAgent = ua
			st.mu.Lock()
			if st.viewCurrentLocked(req.tab, req.webView, req.viewGen) {
				req.tab.userAgent = ua
			}
			st.mu.Unlock()
		}
	}
	evalCtx := ctx
	if req.manual {
		evalCtx = context.WithValue(ctx, browserDrainManualKey{}, true)
	}
	raw, evalErr := eval(req.webView, evalCtx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		raw, evalErr = nil, ctxErr
	}
	if !st.browserDrainCurrent(req) {
		return
	}
	payload, _ := raw.(string)
	var drain browser.SnifferDrain
	// Check the raw byte length before trimming or copying the answer into the JSON decoder.
	if len(payload) > browserDrainPayloadLimit {
		payload = ""
		evalErr = errBrowserDrainOversized
	} else if evalErr == nil {
		drain = browser.ParseSnifferDrain(payload)
	}
	liveURL := browserLivePageURL(req.webView)
	if !req.manual && (!req.reset || evalErr != nil) {
		trimmed := strings.TrimSpace(payload)
		pageOnly := strings.HasPrefix(trimmed, `[{"__kankanPage":`)
		if evalErr != nil || trimmed == "" || trimmed == "[]" || pageOnly {
			page := drain.Page
			observedURL := liveURL
			if observedURL == "" {
				observedURL = req.pageURL
			}
			if page.Href == "" {
				page.Href = liveURL
			} else if !browser.SameOrigin(page.Href, observedURL) {
				return
			}
			pageChanged := false
			st.mu.Lock()
			if st.viewCurrentLocked(req.tab, req.webView, req.viewGen) {
				if browserPageResumesStopLocked(req.tab, page) || !req.tab.stopped && (page.Href != "" && req.tab.snifferPage != page ||
					req.tab.snifferPage.Href == "" && req.tab.url != page.Href && browser.SnifferPageKey(page.Href) != "") {
					pageChanged = true
				} else if req.tab.title != req.title {
					pageChanged = true
				}
			}
			st.mu.Unlock()
			if !pageChanged {
				// Idle periodic drain with no new streams and unchanged page URL/title:
				// do not dispatch a no-op repaint to the browser window.
				return
			}
		}
	}
	// The result only ever lands in this window's sniffer drawer, so the dispatch dirties the
	// browser window alone instead of every open window.
	manualQueued = req.manual
	a.dispatchTo(winScopeBrowser, func() {
		if req.manual {
			defer st.finishBrowserDrain(seq)
		}
		a.completeBrowserDrain(st, browserDrainResult{request: req, drain: drain, liveURL: liveURL, err: evalErr})
	})
}

// browserDrainCurrent reports whether the page a drain started from is still the active page of
// this window: same tab, same WebView, same view and navigation generation.
func (st *browserWindowState) browserDrainCurrent(req browserDrainRequest) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.browserDrainCurrentLocked(req)
}

func (st *browserWindowState) browserDrainCurrentLocked(req browserDrainRequest) bool {
	return !st.closed && st.activeTabLocked() == req.tab &&
		st.viewCurrentLocked(req.tab, req.webView, req.viewGen) &&
		!req.tab.snifferReloading && req.tab.navGen == req.navGen && req.tab.snifferResetGen == req.resetGen &&
		(req.seq == 0 || st.drainSeq == req.seq)
}

// completeBrowserDrain applies a finished drain on the UI thread. A drain whose tab, view or page
// generation changed meanwhile (Home, a new page, a closed tab) is dropped, so a late answer can
// never restore an old page or refill the collector with another page's streams.
func (a *app) completeBrowserDrain(st *browserWindowState, res browserDrainResult) {
	req := res.request
	if !st.browserDrainCurrent(req) {
		return
	}
	page := res.drain.Page
	if page.Href == "" {
		// Use the observation from this evaluation. A route change since then
		// cannot vouch for a batch collected on the stopped page.
		a.browserSyncObservedURL(st, req.tab, req.webView, req.viewGen, res.liveURL)
	}
	added, applied := a.applyBrowserDrainResult(st, res)
	if applied && page.Href != "" && page.Href != req.pageURL {
		st.browserRefreshNavButtons(req.tab, req.webView, req.viewGen)
	}
	if !req.manual {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	evalErr := res.err
	switch {
	case evalErr != nil:
		if errors.Is(evalErr, context.Canceled) || errors.Is(evalErr, errBrowserNoPage) {
			return
		}
		if !st.browserDrainCurrent(req) {
			return
		}
		if errors.Is(evalErr, context.DeadlineExceeded) {
			st.setStatus(tr("页面无响应，已取消本次嗅探"), true)
			return
		}
		st.setStatus(tr("嗅探失败：")+evalErr.Error(), true)
	case !applied:
		return
	case added > 0:
		a.setNotice(i18n.Tf(a.settings.language, "已嗅探到 %d 个视频流", added), false)
	default:
		a.setInfoNotice(tr("未发现新的视频流"))
	}
}

// applyBrowserDrainResult ingests the payload of a successful drain, but only while the page it
// came from is still the one the active tab shows. applied reports whether the result was
// current; added counts the streams it contributed.
func (a *app) applyBrowserDrainResult(st *browserWindowState, res browserDrainResult) (int, bool) {
	req := res.request
	if res.err != nil {
		return 0, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.browserDrainCurrentLocked(req) {
		return 0, false
	}
	tab := req.tab
	if browser.SnifferPageKey(tab.url) == "" ||
		(req.pageURL != "" && !browser.SameOrigin(tab.url, req.pageURL)) ||
		(res.liveURL != "" && !browser.SameOrigin(tab.url, res.liveURL)) {
		return 0, false
	}
	page := res.drain.Page
	if tab.stopped {
		observed := page
		if observed.Href == "" {
			observed.Href = res.liveURL
		}
		if !browserPageResumesStopLocked(tab, observed) {
			return 0, false
		}
		beginBrowserUserNavigationLocked(tab)
		if page.Href == "" {
			st.updateBrowserPageURLLocked(tab, observed.Href)
			if observed.Href != "" {
				// The drain ran in the live view, so the URL it observed is the committed
				// document's.
				tab.committedURL = observed.Href
			}
		}
	}
	if page.Href != "" {
		previous := tab.snifferPage
		sameDocument := previous.Document != "" && previous.Document == page.Document
		if sameDocument && page.Epoch < previous.Epoch {
			return 0, false
		}
		// The drained href is page-controlled text: an ad or player script can put any address in
		// it. Only a route change on the address Go's own WebView already shows may update the tab
		// and the address bar, so the payload can rewrite an SPA path/query/hash but never send the
		// window to a site the WebView has not actually loaded.
		if !browser.SameOrigin(page.Href, tab.url) {
			// The claim was collapsed, so this answer carries nothing the window can learn: keep
			// the recorded route untouched instead of letting a spoofed epoch retire the captures
			// the real page made.
			return 0, true
		}
		sameRoute := page.Href == tab.url
		if !sameRoute {
			pageKey := browser.SnifferPageKey(page.Href)
			sameRoute = pageKey == browser.SnifferPageKey(tab.url)
			if !sameRoute && ((req.pageURL != tab.url && pageKey == browser.SnifferPageKey(req.pageURL)) ||
				(tab.loading && sameDocument && page.Epoch == previous.Epoch)) {
				return 0, false
			}
		}
		epochChanged := sameDocument && page.Epoch > previous.Epoch
		documentChanged := previous.Document != "" && page.Document != "" && !sameDocument
		if sameRoute && (epochChanged || documentChanged) {
			browserClearCollectedStreamsLocked(tab)
		}
		if previous.Document != page.Document || epochChanged {
			tab.snifferAckID = ""
		}
		// URL updates clear the collector on a route change. Document and epoch
		// changes also retire captures if the address stayed the same.
		st.updateBrowserPageURLLocked(tab, page.Href)
		// The page reported its own route while it was the live document, so the committed URL
		// advances with it: a later fragment navigation must compare against the new route.
		tab.committedURL = page.Href
		tab.snifferPage = page
	}
	if tab.collector.RetireFrameEpochs(res.drain.FrameEpochs) {
		tab.collectorRev++
	}
	streams := res.drain.Streams(tab.url, tab.title, req.userAgent)
	added := browserAddSniffedStreamsLocked(tab, streams)
	if req.reset {
		tab.snifferResetPending = false
	}
	if res.drain.BatchID != "" {
		tab.snifferAckID = res.drain.BatchID
	}
	return added, true
}

// ingestSniffedJSON classifies and adds streams to the tab's collector.
func (a *app) ingestSniffedJSON(st *browserWindowState, tab *browserTab, rawJSON, pageURL, pageTitle, userAgent string) int {
	if tab == nil {
		return 0
	}
	streams := browser.ParseSniffedJSON(rawJSON, pageURL, pageTitle, userAgent)
	st.mu.Lock()
	defer st.mu.Unlock()
	return browserAddSniffedStreamsLocked(tab, streams)
}

func browserAddSniffedStreamsLocked(tab *browserTab, streams []browser.SniffedStream) int {
	if len(streams) == 0 {
		return 0
	}
	if tab.collector == nil {
		tab.collector = browser.NewStreamCollector()
	}
	added := 0
	for _, stream := range streams {
		if tab.collector.Add(stream) {
			added++
		}
	}
	if added > 0 {
		tab.collectorRev++
	}
	return added
}

// browserDrainSnifferNow is the manual "sniff now" action. It never blocks the render pass: the
// drain runs off the UI thread and its result returns through dispatch, applied only while the
// tab still shows the page the sniff started from.
func (a *app) browserDrainSnifferNow(st *browserWindowState) int {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if st.activeTab() == nil {
		a.setInfoNotice(tr("没有打开的标签页"))
		return 0
	}
	req, ok := st.snifferRequest()
	if !ok {
		a.setInfoNotice(tr("当前页面暂无可嗅探的视频流"))
		return 0
	}
	if !st.claimBrowserManualDrain(&req) {
		return 0
	}
	a.startBrowserDrain(st, req)
	return 0
}

func (st *browserWindowState) claimBrowserManualDrain(req *browserDrainRequest) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.browserDrainCurrentLocked(*req) || st.drainManualPending || (st.drainCancel != nil && st.drainManual) {
		return false
	}
	st.drainManualClaim++
	st.drainManualPending = true
	st.drainManualTab = req.tab
	req.manual = true
	req.manualClaim = st.drainManualClaim
	return true
}

// browserClearSniffer drops every stream collected by the active tab.
func (a *app) browserClearSniffer(st *browserWindowState) {
	st.mu.Lock()
	tab := st.activeTabLocked()
	if tab == nil {
		st.mu.Unlock()
		return
	}
	browserClearCollectedStreamsLocked(tab)
	tab.snifferAckID = ""
	tab.snifferResetGen++
	tab.snifferResetPending = tab.webView != nil && !tab.webView.IsDestroyed()
	st.mu.Unlock()

	st.cancelBrowserDrainFor(tab)
	st.setStatus(i18n.T(a.settings.language, "已清空嗅探结果"), false)
	st.wakeBrowserSniffer()
}

// browserFilterStreams keeps the streams matching one filter pill. "all" (and any unknown value)
// keeps everything.
func browserFilterStreams(streams []browser.SniffedStream, filter string) []browser.SniffedStream {
	switch filter {
	case "primary", "backup", "ad":
	default:
		return streams
	}
	kind := browser.StreamKind(filter)
	out := make([]browser.SniffedStream, 0, len(streams))
	for _, stream := range streams {
		if stream.Kind == kind {
			out = append(out, stream)
		}
	}
	return out
}

// Tabs.

// browserEnsureTab returns the active tab, creating the first one when the window has none.
func (a *app) browserEnsureTab(st *browserWindowState) *browserTab {
	st.mu.Lock()
	defer st.mu.Unlock()
	if tab := st.activeTabLocked(); tab != nil {
		return tab
	}
	tab := newBrowserTab()
	st.tabs = append(st.tabs, tab)
	st.activeTabID = tab.id
	return tab
}

// browserNewTab opens a start-page tab, or reports the tab limit without changing anything.
func (a *app) browserNewTab(st *browserWindowState) *browserTab {
	st.mu.Lock()
	if len(st.tabs) >= browser.MaxTabs {
		st.statusMsg = i18n.Tf(a.settings.language, "最多同时打开 %d 个标签页", browser.MaxTabs)
		st.statusErr = true
		st.mu.Unlock()
		return nil
	}
	tab := newBrowserTab()
	st.tabs = append(st.tabs, tab)
	st.statusMsg = ""
	st.statusErr = false
	st.mu.Unlock()
	a.browserActivateTab(st, tab.id)
	return tab
}

// browserActivateTab selects a tab by id, aborting the previous tab's sniff in flight and
// nudging the sniffer loop when switching to a tab with a live page.
func (a *app) browserActivateTab(st *browserWindowState, id string) {
	changed := false
	hasLiveTarget := false
	var prevWV *mygo.WebView
	st.mu.Lock()
	prev := st.activeTabLocked()
	for _, tab := range st.tabs {
		if tab.id == id {
			changed = st.activeTabID != id
			st.activeTabID = id
			hasLiveTarget = tab.webView != nil && !tab.webView.IsDestroyed()
			break
		}
	}
	if changed {
		st.addressFocus = ""
		st.statusMsg, st.statusErr = "", false
	}
	if changed && st.findOpen {
		if prev != nil {
			prevWV = prev.webView
		}
		st.closeBrowserFindLocked()
	}
	st.mu.Unlock()
	if changed {
		st.cancelBrowserDrainFor(prev)
		if prevWV != nil {
			st.stopBrowserFind(prevWV)
		}
		if hasLiveTarget {
			st.wakeBrowserSniffer()
		}
	}
}

// browserActivateTabByIndex switches directly to the 0-based tab slot (Cmd+1..8).
func (a *app) browserActivateTabByIndex(st *browserWindowState, idx int) {
	st.mu.Lock()
	if idx < 0 || idx >= len(st.tabs) {
		st.mu.Unlock()
		return
	}
	id := st.tabs[idx].id
	st.mu.Unlock()
	a.browserActivateTab(st, id)
}

// browserStepTab moves to the next (+1) or previous (-1) tab, wrapping around.
func (a *app) browserStepTab(st *browserWindowState, delta int) {
	st.mu.Lock()
	n := len(st.tabs)
	if n <= 1 {
		st.mu.Unlock()
		return
	}
	cur := 0
	for i, tab := range st.tabs {
		if tab.id == st.activeTabID {
			cur = i
			break
		}
	}
	next := (cur + delta) % n
	if next < 0 {
		next += n
	}
	id := st.tabs[next].id
	st.mu.Unlock()
	a.browserActivateTab(st, id)
}

func (a *app) browserNewTabFocusAddress(st *browserWindowState) {
	if tab := a.browserNewTab(st); tab != nil {
		browserSurfaceFocus(st.hostWindow())
		st.addressFocus = tab.id
	}
}

// closeActiveBrowserTab handles Close only when a neighbouring tab remains.
func (a *app) closeActiveBrowserTab(st *browserWindowState) bool {
	st.mu.Lock()
	if len(st.tabs) <= 1 {
		st.mu.Unlock()
		return false
	}
	id := st.activeTabLocked().id
	st.mu.Unlock()
	a.browserCloseTab(st, id)
	return true
}

// browserCloseTab closes a tab, destroys its web view, and picks a neighbour. Closing the last
// tab leaves a fresh start tab behind, so the window never shows an empty shell.
func (a *app) browserCloseTab(st *browserWindowState, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	st.mu.Lock()
	idx := -1
	for i, tab := range st.tabs {
		if tab.id == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		st.mu.Unlock()
		return
	}
	closed := st.tabs[idx]
	closed.stopWebViewInitTimerLocked()
	closed.stopHistoryTimerLocked()
	wv := closed.webView
	wasActive := st.activeTabLocked() == closed
	if wasActive || st.addressFocus == closed.id {
		st.addressFocus = ""
	}
	wake := false
	closed.webView = nil
	closed.snifferBridge = nil
	closed.viewGen++
	closed.navGen++
	closed.stopGen++
	st.tabs = append(st.tabs[:idx:idx], st.tabs[idx+1:]...)
	if wasActive {
		st.statusMsg, st.statusErr = "", false
		st.closeBrowserFindLocked()
		switch {
		case len(st.tabs) == 0:
			tab := newBrowserTab()
			st.tabs = append(st.tabs, tab)
			st.activeTabID = tab.id
		case idx < len(st.tabs):
			st.activeTabID = st.tabs[idx].id
		default:
			st.activeTabID = st.tabs[len(st.tabs)-1].id
		}
		active := st.activeTabLocked()
		wake = active != nil && active.webView != nil && !active.webView.IsDestroyed()
	}
	st.mu.Unlock()
	st.cancelBrowserDrainFor(closed)
	if wv != nil && !wv.IsDestroyed() {
		wv.Destroy()
	}
	if wake {
		st.wakeBrowserSniffer()
	}
}

// Navigation.

// browserSubmitAddress navigates the active tab to what its address bar holds.
func (a *app) browserSubmitAddress(st *browserWindowState, tab *browserTab) {
	if tab == nil {
		return
	}
	a.browserNavigate(st, tab, tab.addressInput)
}

func (st *browserWindowState) blurBrowserAddress(c *ui.Context, tab *browserTab) {
	st.addressHandle.CancelFocus(c)
	st.addressFocus = ""
	st.mu.Lock()
	wv := tab.webView
	st.mu.Unlock()
	browserFocusView(wv)
}

// browserNavigate turns one address-bar entry into a URL and loads it.
func (a *app) browserNavigate(st *browserWindowState, tab *browserTab, input string) {
	if tab == nil {
		return
	}
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		st.setTabStatus(tab, i18n.T(a.settings.language, "请输入网页地址或搜索内容"))
		return
	}
	normalized, err := browser.NormalizeAddressInput(trimmed)
	if err != nil {
		st.setTabStatus(tab, i18n.T(a.settings.language, err.Error()))
		return
	}
	// An address-bar entry is an explicit navigation: whatever the sniffer collected belongs to
	// the page the user is leaving, even when the entry stays on the same site.
	st.browserClearCollectedStreams(tab)
	a.browserLoadURL(st, tab, normalized)
}

var browserWebViewAlive = func(wv *mygo.WebView) bool {
	return wv != nil && !wv.IsDestroyed()
}

// stripBrowserFragment drops a URL's fragment, leaving the address of its document.
func stripBrowserFragment(rawURL string) string {
	base, _, _ := strings.Cut(rawURL, "#")
	return base
}

// isSameDocumentFragmentNav reports whether navigating from prevURL to nextURL
// only changes or re-targets the fragment on the same document (which emits no
// commit/finish callbacks and keeps the current document in place).
func isSameDocumentFragmentNav(prevURL, nextURL string) bool {
	prevBase := stripBrowserFragment(prevURL)
	nextBase, _, hasFrag := strings.Cut(nextURL, "#")
	return hasFrag && prevBase != "" && prevBase == nextBase
}

// browserLoadURL loads a normalized URL into a tab, creating its web view on first navigation.
func (a *app) browserLoadURL(st *browserWindowState, tab *browserTab, rawURL string) {
	if tab == nil {
		return
	}
	normalized, err := browser.NormalizeAddressInput(strings.TrimSpace(rawURL))
	if err != nil {
		st.setTabStatus(tab, i18n.T(a.settings.language, err.Error()))
		return
	}
	hosted := st.hostWindow() != nil
	st.mu.Lock()
	// The fragment check describes the document the live view still shows. tab.url already holds
	// the requested address, which a cross-document load has not committed yet.
	prevURL := tab.committedURL
	wv := tab.webView
	hasLiveView := browserWebViewAlive(wv)
	st.updateBrowserPageURLLocked(tab, normalized)
	tab.addressInput = normalized
	tab.attachErr = ""
	tab.navStatus = ""
	tab.loading = hosted
	fragmentNav := hasLiveView && isSameDocumentFragmentNav(prevURL, normalized)
	// Only clear a provisional reload guard immediately when no live outgoing document can be
	// drained (headless or creating a fresh view) or when the load is a same-document fragment
	// navigation that never emits commit/finish callbacks. Cross-document loads on an existing
	// live view keep the guard until commit/finish so periodic drains cannot evaluate the outgoing
	// document under the new navGen and refill the collector before the new document commits.
	if !hosted || !hasLiveView || fragmentNav {
		tab.snifferReloading = false
	} else {
		// Any cross-document or full reload on an existing live view replaces the
		// outgoing document; arm the guard until commit/finish so periodic drains
		// cannot evaluate the outgoing document under the new navGen even when
		// starting from an idle committed page.
		tab.snifferReloading = true
	}
	if !hasLiveView {
		// No view survives, so no committed document exists until the replacement's first load
		// commits.
		tab.committedURL = ""
	} else if fragmentNav {
		// A fragment navigation keeps the document in place and never commits a new one, so the
		// live document's URL now carries the new fragment: later fragment checks must match it.
		tab.committedURL = normalized
	}
	beginBrowserUserNavigationLocked(tab)
	tab.navGen++
	tab.lastNavAt = time.Now()
	tab.resetCrashBudgetLocked()
	if st.activeTabLocked() == tab {
		st.clearBrowserFindLocked()
		st.statusMsg, st.statusErr = "", false
	}
	st.mu.Unlock()
	st.cancelBrowserDrainFor(tab)
	if hasLiveView {
		st.stopBrowserFind(wv)
		a.browserLoadWebView(st, tab, wv, normalized)
		return
	}
	if hosted {
		a.browserEnsureWebView(st, tab, normalized)
		return
	}
	st.mu.Lock()
	tab.loading = false
	st.mu.Unlock()
}

// browserDesktopUASuffix appends a Safari version token on macOS so video sites
// treat the embedded WKWebView as full desktop Safari instead of a bare WebView
// that gets degraded fallbacks or "please download app" prompts.
func browserDesktopUASuffix() string {
	if runtime.GOOS == "darwin" {
		return "Version/18.0 Safari/605.1.15"
	}
	return ""
}

// isBenignBrowserLoadError reports whether a WebView load error is an ordinary
// navigation cancellation (redirect, clicking another link, user Stop) rather
// than a real failure worth surfacing in the status bar.
func isBenignBrowserLoadError(e *mygo.LoadError) bool {
	if e == nil {
		return true
	}
	if e.Code == -999 {
		return true
	}
	if isWebView2LoadError(e) {
		// WebView2 reports superseded navigations as OperationCanceled (14).
		return e.Code == 14
	}
	lower := strings.ToLower(strings.TrimSpace(e.Description))
	return strings.Contains(lower, "cancel") || strings.Contains(lower, "aborted")
}

func isWebView2LoadError(e *mygo.LoadError) bool {
	if e == nil {
		return false
	}
	return strings.Contains(strings.ToUpper(e.Description), "COREWEBVIEW2_WEB_ERROR_STATUS")
}

func browserLoadErrorDescription(language string, e *mygo.LoadError) string {
	if e == nil {
		return ""
	}
	if !isWebView2LoadError(e) {
		return e.Description
	}
	switch e.Code {
	case 1:
		return i18n.T(language, "网站的安全证书与其地址不匹配")
	case 2:
		return i18n.T(language, "网站的安全证书已过期")
	case 3:
		return i18n.T(language, "客户端证书无效")
	case 4:
		return i18n.T(language, "网站的安全证书已被吊销")
	case 5:
		return i18n.T(language, "网站的安全证书无效")
	case 6:
		return i18n.T(language, "无法访问服务器")
	case 7:
		return i18n.T(language, "连接超时")
	case 8:
		return i18n.T(language, "服务器返回了无效的 HTTP 响应")
	case 9, 11:
		return i18n.T(language, "网络连接已断开")
	case 10:
		return i18n.T(language, "服务器重置了连接")
	case 12:
		return i18n.T(language, "无法连接到服务器")
	case 13:
		return i18n.T(language, "无法解析网站地址")
	case 15:
		return i18n.T(language, "无法重定向页面")
	case 16:
		return i18n.T(language, "浏览器发生意外错误")
	case 17:
		return i18n.T(language, "网站要求登录")
	case 18:
		return i18n.T(language, "代理服务器需要身份验证")
	default:
		return e.Description
	}
}

// browserAttachErrorText renders the tab's attach failure in the UI language
// (BUG-067). The tab carries a stable zh-Hans phrase rather than an English
// literal, so every reader — the preview card, and a card redrawn after the user
// switches language — shows it translated. A message from outside this list (an
// OS error passed through from MyGo) is shown as it is.
func browserAttachErrorText(language, attachErr string) string {
	switch attachErr {
	case "":
		return ""
	case browserWebViewInitTimeoutErr:
		return i18n.T(language, browserWebViewInitTimeoutErr)
	default:
		return attachErr
	}
}

// browserWebViewInitTimeoutErr is the attach error of a WebView2 page that never
// finished starting. It is a dictionary key, so it stays zh-Hans here and is
// translated at render time.
const browserWebViewInitTimeoutErr = "WebView2 未能在限定时间内启动完成，请选择重试重新启动。"

// browserOpenLinkInTab handles target="_blank" and window.open() links from a
// live WebView: opens them in a new browser tab when under MaxTabs, or in the
// current tab when at capacity, so clicking video cards never escapes to the
// system browser or dies silently under PageOptions.Untrusted.
func (a *app) browserOpenLinkInTab(st *browserWindowState, sourceTab *browserTab, rawURL string) {
	trimmed := strings.TrimSpace(rawURL)
	if !shouldAllowBrowserNavigation(trimmed) || strings.EqualFold(trimmed, "about:blank") {
		return
	}
	target := sourceTab
	st.mu.Lock()
	canOpenNew := len(st.tabs) < browser.MaxTabs
	st.mu.Unlock()
	if canOpenNew {
		if created := a.browserNewTab(st); created != nil {
			target = created
		}
	}
	if target == nil {
		target = a.browserEnsureTab(st)
	}
	a.browserLoadURL(st, target, trimmed)
}

// browserSyncLivePageURL keeps tab.url (and addressInput when unfocused) aligned
// with SPA pushState/replaceState route changes that do not fire OnDidNavigate.
func (a *app) browserSyncLivePageURL(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	a.browserSyncObservedURL(st, tab, wv, viewGen, browserLivePageURL(wv))
}

func (a *app) browserSyncObservedURL(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64, liveURL string) {
	if tab == nil || liveURL == "" || !shouldAllowBrowserNavigation(liveURL) || strings.EqualFold(liveURL, "about:blank") {
		return
	}
	st.mu.Lock()
	if !st.viewCurrentLocked(tab, wv, viewGen) {
		st.mu.Unlock()
		return
	}
	if tab.stopped && browserPageResumesStopLocked(tab, browser.SnifferPage{Href: liveURL}) {
		beginBrowserUserNavigationLocked(tab)
	} else if tab.stopped || (tab.snifferPage.Href != "" && tab.snifferPage.Href == tab.url) {
		st.mu.Unlock()
		return
	}
	// A cross-document load is in flight: tab.url already names the requested document, but the
	// WebView still shows the committed one. Any URL the live page reports now belongs to that
	// outgoing document (its own URL, a fragment on it, or a route it moved itself to), so it must
	// neither replace the pending address nor settle the reload guard the incoming load owns: only
	// that load's commit or finish may do so. A route change while tab.url and the committed URL
	// already agree is the page moving itself, handled below.
	if (tab.snifferReloading || tab.loading) &&
		stripBrowserFragment(tab.url) != stripBrowserFragment(tab.committedURL) {
		st.mu.Unlock()
		return
	}
	if tab.url == liveURL {
		st.mu.Unlock()
		return
	}
	st.updateBrowserPageURLLocked(tab, liveURL)
	// A page that moved itself will not commit a new document, so the advance also settles a
	// provisional reload: leaving the guard set would gate the sniffer on a navigation that
	// never reports finishing. The live view reported this URL, so it is the committed document.
	tab.committedURL = liveURL
	tab.snifferReloading = false
	st.mu.Unlock()
	st.browserRefreshNavButtons(tab, wv, viewGen)
}

func (st *browserWindowState) updateBrowserPageURLLocked(tab *browserTab, target string) {
	if tab.url != target {
		if browser.SnifferPageKey(tab.url) != browser.SnifferPageKey(target) {
			browserClearCollectedStreamsLocked(tab)
			tab.snifferAckID = ""
		}
		tab.url = target
		tab.lastNavAt = time.Now()
	}
	if st.addressFocus != tab.id {
		tab.addressInput = target
	}
}

// browserEnsureWebView creates the tab's native page with the sniffer preload script, or loads
// the new URL when the page already exists.
func (a *app) browserEnsureWebView(st *browserWindowState, tab *browserTab, target string) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	win := st.hostWin
	if win == nil || st.closed || !st.hasTabLocked(tab) {
		st.mu.Unlock()
		return
	}
	existing := tab.webView
	zoom := browserTabZoomLocked(tab)
	st.mu.Unlock()
	if existing != nil && !existing.IsDestroyed() {
		a.browserMarkLoading(st, tab)
		a.browserLoadWebView(st, tab, existing, target)
		return
	}
	// Every new document gets its own capability: the bridge that guarded the view this one
	// replaces must never be presentable by the page that replaces it, and the bridge is only
	// committed onto the tab once the view exists, together with it (BUG-117).
	bridge := browser.NewSnifferBridge()
	wv, err := win.NewWebView(mygo.WebViewOptions{
		URL: "",
		Page: mygo.PageOptions{
			Untrusted:        true,
			PreloadScript:    bridge.PreloadScript(),
			PreloadAllFrames: true,
			PictureInPicture: true,
			SwipeNavigation:  true,
			PinchZoom:        true,
			ZoomFactor:       zoom,
			UserAgentSuffix:  browserDesktopUASuffix(),
			Autoplay:         mygo.AutoplayAllow,
		},
		BackgroundColor: "light-dark(#f8f8f8, #0d0d0d)",
	})
	if err != nil {
		st.mu.Lock()
		tab.attachErr = err.Error()
		tab.loading = false
		// No view took the bridge, so nothing holds its secret: drop it rather than leave a
		// capability for a page that does not exist.
		tab.snifferBridge = nil
		tab.navStatus = ""
		st.mu.Unlock()
		return
	}
	gen := browserAdoptWebView(st, tab, wv)
	// The new view's preload carries this bridge: commit it with the view, under the same lock
	// that makes the view current, so a drain of the new page presents the new secret only.
	st.mu.Lock()
	if st.viewCurrentLocked(tab, wv, gen) {
		tab.snifferBridge = bridge
	}
	st.mu.Unlock()
	a.bindBrowserWebView(st, tab, wv, gen)
	if runtime.GOOS == "windows" {
		// NewWebView returns before WebView2 creates the environment and
		// controller. Their failure may only appear in MyGo's native log.
		st.mu.Lock()
		tab.initTimer = time.AfterFunc(browserWebViewInitTimeout, func() {
			a.dispatchTo(winScopeBrowser, func() {
				a.expireBrowserWebViewInit(st, tab, wv, gen)
			})
		})
		st.mu.Unlock()
	}
	a.browserLoadWebView(st, tab, wv, target)
}

// stopWebViewInitTimerLocked marks the view as ready or abandons the attempt.
// A timeout already queued for dispatch also checks this field.
func (tab *browserTab) stopWebViewInitTimerLocked() {
	if tab.initTimer != nil {
		tab.initTimer.Stop()
		tab.initTimer = nil
	}
}

func (tab *browserTab) stopHistoryTimerLocked() {
	if tab.historyTimer != nil {
		tab.historyTimer.Stop()
		tab.historyTimer = nil
	}
}

func (a *app) expireBrowserWebViewInit(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	// LoadURL bypasses OnWillNavigate. On Windows IsLoading becomes true in
	// NavigationStarting, after the WebView2 controller exists.
	loading := browserPageIsLoading(wv)
	st.mu.Lock()
	if !st.viewCurrentLocked(tab, wv, viewGen) || tab.initTimer == nil {
		st.mu.Unlock()
		return
	}
	tab.stopWebViewInitTimerLocked()
	if loading {
		st.mu.Unlock()
		return
	}
	tab.webView = nil
	// The WebView that carried this bridge is gone, so its capability secret must go with it:
	// a later view builds a fresh one (BUG-117).
	tab.snifferBridge = nil
	tab.viewGen++
	tab.committedURL = ""
	tab.loading = false
	tab.attachErr = "WebView2 未能在限定时间内启动完成，请选择重试重新启动。"
	tab.navStatus = ""
	st.mu.Unlock()
	st.cancelBrowserDrainFor(tab)
	if wv != nil && !wv.IsDestroyed() {
		wv.Destroy()
	}
}

var browserLoadPageURL = func(wv *mygo.WebView, target string) error {
	if wv == nil || wv.IsDestroyed() {
		return nil
	}
	return wv.Page().LoadURL(target)
}

func (a *app) browserLoadWebView(st *browserWindowState, tab *browserTab, wv *mygo.WebView, target string) {
	if err := browserLoadPageURL(wv, target); err != nil {
		st.mu.Lock()
		tab.loading = false
		tab.snifferReloading = false
		st.setTabStatusLocked(tab, i18n.T(a.settings.language, "页面加载失败：")+err.Error())
		st.mu.Unlock()
	}
}

// browserAdoptWebView records a freshly created view on the tab, applies the tab's persistent
// page state (its mute) to it, and starts a new view generation that invalidates every callback
// of the view it replaces. It returns the new generation.
func browserAdoptWebView(st *browserWindowState, tab *browserTab, wv *mygo.WebView) uint64 {
	st.mu.Lock()
	tab.stopWebViewInitTimerLocked()
	tab.webView = wv
	tab.viewGen++
	gen := tab.viewGen
	tab.loading = true
	tab.attachErr = ""
	// The new view starts empty: no document is committed in it until its first load lands.
	tab.committedURL = ""
	tab.snifferAckID = ""
	tab.snifferResetPending = false
	tab.snifferReloading = false
	tab.snifferPage = browser.SnifferPage{}
	tab.stopped = false
	tab.stoppedURL = ""
	tab.audible = false
	tab.canGoBack = false
	tab.canGoForward = false
	tab.userAgent = ""
	tab.lastNavAt = time.Now()
	tab.stopGen++
	muted := tab.muted
	zoom := browserTabZoomLocked(tab)
	st.mu.Unlock()
	if muted {
		browserSetViewMuted(wv, true)
	}
	if math.Abs(zoom-browserZoomDefault) > 0.001 {
		browserSetViewZoom(wv, zoom)
	}
	return gen
}

// browserMarkLoading marks the tab as loading and starts a new navigation generation, so a
// result that answers the previous page is not applied to the new one.
func (a *app) browserMarkLoading(st *browserWindowState, tab *browserTab) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	markBrowserLoadingLocked(tab)
	st.mu.Unlock()
	st.cancelBrowserDrainFor(tab)
}

func markBrowserLoadingLocked(tab *browserTab) {
	tab.navStatus = ""
	tab.loading = true
	beginBrowserUserNavigationLocked(tab)
	tab.navGen++
	tab.lastNavAt = time.Now()
	tab.attachErr = ""
}

// browserWillNavigate records controller readiness even when policy blocks the URL.
func (st *browserWindowState) browserWillNavigate(tab *browserTab, wv *mygo.WebView, gen uint64, e *mygo.NavigateEvent) bool {
	allowed := shouldAllowBrowserNavigation(e.URL)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.viewCurrentLocked(tab, wv, gen) {
		tab.stopWebViewInitTimerLocked()
		if allowed {
			beginBrowserUserNavigationLocked(tab)
			if e.UserInitiated {
				tab.resetCrashBudgetLocked()
			}
		}
	}
	return allowed
}

// bindBrowserWebView wires page events back into the tab. Navigation and title updates come from
// the page; a render-process crash auto-reloads the page (APTV Ch. 9.4.3). Every handler captures
// the view, its generation and the navigation epoch when the event fires, so an event queued by
// a view Home destroyed, by a replacement view, or by the page as it was before Stop, a reload or
// a newer navigation is ignored instead of overwriting the current page.
func (a *app) bindBrowserWebView(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	page := wv.Page()
	page.SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		targetURL := strings.TrimSpace(req.URL)
		if shouldAllowBrowserNavigation(targetURL) && !strings.EqualFold(targetURL, "about:blank") {
			a.dispatchTo(winScopeBrowser, func() {
				if !st.viewCurrent(tab, wv, viewGen) {
					return
				}
				a.browserOpenLinkInTab(st, tab, targetURL)
			})
		}
		return nil
	})
	page.OnWillNavigate(func(e *mygo.NavigateEvent) {
		if e == nil {
			return
		}
		if st.browserWillNavigate(tab, wv, viewGen, e) {
			return
		}
		// The page is untrusted: only plain web pages may take the main frame. Without this
		// handler MyGo blocks every cross-origin link, which breaks ordinary browsing; with it,
		// links to other sites work while script, local-file, data and app schemes stay out.
		// Preventing the navigation cancels it, and a cancelled navigation never commits or
		// finishes, so nothing else would ever clear the loading state the attempt left behind:
		// WKWebView then spins on a spinner that never stops (BUG-116). The epoch is taken here,
		// before the block, so a callback queued behind a Stop or a newer navigation is dropped
		// by applyBrowserLoadFinished instead of ending the page it did not start. The notice is
		// only for a navigation the user started, and only while the block is still current: a
		// page that keeps assigning a script URL in a loop must not spam the status line, and a
		// status from before a navigation must not land on the page that replaced it.
		epoch := st.browserCallbackEpoch(tab)
		notify := e.UserInitiated
		e.PreventDefault()
		a.dispatchTo(winScopeBrowser, func() {
			var msg string
			if notify {
				msg = i18n.T(a.settings.language, "已拦截不安全的页面跳转")
			}
			a.applyBrowserLoadFinishedOutcome(st, tab, wv, viewGen, epoch, msg, false)
		})
	})
	page.OnDidNavigate(func(rawURL string) {
		a.browserDidNavigate(st, tab, wv, viewGen, rawURL)
	})
	page.OnDOMReady(func() {
		epoch := st.browserCallbackEpoch(tab)
		a.dispatchTo(winScopeBrowser, func() {
			st.mu.Lock()
			current := st.callbackCurrentLocked(tab, wv, viewGen, epoch) && !tab.stopped
			st.mu.Unlock()
			if !current {
				return
			}
			st.browserRefreshNavButtons(tab, wv, viewGen)
			st.wakeBrowserSniffer()
		})
	})
	page.OnDidFinishLoad(func() {
		epoch := st.browserCallbackEpoch(tab)
		a.dispatchTo(winScopeBrowser, func() {
			if !a.applyBrowserLoadFinished(st, tab, wv, viewGen, epoch, "") {
				return
			}
			st.browserRefreshNavButtons(tab, wv, viewGen)
			st.wakeBrowserSniffer()
		})
	})
	page.OnDidFailLoad(func(e *mygo.LoadError) {
		a.browserDidFailLoad(st, tab, wv, viewGen, e)
	})
	page.OnAudibleChanged(func(audible bool) {
		a.dispatchTo(winScopeBrowser, func() {
			st.mu.Lock()
			if !st.viewCurrentLocked(tab, wv, viewGen) {
				st.mu.Unlock()
				return
			}
			becameAudible := audible && !tab.audible
			tab.audible = audible
			st.mu.Unlock()
			if becameAudible {
				st.wakeBrowserSniffer()
			}
		})
	})
	page.OnPageTitleUpdated(func(e *mygo.TitleEvent) {
		if e == nil {
			return
		}
		title := browserOneLine(e.Title)
		epoch := st.browserCallbackEpoch(tab)
		a.dispatchTo(winScopeBrowser, func() {
			if a.applyBrowserTitle(st, tab, wv, viewGen, epoch, title) {
				a.browserSyncLivePageURL(st, tab, wv, viewGen)
			}
		})
	})
	page.OnRenderProcessGone(func(reason string) {
		a.dispatchTo(winScopeBrowser, func() {
			a.browserRecoverWebView(st, tab, wv, viewGen, reason)
		})
	})
}

func (a *app) browserDidNavigate(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64, rawURL string) {
	if strings.EqualFold(strings.TrimSpace(rawURL), "about:blank") {
		return
	}
	epoch, current := st.browserNavigationEpoch(tab, wv, viewGen, rawURL)
	if !current {
		return
	}
	a.dispatchTo(winScopeBrowser, func() {
		if !a.applyBrowserNavigation(st, tab, wv, viewGen, epoch, rawURL) {
			return
		}
		st.browserRefreshNavButtons(tab, wv, viewGen)
		st.wakeBrowserSniffer()
	})
}

func (a *app) browserDidFailLoad(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64, e *mygo.LoadError) {
	if e == nil {
		return
	}
	loadError := *e
	epoch := st.browserCallbackEpoch(tab)
	a.dispatchTo(winScopeBrowser, func() {
		if loadError.Code == -999 {
			a.applyBrowserCancelledLoad(st, tab, wv, viewGen, epoch)
			return
		}
		var msg string
		if !isBenignBrowserLoadError(&loadError) {
			description := browserLoadErrorDescription(a.settings.language, &loadError)
			msg = i18n.T(a.settings.language, "页面加载失败：") + description
		}
		if a.applyBrowserLoadFinishedOutcome(st, tab, wv, viewGen, epoch, msg, false) {
			st.browserRefreshNavButtons(tab, wv, viewGen)
		}
	})
}

func (a *app) applyBrowserCancelledLoad(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, epoch uint64) bool {
	// A superseded load can report its cancellation after the next load has
	// already started, even when both requests use the same URL.
	if browserPageIsLoading(wv) || !a.applyBrowserLoadFinishedOutcome(st, tab, wv, viewGen, epoch, "", false) {
		return false
	}
	st.browserRefreshNavButtons(tab, wv, viewGen)
	return true
}

// Only explicit navigation or a quiet retry window gives automatic recovery a
// fresh budget. A crash-looping document may commit and finish on every reload.
func (tab *browserTab) resetCrashBudgetLocked() {
	tab.crashRetries = 0
	tab.lastCrashAt = time.Time{}
}

type browserCrashAction int

const (
	browserCrashIgnore browserCrashAction = iota
	browserCrashReload
	browserCrashRecreate
	browserCrashManualRetry
)

// browserRecoverWebView reloads a crashed renderer. WebView2's browser-exited
// event means the controller itself is dead, so recovery needs a new WebView.
func (a *app) browserRecoverWebView(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64, reason string) {
	action, target := a.prepareBrowserCrashRecovery(st, tab, wv, viewGen, reason)
	if action == browserCrashIgnore {
		return
	}
	st.cancelBrowserDrainFor(tab)
	if action == browserCrashReload {
		if wv != nil && !wv.IsDestroyed() {
			wv.Page().Reload()
		}
		return
	}
	if wv != nil && !wv.IsDestroyed() {
		wv.Destroy()
	}
	if action == browserCrashRecreate {
		a.browserEnsureWebView(st, tab, target)
	}
}

func (a *app) prepareBrowserCrashRecovery(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64, reason string) (browserCrashAction, string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.viewCurrentLocked(tab, wv, viewGen) {
		return browserCrashIgnore, ""
	}
	beginBrowserUserNavigationLocked(tab)
	tab.navGen++
	now := time.Now()
	if now.Sub(tab.lastCrashAt) > browserCrashRetryWindow {
		tab.crashRetries = 0
	}
	tab.lastCrashAt = now
	browserExited := strings.Contains(strings.ToLower(reason), "browser-exited")
	retry := tab.crashRetries < browserCrashRetryLimit && (!browserExited || (st.hostWin != nil && tab.url != ""))
	tab.loading = retry
	if retry {
		tab.crashRetries++
		st.setTabStatusLocked(tab, i18n.T(a.settings.language, "页面进程异常，正在重新加载"))
		if !browserExited {
			return browserCrashReload, tab.url
		}
	}
	// Release the dead view before recreating it or showing the manual retry card.
	tab.stopWebViewInitTimerLocked()
	tab.webView = nil
	tab.snifferBridge = nil
	tab.viewGen++
	tab.committedURL = ""
	tab.snifferAckID = ""
	tab.snifferResetPending = false
	tab.snifferReloading = false
	tab.canGoBack = false
	tab.canGoForward = false
	tab.audible = false
	if retry {
		return browserCrashRecreate, tab.url
	}
	tab.attachErr = strings.TrimSpace(reason)
	if tab.attachErr == "" {
		tab.attachErr = i18n.T(a.settings.language, "浏览器发生意外错误")
	}
	tab.navStatus = ""
	return browserCrashManualRetry, tab.url
}

// applyBrowserNavigation records a navigation that committed in wv: its URL, and that the page
// is loading until it finishes, fails or is stopped. A navigation from a view the tab no longer
// shows, from before Stop, or from before a newer navigation is ignored, and a sniff of the page
// it replaces is dropped: a callback that was queued before Stop can never undo it, restore the
// stopped page's URL or set loading again over a newer page.
func (a *app) applyBrowserNavigation(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, stopGen uint64, rawURL string) bool {
	if tab == nil {
		return false
	}
	st.mu.Lock()
	if !st.callbackCurrentLocked(tab, wv, viewGen, stopGen) || tab.stopped {
		st.mu.Unlock()
		return false
	}
	tab.stopWebViewInitTimerLocked()
	if st.findOpen && st.activeTabLocked() == tab {
		st.clearBrowserFindLocked()
	}
	if trimmed := strings.TrimSpace(rawURL); trimmed != "" {
		st.updateBrowserPageURLLocked(tab, trimmed)
		// A commit replaces the document the view shows, so the committed URL follows it.
		tab.committedURL = tab.url
	}
	tab.navGen++
	tab.loading = true
	tab.snifferReloading = false
	tab.lastNavAt = time.Now()
	tab.attachErr = ""
	tab.navStatus = ""
	st.mu.Unlock()
	st.cancelBrowserDrainFor(tab)
	return true
}

// applyBrowserLoadFinished clears the loading state of the page that finished (or failed) to
// load, when the tab still shows that page. A finish delivered after Stop, or queued before a
// newer navigation, is ignored so it cannot end the newer page's loading state.
func (a *app) applyBrowserLoadFinished(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, stopGen uint64, msg string) bool {
	return a.applyBrowserLoadFinishedOutcome(st, tab, wv, viewGen, stopGen, msg, msg == "")
}

func (a *app) applyBrowserLoadFinishedOutcome(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, stopGen uint64, msg string, succeeded bool) bool {
	if tab == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.callbackCurrentLocked(tab, wv, viewGen, stopGen) || tab.stopped {
		return false
	}
	tab.stopWebViewInitTimerLocked()
	// Only a real successful load finish (never a cancelled -999 load, blocked
	// navigation, or benign load error) may record tab.url as committedURL.
	if succeeded && msg == "" && tab.url != "" &&
		(tab.committedURL == "" || stripBrowserFragment(tab.url) == stripBrowserFragment(tab.committedURL)) {
		tab.committedURL = tab.url
	}
	tab.loading = false
	tab.snifferReloading = false
	if msg != "" {
		st.setTabStatusLocked(tab, msg)
	}
	return true
}

// applyBrowserTitle records the title a page reported, when the tab still shows that page and
// navigation epoch.
func (a *app) applyBrowserTitle(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, stopGen uint64, title string) bool {
	if tab == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.callbackCurrentLocked(tab, wv, viewGen, stopGen) {
		return false
	}
	tab.title = title
	return true
}

// browserNavigateHome shows the start page and frees the tab's native page. The freed view's
// generation ends here, so its queued navigation, title and sniff answers can no longer touch
// the tab (and can never reopen the page it showed). Home also drops the page's sniffed streams,
// which belonged to the page the user left.
func (a *app) browserNavigateHome(st *browserWindowState, tab *browserTab) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	tab.stopWebViewInitTimerLocked()
	tab.stopHistoryTimerLocked()
	wv := tab.webView
	tab.webView = nil
	// Home frees the native page, so the bridge its preload carried dies with it (BUG-117).
	tab.snifferBridge = nil
	tab.viewGen++
	tab.navGen++
	tab.stopGen++
	tab.stopped = false
	tab.stoppedURL = ""
	tab.resetCrashBudgetLocked()
	tab.snifferAckID = ""
	tab.snifferResetPending = false
	tab.snifferReloading = false
	tab.snifferPage = browser.SnifferPage{}
	tab.url = ""
	tab.committedURL = ""
	tab.addressInput = ""
	tab.title = ""
	tab.loading = false
	tab.audible = false
	tab.canGoBack = false
	tab.canGoForward = false
	tab.userAgent = ""
	tab.lastNavAt = time.Time{}
	tab.attachErr = ""
	tab.navStatus = ""
	if st.activeTabLocked() == tab {
		st.statusMsg, st.statusErr = "", false
		st.closeBrowserFindLocked()
	}
	st.mu.Unlock()
	st.browserClearCollectedStreams(tab)
	st.cancelBrowserDrainFor(tab)
	if wv != nil && !wv.IsDestroyed() {
		wv.Destroy()
	}
}

// browserGoBack and browserGoForward issue the active tab's history navigation.
func (a *app) browserGoBack(st *browserWindowState, tab *browserTab) {
	a.browserHistoryStep(st, tab, false)
}

func (a *app) browserGoForward(st *browserWindowState, tab *browserTab) {
	a.browserHistoryStep(st, tab, true)
}

// browserHistoryStep moves only when the live page has an entry in that
// direction. The delayed refresh also covers same-document history changes.
func (a *app) browserHistoryStep(st *browserWindowState, tab *browserTab, forward bool) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	wv, viewGen := tab.webView, tab.viewGen
	st.mu.Unlock()
	live := wv != nil && !wv.IsDestroyed()
	if live {
		back, next := browserNavStateOf(wv)
		if (forward && !next) || (!forward && !back) {
			st.mu.Lock()
			if st.viewCurrentLocked(tab, wv, viewGen) {
				tab.canGoBack, tab.canGoForward = back, next
			}
			st.mu.Unlock()
			return
		}
	}
	st.beginBrowserUserNavigation(tab)
	browserHistoryAction(wv, forward)
	if !live {
		// No live page can settle this step with a callback, so a provisional reload the step
		// superseded must not keep gating the sniffer.
		st.mu.Lock()
		tab.snifferReloading = false
		st.mu.Unlock()
		return
	}
	st.mu.Lock()
	if st.viewCurrentLocked(tab, wv, viewGen) {
		tab.stopHistoryTimerLocked()
		epoch := tab.stopGen
		var timer *time.Timer
		timer = time.AfterFunc(browserHistoryRefreshDelay, func() {
			a.dispatchTo(winScopeBrowser, func() {
				st.mu.Lock()
				if tab.historyTimer == timer {
					tab.historyTimer = nil
				}
				st.mu.Unlock()
				a.applyBrowserHistorySettled(st, tab, wv, viewGen, epoch)
			})
		})
		tab.historyTimer = timer
	}
	st.mu.Unlock()
}

// applyBrowserHistorySettled finishes a history step once its delayed refresh runs. A
// same-document history entry reports no commit or finish, so a settled page means the step
// superseded any provisional reload and sniffing must resume. A cross-document entry that is
// still loading keeps the guard until its own commit or finish clears it, and an epoch that has
// moved on belongs to a newer navigation (a reload started after the step), whose guard this
// refresh must not touch.
func (a *app) applyBrowserHistorySettled(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, epoch uint64) {
	st.mu.Lock()
	current := st.viewCurrentLocked(tab, wv, viewGen) && tab.stopGen == epoch
	st.mu.Unlock()
	if !current {
		return
	}
	if browserPageIsLoading(wv) {
		st.browserRefreshNavButtons(tab, wv, viewGen)
		return
	}
	st.mu.Lock()
	if !st.viewCurrentLocked(tab, wv, viewGen) || tab.stopGen != epoch {
		st.mu.Unlock()
		return
	}
	tab.snifferReloading = false
	tab.loading = false
	st.mu.Unlock()
	liveURL := browserLivePageURL(wv)
	st.mu.Lock()
	stillCurrent := st.viewCurrentLocked(tab, wv, viewGen) && tab.stopGen == epoch
	st.mu.Unlock()
	if !stillCurrent {
		return
	}
	a.browserSyncObservedURL(st, tab, wv, viewGen, liveURL)
	st.browserRefreshNavButtons(tab, wv, viewGen)
	st.wakeBrowserSniffer()
}

// browserHistoryAction performs one history step of a live page. It is a variable so tests can
// observe the toolbar and keyboard wiring without a native view.
var browserHistoryAction = func(wv *mygo.WebView, forward bool) {
	if wv == nil || wv.IsDestroyed() {
		return
	}
	if forward {
		wv.Page().GoForward()
		return
	}
	wv.Page().GoBack()
}

// browserReload stops a loading page or reloads a finished one. A reload starts a fresh load, so
// the toolbar's reload action turns into stop until the page finishes, fails or is stopped.
func (a *app) browserReload(st *browserWindowState, tab *browserTab) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	loading := tab.loading
	st.mu.Unlock()
	if loading {
		a.browserStopLoading(st, tab)
		return
	}
	a.browserReloadPage(st, tab, false)
}

func (a *app) browserReloadPage(st *browserWindowState, tab *browserTab, ignoreCache bool) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	wv := tab.webView
	pageURL := strings.TrimSpace(tab.url)
	live := wv != nil && !wv.IsDestroyed()
	if live || pageURL != "" {
		st.prepareBrowserReloadLocked(tab, live)
	}
	st.mu.Unlock()
	if live {
		st.cancelBrowserDrainFor(tab)
		st.stopBrowserFind(wv)
		if ignoreCache {
			wv.Page().ReloadIgnoringCache()
		} else {
			wv.Page().Reload()
		}
		return
	}
	if pageURL != "" {
		a.browserLoadURL(st, tab, pageURL)
	}
}

func (st *browserWindowState) prepareBrowserReloadLocked(tab *browserTab, live bool) {
	browserClearCollectedStreamsLocked(tab)
	tab.snifferAckID = ""
	tab.snifferResetPending = false
	if !live {
		return
	}
	if st.activeTabLocked() == tab {
		st.clearBrowserFindLocked()
	}
	markBrowserLoadingLocked(tab)
	tab.resetCrashBudgetLocked()
	// While the reload is provisional the outgoing document can still
	// answer drains. Resume capture when the native load commits or ends.
	tab.snifferReloading = true
}

// browserStopLoading clears a tab's loading state after Stop, so the reload action is offered
// again and a sniff of the stopped page is dropped. It also marks the page stopped and opens a
// new navigation epoch, so callbacks queued before Stop (a commit, finish or title of the page
// being stopped) can never restore the old URL, set loading again or land on a newer page.
func (a *app) browserStopLoading(st *browserWindowState, tab *browserTab) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	tab.loading = false
	tab.snifferReloading = false
	tab.stopped = true
	tab.stoppedURL = tab.url
	tab.navGen++
	tab.stopGen++
	wv := tab.webView
	starting := tab.initTimer != nil
	if starting {
		tab.stopWebViewInitTimerLocked()
		tab.webView = nil
		// Stop on a page that had not started yet destroys its view, so its bridge goes too
		// (BUG-117); stopping a live page keeps the view and the bridge guarding its preload.
		tab.snifferBridge = nil
		tab.viewGen++
		tab.committedURL = ""
	}
	st.mu.Unlock()
	st.cancelBrowserDrainFor(tab)
	if wv != nil && !wv.IsDestroyed() {
		if starting {
			wv.Destroy()
		} else {
			wv.Page().Stop()
		}
	}
}

// browserToggleMute mutes or unmutes the tab's page. The state lives on the tab, so a page that
// Home, a crash or a new navigation replaces starts muted too.
func (a *app) browserToggleMute(st *browserWindowState, tab *browserTab) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	tab.muted = !tab.muted
	muted := tab.muted
	wv := tab.webView
	st.mu.Unlock()
	browserSetViewMuted(wv, muted)
}

// browserClampZoom rounds and clamps a zoom factor to [browserZoomMin, browserZoomMax].
func browserClampZoom(f float64) float64 {
	if f <= 0 {
		return browserZoomDefault
	}
	rounded := math.Round(f*100) / 100
	if rounded < browserZoomMin {
		return browserZoomMin
	}
	if rounded > browserZoomMax {
		return browserZoomMax
	}
	return rounded
}

// browserTabZoomLocked returns tab's current zoom factor; st.mu must be held.
func browserTabZoomLocked(tab *browserTab) float64 {
	if tab == nil || tab.zoomFactor <= 0 {
		return browserZoomDefault
	}
	return browserClampZoom(tab.zoomFactor)
}

// browserSetTabZoom updates a tab's persistent zoom factor and applies it to any live WebView.
func (a *app) browserSetTabZoom(st *browserWindowState, tab *browserTab, factor float64) float64 {
	if tab == nil {
		return browserZoomDefault
	}
	clamped := browserClampZoom(factor)
	st.mu.Lock()
	tab.zoomFactor = clamped
	wv := tab.webView
	st.mu.Unlock()
	browserSetViewZoom(wv, clamped)
	return clamped
}

// browserZoomBy adjusts the tab's zoom factor by delta (clamped to 50%..200%).
func (a *app) browserZoomBy(st *browserWindowState, tab *browserTab, delta float64) float64 {
	if tab == nil {
		return browserZoomDefault
	}
	st.mu.Lock()
	cur := browserTabZoomLocked(tab)
	st.mu.Unlock()
	return a.browserSetTabZoom(st, tab, cur+delta)
}

// browserResetZoom restores the tab's zoom factor to 100%.
func (a *app) browserResetZoom(st *browserWindowState, tab *browserTab) float64 {
	return a.browserSetTabZoom(st, tab, browserZoomDefault)
}

// browserOpenFind opens find-in-page and restores highlights for a previous query.
func (a *app) browserOpenFind(st *browserWindowState) {
	st.mu.Lock()
	tab := st.activeTabLocked()
	if tab == nil || strings.TrimSpace(tab.url) == "" {
		st.mu.Unlock()
		return
	}
	restore := !st.findOpen && strings.TrimSpace(st.findQuery) != ""
	st.findOpen = true
	st.findFocusPending = true
	bw := st.hostWin
	st.mu.Unlock()
	browserSurfaceFocus(bw)
	if restore {
		a.browserRunFind(st, mygo.FindOptions{})
	}
}

// clearBrowserFindLocked invalidates pending work and resets the match count.
func (st *browserWindowState) clearBrowserFindLocked() {
	st.findActive = 0
	st.findMatches = 0
	st.findSearched = false
	st.nextBrowserFindLocked()
}

func (st *browserWindowState) nextBrowserFindLocked() uint64 {
	if st.findTimer != nil {
		st.findTimer.Stop()
		st.findTimer = nil
	}
	st.findSeq++
	return st.findSeq
}

func (st *browserWindowState) closeBrowserFindLocked() {
	st.findOpen = false
	st.findFocusPending = false
	st.clearBrowserFindLocked()
}

// browserCloseFind closes the bar and clears active highlights on the page.
func (a *app) browserCloseFind(st *browserWindowState) {
	st.mu.Lock()
	st.closeBrowserFindLocked()
	tab := st.activeTabLocked()
	var wv *mygo.WebView
	if tab != nil {
		wv = tab.webView
	}
	st.mu.Unlock()
	st.stopBrowserFind(wv)
	browserFocusView(wv)
}

// stopBrowserFind queues the highlight cleanup behind any evaluation in
// progress. A subsequent search must flush these stops before adding highlights.
//
// The queued work is coalesced: the first call after a drain spawns the single waiter, and every
// later call while findEvalMu is held (repeated bar closes, tab switches, address-bar
// navigations) only adds its view to findStops, which that one waiter flushes. Without the flag a
// user holding Esc or flipping tabs parks one goroutine per event on the mutex.
func (st *browserWindowState) stopBrowserFind(wv *mygo.WebView) {
	if wv == nil {
		browserStopFindInPage(nil)
		return
	}
	st.mu.Lock()
	if st.findStops == nil {
		st.findStops = make(map[*mygo.WebView]struct{})
	}
	st.findStops[wv] = struct{}{}
	spawn := !st.findStopQueued
	st.findStopQueued = true
	st.mu.Unlock()
	if !spawn {
		return
	}
	go func() {
		st.findEvalMu.Lock()
		defer st.findEvalMu.Unlock()
		st.mu.Lock()
		st.findStopQueued = false
		st.mu.Unlock()
		st.flushBrowserFindStops()
	}()
}

func (st *browserWindowState) flushBrowserFindStops() {
	st.mu.Lock()
	stops := st.findStops
	st.findStops = nil
	st.mu.Unlock()
	for wv := range stops {
		browserStopFindInPage(wv)
	}
}

func (a *app) browserRunFind(st *browserWindowState, opts mygo.FindOptions) {
	a.browserScheduleFind(st, opts, 0)
}

// browserScheduleFind coalesces typing bursts and serializes native searches.
// The sequence guards the start and completion so only the latest query applies.
func (a *app) browserScheduleFind(st *browserWindowState, opts mygo.FindOptions, delay time.Duration) {
	st.mu.Lock()
	tab := st.activeTabLocked()
	if st.closed || tab == nil || !st.findOpen {
		st.mu.Unlock()
		return
	}
	query := st.findQuery
	wv, viewGen, navGen := tab.webView, tab.viewGen, tab.navGen
	if strings.TrimSpace(query) == "" {
		st.clearBrowserFindLocked()
		st.mu.Unlock()
		st.stopBrowserFind(wv)
		return
	}
	seq := st.nextBrowserFindLocked()
	currentLocked := func() bool {
		return st.findOpen && st.findSeq == seq && st.activeTabLocked() == tab &&
			st.viewCurrentLocked(tab, wv, viewGen) && tab.navGen == navGen
	}
	apply := func(res mygo.FindResult, err error) {
		st.mu.Lock()
		defer st.mu.Unlock()
		if !currentLocked() {
			return
		}
		if err != nil {
			res = mygo.FindResult{}
		}
		st.findActive = res.Active
		st.findMatches = res.Matches
		st.findSearched = true
	}

	evaluate := func() {
		st.findEvalMu.Lock()
		st.flushBrowserFindStops()
		st.mu.Lock()
		current := currentLocked()
		st.mu.Unlock()
		if !current {
			st.findEvalMu.Unlock()
			return
		}
		res, err := browserFindInPage(wv, query, opts)
		st.findEvalMu.Unlock()
		a.dispatchTo(winScopeBrowser, func() { apply(res, err) })
	}
	if wv != nil && delay > 0 {
		st.findTimer = time.AfterFunc(delay, evaluate)
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()
	if wv == nil {
		res, err := browserFindInPage(nil, query, opts)
		apply(res, err)
		return
	}
	go evaluate()
}

// Bookmarks.

// browserListBookmarks reads the saved bookmarks from the store. It is a hook so tests can hold a
// list read open while a toggle lands, and cover the ordering and retry rules headlessly.
var browserListBookmarks = func(s *store.Store) ([]model.BrowserBookmark, error) {
	return s.ListBrowserBookmarks()
}

// bookmarkWriteInProgress clears a write invalidated by restore. st.mu must be held.
func (st *browserWindowState) bookmarkWriteInProgress(epoch uint64) bool {
	if st.bookmarkWriteEpoch != epoch {
		st.bookmarkWriting = false
	}
	return st.bookmarkWriting
}

func (a *app) ensureBrowserBookmarks(st *browserWindowState) {
	st.mu.Lock()
	started := st.bookmarkLoadSeq != 0
	st.mu.Unlock()
	if !started {
		a.refreshBrowserBookmarks(st)
	}
}

// refreshBrowserBookmarks reads off the UI thread. Only the latest request
// from the current store epoch may publish.
func (a *app) refreshBrowserBookmarks(st *browserWindowState) {
	if a.isShuttingDown() {
		return
	}
	tr := i18n.Translator(a.settings.language)
	db := a.store
	st.mu.Lock()
	epoch := a.storeEpoch.Load()
	if st.closed || st.bookmarkWriteInProgress(epoch) {
		st.mu.Unlock()
		return
	}
	st.bookmarkLoadSeq++
	seq := st.bookmarkLoadSeq
	if db == nil {
		st.bookmarkLoading = false
		st.bookmarks = nil
		st.bookmarkURLSet = nil
		st.bookmarkRev++
		st.bookmarkErr = tr("本地存储不可用")
		st.mu.Unlock()
		return
	}
	st.bookmarkLoading = true
	st.bookmarkErr = ""
	st.mu.Unlock()
	read := func() {
		var list []model.BrowserBookmark
		var err error
		func() {
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if !a.isShuttingDown() && a.storeEpoch.Load() == epoch {
				list, err = browserListBookmarks(db)
			}
		}()
		a.dispatchTo(winScopeBrowser, func() {
			st.mu.Lock()
			defer st.mu.Unlock()
			if st.closed || st.bookmarkLoadSeq != seq {
				return
			}
			st.bookmarkLoading = false
			if a.isShuttingDown() || a.storeEpoch.Load() != epoch {
				return
			}
			st.applyBrowserBookmarkLoad(list, err, tr)
		})
	}
	if a.hasDispatcher() {
		go read()
		return
	}
	read()
}

// applyBrowserBookmarkLoad publishes the accepted list result. st.mu must be held.
func (st *browserWindowState) applyBrowserBookmarkLoad(list []model.BrowserBookmark, err error, tr func(string) string) {
	if err != nil {
		st.bookmarksLoaded = false
		st.bookmarkErr = tr("读取书签失败：") + err.Error()
		return
	}
	if len(list) > store.MaxBrowserBookmarks {
		list = list[:store.MaxBrowserBookmarks]
	}
	urlSet := make(map[string]struct{}, len(list))
	for _, bm := range list {
		if !bm.IsRemoved && bm.URL != "" {
			urlSet[bm.URL] = struct{}{}
		}
	}
	// Publish a fresh snapshot for readers that keep it after unlocking.
	st.bookmarks = list
	st.bookmarkURLSet = urlSet
	st.bookmarkRev++
	st.bookmarksLoaded = true
	st.bookmarkErr = ""
}

// browserBookmarkFor reports whether rawURL is saved, matching the store's normalized URL.
func (a *app) browserBookmarkFor(st *browserWindowState, rawURL string) (model.BrowserBookmark, bool) {
	normalized, err := model.ValidateBookmarkURL(rawURL)
	if err != nil {
		return model.BrowserBookmark{}, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, bm := range st.bookmarks {
		if !bm.IsRemoved && bm.URL == normalized {
			return bm, true
		}
	}
	return model.BrowserBookmark{}, false
}

// browserIsBookmarked reports whether the tab's page is saved.
func (a *app) browserIsBookmarked(st *browserWindowState, rawURL string) bool {
	normalized, err := model.ValidateBookmarkURL(rawURL)
	if err != nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bookmarkURLSet != nil {
		_, ok := st.bookmarkURLSet[normalized]
		return ok
	}
	for _, bm := range st.bookmarks {
		if !bm.IsRemoved && bm.URL == normalized {
			return true
		}
	}
	return false
}

// browserTabIsBookmarked returns the memoized bookmark state for tab, avoiding per-frame URL
// parsing and bookmark list scans in renderBrowserToolbar.
func (a *app) browserTabIsBookmarked(st *browserWindowState, tab *browserTab) bool {
	if tab == nil || strings.TrimSpace(tab.url) == "" {
		return false
	}
	st.mu.Lock()
	rev := st.bookmarkRev
	if tab.bookmarkedURL == tab.url && tab.bookmarkedRev == rev && rev > 0 {
		ok := tab.bookmarked
		st.mu.Unlock()
		return ok
	}
	rawURL := tab.url
	st.mu.Unlock()
	ok := a.browserIsBookmarked(st, rawURL)
	st.mu.Lock()
	if tab.url == rawURL && st.bookmarkRev == rev {
		tab.bookmarkedURL = rawURL
		tab.bookmarkedRev = rev
		tab.bookmarked = ok
	}
	st.mu.Unlock()
	return ok
}

// browserToggleBookmark stars or unstars the active page.
func (a *app) browserToggleBookmark(st *browserWindowState, tab *browserTab) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if tab == nil || strings.TrimSpace(tab.url) == "" {
		st.setStatus(tr("当前页面不可收藏"), true)
		return
	}
	if a.store == nil {
		st.setStatus(tr("本地存储不可用，无法保存书签"), true)
		return
	}
	st.mu.Lock()
	writing := st.bookmarkWriteInProgress(a.storeEpoch.Load())
	canToggle := st.bookmarksLoaded && !st.bookmarkLoading && !writing
	st.mu.Unlock()
	if !canToggle {
		return
	}
	target := tab.url
	if _, ok := a.browserBookmarkFor(st, target); ok {
		a.runBrowserBookmarkMutation(st, "删除书签失败：", "书签已删除", func(db *store.Store) error {
			return db.RemoveBrowserBookmarkByURL(target)
		})
		return
	}
	bm := model.BrowserBookmark{Title: strings.TrimSpace(tab.title), URL: target}
	a.runBrowserBookmarkMutation(st, "保存书签失败：", "书签已保存", func(db *store.Store) error {
		_, err := db.UpsertBrowserBookmark(bm)
		return err
	})
}

// browserRemoveBookmark deletes one saved bookmark.
func (a *app) browserRemoveBookmark(st *browserWindowState, bm model.BrowserBookmark) {
	id := bm.RecordID
	a.runBrowserBookmarkMutation(st, "删除书签失败：", "书签已删除", func(db *store.Store) error {
		return db.RemoveBrowserBookmark(id)
	})
}

func (a *app) runBrowserBookmarkMutation(st *browserWindowState, failure, success string, mutate func(*store.Store) error) {
	if a.isShuttingDown() {
		return
	}
	tr := i18n.Translator(a.settings.language)
	db := a.store
	if db == nil {
		st.setStatus(tr("本地存储不可用"), true)
		return
	}
	st.mu.Lock()
	epoch := a.storeEpoch.Load()
	if st.closed || st.bookmarkWriteInProgress(epoch) || st.bookmarkLoading || !a.beginStoreWrite() {
		st.mu.Unlock()
		return
	}
	seq := st.bookmarkLoadSeq
	st.bookmarkWriteEpoch = epoch
	st.bookmarkWriting = true
	st.mu.Unlock()

	// Restore may have started a new refresh or write before this one finishes.
	finish := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		if !st.bookmarkWriting || st.bookmarkWriteEpoch != epoch || st.bookmarkLoadSeq != seq {
			return false
		}
		st.bookmarkWriting = false
		return !st.closed
	}
	run := func() {
		var err error
		wrote := func() bool {
			defer a.endStoreWrite()
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if a.isShuttingDown() || a.storeEpoch.Load() != epoch {
				return false
			}
			err = mutate(db)
			return true
		}()
		if !wrote || a.isShuttingDown() || a.storeEpoch.Load() != epoch {
			finish()
			return
		}
		a.dispatchTo(winScopeBrowser, func() {
			if !finish() || a.isShuttingDown() || a.storeEpoch.Load() != epoch {
				return
			}
			switch {
			case errors.Is(err, store.ErrBookmarkLimitReached):
				st.setStatus(tr(err.Error()), true)
			case err != nil:
				st.setStatus(tr(failure)+err.Error(), true)
			default:
				a.refreshBrowserBookmarks(st)
				st.setStatus(tr(success), false)
			}
		})
	}
	if a.hasDispatcher() {
		go run()
		return
	}
	run()
}

// Sniffed streams → player and configs.

// browserChannelFromStream builds a playable channel that keeps the page's Referer and UA, which
// most video CDNs require.
func (a *app) browserChannelFromStream(stream browser.SniffedStream) model.Channel {
	return browserChannelForStream(stream, i18n.Translator(a.settings.language))
}

func browserChannelForStream(stream browser.SniffedStream, tr func(string) string) model.Channel {
	referer, audio := stream.PlaybackContext()
	ch := model.Channel{
		model.KeyName:          browserStreamName(stream, tr),
		model.KeyURL:           stream.URL,
		model.KeyGroupTitle:    tr("嗅探浏览器"),
		model.KeyHTTPUserAgent: strings.TrimSpace(stream.UserAgent),
	}
	if referer != "" {
		ch[model.KeyHTTPReferrer] = referer
	}
	if stream.MediaID != "" {
		ch[model.KeyMediaID] = stream.MediaID
	}
	switch stream.MediaMode {
	case "vod", "live":
		ch[model.KeyMediaMode] = stream.MediaMode
	}
	if ch.IsMediaVOD() && stream.DurationSec > 0 {
		ch[model.KeyMediaDurationSec] = strconv.FormatFloat(stream.DurationSec, 'f', -1, 64)
		if ch.MediaDuration() == 0 {
			delete(ch, model.KeyMediaDurationSec)
		}
	}
	if audio != "" {
		ch[model.KeyIsFusion], ch[model.KeyFusionVideo], ch[model.KeyFusionAudio] = "1", stream.URL, audio
	}
	ch.EnsureKey()
	return ch
}

// browserStreamName names a stream after its page, or its format and host.
func browserStreamName(stream browser.SniffedStream, tr func(string) string) string {
	if title := browserOneLine(stream.PageTitle); title != "" {
		return title
	}
	host := browserHostOf(stream.URL)
	format := strings.ToUpper(strings.TrimSpace(stream.Format))
	switch {
	case format != "" && host != "":
		return format + " · " + host
	case host != "":
		return host
	}
	return tr("嗅探浏览器")
}

// browserPlayStream hands one sniffed stream to kankan's player with its page context.
// It mutes the active browser tab so the webpage and kankan's player never play double audio.
func (a *app) browserPlayStream(stream browser.SniffedStream) {
	if v, ok := browserStates.Load(a); ok {
		if st, ok := v.(*browserWindowState); ok {
			if tab := st.activeTab(); tab != nil && tab.webView != nil && !tab.muted {
				a.browserToggleMute(st, tab)
			}
		}
	}
	ch := a.browserChannelFromStream(stream)
	if ch[model.KeyHTTPHeader] != "" || ch[model.KeyHTTPReferrer] != "" || ch[model.KeyHTTPUserAgent] != "" ||
		ch[model.KeyFusionAudio] != "" || ch[model.KeyFusionVideo] != "" {
		ch[model.KeyForceBuiltinPlayer] = "1"
	}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
}

// browserWritableConfig returns a config the stream can be appended to: the active writable one,
// then the first visible writable config.
func (a *app) browserWritableConfig() *model.Config {
	if cfg := a.activeConfig(); cfg != nil && isConfigWritable(cfg) {
		return cfg
	}
	for _, cfg := range a.configs {
		if cfg != nil && !cfg.Archive && isConfigWritable(cfg) {
			return cfg
		}
	}
	return nil
}

func (a *app) browserAddStreamToConfig(stream browser.SniffedStream) error {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if !m3u.IsSupportedStreamURL(stream.URL) {
		return errors.New(tr("该视频流地址无法作为频道播放"))
	}
	ch := a.browserChannelFromStream(stream)
	if cfg := a.browserWritableConfig(); cfg != nil {
		return a.addBrowserChannel(cfg, ch)
	}
	if a.browserCreatingConfig {
		a.browserPendingAdds = append(a.browserPendingAdds, ch)
		return nil
	}
	now := time.Now()
	cfg := &model.Config{
		ID:        store.NewID("cfg"),
		Title:     i18n.T(a.settings.language, "嗅探浏览器"),
		Type:      model.ConfigTypeBlank,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := source.AddSingleChannel(cfg, ch); err != nil {
		return err
	}
	cfg.NormalizeDefaults()
	prep, err := store.PrepareConfigSaveNormalized(cfg)
	if err != nil {
		return err
	}
	if a.store != nil && !a.hasDispatcher() {
		finish, err := a.beginUIStoreBarrier("")
		if err != nil {
			return err
		}
		defer finish()
		prep.AutoAssignSeq = true
		if err := a.store.SavePreparedConfig(prep); err != nil {
			return err
		}
		a.applyCommittedNewConfig(cfg, false)
		a.setNotice(i18n.Tf(a.settings.language, "已添加到配置「%s」", cfg.DisplayTitle()), false)
		return nil
	}
	a.browserCreatingConfig = true
	a.commitPreparedNewConfigAsync(prep, func(saved *model.Config) {
		pending := a.browserPendingAdds
		a.browserCreatingConfig = false
		a.browserPendingAdds = nil
		a.setNotice(i18n.Tf(a.settings.language, "已添加到配置「%s」", saved.DisplayTitle()), false)
		for _, ch := range pending {
			if err := a.addBrowserChannel(saved, ch); err != nil {
				a.setNotice(err.Error(), true)
			}
		}
	}, func(err error) {
		a.browserCreatingConfig = false
		a.browserPendingAdds = nil
		a.setNotice(err.Error(), true)
	})
	return nil
}

func (a *app) addBrowserChannel(cfg *model.Config, ch model.Channel) error {
	mutate := func(cp *model.Config) error { return source.AddSingleChannel(cp, ch) }
	done := func(saved *model.Config) {
		a.setNotice(i18n.Tf(a.settings.language, "已添加到配置「%s」", saved.DisplayTitle()), false)
	}
	if a.store != nil && a.hasDispatcher() {
		a.mutateStoredChannels(cfg.ID, mutate, done)
		return nil
	}
	if err := a.commitConfigMutationCAS(cfg, mutate); err != nil {
		return err
	}
	done(cfg)
	return nil
}

// Small URL/format helpers shared by the renderers.

func browserOneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func browserHostOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(u.Hostname()))
}

// browserClearCollectedStreams drops a tab's sniffed streams without the manual Clear action's
// status message: it is page bookkeeping of a navigation, not a user action.
func (st *browserWindowState) browserClearCollectedStreams(tab *browserTab) {
	st.mu.Lock()
	defer st.mu.Unlock()
	browserClearCollectedStreamsLocked(tab)
}

func browserClearCollectedStreamsLocked(tab *browserTab) {
	if tab == nil || tab.collector == nil {
		return
	}
	tab.collector.Clear()
	tab.collectorRev++
}

// shouldAllowBrowserNavigation reports whether the built-in browser may follow a main-frame
// navigation to rawURL. Its pages are untrusted (PageOptions.Untrusted), so MyGo otherwise blocks
// every cross-origin link, which would break ordinary browsing; this policy allows plain web
// pages on any site while keeping script, local-file, data, blob and app schemes out of the
// frame. about:blank is allowed because pages use it to clear themselves.
func shouldAllowBrowserNavigation(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return u.Host != ""
	case "about":
		return strings.EqualFold(trimmed, "about:blank")
	default:
		return false
	}
}

// browserTabDisplayTitle is the tab label: page title, else host, else "Home".
// Result is memoized on tab so per-frame tab bar renders avoid repeated strings.Fields and url.Parse.
func browserTabDisplayTitle(tab *browserTab, tr func(string) string) string {
	homeLabel := tr("主页")
	if tab == nil {
		return homeLabel
	}
	if tab.displayTitleVal != "" && tab.displayTitleSrc == tab.title && tab.displayTitleURL == tab.url && tab.displayTitleHome == homeLabel {
		return tab.displayTitleVal
	}
	val := homeLabel
	if title := browserOneLine(tab.title); title != "" {
		val = title
	} else if strings.TrimSpace(tab.url) != "" {
		if host := browserHostOf(tab.url); host != "" {
			val = host
		}
	}
	tab.displayTitleSrc = tab.title
	tab.displayTitleURL = tab.url
	tab.displayTitleHome = homeLabel
	tab.displayTitleVal = val
	return val
}

func browserFormatColor(format string) display.TagColor {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "hls":
		return display.TagBlue
	case "dash":
		return display.TagPurple
	case "flv":
		return display.TagOrange
	case "mp4":
		return display.TagGreen
	case "webm", "mkv", "mov":
		return display.TagCyan
	default:
		return display.TagGray
	}
}

func browserKindTag(kind browser.StreamKind, tr func(string) string) (string, display.TagColor) {
	switch kind {
	case browser.StreamPrimary:
		return tr("当前视频源"), display.TagSuccess
	case browser.StreamBackup:
		return tr("备用线路"), display.TagWarning
	case browser.StreamAd:
		return tr("广告"), display.TagError
	default:
		return tr("未知"), display.TagGray
	}
}

//go:embed resources/browser_icons/*.png
var embeddedBrowserIconsFS embed.FS

var (
	browserPresetIconsOnce sync.Once
	browserPresetIcons     map[string]*ui.Bitmap
)

// browserPresetIconBitmap lazily decodes and caches the embedded App Store PNG icon for preset ID.
func browserPresetIconBitmap(id string) *ui.Bitmap {
	browserPresetIconsOnce.Do(func() {
		entries, err := embeddedBrowserIconsFS.ReadDir("resources/browser_icons")
		if err != nil {
			return
		}
		icons := make(map[string]*ui.Bitmap, len(entries))
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".png") {
				continue
			}
			data, err := embeddedBrowserIconsFS.ReadFile("resources/browser_icons/" + name)
			if err != nil || len(data) == 0 {
				continue
			}
			img, _, err := image.Decode(bytes.NewReader(data))
			if err != nil {
				continue
			}
			icons[strings.TrimSuffix(name, ".png")] = ui.NewBitmap(img)
		}
		browserPresetIcons = icons
	})
	return browserPresetIcons[id]
}

func browserPresetAccent(id string) ui.Color {
	switch id {
	case "bilibili":
		return ui.Hex("#FB7299")
	case "tencent-video":
		return ui.Hex("#FF7A45")
	case "iqiyi":
		return ui.Hex("#21C55D")
	case "youku":
		return ui.Hex("#2F80ED")
	case "mgtv":
		return ui.Hex("#FF6A00")
	case "cctv":
		return ui.Hex("#D93025")
	case "ixigua":
		return ui.Hex("#F25C05")
	case "douyin":
		return ui.Hex("#FE2C55")
	case "xiaohongshu":
		return ui.Hex("#FF2442")
	default:
		return ui.Hex("#6B7280")
	}
}

func browserPresetIcon(id string) *ui.SVG {
	switch id {
	case "bilibili":
		return lucide.CirclePlay()
	case "tencent-video":
		return lucide.MonitorPlay()
	case "iqiyi":
		return lucide.Video()
	case "youku":
		return lucide.Film()
	case "mgtv":
		return lucide.Sparkles()
	case "cctv":
		return lucide.Radio()
	case "ixigua":
		return lucide.SquarePlay()
	case "douyin":
		return lucide.Clapperboard()
	case "xiaohongshu":
		return lucide.BookOpen()
	default:
		return lucide.Globe()
	}
}

// Rendering.

// browserWindowView builds the sniffer browser window.
func (a *app) browserWindowView(c *ui.Context) {
	tr := i18n.Translator(a.settings.language)
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)

	st := a.browserState()
	st.snifferDrawerOpen.Store(st.showSniffer)
	tab := a.browserEnsureTab(st)
	a.ensureBrowserBookmarks(st)
	a.bindBrowserWindowShortcuts(c, st)

	ui.Row(c.Key("browser-win-root")).Fill().Children(func() {
		ui.Column(c.Key("browser-win-main")).FillHeight().Grow(1).MinWidth(0).Children(func() {
			a.renderBrowserTabBar(c, st, tk, tr)
			a.renderBrowserToolbar(c, st, tab, tk, tr)
			a.renderBrowserFindBar(c, st, tab, tk, tr)
			layoutBrowserBody(c, func() {
				a.renderBrowserContent(c, st, tab, tk, tr)
			}, func() {
				if st.showBookmarks {
					a.renderBrowserBookmarksDrawer(c, st, tk, tr)
				}
				if st.showSniffer {
					a.renderBrowserSnifferDrawer(c, st, tab, tk, tr)
				}
			})
			a.renderBrowserStatusBar(c, st, tk, tr)
		})
	})
	a.flushToasts(c)
	feedback.ToastHost(c, feedback.ToastHostProps{Placement: feedback.ToastBottomRight})
}

func layoutBrowserBody(c *ui.Context, content, drawers func()) {
	ui.Row(c.Key("browser-body")).FillWidth().Grow(1).MinHeight(0).Children(func() {
		// The row centers children vertically by default. A WebView has no intrinsic height.
		ui.Column(c.Key("browser-content")).Grow(1).MinWidth(0).MinHeight(0).
			AlignSelf(ui.Stretch).Children(content)
		drawers()
	})
}

// bindBrowserWindowShortcuts wires Esc and the standard browser shortcuts of the window:
// new/close/switch tab, focus the address bar, reload, back/forward, zoom, find, and bookmarking.
func (a *app) bindBrowserWindowShortcuts(c *ui.Context, st *browserWindowState) {
	c.OnShortcut(ui.Cmd, ui.KeyT, func() {
		if c.ShortcutRepeated() {
			return
		}
		a.browserNewTabFocusAddress(st)
	})
	c.OnShortcut(ui.Cmd, ui.KeyW, func() {
		if c.ShortcutRepeated() {
			return
		}
		if !a.closeActiveBrowserTab(st) {
			a.closeBrowserWindow()
		}
	})
	focusAddress := func() {
		browserSurfaceFocus(st.hostWindow())
		if tab := st.activeTab(); tab != nil {
			st.addressFocus = tab.id
		}
		st.addressHandle.SelectAll(c)
	}
	c.OnShortcut(ui.Cmd, ui.KeyL, focusAddress)
	c.OnShortcut(ui.Alt, ui.KeyD, focusAddress)
	c.OnShortcut(0, ui.KeyF6, focusAddress)
	c.OnShortcut(ui.Cmd, ui.KeyR, func() {
		if c.ShortcutRepeated() {
			return
		}
		a.browserReload(st, st.activeTab())
	})
	c.OnShortcut(0, ui.KeyF5, func() {
		if c.ShortcutRepeated() {
			return
		}
		a.browserReloadPage(st, st.activeTab(), false)
	})
	reloadIgnoringCache := func() {
		if c.ShortcutRepeated() {
			return
		}
		a.browserReloadPage(st, st.activeTab(), true)
	}
	c.OnShortcut(ui.Cmd|ui.Shift, ui.KeyR, reloadIgnoringCache)
	c.OnShortcut(ui.Shift, ui.KeyF5, reloadIgnoringCache)
	c.OnShortcut(ui.Ctrl, ui.KeyF5, reloadIgnoringCache)
	back := func() {
		a.browserGoBack(st, st.activeTab())
	}
	forward := func() {
		a.browserGoForward(st, st.activeTab())
	}
	c.OnShortcut(ui.Cmd, ui.KeyBracketLeft, back)
	c.OnShortcut(ui.Cmd, ui.KeyBracketRight, forward)
	c.OnShortcut(ui.Alt, ui.KeyLeft, func() {
		if c.FocusTakesText() {
			return
		}
		back()
	})
	c.OnShortcut(ui.Alt, ui.KeyRight, func() {
		if c.FocusTakesText() {
			return
		}
		forward()
	})
	c.OnShortcut(0, ui.KeyBack, back)
	c.OnShortcut(0, ui.KeyForward, forward)
	c.OnShortcut(ui.Cmd, ui.KeyD, func() {
		if c.ShortcutRepeated() {
			return
		}
		if tab := st.activeTab(); tab != nil && strings.TrimSpace(tab.url) != "" {
			a.browserToggleBookmark(st, tab)
		}
	})
	c.OnShortcut(ui.Cmd|ui.Shift, ui.KeyS, func() {
		if c.ShortcutRepeated() {
			return
		}
		st.setShowSniffer(!st.showSniffer)
	})
	// Zoom in / out / reset (per-tab, clamped 50%..200%).
	c.OnShortcut(ui.Cmd, ui.KeyEqual, func() {
		a.browserZoomBy(st, st.activeTab(), browserZoomStep)
	})
	c.OnShortcut(ui.Cmd|ui.Shift, ui.KeyEqual, func() {
		a.browserZoomBy(st, st.activeTab(), browserZoomStep)
	})
	c.OnShortcut(ui.Cmd, ui.KeyMinus, func() {
		a.browserZoomBy(st, st.activeTab(), -browserZoomStep)
	})
	c.OnShortcut(ui.Cmd, ui.Key0, func() {
		a.browserResetZoom(st, st.activeTab())
	})
	// Direct tab switching (Cmd+1..8) and next/previous tab navigation.
	tabKeys := [browser.MaxTabs]ui.Key{
		ui.Key1, ui.Key2, ui.Key3, ui.Key4,
		ui.Key5, ui.Key6, ui.Key7, ui.Key8,
	}
	for i, key := range tabKeys {
		idx := i
		c.OnShortcut(ui.Cmd, key, func() {
			a.browserActivateTabByIndex(st, idx)
		})
	}
	c.OnShortcut(ui.Cmd|ui.Shift, ui.KeyBracketRight, func() {
		a.browserStepTab(st, 1)
	})
	c.OnShortcut(ui.Cmd|ui.Shift, ui.KeyBracketLeft, func() {
		a.browserStepTab(st, -1)
	})
	c.OnShortcut(ui.Ctrl, ui.KeyTab, func() {
		a.browserStepTab(st, 1)
	})
	c.OnShortcut(ui.Ctrl|ui.Shift, ui.KeyTab, func() {
		a.browserStepTab(st, -1)
	})
	c.OnShortcut(ui.Cmd, ui.KeyF, func() {
		a.browserOpenFind(st)
	})
	stepFind := func(backward, openIfClosed bool) {
		st.mu.Lock()
		open := st.findOpen
		hasQuery := strings.TrimSpace(st.findQuery) != ""
		st.mu.Unlock()
		if open && hasQuery {
			a.browserRunFind(st, mygo.FindOptions{FindNext: true, Backward: backward})
		} else if !open && openIfClosed {
			a.browserOpenFind(st)
		}
	}
	c.OnShortcut(ui.Cmd, ui.KeyG, func() {
		stepFind(false, false)
	})
	c.OnShortcut(ui.Cmd|ui.Shift, ui.KeyG, func() {
		stepFind(true, false)
	})
	c.OnShortcut(0, ui.KeyF3, func() {
		stepFind(false, true)
	})
	c.OnShortcut(ui.Shift, ui.KeyF3, func() {
		stepFind(true, true)
	})
	c.OnShortcut(0, ui.KeyEscape, func() {
		if c.ShortcutRepeated() {
			return
		}
		st.mu.Lock()
		findOpen := st.findOpen
		st.mu.Unlock()
		if findOpen {
			a.browserCloseFind(st)
			return
		}
		if st.showBookmarks || st.showSniffer {
			st.showBookmarks = false
			st.setShowSniffer(false)
			return
		}
		if tab := st.activeTab(); tab != nil && tab.loading {
			a.browserStopLoading(st, tab)
		}
	})
}

// renderBrowserTabBar draws the tab strip integrated into the inset titlebar with drag space,
// active tab pill chrome, and hover-revealed close buttons on inactive tabs.
func (a *app) renderBrowserTabBar(c *ui.Context, st *browserWindowState, tk *theme.Tokens, tr func(string) string) {
	var tabBuffer [browser.MaxTabs]*browserTab
	st.mu.Lock()
	tabs := append(tabBuffer[:0], st.tabs...)
	activeID := st.activeTabID
	st.mu.Unlock()
	canAdd := len(tabs) < browser.MaxTabs

	bar := c.TitleBar()
	barH := resolvedTitleBarHeight(bar)
	leadL, leadR := titleBarEdgeInsets(c, bar, true)
	trailL, trailR := titleBarEdgeInsets(c, bar, false)
	padL := max(leadL+trailL+8, 10)
	padR := max(leadR+trailR+8, 10)

	ui.Column(c).FillWidth().Shrink(0).Background(tk.BgLayout).Children(func() {
		ui.Row(c.Key("bw-tabbar")).FillWidth().Height(barH).Padding(0, padR, 0, padL).AlignItems(ui.Center).Gap(4).DragWindow().Children(func() {
			for _, tab := range tabs {
				tab := tab
				active := tab.id == activeID
				title := browserTabDisplayTitle(tab, tr)
				tabItem := ui.Row(c.Key("bw-tabitem-"+tab.id)).AlignItems(ui.Center).Gap(2).
					Padding(2, 4, 2, 6).Radius(tk.BorderRadius).
					Shrink(1).MinWidth(0).MaxWidth(212)
				tabHovered := tabItem.Hovered()
				switch {
				case active:
					tabItem.Background(tk.BgContainer).Border(1, tk.BorderSecondary)
				case tabHovered:
					tabItem.Background(tk.FillTertiary).Border(1, ui.Transparent)
				default:
					tabItem.Background(ui.Transparent).Border(1, ui.Transparent)
				}
				tabItem.Children(func() {
					btn := ui.ButtonBase(c.Key("bw-tab-"+tab.id)).Row().AlignItems(ui.Center).Gap(6).
						Padding(4, 5).Radius(tk.BorderRadiusSM).Cursor(ui.CursorPointer).Label(title).
						Shrink(1).MinWidth(0).MaxWidth(176)
					btn.Children(func() {
						if tab.loading {
							feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil).AlignSelf(ui.Center).Shrink(0)
						} else {
							ui.Icon(c, lucide.Globe()).FontSize(12).TextColor(tk.TextTertiary).Shrink(0)
						}
						titleColor := tk.TextSecondary
						if active {
							titleColor = tk.TextHeading
						}
						ui.Text(c, title).FontSize(12).FontWeight(500).TextColor(titleColor).
							SingleLine().Shrink(1).MinWidth(0)
					})
					if btn.Clicked() {
						a.browserActivateTab(st, tab.id)
					}
					if active || tabHovered {
						if action.ActionIcon(c.Key("bw-tab-close-"+tab.id), lucide.X(), action.ActionIconProps{
							Variant:   action.ActionIconBorderless,
							BlockSize: 20,
							GlyphSize: 11,
							Title:     tr("关闭标签页"),
						}).Shrink(0).Clicked() {
							a.browserCloseTab(st, tab.id)
						}
					}
				})
			}
			newTab := action.ActionIcon(c.Key("bw-new-tab"), lucide.Plus(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 13,
				Title:     fmt.Sprintf("%s (%d/%d)", tr("新建标签页"), len(tabs), browser.MaxTabs),
			}).Shrink(0).Disabled(!canAdd)
			if newTab.Clicked() {
				a.browserNewTabFocusAddress(st)
			}
			ui.Box(c).Grow(1).MinWidth(32).FillHeight().DragWindow()
		})
		layout.Divider(c, layout.DividerProps{})
	})
}

// renderBrowserToolbar draws navigation, the address bar and the panel toggles.
func (a *app) renderBrowserToolbar(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	if tab == nil {
		tab = a.browserEnsureTab(st)
	}
	st.mu.Lock()
	hasLiveView := tab.webView != nil && !tab.webView.IsDestroyed()
	backDisabled := !hasLiveView || !tab.canGoBack
	forwardDisabled := !hasLiveView || !tab.canGoForward
	bookmarkCount := len(st.bookmarks)
	bookmarkBusy := st.bookmarkWriteInProgress(a.storeEpoch.Load()) || !st.bookmarksLoaded || st.bookmarkLoading
	tabZoom := browserTabZoomLocked(tab)
	muted := tab.muted
	sniffCount := tab.snifferBadgeCount()
	st.mu.Unlock()
	onStartPage := strings.TrimSpace(tab.url) == ""
	bookmarked := a.browserTabIsBookmarked(st, tab)

	bookmarkTitle := tr("添加书签")
	if bookmarked {
		bookmarkTitle = tr("取消收藏")
	}
	muteTitle := tr("静音")
	if muted {
		muteTitle = tr("取消静音")
	}
	reloadTitle := tr("刷新页面")
	reloadIcon := lucide.RotateCw()
	if tab.loading {
		reloadTitle = tr("停止加载")
		reloadIcon = lucide.X()
	}
	muteIcon := lucide.Volume2()
	if muted {
		muteIcon = lucide.VolumeX()
	}

	ui.Column(c).FillWidth().Shrink(0).Background(tk.BgContainer).Children(func() {
		ui.Row(c.Key("bw-toolbar")).FillWidth().Padding(8, 16, 8, 12).AlignItems(ui.Center).Gap(6).Children(func() {
			if lobeActionIcon(c, lobeBackIcon(c), tr("后退"), false, backDisabled) {
				a.browserGoBack(st, tab)
			}
			if lobeActionIcon(c, lobeForwardIcon(c), tr("前进"), false, forwardDisabled) {
				a.browserGoForward(st, tab)
			}
			if lobeActionIcon(c, reloadIcon, reloadTitle, false, onStartPage && !tab.loading) {
				a.browserReload(st, tab)
			}
			if lobeActionIcon(c, lucide.Home(), tr("主页"), onStartPage, false) {
				a.browserNavigateHome(st, tab)
			}
			ui.Column(c).Grow(1).MinWidth(0).Padding(0, 4).Children(func() {
				in := field.Input(c.Key("bw-address-"+tab.id), &tab.addressInput, field.InputProps{
					Variant:     field.InputOutlined,
					Size:        theme.Middle,
					Placeholder: tr("输入网址或搜索内容"),
					Prefix:      lucide.Search(),
					Invalid:     false,
				}).Label(tr("地址栏")).FillWidth()
				in.Bind(&st.addressHandle).FocusBind(&st.addressFocus, tab.id)
				st.addressHandle.OnShortcut(c, 0, ui.KeyEscape, func() {
					if c.ShortcutRepeated() {
						return
					}
					st.mu.Lock()
					tab.addressInput = tab.url
					st.mu.Unlock()
					st.blurBrowserAddress(c, tab)
				})
				if in.Submitted() {
					a.browserSubmitAddress(st, tab)
					st.blurBrowserAddress(c, tab)
				}
			})
			if !onStartPage && math.Abs(tabZoom-browserZoomDefault) > 0.001 {
				if action.Button(c.Key("bw-zoom-reset"), fmt.Sprintf("%d%%", int(math.Round(tabZoom*100))), action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Tooltip(tr("重置")).Shrink(0).Clicked() {
					a.browserResetZoom(st, tab)
				}
			}
			muteBtn := action.ActionIcon(c.Key("bw-mute"), muteIcon, action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 28,
				GlyphSize: 15,
				Active:    muted,
				Danger:    muted,
				Title:     muteTitle,
			})
			if muted {
				muteBtn.TextColor(tk.Error)
			}
			if muteBtn.Clicked() {
				a.browserToggleMute(st, tab)
			}
			starBtn := action.ActionIcon(c.Key("bw-star"), lucide.Star(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 28,
				GlyphSize: 15,
				Active:    bookmarked,
				Title:     bookmarkTitle,
			}).Disabled(onStartPage || (a.store != nil && bookmarkBusy))
			if bookmarked && !onStartPage {
				starBtn.TextColor(tk.Warning)
			}
			if starBtn.Clicked() {
				a.browserToggleBookmark(st, tab)
			}
			feedback.Badge(c, feedback.BadgeProps{
				Dot:   bookmarkCount > 0,
				Color: tk.TextSecondary,
			}, func() {
				if lobeActionIcon(c, lucide.Bookmark(), tr("书签"), st.showBookmarks, false) {
					st.showBookmarks = !st.showBookmarks
					if st.showBookmarks {
						st.setShowSniffer(false)
					}
				}
			}).AlignSelf(ui.Center)
			if sniffCount > 0 {
				pill := ui.ButtonBase(c.Key("bw-sniffer-pill")).Row().Height(28).PaddingX(9).Gap(5).
					AlignItems(ui.Center).Radius(6).Shrink(0).Cursor(ui.CursorPointer).Label(tr("视频嗅探"))
				switch {
				case st.showSniffer || pill.Pressed():
					pill.Background(tk.SuccessFillSecondary).Border(1, tk.SuccessBorderHover)
				case pill.Hovered():
					pill.Background(tk.SuccessBgHover).Border(1, tk.SuccessBorderHover)
				default:
					pill.Background(tk.SuccessFillTertiary).Border(1, tk.SuccessBorder)
				}
				pill.Children(func() {
					ui.Icon(c, lucide.Radar()).FontSize(14).TextColor(tk.SuccessText).Shrink(0)
					ui.Text(c, i18n.Tf(a.settings.language, "%d 个视频流", sniffCount)).
						FontSize(12).FontWeight(500).TextColor(tk.SuccessText).SingleLine()
				})
				if pill.Clicked() {
					st.setShowSniffer(!st.showSniffer)
				}
			} else {
				if lobeActionIcon(c.Key("bw-sniffer-icon"), lucide.Radar(), tr("视频嗅探"), st.showSniffer, false) {
					st.setShowSniffer(!st.showSniffer)
				}
			}
		})
		layout.Divider(c, layout.DividerProps{})
	})
}

// renderBrowserFindBar draws the compact Safari-style inline find-in-page bar below the toolbar
// when Cmd+F is active on a webpage tab.
func (a *app) renderBrowserFindBar(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	st.mu.Lock()
	open := st.findOpen
	active := st.findActive
	matches := st.findMatches
	searched := st.findSearched
	st.mu.Unlock()
	if !open || tab == nil || strings.TrimSpace(tab.url) == "" {
		return
	}
	hasQuery := strings.TrimSpace(st.findQuery) != ""

	ui.Column(c.Key("bw-findbar")).FillWidth().Shrink(0).Background(tk.BgContainer).Children(func() {
		ui.Row(c).FillWidth().Padding(6, 16, 6, 12).AlignItems(ui.Center).Justify(ui.End).Gap(6).Children(func() {
			ui.Column(c).Width(240).MinWidth(0).Children(func() {
				in := field.Input(c.Key("bw-find-input"), &st.findQuery, field.InputProps{
					Variant:     field.InputOutlined,
					Size:        theme.Small,
					Placeholder: tr("页面内查找"),
					Prefix:      lucide.Search(),
				}).Label(tr("页面内查找")).FillWidth()
				in.Bind(&st.findHandle)
				st.mu.Lock()
				focusPending := st.findFocusPending
				st.findFocusPending = false
				st.mu.Unlock()
				if focusPending {
					st.findHandle.SelectAll(c)
				}
				st.findHandle.OnShortcut(c, 0, ui.KeyEscape, func() {
					if c.ShortcutRepeated() {
						return
					}
					a.browserCloseFind(st)
				})
				type browserFindSubmit struct {
					pending  bool
					backward bool
				}
				submit := ui.Local(c.Root(), "bw-find-submit", func() browserFindSubmit { return browserFindSubmit{} })
				in.OnTextKey(func(k ui.TextKey) bool {
					if k.Key != ui.KeyEnter || k.Mods&^ui.Shift != 0 {
						return false
					}
					submit.pending = true
					submit.backward = k.Mods&ui.Shift != 0
					return true
				})
				if submit.pending {
					backward := submit.backward
					submit.pending = false
					submit.backward = false
					a.browserRunFind(st, mygo.FindOptions{FindNext: true, Backward: backward})
				} else if in.Changed() {
					a.browserScheduleFind(st, mygo.FindOptions{}, browserFindDebounce)
				}
			})
			if hasQuery && (matches > 0 || searched) {
				countColor := tk.TextSecondary
				if matches == 0 {
					countColor = tk.TextTertiary
				}
				ui.Text(c, fmt.Sprintf("%d / %d", active, matches)).FontSize(11.5).
					TextColor(countColor).SingleLine().Shrink(0)
			}
			if action.ActionIcon(c.Key("bw-find-prev"), lucide.ChevronUp(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 14,
				Title:     tr("上一个"),
			}).Shrink(0).Disabled(!hasQuery).Clicked() {
				a.browserRunFind(st, mygo.FindOptions{FindNext: true, Backward: true})
			}
			if action.ActionIcon(c.Key("bw-find-next"), lucide.ChevronDown(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 14,
				Title:     tr("下一个"),
			}).Shrink(0).Disabled(!hasQuery).Clicked() {
				a.browserRunFind(st, mygo.FindOptions{FindNext: true})
			}
			if action.ActionIcon(c.Key("bw-find-close"), lucide.X(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 13,
				Title:     tr("关闭"),
			}).Shrink(0).Clicked() {
				a.browserCloseFind(st)
			}
		})
		layout.Divider(c, layout.DividerProps{})
	})
}

// renderBrowserContent shows the start page, the tab's web view, or its headless preview card.
func (a *app) renderBrowserContent(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	if tab == nil {
		return
	}
	if wv := tab.webView; wv != nil && wv.IsDestroyed() {
		// The page died under the tab: end its generation so queued callbacks stay out, and let
		// the branch below build a replacement.
		st.mu.Lock()
		if tab.webView == wv {
			tab.stopWebViewInitTimerLocked()
			tab.webView = nil
			tab.committedURL = ""
			// A destroyed view cannot present its bridge any more, and the replacement below
			// loads the same URL in a new document: rotate the capability with it (BUG-117).
			tab.snifferBridge = nil
			tab.viewGen++
			tab.navGen++
		}
		st.mu.Unlock()
	}
	if strings.TrimSpace(tab.url) == "" {
		a.renderBrowserHome(c, st, tab, tk, tr)
		return
	}
	if tab.webView == nil && tab.attachErr == "" && !tab.stopped {
		if win := st.hostWindow(); win != nil {
			a.browserEnsureWebView(st, tab, tab.url)
		}
	}
	ui.Column(c.Key("bw-page")).Fill().Clip().Children(func() {
		if tab.webView != nil && !tab.webView.IsDestroyed() {
			ui.WebView(c.Key("bw-wv-"+tab.id), tab.webView).Fill()
			return
		}
		a.renderBrowserPreviewCard(c, st, tab, tk, tr)
	})
}

// browserHomeGridWideWidth is the content width from which a home row shows three cards. Below
// it the row shows two: a 780-DIP window with the 366-DIP sniffer drawer open leaves about 370
// DIPs, where three preset or bookmark cards would clip their non-CJK labels.
const browserHomeGridWideWidth float32 = 560

// Widths the home grid subtracts from the window to know its content area: the two right-hand
// drawers (panel plus its hairline divider) and the home column's horizontal padding.
const (
	browserSnifferDrawerWidth   float32 = 367
	browserBookmarksDrawerWidth float32 = 341
	browserHomeHorizontalGutter float32 = 48
)

// browserHomeGridColumns returns how many cards one home grid row shows for a content width.
// A zero width (no measured window) keeps the wide layout, as the page always had.
func browserHomeGridColumns(contentWidth float32) int {
	if contentWidth > 0 && contentWidth < browserHomeGridWideWidth {
		return 2
	}
	return 3
}

// browserHomeContentWidth is the width the home page's cards have: the window's content width
// minus an open drawer and the home column's padding.
func browserHomeContentWidth(c *ui.Context, st *browserWindowState) float32 {
	winW, _ := c.Size()
	if winW <= 0 {
		return 0
	}
	switch {
	case st.showSniffer:
		winW -= browserSnifferDrawerWidth
	case st.showBookmarks:
		winW -= browserBookmarksDrawerWidth
	}
	return winW - browserHomeHorizontalGutter
}

// browserCardSurface returns opaque surface and border colors for start-page cards so hovering
// or pressing lifts the card subtly above tk.BgContainer instead of becoming translucent over tk.BgLayout.
func browserCardSurface(tk *theme.Tokens, hovered, pressed bool) (bg, border ui.Color) {
	switch {
	case pressed:
		return theme.Mix(tk.BgContainer, tk.Text, 0.08), tk.Border
	case hovered:
		return theme.Mix(tk.BgContainer, tk.Text, 0.04), tk.Border
	default:
		return tk.BgContainer, tk.BorderSecondary
	}
}

// renderBrowserHome draws the nine preset sites and the recent-bookmarks strip.
func (a *app) renderBrowserHome(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	st.mu.Lock()
	bookmarks := st.bookmarks
	bookmarkErr := st.bookmarkErr
	st.mu.Unlock()
	columns := browserHomeGridColumns(browserHomeContentWidth(c, st))

	layout.ScrollArea(c.Key("bw-home-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().AlignItems(ui.Center).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(760).Padding(36, 24, 36, 24).Gap(24).Children(func() {
				presets := browser.DefaultPresets()
				ui.Column(c).FillWidth().Gap(10).Children(func() {
					ui.Text(c, tr("常用网站")).FontSize(13).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
					ui.Column(c).FillWidth().Gap(12).Children(func() {
						for start := 0; start < len(presets); start += columns {
							ui.Row(c).FillWidth().Gap(12).Children(func() {
								visible := len(presets) - start
								if visible > columns {
									visible = columns
								}
								for i := 0; i < visible; i++ {
									a.renderBrowserPresetTile(c, st, tab, presets[start+i], tk)
								}
								for i := visible; i < columns; i++ {
									ui.Box(c).Grow(1)
								}
							})
						}
					})
				})

				ui.Column(c).FillWidth().Gap(10).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, tr("书签")).FontSize(13).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
						if action.Button(c.Key("bw-home-all-bookmarks"), tr("全部"), action.ButtonProps{
							Variant: action.Text,
							Size:    theme.Small,
						}).Clicked() {
							st.showBookmarks = true
							st.setShowSniffer(false)
						}
					})
					a.renderBrowserBookmarkError(c, st, bookmarkErr, tk, tr)
					if len(bookmarks) == 0 {
						ui.Row(c.Key("bw-home-empty-bookmarks")).FillWidth().AlignItems(ui.Center).Gap(8).
							Padding(14, 16).Radius(12).Background(tk.FillQuaternary).Border(1, tk.BorderSecondary).Children(func() {
							ui.Icon(c, lucide.Bookmark()).FontSize(14).TextColor(tk.TextTertiary).Shrink(0)
							ui.Text(c, tr("暂无书签")).FontSize(12.5).TextColor(tk.TextDescription).SingleLine()
						})
						return
					}
					limit := len(bookmarks)
					if limit > 6 {
						limit = 6
					}
					for start := 0; start < limit; start += columns {
						ui.Row(c).FillWidth().Gap(10).Children(func() {
							visible := limit - start
							if visible > columns {
								visible = columns
							}
							for i := 0; i < visible; i++ {
								bm := bookmarks[start+i]
								chip := ui.ButtonBase(c.Key("bw-recent-bm-"+bm.RecordID)).Row().Basis(0).Grow(1).Shrink(1).MinWidth(0).
									AlignItems(ui.Center).Gap(10).Padding(9, 12).Radius(10).
									Cursor(ui.CursorPointer).Label(bm.Title)
								chipBg, chipBorder := browserCardSurface(tk, chip.Hovered(), chip.Pressed())
								chip.Background(chipBg).Border(1, chipBorder)
								host := browserHostOf(bm.URL)
								chip.Children(func() {
									ui.Icon(c, lucide.Bookmark()).FontSize(14).TextColor(tk.TextTertiary).Shrink(0)
									ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
										ui.Text(c, bm.Title).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine()
										if host != "" {
											ui.Text(c, host).FontSize(11).TextColor(tk.TextDescription).SingleLine()
										}
									})
								})
								if chip.Clicked() {
									a.browserLoadURL(st, tab, bm.URL)
									st.showBookmarks = false
								}
							}
							for i := visible; i < columns; i++ {
								ui.Box(c).Grow(1)
							}
						})
					}
				})
			})
		})
	}).Fill()
}

// renderBrowserPresetTile draws one shortcut card of the start page.
func (a *app) renderBrowserPresetTile(c *ui.Context, st *browserWindowState, tab *browserTab, preset browser.PresetSite, tk *theme.Tokens) {
	tile := ui.ButtonBase(c.Key("bw-preset-"+preset.ID)).Column().Basis(0).Grow(1).Shrink(1).MinWidth(0).
		AlignItems(ui.Start).Justify(ui.Center).Padding(12, 14).MinHeight(72).
		Radius(14).Cursor(ui.CursorPointer).Label(preset.Name)
	tileBg, tileBorder := browserCardSurface(tk, tile.Hovered(), tile.Pressed())
	tile.Background(tileBg).Border(1, tileBorder)
	tile.Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
			if bmp := browserPresetIconBitmap(preset.ID); bmp != nil {
				ui.Box(c).Size(42, 42).Radius(10).Clip().Shrink(0).
					Border(1, tk.BorderSecondary).Children(func() {
					ui.Image(c, bmp).Fill().Fit(ui.Cover)
				})
			} else {
				ui.Box(c).Size(42, 42).Radius(10).Center().Shrink(0).
					Background(browserPresetAccent(preset.ID)).Border(1, tk.BorderSecondary).Children(func() {
					ui.Icon(c, browserPresetIcon(preset.ID)).FontSize(20).TextColor(ui.Hex("#FFFFFF"))
				})
			}
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, preset.Name).FontSize(14).FontWeight(600).TextColor(tk.Text).SingleLine()
				ui.Text(c, browserHostOf(preset.URL)).FontSize(11.5).TextColor(tk.TextDescription).SingleLine()
			})
		})
	})
	if tile.Clicked() {
		a.browserLoadURL(st, tab, preset.URL)
	}
}

// renderBrowserPreviewCard shows recovery actions when the tab has no native web view.
func (a *app) renderBrowserPreviewCard(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	needsRuntime := runtime.GOOS == "windows" && !mygo.WebViewAvailable()
	attachErr := tab.attachErr
	services := c.Services()
	pageURL := tab.url
	ui.Column(c.Key("bw-headless-card")).Fill().FillWidth().Center().Padding(28).Gap(10).Children(func() {
		ui.Box(c).Size(52, 52).Radius(14).Center().Background(tk.FillSecondary).Children(func() {
			ui.Icon(c, lucide.Globe()).FontSize(26).TextColor(tk.TextTertiary)
		})
		ui.Text(c, browserTabDisplayTitle(tab, tr)).FontSize(15).FontWeight(600).
			TextColor(tk.TextHeading).SingleLine().MaxWidth(480)
		ui.Text(c, pageURL).FontSize(11.5).TextColor(tk.TextDescription).SingleLine().MaxWidth(480)
		if needsRuntime || attachErr != "" {
			ui.Text(c, strings.TrimRight(tr("内置浏览器不可用："), ":： ")).
				FontSize(15).FontWeight(600).TextColor(tk.TextHeading).TextAlign(ui.Center).MaxWidth(520)
			if needsRuntime {
				ui.Text(c, tr("Microsoft Edge WebView2 运行时不可用，请安装或修复后重试。")).
					FontSize(13).TextColor(tk.TextDescription).TextAlign(ui.Center).MaxWidth(520)
			}
			if attachErr != "" {
				ui.Text(c, browserAttachErrorText(a.settings.language, attachErr)).FontSize(13).
					TextColor(tk.TextDescription).TextAlign(ui.Center).MaxWidth(520)
			}
		} else if tab.stopped {
			ui.Text(c, tr("页面加载已停止，请选择重试重新加载。")).
				FontSize(13).TextColor(tk.TextDescription).TextAlign(ui.Center).MaxWidth(520)
		} else {
			ui.Text(c, tr("当前环境未启用内置网页视图，嗅探到的视频流仍可用 饼干TV 播放")).
				FontSize(11.5).TextColor(tk.TextTertiary).TextAlign(ui.Center).MaxWidth(520)
		}
		ui.Row(c).Gap(8).Wrap().Justify(ui.Center).Children(func() {
			if needsRuntime {
				action.Button(c.Key("bw-preview-download-runtime"), tr("下载 WebView2 运行时"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).OnClick(func() { services.OpenURL(browserWebView2RuntimeURL) })
			}
			action.Button(c.Key("bw-preview-retry"), tr("重试"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() { a.browserLoadURL(st, tab, pageURL) })
			action.Button(c.Key("bw-preview-external"), tr("在浏览器中打开"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).OnClick(func() { services.OpenURL(pageURL) })
		})
	})
}

// renderBrowserBookmarksDrawer draws the right-hand saved-pages panel.
func (a *app) renderBrowserBookmarksDrawer(c *ui.Context, st *browserWindowState, tk *theme.Tokens, tr func(string) string) {
	st.mu.Lock()
	bookmarks := st.bookmarks
	bookmarkErr := st.bookmarkErr
	st.mu.Unlock()

	ui.Box(c).Width(1).AlignSelf(ui.Stretch).Shrink(0).Background(tk.Border)
	ui.Column(c.Key("bw-bookmarks-drawer")).FillHeight().AlignSelf(ui.Stretch).MinHeight(0).Width(340).Shrink(0).
		Background(tk.BgContainer).Children(func() {
		ui.Row(c).FillWidth().Padding(10, 14).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
			ui.Icon(c, lucide.Bookmark()).FontSize(15).TextColor(tk.TextSecondary).Shrink(0)
			ui.Text(c, tr("书签")).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
			if action.ActionIcon(c.Key("bw-bookmarks-close"), lucide.X(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 13,
				Title:     tr("关闭"),
			}).Clicked() {
				st.showBookmarks = false
			}
		})
		ui.Text(c, fmt.Sprintf(tr("已收藏 %d / 100"), len(bookmarks))).
			FontSize(11).TextColor(tk.TextDescription).Padding(0, 14, 8, 14)
		layout.Divider(c, layout.DividerProps{})
		box := ui.Column(c.Key("bw-bookmarks-body")).FillWidth().Grow(1).MinHeight(0)
		state := ui.Local(box, "rows", func() ui.ListState { return ui.ListState{} })
		box.Children(func() {
			if bookmarkErr != "" {
				ui.Column(c).FillWidth().Shrink(0).Padding(8, 12, 0, 10).Children(func() {
					a.renderBrowserBookmarkError(c, st, bookmarkErr, tk, tr)
				})
			}
			if len(bookmarks) == 0 {
				ui.Column(c).FillWidth().Padding(32, 18).Center().Children(func() {
					ui.Text(c, tr("暂无书签")).FontSize(12.5).TextColor(tk.TextDescription)
				})
				return
			}
			ui.List(c.Key("rows"), state, len(bookmarks)).FillWidth().Grow(1).Padding(8, 12, 8, 10).Gap(2).ItemKey(func(i int) any { return bookmarks[i].RecordID }).Rows(func(row ui.ListRow) { a.renderBrowserBookmarkRow(c, st, bookmarks[row.Index], tk, tr) })
		})
	})
}

func (a *app) renderBrowserBookmarkError(c *ui.Context, st *browserWindowState, msg string, tk *theme.Tokens, tr func(string) string) {
	if msg == "" {
		return
	}
	ui.Text(c, msg).FontSize(11.5).TextColor(tk.Error).SingleLine()
	if a.store != nil {
		action.Button(c.Key("bw-bookmark-retry"), tr("重试"), action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}).OnClick(func() { a.refreshBrowserBookmarks(st) })
	}
}

// renderBrowserBookmarkRow draws one saved page with open and delete actions.
func (a *app) renderBrowserBookmarkRow(c *ui.Context, st *browserWindowState, bm model.BrowserBookmark, tk *theme.Tokens, tr func(string) string) {
	ui.Row(c.Key("bw-bm-row-" + bm.RecordID)).FillWidth().AlignItems(ui.Center).Gap(2).Children(func() {
		open := ui.ButtonBase(c.Key("bw-bm-"+bm.RecordID)).Row().Basis(0).Grow(1).Shrink(1).MinWidth(0).
			AlignItems(ui.Center).Gap(8).Padding(6, 8).Radius(tk.BorderRadius).
			Cursor(ui.CursorPointer).Label(bm.Title)
		switch {
		case open.Pressed():
			open.Background(tk.FillSecondary)
		case open.Hovered():
			open.Background(tk.FillQuaternary)
		}
		open.Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
				ui.Text(c, bm.Title).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine()
				ui.Text(c, bm.URL).FontSize(10.5).TextColor(tk.TextDescription).SingleLine()
			})
		})
		if open.Clicked() {
			if tab := st.activeTab(); tab != nil {
				a.browserLoadURL(st, tab, bm.URL)
			}
			st.showBookmarks = false
		}
		if action.ActionIcon(c.Key("bw-bm-del-"+bm.RecordID), lucide.Trash2(), action.ActionIconProps{
			Variant:   action.ActionIconBorderless,
			BlockSize: 24,
			GlyphSize: 12,
			Title:     tr("删除书签"),
		}).Clicked() {
			a.browserRemoveBookmark(st, bm)
		}
	})
}

// browserSnifferFilterOption is one filter pill of the sniffed-streams drawer.
type browserSnifferFilterOption struct {
	key   string
	label string
}

// browserSnifferFilterPillKey is the stable UI key of one sniffed-stream filter pill.
func browserSnifferFilterPillKey(key string) string {
	return "bw" + "-sniff-filter-" + key
}

func browserSnifferFilterOptions(tr func(string) string) []browserSnifferFilterOption {
	return []browserSnifferFilterOption{
		{key: "all", label: tr("全部")},
		{key: "primary", label: tr("当前视频源")},
		{key: "backup", label: tr("备用线路")},
		{key: "ad", label: tr("广告过滤")},
	}
}

// browserStreamDisplayRank ranks streams for the sniffer drawer so primary
// manifests (HLS/DASH) and real playable media always sit above backup
// segments and filtered ad entries.
func browserStreamDisplayRank(s browser.SniffedStream) int {
	switch s.Kind {
	case browser.StreamPrimary:
		if s.AudioURL != "" {
			return 4
		}
		switch strings.ToLower(strings.TrimSpace(s.Format)) {
		case "hls", "dash":
			return 4
		case "flv", "rtmp", "rtmps", "rtsp", "rtsps":
			return 3
		default:
			return 2
		}
	case browser.StreamBackup:
		return 1
	default:
		return 0
	}
}

// browserStreamCardKey builds a stable, collision-disambiguated key for a sniffed stream
// based on its URL and Kind rather than its sorted slice index, so background poll re-sorts
// never shift button identity mid-click.
func browserStreamCardKey(stream browser.SniffedStream, seen map[string]int) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(stream.Kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(stream.URL))
	base := strconv.FormatUint(h.Sum64(), 36)
	n := seen[base]
	seen[base] = n + 1
	if n == 0 {
		return base
	}
	return base + "-" + strconv.Itoa(n)
}

func (tab *browserTab) snifferBadgeCount() int {
	if tab == nil || tab.collector == nil {
		return 0
	}
	return tab.collector.Count()
}

type browserSnifferCard struct {
	stream browser.SniffedStream
	key    string
	format string
	color  display.TagColor
	time   string
}

// snifferDrawerEntries returns the filtered and sorted stream cards. Card
// labels and keys are derived once per collector revision or filter change.
func (tab *browserTab) snifferDrawerEntries(filter string) []browserSnifferCard {
	if tab == nil || tab.collector == nil {
		return nil
	}
	total := tab.collector.Count()
	if tab.drawerCacheOK && tab.drawerCacheRev == tab.collectorRev && tab.drawerCacheTotal == total && tab.drawerCacheFilter == filter {
		return tab.drawerCacheCards
	}
	filtered := browserFilterStreams(tab.collector.List(), filter)
	if len(filtered) > 1 {
		slices.SortStableFunc(filtered, func(x, y browser.SniffedStream) int {
			return browserStreamDisplayRank(y) - browserStreamDisplayRank(x)
		})
	}
	cards := make([]browserSnifferCard, len(filtered))
	seen := make(map[string]int, len(filtered))
	for i, stream := range filtered {
		cards[i] = browserSnifferCard{
			stream: stream,
			key:    "bw-stream-" + browserStreamCardKey(stream, seen),
			format: strings.ToUpper(strings.TrimSpace(stream.Format)),
			color:  browserFormatColor(stream.Format),
			time:   stream.DetectedAt.Format("15:04:05"),
		}
	}
	tab.drawerCacheRev = tab.collectorRev
	tab.drawerCacheTotal = total
	tab.drawerCacheFilter = filter
	tab.drawerCacheCards = cards
	tab.drawerCacheChanKeys = nil
	tab.drawerCacheOK = true
	return cards
}

// snifferDrawerChannelKey lazily computes and caches the deduplication channel key for entry i
// of the memoized sniffer drawer list so favorite status checks avoid allocating model.Channel
// maps per stream per frame.
func (tab *browserTab) snifferDrawerChannelKey(i int, lang i18n.Lang) string {
	if tab == nil || i < 0 || i >= len(tab.drawerCacheCards) {
		return ""
	}
	if tab.drawerCacheChanLang != lang || len(tab.drawerCacheChanKeys) != len(tab.drawerCacheCards) {
		tab.drawerCacheChanKeys = make([]string, len(tab.drawerCacheCards))
		tab.drawerCacheChanLang = lang
	}
	if key := tab.drawerCacheChanKeys[i]; key != "" {
		return key
	}
	key := browserChannelForStream(tab.drawerCacheCards[i].stream, func(s string) string {
		return i18n.TForLang(lang, s)
	}).Key()
	tab.drawerCacheChanKeys[i] = key
	return key
}

// renderBrowserSnifferDrawer draws the sniffed-streams panel with filters and actions.
func (a *app) renderBrowserSnifferDrawer(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	st.mu.Lock()
	cards := tab.snifferDrawerEntries(st.snifferFilter)
	total := tab.snifferBadgeCount()
	canClear := total > 0
	st.mu.Unlock()
	onStartPage := tab == nil || strings.TrimSpace(tab.url) == ""
	var lang i18n.Lang
	if len(a.favoriteKeys) > 0 {
		lang = i18n.ResolveLanguage(a.settings.language)
	}

	ui.Box(c).Width(1).AlignSelf(ui.Stretch).Shrink(0).Background(tk.Border)
	ui.Column(c.Key("bw-sniffer-drawer")).FillHeight().AlignSelf(ui.Stretch).MinHeight(0).Width(366).Shrink(0).
		Background(tk.BgContainer).Children(func() {
		ui.Row(c).FillWidth().Padding(10, 14).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
			ui.Icon(c, lucide.Radar()).FontSize(15).TextColor(tk.TextSecondary).Shrink(0)
			ui.Text(c, tr("视频嗅探")).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
			if action.ActionIcon(c.Key("bw-sniffer-close"), lucide.X(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 13,
				Title:     tr("关闭"),
			}).Clicked() {
				st.setShowSniffer(false)
			}
		})
		ui.Row(c).FillWidth().Padding(0, 12).Gap(6).Shrink(0).Wrap().Children(func() {
			for _, option := range browserSnifferFilterOptions(tr) {
				variant := action.Default
				if st.snifferFilter == option.key {
					variant = action.Primary
				}
				if action.Button(c.Key(browserSnifferFilterPillKey(option.key)), option.label, action.ButtonProps{
					Variant: variant,
					Size:    theme.Small,
				}).Clicked() {
					st.snifferFilter = option.key
				}
			}
		})
		manualBusy := st.manualDrainBusy(tab)
		ui.Row(c).FillWidth().Padding(8, 12, 8, 12).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
			if action.Button(c.Key("bw-sniff-now"), tr("立即嗅探"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Disabled(onStartPage || manualBusy).Clicked() {
				a.browserDrainSnifferNow(st)
			}
			if manualBusy {
				feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil).AlignSelf(ui.Center).Shrink(0)
			}
			if action.Button(c.Key("bw-sniff-clear"), tr("清空"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Disabled(!canClear).Clicked() {
				a.browserClearSniffer(st)
			}
			ui.Text(c, i18n.Tf(a.settings.language, "%d 个视频流", total)).
				FontSize(11).TextColor(tk.TextDescription).Grow(1).SingleLine()
		})
		layout.Divider(c, layout.DividerProps{})
		box := ui.Column(c.Key("bw-cards-body")).FillWidth().Grow(1).MinHeight(0)
		state := ui.Local(box, "rows", func() ui.ListState { return ui.ListState{} })
		box.Children(func() {
			if len(cards) == 0 {
				ui.Column(c).FillWidth().Padding(32, 18).Center().Gap(6).Children(func() {
					ui.Icon(c, lucide.Radar()).FontSize(22).TextColor(tk.TextQuaternary)
					ui.Text(c, tr("暂无嗅探结果")).FontSize(12.5).TextColor(tk.TextDescription)
				})
				return
			}
			ui.List(c.Key("rows"), state, len(cards)).FillWidth().Grow(1).Padding(8, 12, 8, 10).Gap(8).
				ItemKey(func(i int) any { return cards[i].key }).
				Rows(func(row ui.ListRow) { a.renderBrowserStreamCard(c, tab, row.Index, cards[row.Index], tk, lang, tr) })
		})
	})
}

// renderBrowserStreamCard draws one sniffed stream with its direct actions.
func (a *app) renderBrowserStreamCard(c *ui.Context, tab *browserTab, idx int, card browserSnifferCard, tk *theme.Tokens, lang i18n.Lang, tr func(string) string) {
	stream := card.stream
	kindLabel, kindColor := browserKindTag(stream.Kind, tr)
	format := card.format
	if format == "" {
		format = tr("未知")
	}
	favorited := false
	if len(a.favoriteKeys) > 0 {
		favorited = a.favoriteKeys[tab.snifferDrawerChannelKey(idx, lang)]
	}
	favoriteLabel := tr("收藏")
	if favorited {
		favoriteLabel = tr("取消收藏")
	}
	layout.Block(c.Key(card.key), layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Padding(10, 12).Gap(6).Radius(tk.BorderRadius).Border(1, tk.BorderSecondary).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().Children(func() {
			lobeTag(c, format, card.color, display.TagFilled)
			lobeTag(c, kindLabel, kindColor, display.TagBorderless)
			if stream.MediaMode == "vod" {
				label := tr("点播")
				if stream.DurationSec > 0 {
					label += " · " + formatMediaDuration(time.Duration(stream.DurationSec*float64(time.Second)))
				}
				lobeTag(c, label, card.color, display.TagBorderless)
			} else if stream.MediaMode == "live" {
				lobeTag(c, tr("直播"), card.color, display.TagBorderless)
			}
			if stream.Quality != "" {
				lobeTag(c, stream.Quality, card.color, display.TagBorderless)
			}
			ui.Text(c, card.time).FontSize(10).TextColor(tk.TextTertiary).
				Grow(1).SingleLine()
		})
		ui.Text(c, stream.URL).FontSize(11).TextColor(tk.TextDescription).SingleLine().MinWidth(0).Shrink(1)
		// Wrap keeps the actions of a narrow drawer readable: non-CJK labels run past a 366-DIP
		// panel when they share one line, so the row flows onto a second line instead of clipping.
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
			if action.Button(c.Key("play"), tr("用 饼干TV 播放"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).Clicked() {
				a.browserPlayStream(stream)
			}
			if action.Button(c.Key("add"), tr("添加到配置"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				if err := a.browserAddStreamToConfig(stream); err != nil {
					a.setNotice(err.Error(), true)
				}
			}
			if action.Button(c.Key("fav"), favoriteLabel, action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				if err := a.toggleFavoriteFromConfig(nil, a.browserChannelFromStream(stream)); err != nil {
					a.setNotice(err.Error(), true)
				}
			}
			if action.ActionIcon(c.Key("copy"), lucide.Copy(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 13,
				Title:     tr("拷贝链接"),
			}).Clicked() {
				c.Services().WriteClipboard(stream.URL)
				a.setNotice(tr("已复制链接"), false)
			}
		})
	})
}

// renderBrowserStatusBar shows an ephemeral bottom strip only when a status or error message is
// present, with a dismiss button and without reserving a permanent footer bar.
func (a *app) renderBrowserStatusBar(c *ui.Context, st *browserWindowState, tk *theme.Tokens, tr func(string) string) {
	msg, isErr := st.status()
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}

	ui.Column(c.Key("bw-status-bar")).FillWidth().Shrink(0).Background(tk.BgContainer).Children(func() {
		layout.Divider(c, layout.DividerProps{})
		ui.Row(c).FillWidth().Padding(4, 12).AlignItems(ui.Center).Gap(8).Children(func() {
			color := tk.TextDescription
			if isErr {
				color = tk.Error
			}
			ui.Text(c, msg).FontSize(11).TextColor(color).SingleLine().Grow(1).MinWidth(0)
			if action.ActionIcon(c.Key("bw-status-dismiss"), lucide.X(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 20,
				GlyphSize: 11,
				Title:     tr("关闭"),
			}).Shrink(0).Clicked() {
				st.dismissStatus()
			}
		})
	})
}
