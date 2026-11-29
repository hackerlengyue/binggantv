package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/player"
	"kankan/internal/source"
	"kankan/internal/store"
)

func TestRound9RelaySameOriginImmediateCloseAndStopAbortsUpstream(t *testing.T) {
	// 1. P0-1: Cross-host HLS segment must NOT receive Authorization or Cookie from master host.
	var segAuth, segCookie string
	var segMu sync.Mutex
	segSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		segMu.Lock()
		segAuth = r.Header.Get("Authorization")
		segCookie = r.Header.Get("Cookie")
		segMu.Unlock()
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("TSDATA"))
	}))
	defer segSrv.Close()
	// Rewrite host to "localhost" so origin differs from "127.0.0.1".
	crossSegURL := strings.Replace(segSrv.URL, "127.0.0.1", "localhost", 1) + "/seg0.ts"

	masterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "secret-cookie"})
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2.0,\n%s\n", crossSegURL)
	}))
	defer masterSrv.Close()

	srv := player.NewRelayServer(false)
	defer srv.Close()
	sess, err := srv.StartSession(context.Background(), player.StreamOptions{
		URL: masterSrv.URL + "/index.m3u8",
		Headers: map[string]string{
			"Authorization": "Bearer top-secret",
			"Cookie":        "token=abc",
		},
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET relay playlist: %v", err)
	}
	var plBuf strings.Builder
	buf := make([]byte, 4096)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			plBuf.Write(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	_ = resp.Body.Close()
	var segProxyPath string
	for _, ln := range strings.Split(plBuf.String(), "\n") {
		if strings.HasPrefix(ln, "/proxy/") {
			segProxyPath = strings.TrimSpace(ln)
			break
		}
	}
	if segProxyPath == "" {
		t.Fatalf("expected rewritten segment URI in %q", plBuf.String())
	}
	baseIdx := strings.Index(sess.LocalURL, "/proxy/")
	segResp, err := http.Get(sess.LocalURL[:baseIdx] + segProxyPath)
	if err != nil {
		t.Fatalf("GET cross-host segment via relay: %v", err)
	}
	_ = segResp.Body.Close()

	segMu.Lock()
	gotAuth, gotCookie := segAuth, segCookie
	segMu.Unlock()
	if gotAuth != "" || gotCookie != "" {
		t.Fatalf("cross-host segment leaked credentials: auth=%q cookie=%q", gotAuth, gotCookie)
	}
	sess.Stop()

	// 2. P0-2: Immediate Close right after StartSession must not race r.srv.
	for range 10 {
		rs := player.NewRelayServer(false)
		s, err := rs.StartSession(context.Background(), player.StreamOptions{URL: masterSrv.URL + "/index.m3u8"})
		if err != nil {
			t.Fatalf("StartSession immediate close: %v", err)
		}
		_ = s
		_ = rs.Close()
	}

	// 3. P1-3: Session.Stop() immediately cancels active upstream streaming request.
	upStarted := make(chan struct{}, 1)
	upCanceled := make(chan struct{}, 1)
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case upStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case upCanceled <- struct{}{}:
		default:
		}
	}))
	defer hangSrv.Close()

	s2, err := srv.StartSession(context.Background(), player.StreamOptions{URL: hangSrv.URL + "/live.m3u8"})
	if err != nil {
		t.Fatalf("StartSession hang: %v", err)
	}
	doneClient := make(chan struct{})
	go func() {
		defer close(doneClient)
		r, err := http.Get(s2.LocalURL)
		if err == nil {
			_ = r.Body.Close()
		}
	}()
	select {
	case <-upStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream streaming request did not start")
	}
	s2.Stop()
	select {
	case <-upCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("Session.Stop() did not abort active upstream HTTP request")
	}
	<-doneClient
}

