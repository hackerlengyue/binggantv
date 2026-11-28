package main

import (
	"bytes"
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

const round34Primary = "http://127.0.0.1/demo-a"

func round34Merge(portalURL string) *model.Config {
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: round34Primary}
	ch.SetSubChannels([]model.Channel{{
		model.KeyName: "demo-b", model.KeyStalkerCmd: "demo-b",
		model.KeyStalkerPortal: portalURL, model.KeyStalkerMAC: "demo-b",
	}})
	return &model.Config{ID: "demo-a", Type: model.ConfigTypeMerge, Channels: []model.Channel{ch},
		Headers: map[string]string{"X-Demo": "sample-header"}, ProxyID: "demo-b"}
}

func round34Portal(t *testing.T, links, streams *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if value := r.Header.Get("X-Demo"); value != "" {
			t.Errorf("%s received the Merge header %q", r.URL, value)
		}
		switch r.URL.Path {
		case "/portal.php":
			if r.URL.Query().Get("action") == "create_link" {
				links.Add(1)
				_, _ = fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg http://%s/demo-b.m3u8"}}`, r.Host)
				return
			}
			_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		case "/demo-b.m3u8":
			streams.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\ndemo-b.ts\n")
		default:
			http.NotFound(w, r)
		}
	}
}

func round34MergeProxy(t *testing.T) model.UserProxy {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("Stalker request reached the Merge proxy: %s", r.URL)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	host, port, err := net.SplitHostPort(proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return model.UserProxy{ID: "demo-b", Type: "HTTP", Host: host, Port: port}
}

func TestRound34BuiltinSwitchToMergeStalkerAlternate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		matches int
		direct  bool
	}{
		{name: "no match"},
		{name: "ambiguous matches", matches: 2},
		{name: "direct policy with no match", direct: true},
		{name: "direct policy with ambiguous matches", matches: 2, direct: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var links, streams atomic.Int32
			handler := round34Portal(t, &links, &streams)
			portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.direct {
					t.Errorf("Merge DirectProxy bypassed the global proxy: %s", r.URL)
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				handler(w, r)
			}))
			defer portal.Close()
			endpoint := portal.URL + "/portal.php"
			merge := round34Merge(endpoint)
			a := newTestAppWithStore(t)
			a.configs = []*model.Config{merge}
			for _, id := range []string{"demo-b", "demo-b.demo-a"}[:tc.matches] {
				a.configs = append(a.configs, &model.Config{ID: id, Type: model.ConfigTypeStalker, RemoteURL: endpoint, Password: "demo-b"})
			}
			a.userProxies = []model.UserProxy{round34MergeProxy(t)}
			a.settings.useSystemHTTPProxy = false
			a.settings.useCustomProxy = tc.direct
			if tc.direct {
				globalProxy := httptest.NewServer(handler)
				defer globalProxy.Close()
				a.settings.customProxyType = "HTTP"
				a.settings.customProxyAddr = globalProxy.URL
				merge.SetDirectProxy(true)
			}
			a.settings.defaultPlayer = "系统播放器"
			a.settings.hlsVariantPreselect = true
			a.settings.enableEPG = false
			work := make(chan func(), 16)
			a.dispatchFn = func(fn func()) { work <- fn }
			a.enableAutoProbes = true
			a.disableVideoOpen = true
			a.openChannelInPlayerFromConfig(merge.ID, merge.Channels[0], merge.Channels, 0)
			a.disableVideoOpen = false
			routes := ui.NewTester(func(c *ui.Context) { a.renderPlayerRoutesDrawer(c, a.currentPlayerRoutes()) }, 360, 240)
			if err := routes.Click("切换"); err != nil {
				t.Fatal(err)
			}
			for a.player.loading {
				round23Await(t, work)()
			}
			if a.player.activeRoute != 1 || links.Load() != 1 || streams.Load() == 0 {
				t.Fatalf("route=%d, create_link requests=%d, stream requests=%d, playback error=%q",
					a.player.activeRoute, links.Load(), streams.Load(), a.player.loadErr)
			}
		})
	}
}

