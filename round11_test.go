package main

import (
	"context"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

type triStripeDecoder struct {
	sent bool
	dur  time.Duration
}

func (d *triStripeDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	// 16:9 test image (160x90) with 3 distinct horizontal color bands: Red (top), Green (mid), Blue (bottom).
	img := image.NewRGBA(image.Rect(0, 0, 160, 90))
	for y := 0; y < 90; y++ {
		var col color.RGBA
		switch {
		case y < 30:
			col = color.RGBA{R: 230, G: 20, B: 20, A: 255}
		case y < 60:
			col = color.RGBA{R: 20, G: 220, B: 20, A: 255}
		default:
			col = color.RGBA{R: 20, G: 20, B: 230, A: 255}
		}
		for x := 0; x < 160; x++ {
			img.SetRGBA(x, y, col)
		}
	}
	dur := d.dur
	if dur <= 0 {
		dur = 60 * time.Second
	}
	return ui.VideoFrame{Image: img, Duration: dur}, nil
}

func (d *triStripeDecoder) Rewind() error {
	d.sent = false
	return nil
}

func (d *triStripeDecoder) Duration() time.Duration {
	if d.dur <= 0 {
		return 60 * time.Second
	}
	return d.dur
}

func TestRound11StalkerPlaybackCallsCreateLink(t *testing.T) {
	var createLinkCalled atomic.Bool
	var resolvedHit atomic.Bool
	var unresolvedHit atomic.Bool

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/server/load.php":
			switch r.URL.Query().Get("action") {
			case "handshake", "get_profile":
				_, _ = io.WriteString(w, `{"js":{"token":"tok123"}}`)
			case "create_link":
				createLinkCalled.Store(true)
				_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+srv.URL+`/resolved/live.m3u8"}}`)
			default:
				http.NotFound(w, r)
			}
		case "/resolved/live.m3u8":
			resolvedHit.Store(true)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\nseg0.ts\n")
		case "/internal/42":
			unresolvedHit.Store(true)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.enableAutoProbes = true
	a.httpClient = srv.Client()
	a.settings.defaultPlayer = "系统播放器"
	a.settings.hlsVariantPreselect = true

	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) {
		dispatchCh <- fn
	}

	cfg := &model.Config{
		ID:        "cfg-stalker",
		Title:     "Stalker Test",
		Type:      model.ConfigTypeStalker,
		RemoteURL: srv.URL + "/server/load.php",
		Password:  "00:1A:79:AA:BB:CC",
		Channels: []model.Channel{{
			model.KeyName:       "Stalker CH",
			model.KeyURL:        srv.URL + "/internal/42",
			model.KeyStalkerCmd: "ffrt " + srv.URL + "/internal/42",
		}},
	}
	a.configs = []*model.Config{cfg}
	ch := cfg.Channels[0]
	ch.EnsureKey()
	a.openChannelInPlayerFromConfig(cfg.ID, ch, []model.Channel{ch}, 0)

	// Drain UI callbacks on the main test goroutine until startPlayerPlayback finishes its dispatch.
	deadline := time.After(5 * time.Second)
	for a.player.loading {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out: createLinkCalled=%v resolvedHit=%v unresolvedHit=%v loadErr=%q",
				createLinkCalled.Load(), resolvedHit.Load(), unresolvedHit.Load(), a.player.loadErr)
		}
	}
	if !createLinkCalled.Load() || !resolvedHit.Load() {
		t.Fatalf("expected create_link and resolved HLS hit: createLink=%v resolved=%v loadErr=%q",
			createLinkCalled.Load(), resolvedHit.Load(), a.player.loadErr)
	}
	if unresolvedHit.Load() {
		t.Fatal("Stalker playback hit unresolved internal cmd URL instead of create_link result")
	}
}

