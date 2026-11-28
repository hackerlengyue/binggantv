package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/source"
	"kankan/internal/store"
)

func TestRound12EmbeddedSubtitlesFailClosedWhenProxyFails(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	for _, tc := range []struct {
		name     string
		nilRelay bool
		proxyURL string
	}{
		{name: "invalid_proxy_url", nilRelay: false, proxyURL: "://bad-proxy"},
		{name: "nil_relay_server", nilRelay: true, proxyURL: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			a := newTestAppWithStore(t)
			if tc.nilRelay {
				a.relaySrv = nil
			}
			dispatchCh := make(chan func(), 8)
			a.dispatchFn = func(fn func()) { dispatchCh <- fn }
			a.player.loadReqID = 1
			a.player.subGen = 1

			a.extractEmbeddedSubtitlesAsync(
				target.URL+"/video.mkv",
				"TestUA",
				map[string]string{
					"Authorization":       "Bearer top-secret",
					"Proxy-Authorization": "Basic c2VjcmV0",
					"Cookie":              "sid=abc",
				},
				tc.proxyURL,
				0,
				1,
				1,
			)

			select {
			case fn := <-dispatchCh:
				fn()
			case <-time.After(4 * time.Second):
				t.Fatalf("%s: timed out waiting for fail-closed dispatch", tc.name)
			}
			if hits.Load() != 0 {
				t.Fatalf("%s: expected 0 upstream hits (fail-closed), got %d", tc.name, hits.Load())
			}
			if !strings.Contains(a.player.subStatus, "内嵌字幕提取失败") {
				t.Fatalf("%s: expected failure subStatus, got %q", tc.name, a.player.subStatus)
			}
		})
	}
}

func TestRound12MergedChannelHTTPHeaderPrecedenceEndToEnd(t *testing.T) {
	a := newTestAppWithStore(t)
	src := &model.Config{
		ID:    "src-hdr",
		Title: "Src Header",
		Type:  model.ConfigTypeRemote,
		Headers: map[string]string{
			"User-Agent": "CfgUA",
			"Referer":    "https://cfg.ref/page",
		},
		Channels: []model.Channel{{
			model.KeyName:       "CH-A",
			model.KeyURL:        "http://example.invalid/live.m3u8",
			model.KeyHTTPHeader: "User-Agent: ChUA\nReferer: https://ch.ref/page",
		}},
	}
	merged, err := source.NewMergeConfig("Merged", []string{src.ID}, []*model.Config{src})
	if err != nil {
		t.Fatalf("NewMergeConfig failed: %v", err)
	}
	ua, ref, hdrs := a.resolveChannelHeaders(merged, merged.Channels[0])
	if ua != "ChUA" {
		t.Fatalf("expected channel User-Agent ChUA to beat config CfgUA, got %q", ua)
	}
	if ref != "https://ch.ref/page" {
		t.Fatalf("expected channel Referer https://ch.ref/page to beat config Referer, got %q", ref)
	}
	if hdrs["Referer"] != "https://ch.ref/page" {
		t.Fatalf("expected Referer header to match channel override, got %q", hdrs["Referer"])
	}
}

func TestRound12MergedChannelLatencyUsesSourceProxyID(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "proxied-ok")
	}))
	defer proxySrv.Close()

	// Parse host:port from proxySrv.URL ("http://127.0.0.1:PORT").
	hp := strings.TrimPrefix(proxySrv.URL, "http://")
	host, port, _ := strings.Cut(hp, ":")

	a := newTestAppWithStore(t)
	a.enableAutoProbes = true
	a.settings.showDelay = true
	a.settings.showPreview = false
	a.userProxies = []model.UserProxy{{
		ID:   "px-merged",
		Name: "Merged Proxy",
		Type: "HTTP",
		Host: host,
		Port: port,
	}}
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// Non-loopback host ensures HTTP proxy is actually consulted (not bypassed).
	ch := model.Channel{
		model.KeyName:          "Proxied CH",
		model.KeyURL:           "http://stream.example.invalid/live.ts",
		model.KeySourceProxyID: "px-merged",
	}
	ch.EnsureKey()
	mergedCfg := &model.Config{
		ID:       "cfg-merged-px",
		Title:    "Merged",
		Type:     model.ConfigTypeMerge,
		Channels: []model.Channel{ch},
	}

	a.requestChannelPreviewAndLatency(mergedCfg, ch, false)

	deadline := time.After(5 * time.Second)
	cacheKey := a.channelProbeCacheKey(mergedCfg, ch)
	for {
		if entry, ok := a.previewMgr.GetLatency(cacheKey); ok && entry.Reachable {
			break
		}
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for proxied latency probe (proxyHits=%d)", proxyHits.Load())
		}
	}
	if proxyHits.Load() == 0 {
		t.Fatal("expected merged channel latency probe to route through source-proxy-id")
	}
}

