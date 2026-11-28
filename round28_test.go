package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/subtitle"
)

const round28MediaURL = "http://127.0.0.1/demo-a"

func round28SOAP(t *testing.T, endpoint, action string) string {
	t.Helper()
	body := `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:` + action + ` xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID></u:` + action + `></s:Body></s:Envelope>`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:AVTransport:1#`+action+`"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %s %s (%v)", action, resp.Status, data, err)
	}
	return string(data)
}

func TestRound28SingleItemPreparedPlaybackDoesNotRestart(t *testing.T) {
	a, endpoint, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	if err := client.SetAVTransportURI(t.Context(), endpoint, round28MediaURL, "demo-a"); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	loadID := a.player.loadReqID
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
	for _, key := range []ui.Key{ui.KeyUp, ui.KeyDown} {
		view.Key(0, key)
		if a.player.playing || a.player.loadReqID != loadID {
			t.Errorf("channel key %v restarted prepared media", key)
		}
	}
	if body := round28SOAP(t, endpoint, "GetTransportInfo"); !strings.Contains(body, "<CurrentTransportState>STOPPED</CurrentTransportState>") {
		t.Fatalf("transport: %s", body)
	}
}

func TestRound28OrdinaryChannelWithReceivedURLSurvivesStop(t *testing.T) {
	a, endpoint, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	if err := client.SetAVTransportURI(t.Context(), endpoint, round28MediaURL, "demo-a"); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	demoB := model.Channel{model.KeyName: "demo-b", model.KeyURL: round28MediaURL}
	a.openChannelInPlayerFromConfig("", demoB, []model.Channel{demoB}, 0)
	if err := client.Stop(t.Context(), endpoint); err != nil {
		t.Fatal(err)
	}
	round23Await(t, work)()
	if !a.player.sessionActive || !a.player.playing || a.player.channel.Name() != "demo-b" {
		t.Fatalf("receiver Stop cleared ordinary playback: %v", a.player.channel)
	}
}

func TestRound28ReceiverCommandsStayWithOwnedSession(t *testing.T) {
	a, endpoint, work := round26Receiver(t)
	a.player.volume, a.player.muted = 0.75, false
	client := dlna.NewClient(nil)
	rendering := strings.Replace(endpoint, "/AVTransport/", "/RenderingControl/", 1)
	run := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		round23Await(t, work)()
	}
	run(client.SetAVTransportURI(t.Context(), endpoint, round28MediaURL, "demo-a"))
	run(client.Play(t.Context(), endpoint))
	run(client.SetVolume(t.Context(), rendering, 40))
	run(client.SetMute(t.Context(), rendering, true))
	if !a.isCurrentDLNAReceivedMedia() || a.player.volume != 0.4 || !a.player.muted {
		t.Fatal("renderer controls did not reach the received session")
	}

	a.player.playlist = append(a.player.playlist, model.Channel{
		model.KeyName: "demo-b", model.KeyURL: round28MediaURL, model.KeyForceBuiltinPlayer: "1",
	})
	a.switchPlayerChannel(1, false)
	if a.player.volume != 0.75 || a.player.muted {
		t.Fatalf("ordinary audio after switching: volume=%v muted=%t", a.player.volume, a.player.muted)
	}
	if body := round28SOAP(t, endpoint, "GetTransportInfo"); !strings.Contains(body, "<CurrentTransportState>STOPPED</CurrentTransportState>") {
		t.Fatalf("switching to a channel with the same URL left the receiver playing: %s", body)
	}
	vp := newRound27Video(t, &round26VideoDecoder{})
	a.attachVideoPlayer(vp, nil, nil, nil, round28MediaURL, "", nil, "", false, false, a.player.loadReqID)
	a.seekPlayerTo(10*time.Second, 2*time.Minute)
	ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480).Frame()
	if pos, dur := a.dlnaRecv.PositionProvider(); pos >= 0 || dur != 0 {
		t.Errorf("ordinary playback reported its position to the receiver: %v of %v", pos, dur)
	}
	if err := client.Pause(t.Context(), endpoint); err == nil || !strings.Contains(err.Error(), "701") {
		t.Fatalf("expected UPnP 701 fault pausing stopped receiver, got %v", err)
	}
	run(client.SetVolume(t.Context(), rendering, 80))
	run(client.SetMute(t.Context(), rendering, false))
	run(client.Seek(t.Context(), endpoint, 30*time.Second))
	if !a.player.playing || a.player.volume != 0.75 || a.player.muted || a.currentPlayerPosition() >= 30*time.Second {
		t.Fatalf("receiver mutated ordinary playback: playing=%t volume=%v muted=%t position=%v",
			a.player.playing, a.player.volume, a.player.muted, a.currentPlayerPosition())
	}
	if a.dlnaPendingSeek == nil || *a.dlnaPendingSeek != 30*time.Second {
		t.Fatal("receiver did not retain its pending seek")
	}
	run(client.Play(t.Context(), endpoint))
	if !a.isCurrentDLNAReceivedMedia() || a.player.channel.Name() != "demo-a" || a.currentPlayerPosition() != 30*time.Second {
		t.Fatal("Play did not reopen the received session at the pending seek")
	}
	if a.player.volume != 0.8 || a.player.muted {
		t.Fatalf("received audio after Play: volume=%v muted=%t", a.player.volume, a.player.muted)
	}
}

