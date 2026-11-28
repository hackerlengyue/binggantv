package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/subtitle"
)

func TestRound31DLNASeekOrdering(t *testing.T) {
	for _, action := range []string{"local Home", "newer SOAP seek", "new URI", "SOAP stop", "clear media", "stop receiver", "new media after stop"} {
		t.Run(action, func(t *testing.T) {
			a, control, work := round26Receiver(t)
			client := dlna.NewClient(nil)
			const media = "http://127.0.0.1/demo-a"
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			assertPlayer := func(want time.Duration) {
				t.Helper()
				if pos := a.currentPlayerPosition(); pos != want {
					t.Errorf("player position=%v, want %v", pos, want)
				}
			}
			assertSOAP := func(want time.Duration) {
				t.Helper()
				info, err := client.GetPositionInfo(t.Context(), control)
				if err != nil || info.RelTime != want {
					t.Errorf("GetPositionInfo=%+v, error=%v, want %v", info, err, want)
				}
			}
			check(client.SetAVTransportURI(t.Context(), control, media, "demo-a"))
			round23Await(t, work)()
			vp := newRound27Video(t, &round26VideoDecoder{})
			a.attachVideoPlayer(vp, nil, nil, nil, media, "", nil, "", false, false, a.player.loadReqID)
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
			slider, ok := view.AccessByRole(ui.RoleSlider, "播放进度")
			if !ok {
				t.Fatal("missing seek slider")
			}
			b := slider.Bounds
			view.ClickAt(b.X+b.W/2, b.Y+b.H/2)
			assertPlayer(time.Minute)

			check(client.Seek(t.Context(), control, 30*time.Second))
			older := round23Await(t, work)
			assertSOAP(30 * time.Second)
			want := time.Minute
			switch action {
			case "local Home":
				view.Key(0, ui.KeyHome)
				want = 0
				assertPlayer(want)
				assertSOAP(want)
			case "newer SOAP seek":
				check(client.Seek(t.Context(), control, 45*time.Second))
				assertSOAP(45 * time.Second)
			case "new URI":
				check(client.SetAVTransportURI(t.Context(), control, "http://127.0.0.1/demo-b", "demo-b"))
				assertSOAP(0)
			case "SOAP stop":
				check(client.Stop(t.Context(), control))
				assertSOAP(0)
			case "new media after stop":
				check(client.Stop(t.Context(), control))
				check(client.SetAVTransportURI(t.Context(), control, "http://127.0.0.1/demo-b", "demo-b"))
				check(client.Seek(t.Context(), control, 45*time.Second))
				assertSOAP(45 * time.Second)
			case "clear media":
				a.clearDLNAReceivedMedia()
				want = 0
			case "stop receiver":
				a.stopDLNAReceiver()
			}
			a.player.subLiveLines = []subtitle.LiveSubtitleLine{{Original: "demo-a", MediaEnd: time.Second}}
			pending, cached := a.dlnaPendingSeek, a.dlnaPosNano.Load()
			older()
			assertPlayer(want)
			if a.dlnaPendingSeek != pending || a.dlnaPosNano.Load() != cached || len(a.player.subLiveLines) != 1 {
				t.Error("stale callback changed the pending seek, cached position, or captions")
			}

			switch action {
			case "local Home":
				assertSOAP(0)
			case "newer SOAP seek":
				assertSOAP(45 * time.Second)
				round23Await(t, work)()
				assertPlayer(45 * time.Second)
				assertSOAP(45 * time.Second)
			case "new URI", "SOAP stop":
				round23Await(t, work)()
				assertSOAP(0)
			case "new media after stop":
				round23Await(t, work)()
				round23Await(t, work)()
				round23Await(t, work)()
				assertPlayer(45 * time.Second)
				assertSOAP(45 * time.Second)
			}
			if count := a.dlnaPendingSeekCount.Load(); count != 0 {
				t.Errorf("%d seeks still pending", count)
			}
		})
	}
}