func TestRound12KeepPreviousFrameSwitchDoesNotLeakOldFusionOrInfoDrawer(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.clearVideoOnSwitch = false
	vp, err := ui.NewVideoPlayer(&triStripeDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	a.player.video = vp
	defer func() {
		a.player.video = nil
		vp.Close()
	}()

	// Render one frame so triStripeDecoder populates video.Size() = 160x90.
	warmup := ui.NewTester(func(c *ui.Context) {
		ui.Video(c.Key("warmup"), a.player.video).Size(320, 180)
	}, 320, 180)
	warmup.Frame()
	if w, h := a.player.video.Size(); w != 160 || h != 90 {
		t.Fatalf("expected warmup video size 160x90, got %dx%d", w, h)
	}

	// Simulate Channel A attached at reqID=1 with enhanced ffmpeg-hls + Fusion audio relay.
	a.player.videoReqID = 1
	a.player.relaySess = &player.Session{
		ID:        "sess-a",
		RelayMode: "ffmpeg-hls",
		LocalURL:  "http://127.0.0.1:9991/hls/a/index.m3u8",
	}
	a.player.fusionAudioRelaySess = &player.Session{
		ID:       "fusion-a",
		LocalURL: "http://127.0.0.1:9992/proxy/fusion-a/audio.m3u8",
	}

	// Switch to unopened Channel B (reqID=2) while old video stays mounted due to clearVideoOnSwitch=false.
	chB := model.Channel{
		model.KeyName: "Channel B",
		model.KeyURL:  "http://example.invalid/b.m3u8",
	}
	chB.EnsureKey()
	cfg := &model.Config{
		ID:       "cfg-switch",
		Title:    "Switch",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{chB},
	}
	a.configs = []*model.Config{cfg}
	a.player.configID = cfg.ID
	a.player.channel = chB
	a.player.loadReqID = 2

	if a.hasCurrentAttachedVideo() {
		t.Fatal("expected hasCurrentAttachedVideo() == false while Channel B is still unopened")
	}

	// 1. Subtitle target for ASR (forASR=true) must NOT return Channel A's Fusion audio relay or video relay.
	target, _, _, _, _ := a.currentSubtitleStreamTarget(chB.URL(), true)
	if strings.Contains(target, "fusion-a") || strings.Contains(target, "hls/a") {
		t.Fatalf("currentSubtitleStreamTarget leaked Channel A relay URL %q", target)
	}
	if target != chB.URL() {
		t.Fatalf("expected Channel B URL %q, got %q", chB.URL(), target)
	}

	// 2. Player info drawer must NOT show Channel A's 160 × 90 resolution or FFmpeg HLS + GPU engine.
	tt := ui.NewTester(func(c *ui.Context) {
		a.renderPlayerInfoDrawer(c)
	}, 400, 600)
	tt.Frame()
	if tt.HasText("160 × 90") {
		t.Fatal("renderPlayerInfoDrawer leaked old Channel A resolution 160 × 90")
	}
	if tt.HasText("FFmpeg HLS + GPU") {
		t.Fatal("renderPlayerInfoDrawer leaked old Channel A engine FFmpeg HLS + GPU")
	}
	if !tt.HasText("--") {
		t.Fatalf("expected renderPlayerInfoDrawer to render placeholder -- while new channel is unattached, texts=%v", tt.Texts())
	}
}

func TestRound12LateDLNACastWorkerCannotSupersedeNewerCast(t *testing.T) {
	r1 := &dlna.Receiver{FriendlyName: "TV-One", DisableSSDP: true}
	addr1, err := r1.Start(context.Background())
	if err != nil && addr1 == "" {
		t.Fatalf("start r1: %v", err)
	}
	defer r1.Stop()

	r2 := &dlna.Receiver{FriendlyName: "TV-Two", DisableSSDP: true}
	addr2, err := r2.Start(context.Background())
	if err != nil && addr2 == "" {
		t.Fatalf("start r2: %v", err)
	}
	defer r2.Stop()

	dev1 := dlna.Device{
		ID:             "uuid:tv-one",
		FriendlyName:   "TV-One",
		AVTransportURL: "http://" + addr1 + "/AVTransport/control",
	}
	dev2 := dlna.Device{
		ID:             "uuid:tv-two",
		FriendlyName:   "TV-Two",
		AVTransportURL: "http://" + addr2 + "/AVTransport/control",
	}

	a := newTestAppWithStore(t)
	a.dlnaCtrl = dlna.NewController(nil)
	a.player.channel = model.Channel{
		model.KeyName: "Live TV",
		model.KeyURL:  "http://127.0.0.1/live.m3u8",
	}
	a.player.dlnaEnhanced = false

	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	cast1Entered := make(chan struct{})
	releaseCast1 := make(chan struct{})
	var firstReqID atomic.Uint64
	var blockedFirst atomic.Bool
	a.testBeforeDLNACast = func(reqID uint64) {
		if blockedFirst.CompareAndSwap(false, true) {
			firstReqID.Store(reqID)
			close(cast1Entered)
			<-releaseCast1
		}
	}

	// Start Cast 1 (pauses before entering dlnaCtrl.Cast).
	a.castToDLNADeviceAsync(dev1)
	<-cast1Entered

	// Start Cast 2 while Cast 1 is still delayed before Cast().
	a.castToDLNADeviceAsync(dev2)
	deadline := time.After(5 * time.Second)
	for a.player.dlnaStatus.State != dlna.CastCasting || a.player.dlnaStatus.DeviceID != dev2.ID {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for dev2 cast (status=%+v, firstReqID=%d)", a.player.dlnaStatus, firstReqID.Load())
		}
	}

	// Now release delayed Cast 1 worker and verify it cannot stop or supersede Cast 2.
	close(releaseCast1)
	time.Sleep(100 * time.Millisecond)
	for {
		select {
		case fn := <-dispatchCh:
			fn()
		default:
			goto doneDrain
		}
	}
doneDrain:
	st := a.dlnaCtrl.Status()
	if st.State != dlna.CastCasting || st.DeviceID != dev2.ID {
		t.Fatalf("late Cast 1 corrupted active dev2 cast: ctrl status=%+v", st)
	}
	if a.player.dlnaStatus.DeviceID != dev2.ID {
		t.Fatalf("late Cast 1 corrupted UI dlnaStatus: %+v", a.player.dlnaStatus)
	}
}

