package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/player"
)

const round36XtreamPath = "/live/demo-a/demo-b/101.ts"

func TestRound36URLOnlyXtreamAlternatePlaybackAndSnapshots(t *testing.T) {
	var liveHits, catchupHits, proxyHits atomic.Int32
	serveStream := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\ndemo-b.ts\n")
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Demo"); got != "" {
			t.Errorf("detached stream received X-Demo = %q", got)
		}
		switch r.URL.Path {
		case round36XtreamPath:
			liveHits.Add(1)
		case "/demo-b.m3u8":
			catchupHits.Add(1)
		default:
			t.Errorf("unexpected direct request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		serveStream(w)
	}))
	defer origin.Close()

	proxy := round35Proxy(t, "demo-b", func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.URL.Path != round36XtreamPath || r.Header.Get("X-Demo") != "sample-header" {
			t.Errorf("unexpected proxy request: %s, X-Demo = %q", r.URL, r.Header.Get("X-Demo"))
		}
		serveStream(w)
	})
	route := model.Channel{model.KeyName: "demo-b", model.KeyURL: origin.URL + round36XtreamPath}
	primary := model.Channel{model.KeyName: "demo-a", model.KeyURL: origin.URL + "/demo-a.m3u8"}
	primary.SetSubChannels([]model.Channel{route})
	headers := map[string]string{"X-Demo": "sample-header"}
	merge := &model.Config{
		ID: "demo-a", Type: model.ConfigTypeMerge, Channels: []model.Channel{primary},
		Headers: headers, ProxyID: proxy.ID, Catchup: "default", CatchupSource: origin.URL + "/demo-a.m3u8",
	}
	remote := &model.Config{
		ID: "demo-b", Type: model.ConfigTypeRemote, Channels: []model.Channel{route},
		Headers: headers, ProxyID: proxy.ID, Catchup: "default", CatchupSource: origin.URL + "/demo-b.m3u8",
	}
	a := newTestAppWithStore(t)
	t.Cleanup(a.closePlayerSession)
	a.configs = []*model.Config{merge, remote}
	a.userProxies = []model.UserProxy{proxy}
	a.settings.useSystemHTTPProxy = false
	a.settings.enableEPG = false
	a.settings.defaultPlayer = "系统播放器"
	a.settings.hlsVariantPreselect = true
	a.enableAutoProbes = true
	work := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { work <- fn }
	awaitPlayback := func() {
		t.Helper()
		for a.player.loading {
			round23Await(t, work)()
		}
	}
	assertDetached := func() {
		t.Helper()
		ch := a.activeRouteChannel()
		cfg := a.findConfigByID(a.player.configID)
		if ch.URL() != route.URL() || a.canLaunchExternalWithProxy(cfg, ch) != nil || a.externalLaunchHeaderError(cfg, ch) != nil {
			t.Fatalf("detached route blocked external launch: %v", ch)
		}
	}
	playAlternate := func(open func()) {
		t.Helper()
		before := liveHits.Load()
		a.disableVideoOpen = true
		open()
		a.disableVideoOpen = false
		drawer := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 360, 240)
		if err := drawer.Click("切换"); err != nil {
			t.Fatal(err)
		}
		awaitPlayback()
		if a.player.activeRoute != 1 || liveHits.Load() <= before || proxyHits.Load() != 0 {
			t.Fatalf("route=%d, direct=%d, proxy=%d, error=%q", a.player.activeRoute, liveHits.Load()-before, proxyHits.Load(), a.player.loadErr)
		}
		assertDetached()
	}
	playAlternate(func() { a.openChannelInPlayerFromConfig(merge.ID, primary, merge.Channels, 0) })

	start := time.Now().Add(-2 * time.Hour).Truncate(time.Hour)
	program := epg.Programme{Title: "demo-a", Start: start, Stop: start.Add(time.Hour)}
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{program}}
	drawer := ui.NewTester(func(c *ui.Context) { a.renderPlayerEPGDrawer(c) }, 440, 300)
	if _, ok := drawer.AccessByRole(ui.RoleButton, "回看"); ok {
		t.Fatal("EPG drawer offered the Merge catchup template on the detached route")
	}
	a.startCatchupPlayback(program)
	if a.player.lookback != nil || proxyHits.Load() != 0 {
		t.Fatal("detached route started playback with the Merge catchup template")
	}
	route[model.KeyCatchupSource] = origin.URL + "/demo-b.m3u8"
	a.player.channel.SetSubChannels([]model.Channel{route})
	a.startCatchupPlayback(program)
	awaitPlayback()
	if a.player.lookback == nil || catchupHits.Load() == 0 || proxyHits.Load() != 0 {
		t.Fatalf("catchup requests: direct=%d, proxy=%d, error=%q", catchupHits.Load(), proxyHits.Load(), a.player.loadErr)
	}
	// An unsupported kind exercises the actual launch gates without opening an external app.
	a.launchCurrentInExternal(player.ExternalPlayerKind("demo-a"))
	if got := a.pendingToasts[len(a.pendingToasts)-1].Title; !strings.Contains(got, "不支持的外部播放器") {
		t.Fatalf("catchup handoff stopped at a request policy gate: %s", got)
	}

	if err := a.toggleFavoriteFromConfig(merge, primary); err != nil {
		t.Fatal(err)
	}
	recent, err := a.store.ListRecentlyPlayed(10)
	if err != nil || len(recent) != 1 || recent[0].ConfigID != merge.ID {
		t.Fatalf("Recently Played = %v, error=%v", recent, err)
	}
	favorites, err := a.store.ListFavorites()
	if err != nil || len(favorites) != 1 {
		t.Fatalf("Favorites = %v, error=%v", favorites, err)
	}
	assertSnapshot := func(ch model.Channel) {
		t.Helper()
		routes := ch.SubChannels()
		if len(routes) != 1 || routes[0].URL() != route.URL() {
			t.Fatalf("snapshot routes = %v", routes)
		}
		for _, key := range []string{model.KeyHTTPHeader, model.KeySourceProxyID, model.KeySourceDirectProxy,
			model.KeyHTTPProxy, model.KeySOCKS5Proxy, model.KeyStreamID, model.KeyXtreamServer, model.KeyXtreamUser, model.KeyXtreamPass} {
			if routes[0][key] != "" {
				t.Errorf("snapshot route has unexpected %s = %q", key, routes[0][key])
			}
		}
	}
	rec, favorite := recent[0], favorites[0].Channel
	assertSnapshot(rec.Channel)
	assertSnapshot(favorite)
	playAlternate(func() {
		a.openChannelInPlayerWithPlaylistConfigIDs(rec.ConfigID, rec.Channel, []model.Channel{rec.Channel}, []string{rec.ConfigID}, 0)
	})
	playAlternate(func() { a.openChannelInPlayerFromConfig("", favorite, []model.Channel{favorite}, 0) })

	out := filepath.Join(t.TempDir(), "demo-a.m3u")
	a.testSaveM3UDialog = func(mygo.SaveDialogOptions) (string, error) { return out, nil }
	a.exportFavoritesM3UAsync()
	round23Await(t, work)()
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := m3u.ParseString(string(raw))
	if err != nil || len(parsed.Channels) != 1 {
		t.Fatalf("exported Favorites = %s, error=%v", raw, err)
	}
	assertSnapshot(parsed.Channels[0])

	before := liveHits.Load()
	a.openChannelInPlayerFromConfig(remote.ID, route, remote.Channels, 0)
	awaitPlayback()
	if liveHits.Load() != before || proxyHits.Load() == 0 {
		t.Fatalf("Remote M3U made %d direct and %d proxied requests", liveHits.Load()-before, proxyHits.Load())
	}
	if a.canLaunchExternalWithProxy(remote, route) == nil || a.externalLaunchHeaderError(remote, route) == nil {
		t.Fatal("Remote M3U lost its request policy for external players")
	}
}

