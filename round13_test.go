package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
	"kankan/internal/source"
	"kankan/internal/store"
)

func TestRound13InvalidProxyFailsClosedOnPlayback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.enableAutoProbes = true
	dispatchCh := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	ch := model.Channel{
		model.KeyName:      "Bad Proxy CH",
		model.KeyURL:       srv.URL + "/live.m3u8",
		model.KeyHTTPProxy: "://malformed-proxy",
	}
	ch.EnsureKey()

	if _, err := a.resolveProxyURLForChannel(nil, ch); err == nil {
		t.Fatal("expected resolveProxyURLForChannel to reject malformed channel proxy")
	}

	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	if a.player.loadErr == "" {
		t.Fatal("expected startPlayerPlayback to fail closed with loadErr on malformed proxy")
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits on malformed proxy, got %d", hits.Load())
	}
}

func TestRound13StalkerPlaybackStripsPortalCredentialsOnCrossOriginMedia(t *testing.T) {
	var mu sync.Mutex
	var mediaHeaders []http.Header
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		mediaHeaders = append(mediaHeaders, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2.0,\nseg.ts\n")
	}))
	defer mediaSrv.Close()

	var sawPortalAuth atomic.Bool
	portalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer portal-only-secret" && strings.Contains(r.Header.Get("Cookie"), "portal_sid=secret") {
			sawPortalAuth.Store(true)
		}
		switch r.URL.Query().Get("action") {
		case "handshake", "get_profile":
			_, _ = io.WriteString(w, `{"js":{"token":"tok-s"}}`)
		case "create_link":
			_, _ = io.WriteString(w, `{"js":{"cmd":"ffmpeg `+mediaSrv.URL+`/resolved.m3u8"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer portalSrv.Close()

	a := newTestAppWithStore(t)
	a.enableAutoProbes = true
	a.httpClient = portalSrv.Client()
	a.settings.defaultPlayer = "系统播放器"
	a.settings.hlsVariantPreselect = true

	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	cfg := &model.Config{
		ID:        "cfg-stalker-cred",
		Title:     "Stalker Cred",
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalSrv.URL + "/server/load.php",
		Password:  "00:1A:79:AA:BB:CC",
		Headers: map[string]string{
			"Authorization":       "Bearer portal-only-secret",
			"Proxy-Authorization": "Basic cG9ydGFs",
			"Cookie":              "portal_sid=secret",
			"X-Trace":             "keep",
		},
		Channels: []model.Channel{{
			model.KeyName:       "Stalker CrossOrigin",
			model.KeyURL:        portalSrv.URL + "/placeholder/1",
			model.KeyStalkerCmd: "ffrt " + portalSrv.URL + "/placeholder/1",
		}},
	}
	a.configs = []*model.Config{cfg}
	ch := cfg.Channels[0]
	ch.EnsureKey()
	a.openChannelInPlayerFromConfig(cfg.ID, ch, []model.Channel{ch}, 0)

	deadline := time.After(5 * time.Second)
	for a.player.loading {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for Stalker playback (loadErr=%q)", a.player.loadErr)
		}
	}
	if !sawPortalAuth.Load() {
		t.Fatal("expected portal handshake to receive configured Authorization and Cookie headers")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(mediaHeaders) == 0 {
		t.Fatal("expected mediaSrv to receive at least 1 request")
	}
	for i, h := range mediaHeaders {
		for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
			if got := h.Get(k); got != "" {
				t.Fatalf("mediaSrv [req %d] received portal-scoped %s=%q", i, k, got)
			}
		}
	}
}

func TestRound13DelayedDLNAStopCannotStopNewerCast(t *testing.T) {
	var bEventsMu sync.Mutex
	var bActions []string

	r1 := &dlna.Receiver{FriendlyName: "TV-A", DisableSSDP: true}
	addr1, err := r1.Start(context.Background())
	if err != nil && addr1 == "" {
		t.Fatalf("start r1: %v", err)
	}
	defer r1.Stop()

	// Custom SOAP receiver for Device B recording every SOAPAction (SetAVTransportURI, Play, Stop).
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		act := strings.Trim(r.Header.Get("SOAPACTION"), `"`)
		if idx := strings.LastIndex(act, "#"); idx >= 0 {
			act = act[idx+1:]
		}
		bEventsMu.Lock()
		bActions = append(bActions, act)
		bEventsMu.Unlock()
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:`+act+`Response xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/></s:Body></s:Envelope>`)
	}))
	defer srvB.Close()

	devA := dlna.Device{ID: "uuid:tv-a", FriendlyName: "TV-A", AVTransportURL: "http://" + addr1 + "/AVTransport/control"}
	devB := dlna.Device{ID: "uuid:tv-b", FriendlyName: "TV-B", AVTransportURL: srvB.URL + "/AVTransport/control"}

	a := newTestAppWithStore(t)
	a.dlnaCtrl = dlna.NewController(nil)
	a.player.channel = model.Channel{model.KeyName: "Live", model.KeyURL: "http://127.0.0.1/live.m3u8"}
	a.player.dlnaEnhanced = false

	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// 1. Cast to A and wait for completion.
	a.castToDLNADeviceAsync(devA)
	deadline := time.After(5 * time.Second)
	for a.player.dlnaStatus.State != dlna.CastCasting || a.player.dlnaStatus.DeviceID != devA.ID {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out casting to devA: %+v", a.player.dlnaStatus)
		}
	}

	// 2. Start Stop worker and pause it BEFORE Controller.Stop.
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	a.testBeforeDLNAStop = func(_ uint64) {
		close(stopEntered)
		<-releaseStop
	}
	a.stopDLNACastAsync()
	<-stopEntered

	// 3. Start Cast B while old Stop is delayed, and wait for B to become active.
	a.castToDLNADeviceAsync(devB)
	deadline = time.After(5 * time.Second)
	for a.player.dlnaStatus.State != dlna.CastCasting || a.player.dlnaStatus.DeviceID != devB.ID {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out casting to devB: %+v", a.player.dlnaStatus)
		}
	}

	// 4. Release delayed Stop worker and verify B NEVER receives Stop and stays Casting.
	close(releaseStop)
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
	if st.State != dlna.CastCasting || st.DeviceID != devB.ID {
		t.Fatalf("delayed Stop corrupted devB cast: %+v", st)
	}
	bEventsMu.Lock()
	defer bEventsMu.Unlock()
	for _, act := range bActions {
		if act == "Stop" {
			t.Fatalf("devB unexpectedly received Stop from delayed older stop worker: actions=%v", bActions)
		}
	}
}

func TestRound13KeepPreviousFramePausesOldVideoAndClosesOldFusionAudio(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.clearVideoOnSwitch = false

	mainVP, err := ui.NewVideoPlayer(&triStripeDecoder{})
	if err != nil {
		t.Fatalf("main NewVideoPlayer: %v", err)
	}
	audioVP, err := ui.NewVideoPlayer(&triStripeDecoder{})
	if err != nil {
		t.Fatalf("audio NewVideoPlayer: %v", err)
	}

	chA := model.Channel{
		model.KeyName:        "Fusion A",
		model.KeyURL:         "http://example.invalid/a.m3u8",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: "http://example.invalid/a-v.m3u8",
		model.KeyFusionAudio: "http://example.invalid/a-a.aac",
	}
	chB := model.Channel{
		model.KeyName: "Channel B",
		model.KeyURL:  "http://example.invalid/b.m3u8",
	}
	chA.EnsureKey()
	chB.EnsureKey()
	a.player.channel = chA
	a.player.playlist = []model.Channel{chA, chB}
	a.player.playlistIdx = 0
	a.player.loadReqID = 1
	a.attachVideoPlayer(mainVP, audioVP, nil, nil, chA.URL(), "", nil, "", true, false, 1)
	if !mainVP.Playing() || !audioVP.Playing() {
		t.Fatalf("expected both Fusion players playing before switch: main=%v audio=%v", mainVP.Playing(), audioVP.Playing())
	}

	// Switch to Channel B with clearVideoOnSwitch=false.
	a.switchPlayerChannel(1, false)

	// Old video frame stays non-nil (frozen on screen) ONLY if paused; old Fusion audio MUST be stopped & removed!
	if a.player.video == nil {
		t.Fatal("expected previous video frame holder to remain for frozen-frame transition")
	}
	if a.player.video.Playing() {
		t.Fatal("previous video kept Playing()==true during switch with clearVideoOnSwitch=false")
	}
	if a.player.fusionAudioVideo != nil {
		t.Fatal("previous Fusion audio player was not closed/cleared on channel switch")
	}
	if a.player.fusionEngine != nil {
		t.Fatal("previous Fusion sync engine remained active on channel switch")
	}
	if audioVP.Playing() {
		t.Fatal("previous Fusion audio player kept Playing()==true after switch")
	}
	// Render playerView and verify old Fusion audio is NOT mounted.
	tt := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 960, 560)
	tt.Frame()
	if a.player.fusionAudioMounted {
		t.Fatal("playerView mounted stale Fusion audio player after channel switch")
	}
}

func TestRound13MixedPreparedAndSyncImportsAssignDistinctSeq(t *testing.T) {
	a := newTestAppWithStore(t)
	a.configs = nil // start from empty store & in-memory list

	var queued []func()
	committed := make(chan struct{}, 1)
	a.dispatchFn = func(fn func()) {
		queued = append(queued, fn)
		committed <- struct{}{}
	}

	// 1. Start prepared async import (commits to SQLite while UI publication stays queued).
	asyncCfg := &model.Config{
		ID:       "cfg-async-1",
		Title:    "Async Import",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "A1", model.KeyURL: "http://example.invalid/a1.m3u8"}},
	}
	p, err := store.PrepareConfigSave(asyncCfg)
	if err != nil {
		t.Fatalf("PrepareConfigSave: %v", err)
	}
	a.commitPreparedNewConfigAsync(p, nil, nil)

	select {
	case <-committed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prepared import to commit to SQLite")
	}
	// Note: queued UI callback has NOT run yet, so a.configs is still empty!
	if len(a.configs) != 0 {
		t.Fatalf("expected a.configs still empty before draining queued UI callback, got %d", len(a.configs))
	}

	// 2. Now synchronously create a second config via saveAndActivateConfig.
	syncCfg := &model.Config{
		ID:       "cfg-sync-2",
		Title:    "Sync Create",
		Type:     model.ConfigTypeBlank,
		Channels: []model.Channel{{model.KeyName: "B1", model.KeyURL: "http://example.invalid/b1.m3u8"}},
	}
	if err := a.saveAndActivateConfig(syncCfg, true); err != nil {
		t.Fatalf("saveAndActivateConfig: %v", err)
	}
	for _, fn := range queued {
		fn()
	}

	persisted, err := a.store.ListConfigs()
	if err != nil {
		t.Fatalf("ListConfigs: %v", err)
	}
	if len(persisted) != 2 {
		t.Fatalf("expected 2 persisted configs, got %d", len(persisted))
	}
	if persisted[0].Seq == persisted[1].Seq {
		t.Fatalf("duplicate Seq persisted across mixed async+sync imports: %+v", persisted)
	}
	if persisted[0].Seq != 0 || persisted[1].Seq != 1 {
		t.Fatalf("expected monotonic Seq [0,1], got [%d,%d]", persisted[0].Seq, persisted[1].Seq)
	}
}

func TestRound13PreviewLatencyCacheKeyRespectsProxyAndHeaderChanges(t *testing.T) {
	var directHits atomic.Int32
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "direct-ok")
	}))
	defer directSrv.Close()

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "proxy-ok")
	}))
	defer proxySrv.Close()

	a := newTestAppWithStore(t)
	a.enableAutoProbes = true
	a.settings.showDelay = true
	a.settings.showPreview = false
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	// 1. Direct latency probe caches result under direct key.
	ch := model.Channel{
		model.KeyName: "Same Name",
		model.KeyURL:  directSrv.URL + "/live.ts",
	}
	ch.EnsureKey()
	directKey := a.channelProbeCacheKey(nil, ch)
	a.requestChannelPreviewAndLatency(nil, ch, false)
	deadline := time.After(5 * time.Second)
	for {
		if _, ok := a.previewMgr.GetLatency(directKey); ok {
			break
		}
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatal("timed out waiting for direct latency probe")
		}
	}
	if directHits.Load() == 0 {
		t.Fatal("expected direct probe to hit directSrv")
	}

	// 2. Now set a per-channel HTTP proxy while keeping the EXACT same name and URL.
	chProxied := ch.Clone()
	chProxied[model.KeyHTTPProxy] = proxySrv.URL
	proxiedKey := a.channelProbeCacheKey(nil, chProxied)
	if proxiedKey == directKey {
		t.Fatalf("expected different probe cache key when per-channel proxy is added (both %q)", directKey)
	}
	a.requestChannelPreviewAndLatency(nil, chProxied, false)
	deadline = time.After(5 * time.Second)
	for {
		if _, ok := a.previewMgr.GetLatency(proxiedKey); ok {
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
		t.Fatal("cached direct latency prevented proxied probe from hitting configured proxy")
	}

	// 3. Changing headers also produces a distinct cache key.
	chHdr := ch.Clone()
	chHdr[model.KeyHTTPHeader] = "X-Route: beta"
	if a.channelProbeCacheKey(nil, chHdr) == directKey {
		t.Fatal("expected different probe cache key when channel headers change")
	}
}

func TestRound13MergedXtreamChannelLoadsEPGInPlayer(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	titleB64 := base64.StdEncoding.EncodeToString([]byte("Prime Documentary"))
	xtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/player_api.php" && r.URL.Query().Get("action") == "get_simple_data_table" &&
			r.URL.Query().Get("stream_id") == "909" {
			_, _ = fmt.Fprintf(w, `{"epg_listings":[{"stream_id":"909","title":%q,"start_timestamp":"%d","stop_timestamp":"%d"}]}`,
				titleB64, now.Add(-5*time.Minute).Unix(), now.Add(55*time.Minute).Unix())
			return
		}
		http.NotFound(w, r)
	}))
	defer xtSrv.Close()

	xtCfg := &model.Config{
		ID:        "cfg-xt-epg",
		Title:     "Xtream Source",
		Type:      model.ConfigTypeXtream,
		RemoteURL: xtSrv.URL,
		Username:  "u",
		Password:  "p",
		Channels: []model.Channel{{
			model.KeyName:     "Docu HD",
			model.KeyURL:      xtSrv.URL + "/live/u/p/909.ts",
			model.KeyStreamID: "909",
		}},
	}
	merged, err := source.NewMergeConfig("Merged EPG", []string{xtCfg.ID}, []*model.Config{xtCfg})
	if err != nil {
		t.Fatalf("NewMergeConfig: %v", err)
	}

	a := newTestAppWithStore(t)
	a.httpClient = xtSrv.Client()
	a.settings.enableEPG = true
	a.configs = []*model.Config{xtCfg, merged}
	a.player.configID = merged.ID
	a.player.channel = merged.Channels[0].Clone()

	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	a.loadPlayerEPGAsync()
	deadline := time.After(5 * time.Second)
	for a.player.epgLoading {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatal("timed out waiting for merged Xtream EPG lookup")
		}
	}
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) != 1 || a.player.epgResult.Programs[0].Title != "Prime Documentary" {
		t.Fatalf("expected merged Xtream channel to load Prime Documentary EPG, got %+v", a.player.epgResult)
	}
}

func TestRound13DLNACastSendsResolvedStalkerURL(t *testing.T) {
	var castURI atomic.Value
	recv := &dlna.Receiver{
		FriendlyName: "Stalker TV",
		DisableSSDP:  true,
		OnReceive: func(ev dlna.ReceivedMedia) {
			if ev.URL != "" {
				castURI.Store(ev.URL)
			}
		},
	}
	addr, err := recv.Start(context.Background())
	if err != nil && addr == "" {
		t.Fatalf("start receiver: %v", err)
	}
	defer recv.Stop()

	dev := dlna.Device{
		ID:             "uuid:stalker-tv",
		FriendlyName:   "Stalker TV",
		AVTransportURL: "http://" + addr + "/AVTransport/control",
	}

	a := newTestAppWithStore(t)
	a.dlnaCtrl = dlna.NewController(nil)
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	ch := model.Channel{
		model.KeyName:       "Stalker Live",
		model.KeyURL:        "http://portal.invalid/placeholder/7",
		model.KeyStalkerCmd: "ffrt http://portal.invalid/placeholder/7",
	}
	ch.EnsureKey()
	cfg := &model.Config{
		ID:        "cfg-st-cast",
		Title:     "Stalker",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.invalid/portal.php",
		Password:  "00:1A:79:AA:BB:CC",
		Channels:  []model.Channel{ch},
	}
	a.configs = []*model.Config{cfg}
	a.player.configID = cfg.ID
	a.player.channel = ch
	a.player.loadReqID = 1

	vp, err := ui.NewVideoPlayer(&triStripeDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	resolvedMediaURL := "http://cdn.example.test/resolved/7.m3u8"
	a.attachVideoPlayer(vp, nil, nil, nil, resolvedMediaURL, "", nil, "", true, false, 1)

	a.settings.useSystemHTTPProxy = false
	a.player.dlnaEnhanced = false
	a.castToDLNADeviceAsync(dev)
	deadline := time.After(5 * time.Second)
	for a.player.dlnaStatus.State != dlna.CastCasting {
		select {
		case fn := <-dispatchCh:
			fn()
		case <-deadline:
			t.Fatalf("timed out waiting for Stalker DLNA cast: %+v", a.player.dlnaStatus)
		}
	}
	got, _ := castURI.Load().(string)
	if got != resolvedMediaURL {
		t.Fatalf("DLNA cast sent %q; want resolved Stalker URL %q", got, resolvedMediaURL)
	}
}

func TestRound13PictureEnhancementDoesNotLeakAcrossSwitchWhenKeepDisabled(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.videoEnhanceEnabled = true
	a.settings.videoEnhanceKeep = false
	a.settings.autoDeinterlace = false
	a.settings.deinterlaceDoubleRate = false

	ch1 := model.Channel{model.KeyName: "CH1", model.KeyURL: "http://example.invalid/1.m3u8"}
	ch2 := model.Channel{model.KeyName: "CH2", model.KeyURL: "http://example.invalid/2.m3u8"}
	ch1.EnsureKey()
	ch2.EnsureKey()
	a.openChannelInPlayerFromConfig("", ch1, []model.Channel{ch1, ch2}, 0)

	// Open the player enhancement menu and toggle both deinterlace & 2x frame interpolation.
	tt := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 960, 560)
	tt.Frame()
	if err := tt.Click("增强"); err != nil {
		t.Fatalf("open enhance menu: %v", err)
	}
	if err := tt.ChooseMenuItem("画质增强 (反交错/硬件超分)"); err != nil {
		t.Fatalf("choose quality enhance: %v", err)
	}
	if !a.player.qualityEnhance {
		t.Fatal("expected qualityEnhance enabled on current channel")
	}
	if a.settings.autoDeinterlace {
		t.Fatal("player enhancement menu mutated global settings.autoDeinterlace")
	}

	if err := tt.Click("增强 · 开"); err != nil {
		t.Fatalf("re-open enhance menu: %v", err)
	}
	if err := tt.ChooseMenuItem("帧率增强（2x 倍帧）"); err != nil {
		t.Fatalf("choose frame interp: %v", err)
	}
	if !a.player.frameInterp {
		t.Fatal("expected frameInterp enabled on current channel")
	}
	if a.settings.autoDeinterlace || a.settings.deinterlaceDoubleRate {
		t.Fatal("player frame-interp menu mutated global settings deinterlace flags")
	}

	// Switch channels with videoEnhanceKeep=false: per-channel enhancement must turn OFF cleanly.
	a.switchPlayerChannel(1, false)
	if a.player.qualityEnhance || a.player.frameInterp {
		t.Fatalf("expected per-channel enhance flags cleared on switch, got quality=%v interp=%v",
			a.player.qualityEnhance, a.player.frameInterp)
	}
	if a.settings.autoDeinterlace || a.settings.deinterlaceDoubleRate {
		t.Fatalf("global deinterlace flags remained active after switch: auto=%v double=%v",
			a.settings.autoDeinterlace, a.settings.deinterlaceDoubleRate)
	}
}