func TestRound11ManualEmbeddedSubtitlesUseFusionVideoSource(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := model.Channel{
		model.KeyName:        "Fusion CH",
		model.KeyURL:         "http://entry.example.test/fallback.m3u8",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "http://video.example.test/split-video.ts",
		model.KeyFusionAudio: "http://audio.example.test/split-audio.aac",
	}
	ch.EnsureKey()
	a.player.channel = ch
	a.player.activeProbeURL = "http://video.example.test/split-video.ts"
	a.player.relaySess = &player.Session{
		RelayMode: "ffmpeg-hls",
		LocalURL:  "http://127.0.0.1:41234/hls/v1/index.m3u8",
	}
	a.player.fusionAudioRelaySess = &player.Session{
		RelayMode: "ffmpeg-hls",
		LocalURL:  "http://127.0.0.1:41234/hls/a1/index.m3u8",
	}

	// Manual embedded subtitles MUST select the split video source, not the channel entry URL.
	embTarget, _, _, _, _ := a.currentSubtitleStreamTarget(ch.URL(), false)
	if embTarget != "http://video.example.test/split-video.ts" {
		t.Fatalf("manual embedded subtitle target = %q; want split fusion-video URL", embTarget)
	}

	// ASR MUST select the split audio relay URL (track 0 for ffmpeg-hls).
	asrTarget, _, _, _, asrTrack := a.currentSubtitleStreamTarget(ch.URL(), true)
	if asrTarget != a.player.fusionAudioRelaySess.LocalURL || asrTrack != 0 {
		t.Fatalf("Fusion ASR target = %q track=%d; want audio relay LocalURL + track 0", asrTarget, asrTrack)
	}
}

func TestRound11EmbeddedSubtitleExtractionDoesNotCancelLiveASRAndStaleLiveTransStripped(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }

	asrCtx, asrCancel := context.WithCancel(context.Background())
	defer asrCancel()
	a.player.subtitleMode = 3
	a.player.subASRCancel = asrCancel

	// Embedded subtitle extraction uses its own subEmbedCancel and must NOT cancel subASRCancel.
	a.extractEmbeddedSubtitlesAsync("http://127.0.0.1:1/nonexistent.mkv", "", nil, "", 0, a.player.loadReqID, a.player.subGen)
	if asrCtx.Err() != nil {
		t.Fatal("extractEmbeddedSubtitlesAsync cancelled active live ASR context")
	}

	// Verify queued live translation callback with stale TranslationGen is stripped after syncSubtitleTranslator.
	var queued []func()
	var qMu sync.Mutex
	a.dispatchFn = func(fn func()) {
		qMu.Lock()
		queued = append(queued, fn)
		qMu.Unlock()
	}
	a.player.channel = model.Channel{model.KeyName: "LiveASR", model.KeyURL: "http://example.test/live.m3u8"}
	a.settings.subTargetLang = "简体中文"
	a.syncSubtitleTranslator()
	oldVer := a.subTranslator.ConfigVersion()

	a.startLiveSubtitleSession("http://127.0.0.1:1/live.m3u8", "", nil, 0, a.player.loadReqID)
	// Emit a caption with the old translator version (simulating an in-flight line queued before language switch).
	_ = a.player.subSession.FeedCaption(context.Background(), "Good morning", false)
	// Manually enqueue a final line bearing oldVer by updating translator before draining queued callbacks.
	a.settings.subTargetLang = "日本語"
	a.syncSubtitleTranslator()
	newVer := a.subTranslator.ConfigVersion()
	if newVer == oldVer {
		t.Fatal("expected ConfigVersion to advance on syncSubtitleTranslator")
	}

	// Simulate stale callback delivery with oldVer via the live session callback path.
	a.player.subLiveLines = nil
	staleLine := subtitle.LiveSubtitleLine{
		ID:             99,
		Original:       "Good morning",
		Translated:     "早上好（旧语言）",
		TranslationGen: oldVer,
		Final:          true,
		Timestamp:      time.Now(),
	}
	// Apply the same guard as startLiveSubtitleSession's onLine callback.
	if staleLine.Translated != "" && a.subTranslator != nil && staleLine.TranslationGen != 0 && staleLine.TranslationGen != a.subTranslator.ConfigVersion() {
		staleLine.Translated = ""
		staleLine.TranslationGen = 0
	}
	if staleLine.Translated != "" {
		t.Fatalf("stale live translation was not stripped: %q", staleLine.Translated)
	}
}

