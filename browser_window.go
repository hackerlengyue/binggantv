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
// Window-specific state lives in browserStates, keyed by *app. window.go calls attachBrowserWindow
// when the window opens and cleanupBrowserState (via closeBrowserRuntime) when it closes.

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	_ "image/png"
	"math"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
	"golang.org/x/net/publicsuffix"

	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/player"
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
	// browserPlaybackCookieLimit bounds the cookies one browser handoff keeps for
	// playback, so a page-controlled response cannot grow the in-memory jar
	// without bound.
	browserPlaybackCookieLimit = 512
	// browserPlaybackMaxAgeSeconds is the largest positive Max-Age that fits a
	// time.Duration. A larger Max-Age is clamped to it instead of overflowing
	// into a negative duration and expiring the cookie immediately.
	browserPlaybackMaxAgeSeconds = int64(math.MaxInt64) / int64(time.Second)
)

// browserSnifferDrainTimeout bounds one drain evaluation. A page that stopped answering (an
// unresponsive script, a hung renderer) would otherwise hold the drain goroutine forever; with
// the bound, the next poll of the active tab starts again. It is a variable so tests can shorten
// it.
var browserSnifferDrainTimeout = 2 * time.Second

// browserFindEvalTimeout bounds one find-in-page evaluation and one highlight cleanup. MyGo's
// FindInPage takes no context, so a page that stopped answering would otherwise hold the
// browser-wide find mutex forever and block Find in every other tab. It is a variable so tests
// can shorten it.
var browserFindEvalTimeout = 2 * time.Second

// browserFindFallbackTimeout is the deadline a find operation uses when the package timeout was
// not positive when the operation was scheduled. It is a constant, so a worker never falls back
// to (or reads) the mutable package timeout after it was scheduled.
const browserFindFallbackTimeout = 2 * time.Second

// browserHistoryTitleDebounce coalesces rapid OnPageTitleUpdated callbacks on the same page
// into one SQLite title update. Variable so headless tests can shorten it.
var browserHistoryTitleDebounce = 250 * time.Millisecond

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
	// muteGen advances on every explicit mute change (the toolbar toggle and
	// any other browserSetTabMuted caller). A handoff's automatic mute records
	// it so a failed playback's rollback can tell that mute from a manual one
	// applied while the playback was starting, and leaves the manual state
	// alone instead of undoing it.
	muteGen uint64
	// handoffMuteOwned marks the tab's current mute as one a browser→player
	// handoff applied automatically: a failed playback may roll it back. A
	// manual set clears it, so the user's own choice always survives.
	handoffMuteOwned bool
	// handoffMuteGen is the mute generation the automatic mute belongs to;
	// only a mute whose generation is still current may be rolled back.
	handoffMuteGen uint64
	// handoffMutePending holds one token per unresolved handoff whose playback
	// outcome still keeps the automatic mute alive. Overlapping handoffs share
	// the mute, and it is rolled back only after the last pending one fails
	// before anything played.
	handoffMutePending map[uint64]struct{}
	audible            bool
	canGoBack          bool
	canGoForward       bool
	zoomFactor         float64
	stopped            bool
	stoppedURL         string
	webView            *mygo.WebView
	initTimer          *time.Timer
	historyTimer       *time.Timer
	viewGen            uint64
	navGen             uint64
	stopGen            uint64
	lastNavAt          time.Time
	userAgent          string
	uaGen              uint64
	uaReloadPending    bool
	uaOverrideEnabled  bool
	uaOverridePreset   string
	uaOverrideCustom   string
	historyTitleTimer  *time.Timer
	historyTitleGen    uint64
	collector          *browser.StreamCollector
	collectorRev       uint64
	navStatus          string
	attachErr          string
	crashRetries       int
	lastCrashAt        time.Time

	snifferAckID        string
	snifferResetGen     uint64
	snifferResetPending bool
	snifferReloading    bool
	// pendingReloadURL marks a replacement load (a reload, or an explicit
	// cross-document navigation on an existing live view) that has not committed
	// or failed yet. While it is set, the replacement owns the tab's address:
	// the outgoing document can still route itself (pushState) even when the
	// load targets the same URL, and that route must not undo the load. Only a
	// commit, finish/failure, Stop, a history step or a replaced view clears it.
	pendingReloadURL string
	snifferPage      browser.SnifferPage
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
	showHistory       bool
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

	// Persistent device-local browser history state (excluded from v2 backups).
	history             []model.BrowserHistoryEntry
	historyRev          uint64
	historyLoadSeq      uint64
	historyLoaded       bool
	historyLoading      bool
	historyErr          string
	historyPaused       bool
	historyPauseGen     uint64
	historyQuery        string
	historyFocusPending bool
	historyClearConfirm bool
	historyFilterRev    uint64
	historyFilterQuery  string
	historyFilterDayKey int64
	historyFilterZone   *time.Location
	historyFiltered     []browserHistoryListItem

	// Device-local User-Agent switcher & browser preference state (excluded from v2 backups).
	uaPreset         string
	uaCustom         string
	uaDraftPreset    string
	uaDraftCustom    string
	uaDraftTabOnly   bool
	uaDraftErr       string
	uaPopoverOpen    bool
	darwinDefaultUA  string
	windowsDefaultUA string
	defaultUA        string

	prefsLoaded     bool
	prefsLoading    bool
	prefsLoadFailed bool
	prefsLoadSeq    uint64
	prefsEpoch      uint64
	statusMsg       string
	statusErr       bool
	// browserPlaySeq orders the window's Play actions. Reading the session's
	// cookies can pump UI events, so a handoff that started an older Play must
	// prove it is still the newest one before it mutes a tab or opens playback.
	browserPlaySeq uint64
	// handoffMuteSeq numbers the tokens that tie each pending handoff to the
	// tab's automatic mute, so overlapping handoffs roll it back only after
	// the last of them failed before anything played.
	handoffMuteSeq     uint64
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
	// addressHandle focuses the toolbar's mounted address input from window.go's
	// menu path, so Cmd+L can put the caret (and the selection) there.
	addressHandle browserAddressHandle
	addressFocus  string
	// Inline find-in-page bar state (Cmd+F).
	findOpen         bool
	findFocusPending bool
	findQuery        string
	findActive       int
	findMatches      int
	findSearched     bool
	findSeq          uint64
	findTimer        *time.Timer
	// findCancel aborts the search in flight: a new query, closing the bar or
	// switching tabs cancels it, so a stalled page never keeps the browser-wide
	// find evaluation busy.
	findCancel context.CancelFunc
	// findWaitView is the view whose evaluation or deferred cleanup wait
	// findCancel aborts. Invalidating that view (a replacement, Home, a crash
	// recovery, the tab closing) cancels the wait, so an obsolete worker never
	// outlives the page it was waiting on.
	findWaitView *mygo.WebView
	findEvalMu   sync.Mutex
	// findStops holds each view's queued highlight cleanup with the search
	// epoch its view was under when the cleanup was queued. A cleanup queued
	// before a newer search took the view is stale and must not run: it would
	// wipe the highlights that search just applied.
	findStops map[*mygo.WebView]uint64
	// findViewEpoch is the search epoch of the last search that evaluated on
	// each view, numbered by findViewSeq. Comparing it with the epoch recorded
	// when a cleanup was queued tells a stale cleanup from a current one.
	findViewEpoch map[*mygo.WebView]uint64
	findViewSeq   uint64
	// findStopInFlight records the completion of a highlight cleanup still
	// running on a view. A newer search on that view waits for it (bounded, like
	// every find operation) before submitting its own highlights, so a cleanup
	// that started earlier can never land after them.
	findStopInFlight map[*mygo.WebView]chan struct{}
	// findStopQueued collapses repeated stopBrowserFind calls into one waiter: closing the bar,
	// switching tabs and navigating all queue a stop, and without it each close would park another
	// goroutine on findEvalMu.
	findStopQueued bool

	// uiRT is the retained UI projection of the mounted browser window. It is
	// installed on mount and cleared on unmount, on the window's own thread.
	uiRT *browserUI
}

// browserStates keys per-window browser state by app, so this file needs no field on app.
var browserStates sync.Map // map[*app]*browserWindowState

// mountedUI returns the retained UI runtime while the browser window is
// mounted, and nil while it is closed or headless.
func (st *browserWindowState) mountedUI() *browserUI {
	if st == nil {
		return nil
	}
	st.mu.Lock()
	rt := st.uiRT
	st.mu.Unlock()
	return rt
}

// publishBrowser marks the browser window's signal projection dirty when the
// window is mounted. It is a no-op before the first mount and after unmount.
func (st *browserWindowState) publishBrowser(changes uiChange) {
	if rt := st.mountedUI(); rt != nil {
		rt.app.publishUI(changes)
	}
}

var browserSurfaceFocus = focusBrowserNativeSurface

func newBrowserTab() *browserTab {
	return &browserTab{
		id:         store.NewID("btab"),
		zoomFactor: browserZoomDefault,
		collector:  browser.NewStreamCollector(),
	}
}

