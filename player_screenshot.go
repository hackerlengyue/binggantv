package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/player"
)

const (
	screenshotDefaultFolderName = "CookieTV"
	screenshotFallbackName      = "CookieTV"
	screenshotMaxNameRunes      = 64
	screenshotTimestampLayout   = "20060102_150405"
	screenshotMaxCollision      = 999
	screenshotMaxStemBytes      = 255 - len("_"+screenshotTimestampLayout+"_999.png")
	screenshotToastTimeout      = 6 * time.Second
)

var (
	// Testable OS/environment hooks for deterministic screenshot unit tests.
	screenshotGOOS            = runtime.GOOS
	screenshotUserHomeDir     = os.UserHomeDir
	screenshotUserConfigDir   = os.UserConfigDir
	screenshotNowFn           = time.Now
	resolveScreenshotDirFn    = resolveDefaultScreenshotDir
	captureScreenshotFFmpegFn = player.CaptureScreenshotWithFFmpeg
	revealScreenshotPathFn    = revealScreenshotInFileManager
	screenshotFindFFmpegFn    = player.FindFFmpeg

	screenshotRequestSeq             atomic.Uint64
	configureScreenshotRevealProcess = func(*exec.Cmd) {}
	selectScreenshotInExplorer       = func(string) bool { return false }

	screenshotCredentialPairRe = regexp.MustCompile(`(?i)\b(?:token|access_token|password|passwd|pass|pwd|key|apikey|api_key|auth|sig|signature|secret)=[^\s&;]+`)
	screenshotUserInfoRe       = regexp.MustCompile(`[^\s/]+:[^\s/@]+@[^\s/]+`)
)

// resolveDefaultScreenshotDir returns the platform screenshot folder:
//   - macOS / Linux: ~/Pictures/CookieTV
//   - Windows:       %USERPROFILE%\Pictures\CookieTV
//
// If the user's home/Pictures location is unavailable or unwritable, it falls
// back to <UserConfigDir>/kankan/screenshots.
func resolveDefaultScreenshotDir() (string, error) {
	home := ""
	var dirErr error
	if screenshotGOOS == "windows" {
		home = strings.TrimSpace(os.Getenv("USERPROFILE"))
	}
	if home == "" && screenshotUserHomeDir != nil {
		if h, err := screenshotUserHomeDir(); err == nil {
			home = strings.TrimSpace(h)
		}
	}
	if home != "" {
		dir := filepath.Join(home, "Pictures", screenshotDefaultFolderName)
		dirErr = os.MkdirAll(dir, 0o755)
		if dirErr == nil {
			return dir, nil
		}
	}
	if screenshotUserConfigDir != nil {
		if cfgDir, err := screenshotUserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
			fallback := filepath.Join(strings.TrimSpace(cfgDir), "kankan", "screenshots")
			if err := os.MkdirAll(fallback, 0o755); err == nil {
				return fallback, nil
			} else {
				dirErr = errors.Join(dirErr, err)
			}
		}
	}
	return "", errors.Join(player.ErrScreenshotDirectory, dirErr)
}

// sanitizeScreenshotChannelName converts an untrusted channel display name into
// a safe cross-platform filename stem, stripping URLs, credentials, control
// characters, path separators, Windows-illegal characters, and reserved device
// names. Falls back to "CookieTV" when nothing safe remains.
func sanitizeScreenshotChannelName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return screenshotFallbackName
	}

	// Remove any embedded URL tokens and credential-bearing fragments so stream
	// URLs, tokens, or user:pass segments can never leak into filenames.
	fields := strings.Fields(s)
	safeFields := make([]string, 0, len(fields))
	for _, f := range fields {
		if streamURLLikeScheme.MatchString(f) {
			continue
		}
		if screenshotUserInfoRe.MatchString(f) {
			continue
		}
		f = screenshotCredentialPairRe.ReplaceAllString(f, "")
		f = strings.TrimSpace(f)
		if f != "" {
			safeFields = append(safeFields, f)
		}
	}
	s = strings.Join(safeFields, " ")
	if s == "" {
		return screenshotFallbackName
	}

	var b strings.Builder
	b.Grow(len(s))
	lastUnderscore := false
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if unicode.IsSpace(r) {
			if b.Len() > 0 && !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
			continue
		}
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', ',':
			if b.Len() > 0 && !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
			continue
		case '_':
			if b.Len() > 0 && !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
			continue
		}
		b.WriteRune(r)
		lastUnderscore = false
	}

	out := strings.Trim(b.String(), " ._-\t")
	if out == "" {
		return screenshotFallbackName
	}
	runes := 0
	for offset, r := range out {
		if offset+utf8.RuneLen(r) > screenshotMaxStemBytes || runes == screenshotMaxNameRunes {
			out = strings.TrimRight(out[:offset], " ._-\t")
			break
		}
		runes++
	}
	if out == "" || out == "." || out == ".." || isReservedWindowsScreenshotName(out) {
		return screenshotFallbackName
	}
	return out
}

