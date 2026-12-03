package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"

	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

// w5l12Headless replaces every hook that would touch a real WebView, so the tests can drive the
// browser window's bookkeeping with a zero-value mygo.WebView and no running app.
func w5l12Headless(t *testing.T) {
	t.Helper()
	oldAlive, oldNav, oldLoad := browserWebViewAlive, browserNavStateOf, browserLoadPageURL
	oldStopFind, oldFind, oldFindCtx := browserStopFindInPage, browserFindInPage, browserFindPageContext
	oldMuted, oldFocus := browserSetViewMuted, browserFocusView
	oldTimeout, oldCookies := browserFindEvalTimeout, browserListSessionCookies
	browserWebViewAlive = func(wv *mygo.WebView) bool { return wv != nil }
	browserNavStateOf = func(*mygo.WebView) (bool, bool) { return false, false }
	browserLoadPageURL = func(*mygo.WebView, string) error { return nil }
	browserStopFindInPage = func(*mygo.WebView) {}
	browserFindInPage = func(*mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		return mygo.FindResult{}, nil
	}
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		return mygo.FindResult{}, nil
	}
	browserSetViewMuted = func(*mygo.WebView, bool) {}
	browserFocusView = func(*mygo.WebView) {}
	browserListSessionCookies = func(mygo.CookieFilter) ([]mygo.Cookie, error) { return nil, nil }
	t.Cleanup(func() {
		browserWebViewAlive, browserNavStateOf, browserLoadPageURL = oldAlive, oldNav, oldLoad
		browserStopFindInPage, browserFindInPage, browserFindPageContext = oldStopFind, oldFind, oldFindCtx
		browserSetViewMuted, browserFocusView = oldMuted, oldFocus
		browserFindEvalTimeout, browserListSessionCookies = oldTimeout, oldCookies
	})
}

// w5l12LiveTab builds a tab whose page is already committed in a live view.
func w5l12LiveTab(rawURL string, viewGen, stopGen uint64) (*browserTab, *mygo.WebView) {
	tab := newBrowserTab()
	wv := &mygo.WebView{}
	tab.url = rawURL
	tab.committedURL = rawURL
	tab.addressInput = rawURL
	tab.webView = wv
	tab.viewGen = viewGen
	tab.stopGen = stopGen
	tab.snifferPage = browser.SnifferPage{Href: rawURL}
	return tab, wv
}

// Finding 1: a window.open() a script started on its own is a popup and may never take a tab.
func TestWave5Lane12WindowOpenPolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  mygo.WindowOpenRequest
		want string
	}{
		{name: "script initiated", req: mygo.WindowOpenRequest{URL: "https://ads.example.test/x"}},
		{name: "user gesture", req: mygo.WindowOpenRequest{URL: " https://example.test/watch ", UserInitiated: true}, want: "https://example.test/watch"},
		{name: "user about blank", req: mygo.WindowOpenRequest{URL: "about:blank", UserInitiated: true}},
		{name: "user javascript", req: mygo.WindowOpenRequest{URL: "javascript:alert(1)", UserInitiated: true}},
		{name: "user data", req: mygo.WindowOpenRequest{URL: "data:text/html,hi", UserInitiated: true}},
		{name: "user file", req: mygo.WindowOpenRequest{URL: "file:///etc/passwd", UserInitiated: true}},
		{name: "empty", req: mygo.WindowOpenRequest{UserInitiated: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := browserWindowOpenTarget(tc.req); got != tc.want {
				t.Fatalf("browserWindowOpenTarget(%+v) = %q, want %q", tc.req, got, tc.want)
			}
		})
	}
}

// Finding 1: an open queued from a tab the user has left must not open or (at the limit) reuse
// the tab they are reading now.
func TestWave5Lane12QueuedOpenRequiresActiveTab(t *testing.T) {
	a := &app{settings: defaultUISettings()}
	first, second := newBrowserTab(), newBrowserTab()
	first.url = "https://first.example.test/"
	second.url = "https://second.example.test/"
	st := &browserWindowState{tabs: []*browserTab{first, second}, activeTabID: second.id}

	a.browserOpenLinkInTab(st, first, "https://link.example.test/story")
	if len(st.tabs) != 2 {
		t.Fatalf("stale tab open changed the tab count to %d", len(st.tabs))
	}
	if first.url != "https://first.example.test/" || second.url != "https://second.example.test/" {
		t.Fatalf("stale tab open navigated a tab: first=%q second=%q", first.url, second.url)
	}
	if st.activeTabID != second.id {
		t.Fatalf("stale tab open stole focus: active=%q", st.activeTabID)
	}

	// At the limit, the open reuses the active tab, never a stale one.
	tabs := make([]*browserTab, 0, browser.MaxTabs)
	for i := 0; i < browser.MaxTabs; i++ {
		tab := newBrowserTab()
		tab.url = fmt.Sprintf("https://tab-%d.example.test/", i)
		tabs = append(tabs, tab)
	}
	active := tabs[len(tabs)-1]
	full := &browserWindowState{tabs: tabs, activeTabID: active.id}
	a.browserOpenLinkInTab(full, active, "https://link.example.test/story")
	if len(full.tabs) != browser.MaxTabs {
		t.Fatalf("at-limit open changed the tab count to %d", len(full.tabs))
	}
	if active.url != "https://link.example.test/story" {
		t.Fatalf("at-limit open did not reuse the active tab: url=%q", active.url)
	}
}

// Finding 2: a settled page that moves itself (SPA route) or whose same-document history changes
// must keep the address in sync, while a cross-document load in flight still owns the address.
func TestWave5Lane12SettledPageTracksRoutesAndHistory(t *testing.T) {
	w5l12Headless(t)
	const home = "https://app.example.test/home"
	tab, wv := w5l12LiveTab(home, 3, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	a := &app{settings: defaultUISettings()}
	navCalls := 0
	browserNavStateOf = func(*mygo.WebView) (bool, bool) { navCalls++; return true, true }

	const route = "https://app.example.test/player?id=7"
	a.browserSyncObservedURL(st, tab, wv, 3, route)
	if tab.url != route || tab.committedURL != route || tab.addressInput != route {
		t.Fatalf("route change not applied: url=%q committed=%q input=%q", tab.url, tab.committedURL, tab.addressInput)
	}
	if navCalls != 1 || !tab.canGoBack || !tab.canGoForward {
		t.Fatalf("route change did not refresh history: calls=%d back=%v forward=%v", navCalls, tab.canGoBack, tab.canGoForward)
	}

	// Same-document Back/Forward on the now-settled page reports another URL for the same document.
	const back = home + "#top"
	a.browserSyncObservedURL(st, tab, wv, 3, back)
	if tab.url != back || tab.committedURL != back {
		t.Fatalf("same-document history not applied: url=%q committed=%q", tab.url, tab.committedURL)
	}
	if navCalls != 2 {
		t.Fatalf("same-document history did not refresh history buttons: calls=%d", navCalls)
	}

	// The outgoing document of a cross-document load may not overwrite the requested address.
	outgoing, outgoingWV := w5l12LiveTab("https://app.example.test/old", 1, 1)
	outgoing.url = "https://app.example.test/new"
	outgoing.loading = true
	outgoing.snifferReloading = true
	outSt := &browserWindowState{tabs: []*browserTab{outgoing}, activeTabID: outgoing.id}
	a.browserSyncObservedURL(outSt, outgoing, outgoingWV, 1, "https://app.example.test/old#frag")
	if outgoing.url != "https://app.example.test/new" {
		t.Fatalf("outgoing document overwrote the pending address: %q", outgoing.url)
	}
}

// Finding 3: a same-document fragment navigation emits no commit/finish callback, so it must not
// leave the tab loading forever and must refresh Back/Forward on its own.
func TestWave5Lane12FragmentNavigationDoesNotStickLoading(t *testing.T) {
	w5l12Headless(t)
	const page = "https://video.example.test/watch"
	tab, _ := w5l12LiveTab(page, 2, 1)
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		hostWin: &mygo.Window{}, findStopQueued: true,
	}
	a := &app{settings: defaultUISettings()}
	var loads []string
	browserLoadPageURL = func(_ *mygo.WebView, target string) error {
		loads = append(loads, target)
		return nil
	}
	browserNavStateOf = func(*mygo.WebView) (bool, bool) { return true, false }

	const withFragment = page + "#comments"
	a.browserLoadURL(st, tab, withFragment)
	if len(loads) != 1 || loads[0] != withFragment {
		t.Fatalf("loads=%v, want one load of %q", loads, withFragment)
	}
	if tab.loading {
		t.Fatal("fragment navigation left the loading state set")
	}
	if tab.committedURL != withFragment {
		t.Fatalf("fragment navigation committed %q, want %q", tab.committedURL, withFragment)
	}
	if !tab.canGoBack {
		t.Fatal("fragment navigation did not refresh Back/Forward")
	}

	// A cross-document navigation on the live view still waits for its commit callback.
	a.browserLoadURL(st, tab, "https://video.example.test/other")
	if !tab.loading {
		t.Fatal("cross-document navigation did not mark the tab loading")
	}
	if tab.committedURL != withFragment {
		t.Fatalf("cross-document navigation committed early: %q", tab.committedURL)
	}
}

// Finding 4: the page is muted only while the handoff plays. A synchronous built-in failure puts
// the tab's previous audio state back; a started load keeps the mute.
func TestWave5Lane12HandoffMuteState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		open      func(a *app)
		wantMuted bool
		wantCalls []bool
	}{
		{
			name: "built-in startup fails",
			open: func(a *app) {
				a.player.loadReqID++
				a.player.loadErr = "流地址不可用"
			},
			wantMuted: false,
			wantCalls: []bool{true, false},
		},
		{
			name:      "built-in load starts",
			open:      func(a *app) { a.player.loadReqID++ },
			wantMuted: true,
			wantCalls: []bool{true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w5l12Headless(t)
			a := &app{settings: defaultUISettings()}
			tab := newBrowserTab()
			tab.webView = &mygo.WebView{}
			st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
			browserStates.Store(a, st)
			t.Cleanup(func() { browserStates.Delete(a) })
			var muted []bool
			browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
			a.openPlayerFn = func() { tc.open(a) }

			a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
			if tab.muted != tc.wantMuted {
				t.Fatalf("tab muted=%v, want %v", tab.muted, tc.wantMuted)
			}
			if !slices.Equal(muted, tc.wantCalls) {
				t.Fatalf("mute calls=%v, want %v", muted, tc.wantCalls)
			}
		})
	}

	// An unchanged load ID means the built-in player never received the handoff (an external
	// launch is asynchronous), so a stale loadErr may not be mistaken for this handoff failing.
	a := &app{}
	a.player.loadReqID, a.player.loadErr = 5, "old failure"
	if a.browserBuiltinHandoffFailed(5) {
		t.Fatal("a handoff that never reached the built-in player was reported failed")
	}
	a.player.loadReqID = 6
	if !a.browserBuiltinHandoffFailed(5) {
		t.Fatal("a built-in failure was not detected")
	}
	a.player.loadErr = ""
	if a.browserBuiltinHandoffFailed(5) {
		t.Fatal("a successful load was reported failed")
	}
}

// Finding of review #1: a browser session cookie keeps its full scope. A
// /video/-scoped cookie never reaches an /audio/ request, a Secure cookie never
// leaves https, a host-only cookie never reaches another host, and a redirect
// hop cannot replay the previous request's handoff cookies onto a new path.
func TestWave5Lane12HandoffCookiesAreDestinationScoped(t *testing.T) {
	const host = "cdn.example.test"
	jar := newBrowserPlaybackCookieJar([]mygo.Cookie{
		{Name: "video", Value: "v", Domain: host, Path: "/video/", HTTPOnly: true},
		{Name: "audio", Value: "a", Domain: "." + host, Path: "/audio/"},
		{Name: "secure", Value: "s", Domain: host, Path: "/video/", Secure: true},
		{Name: "hostonly", Value: "h", Domain: host, Path: "/"},
	})
	header := func(rawURL, existing string) string {
		t.Helper()
		req, err := http.NewRequest("GET", rawURL, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", rawURL, err)
		}
		if existing != "" {
			req.Header.Set("Cookie", existing)
		}
		applyBrowserHandoffCookieHeader(req, jar)
		return req.Header.Get("Cookie")
	}

	if got := header("https://"+host+"/video/master.m3u8", ""); got != "video=v; secure=s; hostonly=h" {
		t.Fatalf("video request cookies = %q", got)
	}
	// The fusion audio companion is a different path: only its own cookie, and
	// the domain cookie from the parent host.
	if got := header("https://"+host+"/audio/companion.m4s", ""); got != "audio=a; hostonly=h" {
		t.Fatalf("audio request cookies = %q", got)
	}
	if got := header("https://cdn.other.test/video/master.m3u8", ""); got != "" {
		t.Fatalf("another host received cookies: %q", got)
	}
	if got := header("http://"+host+"/video/master.m3u8", ""); strings.Contains(got, "secure=") {
		t.Fatalf("Secure cookie left https: %q", got)
	}

	// A same-host redirect copies the previous Cookie header; the handoff's own
	// pair must be re-scoped for the hop's URL instead of following it.
	if got := header("https://"+host+"/audio/companion.m4s", "video=v; hostonly=h"); got != "audio=a; hostonly=h" {
		t.Fatalf("redirect hop cookies = %q, want only the audio scope", got)
	}
	// A non-handoff cookie configured on the channel survives the rewrite.
	if got := header("https://"+host+"/audio/companion.m4s", "custom=1"); got != "custom=1; audio=a; hostonly=h" {
		t.Fatalf("configured cookie was dropped: %q", got)
	}
}

