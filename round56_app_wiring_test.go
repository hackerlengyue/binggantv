package main

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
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
	"kankan/internal/model"
	"kankan/internal/preview"
	"kankan/internal/store"
)

func newMockAVTransportServer(t *testing.T, state *atomic.Value) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.Header.Get("SOAPACTION")
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		switch {
		case strings.Contains(action, "GetTransportInfo"):
			cur, _ := state.Load().(string)
			if cur == "" {
				cur = "PLAYING"
			}
			fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <CurrentTransportState>%s</CurrentTransportState>
      <CurrentTransportStatus>OK</CurrentTransportStatus>
      <CurrentSpeed>1</CurrentSpeed>
    </u:GetTransportInfoResponse>
  </s:Body>
</s:Envelope>`, cur)
		default:
			soapMethod := "Response"
			if _, after, ok := strings.Cut(strings.Trim(action, `"`), "#"); ok && after != "" {
				soapMethod = after + "Response"
			}
			fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body><u:%s xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/></s:Body>
</s:Envelope>`, soapMethod)
		}
	}))
}

func TestRound56AppWiring_DLNAExternalStopReleasesLockAndUpdatesState(t *testing.T) {
	var transportState atomic.Value
	transportState.Store("PLAYING")
	srv := newMockAVTransportServer(t, &transportState)
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	a.dlnaCtrl.SetPollInterval(15 * time.Millisecond)

	dispatched := make(chan func(), 8)
	var invalidated atomic.Int32
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			dispatched <- fn
		},
		invalidateAll: func() {
			invalidated.Add(1)
		},
	})

	dev := dlna.Device{
		ID:             "dev-1",
		FriendlyName:   "Living Room TV",
		AVTransportURL: srv.URL + "/avtransport",
	}
	if err := a.dlnaCtrl.Cast(context.Background(), dev, "CCTV-1", "http://example.com/live.m3u8", nil, false, nil); err != nil {
		t.Fatalf("Cast failed: %v", err)
	}
	a.player.dlnaStatus = a.dlnaCtrl.Status()
	if a.player.dlnaStatus.State != dlna.CastCasting {
		t.Fatalf("expected CastCasting after Cast, got %q", a.player.dlnaStatus.State)
	}

	var lockReleased atomic.Int32
	a.castSleepRelease = func() {
		lockReleased.Add(1)
	}

	// Simulate TV remote stopping playback externally.
	transportState.Store("STOPPED")

	select {
	case fn := <-dispatched:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for DLNA external-stop callback dispatch")
	}

	if a.player.dlnaStatus.State != dlna.CastIdle {
		t.Fatalf("expected dlnaStatus.State == CastIdle, got %q", a.player.dlnaStatus.State)
	}
	if got := lockReleased.Load(); got != 1 {
		t.Fatalf("expected cast sleep lock released once, got %d", got)
	}
	if a.castSleepRelease != nil {
		t.Fatal("expected castSleepRelease to be cleared after release")
	}
	if invalidated.Load() < 1 {
		t.Fatal("expected invalidateOtherWindows to be called on external stop")
	}
	foundNotice := false
	for _, toast := range a.pendingToasts {
		if strings.Contains(toast.Title, "投屏设备已结束播放") || strings.Contains(toast.Description, "投屏设备已结束播放") {
			foundNotice = true
			break
		}
	}
	if !foundNotice {
		t.Fatalf("expected external-stop notice toast, got %+v", a.pendingToasts)
	}
}

func TestRound56AppWiring_DLNAExternalStopDoesNotReleaseSupersedingCastLock(t *testing.T) {
	var transportState atomic.Value
	transportState.Store("PLAYING")
	srv := newMockAVTransportServer(t, &transportState)
	defer srv.Close()

	a := newApp()
	defer a.shutdown()
	a.dlnaCtrl.SetPollInterval(15 * time.Millisecond)

	dispatched := make(chan func(), 8)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			dispatched <- fn
		},
	})

	dev1 := dlna.Device{
		ID:             "dev-1",
		FriendlyName:   "TV 1",
		AVTransportURL: srv.URL + "/avtransport",
	}
	if err := a.dlnaCtrl.Cast(context.Background(), dev1, "Ch1", "http://example.com/1.m3u8", nil, false, nil); err != nil {
		t.Fatalf("first Cast failed: %v", err)
	}

	// Trigger external stop for cast #1 and hold its dispatched UI closure.
	transportState.Store("STOPPED")
	var staleExternalStopFn func()
	select {
	case staleExternalStopFn = <-dispatched:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first cast external-stop dispatch")
	}

	// Before the stale callback runs on the UI thread, a superseding cast #2 starts.
	transportState.Store("PLAYING")
	dev2 := dlna.Device{
		ID:             "dev-2",
		FriendlyName:   "TV 2",
		AVTransportURL: srv.URL + "/avtransport",
	}
	if err := a.dlnaCtrl.Cast(context.Background(), dev2, "Ch2", "http://example.com/2.m3u8", nil, false, nil); err != nil {
		t.Fatalf("superseding Cast failed: %v", err)
	}
	a.player.dlnaStatus = a.dlnaCtrl.Status()
	a.pendingToasts = nil

	var lock2Released atomic.Int32
	a.castSleepRelease = func() {
		lock2Released.Add(1)
	}

	// Now execute the stale callback from cast #1 on the UI thread.
	staleExternalStopFn()

	if a.player.dlnaStatus.State != dlna.CastCasting {
		t.Fatalf("expected superseding cast to remain CastCasting, got %q", a.player.dlnaStatus.State)
	}
	if a.player.dlnaStatus.DeviceID != "dev-2" {
		t.Fatalf("expected superseding DeviceID dev-2, got %q", a.player.dlnaStatus.DeviceID)
	}
	if got := lock2Released.Load(); got != 0 {
		t.Fatalf("expected superseding cast sleep lock NOT to be released, got %d", got)
	}
	if a.castSleepRelease == nil {
		t.Fatal("expected superseding castSleepRelease to stay armed")
	}
	for _, toast := range a.pendingToasts {
		if strings.Contains(toast.Title, "投屏设备已结束播放") || strings.Contains(toast.Description, "投屏设备已结束播放") {
			t.Fatalf("unexpected external-stop toast for superseding cast: %+v", a.pendingToasts)
		}
	}
}

func TestRound56AppWiring_ShutdownDrainsInFlightStoreWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kankan.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}

	a := newAppWithStore(st)
	// Use an async non-blocking dispatch queue to mirror windowManager.enqueueDispatch.
	var mu sync.Mutex
	var queued []func()
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) {
			mu.Lock()
			queued = append(queued, fn)
			mu.Unlock()
		},
	})

	writeEntered := make(chan struct{})
	releaseWrite := make(chan struct{})
	a.testBeforeStoreWrite = func() {
		close(writeEntered)
		<-releaseWrite
	}

	cfg := &model.Config{
		ID:    "cfg-round56-drain",
		Title: "Quit Drain Test",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "CCTV-1", model.KeyURL: "http://example.com/cctv1.m3u8"},
		},
	}
	prepared, err := store.PrepareConfigSaveNormalized(cfg)
	if err != nil {
		t.Fatalf("PrepareConfigSaveNormalized failed: %v", err)
	}

	a.commitPreparedNewConfigAsync(prepared, nil, nil)

	select {
	case <-writeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("background store writer did not start")
	}

	shutdownDone := make(chan struct{})
	go func() {
		a.shutdown()
		close(shutdownDone)
	}()

	// shutdown() must wait for the in-flight SQLite write rather than returning immediately.
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned while store write was still in flight")
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseWrite)

	select {
	case <-shutdownDone:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not finish after store write completed")
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close failed: %v", err)
	}

	reopened, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store failed: %v", err)
	}
	defer reopened.Close()

	saved, err := reopened.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("expected config %q to be durably persisted before st.Close, got err: %v", cfg.ID, err)
	}
	if saved.Title != "Quit Drain Test" || len(saved.Channels) != 1 {
		t.Fatalf("unexpected persisted config: title=%q channels=%d", saved.Title, len(saved.Channels))
	}
}

func TestRound56AppWiring_SidebarShortcutsOnlyAffectMainWindow(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	var invalidated atomic.Int32
	a.setWindowHooks(windowHooks{
		invalidateAll: func() {
			invalidated.Add(1)
		},
	})

	// Round 58 (Agy #2 P2-8): the Settings window has no collapsible main sidebar,
	// so Cmd+\ and Cmd+Alt+S are intentionally inert there: they must neither
	// collapse the Main window's sidebar nor repaint other windows.
	settingsTester := ui.NewTester(a.settingsWindowView, 840, 640)
	settingsTester.Frame()

	if a.collapsed {
		t.Fatal("expected sidebar initially expanded")
	}

	settingsTester.Key(ui.Cmd, ui.KeyBackslash)
	if a.collapsed {
		t.Fatal("Cmd+\\ in the Settings window must not collapse the main sidebar")
	}
	settingsTester.Key(ui.Cmd|ui.Alt, ui.KeyS)
	if a.collapsed {
		t.Fatal("Cmd+Alt+S in the Settings window must not collapse the main sidebar")
	}
	if invalidated.Load() != 0 {
		t.Fatalf("Settings-window sidebar chords must not invalidate other windows, got %d", invalidated.Load())
	}

	// Main window: both Cmd+Alt+S and Cmd+\ must toggle sidebar collapse as advertised by toggleShortcutHint().
	mainTester := ui.NewTester(a.view, 1080, 680)
	mainTester.Frame()

	beforeInv := invalidated.Load()
	mainTester.Key(ui.Cmd|ui.Alt, ui.KeyS)
	if !a.collapsed {
		t.Fatal("expected Cmd+Alt+S in Main window to collapse sidebar")
	}
	if invalidated.Load() <= beforeInv {
		t.Fatal("expected invalidateOtherWindows after Cmd+Alt+S in Main window")
	}
	beforeInv = invalidated.Load()
	mainTester.Key(ui.Cmd, ui.KeyBackslash)
	if a.collapsed {
		t.Fatal("expected Cmd+\\ in Main window to expand sidebar")
	}
	if invalidated.Load() <= beforeInv {
		t.Fatal("expected invalidateOtherWindows after Cmd+\\ in Main window")
	}
}

func TestRound56AppWiring_SubtitleTargetLanguagesAll11PlusLegacy(t *testing.T) {
	if len(subtitleTargetLanguageOptions) != 11 {
		t.Fatalf("expected 11 APTV target languages, got %d: %v", len(subtitleTargetLanguageOptions), subtitleTargetLanguageOptions)
	}

	cases := []struct {
		label string
		want  string
	}{
		{"简体中文", "zh-Hans"},
		{"繁體中文（台灣）", "zh-Hant-TW"},
		{"繁體中文（香港）", "zh-Hant-HK"},
		{"English", "en"},
		{"日本語", "ja"},
		{"한국어", "ko"},
		{"Français", "fr"},
		{"Deutsch", "de"},
		{"Español", "es"},
		{"Русский", "ru"},
		{"العربية", "ar"},
		// Legacy persisted setting compatibility:
		{"繁體中文", "zh-Hant"},
	}

	a := newApp()
	defer a.shutdown()

	for _, tc := range cases {
		if got := mapSubtitleTargetLanguage(tc.label); got != tc.want {
			t.Errorf("mapSubtitleTargetLanguage(%q) = %q, want %q", tc.label, got, tc.want)
		}
		a.settings.subTargetLang = tc.label
		cfg := a.buildTranslatorConfig()
		if cfg.TargetLang != tc.want {
			t.Errorf("buildTranslatorConfig() for %q: TargetLang = %q, want %q", tc.label, cfg.TargetLang, tc.want)
		}
	}

	// Legacy persisted "繁體中文" renders cleanly in Settings AI view without blanking or corrupting setting.
	a.settings.subTargetLang = "繁體中文"
	a.settings.enableSubTranslation = true
	a.settingsCategoryID = "ai"
	tr := ui.NewTester(a.settingsWindowView, 840, 640)
	tr.Frame()
	if !tr.HasText("繁體中文（台灣）") {
		t.Fatalf("expected legacy 繁體中文 to display as 繁體中文（台灣） in dropdown, texts: %v", tr.Texts())
	}
}

func TestRound56AppWiring_BuiltinLogoPackStatusHint(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settingsCategoryID = "channel"

	// Case 1: nil logoResolver
	a.logoResolver = nil
	trNil := ui.NewTester(a.settingsWindowView, 840, 640)
	trNil.Frame()
	if !trNil.HasText("未找到内置台标资源（可将台标放入 resources/logos 目录）") {
		t.Fatalf("expected missing-logos hint when logoResolver is nil, got texts: %v", trNil.Texts())
	}

	// Case 2: empty directory (Count() == 0)
	emptyDir := t.TempDir()
	a.logoResolver = preview.NewLogoResolver(emptyDir)
	if a.logoResolver.Count() != 0 {
		t.Fatalf("expected Count() == 0 for empty dir, got %d", a.logoResolver.Count())
	}
	trEmpty := ui.NewTester(a.settingsWindowView, 840, 640)
	trEmpty.Frame()
	if !trEmpty.HasText("未找到内置台标资源（可将台标放入 resources/logos 目录）") {
		t.Fatalf("expected missing-logos hint when Count() == 0, got texts: %v", trEmpty.Texts())
	}

	// Case 3: populated directory (Count() > 0)
	logoDir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	f, err := os.Create(filepath.Join(logoDir, "CCTV1.png"))
	if err != nil {
		t.Fatalf("create test logo png failed: %v", err)
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		t.Fatalf("encode test logo png failed: %v", err)
	}
	_ = f.Close()

	a.logoResolver = preview.NewLogoResolver(logoDir)
	if a.logoResolver.Count() != 1 {
		t.Fatalf("expected Count() == 1, got %d", a.logoResolver.Count())
	}
	trPop := ui.NewTester(a.settingsWindowView, 840, 640)
	trPop.Frame()
	if !trPop.HasText("已加载 1 个内置台标") {
		t.Fatalf("expected loaded count hint '已加载 1 个内置台标', got texts: %v", trPop.Texts())
	}
}

func TestRound56AppWiring_EnhanceSettingsConsequenceHint(t *testing.T) {
	a := newApp()
	defer a.shutdown()

	const wantHint = "开启后将强制软件解码并升高 CPU 占用"

	// Video settings: 启用画面增强
	a.settingsCategoryID = "video"
	trVideo := ui.NewTester(a.settingsWindowView, 840, 720)
	trVideo.Frame()
	if !trVideo.HasText(wantHint) {
		t.Fatalf("expected consequence hint %q in Video settings, texts: %v", wantHint, trVideo.Texts())
	}

	// Advanced settings: 反交错 & 帧率翻倍
	a.settingsCategoryID = "advanced"
	trAdv := ui.NewTester(a.settingsWindowView, 840, 720)
	trAdv.Frame()
	count := 0
	for _, txt := range trAdv.Texts() {
		if txt == wantHint {
			count++
		}
	}
	if count < 2 {
		t.Fatalf("expected consequence hint %q on both 反交错 and 帧率翻倍 (count >= 2), got %d", wantHint, count)
	}
}