func TestRound36LegacyXtreamEPGAccountAndTransport(t *testing.T) {
	for _, tc := range []struct {
		name       string
		streamID   string
		wrongOwner bool
		ambiguous  bool
	}{
		{name: "same origin and different account", streamID: "101", wrongOwner: true},
		{name: "same origin and different account without stream ID", wrongOwner: true},
		{name: "matching account on different media port", streamID: "101"},
		{name: "matching account on different media port without stream ID"},
		{name: "ambiguous cross-host accounts", ambiguous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var direct, proxied atomic.Int32
			serveUnexpected := func(w http.ResponseWriter, r *http.Request) {
				direct.Add(1)
				t.Errorf("unexpected direct EPG request: %s", r.URL)
				http.NotFound(w, r)
			}
			api := httptest.NewServer(http.HandlerFunc(serveUnexpected))
			defer api.Close()
			media := httptest.NewServer(http.HandlerFunc(serveUnexpected))
			defer media.Close()

			proxy := round35Proxy(t, "demo-b", func(w http.ResponseWriter, r *http.Request) {
				proxied.Add(1)
				query := r.URL.Query()
				if r.URL.Host != api.Listener.Addr().String() || r.URL.Path != "/player_api.php" ||
					query.Get("username") != "demo-a" || query.Get("password") != "demo-b" ||
					query.Get("stream_id") != "101" || r.Header.Get("X-Route") != "sample-header" ||
					r.Header.Get("X-Demo") != "" {
					t.Errorf("EPG request = %s, headers = %v", r.URL, r.Header)
				}
				_, _ = io.WriteString(w, `{"epg_listings":[{"start":"2026-11-28 10:00:00","end":"2026-11-28 11:00:00","title":"demo-a"}]}`)
			})
			route := model.Channel{model.KeyName: "demo-b", model.KeyURL: media.URL + round36XtreamPath}
			if tc.streamID != "" {
				route[model.KeyStreamID] = tc.streamID
			}
			owner := &model.Config{
				ID: "demo-b", Type: model.ConfigTypeXtream, RemoteURL: api.URL, Username: " demo-a ", Password: " demo-b ",
				ProxyID: proxy.ID, Headers: map[string]string{"X-Route": "sample-header"},
			}
			switch {
			case tc.wrongOwner:
				owner.RemoteURL, owner.Password, owner.ProxyID = media.URL, "demo-c", ""
				// Even an exact channel match cannot override URL credentials.
				owner.Channels = []model.Channel{route.Clone()}
			case tc.ambiguous:
				route[model.KeyURL] = "http://media.test" + round36XtreamPath
			}
			primary := model.Channel{model.KeyName: "demo-a", model.KeyURL: round34Primary}
			primary.SetSubChannels([]model.Channel{route})
			merge := &model.Config{
				ID: "demo-a", Type: model.ConfigTypeMerge, MergeSourceIDs: []string{"demo-deleted", owner.ID},
				Channels: []model.Channel{primary}, Headers: map[string]string{"X-Demo": "sample-header"},
			}
			work := make(chan func(), 4)
			a := &app{dispatchFn: func(fn func()) { work <- fn }, disableVideoOpen: true,
				epgMgr: epg.NewManager(t.TempDir(), time.Hour)}
			t.Cleanup(a.closePlayerSession)
			a.configs = []*model.Config{merge, owner}
			a.userProxies = []model.UserProxy{proxy}
			a.settings.enableEPG = true
			if tc.ambiguous {
				other := shallowCloneConfig(owner)
				other.ID, other.RemoteURL = "demo-c", "http://guide.test"
				a.configs = append(a.configs, other)
				merge.MergeSourceIDs = append(merge.MergeSourceIDs, other.ID)
			}

			a.openChannelInPlayerFromConfig(merge.ID, primary, merge.Channels, 0)
			drawer := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 360, 240)
			if err := drawer.Click("切换"); err != nil {
				t.Fatal(err)
			}
			a.loadPlayerEPGAsync()
			if a.player.epgLoading {
				round23Await(t, work)()
			}
			result := a.player.epgResult
			if tc.wrongOwner || tc.ambiguous {
				if direct.Load() != 0 || proxied.Load() != 0 || result == nil || len(result.Attempts) != 0 {
					t.Fatalf("unmatched EPG: direct=%d proxy=%d result=%+v", direct.Load(), proxied.Load(), result)
				}
			} else if proxied.Load() != 1 || direct.Load() != 0 || result == nil ||
				len(result.Programs) != 1 || result.Programs[0].Title != "demo-a" {
				t.Fatalf("matching EPG: direct=%d proxy=%d result=%+v", direct.Load(), proxied.Load(), result)
			}
			if a.activeRouteChannel()[model.KeyStreamID] != tc.streamID {
				t.Fatal("EPG lookup mutated the saved route")
			}
		})
	}
}

