package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
	"kankan/internal/preview"
	"kankan/internal/store"
)

// #9: Favoriting a Quick Play local video must NOT block reopening it from Quick Play's Local tab.
func TestRound56CodexFavoritedLocalVideoStillOpensFromQuickPlayLocalTab(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	videoPath := filepath.Join(t.TempDir(), "movie.mp4")
	if err := os.WriteFile(videoPath, []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	clean := normalizeLocalVideoPath(videoPath)
	a.localVideoHistory = []localVideoRecord{{Name: "movie.mp4", Path: clean}}

	// 1. Open from Quick Play Local tab.
	qpView := ui.NewTester(func(c *ui.Context) { a.renderQuickPlayLocalTab(c) }, 720, 480)
	if err := qpView.Click("播放"); err != nil {
		t.Fatalf("first local play click: %v", err)
	}
	if a.player.loadErr != "" || !a.player.isLocalFile || !a.player.trustedLocalFile {
		t.Fatalf("first local open failed: loadErr=%q isLocal=%t trusted=%t", a.player.loadErr, a.player.isLocalFile, a.player.trustedLocalFile)
	}

	// 2. Favorite the local video from the player.
	if err := a.toggleFavoriteFromConfig(nil, a.player.channel); err != nil {
		t.Fatalf("favorite local video: %v", err)
	}
	if !a.isFavoriteChannel(a.player.channel) {
		t.Fatal("expected local video to be in favorites")
	}

	// 3. Reopen from Quick Play Local tab -> must STILL succeed!
	a.closePlayerSession()
	if err := qpView.Click("播放"); err != nil {
		t.Fatalf("second local play click: %v", err)
	}
	if a.player.loadErr != "" || !a.player.isLocalFile || !a.player.trustedLocalFile {
		t.Fatalf("reopening favorited local video from Quick Play was blocked: loadErr=%q isLocal=%t trusted=%t",
			a.player.loadErr, a.player.isLocalFile, a.player.trustedLocalFile)
	}

	// 4. Spoofed favorite without explicit trusted provenance is still rejected.
	a.closePlayerSession()
	spoofFav := model.Channel{
		model.KeyName: "Evil Fav",
		model.KeyURL:  filePathToURL(filepath.Join(t.TempDir(), "secret.txt")),
	}
	spoofFav.EnsureKey()
	_ = a.toggleFavoriteFromConfig(nil, spoofFav)
	a.openChannelInPlayerFromConfig("", spoofFav, []model.Channel{spoofFav}, 0)
	if a.player.loadErr == "" || a.player.isLocalFile {
		t.Fatalf("expected untrusted favorited file:// to be rejected, got loadErr=%q isLocal=%t", a.player.loadErr, a.player.isLocalFile)
	}
}

// #10: Preview latency probe supports rtsps:// (TLS RTSP, default port 322).
func TestRound56CodexPreviewProbesRTSPS(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	entry := preview.ProbeStreamLatency(context.Background(), nil, "rtsps://"+ln.Addr().String()+"/live", "", nil)
	if !entry.Reachable || entry.DelayMs <= 0 {
		t.Fatalf("ProbeStreamLatency(rtsps://) = %+v, want Reachable=true", entry)
	}
}

// #11: Serialized DLNA mute prevents an older failed toggle from rolling back a newer toggle.
func TestRound56CodexDLNAMuteSerializedRollback(t *testing.T) {
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	var calls []string
	var callCount int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.Header.Get("SOAPACTION")
		if strings.Contains(action, "SetMute") {
			bodyBytes := make([]byte, 2048)
			n, _ := r.Body.Read(bodyBytes)
			body := string(bodyBytes[:n])
			val := "0"
			if strings.Contains(body, "<DesiredMute>1</DesiredMute>") {
				val = "1"
			}
			mu.Lock()
			callCount++
			num := callCount
			calls = append(calls, val)
			mu.Unlock()
			if num == 1 {
				close(firstEntered)
				<-releaseFirst
				http.Error(w, "transient error", http.StatusInternalServerError)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		respTag := "PlayResponse"
		ns := "urn:schemas-upnp-org:service:AVTransport:1"
		if strings.Contains(action, "SetAVTransportURI") {
			respTag = "SetAVTransportURIResponse"
		} else if strings.Contains(action, "SetMute") {
			respTag = "SetMuteResponse"
			ns = "urn:schemas-upnp-org:service:RenderingControl:1"
		} else if strings.Contains(action, "GetTransportInfo") {
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>PLAYING</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
			return
		}
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:` + respTag + ` xmlns:u="` + ns + `"></u:` + respTag + `></s:Body></s:Envelope>`))
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	work := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.dlnaCtrl = dlna.NewController(dlna.NewClient(srv.Client()))
	t.Cleanup(a.dlnaCtrl.Close)

	dev := dlna.Device{
		ID:                  "tv-mute",
		FriendlyName:        "TV",
		AVTransportURL:      srv.URL + "/av",
		RenderingControlURL: srv.URL + "/rc",
	}
	if err := a.dlnaCtrl.Cast(context.Background(), dev, "Ch1", "http://example.test/1.m3u8", nil, false, nil); err != nil {
		t.Fatalf("Cast: %v", err)
	}
	a.player.dlnaStatus = a.dlnaCtrl.Status()
	a.player.dlnaMuted = false

	// 3 rapid toggles: true -> false -> true. Toggle 1 fails, toggle 3 succeeds; UI must stay muted=true!
	a.player.dlnaMuted = true
	a.queueDLNAMuteAsync(true)
	<-firstEntered

	a.player.dlnaMuted = false
	a.queueDLNAMuteAsync(false)
	a.player.dlnaMuted = true
	a.queueDLNAMuteAsync(true)

	close(releaseFirst)
	// Drain dispatch callbacks for both call 1 (failed) and queued final call (succeeded).
	round23Await(t, work)()
	round23Await(t, work)()

	if !a.player.dlnaMuted {
		t.Fatal("failed first mute toggle reverted newer queued mute=true state")
	}
	mu.Lock()
	gotCalls := append([]string(nil), calls...)
	mu.Unlock()
	if len(gotCalls) != 2 || gotCalls[0] != "1" || gotCalls[1] != "1" {
		t.Fatalf("expected serialized mute calls [1 1], got %v", gotCalls)
	}
}

// #12: An older DLNA external-stop event must NOT release a newer preparing enhanced cast's sleep lock.
func TestRound56CodexOlderExternalStopDoesNotReleaseNewCastSleepLock(t *testing.T) {
	var transportState atomic.Value
	transportState.Store("PLAYING")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.Header.Get("SOAPACTION")
		if strings.Contains(action, "GetTransportInfo") {
			st := transportState.Load().(string)
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>` + st + `</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
			return
		}
		respTag := "PlayResponse"
		if strings.Contains(action, "SetAVTransportURI") {
			respTag = "SetAVTransportURIResponse"
		} else if strings.Contains(action, "Stop") {
			respTag = "StopResponse"
		}
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:` + respTag + ` xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"></u:` + respTag + `></s:Body></s:Envelope>`))
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	t.Cleanup(a.shutdown)
	a.dlnaCtrl.SetPollInterval(15 * time.Millisecond)
	dispatched := make(chan func(), 16)
	a.setWindowHooks(windowHooks{
		dispatch:      func(fn func()) { dispatched <- fn },
		invalidateAll: func() {},
	})

	dev := dlna.Device{ID: "tv-old", FriendlyName: "Old TV", AVTransportURL: srv.URL + "/av"}
	if err := a.dlnaCtrl.Cast(context.Background(), dev, "Ch1", "http://example.test/1.m3u8", nil, false, nil); err != nil {
		t.Fatalf("initial cast: %v", err)
	}
	a.player.dlnaActiveCtrlID = a.dlnaCtrl.ActiveCastID()

	// Simulate starting a newer enhanced cast (preparing while Stalker resolves) with its own sleep lock.
	newReqID := a.dlnaCastGen.Add(1)
	a.player.dlnaCastReqID = newReqID
	a.player.dlnaActiveCtrlID = 0
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastPreparing, DeviceID: "tv-new", DeviceName: "New TV", Enhanced: true}
	var released atomic.Int32
	a.castSleepRelease = func() { released.Add(1) }
	a.castSleepCastReqID = newReqID

	// Old TV stops externally while the new cast is still preparing.
	transportState.Store("STOPPED")
	select {
	case fn := <-dispatched:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for external-stop dispatch")
	}

	if a.player.dlnaStatus.State != dlna.CastPreparing {
		t.Fatalf("old external stop clobbered preparing state: got %q", a.player.dlnaStatus.State)
	}
	if released.Load() != 0 || a.castSleepRelease == nil {
		t.Fatalf("old external stop released new cast sleep lock: released=%d", released.Load())
	}
}