// A playback relaying a live browser session must send each cookie only to the
// URLs the browser would, including the fusion video/audio legs and redirects,
// and must keep the playback's own Set-Cookie answers out of the browser.
func TestWave5Lane12HandoffCookieTransportScopesRedirects(t *testing.T) {
	type seen struct {
		path   string
		cookie string
	}
	var mu sync.Mutex
	var requests []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, seen{path: r.URL.Path, cookie: r.Header.Get("Cookie")})
		mu.Unlock()
		if r.URL.Path == "/video/master.m3u8" {
			http.SetCookie(w, &http.Cookie{Name: "segment", Value: "1", Path: "/video/"})
			http.Redirect(w, r, "/audio/companion.m4s", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	jar := newBrowserPlaybackCookieJar([]mygo.Cookie{
		{Name: "video", Value: "v", Domain: u.Hostname(), Path: "/video/", HTTPOnly: true},
		{Name: "audio", Value: "a", Domain: u.Hostname(), Path: "/audio/"},
	})
	client := &http.Client{Transport: &browserHandoffCookieTransport{jar: jar}}

	get := func(path string) string {
		t.Helper()
		req, err := http.NewRequest("GET", srv.URL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", path, err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		return resp.Request.URL.Path
	}

	if got := get("/video/master.m3u8"); got != "/audio/companion.m4s" {
		t.Fatalf("redirect not followed: %q", got)
	}
	if got := get("/video/segment.ts"); got != "/video/segment.ts" {
		t.Fatalf("segment URL = %q", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("requests = %+v, want 3", requests)
	}
	if requests[0].path != "/video/master.m3u8" || requests[0].cookie != "video=v" {
		t.Fatalf("video request = %+v", requests[0])
	}
	// The redirected leg gets its own path's cookie, not the video one the
	// initial request carried.
	if requests[1].path != "/audio/companion.m4s" || requests[1].cookie != "audio=a" {
		t.Fatalf("redirected audio request = %+v, want only audio=a", requests[1])
	}
	// The playback's own Set-Cookie was scoped to /video/ by the transport.
	if requests[2].path != "/video/segment.ts" ||
		!strings.Contains(requests[2].cookie, "video=v") ||
		!strings.Contains(requests[2].cookie, "segment=1") ||
		strings.Contains(requests[2].cookie, "audio=a") {
		t.Fatalf("segment request = %+v", requests[2])
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return u
}

// Finding 1: browser session cookies, HttpOnly included, are playback-only
// state. They must never reach the channel that playback history and the
// backup export persist.
func TestWave5Lane12SessionCookiesStayOutOfPersistedPlayback(t *testing.T) {
	w5l12Headless(t)
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const streamURL = "https://cdn.example.test/film.m3u8"
	browserListSessionCookies = func(filter mygo.CookieFilter) ([]mygo.Cookie, error) {
		if filter.URL != streamURL {
			t.Errorf("cookie lookup URL = %q, want %q", filter.URL, streamURL)
		}
		return []mygo.Cookie{{
			Name: "w5sid", Value: "w5cookieSecret", Domain: "cdn.example.test", Path: "/",
			HTTPOnly: true, Secure: true,
		}}, nil
	}
	a := &app{settings: defaultUISettings(), store: db}
	var opened model.Channel
	a.openPlayerFn = func() {
		a.player.loadReqID++
		opened = a.player.channel.Clone()
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })

	a.browserPlayStream(browser.SniffedStream{URL: streamURL})
	if opened == nil {
		t.Fatal("the built-in player never received the handoff")
	}
	for _, ch := range []model.Channel{a.player.channel, opened} {
		for key, value := range ch {
			if strings.Contains(value, "w5sid") || strings.Contains(value, "w5cookieSecret") || strings.Contains(strings.ToLower(value), "cookie:") {
				t.Fatalf("channel field %q persisted a browser session cookie: %q", key, value)
			}
		}
	}
	recent, err := db.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatalf("ListRecentlyPlayed: %v", err)
	}
	if len(recent) != 1 {
		t.Fatalf("recently played rows = %d, want 1", len(recent))
	}
	for key, value := range recent[0].Channel {
		if strings.Contains(value, "w5sid") || strings.Contains(value, "w5cookieSecret") {
			t.Fatalf("playback history persisted a browser session cookie in %q: %q", key, value)
		}
	}
	backup, err := db.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	if strings.Contains(string(backup), "w5cookieSecret") || strings.Contains(string(backup), "w5sid") {
		t.Fatal("the backup export contains a browser session cookie")
	}

	// The cookie still travels with the playback itself, as ephemeral state.
	jar := a.browserHandoffCookieJarFor(a.player.channel)
	if jar == nil {
		t.Fatal("the handoff lost its ephemeral cookie jar")
	}
	cookies := jar.Cookies(mustURL(t, streamURL))
	if len(cookies) != 1 || cookies[0].Name != "w5sid" || cookies[0].Value != "w5cookieSecret" || !cookies[0].HttpOnly {
		t.Fatalf("ephemeral jar = %+v", cookies)
	}
	// Switching to another channel drops it; closing the player drops it too.
	a.retainBrowserHandoffCookies(model.Channel{model.KeyURL: "https://other.example.test/live.m3u8"})
	if a.browserHandoffCookieJarFor(a.player.channel) != nil {
		t.Fatal("a channel switch kept another playback's cookies")
	}
	a.setBrowserHandoffCookies(a.player.channel, jar)
	a.closePlayerSession()
	if a.browserHandoffCookieJarFor(a.player.channel) != nil {
		t.Fatal("closing the player kept its browser cookies")
	}
}

// Finding 9: cookie attachment follows the routing that actually runs. A
// headerless stream the built-in player takes still gets the page's session
// cookies; a stream routed to an external player reads no cookie at all.
func TestWave5Lane12HandoffStreamCarriesCookiesOnlyForBuiltin(t *testing.T) {
	w5l12Headless(t)
	lookups := 0
	browserListSessionCookies = func(mygo.CookieFilter) ([]mygo.Cookie, error) {
		lookups++
		return []mygo.Cookie{{Name: "sid", Value: "abc", Domain: "cdn.example.test", Path: "/"}}, nil
	}
	const page = "https://page.example.test/show"

	// Default settings route the headerless stream to the built-in player.
	builtin := &app{settings: defaultUISettings()}
	builtin.openPlayerFn = func() { builtin.player.loadReqID++ }
	streams := browser.ParseSniffedJSON(`[{"url":"https://cdn.example.test/film.m3u8","refPolicy":"no-referrer"}]`, page, "Film", "")
	if len(streams) != 1 {
		t.Fatalf("streams=%d", len(streams))
	}
	builtin.browserPlayStream(streams[0])
	ch := builtin.player.channel
	if ch[model.KeyForceBuiltinPlayer] != "" {
		t.Fatal("a headerless handoff gained a forced built-in marker")
	}
	if ch[model.KeyHTTPHeader] != "" {
		t.Fatalf("headerless handoff gained a header: %q", ch[model.KeyHTTPHeader])
	}
	if lookups != 1 {
		t.Fatalf("built-in headerless handoff cookie lookups = %d, want 1", lookups)
	}
	if builtin.browserHandoffCookieJarFor(ch) == nil {
		t.Fatal("the built-in headerless handoff lost its session cookies")
	}

	// IINA is selected and can take the headerless URL: no cookie is read and
	// none can leak into the external launch, while the live source tab is muted.
	lookups = 0
	external := &app{settings: defaultUISettings()}
	external.settings.defaultPlayer = "IINA"
	external.dispatchFn = func(fn func()) { fn() }
	external.testLaunchExternalPlayer = func(player.ExternalPlayerKind, string) error { return nil }
	extTab := newBrowserTab()
	extTab.webView = &mygo.WebView{}
	extTab.viewGen = 1
	extSt := &browserWindowState{tabs: []*browserTab{extTab}, activeTabID: extTab.id}
	browserStates.Store(external, extSt)
	t.Cleanup(func() { browserStates.Delete(external) })
	streams = browser.ParseSniffedJSON(`[{"url":"https://cdn.example.test/film.m3u8","refPolicy":"no-referrer"}]`, page, "Film", "")
	if len(streams) != 1 {
		t.Fatalf("streams=%d", len(streams))
	}
	external.browserPlayStream(streams[0])
	if lookups != 0 {
		t.Fatalf("external handoff read %d cookie lookups", lookups)
	}
	if !extTab.muted {
		t.Fatal("external handoff did not mute the active source tab")
	}
	if external.browserHandoffCookieJarFor(external.player.channel) != nil {
		t.Fatal("an external launch kept browser session cookies")
	}
	if got := external.player.channel[model.KeyHTTPHeader]; got != "" {
		t.Fatalf("external handoff gained headers: %q", got)
	}
}

// Audit AQ P2-2: the handoff's built-in/external decision mirrors the routing
// gate in openPlayerChannelWithProvenance. A valid global proxy blocks the
// external launch and falls back to the built-in player, so the handoff must
// stay in the built-in branch and keep its session cookies.
func TestWave5Lane12HandoffBuiltinSelectedMirrorsProxyFallback(t *testing.T) {
	a := &app{settings: defaultUISettings()}
	a.settings.defaultPlayer = "IINA"
	a.dispatchFn = func(fn func()) { fn() }
	ch := model.Channel{model.KeyName: "Film", model.KeyURL: "https://cdn.example.test/film.m3u8"}

	if a.browserHandoffBuiltinSelected(ch) {
		t.Fatal("IINA with no proxy must route a headerless stream to the external player")
	}

	// A valid global custom proxy keeps the channel on the built-in player, which
	// can enforce the proxy policy; the handoff must follow that route.
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "127.0.0.1:3128"
	if !a.browserHandoffBuiltinSelected(ch) {
		t.Fatal("a valid global proxy routes to the built-in player, but the handoff left the built-in branch")
	}
}

// Finding 5: a search is evaluated under the find deadline, not an unbounded
// page call, so a stalled page returns at the timeout and later searches still
// run. A late worker's result never replaces a superseded query's result.
func TestWave5Lane12FindEvaluationIsBounded(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 80 * time.Millisecond
	entered := make(chan time.Duration, 1)
	browserFindPageContext = func(ctx context.Context, _ *mygo.WebView, _ string, _ mygo.FindOptions) (mygo.FindResult, error) {
		if deadline, ok := ctx.Deadline(); ok {
			entered <- time.Until(deadline)
		} else {
			entered <- 0
		}
		<-ctx.Done()
		return mygo.FindResult{}, ctx.Err()
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
	}
	a := &app{settings: defaultUISettings()}
	a.dispatchScopedFn = func(_ windowScope, fn func()) { fn() }

	start := time.Now()
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	select {
	case remaining := <-entered:
		if remaining <= 0 {
			t.Fatal("the page evaluation received no deadline")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the find evaluation never reached the page")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		searched := st.findSearched
		st.mu.Unlock()
		if searched {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the timed-out search never published its outcome")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stalled find waited %v", elapsed)
	}

	// The failed evaluation released the find mutex: a later query still runs.
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		return mygo.FindResult{Matches: 4}, nil
	}
	st.mu.Lock()
	st.findQuery = "again"
	st.mu.Unlock()
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	deadline = time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		matches := st.findMatches
		st.mu.Unlock()
		if matches == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the search after a timed-out one never applied")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Highlight cleanup is bounded the same way.
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	browserStopFindInPage = func(*mygo.WebView) { close(stopEntered); <-stopRelease }
	done := make(chan struct{})
	go func() {
		browserStopFindBounded(&mygo.WebView{})
		close(done)
	}()
	<-stopEntered
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bounded find stop never returned")
	}
	close(stopRelease)
}

func TestWave5Lane12StalledFindDoesNotBlockTheNextQuery(t *testing.T) {
	w5l12Headless(t)
	// Long enough that only the next query's cancel, not the deadline, can end
	// the stalled evaluation.
	browserFindEvalTimeout = 2 * time.Second
	entered := make(chan int, 2)
	var calls atomic.Int32
	browserFindPageContext = func(ctx context.Context, _ *mygo.WebView, _ string, _ mygo.FindOptions) (mygo.FindResult, error) {
		n := int(calls.Add(1))
		entered <- n
		if n == 1 {
			<-ctx.Done() // the first search's page never answers on its own
			return mygo.FindResult{Matches: 1}, ctx.Err()
		}
		return mygo.FindResult{Matches: n}, nil
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "first",
	}
	a := &app{settings: defaultUISettings()}
	a.dispatchScopedFn = func(_ windowScope, fn func()) { fn() }

	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	if got := <-entered; got != 1 {
		t.Fatalf("first search call = %d", got)
	}
	// The user types on: the obsolete search is cancelled even while its page is stalled.
	st.mu.Lock()
	st.findQuery = "second"
	st.mu.Unlock()
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	if got := <-entered; got != 2 {
		t.Fatalf("second search did not run behind the stalled one (call %d)", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		matches, searched := st.findMatches, st.findSearched
		st.mu.Unlock()
		if searched && matches == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("new search result = matches %d searched %v, want 2/true", matches, searched)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Finding 6: another view's pending highlight cleanup runs off the active
// search's critical path, so it can never consume that search's deadline.
func TestWave5Lane12UnrelatedFindCleanupDoesNotConsumeTheSearchDeadline(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 500 * time.Millisecond
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	browserStopFindInPage = func(*mygo.WebView) {
		select {
		case <-stopEntered:
		default:
			close(stopEntered)
		}
		<-stopRelease
	}
	remaining := make(chan time.Duration, 1)
	browserFindPageContext = func(ctx context.Context, _ *mygo.WebView, _ string, _ mygo.FindOptions) (mygo.FindResult, error) {
		if deadline, ok := ctx.Deadline(); ok {
			remaining <- time.Until(deadline)
		} else {
			remaining <- 0
		}
		return mygo.FindResult{Matches: 2}, nil
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	other := &mygo.WebView{}
	otherTab := newBrowserTab()
	otherTab.webView = other
	otherTab.url = "https://other.example.test/page"
	otherTab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab, otherTab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
		findViewEpoch: map[*mygo.WebView]uint64{other: 5},
		findViewSeq:   5,
		findStops:     map[*mygo.WebView]uint64{other: 5},
	}
	a := &app{settings: defaultUISettings()}
	a.dispatchScopedFn = func(_ windowScope, fn func()) { fn() }

	start := time.Now()
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	select {
	case left := <-remaining:
		if left < browserFindEvalTimeout/2 {
			t.Fatalf("the search only had %v of its %v deadline left", left, browserFindEvalTimeout)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the active search never ran while another view's cleanup was blocked")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		matches, searched := st.findMatches, st.findSearched
		st.mu.Unlock()
		if searched && matches == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("active search result = matches %d searched %v", matches, searched)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if elapsed := time.Since(start); elapsed > browserFindEvalTimeout {
		t.Fatalf("the blocked cleanup delayed the search by %v", elapsed)
	}
	select {
	case <-stopEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the other view's cleanup never started")
	}
	close(stopRelease)
}

func TestWave5Lane12NextFindCancelsTheSearchInFlight(t *testing.T) {
	st := &browserWindowState{}
	cancelled := false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st.findCancel = func() {
		cancelled = true
		cancel()
	}
	st.mu.Lock()
	seq := st.nextBrowserFindLocked()
	st.mu.Unlock()
	if !cancelled {
		t.Fatal("next search did not cancel the search in flight")
	}
	if st.findCancel != nil {
		t.Fatal("the cancelled search's context is still stored")
	}
	if seq != 1 {
		t.Fatalf("sequence = %d, want 1", seq)
	}
	if ctx.Err() == nil {
		t.Fatal("the cancelled search's context is still live")
	}
}

// Finding 3: the cookie lookup of an older Play action can finish after a newer
// one. The older handoff must neither mute the tab nor replace the newer
// playback that already opened.
func TestWave5Lane12OlderHandoffCannotReplaceNewerPlay(t *testing.T) {
	w5l12Headless(t)
	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	firstDone := make(chan struct{}, 1)
	browserListSessionCookies = func(filter mygo.CookieFilter) ([]mygo.Cookie, error) {
		if strings.Contains(filter.URL, "first.m3u8") {
			firstEntered <- struct{}{}
			<-releaseFirst
			firstDone <- struct{}{}
		}
		return []mygo.Cookie{{Name: "sid", Value: "x", Domain: "cdn.example.test", Path: "/"}}, nil
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://page.example.test/show"
	tab.viewGen = 1
	tab.stopGen = 1
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	a := &app{settings: defaultUISettings()}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	// A dispatcher makes the cookie lookup asynchronous, the situation the
	// finding describes; the dispatch itself runs inline so the test can wait.
	a.dispatchFn = func(fn func()) { fn() }
	var mu sync.Mutex
	var opened []string
	a.openPlayerFn = func() {
		a.player.loadReqID++
		mu.Lock()
		opened = append(opened, a.player.channel[model.KeyURL])
		mu.Unlock()
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/first.m3u8"})
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the first handoff never started its cookie lookup")
	}
	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/second.m3u8"})
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		count := len(opened)
		mu.Unlock()
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the newer handoff never opened")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(releaseFirst)
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the first cookie lookup never returned")
	}
	// Give the stale completion a chance to run its (rejected) open.
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(opened) != 1 || !strings.Contains(opened[0], "second.m3u8") {
		t.Fatalf("opened = %v, want only the newer stream", opened)
	}
}

// Finding 4: a replacement load owns the tab's address until it commits. An
// outgoing document's same-URL SPA route (or a route of its own) may not undo
// the reload; only the commit clears the provisional owner.
func TestWave5Lane12OutgoingRouteCannotUndoReplacementReload(t *testing.T) {
	w5l12Headless(t)
	const page = "https://app.example.test/watch"
	tab, wv := w5l12LiveTab(page, 2, 1)
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		hostWin: &mygo.Window{},
	}
	a := &app{settings: defaultUISettings()}

	// Reloading the same URL on a live view arms the replacement guard.
	a.browserLoadURL(st, tab, page)
	st.mu.Lock()
	pending, reloading := tab.pendingReloadURL, tab.snifferReloading
	epoch := tab.stopGen
	st.mu.Unlock()
	if pending != page || !reloading {
		t.Fatalf("reload guard = pending %q reloading %v", pending, reloading)
	}
	if !tab.loading {
		t.Fatal("the replacement load did not mark the tab loading")
	}

	// The outgoing document routes itself: it must not take the address.
	a.browserSyncObservedURL(st, tab, wv, 2, "https://app.example.test/elsewhere")
	if tab.url != page || tab.committedURL != page {
		t.Fatalf("outgoing route replaced the pending reload: url=%q committed=%q", tab.url, tab.committedURL)
	}
	if tab.pendingReloadURL != page || !tab.snifferReloading {
		t.Fatalf("outgoing route cleared the reload guard: %q/%v", tab.pendingReloadURL, tab.snifferReloading)
	}

	// The replacement commits and takes ownership of the address.
	if !a.applyBrowserNavigation(st, tab, wv, 2, epoch, page) {
		t.Fatal("the replacement commit was rejected")
	}
	if tab.pendingReloadURL != "" || tab.snifferReloading {
		t.Fatalf("commit left the reload guard armed: %q/%v", tab.pendingReloadURL, tab.snifferReloading)
	}
	if tab.url != page || tab.committedURL != page {
		t.Fatalf("commit recorded the wrong URL: url=%q committed=%q", tab.url, tab.committedURL)
	}
	// With the guard gone the now-current page's route applies again.
	a.browserSyncObservedURL(st, tab, wv, 2, "https://app.example.test/next")
	if tab.url != "https://app.example.test/next" {
		t.Fatalf("current page route was still ignored: %q", tab.url)
	}
}

// Finding 7: a same-document history entry may reach the native history list
// after the event that announced it, so Back/Forward must be refreshed again as
// the list settles. A refresh belonging to an older navigation epoch is dropped.
func TestWave5Lane12HistoryFlagsRefreshAsTheListSettles(t *testing.T) {
	w5l12Headless(t)
	tab, wv := w5l12LiveTab("https://app.example.test/home", 3, 7)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	a := &app{settings: defaultUISettings()}
	var calls atomic.Int32
	browserNavStateOf = func(*mygo.WebView) (bool, bool) {
		if calls.Add(1) == 1 {
			return false, false // the native list has not caught up yet
		}
		return true, true
	}
	flags := func() (bool, bool) {
		st.mu.Lock()
		defer st.mu.Unlock()
		return tab.canGoBack, tab.canGoForward
	}
	setBack := func(value bool) {
		st.mu.Lock()
		tab.canGoBack = value
		st.mu.Unlock()
	}

	a.browserScheduleNavRefresh(st, tab, wv, 3)
	if back, forward := flags(); back || forward {
		t.Fatalf("stale immediate read = back %v forward %v", back, forward)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if back, forward := flags(); back && forward {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Back/Forward were never refreshed as the history settled")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A refresh whose navigation epoch was replaced must not touch the flags.
	calls.Store(0)
	browserNavStateOf = func(*mygo.WebView) (bool, bool) { return true, true }
	a.browserScheduleNavRefresh(st, tab, wv, 3)
	setBack(false)
	st.mu.Lock()
	tab.stopGen++ // a newer navigation now owns the tab
	st.mu.Unlock()
	time.Sleep(2 * browserHistoryRefreshDelay)
	if back, _ := flags(); back {
		t.Fatal("a settled-history refresh from an older epoch overwrote the flags")
	}
}

// Finding 6: a page that navigates itself to about:blank must move the address bar with it and
// retire the outgoing document's captures; a fresh view's first blank commit must not.
func TestWave5Lane12BlankCommitRetiresAddressAndCaptures(t *testing.T) {
	w5l12Headless(t)
	const page = "https://video.example.test/watch"
	tab, wv := w5l12LiveTab(page, 4, 2)
	tab.loading = true
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	a := &app{settings: defaultUISettings()}
	a.ingestSniffedJSON(st, tab, `[{"url":"https://cdn.example.test/old.m3u8"}]`, page, "", "")
	if tab.collector.Count() != 1 {
		t.Fatalf("test did not seed a capture: %d", tab.collector.Count())
	}
	tab.snifferAckID = "old-ack"
	tab.snifferResetPending = true
	tab.snifferPage = browser.SnifferPage{Href: page, Document: "doc-1", Epoch: 7}
	navGen := tab.navGen

	if !a.applyBrowserBlankNavigation(st, tab, wv, 4, 2) {
		t.Fatal("explicit about:blank commit was ignored")
	}
	if tab.url != "about:blank" || tab.committedURL != "about:blank" || tab.addressInput != "about:blank" {
		t.Fatalf("blank commit not recorded: url=%q committed=%q input=%q", tab.url, tab.committedURL, tab.addressInput)
	}
	if tab.loading || tab.snifferReloading {
		t.Fatalf("blank commit left loading=%v reloading=%v", tab.loading, tab.snifferReloading)
	}
	if tab.collector.Count() != 0 || tab.snifferAckID != "" || tab.snifferResetPending {
		t.Fatalf("outgoing captures survived: count=%d ack=%q pending=%v", tab.collector.Count(), tab.snifferAckID, tab.snifferResetPending)
	}
	if tab.snifferPage != (browser.SnifferPage{}) {
		t.Fatalf("outgoing sniffer page survived: %+v", tab.snifferPage)
	}
	if tab.navGen != navGen+1 {
		t.Fatalf("navGen = %d, want %d", tab.navGen, navGen+1)
	}

	// A freshly created view commits about:blank first: that is not a navigation and the
	// requested address must stay in the bar.
	fresh, freshWV := w5l12LiveTab(page, 1, 1)
	fresh.committedURL = ""
	fresh.attachErr = "starting"
	freshSt := &browserWindowState{tabs: []*browserTab{fresh}, activeTabID: fresh.id}
	if a.applyBrowserBlankNavigation(freshSt, fresh, freshWV, 1, 1) {
		t.Fatal("a fresh view's first blank commit was treated as a navigation")
	}
	if fresh.url != page || fresh.attachErr != "starting" {
		t.Fatalf("fresh blank commit changed the tab: url=%q attachErr=%q", fresh.url, fresh.attachErr)
	}

	// The navigation callback routes blank commits through the same path.
	dispatched, dispatchedWV := w5l12LiveTab(page, 2, 1)
	dispatchedSt := &browserWindowState{tabs: []*browserTab{dispatched}, activeTabID: dispatched.id}
	a.dispatchScopedFn = func(_ windowScope, fn func()) { fn() }
	a.browserDidNavigate(dispatchedSt, dispatched, dispatchedWV, 2, "about:blank")
	if dispatched.url != "about:blank" || dispatched.committedURL != "about:blank" {
		t.Fatalf("blank navigation callback not applied: url=%q committed=%q", dispatched.url, dispatched.committedURL)
	}

	// A native Back/Forward to the blank entry bypasses OnWillNavigate. It is a
	// real navigation away from a displayed page, so it must resume a stopped
	// tab instead of leaving it stopped on the old address.
	stopped, stoppedWV := w5l12LiveTab(page, 5, 3)
	stopped.stopped = true
	stopped.stoppedURL = page
	stoppedSt := &browserWindowState{tabs: []*browserTab{stopped}, activeTabID: stopped.id}
	a.browserDidNavigate(stoppedSt, stopped, stoppedWV, 5, "about:blank")
	if stopped.stopped {
		t.Fatal("a confirmed blank history commit left the tab stopped")
	}
	if stopped.url != "about:blank" || stopped.committedURL != "about:blank" {
		t.Fatalf("stopped tab blank commit not recorded: url=%q committed=%q", stopped.url, stopped.committedURL)
	}
	if stopped.stopGen == 3 {
		t.Fatal("the blank history commit did not open a new navigation epoch")
	}
	if stopped.stoppedURL != "" {
		t.Fatalf("blank history commit kept the stopped URL: %q", stopped.stoppedURL)
	}
}

// Finding 10: a popup queued from a page may not outlive its source document.
// Once the tab navigated on, the queued open is dropped, so at the tab limit it
// cannot replace the newer page; a still-current source may reuse its tab.
func TestWave5Lane12QueuedPopupRequiresItsSourceDocument(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings()}
	makeState := func(active *browserTab, wv *mygo.WebView) *browserWindowState {
		tabs := make([]*browserTab, 0, browser.MaxTabs)
		for i := 0; i < browser.MaxTabs; i++ {
			tab := newBrowserTab()
			tab.url = fmt.Sprintf("https://tab-%d.example.test/", i)
			tab.committedURL = tab.url
			tab.viewGen, tab.stopGen = 1, 1
			if i == 0 {
				tab.webView = wv
			}
			tabs = append(tabs, tab)
		}
		if active != nil {
			tabs[0] = active
		}
		return &browserWindowState{tabs: tabs, activeTabID: tabs[0].id}
	}
	newSource := func() (*browserTab, *mygo.WebView) {
		tab := newBrowserTab()
		tab.url = "https://src.example.test/page"
		tab.committedURL = tab.url
		tab.viewGen, tab.stopGen = 1, 1
		wv := &mygo.WebView{}
		tab.webView = wv
		return tab, wv
	}

	// The source navigated after the popup was queued: the epochs captured then
	// no longer describe the page.
	staleTab, staleWV := newSource()
	staleSt := makeState(staleTab, staleWV)
	stopGen, navGen := staleSt.browserWindowOpenEpoch(staleTab)
	staleSt.beginBrowserUserNavigation(staleTab)
	a.browserRunQueuedWindowOpen(staleSt, staleTab, staleWV, 1, stopGen, navGen, "https://link.example.test/story")
	if staleTab.url != "https://src.example.test/page" {
		t.Fatalf("a queued popup replaced the newer page: %q", staleTab.url)
	}

	// A commit that replaced the document without touching the stop epoch
	// (a native history step) retires the queued popup too.
	commitTab, commitWV := newSource()
	commitSt := makeState(commitTab, commitWV)
	stopGen, navGen = commitSt.browserWindowOpenEpoch(commitTab)
	commitSt.mu.Lock()
	commitTab.navGen++
	commitSt.mu.Unlock()
	a.browserRunQueuedWindowOpen(commitSt, commitTab, commitWV, 1, stopGen, navGen, "https://link.example.test/story")
	if commitTab.url != "https://src.example.test/page" {
		t.Fatalf("a popup from before a document commit replaced the newer page: %q", commitTab.url)
	}

	// The source is still the current document: at the tab limit the open
	// reuses that tab, as the user asked.
	liveTab, liveWV := newSource()
	liveSt := makeState(liveTab, liveWV)
	stopGen, navGen = liveSt.browserWindowOpenEpoch(liveTab)
	a.browserRunQueuedWindowOpen(liveSt, liveTab, liveWV, 1, stopGen, navGen, "https://link.example.test/story")
	if liveTab.url != "https://link.example.test/story" {
		t.Fatalf("a current source's popup did not open: %q", liveTab.url)
	}
	if len(liveSt.tabs) != browser.MaxTabs {
		t.Fatalf("at-limit popup changed the tab count to %d", len(liveSt.tabs))
	}
}

// Finding 7: the native focus transfer is a no-op without a window on every platform.
func TestWave5Lane12FocusNativeSurfaceWithoutWindow(t *testing.T) {
	focusBrowserNativeSurface(nil)
	browserSurfaceFocus(nil)
}

// Finding 8: address-bar errors go through the dictionary instead of showing the raw zh-Hans
// store text in every locale.
func TestWave5Lane12AddressErrorsUseDictionaryKeys(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		key   string
		arg   string
	}{
		{name: "dangerous scheme", input: "javascript:alert(1)", key: "不支持 %s: 网页地址", arg: "javascript"},
		{name: "unknown scheme", input: "mailto:user@example.test", key: "不支持直接打开 %s: 协议的地址", arg: "mailto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := browser.NormalizeAddressInput(tc.input)
			if err == nil {
				t.Fatalf("NormalizeAddressInput(%q) accepted the input", tc.input)
			}
			want := i18n.Tf("English", tc.key, tc.arg)
			got := browserAddressErrorText("English", err)
			if got != want {
				t.Fatalf("browserAddressErrorText = %q, want %q", got, want)
			}
			if strings.Contains(got, "网页") || strings.Contains(got, "协议") {
				t.Fatalf("raw zh-Hans text leaked into the English UI: %q", got)
			}
		})
	}

	_, err := model.ValidateBookmarkURL("ftp://example.test/file")
	if err == nil {
		t.Fatal("ValidateBookmarkURL accepted ftp")
	}
	if got, want := browserAddressErrorText("English", err), i18n.Tf("English", "仅支持 http/https 网页地址：%q", "ftp"); got != want {
		t.Fatalf("http-only error = %q, want %q", got, want)
	}

	// A message with no dictionary entry passes through the lookup unchanged.
	if got := browserAddressErrorText("English", errors.New("boom")); got != "boom" {
		t.Fatalf("unknown error = %q, want boom", got)
	}
}

// Finding 8: the bookmark limit status is translated from its key, not from the store's rendered
// zh-Hans error.
func TestWave5Lane12BookmarkLimitUsesLocalizedKey(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for i := 0; i < store.MaxBrowserBookmarks; i++ {
		if _, err := db.UpsertBrowserBookmark(model.BrowserBookmark{URL: fmt.Sprintf("https://example.test/%d", i)}); err != nil {
			t.Fatalf("seed bookmark %d: %v", i, err)
		}
	}
	a := &app{settings: defaultUISettings(), store: db}
	a.settings.language = "English"
	tab := newBrowserTab()
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}

	a.runBrowserBookmarkMutation(st, "保存书签失败：", "书签已保存", func(db *store.Store) error {
		_, err := db.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://example.test/overflow"})
		return err
	})
	want := i18n.T("English", "网页书签数量已达上限（100 个）")
	if !st.statusErr || st.statusMsg != want {
		t.Fatalf("bookmark limit status = %q err=%v, want %q", st.statusMsg, st.statusErr, want)
	}
}

func TestWave5Lane12CookieJarIPDomainSuffixAndPositiveMaxAge(t *testing.T) {
	jar := newBrowserPlaybackCookieJar(nil)

	ipOrigin, _ := url.Parse("http://1.2.3.4/live/index.m3u8")
	jar.SetCookies(ipOrigin, []*http.Cookie{
		{Name: "bad_ip", Value: "1", Domain: "2.3.4"},
		{Name: "exact_ip", Value: "2", Domain: "1.2.3.4"},
	})
	otherIP, _ := url.Parse("http://9.2.3.4/live/index.m3u8")
	if got := jar.Cookies(otherIP); len(got) != 0 {
		t.Fatalf("IP suffix domain leaked cookie to %s: %+v", otherIP, got)
	}
	if got := jar.Cookies(ipOrigin); len(got) != 1 || got[0].Name != "exact_ip" {
		t.Fatalf("exact IP cookie = %+v, want only exact_ip", got)
	}

	tldOrigin, _ := url.Parse("https://cdn.example.com/live/index.m3u8")
	jar.SetCookies(tldOrigin, []*http.Cookie{
		{Name: "broad_tld", Value: "1", Domain: "com"},
		{Name: "timed", Value: "v", MaxAge: 60},
	})
	if got := jar.Cookies(tldOrigin); len(got) != 1 || got[0].Name != "timed" {
		t.Fatalf("cookies on %s = %+v, want only timed (single-label domain rejected)", tldOrigin, got)
	}
	jar.mu.Lock()
	var timedExp time.Time
	for _, c := range jar.cookies {
		if c.Name == "timed" {
			timedExp = c.Expires
		}
	}
	jar.mu.Unlock()
	if timedExp.IsZero() || time.Until(timedExp) <= 30*time.Second || time.Until(timedExp) > 65*time.Second {
		t.Fatalf("positive MaxAge Expires = %v (until=%v), want ~60s from now", timedExp, time.Until(timedExp))
	}
}

// Finding 1: a pending Play must not survive a native Back that commits
// about:blank while its cookie lookup is in flight. The commit advances navGen
// without touching stopGen, so the ticket has to pin the document generation.
func TestWave5Lane12BlankCommitDropsPendingPlay(t *testing.T) {
	w5l12Headless(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	browserListSessionCookies = func(mygo.CookieFilter) ([]mygo.Cookie, error) {
		once.Do(func() {
			entered <- struct{}{}
			<-release
		})
		return []mygo.Cookie{{Name: "sid", Value: "x", Domain: "cdn.example.test", Path: "/"}}, nil
	}
	const page = "https://page.example.test/watch"
	tab, wv := w5l12LiveTab(page, 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	a := &app{settings: defaultUISettings()}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	dispatched := make(chan struct{}, 4)
	a.dispatchFn = func(fn func()) {
		fn()
		dispatched <- struct{}{}
	}
	opened := 0
	a.openPlayerFn = func() { opened++ }
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the handoff never started its cookie lookup")
	}
	if !a.applyBrowserBlankNavigation(st, tab, wv, 1, 1) {
		t.Fatal("the native Back to about:blank was not applied")
	}
	close(release)
	select {
	case <-dispatched:
	case <-time.After(2 * time.Second):
		t.Fatal("the superseded handoff never finished")
	}
	if opened != 0 {
		t.Fatalf("a Play superseded by a blank commit still opened %d playback(s)", opened)
	}
	if len(muted) != 0 {
		t.Fatalf("a Play superseded by a blank commit muted the tab: %v", muted)
	}
}

// Finding 2: when the built-in load fails synchronously, the rollback must not
// unmute a view that replaced the ticket's source view during the open.
func TestWave5Lane12FailedPlayDoesNotUnmuteReplacementView(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings()}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	replacement := &mygo.WebView{}
	var muted []bool
	browserSetViewMuted = func(wv *mygo.WebView, value bool) {
		if wv == replacement {
			muted = append(muted, value)
		}
	}
	a.openPlayerFn = func() {
		// Home (or a crash recovery) replaces the page while the player starts.
		st.mu.Lock()
		tab.webView = replacement
		tab.viewGen++
		st.mu.Unlock()
		a.player.loadReqID++
		a.player.loadErr = "流地址不可用"
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	if len(muted) != 0 {
		t.Fatalf("the failed Play unmuted the replacement view: %v", muted)
	}
	if !tab.muted {
		t.Fatal("the rollback cleared the source tab's mute state")
	}
}

// Finding 3: a headerless authenticated stream routed to IINA must still reach
// the built-in fallback with the page's session cookies when the launch fails.
func TestWave5Lane12FailedExternalLaunchAttachesCookies(t *testing.T) {
	w5l12Headless(t)
	browserListSessionCookies = func(mygo.CookieFilter) ([]mygo.Cookie, error) {
		return []mygo.Cookie{{Name: "sid", Value: "secret", Domain: "cdn.example.test", Path: "/", HTTPOnly: true}}, nil
	}
	const page = "https://page.example.test/watch"
	a := &app{settings: defaultUISettings()}
	a.settings.defaultPlayer = "IINA"
	a.dispatchFn = func(fn func()) { fn() }
	launches := 0
	a.testLaunchExternalPlayer = func(player.ExternalPlayerKind, string) error {
		launches++
		return errors.New("iina is not installed")
	}
	tab, _ := w5l12LiveTab(page, 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var opened model.Channel
	a.openPlayerFn = func() {
		a.player.loadReqID++
		opened = a.player.channel.Clone()
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	if launches != 1 {
		t.Fatalf("external launch attempts = %d, want 1", launches)
	}
	if opened == nil {
		t.Fatal("the built-in fallback never opened")
	}
	jar := a.browserHandoffCookieJarFor(opened)
	if jar == nil {
		t.Fatal("the built-in fallback lost the page's session cookies")
	}
	cookies := jar.Cookies(mustURL(t, "https://cdn.example.test/film.m3u8"))
	if len(cookies) != 1 || cookies[0].Name != "sid" || cookies[0].Value != "secret" {
		t.Fatalf("fallback jar = %+v, want the handoff's sid cookie", cookies)
	}
}

// Finding 4: a host-only cookie and a Domain cookie with the same
// (name, canonical domain, path) are one cookie. The later Set-Cookie replaces
// the earlier, and a wire deletion removes whichever kind stored it.
func TestWave5Lane12HandoffCookieKeySpansHostOnlyAndDomain(t *testing.T) {
	u := mustURL(t, "https://example.test/watch")
	sub := mustURL(t, "https://sub.example.test/watch")
	jar := newBrowserPlaybackCookieJar(nil)

	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "old"}})
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "new", Domain: "example.test"}})
	if got := jar.Cookies(u); len(got) != 1 || got[0].Value != "new" {
		t.Fatalf("cookies after the Domain replacement = %+v, want only sid=new", got)
	}
	// The replacement is a domain cookie: it reaches the subdomain, unlike the
	// host-only value it replaced.
	if got := jar.Cookies(sub); len(got) != 1 || got[0].Value != "new" {
		t.Fatalf("subdomain cookies after the replacement = %+v, want sid=new", got)
	}

	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "", Domain: "example.test", MaxAge: -1}})
	if got := jar.Cookies(u); len(got) != 0 {
		t.Fatalf("the wire deletion left cookies on the origin: %+v", got)
	}
	if got := jar.Cookies(sub); len(got) != 0 {
		t.Fatalf("the wire deletion left cookies on the subdomain: %+v", got)
	}

	// The reverse direction: a host-only Set-Cookie replaces a Domain cookie
	// and no longer reaches subdomains.
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "domain", Domain: "example.test"}})
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "host"}})
	if got := jar.Cookies(u); len(got) != 1 || got[0].Value != "host" {
		t.Fatalf("cookies after the host-only replacement = %+v, want only sid=host", got)
	}
	if got := jar.Cookies(sub); len(got) != 0 {
		t.Fatalf("the host-only replacement still reached the subdomain: %+v", got)
	}
}