func TestRound12ConcurrentPreparedConfigImportsAssignDistinctMonotonicSeq(t *testing.T) {
	a := newTestAppWithStore(t)
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// Seed one existing config at Seq=0 in SQLite.
	seed := &model.Config{
		ID:       "cfg-seed",
		Title:    "Seed",
		Type:     model.ConfigTypeLocal,
		Seq:      0,
		Channels: []model.Channel{{model.KeyName: "S1", model.KeyURL: "http://example.invalid/s1.m3u8"}},
	}
	seed.NormalizeDefaults()
	if err := a.store.SaveConfig(seed); err != nil {
		t.Fatalf("save seed: %v", err)
	}
	a.configs = []*model.Config{seed}

	// Prepare TWO new configs BEFORE either is committed (simulating two overlapping imports/drops
	// that both observed nextConfigSeq() == 1 during preparation).
	c1 := &model.Config{
		ID:       "cfg-drop-1",
		Title:    "Drop 1",
		Type:     model.ConfigTypeLocal,
		Seq:      a.nextConfigSeq(),
		Channels: []model.Channel{{model.KeyName: "D1", model.KeyURL: "http://example.invalid/d1.m3u8"}},
	}
	c2 := &model.Config{
		ID:       "cfg-drop-2",
		Title:    "Drop 2",
		Type:     model.ConfigTypeLocal,
		Seq:      a.nextConfigSeq(),
		Channels: []model.Channel{{model.KeyName: "D2", model.KeyURL: "http://example.invalid/d2.m3u8"}},
	}
	p1, err := store.PrepareConfigSave(c1)
	if err != nil {
		t.Fatalf("prepare c1: %v", err)
	}
	p2, err := store.PrepareConfigSave(c2)
	if err != nil {
		t.Fatalf("prepare c2: %v", err)
	}

	var completed int
	var commitErr error
	onOK := func(_ *model.Config) { completed++ }
	onErr := func(e error) { commitErr = e; completed++ }

	a.commitPreparedNewConfigAsync(p1, onOK, onErr)
	a.commitPreparedNewConfigAsync(p2, onOK, onErr)

	deadline := time.After(5 * time.Second)
	for completed < 2 {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for both commits (completed=%d)", completed)
		}
	}
	if commitErr != nil {
		t.Fatalf("unexpected commit error: %v", commitErr)
	}

	persisted, err := a.store.ListConfigs()
	if err != nil {
		t.Fatalf("ListConfigs failed: %v", err)
	}
	if len(persisted) != 3 {
		t.Fatalf("expected 3 persisted configs, got %d", len(persisted))
	}
	seenSeq := make(map[int]string, len(persisted))
	for _, cfg := range persisted {
		if prev, dup := seenSeq[cfg.Seq]; dup {
			t.Fatalf("duplicate Seq=%d shared by %s and %s", cfg.Seq, prev, cfg.ID)
		}
		seenSeq[cfg.Seq] = cfg.ID
	}
	if persisted[0].Seq != 0 || persisted[1].Seq != 1 || persisted[2].Seq != 2 {
		t.Fatalf("expected monotonic Seq [0,1,2], got [%d,%d,%d]", persisted[0].Seq, persisted[1].Seq, persisted[2].Seq)
	}
}