func newBrowserWindowState() *browserWindowState {
	st := &browserWindowState{
		snifferFilter: "all",
		uaPreset:      browser.UAPresetDefault,
		uaDraftPreset: browser.UAPresetDefault,
	}
	tab := newBrowserTab()
	st.tabs = []*browserTab{tab}
	st.activeTabID = tab.id
	st.addressHandle.st = st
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
	a.ensureBrowserPrefs(st)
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
	st.historyLoading = false
	st.prefsLoading = false
	st.uaPopoverOpen = false
	st.historyClearConfirm = false
	st.closeBrowserFindLocked()
	// No find worker may keep bookkeeping for a view of the closing window: the
	// retired views must not stay in (or be reinserted into) the maps.
	st.findStops = nil
	st.findViewEpoch = nil
	st.findStopInFlight = nil
	st.findStopQueued = false
	tabs := st.tabs
	views := make([]*mygo.WebView, 0, len(tabs))
	for _, tab := range tabs {
		tab.stopWebViewInitTimerLocked()
		tab.stopHistoryTimerLocked()
		tab.stopHistoryTitleTimerLocked()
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
	if isErr {
		msg = scrubNoticeCredentials(msg)
	}
	st.mu.Lock()
	st.statusMsg = msg
	st.statusErr = isErr
	st.mu.Unlock()
	st.publishBrowser(changeBrowserPage)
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
	if msg != "" {
		msg = scrubNoticeCredentials(msg)
	}
	tab.navStatus = msg
	if st.activeTabLocked() == tab {
		st.statusMsg, st.statusErr = "", false
	}
}

func (st *browserWindowState) setTabStatus(tab *browserTab, msg string) {
	st.mu.Lock()
	st.setTabStatusLocked(tab, msg)
	st.mu.Unlock()
	st.publishBrowser(changeBrowserPage)
}

func (st *browserWindowState) dismissStatus() {
	st.mu.Lock()
	if st.statusMsg != "" {
		st.statusMsg, st.statusErr = "", false
	} else if tab := st.activeTabLocked(); tab != nil {
		tab.navStatus = ""
	}
	st.mu.Unlock()
	st.publishBrowser(changeBrowserPage)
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

// viewCurrentLocked reports whether tab still shows the page view created as generation viewGen,
// with st.mu held. Every WebView callback and asynchronous drain result asks before changing tab
// state: Home destroys the view (nil and a new generation), and a replacement view is another
// generation, so an answer queued by the old page is dropped instead of restoring its URL or
// refilling the collector.
func (st *browserWindowState) viewCurrentLocked(tab *browserTab, wv *mygo.WebView, viewGen uint64) bool {
	return !st.closed && st.hasTabLocked(tab) && tab.webView == wv && tab.viewGen == viewGen
}

// viewMemberLocked reports whether wv is still the live page of one of the
// window's tabs. A view that Home freed, a replacement replaced or a closed tab
// dropped stops being a member, so find bookkeeping queued for it must be
// dropped instead of re-registering the retired view. st.mu must be held.
func (st *browserWindowState) viewMemberLocked(wv *mygo.WebView) bool {
	if wv == nil || st.closed {
		return false
	}
	for _, tab := range st.tabs {
		if tab.webView == wv {
			return true
		}
	}
	return false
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

// browserWindowOpenEpoch snapshots everything a queued window.open() must
// still match when it runs: the tab's stop epoch and its navigation generation.
// A commit that replaces the document without going through a user navigation
// (a native Back to about:blank, a history step) grows navGen alone, so the
// stop epoch captured with the request cannot detect it; a popup queued by the
// old document must not open after that document is gone.
func (st *browserWindowState) browserWindowOpenEpoch(tab *browserTab) (stopGen, navGen uint64) {
	if tab == nil {
		return 0, 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return tab.stopGen, tab.navGen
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

// beginBrowserProvisionalReloadLocked records that a replacement load on a live
// view owns the tab's address until it commits or fails. The flag doubles as
// the sniffer guard: the outgoing document may still answer drains, so capture
// resumes only once the replacement settles.
func beginBrowserProvisionalReloadLocked(tab *browserTab, target string) {
	tab.snifferReloading = true
	tab.pendingReloadURL = strings.TrimSpace(target)
}

// clearBrowserProvisionalReloadLocked ends the replacement load's ownership of
// the tab's address. Only the replacement's commit, finish or failure, Stop, a
// history step that supersedes it, or a view replacement may clear it: an
// outgoing document's same-URL SPA route must never settle a reload it does
// not own.
func clearBrowserProvisionalReloadLocked(tab *browserTab) {
	tab.snifferReloading = false
	tab.pendingReloadURL = ""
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
	if tab.stopped && trimmedURL != "" && trimmedURL != tab.stoppedURL {
		resume := shouldAllowBrowserNavigation(trimmedURL) && !strings.EqualFold(trimmedURL, "about:blank")
		if strings.EqualFold(trimmedURL, "about:blank") {
			// Native Back/Forward to the blank entry bypasses OnWillNavigate.
			// A confirmed non-initial commit is a real history step away from
			// the displayed page; the empty document a fresh view commits
			// first has no page to leave and stays ignored.
			resume = strings.TrimSpace(tab.committedURL) != "" &&
				!strings.EqualFold(tab.committedURL, "about:blank")
		}
		if resume {
			beginBrowserUserNavigationLocked(tab)
		}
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
		st.showHistory = false
		st.historyClearConfirm = false
		st.uaPopoverOpen = false
		st.wakeBrowserSniffer()
	}
	st.syncDrawerSignals()
}

// syncDrawerSignals publishes the drawer/overlay flags the UI projects. It
// runs from handlers and tests on the window's own thread.
func (st *browserWindowState) syncDrawerSignals() {
	rt := st.mountedUI()
	if rt == nil {
		return
	}
	rt.setDrawerSignals(st.showBookmarks, st.showHistory, st.showSniffer, st.historyClearConfirm, st.uaPopoverOpen)
	rt.app.publishUI(changeBrowserPage)
}

// wakeBrowserSniffer wakes the app's active browser sniffer loop (if any) so
// window visibility transitions immediately park or re-arm polling.
func (a *app) wakeBrowserSniffer() {
	if a == nil {
		return
	}
	if v, ok := browserStates.Load(a); ok {
		v.(*browserWindowState).wakeBrowserSniffer()
	}
}

func (st *browserWindowState) setShowBookmarks(open bool) {
	st.showBookmarks = open
	if open {
		st.setShowSniffer(false)
		st.showHistory = false
		st.historyClearConfirm = false
		st.uaPopoverOpen = false
	}
	st.syncDrawerSignals()
}

func (st *browserWindowState) setShowHistory(open bool) {
	st.showHistory = open
	if open {
		st.setShowSniffer(false)
		st.showBookmarks = false
		st.uaPopoverOpen = false
	} else {
		st.historyClearConfirm = false
	}
	st.syncDrawerSignals()
}

// nextSnifferPollInterval picks an adaptive polling cadence: fast while the page is loading,
// recently navigated, audible without streams, or while the sniffer drawer is open; relaxed when
// steady and the drawer is closed; and 0 (parked) when the window is hidden/minimized, closed,
// has no live WebView, or sits on a blank/home page.
func (st *browserWindowState) nextSnifferPollInterval() time.Duration {
	if st == nil {
		return 0
	}
	drawerOpen := st.snifferDrawerOpen.Load()
	st.mu.Lock()
	closed := st.closed
	hostWin := st.hostWin
	tab := st.activeTabLocked()
	var (
		wv                *mygo.WebView
		viewGen           uint64
		pageURL           string
		loading, audible  bool
		recentlyNavigated bool
		hasStreams        bool
	)
	if tab != nil {
		wv = tab.webView
		viewGen = tab.viewGen
		pageURL = strings.TrimSpace(tab.url)
		loading = tab.loading
		audible = tab.audible
		recentlyNavigated = !tab.lastNavAt.IsZero() && time.Since(tab.lastNavAt) < browserSnifferBurstWindow
		hasStreams = tab.collector != nil && tab.collector.Count() > 0
	}
	st.mu.Unlock()
	if closed || hostWin == nil || tab == nil || viewGen == 0 || !browserWebViewAlive(wv) {
		return 0
	}
	if !browserHostWindowActive(hostWin) {
		return 0
	}
	if pageURL == "" || strings.EqualFold(pageURL, "about:blank") {
		return 0
	}
	if loading || drawerOpen || recentlyNavigated {
		return browserSnifferFastPollInterval
	}
	if audible && !hasStreams {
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
	uaGen       uint64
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
	st.browserRefreshNavButtonsWith(tab, wv, viewGen, browserWebViewAlive, browserNavStateOf)
}

// browserRefreshNavButtonsWith is browserRefreshNavButtons with the page hooks
// captured by the caller. The settling refresh runs from a timer, possibly after
// the window that scheduled it is gone; using the captured hooks keeps it from
// observing a later replacement of the package hooks mid-callback.
func (st *browserWindowState) browserRefreshNavButtonsWith(tab *browserTab, wv *mygo.WebView, viewGen uint64, alive func(*mygo.WebView) bool, navState func(*mygo.WebView) (bool, bool)) {
	if tab == nil || alive == nil || !alive(wv) {
		return
	}
	if navState == nil {
		return
	}
	var back, forward bool
	panicked := true
	func() {
		defer func() { panicked = recover() != nil }()
		back, forward = navState(wv)
	}()
	if panicked {
		// The native view was torn down between the liveness check and the page
		// read. Back/Forward state is cosmetic, so keep the last known flags
		// instead of taking the window down with the dead handle.
		return
	}
	st.mu.Lock()
	if st.viewCurrentLocked(tab, wv, viewGen) {
		tab.canGoBack = back
		tab.canGoForward = forward
	}
	st.mu.Unlock()
}

// browserScheduleNavRefresh refreshes a tab's Back/Forward flags now and again
// after the native history list settles. A same-document entry (a fragment
// navigation or a pushState) may reach the WebView's back/forward list after
// the event that announced it, so a single immediate read can leave the
// toolbar stale. The delayed read is guarded by the view generation and the
// navigation epoch so a newer navigation's refresh supersedes it.
func (a *app) browserScheduleNavRefresh(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	if tab == nil || wv == nil {
		return
	}
	// Capture the page hooks now: the delayed read runs after this turn and must
	// not race with a hook replacement (tests, shutdown) when it fires.
	alive, navState := browserWebViewAlive, browserNavStateOf
	st.browserRefreshNavButtonsWith(tab, wv, viewGen, alive, navState)
	st.mu.Lock()
	if !st.viewCurrentLocked(tab, wv, viewGen) {
		st.mu.Unlock()
		return
	}
	tab.stopHistoryTimerLocked()
	epoch := tab.stopGen
	var timer *time.Timer
	timer = time.AfterFunc(browserHistoryRefreshDelay, func() {
		a.dispatchUI(changeBrowserPage, func() {
			st.mu.Lock()
			if tab.historyTimer == timer {
				tab.historyTimer = nil
			}
			current := st.viewCurrentLocked(tab, wv, viewGen) && tab.stopGen == epoch
			st.mu.Unlock()
			if current {
				st.browserRefreshNavButtonsWith(tab, wv, viewGen, alive, navState)
			}
		})
	})
	tab.historyTimer = timer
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

// browserFindScript builds the page-side find call MyGo's FindInPage performs.
// Evaluating it through the page's context-aware EvalContext, rather than the
// context-free FindInPage, lets a stalled renderer's request be abandoned
// without leaving a goroutine blocked on it forever.
func browserFindScript(text string, opts mygo.FindOptions) string {
	quoted, _ := json.Marshal(text)
	return fmt.Sprintf("window.__mygo.find(%s, {\"matchCase\":%t,\"backward\":%t,\"next\":%t})",
		quoted, opts.MatchCase, opts.Backward, opts.FindNext)
}

// browserFindPageContext runs one page find whose wait is bounded by ctx. It is
// a variable so tests can drive the bounded find headlessly.
var browserFindPageContext = func(ctx context.Context, wv *mygo.WebView, text string, opts mygo.FindOptions) (mygo.FindResult, error) {
	if wv == nil {
		return browserFindInPage(nil, text, opts)
	}
	if wv.IsDestroyed() {
		return mygo.FindResult{}, nil
	}
	raw, err := wv.Page().EvalContext(ctx, browserFindScript(text, opts))
	if err != nil {
		return mygo.FindResult{}, err
	}
	if raw == nil {
		return mygo.FindResult{}, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return mygo.FindResult{}, err
	}
	var res mygo.FindResult
	if err := json.Unmarshal(encoded, &res); err != nil {
		return mygo.FindResult{}, err
	}
	return res, nil
}

// browserFindHooks captures the replaceable find hooks for one operation. A
// debounced search and its queued highlight cleanups run on background
// goroutines that may outlive the window that started them; reading a package
// hook there would race with a test or shutdown replacing it, so the hooks are
// taken once on the calling (UI) thread and every part of the operation — the
// evaluation, its deadline and the highlight cleanups — uses that snapshot.
type browserFindHooks struct {
	eval    func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error)
	stop    func(*mygo.WebView)
	legacy  func(*mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error)
	timeout time.Duration
}

func captureBrowserFindHooks() browserFindHooks {
	// Resolve the deadline once, here on the calling (UI) thread: a nonpositive
	// package timeout becomes the immutable fallback, and the worker never reads
	// the mutable global again.
	timeout := browserFindEvalTimeout
	if timeout <= 0 {
		timeout = browserFindFallbackTimeout
	}
	return browserFindHooks{
		eval:    browserFindPageContext,
		stop:    browserStopFindInPage,
		legacy:  browserFindInPage,
		timeout: timeout,
	}
}

func (h browserFindHooks) evaluate(ctx context.Context, wv *mygo.WebView, text string, opts mygo.FindOptions) (mygo.FindResult, error) {
	if h.eval != nil {
		return h.eval(ctx, wv, text, opts)
	}
	if h.legacy != nil {
		return h.legacy(wv, text, opts)
	}
	return mygo.FindResult{}, nil
}

// boundedTimeout is the deadline one find operation uses. The snapshot keeps
// the deadline the operation was scheduled with: a search or cleanup must not
// pick up a timeout a later test or settings change installed, and a snapshot
// without a positive deadline falls back to the immutable constant, never to
// the mutable package timeout.
func (h browserFindHooks) boundedTimeout() time.Duration {
	if h.timeout > 0 {
		return h.timeout
	}
	return browserFindFallbackTimeout
}

// browserFocusView returns keyboard focus to the live page.
var browserFocusView = func(wv *mygo.WebView) {
	if wv != nil && !wv.IsDestroyed() {
		wv.Focus()
	}
}

// browserGetViewUserAgent and browserSetViewUserAgent wrap MyGo's WebView UA
// accessors as replaceable hooks so headless unit tests can assert UA switching.
var browserGetViewUserAgent = func(wv *mygo.WebView) string {
	if wv == nil || wv.IsDestroyed() {
		return ""
	}
	return wv.Page().UserAgent()
}

var browserSetViewUserAgent = func(wv *mygo.WebView, ua string) {
	if wv == nil || wv.IsDestroyed() {
		return
	}
	wv.Page().SetUserAgent(ua)
}

// browserUserAgentOf reads the page's user agent, which its sniffed streams carry, without
// touching a view that is gone.
func browserUserAgentOf(wv *mygo.WebView) string {
	return browserGetViewUserAgent(wv)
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
		uaGen:     tab.uaGen,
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
		var timer *time.Timer
		var timerCh <-chan time.Time
		stopTimer := func() {
			if timer != nil {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			}
			timerCh = nil
		}
		defer stopTimer()
		rearmTimer := func() {
			stopTimer()
			d := st.nextSnifferPollInterval()
			if d <= 0 {
				return
			}
			if timer == nil {
				timer = time.NewTimer(d)
			} else {
				timer.Reset(d)
			}
			timerCh = timer.C
		}
		rearmTimer()
		var lastDrain time.Time
		for {
			select {
			case <-stop:
				return
			case <-appDone:
				return
			case <-wake:
				if st.nextSnifferPollInterval() <= 0 {
					stopTimer()
					continue
				}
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
				if st.nextSnifferPollInterval() > 0 && !st.manualDrainOwnsSlot() && browserHostWindowActive(st.hostWindow()) {
					lastDrain = time.Now()
					a.drainBrowserSniffer(st)
				}
				rearmTimer()
			case <-timerCh:
				timerCh = nil
				if st.nextSnifferPollInterval() > 0 && !st.manualDrainOwnsSlot() && browserHostWindowActive(st.hostWindow()) {
					lastDrain = time.Now()
					a.drainBrowserSniffer(st)
				}
				rearmTimer()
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
		a.dispatchUIQuiet(func() uiChange {
			if a.applyBrowserCancelledLoad(st, req.tab, req.webView, req.viewGen, epoch) {
				return changeBrowserPage
			}
			return 0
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

func (st *browserWindowState) recordBrowserDrainUA(req browserDrainRequest, ua string, windows bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.browserDrainCurrentLocked(req) {
		req.tab.userAgent = ua
		trimmed := strings.TrimSpace(ua)
		if windows && st.windowsDefaultUA == "" {
			st.windowsDefaultUA = trimmed
		}
		if st.defaultUA == "" && trimmed != "" {
			if eff, _ := st.effectiveTabUALocked(req.tab); eff == "" {
				st.defaultUA = trimmed
			}
		}
	}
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
			st.recordBrowserDrainUA(req, ua, runtime.GOOS == "windows")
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
	a.dispatchUI(changeBrowserPage|changeBrowserCollections, func() {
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
		!req.tab.snifferReloading && !req.tab.uaReloadPending && req.tab.uaGen == req.uaGen && req.tab.navGen == req.navGen && req.tab.snifferResetGen == req.resetGen &&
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
	if applied {
		st.publishBrowser(changeBrowserPage | changeBrowserCollections)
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
		st.setStatus(tr("嗅探失败：")+tr("系统操作失败"), true)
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
	var visitedURL string
	defer func() {
		st.mu.Unlock()
		if visitedURL != "" {
			a.recordBrowserHistoryVisit(st, visitedURL, "")
		}
	}()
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
	pageKey := browser.SnifferPageKey(page.Href)
	if page.Href != "" && res.liveURL != "" && pageKey != browser.SnifferPageKey(res.liveURL) {
		// A page-provided route can lag behind the native URL or be forged.
		return 0, true
	}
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
		if !sameRoute {
			visitedURL = res.liveURL
		}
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
	st.publishBrowser(changeBrowserCollections)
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
	st.publishBrowser(changeBrowserCollections)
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
	if tab := st.activeTabLocked(); tab != nil {
		st.mu.Unlock()
		return tab
	}
	tab := newBrowserTab()
	st.tabs = append(st.tabs, tab)
	st.activeTabID = tab.id
	st.mu.Unlock()
	st.publishBrowser(changeBrowserTabs | changeBrowserPage)
	return tab
}

// browserNewTab opens a start-page tab, or reports the tab limit without changing anything.
func (a *app) browserNewTab(st *browserWindowState) *browserTab {
	st.mu.Lock()
	if len(st.tabs) >= browser.MaxTabs {
		st.statusMsg = i18n.Tf(a.settings.language, "最多同时打开 %d 个标签页", browser.MaxTabs)
		st.statusErr = true
		st.mu.Unlock()
		st.publishBrowser(changeBrowserPage)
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
	var reloadTab *browserTab
	if changed {
		st.addressFocus = ""
		st.statusMsg, st.statusErr = "", false
		st.uaPopoverOpen = false
		if tab := st.activeTabLocked(); tab != nil && tab.uaReloadPending {
			reloadTab = tab
		}
	}
	if changed && st.findOpen {
		if prev != nil {
			prevWV = prev.webView
		}
		st.closeBrowserFindLocked()
	}
	st.mu.Unlock()
	if changed {
		if rt := st.mountedUI(); rt != nil {
			rt.ensureTabUI(st.activeTab())
			rt.setActiveTab(id)
			rt.setFindOpen(false)
		}
		st.cancelBrowserDrainFor(prev)
		if prevWV != nil {
			st.stopBrowserFind(prevWV)
		}
		if reloadTab != nil {
			a.browserReloadPage(st, reloadTab, false)
		}
		if hasLiveTarget {
			st.wakeBrowserSniffer()
		}
	}
	st.publishBrowser(changeBrowserTabs | changeBrowserPage)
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
		st.mu.Lock()
		st.addressFocus = tab.id
		st.mu.Unlock()
		// The toolbar remakes on the active tab, and its address field reads
		// st.addressFocus as it mounts: that is the focus request.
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
	closed.stopHistoryTitleTimerLocked()
	wv := closed.webView
	wasActive := st.activeTabLocked() == closed
	if wasActive || st.addressFocus == closed.id {
		st.addressFocus = ""
	}
	wake := false
	var reloadTab *browserTab
	st.pruneBrowserFindViewLocked(wv)
	closed.webView = nil
	closed.snifferBridge = nil
	closed.viewGen++
	closed.navGen++
	closed.stopGen++
	st.tabs = append(st.tabs[:idx:idx], st.tabs[idx+1:]...)
	if wasActive {
		st.statusMsg, st.statusErr = "", false
		st.uaPopoverOpen = false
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
		if active != nil && active.uaReloadPending {
			reloadTab = active
		}
	}
	st.mu.Unlock()
	if wasActive {
		if rt := st.mountedUI(); rt != nil {
			rt.setFindOpen(false)
		}
	}
	st.cancelBrowserDrainFor(closed)
	if wv != nil && !wv.IsDestroyed() {
		wv.Destroy()
	}
	if reloadTab != nil {
		a.browserReloadPage(st, reloadTab, false)
	}
	if wake {
		st.wakeBrowserSniffer()
	}
	st.publishBrowser(changeBrowserTabs | changeBrowserPage | changeBrowserCollections)
}

// Navigation.

// browserSubmitAddress navigates the active tab to what its address bar holds.
func (a *app) browserSubmitAddress(st *browserWindowState, tab *browserTab) {
	if tab == nil {
		return
	}
	a.browserNavigate(st, tab, tab.addressInput)
}

// browserAddressErrorText localizes an address-bar validation error. The
// backend's messages are zh-Hans dictionary keys; formatted ones (a rejected
// scheme, a non-http scheme) carry an argument, which is re-rendered through
// its translated format instead of being looked up as one literal key that no
// dictionary could match. Unknown messages keep their text.
func browserAddressErrorText(language string, err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch msg {
	case "请输入网页地址或搜索内容", "不支持本地文件地址", "网页地址不能为空",
		"网页地址不能包含反斜杠", "不支持 javascript: 网页地址", "不支持 data: 网页地址",
		"不支持 file: 本地文件地址", "网页地址无效：格式错误", "网页地址缺少主机名",
		"网页地址端口无效":
		return i18n.T(language, msg)
	}
	if rest, ok := strings.CutPrefix(msg, "不支持直接打开 "); ok {
		if scheme, ok := strings.CutSuffix(rest, ": 协议的地址"); ok {
			return i18n.Tf(language, "不支持直接打开 %s: 协议的地址", scheme)
		}
	}
	if rest, ok := strings.CutPrefix(msg, "不支持 "); ok {
		if scheme, ok := strings.CutSuffix(rest, ": 网页地址"); ok {
			return i18n.Tf(language, "不支持 %s: 网页地址", scheme)
		}
	}
	const httpPrefix = "仅支持 http/https 网页地址："
	if rest, ok := strings.CutPrefix(msg, httpPrefix); ok {
		if scheme, qerr := strconv.Unquote(rest); qerr == nil {
			return i18n.Tf(language, "仅支持 http/https 网页地址：%q", scheme)
		}
		return i18n.T(language, httpPrefix) + rest
	}
	return i18n.T(language, msg)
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
		st.setTabStatus(tab, browserAddressErrorText(a.settings.language, err))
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
		st.setTabStatus(tab, browserAddressErrorText(a.settings.language, err))
		return
	}
	hosted := st.hostWindow() != nil
	st.mu.Lock()
	// The fragment check describes the document the live view still shows. tab.url already holds
	// the requested address, which a cross-document load has not committed yet.
	prevURL := tab.committedURL
	wv := tab.webView
	viewGen := tab.viewGen
	hasLiveView := browserWebViewAlive(wv)
	fragmentNav := hasLiveView && isSameDocumentFragmentNav(prevURL, normalized)
	st.updateBrowserPageURLLocked(tab, normalized)
	tab.addressInput = normalized
	tab.attachErr = ""
	tab.navStatus = ""
	// A same-document fragment navigation emits no commit or finish callbacks,
	// so nothing would ever clear a loading state it set: the page keeps
	// showing while only its fragment changes.
	tab.loading = hosted && !fragmentNav
	// Only clear a provisional reload guard immediately when no live outgoing document can be
	// drained (headless or creating a fresh view) or when the load is a same-document fragment
	// navigation that never emits commit/finish callbacks. Cross-document loads on an existing
	// live view keep the guard until commit/finish so periodic drains cannot evaluate the outgoing
	// document under the new navGen and refill the collector before the new document commits.
	if !hosted || !hasLiveView || fragmentNav {
		clearBrowserProvisionalReloadLocked(tab)
	} else {
		// Any cross-document or full reload on an existing live view replaces the
		// outgoing document; arm the guard until commit/finish so periodic drains
		// cannot evaluate the outgoing document under the new navGen even when
		// starting from an idle committed page. The requested address owns the
		// tab meanwhile: an outgoing SPA route, even on the same URL, cannot
		// replace it.
		beginBrowserProvisionalReloadLocked(tab, normalized)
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
	st.publishBrowser(changeBrowserTabs | changeBrowserPage | changeBrowserCollections)
	st.cancelBrowserDrainFor(tab)
	if hasLiveView {
		st.stopBrowserFind(wv)
		a.browserLoadWebView(st, tab, wv, normalized)
		if fragmentNav {
			// The same-document history entry commits with the load, but no
			// navigation callback follows it: refresh Back/Forward here. The
			// native list may only pick the entry up after the current turn,
			// so the refresh is repeated as the history settles.
			a.browserScheduleNavRefresh(st, tab, wv, viewGen)
		}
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
	// A queued open belongs to the tab the user was looking at when they
	// clicked. A tab they have since left must not take over the page they are
	// now reading (the link would reuse that tab at the limit), and a script
	// that opened a window on its own is denied before it gets here.
	if sourceTab != nil && st.activeTabLocked() != sourceTab {
		st.mu.Unlock()
		return
	}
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
	} else if tab.stopped {
		st.mu.Unlock()
		return
	}
	// The replacement load owns the tab's address until it commits or fails. The
	// outgoing document can still route itself (pushState) while it is being
	// replaced, even when the reload targets the same URL, so any URL it reports
	// now belongs to the page being left and must not undo the load.
	if tab.pendingReloadURL != "" {
		st.mu.Unlock()
		return
	}
	// A cross-document load is in flight: tab.url already names the requested document, but the
	// WebView still shows the committed one. Any URL the live page reports now belongs to that
	// outgoing document (its own URL, a fragment on it, or a route it moved itself to), so it must
	// neither replace the pending address nor settle the reload guard the incoming load owns: only
	// that load's commit or finish may do so. A route change while tab.url and the committed URL
	// already agree is the page moving itself, handled below.
	if tab.loading && stripBrowserFragment(tab.url) != stripBrowserFragment(tab.committedURL) {
		st.mu.Unlock()
		return
	}
	if tab.url == liveURL {
		st.mu.Unlock()
		return
	}
	prevURL := tab.url
	st.updateBrowserPageURLLocked(tab, liveURL)
	// A page that moved itself will not commit a new document, so the live
	// view's report is the committed document. It also settles a reload guard
	// that no replacement load owns: a reload that armed pendingReloadURL
	// returned above, so this never clears the guard such a load owns.
	tab.committedURL = liveURL
	tab.snifferReloading = false
	st.mu.Unlock()
	if browser.SnifferPageKey(prevURL) != browser.SnifferPageKey(liveURL) {
		a.recordBrowserHistoryVisit(st, liveURL, "")
	}
	a.browserScheduleNavRefresh(st, tab, wv, viewGen)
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
	effectiveUA, effectivePreset := st.effectiveTabUALocked(tab)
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
	// Always pass UserAgentSuffix: "" because MyGo's SetUserAgent appends
	// UserAgentSuffix to non-empty custom UAs on all platforms, which would
	// otherwise corrupt Chrome / iPhone / Android / Custom UAs. The macOS
	// desktop Safari token for the Default preset is applied cleanly right
	// after NewWebView below.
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
			UserAgent:        effectiveUA,
			UserAgentSuffix:  "",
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
		tab.userAgent = effectiveUA
	}
	st.mu.Unlock()
	if suffix := browserDesktopUASuffix(); effectivePreset == browser.UAPresetDefault && suffix != "" {
		ua := st.applyNativeBrowserUA("", suffix,
			func(ua string) { browserSetViewUserAgent(wv, ua) },
			func() string { return browserUserAgentOf(wv) })
		st.mu.Lock()
		if st.viewCurrentLocked(tab, wv, gen) {
			tab.userAgent = ua
		}
		st.mu.Unlock()
	} else if effectivePreset == browser.UAPresetDefault {
		st.cacheDefaultUA(tab, wv, gen)
	}
	a.bindBrowserWebView(st, tab, wv, gen)
	if runtime.GOOS == "windows" {
		// NewWebView returns before WebView2 creates the environment and
		// controller. Their failure may only appear in MyGo's native log.
		st.mu.Lock()
		tab.initTimer = time.AfterFunc(browserWebViewInitTimeout, func() {
			a.dispatchUI(changeBrowserPage|changeBrowserCollections, func() {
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

func (tab *browserTab) stopHistoryTitleTimerLocked() {
	if tab.historyTitleTimer != nil {
		tab.historyTitleTimer.Stop()
		tab.historyTitleTimer = nil
	}
	tab.historyTitleGen++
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
	st.pruneBrowserFindViewLocked(tab.webView)
	tab.webView = nil
	// The WebView that carried this bridge is gone, so its capability secret must go with it:
	// a later view builds a fresh one (BUG-117).
	tab.snifferBridge = nil
	tab.viewGen++
	tab.committedURL = ""
	tab.loading = false
	clearBrowserProvisionalReloadLocked(tab)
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

var browserViewIsLive = func(wv *mygo.WebView) bool {
	return wv != nil && !wv.IsDestroyed()
}

var browserReloadView = func(wv *mygo.WebView, ignoreCache bool) {
	if ignoreCache {
		wv.Page().ReloadIgnoringCache()
	} else {
		wv.Page().Reload()
	}
}

func (a *app) browserLoadWebView(st *browserWindowState, tab *browserTab, wv *mygo.WebView, target string) {
	if err := browserLoadPageURL(wv, target); err != nil {
		st.mu.Lock()
		tab.loading = false
		clearBrowserProvisionalReloadLocked(tab)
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
	st.pruneBrowserFindViewLocked(tab.webView)
	tab.webView = wv
	tab.uaReloadPending = false
	tab.viewGen++
	gen := tab.viewGen
	tab.loading = true
	tab.attachErr = ""
	// The new view starts empty: no document is committed in it until its first load lands.
	tab.committedURL = ""
	tab.snifferAckID = ""
	tab.snifferResetPending = false
	clearBrowserProvisionalReloadLocked(tab)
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

// browserWindowOpenTarget returns the URL a window.open() request may open in
// a browser tab, or "" when it is refused. A window a script opened on its own
// (a timer, page load, an ad) is popup-blocked: it may neither steal the tab
// the user is reading nor overwrite it at the tab limit. Only a gesture of the
// user opens one.
func browserWindowOpenTarget(req mygo.WindowOpenRequest) string {
	if !req.UserInitiated {
		return ""
	}
	targetURL := strings.TrimSpace(req.URL)
	if !shouldAllowBrowserNavigation(targetURL) || strings.EqualFold(targetURL, "about:blank") {
		return ""
	}
	return targetURL
}

// browserRunQueuedWindowOpen applies a window.open() that was queued behind the
// page's event callback. The source tab, its view and both the navigation and
// stop epochs captured when the page asked must all still describe the page the
// user is reading: a popup that outlived its document may neither open a new tab
// nor, at the tab limit, replace the newer page in the source tab.
func (a *app) browserRunQueuedWindowOpen(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, epoch, navGen uint64, targetURL string) {
	if st == nil || tab == nil {
		return
	}
	st.mu.Lock()
	current := st.callbackCurrentLocked(tab, wv, viewGen, epoch) && tab.navGen == navGen && st.activeTabLocked() == tab
	st.mu.Unlock()
	if !current {
		return
	}
	a.browserOpenLinkInTab(st, tab, targetURL)
}

// bindBrowserWebView wires page events back into the tab. Navigation and title updates come from
// the page; a render-process crash auto-reloads the page (APTV Ch. 9.4.3). Every handler captures
// the view, its generation and the navigation epoch when the event fires, so an event queued by
// a view Home destroyed, by a replacement view, or by the page as it was before Stop, a reload or
// a newer navigation is ignored instead of overwriting the current page.
func (a *app) bindBrowserWebView(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	page := wv.Page()
	page.SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		targetURL := browserWindowOpenTarget(req)
		if targetURL == "" {
			return nil
		}
		// The source document's navigation and stop epochs are taken when the
		// page asks, before the open is queued: a popup must not outlive the
		// document that requested it, including a commit that only grew the
		// navigation generation.
		epoch, navGen := st.browserWindowOpenEpoch(tab)
		a.dispatchUI(changeBrowserTabs|changeBrowserPage, func() {
			a.browserRunQueuedWindowOpen(st, tab, wv, viewGen, epoch, navGen, targetURL)
		})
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
		a.dispatchUI(changeBrowserPage, func() {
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
		a.dispatchUI(changeBrowserPage, func() {
			if runtime.GOOS == "windows" {
				st.captureWindowsDefaultUA(tab, wv, viewGen)
			}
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
		a.dispatchUI(changeBrowserPage, func() {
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
		a.dispatchUI(changeBrowserPage, func() {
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
		a.dispatchUI(changeBrowserTabs|changeBrowserPage, func() {
			st.mu.Lock()
			current := st.callbackCurrentLocked(tab, wv, viewGen, epoch)
			st.mu.Unlock()
			if current {
				a.browserSyncLivePageURL(st, tab, wv, viewGen)
				a.applyBrowserTitle(st, tab, wv, viewGen, epoch, title)
			}
		})
	})
	page.OnRenderProcessGone(func(reason string) {
		a.dispatchUI(changeBrowserTabs|changeBrowserPage|changeBrowserCollections, func() {
			a.browserRecoverWebView(st, tab, wv, viewGen, reason)
		})
	})
}

func (a *app) browserDidNavigate(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64, rawURL string) {
	blank := strings.EqualFold(strings.TrimSpace(rawURL), "about:blank")
	epoch, current := st.browserNavigationEpoch(tab, wv, viewGen, rawURL)
	if !current {
		return
	}
	a.dispatchUI(changeBrowserTabs|changeBrowserPage|changeBrowserCollections, func() {
		if blank {
			if !a.applyBrowserBlankNavigation(st, tab, wv, viewGen, epoch) {
				return
			}
		} else if !a.applyBrowserNavigation(st, tab, wv, viewGen, epoch, rawURL) {
			return
		}
		st.browserRefreshNavButtons(tab, wv, viewGen)
		st.wakeBrowserSniffer()
	})
}

// applyBrowserBlankNavigation records an explicit about:blank commit on a tab
// that already showed a real page. A page can navigate itself to the blank
// document to clear what it displayed; the address bar and the committed URL
// must follow it, and the streams sniffed from the document it left belong to
// a page the user no longer sees. The empty document a freshly created WebView
// commits first is not such a navigation: committedURL is empty there, so the
// requested address stays in the bar and nothing is retired.
func (a *app) applyBrowserBlankNavigation(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, stopGen uint64) bool {
	if tab == nil {
		return false
	}
	st.mu.Lock()
	if !st.callbackCurrentLocked(tab, wv, viewGen, stopGen) {
		st.mu.Unlock()
		return false
	}
	if strings.TrimSpace(tab.committedURL) == "" || strings.EqualFold(tab.committedURL, "about:blank") {
		st.mu.Unlock()
		return false
	}
	if tab.stopped {
		// A native history step to the blank entry bypasses OnWillNavigate.
		// The non-initial check above proves a displayed page is being left,
		// so the commit resumes the stopped tab while a fresh view's first
		// blank commit stays ignored.
		beginBrowserUserNavigationLocked(tab)
	}
	tab.stopWebViewInitTimerLocked()
	if st.findOpen && st.activeTabLocked() == tab {
		st.clearBrowserFindLocked()
	}
	browserClearCollectedStreamsLocked(tab)
	tab.snifferAckID = ""
	tab.snifferResetPending = false
	tab.snifferPage = browser.SnifferPage{}
	st.updateBrowserPageURLLocked(tab, "about:blank")
	tab.committedURL = "about:blank"
	tab.navGen++
	// The blank document has no resources to fetch; no finish callback has to
	// clear a spinner for it.
	tab.loading = false
	clearBrowserProvisionalReloadLocked(tab)
	tab.lastNavAt = time.Now()
	tab.attachErr = ""
	tab.navStatus = ""
	st.mu.Unlock()
	st.cancelBrowserDrainFor(tab)
	return true
}

func (a *app) browserDidFailLoad(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64, e *mygo.LoadError) {
	if e == nil {
		return
	}
	loadError := *e
	epoch := st.browserCallbackEpoch(tab)
	a.dispatchUI(changeBrowserPage, func() {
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
	st.pruneBrowserFindViewLocked(tab.webView)
	tab.webView = nil
	tab.snifferBridge = nil
	tab.viewGen++
	tab.committedURL = ""
	tab.snifferAckID = ""
	tab.snifferResetPending = false
	clearBrowserProvisionalReloadLocked(tab)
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
	prevCommitted := tab.committedURL
	recordedURL := ""
	recordedTitle := ""
	if trimmed := strings.TrimSpace(rawURL); trimmed != "" {
		st.updateBrowserPageURLLocked(tab, trimmed)
		// A commit replaces the document the view shows, so the committed URL follows it.
		tab.committedURL = tab.url
		if shouldAllowBrowserNavigation(trimmed) && !strings.EqualFold(trimmed, "about:blank") {
			recordedURL = trimmed
			if browser.SnifferPageKey(prevCommitted) == browser.SnifferPageKey(trimmed) {
				recordedTitle = tab.title
			}
		}
	}
	tab.navGen++
	tab.loading = true
	// The replacement navigation committed: it now owns the tab and an
	// outgoing document's route can no longer claim the address.
	clearBrowserProvisionalReloadLocked(tab)
	tab.lastNavAt = time.Now()
	tab.attachErr = ""
	tab.navStatus = ""
	st.mu.Unlock()
	if recordedURL != "" {
		a.recordBrowserHistoryVisit(st, recordedURL, recordedTitle)
	}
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
	// The load finished or failed: either way it is no longer provisional.
	clearBrowserProvisionalReloadLocked(tab)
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
	if !st.callbackCurrentLocked(tab, wv, viewGen, stopGen) {
		st.mu.Unlock()
		return false
	}
	tab.title = title
	committed := tab.committedURL
	paused := st.historyPaused
	st.mu.Unlock()
	if !paused && committed != "" && strings.TrimSpace(title) != "" {
		a.scheduleBrowserHistoryTitleUpdate(st, tab, committed, title)
	}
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
	tab.stopHistoryTitleTimerLocked()
	wv := tab.webView
	st.pruneBrowserFindViewLocked(wv)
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
	clearBrowserProvisionalReloadLocked(tab)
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
	tab.uaReloadPending = false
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
	st.publishBrowser(changeBrowserTabs | changeBrowserPage | changeBrowserCollections)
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
		clearBrowserProvisionalReloadLocked(tab)
		st.mu.Unlock()
		return
	}
	st.mu.Lock()
	if st.viewCurrentLocked(tab, wv, viewGen) {
		tab.stopHistoryTimerLocked()
		epoch := tab.stopGen
		var timer *time.Timer
		timer = time.AfterFunc(browserHistoryRefreshDelay, func() {
			a.dispatchUI(changeBrowserPage, func() {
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
	// The history step superseded any provisional reload: a settled page means
	// no replacement navigation owns the address anymore.
	clearBrowserProvisionalReloadLocked(tab)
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
	live := browserViewIsLive(wv)
	initialNavigation := tab.committedURL == "" && pageURL != ""
	if live || pageURL != "" {
		st.prepareBrowserReloadLocked(tab, live)
	}
	st.mu.Unlock()
	st.publishBrowser(changeBrowserPage)
	if live {
		st.cancelBrowserDrainFor(tab)
		st.stopBrowserFind(wv)
		if initialNavigation {
			// Reload can still target the initial blank page while WebView2
			// is starting up. Queue the requested navigation again.
			a.browserLoadWebView(st, tab, wv, pageURL)
		} else {
			browserReloadView(wv, ignoreCache)
		}
		return
	}
	if pageURL != "" {
		a.browserLoadURL(st, tab, pageURL)
	}
}

func (st *browserWindowState) prepareBrowserReloadLocked(tab *browserTab, live bool) {
	tab.uaReloadPending = false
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
	// The reloaded address owns the tab meanwhile, so an outgoing SPA route
	// cannot replace it, even when the reload targets the same URL.
	beginBrowserProvisionalReloadLocked(tab, tab.url)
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
	clearBrowserProvisionalReloadLocked(tab)
	tab.stopped = true
	tab.stoppedURL = tab.url
	tab.navGen++
	tab.stopGen++
	wv := tab.webView
	starting := tab.initTimer != nil
	if starting {
		tab.stopWebViewInitTimerLocked()
		st.pruneBrowserFindViewLocked(tab.webView)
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
	st.publishBrowser(changeBrowserPage)
}

// browserToggleMute mutes or unmutes the tab's page. The state lives on the tab, so a page that
// Home, a crash or a new navigation replaces starts muted too.
func (a *app) browserToggleMute(st *browserWindowState, tab *browserTab) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	muted := !tab.muted
	st.mu.Unlock()
	a.browserSetTabMuted(st, tab, muted)
}

// browserSetTabMuted sets a tab's persistent mute state and applies it to its live page.
func (a *app) browserSetTabMuted(st *browserWindowState, tab *browserTab, muted bool) {
	if tab == nil {
		return
	}
	st.mu.Lock()
	tab.muted = muted
	// Any explicit set supersedes the handoff's automatic mute: recording it
	// keeps a later playback rollback from reverting the user's own choice,
	// and clears the shared mute ownership the pending handoffs would undo.
	tab.muteGen++
	tab.handoffMuteOwned = false
	tab.handoffMutePending = nil
	wv := tab.webView
	st.mu.Unlock()
	browserSetViewMuted(wv, muted)
	st.publishBrowser(changeBrowserPage)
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
	st.publishBrowser(changeBrowserPage)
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
	wasOpen := st.findOpen
	restore := !wasOpen && strings.TrimSpace(st.findQuery) != ""
	st.findOpen = true
	st.findFocusPending = !wasOpen
	bw := st.hostWin
	st.mu.Unlock()
	if rt := st.mountedUI(); rt != nil {
		rt.setFindOpen(true)
		if wasOpen {
			rt.focusFindInput()
		}
	}
	st.publishBrowser(changeBrowserPage)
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
	// A search whose sequence this replaces is obsolete: abort its wait so a
	// stalled page cannot keep evaluating behind the new query.
	if st.findCancel != nil {
		st.findCancel()
		st.findCancel = nil
	}
	st.findWaitView = nil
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
	// The window still believed this view carried search highlights when the
	// user closed the bar. A view that was attached or restored with the bar
	// already open has no recorded search epoch, and the zero-epoch rule would
	// drop its cleanup as a no-op; record the search this close supersedes so
	// Escape always clears the page it was shown on.
	hadFindState := st.findSearched || st.findMatches != 0 || st.findActive != 0
	st.closeBrowserFindLocked()
	tab := st.activeTabLocked()
	var wv *mygo.WebView
	if tab != nil {
		wv = tab.webView
		if wv != nil && hadFindState && st.findViewEpoch[wv] == 0 {
			if st.findViewEpoch == nil {
				st.findViewEpoch = make(map[*mygo.WebView]uint64)
			}
			st.findViewSeq++
			st.findViewEpoch[wv] = st.findViewSeq
		}
	}
	st.mu.Unlock()
	if rt := st.mountedUI(); rt != nil {
		rt.setFindOpen(false)
	}
	st.publishBrowser(changeBrowserPage)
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
	hooks := captureBrowserFindHooks()
	if wv == nil {
		if hooks.stop != nil {
			hooks.stop(nil)
		}
		return
	}
	st.mu.Lock()
	if st.findStops == nil {
		st.findStops = make(map[*mygo.WebView]uint64)
	}
	// A view the window retired (Home freed it, a replacement replaced it, the
	// tab closed) has no page left to clean up, and queueing it would reinsert
	// it into the bookkeeping after its prune.
	if !st.viewMemberLocked(wv) {
		st.mu.Unlock()
		return
	}
	// The epoch records which search owned the view when the cleanup was
	// requested. A runner drops the cleanup if a newer search has taken the
	// view since: see runBrowserFindStop. A view no search ever evaluated on
	// has no highlights to clear, so queueing it would only let a stalled
	// renderer defer the view's first search: skip it entirely.
	epoch := st.findViewEpoch[wv]
	if epoch == 0 {
		st.mu.Unlock()
		return
	}
	st.findStops[wv] = epoch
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
		st.flushBrowserFindStopsWith(hooks)
	}()
}

// takeBrowserFindStopsLocked removes the queued highlight cleanups from the
// window and returns them, keyed by view with the search epoch each was queued
// under; st.mu must be held.
func (st *browserWindowState) takeBrowserFindStopsLocked() map[*mygo.WebView]uint64 {
	stops := st.findStops
	st.findStops = nil
	return stops
}

// runBrowserFindStop clears one view's find highlights unless a newer search
// has taken that view since the cleanup was queued (the recorded epoch and the
// view's current one then differ): an older cleanup must never wipe the newer
// search's highlight or match state. A cleanup for a retired view, or one that
// was queued before any search evaluated on it (epoch zero), has nothing to
// clear and is dropped instead of re-registering the dead view. A cleanup that
// already started keeps its completion registered, so the view's next search
// waits for it and submits its own highlights only after the old ones were
// cleared.
func (st *browserWindowState) runBrowserFindStop(hooks browserFindHooks, wv *mygo.WebView, epoch uint64) {
	if wv == nil || hooks.stop == nil {
		return
	}
	st.mu.Lock()
	if epoch == 0 || !st.viewMemberLocked(wv) || st.findViewEpoch[wv] != epoch {
		st.mu.Unlock()
		return
	}
	done := st.startBrowserFindViewStopLocked(hooks, wv)
	st.mu.Unlock()
	if done == nil {
		return
	}
	st.awaitBrowserFindCleanup(hooks, done)
}

// startBrowserFindViewStopLocked starts one highlight cleanup for wv, or
// returns the one already running, and registers its completion on the view.
// A search that is about to highlight the view can then wait for that exact
// cleanup, bounded or deferred, instead of racing it. st.mu must be held.
func (st *browserWindowState) startBrowserFindViewStopLocked(hooks browserFindHooks, wv *mygo.WebView) chan struct{} {
	if wv == nil || hooks.stop == nil {
		return nil
	}
	if done := st.findStopInFlight[wv]; done != nil {
		return done
	}
	if st.findStopInFlight == nil {
		st.findStopInFlight = make(map[*mygo.WebView]chan struct{})
	}
	done := make(chan struct{})
	st.findStopInFlight[wv] = done
	go func() {
		hooks.stop(wv)
		st.mu.Lock()
		if st.findStopInFlight[wv] == done {
			delete(st.findStopInFlight, wv)
		}
		st.mu.Unlock()
		close(done)
	}()
	return done
}

// awaitBrowserFindCleanup waits for one view's highlight cleanup, bounded like
// every find operation, and reports whether the cleanup actually completed. A
// false result means the cleanup is still running (a stalled renderer): the
// search must then defer until the cleanup completes, because a cleanup that
// lands after the new highlights would erase them.
func (st *browserWindowState) awaitBrowserFindCleanup(hooks browserFindHooks, done <-chan struct{}) bool {
	if done == nil {
		return true
	}
	timer := time.NewTimer(hooks.boundedTimeout())
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// pruneBrowserFindViewLocked forgets a replaced or closed view's find
// bookkeeping, so a long browsing session does not retain dead pages. A stale
// cleanup recorded an epoch of at least 1 (only a search evaluation assigns
// one), so dropping the entry makes every later runner treat it as stale.
// A search still waiting on this view is cancelled here: the page it was
// waiting for no longer exists, and an invalidated view must never leave a
// worker parked on its cleanup. st.mu must be held.
func (st *browserWindowState) pruneBrowserFindViewLocked(wv *mygo.WebView) {
	if wv == nil {
		return
	}
	delete(st.findStops, wv)
	delete(st.findViewEpoch, wv)
	delete(st.findStopInFlight, wv)
	if st.findWaitView == wv && st.findCancel != nil {
		st.findCancel()
		st.findCancel = nil
		st.findWaitView = nil
	}
}

func (st *browserWindowState) flushBrowserFindStopsWith(hooks browserFindHooks) {
	st.mu.Lock()
	stops := st.takeBrowserFindStopsLocked()
	st.mu.Unlock()
	for wv, epoch := range stops {
		st.runBrowserFindStop(hooks, wv, epoch)
	}
}

func (a *app) browserRunFind(st *browserWindowState, opts mygo.FindOptions) {
	a.browserScheduleFind(st, opts, 0)
}

// browserScheduleFind coalesces typing bursts and serializes native searches.
// The sequence guards the start and completion so only the latest query applies.
func (a *app) browserScheduleFind(st *browserWindowState, opts mygo.FindOptions, delay time.Duration) {
	// The debounce timer and the evaluation goroutine outlive this call; capture
	// the replaceable find hooks now so they never read a package hook mid-work.
	hooks := captureBrowserFindHooks()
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
		if st.findSeq == seq {
			// The evaluation that owned findCancel completed; a later view
			// invalidation has nothing left to cancel for it.
			st.findCancel = nil
			st.findWaitView = nil
		}
		if err != nil {
			res = mygo.FindResult{}
		}
		st.findActive = res.Active
		st.findMatches = res.Matches
		st.findSearched = true
	}

	evaluate := func() {
		// A worker whose query was superseded while it waited for the debounce
		// must not touch any view: the same sequence check runs again right
		// before the search is submitted to it.
		st.mu.Lock()
		if !currentLocked() {
			st.mu.Unlock()
			return
		}
		st.mu.Unlock()
		st.findEvalMu.Lock()
		// Revalidate now that the evaluation slot is held: the view may have
		// been retired (Home freed it, a replacement replaced it, the tab was
		// closed) while this worker waited behind another evaluation. Such a
		// worker must neither reinsert the dead view into the bookkeeping nor
		// search a page that is gone.
		st.mu.Lock()
		if !currentLocked() {
			st.mu.Unlock()
			st.findEvalMu.Unlock()
			return
		}
		// Take the queued highlight cleanups. This search's own view is cleared
		// before its new highlights; other views' cleanups are independent of
		// this search and run off its critical path, so they can never consume
		// the search's deadline.
		//
		// Taking the view's epoch in the same critical section closes the race
		// with a cleanup that has not started yet: runBrowserFindStop checks the
		// epoch before it registers, so a cleanup the search supersedes can
		// never begin after this point, while one that already registered is
		// awaited below rather than landing on the new highlights.
		pending := st.takeBrowserFindStopsLocked()
		if st.findViewEpoch == nil {
			st.findViewEpoch = make(map[*mygo.WebView]uint64)
		}
		st.findViewSeq++
		st.findViewEpoch[wv] = st.findViewSeq
		// A cleanup queued under epoch zero has nothing to clear: only a queue
		// entry recorded by a real evaluation may start one on this search's
		// critical path.
		queuedEpoch, queued := pending[wv]
		delete(pending, wv)
		own := queued && queuedEpoch != 0
		var stopDone chan struct{}
		if own || st.findStopInFlight[wv] != nil {
			// The search's own cleanup goes through the same per-view
			// mechanism as any other: if it outlives the bounded wait, this
			// search can defer on its completion instead of racing it.
			stopDone = st.startBrowserFindViewStopLocked(hooks, wv)
		}
		st.mu.Unlock()
		if len(pending) > 0 {
			go func(stops map[*mygo.WebView]uint64) {
				for other, epoch := range stops {
					st.runBrowserFindStop(hooks, other, epoch)
				}
			}(pending)
		}
		if !st.awaitBrowserFindCleanup(hooks, stopDone) {
			// The cleanup outlived the bound (a stalled renderer). Defer this
			// search instead of highlighting under it: when the cleanup finally
			// lands it would erase the new highlights. The wait runs without
			// findEvalMu so other tabs keep searching, and the next query, a
			// closed bar or a tab switch cancels it through findCancel.
			st.findEvalMu.Unlock()
			waitCtx, waitCancel := context.WithCancel(context.Background())
			st.mu.Lock()
			if !currentLocked() {
				st.mu.Unlock()
				waitCancel()
				return
			}
			st.findCancel = waitCancel
			st.findWaitView = wv
			st.mu.Unlock()
			select {
			case <-stopDone:
			case <-waitCtx.Done():
				waitCancel()
				return
			}
			waitCancel()
			st.mu.Lock()
			if st.findSeq == seq {
				st.findCancel = nil
				st.findWaitView = nil
			}
			current := currentLocked()
			st.mu.Unlock()
			if !current {
				return
			}
			st.findEvalMu.Lock()
		}
		st.mu.Lock()
		current := currentLocked()
		st.mu.Unlock()
		if !current {
			st.findEvalMu.Unlock()
			return
		}
		// The search is bounded and cancellable: a stopped page (an unresponsive
		// script, a hung renderer) must never hold the browser-wide find mutex
		// and block Find in every other tab. A new query, closing the bar or a
		// tab switch cancels this context through findCancel. The deadline uses
		// the timeout captured when the search was scheduled, and starts only
		// once the active view is prepared.
		ctx, cancel := context.WithTimeout(context.Background(), hooks.boundedTimeout())
		defer cancel()
		st.mu.Lock()
		current = currentLocked()
		if current {
			st.findCancel = cancel
			st.findWaitView = wv
		}
		st.mu.Unlock()
		if !current {
			st.findEvalMu.Unlock()
			return
		}
		res, err := hooks.evaluate(ctx, wv, query, opts)
		st.findEvalMu.Unlock()
		a.dispatchUI(changeBrowserPage, func() { apply(res, err) })
	}
	if wv != nil && delay > 0 {
		st.findTimer = time.AfterFunc(delay, evaluate)
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()
	if wv == nil {
		res, err := hooks.legacy(nil, query, opts)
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
		// No store to read from: the list the state already holds is all there
		// is of it, so keep it (and its lookup set) instead of dropping it from
		// under the view.
		urlSet := make(map[string]struct{}, len(st.bookmarks))
		for _, bm := range st.bookmarks {
			if !bm.IsRemoved && bm.URL != "" {
				urlSet[bm.URL] = struct{}{}
			}
		}
		st.bookmarkURLSet = urlSet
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
		a.dispatchUI(changeBrowserCollections, func() {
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
		st.bookmarkErr = tr("读取书签失败：") + tr("本地存储不可用")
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
	st.publishBrowser(changeBrowserCollections)
	a.runBrowserBookmarkMutation(st, "删除书签失败：", "书签已删除", func(db *store.Store) error {
		return db.RemoveBrowserBookmark(id)
	})
}

func (a *app) runBrowserBookmarkMutation(st *browserWindowState, failure, success string, mutate func(*store.Store) error) {
	if a.isShuttingDown() {
		return
	}
	tr := i18n.Translator(a.settings.language)
	if a.storeRestorePending.Load() {
		st.setStatus(tr(failure)+tr("正在导入..."), true)
		return
	}
	db := a.store
	if db == nil {
		st.setStatus(tr("本地存储不可用"), true)
		return
	}
	st.mu.Lock()
	epoch := a.storeEpoch.Load()
	if st.closed || st.bookmarkWriteInProgress(epoch) || st.bookmarkLoading || a.storeRestorePending.Load() || !a.beginStoreWrite() {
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
			if a.isShuttingDown() || a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch {
				return false
			}
			err = mutate(db)
			return true
		}()
		if !wrote || a.isShuttingDown() || a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch {
			finish()
			return
		}
		a.dispatchUI(changeBrowserCollections|changeBrowserPage, func() {
			if !finish() || a.isShuttingDown() || a.storeEpoch.Load() != epoch {
				return
			}
			switch {
			case errors.Is(err, store.ErrBookmarkLimitReached):
				// The store error text is a dictionary key of its own; translate the
				// key rather than the rendered message, which a localized build
				// would otherwise pass through untranslated.
				st.setStatus(tr("网页书签数量已达上限（100 个）"), true)
			case err != nil:
				st.setStatus(tr(failure)+tr("本地存储不可用"), true)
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

// Device-local browser preferences (UA switcher & history pause) and persistent history.

// resolveDarwinDefaultUA appends the desktop Safari token on macOS when the native WKWebView
// default UA omits "Safari/". Exposed as a pure helper so tests can verify it on every OS.
func resolveDarwinDefaultUA(base, suffix string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	if suffix != "" && !strings.Contains(base, "Safari/") {
		return base + " " + suffix
	}
	return base
}

func browserUAValidationErrorText(language string, err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, browser.ErrCustomUAEmpty):
		return i18n.T(language, "自定义 User-Agent 不能为空")
	case errors.Is(err, browser.ErrCustomUATooLong):
		return i18n.Tf(language, "自定义 User-Agent 长度不能超过 %d 字节", browser.MaxCustomUALen)
	case errors.Is(err, browser.ErrCustomUAControlChar):
		return i18n.T(language, "User-Agent 不能包含控制字符")
	default:
		return err.Error()
	}
}

// effectiveTabUALocked returns the effective literal UA string and normalized preset ID for tab.
// st.mu must be held.
func (st *browserWindowState) effectiveTabUALocked(tab *browserTab) (ua string, preset string) {
	if tab != nil && tab.uaOverrideEnabled {
		return browser.ResolveUA(tab.uaOverridePreset, tab.uaOverrideCustom)
	}
	return browser.ResolveUA(st.uaPreset, st.uaCustom)
}

// applyNativeBrowserUA resolves the desktop default from the native default, including
// when the view was created with an override and no default has been cached yet.
func (st *browserWindowState) applyNativeBrowserUA(ua, defaultSuffix string, set func(string), get func() string) string {
	if ua == "" && defaultSuffix != "" {
		st.mu.Lock()
		ua = st.darwinDefaultUA
		st.mu.Unlock()
		if ua == "" {
			set("")
			ua = resolveDarwinDefaultUA(get(), defaultSuffix)
			if ua == "" {
				// Older WebKit runtimes can withhold the default UA before the first load.
				ua = browser.UAPresetByID(browser.UAPresetDesktopSafari).UserAgent
			}
			st.mu.Lock()
			if st.darwinDefaultUA == "" {
				st.darwinDefaultUA = ua
			}
			if st.defaultUA == "" && ua != "" {
				st.defaultUA = ua
			}
			ua = st.darwinDefaultUA
			st.mu.Unlock()
		}
	}
	set(ua)
	return ua
}

// Capture the native UA only from a current view with no override applied or
// queued. WebView2 can return an empty UA until its controller is ready.
func (st *browserWindowState) captureWindowsDefaultUA(tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	st.mu.Lock()
	uaGen := tab.uaGen
	canCapture := st.windowsDefaultUA == "" && tab.userAgent == "" && st.viewCurrentLocked(tab, wv, viewGen)
	st.mu.Unlock()
	if !canCapture {
		return
	}
	ua := strings.TrimSpace(browserUserAgentOf(wv))
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.windowsDefaultUA == "" && tab.uaGen == uaGen && st.viewCurrentLocked(tab, wv, viewGen) {
		st.windowsDefaultUA = ua
	}
	if st.defaultUA == "" && ua != "" && tab.uaGen == uaGen && st.viewCurrentLocked(tab, wv, viewGen) {
		st.defaultUA = ua
	}
}

// cacheDefaultUA snapshots the WebView's factory default User-Agent once per
// browserWindowState when no custom UA override is active, so reactive UI
// closures never invoke synchronous native Page().UserAgent() queries on every
// uaRev tick.
func (st *browserWindowState) cacheDefaultUA(tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	if st == nil || !browserViewIsLive(wv) {
		return
	}
	st.mu.Lock()
	if st.defaultUA != "" {
		st.mu.Unlock()
		return
	}
	if tab != nil {
		if ua, _ := st.effectiveTabUALocked(tab); ua != "" {
			st.mu.Unlock()
			return
		}
		if viewGen != 0 && !st.viewCurrentLocked(tab, wv, viewGen) {
			st.mu.Unlock()
			return
		}
	}
	st.mu.Unlock()
	ua := strings.TrimSpace(browserUserAgentOf(wv))
	if ua == "" {
		return
	}
	st.mu.Lock()
	if st.defaultUA == "" {
		st.defaultUA = ua
	}
	st.mu.Unlock()
}

func (st *browserWindowState) windowsBrowserUA(requested string) (ua string, recreate bool) {
	if requested != "" {
		return requested, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	// An empty SetUserAgent can leave the previous override in place.
	return st.windowsDefaultUA, st.windowsDefaultUA == ""
}

// Browser database jobs run in admission order, even across a browser window reopen.
type browserStoreQueue struct {
	mu      sync.Mutex
	running bool
	jobs    []func()
}

func (a *app) queueBrowserStore(epoch uint64, work func() func(), onSkip func()) bool {
	if !a.browserStoreCurrent(epoch) || !a.beginStoreWrite() {
		return false
	}
	job := func() {
		defer a.endStoreWrite()
		a.storeRestoreMu.RLock()
		var publish func()
		if a.browserStoreCurrent(epoch) {
			publish = work()
		}
		a.storeRestoreMu.RUnlock()
		if publish != nil || onSkip != nil {
			a.dispatchUI(changeBrowserPage|changeBrowserCollections, func() {
				if publish != nil && a.browserStoreCurrent(epoch) {
					publish()
				} else if onSkip != nil {
					onSkip()
				}
			})
		}
	}
	queue := &a.browserStoreQueue
	queue.mu.Lock()
	queue.jobs = append(queue.jobs, job)
	if queue.running {
		queue.mu.Unlock()
		return true
	}
	queue.running = true
	queue.mu.Unlock()
	drain := func() {
		for {
			queue.mu.Lock()
			if len(queue.jobs) == 0 {
				queue.jobs = nil
				queue.running = false
				queue.mu.Unlock()
				return
			}
			next := queue.jobs[0]
			queue.jobs[0] = nil
			queue.jobs = queue.jobs[1:]
			queue.mu.Unlock()
			next()
		}
	}
	if a.hasDispatcher() {
		go drain()
	} else {
		drain()
	}
	return true
}

func (a *app) browserStoreCurrent(epoch uint64) bool {
	return !a.isShuttingDown() && !a.storeRestorePending.Load() && a.storeEpoch.Load() == epoch
}

func (st *browserWindowState) browserPrefsReadyLocked(epoch uint64) bool {
	return !st.closed && st.prefsLoaded && st.prefsEpoch == epoch
}

func (a *app) ensureBrowserPrefs(st *browserWindowState) {
	epoch := a.storeEpoch.Load()
	if !a.browserStoreCurrent(epoch) {
		return
	}
	st.mu.Lock()
	if st.closed || st.prefsEpoch == epoch && (st.prefsLoaded || st.prefsLoading || st.prefsLoadFailed) {
		st.mu.Unlock()
		return
	}
	st.prefsLoadSeq++
	seq := st.prefsLoadSeq
	st.prefsEpoch = epoch
	st.prefsLoaded = false
	st.prefsLoadFailed = false
	db := a.store
	st.prefsLoading = db != nil
	st.prefsLoaded = db == nil
	st.mu.Unlock()
	if db == nil {
		return
	}

	resetLoading := func() {
		st.mu.Lock()
		if st.prefsLoadSeq == seq {
			st.prefsLoading = false
		}
		st.mu.Unlock()
	}
	if !a.queueBrowserStore(epoch, func() func() {
		st.mu.Lock()
		current := !st.closed && st.prefsLoadSeq == seq
		st.mu.Unlock()
		if !current {
			return nil
		}
		rawUA, _, uaErr := db.GetSetting(browser.UASettingKey)
		rawPaused, _, pauseErr := db.GetSetting(browser.HistoryPausedSettingKey)
		return func() {
			st.mu.Lock()
			if st.closed || st.prefsLoadSeq != seq {
				st.mu.Unlock()
				return
			}
			st.prefsLoading = false
			if err := errors.Join(uaErr, pauseErr); err != nil {
				st.prefsLoadFailed = true
				st.mu.Unlock()
				st.setStatus(a.locText("本地存储不可用"), true)
				return
			}
			tabs := st.snapshotBrowserUAsLocked()
			cfg := browser.ParseUAConfigJSON(rawUA)
			st.uaPreset, st.uaCustom = cfg.Preset, cfg.Custom
			st.resetBrowserUADraftLocked(st.activeTabLocked())
			st.historyPaused = strings.TrimSpace(rawPaused) == "1"
			st.prefsLoaded = true
			needHistoryRefresh := st.showHistory || st.historyLoaded
			st.mu.Unlock()
			a.applyBrowserUATargets(st, tabs)
			if needHistoryRefresh {
				a.refreshBrowserHistory(st)
			}
		}
	}, resetLoading) {
		resetLoading()
	}
}

func (a *app) retryBrowserPrefs(st *browserWindowState) {
	st.mu.Lock()
	st.prefsLoadFailed = false
	st.mu.Unlock()
	a.ensureBrowserPrefs(st)
}

func (a *app) persistBrowserSetting(st *browserWindowState, epoch uint64, key, val string) {
	db := a.store
	if db == nil {
		return
	}
	a.queueBrowserStore(epoch, func() func() {
		err := db.SaveDeviceLocalSetting(key, val)
		if err == nil {
			return nil
		}
		return func() {
			st.mu.Lock()
			closed := st.closed
			st.mu.Unlock()
			if !closed {
				st.setStatus(a.locText("本地存储不可用"), true)
			}
		}
	}, nil)
}

func (a *app) browserToggleUAPopover(st *browserWindowState, tab *browserTab) {
	if st == nil {
		return
	}
	st.mu.Lock()
	opening := !st.uaPopoverOpen
	st.uaPopoverOpen = opening
	var bw *mygo.Window
	var wv *mygo.WebView
	var viewGen uint64
	if opening {
		st.historyClearConfirm = false
		st.resetBrowserUADraftLocked(tab)
		bw = st.hostWin
		if st.defaultUA == "" && tab != nil {
			wv, viewGen = tab.webView, tab.viewGen
		}
	}
	st.mu.Unlock()
	if opening && wv != nil {
		st.cacheDefaultUA(tab, wv, viewGen)
	}
	if rt := st.mountedUI(); rt != nil {
		rt.setUASession(st)
	}
	st.publishBrowser(changeBrowserPage)
	if opening {
		browserSurfaceFocus(bw)
		a.retryBrowserPrefs(st)
	}
}

func (st *browserWindowState) resetBrowserUADraftLocked(tab *browserTab) {
	st.uaDraftErr = ""
	st.uaDraftTabOnly = tab != nil && tab.uaOverrideEnabled
	if st.uaDraftTabOnly {
		st.uaDraftPreset = browser.NormalizeUAPreset(tab.uaOverridePreset)
		st.uaDraftCustom = tab.uaOverrideCustom
	} else {
		st.uaDraftPreset = browser.NormalizeUAPreset(st.uaPreset)
		st.uaDraftCustom = st.uaCustom
	}
}

type browserTabUA struct {
	tab *browserTab
	ua  string
}

func (st *browserWindowState) snapshotBrowserUAsLocked() []browserTabUA {
	tabs := make([]browserTabUA, 0, len(st.tabs))
	for _, tab := range st.tabs {
		ua, _ := st.effectiveTabUALocked(tab)
		tabs = append(tabs, browserTabUA{tab: tab, ua: ua})
	}
	return tabs
}

// detachBrowserViewForUALocked drops state tied to the old controller and
// returns the URL only if the active tab needs to recreate its controller now.
func (st *browserWindowState) detachBrowserViewForUALocked(tab *browserTab, reloadNow bool) string {
	st.prepareBrowserReloadLocked(tab, true)
	tab.stopWebViewInitTimerLocked()
	tab.stopHistoryTimerLocked()
	tab.stopHistoryTitleTimerLocked()
	st.pruneBrowserFindViewLocked(tab.webView)
	tab.webView = nil
	tab.snifferBridge = nil
	tab.viewGen++
	tab.committedURL = ""
	tab.loading = false
	tab.audible = false
	tab.canGoBack = false
	tab.canGoForward = false
	clearBrowserProvisionalReloadLocked(tab)
	if reloadNow {
		return strings.TrimSpace(tab.url)
	}
	return ""
}

func (a *app) applyBrowserUATargets(st *browserWindowState, previous []browserTabUA) {
	for _, old := range previous {
		tab := old.tab
		st.mu.Lock()
		ua, _ := st.effectiveTabUALocked(tab)
		wv := tab.webView
		viewGen := tab.viewGen
		st.mu.Unlock()
		if ua == old.ua {
			continue
		}
		live := browserViewIsLive(wv)
		recreate := false
		if live && runtime.GOOS == "windows" {
			st.captureWindowsDefaultUA(tab, wv, viewGen)
			ua, recreate = st.windowsBrowserUA(ua)
			if !recreate {
				browserSetViewUserAgent(wv, ua)
			}
		} else if live {
			ua = st.applyNativeBrowserUA(ua, browserDesktopUASuffix(),
				func(ua string) { browserSetViewUserAgent(wv, ua) },
				func() string { return browserUserAgentOf(wv) })
		}
		st.mu.Lock()
		if live && !st.viewCurrentLocked(tab, wv, viewGen) {
			st.mu.Unlock()
			continue
		}
		tab.userAgent = ua
		tab.uaGen++
		tab.uaReloadPending = live && strings.TrimSpace(tab.url) != ""
		browserClearCollectedStreamsLocked(tab)
		reloadNow := tab.uaReloadPending && tab == st.activeTabLocked()
		var target string
		if recreate {
			target = st.detachBrowserViewForUALocked(tab, reloadNow)
		}
		st.mu.Unlock()
		if recreate {
			st.cancelBrowserDrainFor(tab)
			wv.Destroy()
			if target != "" {
				a.browserEnsureWebView(st, tab, target)
			}
		} else if reloadNow {
			a.browserReloadPage(st, tab, false)
		}
	}
}

// browserApplyUserAgent applies a preset or literal custom User-Agent either to the active tab
// (tabOnly == true) or as the persisted window-wide default (tabOnly == false), updating live
// views, clearing/updating tab.userAgent for sniffed streams, and reloading the active tab.
func (a *app) browserApplyUserAgent(st *browserWindowState, tab *browserTab, preset, custom string, tabOnly bool) error {
	if st == nil {
		return nil
	}
	preset = browser.NormalizeUAPreset(preset)
	if preset == browser.UAPresetCustom {
		cleaned, err := browser.ValidateCustomUA(custom)
		if err != nil {
			text := browserUAValidationErrorText(a.settings.language, err)
			st.mu.Lock()
			st.uaDraftErr = text
			st.mu.Unlock()
			// Only the message is projected: republishing the whole session
			// would restore the draft text and the tab-only choice from the
			// state before the user's edit.
			if rt := st.mountedUI(); rt != nil {
				setSignal(rt.uaDraftErr, text)
			}
			return err
		}
		custom = cleaned
	}

	a.ensureBrowserPrefs(st)
	epoch := a.storeEpoch.Load()
	st.mu.Lock()
	if !a.browserStoreCurrent(epoch) || !st.browserPrefsReadyLocked(epoch) {
		st.mu.Unlock()
		return nil
	}
	tabs := st.snapshotBrowserUAsLocked()
	st.uaDraftErr = ""
	if tabOnly && tab != nil {
		tab.uaOverrideEnabled = true
		tab.uaOverridePreset = preset
		tab.uaOverrideCustom = ""
		if preset == browser.UAPresetCustom {
			tab.uaOverrideCustom = custom
		}
	} else {
		st.uaPreset = preset
		if preset == browser.UAPresetCustom {
			st.uaCustom = custom
			st.uaDraftCustom = custom
		}
		st.uaDraftPreset = preset
		if tab != nil {
			tab.uaOverrideEnabled = false
			tab.uaOverridePreset = ""
			tab.uaOverrideCustom = ""
		}
	}
	cfg := browser.UAConfig{Preset: st.uaPreset, Custom: st.uaCustom}
	st.uaPopoverOpen = false
	st.mu.Unlock()
	if rt := st.mountedUI(); rt != nil {
		rt.setUASession(st)
	}
	st.publishBrowser(changeBrowserPage | changeBrowserTabs)

	st.setStatus(a.locText("已切换 User-Agent"), false)
	if !tabOnly || tab == nil {
		encoded, err := browser.MarshalUAConfigJSON(cfg)
		if err != nil {
			return err
		}
		a.persistBrowserSetting(st, epoch, browser.UASettingKey, encoded)
	}
	a.applyBrowserUATargets(st, tabs)
	return nil
}

// Persistent browser history (device-local SQLite table browser_history).

type browserHistoryListItem struct {
	isHeader   bool
	headerKey  string
	entry      model.BrowserHistoryEntry
	displayURL string
	timeLabel  string
}

func browserHistoryDayKey(t time.Time) int64 {
	return int64(t.Year())*10000 + int64(t.Month())*100 + int64(t.Day())
}

func browserHistoryGroupAndTime(visitedAt, now time.Time) (groupKey string, timeLabel string) {
	lt := visitedAt.In(now.Location())
	yesterday := time.Date(now.Year(), now.Month(), now.Day()-1, 0, 0, 0, 0, time.UTC)
	switch browserHistoryDayKey(lt) {
	case browserHistoryDayKey(now):
		return "今天", lt.Format("15:04")
	case browserHistoryDayKey(yesterday):
		return "昨天", lt.Format("15:04")
	default:
		return "更早", lt.Format("01-02")
	}
}

func (st *browserWindowState) filteredBrowserHistoryItems(now time.Time) []browserHistoryListItem {
	st.mu.Lock()
	defer st.mu.Unlock()
	dayKey := browserHistoryDayKey(now)
	q := strings.ToLower(strings.TrimSpace(st.historyQuery))
	if st.historyFilterRev == st.historyRev && st.historyFilterQuery == q && st.historyFilterDayKey == dayKey && st.historyFilterZone == now.Location() && st.historyFiltered != nil {
		return st.historyFiltered
	}
	items := make([]browserHistoryListItem, 0, len(st.history)+3)
	lastGroup := ""
	for _, entry := range st.history {
		displayURL := redactDisplayURL(store.RedactBrowserDisplayURL(entry.URL))
		if q != "" {
			if !strings.Contains(strings.ToLower(entry.Title), q) &&
				!strings.Contains(strings.ToLower(entry.Host), q) &&
				!strings.Contains(strings.ToLower(displayURL), q) {
				continue
			}
		}
		groupKey, timeLabel := browserHistoryGroupAndTime(entry.VisitedAt, now)
		if groupKey != lastGroup {
			items = append(items, browserHistoryListItem{
				isHeader:  true,
				headerKey: groupKey,
			})
			lastGroup = groupKey
		}
		items = append(items, browserHistoryListItem{
			entry:      entry,
			displayURL: displayURL,
			timeLabel:  timeLabel,
		})
	}
	st.historyFilterRev = st.historyRev
	st.historyFilterQuery = q
	st.historyFilterDayKey = dayKey
	st.historyFilterZone = now.Location()
	st.historyFiltered = items
	return items
}

func (a *app) ensureBrowserHistory(st *browserWindowState) {
	st.mu.Lock()
	started := st.historyLoaded || st.historyLoading
	st.mu.Unlock()
	if !started {
		a.refreshBrowserHistory(st)
	}
}

func (a *app) refreshBrowserHistory(st *browserWindowState) {
	if a.isShuttingDown() || a.storeRestorePending.Load() {
		return
	}
	tr := i18n.Translator(a.settings.language)
	db := a.store
	st.mu.Lock()
	epoch := a.storeEpoch.Load()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.historyLoadSeq++
	seq := st.historyLoadSeq
	if db == nil {
		st.historyLoading = false
		st.history = nil
		st.historyRev++
		st.historyErr = tr("本地存储不可用")
		st.mu.Unlock()
		return
	}
	st.historyLoading = true
	st.historyErr = ""
	st.mu.Unlock()

	resetLoading := func() {
		st.mu.Lock()
		if st.historyLoadSeq == seq {
			st.historyLoading = false
		}
		st.mu.Unlock()
	}
	if !a.queueBrowserStore(epoch, func() func() {
		st.mu.Lock()
		current := !st.closed && st.historyLoadSeq == seq
		st.mu.Unlock()
		if !current {
			return nil
		}
		list, err := db.ListBrowserHistory(store.MaxBrowserHistory)
		return func() {
			st.mu.Lock()
			defer st.mu.Unlock()
			if st.closed || st.historyLoadSeq != seq {
				return
			}
			st.historyLoading = false
			if err != nil {
				st.historyLoaded = false
				st.historyErr = tr("读取历史记录失败：") + browserHistoryErrorText(a.settings.language, err)
				return
			}
			st.history = list
			st.historyRev++
			st.historyLoaded = true
			st.historyErr = ""
		}
	}, resetLoading) {
		resetLoading()
	}
}

func (a *app) recordBrowserHistoryVisit(st *browserWindowState, rawURL, title string) {
	if st == nil || a.store == nil {
		return
	}
	a.ensureBrowserPrefs(st)
	epoch := a.storeEpoch.Load()
	st.mu.Lock()
	pauseGen := st.historyPauseGen
	canRecord := st.browserPrefsReadyLocked(epoch) && !st.historyPaused
	st.mu.Unlock()
	if !canRecord {
		return
	}
	visitedAt := time.Now()
	a.queueBrowserHistoryWrite(st, epoch, pauseGen, func(db *store.Store, guard func() bool) error {
		return db.RecordBrowserHistory(rawURL, title, visitedAt, guard)
	})
}

func (a *app) queueBrowserHistoryWrite(st *browserWindowState, epoch, pauseGen uint64, write func(*store.Store, func() bool) error) {
	db := a.store
	if db == nil {
		return
	}
	a.queueBrowserStore(epoch, func() func() {
		canRecord := func() bool {
			st.mu.Lock()
			defer st.mu.Unlock()
			return a.browserStoreCurrent(epoch) && st.browserPrefsReadyLocked(epoch) && !st.historyPaused && st.historyPauseGen == pauseGen
		}
		if !canRecord() || write(db, canRecord) != nil {
			return nil
		}
		return func() {
			st.mu.Lock()
			shouldRefresh := !st.closed && (st.showHistory || st.historyLoaded)
			st.mu.Unlock()
			if shouldRefresh {
				a.refreshBrowserHistory(st)
			}
		}
	}, nil)
}

func (a *app) scheduleBrowserHistoryTitleUpdate(st *browserWindowState, tab *browserTab, committedURL, title string) {
	epoch := a.storeEpoch.Load()
	if !a.browserStoreCurrent(epoch) || a.store == nil {
		return
	}
	st.mu.Lock()
	if !st.browserPrefsReadyLocked(epoch) || st.historyPaused || !st.hasTabLocked(tab) {
		st.mu.Unlock()
		return
	}
	tab.stopHistoryTitleTimerLocked()
	gen, pauseGen := tab.historyTitleGen, st.historyPauseGen
	delay := browserHistoryTitleDebounce
	finish := func() {
		a.finishBrowserHistoryTitle(st, tab, epoch, gen, pauseGen, committedURL, title)
	}
	if delay > 0 {
		tab.historyTitleTimer = time.AfterFunc(delay, func() {
			a.dispatchUI(changeBrowserCollections, finish)
		})
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()
	finish()
}

func (a *app) finishBrowserHistoryTitle(st *browserWindowState, tab *browserTab, epoch, gen, pauseGen uint64, url, title string) {
	st.mu.Lock()
	valid := !st.closed && st.hasTabLocked(tab) && tab.historyTitleGen == gen
	if valid {
		tab.historyTitleTimer = nil
	}
	st.mu.Unlock()
	if valid {
		a.queueBrowserHistoryWrite(st, epoch, pauseGen, func(db *store.Store, guard func() bool) error {
			return db.UpdateBrowserHistoryTitle(url, title, guard)
		})
	}
}

func (a *app) browserSetHistoryPaused(st *browserWindowState, paused bool) {
	if st == nil {
		return
	}
	a.ensureBrowserPrefs(st)
	epoch := a.storeEpoch.Load()
	st.mu.Lock()
	if !a.browserStoreCurrent(epoch) || !st.browserPrefsReadyLocked(epoch) {
		st.mu.Unlock()
		return
	}
	st.historyPauseGen++
	st.historyPaused = paused
	if paused {
		for _, t := range st.tabs {
			t.stopHistoryTitleTimerLocked()
		}
	}
	st.mu.Unlock()
	if rt := st.mountedUI(); rt != nil {
		rt.setHistoryPaused(paused)
	}
	val, status := "0", "已恢复记录浏览历史"
	if paused {
		val, status = "1", "已暂停记录浏览历史"
	}
	st.setStatus(a.locText(status), false)
	st.publishBrowser(changeBrowserCollections)
	a.persistBrowserSetting(st, epoch, browser.HistoryPausedSettingKey, val)
}

func browserHistoryErrorText(lang string, err error) string {
	if errors.Is(err, store.ErrBrowserHistoryIDRequired) {
		return i18n.T(lang, "历史记录 ID 不能为空")
	}
	return i18n.T(lang, "本地存储不可用")
}

func (a *app) browserDeleteHistoryEntry(st *browserWindowState, id string) {
	st.publishBrowser(changeBrowserCollections)
	a.mutateBrowserHistory(st, "删除历史记录失败：", "", func(db *store.Store) error {
		return db.DeleteBrowserHistory(id)
	})
}

func (a *app) browserClearHistory(st *browserWindowState) {
	if st == nil {
		return
	}
	st.historyClearConfirm = false
	st.syncDrawerSignals()
	a.mutateBrowserHistory(st, "清空历史记录失败：", "历史记录已清空", (*store.Store).ClearBrowserHistory)
}

func (a *app) mutateBrowserHistory(st *browserWindowState, failure, success string, change func(*store.Store) error) {
	epoch := a.storeEpoch.Load()
	if st == nil || !a.browserStoreCurrent(epoch) {
		return
	}
	db := a.store
	if db == nil {
		st.setStatus(a.locText("本地存储不可用"), true)
		return
	}
	st.mu.Lock()
	st.historyLoadSeq++
	st.historyLoading = false
	st.mu.Unlock()
	a.queueBrowserStore(epoch, func() func() {
		err := change(db)
		return func() {
			st.mu.Lock()
			closed := st.closed
			st.mu.Unlock()
			if closed {
				return
			}
			if err != nil {
				st.setStatus(a.locText(failure)+browserHistoryErrorText(a.settings.language, err), true)
			} else if success != "" {
				st.setStatus(a.locText(success), false)
			}
			a.refreshBrowserHistory(st)
		}
	}, nil)
}

func (a *app) browserToggleHistoryDrawer(st *browserWindowState) {
	if st == nil {
		return
	}
	st.mu.Lock()
	opening := !st.showHistory
	if opening {
		st.historyFocusPending = true
	}
	bw := st.hostWin
	st.mu.Unlock()
	st.setShowHistory(opening)
	if opening {
		browserSurfaceFocus(bw)
		a.retryBrowserPrefs(st)
		a.ensureBrowserHistory(st)
	}
}

// Sniffed streams → player and configs.

// browserChannelFromStream builds a playable channel that keeps the page's Referer and UA, which
// most video CDNs require.
func (a *app) browserChannelFromStream(stream browser.SniffedStream) model.Channel {
	return browserChannelForStream(stream, i18n.Translator(a.settings.language))
}

func browserChannelForStream(stream browser.SniffedStream, tr func(string) string) model.Channel {
	referer, audio := stream.PlaybackContext()
	origin := stream.PlaybackOrigin()
	ch := model.Channel{
		model.KeyName:          browserStreamName(stream, tr),
		model.KeyURL:           stream.URL,
		model.KeyGroupTitle:    tr("嗅探浏览器"),
		model.KeyHTTPUserAgent: strings.TrimSpace(stream.UserAgent),
	}
	// Dedicated channel UAs retain expression support. A captured browser UA
	// already went over the wire and must be replayed literally.
	if netx.HasUAExpressionSyntax(ch[model.KeyHTTPUserAgent]) {
		ch[model.KeyHTTPUserAgentLiteral] = "1"
	}
	if referer != "" {
		ch[model.KeyHTTPReferrer] = referer
	}
	if origin != "" {
		if existing := strings.TrimSpace(ch[model.KeyHTTPHeader]); existing != "" {
			ch[model.KeyHTTPHeader] = existing + "\nOrigin: " + origin
		} else {
			ch[model.KeyHTTPHeader] = "Origin: " + origin
		}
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
		if origin != "" {
			ch["http-audio-origin"] = origin
		}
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

// browserListSessionCookies returns the cookies matching filter from the app's
// webview session, which the built-in browser's pages share. The real store only exists once the
// app is running, so headless callers get none; tests replace the hook to supply cookies.
var browserListSessionCookies = func(filter mygo.CookieFilter) ([]mygo.Cookie, error) {
	if !mygo.App.IsReady() {
		return nil, nil
	}
	return mygo.Cookies.List(filter)
}

// browserPlaybackCookie is one browser-session cookie copied for an ephemeral
// playback handoff. The scope attributes are kept so the player's cookie jar
// sends it only to requests the browser itself would have sent it to, instead
// of flattening every cookie into one header that follows every request.
type browserPlaybackCookie struct {
	Name     string
	Value    string
	Domain   string // lowercase canonical host both host-only and domain cookies are keyed by
	Path     string
	Expires  time.Time
	Secure   bool
	HttpOnly bool
	SameSite http.SameSite
	// hostOnly is RFC 6265's host-only-flag, stored apart from Domain: a
	// host-only cookie and a domain cookie with the same (name, domain, path)
	// identity are the same cookie, and the later one replaces the earlier.
	hostOnly bool
}

// browserCookieSite is the schemeful site (scheme + registrable domain / host)
// used by RFC 6265bis SameSite evaluation.
type browserCookieSite struct {
	scheme string
	site   string
}

func browserCookieSiteOfURL(u *url.URL) (browserCookieSite, bool) {
	if u == nil {
		return browserCookieSite{}, false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return browserCookieSite{}, false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return browserCookieSite{}, false
	}
	site := browserHandoffCookieQueryDomain(host)
	if site == "" {
		return browserCookieSite{}, false
	}
	return browserCookieSite{scheme: scheme, site: site}, true
}

func browserCookieSiteOf(raw string) (browserCookieSite, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return browserCookieSite{}, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return browserCookieSite{}, false
	}
	return browserCookieSiteOfURL(u)
}

// browserCookieContext records the browsing context that initiated a browser→player
// handoff so SameSite=Strict/Lax cookies are withheld on cross-site subresource
// requests just as the browser withholds them.
type browserCookieContext struct {
	// opaque marks an unverified or sandboxed subframe: every request from it is
	// treated as cross-site, so only SameSite=None; Secure cookies may attach.
	opaque bool
	// sites lists the browsing-context sites (top document and requesting frame
	// when distinct) that must all match a subresource request's schemeful site
	// for SameSite=Strict/Lax cookies to be sent.
	sites []browserCookieSite
}

func (ctx browserCookieContext) isSameSite(u *url.URL) bool {
	if ctx.opaque {
		return false
	}
	if len(ctx.sites) == 0 {
		return true
	}
	reqSite, ok := browserCookieSiteOfURL(u)
	if !ok {
		return false
	}
	for _, s := range ctx.sites {
		if s != reqSite {
			return false
		}
	}
	return true
}

func browserCookieContextFromURLs(rawURLs ...string) browserCookieContext {
	var sites []browserCookieSite
	for _, raw := range rawURLs {
		s, ok := browserCookieSiteOf(raw)
		if !ok {
			continue
		}
		if !slices.Contains(sites, s) {
			sites = append(sites, s)
		}
	}
	return browserCookieContext{sites: sites}
}

func browserHandoffCookieContext(stream browser.SniffedStream, tabURL string, ch model.Channel) browserCookieContext {
	pageOrigin, frameOrigin, opaqueFrame := stream.CookieContext()
	if opaqueFrame {
		return browserCookieContext{opaque: true}
	}
	ctx := browserCookieContextFromURLs(pageOrigin, frameOrigin)
	if len(ctx.sites) > 0 {
		return ctx
	}
	if ctx = browserCookieContextFromURLs(tabURL); len(ctx.sites) > 0 {
		return ctx
	}
	if ctx = browserCookieContextFromURLs(ch[model.KeyHTTPReferrer]); len(ctx.sites) > 0 {
		return ctx
	}
	return browserCookieContextFromURLs(browserHandoffOriginTarget(ch))
}

func browserCookieHasPrefix(name, prefix string) bool {
	return len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix)
}

func browserCookieSameSiteOf(raw mygo.CookieSameSite) http.SameSite {
	switch strings.ToLower(strings.TrimSpace(string(raw))) {
	case "":
		return http.SameSiteDefaultMode
	case "lax":
		return http.SameSiteLaxMode
	case "strict":
		return http.SameSiteStrictMode
	case "none":
		return http.SameSiteNoneMode
	default:
		return http.SameSiteLaxMode
	}
}

func (c browserPlaybackCookie) domainHost() string { return strings.TrimPrefix(c.Domain, ".") }

func (c browserPlaybackCookie) normalizedPath() string {
	if c.Path == "" {
		return "/"
	}
	return c.Path
}

func (c browserPlaybackCookie) expired(now time.Time) bool {
	return !c.Expires.IsZero() && !c.Expires.After(now)
}

// matchesHost reports whether c's domain scope covers host under RFC 6265 §5.1.3:
// host-only cookies match only their exact host, domain cookies match their
// domain and subdomains (excluding IP literals and public suffixes).
func (c browserPlaybackCookie) matchesHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	domain := c.domainHost()
	if host == "" || domain == "" {
		return false
	}
	if c.hostOnly {
		return host == domain
	}
	if net.ParseIP(host) != nil || net.ParseIP(domain) != nil {
		return host == domain
	}
	if host == domain {
		return true
	}
	if !strings.HasSuffix(host, "."+domain) {
		return false
	}
	if suffix, _ := publicsuffix.PublicSuffix(domain); suffix == domain {
		return false
	}
	return true
}

// matches reports whether a request to u would carry the cookie: host-only vs
// domain cookies, the Secure flag and the cookie path all apply, so a cookie
// scoped to /video/ never reaches a /audio/ request or another host.
func (c browserPlaybackCookie) matches(u *url.URL) bool {
	if u == nil {
		return false
	}
	if !c.matchesHost(u.Hostname()) {
		return false
	}
	if c.Secure && !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	// RFC 6265 §5.1.4 matches the cookie path against the request-uri path as
	// sent, so the escaped path is compared: a percent-encoded separator inside
	// a segment (a%2Fb) is data, not a directory boundary.
	return browserCookiePathMatches(c.normalizedPath(), u.EscapedPath())
}

// matchesSameSite enforces RFC 6265bis SameSite rules for subresource/fetch
// requests initiated from siteCtx: SameSite=None requires Secure+HTTPS and is
// sent cross-site, while SameSite=Strict, SameSite=Lax, and unspecified
// (Lax-by-default) cookies are withheld on cross-site requests.
func (c browserPlaybackCookie) matchesSameSite(u *url.URL, siteCtx browserCookieContext) bool {
	if c.SameSite == http.SameSiteNoneMode {
		return c.Secure && u != nil && strings.EqualFold(u.Scheme, "https")
	}
	return siteCtx.isSameSite(u)
}

// browserCookiePathMatches implements RFC 6265's path-match rule.
func browserCookiePathMatches(cookiePath, requestPath string) bool {
	if cookiePath == "" {
		cookiePath = "/"
	}
	if requestPath == "" {
		requestPath = "/"
	}
	if cookiePath == requestPath {
		return true
	}
	if !strings.HasPrefix(requestPath, cookiePath) {
		return false
	}
	if strings.HasSuffix(cookiePath, "/") {
		return true
	}
	return len(requestPath) > len(cookiePath) && requestPath[len(cookiePath)] == '/'
}

// browserCookieDefaultPath is RFC 6265's default-path for a response URL.
func browserCookieDefaultPath(requestPath string) string {
	if requestPath == "" || requestPath[0] != '/' {
		return "/"
	}
	if idx := strings.LastIndexByte(requestPath, '/'); idx > 0 {
		return requestPath[:idx]
	}
	return "/"
}

// browserPlaybackCookieJar is the ephemeral, in-memory cookie jar of one
// browser→player handoff. It implements http.CookieJar, so net/http applies
// each cookie by request URL (including redirects) and stores the playback's
// own Set-Cookie answers here rather than in the browser session. Nothing in
// it is ever written into a model.Channel, the playback history or a backup.
type browserPlaybackCookieJar struct {
	mu      sync.Mutex
	cookies []browserPlaybackCookie
	siteCtx browserCookieContext
}

func newBrowserPlaybackCookieJar(session []mygo.Cookie) *browserPlaybackCookieJar {
	return newBrowserPlaybackCookieJarWithContext(session, browserCookieContext{})
}

func newBrowserPlaybackCookieJarWithContext(session []mygo.Cookie, siteCtx browserCookieContext) *browserPlaybackCookieJar {
	jar := &browserPlaybackCookieJar{siteCtx: siteCtx}
	now := time.Now()
	cookies := make([]browserPlaybackCookie, 0, len(session))
	for _, c := range session {
		cookie, ok := browserPlaybackCookieOf(c)
		if !ok || cookie.expired(now) {
			continue
		}
		cookies = append(cookies, cookie)
		if len(cookies) >= browserPlaybackCookieLimit {
			break
		}
	}
	jar.cookies = cookies
	return jar
}

func (j *browserPlaybackCookieJar) isEmpty() bool {
	if j == nil {
		return true
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.cookies) == 0
}

// Cookies returns the cookies a request to u carries, longest path first, as
// RFC 6265 requires, enforcing SameSite subresource protections against the
// handoff's browsing context site.
func (j *browserPlaybackCookieJar) Cookies(u *url.URL) []*http.Cookie {
	if j == nil || u == nil {
		return nil
	}
	now := time.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.cookies) == 0 {
		return nil
	}
	out := make([]*http.Cookie, 0, len(j.cookies))
	for _, c := range j.cookies {
		if c.expired(now) || !c.matches(u) || !c.matchesSameSite(u, j.siteCtx) || !browserCookieHeaderPairSafe(c.Name, c.Value) {
			continue
		}
		out = append(out, &http.Cookie{
			Name:     c.Name,
			Value:    c.Value,
			Path:     c.normalizedPath(),
			Domain:   c.domainHost(),
			Secure:   c.Secure,
			HttpOnly: c.HttpOnly,
			SameSite: c.SameSite,
		})
	}
	slices.SortStableFunc(out, func(a, b *http.Cookie) int { return len(b.Path) - len(a.Path) })
	return out
}

// SetCookies records the playback's own Set-Cookie answers, scoped to the
// response URL like the browser would scope them. Cookies are keyed by
// (name, canonical domain, path), so a host-only cookie and a Domain cookie
// that name the same host replace each other and either one deletes the other
// (RFC 6265 §5.3 step 11). RFC 6265bis __Secure- / __Host- cookie prefix rules,
// Secure-origin enforcement, and SameSite=None; Secure requirements are
// enforced before storing or deleting.
func (j *browserPlaybackCookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil || u == nil {
		return
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return
	}
	isSecureOrigin := strings.EqualFold(u.Scheme, "https")
	now := time.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	// Expired entries no longer count toward the cap: otherwise a playback that
	// once held 512 short-lived cookies could never store a fresh one.
	j.pruneExpiredLocked(now)
	for _, c := range cookies {
		if c == nil || c.Name == "" || !browserCookieHeaderPairSafe(c.Name, c.Value) {
			continue
		}
		// RFC 6265bis: non-secure origins cannot set Secure cookies.
		if c.Secure && !isSecureOrigin {
			continue
		}
		// RFC 6265bis: SameSite=None requires Secure.
		if c.SameSite == http.SameSiteNoneMode && !c.Secure {
			continue
		}
		// RFC 6265bis §5.7 step 17: a cross-site subresource response may only
		// store or delete SameSite=None (with Secure on HTTPS) cookies; Lax,
		// Strict, and unspecified (Lax-by-default) cookies are ignored so a
		// cross-site response cannot overwrite or expire an existing cookie.
		if c.SameSite != http.SameSiteNoneMode && !j.siteCtx.isSameSite(u) {
			continue
		}
		rawDomain := strings.TrimSpace(c.Domain)
		// RFC 6265bis cookie prefixes:
		// - __Secure- requires Secure and an HTTPS origin.
		// - __Host- requires Secure, an HTTPS origin, NO Domain attribute, and explicit Path=/.
		if browserCookieHasPrefix(c.Name, "__Secure-") {
			if !isSecureOrigin || !c.Secure {
				continue
			}
		}
		if browserCookieHasPrefix(c.Name, "__Host-") {
			if !isSecureOrigin || !c.Secure || rawDomain != "" || c.Path != "/" {
				continue
			}
		}
		domain := strings.ToLower(strings.TrimPrefix(rawDomain, "."))
		hostOnly := true
		if domain != "" {
			// RFC 6265 §5.1.3: domain-matching suffix rules apply only to host
			// names (never IP literals).
			if net.ParseIP(host) != nil {
				if host != domain {
					continue
				}
				// An IP literal's "domain" only ever matches itself, so it is
				// stored as host-only rather than as a suffix a DNS name could
				// end with.
				domain = host
			} else if host != domain {
				if !strings.HasSuffix(host, "."+domain) {
					continue
				}
				// RFC 6265 §5.3 step 5: a public suffix (co.uk, com.cn,
				// github.io, ...) is not a domain a response may set for
				// another host, while a request may still set a host-only
				// cookie for itself.
				if suffix, _ := publicsuffix.PublicSuffix(domain); suffix == domain {
					continue
				}
				hostOnly = false
			} else {
				// A Domain attribute equal to the request host is a domain
				// cookie, unless the host is itself a public suffix (localhost):
				// then step 5 turns the attribute into the empty one, which is
				// host-only.
				suffix, _ := publicsuffix.PublicSuffix(domain)
				hostOnly = suffix == domain
			}
		} else {
			domain = host
		}
		path := c.Path
		if path == "" || path[0] != '/' {
			// RFC 6265 §5.1.4 computes the default-path from the request-uri
			// path as sent, so an escaped separator stays inside its segment.
			path = browserCookieDefaultPath(u.EscapedPath())
		}
		stored := browserPlaybackCookie{
			Name: c.Name, Value: c.Value, Domain: domain, Path: path,
			Secure: c.Secure, HttpOnly: c.HttpOnly, SameSite: c.SameSite, hostOnly: hostOnly,
		}
		// RFC 6265bis: a non-HTTPS response must not overwrite or delete an
		// existing Secure cookie sharing the same (name, domain, path).
		if !isSecureOrigin && j.hasSecureCookieLocked(stored) {
			continue
		}
		if c.MaxAge < 0 || (c.MaxAge == 0 && !c.Expires.IsZero() && !c.Expires.After(now)) {
			j.deleteLocked(stored)
			continue
		}
		if c.MaxAge > 0 {
			seconds := int64(c.MaxAge)
			if seconds > browserPlaybackMaxAgeSeconds {
				seconds = browserPlaybackMaxAgeSeconds
			}
			stored.Expires = now.Add(time.Duration(seconds) * time.Second)
		} else {
			stored.Expires = c.Expires
		}
		j.deleteLocked(stored)
		if len(j.cookies) >= browserPlaybackCookieLimit {
			continue
		}
		j.cookies = append(j.cookies, stored)
	}
}

// pruneExpiredLocked drops every cookie whose expiry has passed. j.mu must be
// held.
func (j *browserPlaybackCookieJar) pruneExpiredLocked(now time.Time) {
	j.cookies = slices.DeleteFunc(j.cookies, func(c browserPlaybackCookie) bool {
		return c.expired(now)
	})
}

// hasSecureCookieLocked reports whether an insecure (non-HTTPS) cookie would
// overwrite or shadow any existing Secure cookie of the same name whose domain
// matches in either direction and whose path is path-matched by target's path,
// per RFC 6265bis §5.7 step 21. Broader paths (e.g. "/" when a Secure cookie
// exists at "/app") remain permitted because the more-specific Secure cookie
// still precedes them on "/app".
func (j *browserPlaybackCookieJar) hasSecureCookieLocked(target browserPlaybackCookie) bool {
	targetHost := target.domainHost()
	targetPath := target.normalizedPath()
	for _, c := range j.cookies {
		if !c.Secure || c.Name != target.Name {
			continue
		}
		if !c.matchesHost(targetHost) && !target.matchesHost(c.domainHost()) {
			continue
		}
		if browserCookiePathMatches(c.normalizedPath(), targetPath) {
			return true
		}
	}
	return false
}

// deleteLocked removes the cookie with the target's (name, canonical domain,
// path) identity, whichever kind of cookie stored it.
func (j *browserPlaybackCookieJar) deleteLocked(target browserPlaybackCookie) {
	domain := strings.TrimPrefix(target.Domain, ".")
	j.cookies = slices.DeleteFunc(j.cookies, func(c browserPlaybackCookie) bool {
		return c.Name == target.Name && strings.EqualFold(strings.TrimPrefix(c.Domain, "."), domain) &&
			c.normalizedPath() == target.normalizedPath()
	})
}

// browserHandoffInjectedCookiesKey marks the exact "name=value" pairs that
// browserHandoffCookieTransport injected onto a hop's cloned request. Tracking
// injected pairs per hop lets redirect hops drop previously injected handoff
// cookies without stripping explicitly configured Cookie headers on requests
// that the handoff jar does not match.
type browserHandoffInjectedCookiesKey struct{}

// browserHandoffCookieTransport attaches a browser handoff's cookies to every
// request the playback makes. The player's relay may replace the HTTP client's
// cookie jar with its own while proxying, so the cookies travel with the
// transport: each hop (playlist, segment, redirect, fusion audio companion) is
// matched against its own URL, and a cookie scoped to /video/ can never reach
// an /audio/ request or another host.
type browserHandoffCookieTransport struct {
	base     http.RoundTripper
	jar      *browserPlaybackCookieJar
	ownsBase bool
}

func (t *browserHandoffCookieTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, errors.New("浏览器Cookie中继收到空请求")
	}
	clone := applyBrowserHandoffCookieHeader(req.Clone(req.Context()), t.jar)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(clone)
	if err == nil && resp != nil {
		if resp.Request == nil {
			resp.Request = clone
		}
		if t.jar != nil && clone.URL != nil {
			// The playback's own answers stay in the ephemeral jar, not in the
			// browser session and never in a channel.
			t.jar.SetCookies(clone.URL, resp.Cookies())
		}
	}
	return resp, err
}

func (t *browserHandoffCookieTransport) Unwrap() http.RoundTripper { return t.base }

// ManagesCookies tells relay/source wrappers not to install a second competing
// http.Client.Jar alongside the browser handoff's ephemeral cookie jar.
func (t *browserHandoffCookieTransport) ManagesCookies() bool {
	return t != nil && t.jar != nil
}

func (t *browserHandoffCookieTransport) CloneWithBase(base http.RoundTripper) http.RoundTripper {
	return &browserHandoffCookieTransport{base: base, jar: t.jar, ownsBase: true}
}

// CloseIdleConnections releases the private pool created for this wrapper.
func (t *browserHandoffCookieTransport) CloseIdleConnections() {
	if !t.ownsBase {
		return
	}
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func collectPriorHandoffInjectedCookies(req *http.Request) map[string]struct{} {
	var prior map[string]struct{}
	addFromCtx := func(ctx context.Context) {
		if ctx == nil {
			return
		}
		injected, _ := ctx.Value(browserHandoffInjectedCookiesKey{}).(map[string]struct{})
		if len(injected) == 0 {
			return
		}
		if prior == nil {
			prior = make(map[string]struct{}, len(injected))
		}
		for pair := range injected {
			prior[pair] = struct{}{}
		}
	}
	addFromCtx(req.Context())
	for resp, hops := req.Response, 0; resp != nil && resp.Request != nil && hops < 32; resp, hops = resp.Request.Response, hops+1 {
		addFromCtx(resp.Request.Context())
	}
	return prior
}

// applyBrowserHandoffCookieHeader rewrites req's Cookie header from jar:
//   - any exact pair previously injected by browserHandoffCookieTransport on an
//     earlier hop (recorded in request context or prior redirect responses) is
//     stripped so a scoped handoff cookie never follows a redirect out of scope;
//   - any explicitly configured Cookie pair whose name is NOT matched by jar for
//     req.URL is preserved intact (so a /segments/-scoped handoff cookie named
//     sid never strips an explicitly configured sid=manifest-value on /manifest/);
//   - cookies from jar that match req.URL are added (overriding any explicit
//     pair of the same name for that matched URL) and recorded on the returned
//     request's context.
func applyBrowserHandoffCookieHeader(req *http.Request, jar *browserPlaybackCookieJar) *http.Request {
	if req == nil || jar == nil {
		return req
	}
	priorInjected := collectPriorHandoffInjectedCookies(req)
	matched := jar.Cookies(req.URL)
	var matchedNames map[string]struct{}
	if len(matched) > 0 {
		matchedNames = make(map[string]struct{}, len(matched))
		for _, c := range matched {
			matchedNames[c.Name] = struct{}{}
		}
	}
	var pairs []string
	var explicitPairs map[string]struct{}
	for _, line := range req.Header.Values("Cookie") {
		for _, pair := range strings.Split(line, ";") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			if _, wasInjected := priorInjected[pair]; wasInjected {
				continue
			}
			if explicitPairs == nil {
				explicitPairs = make(map[string]struct{})
			}
			explicitPairs[pair] = struct{}{}
			name, _, _ := strings.Cut(pair, "=")
			if _, overridden := matchedNames[strings.TrimSpace(name)]; overridden {
				continue
			}
			pairs = append(pairs, pair)
		}
	}
	var injected map[string]struct{}
	for _, c := range matched {
		pair := c.Name + "=" + c.Value
		pairs = append(pairs, pair)
		if _, alreadyExplicit := explicitPairs[pair]; !alreadyExplicit {
			if injected == nil {
				injected = make(map[string]struct{}, len(matched))
			}
			injected[pair] = struct{}{}
		}
	}
	req.Header.Del("Cookie")
	if len(pairs) > 0 {
		req.Header.Set("Cookie", strings.Join(pairs, "; "))
	}
	if len(injected) > 0 || len(priorInjected) > 0 {
		return req.WithContext(context.WithValue(req.Context(), browserHandoffInjectedCookiesKey{}, injected))
	}
	return req
}

// browserHandoffCookieTransportForClient returns client with the handoff's
// cookie transport when jar belongs to the playback of ch. The client itself is
// shared (a pooled proxy client), so it is copied, never mutated.
//
// Install the guard before playback startup can use the client for probes or
// link resolution. LAN and loopback origins borrow the caller's transport.
func (a *app) browserHandoffCookieTransportForClient(client *http.Client, ch model.Channel) *http.Client {
	return a.browserHandoffCookieTransportForClientTarget(client, ch, browserHandoffOriginTarget(ch))
}

// browserHandoffCookieTransportForClientTarget derives the dial-guard policy
// specifically for targetURL rather than assuming all legs of a FusionSync
// channel share the primary video leg's origin class.
func (a *app) browserHandoffCookieTransportForClientTarget(client *http.Client, ch model.Channel, targetURL string) *http.Client {
	jar := a.browserHandoffCookieJarFor(ch)
	return browserHandoffCookieTransportWithJar(client, jar, targetURL)
}

// browserHandoffCookieTransportWithJar wraps client with jar and installs the
// restricted dial guard whenever targetURL names a public HTTP(S) host.
func browserHandoffCookieTransportWithJar(client *http.Client, jar *browserPlaybackCookieJar, targetURL string) *http.Client {
	if jar == nil || client == nil {
		return client
	}
	ownsBase := false
	if host := browserHandoffTargetHost(targetURL); host != "" &&
		!source.IsRestrictedMediaHost(host) && !source.IsRestrictedDialGuarded(client) {
		guarded := source.WithRestrictedDialGuard(client)
		ownsBase = guarded != client
		client = guarded
	}
	cp := *client
	// The handoff transport is the sole cookie manager for this client; leaving
	// a competing http.Client.Jar attached would both bypass SameSite/prefix
	// enforcement and trigger net/http's redirect stripping of explicit cookies.
	cp.Jar = nil
	cp.Transport = &browserHandoffCookieTransport{base: cp.Transport, jar: jar, ownsBase: ownsBase}
	return &cp
}

// closeBrowserHandoffIdleConnections releases the startup pool. A relay
// session owns the independent transport rebuilt by CloneWithBase.
func closeBrowserHandoffIdleConnections(client *http.Client) {
	if clientHasBrowserHandoffCookies(client) {
		client.CloseIdleConnections()
	}
}

// browserHandoffRelayProxyOptions keeps the handoff client's configured route
// when the relay rebuilds its transport. An explicit proxy takes precedence
// over the system-proxy setting and is already installed on the client.
func browserHandoffRelayProxyOptions(client *http.Client, proxyURL string, disableSystemProxy bool) (string, bool) {
	if clientHasBrowserHandoffCookies(client) && strings.TrimSpace(proxyURL) != "" {
		return "", false
	}
	return proxyURL, disableSystemProxy
}

// browserHandoffOriginTarget is the primary stream URL the playback session
// opens upstream: the fusion video leg when present, the stream URL otherwise.
func browserHandoffOriginTarget(ch model.Channel) string {
	raw := strings.TrimSpace(ch[model.KeyFusionVideo])
	if raw == "" {
		raw = strings.TrimSpace(ch[model.KeyURL])
	}
	return raw
}

func browserHandoffTargetHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Hostname()
}

// browserCookieStoreTreatsUnsetSameSiteAsNone is true on macOS/darwin, where
// Foundation's NSHTTPCookie.sameSitePolicy is nil for both omitted SameSite
// and SameSite=None, causing MyGo to export both as "none" regardless of
// Secure. Failing closed to SameSiteDefaultMode (Lax-by-default) on snapshot
// import prevents omitted-SameSite Secure cookies from being promoted to
// cross-site SameSite=None while keeping same-site HTTP/HTTPS playback valid.
var browserCookieStoreTreatsUnsetSameSiteAsNone = runtime.GOOS == "darwin"

// browserPlaybackCookieOf converts a session cookie to the handoff form,
// rejecting anything that could not be sent safely as a request cookie or that
// violates RFC 6265bis __Secure- / __Host- prefix or SameSite=None; Secure
// invariants. MyGo marks a domain cookie with a leading dot, so the flag is
// kept apart from the canonical domain the cookie is keyed by.
func browserPlaybackCookieOf(c mygo.Cookie) (browserPlaybackCookie, bool) {
	if !browserCookieHeaderPairSafe(c.Name, c.Value) {
		return browserPlaybackCookie{}, false
	}
	domain := strings.ToLower(strings.TrimSpace(c.Domain))
	if domain == "" {
		return browserPlaybackCookie{}, false
	}
	hostOnly := !strings.HasPrefix(domain, ".")
	domain = strings.TrimPrefix(domain, ".")
	if domain == "" {
		return browserPlaybackCookie{}, false
	}
	rawPath := strings.TrimSpace(c.Path)
	path := rawPath
	if path == "" {
		path = "/"
	} else if path[0] != '/' {
		return browserPlaybackCookie{}, false
	}
	sameSite := browserCookieSameSiteOf(c.SameSite)
	if sameSite == http.SameSiteNoneMode {
		if browserCookieStoreTreatsUnsetSameSiteAsNone {
			sameSite = http.SameSiteDefaultMode
		} else if !c.Secure {
			return browserPlaybackCookie{}, false
		}
	}
	if browserCookieHasPrefix(c.Name, "__Secure-") && !c.Secure {
		return browserPlaybackCookie{}, false
	}
	if browserCookieHasPrefix(c.Name, "__Host-") {
		if !c.Secure || !hostOnly || rawPath != "/" {
			return browserPlaybackCookie{}, false
		}
	}
	return browserPlaybackCookie{
		Name:     c.Name,
		Value:    c.Value,
		Domain:   domain,
		Path:     path,
		Expires:  c.Expires,
		Secure:   c.Secure,
		HttpOnly: c.HTTPOnly,
		SameSite: sameSite,
		hostOnly: hostOnly,
	}, true
}

// browserCookieHeaderPairSafe rejects a cookie name or value that would corrupt the header line.
func browserCookieHeaderPairSafe(name, value string) bool {
	if name == "" || strings.ContainsAny(name, "=;, \t\r\n") {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || r == ';' {
			return false
		}
	}
	return true
}

// browserHandoffCookieURLs lists the playback URLs whose session cookies can
// travel with a handoff: the stream itself and a fusion companion. Each URL is
// read separately, so the union keeps every cookie's own path and host scope.
func browserHandoffCookieURLs(ch model.Channel) []string {
	var out []string
	seen := make(map[string]struct{}, 3)
	for _, raw := range []string{ch[model.KeyURL], ch[model.KeyFusionVideo], ch[model.KeyFusionAudio]} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			continue
		}
		key := u.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}

// browserHandoffCookieQueryDomain returns the registrable domain (eTLD+1) to
// query the browser cookie store with so both host-only cookies on host and
// parent-domain cookies covering host (including cookies scoped to sibling or
// segment paths such as /segments/) are returned for per-host filtering.
func browserHandoffCookieQueryDomain(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || net.ParseIP(host) != nil {
		return host
	}
	if etld, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil && etld != "" {
		return etld
	}
	return host
}

// browserPlaybackHandoffCookies reads the session's destination-scoped cookies
// for a handoff, including cookies scoped to child or sibling paths on the same
// playback host (for example an HLS manifest at /manifest/live.m3u8 whose
// segments under /segments/ require a Path=/segments/ cookie). Each cookie keeps
// its RFC 6265 domain, path, and Secure attributes in browserPlaybackCookieJar,
// and cookies whose domain scope does not cover any handoff URL host are never
// imported. The lookup is synchronous on MyGo's cookie store; callers run it off
// the UI thread.
func browserPlaybackHandoffCookies(ch model.Channel) []mygo.Cookie {
	urls := browserHandoffCookieURLs(ch)
	if len(urls) == 0 {
		return nil
	}
	hosts := make([]string, 0, len(urls))
	seenHosts := make(map[string]struct{}, len(urls))
	queryDomains := make([]string, 0, len(urls))
	seenDomains := make(map[string]struct{}, len(urls))
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if host == "" {
			continue
		}
		if _, ok := seenHosts[host]; !ok {
			seenHosts[host] = struct{}{}
			hosts = append(hosts, host)
		}
		qd := browserHandoffCookieQueryDomain(host)
		if qd == "" {
			continue
		}
		if _, ok := seenDomains[qd]; !ok {
			seenDomains[qd] = struct{}{}
			queryDomains = append(queryDomains, qd)
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	matchesAnyHost := func(cookie browserPlaybackCookie) bool {
		for _, h := range hosts {
			if cookie.matchesHost(h) {
				return true
			}
		}
		return false
	}
	now := time.Now()
	var out []mygo.Cookie
	seen := make(map[string]struct{})
	for _, qd := range queryDomains {
		cookies, err := browserListSessionCookies(mygo.CookieFilter{Domain: qd})
		if err != nil {
			continue
		}
		for _, c := range cookies {
			cookie, ok := browserPlaybackCookieOf(c)
			if !ok || cookie.expired(now) || !matchesAnyHost(cookie) {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(c.Domain)) + "\x00" + cookie.normalizedPath() + "\x00" + c.Name + "\x00" + c.Value
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, c)
			if len(out) >= browserPlaybackCookieLimit {
				return out
			}
		}
	}
	return out
}

// browserHandoffChannelKey identifies the playback a handoff jar belongs to.
func browserHandoffChannelKey(ch model.Channel) string {
	return strings.TrimSpace(ch[model.KeyURL]) + "\x00" + strings.TrimSpace(ch[model.KeyFusionAudio])
}

// setBrowserHandoffCookies stores the ephemeral cookie jar of the playback
// launched from the built-in browser. It lives only in memory: it is never
// written into the channel, the playback history or a backup. Registration
// binds the jar to the exact channel identity that captured it, so an open of a
// distinct channel sharing the stream URL can never claim it.
func (a *app) setBrowserHandoffCookies(ch model.Channel, jar *browserPlaybackCookieJar) {
	a.registerBrowserHandoffCookies(ch, jar)
}

func (a *app) clearBrowserHandoffCookies() {
	ex := a.playerExtra()
	ex.browserCookies, ex.browserCookieKey = nil, ""
}

func browserHandoffChannelIdentity(ch model.Channel) string {
	if ch == nil {
		return ""
	}
	return strings.Join([]string{
		ch.EntryID(),
		ch.Key(),
		strings.TrimSpace(ch[model.KeyGroupTitle]),
		ch.URL(),
		strings.TrimSpace(ch[model.KeyFusionAudio]),
	}, "\x00")
}

func (a *app) registerBrowserHandoffCookies(ch model.Channel, jar *browserPlaybackCookieJar) {
	ex := a.playerExtra()
	ex.browserCookies, ex.browserCookieKey = jar, browserHandoffChannelKey(ch)
	ex.browserCookieRegJar = jar
	ex.browserCookieRegIdentity = browserHandoffChannelIdentity(ch)
}

func (a *app) bindPendingBrowserHandoffCookies(ch model.Channel) {
	ex := a.playerExtra()
	jar := ex.browserCookies
	if jar == nil || ex.browserCookieSeen == jar || ex.browserCookieRegJar == jar {
		return
	}
	if ex.browserCookieKey == "" || ex.browserCookieKey != browserHandoffChannelKey(ch) {
		return
	}
	ex.browserCookieRegJar = jar
	ex.browserCookieRegIdentity = browserHandoffChannelIdentity(ch)
}

func (a *app) claimBrowserHandoffCookiesForOpen(ch model.Channel) {
	ex := a.playerExtra()
	jar, key := ex.browserCookies, ex.browserCookieKey
	if jar == nil {
		return
	}
	if ex.browserCookieRegJar != jar {
		ex.browserCookieRegJar = nil
		ex.browserCookieRegIdentity = ""
	}
	if ex.browserCookieSeen == jar || key == "" || key != browserHandoffChannelKey(ch) {
		a.dropBrowserHandoffCookiesForChannelChange()
		return
	}
	identity := browserHandoffChannelIdentity(ch)
	if ex.browserCookieRegIdentity != "" && ex.browserCookieRegIdentity != identity {
		a.dropBrowserHandoffCookiesForChannelChange()
		return
	}
	ex.browserCookieSeen = jar
	ex.browserCookieIdentity = identity
}

func (a *app) dropBrowserHandoffCookiesForChannelChange() {
	a.clearBrowserHandoffCookies()
	ex := a.playerExtra()
	ex.browserCookieIdentity = ""
	ex.browserCookieRegJar = nil
	ex.browserCookieRegIdentity = ""
}

// browserHandoffCookieJarFor returns the ephemeral jar when it belongs to ch.
func (a *app) browserHandoffCookieJarFor(ch model.Channel) *browserPlaybackCookieJar {
	ex := a.playerExtra()
	if ex.browserCookies == nil || ex.browserCookieKey == "" {
		return nil
	}
	if ex.browserCookieKey != browserHandoffChannelKey(ch) {
		return nil
	}
	return ex.browserCookies
}

// browserPlaybackTicket identifies one Play action of the built-in browser.
// The cookie lookup that precedes a handoff may pump UI events, so the ticket
// records the launch sequence, the app's playback intent and the source page's
// state; the handoff opens only while all of them are still current. The view
// and document generations pin the exact page the user clicked Play on: a
// commit that replaces the document (a native Back to about:blank included)
// grows navGen without touching stopGen, so both have to be checked.
type browserPlaybackTicket struct {
	seq       uint64
	intentGen uint64
	tab       *browserTab
	view      *mygo.WebView
	viewGen   uint64
	navGen    uint64
	stopGen   uint64
	hadView   bool
	cookieCtx browserCookieContext
	// muteToken ties this handoff to the tab's automatic mute while its
	// playback outcome is still unknown. Overlapping handoffs share the mute,
	// and a failed one is rolled back only once the last pending token failed
	// and no manual toggle (muteGen) superseded it.
	muteToken uint64
}

// ticketCurrentLocked reports whether a Play ticket's source page is still the
// tab's current document: the same active tab and Play sequence, view
// generation, navigation generation and stop epoch. st.mu must be held.
func (st *browserWindowState) ticketCurrentLocked(ticket browserPlaybackTicket) bool {
	tab := ticket.tab
	if tab == nil || st.closed || st.browserPlaySeq != ticket.seq || st.activeTabLocked() != tab {
		return false
	}
	if tab.navGen != ticket.navGen || tab.stopGen != ticket.stopGen {
		return false
	}
	if ticket.hadView {
		return st.viewCurrentLocked(tab, ticket.view, ticket.viewGen)
	}
	return tab.webView == nil && tab.viewGen == ticket.viewGen
}

// browserHandoffBuiltinSelected mirrors the routing in
// openPlayerChannelWithProvenance: a sniffed channel opens in an external
// player only when IINA is selected, the channel is not fusion, it carries no
// headers an external player cannot receive, the routing gate's proxy policy
// does not keep it on the built-in player, and a dispatcher can offload the
// launch. Every other route lands in the built-in player, where the ephemeral
// session cookies can actually be used.
func (a *app) browserHandoffBuiltinSelected(ch model.Channel) bool {
	if a.settings.defaultPlayer != "IINA" {
		return true
	}
	if isSplitFusionChannel(ch) {
		return true
	}
	if strings.TrimSpace(ch[model.KeyForceBuiltinPlayer]) == "1" {
		return true
	}
	if !a.hasDispatcher() {
		return true
	}
	if strings.TrimSpace(ch.URL()) == "" {
		return true
	}
	if a.externalLaunchHeaderError(nil, ch) != nil {
		return true
	}
	// A channel the proxy policy blocks from an external launch (a valid
	// channel/config/global proxy, or one that fails closed) is routed to the
	// built-in player, so the handoff must stay there and keep its cookies.
	return a.canLaunchExternalWithProxy(nil, ch) != nil
}

// browserPlayStream hands one sniffed stream to kankan's player with its page context.
// The source tab's session cookies travel only as ephemeral playback state; they are never
// written into the channel that the playback history and the backup export persist.
//
// It mutes the active browser tab so the webpage and kankan's player never play double audio.
// The page only has to stay muted while something else plays: when the built-in player takes the
// channel and fails synchronously, the tab's previous audio state is restored. An external
// launch is asynchronous and cannot be confirmed here, so its mute stays: an extra mute is
// silent, while unmuting too early would double the audio. The mute happens only after the
// handoff is validated, so a Play action superseded during its cookie lookup changes nothing.
func (a *app) browserPlayStream(stream browser.SniffedStream) {
	var st *browserWindowState
	if v, ok := browserStates.Load(a); ok {
		st, _ = v.(*browserWindowState)
	}
	ticket := browserPlaybackTicket{intentGen: a.playbackIntentGen.Load()}
	var tabURL string
	if st != nil {
		st.mu.Lock()
		st.browserPlaySeq++
		ticket.seq = st.browserPlaySeq
		if tab := st.activeTabLocked(); tab != nil {
			ticket.tab = tab
			ticket.view = tab.webView
			ticket.viewGen, ticket.navGen, ticket.stopGen = tab.viewGen, tab.navGen, tab.stopGen
			ticket.hadView = tab.webView != nil
			if tab.committedURL != "" {
				tabURL = tab.committedURL
			} else {
				tabURL = tab.url
			}
		}
		st.mu.Unlock()
	}
	ch := a.browserChannelFromStream(stream)
	ticket.cookieCtx = browserHandoffCookieContext(stream, tabURL, ch)
	// A page's Referer/UA already force the built-in player, because an external
	// player cannot carry custom headers. Cookie attachment follows the routing
	// that will actually run, so a headerless stream the built-in player takes
	// still receives the page's session cookies.
	if ch[model.KeyHTTPHeader] != "" || ch[model.KeyHTTPReferrer] != "" || ch[model.KeyHTTPUserAgent] != "" ||
		ch[model.KeyFusionAudio] != "" || ch[model.KeyFusionVideo] != "" {
		ch[model.KeyForceBuiltinPlayer] = "1"
	}
	if !a.browserHandoffBuiltinSelected(ch) {
		// An external launch takes only the URL, so the session cookies are read
		// only if the launch fails and the router falls back to the built-in
		// player: that fallback still needs the page's authenticated session.
		a.finishBrowserPlaybackHandoff(st, ticket, ch, nil, true)
		return
	}
	if len(browserHandoffCookieURLs(ch)) == 0 {
		a.finishBrowserPlaybackHandoff(st, ticket, ch, nil, false)
		return
	}
	lookup := func() []mygo.Cookie { return browserPlaybackHandoffCookies(ch) }
	if a.hasDispatcher() {
		// The cookie store is read off the UI thread: MyGo's cookie lookup may
		// pump UI events, and a re-entrant Play action must not let an older
		// handoff replace the newer one.
		go func() {
			cookies := lookup()
			a.dispatchUI(changeBrowserPage|changeBrowserTabs, func() {
				a.finishBrowserPlaybackHandoff(st, ticket, ch, cookies, false)
			})
		}()
		return
	}
	a.finishBrowserPlaybackHandoff(st, ticket, ch, lookup(), false)
}

// finishBrowserPlaybackHandoff validates one Play action after its cookie
// lookup and then mutes the source tab and opens the channel. A newer Play
// action, a new launch intent, or a source page that navigated, reloaded,
// committed another document (a native Back to about:blank included) or lost
// the active tab makes the handoff stale: it must neither mute the tab nor
// open playback.
//
// external tells that routing picked the external player. Its session cookies
// are then looked up only if the launch fails and the built-in fallback takes
// the channel, and a routing rejection unmutes the tab again.
func (a *app) finishBrowserPlaybackHandoff(st *browserWindowState, ticket browserPlaybackTicket, ch model.Channel, cookies []mygo.Cookie, external bool) {
	if a.playbackIntentGen.Load() != ticket.intentGen {
		return
	}
	live := false
	if ticket.tab != nil && st != nil {
		st.mu.Lock()
		current := st.ticketCurrentLocked(ticket)
		if current {
			live = ticket.tab.webView != nil
		}
		var muteView *mygo.WebView
		if current && live {
			if !ticket.tab.muted {
				// The mute belongs to the exact view the ticket validated,
				// applied under the same lock: a replaced view must never be
				// muted in its place. The mute generation is recorded so a
				// rollback only reverts this automatic mute, not a manual
				// toggle that follows it.
				ticket.tab.muted = true
				ticket.tab.handoffMuteOwned = true
				ticket.tab.handoffMuteGen = ticket.tab.muteGen
				muteView = ticket.view
			}
			// The handoff's playback takes over the page's audio, so it relies
			// on the tab's automatic mute until its outcome is known. Registering
			// a token lets overlapping handoffs share the mute: it is rolled
			// back only after the last pending one failed before anything
			// played, and a manual toggle (which clears the ownership) wins.
			if ticket.tab.muted && ticket.tab.handoffMuteOwned &&
				ticket.tab.handoffMuteGen == ticket.tab.muteGen {
				st.handoffMuteSeq++
				ticket.muteToken = st.handoffMuteSeq
				if ticket.tab.handoffMutePending == nil {
					ticket.tab.handoffMutePending = make(map[uint64]struct{})
				}
				ticket.tab.handoffMutePending[ticket.muteToken] = struct{}{}
			}
		}
		st.mu.Unlock()
		if !current {
			return
		}
		if muteView != nil {
			browserSetViewMuted(muteView, true)
		}
	}
	a.clearBrowserHandoffCookies()
	if !external && len(browserHandoffCookieURLs(ch)) > 0 {
		// Always register the ephemeral handoff jar for HTTP(S) handoffs—even
		// when the initial snapshot is empty or fully filtered—so playback
		// response Set-Cookie headers stay governed by the handoff's SameSite,
		// prefix, and Secure-overwrite policy instead of falling back to the
		// relay's ordinary jar.
		a.setBrowserHandoffCookies(ch, newBrowserPlaybackCookieJarWithContext(cookies, ticket.cookieCtx))
	}
	loadReqID := a.player.loadReqID
	var attempt *browserHandoffLaunchAttempt
	var accepted bool
	if external && ticket.tab != nil && st != nil {
		// The external launcher runs after the primary handoff was validated.
		// If it fails, the router falls back to the built-in player, which has
		// to receive the page's session cookies. A synchronous launch installs
		// them right here; an offloaded one hands them to the router's single
		// fallback callback, which validates every guard before it opens.
		attempt = &browserHandoffLaunchAttempt{}
		offloads := a.externalLaunchOffloads(player.ExternalIINA)
		restore := a.instrumentBrowserHandoffLauncher(func(base func(player.ExternalPlayerKind, string) error, kind player.ExternalPlayerKind, target string) error {
			attempt.begin()
			err := base(kind, target)
			attempt.end(err)
			if err != nil {
				if offloads {
					// The cookie store is read where the launcher runs, off the
					// UI thread; the fallback callback consumes this snapshot.
					attempt.prepareFallback(newBrowserPlaybackCookieJarWithContext(browserPlaybackHandoffCookies(ch), ticket.cookieCtx), err)
				} else {
					a.attachBrowserHandoffCookiesAfterLaunchFailure(st, ticket, ch, loadReqID)
				}
			} else {
				// The external player took the channel: the mute stays, and the
				// automatic ownership is settled so no later failure can undo it.
				a.resolveBrowserHandoffMute(st, ticket, false)
			}
			return err
		})
		var restoreFallback func()
		if offloads {
			restoreFallback = a.installBrowserHandoffRouterFallback(st, ticket, ch, attempt)
		}
		accepted = a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
		if restoreFallback != nil {
			restoreFallback()
		}
		restore()
	} else {
		accepted = a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	}
	if ticket.muteToken == 0 {
		return
	}
	if !accepted {
		// The router rejected the Play before either player opened: the mute
		// was applied for a playback that does not exist. This is the only
		// resolution a synchronous rejection gets, offloaded or not.
		a.resolveBrowserHandoffMute(st, ticket, true)
		return
	}
	if external {
		if a.externalLaunchOffloads(player.ExternalIINA) {
			// The offloaded launcher, or the router's single fallback callback
			// it hands the failure to, owns this token and validates the
			// ticket, intent, routing sequence, load and store epoch first.
			// Only a router that took the built-in player instead of spawning
			// the launch (a policy fallthrough the mirror did not predict) has
			// a synchronous load this token must settle from.
			if !attempt.attempted() && a.player.loadReqID != loadReqID {
				a.settleBrowserHandoffMuteAfterOpen(st, ticket, loadReqID)
			}
			return
		}
		if attempt != nil && attempt.attempted() && attempt.launchErr() == nil {
			// The synchronous external launch took the channel; its wrapper
			// already resolved the token as a success.
			return
		}
		// The launch failed synchronously and routing fell through to the
		// built-in player: settle from the load that call started.
		a.settleBrowserHandoffMuteAfterOpen(st, ticket, loadReqID)
		return
	}
	a.settleBrowserHandoffMuteAfterOpen(st, ticket, loadReqID)
}

// resolveBrowserHandoffMute finalizes one handoff's interest in the tab's
// automatic mute once its playback outcome is known. Every handoff that muted
// the tab, or joined a mute another handoff applied, holds a token; the mute is
// rolled back only when the last pending token failed, the automatic mute
// still belongs to the handoffs (no manual toggle moved muteGen), and the
// ticket's view still shows the tab. A successful playback keeps the mute and
// turns it into plain tab state that a later failure must not undo.
//
// Only a token that is still pending may change the tab's mute bookkeeping: a
// token a manual toggle removed belongs to a mute that no longer exists, and
// its late outcome must never clear a newer handoff's ownership.
func (a *app) resolveBrowserHandoffMute(st *browserWindowState, ticket browserPlaybackTicket, failed bool) {
	if st == nil || ticket.muteToken == 0 || ticket.tab == nil {
		return
	}
	st.mu.Lock()
	tab := ticket.tab
	if _, ok := tab.handoffMutePending[ticket.muteToken]; !ok {
		st.mu.Unlock()
		return
	}
	delete(tab.handoffMutePending, ticket.muteToken)
	var wv *mygo.WebView
	if !failed {
		tab.handoffMuteOwned = false
	} else if len(tab.handoffMutePending) == 0 && tab.handoffMuteOwned &&
		tab.handoffMuteGen == tab.muteGen && tab.muted &&
		st.viewCurrentLocked(tab, ticket.view, ticket.viewGen) {
		tab.muted = false
		tab.handoffMuteOwned = false
		wv = ticket.view
	}
	st.mu.Unlock()
	if wv != nil {
		browserSetViewMuted(wv, false)
	}
}

// browserHandoffLaunchAttempt records whether the external launch of a
// browser handoff started, how it ended, and (for an offloaded launch) the
// cookie jar its built-in fallback must receive. The launcher may run on an
// offloaded goroutine, so the fields are read and written under mu.
type browserHandoffLaunchAttempt struct {
	mu       sync.Mutex
	started  bool
	err      error
	jar      *browserPlaybackCookieJar
	prepared bool
}

func (p *browserHandoffLaunchAttempt) begin() {
	p.mu.Lock()
	p.started = true
	p.mu.Unlock()
}

func (p *browserHandoffLaunchAttempt) end(err error) {
	p.mu.Lock()
	p.err = err
	p.mu.Unlock()
}

func (p *browserHandoffLaunchAttempt) attempted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started
}

func (p *browserHandoffLaunchAttempt) launchErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// prepareFallback stores the failed launch's built-in fallback snapshot: the
// page's session cookies, read where the launcher ran (off the UI thread), and
// the launch error the fallback reports.
func (p *browserHandoffLaunchAttempt) prepareFallback(jar *browserPlaybackCookieJar, err error) {
	p.mu.Lock()
	p.jar, p.err, p.prepared = jar, err, true
	p.mu.Unlock()
}

func (p *browserHandoffLaunchAttempt) fallback() (jar *browserPlaybackCookieJar, err error, prepared bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.jar, p.err, p.prepared
}

// browserHandoffRouterFallback owns the built-in fallback of one offloaded
// external launch. The router calls it on the UI thread with its launch outcome
// and its own validation values instead of opening the fallback itself, so
// exactly one callback validates the browser ticket, playback intent, router
// sequence, load and store epoch before claiming cookies or opening playback.
type browserHandoffRouterFallback func(launchErr error, routerSeq, spawnLoadReqID, storeEpoch uint64)

// instrumentBrowserHandoffLauncher replaces whichever external launcher the
// routing call will use with the wrapper and returns a function restoring it.
// The routing call reads the launcher synchronously on the UI thread (an
// offloaded launch captures the function it returns), so the replacement never
// outlives the call.
func (a *app) instrumentBrowserHandoffLauncher(wrap func(base func(player.ExternalPlayerKind, string) error, kind player.ExternalPlayerKind, target string) error) func() {
	if base := a.testLaunchExternalPlayer; base != nil {
		a.testLaunchExternalPlayer = func(kind player.ExternalPlayerKind, target string) error {
			return wrap(base, kind, target)
		}
		return func() { a.testLaunchExternalPlayer = base }
	}
	ex := a.playerExtra()
	prev := ex.testOffloadedExternalLaunch
	base := prev
	if base == nil {
		base = player.LaunchExternalPlayer
	}
	ex.testOffloadedExternalLaunch = func(kind player.ExternalPlayerKind, target string) error {
		return wrap(base, kind, target)
	}
	return func() { ex.testOffloadedExternalLaunch = prev }
}

// installBrowserHandoffRouterFallback makes this handoff the single owner of
// the routing call's offloaded fallback, and returns a function restoring the
// previous owner. The router reads the owner synchronously while it spawns the
// launch, exactly like the launcher wrapper above.
func (a *app) installBrowserHandoffRouterFallback(st *browserWindowState, ticket browserPlaybackTicket, ch model.Channel, attempt *browserHandoffLaunchAttempt) func() {
	ex := a.playerExtra()
	prev := ex.browserHandoffFallback
	ex.browserHandoffFallback = func(launchErr error, routerSeq, spawnLoadReqID, storeEpoch uint64) {
		a.finishBrowserHandoffRouterFallback(st, ticket, ch, attempt, launchErr, routerSeq, spawnLoadReqID, storeEpoch)
	}
	return func() { ex.browserHandoffFallback = prev }
}

// finishBrowserHandoffRouterFallback is the router's single fallback callback
// for an offloaded browser handoff. It validates every guard together — the
// store epoch, the router's launch sequence and load, the playback intent that
// routing claimed and the browser ticket — before it claims the page's cookies
// or opens the built-in player. A failed guard resolves the mute token instead.
func (a *app) finishBrowserHandoffRouterFallback(st *browserWindowState, ticket browserPlaybackTicket, ch model.Channel, attempt *browserHandoffLaunchAttempt, launchErr error, routerSeq, spawnLoadReqID, storeEpoch uint64) {
	ex := a.playerExtra()
	jar, preparedErr, prepared := attempt.fallback()
	valid := prepared &&
		a.storeEpoch.Load() == storeEpoch &&
		a.player.loadReqID == spawnLoadReqID &&
		ex.externalHandoffSeq == routerSeq &&
		a.playbackIntentGen.Load() == ticket.intentGen+1 &&
		a.browserHandoffTicketCurrent(st, ticket)
	if !valid {
		a.resolveBrowserHandoffMute(st, ticket, true)
		return
	}
	if launchErr == nil {
		launchErr = preparedErr
	}
	if jar != nil && len(browserHandoffCookieURLs(ch)) > 0 {
		a.setBrowserHandoffCookies(ch, jar)
	}
	if launchErr != nil {
		a.setNotice(i18n.T(a.settings.language, "唤起 IINA 失败，已回退内置播放器：")+launchErr.Error(), true)
	}
	a.openPlayerChannelBuiltin("", ch, []model.Channel{ch}, nil, 0, true, nil, false, playerStartPoint{})
	a.settleBrowserHandoffMuteAfterOpen(st, ticket, spawnLoadReqID)
}

// browserHandoffTicketCurrent reports whether the ticket's source page still
// shows the tab, under st.mu like every other ticket check.
func (a *app) browserHandoffTicketCurrent(st *browserWindowState, ticket browserPlaybackTicket) bool {
	if st == nil || ticket.tab == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.ticketCurrentLocked(ticket)
}

// settleBrowserHandoffMuteAfterOpen finalizes a handoff token from the
// built-in open that just ran. A router rejection (the load never moved) or a
// synchronous terminal failure gives the page its audio back now; an accepted
// load keeps the token pending until that exact load confirms startup (the mute
// then becomes plain tab state) or fails terminally.
func (a *app) settleBrowserHandoffMuteAfterOpen(st *browserWindowState, ticket browserPlaybackTicket, spawnLoadReqID uint64) {
	if ticket.muteToken == 0 {
		return
	}
	loadID := a.player.loadReqID
	if loadID == spawnLoadReqID || strings.TrimSpace(a.player.loadErr) != "" {
		a.resolveBrowserHandoffMute(st, ticket, true)
		return
	}
	if a.browserHandoffLoadConfirmed(loadID) {
		// The accepted load confirmed startup inside the open call itself,
		// before this token was registered to wait for it.
		a.resolveBrowserHandoffMute(st, ticket, false)
		return
	}
	a.waitBrowserHandoffMuteForLoad(st, ticket, loadID)
}

// markBrowserHandoffLoadStarted records the player load that confirmed startup.
func (a *app) markBrowserHandoffLoadStarted(loadReqID uint64) {
	ex := a.playerExtra()
	ex.browserHandoffMuteMu.Lock()
	ex.browserHandoffLoadStarted = loadReqID
	ex.browserHandoffMuteMu.Unlock()
}

// browserHandoffLoadConfirmed reports whether loadReqID already confirmed
// startup.
func (a *app) browserHandoffLoadConfirmed(loadReqID uint64) bool {
	if loadReqID == 0 {
		return false
	}
	ex := a.playerExtra()
	ex.browserHandoffMuteMu.Lock()
	defer ex.browserHandoffMuteMu.Unlock()
	return ex.browserHandoffLoadStarted == loadReqID
}

// confirmBrowserHandoffLoadStarted reports a player load that confirmed
// startup: handoff tokens waiting on it keep the tab's mute as plain state, and
// a token registered right after a synchronous attach resolves as a success.
func (a *app) confirmBrowserHandoffLoadStarted(reqID uint64) {
	if reqID == 0 || reqID != a.player.loadReqID {
		return
	}
	a.markBrowserHandoffLoadStarted(reqID)
	a.resolveBrowserHandoffMuteForLoad(reqID, false)
}

// browserHandoffMuteWait ties a pending handoff mute token to the player load
// whose startup or terminal failure resolves it.
type browserHandoffMuteWait struct {
	loadReqID uint64
	resolve   func(failed bool)
}

// waitBrowserHandoffMuteForLoad keeps ticket's mute token pending until the
// player reports the load's outcome. Registration happens on the UI thread.
func (a *app) waitBrowserHandoffMuteForLoad(st *browserWindowState, ticket browserPlaybackTicket, loadReqID uint64) {
	if st == nil || ticket.muteToken == 0 || loadReqID == 0 {
		return
	}
	ex := a.playerExtra()
	wait := browserHandoffMuteWait{
		loadReqID: loadReqID,
		resolve:   func(failed bool) { a.resolveBrowserHandoffMute(st, ticket, failed) },
	}
	ex.browserHandoffMuteMu.Lock()
	ex.browserHandoffMuteWaits = append(ex.browserHandoffMuteWaits, wait)
	ex.browserHandoffMuteMu.Unlock()
}

// resolveBrowserHandoffMuteForLoad finalizes every handoff token waiting on
// loadReqID. Startup confirmation passes failed=false, keeping the mute as
// plain tab state; a terminal failure or a superseded load passes true so the
// last pending token rolls the automatic mute back.
func (a *app) resolveBrowserHandoffMuteForLoad(loadReqID uint64, failed bool) {
	if loadReqID == 0 {
		return
	}
	ex := a.playerExtra()
	ex.browserHandoffMuteMu.Lock()
	var run []func(bool)
	kept := ex.browserHandoffMuteWaits[:0]
	for _, wait := range ex.browserHandoffMuteWaits {
		if wait.loadReqID == loadReqID {
			run = append(run, wait.resolve)
			continue
		}
		kept = append(kept, wait)
	}
	for i := len(kept); i < len(ex.browserHandoffMuteWaits); i++ {
		ex.browserHandoffMuteWaits[i] = browserHandoffMuteWait{}
	}
	ex.browserHandoffMuteWaits = kept
	ex.browserHandoffMuteMu.Unlock()
	// Resolution may unmute the page, a UI-owned change: run it outside the
	// wait registry's lock.
	for _, resolve := range run {
		resolve(failed)
	}
}

// attachBrowserHandoffCookiesAfterLaunchFailure installs the source page's
// session cookies for the built-in fallback that follows a failed synchronous
// external launch. The router falls through to that fallback right after the
// launcher returns, so the jar must be installed now; the fallback load's
// outcome settles the handoff's automatic mute. Both the handoff ticket and the
// playback intent the launch owns are validated before the jar is claimed, so a
// superseded Play never receives it.
func (a *app) attachBrowserHandoffCookiesAfterLaunchFailure(st *browserWindowState, ticket browserPlaybackTicket, ch model.Channel, spawnLoadReqID uint64) {
	// The routing call that started this launch claimed exactly one playback
	// intent when it began: openPlayerChannelWithProvenance records the user's
	// Play before it picks a player, and no other claim runs before the
	// launcher. The launch therefore owns the generation after the one the
	// ticket captured. A later generation belongs to a newer playback, and the
	// failed launch must never attach its cookies to that one.
	owned := ticket.intentGen + 1
	dropped := func() bool {
		if a.playbackIntentGen.Load() != owned {
			return true
		}
		st.mu.Lock()
		current := st.ticketCurrentLocked(ticket)
		st.mu.Unlock()
		return !current
	}
	if dropped() {
		a.resolveBrowserHandoffMute(st, ticket, true)
		return
	}
	jar := newBrowserPlaybackCookieJarWithContext(browserPlaybackHandoffCookies(ch), ticket.cookieCtx)
	// The same load sequence the router's fallback checks: once it moved,
	// another playback opened and the fallback that follows would be dropped.
	if a.playbackIntentGen.Load() != owned || a.player.loadReqID != spawnLoadReqID || dropped() {
		a.resolveBrowserHandoffMute(st, ticket, true)
		return
	}
	if jar != nil && len(browserHandoffCookieURLs(ch)) > 0 {
		a.setBrowserHandoffCookies(ch, jar)
	}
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
	if a.storeRestorePending.Load() {
		a.browserCreatingConfig = false
		a.browserPendingAdds = nil
		return errors.New(tr("正在导入..."))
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
	if a.storeRestorePending.Load() {
		return errors.New(i18n.T(a.settings.language, "正在导入..."))
	}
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

func browserPresetAccent(id string) s.Color {
	switch id {
	case "bilibili":
		return s.Hex("#FB7299")
	case "tencent-video":
		return s.Hex("#FF7A45")
	case "iqiyi":
		return s.Hex("#21C55D")
	case "youku":
		return s.Hex("#2F80ED")
	case "mgtv":
		return s.Hex("#FF6A00")
	case "cctv":
		return s.Hex("#D93025")
	case "ixigua":
		return s.Hex("#F25C05")
	case "douyin":
		return s.Hex("#FE2C55")
	case "xiaohongshu":
		return s.Hex("#FF2442")
	default:
		return s.Hex("#6B7280")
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

// browserEscape is shared by the window and any focused inputs that consume Escape.
// It closes Find first, then the UA popover and the clear confirmation, then the
// open drawer.
func (a *app) browserEscape(st *browserWindowState) bool {
	st.mu.Lock()
	findOpen := st.findOpen
	uaOpen := st.uaPopoverOpen
	clearConfirm := st.historyClearConfirm
	if !findOpen {
		if uaOpen {
			st.uaPopoverOpen = false
			st.uaDraftErr = ""
		} else if clearConfirm {
			st.historyClearConfirm = false
		}
	}
	st.mu.Unlock()
	if findOpen {
		a.browserCloseFind(st)
		return true
	}
	if uaOpen || clearConfirm {
		st.syncDrawerSignals()
		return true
	}
	if st.showBookmarks || st.showSniffer || st.showHistory {
		wasHistory := st.showHistory
		st.setShowBookmarks(false)
		st.setShowSniffer(false)
		st.setShowHistory(false)
		if wasHistory {
			if tab := st.activeTab(); tab != nil {
				browserFocusView(tab.webView)
			}
		}
		return true
	}
	return false
}

func (a *app) browserEscapeOrStop(st *browserWindowState) {
	if !a.browserEscape(st) {
		if tab := st.activeTab(); tab != nil && tab.loading {
			a.browserStopLoading(st, tab)
		}
	}
}

func browserShortcutTooltip(lang, goos, label, key string, shift bool) string {
	chord := "Ctrl+" + key
	if shift {
		chord = "Ctrl+Shift+" + key
	}
	if goos == "darwin" {
		chord = "⌘" + key
		if shift {
			chord = "⇧" + chord
		}
	}
	return label + " (" + i18n.IsolateDisplayLTR(i18n.ResolveLanguage(lang), chord) + ")"
}

func browserDisplayUA(lang, ua string) string {
	if ua == "" {
		return i18n.T(lang, "跟随系统默认")
	}
	return i18n.IsolateDisplayLTR(i18n.ResolveLanguage(lang), ua)
}

// Rendering.

// browserTabUI is the retained projection of one browser tab. Its signals are
// keyed by tab ID and live as long as the tab: switching tabs hides a tab's
// native WebView without tearing it down or rebuilding its signal bindings.
type browserTabUI struct {
	title        *ui.Signal[string]
	address      *ui.Signal[string]
	pageURL      *ui.Signal[string]
	loading      *ui.Signal[bool]
	muted        *ui.Signal[bool]
	canGoBack    *ui.Signal[bool]
	canGoForward *ui.Signal[bool]
	zoom         *ui.Signal[float64]
	bookmarked   *ui.Signal[bool]
	attachErr    *ui.Signal[string]
	stopped      *ui.Signal[bool]
	hasView      *ui.Signal[bool]
	hovered      *ui.Signal[bool]
}

type browserTabUIInit struct {
	title, address, pageURL, attachErr                                    string
	loading, muted, canGoBack, canGoForward, bookmarked, stopped, hasView bool
	zoom                                                                  float64
}

func newBrowserTabUI(init browserTabUIInit) *browserTabUI {
	return &browserTabUI{
		title:        ui.NewSignal(init.title),
		address:      ui.NewSignal(init.address),
		pageURL:      ui.NewSignal(init.pageURL),
		loading:      ui.NewSignal(init.loading),
		muted:        ui.NewSignal(init.muted),
		canGoBack:    ui.NewSignal(init.canGoBack),
		canGoForward: ui.NewSignal(init.canGoForward),
		zoom:         ui.NewSignal(init.zoom),
		bookmarked:   ui.NewSignal(init.bookmarked),
		attachErr:    ui.NewSignal(init.attachErr),
		stopped:      ui.NewSignal(init.stopped),
		hasView:      ui.NewSignal(init.hasView),
		hovered:      ui.NewSignal(false),
	}
}

// browserWebViewItem is one open tab's live native page. ui.For keys these rows
// by tab ID, so switching tabs keeps every tab's WebView mounted (hidden while
// it is not the active tab) and only a replaced native view remakes a row.
type browserWebViewItem struct {
	ID   string
	View *mygo.WebView
	Gen  uint64
}

// browserUI is the retained runtime of one mounted browser window. It projects
// browserWindowState into the window's signals and owns the per-tab signal map.
type browserUI struct {
	app *app
	st  *browserWindowState
	w   *windowSignals
	tr  func(string) func() string

	tabUIs       map[string]*browserTabUI
	tabs         *ui.Signal[[]string]
	webViews     *ui.Signal[[]browserWebViewItem]
	sniffer      *ui.Signal[[]browserSnifferCard]
	snifferTotal *ui.Signal[int]
	manualBusy   *ui.Signal[bool]

	bookmarkBusy *ui.Signal[bool]
	bookmarkErr  *ui.Signal[string]
	historyErr   *ui.Signal[string]
	historyTotal *ui.Signal[int]
	recordingOn  *ui.Signal[bool]
	prefsReady   *ui.Signal[bool]

	historyClearConfirm *ui.Signal[bool]
	uaOpen              *ui.Signal[bool]
	uaDraftPreset       *ui.Signal[string]
	uaDraftCustom       *ui.Signal[string]
	uaDraftErr          *ui.Signal[string]
	uaDraftTabOnly      *ui.Signal[bool]

	catalogRev *ui.Signal[uint64]
	// uaRev advances when the UA switcher's effective state may have changed, so
	// bindings that read the tab's preset follow an applied User-Agent.
	uaRev *ui.Signal[uint64]

	// quickPlayBound is the Quick Play chord registered as a window shortcut at
	// the last mount of the shortcut set. The root key fallback handles a chord
	// remapped after that without double-firing.
	quickPlayBound ShortcutBinding

	addressEl *ui.TextInputElement
	findEl    *ui.TextInputElement
	alive     bool
}

// browserAddressHandle keeps window.go's menu focus path working in the
// retained UI: it focuses and selects the mounted address field.
type browserAddressHandle struct{ st *browserWindowState }

func (h browserAddressHandle) SelectAll() {
	if h.st == nil {
		return
	}
	if rt := h.st.mountedUI(); rt != nil {
		rt.focusAddressInput(true)
	}
}

// browserTitleBarKey is the comparable key the tab strip remakes on: window
// controls and reading direction (for the history arrows' side).
type browserTitleBarKey struct {
	Height, Left, Right, Bottom float32
	RTL                         bool
}

func (rt *browserUI) unmount() {
	st := rt.st
	st.mu.Lock()
	if st.uiRT == rt {
		st.uiRT = nil
	}
	st.mu.Unlock()
	rt.alive = false
}

// newBrowserUI allocates the window's signal projection. It runs in the view's
// body, so it creates every signal with the state's current value and never
// writes an existing one.
func (a *app) newBrowserUI(w *windowSignals, st *browserWindowState, tr func(string) func() string) *browserUI {
	lang := a.settings.language
	trPlain := func(key string) string { return i18n.T(lang, key) }

	st.mu.Lock()
	activeID := st.activeTabID
	ids := make([]string, 0, len(st.tabs))
	web := make([]browserWebViewItem, 0, len(st.tabs))
	tabInits := make(map[string]browserTabUIInit, len(st.tabs))
	for _, tab := range st.tabs {
		hasView := tab.webView != nil && !tab.webView.IsDestroyed()
		tabInits[tab.id] = browserTabUIInit{
			title:        browserTabDisplayTitle(tab, trPlain),
			address:      tab.addressInput,
			pageURL:      tab.url,
			attachErr:    tab.attachErr,
			loading:      tab.loading,
			muted:        tab.muted,
			canGoBack:    tab.canGoBack,
			canGoForward: tab.canGoForward,
			stopped:      tab.stopped,
			hasView:      hasView,
			zoom:         browserTabZoomLocked(tab),
		}
		ids = append(ids, tab.id)
		if hasView {
			web = append(web, browserWebViewItem{ID: tab.id, View: tab.webView, Gen: tab.viewGen})
		}
	}
	bookmarks := append([]model.BrowserBookmark(nil), st.bookmarks...)
	bookmarkErr := st.bookmarkErr
	historyErr := st.historyErr
	historyTotal := len(st.history)
	historyPaused := st.historyPaused
	bookmarkBusy := st.bookmarkWriteInProgress(a.storeEpoch.Load()) ||
		!st.bookmarksLoaded || st.bookmarkLoading ||
		(a.store != nil && a.storeRestorePending.Load())
	prefsReady := st.browserPrefsReadyLocked(a.storeEpoch.Load()) && !a.storeRestorePending.Load()
	showBookmarks, showHistory, showSniffer := st.showBookmarks, st.showHistory, st.showSniffer
	clearConfirm, uaOpen := st.historyClearConfirm, st.uaPopoverOpen
	uaDraftPreset, uaDraftCustom, uaDraftErr, uaDraftTabOnly := st.uaDraftPreset, st.uaDraftCustom, st.uaDraftErr, st.uaDraftTabOnly
	statusMsg, statusErr := st.statusMsg, st.statusErr
	if statusMsg == "" {
		if tab := st.activeTabLocked(); tab != nil {
			statusMsg, statusErr = tab.navStatus, tab.navStatus != ""
		}
	}
	findOpen := st.findOpen
	findActive, findMatches := st.findActive, st.findMatches
	historyQuery, snifferFilter := st.historyQuery, st.snifferFilter
	findQuery := st.findQuery
	var cards []browserSnifferCard
	snifferTotal := 0
	if tab := st.activeTabLocked(); tab != nil {
		cards = tab.snifferDrawerEntries(snifferFilter)
		snifferTotal = tab.snifferBadgeCount()
	}
	st.mu.Unlock()
	historyItems := st.filteredBrowserHistoryItems(time.Now())

	rt := &browserUI{
		app:                 a,
		st:                  st,
		w:                   w,
		tr:                  tr,
		tabUIs:              make(map[string]*browserTabUI, len(ids)),
		tabs:                ui.NewSignalFunc(ids, nil),
		webViews:            ui.NewSignalFunc(web, nil),
		sniffer:             ui.NewSignalFunc(cards, nil),
		snifferTotal:        ui.NewSignal(snifferTotal),
		manualBusy:          ui.NewSignal(false),
		bookmarkBusy:        ui.NewSignal(bookmarkBusy),
		bookmarkErr:         ui.NewSignal(bookmarkErr),
		historyErr:          ui.NewSignal(historyErr),
		historyTotal:        ui.NewSignal(historyTotal),
		recordingOn:         ui.NewSignal(!historyPaused),
		prefsReady:          ui.NewSignal(prefsReady),
		historyClearConfirm: ui.NewSignal(clearConfirm),
		uaOpen:              ui.NewSignal(uaOpen),
		uaDraftPreset:       ui.NewSignal(browser.NormalizeUAPreset(uaDraftPreset)),
		uaDraftCustom:       ui.NewSignal(uaDraftCustom),
		uaDraftErr:          ui.NewSignal(uaDraftErr),
		uaDraftTabOnly:      ui.NewSignal(uaDraftTabOnly),
		catalogRev:          ui.NewSignal[uint64](0),
		uaRev:               ui.NewSignal[uint64](0),
		alive:               true,
	}
	for _, tab := range browserTabSnapshot(st) {
		init := tabInits[tab.id]
		init.bookmarked = a.browserTabIsBookmarked(st, tab)
		rt.tabUIs[tab.id] = newBrowserTabUI(init)
	}

	w.browser.activeTabID = ui.NewSignal(activeID)
	w.browser.historyQuery = ui.NewSignal(historyQuery)
	w.browser.snifferFilter = ui.NewSignal(snifferFilter)
	w.browser.statusMsg = ui.NewSignal(statusMsg)
	w.browser.statusErr = ui.NewSignal(statusErr)
	w.browser.findQuery = ui.NewSignal(findQuery)
	w.browser.showBookmarks = ui.NewSignal(showBookmarks)
	w.browser.showHistory = ui.NewSignal(showHistory)
	w.browser.showSniffer = ui.NewSignal(showSniffer)
	w.browser.findOpen = ui.NewSignal(findOpen)
	w.browser.historyPaused = ui.NewSignal(historyPaused)
	w.browser.findActive = ui.NewSignal(findActive)
	w.browser.findMatches = ui.NewSignal(findMatches)
	w.browser.tabsRev = ui.NewSignal[uint64](0)
	w.browser.pageRev = ui.NewSignal[uint64](0)
	w.browser.bookmarksRev = ui.NewSignal[uint64](0)
	w.browser.historyRev = ui.NewSignal[uint64](0)
	w.browser.snifferRev = ui.NewSignal[uint64](0)
	w.browser.bookmarks = ui.NewSignalFunc(bookmarks, nil)
	w.browser.history = ui.NewSignalFunc(historyItems, nil)
	return rt
}

// browserTabSnapshot copies the state's tab pointers without holding its lock
// once the copy is made.
func browserTabSnapshot(st *browserWindowState) []*browserTab {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]*browserTab(nil), st.tabs...)
}

func setSignal[T comparable](sig *ui.Signal[T], v T) {
	if sig != nil && sig.Peek() != v {
		sig.Set(v)
	}
}

func (rt *browserUI) setDrawerSignals(bookmarks, history, sniffer, clearConfirm, uaOpen bool) {
	setSignal(rt.w.browser.showBookmarks, bookmarks)
	setSignal(rt.w.browser.showHistory, history)
	setSignal(rt.w.browser.showSniffer, sniffer)
	setSignal(rt.historyClearConfirm, clearConfirm)
	setSignal(rt.uaOpen, uaOpen)
}

func (rt *browserUI) setActiveTab(id string) {
	setSignal(rt.w.browser.activeTabID, id)
}

func (rt *browserUI) setFindOpen(open bool) {
	setSignal(rt.w.browser.findOpen, open)
}

func (rt *browserUI) setHistoryPaused(paused bool) {
	setSignal(rt.w.browser.historyPaused, paused)
	setSignal(rt.recordingOn, !paused)
}

// setUASession projects the UA switcher's draft after a handler changed it.
func (rt *browserUI) setUASession(st *browserWindowState) {
	st.mu.Lock()
	open := st.uaPopoverOpen
	draftPreset, draftCustom, draftErr, tabOnly := st.uaDraftPreset, st.uaDraftCustom, st.uaDraftErr, st.uaDraftTabOnly
	st.mu.Unlock()
	setSignal(rt.uaOpen, open)
	setSignal(rt.uaDraftPreset, browser.NormalizeUAPreset(draftPreset))
	setSignal(rt.uaDraftCustom, draftCustom)
	setSignal(rt.uaDraftErr, draftErr)
	setSignal(rt.uaDraftTabOnly, tabOnly)
}

// ensureTabUI creates a tab's signal projection before a handler makes the tab
// active, so the toolbar remount that follows never finds it missing.
func (rt *browserUI) ensureTabUI(tab *browserTab) {
	if tab == nil {
		return
	}
	if _, ok := rt.tabUIs[tab.id]; ok {
		return
	}
	st := rt.st
	st.mu.Lock()
	hasView := tab.webView != nil && !tab.webView.IsDestroyed()
	init := browserTabUIInit{
		title:        browserTabDisplayTitle(tab, func(key string) string { return i18n.T(rt.app.settings.language, key) }),
		address:      tab.addressInput,
		pageURL:      tab.url,
		attachErr:    tab.attachErr,
		loading:      tab.loading,
		muted:        tab.muted,
		canGoBack:    tab.canGoBack,
		canGoForward: tab.canGoForward,
		stopped:      tab.stopped,
		hasView:      hasView,
		zoom:         browserTabZoomLocked(tab),
	}
	st.mu.Unlock()
	init.bookmarked = rt.app.browserTabIsBookmarked(st, tab)
	rt.tabUIs[tab.id] = newBrowserTabUI(init)
}

// focusFindInput focuses the mounted find field and selects its text.
func (rt *browserUI) focusFindInput() {
	el := rt.findEl
	if el == nil || !el.Valid() {
		return
	}
	el.Focus()
	el.SetTextSelection(0, math.MaxInt)
}

// focusAddressInput focuses the mounted address field and selects its text.
func (rt *browserUI) focusAddressInput(selectAll bool) {
	el := rt.addressEl
	if el == nil || !el.Valid() {
		return
	}
	el.Focus()
	if selectAll {
		el.SetTextSelection(0, math.MaxInt)
	}
}

func sameBrowserWebViews(a, b []browserWebViewItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// sameBrowserSnifferCards compares the cards by identity and by every field the
// drawer renders: the collector may enrich a stream in place under the same
// key (resolution, media mode, duration, a separate audio track), and that
// update must still reach the card.
func sameBrowserSnifferCards(a, b []browserSnifferCard) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].key != b[i].key {
			return false
		}
		x, y := a[i].stream, b[i].stream
		if x.Quality != y.Quality || x.MediaMode != y.MediaMode ||
			x.DurationSec != y.DurationSec || x.AudioURL != y.AudioURL ||
			x.Format != y.Format || x.Kind != y.Kind || x.URL != y.URL {
			return false
		}
	}
	return true
}

func sameBrowserBookmarks(a, b []model.BrowserBookmark) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].RecordID != b[i].RecordID || a[i].Title != b[i].Title ||
			a[i].URL != b[i].URL || a[i].IsRemoved != b[i].IsRemoved {
			return false
		}
	}
	return true
}

func sameBrowserHistoryItems(a, b []browserHistoryListItem) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].isHeader != b[i].isHeader || a[i].headerKey != b[i].headerKey ||
			a[i].entry.ID != b[i].entry.ID || a[i].entry.Title != b[i].entry.Title ||
			a[i].displayURL != b[i].displayURL || a[i].timeLabel != b[i].timeLabel {
			return false
		}
	}
	return true
}

// sync projects the state into the window's signals. It runs from a
// watchWindowUI apply on the window's thread, after any published change.
func (rt *browserUI) sync() {
	st, w := rt.st, rt.w
	app := rt.app
	lang := app.settings.language
	trPlain := func(key string) string { return i18n.T(lang, key) }

	st.mu.Lock()
	if st.uiRT != rt || st.closed {
		st.mu.Unlock()
		return
	}
	activeID := st.activeTabID
	showBookmarks, showHistory, showSniffer := st.showBookmarks, st.showHistory, st.showSniffer
	clearConfirm, uaOpen := st.historyClearConfirm, st.uaPopoverOpen
	statusMsg, statusErr := st.statusMsg, st.statusErr
	if statusMsg == "" {
		if tab := st.activeTabLocked(); tab != nil {
			statusMsg, statusErr = tab.navStatus, tab.navStatus != ""
		}
	}
	findOpen := st.findOpen
	findActive, findMatches := st.findActive, st.findMatches
	historyPaused := st.historyPaused
	snifferFilter := st.snifferFilter
	bookmarks := append([]model.BrowserBookmark(nil), st.bookmarks...)
	bookmarkErr := st.bookmarkErr
	historyErr := st.historyErr
	historyTotal := len(st.history)
	bookmarkBusy := st.bookmarkWriteInProgress(app.storeEpoch.Load()) ||
		!st.bookmarksLoaded || st.bookmarkLoading ||
		(app.store != nil && app.storeRestorePending.Load())
	prefsReady := st.browserPrefsReadyLocked(app.storeEpoch.Load()) && !app.storeRestorePending.Load()
	addressFocus := st.addressFocus
	type tabSnap struct {
		tab                                    *browserTab
		tabUI                                  *browserTabUI
		title                                  string
		address                                string
		url                                    string
		attach                                 string
		loading, muted, back, forward, stopped bool
		zoom                                   float64
		viewGen                                uint64
		webView                                *mygo.WebView
	}
	snaps := make([]tabSnap, 0, len(st.tabs))
	for _, tab := range st.tabs {
		tabUI := rt.tabUIs[tab.id]
		if tabUI == nil {
			tabUI = newBrowserTabUI(browserTabUIInit{zoom: browserZoomDefault})
			rt.tabUIs[tab.id] = tabUI
		}
		snaps = append(snaps, tabSnap{
			tab: tab, tabUI: tabUI,
			title:   browserTabDisplayTitle(tab, trPlain),
			address: tab.addressInput, url: tab.url, attach: tab.attachErr,
			loading: tab.loading, muted: tab.muted, back: tab.canGoBack, forward: tab.canGoForward,
			stopped: tab.stopped,
			zoom:    browserTabZoomLocked(tab), viewGen: tab.viewGen, webView: tab.webView,
		})
	}
	// Drop the projections of closed tabs: without this the map keeps a
	// signal set for every tab the window ever opened.
	openTabs := make(map[string]struct{}, len(snaps))
	for _, snap := range snaps {
		openTabs[snap.tab.id] = struct{}{}
	}
	for id := range rt.tabUIs {
		if _, ok := openTabs[id]; !ok {
			delete(rt.tabUIs, id)
		}
	}
	var activeTab *browserTab
	for _, tab := range st.tabs {
		if tab.id == activeID {
			activeTab = tab
			break
		}
	}
	var cards []browserSnifferCard
	total := 0
	if activeTab != nil {
		cards = activeTab.snifferDrawerEntries(snifferFilter)
		total = activeTab.snifferBadgeCount()
	}
	st.mu.Unlock()

	manualBusy := st.manualDrainBusy(activeTab)
	historyItems := st.filteredBrowserHistoryItems(time.Now())

	setSignal(w.browser.activeTabID, activeID)
	rt.setDrawerSignals(showBookmarks, showHistory, showSniffer, clearConfirm, uaOpen)
	setSignal(w.browser.statusMsg, statusMsg)
	setSignal(w.browser.statusErr, statusErr)
	setSignal(w.browser.findOpen, findOpen)
	setSignal(w.browser.findActive, findActive)
	setSignal(w.browser.findMatches, findMatches)
	setSignal(w.browser.historyPaused, historyPaused)
	setSignal(rt.recordingOn, !historyPaused)
	setSignal(rt.bookmarkBusy, bookmarkBusy)
	setSignal(rt.bookmarkErr, bookmarkErr)
	setSignal(rt.historyErr, historyErr)
	setSignal(rt.historyTotal, historyTotal)
	setSignal(rt.prefsReady, prefsReady)
	// The UA draft belongs to the popover's own controls: syncing it from the
	// (stale) state on every background publish would overwrite what the user is
	// typing. It is projected when the popover opens or a draft action runs.
	rt.uaRev.Set(rt.uaRev.Peek() + 1)
	w.browser.tabsRev.Set(w.browser.tabsRev.Peek() + 1)
	w.browser.pageRev.Set(w.browser.pageRev.Peek() + 1)
	w.browser.bookmarksRev.Set(w.browser.bookmarksRev.Peek() + 1)
	w.browser.historyRev.Set(w.browser.historyRev.Peek() + 1)
	w.browser.snifferRev.Set(w.browser.snifferRev.Peek() + 1)

	ids := make([]string, 0, len(snaps))
	web := make([]browserWebViewItem, 0, len(snaps))
	for _, snap := range snaps {
		ids = append(ids, snap.tab.id)
		uiTab := snap.tabUI
		setSignal(uiTab.title, snap.title)
		if addressFocus != snap.tab.id {
			setSignal(uiTab.address, snap.address)
		}
		setSignal(uiTab.pageURL, snap.url)
		setSignal(uiTab.loading, snap.loading)
		setSignal(uiTab.muted, snap.muted)
		setSignal(uiTab.canGoBack, snap.back)
		setSignal(uiTab.canGoForward, snap.forward)
		setSignal(uiTab.zoom, snap.zoom)
		setSignal(uiTab.attachErr, snap.attach)
		setSignal(uiTab.stopped, snap.stopped)
		hasView := snap.webView != nil && !snap.webView.IsDestroyed()
		setSignal(uiTab.hasView, hasView)
		setSignal(uiTab.bookmarked, app.browserTabIsBookmarked(st, snap.tab))
		if hasView {
			// The native page's identity is (tab, view generation): navigation
			// generations are deliberately absent, so traveling within a page
			// (even a cross-document commit in the same view) never remounts or
			// reloads the WebView, while a replaced native view does.
			web = append(web, browserWebViewItem{ID: snap.tab.id, View: snap.webView, Gen: snap.viewGen})
		}
	}
	if !slices.Equal(rt.tabs.Peek(), ids) {
		rt.tabs.Set(ids)
	}
	if !sameBrowserWebViews(rt.webViews.Peek(), web) {
		rt.webViews.Set(web)
	}
	if !sameBrowserSnifferCards(rt.sniffer.Peek(), cards) {
		rt.sniffer.Set(cards)
	}
	setSignal(rt.snifferTotal, total)
	setSignal(rt.manualBusy, manualBusy)

	if !sameBrowserBookmarks(w.browser.bookmarks.Peek(), bookmarks) {
		w.browser.bookmarks.Set(bookmarks)
	}
	if !sameBrowserHistoryItems(w.browser.history.Peek(), historyItems) {
		w.browser.history.Set(historyItems)
	}
}

// reconcileWebViews is the retained replacement for the old render-time native
// view maintenance: a destroyed page ends its generation and gets a
// replacement when its tab still shows a URL, and a tab that shows a URL
// without a page gets one. It runs from a watch apply, never from a view body.
func (rt *browserUI) reconcileWebViews() {
	st := rt.st
	type pendingView struct {
		tab    *browserTab
		target string
	}
	var dead, needed []pendingView
	st.mu.Lock()
	if st.uiRT != rt || st.closed {
		st.mu.Unlock()
		return
	}
	hosted := st.hostWin != nil
	for _, tab := range st.tabs {
		if tab.webView != nil && tab.webView.IsDestroyed() {
			wv := tab.webView
			tab.stopWebViewInitTimerLocked()
			st.pruneBrowserFindViewLocked(wv)
			tab.webView = nil
			tab.committedURL = ""
			tab.snifferBridge = nil
			tab.viewGen++
			tab.navGen++
			dead = append(dead, pendingView{tab: tab, target: strings.TrimSpace(tab.url)})
			continue
		}
		if tab.webView == nil && tab.attachErr == "" && !tab.stopped &&
			strings.TrimSpace(tab.url) != "" {
			needed = append(needed, pendingView{tab: tab, target: strings.TrimSpace(tab.url)})
		}
	}
	st.mu.Unlock()
	if !hosted {
		return
	}
	for _, p := range dead {
		st.cancelBrowserDrainFor(p.tab)
		if p.target != "" {
			rt.app.browserEnsureWebView(st, p.tab, p.target)
		}
	}
	for _, p := range needed {
		rt.app.browserEnsureWebView(st, p.tab, p.target)
	}
	if len(dead) > 0 || len(needed) > 0 {
		st.publishBrowser(changeBrowserPage | changeBrowserCollections)
	}
}

// browserWindowView builds the sniffer browser window.
func (a *app) browserWindowView() {
	a.mountWindowUI(windowBrowser, a.mountBrowser)()
}

// mountBrowser builds the retained browser window once: it initializes lazy
// preferences and bookmarks, allocates the window's signal projection, projects
// state through watches, and mounts the view tree.
func (a *app) mountBrowser(w *windowSignals) {
	applyAPTVTheme(w, false)
	tr := trFunc(w)
	st := a.browserState()
	a.browserEnsureTab(st)
	st.snifferDrawerOpen.Store(st.showSniffer)

	rt := a.newBrowserUI(w, st, tr)
	st.mu.Lock()
	st.uiRT = rt
	st.mu.Unlock()
	ui.OnCleanup(rt.unmount)

	// The initial store reads finish after the mount: their result publishes a
	// revision, and a write made while the mount is still building would report
	// as an owned write.
	ui.Current().Post(func() {
		if !rt.alive {
			return
		}
		a.ensureBrowserBookmarks(st)
		a.ensureBrowserPrefs(st)
	})

	a.watchWindowUI(w, changeAppearance|changeShortcuts, func() {
		if !rt.alive {
			return
		}
		rt.sync()
	})
	a.watchWindowUI(w, changeSettings, func() {
		if !rt.alive {
			return
		}
		rt.sync()
	})
	a.watchWindowUI(w, changeBrowserTabs|changeBrowserPage|changeBrowserCollections, func() {
		if !rt.alive {
			return
		}
		rt.reconcileWebViews()
		rt.sync()
	})
	a.watchWindowUI(w, changeCatalog, func() {
		if !rt.alive || !w.browser.showSniffer.Peek() {
			return
		}
		rt.catalogRev.Set(rt.catalogRev.Peek() + 1)
		rt.sync()
	})

	a.bindBrowserWindowShortcuts(w, st, rt)
	a.mountToastFor(w)

	ui.Current().Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		return s.Background(tk.BgLayout)
	}))
	ui.Row().Key("browser-win-root").Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
		ui.Column().Key("browser-win-main").Style(s.Height(s.Fill), s.Grow(1), s.MinWidth(0)).Children(func() {
			rt.renderTabBar()
			rt.renderToolbar()
			rt.renderFindBar()
			rt.renderBody()
			rt.renderStatusBar()
		})
	})
	// Keyboard focus starts at the window root, so window-level key handling (the
	// Quick Play fallback in bindBrowserWindowShortcuts) hears a chord pressed while
	// no control has the focus; a focused control or its AutoFocus takes over.
	ui.Current().Root().Focusable().Focus(ui.FocusOptions{PreventScroll: true})
}

// bindBrowserWindowShortcuts wires Esc and the standard browser shortcuts of the window:
// new/close/switch tab, focus the address bar, reload, back/forward, zoom, find, and bookmarking.
// A shortcut remap remakes the registrations.
func (a *app) bindBrowserWindowShortcuts(w *windowSignals, st *browserWindowState, rt *browserUI) {
	ui.DynamicOn(func() uint64 { return w.appearance.shortcutEpoch.Get() }, func(uint64) {
		a.registerBrowserWindowShortcuts(w, st, rt)
	})
	// A remapped Quick Play chord must work without reopening the window. The
	// window-level shortcut follows the mount-time registry (and changeShortcuts);
	// this fallback follows a remap made afterwards by reading the registry on the
	// key itself, and leaves chords the window registered alone.
	ui.Current().Root().OnKey(func(ev ui.KeyEvent) bool {
		if ev.Repeat || a.shortcutRecordingID != "" {
			return false
		}
		b := a.shortcutReg().BindingFor("main.open_quick_play")
		if b.IsEmpty() || b == browserAddressBarShortcut || b == rt.quickPlayBound {
			return false
		}
		if ev.Mods != b.Mods || ev.Key != b.Key {
			return false
		}
		if normalizeShortcutModifiers(b.Mods)&^ui.Shift == 0 && ui.Current().FocusTakesText() {
			return false
		}
		a.openQuickPlayWindow()
		return true
	})
}

func (a *app) registerBrowserWindowShortcuts(w *windowSignals, st *browserWindowState, rt *browserUI) {
	c := ui.Current()
	once := func(fn func()) func() {
		return func() {
			if !c.ShortcutRepeated() {
				fn()
			}
		}
	}
	ui.Shortcut(ui.Cmd, ui.KeyT, once(func() { a.browserNewTabFocusAddress(st) }))
	ui.Shortcut(ui.Cmd, ui.KeyW, once(func() {
		if !a.closeActiveBrowserTab(st) {
			a.closeBrowserWindow()
		}
	}))
	focusAddress := func() {
		browserSurfaceFocus(st.hostWindow())
		st.mu.Lock()
		if tab := st.activeTabLocked(); tab != nil {
			st.addressFocus = tab.id
		}
		st.mu.Unlock()
		rt.focusAddressInput(true)
	}
	ui.Shortcut(ui.Cmd, ui.KeyL, focusAddress)
	quickPlayBinding := ShortcutBinding{}
	if a.shortcutRecordingID == "" {
		if b := a.shortcutReg().BindingFor("main.open_quick_play"); !b.IsEmpty() && b != browserAddressBarShortcut {
			quickPlayBinding = b
			a.bindMainShortcut(w, "main.open_quick_play", once(a.openQuickPlayWindow))
		}
	}
	rt.quickPlayBound = quickPlayBinding
	if quickPlayBinding != (ShortcutBinding{Mods: ui.Alt, Key: ui.KeyD}) {
		ui.Shortcut(ui.Alt, ui.KeyD, focusAddress)
	}
	if quickPlayBinding != (ShortcutBinding{Key: ui.KeyF6}) {
		ui.Shortcut(0, ui.KeyF6, focusAddress)
	}
	ui.Shortcut(ui.Cmd, ui.KeyR, once(func() { a.browserReload(st, st.activeTab()) }))
	if quickPlayBinding != (ShortcutBinding{Key: ui.KeyF5}) {
		ui.Shortcut(0, ui.KeyF5, once(func() { a.browserReloadPage(st, st.activeTab(), false) }))
	}
	reloadIgnoringCache := once(func() { a.browserReloadPage(st, st.activeTab(), true) })
	for _, sc := range []struct {
		m ui.Modifiers
		k ui.Key
	}{{ui.Cmd | ui.Shift, ui.KeyR}, {ui.Shift, ui.KeyF5}, {ui.Ctrl, ui.KeyF5}} {
		ui.Shortcut(sc.m, sc.k, reloadIgnoringCache)
	}
	back := func() { a.browserGoBack(st, st.activeTab()) }
	forward := func() { a.browserGoForward(st, st.activeTab()) }
	noText := func(fn func()) func() {
		return func() {
			if !c.FocusTakesText() {
				fn()
			}
		}
	}
	ui.Shortcut(ui.Cmd, ui.KeyBracketLeft, back)
	ui.Shortcut(ui.Cmd, ui.KeyBracketRight, forward)
	ui.Shortcut(ui.Alt, ui.KeyLeft, noText(back))
	ui.Shortcut(ui.Alt, ui.KeyRight, noText(forward))
	ui.Shortcut(0, ui.KeyBack, back)
	ui.Shortcut(0, ui.KeyForward, forward)
	ui.Shortcut(ui.Cmd, ui.KeyD, once(func() {
		if tab := st.activeTab(); tab != nil && strings.TrimSpace(tab.url) != "" {
			a.browserToggleBookmark(st, tab)
		}
	}))
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyS, once(func() { st.setShowSniffer(!st.showSniffer) }))
	ui.Shortcut(ui.Cmd, ui.KeyY, once(func() { a.browserToggleHistoryDrawer(st) }))
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyU, once(func() { a.browserToggleUAPopover(st, st.activeTab()) }))
	// Zoom in / out / reset (per-tab, clamped 50%..200%).
	zoomIn := func() { a.browserZoomBy(st, st.activeTab(), browserZoomStep) }
	ui.Shortcut(ui.Cmd, ui.KeyEqual, zoomIn)
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyEqual, zoomIn)
	ui.Shortcut(ui.Cmd, ui.KeyMinus, func() { a.browserZoomBy(st, st.activeTab(), -browserZoomStep) })
	ui.Shortcut(ui.Cmd, ui.Key0, func() { a.browserResetZoom(st, st.activeTab()) })
	// Direct tab switching (Cmd+1..8) and next/previous tab navigation.
	for i, key := range [browser.MaxTabs]ui.Key{ui.Key1, ui.Key2, ui.Key3, ui.Key4, ui.Key5, ui.Key6, ui.Key7, ui.Key8} {
		idx := i
		ui.Shortcut(ui.Cmd, key, func() { a.browserActivateTabByIndex(st, idx) })
	}
	nextTab := func() { a.browserStepTab(st, 1) }
	prevTab := func() { a.browserStepTab(st, -1) }
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyBracketRight, nextTab)
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyBracketLeft, prevTab)
	ui.Shortcut(ui.Ctrl, ui.KeyTab, nextTab)
	ui.Shortcut(ui.Ctrl|ui.Shift, ui.KeyTab, prevTab)
	ui.Shortcut(ui.Cmd, ui.KeyF, func() { a.browserOpenFind(st) })
	stepFind := func(backward, openIfClosed bool) func() {
		return func() {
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
	}
	ui.Shortcut(ui.Cmd, ui.KeyG, stepFind(false, false))
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyG, stepFind(true, false))
	ui.Shortcut(0, ui.KeyF3, stepFind(false, true))
	ui.Shortcut(ui.Shift, ui.KeyF3, stepFind(true, true))
	ui.Shortcut(0, ui.KeyEscape, once(func() { a.browserEscapeOrStop(st) }))
}

// renderTabBar draws the tab strip integrated into the inset titlebar with drag space,
// active tab pill chrome, and hover-revealed close buttons on inactive tabs.
func (rt *browserUI) renderTabBar() {
	w := rt.w
	ui.DynamicOn(func() browserTitleBarKey {
		bar := w.titleBar.Get()
		return browserTitleBarKey{
			Height: bar.Height, Left: bar.Left, Right: bar.Right, Bottom: bar.Bottom,
			RTL: lobeLangDirection(string(w.appearance.resolvedLang.Get())) == ui.RightToLeft,
		}
	}, func(key browserTitleBarKey) {
		bar := ui.TitleBar{Height: key.Height, Left: key.Left, Right: key.Right, Bottom: key.Bottom}
		barH := resolvedTitleBarHeight(bar)
		dir := ui.LeftToRight
		if key.RTL {
			dir = ui.RightToLeft
		}
		leadL, leadR := titleBarEdgeInsets(dir, bar, true)
		trailL, trailR := titleBarEdgeInsets(dir, bar, false)
		padL := max(leadL+trailL+8, 10)
		padR := max(leadR+trailR+8, 10)
		ui.Column().Style(
			s.Width(s.Fill), s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }),
		).Children(func() {
			ui.Row().Key("bw-tabbar").Style(
				s.Width(s.Fill), s.Height(barH), s.Padding(0, padR, 0, padL),
				s.Align(s.Center), s.Gap(4),
			).DragWindow().Children(func() {
				ui.For(rt.tabs, func(id string) string { return id }, func(id string) {
					rt.renderTabItem(id)
				})
				rt.renderNewTabButton()
				ui.Box().Style(s.Grow(1), s.MinWidth(32), s.Height(s.Fill)).DragWindow()
			})
			layout.Divider(layout.DividerProps{})
		})
	})
}

// browserBadgeDot overlays an 8-DIP dot on content, colored from the window's
// tokens. feedback.Badge takes a plain Color, so its dot froze whichever light
// or dark token the window mounted with; this follows a live theme flip.
func browserBadgeDot(dot func() bool, pick func(*theme.Tokens) s.Color, content func()) {
	ui.Box().Style(s.AlignSelf(s.Center), s.NoShrink(true)).Children(func() {
		content()
		ui.Show(dot, func() {
			ui.Box().IgnoreInput(true).Style(
				s.Position(s.Absolute), s.Top(0), s.Right(0), s.TranslatePercent(50, -50),
				s.Width(8), s.Height(8), s.Radius(4),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(pick(tk)) }),
			)
		})
	})
}

func (rt *browserUI) renderTabItem(id string) {
	tabUI := rt.tabUIs[id]
	if tabUI == nil {
		return
	}
	activeAttr := theme.Style(func(tk *theme.Tokens) s.Attr {
		switch {
		case rt.w.browser.activeTabID.Get() == id:
			return s.Of(s.Background(tk.BgContainer), s.BorderColor(tk.BorderSecondary))
		case tabUI.hovered.Get():
			return s.Of(s.Background(tk.FillTertiary), s.BorderColor(s.Transparent))
		default:
			return s.Of(s.Background(s.Transparent), s.BorderColor(s.Transparent))
		}
	})
	item := ui.Row().Key("bw-tabitem-"+id).Style(
		s.Align(s.Center), s.Gap(2), s.Padding(2, 4, 2, 6),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadius) }),
		s.Shrink(1), s.MinWidth(0), s.MaxWidth(212),
		s.BorderWidth(1), activeAttr,
	)
	item.OnHover(func(in bool) { tabUI.hovered.Set(in) })
	item.Children(func() {
		btn := ui.ButtonBase().Key("bw-tab-"+id).Style(
			s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(6), s.Padding(4, 5),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusSM) }),
			s.Cursor(s.CursorPointer), s.Shrink(1),
			s.MinWidth(0), s.MaxWidth(176),
		).Label(func() string { return tabUI.title.Get() })
		btn.Children(func() {
			ui.Show(tabUI.loading, func() {
				feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(
					s.AlignSelf(s.Center), s.NoShrink(true))
			}, func() {
				ui.Icon(lucide.Globe()).Style(
					s.FontSize(12),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
					s.NoShrink(true))
			})
			ui.Text(func() string { return tabUI.title.Get() }).Style(
				s.FontSize(12), s.FontWeight(500), s.SingleLine(true),
				s.Shrink(1), s.MinWidth(0),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					if rt.w.browser.activeTabID.Get() == id {
						return s.TextColor(tk.TextHeading)
					}
					return s.TextColor(tk.TextSecondary)
				}),
			)
		})
		btn.OnClick(func() { rt.app.browserActivateTab(rt.st, id) })
		ui.Show(func() bool {
			return rt.w.browser.activeTabID.Get() == id || tabUI.hovered.Get()
		}, func() {
			lobeStyledActionIcon(lucide.X(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 20,
				GlyphSize: 11,
				TitleText: rt.tr("关闭标签页"),
			}, staticBool(false)).OnClick(func() { rt.app.browserCloseTab(rt.st, id) })
		})
	})
}

func (rt *browserUI) renderNewTabButton() {
	tabs := rt.tabs
	lobeStyledActionIcon(lucide.Plus(), action.ActionIconProps{
		Variant:   action.ActionIconBorderless,
		BlockSize: 24,
		GlyphSize: 13,
		TitleText: func() string {
			return fmt.Sprintf("%s (%d/%d)", i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "新建标签页"),
				len(tabs.Get()), browser.MaxTabs)
		},
	}, func() bool { return len(tabs.Get()) >= browser.MaxTabs }).OnClick(func() {
		rt.app.browserNewTabFocusAddress(rt.st)
	})
}

// renderToolbar draws navigation, the address bar and the panel toggles for the
// active tab. Switching tabs remakes it, so its address field and handlers
// always belong to the tab it shows.
func (rt *browserUI) renderToolbar() {
	ui.DynamicOn(func() string { return rt.w.browser.activeTabID.Get() }, func(id string) {
		rt.renderToolbarFor(id)
	})
}

func (rt *browserUI) activeTab(id string) *browserTab {
	st := rt.st
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, tab := range st.tabs {
		if tab.id == id {
			return tab
		}
	}
	return nil
}

func (rt *browserUI) activeTabUI() (*browserTabUI, *browserTab) {
	id := rt.w.browser.activeTabID.Peek()
	return rt.tabUIs[id], rt.activeTab(id)
}

func browserToolbarIcon(icon *ui.SVG, props action.ActionIconProps, disabled func() bool) ui.Element {
	props.Variant = action.ActionIconBorderless
	props.BlockSize = 28
	props.GlyphSize = 15
	return lobeStyledActionIcon(icon, props, disabled)
}

func (rt *browserUI) renderSideDrawer(key string, width float32, icon *ui.SVG, title func() string, headerPad s.Attr, headerExtra func(), onClose func(), body func()) {
	ui.Box().Style(s.Width(1), s.AlignSelf(s.Stretch), s.NoShrink(true),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Border) }))
	ui.Column().Key(key).Style(
		s.Height(s.Fill), s.AlignSelf(s.Stretch), s.MinHeight(0), s.Width(width), s.NoShrink(true),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), headerPad, s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
			ui.Icon(icon).Style(s.FontSize(15), s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }))
			ui.Text(title).Style(s.FontSize(14), s.FontWeight(600), s.Grow(1), s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }))
			if headerExtra != nil {
				headerExtra()
			}
			lobeStyledActionIcon(lucide.X(), action.ActionIconProps{
				Variant: action.ActionIconBorderless, BlockSize: 24, GlyphSize: 13,
				TitleText: rt.tr("关闭"),
			}, staticBool(false)).OnClick(onClose)
		})
		body()
	})
}