func TestRound36LegacyXtreamOwnerPriority(t *testing.T) {
	ch := model.Channel{model.KeyURL: "http://127.0.0.1:8080" + round36XtreamPath}
	newOwner := func(id, server string) *model.Config {
		return &model.Config{ID: id, Type: model.ConfigTypeXtream, RemoteURL: server, Username: "demo-a", Password: "demo-b"}
	}
	origin := newOwner("demo-a", "http://127.0.0.1:8080")
	host := newOwner("demo-b", "http://127.0.0.1:8081")
	other := newOwner("demo-c", "http://guide.test")
	a := &app{configs: []*model.Config{origin, host, other}}
	assertOwner := func(want *model.Config, ids ...string) {
		t.Helper()
		merge := &model.Config{MergeSourceIDs: ids}
		if got := a.findLegacyXtreamOwner(merge, ch); got != want {
			t.Errorf("owner among %v = %p, want %p", ids, got, want)
		}
	}
	assertOwner(other, other.ID, other.ID)
	assertOwner(host, other.ID, host.ID)
	assertOwner(origin, other.ID, host.ID, origin.ID)
	other.Channels = []model.Channel{ch.Clone()}
	assertOwner(other, origin.ID, host.ID, other.ID)
	other.Channels = nil
	host.RemoteURL = "http://127.0.0.1:8082"
	origin.RemoteURL = "http://127.0.0.1:8081"
	assertOwner(nil, origin.ID, host.ID, other.ID)

	ch = model.Channel{model.KeyURL: "http://127.0.0.1:8081/demo-a.ts", model.KeyStreamID: "101", model.KeyChannelKey: "demo-a"}
	host.RemoteURL = origin.RemoteURL
	assertOwner(origin, origin.ID)
	assertOwner(nil, origin.ID, host.ID)
	other.Channels = []model.Channel{{model.KeyURL: "http://guide.test/demo-b.ts", model.KeyStreamID: "101", model.KeyChannelKey: ch.Key()}}
	assertOwner(other, origin.ID, host.ID, other.ID)
	host.Channels = []model.Channel{{model.KeyURL: ch.URL()}}
	assertOwner(host, origin.ID, other.ID, host.ID)
}