// Finding 5: a response may not scope a Domain cookie to a public suffix, while
// a request may still set a host-only cookie for its own public-suffix host.
func TestWave5Lane12HandoffCookieJarRejectsPublicSuffixDomains(t *testing.T) {
	jar := newBrowserPlaybackCookieJar(nil)
	jar.SetCookies(mustURL(t, "https://a.example.co.uk/watch"), []*http.Cookie{
		{Name: "suffix_uk", Value: "1", Domain: "co.uk"},
		{Name: "hostonly", Value: "1"},
	})
	jar.SetCookies(mustURL(t, "https://a.example.com.cn/watch"), []*http.Cookie{
		{Name: "suffix_cn", Value: "1", Domain: "com.cn"},
	})
	jar.SetCookies(mustURL(t, "https://user.github.io/watch"), []*http.Cookie{
		{Name: "suffix_gh", Value: "1", Domain: "github.io"},
	})
	for _, raw := range []string{
		"https://a.example.co.uk/watch",
		"https://a.example.com.cn/watch",
		"https://user.github.io/watch",
	} {
		for _, c := range jar.Cookies(mustURL(t, raw)) {
			if strings.HasPrefix(c.Name, "suffix_") {
				t.Fatalf("public-suffix cookie %q was accepted for %s", c.Name, raw)
			}
		}
	}
	if got := jar.Cookies(mustURL(t, "https://a.example.co.uk/watch")); len(got) != 1 || got[0].Name != "hostonly" {
		t.Fatalf("host-only cookie on a public-suffix host = %+v, want only hostonly", got)
	}

	// A multi-label domain that is not a public suffix still works.
	jar.SetCookies(mustURL(t, "https://cdn.example.co.uk/watch"), []*http.Cookie{
		{Name: "scoped", Value: "1", Domain: "example.co.uk"},
	})
	if got := jar.Cookies(mustURL(t, "https://cdn.example.co.uk/watch")); len(got) != 1 || got[0].Name != "scoped" {
		t.Fatalf("multi-label registrable domain cookie = %+v, want scoped", got)
	}
}

