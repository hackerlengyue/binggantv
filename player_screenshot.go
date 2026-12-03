package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/player"
)

const (
	screenshotDefaultFolderName = "CookieTV"
	screenshotFallbackName      = "CookieTV"
	screenshotMaxNameRunes      = 64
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
		if err := os.MkdirAll(dir, 0o755); err == nil {
			return dir, nil
		}
	}
	if screenshotUserConfigDir != nil {
		if cfgDir, err := screenshotUserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
			fallback := filepath.Join(strings.TrimSpace(cfgDir), "kankan", "screenshots")
			if err := os.MkdirAll(fallback, 0o755); err == nil {
				return fallback, nil
			}
		}
	}
	return "", errors.New("无法创建截图保存目录")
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
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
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
	if runes := []rune(out); len(runes) > screenshotMaxNameRunes {
		out = strings.Trim(string(runes[:screenshotMaxNameRunes]), " ._-\t")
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

// allocateScreenshotPath builds a collision-safe PNG path inside dir using
// <sanitized_channel_name>_YYYYMMDD_HHMMSS.png (or _1, _2, ... on collision).
func allocateScreenshotPath(dir, channelName string, now time.Time) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", errors.New("截图目录为空")
	}
	if now.IsZero() {
		now = time.Now()
	}
	stem := fmt.Sprintf("%s_%s", sanitizeScreenshotChannelName(channelName), now.Format("20060102_150405"))
	candidate := filepath.Join(dir, stem+".png")
	if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
		return candidate, nil
	}
	for i := 1; i <= 999; i++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s_%d.png", stem, i))
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s_%d.png", stem, now.UnixNano())), nil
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
		return explorer, []string{"/select," + absPath}, nil
	default:
		dir := absPath
		if !isDir {
			dir = filepath.Dir(absPath)
		}
		return "xdg-open", []string{dir}, nil
	}
}

// revealScreenshotInFileManager reveals a saved screenshot file (or its parent
// directory when the file was moved/deleted or on Linux) in the OS file manager.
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

	name, args, err := screenshotRevealCommand(screenshotGOOS, absPath, isDir)
	if err != nil {
		return err
	}
	cmd := exec.Command(name, args...)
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
	if a.player.loadErr != "" && !a.activePlayerAttached() {
		return false
	}
	if a.activePlayerAttached() {
		return true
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
	ex.screenshotGen++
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
	target, ua, hdrs, proxyURL, _ := a.currentSubtitleStreamTarget(playURL, false)
	var hdrsCopy map[string]string
	if len(hdrs) > 0 {
		hdrsCopy = make(map[string]string, len(hdrs))
		for k, v := range hdrs {
			hdrsCopy[k] = v
		}
	}

	cfg := a.findConfigByID(a.player.configID)
	activeCh := a.activeRouteChannel()
	referer := ""
	if activeCh != nil {
		_, referer, _ = a.resolveChannelHeaders(cfg, activeCh)
	}
	stalkerCmd, _, _, _, _ := a.stalkerParamsForChannel(cfg, activeCh)
	allowLocal := a.allowsLocalFileOrigin(
		a.player.configID,
		cfg,
		activeCh,
		target,
		a.player.lookback != nil,
		stalkerCmd,
		localFileLaunchBuiltIn,
		a.player.trustedLocalFile,
	)

	// Prefer the already-running local relay when present (avoids opening a
	// second upstream connection on single-session IPTV accounts).
	usingLocalRelay := a.hasCurrentRelaySession() && a.player.relaySess != nil &&
		a.player.relaySess.LocalURL != "" && target == a.player.relaySess.LocalURL
	if usingLocalRelay {
		referer = ""
		proxyURL = ""
	}

	var seekSec float64
	if !usingLocalRelay && a.isCurrentMediaFinite(a.effectivePlayerDuration()) {
		if pos := a.currentPlayerPosition(); pos > 0 {
			seekSec = pos.Seconds()
		}
	}

	disableSysProxy := a.disableSystemProxyForChannel(cfg, activeCh) || usingLocalRelay

	return player.ScreenshotFallbackOptions{
		FFmpegPath:         screenshotFindFFmpegFn(""),
		URL:                target,
		AllowLocalFile:     allowLocal,
		UserAgent:          ua,
		Referer:            referer,
		Headers:            hdrsCopy,
		ProxyURL:           proxyURL,
		DisableSystemProxy: disableSysProxy,
		RTSPOverTCP:        a.settings.rtspOverTCP,
		SeekSec:            seekSec,
		Timeout:            player.DefaultScreenshotTimeout,
	}
}

func formatScreenshotErrorReason(err error, streamURL string, tr func(string) string) string {
	if tr == nil {
		tr = func(s string) string { return s }
	}
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return tr("截图超时")
	}
	raw := strings.TrimSpace(err.Error())
	switch {
	case strings.Contains(raw, "截图超时"):
		return tr("截图超时")
	case strings.Contains(raw, "未找到 ffmpeg"):
		return tr("未找到 FFmpeg，无法回退截图")
	case strings.Contains(raw, "远程直播源不允许访问本地文件路径"):
		return tr("远程直播源不允许访问本地文件路径")
	}
	redacted := player.RedactScreenshotError(raw, streamURL)
	redacted = stripStreamURLTokens(redacted)
	if redacted == "" || redacted == "截图失败" {
		return tr("截图失败")
	}
	if runes := []rune(redacted); len(runes) > 120 {
		redacted = string(runes[:117]) + "..."
	}
	return redacted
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
					Description: formatScreenshotErrorReason(err, "", i18n.Translator(a.settings.language)),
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
	ex.screenshotGen++
	gen := ex.screenshotGen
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

	go func() {
		defer cancel()

		var savedPath string
		var finalErr error

		dir, err := resolveDir()
		if err != nil {
			finalErr = err
		} else {
			outPath, allocErr := allocateScreenshotPath(dir, chName, nowFn())
			if allocErr != nil {
				finalErr = allocErr
			} else {
				captured := false
				var nativeErr error
				if capSurf != nil {
					if err := capSurf.CaptureScreenshot(ctx, outPath); err == nil {
						if vErr := player.ValidateScreenshotPNGFile(outPath); vErr == nil {
							savedPath = outPath
							captured = true
						} else {
							_ = os.Remove(outPath)
							nativeErr = vErr
						}
					} else {
						_ = os.Remove(outPath)
						nativeErr = err
					}
				}
				if !captured {
					if ctx.Err() != nil {
						finalErr = ctx.Err()
					} else if ffErr := ffmpegFn(ctx, fallbackOpts, outPath); ffErr == nil {
						savedPath = outPath
					} else {
						_ = os.Remove(outPath)
						if nativeErr != nil && !errors.Is(nativeErr, errors.ErrUnsupported) && strings.TrimSpace(fallbackOpts.URL) == "" {
							finalErr = nativeErr
						} else {
							finalErr = ffErr
						}
					}
				}
			}
		}

		a.dispatchTo(winScopePlayer, func() {
			ex := a.playerExtra()
			if ex.screenshotGen != gen {
				return
			}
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
				reason := formatScreenshotErrorReason(finalErr, fallbackOpts.URL, tr)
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
				Description: filepath.Base(filePath),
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