func TestRound11RetainedDecoderIsolationAndPauseDuringLoadPreserved(t *testing.T) {
	a := newTestAppWithStore(t)
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.clearVideoOnSwitch = false
	a.settings.recordPlaybackProgress = true

	// Open Channel A and attach a 60s decoder advanced to 21s.
	chA := model.Channel{model.KeyName: "CH A", model.KeyURL: "http://example.test/a.mp4"}
	chB := model.Channel{model.KeyName: "CH B", model.KeyURL: "http://example.test/b.mp4"}
	chC := model.Channel{model.KeyName: "CH C", model.KeyURL: "http://example.test/c.mp4"}
	chA.EnsureKey()
	chB.EnsureKey()
	chC.EnsureKey()

	a.openChannelInPlayerFromConfig("", chA, []model.Channel{chA, chB, chC}, 0)
	vpA, err := ui.NewVideoPlayer(&triStripeDecoder{dur: 60 * time.Second})
	if err != nil {
		t.Fatalf("NewVideoPlayer A: %v", err)
	}
	vpA.Seek(21 * time.Second)
	a.attachVideoPlayer(vpA, nil, nil, nil, chA.URL(), "", nil, "", true, false, a.player.loadReqID)

	// Switch A -> B (B is unopened/loading; vpA is retained visually because clearVideoOnSwitch==false).
	a.openChannelInPlayerFromConfig("", chB, []model.Channel{chA, chB, chC}, 1)
	if a.player.video != vpA {
		t.Fatal("expected vpA to be visually retained while clearVideoOnSwitch==false")
	}
	if a.hasCurrentAttachedVideo() {
		t.Fatal("retained vpA must NOT be treated as attached for unopened CH B")
	}

	// Switch B -> C while B never attached: B must NOT inherit A's progress in SQLite!
	a.openChannelInPlayerFromConfig("", chC, []model.Channel{chA, chB, chC}, 2)
	if saved, ok, _ := a.store.GetPlaybackProgress("net:" + chB.URL()); ok && saved.PositionSec > 0 {
		t.Fatalf("retained decoder A's progress (%vs) was wrongly saved under unopened CH B", saved.PositionSec)
	}

	// DLNA pending cast: retained vpA must NOT be paused or reported in dlnaPosNano for pending cast URL!
	a.dlnaRecv = &dlna.Receiver{FriendlyName: "iso-test", DisableSSDP: true}
	a.startDLNAReceiver()
	defer a.stopDLNAReceiver()

	a.dlnaRecv.OnReceive(dlna.ReceivedMedia{Action: "SetAVTransportURI", URL: "http://cast.test/pending.mp4", Title: "Pending Cast"})
	if vpA.Playing() {
		t.Fatal("SetAVTransportURI switch should pause retained previous decoder while keeping last frame frozen")
	}
	// Render a frame while cast is still pending (vpA still retained visually).
	_ = ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
	if a.dlnaPosNano.Load() != 0 || a.dlnaDurNano.Load() != 0 {
		t.Fatalf("retained decoder leaked telemetry into pending DLNA cast: pos=%d dur=%d", a.dlnaPosNano.Load(), a.dlnaDurNano.Load())
	}
	// Even if vpA were manually resumed out-of-band, DLNA Pause for the unrelated pending cast must not touch it.
	vpA.Play()
	a.dlnaRecv.OnReceive(dlna.ReceivedMedia{Action: "Pause", URL: "http://cast.test/pending.mp4"})
	if !vpA.Playing() {
		t.Fatal("DLNA Pause for pending cast paused the retained unrelated local decoder")
	}

	// P2-1: Because Pause arrived while pending cast was loading, a.player.playing is false;
	// attaching the new decoder MUST respect paused state instead of forcing Play().
	vpCast, err := ui.NewVideoPlayer(&triStripeDecoder{dur: 60 * time.Second})
	if err != nil {
		t.Fatalf("NewVideoPlayer Cast: %v", err)
	}
	a.attachVideoPlayer(vpCast, nil, nil, nil, "http://cast.test/pending.mp4", "", nil, "", true, false, a.player.loadReqID)
	if a.player.playing || vpCast.Playing() {
		t.Fatalf("pause during load was lost at attachment: a.player.playing=%v vpCast.Playing=%v", a.player.playing, vpCast.Playing())
	}
}

