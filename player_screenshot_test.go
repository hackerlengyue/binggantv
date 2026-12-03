package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func makeScreenshotTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{R: 255, G: 45, B: 85, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

type screenshotCapableFakeSurface struct {
	*fakeNativePlayerSurface
	captureFn func(ctx context.Context, outputPath string) error
	calls     atomic.Int32
}

func (s *screenshotCapableFakeSurface) CaptureScreenshot(ctx context.Context, outputPath string) error {
	s.calls.Add(1)
	if s.captureFn != nil {
		return s.captureFn(ctx, outputPath)
	}
	return errors.ErrUnsupported
}

func TestSanitizeScreenshotChannelName(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: "CookieTV"},
		{name: "spaces only", raw: "   \t\n ", want: "CookieTV"},
		{name: "normal cjk", raw: "CCTV-1 综合高清", want: "CCTV-1_综合高清"},
		{name: "illegal path chars", raw: `News/HD:4K*2026?"<>|\live`, want: "News_HD_4K_2026_live"},
		{name: "path traversal", raw: "../../etc/passwd", want: "etc_passwd"},
		{name: "dots only", raw: "...", want: "CookieTV"},
		{name: "windows reserved CON", raw: "CON", want: "CookieTV"},
		{name: "windows reserved nul with ext", raw: "nul.png", want: "CookieTV"},
		{name: "windows reserved COM1", raw: "com1", want: "CookieTV"},
		{name: "strip url credentials", raw: "CCTV http://user:secretpass@iptv.test/live?token=abc123", want: "CCTV"},
		{name: "only url falls back", raw: "https://user:pass@host.test/stream.m3u8?auth=xyz", want: "CookieTV"},
		{name: "strip inline token pair", raw: "HBO token=secret999 HD", want: "HBO_HD"},
		{name: "control and bidi chars", raw: "BBC\x00\x1f\u202eWorld", want: "BBCWorld"},
		{name: "long name capped", raw: strings.Repeat("频", 80), want: strings.Repeat("频", screenshotMaxNameRunes)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeScreenshotChannelName(tc.raw)
			if got != tc.want {
				t.Fatalf("sanitizeScreenshotChannelName(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			for _, forbidden := range []string{"secretpass", "abc123", "secret999", "://", "/", "\\"} {
				if strings.Contains(got, forbidden) {
					t.Errorf("sanitized name %q must not contain %q", got, forbidden)
				}
			}
		})
	}
}