// Finding 7: a huge positive Max-Age must be clamped, not overflow the
// time.Duration conversion into an already-expired cookie.
func TestWave5Lane12HandoffCookieJarClampsHugeMaxAge(t *testing.T) {
	u := mustURL(t, "https://example.test/watch")
	jar := newBrowserPlaybackCookieJar(nil)
	jar.SetCookies(u, []*http.Cookie{{Name: "forever", Value: "1", MaxAge: 9223372037}})
	jar.mu.Lock()
	var expires time.Time
	for _, c := range jar.cookies {
		if c.Name == "forever" {
			expires = c.Expires
		}
	}
	jar.mu.Unlock()
	if expires.IsZero() || !expires.After(time.Now().Add(24*time.Hour)) {
		t.Fatalf("huge MaxAge stored Expires = %v, want far in the future", expires)
	}
	if got := jar.Cookies(u); len(got) != 1 || got[0].Name != "forever" {
		t.Fatalf("cookies with a huge MaxAge = %+v, want forever", got)
	}
}

// Finding 8: expired entries no longer count toward the jar's 512-cookie cap,
// so a fresh cookie is stored once old ones have expired.
func TestWave5Lane12HandoffCookieJarPrunesExpiredBeforeLimit(t *testing.T) {
	u := mustURL(t, "https://example.test/watch")
	jar := newBrowserPlaybackCookieJar(nil)
	now := time.Now()
	jar.mu.Lock()
	for i := 0; i < browserPlaybackCookieLimit; i++ {
		jar.cookies = append(jar.cookies, browserPlaybackCookie{
			Name: fmt.Sprintf("old%d", i), Value: "1", Domain: "example.test", Path: "/",
			hostOnly: true, Expires: now.Add(-time.Hour),
		})
	}
	jar.mu.Unlock()

	jar.SetCookies(u, []*http.Cookie{{Name: "fresh", Value: "1"}})
	jar.mu.Lock()
	names := make([]string, 0, len(jar.cookies))
	for _, c := range jar.cookies {
		names = append(names, c.Name)
	}
	jar.mu.Unlock()
	if len(names) != 1 || names[0] != "fresh" {
		t.Fatalf("jar after pruning expired cookies = %v, want only fresh", names)
	}
	if got := jar.Cookies(u); len(got) != 1 || got[0].Name != "fresh" {
		t.Fatalf("cookies after pruning = %+v, want fresh", got)
	}
}