// #13: Store write registration synchronizes with shutdown so late restore cannot run after waitStoreWrites.
func TestRound56CodexBeginStoreWriteRejectsAfterShutdown(t *testing.T) {
	a := newTestAppWithStore(t)
	if !a.beginStoreWrite() {
		t.Fatal("expected beginStoreWrite before shutdown to succeed")
	}
	waited := make(chan bool, 1)
	go func() {
		waited <- a.waitStoreWrites(2 * time.Second)
	}()
	// Wait until shutdown closes registration, then verify new registrations are rejected.
	deadline := time.Now().Add(time.Second)
	for a.beginStoreWrite() {
		a.endStoreWrite()
		if time.Now().After(deadline) {
			t.Fatal("waitStoreWrites did not close store write gate")
		}
		time.Sleep(5 * time.Millisecond)
	}
	a.endStoreWrite()
	if ok := <-waited; !ok {
		t.Fatal("waitStoreWrites timed out")
	}
	if a.beginStoreWrite() {
		t.Fatal("beginStoreWrite succeeded after shutdown completed")
	}
}

// #17: Pressing H while controls are auto-hidden must reveal them instead of setting controlsHidden=true.
func TestRound56CodexHShortcutRevealsAutoHiddenControls(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	ch := model.Channel{model.KeyName: "HKeyTest", model.KeyURL: "http://example.test/live.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 900, 560)
	// Age interaction past idle timeout so controls render auto-hidden.
	a.setPlayerLastInteractionForTest(time.Now().Add(-playerControlsIdleTimeout - time.Second))
	view.Frame()
	if !a.playerControlsHidden() || !a.playerExtra().renderedControlsAutoHidden {
		t.Fatalf("expected controls auto-hidden before pressing H")
	}

	// Press H: must reveal controls and leave controlsHidden == false!
	view.Key(0, ui.KeyH)
	view.Frame()
	if a.player.controlsHidden || a.playerControlsHidden() {
		t.Fatalf("pressing H on auto-hidden controls hid them manually: controlsHidden=%t hidden=%t",
			a.player.controlsHidden, a.playerControlsHidden())
	}

	// Pressing H again while visible manually hides them.
	view.Key(0, ui.KeyH)
	view.Frame()
	if !a.player.controlsHidden || !a.playerControlsHidden() {
		t.Fatalf("second H press while visible did not hide controls")
	}
}

// #18 & #20: Player EPG diagnostics redact credentials and English mode translates External Player & Stop Casting.
func TestRound56CodexEPGDiagnosticsRedactionAndEnglishPlayerControls(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "English"
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }

	ch := model.Channel{model.KeyName: "BBC", model.KeyURL: "http://example.test/bbc.m3u8"}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	a.player.drawerOpen = true
	a.player.drawerTab = 1
	a.player.epgDiagOpen = true
	a.player.epgResult = &epg.LookupResult{
		Attempts: []epg.AttemptResult{
			{SourceURL: "https://user:topsecret@epg.example.test/guide.xml?token=toksecret", Attempted: true, Success: false, Error: "timeout"},
		},
	}

	view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 600)
	view.Frame()
	if view.HasText("topsecret") || view.HasText("toksecret") {
		t.Fatal("player EPG diagnostics leaked credential/token from EPG URL")
	}
	var launched []string
	a.testLaunchExternalPlayer = func(kind player.ExternalPlayerKind, _ string) error {
		launched = append(launched, string(kind))
		return nil
	}
	if _, ok := view.Find("Playback Settings"); !ok {
		t.Fatal("expected translated 'Playback Settings' control in English mode")
	}
	if err := view.Click("Playback Settings"); err != nil {
		t.Fatalf("open Playback Settings menu for IINA: %v", err)
	}
	if err := view.ChooseMenuItem("External Player", "Open in IINA"); err != nil {
		t.Fatalf("choose 'Open in IINA' menu item: %v", err)
	}
	if err := view.Click("Playback Settings"); err != nil {
		t.Fatalf("reopen Playback Settings menu for VLC: %v", err)
	}
	if err := view.ChooseMenuItem("External Player", "Open in VLC"); err != nil {
		t.Fatalf("choose 'Open in VLC' menu item: %v", err)
	}
	if len(launched) != 2 || launched[0] != string(player.ExternalIINA) || launched[1] != string(player.ExternalVLC) {
		t.Fatalf("external launches = %v, want [IINA VLC]", launched)
	}

	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceName: "Living Room TV"}
	castView := ui.NewTester(func(c *ui.Context) { a.renderPlayerDLNABody(c, true, time.Minute, true) }, 460, 500)
	castView.Frame()
	if _, ok := castView.AccessByRole(ui.RoleButton, "Stop Casting"); !ok {
		t.Fatal("expected translated 'Stop Casting' button in English mode")
	}
	if castView.HasText("停止投屏") {
		t.Fatal("hard-coded Chinese '停止投屏' still rendered in English mode")
	}

	// Round 2 #12: Subtitle, Enhance, and Gear menus must render fully in English without mixed Chinese.
	a.settings.videoEnhanceEnabled = true
	a.player.subtitleMode = 1
	a.player.qualityEnhance = true
	view.Frame()
	if _, ok := view.Find("Subtitles: Auto"); !ok {
		t.Fatal("expected translated 'Subtitles: Auto' button in English mode")
	}
	if err := view.Click("Subtitles: Auto"); err != nil {
		t.Fatalf("open Subtitle menu: %v", err)
	}
	if err := view.ChooseMenuItem("Subtitles Off"); err != nil {
		t.Fatalf("choose 'Subtitles Off' menu item: %v", err)
	}
	if a.player.subtitleMode != 0 {
		t.Fatalf("subtitleMode = %d after choosing Subtitles Off, want 0", a.player.subtitleMode)
	}
	view.Frame()
	if _, ok := view.Find("Enhance · On"); !ok {
		t.Fatal("expected translated 'Enhance · On' button in English mode")
	}
	if err := view.Click("Enhance · On"); err != nil {
		t.Fatalf("open Enhance menu: %v", err)
	}
	if err := view.ChooseMenuItem("Video Quality Boost (Deinterlace / Upscale)"); err != nil {
		t.Fatalf("choose translated Enhance menu item: %v", err)
	}
	view.Frame()
	if err := view.Click("Playback Settings"); err != nil {
		t.Fatalf("open Playback Settings (Gear) menu: %v", err)
	}
	if err := view.ChooseMenuItem("Aspect Ratio：Fit", "Fill"); err != nil {
		t.Fatalf("choose 'Aspect Ratio：Fit > Fill' gear menu item: %v", err)
	}
	if a.player.aspectIdx != 2 {
		t.Fatalf("aspectIdx = %d after choosing Display：Fill, want 2", a.player.aspectIdx)
	}
	if err := view.Click("Playback Settings"); err != nil {
		t.Fatalf("reopen Playback Settings menu: %v", err)
	}
	if err := view.ChooseMenuItem("Audio：Default Track", "Default Track"); err != nil {
		t.Fatalf("choose 'Audio：Default Track' gear menu item: %v", err)
	}
	for _, leaked := range []string{"关闭字幕", "自动内嵌字幕", "画质增强", "帧率增强", "自适应", "铺满", "默认音轨", "播放选项"} {
		if view.HasText(leaked) {
			t.Fatalf("English player toolbar leaked hardcoded Chinese label %q", leaked)
		}
	}
}

