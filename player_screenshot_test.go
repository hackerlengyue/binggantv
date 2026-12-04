package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo"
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
		{name: "Explorer delimiter", raw: "News, HD,,Live", want: "News_HD_Live"},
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
	original := filepath.Join(dir, "CCTV_5+_20261203_215507.png")
	if err := os.WriteFile(original, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}

	type result struct {
		path string
		err  error
	}
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	captured := make(chan result, 2)
	pngData := makeScreenshotTestPNG(t)
	for range 2 {
		go func() {
			path, err := capturePlayerScreenshot(t.Context(), dir, "CCTV 5+", now, nil, func(_ context.Context, outputPath string) error {
				err := os.WriteFile(outputPath, pngData, 0o600)
				ready <- struct{}{}
				<-release
				return err
			})
			captured <- result{path, err}
		}()
	}
	<-ready
	<-ready
	close(release)
	var paths []string
	for range 2 {
		res := <-captured
		if res.err != nil {
			t.Fatal(res.err)
		}
		paths = append(paths, filepath.Base(res.path))
	}
	slices.Sort(paths)
	if want := []string{"CCTV_5+_20261203_215507_1.png", "CCTV_5+_20261203_215507_2.png"}; !slices.Equal(paths, want) {
		t.Fatalf("published %v, want %v", paths, want)
	}
	if got, err := os.ReadFile(original); err != nil || string(got) != "existing" {
		t.Fatalf("existing screenshot changed: %q, %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 3 {
		t.Fatalf("capture leaked staging data: %v, %v", entries, err)
	}
}