func (rt *browserUI) renderToolbarFor(id string) {
	tabUI := rt.tabUIs[id]
	tab := rt.activeTab(id)
	if tabUI == nil || tab == nil {
		return
	}
	st := rt.st
	tr := rt.tr
	onStartPage := func() bool { return strings.TrimSpace(tabUI.pageURL.Get()) == "" }
	ui.Column().Style(
		s.Width(s.Fill), s.NoShrink(true),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
	).Children(func() {
		ui.Row().Key("bw-toolbar").Style(
			s.Width(s.Fill), s.Padding(8, 16, 8, 12), s.Align(s.Center), s.Gap(6),
		).Children(func() {
			browserToolbarIcon(nil, action.ActionIconProps{
				TitleText: tr("后退"), IconSource: lobeBackIcon(),
			}, func() bool { return !tabUI.canGoBack.Get() }).OnClick(func() { rt.app.browserGoBack(st, tab) })
			browserToolbarIcon(nil, action.ActionIconProps{
				TitleText: tr("前进"), IconSource: lobeForwardIcon(),
			}, func() bool { return !tabUI.canGoForward.Get() }).OnClick(func() { rt.app.browserGoForward(st, tab) })
			browserToolbarIcon(nil, action.ActionIconProps{
				TitleText: func() string {
					if tabUI.loading.Get() {
						return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "停止加载")
					}
					return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "刷新页面")
				},
				IconSource: func() *ui.SVG {
					if tabUI.loading.Get() {
						return lucide.X()
					}
					return lucide.RotateCw()
				},
			}, func() bool { return onStartPage() && !tabUI.loading.Get() }).OnClick(func() { rt.app.browserReload(st, tab) })
			browserToolbarIcon(lucide.Home(), action.ActionIconProps{
				TitleText: tr("主页"), ActiveWhen: onStartPage,
			}, staticBool(false)).OnClick(func() { rt.app.browserNavigateHome(st, tab) })

			ui.Box().Style(s.Grow(1), s.MinWidth(0), s.Padding(0, 4)).Children(func() {
				in := field.Input(tabUI.address, field.InputProps{
					Variant: field.InputOutlined, Size: theme.Middle,
					PlaceholderText: tr("输入网址或搜索内容"), Prefix: lucide.Search(),
				})
				in.Label(tr("地址栏"))
				in.Style(s.Width(s.Fill), s.Padding(0, 22, 0, 0))
				rt.addressEl = in
				st.mu.Lock()
				addressFocused := st.addressFocus == tab.id
				st.mu.Unlock()
				if addressFocused {
					in.AutoFocus()
					in.SetTextSelection(0, math.MaxInt)
				}
				focusFromPointer := false
				selectAllOnRelease := false
				in.OnChange(func() {
					focusFromPointer = false
					selectAllOnRelease = false
					st.mu.Lock()
					tab.addressInput = tabUI.address.Peek()
					st.mu.Unlock()
				})
				in.OnFocus(func(focused bool) {
					st.mu.Lock()
					if focused {
						st.addressFocus = tab.id
					} else if st.addressFocus == tab.id {
						st.addressFocus = ""
					}
					st.mu.Unlock()
					if focused {
						// Only arm click-select-all when focus arrived via a pointer press
						// on an unfocused address bar (not via Cmd+L, Tab, or AutoFocus).
						focusFromPointer = !in.FocusVisible()
						selectAllOnRelease = false
						if tabUI.address.Peek() != "" {
							in.SetTextSelection(0, math.MaxInt)
						}
					} else {
						focusFromPointer = false
						selectAllOnRelease = false
					}
				})
				in.OnPointer(func(ev ui.PointerEvent) {
					switch ev.Kind {
					case ui.PointerPress:
						if ev.Button == 0 && ev.Clicks == 1 && focusFromPointer {
							selectAllOnRelease = true
						} else {
							selectAllOnRelease = false
						}
						focusFromPointer = false
					case ui.PointerRelease:
						if ev.Button == 0 && selectAllOnRelease {
							selectAllOnRelease = false
							if start, end := in.TextSelection(); start == end && tabUI.address.Peek() != "" {
								in.SetTextSelection(0, math.MaxInt)
							}
						}
					case ui.PointerCancel:
						focusFromPointer = false
						selectAllOnRelease = false
					}
				})
				in.OnSubmit(func() {
					focusFromPointer = false
					selectAllOnRelease = false
					st.mu.Lock()
					tab.addressInput = tabUI.address.Peek()
					st.mu.Unlock()
					rt.app.browserSubmitAddress(st, tab)
					rt.blurBrowserAddress(tab)
				})
				in.OnShortcut(0, ui.KeyEscape, func() {
					focusFromPointer = false
					selectAllOnRelease = false
					if ui.Current().ShortcutRepeated() || rt.app.browserEscape(st) {
						return
					}
					st.mu.Lock()
					tab.addressInput = tab.url
					st.mu.Unlock()
					setSignal(tabUI.address, tab.url)
					rt.blurBrowserAddress(tab)
				})
				ui.Show(func() bool { return in.Focused() && tabUI.address.Get() != "" }, func() {
					clearBtn := ui.ButtonBase().Key("bw-address-clear")
					clearBtn.TabStop(false).KeepFocus()
					clearBtn.Label(tr("清空"))
					clearBtn.Style(
						s.Position(s.Absolute), s.Right(12), s.Top(0), s.Bottom(0),
						s.Width(20), s.Align(s.Center), s.Justify(s.Center),
						s.Cursor(s.CursorPointer),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(
								s.TextColor(tk.TextTertiary),
								s.Hover(s.TextColor(tk.TextSecondary)),
							)
						}),
					)
					clearBtn.OnClick(func() {
						focusFromPointer = false
						selectAllOnRelease = false
						if !in.FocusWithin() {
							in.Focus()
						}
						if in.Focused() {
							in.ReplaceText(0, math.MaxInt, "")
						} else {
							setSignal(tabUI.address, "")
						}
						st.mu.Lock()
						tab.addressInput = ""
						st.mu.Unlock()
					})
					clearBtn.Children(func() { ui.Icon(lucide.CircleX()).Style(s.FontSize(14)) })
				})
			})

			ui.Show(func() bool {
				return strings.TrimSpace(tabUI.pageURL.Get()) != "" &&
					math.Abs(tabUI.zoom.Get()-browserZoomDefault) > 0.001
			}, func() {
				action.Button(func() string {
					return fmt.Sprintf("%d%%", int(math.Round(tabUI.zoom.Get()*100)))
				}, action.ButtonProps{Variant: action.Filled, Size: theme.Small}).Tooltip(tr("重置")).OnClick(func() {
					rt.app.browserResetZoom(st, tab)
				})
			})

			browserToolbarIcon(nil, action.ActionIconProps{
				TitleText: func() string {
					if tabUI.muted.Get() {
						return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "取消静音")
					}
					return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "静音")
				},
				ActiveWhen: func() bool { return tabUI.muted.Get() },
				IconSource: func() *ui.SVG {
					if tabUI.muted.Get() {
						return lucide.VolumeX()
					}
					return lucide.Volume2()
				},
			}, staticBool(false)).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				if tabUI.muted.Get() {
					return s.TextColor(tk.Error)
				}
				return s.Attr{}
			})).OnClick(func() { rt.app.browserToggleMute(st, tab) })

			rt.renderUASwitcher()

			browserToolbarIcon(lucide.Star(), action.ActionIconProps{
				ActiveWhen: func() bool { return tabUI.bookmarked.Get() },
				TitleText: func() string {
					if tabUI.bookmarked.Get() {
						return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "取消收藏")
					}
					return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "添加书签")
				},
			}, func() bool { return onStartPage() || (rt.app.store != nil && rt.bookmarkBusy.Get()) }).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
				if tabUI.bookmarked.Get() && !onStartPage() {
					return s.TextColor(tk.Warning)
				}
				return s.Attr{}
			})).OnClick(func() { rt.app.browserToggleBookmark(st, tab) })

			ui.DynamicOn(func() bool { return len(rt.w.browser.bookmarks.Get()) > 0 }, func(hasAny bool) {
				browserBadgeDot(func() bool { return hasAny },
					func(tk *theme.Tokens) s.Color { return tk.TextSecondary }, func() {
						browserToolbarIcon(lucide.Bookmark(), action.ActionIconProps{
							TitleText:  tr("书签"),
							ActiveWhen: func() bool { return rt.w.browser.showBookmarks.Get() },
						}, staticBool(false)).OnClick(func() { st.setShowBookmarks(!st.showBookmarks) })
					})
			})

			historyTooltip := func() string {
				label := i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "历史记录")
				if rt.w.browser.historyPaused.Get() {
					label = i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "已暂停记录浏览历史")
				}
				return browserShortcutTooltip(string(rt.w.appearance.resolvedLang.Get()), runtime.GOOS, label, "Y", false)
			}
			ui.DynamicOn(func() bool { return rt.w.browser.historyPaused.Get() }, func(paused bool) {
				browserBadgeDot(func() bool { return paused },
					func(tk *theme.Tokens) s.Color { return tk.Warning }, func() {
						browserToolbarIcon(lucide.History(), action.ActionIconProps{
							TitleText:  historyTooltip,
							ActiveWhen: func() bool { return rt.w.browser.showHistory.Get() },
						}, staticBool(false)).OnClick(func() { rt.app.browserToggleHistoryDrawer(st) })
					})
			})

			ui.Show(func() bool { return rt.snifferTotal.Get() > 0 }, func() {
				rt.renderSnifferPill()
			}, func() {
				browserToolbarIcon(lucide.Radar(), action.ActionIconProps{
					TitleText:  tr("视频嗅探"),
					ActiveWhen: func() bool { return rt.w.browser.showSniffer.Get() },
				}, staticBool(false)).OnClick(func() { st.setShowSniffer(!st.showSniffer) })
			})
		})
		layout.Divider(layout.DividerProps{})
	})
}

