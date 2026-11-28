package main

import (
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
)

func TestRound35LegacyXtreamAlternatePlaybackAndExports(t *testing.T) {
	const streamPath = "/live/demo-a/demo-b/101.ts"
	var directHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		if r.URL.Path != streamPath || r.Header.Get("X-Demo") != "" {
			t.Errorf("legacy stream request = %s, X-Demo = %q", r.URL.Path, r.Header.Get("X-Demo"))
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\ndemo-b.ts\n")
	}))
	defer origin.Close()

	streamURL := origin.URL + streamPath
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: round34Primary}
	ch.SetSubChannels([]model.Channel{{model.KeyName: "demo-b", model.KeyURL: streamURL, model.KeyStreamID: "101"}})
	merge := &model.Config{ID: "demo-a", Type: model.ConfigTypeMerge, Channels: []model.Channel{ch},
		Headers: map[string]string{"X-Demo": "sample-header"}, ProxyID: "demo-b"}
	a := newTestAppWithStore(t)
	t.Cleanup(a.closePlayerSession)
	a.configs = []*model.Config{merge}
	a.userProxies = []model.UserProxy{round34MergeProxy(t)}
	a.settings.useSystemHTTPProxy = false
	a.settings.enableEPG = false
	a.settings.defaultPlayer = "系统播放器"
	a.settings.hlsVariantPreselect = true
	a.enableAutoProbes = true
	work := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { work <- fn }

	playAlternate := func(open func()) {
		t.Helper()
		before := directHits.Load()
		a.disableVideoOpen = true
		open()
		a.disableVideoOpen = false
		routes := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 360, 240)
		if err := routes.Click("切换"); err != nil {
			t.Fatal(err)
		}
		for a.player.loading {
			round23Await(t, work)()
		}
		if a.player.activeRoute != 1 || directHits.Load() <= before {
			t.Fatalf("route=%d, direct stream requests=%d, error=%q",
				a.player.activeRoute, directHits.Load()-before, a.player.loadErr)
		}
	}

	playAlternate(func() { a.openChannelInPlayerFromConfig(merge.ID, ch, merge.Channels, 0) })
	if err := a.toggleFavoriteFromConfig(merge, ch); err != nil {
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
	assertDetachedAlternate := func(snapshot model.Channel) {
		t.Helper()
		routes := snapshot.SubChannels()
		if len(routes) != 1 || routes[0].URL() != streamURL || routes[0][model.KeyHTTPHeader] != "" ||
			routes[0][model.KeySourceProxyID] != "" || routes[0][model.KeySourceDirectProxy] != "" ||
			routes[0][model.KeyHTTPProxy] != "" || routes[0][model.KeySOCKS5Proxy] != "" {
			t.Fatalf("snapshot of legacy alternate = %v", routes)
		}
	}
	assertDetachedAlternate(recent[0].Channel)
	assertDetachedAlternate(favorites[0].Channel)
	rec, favorite := recent[0], favorites[0].Channel
	playAlternate(func() {
		a.openChannelInPlayerWithPlaylistConfigIDs(rec.ConfigID, rec.Channel, []model.Channel{rec.Channel}, []string{rec.ConfigID}, 0)
	})
	playAlternate(func() { a.openChannelInPlayerFromConfig("", favorite, []model.Channel{favorite}, 0) })

	for _, export := range []struct {
		name string
		run  func()
	}{
		{"Favorites", a.exportFavoritesM3UAsync},
		{"Config", func() { a.exportConfigM3UAsync(merge) }},
		{"Batch", func() { a.exportSelectedChannelsM3UAsync(merge, merge.Channels) }},
	} {
		t.Run(export.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "demo-a.m3u")
			a.testSaveM3UDialog = func(mygo.SaveDialogOptions) (string, error) { return out, nil }
			before := directHits.Load()
			export.run()
			round23Await(t, work)()
			raw, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := m3u.ParseString(string(raw))
			if err != nil || len(parsed.Channels) != 1 {
				t.Fatalf("exported playlist = %s, error=%v", raw, err)
			}
			assertDetachedAlternate(parsed.Channels[0])
			if directHits.Load() != before {
				t.Fatalf("export fetched legacy stream %d times", directHits.Load()-before)
			}
		})
	}
}

