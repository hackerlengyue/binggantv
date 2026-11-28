package main

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/store"
	"kankan/internal/subtitle"
)

type staticFrameDecoder struct {
	sent bool
}

func (d *staticFrameDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	return ui.VideoFrame{Image: img, Duration: 5 * time.Second}, nil
}

func (d *staticFrameDecoder) Rewind() error {
	d.sent = false
	return nil
}

func (d *staticFrameDecoder) Duration() time.Duration {
	return 5 * time.Second
}

func newTestAppWithStore(t *testing.T) *app {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "kankan.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })
	return a
}

func newTestVideoPlayer(t *testing.T) *ui.VideoPlayer {
	t.Helper()
	vp, err := ui.NewVideoPlayer(&staticFrameDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	t.Cleanup(vp.Close)
	return vp
}

func TestRound10FusionAudioVideoMountedAndSilencesMainVideoWithoutMute(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := model.Channel{
		model.KeyName: "Fusion CH",
		model.KeyURL:  "http://example.test/video.m3u8",
	}
	ch.EnsureKey()
	a.player.channel = ch
	a.player.volume = 0.8
	a.player.muted = false

	vp := newTestVideoPlayer(t)
	audioVP := newTestVideoPlayer(t)
	a.attachVideoPlayer(vp, audioVP, nil, nil, ch.URL(), "", nil, "", true, false, a.player.loadReqID)

	if vp.Volume() != 0 || vp.Muted() {
		t.Fatalf("expected main video silenced via Volume(0) without Muted(true), got vol=%v muted=%v", vp.Volume(), vp.Muted())
	}
	if audioVP.Volume() != 0.8 || audioVP.Muted() {
		t.Fatalf("expected fusion audio volume=0.8 muted=false, got vol=%v muted=%v", audioVP.Volume(), audioVP.Muted())
	}
	if a.player.fusionEngine == nil {
		t.Fatal("expected fusionEngine to be initialized")
	}

	_ = ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 960, 600)

	if !a.player.fusionAudioMounted {
		t.Fatal("expected pw-fusion-audio to be mounted during playerView render")
	}
}

func TestRound10FFmpegHLSKeepsSourceTargetForEmbeddedSubtitlesAndTrack0ForASR(t *testing.T) {
	a := newTestAppWithStore(t)
	cfg := &model.Config{
		ID:      "cfg-sub-target",
		Title:   "SubTarget",
		Type:    model.ConfigTypeLocal,
		Headers: map[string]string{"X-Test": "ok"},
	}
	a.configs = []*model.Config{cfg}
	a.player.configID = cfg.ID
	a.player.channel = model.Channel{
		model.KeyName: "MultiTrack",
		model.KeyURL:  "http://origin.test/multi.ts",
	}
	a.player.audioTrackIdx = 2
	a.player.relaySess = &player.Session{
		RelayMode: "ffmpeg-hls",
		LocalURL:  "http://127.0.0.1:45678/hls/abc/index.m3u8",
	}

	embTarget, _, embHdrs, _, _ := a.currentSubtitleStreamTarget("http://origin.test/multi.ts", false)
	if embTarget != "http://origin.test/multi.ts" {
		t.Fatalf("embedded subtitle target = %q; want original stream URL to preserve all tracks", embTarget)
	}
	if embHdrs["X-Test"] != "ok" {
		t.Fatalf("expected config headers for embedded subtitle extraction, got %+v", embHdrs)
	}

	asrTarget, _, _, _, asrTrack := a.currentSubtitleStreamTarget("http://origin.test/multi.ts", true)
	if asrTarget != a.player.relaySess.LocalURL {
		t.Fatalf("ASR target = %q; want ffmpeg-hls LocalURL %q", asrTarget, a.player.relaySess.LocalURL)
	}
	if asrTrack != 0 {
		t.Fatalf("ASR audioTrackIdx for ffmpeg-hls = %d; want 0 (already mapped by FFmpeg)", asrTrack)
	}
}