func TestRound28ReceivedPositionAfterLocalSeekToZero(t *testing.T) {
	a, endpoint, work := round26Receiver(t)
	client := dlna.NewClient(nil)
	run := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		round23Await(t, work)()
	}
	run(client.SetAVTransportURI(t.Context(), endpoint, round28MediaURL, "demo-a"))
	if pos, _ := a.dlnaRecv.PositionProvider(); pos >= 0 || a.dlnaPosNano.Load() != 0 {
		t.Errorf("unattached position: provider=%v, cached=%v", pos, a.dlnaPosNano.Load())
	}
	vp := newRound27Video(t, &round26VideoDecoder{})
	a.attachVideoPlayer(vp, nil, nil, nil, round28MediaURL, "", nil, "", false, false, a.player.loadReqID)
	if pos, dur := a.dlnaRecv.PositionProvider(); pos != 0 || dur != 2*time.Minute {
		t.Errorf("initial attachment telemetry: position=%v, duration=%v", pos, dur)
	}
	run(client.Play(t.Context(), endpoint))
	run(client.Seek(t.Context(), endpoint, 30*time.Second))
	run(client.Pause(t.Context(), endpoint))
	assertPosition := func(want time.Duration) {
		t.Helper()
		got, err := client.GetPositionInfo(t.Context(), endpoint)
		if err != nil || got.RelTime != want || got.TrackDuration != 2*time.Minute {
			t.Errorf("GetPositionInfo = %+v, error=%v, want %v of 2m", got, err, want)
		}
	}
	assertPosition(30 * time.Second)
	a.seekPlayerTo(0, vp.Duration())
	assertPosition(0)
	run(client.SetAVTransportURI(t.Context(), endpoint, "http://127.0.0.1/demo-b", "demo-b"))
	if pos, dur := a.dlnaRecv.PositionProvider(); pos >= 0 || dur != 0 {
		t.Errorf("replacing the received URI preserved position=%v, duration=%v", pos, dur)
	}
}

func TestRound28ShortHTTPVideoHasSeekSlider(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: round28MediaURL}
	vp := newTestVideoPlayer(t)
	a.attachVideoPlayer(vp, nil, nil, nil, round28MediaURL, "", nil, "", false, false, a.player.loadReqID)
	if !a.isCurrentMediaFinite(0) || !a.isCurrentMediaFinite(time.Second) {
		t.Error("positive HTTP video duration was treated as live")
	}
	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
	if _, ok := view.AccessByRole(ui.RoleSlider, "播放进度"); !ok {
		t.Error("seek slider missing for a five-second HTTP video")
	}
	capture, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.player.playing = true
	a.player.subASRCancel = cancel
	a.player.subtitleMode = 2
	a.player.subLiveLines = []subtitle.LiveSubtitleLine{{Original: "demo-a"}}
	a.setPlayerPlaying(false)
	if capture.Err() == nil || len(a.player.subLiveLines) != 1 {
		t.Error("pausing the short video did not stop ASR and preserve captions")
	}
	a.seekPlayerTo(time.Second, vp.Duration())
	if a.player.seekPos != 0.2 || len(a.player.subLiveLines) != 0 {
		t.Errorf("short video seek: slider=%v, captions=%v", a.player.seekPos, a.player.subLiveLines)
	}
}

func TestRound28DirectCastRejectsCustomHeaders(t *testing.T) {
	for _, field := range []string{model.KeyHTTPHeader, model.KeyHTTPReferrer, model.KeyHTTPUserAgent} {
		t.Run(field, func(t *testing.T) {
			var calls atomic.Int32
			renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer renderer.Close()
			work := make(chan func(), 1)
			a := &app{dlnaCtrl: dlna.NewController(nil), dispatchFn: func(fn func()) { work <- fn }}
			a.settings.castUserAgent = defaultCastUserAgent
			value := "sample-header"
			if field == model.KeyHTTPHeader {
				value = "X-Sample: sample-header"
			}
			a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: round28MediaURL, field: value}
			dev := dlna.Device{ID: "demo-a", AVTransportURL: renderer.URL}
			a.castToDLNADeviceAsync(dev)
			if a.player.dlnaStatus.Error == "" {
				round23Await(t, work)()
				t.Error("Direct Cast did not reject custom headers before launching the cast")
			}
			if calls.Load() != 0 || !strings.Contains(a.player.dlnaStatus.Error, "自定义请求头") {
				t.Fatalf("renderer calls=%d, cast error=%q", calls.Load(), a.player.dlnaStatus.Error)
			}
		})
	}
}

