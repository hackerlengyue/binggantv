package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/source"
)

func TestRound30ExportsResolveURLShapedStalkerCommands(t *testing.T) {
	const listed = "http://127.0.0.1/demo-a"
	const resolved = "http://127.0.0.1/demo-b"
	const cmd = "ffmpeg " + listed
	var links atomic.Int32
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "handshake", "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		case "create_link":
			links.Add(1)
			if q.Get("cmd") != cmd {
				t.Errorf("CreateLink got cmd %q, want %q", q.Get("cmd"), cmd)
			}
			if r.Header.Get("X-Sample") == "demo-b" {
				_, _ = io.WriteString(w, `{"js":{"cmd":""}}`)
				return
			}
			_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+resolved+`"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer portal.Close()
	cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeStalker, RemoteURL: portal.URL + "/portal.php", Password: "demo-b"}
	entry := model.Channel{model.KeyName: "demo-a", model.KeyURL: listed, model.KeyStalkerCmd: cmd}
	failed := model.Channel{model.KeyName: "demo-b", model.KeyURL: listed, model.KeyStalkerCmd: cmd, model.KeyHTTPHeader: "X-Sample: demo-b"}

	for _, name := range []string{"config", "favorites"} {
		t.Run(name, func(t *testing.T) {
			a := &app{httpClient: portal.Client()}
			owner, channels := cfg, []model.Channel{entry, failed}
			if name == "favorites" {
				owner = nil
				channels = []model.Channel{source.SnapshotChannelWithSource(entry, cfg), source.SnapshotChannelWithSource(failed, cfg)}
			}
			before := links.Load()
			content, exported, skipped, err := a.buildExportM3U(t.Context(), owner, channels, nil, nil)
			if err != nil || exported != 1 || skipped != 1 || links.Load()-before != 2 {
				t.Fatalf("exported=%d skipped=%d, CreateLink calls=%d, error=%v\n%s", exported, skipped, links.Load()-before, err, content)
			}
			out := filepath.Join(t.TempDir(), "demo-a.m3u")
			a.writeM3UExport(out, content, exported, skipped, err)
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := m3u.ParseString(string(data))
			if err != nil || len(parsed.Channels) != 1 || parsed.Channels[0].URL() != resolved ||
				strings.Contains(string(data), listed) || channels[0].URL() != listed {
				t.Fatalf("unexpected export or source channel mutation, error=%v\n%s", err, data)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		owner *model.Config
		ch    model.Channel
	}{
		{"no portal", &model.Config{Type: model.ConfigTypeStalker, Password: "demo-b"}, entry},
		{"no MAC", &model.Config{Type: model.ConfigTypeStalker, RemoteURL: cfg.RemoteURL}, entry},
		{"missing proxy", &model.Config{Type: model.ConfigTypeStalker, RemoteURL: cfg.RemoteURL, Password: cfg.Password, ProxyID: "demo-b"}, entry},
		{"empty link", cfg, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{httpClient: portal.Client()}
			content, exported, skipped, err := a.buildExportM3U(t.Context(), tc.owner, []model.Channel{tc.ch}, nil, nil)
			if err == nil || exported != 0 || skipped != 1 || content != "" {
				t.Fatalf("exported=%d skipped=%d error=%v\n%s", exported, skipped, err, content)
			}
		})
	}
}

func TestRound30StoppedDLNAReceiverTracksLocalSliderAndHome(t *testing.T) {
	a, control, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	position := func(want time.Duration) {
		t.Helper()
		info, err := client.GetPositionInfo(t.Context(), control)
		if err != nil || info.RelTime != want {
			t.Fatalf("GetPositionInfo=%+v, error=%v, want %v", info, err, want)
		}
	}
	check(client.SetAVTransportURI(t.Context(), control, "http://127.0.0.1/demo-a", "demo-a"))
	round23Await(t, work)()
	check(client.Seek(t.Context(), control, 30*time.Second))
	round23Await(t, work)()
	position(30 * time.Second)

	vp := newRound27Video(t, &round26VideoDecoder{})
	a.attachVideoPlayer(vp, nil, nil, nil, "http://127.0.0.1/demo-a", "", nil, "", false, false, a.player.loadReqID)
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
	slider, ok := view.AccessByRole(ui.RoleSlider, "播放进度")
	if !ok {
		t.Fatal("missing seek slider")
	}
	b := slider.Bounds
	view.ClickAt(b.X+b.W/2, b.Y+b.H/2)
	position(time.Minute)
	view.Key(0, ui.KeyHome)
	position(0)

	check(client.Seek(t.Context(), control, 30*time.Second))
	check(client.Seek(t.Context(), control, 45*time.Second))
	round23Await(t, work)()
	position(45 * time.Second)
	round23Await(t, work)()
	position(45 * time.Second)
	check(client.Stop(t.Context(), control))
	position(0)
	round23Await(t, work)()
}
