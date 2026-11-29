package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/source"
)

func TestRound19StalkerSnapshotHeaderIsolation(t *testing.T) {
	got := make(chan string, 10)
	prior := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Cookie")
		http.Error(w, "fixture stops after observing handshake", http.StatusUnauthorized)
	}))
	defer prior.Close()

	a := newAppWithStore(openMemoryStore(t))
	st := &model.Config{
		ID:        "stalker",
		Type:      model.ConfigTypeStalker,
		RemoteURL: prior.URL + "/portal.php",
		Password:  "00:1A:79:00:00:AA",
	}
	st.SetDirectProxy(true)
	if err := a.saveAndActivateConfig(st, true); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{model.KeyName: "History fixture", model.KeyStalkerCmd: "ffmpeg channel/1"}
	a.recordRecentlyPlayed(st.ID, ch)
	history := a.recentPlayed[0]

	current := cloneConfig(a.findConfigByID(st.ID))
	current.RemoteURL = "http://current.test/portal.php"
	current.Headers = map[string]string{"Cookie": "portal_session=synthetic-new-portal"}
	if err := a.saveAndActivateConfig(current, true); err != nil {
		t.Fatal(err)
	}

	a.disableVideoOpen = true
	a.openChannelInPlayerFromConfig(history.ConfigID, history.Channel, []model.Channel{history.Channel}, 0)
	work := make(chan func(), 10)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.castToDLNADeviceAsync(dlna.Device{})
	select {
	case h := <-got:
		if strings.Contains(h, "portal_session=synthetic-new-portal") {
			t.Fatalf("old portal received current config's cookie: %q", h)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Stalker handshake")
	}
	select {
	case fn := <-work:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("cast did not finish")
	}
}

func TestRound19DeepLinkGlobalHeaderIsolation(t *testing.T) {
	received := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case received <- r.Header.Get("Authorization"):
		default:
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nsegment.ts\n")
	}))
	defer upstream.Close()

	a := newAppWithStore(openMemoryStore(t))
	defer a.shutdown()
	defer a.closePlayerSession()
	a.enableAutoProbes = true
	// Use System-first ("自动 1") so the fixture tests HLS preflight header isolation
	// without spawning an FFmpeg transmuxer against the synthetic segment.ts playlist.
	a.settings.defaultPlayer = "自动 1"
	a.settings.enableEPG = false
	a.settings.hlsVariantPreselect = true
	a.settings.useSystemHTTPProxy = false
	a.settings.customHTTPHeaders = "Authorization: Bearer synthetic-global-fixture"
	work := make(chan func(), 2)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.handleDeepLink("kankan://play?url=" + url.QueryEscape(upstream.URL+"/live.m3u8"))

	select {
	case got := <-received:
		if got != "" {
			t.Fatalf("deep-link origin received global Authorization %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no playback preflight")
	}
	select {
	case fn := <-work:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("no player completion")
	}
}

func TestRound19EPGSystemProxyBypassCacheIsolation(t *testing.T) {
	const xmlTemplate = `<?xml version="1.0"?><tv><channel id="c"><display-name>News</display-name></channel><programme start="20261128000000 +0800" stop="20261128235900 +0800" channel="c"><title>%s</title></programme></tv>`
	serve := func(title string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, xmlTemplate, title)
		}))
	}
	direct, proxy := serve("Direct"), serve("Proxy")
	defer direct.Close()
	defer proxy.Close()

	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(key, "")
	}
	t.Setenv("HTTP_PROXY", proxy.URL)

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "guide.test:80" {
			addr = direct.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr.Proxy = source.SystemProxyDynamic
	defer tr.CloseIdleConnections()

	a := newAppWithStore(openMemoryStore(t))
	defer a.shutdown()
	// Source clients share a pooled transport cloned once at package init, so a
	// later http.DefaultTransport swap never reaches them; hand the app this
	// test's transport directly (same dynamic system-proxy policy, fake dialer).
	a.httpClient = &http.Client{Transport: tr}
	a.settings.useSystemHTTPProxy = true
	a.epgMgr = epg.NewManager(t.TempDir(), time.Hour)
	ch := model.Channel{model.KeyName: "News", model.KeyTvgID: "c", model.KeyURL: "http://stream.test/live"}
	cfg := &model.Config{ID: "guide", Title: "Guide", Type: model.ConfigTypeRemote, EPGURL: "http://guide.test/guide.xml", Channels: []model.Channel{ch}}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	a.player.configID = cfg.ID
	a.player.channel = ch

	load := func() string {
		work := make(chan func(), 1)
		a.dispatchFn = func(fn func()) { work <- fn }
		a.loadPlayerEPGAsync()
		select {
		case f := <-work:
			f()
		case <-time.After(5 * time.Second):
			t.Fatal("EPG timed out")
		}
		if a.player.epgResult == nil || len(a.player.epgResult.Programs) != 1 {
			t.Fatalf("unexpected lookup: %+v", a.player.epgResult)
		}
		return a.player.epgResult.Programs[0].Title
	}
	if title := load(); title != "Proxy" {
		t.Fatalf("initial guide %q, want Proxy", title)
	}
	t.Setenv("NO_PROXY", "guide.test")
	if title := load(); title != "Direct" {
		t.Fatalf("guide after NO_PROXY change=%q, cached=%v", title, a.player.epgResult.Attempts[0].FromCache)
	}
}