// Round 2 #3: Plaintext M3U export strips origin-scoped credential headers like X-API-Key.
func TestRound56CodexExportM3UStripsCredentialHeaders(t *testing.T) {
	a := newTestAppWithStore(t)
	cfg := &model.Config{
		ID:    "cfg-exp-cred",
		Title: "CredSource",
		Type:  model.ConfigTypeRemote,
		Headers: map[string]string{
			"X-API-Key":       "owner-secret-key",
			"Accept-Language": "en-US",
		},
	}
	ch := model.Channel{
		model.KeyName:       "News",
		model.KeyURL:        "https://stream.example.test/news.m3u8",
		model.KeyHTTPHeader: "X-API-Key: route-secret-key\nAccept-Language: en-US",
	}
	ch.EnsureKey()
	cfg.Channels = []model.Channel{ch}
	a.configs = []*model.Config{cfg}

	out, _, _, err := a.buildExportM3U(context.Background(), cfg, cfg.Channels, nil, nil)
	if err != nil {
		t.Fatalf("buildExportM3U: %v", err)
	}
	for _, secret := range []string{"X-API-Key", "owner-secret-key", "route-secret-key"} {
		if strings.Contains(out, secret) {
			t.Fatalf("buildExportM3U leaked credential %q in:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "Accept-Language: en-US") {
		t.Fatalf("buildExportM3U dropped safe Accept-Language header:\n%s", out)
	}
}

// Round 2 #4: Replacing an active enhanced cast with a direct cast releases the old sleep lock.
func TestRound56CodexDirectCastReplacesEnhancedCastAndReleasesSleepLock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.Header.Get("SOAPACTION")
		respTag := "PlayResponse"
		if strings.Contains(action, "SetAVTransportURI") {
			respTag = "SetAVTransportURIResponse"
		} else if strings.Contains(action, "Stop") {
			respTag = "StopResponse"
		} else if strings.Contains(action, "GetTransportInfo") {
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>PLAYING</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
			return
		}
		_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:` + respTag + ` xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"></u:` + respTag + `></s:Body></s:Envelope>`))
	}))
	defer srv.Close()

	a := newTestAppWithStore(t)
	t.Cleanup(a.shutdown)
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false
	a.settings.customUserAgent = defaultPlatformUserAgent()
	dispatched := make(chan func(), 16)
	a.setWindowHooks(windowHooks{
		dispatch:      func(fn func()) { dispatched <- fn },
		invalidateAll: func() {},
	})
	ch := model.Channel{model.KeyName: "Live", model.KeyURL: "http://example.test/live.m3u8"}
	ch.EnsureKey()
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.dlnaStatus = dlna.CastStatus{State: dlna.CastCasting, DeviceID: "tv-1", DeviceName: "TV", Enhanced: true}

	var released atomic.Int32
	a.castSleepRelease = func() { released.Add(1) }
	a.castSleepCastReqID = 99

	dev := dlna.Device{ID: "tv-1", FriendlyName: "TV", AVTransportURL: srv.URL + "/av"}
	a.player.dlnaEnhanced = false
	a.castToDLNADeviceAsync(dev)

	select {
	case fn := <-dispatched:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for direct cast completion dispatch")
	}

	if a.player.dlnaStatus.Enhanced {
		t.Fatal("expected direct cast status (Enhanced=false)")
	}
	if released.Load() != 1 || a.castSleepRelease != nil {
		t.Fatalf("direct cast replacing enhanced cast did not release sleep lock: released=%d nil=%t",
			released.Load(), a.castSleepRelease == nil)
	}
}