func round35Proxy(t *testing.T, id string, handler http.HandlerFunc) model.UserProxy {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return model.UserProxy{ID: id, Type: "HTTP", Host: host, Port: port}
}

func TestRound35MergeXMLTVTransportSurvivesAlternateSwitch(t *testing.T) {
	for _, route := range []string{"legacy Xtream with owner", "materialized Xtream", "Stalker"} {
		t.Run(route, func(t *testing.T) {
			var direct, mergeExplicit, mergePlaylist, xtreamAPI atomic.Int32
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				direct.Add(1)
				http.Error(w, "demo-a", http.StatusForbidden)
			}))
			defer origin.Close()

			mergeProxy := round35Proxy(t, "demo-a", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Demo") != "sample-header" {
					t.Errorf("Merge XMLTV request headers = %v", r.Header)
				}
				var channel string
				switch r.URL.Path {
				case "/demo-a.xml":
					mergeExplicit.Add(1)
					channel = "demo-a"
				case "/demo-b.xml":
					mergePlaylist.Add(1)
					channel = "demo-b"
				default:
					t.Errorf("Merge proxy received unexpected request: %s", r.URL)
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_, _ = fmt.Fprintf(w, `<tv><channel id="%[1]s"><display-name>%[1]s</display-name></channel>
<programme channel="%[1]s" start="20261128100000 +0000" stop="20261128110000 +0000"><title>%[1]s</title></programme></tv>`, channel)
			})
			routeProxy := round35Proxy(t, "demo-b", func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/player_api.php" || q.Get("username") != "demo-a" || q.Get("password") != "demo-b" ||
					q.Get("stream_id") != "101" || r.Header.Get("X-Route") != "sample-header" || r.Header.Get("X-Demo") != "" {
					t.Errorf("unexpected route request: %s, headers=%v", r.URL, r.Header)
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				xtreamAPI.Add(1)
				_, _ = io.WriteString(w, `{"epg_listings":[]}`)
			})

			primary := model.Channel{model.KeyName: "demo-a", model.KeyTvgID: "demo-a", model.KeyURL: round34Primary}
			alternate := model.Channel{model.KeyName: "demo-b", model.KeyTvgID: "demo-b",
				model.KeyStreamID: "101", model.KeyURL: "http://127.0.0.1:8081/live/demo-a/demo-b/101.ts"}
			merge := &model.Config{ID: "demo-a", Type: model.ConfigTypeMerge, ProxyID: mergeProxy.ID,
				Headers: map[string]string{"X-Demo": "sample-header"}, EPGURL: origin.URL + "/demo-a.xml",
				URLTvgs: []string{origin.URL + "/demo-b.xml"}}
			a := newTestAppWithStore(t)
			t.Cleanup(a.closePlayerSession)
			// Loopback ports can repeat across runs, so isolate the disk cache.
			a.epgMgr = epg.NewManager(t.TempDir(), 0)
			a.configs = []*model.Config{merge}
			a.userProxies = []model.UserProxy{mergeProxy, routeProxy}
			switch route {
			case "legacy Xtream with owner":
				owner := &model.Config{ID: "demo-b", Type: model.ConfigTypeXtream, RemoteURL: origin.URL,
					Username: "demo-a", Password: "demo-b", ProxyID: routeProxy.ID,
					Headers: map[string]string{"X-Route": "sample-header"}, Channels: []model.Channel{alternate.Clone()}}
				a.configs = append(a.configs, owner)
				merge.MergeSourceIDs = []string{owner.ID}
			case "materialized Xtream":
				alternate[model.KeyXtreamServer] = origin.URL
				alternate[model.KeyXtreamUser], alternate[model.KeyXtreamPass] = "demo-a", "demo-b"
				alternate[model.KeyHTTPHeader] = "X-Route: sample-header"
				alternate[model.KeySourceProxyID] = routeProxy.ID
			case "Stalker":
				alternate[model.KeyURL] = ""
				alternate[model.KeyStalkerCmd] = "demo-b"
				alternate[model.KeyStalkerPortal] = origin.URL
				alternate[model.KeyStalkerMAC] = "demo-b"
				alternate[model.KeySourceProxyID] = routeProxy.ID
			}
			primary.SetSubChannels([]model.Channel{alternate})
			merge.Channels = []model.Channel{primary}

			work := make(chan func(), 4)
			a.dispatchFn = func(fn func()) { work <- fn }
			a.disableVideoOpen = true
			a.enableAutoProbes = true
			a.settings.enableEPG = true
			a.settings.useSystemHTTPProxy = false
			a.settings.epgDefaultURL, a.settings.epgBackupURL1, a.settings.epgBackupURL2, a.settings.epgBackupURL3 = "", "", "", ""

			assertGuide := func(title, endpoint string) {
				t.Helper()
				round23Await(t, work)()
				got := a.player.epgResult
				if got == nil || got.SourceURL != endpoint || len(got.Programs) != 1 || got.Programs[0].Title != title {
					t.Fatalf("route %d guide = %+v, want %s from %s", a.player.activeRoute, got, title, endpoint)
				}
			}
			a.openChannelInPlayerFromConfig(merge.ID, primary, merge.Channels, 0)
			assertGuide("demo-a", merge.EPGURL)
			routes := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 360, 240)
			if err := routes.Click("切换"); err != nil {
				t.Fatal(err)
			}
			assertGuide("demo-b", merge.URLTvgs[0])
			if !a.player.epgResult.Attempts[0].FromCache {
				t.Error("route switch lost the Merge XMLTV cache identity")
			}
			if mergeExplicit.Load() != 1 || mergePlaylist.Load() != 1 {
				t.Fatalf("initial Merge requests: explicit=%d playlist=%d", mergeExplicit.Load(), mergePlaylist.Load())
			}
			a.loadPlayerEPGAsyncWithForce(true)
			assertGuide("demo-b", merge.URLTvgs[0])
			wantXtream := int32(2)
			if route == "Stalker" {
				wantXtream = 0
			}
			if mergeExplicit.Load() != 2 || mergePlaylist.Load() != 2 || xtreamAPI.Load() != wantXtream || direct.Load() != 0 {
				t.Fatalf("requests: Merge explicit=%d playlist=%d, Xtream=%d, direct=%d",
					mergeExplicit.Load(), mergePlaylist.Load(), xtreamAPI.Load(), direct.Load())
			}

			a.userProxies = []model.UserProxy{routeProxy}
			a.loadPlayerEPGAsync()
			round23Await(t, work)()
			got := a.player.epgResult
			if got == nil || len(got.Programs) != 0 || len(got.Attempts) < 2 {
				t.Fatalf("invalid Merge proxy yielded programmes: %+v", got)
			}
			for _, idx := range []int{0, len(got.Attempts) - 1} {
				attempt := got.Attempts[idx]
				if !attempt.Attempted || attempt.Success || attempt.FromCache || !strings.Contains(attempt.Error, mergeProxy.ID) {
					t.Errorf("Merge attempt did not fail closed: %+v", attempt)
				}
			}
			if direct.Load() != 0 || mergeExplicit.Load() != 2 || mergePlaylist.Load() != 2 || xtreamAPI.Load() != wantXtream/2*3 {
				t.Fatalf("after removing Merge proxy: explicit=%d playlist=%d, Xtream=%d, direct=%d",
					mergeExplicit.Load(), mergePlaylist.Load(), xtreamAPI.Load(), direct.Load())
			}
		})
	}
}