func isReservedWindowsScreenshotName(name string) bool {
	base := name
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

// publishPlayerScreenshot takes the first available filename in the capture's
// timestamp series. Publication checks for collisions without overwriting files.
func publishPlayerScreenshot(ctx context.Context, stagedPath, dir, channelName string, now time.Time) (string, error) {
	stem := fmt.Sprintf("%s_%s", sanitizeScreenshotChannelName(channelName), now.Format(screenshotTimestampLayout))
	for i := 0; i <= screenshotMaxCollision; i++ {
		path := filepath.Join(dir, screenshotFilename(stem, i))
		err := player.PublishScreenshotPNG(ctx, stagedPath, path)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", os.ErrExist
}

func screenshotFilename(stem string, collision int) string {
	if collision == 0 {
		return stem + ".png"
	}
	return fmt.Sprintf("%s_%d.png", stem, collision)
}

func isScreenshotWindowsUNCOrDevicePath(raw string) bool {
	return strings.HasPrefix(raw, `\\`) || strings.HasPrefix(raw, `//`) ||
		strings.HasPrefix(raw, `\\?\`) || strings.HasPrefix(raw, `\\.\`)
}

func screenshotRevealCommand(goos, absPath string, isDir bool) (string, []string, error) {
	switch goos {
	case "darwin":
		if isDir {
			return "open", []string{absPath}, nil
		}
		return "open", []string{"-R", absPath}, nil
	case "windows":
		if strings.ContainsRune(absPath, '"') || strings.ContainsFunc(absPath, unicode.IsControl) {
			return "", nil, errors.New("invalid Explorer path")
		}
		explorer := "explorer.exe"
		if root := strings.TrimSpace(os.Getenv("SystemRoot")); root != "" {
			candidate := filepath.Join(root, "explorer.exe")
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				explorer = candidate
			}
		}
		if isDir {
			return explorer, []string{absPath}, nil
		}
		// Explorer splits /select arguments at commas even inside quotes.
		if strings.ContainsRune(absPath, ',') {
			return explorer, []string{filepath.Dir(absPath)}, nil
		}
		return explorer, []string{"/select," + absPath}, nil
	default:
		dir := absPath
		if !isDir {
			dir = filepath.Dir(absPath)
		}
		return "xdg-open", []string{dir}, nil
	}
}

// Explorer parses /select, itself and expects quotes around the path only.
func screenshotExplorerSelectionArg(selection string) string {
	return `/select,"` + strings.TrimPrefix(selection, "/select,") + `"`
}

func screenshotShowItemsCommand(ctx context.Context, absPath string) *exec.Cmd {
	uri := (&url.URL{Scheme: "file", Path: absPath}).String()
	// dbus-send uses literal commas to delimit array entries.
	uri = strings.ReplaceAll(uri, ",", "%2C")
	return exec.CommandContext(ctx, "dbus-send", "--session", "--dest=org.freedesktop.FileManager1",
		"--type=method_call", "--print-reply", "/org/freedesktop/FileManager1",
		"org.freedesktop.FileManager1.ShowItems", "array:string:"+uri, "string:")
}

// revealScreenshotInFileManager selects a saved file when possible and opens
// its parent directory when the file was moved or selection is unavailable.
func revealScreenshotInFileManager(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return errors.New("截图路径为空")
	}
	if screenshotGOOS == "windows" && isScreenshotWindowsUNCOrDevicePath(trimmed) {
		return errors.New("不支持打开非本地路径")
	}
	absPath, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return err
	}
	if screenshotGOOS == "windows" && isScreenshotWindowsUNCOrDevicePath(absPath) {
		return errors.New("不支持打开非本地路径")
	}

	isDir := false
	info, err := os.Lstat(absPath)
	if err != nil {
		parent := filepath.Dir(absPath)
		pInfo, pErr := os.Lstat(parent)
		if pErr != nil || !pInfo.IsDir() {
			return err
		}
		absPath = parent
		isDir = true
	} else {
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("拒绝打开符号链接路径")
		}
		isDir = info.IsDir()
	}

	if !isDir {
		switch screenshotGOOS {
		case "linux":
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := screenshotShowItemsCommand(ctx, absPath).Run()
			cancel()
			if err == nil {
				return nil
			}
		case "windows":
			if selectScreenshotInExplorer(absPath) {
				return nil
			}
		}
	}
	name, args, err := screenshotRevealCommand(screenshotGOOS, absPath, isDir)
	if err != nil {
		return err
	}
	cmd := exec.Command(name, args...)
	if screenshotGOOS != "windows" && screenshotGOOS != "linux" {
		return cmd.Run()
	}
	if screenshotGOOS == "windows" {
		configureScreenshotRevealProcess(cmd)
	}
	// A file manager may remain in the foreground. Leave its stdio detached
	// and reap it in the background after handing off the request.
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func (a *app) canCapturePlayerScreenshot() bool {
	if a == nil || a.player.channel == nil {
		return false
	}
	if a.activePlayerAttached() {
		return true
	}
	if a.player.loadErr != "" || a.playerExtra().playbackRecoveryDeferred {
		return false
	}
	if a.player.isLocalFile && strings.TrimSpace(a.player.localPath) != "" {
		return true
	}
	return strings.TrimSpace(a.activePlayerURL()) != ""
}

func (a *app) currentScreenshotChannelName() string {
	if a == nil || a.player.channel == nil {
		return screenshotFallbackName
	}
	if ch := a.activeRouteChannel(); ch != nil {
		if name := strings.TrimSpace(ch.Name()); name != "" {
			return name
		}
	}
	if name := strings.TrimSpace(a.player.channel.Name()); name != "" {
		return name
	}
	return screenshotFallbackName
}

func (a *app) cancelPlayerScreenshot() {
	if a == nil {
		return
	}
	ex := a.playerExtra()
	ex.screenshotRequestID = 0
	ex.screenshotBusy = false
	if ex.screenshotCancel != nil {
		ex.screenshotCancel()
		ex.screenshotCancel = nil
	}
}

func (a *app) enqueuePlayerToast(toast ui.Toast) {
	if a == nil {
		return
	}
	toast.Title = scrubNoticeCredentials(toast.Title)
	toast.Description = scrubNoticeCredentials(toast.Description)
	if a.hasDispatcher() && a.currentPlayerWindow() != nil {
		a.appendScopedNotice(scopedNotice{scope: winScopePlayer, toast: toast})
		return
	}
	a.appendPendingToast(toast)
}

func (a *app) buildScreenshotFallbackOptions() player.ScreenshotFallbackOptions {
	playURL := a.activePlayerURL()
	if a.player.lookback != nil && strings.TrimSpace(a.player.lookback.CatchupURL) != "" {
		playURL = a.player.lookback.CatchupURL
	}
	var seekSec float64
	if a.isCurrentMediaFinite(a.effectivePlayerDuration()) {
		seekSec = a.currentPlayerPosition().Seconds()
	}
	sess := a.player.relaySess
	if sess != nil && sess.LocalURL != "" && !sess.AudioOnly && a.activePlayerAttached() {
		switch sess.RelayMode {
		case "native-proxy", "hls-proxy", "ffmpeg-hls":
			// The active video relay carries playback's own headers, proxy
			// policy, and browser session cookies.
			return player.ScreenshotFallbackOptions{
				FFmpegPath:         screenshotFindFFmpegFn(""),
				URL:                sess.LocalURL,
				DisableSystemProxy: true,
				SeekSec:            seekSec,
				Timeout:            player.DefaultScreenshotTimeout,
			}
		}
	}

	target, ua, referer, hdrs, proxyURL := a.currentUpstreamMediaTarget(playURL, false)
	cfg := a.findConfigByID(a.player.configID)
	activeCh := a.activeRouteChannel()
	stalkerCmd, _, _, _, _ := a.stalkerParamsForChannel(cfg, activeCh)
	origin := target
	trustedLocal := a.player.trustedLocalFile && a.player.activeRoute == 0
	if a.player.isLocalFile && target == a.player.localPath {
		// Provenance belongs to the original route URL. The decoder target
		// is already a filesystem path and cannot establish that provenance.
		origin = playURL
		if decoded, ok := fileURLToLocalPath(playURL); !ok || decoded != target {
			trustedLocal = false
			origin = target
		}
		referer = ""
		hdrs = nil
	}
	allowLocal := a.allowsLocalFileOrigin(
		a.player.configID, cfg, activeCh, origin, a.player.lookback != nil,
		stalkerCmd, localFileLaunchBuiltIn, trustedLocal,
	)

	return player.ScreenshotFallbackOptions{
		FFmpegPath:         screenshotFindFFmpegFn(""),
		URL:                target,
		AllowLocalFile:     allowLocal,
		UserAgent:          ua,
		Referer:            referer,
		Headers:            hdrs,
		ProxyURL:           proxyURL,
		DisableSystemProxy: a.disableSystemProxyForChannel(cfg, activeCh),
		RTSPOverTCP:        a.settings.rtspOverTCP,
		SeekSec:            seekSec,
		Timeout:            player.DefaultScreenshotTimeout,
	}
}

func formatScreenshotErrorReason(err error, tr func(string) string) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return tr("截图超时")
	case errors.Is(err, os.ErrPermission):
		return tr("没有权限访问截图文件或目录")
	case errors.Is(err, os.ErrNotExist):
		return tr("找不到截图文件或目录")
	}
	for _, reason := range []error{
		player.ErrScreenshotNoFrame, player.ErrScreenshotDirectory, player.ErrScreenshotFFmpegUnavailable,
		player.ErrScreenshotLocalFileBlocked, player.ErrScreenshotInvalidPNG,
	} {
		if errors.Is(err, reason) {
			return tr(reason.Error())
		}
	}
	return tr("截图操作未能完成")
}

func screenshotDisplayFilename(path string, lang i18n.Lang) string {
	name := filepath.Base(path)
	if lang == i18n.LangAr {
		return i18n.IsolateDisplayPath(name)
	}
	return name
}

func capturePlayerScreenshot(ctx context.Context, dir, channelName string, now time.Time, native player.ScreenshotCapable, fallback func(context.Context, string) error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(dir) == "" {
		return "", player.ErrScreenshotDirectory
	}
	stage, err := os.MkdirTemp(dir, ".kankan-shot-")
	if err != nil {
		return "", fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}
	defer os.RemoveAll(stage)

	if native != nil {
		out := filepath.Join(stage, "native.png")
		err = native.CaptureScreenshot(ctx, out)
		if err == nil {
			err = player.ValidateScreenshotPNGFile(out)
		}
		if err == nil {
			return publishPlayerScreenshot(ctx, out, dir, channelName, now)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}

	out := filepath.Join(stage, "fallback.png")
	if fallbackErr := fallback(ctx, out); fallbackErr != nil {
		if errors.Is(fallbackErr, player.ErrScreenshotNoFrame) && err != nil && !errors.Is(err, errors.ErrUnsupported) {
			return "", err
		}
		return "", fallbackErr
	}
	if err := player.ValidateScreenshotPNGFile(out); err != nil {
		return "", err
	}
	return publishPlayerScreenshot(ctx, out, dir, channelName, now)
}

func (a *app) revealScreenshotAsync(path string) {
	if a == nil || strings.TrimSpace(path) == "" {
		return
	}
	revealFn := revealScreenshotPathFn
	if revealFn == nil {
		revealFn = revealScreenshotInFileManager
	}
	go func() {
		if err := revealFn(path); err != nil {
			a.dispatchTo(winScopePlayer, func() {
				a.enqueuePlayerToast(ui.Toast{
					ID:          "player-screenshot-reveal-err",
					Title:       a.trPlayer("打开截图目录失败"),
					Description: formatScreenshotErrorReason(err, i18n.Translator(a.settings.language)),
					Type:        "error",
				})
			})
		}
	}()
}

// capturePlayerScreenshotAsync captures the active video frame to a PNG file
// off the UI thread, preferring the active native backend (Appleplayer /
// libmpv) and falling back to FFmpeg single-frame snapshot whenever native
// capture is unavailable or fails.
func (a *app) capturePlayerScreenshotAsync() {
	if a == nil {
		return
	}
	ex := a.playerExtra()
	if ex.screenshotBusy {
		return
	}
	if !a.canCapturePlayerScreenshot() {
		a.enqueuePlayerToast(ui.Toast{
			ID:    "player-screenshot-unavailable",
			Title: a.trPlayer("当前暂无可截图的画面"),
			Type:  "warning",
		})
		return
	}

	ex.screenshotBusy = true
	requestID := screenshotRequestSeq.Add(1)
	ex.screenshotRequestID = requestID
	loadID := a.player.loadReqID
	ctx, cancel := context.WithTimeout(a.baseContext(), player.DefaultScreenshotTimeout)
	ex.screenshotCancel = cancel

	chName := a.currentScreenshotChannelName()
	var capSurf player.ScreenshotCapable
	if surf := a.activeNativeSurface(); surf != nil {
		if sc, ok := surf.(player.ScreenshotCapable); ok {
			capSurf = sc
		}
	}
	fallbackOpts := a.buildScreenshotFallbackOptions()

	resolveDir := resolveScreenshotDirFn
	if resolveDir == nil {
		resolveDir = resolveDefaultScreenshotDir
	}
	ffmpegFn := captureScreenshotFFmpegFn
	if ffmpegFn == nil {
		ffmpegFn = player.CaptureScreenshotWithFFmpeg
	}
	nowFn := screenshotNowFn
	if nowFn == nil {
		nowFn = time.Now
	}

	done := a.trackSubprocessWorker()
	go func() {
		defer done()
		defer cancel()

		var savedPath string
		dir, finalErr := resolveDir()
		if finalErr == nil {
			savedPath, finalErr = capturePlayerScreenshot(ctx, dir, chName, nowFn(), capSurf, func(ctx context.Context, path string) error {
				return ffmpegFn(ctx, fallbackOpts, path)
			})
		}

		a.dispatchTo(winScopePlayer, func() {
			ex := a.playerExtra()
			if ex.screenshotRequestID != requestID || a.player.loadReqID != loadID {
				return
			}
			ex.screenshotRequestID = 0
			ex.screenshotBusy = false
			ex.screenshotCancel = nil
			if !a.player.sessionActive {
				return
			}
			if errors.Is(finalErr, context.Canceled) {
				return
			}
			tr := i18n.Translator(a.settings.language)
			if finalErr != nil {
				reason := formatScreenshotErrorReason(finalErr, tr)
				a.enqueuePlayerToast(ui.Toast{
					ID:          "player-screenshot-result",
					Title:       tr("截图失败"),
					Description: reason,
					Type:        "error",
				})
				return
			}
			filePath := savedPath
			a.enqueuePlayerToast(ui.Toast{
				ID:          "player-screenshot-result",
				Title:       tr("截图已保存"),
				Description: screenshotDisplayFilename(filePath, i18n.ResolveLanguage(a.settings.language)),
				Type:        "success",
				Timeout:     screenshotToastTimeout,
				Action:      tr("查看文件"),
				OnAction: func() {
					a.revealScreenshotAsync(filePath)
				},
			})
		})
	}()
}
