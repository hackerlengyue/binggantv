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
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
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

	"kankan/internal/browser"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/source"
	"kankan/internal/store"
)

// browserSnifferPollInterval is how often the window drains the injected sniffer script of the
// active tab. It is short enough for a stream to appear while the user is still on the page and
// long enough that evaluating one small script costs nothing noticeable.
const browserSnifferPollInterval = 1500 * time.Millisecond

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
type browserTab struct {
	id           string
	title        string
	url          string
	addressInput string
	loading      bool
	muted        bool
	stopped      bool
	webView      *mygo.WebView
	viewGen      uint64
	navGen       uint64
	stopGen      uint64
	collector    *browser.StreamCollector
	attachErr    string
}

// browserWindowState holds everything one browser window shows. mu guards the tab list, the
// active tab, the host window, the drain in flight and the fields the polling goroutine reads
// (url/title/webView); the render pass runs on the UI thread and reads plain fields.
type browserWindowState struct {
	mu              sync.Mutex
	hostWin         *mygo.Window
	tabs            []*browserTab
	activeTabID     string
	showBookmarks   bool
	showSniffer     bool
	snifferFilter   string
	bookmarks       []model.BrowserBookmark
	bookmarksLoaded bool
	bookmarkErr     string
	statusMsg       string
	statusErr       bool
	pollStop        chan struct{}
	drainSeq        uint64
	drainCancel     context.CancelFunc
	drainTab        *browserTab
	drainManual     bool
	// addressHandle identifies the toolbar's address input across builds, so Cmd+L can put
	// the caret (and the selection) there from the keyboard shortcut pass.
	addressHandle ui.Handle
}

// browserStates keys per-window browser state by app, so this file needs no field on app.
var browserStates sync.Map // map[*app]*browserWindowState