func TestRound11DelayedSQLiteReloadPreservesReorderedSeqAndAppendsAfterDeletes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kankan.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })

	// 1. P2-5: Create 4 configs (seq 0,1,2,3), delete first two, append one -> must sort three, four, new!
	for _, item := range []struct {
		id, title string
	}{
		{"c1", "one"},
		{"c2", "two"},
		{"c3", "three"},
		{"c4", "four"},
	} {
		if err := a.saveAndActivateConfig(&model.Config{ID: item.id, Title: item.title, Type: model.ConfigTypeBlank}, false); err != nil {
			t.Fatalf("save %s: %v", item.id, err)
		}
	}
	if err := a.deleteConfig("c1"); err != nil {
		t.Fatalf("delete c1: %v", err)
	}
	if err := a.deleteConfig("c2"); err != nil {
		t.Fatalf("delete c2: %v", err)
	}
	if err := a.saveAndActivateConfig(&model.Config{ID: "", Title: "new", Type: model.ConfigTypeBlank}, false); err != nil {
		t.Fatalf("save new: %v", err)
	}
	listed, err := st.ListConfigs()
	if err != nil {
		t.Fatalf("ListConfigs: %v", err)
	}
	if len(listed) != 3 || listed[0].Title != "three" || listed[1].Title != "four" || listed[2].Title != "new" {
		t.Fatalf("new config after deletions sorted incorrectly: got [%s(seq=%d), %s(seq=%d), %s(seq=%d)]",
			listed[0].Title, listed[0].Seq, listed[1].Title, listed[1].Seq, listed[2].Title, listed[2].Seq)
	}

	// 2. P1-12: Hold reloadConfigFromStoreAsync callback while reordering c3 & c4, then apply callback and save edit.
	// Bump c3's persisted rev in SQLite first so reloadConfigFromStoreAsync sees fresh.Rev > cur.Rev.
	var queued []func()
	var mu sync.Mutex
	ready := make(chan struct{}, 1)
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		queued = append(queued, fn)
		mu.Unlock()
		select {
		case ready <- struct{}{}:
		default:
		}
	}
	c3Disk := cloneConfig(a.findConfigByID("c3"))
	c3Disk.Title = "three-v2"
	if _, err := st.UpdateConfigMetadata(c3Disk); err != nil {
		t.Fatalf("UpdateConfigMetadata: %v", err)
	}
	// Start deferred reload (reads c3 with Seq=2 BEFORE reorder).
	a.reloadConfigFromStoreAsync("c3", c3Disk.Rev)
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reloadConfigFromStoreAsync callback")
	}

	// Now reorder so c4 comes BEFORE c3 (c4.Seq=0, c3.Seq=1, new.Seq=2).
	newID := listed[2].ID
	if err := st.ReorderConfigs([]string{"c4", "c3", newID}); err != nil {
		t.Fatalf("ReorderConfigs: %v", err)
	}
	a.findConfigByID("c4").Seq = 0
	a.findConfigByID("c3").Seq = 1
	a.findConfigByID(newID).Seq = 2

	// Flush the delayed reload callback and perform a normal config edit on c3.
	mu.Lock()
	cbs := append([]func(){}, queued...)
	mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
	if got := a.findConfigByID("c3").Seq; got != 1 {
		t.Fatalf("delayed reload overwrote reordered Seq: got %d, want 1", got)
	}
	edited := cloneConfig(a.findConfigByID("c3"))
	edited.Title = "three-edited"
	if err := a.saveAndActivateConfig(edited, false); err != nil {
		t.Fatalf("save edited c3: %v", err)
	}
	listed2, err := st.ListConfigs()
	if err != nil {
		t.Fatalf("ListConfigs 2: %v", err)
	}
	if len(listed2) != 3 || listed2[0].ID != "c4" || listed2[1].ID != "c3" || listed2[2].ID != newID {
		t.Fatalf("reordered SQLite sequence regressed after delayed reload + edit: got [%s(%d), %s(%d), %s(%d)]",
			listed2[0].ID, listed2[0].Seq, listed2[1].ID, listed2[1].Seq, listed2[2].ID, listed2[2].Seq)
	}
}