// Finding 9: the find worker must keep the hooks captured when it was
// scheduled. A queued highlight cleanup may not read a package hook that was
// replaced after scheduling.
func TestWave5Lane12FindWorkerKeepsCapturedHooks(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 500 * time.Millisecond
	own, other := &mygo.WebView{}, &mygo.WebView{}
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	var capturedStops, replacementCalls atomic.Int32
	browserStopFindInPage = func(wv *mygo.WebView) {
		capturedStops.Add(1)
		if wv == own {
			close(stopEntered)
			<-stopRelease
		}
	}
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		return mygo.FindResult{Matches: 3}, nil
	}
	tab := newBrowserTab()
	tab.webView = own
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	otherTab := newBrowserTab()
	otherTab.webView = other
	otherTab.url = "https://other.example.test/page"
	otherTab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab, otherTab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
		findViewEpoch: map[*mygo.WebView]uint64{other: 5},
		findViewSeq:   5,
		findStops:     map[*mygo.WebView]uint64{own: 5, other: 5},
	}
	a := &app{settings: defaultUISettings()}
	a.dispatchScopedFn = func(_ windowScope, fn func()) { fn() }

	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	select {
	case <-stopEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the search's own highlight cleanup never started")
	}
	// The window (or a test) replaces the package hook while the worker is
	// still holding the ones it captured when it was scheduled.
	browserStopFindInPage = func(*mygo.WebView) { replacementCalls.Add(1) }
	close(stopRelease)
	deadline := time.Now().Add(2 * time.Second)
	for capturedStops.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the queued highlight cleanup never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if replacementCalls.Load() != 0 {
		t.Fatalf("the worker called the replaced stop hook %d time(s)", replacementCalls.Load())
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		matches, searched := st.findMatches, st.findSearched
		st.mu.Unlock()
		if searched && matches == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the search result = matches %d searched %v, want 3/true", matches, searched)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Finding 6: a Play the router rejects before either player opens (a malformed
// explicit proxy fails closed) must give the source tab its audio back.
func TestWave5Lane12RejectedPlayRestoresSourceAudio(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings()}
	a.settings.defaultPlayer = "IINA"
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "bad host"
	done := make(chan struct{}, 1)
	a.dispatchFn = func(fn func()) {
		fn()
		done <- struct{}{}
	}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	opened := 0
	a.openPlayerFn = func() { opened++ }

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the handoff never finished")
	}
	if opened != 0 {
		t.Fatalf("a rejected Play still opened %d playback(s)", opened)
	}
	if !slices.Equal(muted, []bool{true, false}) {
		t.Fatalf("mute calls = %v, want the mute to be applied and rolled back", muted)
	}
	if tab.muted {
		t.Fatal("a rejected Play left the source tab muted")
	}
}

// Review #3 finding 1: a failed external launch may only attach its source
// page's cookies to the built-in fallback it owns. The launch owns the playback
// intent routing claimed for it; a later generation belongs to a playback the
// user started while the launch was in flight, which must never inherit the
// old launch's session.
func TestWave5Lane12FailedLaunchCannotAttachToNewerPlayback(t *testing.T) {
	w5l12Headless(t)
	const streamURL = "https://cdn.example.test/film.m3u8"
	lookups := 0
	browserListSessionCookies = func(mygo.CookieFilter) ([]mygo.Cookie, error) {
		lookups++
		return []mygo.Cookie{{Name: "sid", Value: "secret", Domain: "cdn.example.test", Path: "/"}}, nil
	}
	a := &app{settings: defaultUISettings()}
	tab, wv := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	st.browserPlaySeq = 1
	ch := a.browserChannelFromStream(browser.SniffedStream{URL: streamURL})
	ticket := browserPlaybackTicket{
		seq: 1, intentGen: 0, tab: tab, view: wv, viewGen: tab.viewGen,
		navGen: tab.navGen, stopGen: tab.stopGen, hadView: true,
	}

	// The external launch owns intent 1 (routing claimed it); the ordinary
	// built-in playback started while the launch was blocked claimed intent 2.
	a.playbackIntentGen.Store(2)
	a.attachBrowserHandoffCookiesAfterLaunchFailure(st, ticket, ch, a.player.loadReqID)
	if lookups != 0 {
		t.Fatalf("the stale launch read the cookie store %d time(s)", lookups)
	}
	if jar := a.browserHandoffCookieJarFor(ch); jar != nil {
		t.Fatal("a failed external launch attached its cookies to the newer playback")
	}

	// The launch still owns its own fallback: without a newer playback the
	// fallback receives the session cookies.
	a.playbackIntentGen.Store(1)
	a.attachBrowserHandoffCookiesAfterLaunchFailure(st, ticket, ch, a.player.loadReqID)
	if jar := a.browserHandoffCookieJarFor(ch); jar == nil {
		t.Fatal("the launch's own built-in fallback lost its session cookies")
	}
}