func TestRound10StaleCueTranslationDiscardedAfterTranslatorConfigChange(t *testing.T) {
	a := newTestAppWithStore(t)
	var dispatched []func()
	var mu sync.Mutex
	doneCh := make(chan struct{}, 2)
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		dispatched = append(dispatched, fn)
		mu.Unlock()
		select {
		case doneCh <- struct{}{}:
		default:
		}
	}

	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		_, _ = io.WriteString(w, `{"result":"旧语言译文"}`)
	}))
	defer srv.Close()

	a.settings.subProvider = "MTranServer"
	a.settings.subMTranURL = srv.URL
	a.settings.subTargetLang = "简体中文"
	a.subTranslator = subtitle.NewTranslator(a.buildTranslatorConfig())

	a.player.channel = model.Channel{model.KeyName: "SubCh", model.KeyURL: "http://example.test/v.mp4"}
	a.player.subtitleMode = 3
	a.player.subCues = []subtitle.Cue{{Start: 0, End: 10 * time.Second, Text: "Hello"}}

	_ = ui.NewTester(func(c *ui.Context) {
		a.renderPlayerSubtitleOverlay(c, 2*time.Second)
	}, 640, 360)

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight cue translation request")
	}

	// Change target language while translation is still in flight.
	a.settings.subTargetLang = "日本語"
	a.syncSubtitleTranslator()

	// Release old translation and flush dispatched UI callback.
	close(release)
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for translation callback dispatch")
	}
	mu.Lock()
	cbs := append([]func(){}, dispatched...)
	mu.Unlock()
	for _, fn := range cbs {
		fn()
	}

	if got := a.player.subCues[0].Translated; got != "" {
		t.Fatalf("stale translation overwrote cue after translator config change: got %q, want empty", got)
	}
}

func TestRound10RefreshPreservesReorderedSeqAcrossSubsequentConfigEdit(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kankan.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newAppWithStore(st)
	cfgA := &model.Config{ID: "ord-a", Title: "Alpha", Type: model.ConfigTypeRemote, RemoteURL: "http://example.test/a.m3u", Seq: 0}
	cfgB := &model.Config{ID: "ord-b", Title: "Beta", Type: model.ConfigTypeRemote, RemoteURL: "http://example.test/b.m3u", Seq: 1}
	if err := a.saveAndActivateConfig(cfgA, true); err != nil {
		t.Fatalf("save A: %v", err)
	}
	if err := a.saveAndActivateConfig(cfgB, false); err != nil {
		t.Fatalf("save B: %v", err)
	}

	// Capture base snapshot of ord-a BEFORE reorder (with stale Seq=0).
	startRev := a.configRevs["ord-a"]
	expectedDBRev := a.findConfigByID("ord-a").Rev
	baseSnap := shallowCloneConfig(a.findConfigByID("ord-a"))

	// Reorder so ord-b is first (seq=0) and ord-a is second (seq=1).
	if err := st.ReorderConfigs([]string{"ord-b", "ord-a"}); err != nil {
		t.Fatalf("ReorderConfigs: %v", err)
	}
	a.findConfigByID("ord-b").Seq = 0
	a.findConfigByID("ord-a").Seq = 1

	// Commit background refresh built from pre-reorder baseSnap (Seq=0).
	refreshed := cloneConfig(baseSnap)
	refreshed.Channels = []model.Channel{{model.KeyName: "Ch1", model.KeyURL: "http://example.test/1.m3u8"}}
	prepared, err := prepareRefreshedConfig(baseSnap, baseSnap.Channels, refreshed, nil)
	if err != nil {
		t.Fatalf("prepareRefreshedConfig: %v", err)
	}
	newRev, err := st.SavePreparedConfigCASWithDeps(prepared, expectedDBRev, nil)
	if err != nil {
		t.Fatalf("SavePreparedConfigCASWithDeps: %v", err)
	}
	applied, err := a.applyPreparedCommittedRefresh("ord-a", startRev, nil, prepared, newRev, true, nil)
	if err != nil || !applied {
		t.Fatalf("applyPreparedCommittedRefresh: applied=%v err=%v", applied, err)
	}
	if got := a.findConfigByID("ord-a").Seq; got != 1 {
		t.Fatalf("ord-a in-memory Seq after refresh = %d; want 1", got)
	}

	// Now perform an ordinary config edit on ord-a and verify order in SQLite remains ord-b, ord-a.
	edited := cloneConfig(a.findConfigByID("ord-a"))
	edited.Title = "Alpha Renamed"
	if err := a.saveAndActivateConfig(edited, false); err != nil {
		t.Fatalf("save edited ord-a: %v", err)
	}
	listed, err := st.ListConfigs()
	if err != nil {
		t.Fatalf("ListConfigs: %v", err)
	}
	if len(listed) != 2 || listed[0].ID != "ord-b" || listed[1].ID != "ord-a" {
		t.Fatalf("config order regressed after refresh + edit: got [%s(seq=%d), %s(seq=%d)]",
			listed[0].ID, listed[0].Seq, listed[1].ID, listed[1].Seq)
	}
}