func round35RunSOAP(t *testing.T, work <-chan func(), err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
}

func round35SetVolume(t *testing.T, view *ui.Tester, value float32) {
	t.Helper()
	slider, ok := view.AccessByRole(ui.RoleSlider, "音量")
	if !ok {
		if muteBtn, found := view.Find("静音"); found {
			view.Move(muteBtn.X+muteBtn.W/2, muteBtn.Y+muteBtn.H/2)
			view.Frame()
		}
		slider, ok = view.AccessByRole(ui.RoleSlider, "音量")
	}
	if !ok {
		t.Fatal("missing volume slider")
	}
	b := slider.Bounds
	// The slider's active track has 4 DIP of thumb padding on either side.
	view.ClickAt(b.X+4+(b.W-8)*value, b.Y+b.H/2)
}

func round35AssertAudio(t *testing.T, a *app, volume float64, muted bool) {
	t.Helper()
	if math.Abs(a.player.volume-volume) > 0.00001 || a.player.muted != muted {
		t.Fatalf("player audio = %v/%t, want %v/%t", a.player.volume, a.player.muted, volume, muted)
	}
	if a.hasCurrentAttachedVideo() {
		video := a.player.video
		if math.Abs(video.Volume()-volume) > 0.00001 || video.Muted() != muted {
			t.Fatalf("attached video audio = %v/%t, want %v/%t", video.Volume(), video.Muted(), volume, muted)
		}
	}
}