func TestAllocateScreenshotPathUTF8BudgetAtMaximumSuffix(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(stage, makeScreenshotTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 3, 21, 55, 7, 0, time.UTC)
	name := "abc" + strings.Repeat("📺", 80)
	stem := sanitizeScreenshotChannelName(name)
	if !utf8.ValidString(stem) || len(stem) != screenshotMaxStemBytes {
		t.Fatalf("invalid filename stem of %d bytes: %q", len(stem), stem)
	}
	base := stem + "_" + now.Format(screenshotTimestampLayout)
	if name := screenshotFilename(base, screenshotMaxCollision); len(name) != 255 || !strings.HasSuffix(name, "_999.png") {
		t.Fatalf("invalid maximum collision filename: %q", name)
	}
	got, err := publishPlayerScreenshot(t.Context(), stage, dir, name, now)
	if err != nil || filepath.Base(got) != base+".png" {
		t.Fatalf("UTF-8 publication = %q, error %v", filepath.Base(got), err)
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
	if err != nil || name != "xdg-open" || len(args) != 1 || args[0] != filepath.Dir("/tmp/shots/frame.png") {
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
	queue := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { queue <- fn }
	drainCaptureCompletion := func() {
		t.Helper()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for a.playerExtra().screenshotBusy {
			select {
			case fn := <-queue:
				fn()
			case <-timer.C:
				t.Fatal("timed out waiting for screenshot UI dispatch")
			}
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
	drainCaptureCompletion()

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
	drainCaptureCompletion()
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
	drainCaptureCompletion()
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
	captureStarted := make(chan struct{})
	canceledCh := make(chan struct{}, 1)
	surf.captureFn = func(ctx context.Context, outputPath string) error {
		close(captureStarted)
		<-ctx.Done()
		canceledCh <- struct{}{}
		return ctx.Err()
	}
	a.capturePlayerScreenshotAsync()
	select {
	case <-captureStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("native screenshot did not start before close")
	}
	if !a.playerExtra().screenshotBusy {
		t.Fatal("expected screenshotBusy=true before close")
	}
	a.closePlayerSession()
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("closing player session did not cancel in-flight screenshot")
	}
	if !a.waitShutdownTasks(3 * time.Second) {
		t.Fatal("timed out waiting for the canceled capture worker")
	}
	for len(queue) > 0 {
		(<-queue)()
	}
	if a.playerExtra().screenshotBusy || len(a.pendingToasts) > 0 {
		t.Fatal("closed session accepted the canceled capture result")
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

func TestPlayerScreenshotFallbackScopesXtreamHeadersToCaptureTarget(t *testing.T) {
	const portal = "https://portal.example"
	cfg := &model.Config{
		ID: "portal", Type: model.ConfigTypeXtream, RemoteURL: portal,
		Headers: map[string]string{
			"Referer": portal + "/guide", "Authorization": "Bearer test",
			"Cookie": "session=fixture", "X-Provider-Key": "fixture", "Accept-Language": "en",
		},
	}
	a := &app{configs: []*model.Config{cfg}}
	a.player.configID = cfg.ID
	a.player.channel = model.Channel{model.KeyURL: portal + "/live.m3u8", model.KeyXtreamServer: portal}
	opts := a.buildScreenshotFallbackOptions()
	if opts.Referer != portal+"/guide" || opts.Headers["Authorization"] == "" || opts.Headers["Cookie"] == "" {
		t.Fatalf("same-origin credentials were lost: %+v", opts)
	}
	a.player.activeProbeURL = "https://stream.example/frame.m3u8"
	opts = a.buildScreenshotFallbackOptions()
	if opts.URL != a.player.activeProbeURL || opts.Referer != "" || len(opts.Headers) != 1 || opts.Headers["Accept-Language"] != "en" {
		t.Fatalf("cross-origin fallback options: %+v", opts)
	}
}

func TestPlayerScreenshotFallbackUsesTrustedStandaloneFileURL(t *testing.T) {
	raw := (&url.URL{Scheme: "file", Path: "/tmp/a b%20.mp4"}).String()
	path, ok := fileURLToLocalPath(raw)
	if !ok {
		t.Fatalf("invalid file URL fixture %q", raw)
	}
	// An unrelated configured source disables the legacy empty-library
	// exception for standalone local playback.
	a := &app{configs: []*model.Config{{ID: "unrelated"}}}
	a.player.channel = model.Channel{model.KeyName: "Local file", model.KeyURL: raw}
	a.player.isLocalFile = true
	a.player.localPath = path
	a.player.trustedLocalFile = true
	opts := a.buildScreenshotFallbackOptions()
	if !opts.AllowLocalFile || opts.URL != path {
		t.Fatalf("trusted local fallback options: %+v", opts)
	}
	a.player.localPath = path + ".other"
	if a.buildScreenshotFallbackOptions().AllowLocalFile {
		t.Fatal("a different path inherited the trusted route's provenance")
	}
	a.player.localPath = path
	a.player.trustedLocalFile = false
	if a.buildScreenshotFallbackOptions().AllowLocalFile {
		t.Fatal("an untrusted standalone route was authorized")
	}
}

func TestPlayerScreenshotFallbackUsesActiveVideoRelay(t *testing.T) {
	for _, mode := range []string{"ffmpeg-hls", "native-proxy"} {
		t.Run(mode, func(t *testing.T) {
			const upstream = "https://portal.example/live.m3u8"
			const loopback = "http://127.0.0.1:18080/video/index.m3u8"
			a := &app{}
			a.player.channel = model.Channel{
				model.KeyURL: upstream, model.KeyHTTPReferrer: "https://portal.example/guide",
			}
			a.player.loadReqID = 9
			if mode == "native-proxy" {
				a.player.nativeActive = true
				a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
			} else {
				vp, err := ui.NewVideoPlayer(&zeroDurationVODDecoder{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(vp.Close)
				a.player.video = vp
				a.player.videoReqID = a.player.loadReqID
			}
			a.player.relaySess = &player.Session{LocalURL: loopback, RelayMode: mode}
			a.player.fusionAudioRelaySess = &player.Session{
				LocalURL: "http://127.0.0.1:18080/audio/index.m3u8", RelayMode: "ffmpeg-hls", AudioOnly: true,
			}
			opts := a.buildScreenshotFallbackOptions()
			if opts.URL != loopback || !opts.DisableSystemProxy || opts.ProxyURL != "" ||
				opts.UserAgent != "" || opts.Referer != "" || len(opts.Headers) != 0 {
				t.Fatalf("fallback should use the attached video relay's session: %+v", opts)
			}
			a.player.loadReqID++
			a.player.nativeActive = false
			if opts := a.buildScreenshotFallbackOptions(); opts.URL != upstream || opts.Referer == "" {
				t.Fatalf("detached relay reused: %+v", opts)
			}
		})
	}
}

func TestPlayerScreenshotStaleRequestCannotPublishOrClearReplacement(t *testing.T) {
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprintf("reopen=%t", reopen), func(t *testing.T) {
			dir := t.TempDir()
			pixels := makeScreenshotTestPNG(t)
			originalResolver := resolveScreenshotDirFn
			resolveScreenshotDirFn = func() (string, error) { return dir, nil }
			t.Cleanup(func() { resolveScreenshotDirFn = originalResolver })

			a := newTestAppWithStore(t)
			queue := make(chan func(), 4)
			a.dispatchFn = func(fn func()) { queue <- fn }
			drain := func() {
				t.Helper()
				select {
				case fn := <-queue:
					fn()
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for completion")
				}
			}
			start := func(name string) (<-chan context.Context, func()) {
				started := make(chan context.Context, 1)
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				t.Cleanup(unblock)
				a.player.channel = model.Channel{model.KeyName: name, model.KeyURL: "https://stream.example/live"}
				a.player.sessionActive = true
				a.player.nativeActive = true
				a.player.nativeSurf = &screenshotCapableFakeSurface{
					fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer),
					captureFn: func(ctx context.Context, path string) error {
						started <- ctx
						<-release
						return os.WriteFile(path, pixels, 0o600)
					},
				}
				a.capturePlayerScreenshotAsync()
				return started, unblock
			}
			oldStart, finishOld := start("previous")
			var oldCtx context.Context
			select {
			case oldCtx = <-oldStart:
			case <-time.After(3 * time.Second):
				t.Fatal("old capture did not start")
			}
			oldID := a.playerExtra().screenshotRequestID
			if reopen {
				a.closePlayerSession()
			} else {
				a.stopPlayerPlaybackHandles(true)
			}
			if !errors.Is(oldCtx.Err(), context.Canceled) {
				t.Fatalf("replacement left the old capture running: %v", oldCtx.Err())
			}
			_, finishNew := start("replacement")
			newID := a.playerExtra().screenshotRequestID
			if a.waitShutdownTasks(30 * time.Millisecond) {
				t.Error("shutdown did not wait for the blocked screenshot workers")
			}
			finishOld()
			drain()
			ex := a.playerExtra()
			if newID <= oldID || !ex.screenshotBusy || ex.screenshotRequestID != newID || ex.screenshotCancel == nil || len(a.pendingToasts) != 0 {
				t.Fatalf("stale result mutated current capture: old=%d new=%d current=%d busy=%v toasts=%v",
					oldID, newID, ex.screenshotRequestID, ex.screenshotBusy, a.pendingToasts)
			}

			finishNew()
			drain()
			if !a.waitShutdownTasks(3 * time.Second) {
				t.Fatal("completed screenshot workers remained registered")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "replacement_") {
				t.Fatalf("expected only the new frame, got %v, %v", entries, err)
			}
		})
	}
}

func TestPlayerScreenshotRejectsInvalidFallbackWithoutDeletingExistingFile(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 21, 55, 7, 0, time.UTC)
	original := filepath.Join(dir, "TV_20261203_215507.png")
	if err := os.WriteFile(original, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	pixels := makeScreenshotTestPNG(t)
	got, err := capturePlayerScreenshot(t.Context(), dir, "TV", now, nil, func(_ context.Context, path string) error {
		if filepath.Dir(path) == dir {
			t.Error("backend received a public screenshot path")
		}
		return os.WriteFile(path, pixels[:len(pixels)-3], 0o600)
	})
	if got != "" || !errors.Is(err, player.ErrScreenshotInvalidPNG) {
		t.Fatalf("invalid image published: %q, %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(original) {
		t.Fatalf("invalid capture touched public files: %v, %v", entries, err)
	}
}

func TestScreenshotShowItemsCommandEncodesFileURI(t *testing.T) {
	cmd := screenshotShowItemsCommand(t.Context(), "/TV shots/频, #1%?.png")
	want := []string{
		"dbus-send", "--session", "--dest=org.freedesktop.FileManager1", "--type=method_call",
		"--print-reply", "/org/freedesktop/FileManager1", "org.freedesktop.FileManager1.ShowItems",
		"array:string:file:///TV%20shots/%E9%A2%91%2C%20%231%25%3F.png", "string:",
	}
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("ShowItems command = %q, want %q", cmd.Args, want)
	}
}

func TestScreenshotRevealLinuxSelectionAndFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX launcher stubs")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	oldGOOS := screenshotGOOS
	screenshotGOOS = "linux"
	t.Cleanup(func() { screenshotGOOS = oldGOOS })
	frame := filepath.Join(dir, "TV.png")
	if err := os.WriteFile(frame, makeScreenshotTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	dbus := filepath.Join(dir, "dbus-send")
	if err := os.WriteFile(dbus, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := revealScreenshotInFileManager(frame); err != nil {
		t.Fatalf("ShowItems succeeded but reveal failed: %v", err)
	}
	if err := os.WriteFile(dbus, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "xdg-open"), []byte("#!/bin/sh\nexit 23\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := revealScreenshotInFileManager(frame); err != nil {
		t.Fatalf("reveal should return once the fallback starts: %v", err)
	}
}

func TestScreenshotRevealLauncherStartFailureSurfacesToast(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	oldGOOS := screenshotGOOS
	screenshotGOOS = "linux"
	t.Cleanup(func() { screenshotGOOS = oldGOOS })
	a := &app{}
	a.settings.language = "English"
	queue := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { queue <- fn }
	a.revealScreenshotAsync(dir)
	select {
	case fn := <-queue:
		fn()
	case <-time.After(3 * time.Second):
		t.Fatal("launcher failure did not dispatch a toast")
	}
	if len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != "Failed to open screenshot folder" || a.pendingToasts[0].Type != "error" {
		t.Fatalf("unexpected reveal toast: %+v", a.pendingToasts)
	}
}

func TestScreenshotRevealExplorerQuotesOnlySelectionPath(t *testing.T) {
	const path = `C:\Users\Jane Doe\Pictures\TV 1.png`
	_, args, err := screenshotRevealCommand("windows", path, false)
	if err != nil || len(args) != 1 {
		t.Fatalf("Explorer args = %v, %v", args, err)
	}
	if got := screenshotExplorerSelectionArg(args[0]); got != `/select,"C:\Users\Jane Doe\Pictures\TV 1.png"` {
		t.Fatalf("Windows selection argument = %q", got)
	}
	if _, _, err := screenshotRevealCommand("windows", path+`"`, false); err == nil {
		t.Fatal("quote accepted in Explorer path")
	}
	if runtime.GOOS == "windows" {
		cmd := exec.Command("explorer.exe", args...)
		configureScreenshotRevealProcess(cmd)
		if cmd.SysProcAttr == nil {
			t.Fatal("Explorer selection would be quoted using standard argv rules")
		}
	}
}

func TestScreenshotI18nFailureDetailsAndArabicFilename(t *testing.T) {
	for _, lang := range i18n.SupportedLanguages() {
		tr := i18n.Translator(lang.SettingValue)
		cases := []struct {
			err error
			key string
		}{
			{fmt.Errorf("wrapped: %w", context.DeadlineExceeded), "截图超时"},
			{fmt.Errorf("wrapped: %w", os.ErrPermission), "没有权限访问截图文件或目录"},
			{os.ErrNotExist, "找不到截图文件或目录"},
			{player.ErrScreenshotDirectory, "无法创建截图保存目录"},
			{player.ErrScreenshotNoFrame, "当前暂无可截图的画面"},
			{player.ErrScreenshotFFmpegUnavailable, "未找到 FFmpeg，无法回退截图"},
			{player.ErrScreenshotLocalFileBlocked, "远程直播源不允许访问本地文件路径"},
			{player.ErrScreenshotInvalidPNG, "截图文件不是有效的 PNG 图片"},
			{errors.New("无法写文件 https://fixture.example/private"), "截图操作未能完成"},
		}
		for _, tc := range cases {
			got := formatScreenshotErrorReason(tc.err, tr)
			if got != tr(tc.key) || got == "" || (lang.Code != i18n.LangZhHans && got == tc.key) {
				t.Errorf("%s: %v yielded %q for key %q", lang.Code, tc.err, got, tc.key)
			}
		}
	}
	const filename = "قناة_20261203_215507.png"
	path := filepath.Join(t.TempDir(), filename)
	if got := screenshotDisplayFilename(path, i18n.LangAr); got != "\u2066\u2068"+filename+"\u2069\u2069" {
		t.Fatalf("Arabic screenshot filename = %q", got)
	}
	if got := screenshotDisplayFilename(path, i18n.LangEn); got != filename {
		t.Fatalf("English screenshot filename = %q", got)
	}
}

func TestPlayerScreenshotFallbackPreservesBrowserHandoffCookies(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("playback")
		if err != nil || cookie.Value != "fixture" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write([]byte("fixture-video"))
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	a := &app{}
	ch := model.Channel{model.KeyName: "Browser", model.KeyURL: upstream.URL + "/video.ts"}
	a.player.channel = ch
	a.player.loadReqID = 4
	a.player.nativeActive = true
	a.player.nativeSurf = newFakeNativePlayerSurface(backendKindAppleplayer)
	a.setBrowserHandoffCookies(ch, newBrowserPlaybackCookieJar([]mygo.Cookie{
		{Name: "playback", Value: "fixture", Domain: "127.0.0.1", Path: "/"},
	}))
	relay := player.NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartNativeProxySession(ctx, player.SessionRequest{
		URL: ch.URL(), DisableSystemProxy: true,
		HTTPClient: a.browserHandoffCookieTransportForClient(upstream.Client(), ch),
	})
	if err != nil {
		t.Fatal(err)
	}
	a.player.relaySess = sess

	opts := a.buildScreenshotFallbackOptions()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opts.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := upstream.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || opts.URL != sess.LocalURL || len(opts.Headers) != 0 {
		t.Fatalf("fallback lost the native proxy's cookie scope: status=%d, options=%+v", resp.StatusCode, opts)
	}
}

func TestResolveDefaultScreenshotDirFallsBackWhenExistingPicturesUnwritable(t *testing.T) {
	origGOOS := screenshotGOOS
	origHome := screenshotUserHomeDir
	origCfg := screenshotUserConfigDir
	origMkdirTemp := screenshotMkdirTempFn
	t.Cleanup(func() {
		screenshotGOOS = origGOOS
		screenshotUserHomeDir = origHome
		screenshotUserConfigDir = origCfg
		screenshotMkdirTempFn = origMkdirTemp
	})

	t.Run("hooked_staging_permission_error_and_partial_cleanup", func(t *testing.T) {
		homeDir := t.TempDir()
		cfgDir := t.TempDir()
		primaryDir := filepath.Join(homeDir, "Pictures", screenshotDefaultFolderName)
		if err := os.MkdirAll(primaryDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fallbackDir := filepath.Join(cfgDir, "kankan", "screenshots")

		screenshotGOOS = "darwin"
		screenshotUserHomeDir = func() (string, error) { return homeDir, nil }
		screenshotUserConfigDir = func() (string, error) { return cfgDir, nil }

		partialStage := filepath.Join(t.TempDir(), "partial-stage")
		if err := os.MkdirAll(partialStage, 0o700); err != nil {
			t.Fatal(err)
		}
		var triedDirs []string
		screenshotMkdirTempFn = func(dir, pattern string) (string, error) {
			triedDirs = append(triedDirs, dir)
			if dir == primaryDir {
				return partialStage, fmt.Errorf("staging blocked: %w", os.ErrPermission)
			}
			return os.MkdirTemp(dir, pattern)
		}

		got, err := resolveDefaultScreenshotDir()
		if err != nil {
			t.Fatalf("resolveDefaultScreenshotDir() error = %v, want fallback %q", err, fallbackDir)
		}
		if got != fallbackDir {
			t.Fatalf("resolveDefaultScreenshotDir() = %q, want %q", got, fallbackDir)
		}
		if !slices.Equal(triedDirs, []string{primaryDir, fallbackDir}) {
			t.Fatalf("staging probe order = %v, want [%s %s]", triedDirs, primaryDir, fallbackDir)
		}
		if _, statErr := os.Stat(partialStage); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("partial staging dir was not cleaned up: statErr=%v", statErr)
		}
		if entries, err := os.ReadDir(fallbackDir); err != nil || len(entries) != 0 {
			t.Fatalf("fallback dir leaked probe staging dir: entries=%v err=%v", entries, err)
		}

		// When every candidate rejects staging creation, return ErrScreenshotDirectory + os.ErrPermission.
		screenshotMkdirTempFn = func(dir, pattern string) (string, error) {
			return "", os.ErrPermission
		}
		if dir, err := resolveDefaultScreenshotDir(); dir != "" || !errors.Is(err, player.ErrScreenshotDirectory) || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("all-unwritable result = (%q, %v), want ErrScreenshotDirectory+ErrPermission", dir, err)
		}
	})

	t.Run("real_readonly_existing_directory_non_root", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("POSIX non-root chmod 0555 enforcement check")
		}
		homeDir := t.TempDir()
		cfgDir := t.TempDir()
		primaryDir := filepath.Join(homeDir, "Pictures", screenshotDefaultFolderName)
		if err := os.MkdirAll(primaryDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(primaryDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(primaryDir, 0o755) })

		t.Setenv("USERPROFILE", homeDir)
		t.Setenv("HOME", homeDir)
		screenshotGOOS = runtime.GOOS
		screenshotUserHomeDir = func() (string, error) { return homeDir, nil }
		screenshotUserConfigDir = func() (string, error) { return cfgDir, nil }
		screenshotMkdirTempFn = os.MkdirTemp

		// Confirm os.MkdirAll alone succeeds on the existing read-only directory.
		if err := os.MkdirAll(primaryDir, 0o755); err != nil {
			t.Fatalf("fixture assumption failed: os.MkdirAll(readonly) = %v", err)
		}
		wantFallback := filepath.Join(cfgDir, "kankan", "screenshots")
		got, err := resolveDefaultScreenshotDir()
		if err != nil {
			t.Fatalf("resolveDefaultScreenshotDir() on read-only Pictures dir failed: %v", err)
		}
		if got != wantFallback {
			t.Fatalf("resolveDefaultScreenshotDir() = %q, want %q", got, wantFallback)
		}
	})
}

func TestCapturePlayerScreenshotAsyncFallsBackToConfigDirWhenPicturesUnwritable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		useNative bool
	}{
		{name: "native", useNative: true},
		{name: "ffmpeg_fallback", useNative: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origGOOS := screenshotGOOS
			origHome := screenshotUserHomeDir
			origCfg := screenshotUserConfigDir
			origMkdirTemp := screenshotMkdirTempFn
			origPublish := publishScreenshotPNGInRootFn
			origResolveDir := resolveScreenshotDirFn
			origFFmpeg := captureScreenshotFFmpegFn
			origReveal := revealScreenshotPathFn
			origNow := screenshotNowFn
			t.Cleanup(func() {
				screenshotGOOS = origGOOS
				screenshotUserHomeDir = origHome
				screenshotUserConfigDir = origCfg
				screenshotMkdirTempFn = origMkdirTemp
				publishScreenshotPNGInRootFn = origPublish
				resolveScreenshotDirFn = origResolveDir
				captureScreenshotFFmpegFn = origFFmpeg
				revealScreenshotPathFn = origReveal
				screenshotNowFn = origNow
			})

			homeDir := t.TempDir()
			cfgDir := t.TempDir()
			primaryDir := filepath.Join(homeDir, "Pictures", screenshotDefaultFolderName)
			if err := os.MkdirAll(primaryDir, 0o755); err != nil {
				t.Fatal(err)
			}
			fallbackDir := filepath.Join(cfgDir, "kankan", "screenshots")
			if runtime.GOOS != "windows" && os.Geteuid() != 0 {
				if err := os.Chmod(primaryDir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(primaryDir, 0o755) })
			} else {
				publishScreenshotPNGInRootFn = func(ctx context.Context, srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string, sameRootRelSrc string) error {
					if dstRoot.Name() == primaryDir {
						return os.ErrPermission
					}
					return player.PublishScreenshotPNGInRoot(ctx, srcRoot, srcName, dstRoot, dstName, sameRootRelSrc)
				}
			}

			screenshotGOOS = "darwin"
			screenshotUserHomeDir = func() (string, error) { return homeDir, nil }
			screenshotUserConfigDir = func() (string, error) { return cfgDir, nil }
			resolveScreenshotDirFn = nil // Exercise the real production staging path.
			screenshotMkdirTempFn = os.MkdirTemp
			screenshotNowFn = func() time.Time { return time.Date(2026, 12, 4, 13, 45, 0, 0, time.UTC) }

			validPNG := makeScreenshotTestPNG(t)
			a := newTestAppWithStore(t)
			queue := make(chan func(), 8)
			a.dispatchFn = func(fn func()) { queue <- fn }

			a.player.channel = model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "https://example.com/live.m3u8"}
			a.player.sessionActive = true
			a.player.playing = true
			a.player.loadReqID = 1

			if tc.useNative {
				a.player.nativeActive = true
				a.player.nativeSurf = &screenshotCapableFakeSurface{
					fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer),
					captureFn: func(_ context.Context, outputPath string) error {
						return os.WriteFile(outputPath, validPNG, 0o600)
					},
				}
				captureScreenshotFFmpegFn = func(context.Context, player.ScreenshotFallbackOptions, string) error {
					t.Error("FFmpeg fallback should not run when native capture succeeds")
					return errors.New("unexpected fallback")
				}
			} else {
				a.player.nativeActive = true
				a.player.nativeSurf = &screenshotCapableFakeSurface{
					fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer),
					captureFn: func(context.Context, string) error {
						return errors.New("native buffer unavailable")
					},
				}
				captureScreenshotFFmpegFn = func(_ context.Context, _ player.ScreenshotFallbackOptions, outputPath string) error {
					return os.WriteFile(outputPath, validPNG, 0o600)
				}
			}

			revealed := make(chan string, 1)
			revealScreenshotPathFn = func(path string) error {
				revealed <- path
				return nil
			}

			a.capturePlayerScreenshotAsync()
			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			for a.playerExtra().screenshotBusy {
				select {
				case fn := <-queue:
					fn()
				case <-timer.C:
					t.Fatal("timed out waiting for screenshot completion")
				}
			}

			if len(a.pendingToasts) == 0 {
				t.Fatal("expected success toast after fallback save")
			}
			toast := a.pendingToasts[len(a.pendingToasts)-1]
			if toast.Type != "success" || toast.Title != "截图已保存" || toast.OnAction == nil {
				t.Fatalf("unexpected toast: %#v", toast)
			}

			toast.OnAction()
			var savedPath string
			select {
			case savedPath = <-revealed:
			case <-time.After(2 * time.Second):
				t.Fatal("reveal action did not report saved path")
			}

			if filepath.Dir(savedPath) != fallbackDir {
				t.Fatalf("saved screenshot in %q, want fallback dir %q", filepath.Dir(savedPath), fallbackDir)
			}
			if err := player.ValidateScreenshotPNGFile(savedPath); err != nil {
				t.Fatalf("saved fallback PNG failed validation: %v", err)
			}
			if entries, err := os.ReadDir(fallbackDir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(savedPath) {
				t.Fatalf("unexpected fallback dir contents (leaked stage?): entries=%v err=%v", entries, err)
			}
			if entries, err := os.ReadDir(primaryDir); err != nil || len(entries) != 0 {
				t.Fatalf("unwritable primary dir was modified: entries=%v err=%v", entries, err)
			}
		})
	}
}