func (rt *browserUI) renderSnifferPill() {
	st := rt.st
	hovered := ui.NewSignal(false)
	pressed := ui.NewSignal(false)
	pill := ui.ButtonBase().Key("bw-sniffer-pill").Style(
		s.Direction(s.Horizontal), s.Height(28), s.PaddingX(9), s.Gap(5),
		s.Align(s.Center), s.Radius(6), s.NoShrink(true), s.Cursor(s.CursorPointer),
		s.BorderWidth(1),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			switch {
			case rt.w.browser.showSniffer.Get() || pressed.Get():
				return s.Of(s.Background(tk.SuccessFillSecondary), s.BorderColor(tk.SuccessBorderHover))
			case hovered.Get():
				return s.Of(s.Background(tk.SuccessBgHover), s.BorderColor(tk.SuccessBorderHover))
			default:
				return s.Of(s.Background(tk.SuccessFillTertiary), s.BorderColor(tk.SuccessBorder))
			}
		}),
	).Label(rt.tr("视频嗅探"))
	pill.OnHover(func(in bool) { hovered.Set(in) })
	pill.OnPress(func(down bool) { pressed.Set(down) })
	pill.Children(func() {
		ui.Icon(lucide.Radar()).Style(s.FontSize(14), s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.SuccessText) }))
		ui.Text(func() string {
			return i18n.Tf(string(rt.w.appearance.resolvedLang.Get()), "%d 个视频流", rt.snifferTotal.Get())
		}).Style(s.FontSize(12), s.FontWeight(500), s.SingleLine(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.SuccessText) }))
	})
	pill.OnClick(func() { st.setShowSniffer(!st.showSniffer) })
}