// Round 2 #5: Shutdown waits for accepted backup export/import through completion and rejects post-shutdown runs.
func TestRound56CodexShutdownWaitsForAcceptedBackupExportAndImport(t *testing.T) {
	a := newTestAppWithStore(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	a.testBeforeStoreWrite = func() {
		close(entered)
		<-release
	}

	outPath := filepath.Join(t.TempDir(), "backup.json")
	exportDone := make(chan error, 1)
	go func() {
		accepted, err := a.runTrackedBackupExport(a.store, outPath)
		if !accepted {
			exportDone <- context.Canceled
			return
		}
		exportDone <- err
	}()
	<-entered

	shutDone := make(chan struct{})
	go func() {
		a.shutdown()
		close(shutDone)
	}()

	select {
	case <-shutDone:
		t.Fatal("shutdown returned before accepted backup export finished")
	case <-time.After(60 * time.Millisecond):
	}

	close(release)
	if err := <-exportDone; err != nil {
		t.Fatalf("exportBackupToPath: %v", err)
	}
	select {
	case <-shutDone:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not complete after backup export finished")
	}
	if data, err := os.ReadFile(outPath); err != nil || len(data) == 0 {
		t.Fatalf("exported backup missing after shutdown: err=%v len=%d", err, len(data))
	}

	// Late backup import after shutdown must be rejected without touching the store.
	a.testBeforeStoreWrite = nil
	if accepted, _, _, _ := a.runTrackedBackupImport(a.store, outPath, store.BackupRestoreMerge); accepted {
		t.Fatal("runTrackedBackupImport accepted after shutdown completed")
	}
}

// Round 2 #8: Editing a saved IPv6 proxy whose zone begins with "25" preserves the zone.
func TestRound56CodexEditIPv6Zone25ProxyPreservesZone(t *testing.T) {
	a := newTestAppWithStore(t)
	t.Cleanup(a.shutdown)

	saved, err := a.store.SaveUserProxy(model.UserProxy{
		Name: "LinkLocal25",
		Type: "HTTP",
		Host: "[fe80::1%2525eth]",
		Port: "7890",
	})
	if err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	if saved.Host != "[fe80::1%25eth]" {
		t.Fatalf("initial saved.Host = %q, want [fe80::1%%25eth]", saved.Host)
	}
	a.userProxies = []model.UserProxy{saved}

	// Simulate clicking Edit on the saved proxy and changing its display name.
	a.proxyEditID = saved.ID
	a.proxyEditCanonical = true
	a.proxyFormName = "LinkLocal25-Renamed"
	a.proxyFormType = saved.Type
	a.proxyFormHost = saved.Host
	a.proxyFormPort = saved.Port
	a.saveUserProxyForm()
	if a.proxyFormErr != "" {
		t.Fatalf("saveUserProxyForm error: %s", a.proxyFormErr)
	}
	listed, err := a.store.ListUserProxies()
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListUserProxies: %v len=%d", err, len(listed))
	}
	if listed[0].URLString() != "http://[fe80::1%2525eth]:7890" {
		t.Fatalf("edited proxy URLString = %q, want http://[fe80::1%%2525eth]:7890", listed[0].URLString())
	}
}