// Review #3 finding 2: RFC 6265 cookie path matching and the default-path
// calculation use the request-uri path as sent, so a percent-encoded separator
// inside a segment is data and never a directory boundary.
func TestWave5Lane12CookiePathUsesEscapedRequestPath(t *testing.T) {
	const host = "example.test"
	jar := newBrowserPlaybackCookieJar([]mygo.Cookie{
		{Name: "dir", Value: "1", Domain: host, Path: "/a/"},
	})
	// The request path is /a%2Fb/c: one segment whose name contains a slash,
	// not the /a/b directory structure.
	if got := jar.Cookies(mustURL(t, "https://"+host+"/a%2Fb/c")); len(got) != 0 {
		t.Fatalf("a /a/ cookie reached an encoded segment: %+v", got)
	}
	if got := jar.Cookies(mustURL(t, "https://"+host+"/a/b/c")); len(got) != 1 || got[0].Name != "dir" {
		t.Fatalf("a /a/ cookie missed a real directory: %+v", got)
	}

	// A cookie without a Path attribute defaults to the directory of the
	// escaped request path: /dir%2Fsub, not /dir/sub.
	defaulted := newBrowserPlaybackCookieJar(nil)
	defaulted.SetCookies(mustURL(t, "https://"+host+"/dir%2Fsub/file"), []*http.Cookie{{Name: "noPath", Value: "1"}})
	if got := defaulted.Cookies(mustURL(t, "https://"+host+"/dir%2Fsub/next")); len(got) != 1 || got[0].Name != "noPath" {
		t.Fatalf("default-path cookie missed its own encoded directory: %+v", got)
	}
	if got := defaulted.Cookies(mustURL(t, "https://"+host+"/dir/sub/next")); len(got) != 0 {
		t.Fatalf("default-path cookie leaked to the decoded directory: %+v", got)
	}
}

// Review #3 finding 3: a playback's automatic mute rollback must not undo a
// manual mute toggle applied while the playback was starting.
func TestWave5Lane12MuteRollbackKeepsManualMute(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings()}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	a.openPlayerFn = func() {
		// While the playback starts, the user toggles the page mute twice and
		// ends on a deliberate mute of their own.
		a.browserToggleMute(st, tab)
		a.browserToggleMute(st, tab)
		a.player.loadReqID++
		a.player.loadErr = "流地址不可用"
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	if !slices.Equal(muted, []bool{true, false, true}) {
		t.Fatalf("mute calls = %v, want the manual toggles to survive the rollback", muted)
	}
	if !tab.muted {
		t.Fatal("the failed Play undid the user's manual mute")
	}
}

// Review #3 finding 4: a debounced Find search uses the timeout captured when
// it was scheduled, not a newer value of the package timeout.
func TestWave5Lane12FindUsesTheScheduledTimeout(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 400 * time.Millisecond
	remaining := make(chan time.Duration, 1)
	browserFindPageContext = func(ctx context.Context, _ *mygo.WebView, _ string, _ mygo.FindOptions) (mygo.FindResult, error) {
		if deadline, ok := ctx.Deadline(); ok {
			remaining <- time.Until(deadline)
		} else {
			remaining <- 0
		}
		return mygo.FindResult{}, nil
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
	}
	a := &app{settings: defaultUISettings()}
	a.dispatchScopedFn = func(_ windowScope, fn func()) { fn() }

	a.browserScheduleFind(st, mygo.FindOptions{}, 20*time.Millisecond)
	// The package timeout changes while the debounced search waits.
	browserFindEvalTimeout = time.Millisecond
	select {
	case left := <-remaining:
		if left < 300*time.Millisecond {
			t.Fatalf("the debounced search received %v, not the %v timeout it was scheduled with", left, 400*time.Millisecond)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the debounced search never evaluated")
	}
}

// Review #3 finding 5: a highlight cleanup still running on a view must be
// ordered before a newer search on that view submits its own highlights, so an
// older cleanup never wipes the newer search's state.
func TestWave5Lane12OlderFindCleanupCannotWipeNewerSearch(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 2 * time.Second
	own, other := &mygo.WebView{}, &mygo.WebView{}
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	stopExited := make(chan struct{})
	var stopEnteredOnce, stopExitedOnce sync.Once
	browserStopFindInPage = func(wv *mygo.WebView) {
		if wv != other {
			return
		}
		stopEnteredOnce.Do(func() { close(stopEntered) })
		<-stopRelease
		stopExitedOnce.Do(func() { close(stopExited) })
	}
	evalStarted := make(chan struct{})
	var evalStartedOnce sync.Once
	browserFindPageContext = func(_ context.Context, wv *mygo.WebView, _ string, _ mygo.FindOptions) (mygo.FindResult, error) {
		if wv == other {
			evalStartedOnce.Do(func() { close(evalStarted) })
		}
		return mygo.FindResult{Matches: 1}, nil
	}
	ownTab := newBrowserTab()
	ownTab.webView = own
	ownTab.url = "https://own.example.test/page"
	ownTab.viewGen = 1
	otherTab := newBrowserTab()
	otherTab.webView = other
	otherTab.url = "https://other.example.test/page"
	otherTab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{ownTab, otherTab}, activeTabID: ownTab.id,
		findOpen: true, findQuery: "needle",
		findViewEpoch: map[*mygo.WebView]uint64{other: 1},
		findViewSeq:   1,
		findStops:     map[*mygo.WebView]uint64{other: 1},
	}
	a := &app{settings: defaultUISettings()}
	a.dispatchScopedFn = func(_ windowScope, fn func()) { fn() }

	// The search on the active tab takes the queued cleanup for the other view
	// and runs it off its critical path, where it blocks.
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	select {
	case <-stopEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the queued cleanup for the other view never started")
	}

	// The user switches to that view and searches there while the cleanup is
	// still running. Its highlights must wait for the cleanup, not race it.
	st.mu.Lock()
	st.activeTabID = otherTab.id
	st.findQuery = "newer"
	st.mu.Unlock()
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	select {
	case <-evalStarted:
		t.Fatal("the newer search highlighted the view while its older cleanup was still running")
	case <-time.After(150 * time.Millisecond):
	}

	close(stopRelease)
	select {
	case <-stopExited:
	case <-time.After(2 * time.Second):
		t.Fatal("the older cleanup never finished")
	}
	select {
	case <-evalStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the newer search never ran after the older cleanup finished")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		matches, searched := st.findMatches, st.findSearched
		st.mu.Unlock()
		if searched && matches == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("newer search result = matches %d searched %v", matches, searched)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Review #4 finding 1: a failed offloaded launch must install its cookie jar
// and open the built-in fallback in the same UI callback. Otherwise a playback
// of the same stream URL that runs between the install and the router's queued
// fallback claims the pending jar, and the fallback loses its session.
func TestWave5Lane12FailedOffloadedLaunchFallbackOwnsJar(t *testing.T) {
	w5l12Headless(t)
	browserListSessionCookies = func(mygo.CookieFilter) ([]mygo.Cookie, error) {
		return []mygo.Cookie{{Name: "sid", Value: "secret", Domain: "cdn.example.test", Path: "/"}}, nil
	}
	a := &app{settings: defaultUISettings(), enableAutoProbes: true}
	a.settings.defaultPlayer = "IINA"
	var mu sync.Mutex
	var jobs []func()
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		jobs = append(jobs, fn)
		mu.Unlock()
	}
	a.playerExtra().testOffloadedExternalLaunch = func(player.ExternalPlayerKind, string) error {
		return errors.New("iina is not installed")
	}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	opened := 0
	a.openPlayerFn = func() {
		opened++
		a.player.loadReqID++
	}
	stream := browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"}
	ch := a.browserChannelFromStream(stream)
	a.browserPlayStream(stream)

	// The router's single fallback callback owns the failed launch: it must
	// install the jar and open the fallback atomically, before any other
	// playback can claim the pending jar.
	deadline := time.Now().Add(2 * time.Second)
	var queued []func()
	for {
		mu.Lock()
		queued = slices.Clone(jobs)
		mu.Unlock()
		if len(queued) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the router's fallback callback never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	queued[0]()
	// An unrelated built-in playback of the same stream URL runs before the
	// router's queued fallback.
	a.claimBrowserHandoffCookiesForOpen(ch)
	if jar := a.browserHandoffCookieJarFor(ch); jar != nil {
		t.Fatal("a newer playback claimed the failed launch's pending cookie jar")
	}
	if opened != 1 {
		t.Fatalf("the install callback opened %d fallback playback(s), want 1", opened)
	}
}

// Review #4 finding 2: a drained highlight cleanup that outlives the bounded
// wait must not be left to land after the search's new highlights. The search
// defers until the cleanup actually completes.
func TestWave5Lane12TimedOutDrainedFindCleanupDefersSearch(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 60 * time.Millisecond
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stopRelease) }) }
	t.Cleanup(release)
	browserStopFindInPage = func(*mygo.WebView) {
		select {
		case <-stopEntered:
		default:
			close(stopEntered)
		}
		<-stopRelease
	}
	evals := make(chan struct{}, 4)
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		evals <- struct{}{}
		return mygo.FindResult{Matches: 2}, nil
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
		findViewEpoch: map[*mygo.WebView]uint64{tab.webView: 1},
		findViewSeq:   1,
		findStops:     map[*mygo.WebView]uint64{tab.webView: 1},
	}
	a := &app{settings: defaultUISettings()}

	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	select {
	case <-stopEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the drained highlight cleanup never started")
	}
	select {
	case <-evals:
		t.Fatal("the search highlighted while its own cleanup was still running")
	case <-time.After(4 * browserFindEvalTimeout):
	}
	release()
	select {
	case <-evals:
	case <-time.After(2 * time.Second):
		t.Fatal("the deferred search never ran after the cleanup finished")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		matches, searched := st.findMatches, st.findSearched
		st.mu.Unlock()
		if searched && matches == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("search result = matches %d searched %v, want 2/true", matches, searched)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Review #4 finding 2: the same deferral covers a cleanup that was already in
// flight (started by the stop waiter) when the search took the view.
func TestWave5Lane12TimedOutInFlightFindCleanupDefersSearch(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 60 * time.Millisecond
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stopRelease) }) }
	t.Cleanup(release)
	browserStopFindInPage = func(*mygo.WebView) {
		select {
		case <-stopEntered:
		default:
			close(stopEntered)
		}
		<-stopRelease
	}
	evals := make(chan struct{}, 4)
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		evals <- struct{}{}
		return mygo.FindResult{Matches: 3}, nil
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
		findViewEpoch: map[*mygo.WebView]uint64{tab.webView: 1},
		findViewSeq:   1,
		findStops:     map[*mygo.WebView]uint64{tab.webView: 1},
	}
	a := &app{settings: defaultUISettings()}

	// Another path starts the view's cleanup; its bounded wait gives up while
	// the hook is still blocked, leaving the cleanup registered on the view.
	st.flushBrowserFindStops()
	select {
	case <-stopEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the queued highlight cleanup never started")
	}
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	select {
	case <-evals:
		t.Fatal("the search highlighted while an in-flight cleanup was still running")
	case <-time.After(4 * browserFindEvalTimeout):
	}
	release()
	select {
	case <-evals:
	case <-time.After(2 * time.Second):
		t.Fatal("the deferred search never ran after the in-flight cleanup finished")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		matches, searched := st.findMatches, st.findSearched
		st.mu.Unlock()
		if searched && matches == 3 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("search result = matches %d searched %v, want 3/true", matches, searched)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Review #4 finding 3: two overlapping handoffs whose loads both fail must not
// leave the tab muted. The second handoff joins the automatic mute the first
// applied; the mute is rolled back only after both failed.
func TestWave5Lane12OverlappingFailedHandoffsUnmuteOnce(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings()}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	second := false
	a.openPlayerFn = func() {
		// The second built-in handoff starts from the first handoff's open
		// hook; both loads then fail.
		if !second {
			second = true
			a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/second.m3u8"})
		}
		a.player.loadReqID++
		a.player.loadErr = "流地址不可用"
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	if tab.muted {
		t.Fatal("two failed overlapping handoffs left the tab muted")
	}
	if !slices.Equal(muted, []bool{true, false}) {
		t.Fatalf("mute calls = %v, want one automatic mute and one rollback", muted)
	}
}

// Review #4 finding 4: an offloaded launch whose built-in fallback fails must
// give the source page its audio back. The router's own rollback check has
// already returned, so the fallback's outcome finalizes the mute.
func TestWave5Lane12OffloadedLaunchFallbackFailureUnmutes(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings(), enableAutoProbes: true}
	a.settings.defaultPlayer = "IINA"
	var mu sync.Mutex
	var jobs []func()
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		jobs = append(jobs, fn)
		mu.Unlock()
	}
	a.playerExtra().testOffloadedExternalLaunch = func(player.ExternalPlayerKind, string) error {
		return errors.New("iina is not installed")
	}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	opened := 0
	a.openPlayerFn = func() {
		opened++
		a.player.loadReqID++
		a.player.loadErr = "流地址不可用"
	}
	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})

	deadline := time.Now().Add(2 * time.Second)
	var queued []func()
	for {
		mu.Lock()
		queued = slices.Clone(jobs)
		mu.Unlock()
		if len(queued) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the router's fallback callback never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, job := range queued {
		job()
	}
	if opened != 1 {
		t.Fatalf("built-in fallback opens = %d, want 1", opened)
	}
	if tab.muted {
		t.Fatal("a failed offloaded launch and its failed fallback left the tab muted")
	}
	if !slices.Equal(muted, []bool{true, false}) {
		t.Fatalf("mute calls = %v, want the automatic mute and its rollback", muted)
	}
}