func TestRound9FiniteVODPreservesSegmentZero(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	tmp := t.TempDir()
	mp4Path := filepath.Join(tmp, "sample20s.mp4")
	cmd := exec.Command("ffmpeg", "-y", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=blue:s=160x90:d=20",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo:d=20",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-shortest", mp4Path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test mp4: %v (%s)", err, string(out))
	}

	srv := player.NewRelayServer(false)
	defer srv.Close()
	sess, err := srv.StartSession(context.Background(), player.StreamOptions{
		URL:            mp4Path,
		AllowLocalFile: true,
		IsFinite:       true,
		ForceTransmux:  true,
		Timeout:        15 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession finite VOD: %v", err)
	}
	defer sess.Stop()

	// Wait until ffmpeg finishes transmuxing the full 20-second VOD file
	// (#EXT-X-ENDLIST) before checking for segment 0; breaking early on
	// seg_00000.ts would false-pass if a rolling window later evicted it.
	deadline := time.Now().Add(10 * time.Second)
	client := &http.Client{Timeout: 2 * time.Second}
	var pl string
	var getErr error
	for {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, sess.LocalURL, nil)
		if reqErr != nil {
			t.Fatalf("build VOD playlist request: %v", reqErr)
		}
		resp, err := client.Do(req)
		getErr = err
		if err == nil {
			var body strings.Builder
			b := make([]byte, 4096)
			for {
				n, rErr := resp.Body.Read(b)
				if n > 0 {
					body.Write(b[:n])
				}
				if rErr != nil {
					break
				}
			}
			status := resp.StatusCode
			_ = resp.Body.Close()
			pl = body.String()
			if status == http.StatusOK && strings.Contains(pl, "#EXT-X-ENDLIST") {
				break
			}
		}
		if time.Now().After(deadline) {
			if getErr != nil {
				t.Logf("last VOD playlist fetch error: %v", getErr)
			}
			t.Fatalf("timed out waiting for finite VOD #EXT-X-ENDLIST:\n%s", pl)
		}
		select {
		case <-t.Context().Done():
			t.Fatalf("cancelled waiting for finite VOD playlist: %v", t.Context().Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !strings.Contains(pl, "seg_00000.ts") {
		t.Fatalf("finite VOD playlist truncated segment 0:\n%s", pl)
	}
}

func TestRound9EPGSetTTLRaceAndExtensionlessXMLTVAndCatchupRules(t *testing.T) {
	// 1. P1-8: Extensionless /guide returning XMLTV falls back cleanly from DIYP.
	now := time.Now().UTC()
	xmlBody := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><tv>
<channel id="c1"><display-name>TestChan</display-name></channel>
<programme start="%s" stop="%s" channel="c1"><title>当前节目</title></programme>
</tv>`, now.Add(-10*time.Minute).Format("20060102150405 +0000"), now.Add(20*time.Minute).Format("20060102150405 +0000"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(xmlBody))
	}))
	defer srv.Close()

	mgr := epg.NewManager(t.TempDir(), time.Hour)
	ch := model.Channel{model.KeyName: "TestChan", model.KeyTvgID: "c1"}
	res := mgr.Lookup(context.Background(), srv.Client(), ch, []epg.SourceSpec{{URL: srv.URL + "/guide"}}, now)
	if len(res.Programs) != 1 || res.Programs[0].Title != "当前节目" {
		t.Fatalf("extensionless XMLTV failed: %+v", res)
	}

	// 2. P0-3: Concurrent SetTTL + disk cache Lookup must have zero data races.
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			mgr.SetTTL(time.Duration(30+n) * time.Minute)
		}(i)
		go func() {
			defer wg.Done()
			_ = mgr.Lookup(context.Background(), srv.Client(), ch, []epg.SourceSpec{{URL: srv.URL + "/guide"}}, now)
		}()
	}
	wg.Wait()

	// 3. P1-5: Catchup rules (/PLTV/ default, :utc suffix, YmdHMS strftime token).
	start := time.Date(2026, 5, 1, 10, 0, 0, 0, time.FixedZone("CST", 8*3600))
	end := start.Add(45 * time.Minute)
	pltvCh := model.Channel{model.KeyName: "CCTV1", model.KeyURL: "http://cdn.example/PLTV/888/index.m3u8"}
	if !player.SupportsCatchup(pltvCh, "", "") {
		t.Fatal("expected bare /PLTV/ channel to support catchup")
	}
	u1, ok := player.BuildCatchupURL(pltvCh, "", "", start, end, true)
	if !ok || !strings.Contains(u1, "/TVOD/") || !strings.Contains(u1, "playseek=20260501100000-20260501104500") {
		t.Fatalf("unexpected bare /PLTV/ catchup URL: ok=%v url=%q", ok, u1)
	}
	utcCh := model.Channel{
		model.KeyName:          "UTC",
		model.KeyURL:           "http://cdn.example/live.m3u8",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "http://cdn.example/archive?s=${(b)yyyyMMddHHmmss:utc}&e={utcend:YmdHMS}&d=${duration_min}",
	}
	u2, ok := player.BuildCatchupURL(utcCh, "", "", start, end, false)
	if !ok || !strings.Contains(u2, "s=20260501020000") || !strings.Contains(u2, "e=20260501024500") || !strings.Contains(u2, "d=45") {
		t.Fatalf("unexpected :utc / YmdHMS catchup URL: ok=%v url=%q", ok, u2)
	}
}

func TestRound9StoreOrderCategorySyncCredentialsBoundsAndDLNALayout(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"

	// 1. P1-17: Refresh CAS must NOT overwrite ReorderConfigs seq values.
	c1 := &model.Config{ID: "ord-1", Title: "配置1", Type: model.ConfigTypeRemote, RemoteURL: "http://example.test/1.m3u", Channels: []model.Channel{{model.KeyName: "A", model.KeyURL: "http://example.test/a.m3u8"}}}
	c2 := &model.Config{ID: "ord-2", Title: "配置2", Type: model.ConfigTypeRemote, RemoteURL: "http://example.test/2.m3u", Channels: []model.Channel{{model.KeyName: "B", model.KeyURL: "http://example.test/b.m3u8"}}}
	_ = a.saveAndActivateConfig(c1, true)
	_ = a.saveAndActivateConfig(c2, false)
	snap1 := shallowCloneConfig(a.findConfigByID("ord-1"))
	a.moveConfigOrder("ord-2", -1) // ord-2 seq=0, ord-1 seq=1
	prep, err := store.PrepareConfigSaveNormalized(snap1)
	if err != nil {
		t.Fatalf("PrepareConfigSaveNormalized: %v", err)
	}
	newRev1, err := st.SavePreparedConfigCAS(prep, snap1.Rev)
	if err != nil {
		t.Fatalf("SavePreparedConfigCAS: %v", err)
	}
	a.findConfigByID("ord-1").Rev = newRev1
	listed, _ := st.ListConfigs()
	if len(listed) != 2 || listed[0].ID != "ord-2" || listed[1].ID != "ord-1" || listed[0].Seq == listed[1].Seq {
		t.Fatalf("refresh overwrote saved config order: %+v", listed)
	}

	// 2. P1-18: toggleBanCategory reconciles concurrent SQLite refresh so channels never lag.
	live1 := a.findConfigByID("ord-1")
	dbCopy := cloneConfig(live1)
	dbCopy.Channels = []model.Channel{{model.KeyName: "AfterRefresh", model.KeyURL: "http://example.test/new.m3u8", model.KeyGroupTitle: "新闻"}}
	dbCopy.CategoryList = []string{"新闻"}
	dbCopy.NormalizeDefaults()
	prepNew, _ := store.PrepareConfigSaveNormalized(dbCopy)
	if _, err := st.SavePreparedConfigCAS(prepNew, live1.Rev); err != nil {
		t.Fatalf("simulate bg refresh CAS: %v", err)
	}
	// Now live1.Rev lags SQLite by 1; toggleBanCategory must reload full row instead of masking stale channels.
	a.toggleBanCategory(live1, "体育")
	if len(live1.Channels) != 1 || live1.Channels[0].Name() != "AfterRefresh" {
		t.Fatalf("toggleBanCategory left stale channel list at newer DB rev: %+v", live1.Channels)
	}

	// 3. P1-19: Quick Play clears configID; multi-config Recently Played switches configID on Next.
	a.activeConfigID = "ord-1"
	a.playQuickRecord(quickPlayRecord{Name: "QP", URL: "http://qp.example/live.m3u8"})
	if a.player.configID != "" {
		t.Fatalf("Quick Play inherited activeConfigID %q", a.player.configID)
	}
	a.openChannelInPlayerWithPlaylistConfigIDs(
		"ord-1",
		model.Channel{model.KeyName: "R1", model.KeyURL: "http://r1.example/a.m3u8"},
		[]model.Channel{
			{model.KeyName: "R1", model.KeyURL: "http://r1.example/a.m3u8"},
			{model.KeyName: "R2", model.KeyURL: "http://r2.example/b.m3u8"},
		},
		[]string{"ord-1", "ord-2"},
		0,
	)
	a.switchPlayerChannel(1, false)
	if a.player.configID != "ord-2" {
		t.Fatalf("multi-config Recently Played Next kept old configID %q, want ord-2", a.player.configID)
	}

	// 4. P1-2: Empty-URL switch invalidates prior loadReqID immediately.
	prevID := a.player.loadReqID
	a.player.channel = model.Channel{model.KeyName: "Empty", model.KeyURL: ""}
	a.startPlayerPlayback()
	if a.player.loadReqID == prevID {
		t.Fatalf("empty-URL playback did not invalidate prior loadReqID %d", prevID)
	}

	// 5. P1-4: "自动 1" (fast System→Enhanced) tries Enhanced Engine fallback first, then autoPlayNext terminates after one playlist pass.
	a.settings.defaultPlayer = "自动 1"
	a.settings.enhancedSystemPlayer = true
	a.settings.autoPlayNext = true
	a.openChannelInPlayerFromConfig("ord-1", model.Channel{model.KeyName: "F1", model.KeyURL: "http://f1.example/a.m3u8"},
		[]model.Channel{
			{model.KeyName: "F1", model.KeyURL: "http://f1.example/a.m3u8"},
			{model.KeyName: "F2", model.KeyURL: "http://f2.example/b.m3u8"},
		}, 0)
	a.handlePlaybackFailure(a.player.loadReqID) // step 0: Enhanced fallback on idx 0
	if !a.player.triedEnhancedFallback || a.player.playlistIdx != 0 {
		t.Fatalf("expected Enhanced fallback on idx 0 first, tried=%v idx=%d", a.player.triedEnhancedFallback, a.player.playlistIdx)
	}
	a.handlePlaybackFailure(a.player.loadReqID) // hops=1 -> advances to idx 1
	if a.player.playlistIdx != 1 || a.player.triedEnhancedFallback {
		t.Fatalf("expected autoPlayNext advance to idx 1 with reset fallback flag, idx=%d tried=%v", a.player.playlistIdx, a.player.triedEnhancedFallback)
	}
	a.handlePlaybackFailure(a.player.loadReqID) // Enhanced fallback on idx 1
	a.handlePlaybackFailure(a.player.loadReqID) // hops already == len-1, must stop at idx 1 without wrapping
	if a.player.playlistIdx != 1 {
		t.Fatalf("autoPlayNext wrapped infinitely back to idx %d", a.player.playlistIdx)
	}

	// 6. P2-4: Logo misses obey the 256-entry cache bound.
	for i := range 320 {
		_ = a.getLogoBitmap(fmt.Sprintf("__definitely_missing_channel_%d__", i), false)
	}
	if len(a.logoBitmaps) > 256 {
		t.Fatalf("logoBitmaps exceeded 256 bound on misses: got %d", len(a.logoBitmaps))
	}

	// 7. P2-1: DLNA modal at minimum 640x400 with active cast + 10 devices keeps receiver switch inside viewport.
	a.player.dlnaModalOpen = true
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceName: "Living Room TV"}
	a.player.dlnaDevices = make([]dlna.Device, 10)
	for i := range 10 {
		a.player.dlnaDevices[i] = dlna.Device{ID: fmt.Sprintf("dev-%d", i), FriendlyName: fmt.Sprintf("TV %d", i+1), AVTransportURL: "http://127.0.0.1/av"}
	}
	pt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 640, 400)
	if !pt.HasText("DLNA 投屏设备") {
		t.Fatalf("expected DLNA modal rendered at 640x400, texts=%q", pt.Texts())
	}
	// Verify body scroll container stays inside 400px height rather than overflowing viewport.
	if r, ok := pt.Find("关闭"); !ok || r.Y+r.H > 400 {
		t.Fatalf("DLNA modal header/close clipped at 640x400: ok=%v rect=%+v", ok, r)
	}

	// 8. P1-10: Queued DLNA Receiver callback after stopDLNAReceiver is ignored, and PositionProvider works.
	dispatchCh := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }
	a.dlnaRecv = &dlna.Receiver{ListenAddr: "127.0.0.1:0", DisableSSDP: true}
	a.dlnaPosNano.Store(int64(42 * time.Second))
	a.dlnaDurNano.Store(int64(120 * time.Second))
	a.startDLNAReceiver()
	pos, dur := a.dlnaRecv.PositionProvider()
	if pos != 42*time.Second || dur != 120*time.Second {
		t.Fatalf("PositionProvider mismatch: pos=%v dur=%v", pos, dur)
	}
	// Queue a Play callback and stop receiver BEFORE draining dispatchCh.
	a.dlnaRecv.OnReceive(dlna.ReceivedMedia{Action: "Play", URL: "http://stale-cast.example/late.m3u8", Title: "LateCast"})
	a.stopDLNAReceiver()
	for len(dispatchCh) > 0 {
		(<-dispatchCh)()
	}
	if a.player.channel != nil && a.player.channel.URL() == "http://stale-cast.example/late.m3u8" {
		t.Fatal("queued DLNA receiver event executed after stopDLNAReceiver()")
	}

	// 9. P1-5 Xtream catchup uses ${duration_min} instead of hardcoded 60.
	xtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "get_live_categories":
			_, _ = w.Write([]byte(`[{"category_id":"1","category_name":"News"}]`))
		case "get_live_streams":
			_, _ = w.Write([]byte(`[{"stream_id":99,"name":"NewsHD","category_id":"1","tv_archive":1}]`))
		default:
			_, _ = w.Write([]byte(`{"user_info":{"auth":1,"status":"Active"}}`))
		}
	}))
	defer xtSrv.Close()
	xtRes, err := (&source.XtreamClient{ServerURL: xtSrv.URL, Username: "u", Password: "p", Client: xtSrv.Client()}).FetchLive(context.Background())
	if err != nil {
		t.Fatalf("Xtream FetchLive: %v", err)
	}
	if !strings.Contains(xtRes.Channels[0][model.KeyCatchupSource], "duration=${duration_min}") {
		t.Fatalf("Xtream catchup source should use ${duration_min}, got %q", xtRes.Channels[0][model.KeyCatchupSource])
	}

	// 10. P1-21: Cache hit on preview/latency does not fire redundant callbacks.
	// Seed the latency under the same effective probe cache key a card render
	// computes; a warm entry must short-circuit before any probe or dispatch.
	var hitCalls atomic.Int32
	a.dispatchFn = func(fn func()) {
		hitCalls.Add(1)
		fn()
	}
	chLat := model.Channel{model.KeyName: "Lat", model.KeyURL: xtSrv.URL + "/ping"}
	chLat.EnsureKey()
	probeKey := a.channelProbeCacheKey(nil, chLat)
	if probeKey == "" {
		t.Fatal("empty probe cache key for latency fixture")
	}
	a.previewMgr.RequestLatency(context.Background(), xtSrv.Client(), probeKey, chLat.URL(), "", nil, nil)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := a.previewMgr.GetLatency(probeKey); ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	beforeHits := hitCalls.Load()
	a.settings.showPreview = false
	a.settings.showDelay = true
	a.requestChannelPreviewAndLatency(nil, chLat, false)
	if hitCalls.Load() != beforeHits {
		t.Fatalf("cached latency hit triggered redundant dispatch (%d -> %d)", beforeHits, hitCalls.Load())
	}
}