// renderFindBar draws the compact Safari-style inline find-in-page bar below the toolbar
// when Cmd+F is active on a webpage tab.
func (rt *browserUI) renderFindBar() {
	ui.Show(func() bool {
		id := rt.w.browser.activeTabID.Get()
		tabUI := rt.tabUIs[id]
		if tabUI == nil || !rt.w.browser.findOpen.Get() {
			return false
		}
		return strings.TrimSpace(tabUI.pageURL.Get()) != ""
	}, func() {
		rt.renderFindBarBody()
	})
}

func (rt *browserUI) renderFindBarBody() {
	st := rt.st
	tr := rt.tr
	findQuery := rt.w.browser.findQuery
	hasQuery := func() bool { return strings.TrimSpace(findQuery.Get()) != "" }
	ui.Column().Key("bw-findbar").Style(
		s.Width(s.Fill), s.NoShrink(true),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
	).Children(func() {
		ui.Row().Style(
			s.Width(s.Fill), s.Padding(6, 16, 6, 12), s.Align(s.Center),
			s.Justify(s.End), s.Gap(6),
		).Children(func() {
			ui.Column().Style(s.Width(240), s.MinWidth(0)).Children(func() {
				in := field.Input(findQuery, field.InputProps{
					Variant:         field.InputOutlined,
					Size:            theme.Small,
					PlaceholderText: tr("页面内查找"),
					Prefix:          lucide.Search(),
				})
				in.Label(tr("页面内查找"))
				in.Style(s.Width(s.Fill))
				rt.findEl = in
				st.mu.Lock()
				focusPending := st.findFocusPending
				st.findFocusPending = false
				st.mu.Unlock()
				if focusPending {
					in.AutoFocus()
					in.SetTextSelection(0, math.MaxInt)
				}
				in.OnChange(func() {
					st.mu.Lock()
					st.findQuery = findQuery.Peek()
					st.mu.Unlock()
					rt.app.browserScheduleFind(st, mygo.FindOptions{}, browserFindDebounce)
				})
				in.OnTextKey(func(k ui.TextKey) bool {
					if k.Key != ui.KeyEnter || k.Mods&^ui.Shift != 0 {
						return false
					}
					backward := k.Mods&ui.Shift != 0
					rt.app.browserRunFind(st, mygo.FindOptions{FindNext: true, Backward: backward})
					return true
				})
				in.OnShortcut(0, ui.KeyEscape, func() {
					if ui.Current().ShortcutRepeated() {
						return
					}
					rt.app.browserEscapeOrStop(st)
				})
			})
			ui.Show(func() bool {
				return hasQuery() && (rt.w.browser.findMatches.Get() > 0 || rt.w.browser.findOpen.Get())
			}, func() {
				ui.Text(func() string {
					return fmt.Sprintf("%d / %d", rt.w.browser.findActive.Get(), rt.w.browser.findMatches.Get())
				}).Style(s.FontSize(11.5), s.SingleLine(true), s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if rt.w.browser.findMatches.Get() == 0 {
							return s.TextColor(tk.TextTertiary)
						}
						return s.TextColor(tk.TextSecondary)
					}))
			})
			lobeStyledActionIcon(lucide.ChevronUp(), action.ActionIconProps{
				Variant: action.ActionIconBorderless, BlockSize: 24, GlyphSize: 14,
				TitleText: tr("上一个"),
			}, func() bool { return !hasQuery() }).OnClick(func() {
				rt.app.browserRunFind(st, mygo.FindOptions{FindNext: true, Backward: true})
			})
			lobeStyledActionIcon(lucide.ChevronDown(), action.ActionIconProps{
				Variant: action.ActionIconBorderless, BlockSize: 24, GlyphSize: 14,
				TitleText: tr("下一个"),
			}, func() bool { return !hasQuery() }).OnClick(func() {
				rt.app.browserRunFind(st, mygo.FindOptions{FindNext: true})
			})
			lobeStyledActionIcon(lucide.X(), action.ActionIconProps{
				Variant: action.ActionIconBorderless, BlockSize: 24, GlyphSize: 13,
				TitleText: tr("关闭"),
			}, staticBool(false)).OnClick(func() { rt.app.browserCloseFind(st) })
		})
		layout.Divider(layout.DividerProps{})
	})
}