func round35AttachVideo(t *testing.T, a *app, mediaURL string) {
	t.Helper()
	vp := newRound27Video(t, &round26VideoDecoder{})
	a.attachVideoPlayer(vp, nil, nil, nil, mediaURL, "", nil, "", false, false, a.player.loadReqID)
	t.Cleanup(a.closePlayerSession)
}

func TestRound35LocalDLNAAudioWinsOverQueuedSOAP(t *testing.T) {
	a, control, work := round26Receiver(t)
	a.settings.language = "简体中文"
	client := dlna.NewClient(nil)
	rendering := strings.Replace(control, "/AVTransport/", "/RenderingControl/", 1)
	round35RunSOAP(t, work, client.SetAVTransportURI(t.Context(), control, round28MediaURL, "demo-a"))
	round35AttachVideo(t, a, round28MediaURL)
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)

	if err := client.SetVolume(t.Context(), rendering, 25); err != nil {
		t.Fatal(err)
	}
	staleVolume := round23Await(t, work)
	round34AssertRenderingSOAP(t, rendering, "Volume", 25)
	round35SetVolume(t, view, 0.78)
	staleVolume()
	round35AssertAudio(t, a, 0.78, false)
	round34AssertRenderingSOAP(t, rendering, "Volume", 78)

	for _, want := range []bool{true, false} {
		if err := client.SetMute(t.Context(), rendering, !want); err != nil {
			t.Fatal(err)
		}
		staleMute := round23Await(t, work)
		if err := view.Click("静音"); err != nil {
			t.Fatal(err)
		}
		staleMute()
		round35AssertAudio(t, a, 0.78, want)
		mute := 0
		if want {
			mute = 1
		}
		round34AssertRenderingSOAP(t, rendering, "Mute", mute)
	}

	// Volume and mute are sequenced independently when a slider move leaves mute alone.
	if err := client.SetMute(t.Context(), rendering, true); err != nil {
		t.Fatal(err)
	}
	queuedMute := round23Await(t, work)
	round35SetVolume(t, view, 0.6)
	queuedMute()
	round35AssertAudio(t, a, 0.6, true)
	round34AssertRenderingSOAP(t, rendering, "Volume", 60)
	round34AssertRenderingSOAP(t, rendering, "Mute", 1)
}

func TestRound35DLNASliderUnmutesBeforeVideoAttaches(t *testing.T) {
	a, control, work := round26Receiver(t)
	a.settings.language = "简体中文"
	client := dlna.NewClient(nil)
	rendering := strings.Replace(control, "/AVTransport/", "/RenderingControl/", 1)
	round35RunSOAP(t, work, client.SetAVTransportURI(t.Context(), control, round28MediaURL, "demo-a"))
	round35RunSOAP(t, work, client.SetVolume(t.Context(), rendering, 0))
	round35RunSOAP(t, work, client.SetMute(t.Context(), rendering, true))
	if err := client.SetMute(t.Context(), rendering, true); err != nil {
		t.Fatal(err)
	}
	staleMute := round23Await(t, work)
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
	round35SetVolume(t, view, 0.78)
	staleMute()
	round35AssertAudio(t, a, 0.78, false)
	round34AssertRenderingSOAP(t, rendering, "Volume", 78)
	round34AssertRenderingSOAP(t, rendering, "Mute", 0)
	round35AttachVideo(t, a, round28MediaURL)
	round35AssertAudio(t, a, 0.78, false)
}