func TestRound34MergeSnapshotsAndFavoritesExport(t *testing.T) {
	var links, streams atomic.Int32
	portal := httptest.NewServer(round34Portal(t, &links, &streams))
	defer portal.Close()
	merge := round34Merge(portal.URL + "/portal.php")
	a := newTestAppWithStore(t)
	a.configs = []*model.Config{merge}
	a.userProxies = []model.UserProxy{round34MergeProxy(t)}
	a.settings.useSystemHTTPProxy = false
	a.disableVideoOpen = true
	ch := merge.Channels[0]
	a.openChannelInPlayerFromConfig(merge.ID, ch, merge.Channels, 0)
	if err := a.toggleFavoriteFromConfig(merge, ch); err != nil {
		t.Fatal(err)
	}
	recent, err := a.store.ListRecentlyPlayed(10)
	if err != nil || len(recent) != 1 || recent[0].ConfigID != merge.ID {
		t.Fatalf("Recently Played = %v, %v", recent, err)
	}
	favorites, err := a.store.ListFavorites()
	if err != nil || len(favorites) != 1 {
		t.Fatalf("Favorites = %v, %v", favorites, err)
	}
	for _, snapshot := range []model.Channel{recent[0].Channel, favorites[0].Channel} {
		subs := snapshot.SubChannels()
		if len(subs) != 1 || subs[0][model.KeyStalkerPortal] != merge.Channels[0].SubChannels()[0][model.KeyStalkerPortal] ||
			subs[0][model.KeyHTTPHeader] != "" || subs[0][model.KeySourceProxyID] != "" || subs[0][model.KeySourceDirectProxy] != "" {
			t.Fatalf("saved Stalker route inherited Merge request settings or lost its portal: %v", subs)
		}
	}
	out := filepath.Join(t.TempDir(), "demo-a.m3u")
	work := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.testSaveM3UDialog = func(mygo.SaveDialogOptions) (string, error) { return out, nil }
	a.exportFavoritesM3UAsync()
	round23Await(t, work)()
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := m3u.ParseString(string(raw))
	if err != nil || len(parsed.Channels) != 1 || parsed.Channels[0].URL() != round34Primary {
		t.Fatalf("exported playlist = %s, parse error = %v", raw, err)
	}
	subs := parsed.Channels[0].SubChannels()
	if len(subs) != 1 || subs[0].URL() != portal.URL+"/demo-b.m3u8" || links.Load() != 1 {
		t.Fatalf("exported playlist = %s, create_link requests = %d", raw, links.Load())
	}
}

func TestRound34MergePreservesXMLTVAndXtreamEPGSources(t *testing.T) {
	merge := &model.Config{Type: model.ConfigTypeMerge, EPGURL: round34Primary + ".xml",
		URLTvgs: []string{"http://127.0.0.1/demo-b.xml"}, Headers: map[string]string{"X-Demo": "sample-header"}}
	ch := model.Channel{model.KeyXtreamServer: round34Primary, model.KeyXtreamUser: "demo-a", model.KeyXtreamPass: "demo-b"}
	specs := epg.BuildSourcePriorityForChannel(merge, ch, "")
	if len(specs) != 3 || specs[0].URL != merge.EPGURL || specs[2].URL != merge.URLTvgs[0] {
		t.Fatalf("Merge EPG source priority = %+v", specs)
	}
	if xtream := specs[1]; xtream.Kind != "xtream" || xtream.URL != round34Primary ||
		xtream.Username != "demo-a" || xtream.Password != "demo-b" || xtream.Headers["X-Demo"] != "" {
		t.Fatalf("Xtream EPG source = %+v", xtream)
	}
}