func TestRound28EnhancedCastWithCustomUARejectsRelayFailure(t *testing.T) {
	var requests atomic.Int32
	renderer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer renderer.Close()
	work := make(chan func(), 1)
	relay := player.NewRelayServer(false)
	defer relay.Close()
	a := &app{dlnaCtrl: dlna.NewController(nil), lanRelaySrv: relay, dispatchFn: func(fn func()) { work <- fn }}
	a.player.dlnaEnhanced = true
	a.settings.castUserAgent = "sample-header"
	a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: "ftp://127.0.0.1/demo-a"}
	a.castToDLNADeviceAsync(dlna.Device{ID: "demo-b", AVTransportURL: renderer.URL})
	round23Await(t, work)()
	if requests.Load() != 0 || a.player.dlnaStatus.Error == "" {
		t.Errorf("failed relay sent %d renderer requests, error=%q", requests.Load(), a.player.dlnaStatus.Error)
	}
}

func TestRound28EnhancedCastUsesKnownDuration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("FFmpeg argument fixture requires a shell")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	t.Setenv("ROUND28_ARGS", argsFile)
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(`#!/bin/sh
for playlist do :; done
printf '%s\n' "$@" > "$ROUND28_ARGS"
printf 'ts' > "${playlist%/*}/seg_00000.ts"
printf '#EXTM3U\n#EXTINF:2,\nseg_00000.ts\n' > "$playlist"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	receiver := &dlna.Receiver{ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	addr, err := receiver.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Stop()
	relay := player.NewRelayServer(false)
	defer relay.Close()
	controller := dlna.NewController(nil)
	defer controller.Stop(context.Background())
	work := make(chan func(), 1)
	a := &app{dlnaCtrl: controller, lanRelaySrv: relay, dispatchFn: func(fn func()) { work <- fn }}
	a.player.dlnaEnhanced = true
	a.player.channel = model.Channel{model.KeyName: "demo-a", model.KeyURL: round28MediaURL}
	vp := newTestVideoPlayer(t)
	a.attachVideoPlayer(vp, nil, nil, nil, round28MediaURL, "", nil, "", false, false, a.player.loadReqID)
	a.castToDLNADeviceAsync(dlna.Device{ID: "demo-b", AVTransportURL: "http://" + addr + "/AVTransport/control"})
	round23Await(t, work)()
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !a.player.dlnaStatus.Enhanced || !strings.Contains(string(args), "-hls_list_size\n0\n") {
		t.Errorf("known duration was lost during Enhanced Cast: status=%+v, args=%s", a.player.dlnaStatus, args)
	}
}

func TestRound28DefaultRouteLogoRecoversAfterFirst503(t *testing.T) {
	var encoded bytes.Buffer
	fill := color.RGBA{R: 253, G: 27, B: 132, A: 255}
	logo := image.NewRGBA(image.Rect(0, 0, 8, 8))
	draw.Draw(logo, logo.Bounds(), image.NewUniform(fill), image.Point{}, draw.Src)
	if err := png.Encode(&encoded, logo); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(encoded.Bytes())
	}))
	defer server.Close()
	a := &app{enableAutoProbes: true}
	ch := model.Channel{model.KeyName: "demo-a", model.KeyTvgLogo: server.URL + "/demo-a.png"}
	view := ui.NewTester(func(c *ui.Context) { a.renderChannelThumbnail(c, nil, ch) }, 100, 80)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if view.FramePending() {
			view.Frame()
		}
		if view.Image().RGBAAt(50, 40) == fill {
			if requests.Load() != 2 {
				t.Errorf("logo recovery used %d requests, want 2", requests.Load())
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("logo never rendered, requests=%d", requests.Load())
		case <-tick.C:
		}
	}
}

func TestRound28LogoCacheFollowsEffectiveSystemProxy(t *testing.T) {
	const logoURL = "http://demo-a/demo-a.png"
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	proxy := func() *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.String() != logoURL {
				t.Errorf("proxy received %s, want %s", req.URL, logoURL)
			}
			_, _ = w.Write(encoded.Bytes())
		}))
		t.Cleanup(server.Close)
		return server
	}
	proxyA, proxyB := proxy(), proxy()
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	work := make(chan func(), 1)
	a := &app{dispatchFn: func(fn func()) { work <- fn }}
	a.settings.useSystemHTTPProxy = true
	var aBitmap *ui.Bitmap
	for i, p := range []*httptest.Server{proxyA, proxyB} {
		t.Setenv("HTTP_PROXY", p.URL)
		if bm := a.getRemoteLogoBitmap(nil, nil, logoURL); bm != nil {
			t.Fatal("new route reused a cached logo")
		}
		round23Await(t, work)()
		bm := a.getRemoteLogoBitmap(nil, nil, logoURL)
		if bm == nil || bm == aBitmap {
			t.Fatalf("missing separate bitmap for proxy %d", i+1)
		}
		aBitmap = bm
	}
}