func newBrowserTab() *browserTab {
	return &browserTab{id: store.NewID("btab"), collector: browser.NewStreamCollector()}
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
	a.refreshBrowserBookmarks(st)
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
	tabs := st.tabs
	views := make([]*mygo.WebView, 0, len(tabs))
	for _, tab := range tabs {
		if tab.webView != nil {
			views = append(views, tab.webView)
			tab.webView = nil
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
	return st.statusMsg, st.statusErr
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
	return st.hasTabLocked(tab) && tab.webView == wv && tab.viewGen == viewGen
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
	tab.stopped = false
	tab.stopGen++
	st.mu.Unlock()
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
	return st.drainCancel != nil && st.drainManual
}

// browserDrainRequest snapshots what one drain started from: the tab and page it reads, the
// generations that must still match for its result to count, and the page context the streams it
// finds carry.
type browserDrainRequest struct {
	tab       *browserTab
	webView   *mygo.WebView
	viewGen   uint64
	navGen    uint64
	pageURL   string
	title     string
	userAgent string
	manual    bool
}

// browserDrainResult is one finished drain waiting to be applied on the UI thread.
type browserDrainResult struct {
	request browserDrainRequest
	raw     string
	err     error
}

// browserDrainEvalFunc evaluates the drain script of one page. Tests replace browserDrainEval to
// simulate a page that never answers.
type browserDrainEvalFunc func(wv *mygo.WebView, ctx context.Context) (any, error)

// errBrowserNoPage reports that a drain target has no live page left to evaluate.
var errBrowserNoPage = errors.New("没有可嗅探的页面")

// browserDrainEval is the drain evaluation the window uses. It is context-bounded, so the
// sniffer goroutine returns even when the page stopped answering or its view was destroyed.
var browserDrainEval browserDrainEvalFunc = func(wv *mygo.WebView, ctx context.Context) (any, error) {
	if wv == nil || wv.IsDestroyed() {
		return nil, errBrowserNoPage
	}
	return wv.Page().EvalContext(ctx, browser.DrainSniffedJS())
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
	if st.hostWin == nil {
		return browserDrainRequest{}, false
	}
	tab := st.activeTabLocked()
	if tab == nil || tab.webView == nil || tab.viewGen == 0 || tab.webView.IsDestroyed() {
		return browserDrainRequest{}, false
	}
	return browserDrainRequest{
		tab:     tab,
		webView: tab.webView,
		viewGen: tab.viewGen,
		navGen:  tab.navGen,
		pageURL: tab.url,
		title:   tab.title,
	}, true
}

// beginBrowserDrain starts the cancellation scope of one drain, replacing (and canceling) the
// drain in flight. The returned sequence identifies it for finishBrowserDrain. ok is false when a
// background drain must stand down because a manual sniff owns the slot: the poll tick then skips
// instead of canceling the user's sniff, while an explicit manual sniff still takes over.
func (st *browserWindowState) beginBrowserDrain(target *browserTab, manual bool) (context.Context, context.CancelFunc, uint64, bool) {
	st.mu.Lock()
	if !manual && st.drainCancel != nil && st.drainManual {
		st.mu.Unlock()
		return nil, nil, 0, false
	}
	prev := st.drainCancel
	st.drainSeq++
	seq := st.drainSeq
	ctx, cancel := context.WithTimeout(context.Background(), browserSnifferDrainTimeout)
	st.drainCancel = cancel
	st.drainTab = target
	st.drainManual = manual
	st.mu.Unlock()
	if prev != nil {
		prev()
	}
	return ctx, cancel, seq, true
}

// finishBrowserDrain clears the drain handle beginBrowserDrain installed, if it still is the
// current one.
func (st *browserWindowState) finishBrowserDrain(seq uint64) {
	st.mu.Lock()
	if st.drainSeq == seq {
		st.drainCancel = nil
		st.drainTab = nil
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
	st.drainManual = false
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
	if st.drainTab != tab {
		st.mu.Unlock()
		return
	}
	cancel := st.drainCancel
	st.drainCancel = nil
	st.drainTab = nil
	st.drainManual = false
	st.drainSeq++
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// startBrowserSnifferPolling starts the per-window drain ticker once.
func (a *app) startBrowserSnifferPolling(st *browserWindowState) {
	st.mu.Lock()
	if st.pollStop != nil {
		st.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	st.pollStop = stop
	st.mu.Unlock()
	go func() {
		ticker := time.NewTicker(browserSnifferPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if st.manualDrainOwnsSlot() {
					// A manual sniff owns the drain slot: skip this tick instead of
					// canceling the user's sniff before its own deadline.
					continue
				}
				a.drainBrowserSniffer(st)
			}
		}
	}()
}

// stopBrowserSnifferPolling stops the drain ticker if it runs, and aborts a drain in flight.
func (st *browserWindowState) stopBrowserSnifferPolling() {
	st.mu.Lock()
	stop := st.pollStop
	st.pollStop = nil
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
	a.runBrowserDrain(st, req)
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
	ctx, cancel, seq, ok := st.beginBrowserDrain(req.tab, req.manual)
	if !ok {
		return
	}
	defer st.finishBrowserDrain(seq)
	defer cancel()
	req.userAgent = browserUserAgentOf(req.webView)
	raw, evalErr := eval(req.webView, ctx)
	payload, _ := raw.(string)
	// The result only ever lands in this window's sniffer drawer, so the dispatch dirties the
	// browser window alone instead of every open window.
	a.dispatchTo(winScopeBrowser, func() {
		a.completeBrowserDrain(st, req, payload, evalErr)
	})
}

// browserDrainCurrent reports whether the page a drain started from is still the active page of
// this window: same tab, same WebView, same view and navigation generation.
func (st *browserWindowState) browserDrainCurrent(req browserDrainRequest) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.hasTabLocked(req.tab) || st.activeTabLocked() != req.tab {
		return false
	}
	return req.tab.webView == req.webView && req.tab.viewGen == req.viewGen && req.tab.navGen == req.navGen
}

// completeBrowserDrain applies a finished drain on the UI thread. A drain whose tab, view or page
// generation changed meanwhile (Home, a new page, a closed tab) is dropped, so a late answer can
// never restore an old page or refill the collector with another page's streams.
func (a *app) completeBrowserDrain(st *browserWindowState, req browserDrainRequest, raw string, evalErr error) {
	added, applied := a.applyBrowserDrainResult(st, browserDrainResult{request: req, raw: raw, err: evalErr})
	if !req.manual {
		return
	}
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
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
	if res.err != nil || res.request.tab == nil {
		return 0, false
	}
	if !st.browserDrainCurrent(res.request) {
		return 0, false
	}
	if payload := strings.TrimSpace(res.raw); payload == "" || payload == "[]" {
		return 0, true
	}
	return a.ingestSniffedJSON(st, res.request.tab, res.raw, res.request.pageURL, res.request.title, res.request.userAgent), true
}

// ingestSniffedJSON classifies the raw drain payload, adds the streams to the tab's collector,
// and returns how many were new. It is the shared entry point of the poller, the manual
// "sniff now" button, and the tests.
func (a *app) ingestSniffedJSON(st *browserWindowState, tab *browserTab, rawJSON, pageURL, pageTitle, userAgent string) int {
	if tab == nil {
		return 0
	}
	if tab.collector == nil {
		tab.collector = browser.NewStreamCollector()
	}
	streams := browser.ParseSniffedJSON(rawJSON, pageURL, pageTitle, userAgent)
	added := 0
	for _, stream := range streams {
		if tab.collector.Add(stream) {
			added++
		}
	}
	if added > 0 {
		// The new streams are drawn by this window's sniffer drawer only: the scoped dispatch is
		// the repaint request, without dirtying the main, player or settings windows.
		a.dispatchTo(winScopeBrowser, func() {})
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
	req.manual = true
	a.startBrowserDrain(st, req)
	return 0
}

// browserClearSniffer drops every stream collected by the active tab.
func (a *app) browserClearSniffer(st *browserWindowState) {
	tab := st.activeTab()
	if tab == nil {
		return
	}
	if tab.collector != nil {
		tab.collector.Clear()
	}
	st.setStatus(i18n.T(a.settings.language, "已清空嗅探结果"), false)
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

// browserPlayableCount counts the streams the sniffer badge offers (ads excluded).
func browserPlayableCount(streams []browser.SniffedStream) int {
	n := 0
	for _, stream := range streams {
		if stream.Kind == browser.StreamPrimary || stream.Kind == browser.StreamBackup {
			n++
		}
	}
	return n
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
	defer st.mu.Unlock()
	if len(st.tabs) >= browser.MaxTabs {
		st.statusMsg = i18n.Tf(a.settings.language, "最多同时打开 %d 个标签页", browser.MaxTabs)
		st.statusErr = true
		return nil
	}
	tab := newBrowserTab()
	st.tabs = append(st.tabs, tab)
	st.activeTabID = tab.id
	st.statusMsg = ""
	st.statusErr = false
	return tab
}

// browserActivateTab selects a tab by id, aborting the previous tab's sniff in flight.
func (a *app) browserActivateTab(st *browserWindowState, id string) {
	changed := false
	st.mu.Lock()
	for _, tab := range st.tabs {
		if tab.id == id {
			changed = st.activeTabID != id
			st.activeTabID = id
			break
		}
	}
	st.mu.Unlock()
	if changed {
		st.cancelBrowserDrain()
	}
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
	wv := closed.webView
	wasActive := st.activeTabID == id
	closed.webView = nil
	closed.viewGen++
	closed.navGen++
	closed.stopGen++
	st.tabs = append(st.tabs[:idx:idx], st.tabs[idx+1:]...)
	if wasActive {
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
	}
	st.mu.Unlock()
	if wasActive {
		st.cancelBrowserDrainFor(closed)
	}
	if wv != nil && !wv.IsDestroyed() {
		wv.Destroy()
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

// browserNavigate turns one address-bar entry into a URL and loads it.
func (a *app) browserNavigate(st *browserWindowState, tab *browserTab, input string) {
	if tab == nil {
		return
	}
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		st.setStatus(i18n.T(a.settings.language, "请输入网页地址或搜索内容"), true)
		return
	}
	normalized, err := browser.NormalizeAddressInput(trimmed)
	if err != nil {
		st.setStatus(i18n.T(a.settings.language, err.Error()), true)
		return
	}
	// An address-bar entry is an explicit navigation: whatever the sniffer collected belongs to
	// the page the user is leaving, even when the entry stays on the same site.
	browserClearCollectedStreams(tab)
	a.browserLoadURL(st, tab, normalized)
}

// browserLoadURL loads a normalized URL into a tab, creating its web view on first navigation.
func (a *app) browserLoadURL(st *browserWindowState, tab *browserTab, rawURL string) {
	if tab == nil {
		return
	}
	normalized, err := browser.NormalizeAddressInput(strings.TrimSpace(rawURL))
	if err != nil {
		st.setStatus(i18n.T(a.settings.language, err.Error()), true)
		return
	}
	hosted := st.hostWindow() != nil
	st.mu.Lock()
	previousURL := tab.url
	tab.url = normalized
	tab.addressInput = normalized
	tab.attachErr = ""
	tab.loading = hosted
	tab.stopped = false
	tab.navGen++
	tab.stopGen++
	wv := tab.webView
	st.mu.Unlock()
	// A page on another site starts with an empty collector; a same-site load (a reload, a link
	// inside the site) keeps the streams the sniffer already found there.
	if browserPageOrigin(previousURL) != browserPageOrigin(normalized) {
		browserClearCollectedStreams(tab)
	}
	st.cancelBrowserDrainFor(tab)
	st.setStatus("", false)
	if wv != nil && !wv.IsDestroyed() {
		if err := wv.Page().LoadURL(normalized); err != nil {
			st.setStatus(i18n.T(a.settings.language, "页面加载失败：")+err.Error(), true)
			st.mu.Lock()
			tab.loading = false
			st.mu.Unlock()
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

// browserEnsureWebView creates the tab's native page with the sniffer preload script, or loads
// the new URL when the page already exists.
func (a *app) browserEnsureWebView(st *browserWindowState, tab *browserTab, target string) {
	if tab == nil {
		return
	}
	win := st.hostWindow()
	if win == nil {
		return
	}
	st.mu.Lock()
	existing := tab.webView
	st.mu.Unlock()
	if existing != nil && !existing.IsDestroyed() {
		a.browserMarkLoading(st, tab)
		if err := existing.Page().LoadURL(target); err != nil {
			st.setStatus(i18n.T(a.settings.language, "页面加载失败：")+err.Error(), true)
		}
		return
	}
	wv, err := win.NewWebView(mygo.WebViewOptions{
		URL: target,
		Page: mygo.PageOptions{
			Untrusted:        true,
			PreloadScript:    browser.SnifferPreloadScript(),
			PreloadAllFrames: true,
			PictureInPicture: true,
			SwipeNavigation:  true,
		},
		BackgroundColor: "light-dark(#ffffff, #15171a)",
	})
	if err != nil {
		st.mu.Lock()
		tab.attachErr = err.Error()
		tab.loading = false
		st.mu.Unlock()
		st.setStatus(i18n.T(a.settings.language, "内置浏览器不可用：")+err.Error(), true)
		return
	}
	gen := browserAdoptWebView(st, tab, wv)
	st.setStatus("", false)
	a.bindBrowserWebView(st, tab, wv, gen)
}

// browserAdoptWebView records a freshly created view on the tab, applies the tab's persistent
// page state (its mute) to it, and starts a new view generation that invalidates every callback
// of the view it replaces. It returns the new generation.
func browserAdoptWebView(st *browserWindowState, tab *browserTab, wv *mygo.WebView) uint64 {
	st.mu.Lock()
	tab.webView = wv
	tab.viewGen++
	gen := tab.viewGen
	tab.loading = true
	tab.attachErr = ""
	tab.stopped = false
	tab.stopGen++
	muted := tab.muted
	st.mu.Unlock()
	if muted {
		browserSetViewMuted(wv, true)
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
	tab.loading = true
	tab.stopped = false
	tab.navGen++
	tab.stopGen++
	tab.attachErr = ""
	st.mu.Unlock()
	st.cancelBrowserDrainFor(tab)
}

// bindBrowserWebView wires page events back into the tab. Navigation and title updates come from
// the page; a render-process crash auto-reloads the page (APTV Ch. 9.4.3). Every handler captures
// the view, its generation and the navigation epoch when the event fires, so an event queued by
// a view Home destroyed, by a replacement view, or by the page as it was before Stop, a reload or
// a newer navigation is ignored instead of overwriting the current page.
func (a *app) bindBrowserWebView(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen uint64) {
	page := wv.Page()
	page.OnWillNavigate(func(e *mygo.NavigateEvent) {
		if e == nil {
			return
		}
		if shouldAllowBrowserNavigation(e.URL) {
			// The live page starts a navigation of its own (a link click): it ends a stop
			// and opens a new epoch, so the page it opens accepts only its own callbacks.
			st.beginBrowserUserNavigation(tab)
			return
		}
		// The page is untrusted: only plain web pages may take the main frame. Without this
		// handler MyGo blocks every cross-origin link, which breaks ordinary browsing; with it,
		// links to other sites work while script, local-file, data and app schemes stay out.
		e.PreventDefault()
		a.dispatchTo(winScopeBrowser, func() {
			if !st.viewCurrent(tab, wv, viewGen) {
				return
			}
			st.setStatus(i18n.T(a.settings.language, "已拦截不安全的页面跳转"), true)
		})
	})
	page.OnDidNavigate(func(rawURL string) {
		epoch := st.browserCallbackEpoch(tab)
		a.dispatchTo(winScopeBrowser, func() {
			if !a.applyBrowserNavigation(st, tab, wv, viewGen, epoch, rawURL) {
				return
			}
			st.setStatus("", false)
		})
	})
	page.OnDidFinishLoad(func() {
		epoch := st.browserCallbackEpoch(tab)
		a.dispatchTo(winScopeBrowser, func() {
			a.applyBrowserLoadFinished(st, tab, wv, viewGen, epoch)
		})
	})
	page.OnDidFailLoad(func(e *mygo.LoadError) {
		if e == nil {
			return
		}
		epoch := st.browserCallbackEpoch(tab)
		a.dispatchTo(winScopeBrowser, func() {
			if !a.applyBrowserLoadFinished(st, tab, wv, viewGen, epoch) {
				return
			}
			st.setStatus(i18n.T(a.settings.language, "页面加载失败：")+e.Description, true)
		})
	})
	page.OnPageTitleUpdated(func(e *mygo.TitleEvent) {
		if e == nil {
			return
		}
		title := browserOneLine(e.Title)
		epoch := st.browserCallbackEpoch(tab)
		a.dispatchTo(winScopeBrowser, func() {
			a.applyBrowserTitle(st, tab, wv, viewGen, epoch, title)
		})
	})
	page.OnRenderProcessGone(func(reason string) {
		a.dispatchTo(winScopeBrowser, func() {
			if !st.viewCurrent(tab, wv, viewGen) {
				return
			}
			st.setStatus(i18n.T(a.settings.language, "页面进程异常，正在重新加载"), true)
			st.mu.Lock()
			tab.loading = true
			tab.stopped = false
			tab.navGen++
			tab.stopGen++
			st.mu.Unlock()
			st.cancelBrowserDrainFor(tab)
			if wv.IsDestroyed() {
				return
			}
			wv.Page().Reload()
		})
	})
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
	crossSite := false
	if trimmed := strings.TrimSpace(rawURL); trimmed != "" {
		// A link (or a redirect) that crosses sites starts a new page: the streams the sniffer
		// collected on the old site cannot belong to the new one. A same-site navigation, such
		// as a sub-page inside the same site, keeps them.
		if prev := browserPageOrigin(tab.url); prev != "" && browserPageOrigin(trimmed) != prev {
			crossSite = true
		}
		tab.url = trimmed
		tab.addressInput = trimmed
	}
	tab.navGen++
	tab.loading = true
	tab.attachErr = ""
	st.mu.Unlock()
	if crossSite {
		browserClearCollectedStreams(tab)
	}
	st.cancelBrowserDrainFor(tab)
	return true
}

// applyBrowserLoadFinished clears the loading state of the page that finished (or failed) to
// load, when the tab still shows that page. A finish delivered after Stop, or queued before a
// newer navigation, is ignored so it cannot end the newer page's loading state.
func (a *app) applyBrowserLoadFinished(st *browserWindowState, tab *browserTab, wv *mygo.WebView, viewGen, stopGen uint64) bool {
	if tab == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.callbackCurrentLocked(tab, wv, viewGen, stopGen) || tab.stopped {
		return false
	}
	tab.loading = false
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
	wv := tab.webView
	tab.webView = nil
	tab.viewGen++
	tab.navGen++
	tab.stopGen++
	tab.stopped = false
	tab.url = ""
	tab.addressInput = ""
	tab.title = ""
	tab.loading = false
	tab.attachErr = ""
	st.mu.Unlock()
	browserClearCollectedStreams(tab)
	st.cancelBrowserDrainFor(tab)
	st.setStatus("", false)
	if wv != nil && !wv.IsDestroyed() {
		wv.Destroy()
	}
}

// browserGoBack and browserGoForward issue the active tab's history navigation.
func (a *app) browserGoBack(st *browserWindowState, tab *browserTab) {
	browserHistoryStep(st, tab, false)
}

func (a *app) browserGoForward(st *browserWindowState, tab *browserTab) {
	browserHistoryStep(st, tab, true)
}

// browserHistoryStep records one back/forward gesture as a user navigation and hands it to the
// tab's page. Recording it even without a live page (Home, a destroyed view, the headless build)
// is harmless: the new epoch only invalidates callbacks of a page that is already gone.
func browserHistoryStep(st *browserWindowState, tab *browserTab, forward bool) {
	if tab == nil {
		return
	}
	st.beginBrowserUserNavigation(tab)
	browserHistoryAction(tab.webView, forward)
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
	wv := tab.webView
	pageURL := strings.TrimSpace(tab.url)
	st.mu.Unlock()
	if loading {
		if wv != nil && !wv.IsDestroyed() {
			wv.Page().Stop()
		}
		a.browserStopLoading(st, tab)
		return
	}
	if wv != nil && !wv.IsDestroyed() {
		a.browserMarkLoading(st, tab)
		wv.Page().Reload()
		return
	}
	if pageURL != "" {
		a.browserLoadURL(st, tab, pageURL)
	}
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
	tab.stopped = true
	tab.navGen++
	tab.stopGen++
	st.mu.Unlock()
	st.cancelBrowserDrainFor(tab)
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

// Bookmarks.

// refreshBrowserBookmarks reloads the saved bookmarks into the window state.
func (a *app) refreshBrowserBookmarks(st *browserWindowState) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	st.mu.Lock()
	st.bookmarksLoaded = true
	st.mu.Unlock()
	if a.store == nil {
		st.mu.Lock()
		st.bookmarks = nil
		st.bookmarkErr = tr("本地存储不可用")
		st.mu.Unlock()
		return
	}
	list, err := a.store.ListBrowserBookmarks()
	st.mu.Lock()
	defer st.mu.Unlock()
	if err != nil {
		st.bookmarkErr = tr("读取书签失败：") + err.Error()
		return
	}
	if len(list) > store.MaxBrowserBookmarks {
		list = list[:store.MaxBrowserBookmarks]
	}
	st.bookmarks = list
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
	_, ok := a.browserBookmarkFor(st, rawURL)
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
	if _, ok := a.browserBookmarkFor(st, tab.url); ok {
		if err := a.store.RemoveBrowserBookmarkByURL(tab.url); err != nil {
			st.setStatus(tr("删除书签失败：")+err.Error(), true)
			return
		}
		a.refreshBrowserBookmarks(st)
		st.setStatus(tr("书签已删除"), false)
		return
	}
	if _, err := a.store.UpsertBrowserBookmark(model.BrowserBookmark{
		Title: strings.TrimSpace(tab.title),
		URL:   tab.url,
	}); err != nil {
		if errors.Is(err, store.ErrBookmarkLimitReached) {
			st.setStatus(i18n.T(a.settings.language, err.Error()), true)
		} else {
			st.setStatus(tr("保存书签失败：")+err.Error(), true)
		}
		return
	}
	a.refreshBrowserBookmarks(st)
	st.setStatus(tr("书签已保存"), false)
}

// browserRemoveBookmark deletes one saved bookmark.
func (a *app) browserRemoveBookmark(st *browserWindowState, bm model.BrowserBookmark) {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if a.store != nil {
		if err := a.store.RemoveBrowserBookmark(bm.RecordID); err != nil {
			st.setStatus(tr("删除书签失败：")+err.Error(), true)
			return
		}
	}
	a.refreshBrowserBookmarks(st)
	st.setStatus(tr("书签已删除"), false)
}

// Sniffed streams → player and configs.

// browserChannelFromStream builds a playable channel that keeps the page's Referer and UA, which
// most video CDNs require.
func (a *app) browserChannelFromStream(stream browser.SniffedStream) model.Channel {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	ch := model.Channel{
		model.KeyName:          browserStreamName(stream, tr),
		model.KeyURL:           stream.URL,
		model.KeyGroupTitle:    tr("嗅探浏览器"),
		model.KeyHTTPReferrer:  strings.TrimSpace(stream.Referer),
		model.KeyHTTPUserAgent: strings.TrimSpace(stream.UserAgent),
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
func (a *app) browserPlayStream(stream browser.SniffedStream) {
	ch := a.browserChannelFromStream(stream)
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
}

// browserWritableConfig returns a config the stream can be appended to: the active writable one,
// else the first writable one, else a new blank config created and persisted.
func (a *app) browserWritableConfig() (*model.Config, error) {
	if cfg := a.activeConfig(); cfg != nil && isConfigWritable(cfg) {
		return cfg, nil
	}
	for _, cfg := range a.configs {
		if cfg != nil && !cfg.Archive && isConfigWritable(cfg) {
			return cfg, nil
		}
	}
	now := time.Now()
	cfg := &model.Config{
		ID:        store.NewID("cfg"),
		Title:     i18n.T(a.settings.language, "嗅探浏览器"),
		Type:      model.ConfigTypeBlank,
		CreatedAt: now,
		UpdatedAt: now,
	}
	cfg.NormalizeDefaults()
	if a.store == nil {
		a.configs = append(a.configs, cfg)
		return cfg, nil
	}
	prep, err := store.PrepareConfigSaveNormalized(cfg)
	if err != nil {
		return nil, err
	}
	if err := a.store.SavePreparedConfig(prep); err != nil {
		return nil, err
	}
	saved, err := a.store.GetConfig(cfg.ID)
	if err != nil {
		return nil, err
	}
	saved.NormalizeDefaults()
	a.configs = append(a.configs, saved)
	a.bumpConfigRev(saved.ID)
	return saved, nil
}

// browserAddStreamToConfig saves one sniffed stream into a writable config as a channel.
func (a *app) browserAddStreamToConfig(stream browser.SniffedStream) error {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	if !m3u.IsSupportedStreamURL(stream.URL) {
		return errors.New(tr("该视频流地址无法作为频道播放"))
	}
	cfg, err := a.browserWritableConfig()
	if err != nil {
		return err
	}
	ch := a.browserChannelFromStream(stream)
	if err := a.commitConfigMutationCAS(cfg, func(cp *model.Config) error {
		return source.AddSingleChannel(cp, ch)
	}); err != nil {
		return err
	}
	a.setNotice(tr("已添加到配置「")+cfg.DisplayTitle()+"」", false)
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

// browserPageOrigin is the site of a page URL — scheme and host, lowercased — or "" when the
// URL is not an absolute web URL. The sniffer treats two pages with one origin as one site: a
// reload or a link inside the site keeps collected streams, a jump to another site drops them.
func browserPageOrigin(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// browserClearCollectedStreams drops a tab's sniffed streams without the manual Clear action's
// status message: it is page bookkeeping of a navigation, not a user action.
func browserClearCollectedStreams(tab *browserTab) {
	if tab == nil || tab.collector == nil {
		return
	}
	tab.collector.Clear()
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
func browserTabDisplayTitle(tab *browserTab, tr func(string) string) string {
	if tab == nil {
		return tr("主页")
	}
	if title := browserOneLine(tab.title); title != "" {
		return title
	}
	if strings.TrimSpace(tab.url) == "" {
		return tr("主页")
	}
	if host := browserHostOf(tab.url); host != "" {
		return host
	}
	return tr("主页")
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
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)

	st := a.browserState()
	tab := a.browserEnsureTab(st)
	if !st.bookmarksLoaded {
		a.refreshBrowserBookmarks(st)
	}
	a.bindBrowserWindowShortcuts(c, st)

	ui.Row(c.Key("browser-win-root")).Fill().Children(func() {
		ui.Column(c.Key("browser-win-main")).FillHeight().Grow(1).MinWidth(0).Children(func() {
			a.renderBrowserTabBar(c, st, tk, tr)
			a.renderBrowserToolbar(c, st, tab, tk, tr)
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
			a.renderBrowserStatusBar(c, st, tk)
		})
	})
	a.flushToasts(c)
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
// new/close tab, focus the address bar, reload, back and forward, and bookmarking the page.
func (a *app) bindBrowserWindowShortcuts(c *ui.Context, st *browserWindowState) {
	c.OnShortcut(ui.Cmd, ui.KeyT, func() {
		a.browserNewTab(st)
	})
	c.OnShortcut(ui.Cmd, ui.KeyW, func() {
		st.mu.Lock()
		id := st.activeTabID
		st.mu.Unlock()
		a.browserCloseTab(st, id)
	})
	c.OnShortcut(ui.Cmd, ui.KeyL, func() {
		// Cmd+L selects the address, as a browser does, so typing replaces it.
		st.addressHandle.SelectAll(c)
	})
	c.OnShortcut(ui.Cmd, ui.KeyR, func() {
		a.browserReload(st, st.activeTab())
	})
	c.OnShortcut(ui.Cmd, ui.KeyBracketLeft, func() {
		a.browserGoBack(st, st.activeTab())
	})
	c.OnShortcut(ui.Cmd, ui.KeyBracketRight, func() {
		a.browserGoForward(st, st.activeTab())
	})
	c.OnShortcut(ui.Cmd, ui.KeyD, func() {
		if tab := st.activeTab(); tab != nil && strings.TrimSpace(tab.url) != "" {
			a.browserToggleBookmark(st, tab)
		}
	})
	c.OnShortcut(0, ui.KeyEscape, func() {
		if st.showBookmarks || st.showSniffer {
			st.showBookmarks = false
			st.showSniffer = false
			return
		}
		a.closeBrowserWindow()
	})
}

// renderBrowserTabBar draws the tab strip with close buttons and the new-tab action.
func (a *app) renderBrowserTabBar(c *ui.Context, st *browserWindowState, tk *theme.Tokens, tr func(string) string) {
	st.mu.Lock()
	tabs := make([]*browserTab, len(st.tabs))
	copy(tabs, st.tabs)
	activeID := st.activeTabID
	st.mu.Unlock()
	canAdd := len(tabs) < browser.MaxTabs

	ui.Column(c).FillWidth().Shrink(0).Background(tk.BgLayout).Children(func() {
		ui.Row(c.Key("bw-tabbar")).FillWidth().Padding(6, 10).AlignItems(ui.Center).Gap(4).Children(func() {
			for _, tab := range tabs {
				tab := tab
				active := tab.id == activeID
				title := browserTabDisplayTitle(tab, tr)
				ui.Row(c.Key("bw-tabitem-" + tab.id)).AlignItems(ui.Center).Gap(1).
					Shrink(1).MinWidth(0).MaxWidth(206).Children(func() {
					btn := ui.ButtonBase(c.Key("bw-tab-"+tab.id)).Row().AlignItems(ui.Center).Gap(6).
						Padding(4, 9).Radius(tk.BorderRadius).Cursor(ui.CursorPointer).Label(title).
						Shrink(1).MinWidth(0).MaxWidth(176)
					switch {
					case active:
						btn.Background(tk.BgContainer)
					case btn.Hovered():
						btn.Background(tk.FillQuaternary)
					}
					btn.Children(func() {
						if tab.loading {
							feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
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
					if action.ActionIcon(c.Key("bw-tab-close-"+tab.id), lucide.X(), action.ActionIconProps{
						Variant:   action.ActionIconBorderless,
						BlockSize: 20,
						GlyphSize: 11,
						Title:     tr("关闭标签页"),
					}).Clicked() {
						a.browserCloseTab(st, tab.id)
					}
				})
			}
			newTab := action.ActionIcon(c.Key("bw-new-tab"), lucide.Plus(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 13,
				Title:     tr("新建标签页"),
			}).Disabled(!canAdd)
			if newTab.Clicked() {
				a.browserNewTab(st)
			}
		})
		layout.Divider(c, layout.DividerProps{})
	})
}

// renderBrowserToolbar draws navigation, the address bar and the panel toggles.
func (a *app) renderBrowserToolbar(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	if tab == nil {
		tab = a.browserEnsureTab(st)
	}
	backDisabled, forwardDisabled := true, true
	if wv := tab.webView; wv != nil && !wv.IsDestroyed() {
		page := wv.Page()
		backDisabled = !page.CanGoBack()
		forwardDisabled = !page.CanGoForward()
	}
	bookmarked := a.browserIsBookmarked(st, tab.url)
	muted := tab.muted
	st.mu.Lock()
	bookmarkCount := len(st.bookmarks)
	st.mu.Unlock()
	sniffCount := 0
	if tab.collector != nil {
		sniffCount = browserPlayableCount(tab.collector.List())
	}

	bookmarkTitle := tr("添加书签")
	if bookmarked {
		bookmarkTitle = tr("取消收藏")
	}
	muteTitle := tr("静音")
	if muted {
		muteTitle = tr("取消静音")
	}
	reloadTitle := tr("刷新页面")
	if tab.loading {
		reloadTitle = tr("停止加载")
	}
	muteIcon := lucide.Volume2()
	if muted {
		muteIcon = lucide.VolumeX()
	}

	ui.Column(c).FillWidth().Shrink(0).Children(func() {
		ui.Row(c.Key("bw-toolbar")).FillWidth().Padding(6, 12).AlignItems(ui.Center).Gap(4).Children(func() {
			if lobeActionIcon(c, lucide.ArrowLeft(), tr("后退"), false, backDisabled) {
				a.browserGoBack(st, tab)
			}
			if lobeActionIcon(c, lucide.ArrowRight(), tr("前进"), false, forwardDisabled) {
				a.browserGoForward(st, tab)
			}
			if lobeActionIcon(c, lucide.RotateCw(), reloadTitle, false, false) {
				a.browserReload(st, tab)
			}
			if lobeActionIcon(c, lucide.Home(), tr("主页"), tab.url == "", false) {
				a.browserNavigateHome(st, tab)
			}
			ui.Column(c).Grow(1).MinWidth(0).Padding(0, 4).Children(func() {
				in := field.Input(c.Key("bw-address"), &tab.addressInput, field.InputProps{
					Variant:     field.InputOutlined,
					Size:        theme.Middle,
					Placeholder: tr("输入网址或搜索内容"),
					Prefix:      lucide.Search(),
					Invalid:     false,
				}).Label(tr("地址栏")).FillWidth()
				in.Bind(&st.addressHandle)
				if in.Submitted() {
					a.browserSubmitAddress(st, tab)
				}
			})
			if lobeActionIcon(c, muteIcon, muteTitle, muted, false) {
				a.browserToggleMute(st, tab)
			}
			if lobeActionIcon(c, lucide.Star(), bookmarkTitle, bookmarked, strings.TrimSpace(tab.url) == "") {
				a.browserToggleBookmark(st, tab)
			}
			feedback.Badge(c, feedback.BadgeProps{Count: bookmarkCount, Small: true, OverflowCount: 99}, func() {
				if lobeActionIcon(c, lucide.Bookmark(), tr("书签"), st.showBookmarks, false) {
					st.showBookmarks = !st.showBookmarks
					if st.showBookmarks {
						st.showSniffer = false
					}
				}
			})
			feedback.Badge(c, feedback.BadgeProps{Count: sniffCount, Small: true, OverflowCount: 99}, func() {
				if lobeActionIcon(c, lucide.Radar(), tr("视频嗅探"), st.showSniffer, false) {
					st.showSniffer = !st.showSniffer
					if st.showSniffer {
						st.showBookmarks = false
					}
				}
			})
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
			tab.webView = nil
			tab.viewGen++
			tab.navGen++
		}
		st.mu.Unlock()
	}
	if strings.TrimSpace(tab.url) == "" {
		a.renderBrowserHome(c, st, tab, tk, tr)
		return
	}
	if tab.webView == nil && tab.attachErr == "" {
		if win := st.hostWindow(); win != nil {
			a.browserEnsureWebView(st, tab, tab.url)
		}
	}
	ui.Column(c.Key("bw-page")).Fill().FillWidth().Clip().Children(func() {
		if tab.webView != nil && !tab.webView.IsDestroyed() {
			ui.WebView(c, tab.webView).Fill()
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
	browserHomeHorizontalGutter float32 = 44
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

// renderBrowserHome draws the nine preset sites and the recent-bookmarks strip.
func (a *app) renderBrowserHome(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	st.mu.Lock()
	bookmarks := make([]model.BrowserBookmark, len(st.bookmarks))
	copy(bookmarks, st.bookmarks)
	bookmarkErr := st.bookmarkErr
	st.mu.Unlock()
	columns := browserHomeGridColumns(browserHomeContentWidth(c, st))

	layout.ScrollArea(c.Key("bw-home-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Padding(18, 22).Gap(16).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Box(c).Size(36, 36).Radius(10).Center().Shrink(0).Background(tk.PrimaryFill).Children(func() {
					ui.Icon(c, lucide.Globe()).FontSize(19).TextColor(tk.Primary)
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, tr("嗅探浏览器")).FontSize(17).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
					ui.Text(c, tr("打开视频网站播放，自动嗅探视频流，可直接交给 kankan 播放")).
						FontSize(12).TextColor(tk.TextDescription).SingleLine()
				})
				if action.Button(c.Key("bw-home-bookmarks"), tr("书签"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					st.showBookmarks = true
					st.showSniffer = false
				}
			})

			presets := browser.DefaultPresets()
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

			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("书签")).FontSize(13).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
				if action.Button(c.Key("bw-home-all-bookmarks"), tr("全部"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).Clicked() {
					st.showBookmarks = true
					st.showSniffer = false
				}
			})
			if bookmarkErr != "" {
				ui.Text(c, bookmarkErr).FontSize(11.5).TextColor(tk.Error).SingleLine()
			}
			if len(bookmarks) == 0 {
				ui.Text(c, tr("暂无书签")).FontSize(12).TextColor(tk.TextDescription)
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
						chip := ui.ButtonBase(c.Key("bw-recent-bm-"+bm.RecordID)).Row().Grow(1).MinWidth(0).
							AlignItems(ui.Center).Gap(6).Padding(7, 10).Radius(tk.BorderRadius).
							Background(tk.FillQuaternary).Cursor(ui.CursorPointer).Label(bm.Title)
						chip.Children(func() {
							ui.Icon(c, lucide.Bookmark()).FontSize(12).TextColor(tk.TextTertiary).Shrink(0)
							ui.Text(c, bm.Title).FontSize(12).TextColor(tk.Text).SingleLine().Shrink(1).MinWidth(0)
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
	}).Fill()
}

// renderBrowserPresetTile draws one shortcut card of the start page.
func (a *app) renderBrowserPresetTile(c *ui.Context, st *browserWindowState, tab *browserTab, preset browser.PresetSite, tk *theme.Tokens) {
	accent := browserPresetAccent(preset.ID)
	tile := ui.ButtonBase(c.Key("bw-preset-"+preset.ID)).Column().Grow(1).MinWidth(0).
		AlignItems(ui.Start).Justify(ui.Center).Padding(12, 14).MinHeight(78).
		Radius(tk.BorderRadiusLG).Border(1, tk.Border).Gap(6).
		Cursor(ui.CursorPointer).Label(preset.Name)
	switch {
	case tile.Pressed():
		tile.Background(tk.FillSecondary)
	case tile.Hovered():
		tile.Background(tk.FillQuaternary)
	default:
		tile.Background(tk.BgContainer)
	}
	tile.Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Box(c).Size(28, 28).Radius(8).Center().Shrink(0).Background(accent).Children(func() {
				ui.Icon(c, browserPresetIcon(preset.ID)).FontSize(15).TextColor(ui.Hex("#FFFFFF"))
			})
			ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
				ui.Text(c, preset.Name).FontSize(13.5).FontWeight(600).TextColor(tk.Text).SingleLine()
				ui.Text(c, browserHostOf(preset.URL)).FontSize(11).TextColor(tk.TextDescription).SingleLine()
			})
		})
	})
	if tile.Clicked() {
		a.browserLoadURL(st, tab, preset.URL)
	}
}

// renderBrowserPreviewCard is the clean fallback shown where no native web view is available
// (headless tests, or a platform without one).
func (a *app) renderBrowserPreviewCard(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	ui.Column(c.Key("bw-headless-card")).Fill().FillWidth().Center().Padding(28).Gap(10).Children(func() {
		ui.Box(c).Size(52, 52).Radius(14).Center().Background(tk.FillSecondary).Children(func() {
			ui.Icon(c, lucide.Globe()).FontSize(26).TextColor(tk.TextTertiary)
		})
		ui.Text(c, browserTabDisplayTitle(tab, tr)).FontSize(15).FontWeight(600).
			TextColor(tk.TextHeading).SingleLine().MaxWidth(480)
		ui.Text(c, tab.url).FontSize(11.5).TextColor(tk.TextDescription).SingleLine().MaxWidth(480)
		ui.Text(c, tr("当前环境未启用内置网页视图，嗅探到的视频流仍可用 kankan 播放")).
			FontSize(11.5).TextColor(tk.TextTertiary).SingleLine().MaxWidth(520)
		ui.Row(c).Gap(8).Children(func() {
			if action.Button(c.Key("bw-preview-retry"), tr("重试"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				a.browserLoadURL(st, tab, tab.url)
			}
			if action.Button(c.Key("bw-preview-external"), tr("在浏览器中打开"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				c.Services().OpenURL(tab.url)
			}
		})
	})
}

// renderBrowserBookmarksDrawer draws the right-hand saved-pages panel.
func (a *app) renderBrowserBookmarksDrawer(c *ui.Context, st *browserWindowState, tk *theme.Tokens, tr func(string) string) {
	st.mu.Lock()
	bookmarks := make([]model.BrowserBookmark, len(st.bookmarks))
	copy(bookmarks, st.bookmarks)
	bookmarkErr := st.bookmarkErr
	st.mu.Unlock()

	ui.Box(c).Width(1).AlignSelf(ui.Stretch).Shrink(0).Background(tk.Border)
	ui.Column(c.Key("bw-bookmarks-drawer")).FillHeight().Width(340).Shrink(0).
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
		ui.Text(c, i18n.Tf(a.settings.language, "已收藏 %d / 100", len(bookmarks))).
			FontSize(11).TextColor(tk.TextDescription).Padding(0, 14, 8, 14)
		layout.Divider(c, layout.DividerProps{})
		ui.Scroll(c.Key("bw-bookmarks-scroll")).Grow(1).Shrink(1).Children(func() {
			ui.Column(c).FillWidth().Padding(8, 10).Gap(2).Children(func() {
				if bookmarkErr != "" {
					ui.Text(c, bookmarkErr).FontSize(11.5).TextColor(tk.Error).SingleLine()
				}
				if len(bookmarks) == 0 {
					ui.Column(c).FillWidth().Padding(24, 8).Center().Children(func() {
						ui.Text(c, tr("暂无书签")).FontSize(12.5).TextColor(tk.TextDescription)
					})
					return
				}
				for _, bm := range bookmarks {
					a.renderBrowserBookmarkRow(c, st, bm, tk, tr)
				}
			})
		})
	})
}

// renderBrowserBookmarkRow draws one saved page with open and delete actions.
func (a *app) renderBrowserBookmarkRow(c *ui.Context, st *browserWindowState, bm model.BrowserBookmark, tk *theme.Tokens, tr func(string) string) {
	ui.Row(c.Key("bw-bm-row-" + bm.RecordID)).FillWidth().AlignItems(ui.Center).Gap(2).Children(func() {
		open := ui.ButtonBase(c.Key("bw-bm-"+bm.RecordID)).Row().Grow(1).MinWidth(0).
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

// renderBrowserSnifferDrawer draws the sniffed-streams panel with filters and actions.
func (a *app) renderBrowserSnifferDrawer(c *ui.Context, st *browserWindowState, tab *browserTab, tk *theme.Tokens, tr func(string) string) {
	var all []browser.SniffedStream
	if tab != nil && tab.collector != nil {
		all = tab.collector.List()
	}
	filtered := browserFilterStreams(all, st.snifferFilter)

	ui.Box(c).Width(1).AlignSelf(ui.Stretch).Shrink(0).Background(tk.Border)
	ui.Column(c.Key("bw-sniffer-drawer")).FillHeight().Width(366).Shrink(0).
		Background(tk.BgContainer).Children(func() {
		ui.Row(c).FillWidth().Padding(10, 14).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
			ui.Icon(c, lucide.Radar()).FontSize(15).TextColor(tk.TextSecondary).Shrink(0)
			ui.Text(c, tr("视频嗅探")).FontSize(14).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
			ui.Text(c, strconv.Itoa(len(filtered))).FontSize(11).TextColor(tk.TextDescription).Shrink(0)
			if action.ActionIcon(c.Key("bw-sniffer-close"), lucide.X(), action.ActionIconProps{
				Variant:   action.ActionIconBorderless,
				BlockSize: 24,
				GlyphSize: 13,
				Title:     tr("关闭"),
			}).Clicked() {
				st.showSniffer = false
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
		ui.Row(c).FillWidth().Padding(8, 12, 8, 12).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
			if action.Button(c.Key("bw-sniff-now"), tr("立即嗅探"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Clicked() {
				a.browserDrainSnifferNow(st)
			}
			if action.Button(c.Key("bw-sniff-clear"), tr("清空"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Clicked() {
				a.browserClearSniffer(st)
			}
			ui.Text(c, i18n.Tf(a.settings.language, "%d 个视频流", len(filtered))).
				FontSize(11).TextColor(tk.TextDescription).Grow(1).SingleLine()
		})
		layout.Divider(c, layout.DividerProps{})
		ui.Scroll(c.Key("bw-sniffer-scroll")).Grow(1).Shrink(1).Children(func() {
			ui.Column(c).FillWidth().Padding(8, 10).Gap(8).Children(func() {
				if len(filtered) == 0 {
					ui.Column(c).FillWidth().Padding(24, 8).Center().Gap(6).Children(func() {
						ui.Icon(c, lucide.Radar()).FontSize(22).TextColor(tk.TextQuaternary)
						ui.Text(c, tr("暂无嗅探结果")).FontSize(12.5).TextColor(tk.TextDescription)
					})
					return
				}
				for i, stream := range filtered {
					a.renderBrowserStreamCard(c, st, stream, i, tk, tr)
				}
			})
		})
	})
}

// renderBrowserStreamCard draws one sniffed stream with its direct actions.
func (a *app) renderBrowserStreamCard(c *ui.Context, st *browserWindowState, stream browser.SniffedStream, index int, tk *theme.Tokens, tr func(string) string) {
	kindLabel, kindColor := browserKindTag(stream.Kind, tr)
	format := strings.ToUpper(strings.TrimSpace(stream.Format))
	if format == "" {
		format = tr("未知")
	}
	channel := a.browserChannelFromStream(stream)
	favorited := a.isChannelFavorited(nil, channel)
	favoriteLabel := tr("收藏")
	if favorited {
		favoriteLabel = tr("取消收藏")
	}
	ui.Column(c.Key("bw-stream-"+strconv.Itoa(index))).FillWidth().Padding(9, 10).Gap(6).
		Background(tk.FillQuaternary).Radius(tk.BorderRadius).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
			lobeTag(c, format, browserFormatColor(stream.Format), display.TagFilled)
			lobeTag(c, kindLabel, kindColor, display.TagBorderless)
			ui.Text(c, stream.DetectedAt.Format("15:04:05")).FontSize(10).TextColor(tk.TextTertiary).
				Grow(1).SingleLine()
		})
		ui.Text(c, stream.URL).FontSize(11).TextColor(tk.TextDescription).SingleLine().MinWidth(0).Shrink(1)
		// Wrap keeps the actions of a narrow drawer readable: non-CJK labels run past a 366-DIP
		// panel when they share one line, so the row flows onto a second line instead of clipping.
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
			if action.Button(c.Key("bw-stream-play-"+strconv.Itoa(index)), tr("用 kankan 播放"), action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Clicked() {
				a.browserPlayStream(stream)
			}
			if action.Button(c.Key("bw-stream-add-"+strconv.Itoa(index)), tr("添加到配置"), action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				if err := a.browserAddStreamToConfig(stream); err != nil {
					a.setNotice(err.Error(), true)
				}
			}
			if action.Button(c.Key("bw-stream-fav-"+strconv.Itoa(index)), favoriteLabel, action.ButtonProps{
				Variant: action.Default,
				Size:    theme.Small,
			}).Clicked() {
				if err := a.toggleFavoriteFromConfig(nil, channel); err != nil {
					a.setNotice(err.Error(), true)
				}
			}
			if action.ActionIcon(c.Key("bw-stream-copy-"+strconv.Itoa(index)), lucide.Copy(), action.ActionIconProps{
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

// renderBrowserStatusBar shows the last status message and the tab budget.
func (a *app) renderBrowserStatusBar(c *ui.Context, st *browserWindowState, tk *theme.Tokens) {
	msg, isErr := st.status()
	st.mu.Lock()
	tabs := len(st.tabs)
	st.mu.Unlock()

	ui.Column(c).FillWidth().Shrink(0).Children(func() {
		layout.Divider(c, layout.DividerProps{})
		ui.Row(c).FillWidth().Padding(4, 12).AlignItems(ui.Center).Gap(8).Children(func() {
			color := tk.TextDescription
			if isErr {
				color = tk.Error
			}
			ui.Text(c, msg).FontSize(11).TextColor(color).SingleLine().Grow(1).MinWidth(0)
			ui.Text(c, fmt.Sprintf("%d / %d", tabs, browser.MaxTabs)).FontSize(11).
				TextColor(tk.TextTertiary).Shrink(0)
		})
	})
}
