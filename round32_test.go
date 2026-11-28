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

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
)

func TestRound32DLNALocalControlsStayWithAttachedMedia(t *testing.T) {
	const demoA = "http://127.0.0.1/demo-a"
	const demoB = "http://127.0.0.1/demo-b"
	for _, tc := range []struct {
		name, incoming string
		closePlayer    bool
	}{
		{"Home and pause", demoB, false},
		{"Home and close", demoB, true},
		{"same URL with a new generation", demoA, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, control, work := round26Receiver(t)
			client := dlna.NewClient(nil)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			assertPosition := func(want time.Duration) {
				t.Helper()
				info, err := client.GetPositionInfo(t.Context(), control)
				if err != nil || info.RelTime != want {
					t.Fatalf("GetPositionInfo=%+v, error=%v, want %v", info, err, want)
				}
			}
			attach := func(url string) {
				vp := newRound27Video(t, &round26VideoDecoder{})
				a.attachVideoPlayer(vp, nil, nil, nil, url, "", nil, "", false, false, a.player.loadReqID)
			}
			check(client.SetAVTransportURI(t.Context(), control, demoA, "demo-a"))
			round23Await(t, work)()
			attach(demoA)
			check(client.Play(t.Context(), control))
			round23Await(t, work)()
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
			slider, ok := view.AccessByRole(ui.RoleSlider, "播放进度")
			if !ok {
				t.Fatal("missing seek slider")
			}
			b := slider.Bounds
			view.ClickAt(b.X+b.W/2, b.Y+b.H/2)
			assertPosition(time.Minute)
			previousGen := a.player.dlnaMediaGen

			check(client.SetAVTransportURI(t.Context(), control, tc.incoming, "demo-b"))
			check(client.Seek(t.Context(), control, 45*time.Second))
			a.dlnaPositionMu.Lock()
			pendingGen, pendingSeq := a.dlnaActiveMediaGen, a.dlnaSeekSeq
			a.dlnaPositionMu.Unlock()
			if previousGen == 0 || pendingGen <= previousGen || a.activePlayerURL() != demoA {
				t.Fatalf("expected old player and new SOAP media, player=%d receiver=%d", previousGen, pendingGen)
			}
			view.Key(0, ui.KeyHome)
			if pos := a.currentPlayerPosition(); pos != 0 {
				t.Fatalf("Home did not seek the old player: %v", pos)
			}
			assertPosition(45 * time.Second)
			check(client.Play(t.Context(), control))
			if tc.closePlayer {
				a.closePlayerSession()
			} else {
				view.Key(0, ui.KeySpace)
				if a.player.playing {
					t.Fatal("Space did not pause the old player")
				}
			}
			if body := round28SOAP(t, control, "GetTransportInfo"); !strings.Contains(body, "<CurrentTransportState>PLAYING</CurrentTransportState>") {
				t.Errorf("old media control changed the receiver transport: %s", body)
			}
			assertPosition(45 * time.Second)
			a.dlnaPositionMu.Lock()
			seq, pos, dur := a.dlnaSeekSeq, a.dlnaPosNano.Load(), a.dlnaDurNano.Load()
			a.dlnaPositionMu.Unlock()
			if seq != pendingSeq || pos != int64(45*time.Second) || dur != 0 {
				t.Fatalf("old media controls changed queued seek: seq=%d (was %d), pos=%v, dur=%v", seq, pendingSeq, time.Duration(pos), time.Duration(dur))
			}

			round23Await(t, work)() // SetAVTransportURI
			round23Await(t, work)() // Seek
			attach(tc.incoming)
			round23Await(t, work)() // Play
			if a.activePlayerURL() != tc.incoming || a.player.dlnaMediaGen != pendingGen || !a.player.playing ||
				a.currentPlayerPosition() != 45*time.Second || a.dlnaPendingSeekCount.Load() != 0 {
				t.Fatalf("new player URL=%q, generation=%d, playing=%t, position=%v, pending=%d",
					a.activePlayerURL(), a.player.dlnaMediaGen, a.player.playing, a.currentPlayerPosition(), a.dlnaPendingSeekCount.Load())
			}
			assertPosition(45 * time.Second)
		})
	}
}