// renderBody lays the content beside the mutually exclusive right-hand drawers.
func (rt *browserUI) renderBody() {
	ui.Row().Key("browser-body").Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
	).Children(func() {
		// The row centers children vertically by default. A WebView has no intrinsic height.
		ui.Column().Key("browser-content").Style(
			s.Grow(1), s.MinWidth(0), s.MinHeight(0), s.AlignSelf(s.Stretch),
		).Children(func() {
			rt.renderContent()
		})
		ui.Show(rt.w.browser.showBookmarks, func() { rt.renderBookmarksDrawer() })
		ui.Show(rt.w.browser.showHistory, func() { rt.renderHistoryDrawer() })
		ui.Show(rt.w.browser.showSniffer, func() { rt.renderSnifferDrawer() })
	})
}

// renderContent shows the start page, every open tab's native page (hidden
// while its tab is not active), or the active tab's headless preview card.
func (rt *browserUI) renderContent() {
	ui.Box().Key("bw-page").Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Overflow(s.Clip),
	).Children(func() {
		ui.Show(func() bool {
			tabUI := rt.tabUIs[rt.w.browser.activeTabID.Get()]
			return tabUI != nil && strings.TrimSpace(tabUI.pageURL.Get()) == "" && !tabUI.hasView.Get()
		}, func() {
			rt.renderHome()
		})
		ui.For(rt.webViews, func(item browserWebViewItem) string { return item.ID }, func(item browserWebViewItem) {
			ui.WebView(item.View).Key(item.ID).Style(s.Width(s.Fill), s.Height(s.Fill)).Hidden(func() bool {
				return rt.w.browser.activeTabID.Get() != item.ID
			})
		})
		ui.Show(func() bool {
			tabUI := rt.tabUIs[rt.w.browser.activeTabID.Get()]
			return tabUI != nil && strings.TrimSpace(tabUI.pageURL.Get()) != "" && !tabUI.hasView.Get()
		}, func() {
			// Key the card on the tab: switching between two headless tabs
			// keeps the Show body mounted, so without this remount the card
			// would keep showing, and retrying, the tab it was built for.
			ui.DynamicOn(func() string { return rt.w.browser.activeTabID.Get() }, func(string) {
				rt.renderPreviewCard()
			})
		})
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
	browserHistoryDrawerWidth   float32 = 341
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

// homeColumns is the home page's live column count: the window's width minus an
// open drawer and the home column's padding.
func (rt *browserUI) homeColumns() int {
	winW := rt.w.size.Get().Width
	if winW <= 0 {
		return browserHomeGridColumns(0)
	}
	switch {
	case rt.w.browser.showSniffer.Get():
		winW -= browserSnifferDrawerWidth
	case rt.w.browser.showBookmarks.Get():
		winW -= browserBookmarksDrawerWidth
	case rt.w.browser.showHistory.Get():
		winW -= browserHistoryDrawerWidth
	}
	return browserHomeGridColumns(winW - browserHomeHorizontalGutter)
}

// renderHome draws the nine preset sites and the recent-bookmarks strip.
func (rt *browserUI) renderHome() {
	ui.DynamicOn(rt.homeColumns, func(columns int) {
		rt.renderHomeGrid(columns)
	})
}

func (rt *browserUI) renderHomeGrid(columns int) {
	st := rt.st
	tr := rt.tr
	layout.ScrollArea(layout.ScrollAreaProps{}, func() {
		ui.Column().Style(s.Width(s.Fill), s.Align(s.Center)).Children(func() {
			ui.Column().Style(
				s.Width(s.Fill), s.MaxWidth(760), s.Padding(36, 24, 36, 24), s.Gap(24),
			).Children(func() {
				presets := browser.DefaultPresets()
				ui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
					ui.Text(tr("常用网站")).Style(s.FontSize(13), s.FontWeight(600), s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }))
					ui.Column().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
						for start := 0; start < len(presets); start += columns {
							rt.renderPresetRow(presets[start:], columns)
						}
					})
				})

				ui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
						ui.Text(tr("书签")).Style(s.FontSize(13), s.FontWeight(600), s.Grow(1), s.SingleLine(true),
							theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }))
						action.Button(tr("全部"), action.ButtonProps{
							Variant: action.Text,
							Size:    theme.Small,
						}).OnClick(func() { st.setShowBookmarks(true) })
					})
					rt.renderBookmarkError()
					ui.Show(func() bool { return len(rt.w.browser.bookmarks.Get()) == 0 }, func() {
						ui.Row().Key("bw-home-empty-bookmarks").Style(
							s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Padding(14, 16),
							s.Radius(12), s.BorderWidth(1),
							theme.Style(func(tk *theme.Tokens) s.Attr {
								return s.Of(s.Background(tk.FillQuaternary), s.BorderColor(tk.BorderSecondary))
							}),
						).Children(func() {
							ui.Icon(lucide.Bookmark()).Style(s.FontSize(14), s.NoShrink(true),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
							ui.Text(tr("暂无书签")).Style(s.FontSize(12.5), s.SingleLine(true),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
						})
					})
					recent := ui.NewMemoFunc(func() []model.BrowserBookmark {
						list := rt.w.browser.bookmarks.Get()
						if len(list) > 6 {
							list = list[:6]
						}
						return list
					}, nil)
					ui.For(recent, func(bm model.BrowserBookmark) string { return bm.RecordID }, func(bm model.BrowserBookmark) {
						rt.renderRecentBookmarkChip(bm)
					})
				})
			})
		})
	}).Style(s.Width(s.Fill), s.Height(s.Fill))
}