func TestRound19StalkerPathCaseLegacyHistoryLANStaleCallbackAndUNCRoundTrip(t *testing.T) {
	// 1. Stalker portal URL path case stays distinct.
	a := newAppWithStore(openMemoryStore(t))
	ch := model.Channel{model.KeyName: "News", model.KeyStalkerCmd: "ffmpeg channel/1"}
	aCfg := &model.Config{ID: "upper", Type: model.ConfigTypeStalker, RemoteURL: "http://portal.test/Upper/portal.php"}
	bCfg := &model.Config{ID: "lower", Type: model.ConfigTypeStalker, RemoteURL: "http://portal.test/upper/portal.php"}
	_ = a.saveAndActivateConfig(aCfg, true)
	_ = a.saveAndActivateConfig(bCfg, false)
	if err := a.toggleFavoriteFromConfig(aCfg, ch); err != nil {
		t.Fatal(err)
	}
	if a.isChannelFavorited(bCfg, ch) {
		t.Fatal("portal B marked favorited after only portal A was starred")
	}
	if err := a.toggleFavoriteFromConfig(bCfg, ch); err != nil {
		t.Fatal(err)
	}
	a.recordRecentlyPlayed(aCfg.ID, ch)
	a.recordRecentlyPlayed(bCfg.ID, ch)
	if len(a.favorites) != 2 || len(a.recentPlayed) != 2 {
		t.Fatalf("expected 2 favorites and 2 recent entries, got fav=%d rec=%d", len(a.favorites), len(a.recentPlayed))
	}

	// 2. Legacy unscoped opaque Stalker history row upgrades in place on replay.
	aLeg := newAppWithStore(openMemoryStore(t))
	sCfg := &model.Config{ID: "s", Type: model.ConfigTypeStalker, RemoteURL: "http://portal.test/portal.php"}
	_ = aLeg.saveAndActivateConfig(sCfg, true)
	legCh := model.Channel{model.KeyName: "Legacy fixture", model.KeyStalkerCmd: "ffmpeg channel/1"}
	if err := aLeg.store.RecordRecentlyPlayed(sCfg.ID, legCh, 10); err != nil {
		t.Fatal(err)
	}
	aLeg.recordRecentlyPlayed(sCfg.ID, legCh)
	if len(aLeg.recentPlayed) != 1 {
		t.Fatalf("replay retained duplicate legacy history row: len=%d", len(aLeg.recentPlayed))
	}

	// 3. Stale LAN confirmation callback from earlier session cannot clear active confirmation guard.
	aLAN := newAppWithStore(openMemoryStore(t))
	work := make(chan func(), 10)
	aLAN.dispatchFn = func(fn func()) { work <- fn }
	defer aLAN.stopLANUploadServer()
	submit := func(title string) {
		req, err := http.NewRequest(http.MethodPost, aLAN.lanServer.UploadURL(), strings.NewReader("title="+title+"&content=Group%2C%23genre%23%0ANews%2Chttp%3A%2F%2Ffixture.test%2Flive"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		_, port, _ := net.SplitHostPort(req.URL.Host)
		req.URL.Host = net.JoinHostPort("127.0.0.1", port)
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	getWork := func() func() {
		select {
		case fn := <-work:
			return fn
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for save callback")
			return nil
		}
	}
	aLAN.openLANUploadModal()
	submit("First")
	aLAN.confirmPendingLANUpload()
	oldDone := getWork()
	aLAN.stopLANUploadServer()
	aLAN.openLANUploadModal()
	submit("Second")
	aLAN.confirmPendingLANUpload()
	newDone := getWork()
	if !aLAN.lanConfirmBusy {
		t.Fatal("second confirmation must be busy")
	}
	oldDone()
	if !aLAN.lanConfirmBusy {
		t.Fatalf("stale callback cleared second confirmation guard: status=%q", aLAN.lanStatus)
	}
	aLAN.discardPendingLANUpload()
	if len(aLAN.lanPendingQueue) != 1 {
		t.Fatalf("discard removed in-flight second upload: remaining=%d", len(aLAN.lanPendingQueue))
	}
	newDone()
	if len(aLAN.configs) != 2 || aLAN.lanConfirmBusy {
		t.Fatalf("expected 2 configs and busy=false, got configs=%d busy=%v", len(aLAN.configs), aLAN.lanConfirmBusy)
	}

	// 4. UNC file:// URL round trip preserves server host.
	const original = `\\nas\media\demo.mp4`
	u := filePathToURL(original)
	if u != "file://nas/media/demo.mp4" {
		t.Fatalf("unexpected UNC URL: %q", u)
	}
	got, ok := fileURLToLocalPath(u)
	want := original
	if runtime.GOOS != "windows" {
		want = "//nas/media/demo.mp4"
	}
	if !ok || got != want {
		t.Fatalf("UNC round trip %q -> %q -> %q, want %q", original, u, got, want)
	}
}