func TestRound32MergedM3UExportsUseEachStalkerRouteOwner(t *testing.T) {
	const primary = "http://127.0.0.1/demo-a"
	const resolved = "http://127.0.0.1/demo-b"
	var accepted, missingHeader atomic.Int32
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "create_link":
			if r.Header.Get("X-Demo") != "sample-header" {
				missingHeader.Add(1)
				http.Error(w, "demo-b", http.StatusForbidden)
				return
			}
			if r.URL.Query().Get("cmd") != "demo-b" || r.Header.Get("X-Other") != "" {
				t.Errorf("unexpected Stalker request: %s %v", r.URL, r.Header)
			}
			accepted.Add(1)
			_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+resolved+`"}}`)
		default:
			_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
		}
	}))
	defer portal.Close()
	endpoint := portal.URL + "/portal.php"
	stalker := &model.Config{ID: "demo-b", Type: model.ConfigTypeStalker, RemoteURL: endpoint, Password: "demo-b",
		Headers: map[string]string{"X-Demo": "sample-header"}, MetaData: map[string]string{"endpoint": endpoint, "token": "demo-a"}}
	merged := model.Channel{model.KeyName: "demo-a", model.KeyURL: primary}
	merged.SetSubChannels([]model.Channel{{model.KeyName: "demo-b", model.KeyStalkerCmd: "demo-b",
		model.KeyStalkerPortal: endpoint, model.KeyStalkerMAC: "DEMO-B"}})
	cfg := &model.Config{ID: "demo-a", Type: model.ConfigTypeRemote, Channels: []model.Channel{merged},
		Headers: map[string]string{"X-Other": "demo-a"}}
	for _, kind := range []string{"Favorites", "Configs", "Batch"} {
		t.Run(kind, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "demo-a.m3u")
			work := make(chan func(), 1)
			a := &app{configs: []*model.Config{cfg, stalker}, favorites: []model.Favorite{{Channel: merged}},
				dispatchFn: func(fn func()) { work <- fn },
				testSaveM3UDialog: func(mygo.SaveDialogOptions) (string, error) {
					return out, nil
				}}
			before := accepted.Load()
			switch kind {
			case "Favorites":
				a.exportFavoritesM3UAsync()
			case "Configs":
				a.exportConfigM3UAsync(cfg)
			case "Batch":
				a.exportSelectedChannelsM3UAsync(cfg, cfg.Channels)
			}
			round23Await(t, work)()
			raw, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := m3u.ParseString(string(raw))
			if err != nil || len(parsed.Channels) != 1 || parsed.Channels[0].URL() != primary {
				t.Fatalf("exported playlist=%s, parse error=%v", raw, err)
			}
			subs := parsed.Channels[0].SubChannels()
			if len(subs) != 1 || subs[0].URL() != resolved || accepted.Load() != before+1 || missingHeader.Load() != 0 ||
				strings.Contains(string(raw), "sample-header") || len(a.pendingToasts) != 1 || a.pendingToasts[0].Type != "success" {
				t.Fatalf("exported playlist=%s, accepted=%d, without header=%d, notices=%+v", raw, accepted.Load()-before, missingHeader.Load(), a.pendingToasts)
			}
		})
	}

	wrong := &model.Config{ID: "demo-a", Type: model.ConfigTypeStalker, RemoteURL: "http://127.0.0.1/demo-a",
		Password: "demo-a", Headers: map[string]string{"X-Demo": "sample-header", "X-Other": "demo-a"}}
	a := &app{configs: []*model.Config{wrong, stalker}}
	content, exported, skipped, err := a.buildExportM3U(t.Context(), nil, []model.Channel{merged}, []string{wrong.ID}, nil)
	if err != nil || exported != 2 || skipped != 0 || !strings.Contains(content, resolved) {
		t.Fatalf("detached Stalker route: exported=%d, skipped=%d, error=%v\n%s", exported, skipped, err, content)
	}
	duplicate := shallowCloneConfig(stalker)
	duplicate.ID = "demo-a.demo-b"
	a.configs = append(a.configs, duplicate)
	before := accepted.Load()
	content, exported, skipped, err = a.buildExportM3U(t.Context(), wrong, []model.Channel{merged}, nil, nil)
	if err != nil || exported != 1 || skipped != 1 || accepted.Load() != before || missingHeader.Load() == 0 || strings.Contains(content, resolved) {
		t.Fatalf("ambiguous Stalker route: exported=%d, skipped=%d, error=%v\n%s", exported, skipped, err, content)
	}
}