// Review #4 finding 5: a search worker that waited behind another evaluation
// may not reinsert the view Home retired while it waited.
func TestWave5Lane12FindWorkerCannotReinsertRetiredView(t *testing.T) {
	w5l12Headless(t)
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		return mygo.FindResult{Matches: 3}, nil
	}
	tab, retired := w5l12LiveTab("https://find.example.test/page", 1, 1)
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
	}
	a := &app{settings: defaultUISettings()}

	// Park a search worker on the browser-wide evaluation slot.
	st.findEvalMu.Lock()
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	time.Sleep(50 * time.Millisecond)

	// Home retires the page while the worker waits.
	st.mu.Lock()
	st.pruneBrowserFindViewLocked(retired)
	tab.webView = nil
	tab.viewGen++
	tab.navGen++
	tab.stopGen++
	st.closeBrowserFindLocked()
	st.mu.Unlock()

	// A fresh view and query let a later search serialize behind the worker.
	fresh := &mygo.WebView{}
	st.mu.Lock()
	tab.webView = fresh
	st.findOpen = true
	st.findQuery = "again"
	st.mu.Unlock()
	st.findEvalMu.Unlock()
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)

	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		matches, searched := st.findMatches, st.findSearched
		st.mu.Unlock()
		if searched && matches == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the follow-up search never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	st.mu.Lock()
	epoch := st.findViewEpoch[retired]
	_, inFlight := st.findStopInFlight[retired]
	st.mu.Unlock()
	if epoch != 0 {
		t.Fatalf("the retired view was reinserted into findViewEpoch with epoch %d", epoch)
	}
	if inFlight {
		t.Fatal("the retired view kept a cleanup registration")
	}
}

// Review #4 finding 5: a drained cleanup for a retired view, or for a view no
// search ever evaluated on, must not run and re-register the view.
func TestWave5Lane12RetiredViewFindCleanupIsDropped(t *testing.T) {
	tab := newBrowserTab()
	retired := &mygo.WebView{}
	tab.webView = retired
	tab.viewGen = 1
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	st.mu.Lock()
	st.pruneBrowserFindViewLocked(retired)
	tab.webView = nil
	tab.viewGen++
	st.mu.Unlock()
	var stops atomic.Int32
	hooks := browserFindHooks{stop: func(*mygo.WebView) { stops.Add(1) }, timeout: 50 * time.Millisecond}

	// The epoch-zero cleanup of the pruned view has nothing to clear.
	st.runBrowserFindStop(hooks, retired, 0)
	// Nor does one that was queued under a real epoch.
	st.runBrowserFindStop(hooks, retired, 3)
	// A live view that no search evaluated on (epoch zero) has no highlights.
	live := &mygo.WebView{}
	st.mu.Lock()
	tab.webView = live
	tab.viewGen++
	st.mu.Unlock()
	st.runBrowserFindStop(hooks, live, 0)
	if stops.Load() != 0 {
		t.Fatalf("a cleanup ran on a retired or unsearched view %d time(s)", stops.Load())
	}
}

// Review #4 finding 5: closing the window must clear every find map, so no
// worker can keep bookkeeping for a view of the retired window.
func TestWave5Lane12ClosingWindowClearsFindBookkeeping(t *testing.T) {
	a := &app{settings: defaultUISettings()}
	tab := newBrowserTab()
	wv := &mygo.WebView{}
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findStops:        map[*mygo.WebView]uint64{wv: 1},
		findViewEpoch:    map[*mygo.WebView]uint64{wv: 1},
		findStopInFlight: map[*mygo.WebView]chan struct{}{wv: make(chan struct{})},
	}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	a.closeBrowserRuntime()
	st.mu.Lock()
	stops, epochs, flights := len(st.findStops), len(st.findViewEpoch), len(st.findStopInFlight)
	st.mu.Unlock()
	if stops != 0 || epochs != 0 || flights != 0 {
		t.Fatalf("closing the window kept find bookkeeping: stops=%d epochs=%d inFlight=%d", stops, epochs, flights)
	}
}

// Review #4 finding 6: a nonpositive timeout snapshot must resolve to the
// immutable fallback at capture time, never to a later value of the mutable
// package timeout.
func TestWave5Lane12FindTimeoutSnapshotIsImmutable(t *testing.T) {
	old := browserFindEvalTimeout
	t.Cleanup(func() { browserFindEvalTimeout = old })

	browserFindEvalTimeout = 0
	hooks := captureBrowserFindHooks()
	browserFindEvalTimeout = 47 * time.Millisecond
	if got := hooks.boundedTimeout(); got != browserFindFallbackTimeout {
		t.Fatalf("a nonpositive snapshot resolved to %v, want the %v fallback", got, browserFindFallbackTimeout)
	}

	browserFindEvalTimeout = 400 * time.Millisecond
	hooks = captureBrowserFindHooks()
	browserFindEvalTimeout = 47 * time.Millisecond
	if got := hooks.boundedTimeout(); got != 400*time.Millisecond {
		t.Fatalf("the captured deadline changed to %v, want 400ms", got)
	}
}

// Review #5 finding 5: invalidating a view (a replacement or the browser-exited
// crash recovery) must cancel a Find worker parked on that view's cleanup.
// Otherwise the obsolete worker waits on a page that no longer exists.
func TestWave5Lane12ViewInvalidationCancelsDeferredFindWait(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 30 * time.Millisecond
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stopRelease) }) }
	t.Cleanup(release)
	browserStopFindInPage = func(*mygo.WebView) {
		select {
		case <-stopEntered:
		default:
			close(stopEntered)
		}
		<-stopRelease
	}
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		return mygo.FindResult{Matches: 2}, nil
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
		findViewEpoch: map[*mygo.WebView]uint64{tab.webView: 1},
		findViewSeq:   1,
		findStops:     map[*mygo.WebView]uint64{tab.webView: 1},
		hostWin:       &mygo.Window{},
	}
	a := &app{settings: defaultUISettings()}

	// Park a cleanup on the view, then let a search time out on it and defer.
	st.flushBrowserFindStops()
	select {
	case <-stopEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the queued highlight cleanup never started")
	}
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	waitDeferred := func(want bool) bool {
		deadline := time.Now().Add(2 * time.Second)
		for {
			st.mu.Lock()
			deferred := st.findCancel != nil
			st.mu.Unlock()
			if deferred == want {
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if !waitDeferred(true) {
		t.Fatal("the search never reached its deferred cleanup wait")
	}

	// A replacement retires the view the worker is waiting on.
	browserAdoptWebView(st, tab, &mygo.WebView{})
	if !waitDeferred(false) {
		t.Fatal("view replacement left the obsolete Find worker waiting on the retired view's cleanup")
	}
	release()
}

// Review #5 finding 5: browser-exited crash recovery retires the view the same
// way, and must cancel a Find worker waiting on its cleanup.
func TestWave5Lane12CrashRecoveryCancelsDeferredFindWait(t *testing.T) {
	w5l12Headless(t)
	browserFindEvalTimeout = 30 * time.Millisecond
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stopRelease) }) }
	t.Cleanup(release)
	browserStopFindInPage = func(*mygo.WebView) {
		select {
		case <-stopEntered:
		default:
			close(stopEntered)
		}
		<-stopRelease
	}
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		return mygo.FindResult{Matches: 2}, nil
	}
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.committedURL = tab.url
	tab.viewGen = 1
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "needle",
		findViewEpoch: map[*mygo.WebView]uint64{tab.webView: 1},
		findViewSeq:   1,
		findStops:     map[*mygo.WebView]uint64{tab.webView: 1},
		hostWin:       &mygo.Window{},
	}
	a := &app{settings: defaultUISettings()}

	st.flushBrowserFindStops()
	select {
	case <-stopEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the queued highlight cleanup never started")
	}
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		deferred := st.findCancel != nil
		st.mu.Unlock()
		if deferred {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the search never reached its deferred cleanup wait")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The renderer died: crash recovery retires the view and must cancel the wait.
	if action, _ := a.prepareBrowserCrashRecovery(st, tab, tab.webView, tab.viewGen, "browser-exited"); action != browserCrashRecreate {
		t.Fatalf("crash recovery action = %v, want a recreate", action)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		deferred := st.findCancel != nil
		st.mu.Unlock()
		if !deferred {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("crash recovery left the obsolete Find worker waiting on the retired view's cleanup")
		}
		time.Sleep(5 * time.Millisecond)
	}
	release()
}

// Review #5 finding 6: a view no search ever evaluated on has nothing to
// clear, so a stop queued for it must not spawn a cleanup that can defer the
// view's first search.
func TestWave5Lane12ZeroEpochFindStopIsSkipped(t *testing.T) {
	w5l12Headless(t)
	stops := make(chan struct{}, 4)
	browserStopFindInPage = func(*mygo.WebView) { stops <- struct{}{} }
	tab := newBrowserTab()
	tab.webView = &mygo.WebView{}
	tab.url = "https://find.example.test/page"
	tab.viewGen = 1
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}

	st.stopBrowserFind(tab.webView)
	st.mu.Lock()
	_, queued := st.findStops[tab.webView]
	spawning := st.findStopQueued
	st.mu.Unlock()
	if queued || spawning {
		t.Fatal("a stop for a never-searched view queued a highlight cleanup")
	}
	select {
	case <-stops:
		t.Fatal("a stop for a never-searched view ran a highlight cleanup")
	case <-time.After(100 * time.Millisecond):
	}

	// A drained zero-epoch entry (recorded before this rule) is skipped by the
	// runner and never starts a cleanup.
	st.mu.Lock()
	st.findStops = map[*mygo.WebView]uint64{tab.webView: 0}
	st.mu.Unlock()
	st.flushBrowserFindStops()
	select {
	case <-stops:
		t.Fatal("a drained zero-epoch cleanup started")
	case <-time.After(100 * time.Millisecond):
	}

	// The same search that drains a zero-epoch entry must not start it on its
	// own critical path: the page evaluates immediately.
	evals := make(chan struct{}, 1)
	browserFindPageContext = func(context.Context, *mygo.WebView, string, mygo.FindOptions) (mygo.FindResult, error) {
		evals <- struct{}{}
		return mygo.FindResult{Matches: 1}, nil
	}
	st.mu.Lock()
	st.findOpen, st.findQuery = true, "needle"
	st.findStops = map[*mygo.WebView]uint64{tab.webView: 0}
	st.mu.Unlock()
	a := &app{settings: defaultUISettings()}
	a.browserScheduleFind(st, mygo.FindOptions{}, 0)
	select {
	case <-evals:
	case <-time.After(2 * time.Second):
		t.Fatal("the search deferred on a zero-epoch cleanup instead of evaluating")
	}
}