func (rt *browserUI) renderPresetRow(presets []browser.PresetSite, columns int) {
	visible := len(presets)
	if visible > columns {
		visible = columns
	}
	ui.Row().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
		for i := 0; i < visible; i++ {
			rt.renderPresetTile(presets[i])
		}
		for i := visible; i < columns; i++ {
			ui.Box().Style(s.Grow(1))
		}
	})
}

// renderPresetTile draws one shortcut card of the start page.
func (rt *browserUI) renderPresetTile(preset browser.PresetSite) {
	hovered := ui.NewSignal(false)
	pressed := ui.NewSignal(false)
	tile := ui.ButtonBase().Key("bw-preset-"+preset.ID).Style(
		s.Direction(s.Vertical), s.Basis(0), s.Grow(1), s.Shrink(1), s.MinWidth(0),
		s.Align(s.Start), s.Justify(s.Center), s.Padding(12, 14), s.MinHeight(72),
		s.Radius(14), s.Cursor(s.CursorPointer), s.BorderWidth(1),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			bg, border := browserCardSurface(tk, hovered.Get(), pressed.Get())
			return s.Of(s.Background(bg), s.BorderColor(border))
		}),
	).Label(rt.tr(preset.Name))
	tile.OnHover(func(in bool) { hovered.Set(in) })
	tile.OnPress(func(down bool) { pressed.Set(down) })
	tile.Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
			if bmp := browserPresetIconBitmap(preset.ID); bmp != nil {
				ui.Box().Style(
					s.Width(42), s.Height(42), s.Radius(10), s.Overflow(s.Clip),
					s.NoShrink(true), s.BorderWidth(1),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }),
				).Children(func() {
					img := ui.Image(bmp)
					img.Fit(ui.Cover)
					img.Style(s.Width(s.Fill), s.Height(s.Fill))
				})
			} else {
				ui.Box().Style(
					s.Width(42), s.Height(42), s.Radius(10), s.Align(s.Center),
					s.Justify(s.Center), s.NoShrink(true), s.Background(browserPresetAccent(preset.ID)),
					s.BorderWidth(1),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }),
				).Children(func() {
					ui.Icon(browserPresetIcon(preset.ID)).Style(s.FontSize(20), s.TextColor(s.Hex("#FFFFFF")))
				})
			}
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
				ui.Text(rt.tr(preset.Name)).Style(s.FontSize(14), s.FontWeight(600), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }))
				ui.Text(browserHostOf(preset.URL)).Style(s.FontSize(11.5), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
			})
		})
	})
	tile.OnClick(func() {
		tab := rt.activeTab(rt.w.browser.activeTabID.Peek())
		if tab != nil {
			rt.app.browserLoadURL(rt.st, tab, preset.URL)
		}
	})
}

func (rt *browserUI) renderRecentBookmarkChip(bm model.BrowserBookmark) {
	st := rt.st
	hovered := ui.NewSignal(false)
	pressed := ui.NewSignal(false)
	chip := ui.ButtonBase().Key("bw-recent-bm-"+bm.RecordID).Style(
		s.Direction(s.Horizontal), s.Basis(0), s.Grow(1), s.Shrink(1), s.MinWidth(0),
		s.Align(s.Center), s.Gap(10), s.Padding(9, 12), s.Radius(10),
		s.Cursor(s.CursorPointer), s.BorderWidth(1),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			bg, border := browserCardSurface(tk, hovered.Get(), pressed.Get())
			return s.Of(s.Background(bg), s.BorderColor(border))
		}),
	).Label(bm.Title)
	chip.OnHover(func(in bool) { hovered.Set(in) })
	chip.OnPress(func(down bool) { pressed.Set(down) })
	host := browserHostOf(bm.URL)
	chip.Children(func() {
		ui.Icon(lucide.Bookmark()).Style(s.FontSize(14), s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
			ui.Text(bm.Title).Style(s.FontSize(12.5), s.FontWeight(500), s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }))
			if host != "" {
				ui.Text(host).Style(s.FontSize(11), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
			}
		})
	})
	chip.OnClick(func() {
		if tab := rt.activeTab(rt.w.browser.activeTabID.Peek()); tab != nil {
			rt.app.browserLoadURL(st, tab, bm.URL)
		}
		st.setShowBookmarks(false)
	})
}

// browserCardSurface returns opaque surface and border colors for start-page cards so hovering
// or pressing lifts the card subtly above tk.BgContainer instead of becoming translucent over tk.BgLayout.
// It blends concrete theme tokens: symbolic s.Palette colors would blend as black.
func browserCardSurface(tk *theme.Tokens, hovered, pressed bool) (bg, border s.Color) {
	switch {
	case pressed:
		return theme.Mix(tk.BgContainer, tk.Text, 0.08), tk.Border
	case hovered:
		return theme.Mix(tk.BgContainer, tk.Text, 0.04), tk.Border
	default:
		return tk.BgContainer, tk.BorderSecondary
	}
}

// renderPreviewCard shows recovery actions when the tab has no native web view.
func (rt *browserUI) renderPreviewCard() {
	st := rt.st
	tr := rt.tr
	tabUI, tab := rt.activeTabUI()
	if tabUI == nil || tab == nil {
		return
	}
	c := ui.Current()
	needsRuntime := runtime.GOOS == "windows" && !mygo.WebViewAvailable()
	ui.Column().Key("bw-headless-card").Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
		s.Padding(28), s.Gap(10),
	).Children(func() {
		ui.Box().Style(s.Width(52), s.Height(52), s.Radius(14), s.Align(s.Center),
			s.Justify(s.Center),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillSecondary) }),
		).Children(func() {
			ui.Icon(lucide.Globe()).Style(s.FontSize(26),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
		})
		ui.Text(func() string { return tabUI.title.Get() }).Style(
			s.FontSize(15), s.FontWeight(600), s.SingleLine(true), s.MaxWidth(480),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }))
		ui.Text(func() string { return tabUI.pageURL.Get() }).Style(s.FontSize(11.5), s.SingleLine(true), s.MaxWidth(480),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
		showUnavailable := func() bool {
			return needsRuntime || tabUI.attachErr.Get() != ""
		}
		ui.Show(showUnavailable, func() {
			ui.Text(func() string {
				return strings.TrimRight(i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "内置浏览器不可用："), ":： ")
			}).Style(s.FontSize(15), s.FontWeight(600), s.TextAlign(s.Center), s.MaxWidth(520),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }))
			if needsRuntime {
				ui.Text(tr("Microsoft Edge WebView2 运行时不可用，请安装或修复后重试。")).Style(
					s.FontSize(13), s.TextAlign(s.Center), s.MaxWidth(520),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
			}
			ui.Show(func() bool { return tabUI.attachErr.Get() != "" }, func() {
				ui.Text(func() string {
					return browserAttachErrorText(string(rt.w.appearance.resolvedLang.Get()), tabUI.attachErr.Get())
				}).Style(s.FontSize(13), s.TextAlign(s.Center), s.MaxWidth(520),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
			})
		}, func() {
			ui.Show(tabUI.stopped, func() {
				ui.Text(tr("页面加载已停止，请选择重试重新加载。")).Style(
					s.FontSize(13), s.TextAlign(s.Center), s.MaxWidth(520),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
			}, func() {
				ui.Text(tr("当前环境未启用内置网页视图，嗅探到的视频流仍可用 饼干TV 播放")).Style(
					s.FontSize(11.5), s.TextAlign(s.Center), s.MaxWidth(520),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
			})
		})
		ui.Row().Style(s.Gap(8), s.Wrap(true), s.Justify(s.Center)).Children(func() {
			if needsRuntime {
				action.Button(tr("下载 WebView2 运行时"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).OnClick(func() { c.OpenURL(browserWebView2RuntimeURL) })
			}
			action.Button(tr("重试"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() { rt.app.browserLoadURL(st, tab, tabUI.pageURL.Peek()) })
			action.Button(tr("在浏览器中打开"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).OnClick(func() { c.OpenURL(tabUI.pageURL.Peek()) })
		})
	})
}

// renderBookmarksDrawer draws the right-hand saved-pages panel.
func (rt *browserUI) renderBookmarksDrawer() {
	st := rt.st
	tr := rt.tr
	rt.renderSideDrawer("bw-bookmarks-drawer", 340, lucide.Bookmark(), tr("书签"), s.Padding(10, 14), nil, func() { st.setShowBookmarks(false) }, func() {
		ui.Text(func() string {
			return fmt.Sprintf(i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "已收藏 %d / 100"),
				len(rt.w.browser.bookmarks.Get()))
		}).Style(s.FontSize(11), s.Padding(0, 14, 8, 14),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
		layout.Divider(layout.DividerProps{})
		ui.Column().Key("bw-bookmarks-body").Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
			ui.Show(func() bool { return rt.bookmarkErr.Get() != "" }, func() {
				ui.Column().Style(s.Width(s.Fill), s.NoShrink(true), s.Padding(8, 12, 0, 10)).Children(func() {
					rt.renderBookmarkError()
				})
			})
			ui.Show(func() bool { return len(rt.w.browser.bookmarks.Get()) == 0 }, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(32, 18), s.Align(s.Center),
					s.Justify(s.Center)).Children(func() {
					ui.Text(tr("暂无书签")).Style(s.FontSize(12.5),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
				})
			}, func() {
				ui.List(rt.w.browser.bookmarks, func(bm model.BrowserBookmark) string { return bm.RecordID },
					func(bm model.BrowserBookmark, row ui.ListRow) {
						rt.renderBookmarkRow(bm)
					}).Style(
					s.Width(s.Fill), s.Grow(1), s.Padding(8, 12, 8, 10), s.Gap(2))
			})
		})
	})
}

func (rt *browserUI) renderBookmarkError() {
	ui.Show(func() bool { return rt.bookmarkErr.Get() != "" }, func() {
		ui.Text(func() string { return rt.bookmarkErr.Get() }).Style(s.FontSize(11.5), s.SingleLine(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }))
		ui.Show(func() bool { return rt.app.store != nil }, func() {
			action.Button(rt.tr("重试"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).OnClick(func() { rt.app.refreshBrowserBookmarks(rt.st) })
		})
	})
}