func TestRound31SelectedM3UExportResolvesStalkerCommands(t *testing.T) {
	const listed = "http://127.0.0.1/demo-a"
	const urlCommand = "ffmpeg " + listed
	const opaqueCommand = "demo-b"
	const unresolvedCommand = "demo-a"
	const resolvedURL = "http://127.0.0.1/demo-b"
	const resolvedOpaque = "http://127.0.0.1/demo-b?demo-a"
	calls := make(chan string, 8)
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Demo") != "sample-header" {
			t.Errorf("missing config header on %s", r.URL.Path)
		}
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake", "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		case "create_link":
			cmd := q.Get("cmd")
			calls <- cmd
			switch cmd {
			case urlCommand:
				_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+resolvedURL+`"}}`)
			case opaqueCommand:
				_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+resolvedOpaque+`"}}`)
			case unresolvedCommand:
				_, _ = io.WriteString(w, `{"js":{"cmd":""}}`)
			default:
				t.Errorf("unexpected CreateLink command %q", cmd)
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer portal.Close()
	for _, tc := range []struct {
		name  string
		cmds  []string
		urls  []string
		toast string
	}{
		{"resolves both forms and reports skipped", []string{urlCommand, opaqueCommand, unresolvedCommand}, []string{resolvedURL, resolvedOpaque}, "info"},
		{"all unresolved", []string{unresolvedCommand}, nil, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "demo-a.m3u")
			work := make(chan func(), 1)
			releaseDialog := make(chan struct{})
			a := &app{
				httpClient: portal.Client(),
				dispatchFn: func(fn func()) { work <- fn },
				testSaveM3UDialog: func(mygo.SaveDialogOptions) (string, error) {
					<-releaseDialog
					return out, nil
				},
			}
			cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeStalker, RemoteURL: portal.URL + "/portal.php",
				Password: "demo-b", Headers: map[string]string{"X-Demo": "sample-header"}}
			var channels []model.Channel
			for _, cmd := range tc.cmds {
				channels = append(channels, model.Channel{model.KeyName: cmd, model.KeyStalkerCmd: cmd, model.KeyURL: listed})
			}
			a.exportSelectedChannelsM3UAsync(cfg, channels)
			cfg.Headers["X-Demo"] = "demo-b"
			channels[0][model.KeyStalkerCmd] = "ffmpeg demo-a"
			close(releaseDialog)
			round23Await(t, work)()

			var seen []string
			for len(calls) > 0 {
				seen = append(seen, <-calls)
			}
			if !slices.Equal(seen, tc.cmds) {
				t.Errorf("CreateLink calls %q, want %q", seen, tc.cmds)
			}
			if len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != tc.toast ||
				!strings.Contains(a.pendingToasts[0].Title, "跳过 1") {
				t.Errorf("unexpected export notice: %+v", a.pendingToasts)
			}
			data, err := os.ReadFile(out)
			if len(tc.urls) == 0 {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unresolved export produced a file: %q, error=%v", data, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := m3u.ParseString(string(data))
			if err != nil {
				t.Fatal(err)
			}
			var urls []string
			for _, ch := range parsed.Channels {
				urls = append(urls, ch.URL())
			}
			if !slices.Equal(urls, tc.urls) {
				t.Errorf("exported URLs %q, want %q", urls, tc.urls)
			}
		})
	}
}

func TestRound31SelectedM3UExportReportsDialogError(t *testing.T) {
	work := make(chan func(), 1)
	a := &app{
		dispatchFn: func(fn func()) { work <- fn },
		testSaveM3UDialog: func(mygo.SaveDialogOptions) (string, error) {
			return "", errors.New("demo-a")
		},
	}
	a.exportSelectedChannelsM3UAsync(nil, []model.Channel{{model.KeyName: "demo-b", model.KeyURL: "http://127.0.0.1/demo-b"}})
	round23Await(t, work)()
	if len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "error" ||
		a.pendingToasts[0].Title != "打开保存对话框失败：demo-a" {
		t.Fatalf("unexpected dialog error notice: %+v", a.pendingToasts)
	}
}

func TestRound31FavoritesExportUsesSnapshotOfStalkerOwner(t *testing.T) {
	const portal = "http://demo-a.invalid/portal.php"
	const resolved = "http://127.0.0.1/demo-b"
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.URL.Hostname() != "demo-a.invalid" || q.Get("action") != "create_link" ||
			q.Get("cmd") != "demo-b" || q.Get("token") != "demo-a" ||
			r.Header.Get("Authorization") != "Bearer demo-a" || r.Header.Get("X-Demo") != "sample-header" {
			t.Errorf("unexpected proxied Stalker request: %s %v", r.URL, r.Header)
		}
		_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+resolved+`"}}`)
	}))
	defer proxy.Close()
	host, port, err := net.SplitHostPort(proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeStalker, RemoteURL: portal, Password: "demo-b",
		ProxyID: "demo-b", Headers: map[string]string{"X-Demo": "sample-header"},
		MetaData: map[string]string{"endpoint": portal, "token": "demo-a"}}
	saved := model.Channel{model.KeyName: "demo-a", model.KeyStalkerCmd: "demo-b", model.KeyStalkerPortal: portal,
		model.KeyStalkerMAC: "DEMO-B"}
	out := filepath.Join(t.TempDir(), "demo-a.m3u")
	work := make(chan func(), 1)
	releaseDialog := make(chan struct{})
	a := &app{
		configs:   []*model.Config{cfg},
		favorites: []model.Favorite{{Channel: saved}},
		userProxies: []model.UserProxy{
			{ID: "demo-b", Type: "HTTP", Host: host, Port: port},
		},
		dispatchFn: func(fn func()) { work <- fn },
		testSaveM3UDialog: func(mygo.SaveDialogOptions) (string, error) {
			<-releaseDialog
			return out, nil
		},
	}
	a.exportFavoritesM3UAsync()
	cfg.Headers["X-Demo"] = "demo-b"
	cfg.MetaData["token"] = "demo-b"
	a.configs = nil
	close(releaseDialog)
	round23Await(t, work)()
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read favorites export: %v, notices=%+v", err, a.pendingToasts)
	}
	parsed, err := m3u.ParseString(string(data))
	if err != nil || len(parsed.Channels) != 1 || parsed.Channels[0].URL() != resolved || calls.Load() != 1 {
		t.Fatalf("favorites export: %s, proxy calls=%d, parse error=%v", data, calls.Load(), err)
	}

	duplicate := shallowCloneConfig(cfg)
	duplicate.ID = "demo-b"
	a.configs = []*model.Config{cfg, duplicate}
	if id := a.favoriteExportConfigID(saved); id != "" {
		t.Errorf("ambiguous Stalker account selected config %q", id)
	}
}