func TestCapturePlayerScreenshotAsyncFallsBackToConfigDirWhenPublishFailsAfterStage(t *testing.T) {
	runAsyncCapture := func(
		t *testing.T,
		useNative bool,
		homeDir, cfgDir string,
		onWrite func(outputPath string) error,
	) (savedPath string, captureCalls int32) {
		t.Helper()
		origGOOS := screenshotGOOS
		origHome := screenshotUserHomeDir
		origCfg := screenshotUserConfigDir
		origMkdirTemp := screenshotMkdirTempFn
		origResolveDir := resolveScreenshotDirFn
		origFFmpeg := captureScreenshotFFmpegFn
		origReveal := revealScreenshotPathFn
		origNow := screenshotNowFn
		t.Cleanup(func() {
			screenshotGOOS = origGOOS
			screenshotUserHomeDir = origHome
			screenshotUserConfigDir = origCfg
			screenshotMkdirTempFn = origMkdirTemp
			resolveScreenshotDirFn = origResolveDir
			captureScreenshotFFmpegFn = origFFmpeg
			revealScreenshotPathFn = origReveal
			screenshotNowFn = origNow
		})

		t.Setenv("USERPROFILE", homeDir)
		t.Setenv("HOME", homeDir)
		screenshotGOOS = runtime.GOOS
		screenshotUserHomeDir = func() (string, error) { return homeDir, nil }
		screenshotUserConfigDir = func() (string, error) { return cfgDir, nil }
		screenshotMkdirTempFn = os.MkdirTemp
		resolveScreenshotDirFn = nil
		screenshotNowFn = func() time.Time { return time.Date(2026, 12, 4, 14, 15, 0, 0, time.UTC) }

		validPNG := makeScreenshotTestPNG(t)
		a := newTestAppWithStore(t)
		queue := make(chan func(), 8)
		a.dispatchFn = func(fn func()) { queue <- fn }

		a.player.channel = model.Channel{model.KeyName: "CCTV-5", model.KeyURL: "https://example.com/live.m3u8"}
		a.player.sessionActive = true
		a.player.playing = true
		a.player.loadReqID = 1

		var calls atomic.Int32
		writeAndHook := func(outputPath string) error {
			calls.Add(1)
			if err := os.WriteFile(outputPath, validPNG, 0o600); err != nil {
				return err
			}
			if onWrite != nil {
				return onWrite(outputPath)
			}
			return nil
		}

		if useNative {
			a.player.nativeActive = true
			a.player.nativeSurf = &screenshotCapableFakeSurface{
				fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer),
				captureFn: func(_ context.Context, outputPath string) error {
					return writeAndHook(outputPath)
				},
			}
			captureScreenshotFFmpegFn = func(context.Context, player.ScreenshotFallbackOptions, string) error {
				t.Error("FFmpeg fallback must not run after native capture already staged a valid PNG")
				return errors.New("unexpected fallback")
			}
		} else {
			a.player.nativeActive = true
			a.player.nativeSurf = &screenshotCapableFakeSurface{
				fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer),
				captureFn: func(context.Context, string) error {
					return errors.New("native pixel buffer unavailable")
				},
			}
			captureScreenshotFFmpegFn = func(_ context.Context, _ player.ScreenshotFallbackOptions, outputPath string) error {
				return writeAndHook(outputPath)
			}
		}

		revealed := make(chan string, 1)
		revealScreenshotPathFn = func(path string) error {
			revealed <- path
			return nil
		}

		a.capturePlayerScreenshotAsync()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for a.playerExtra().screenshotBusy {
			select {
			case fn := <-queue:
				fn()
			case <-timer.C:
				t.Fatal("timed out waiting for screenshot completion")
			}
		}

		if len(a.pendingToasts) == 0 {
			t.Fatal("expected success toast after fallback publication")
		}
		toast := a.pendingToasts[len(a.pendingToasts)-1]
		if toast.Type != "success" || toast.Title != "截图已保存" || toast.OnAction == nil {
			t.Fatalf("unexpected toast: %#v", toast)
		}
		toast.OnAction()
		select {
		case savedPath = <-revealed:
		case <-time.After(2 * time.Second):
			t.Fatal("reveal action did not report saved path")
		}
		return savedPath, calls.Load()
	}

	for _, tc := range []struct {
		name      string
		useNative bool
	}{
		{name: "native", useNative: true},
		{name: "ffmpeg_fallback", useNative: false},
	} {
		t.Run("hooked_publish_permission_error/"+tc.name, func(t *testing.T) {
			origPublish := publishScreenshotPNGInRootFn
			t.Cleanup(func() { publishScreenshotPNGInRootFn = origPublish })

			homeDir := t.TempDir()
			cfgDir := t.TempDir()
			primaryDir := filepath.Join(homeDir, "Pictures", screenshotDefaultFolderName)
			fallbackDir := filepath.Join(cfgDir, "kankan", "screenshots")

			var primaryAttempts, fallbackAttempts atomic.Int32
			publishScreenshotPNGInRootFn = func(ctx context.Context, srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string, sameRootRelSrc string) error {
				if dstRoot.Name() == primaryDir {
					primaryAttempts.Add(1)
					return fmt.Errorf("primary publish denied: %w", os.ErrPermission)
				}
				fallbackAttempts.Add(1)
				return player.PublishScreenshotPNGInRoot(ctx, srcRoot, srcName, dstRoot, dstName, sameRootRelSrc)
			}

			savedPath, calls := runAsyncCapture(t, tc.useNative, homeDir, cfgDir, nil)
			if calls != 1 {
				t.Fatalf("expected exactly 1 capture call, got %d", calls)
			}
			if primaryAttempts.Load() != 1 || fallbackAttempts.Load() != 1 {
				t.Fatalf("publish attempts = primary:%d fallback:%d, want 1 and 1", primaryAttempts.Load(), fallbackAttempts.Load())
			}
			if filepath.Dir(savedPath) != fallbackDir {
				t.Fatalf("saved screenshot in %q, want fallback dir %q", filepath.Dir(savedPath), fallbackDir)
			}
			if err := player.ValidateScreenshotPNGFile(savedPath); err != nil {
				t.Fatalf("saved fallback PNG failed validation: %v", err)
			}
			if entries, err := os.ReadDir(fallbackDir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(savedPath) {
				t.Fatalf("unexpected fallback dir contents: entries=%v err=%v", entries, err)
			}
			if entries, err := os.ReadDir(primaryDir); err != nil || len(entries) != 0 {
				t.Fatalf("primary dir leaked stage or files after fallback publish: entries=%v err=%v", entries, err)
			}
		})

		t.Run("real_parent_becomes_readonly_during_capture/"+tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("POSIX non-root chmod 0555 enforcement check")
			}
			homeDir := t.TempDir()
			cfgDir := t.TempDir()
			primaryDir := filepath.Join(homeDir, "Pictures", screenshotDefaultFolderName)
			if err := os.MkdirAll(primaryDir, 0o755); err != nil {
				t.Fatal(err)
			}
			fallbackDir := filepath.Join(cfgDir, "kankan", "screenshots")
			t.Cleanup(func() { _ = os.Chmod(primaryDir, 0o755) })

			savedPath, calls := runAsyncCapture(t, tc.useNative, homeDir, cfgDir, func(outputPath string) error {
				// Stage lives in a private temp dir, never inside primaryDir; turn
				// primaryDir read-only during capture before publication runs.
				return os.Chmod(primaryDir, 0o555)
			})
			if calls != 1 {
				t.Fatalf("expected exactly 1 capture call, got %d", calls)
			}
			if filepath.Dir(savedPath) != fallbackDir {
				t.Fatalf("saved screenshot in %q, want fallback dir %q", filepath.Dir(savedPath), fallbackDir)
			}
			if err := player.ValidateScreenshotPNGFile(savedPath); err != nil {
				t.Fatalf("saved fallback PNG failed validation: %v", err)
			}
			if entries, err := os.ReadDir(fallbackDir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(savedPath) {
				t.Fatalf("unexpected fallback dir contents: entries=%v err=%v", entries, err)
			}
			// Read-only primaryDir must contain ZERO leftover staging directories or PNGs.
			if entries, err := os.ReadDir(primaryDir); err != nil || len(entries) != 0 {
				t.Fatalf("read-only primaryDir left behind staging dirs or files: entries=%v err=%v", entries, err)
			}
		})

		t.Run("destination_replaced_by_writable_symlink_during_capture/"+tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("requires POSIX symlink support")
			}
			homeDir := t.TempDir()
			cfgDir := t.TempDir()
			picturesDir := filepath.Join(homeDir, "Pictures")
			primaryDir := filepath.Join(picturesDir, screenshotDefaultFolderName)
			movedDir := filepath.Join(homeDir, screenshotDefaultFolderName+".moved")
			writableDecoyDir := t.TempDir()
			if err := os.MkdirAll(primaryDir, 0o755); err != nil {
				t.Fatal(err)
			}
			fallbackDir := filepath.Join(cfgDir, "kankan", "screenshots")

			savedPath, calls := runAsyncCapture(t, tc.useNative, homeDir, cfgDir, func(outputPath string) error {
				// Keep Pictures writable; replace Pictures/CookieTV with a symlink to
				// another writable directory during capture. Publication must reject
				// the symlinked destination and fall back to cfgDir without writing
				// into writableDecoyDir.
				if err := os.Rename(primaryDir, movedDir); err != nil {
					return err
				}
				return os.Symlink(writableDecoyDir, primaryDir)
			})
			if calls != 1 {
				t.Fatalf("expected exactly 1 capture call, got %d", calls)
			}
			if filepath.Dir(savedPath) != fallbackDir {
				t.Fatalf("saved screenshot in %q, want fallback dir %q", filepath.Dir(savedPath), fallbackDir)
			}
			if err := player.ValidateScreenshotPNGFile(savedPath); err != nil {
				t.Fatalf("saved fallback PNG failed validation: %v", err)
			}
			if entries, err := os.ReadDir(writableDecoyDir); err != nil || len(entries) != 0 {
				t.Fatalf("writable symlink target was modified: entries=%v err=%v", entries, err)
			}
			if entries, err := os.ReadDir(movedDir); err != nil || len(entries) != 0 {
				t.Fatalf("moved primary dir had unexpected entries: entries=%v err=%v", entries, err)
			}
		})

		t.Run("destination_renamed_during_capture_with_writable_parent/"+tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("Windows does not allow renaming a directory held open by os.Root")
			}
			homeDir := t.TempDir()
			cfgDir := t.TempDir()
			picturesDir := filepath.Join(homeDir, "Pictures")
			primaryDir := filepath.Join(picturesDir, screenshotDefaultFolderName)
			movedDir := filepath.Join(homeDir, screenshotDefaultFolderName+".moved")
			if err := os.MkdirAll(primaryDir, 0o755); err != nil {
				t.Fatal(err)
			}
			fallbackDir := filepath.Join(cfgDir, "kankan", "screenshots")

			savedPath, calls := runAsyncCapture(t, tc.useNative, homeDir, cfgDir, func(outputPath string) error {
				// Keep Pictures writable; rename Pictures/CookieTV away during capture.
				// Because primaryDir was pinned before capture, publication must NOT
				// silently recreate Pictures/CookieTV via MkdirAll and must fall back
				// cleanly to cfgDir.
				return os.Rename(primaryDir, movedDir)
			})
			if calls != 1 {
				t.Fatalf("expected exactly 1 capture call, got %d", calls)
			}
			if filepath.Dir(savedPath) != fallbackDir {
				t.Fatalf("saved screenshot in %q, want fallback dir %q", filepath.Dir(savedPath), fallbackDir)
			}
			if err := player.ValidateScreenshotPNGFile(savedPath); err != nil {
				t.Fatalf("saved fallback PNG failed validation: %v", err)
			}
			if entries, err := os.ReadDir(movedDir); err != nil || len(entries) != 0 {
				t.Fatalf("moved primary dir had unexpected entries: entries=%v err=%v", entries, err)
			}
			if entries, err := os.ReadDir(picturesDir); err != nil || len(entries) != 0 {
				t.Fatalf("writable pictures dir had recreated CookieTV directory: entries=%v err=%v", entries, err)
			}
		})

		t.Run("parent_retargeted_during_publish_rejects_stale_reveal_path/"+tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("requires POSIX symlink support")
			}
			origPublish := publishScreenshotPNGInRootFn
			t.Cleanup(func() { publishScreenshotPNGInRootFn = origPublish })

			homeDir := t.TempDir()
			cfgDir := t.TempDir()
			primaryDir := filepath.Join(homeDir, "Pictures", screenshotDefaultFolderName)
			movedDir := filepath.Join(homeDir, "Pictures", screenshotDefaultFolderName+".moved")
			decoyDir := t.TempDir()
			fallbackDir := filepath.Join(cfgDir, "kankan", "screenshots")
			if err := os.MkdirAll(primaryDir, 0o755); err != nil {
				t.Fatal(err)
			}

			publishScreenshotPNGInRootFn = func(ctx context.Context, srcRoot *os.Root, srcName string, dstRoot *os.Root, dstName string, sameRootRelSrc string) error {
				if err := player.PublishScreenshotPNGInRoot(ctx, srcRoot, srcName, dstRoot, dstName, sameRootRelSrc); err != nil {
					return err
				}
				if dstRoot.Name() == primaryDir {
					// Simulate primaryDir moving and its path being retargeted to decoyDir
					// during the copy/link step. Post-publish verification must reject the
					// stale reveal path, remove the orphaned file from movedDir via dstRoot,
					// and fall back cleanly to cfgDir.
					if err := os.Rename(primaryDir, movedDir); err != nil {
						return err
					}
					if err := os.Symlink(decoyDir, primaryDir); err != nil {
						return err
					}
				}
				return nil
			}

			savedPath, calls := runAsyncCapture(t, tc.useNative, homeDir, cfgDir, nil)
			if calls != 1 {
				t.Fatalf("expected exactly 1 capture call, got %d", calls)
			}
			if filepath.Dir(savedPath) != fallbackDir {
				t.Fatalf("saved screenshot in %q, want fallback dir %q", filepath.Dir(savedPath), fallbackDir)
			}
			if err := player.ValidateScreenshotPNGFile(savedPath); err != nil {
				t.Fatalf("saved fallback PNG failed validation: %v", err)
			}
			if entries, err := os.ReadDir(decoyDir); err != nil || len(entries) != 0 {
				t.Fatalf("retargeted symlink decoy dir was modified: entries=%v err=%v", entries, err)
			}
			if entries, err := os.ReadDir(movedDir); err != nil || len(entries) != 0 {
				t.Fatalf("orphaned published PNG or stage left in movedDir: entries=%v err=%v", entries, err)
			}
		})
	}
}