func TestAllocateScreenshotPathCollisions(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 21, 55, 7, 0, time.UTC)

	p0, err := allocateScreenshotPath(dir, "CCTV 5+", now)
	if err != nil {
		t.Fatalf("allocate 0: %v", err)
	}
	if filepath.Base(p0) != "CCTV_5+_20261203_215507.png" {
		t.Fatalf("unexpected base 0: %q", filepath.Base(p0))
	}
	if err := os.WriteFile(p0, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	p1, err := allocateScreenshotPath(dir, "CCTV 5+", now)
	if err != nil {
		t.Fatalf("allocate 1: %v", err)
	}
	if filepath.Base(p1) != "CCTV_5+_20261203_215507_1.png" {
		t.Fatalf("unexpected base 1: %q", filepath.Base(p1))
	}
	if err := os.WriteFile(p1, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	p2, err := allocateScreenshotPath(dir, "CCTV 5+", now)
	if err != nil {
		t.Fatalf("allocate 2: %v", err)
	}
	if filepath.Base(p2) != "CCTV_5+_20261203_215507_2.png" {
		t.Fatalf("unexpected base 2: %q", filepath.Base(p2))
	}
}

func TestResolveDefaultScreenshotDirAndFallback(t *testing.T) {
	origGOOS := screenshotGOOS
	origHome := screenshotUserHomeDir
	origCfg := screenshotUserConfigDir
	t.Cleanup(func() {
		screenshotGOOS = origGOOS
		screenshotUserHomeDir = origHome
		screenshotUserConfigDir = origCfg
	})

	homeDir := t.TempDir()
	cfgDir := t.TempDir()
	screenshotGOOS = "darwin"
	screenshotUserHomeDir = func() (string, error) { return homeDir, nil }
	screenshotUserConfigDir = func() (string, error) { return cfgDir, nil }

	got, err := resolveDefaultScreenshotDir()
	if err != nil {
		t.Fatalf("resolveDefaultScreenshotDir: %v", err)
	}
	want := filepath.Join(homeDir, "Pictures", "CookieTV")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Fallback to <UserConfigDir>/kankan/screenshots when home is unavailable.
	screenshotUserHomeDir = func() (string, error) { return "", errors.New("no home") }
	gotFallback, err := resolveDefaultScreenshotDir()
	if err != nil {
		t.Fatalf("resolveDefaultScreenshotDir fallback: %v", err)
	}
	wantFallback := filepath.Join(cfgDir, "kankan", "screenshots")
	if gotFallback != wantFallback {
		t.Fatalf("fallback got %q, want %q", gotFallback, wantFallback)
	}
}

func TestScreenshotRevealCommandPerOS(t *testing.T) {
	name, args, err := screenshotRevealCommand("darwin", "/tmp/shot.png", false)
	if err != nil || name != "open" || len(args) != 2 || args[0] != "-R" || args[1] != "/tmp/shot.png" {
		t.Fatalf("darwin file reveal = (%q, %v, %v)", name, args, err)
	}
	name, args, err = screenshotRevealCommand("darwin", "/tmp/shots", true)
	if err != nil || name != "open" || len(args) != 1 || args[0] != "/tmp/shots" {
		t.Fatalf("darwin dir reveal = (%q, %v, %v)", name, args, err)
	}
	name, args, err = screenshotRevealCommand("linux", "/tmp/shots/frame.png", false)
	if err != nil || name != "xdg-open" || len(args) != 1 || args[0] != "/tmp/shots" {
		t.Fatalf("linux file reveal = (%q, %v, %v)", name, args, err)
	}
	name, args, err = screenshotRevealCommand("windows", `C:\Users\me\Pictures\CookieTV\shot.png`, false)
	if err != nil || !strings.HasSuffix(strings.ToLower(name), "explorer.exe") || len(args) != 1 || args[0] != `/select,C:\Users\me\Pictures\CookieTV\shot.png` {
		t.Fatalf("windows file reveal = (%q, %v, %v)", name, args, err)
	}
}

func TestPlayerScreenshotBusyGuardNativeFallbackAndWindowClose(t *testing.T) {
	origResolveDir := resolveScreenshotDirFn
	origFFmpeg := captureScreenshotFFmpegFn
	origReveal := revealScreenshotPathFn
	origNow := screenshotNowFn
	t.Cleanup(func() {
		resolveScreenshotDirFn = origResolveDir
		captureScreenshotFFmpegFn = origFFmpeg
		revealScreenshotPathFn = origReveal
		screenshotNowFn = origNow
	})

	shotDir := t.TempDir()
	validPNG := makeScreenshotTestPNG(t)
	resolveScreenshotDirFn = func() (string, error) { return shotDir, nil }
	screenshotNowFn = func() time.Time { return time.Date(2026, 12, 3, 22, 0, 0, 0, time.UTC) }

	// 1. Busy guard prevents overlapping captures; success posts toast with reveal action.
	a := newTestAppWithStore(t)
	dispatchDone := make(chan struct{}, 4)
	var dispatchMu sync.Mutex
	var queued []func()
	a.dispatchFn = func(fn func()) {
		dispatchMu.Lock()
		queued = append(queued, fn)
		dispatchMu.Unlock()
		dispatchDone <- struct{}{}
	}
	drainDispatch := func() {
		t.Helper()
		select {
		case <-dispatchDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for screenshot UI dispatch")
		}
		dispatchMu.Lock()
		fns := append([]func(){}, queued...)
		queued = nil
		dispatchMu.Unlock()
		for _, fn := range fns {
			fn()
		}
	}

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	surf := &screenshotCapableFakeSurface{
		fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer),
		captureFn: func(ctx context.Context, outputPath string) error {
			started <- struct{}{}
			<-release
			return os.WriteFile(outputPath, validPNG, 0o644)
		},
	}
	a.player.channel = model.Channel{model.KeyName: "CCTV-1 高清", model.KeyURL: "https://example.com/live.m3u8"}
	a.player.sessionActive = true
	a.player.playing = true
	a.player.loadReqID = 1
	a.player.nativeActive = true
	a.player.nativeSurf = surf
	a.player.nativeSnap.State = "playing"

	var revealedPath string
	revealDone := make(chan string, 1)
	revealScreenshotPathFn = func(path string) error {
		revealDone <- path
		return nil
	}

	tt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 1040, 620)
	if _, ok := tt.Find("画面截图"); !ok {
		t.Fatalf("missing screenshot dock button; texts=%v", tt.Texts())
	}

	// Trigger via keyboard shortcut S.
	tt.Key(0, ui.KeyS)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("shortcut S did not start screenshot capture")
	}
	if !a.playerExtra().screenshotBusy {
		t.Fatal("expected screenshotBusy=true while capture is in flight")
	}
	// Second S press while busy must be ignored.
	tt.Key(0, ui.KeyS)
	if got := surf.calls.Load(); got != 1 {
		t.Fatalf("expected busy guard to block overlapping capture, calls=%d", got)
	}

	close(release)
	drainDispatch()

	if a.playerExtra().screenshotBusy {
		t.Fatal("expected screenshotBusy=false after capture completes")
	}
	if len(a.pendingToasts) == 0 {
		t.Fatal("expected success toast to be queued")
	}
	toast := a.pendingToasts[len(a.pendingToasts)-1]
	if toast.Type != "success" || toast.Title != "截图已保存" || !strings.HasSuffix(toast.Description, ".png") {
		t.Fatalf("unexpected success toast: %#v", toast)
	}
	if toast.Action != "查看文件" || toast.OnAction == nil {
		t.Fatalf("expected reveal action on toast: %#v", toast)
	}
	toast.OnAction()
	select {
	case revealedPath = <-revealDone:
	case <-time.After(2 * time.Second):
		t.Fatal("reveal action did not fire")
	}
	if filepath.Base(revealedPath) != toast.Description {
		t.Fatalf("revealed %q does not match toast filename %q", revealedPath, toast.Description)
	}

	// 2. Native capture error falls back to FFmpeg fallback.
	a.pendingToasts = nil
	surf.captureFn = func(ctx context.Context, outputPath string) error {
		return errors.New("native pixel buffer unavailable")
	}
	var fallbackCalled atomic.Int32
	captureScreenshotFFmpegFn = func(ctx context.Context, opts player.ScreenshotFallbackOptions, outputPath string) error {
		fallbackCalled.Add(1)
		return os.WriteFile(outputPath, validPNG, 0o644)
	}
	a.capturePlayerScreenshotAsync()
	drainDispatch()
	if fallbackCalled.Load() != 1 {
		t.Fatalf("expected FFmpeg fallback to run once, got %d", fallbackCalled.Load())
	}
	if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Type != "success" {
		t.Fatalf("expected success toast from FFmpeg fallback, got %#v", a.pendingToasts)
	}

	// 3. Failure redacts credentials and resets busy guard.
	a.pendingToasts = nil
	captureScreenshotFFmpegFn = func(ctx context.Context, opts player.ScreenshotFallbackOptions, outputPath string) error {
		return errors.New("failed to open https://user:topsecret@stream.example/live?token=abc123")
	}
	a.capturePlayerScreenshotAsync()
	drainDispatch()
	if a.playerExtra().screenshotBusy {
		t.Fatal("expected screenshotBusy=false after failure")
	}
	if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Type != "error" {
		t.Fatalf("expected error toast, got %#v", a.pendingToasts)
	}
	errToast := a.pendingToasts[len(a.pendingToasts)-1]
	for _, secret := range []string{"topsecret", "abc123", "stream.example"} {
		if strings.Contains(errToast.Description, secret) || strings.Contains(errToast.Title, secret) {
			t.Errorf("error toast leaked %q: %#v", secret, errToast)
		}
	}

	// 4. Closing player session cancels in-flight capture and resets busy guard.
	a.pendingToasts = nil
	canceledCh := make(chan struct{}, 1)
	surf.captureFn = func(ctx context.Context, outputPath string) error {
		<-ctx.Done()
		canceledCh <- struct{}{}
		return ctx.Err()
	}
	a.capturePlayerScreenshotAsync()
	if !a.playerExtra().screenshotBusy {
		t.Fatal("expected screenshotBusy=true before close")
	}
	a.closePlayerSession()
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("closing player session did not cancel in-flight screenshot")
	}
	if a.playerExtra().screenshotBusy {
		t.Fatal("expected screenshotBusy=false after closePlayerSession")
	}
}

func TestScreenshotI18nAllLanguages(t *testing.T) {
	keys := []string{
		"画面截图",
		"画面截图 (S)",
		"正在截图...",
		"当前暂无可截图的画面",
		"截图已保存",
		"查看文件",
		"截图失败",
		"截图超时",
		"未找到 FFmpeg，无法回退截图",
		"打开截图目录失败",
	}
	for _, lang := range i18n.SupportedLanguages() {
		for _, key := range keys {
			got := i18n.TForLang(lang.Code, key)
			if strings.TrimSpace(got) == "" {
				t.Errorf("empty translation for lang=%s key=%q", lang.Code, key)
			}
			if lang.Code != i18n.LangZhHans && got == key {
				t.Errorf("missing translation for lang=%s key=%q (fell back to zh-Hans)", lang.Code, key)
			}
		}
	}
}