// renderBookmarkRow draws one saved page with open and delete actions.
func (rt *browserUI) renderBookmarkRow(bm model.BrowserBookmark) {
	st := rt.st
	hovered := ui.NewSignal(false)
	pressed := ui.NewSignal(false)
	displayURL := redactDisplayURL(bm.URL)
	// The button's accessible name is the whole text it shows (title, then URL):
	// a name repeating only part of it would be read twice by assistive
	// technology and listed twice by a Tester.
	name := bm.Title
	if displayURL != "" {
		if name != "" {
			name += " "
		}
		name += displayURL
	}
	ui.Row().Key("bw-bm-row-"+bm.RecordID).Style(
		s.Width(s.Fill), s.Align(s.Center), s.Gap(2),
	).Children(func() {
		open := ui.ButtonBase().Key("bw-bm-"+bm.RecordID).Style(
			s.Direction(s.Horizontal), s.Basis(0), s.Grow(1), s.Shrink(1), s.MinWidth(0),
			s.Align(s.Center), s.Gap(8), s.Padding(6, 8),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadius) }),
			s.Cursor(s.CursorPointer),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				switch {
				case pressed.Get():
					return s.Background(tk.FillSecondary)
				case hovered.Get():
					return s.Background(tk.FillQuaternary)
				}
				return s.Attr{}
			}),
		).Label(name)
		open.OnHover(func(in bool) { hovered.Set(in) })
		open.OnPress(func(down bool) { pressed.Set(down) })
		open.Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
				ui.Text(bm.Title).Style(s.FontSize(12.5), s.FontWeight(500), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }))
				ui.Text(displayURL).Style(s.FontSize(10.5), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
			})
		})
		open.OnClick(func() {
			if tab := rt.activeTab(rt.w.browser.activeTabID.Peek()); tab != nil {
				rt.app.browserLoadURL(st, tab, bm.URL)
			}
			st.setShowBookmarks(false)
		})
		lobeStyledActionIcon(lucide.Trash2(), action.ActionIconProps{
			Variant: action.ActionIconBorderless, BlockSize: 24, GlyphSize: 12,
			TitleText: rt.tr("删除书签"),
		}, staticBool(false)).OnClick(func() { rt.app.browserRemoveBookmark(st, bm) })
	})
}

// renderHistoryDrawer draws the right-hand persistent browsing history panel.
func (rt *browserUI) renderHistoryDrawer() {
	st := rt.st
	tr := rt.tr
	historyQuery := rt.w.browser.historyQuery
	rt.renderSideDrawer("bw-history-drawer", 340, lucide.History(), tr("历史记录"), s.Padding(10, 14, 6, 14), func() {
		ui.Show(func() bool { return rt.historyTotal.Get() > 0 }, func() {
			ui.Text(func() string { return fmt.Sprintf("%d", rt.historyTotal.Get()) }).Style(
				s.FontSize(11), s.SingleLine(true), s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
		})
	}, func() { st.setShowHistory(false) }, func() {

		ui.Column().Style(s.Width(s.Fill), s.Padding(0, 14, 8, 14), s.Gap(8),
			s.NoShrink(true)).Children(func() {
			search := field.SearchBar(historyQuery, field.SearchBarProps{
				PlaceholderText: tr("搜索历史标题或网址"),
				Variant:         field.InputOutlined,
				Size:            theme.Small,
			})
			search.Label(tr("搜索历史标题或网址"))
			search.Style(s.Width(s.Fill))
			st.mu.Lock()
			focusPending := st.historyFocusPending
			st.historyFocusPending = false
			st.mu.Unlock()
			if focusPending {
				search.AutoFocus()
				search.SetTextSelection(0, math.MaxInt)
			}
			search.OnChange(func() {
				st.mu.Lock()
				st.historyQuery = historyQuery.Peek()
				st.mu.Unlock()
				rt.refreshHistoryItems()
			})

			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				choice.Switch(rt.recordingOn, choice.SwitchProps{
					Size:      theme.Small,
					LabelText: tr("记录历史"),
				}).Disabled(func() bool { return !rt.prefsReady.Get() }).OnChange(func() {
					// OnChange runs after the switch has set its bound signal, so
					// the new value is the user's choice. OnClick heard the press
					// without that ordering and could pause the wrong way.
					rt.app.browserSetHistoryPaused(st, !rt.recordingOn.Peek())
				})
				ui.Text(tr("记录历史")).Style(s.FontSize(12), s.SingleLine(true), s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }))
				ui.Show(rt.w.browser.historyPaused, func() {
					ui.Box().Style(s.Padding(1, 6), s.Radius(4), s.NoShrink(true), s.BorderWidth(1),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(s.Background(tk.WarningBg), s.BorderColor(tk.WarningBorder))
						}),
					).Children(func() {
						ui.Text(tr("已暂停")).Style(s.FontSize(10.5), s.FontWeight(500), s.SingleLine(true),
							theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.WarningText) }))
					})
				})
				ui.Box().Style(s.Grow(1))
				clearBtn := action.Button(tr("清空历史"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				})
				clearBtn.Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }))
				clearBtn.Disabled(func() bool { return rt.historyTotal.Get() == 0 })
				clearBtn.OnClick(func() {
					if rt.historyTotal.Peek() > 0 {
						open := !rt.historyClearConfirm.Peek()
						rt.historyClearConfirm.Set(open)
						st.mu.Lock()
						st.historyClearConfirm = open
						st.mu.Unlock()
					}
				})
				browserAttachedPopover(rt, "bw-history-clear-popover", clearBtn, rt.historyClearConfirm, func(open bool) {
					st.mu.Lock()
					st.historyClearConfirm = open
					st.mu.Unlock()
				}, func(panel ui.Element) {
					ui.Column().Style(s.Padding(10, 12), s.Gap(8), s.MinWidth(200)).Children(func() {
						ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
							ui.Icon(lucide.TriangleAlert()).Style(s.FontSize(14), s.NoShrink(true),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }))
							ui.Text(tr("确定清空全部浏览历史？")).Style(s.FontSize(12.5), s.FontWeight(600),
								s.SingleLine(true),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }))
						})
						ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(6)).Children(func() {
							action.Button(tr("取消"), action.ButtonProps{
								Variant: action.Default,
								Size:    theme.Small,
							}).KeepFocus().OnClick(func() {
								rt.historyClearConfirm.Set(false)
								st.mu.Lock()
								st.historyClearConfirm = false
								st.mu.Unlock()
							})
							confirm := ui.ButtonBase().Key("bw-history-clear-confirm").Style(
								s.Height(24), s.Padding(0, 10), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusSM) }),
								s.Align(s.Center), s.Justify(s.Center), s.Cursor(s.CursorPointer),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Error) }),
							).KeepFocus().Label(tr("确认清空"))
							confirm.Children(func() {
								ui.Text(tr("确认清空")).Style(s.FontSize(12), s.FontWeight(600),
									s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
							})
							confirm.OnClick(func() { rt.app.browserClearHistory(st) })
						})
					})
				})
			})
		})

		ui.Show(rt.w.browser.historyPaused, func() {
			ui.Row().Key("bw-history-paused-banner").Style(
				s.Width(s.Fill), s.Padding(6, 14), s.Align(s.Center), s.Gap(6),
				s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.WarningBg) }),
			).Children(func() {
				ui.Icon(lucide.Pause()).Style(s.FontSize(12), s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.WarningText) }))
				ui.Text(tr("已暂停记录浏览历史，新访问的页面不会保存到历史记录")).Style(
					s.FontSize(11), s.Grow(1),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.WarningText) }))
			})
		})

		layout.Divider(layout.DividerProps{})

		ui.Column().Key("bw-history-body").Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
			ui.Show(func() bool { return rt.historyErr.Get() != "" }, func() {
				ui.Column().Style(s.Width(s.Fill), s.NoShrink(true), s.Padding(8, 12, 0, 10)).Children(func() {
					ui.Text(func() string { return rt.historyErr.Get() }).Style(s.FontSize(11.5),
						s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }))
					ui.Show(func() bool { return rt.app.store != nil }, func() {
						action.Button(tr("重试"), action.ButtonProps{
							Variant: action.Text,
							Size:    theme.Small,
						}).OnClick(func() { rt.app.refreshBrowserHistory(st) })
					})
				})
			})
			ui.Show(func() bool {
				return rt.historyTotal.Get() == 0 && rt.historyErr.Get() == ""
			}, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(32, 18), s.Align(s.Center),
					s.Justify(s.Center)).Children(func() {
					ui.Text(tr("暂无历史记录")).Style(s.FontSize(12.5),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
				})
			})
			ui.Show(func() bool {
				return rt.historyTotal.Get() > 0 && len(rt.w.browser.history.Get()) == 0 &&
					rt.historyErr.Get() == ""
			}, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(32, 18), s.Align(s.Center),
					s.Justify(s.Center)).Children(func() {
					ui.Text(tr("没有匹配的历史记录")).Style(s.FontSize(12.5),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
				})
			})
			ui.Show(func() bool { return len(rt.w.browser.history.Get()) > 0 }, func() {
				ui.List(rt.w.browser.history, func(item browserHistoryListItem) string {
					if item.isHeader {
						return "hdr-" + item.headerKey
					}
					return item.entry.ID
				}, func(item browserHistoryListItem, row ui.ListRow) {
					rt.renderHistoryListItem(item)
				}).Style(s.Width(s.Fill), s.Grow(1), s.Padding(8, 12, 8, 10), s.Gap(2))
			})
		})
	})
}

func (rt *browserUI) refreshHistoryItems() {
	items := rt.st.filteredBrowserHistoryItems(time.Now())
	if !sameBrowserHistoryItems(rt.w.browser.history.Peek(), items) {
		rt.w.browser.history.Set(items)
	}
}

func (rt *browserUI) renderHistoryListItem(item browserHistoryListItem) {
	if item.isHeader {
		ui.Text(func() string {
			return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), item.headerKey)
		}).Style(
			s.FontSize(11), s.FontWeight(600), s.Padding(6, 8, 2, 8), s.SingleLine(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
		return
	}
	lang := func() i18n.Lang { return rt.w.appearance.resolvedLang.Get() }
	rt.app.renderBrowserHistoryRow(rt.st, item, lang)
}

// renderBrowserHistoryRow draws one history entry with open and delete actions.
// lang is read in the row's bindings so a language change re-isolates the
// mixed-direction values without rebuilding the drawer.
func (a *app) renderBrowserHistoryRow(st *browserWindowState, item browserHistoryListItem, lang func() i18n.Lang) {
	entry := item.entry
	displayURL := func() string { return i18n.IsolateDisplayLTR(lang(), item.displayURL) }
	title := func() string {
		if strings.TrimSpace(entry.Title) != "" {
			return entry.Title
		}
		if entry.Host != "" {
			return i18n.IsolateDisplayLTR(lang(), entry.Host)
		}
		return displayURL()
	}
	hovered := ui.NewSignal(false)
	pressed := ui.NewSignal(false)
	ui.Row().Key("bw-hist-row-"+entry.ID).Style(
		s.Width(s.Fill), s.Align(s.Center), s.Gap(2),
	).Children(func() {
		open := ui.ButtonBase().Key("bw-hist-"+entry.ID).Style(
			s.Direction(s.Horizontal), s.Basis(0), s.Grow(1), s.Shrink(1), s.MinWidth(0),
			s.Align(s.Center), s.Gap(8), s.Padding(6, 8), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadius) }),
			s.Cursor(s.CursorPointer),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				switch {
				case pressed.Get():
					return s.Background(tk.FillSecondary)
				case hovered.Get():
					return s.Background(tk.FillQuaternary)
				}
				return s.Attr{}
			}),
		).Label(title)
		open.OnHover(func(in bool) { hovered.Set(in) })
		open.OnPress(func(down bool) { pressed.Set(down) })
		open.Children(func() {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
					ui.Text(title).Style(s.FontSize(12.5), s.FontWeight(500), s.Grow(1), s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }))
					if item.timeLabel != "" {
						ui.Text(func() string { return i18n.IsolateDisplayLTR(lang(), item.timeLabel) }).Style(
							s.FontSize(10.5), s.SingleLine(true), s.NoShrink(true),
							theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
					}
				})
				ui.Text(displayURL).Style(s.FontSize(10.5), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
			})
		})
		open.OnClick(func() {
			if ui.Current().Modifiers()&(ui.Cmd|ui.Shift) != 0 {
				a.browserOpenLinkInTab(st, st.activeTab(), entry.URL)
			} else if tab := st.activeTab(); tab != nil {
				a.browserLoadURL(st, tab, entry.URL)
			}
			st.setShowHistory(false)
		})
		lobeStyledActionIcon(lucide.Trash2(), action.ActionIconProps{
			Variant: action.ActionIconBorderless, BlockSize: 24, GlyphSize: 12,
			TitleText: func() string { return i18n.TForLang(lang(), "删除历史记录") },
		}, staticBool(false)).OnClick(func() { a.browserDeleteHistoryEntry(st, entry.ID) })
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

// renderSnifferDrawer draws the sniffed-streams panel with filters and actions.
func (rt *browserUI) renderSnifferDrawer() {
	st := rt.st
	tr := rt.tr
	tabUI, _ := rt.activeTabUI()
	if tabUI == nil {
		return
	}
	// The drawer outlives tab switches: resolve the active tab inside the
	// binding so "立即嗅探" follows a start-page tab of any tab, not the one
	// that was active when the drawer mounted.
	onStartPage := func() bool {
		active := rt.tabUIs[rt.w.browser.activeTabID.Get()]
		return active == nil || strings.TrimSpace(active.pageURL.Get()) == ""
	}
	rt.renderSideDrawer("bw-sniffer-drawer", 366, lucide.Radar(), tr("视频嗅探"), s.Padding(10, 14), nil, func() { st.setShowSniffer(false) }, func() {
		ui.DynamicOn(func() string { return rt.w.browser.snifferFilter.Get() }, func(selected string) {
			ui.Row().Style(s.Width(s.Fill), s.Padding(0, 12), s.Gap(6), s.NoShrink(true),
				s.Wrap(true)).Children(func() {
				for _, option := range browserSnifferFilterOptions(func(key string) string { return key }) {
					variant := action.Default
					if selected == option.key {
						variant = action.Primary
					}
					key := option.key
					action.Button(func() string {
						return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), option.label)
					}, action.ButtonProps{
						Variant: variant,
						Size:    theme.Small,
					}).OnClick(func() {
						setSignal(rt.w.browser.snifferFilter, key)
						st.mu.Lock()
						st.snifferFilter = key
						st.mu.Unlock()
						st.wakeBrowserSniffer()
						// Republish the collections so the drawer re-filters the
						// streams it already holds: a filter change shows its
						// result at once, without waiting for new captures.
						st.publishBrowser(changeBrowserCollections)
					})
				}
			})
		})
		ui.Row().Style(s.Width(s.Fill), s.Padding(8, 12, 8, 12), s.Gap(6), s.Align(s.Center),
			s.NoShrink(true)).Children(func() {
			lobeButton(tr("立即嗅探"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}, func() bool { return onStartPage() || rt.manualBusy.Get() }).OnClick(func() {
				rt.app.browserDrainSnifferNow(st)
			})
			ui.Show(rt.manualBusy, func() {
				feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(
					s.AlignSelf(s.Center), s.NoShrink(true))
			})
			lobeButton(tr("清空"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}, func() bool { return rt.snifferTotal.Get() == 0 }).OnClick(func() {
				rt.app.browserClearSniffer(st)
			})
			ui.Text(func() string {
				return i18n.Tf(string(rt.w.appearance.resolvedLang.Get()), "%d 个视频流", rt.snifferTotal.Get())
			}).Style(s.FontSize(11), s.Grow(1), s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
		})
		layout.Divider(layout.DividerProps{})
		ui.Column().Key("bw-cards-body").Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
			ui.Show(func() bool { return len(rt.sniffer.Get()) == 0 }, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(32, 18), s.Align(s.Center),
					s.Justify(s.Center), s.Gap(6)).Children(func() {
					ui.Icon(lucide.Radar()).Style(s.FontSize(22),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextQuaternary) }))
					ui.Text(tr("暂无嗅探结果")).Style(s.FontSize(12.5),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
				})
			}, func() {
				ui.List(rt.sniffer, func(card browserSnifferCard) string { return card.key },
					func(card browserSnifferCard, row ui.ListRow) {
						rt.renderStreamCard(card)
					}).Style(s.Width(s.Fill), s.Grow(1), s.Padding(8, 12, 8, 10), s.Gap(8))
			})
		})
	})
}

// renderStreamCard draws one sniffed stream with its direct actions.
func (rt *browserUI) renderStreamCard(card browserSnifferCard) {
	tr := rt.tr
	stream := card.stream
	kindLabel := func() string {
		label, _ := browserKindTag(stream.Kind, func(key string) string {
			return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), key)
		})
		return label
	}
	_, kindColor := browserKindTag(stream.Kind, func(key string) string { return key })
	format := card.format
	formatLabel := func() string {
		if format == "" {
			return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "未知")
		}
		return format
	}
	favoriteLabel := func() string {
		rt.catalogRev.Get()
		lang := rt.w.appearance.resolvedLang.Get()
		favorited := false
		if len(rt.app.favoriteKeys) > 0 {
			favorited = rt.app.favoriteKeys[rt.app.browserChannelKey(stream, lang)]
		}
		if favorited {
			return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "取消收藏")
		}
		return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "收藏")
	}
	favorite := func() {
		if err := rt.app.toggleFavoriteFromConfig(nil, rt.app.browserChannelFromStream(stream)); err != nil {
			rt.app.setNotice(err.Error(), true)
		}
	}
	layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).Key(card.key).Style(
		s.Width(s.Fill), s.Padding(10, 12), s.Gap(6), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadius) }),
		s.BorderWidth(1),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
			lobeTag(formatLabel, card.color, display.TagFilled)
			lobeTag(kindLabel, kindColor, display.TagBorderless)
			if stream.MediaMode == "vod" {
				label := func() string {
					text := i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "点播")
					if stream.DurationSec > 0 {
						text += " · " + formatMediaDuration(time.Duration(stream.DurationSec*float64(time.Second)))
					}
					return text
				}
				lobeTag(label, card.color, display.TagBorderless)
			} else if stream.MediaMode == "live" {
				lobeTag(tr("直播"), card.color, display.TagBorderless)
			}
			if stream.Quality != "" {
				lobeTag(stream.Quality, card.color, display.TagBorderless)
			}
			ui.Text(card.time).Style(s.FontSize(10), s.Grow(1), s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
		})
		ui.Text(redactDisplayURL(stream.URL)).Style(s.FontSize(11), s.SingleLine(true),
			s.MinWidth(0), s.Shrink(1),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
		// Wrap keeps the actions of a narrow drawer readable: non-CJK labels run past a 366-DIP
		// panel when they share one line, so the row flows onto a second line instead of clipping.
		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center), s.Wrap(true)).Children(func() {
			action.Button(tr("用 饼干TV 播放"), action.ButtonProps{
				Variant: action.Primary,
				Size:    theme.Small,
			}).OnClick(func() { rt.app.browserPlayStream(stream) })
			action.Button(tr("添加到配置"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(func() {
				if err := rt.app.browserAddStreamToConfig(stream); err != nil {
					rt.app.setNotice(err.Error(), true)
				}
			})
			action.Button(favoriteLabel, action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).OnClick(favorite)
			lobeStyledActionIcon(lucide.Copy(), action.ActionIconProps{
				Variant: action.ActionIconBorderless, BlockSize: 24, GlyphSize: 13,
				TitleText: tr("拷贝链接"),
			}, staticBool(false)).OnClick(func() {
				rt.app.copyToClipboard(stream.URL, "已复制链接")
			})
		})
	})
}

// browserChannelKey names the favorite identity of a sniffed stream without
// touching the tab's render cache, so rows keyed by stream stay correct when
// new streams reorder the list.
func (a *app) browserChannelKey(stream browser.SniffedStream, lang i18n.Lang) string {
	return browserChannelForStream(stream, func(key string) string {
		return i18n.TForLang(lang, key)
	}).Key()
}

// renderStatusBar shows an ephemeral bottom strip only when a status or error message is
// present, with a dismiss button and without reserving a permanent footer bar.
func (rt *browserUI) renderStatusBar() {
	st := rt.st
	ui.Show(func() bool { return strings.TrimSpace(rt.w.browser.statusMsg.Get()) != "" }, func() {
		ui.Column().Key("bw-status-bar").Style(
			s.Width(s.Fill), s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
		).Children(func() {
			layout.Divider(layout.DividerProps{})
			ui.Row().Style(s.Width(s.Fill), s.Padding(4, 12), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text(func() string { return rt.w.browser.statusMsg.Get() }).Style(
					s.FontSize(11), s.SingleLine(true), s.Grow(1), s.MinWidth(0),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if rt.w.browser.statusErr.Get() {
							return s.TextColor(tk.Error)
						}
						return s.TextColor(tk.TextDescription)
					}),
				)
				lobeStyledActionIcon(lucide.X(), action.ActionIconProps{
					Variant: action.ActionIconBorderless, BlockSize: 20, GlyphSize: 11,
					TitleText: rt.tr("关闭"),
				}, staticBool(false)).OnClick(func() { st.dismissStatus() })
			})
		})
	})
}

// browserAttachedPopover shows content beside anchor while open, without a
// built-in Escape shortcut: the window's own Escape ordering (Find, then the
// popover, then the drawer) decides what closes.
func browserAttachedPopover(rt *browserUI, key string, anchor ui.Element, open *ui.Signal[bool], onDismiss func(bool), content func(panel ui.Element)) {
	ui.Show(open, func() {
		ui.AttachTo(anchor, ui.Placement{Side: ui.SideBottom, Align: s.End, Offset: 2}, func(panel ui.Element) {
			panel.Key(key).Style(
				s.BorderWidth(1),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					return s.Of(s.Background(tk.BgContainer), s.BorderColor(tk.Border))
				}),
				theme.ElevateAttr(theme.BoxShadowSecondary),
			)
			panel.OnPressOutside(func() {
				open.Set(false)
				if onDismiss != nil {
					onDismiss(false)
				}
			})
			content(panel)
		})
	})
}

// renderUASwitcher draws the toolbar User-Agent preset button and popover.
func (rt *browserUI) renderUASwitcher() {
	st := rt.st
	uaTooltip := func() string {
		preset, _ := rt.effectiveUAPreset()
		label := i18n.TForLang(rt.w.appearance.resolvedLang.Get(), "切换 User-Agent")
		if preset != browser.UAPresetDefault {
			spec := browser.UAPresetByID(preset)
			if spec.ID == browser.UAPresetCustom {
				label = i18n.TForLang(rt.w.appearance.resolvedLang.Get(), spec.LabelKey)
			}
		}
		return browserShortcutTooltip(string(rt.w.appearance.resolvedLang.Get()), runtime.GOOS, label, "U", true)
	}
	anchor := ui.ButtonBase().Key("bw-ua-btn").Style(
		s.Direction(s.Horizontal), s.Height(28), s.PaddingX(8), s.Gap(5), s.Align(s.Center),
		s.Radius(6), s.NoShrink(true), s.Cursor(s.CursorPointer), s.BorderWidth(1),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			if rt.uaOpen.Get() {
				return s.Of(s.Background(tk.PrimaryBgHover), s.BorderColor(tk.PrimaryBorderHover))
			}
			return s.Of(s.Background(tk.PrimaryBg), s.BorderColor(tk.PrimaryBorder))
		}),
	).Label(uaTooltip).Tooltip(uaTooltip)
	anchor.Children(func() {
		ui.Icon(func() *ui.SVG {
			rt.uaRev.Get()
			preset, _ := rt.effectiveUAPreset()
			switch preset {
			case browser.UAPresetMobileIOS, browser.UAPresetMobileAndroid:
				return lucide.Smartphone()
			case browser.UAPresetCustom:
				return lucide.SlidersHorizontal()
			default:
				return lucide.Monitor()
			}
		}).Style(s.FontSize(13), s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.PrimaryText) }))
		ui.Show(func() bool {
			rt.uaRev.Get()
			preset, override := rt.effectiveUAPreset()
			return override || preset != browser.UAPresetDefault
		}, func() {
			ui.Text(func() string {
				rt.uaRev.Get()
				preset, _ := rt.effectiveUAPreset()
				badge := browser.UAPresetByID(preset).ShortBadgeKey
				if badge == "" {
					badge = "系统"
				}
				return i18n.TForLang(rt.w.appearance.resolvedLang.Get(), badge)
			}).Style(s.FontSize(11.5), s.FontWeight(500), s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.PrimaryText) }))
		})
	})
	anchor.OnClick(func() { rt.app.browserToggleUAPopover(st, rt.currentActiveTab()) })

	browserAttachedPopover(rt, "bw-ua-popover", anchor, rt.uaOpen, func(open bool) {
		st.mu.Lock()
		st.uaPopoverOpen = open
		st.mu.Unlock()
	}, func(panel ui.Element) {
		rt.renderUAPopoverBody()
	})
}

// effectiveUAPreset returns the active tab's effective preset and whether it is
// a per-tab override.
func (rt *browserUI) effectiveUAPreset() (preset string, override bool) {
	st := rt.st
	id := rt.w.browser.activeTabID.Peek()
	st.mu.Lock()
	defer st.mu.Unlock()
	var tab *browserTab
	for _, t := range st.tabs {
		if t.id == id {
			tab = t
			break
		}
	}
	_, preset = st.effectiveTabUALocked(tab)
	override = tab != nil && tab.uaOverrideEnabled
	return browser.NormalizeUAPreset(preset), override
}

func (rt *browserUI) currentActiveTab() *browserTab {
	return rt.activeTab(rt.w.browser.activeTabID.Peek())
}

func (rt *browserUI) effectiveUAString() string {
	st := rt.st
	tab := rt.currentActiveTab()
	st.mu.Lock()
	ua, _ := st.effectiveTabUALocked(tab)
	if ua != "" {
		st.mu.Unlock()
		return ua
	}
	cached := st.defaultUA
	if cached == "" && runtime.GOOS == "darwin" {
		cached = st.darwinDefaultUA
	}
	if cached == "" && runtime.GOOS == "windows" {
		cached = st.windowsDefaultUA
	}
	if cached == "" && tab != nil {
		cached = strings.TrimSpace(tab.userAgent)
	}
	st.mu.Unlock()
	return cached
}

func (rt *browserUI) renderUAPopoverBody() {
	st := rt.st
	tr := rt.tr
	draftPreset := func() string { return browser.NormalizeUAPreset(rt.uaDraftPreset.Get()) }
	prefsReady := func() bool { return rt.prefsReady.Get() }
	ui.Column().Key("bw-ua-popover-body").Style(s.Width(312), s.Padding(12), s.Gap(8)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			ui.Icon(lucide.Globe()).Style(s.FontSize(14), s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }))
			ui.Text(tr("切换 User-Agent")).Style(s.FontSize(13), s.FontWeight(600), s.Grow(1),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }))
			ui.Show(func() bool {
				rt.uaRev.Get()
				_, override := rt.effectiveUAPreset()
				return override
			}, func() {
				ui.Box().Style(s.Padding(2, 6), s.Radius(4), s.NoShrink(true), s.BorderWidth(1),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.Background(tk.PrimaryBg), s.BorderColor(tk.PrimaryBorder))
					}),
				).Children(func() {
					ui.Text(tr("当前标签")).Style(s.FontSize(10.5), s.FontWeight(500), s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.PrimaryText) }))
				})
			})
		})

		ui.Column().Style(s.Width(s.Fill), s.Gap(2)).Children(func() {
			for _, opt := range browser.UAPresets() {
				opt := opt
				rt.renderUAOption(opt, draftPreset, prefsReady, tr)
			}
		})

		ui.Show(func() bool { return draftPreset() == browser.UAPresetCustom }, func() {
			ui.Column().Key("bw-ua-custom-box").Style(s.Width(s.Fill), s.Gap(6),
				s.Padding(4, 0, 2, 0)).Children(func() {
				in := field.Input(rt.uaDraftCustom, field.InputProps{
					Variant:         field.InputOutlined,
					Size:            theme.Small,
					PlaceholderText: tr("输入自定义 User-Agent（最多 512 字节）"),
					InvalidWhen:     func() bool { return rt.uaDraftErr.Get() != "" },
				})
				in.Label(tr("自定义 UA"))
				in.Style(s.Width(s.Fill))
				in.Disabled(func() bool { return !prefsReady() })
				in.AutoFocus()
				in.OnChange(func() {
					// Keep the canonical draft with the text: a validation
					// error republishes the session, and must not restore the
					// stale draft over what the user is typing.
					draft := rt.uaDraftCustom.Peek()
					st.mu.Lock()
					st.uaDraftCustom = draft
					if st.uaDraftErr != "" {
						st.uaDraftErr = ""
					}
					st.mu.Unlock()
					if rt.uaDraftErr.Peek() != "" {
						rt.uaDraftErr.Set("")
					}
				})
				in.OnSubmit(func() {
					tab := rt.currentActiveTab()
					_ = rt.app.browserApplyUserAgent(st, tab, browser.UAPresetCustom,
						rt.uaDraftCustom.Peek(), rt.uaDraftTabOnly.Peek())
				})
				in.OnShortcut(0, ui.KeyEscape, func() {
					if !ui.Current().ShortcutRepeated() {
						rt.app.browserEscapeOrStop(st)
					}
				})
				ui.Show(func() bool { return rt.uaDraftErr.Get() != "" }, func() {
					ui.Text(func() string { return rt.uaDraftErr.Get() }).Style(s.FontSize(11),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }))
				})
				ui.Row().Style(s.Width(s.Fill), s.Justify(s.End)).Children(func() {
					action.Button(tr("应用并刷新"), action.ButtonProps{
						Variant: action.Primary,
						Size:    theme.Small,
					}).Disabled(func() bool { return !prefsReady() }).OnClick(func() {
						tab := rt.currentActiveTab()
						_ = rt.app.browserApplyUserAgent(st, tab, browser.UAPresetCustom,
							rt.uaDraftCustom.Peek(), rt.uaDraftTabOnly.Peek())
					})
				})
			})
		})

		layout.Divider(layout.DividerProps{})

		tabOnly := choice.Checkbox(rt.uaDraftTabOnly, tr("仅应用于当前标签页"), choice.CheckboxProps{}).
			Disabled(func() bool { return !prefsReady() })
		tabOnly.OnChange(func() {
			// Persist the checkbox with the draft too, so a validation error's
			// session republish keeps the user's choice.
			only := rt.uaDraftTabOnly.Peek()
			st.mu.Lock()
			st.uaDraftTabOnly = only
			st.mu.Unlock()
		})

		ui.Column().Style(s.Width(s.Fill), s.Gap(2), s.Padding(6, 8),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusSM) }),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillQuaternary) }),
		).Children(func() {
			ui.Text(tr("当前生效 UA")).Style(s.FontSize(10.5), s.FontWeight(500), s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
			ui.Text(func() string {
				rt.uaRev.Get()
				return browserDisplayUA(string(rt.w.appearance.resolvedLang.Get()), rt.effectiveUAString())
			}).Style(s.FontSize(11), s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
		})
	})
}

func (rt *browserUI) renderUAOption(opt browser.UAPresetSpec, draftPreset func() string, prefsReady func() bool, tr func(string) func() string) {
	st := rt.st
	hovered := ui.NewSignal(false)
	pressed := ui.NewSignal(false)
	selected := func() bool { return draftPreset() == opt.ID }
	row := ui.ButtonBase().Key("bw-ua-opt-"+opt.ID).Style(
		s.Direction(s.Horizontal), s.Width(s.Fill), s.Align(s.Center), s.Gap(8),
		s.Padding(6, 8), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadius) }), s.Cursor(s.CursorPointer),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			switch {
			case selected():
				return s.Background(tk.PrimaryBg)
			case pressed.Get():
				return s.Background(tk.FillSecondary)
			case hovered.Get():
				return s.Background(tk.FillQuaternary)
			}
			return s.Attr{}
		}),
	).Label(tr(opt.LabelKey)).Disabled(func() bool { return !prefsReady() })
	row.OnHover(func(in bool) { hovered.Set(in) })
	row.OnPress(func(down bool) { pressed.Set(down) })
	row.Children(func() {
		var optIcon *ui.SVG
		switch opt.ID {
		case browser.UAPresetMobileIOS, browser.UAPresetMobileAndroid:
			optIcon = lucide.Smartphone()
		case browser.UAPresetCustom:
			optIcon = lucide.SlidersHorizontal()
		default:
			optIcon = lucide.Monitor()
		}
		ui.Icon(optIcon).Style(s.FontSize(13), s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				if selected() {
					return s.TextColor(tk.PrimaryText)
				}
				return s.TextColor(tk.TextSecondary)
			}))
		ui.Text(tr(opt.LabelKey)).Style(s.FontSize(12.5), s.FontWeight(500), s.Grow(1), s.SingleLine(true),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				if selected() {
					return s.TextColor(tk.PrimaryText)
				}
				return s.TextColor(tk.Text)
			}))
		ui.Show(selected, func() {
			ui.Icon(lucide.Check()).Style(s.FontSize(13), s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.PrimaryText) }))
		})
	})
	row.OnClick(func() {
		tab := rt.currentActiveTab()
		if opt.ID == browser.UAPresetCustom {
			rt.uaDraftPreset.Set(browser.UAPresetCustom)
			rt.uaDraftErr.Set("")
			st.mu.Lock()
			st.uaDraftPreset = browser.UAPresetCustom
			st.uaDraftErr = ""
			st.mu.Unlock()
			browserSurfaceFocus(st.hostWindow())
			return
		}
		_ = rt.app.browserApplyUserAgent(st, tab, opt.ID, "", rt.uaDraftTabOnly.Peek())
	})
}

// blurBrowserAddress returns the keyboard focus to the tab's live page.
func (rt *browserUI) blurBrowserAddress(tab *browserTab) {
	rt.st.mu.Lock()
	if rt.st.addressFocus == tab.id {
		rt.st.addressFocus = ""
	}
	wv := tab.webView
	rt.st.mu.Unlock()
	browserFocusView(wv)
}