func TestRound35OrdinaryAudioRestoresAfterDLNA(t *testing.T) {
	for _, exit := range []string{"SOAP Stop", "close player", "open ordinary", "stop receiver", "delayed Stop"} {
		t.Run(exit, func(t *testing.T) {
			a, control, work := round26Receiver(t)
			a.settings.language = "简体中文"
			client := dlna.NewClient(nil)
			rendering := strings.Replace(control, "/AVTransport/", "/RenderingControl/", 1)
			ordinary := model.Channel{model.KeyName: "demo-b", model.KeyURL: "http://127.0.0.1/demo-b"}
			openOrdinary := func() {
				a.openChannelInPlayerFromConfig("", ordinary, []model.Channel{ordinary}, 0)
				round35AttachVideo(t, a, ordinary.URL())
			}
			a.player.volume, a.player.muted = 0.75, false
			openOrdinary()
			round35AssertAudio(t, a, 0.75, false)

			round35RunSOAP(t, work, client.SetAVTransportURI(t.Context(), control, round28MediaURL, "demo-a"))
			round35RunSOAP(t, work, client.Play(t.Context(), control))
			round35AttachVideo(t, a, round28MediaURL)
			round35RunSOAP(t, work, client.SetVolume(t.Context(), rendering, 0))
			round35RunSOAP(t, work, client.SetMute(t.Context(), rendering, true))
			round35AssertAudio(t, a, 0, true)
			switch exit {
			case "SOAP Stop":
				round35RunSOAP(t, work, client.Stop(t.Context(), control))
			case "close player":
				a.closePlayerSession()
			case "stop receiver":
				a.stopDLNAReceiver()
				round35AssertAudio(t, a, 0.75, false)
			case "delayed Stop":
				if err := client.Stop(t.Context(), control); err != nil {
					t.Fatal(err)
				}
			}
			openOrdinary()
			round35AssertAudio(t, a, 0.75, false)
			if a.player.hasSavedOrdinaryAudio {
				t.Fatal("received session retained the ordinary audio snapshot")
			}

			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
			round35SetVolume(t, view, 0.60)
			if exit == "delayed Stop" {
				round23Await(t, work)()
				round35AssertAudio(t, a, 0.60, false)
			}
			a.stopDLNAReceiver()
			round35AssertAudio(t, a, 0.60, false)
			if !a.player.sessionActive || a.player.channel.Name() != "demo-b" {
				t.Fatal("receiver cleanup closed the ordinary session")
			}
		})
	}
}

func TestRound35DelayedStopKeepsNewerReceivedAudio(t *testing.T) {
	a, control, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	rendering := strings.Replace(control, "/AVTransport/", "/RenderingControl/", 1)
	a.player.volume = 0.75
	round35RunSOAP(t, work, client.SetAVTransportURI(t.Context(), control, round28MediaURL, "demo-a"))
	round35RunSOAP(t, work, client.SetVolume(t.Context(), rendering, 0))
	round35RunSOAP(t, work, client.SetMute(t.Context(), rendering, true))

	if err := client.Stop(t.Context(), control); err != nil {
		t.Fatal(err)
	}
	delayedStop := round23Await(t, work)
	const next = "http://127.0.0.1/demo-b"
	round35RunSOAP(t, work, client.SetAVTransportURI(t.Context(), control, next, "demo-b"))
	if err := client.SetVolume(t.Context(), rendering, 32); err != nil {
		t.Fatal(err)
	}
	queuedVolume := round23Await(t, work)
	delayedStop()
	queuedVolume()
	if !a.isCurrentDLNAReceivedMedia() || a.player.channel.URL() != next {
		t.Fatal("delayed Stop cleared the replacement received session")
	}
	round35AssertAudio(t, a, 0.32, true)
	a.closePlayerSession()
	round35AssertAudio(t, a, 0.75, false)
}