// w5l12WaitFirstJob waits for the handoff's first dispatched callback and
// returns a snapshot of every job queued so far, after giving the launcher's
// goroutine a moment to queue the routing callback too.
func w5l12WaitFirstJob(t *testing.T, mu *sync.Mutex, jobs *[]func()) []func() {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(*jobs)
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the offloaded launch never queued its callback")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	queued := slices.Clone(*jobs)
	mu.Unlock()
	return queued
}

// Review #5 finding 1: a browser ticket that went stale while an offloaded
// launch was in flight may never open the built-in fallback, even though the
// router's own guards (store epoch, load, handoff sequence) still pass.
func TestWave5Lane12StaleOffloadedLaunchCannotOpenFallback(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings(), enableAutoProbes: true}
	a.settings.defaultPlayer = "IINA"
	var mu sync.Mutex
	var jobs []func()
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		jobs = append(jobs, fn)
		mu.Unlock()
	}
	launchEntered := make(chan struct{}, 1)
	release := make(chan struct{})
	a.playerExtra().testOffloadedExternalLaunch = func(player.ExternalPlayerKind, string) error {
		launchEntered <- struct{}{}
		<-release
		return errors.New("iina is not installed")
	}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	opened := 0
	a.openPlayerFn = func() {
		opened++
		a.player.loadReqID++
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	select {
	case <-launchEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the offloaded launch never started")
	}
	// The page commits another document (a native Back or an SPA navigation)
	// while the launch is still in flight: the view is unchanged, the ticket is
	// not.
	st.mu.Lock()
	tab.navGen++
	st.mu.Unlock()
	close(release)
	for _, job := range w5l12WaitFirstJob(t, &mu, &jobs) {
		job()
	}
	if opened != 0 {
		t.Fatalf("a stale offloaded launch still opened %d fallback playback(s)", opened)
	}
	if tab.muted {
		t.Fatal("a stale offloaded launch kept the source tab muted")
	}
	if !slices.Equal(muted, []bool{true, false}) {
		t.Fatalf("mute calls = %v, want the automatic mute and its rollback", muted)
	}
}

// Review #5 finding 1: advancing the store epoch must drop the fallback on
// both sides. The browser callback must apply the router's guard too, or it
// opens playback the router would have dropped.
func TestWave5Lane12StoreEpochAdvanceDropsOffloadedFallback(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings(), enableAutoProbes: true}
	a.settings.defaultPlayer = "IINA"
	var mu sync.Mutex
	var jobs []func()
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		jobs = append(jobs, fn)
		mu.Unlock()
	}
	launchEntered := make(chan struct{}, 1)
	release := make(chan struct{})
	a.playerExtra().testOffloadedExternalLaunch = func(player.ExternalPlayerKind, string) error {
		launchEntered <- struct{}{}
		<-release
		return errors.New("iina is not installed")
	}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	opened := 0
	a.openPlayerFn = func() {
		opened++
		a.player.loadReqID++
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	select {
	case <-launchEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the offloaded launch never started")
	}
	// The store was restored while the launch was in flight: the router would
	// drop this fallback.
	a.storeEpoch.Store(1)
	close(release)
	for _, job := range w5l12WaitFirstJob(t, &mu, &jobs) {
		job()
	}
	if opened != 0 {
		t.Fatalf("a fallback with a superseded store epoch opened %d playback(s)", opened)
	}
	if tab.muted {
		t.Fatal("a dropped fallback kept the source tab muted")
	}
	if !slices.Equal(muted, []bool{true, false}) {
		t.Fatalf("mute calls = %v, want the automatic mute and its rollback", muted)
	}
}

// Review #5 finding 2: a success that arrives after its token was removed by a
// manual mute toggle may not clear the ownership of a newer handoff's token.
func TestWave5Lane12OldSuccessKeepsNewerMuteOwnership(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings()}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}

	st.mu.Lock()
	st.browserPlaySeq++
	ticketA := browserPlaybackTicket{
		seq: st.browserPlaySeq, tab: tab, view: tab.webView, viewGen: tab.viewGen,
		navGen: tab.navGen, stopGen: tab.stopGen, hadView: true,
	}
	st.handoffMuteSeq = 1
	ticketA.muteToken = st.handoffMuteSeq
	tab.muted, tab.handoffMuteOwned, tab.handoffMuteGen = true, true, tab.muteGen
	tab.handoffMutePending = map[uint64]struct{}{ticketA.muteToken: {}}
	st.mu.Unlock()

	// The user unmutes by hand, then a newer handoff mutes and takes a token.
	a.browserSetTabMuted(st, tab, false)
	st.mu.Lock()
	tab.muted, tab.handoffMuteOwned, tab.handoffMuteGen = true, true, tab.muteGen
	st.handoffMuteSeq++
	newerToken := st.handoffMuteSeq
	tab.handoffMutePending = map[uint64]struct{}{newerToken: {}}
	st.mu.Unlock()

	// A's delayed success arrives: its token is long gone.
	a.resolveBrowserHandoffMute(st, ticketA, false)
	st.mu.Lock()
	owned := tab.handoffMuteOwned
	_, pending := tab.handoffMutePending[newerToken]
	muted := tab.muted
	st.mu.Unlock()
	if !owned || !pending || !muted {
		t.Fatalf("an old success changed the newer mute: owned=%v pending=%v muted=%v", owned, pending, muted)
	}

	// The newer handoff then fails before playing: the rollback must still work.
	a.resolveBrowserHandoffMute(st, browserPlaybackTicket{
		tab: tab, view: tab.webView, viewGen: tab.viewGen, navGen: tab.navGen,
		stopGen: tab.stopGen, hadView: true, muteToken: newerToken,
	}, true)
	if tab.muted {
		t.Fatal("the newer handoff's failed playback left the tab muted")
	}
}

// Review #5 finding 3: the built-in fallback returns while its load is still
// starting. Only that load's terminal failure may give the page its audio back;
// the open itself must keep the token.
func TestWave5Lane12TerminalFallbackStartupFailureUnmutes(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings(), enableAutoProbes: true}
	a.settings.defaultPlayer = "IINA"
	var mu sync.Mutex
	var jobs []func()
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		jobs = append(jobs, fn)
		mu.Unlock()
	}
	a.playerExtra().testOffloadedExternalLaunch = func(player.ExternalPlayerKind, string) error {
		return errors.New("iina is not installed")
	}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	opened := 0
	a.openPlayerFn = func() {
		opened++
		// The load is accepted and starts loading: no error yet.
		a.player.loadReqID++
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	for _, job := range w5l12WaitFirstJob(t, &mu, &jobs) {
		job()
	}
	if opened != 1 {
		t.Fatalf("built-in fallback opens = %d, want 1", opened)
	}
	if !tab.muted {
		t.Fatal("a fallback that is still loading released the automatic mute")
	}
	// The accepted load fails during startup.
	a.enterTerminalPlaybackFailure("流地址不可用")
	if tab.muted {
		t.Fatal("a terminal fallback startup failure left the source tab muted")
	}
	if !slices.Equal(muted, []bool{true, false}) {
		t.Fatalf("mute calls = %v, want the automatic mute and its rollback", muted)
	}
}

// Review #5 finding 7: a Play the router rejects before invoking the offloaded
// launcher must resolve the offload's mute token immediately, not leave it
// pending forever.
func TestWave5Lane12RejectedOffloadedPlayRestoresAudio(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings(), enableAutoProbes: true}
	a.settings.defaultPlayer = "IINA"
	a.dispatchFn = func(fn func()) { fn() }
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	launches := 0
	a.playerExtra().testOffloadedExternalLaunch = func(player.ExternalPlayerKind, string) error {
		launches++
		return nil
	}
	opened := 0
	a.openPlayerFn = func() { opened++ }

	st.mu.Lock()
	st.browserPlaySeq++
	ticket := browserPlaybackTicket{
		seq: st.browserPlaySeq, tab: tab, view: tab.webView, viewGen: tab.viewGen,
		navGen: tab.navGen, stopGen: tab.stopGen, hadView: true,
	}
	st.mu.Unlock()
	// An untrusted file:// target with remote provenance: the router classifies
	// it as local and refuses it before the launcher runs.
	ch := model.Channel{
		model.KeyURL:     "file:///tmp/clip.mp4",
		model.KeyEntryID: "remote-entry-1",
	}
	a.finishBrowserPlaybackHandoff(st, ticket, ch, nil, true)
	if launches != 0 || opened != 0 {
		t.Fatalf("a rejected Play launched=%d opened=%d, want neither", launches, opened)
	}
	if tab.muted {
		t.Fatal("a synchronously rejected Play left the source tab muted")
	}
	if !slices.Equal(muted, []bool{true, false}) {
		t.Fatalf("mute calls = %v, want the automatic mute and its rollback", muted)
	}
	st.mu.Lock()
	pending := len(tab.handoffMutePending)
	st.mu.Unlock()
	if pending != 0 {
		t.Fatalf("a rejected Play stranded %d pending mute token(s)", pending)
	}
}

// Review #5 finding 3: a fallback load that confirms startup settles the
// handoff token as a success: the tab keeps its mute as plain state, and no
// stale token stays pending for a later failure to pick up.
func TestWave5Lane12ConfirmedFallbackStartupSettlesMute(t *testing.T) {
	w5l12Headless(t)
	a := &app{settings: defaultUISettings(), enableAutoProbes: true}
	a.settings.defaultPlayer = "IINA"
	var mu sync.Mutex
	var jobs []func()
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		jobs = append(jobs, fn)
		mu.Unlock()
	}
	a.playerExtra().testOffloadedExternalLaunch = func(player.ExternalPlayerKind, string) error {
		return errors.New("iina is not installed")
	}
	tab, _ := w5l12LiveTab("https://page.example.test/watch", 1, 1)
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	browserStates.Store(a, st)
	t.Cleanup(func() { browserStates.Delete(a) })
	var muted []bool
	browserSetViewMuted = func(_ *mygo.WebView, value bool) { muted = append(muted, value) }
	a.openPlayerFn = func() {
		a.player.loadReqID++
		// The load attaches and confirms startup inside the open call.
		a.confirmBrowserHandoffLoadStarted(a.player.loadReqID)
	}

	a.browserPlayStream(browser.SniffedStream{URL: "https://cdn.example.test/film.m3u8"})
	for _, job := range w5l12WaitFirstJob(t, &mu, &jobs) {
		job()
	}
	st.mu.Lock()
	pending := len(tab.handoffMutePending)
	owned := tab.handoffMuteOwned
	mutedTab := tab.muted
	st.mu.Unlock()
	if pending != 0 || owned || !mutedTab {
		t.Fatalf("confirmed startup left pending=%d owned=%v muted=%v, want 0/false/true", pending, owned, mutedTab)
	}
	if !slices.Equal(muted, []bool{true}) {
		t.Fatalf("mute calls = %v, want only the automatic mute", muted)
	}
}

// Review #5 finding 9: setBrowserHandoffCookies registers the jar with the
// exact channel identity that captured it, so the handoff's own open claims it
// while a distinct channel sharing the stream URL never does.
func TestWave5Lane12SetHandoffCookiesBindsChannelIdentity(t *testing.T) {
	const streamURL = "https://cdn.example.test/shared.m3u8"
	chA := model.Channel{model.KeyName: "Channel A", model.KeyURL: streamURL}
	chB := model.Channel{model.KeyName: "Channel B", model.KeyURL: streamURL}
	a := &app{}
	jar := newBrowserPlaybackCookieJar(nil)
	a.setBrowserHandoffCookies(chA, jar)
	ex := a.playerExtra()
	if ex.browserCookieRegJar != jar || ex.browserCookieRegIdentity != browserHandoffChannelIdentity(chA) {
		t.Fatal("setBrowserHandoffCookies did not register the jar with its channel identity")
	}
	// A distinct channel sharing the stream URL cannot claim the jar.
	a.claimBrowserHandoffCookiesForOpen(chB)
	if a.browserHandoffCookieJarFor(chB) != nil {
		t.Fatal("a distinct channel sharing the stream URL inherited the handoff jar")
	}
	// The capturing channel still claims its own jar.
	jar2 := newBrowserPlaybackCookieJar(nil)
	a.setBrowserHandoffCookies(chA, jar2)
	a.claimBrowserHandoffCookiesForOpen(chA)
	if a.browserHandoffCookieJarFor(chA) != jar2 {
		t.Fatal("the capturing channel lost its own handoff jar")
	}
}