func TestRound36RedirectingMergeGuideCacheFollowsProxyPolicy(t *testing.T) {
	// The direct proxy policy (merge.SetDirectProxy / NO_PROXY) fetches through
	// source's process-wide pooled transport, which this test cannot re-dial:
	// Round 58 pools one transport per proxy policy and an earlier test in the
	// suite may already have created the "direct" one with the real dialer. So
	// the guide host is 0.0.0.0 instead of a fake DNS name: the kernel routes a
	// direct dial of it to loopback, where the fixture listens, and
	// isLoopbackHost() does not treat it as loopback, so the environment proxy
	// and NO_PROXY apply exactly as they would for a real remote host.
	directLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct guide: %v", err)
	}
	_, directPort, err := net.SplitHostPort(directLn.Addr().String())
	if err != nil {
		t.Fatalf("direct guide address: %v", err)
	}
	guideHost := "0.0.0.0:" + directPort
	guideURL := "http://" + guideHost + "/demo-a.xml"
	var directHits, proxyHits, redirectHits atomic.Int32
	serveGuide := func(title string, hits *atomic.Int32) *httptest.Server {
		return httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.Host != guideHost || r.URL.Path != "/demo-a.xml" {
				t.Errorf("unexpected guide request: %s %s", r.Host, r.URL)
			}
			_, _ = fmt.Fprintf(w, `<tv><channel id="demo-a"><display-name>demo-a</display-name></channel>
<programme channel="demo-a" start="20261128100000 +0000" stop="20261128110000 +0000"><title>%s</title></programme></tv>`, title)
		}))
	}
	direct := serveGuide("demo-a", &directHits)
	direct.Listener = directLn
	direct.Start()
	defer direct.Close()
	proxy := serveGuide("demo-b", &proxyHits)
	proxy.Start()
	defer proxy.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		http.Redirect(w, r, guideURL, http.StatusFound)
	}))
	defer redirect.Close()

	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(key, "")
	}
	t.Setenv("HTTP_PROXY", proxy.URL)

	ch := model.Channel{model.KeyURL: "http://127.0.0.1" + round36XtreamPath, model.KeyTvgID: "demo-a"}
	merge := &model.Config{ID: "demo-a", Type: model.ConfigTypeMerge, EPGURL: redirect.URL + "/demo-a.xml"}
	work := make(chan func(), 4)
	baseTransport := &http.Transport{}
	t.Cleanup(baseTransport.CloseIdleConnections)
	a := &app{configs: []*model.Config{merge}, disableVideoOpen: true,
		dispatchFn: func(fn func()) { work <- fn }, epgMgr: epg.NewManager(t.TempDir(), time.Hour),
		// The system-proxy phases clone this client's transport and install the
		// captured env proxy policy themselves (see loadPlayerEPGAsync); the
		// direct phases use source's pooled "direct" transport.
		httpClient: &http.Client{Transport: baseTransport}}
	t.Cleanup(a.closePlayerSession)
	a.settings.enableEPG = true
	a.settings.useSystemHTTPProxy = true
	a.openChannelInPlayerFromConfig(merge.ID, ch, []model.Channel{ch}, 0)

	refresh := func(title string, cached bool) {
		t.Helper()
		a.loadPlayerEPGAsync()
		round23Await(t, work)()
		got := a.player.epgResult
		if got == nil || len(got.Programs) != 1 || got.Programs[0].Title != title ||
			len(got.Attempts) != 1 || got.Attempts[0].FromCache != cached {
			t.Fatalf("guide lookup = %+v, want title=%s, cached=%t", got, title, cached)
		}
	}
	refresh("demo-b", false)
	refresh("demo-b", true)
	merge.SetDirectProxy(true)
	refresh("demo-a", false)
	refresh("demo-a", true)
	merge.SetDirectProxy(false)
	refresh("demo-b", true)
	guideIP, _, _ := net.SplitHostPort(guideHost)
	t.Setenv("NO_PROXY", guideIP)
	refresh("demo-a", false)
	refresh("demo-a", true)
	if redirectHits.Load() != 3 || directHits.Load() != 2 || proxyHits.Load() != 1 {
		t.Fatalf("requests: redirect=%d direct=%d proxy=%d", redirectHits.Load(), directHits.Load(), proxyHits.Load())
	}
}

