package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/parser/m3u"
)

func TestRound33MergeExportsDoNotUseUnrelatedStalkerSettings(t *testing.T) {
	const primary = "http://127.0.0.1/demo-a"
	const alternate = "http://127.0.0.1/demo-b"
	for _, matches := range []struct {
		name  string
		count int
	}{{"no matching config", 0}, {"ambiguous matching configs", 2}} {
		t.Run(matches.name, func(t *testing.T) {
			for _, batch := range []struct {
				name     string
				selected bool
			}{{"config", false}, {"batch", true}} {
				t.Run(batch.name, func(t *testing.T) {
					var links atomic.Int32
					portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if demo := r.Header.Get("X-Demo"); demo != "" {
							t.Errorf("portal received the Merge header %q", demo)
						}
						switch r.URL.Query().Get("action") {
						case "create_link":
							links.Add(1)
							_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+alternate+`"}}`)
						default:
							_, _ = io.WriteString(w, `{"js":{"token":"demo-a"}}`)
						}
					}))
					defer portal.Close()
					endpoint := portal.URL + "/portal.php"
					ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: primary}
					ch.SetSubChannels([]model.Channel{{model.KeyName: "demo-b", model.KeyStalkerCmd: "demo-b",
						model.KeyStalkerPortal: endpoint, model.KeyStalkerMAC: "demo-b"}})
					merge := &model.Config{ID: "demo-a", Type: model.ConfigTypeMerge, Channels: []model.Channel{ch},
						Headers: map[string]string{"X-Demo": "sample-header"}}
					out := filepath.Join(t.TempDir(), "demo-a.m3u")
					work := make(chan func(), 1)
					a := &app{configs: []*model.Config{merge}, dispatchFn: func(fn func()) { work <- fn },
						testSaveM3UDialog: func(mygo.SaveDialogOptions) (string, error) { return out, nil }}
					for _, id := range []string{"demo-b", "demo-b.demo-a"}[:matches.count] {
						a.configs = append(a.configs, &model.Config{ID: id, Type: model.ConfigTypeStalker, RemoteURL: endpoint, Password: "demo-b"})
					}
					if batch.selected {
						proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							t.Errorf("Stalker request reached the Merge proxy: %s", r.URL)
							w.WriteHeader(http.StatusBadGateway)
						}))
						defer proxy.Close()
						host, port, err := net.SplitHostPort(proxy.Listener.Addr().String())
						if err != nil {
							t.Fatal(err)
						}
						merge.ProxyID = "demo-b"
						a.userProxies = []model.UserProxy{{ID: merge.ProxyID, Type: "HTTP", Host: host, Port: port}}
						a.exportSelectedChannelsM3UAsync(merge, merge.Channels)
					} else {
						a.exportConfigM3UAsync(merge)
					}
					round23Await(t, work)()
					raw, err := os.ReadFile(out)
					if err != nil {
						t.Fatal(err)
					}
					parsed, err := m3u.ParseString(string(raw))
					if err != nil || len(parsed.Channels) != 1 || parsed.Channels[0].URL() != primary {
						t.Fatalf("playlist=%s, parse error=%v", raw, err)
					}
					subs := parsed.Channels[0].SubChannels()
					if len(subs) != 1 || subs[0].URL() != alternate || links.Load() != 1 {
						t.Fatalf("playlist=%s, portal link requests=%d", raw, links.Load())
					}
				})
			}
		})
	}
}

func TestRound33DLNASeekAfterStopAppliesOnPlay(t *testing.T) {
	const media = "http://127.0.0.1/demo-a"
	const target = 45 * time.Second
	a, control, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	apply := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		round23Await(t, work)()
	}
	assertSOAP := func(want time.Duration) {
		t.Helper()
		info, err := client.GetPositionInfo(t.Context(), control)
		if err != nil || info.RelTime != want {
			t.Fatalf("GetPositionInfo=%+v, error=%v, want %v", info, err, want)
		}
	}
	ctx := t.Context()
	apply(client.SetAVTransportURI(ctx, control, media, "demo-a"))
	apply(client.Play(ctx, control))
	apply(client.Stop(ctx, control))
	if a.player.sessionActive || a.dlnaLastReceivedURL != "" {
		t.Fatalf("Stop left player active=%t, URL=%q", a.player.sessionActive, a.dlnaLastReceivedURL)
	}
	apply(client.Seek(ctx, control, target))
	assertSOAP(target)
	if a.dlnaPendingSeek == nil || *a.dlnaPendingSeek != target || a.player.sessionActive {
		t.Fatal("stopped player did not retain the seek for the next Play")
	}
	apply(client.Play(ctx, control))
	vp := newRound27Video(t, &round26VideoDecoder{})
	a.attachVideoPlayer(vp, nil, nil, nil, media, "", nil, "", false, false, a.player.loadReqID)
	if a.activePlayerURL() != media || !a.player.playing || a.currentPlayerPosition() != target || a.dlnaPendingSeek != nil {
		t.Fatalf("Play resumed URL=%s, playing=%t, position=%v, pending=%v", a.activePlayerURL(), a.player.playing, a.currentPlayerPosition(), a.dlnaPendingSeek)
	}
	assertSOAP(target)

	apply(client.SetAVTransportURI(ctx, control, "", ""))
	var fault *dlna.SOAPFault
	if err := client.Seek(ctx, control, target); !errors.As(err, &fault) || fault.Code != 701 {
		t.Fatalf("Seek with empty URI = %v, want SOAP fault 701", err)
	}
	assertSOAP(0)
	if a.dlnaPendingSeek != nil || a.dlnaPendingSeekCount.Load() != 0 {
		t.Fatal("Seek with empty URI left a pending seek")
	}
}