func TestRound10DLNAReceiverPlayPauseStopGuardAndStopZeroesPosition(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }

	a.dlnaRecv = &dlna.Receiver{
		FriendlyName: "test-recv",
		PositionProvider: func() (time.Duration, time.Duration) {
			return 38 * time.Second, time.Minute
		},
	}
	addr, err := a.dlnaRecv.Start(context.Background())
	if err != nil && addr == "" {
		t.Fatalf("Receiver.Start: %v", err)
	}
	defer a.dlnaRecv.Stop()

	// Set up receiver handler through app logic without starting a second listener.
	a.dlnaRecvRunning = true
	a.dlnaRecvGen = 1
	a.dlnaLastReceivedURL = "http://cast.test/movie.mp4"

	// User locally switches to an unrelated local video URL B and pauses it.
	vp := newTestVideoPlayer(t)
	vp.Pause()
	a.player.video = vp
	a.player.playing = false
	a.player.channel = model.Channel{model.KeyName: "Local B", model.KeyURL: "http://local.test/other.mp4"}
	a.dlnaPosNano.Store(int64(38 * time.Second))
	a.dlnaDurNano.Store(int64(time.Minute))

	// Simulate app OnReceive logic: remote Play for movie.mp4 must NOT resume unrelated Local B.
	// Attach real OnReceive handler by restarting receiver cleanly.
	a.stopDLNAReceiver()
	a.dlnaRecv = &dlna.Receiver{FriendlyName: "test-recv-2"}
	a.startDLNAReceiver()
	defer a.stopDLNAReceiver()

	a.dlnaLastReceivedURL = "http://cast.test/movie.mp4"
	a.player.video = vp
	a.player.playing = true
	a.player.channel = model.Channel{model.KeyName: "Local B", model.KeyURL: "http://local.test/other.mp4"}
	a.dlnaPosNano.Store(int64(38 * time.Second))
	a.dlnaDurNano.Store(int64(time.Minute))

	// Remote Pause must NOT pause unrelated Local B.
	a.dlnaRecv.OnReceive(dlna.ReceivedMedia{Action: "Pause", URL: "http://cast.test/movie.mp4"})
	if !a.player.playing {
		t.Fatal("remote DLNA Pause paused an unrelated local video")
	}

	// Remote Stop must clear dlnaPosNano/dlnaDurNano and must NOT stop unrelated Local B.
	a.dlnaRecv.OnReceive(dlna.ReceivedMedia{Action: "Stop", URL: "http://cast.test/movie.mp4"})
	if a.dlnaPosNano.Load() != 0 || a.dlnaDurNano.Load() != 0 {
		t.Fatalf("DLNA Stop left stale position/duration: pos=%d dur=%d", a.dlnaPosNano.Load(), a.dlnaDurNano.Load())
	}
	if a.player.video == nil {
		t.Fatal("remote DLNA Stop closed unrelated local video")
	}

	// Remote Play for movie.mp4 when Local B is active must switch to movie.mp4 instead of resuming Local B.
	a.dlnaLastReceivedURL = "http://cast.test/movie.mp4"
	a.player.playing = false
	a.dlnaRecv.OnReceive(dlna.ReceivedMedia{Action: "Play", URL: "http://cast.test/movie.mp4", Title: "Cast Movie"})
	if got := a.activePlayerURL(); got != "http://cast.test/movie.mp4" {
		t.Fatalf("remote DLNA Play did not switch back to received URL: active=%q", got)
	}

	// Verify SOAP GetPositionInfo reports 00:00:00 after Stop even if PositionProvider returns stale 38s/1m.
	recv2 := &dlna.Receiver{
		FriendlyName: "soap-stop-test",
		DisableSSDP:  true,
		PositionProvider: func() (time.Duration, time.Duration) {
			return 38 * time.Second, time.Minute
		},
	}
	addr2, err := recv2.Start(context.Background())
	if err != nil && addr2 == "" {
		t.Fatalf("recv2.Start: %v", err)
	}
	defer recv2.Stop()

	soapPost := func(action, body string) string {
		t.Helper()
		env := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>%s</s:Body></s:Envelope>`, body)
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr2+"/AVTransport/control", strings.NewReader(env))
		req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
		req.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:AVTransport:1#`+action+`"`)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("SOAP %s: %v", action, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return string(raw)
	}
	soapPost("SetAVTransportURI", `<u:SetAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID><CurrentURI>http://cast.test/a.mp4</CurrentURI><CurrentURIMetaData></CurrentURIMetaData></u:SetAVTransportURI>`)
	soapPost("Play", `<u:Play xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID><Speed>1</Speed></u:Play>`)
	soapPost("Stop", `<u:Stop xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID></u:Stop>`)
	posXML := soapPost("GetPositionInfo", `<u:GetPositionInfo xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><InstanceID>0</InstanceID></u:GetPositionInfo>`)
	if !strings.Contains(posXML, "<RelTime>00:00:00</RelTime>") || !strings.Contains(posXML, "<TrackDuration>00:00:00</TrackDuration>") {
		t.Fatalf("GetPositionInfo after Stop leaked stale position/duration: %s", posXML)
	}
}