const round36Duration = 2 * time.Minute

func round36SaveCheckpoint(t *testing.T, a *app, id, kind string, pos time.Duration) {
	t.Helper()
	if err := a.store.SavePlaybackProgress(model.PlaybackProgress{
		ID: id, Kind: kind, PositionSec: pos.Seconds(), DurationSec: round36Duration.Seconds(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func round36AssertResume(t *testing.T, a *app, want time.Duration) {
	t.Helper()
	if a.player.resumeSec != want.Seconds() {
		id, _ := a.currentPlaybackProgressID()
		t.Fatalf("resume on %q = %.1fs, want %v", id, a.player.resumeSec, want)
	}
}

func round36AssertAttachedResume(t *testing.T, a *app, target string, want time.Duration) {
	t.Helper()
	round36AssertResume(t, a, want)
	round35AttachVideo(t, a, target)
	a.player.video.Pause()
	a.player.video.Seek(0)
	a.player.lastSavedProgAt = time.Now()
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
	view.Frame()
	if got := a.player.video.Position(); !a.player.appliedResume || got != want {
		t.Fatalf("attached video position = %v, resume applied = %t, want %v", got, a.player.appliedResume, want)
	}
}

func TestRound36CatchupTransitionsSaveProgress(t *testing.T) {
	a := &app{store: openMemoryStore(t), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	a.settings.recordPlaybackProgress = true
	a.settings.clearVideoOnSwitch = true
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.mp4",
		model.KeyCatchupSource: "http://127.0.0.1/demo-b.mp4?utc={utc}"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	start := time.Unix(1795860000, 0)
	programA := epg.Programme{Title: "demo-a", Start: start, Stop: start.Add(time.Hour)}
	programB := epg.Programme{Title: "demo-b", Start: programA.Stop, Stop: programA.Stop.Add(time.Hour)}

	// Switching from a finite live route must save its own checkpoint.
	round35AttachVideo(t, a, ch.URL())
	a.seekPlayerTo(20*time.Second, round36Duration)
	a.startCatchupPlayback(programA)
	id, kind := a.currentPlaybackProgressID()
	if kind != "catchup" || !strings.HasPrefix(id, "catchup:") {
		t.Fatalf("catchup checkpoint identity = %q/%q", id, kind)
	}
	round36SaveCheckpoint(t, a, id, kind, 10*time.Second)
	a.exitCatchupToLive()
	round36AssertResume(t, a, 20*time.Second)

	a.startCatchupPlayback(programA)
	round36AssertAttachedResume(t, a, a.player.lookback.CatchupURL, 10*time.Second)
	a.seekPlayerTo(35*time.Second, round36Duration)
	a.exitCatchupToLive()
	round36AssertResume(t, a, 20*time.Second)
	a.startCatchupPlayback(programA)
	round36AssertAttachedResume(t, a, a.player.lookback.CatchupURL, 35*time.Second)
	a.seekPlayerTo(50*time.Second, round36Duration)
	a.startCatchupPlayback(programB)
	round36AssertResume(t, a, 0)
	a.startCatchupPlayback(programA)
	round36AssertResume(t, a, 50*time.Second)
}

func TestRound36RouteSwitchAndRestartSaveProgress(t *testing.T) {
	a := &app{store: openMemoryStore(t), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	a.settings.recordPlaybackProgress = true
	a.settings.clearVideoOnSwitch = true
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a.mp4"}
	ch.SetSubChannels([]model.Channel{{model.KeyName: "demo-b", model.KeyURL: "http://127.0.0.1/demo-b.mp4"}})
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	alternate := ch.SubChannels()[0].URL()
	round36SaveCheckpoint(t, a, "net:"+ch.URL(), "network", 15*time.Second)
	round36SaveCheckpoint(t, a, "net:"+alternate, "network", 10*time.Second)
	drawer := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 360, 240)
	switchRoute := func(url string, resume time.Duration) {
		t.Helper()
		if err := drawer.Click("切换"); err != nil {
			t.Fatal(err)
		}
		if got := a.activePlayerURL(); got != url {
			t.Fatalf("active URL = %s, want %s", got, url)
		}
		round36AssertResume(t, a, resume)
	}

	switchRoute(alternate, 10*time.Second)
	round36AssertAttachedResume(t, a, alternate, 10*time.Second)
	a.seekPlayerTo(35*time.Second, round36Duration)
	switchRoute(ch.URL(), 15*time.Second)
	switchRoute(alternate, 35*time.Second)

	round36AssertAttachedResume(t, a, alternate, 35*time.Second)
	a.seekPlayerTo(40*time.Second, round36Duration)
	a.restartPlayerPlayback()
	round36AssertResume(t, a, 40*time.Second)

	drawer.Frame()
	switchRoute(ch.URL(), 15*time.Second)
	round35AttachVideo(t, a, ch.URL())
	a.seekPlayerTo(50*time.Second, round36Duration)
	a.handlePlaybackFailure(a.player.loadReqID)
	if a.activePlayerURL() != alternate {
		t.Fatal("failure did not switch to the alternate route")
	}
	round36AssertResume(t, a, 40*time.Second)
	drawer.Frame()
	switchRoute(ch.URL(), 50*time.Second)
}

func TestRound36DLNALocalControlsAndQueuedSOAPStayInSync(t *testing.T) {
	type heldCommand struct {
		entered, release chan struct{}
	}
	var hold atomic.Pointer[heldCommand]
	work := make(chan func(), 8)
	a := &app{disableVideoOpen: true, dispatchFn: func(fn func()) { work <- fn }}
	a.settings.language = "简体中文"
	a.dlnaRecv = &dlna.Receiver{
		ListenAddr: "127.0.0.1:0", DisableSSDP: true,
		PositionProvider: func() (time.Duration, time.Duration) {
			if cmd := hold.Swap(nil); cmd != nil {
				close(cmd.entered)
				<-cmd.release
			}
			pos, dur := time.Duration(a.dlnaPosNano.Load()), time.Duration(a.dlnaDurNano.Load())
			if pos == 0 && !a.dlnaPosKnown.Load() {
				pos = -1
			}
			return pos, dur
		},
	}
	a.startDLNAReceiver()
	t.Cleanup(a.stopDLNAReceiver)
	if !a.dlnaRecvRunning {
		t.Fatal(a.dlnaRecvErr)
	}
	control := "http://" + a.dlnaRecvAddr + "/AVTransport/control"
	rendering := strings.Replace(control, "/AVTransport/", "/RenderingControl/", 1)
	client := dlna.NewClient(nil)
	round35RunSOAP(t, work, client.SetAVTransportURI(t.Context(), control, round27MediaURL, "demo-a"))
	round35RunSOAP(t, work, client.Play(t.Context(), control))
	round35AttachVideo(t, a, round27MediaURL)
	a.player.video.Pause()
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)

	overlap := func(local func(), remote func(context.Context) error, seq func() uint64) {
		t.Helper()
		cmd := &heldCommand{make(chan struct{}), make(chan struct{})}
		release := sync.OnceFunc(func() { close(cmd.release) })
		defer release()
		hold.Store(cmd)
		heldDone := make(chan error, 1)
		go func() {
			_, err := client.GetPositionInfo(t.Context(), control)
			heldDone <- err
		}()
		round23Await(t, cmd.entered)
		requestSent := make(chan struct{})
		wrote := sync.OnceFunc(func() { close(requestSent) })
		remoteCtx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			WroteRequest: func(httptrace.WroteRequestInfo) { wrote() },
		})
		remoteDone := make(chan error, 1)
		go func() { remoteDone <- remote(remoteCtx) }()
		round23Await(t, requestSent)
		a.dlnaPositionMu.Lock()
		before := seq()
		a.dlnaPositionMu.Unlock()
		observed := make(chan uint64, 1)
		// Give both operations a chance to reach the held receiver command.
		time.AfterFunc(25*time.Millisecond, func() {
			a.dlnaPositionMu.Lock()
			observed <- seq()
			a.dlnaPositionMu.Unlock()
			release()
		})
		local()
		if got := round23Await(t, observed); got != before {
			t.Errorf("local command changed the sequence while SOAP held the receiver lock: %d -> %d", before, got)
		}
		if err := round23Await(t, heldDone); err != nil {
			t.Fatal(err)
		}
		if err := round23Await(t, remoteDone); err != nil {
			t.Fatal(err)
		}
		round23Await(t, work)()
		a.dlnaPositionMu.Lock()
		after := seq()
		a.dlnaPositionMu.Unlock()
		if after != before+2 {
			t.Errorf("local and SOAP commands advanced the sequence by %d, want 2", after-before)
		}
	}

	for i := range 3 {
		round35RunSOAP(t, work, client.SetVolume(t.Context(), rendering, 45))
		overlap(func() { round35SetVolume(t, view, 0.78) },
			func(ctx context.Context) error { return client.SetVolume(ctx, rendering, 25) },
			func() uint64 { return a.dlnaVolumeSeq })
		volume := a.player.volume
		volumePct := int(volume*100 + 0.5)
		if volumePct != 78 && volumePct != 25 {
			t.Fatalf("queued volume round %d ended at %v", i, volume)
		}
		round35AssertAudio(t, a, volume, a.player.muted)
		round34AssertRenderingSOAP(t, rendering, "Volume", volumePct)

		desiredMute := !a.player.muted
		overlap(func() {
			if err := view.Click("静音"); err != nil {
				t.Fatal(err)
			}
		}, func(ctx context.Context) error { return client.SetMute(ctx, rendering, !desiredMute) },
			func() uint64 { return a.dlnaMuteSeq })
		round35AssertAudio(t, a, a.player.volume, a.player.muted)
		wantMute := 0
		if a.player.muted {
			wantMute = 1
		}
		round34AssertRenderingSOAP(t, rendering, "Mute", wantMute)

		overlap(func() { a.seekPlayerTo(35*time.Second, round36Duration) },
			func(ctx context.Context) error { return client.Seek(ctx, control, 25*time.Second) },
			func() uint64 { return a.dlnaSeekSeq })
		wantPos := a.currentPlayerPosition()
		if (wantPos != 25*time.Second && wantPos != 35*time.Second) || a.player.video.Position() != wantPos {
			t.Fatalf("queued seek left player at %v and attached video at %v", wantPos, a.player.video.Position())
		}
		info, err := client.GetPositionInfo(t.Context(), control)
		if err != nil || info.RelTime != wantPos || info.TrackDuration != round36Duration {
			t.Fatalf("GetPositionInfo = %+v (%v), want position %v, duration %v", info, err, wantPos, round36Duration)
		}
	}
}