func TestRound34DLNARenderingStateSurvivesStopAndPlay(t *testing.T) {
	a, control, work := round26Receiver(t)
	a.settings.language = "简体中文"
	rendering := strings.Replace(control, "/AVTransport/", "/RenderingControl/", 1)
	client := dlna.NewClient(nil)
	ctx := t.Context()
	apply := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		round23Await(t, work)()
	}
	assertSOAP := func(volume int, muted bool) {
		t.Helper()
		round34AssertRenderingSOAP(t, rendering, "Volume", volume)
		mute := 0
		if muted {
			mute = 1
		}
		round34AssertRenderingSOAP(t, rendering, "Mute", mute)
	}
	a.player.volume, a.player.muted = 0.6, true
	apply(client.SetAVTransportURI(ctx, control, round34Primary, "demo-a"))
	if a.player.volume != 1 || a.player.muted {
		t.Fatalf("initial player volume=%v, muted=%t", a.player.volume, a.player.muted)
	}
	apply(client.Play(ctx, control))
	for _, volume := range []int{25, 0} {
		stoppedGen := a.player.dlnaMediaGen
		apply(client.Stop(ctx, control))
		apply(client.SetVolume(ctx, rendering, volume))
		apply(client.SetMute(ctx, rendering, true))
		a.dlnaRecv.SetVolumeForMedia(stoppedGen, 90)
		a.dlnaRecv.SetMuteForMedia(stoppedGen, false)
		assertSOAP(volume, true)

		apply(client.Play(ctx, control))
		vp := newRound27Video(t, &round26VideoDecoder{})
		a.attachVideoPlayer(vp, nil, nil, nil, round34Primary, "", nil, "", false, false, a.player.loadReqID)
		want := float64(volume) / 100
		if !a.player.playing || !a.isCurrentDLNAReceivedMedia() || a.player.volume != want || !a.player.muted ||
			vp.Volume() != want || !vp.Muted() {
			t.Fatalf("Play volume=%v, muted=%t, attached volume=%v, muted=%t, want volume=%v and muted",
				a.player.volume, a.player.muted, vp.Volume(), vp.Muted(), want)
		}
		assertSOAP(volume, true)
	}

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
	if err := view.Click("静音"); err != nil {
		t.Fatal(err)
	}
	assertSOAP(0, false)
	if err := view.Click("静音"); err != nil {
		t.Fatal(err)
	}
	assertSOAP(0, true)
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
	bounds := slider.Bounds
	view.ClickAt(bounds.X+bounds.W*0.75, bounds.Y+bounds.H/2)
	if a.player.volume <= 0 || a.player.muted || a.player.video.Volume() != a.player.volume || a.player.video.Muted() {
		t.Fatalf("local slider volume=%v, muted=%t, attached volume=%v, muted=%t",
			a.player.volume, a.player.muted, a.player.video.Volume(), a.player.video.Muted())
	}
	localVolume := int(math.Round(a.player.volume * 100))
	assertSOAP(localVolume, false)

	apply(client.SetAVTransportURI(ctx, control, "", ""))
	a.dlnaPositionMu.Lock()
	emptyGen := a.dlnaActiveMediaGen
	a.dlnaPositionMu.Unlock()
	a.dlnaRecv.SetVolumeForMedia(emptyGen, 90)
	a.dlnaRecv.SetMuteForMedia(emptyGen, true)
	assertSOAP(localVolume, false)
}

func round34AssertRenderingSOAP(t *testing.T, endpoint, field string, want int) {
	t.Helper()
	const service = "urn:schemas-upnp-org:service:RenderingControl:1"
	action := "Get" + field
	body := dlna.BuildSOAPEnvelope(service, action, "<InstanceID>0</InstanceID><Channel>Master</Channel>")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("SOAPAction", `"`+service+"#"+action+`"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	value := fmt.Sprintf("<Current%s>%d</Current%s>", field, want, field)
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(value)) {
		t.Fatalf("%s = %s %s (%v), want %s", action, resp.Status, raw, err, value)
	}
}