func TestRound10ChannelSwitchCancelsDLNADiscoveryAndDirectFallbackReleasesSleepLock(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }

	ctx, cancel := context.WithCancel(context.Background())
	a.player.dlnaModalOpen = true
	a.player.dlnaScanning = true
	a.player.dlnaScanReqID = 7
	a.player.dlnaScanCancel = cancel

	ch := model.Channel{model.KeyName: "CH2", model.KeyURL: "http://example.test/ch2.m3u8"}
	ch.EnsureKey()
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	if a.player.dlnaModalOpen {
		t.Fatal("expected DLNA modal to be dismissed when opening another channel")
	}
	if a.player.dlnaScanning {
		t.Fatal("expected dlnaScanning to be false after opening another channel")
	}
	if a.player.dlnaScanReqID == 7 {
		t.Fatal("expected dlnaScanReqID to advance when cancelling discovery")
	}
	if ctx.Err() == nil {
		t.Fatal("expected prior DLNA discovery context to be cancelled")
	}

	// Direct-fallback cast (Enhanced=false, err=nil) must release castSleepRelease.
	tvRecv := &dlna.Receiver{
		FriendlyName: "Mock TV",
		DisableSSDP:  true,
	}
	tvAddr, err := tvRecv.Start(context.Background())
	if err != nil && tvAddr == "" {
		t.Fatalf("tvRecv.Start: %v", err)
	}
	defer tvRecv.Stop()

	var released atomic.Bool
	a.castSleepRelease = func() { released.Store(true) }
	done := make(chan struct{})
	origDispatch := a.dispatchFn
	a.dispatchFn = func(fn func()) {
		origDispatch(fn)
		select {
		case <-done:
		default:
			close(done)
		}
	}
	dev := dlna.Device{
		ID:             "tv-1",
		FriendlyName:   "Mock TV",
		AVTransportURL: "http://" + tvAddr + "/AVTransport/control",
	}
	// Trigger enhanced=true cast on an unreachable stream URL so local FFmpeg relay fails fast
	// and dlnaCtrl.Cast falls back to direct cast (err == nil, st.Enhanced == false).
	a.player.dlnaEnhanced = true
	a.player.channel = model.Channel{model.KeyName: "CastCh", model.KeyURL: "http://127.0.0.1:1/unreachable.ts"}
	a.castToDLNADeviceAsync(dev)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for enhanced->direct fallback cast callback")
	}
	if a.player.dlnaStatus.Enhanced {
		t.Fatalf("expected direct fallback status Enhanced=false, got %+v", a.player.dlnaStatus)
	}
	if a.player.dlnaStatus.Error != "" {
		t.Fatalf("expected successful direct fallback cast, got err=%q", a.player.dlnaStatus.Error)
	}
	if !released.Load() {
		t.Fatal("expected castSleepRelease to be released when enhanced cast falls back to direct playback")
	}
}