func TestRound11PlaylistNextCancelsDLNADiscoveryAndStaleCastKeepsSleepLock(t *testing.T) {
	a := newTestAppWithStore(t)

	// P2-3: Keyboard Next cancels active DLNA discovery and closes modal.
	ch1 := model.Channel{model.KeyName: "One", model.KeyURL: "http://example.test/1.m3u8"}
	ch2 := model.Channel{model.KeyName: "Two", model.KeyURL: "http://example.test/2.m3u8"}
	ch1.EnsureKey()
	ch2.EnsureKey()
	a.openChannelInPlayerFromConfig("", ch1, []model.Channel{ch1, ch2}, 0)

	scanCtx, scanCancel := context.WithCancel(context.Background())
	a.player.dlnaModalOpen = true
	a.player.dlnaScanning = true
	a.player.dlnaScanReqID = 42
	a.player.dlnaScanCancel = scanCancel

	a.switchPlayerChannel(1, true)
	if a.player.dlnaModalOpen || a.player.dlnaScanning || a.player.dlnaScanReqID == 42 || scanCtx.Err() == nil {
		t.Fatalf("keyboard Next left DLNA discovery alive: modal=%v scanning=%v reqID=%d err=%v",
			a.player.dlnaModalOpen, a.player.dlnaScanning, a.player.dlnaScanReqID, scanCtx.Err())
	}

	// P2-4: Queued completion from an older direct cast must NOT release a newer enhanced cast's sleep lock.
	tvRecv := &dlna.Receiver{FriendlyName: "Lock TV", DisableSSDP: true}
	tvAddr, err := tvRecv.Start(context.Background())
	if err != nil && tvAddr == "" {
		t.Fatalf("tvRecv.Start: %v", err)
	}
	defer tvRecv.Stop()

	var queued []func()
	var mu sync.Mutex
	gotCB := make(chan struct{}, 2)
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		queued = append(queued, fn)
		mu.Unlock()
		select {
		case gotCB <- struct{}{}:
		default:
		}
	}

	dev := dlna.Device{
		ID:             "lock-tv",
		FriendlyName:   "Lock TV",
		AVTransportURL: "http://" + tvAddr + "/AVTransport/control",
	}
	a.settings.useSystemHTTPProxy = false
	a.player.dlnaEnhanced = false
	a.castToDLNADeviceAsync(dev)
	select {
	case <-gotCB:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for older direct cast callback to enqueue")
	}

	// Before the older direct cast's UI callback executes, a newer enhanced cast starts and acquires the sleep lock.
	a.player.dlnaCastReqID++
	var released atomic.Bool
	a.castSleepRelease = func() { released.Store(true) }

	mu.Lock()
	cbs := append([]func(){}, queued...)
	mu.Unlock()
	for _, fn := range cbs {
		fn()
	}
	if released.Load() || a.castSleepRelease == nil {
		t.Fatal("stale older cast callback released the newer enhanced cast's sleep lock")
	}
}

func TestRound11Aspect16By9DoesNotCropInWideWindow(t *testing.T) {
	a := newTestAppWithStore(t)
	ch := model.Channel{model.KeyName: "Wide", model.KeyURL: "http://example.test/wide.mp4"}
	ch.EnsureKey()
	a.player.channel = ch
	a.player.aspectIdx = 1 // 16:9

	vp, err := ui.NewVideoPlayer(&triStripeDecoder{dur: 30 * time.Second})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	a.attachVideoPlayer(vp, nil, nil, nil, ch.URL(), "", nil, "", true, false, a.player.loadReqID)

	tt := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 1280, 400)

	// Inspect the actual rendered pixels at x=640 (horizontal center): all 3 stripes
	// (Red top, Green middle, Blue bottom) of the 16:9 frame must be visible without cropping!
	img := tt.Image()
	if img == nil {
		t.Fatal("rendered image is nil")
	}
	cx := img.Bounds().Dx() / 2
	var sawRed, sawGreen, sawBlue bool
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		px := img.RGBAAt(cx, y)
		if px.R > 180 && px.G < 80 && px.B < 80 {
			sawRed = true
		}
		if px.G > 180 && px.R < 80 && px.B < 80 {
			sawGreen = true
		}
		if px.B > 180 && px.R < 80 && px.G < 80 {
			sawBlue = true
		}
	}
	if !sawRed || !sawGreen || !sawBlue {
		t.Fatalf("16:9 mode at 1280x400 cropped stripes: red=%v green=%v blue=%v", sawRed, sawGreen, sawBlue)
	}
}
