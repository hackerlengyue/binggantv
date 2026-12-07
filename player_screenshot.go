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
	screenshotGOOS               = runtime.GOOS
	screenshotUserHomeDir        = os.UserHomeDir
	screenshotUserConfigDir      = os.UserConfigDir
	screenshotMkdirTempFn        = os.MkdirTemp
	publishScreenshotPNGInRootFn = player.PublishScreenshotPNGInRoot
	screenshotNowFn              = time.Now
	resolveScreenshotDirFn       func() (string, error)
	captureScreenshotFFmpegFn    = player.CaptureScreenshotWithFFmpeg
	revealScreenshotPathFn       = revealScreenshotInFileManager
	screenshotFindFFmpegFn       = player.FindFFmpeg

	screenshotRequestSeq             atomic.Uint64
	configureScreenshotRevealProcess = func(*exec.Cmd) {}
	selectScreenshotInExplorer       = func(string) bool { return false }

	screenshotCredentialPairRe = regexp.MustCompile(`(?i)\b(?:token|access_token|password|passwd|pass|pwd|key|apikey|api_key|auth|sig|signature|secret)=[^\s&;]+`)
	screenshotUserInfoRe       = regexp.MustCompile(`[^\s/]+:[^\s/@]+@[^\s/]+`)
)

func defaultScreenshotDirCandidates() []string {
	candidates := make([]string, 0, 2)
	addCandidate := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		dir = filepath.Clean(dir)
		if dir == "." {
			return
		}
		for _, existing := range candidates {
			if existing == dir {
				return
			}
		}
		candidates = append(candidates, dir)
	}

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
		addCandidate(filepath.Join(home, "Pictures", screenshotDefaultFolderName))
	}
	if screenshotUserConfigDir != nil {
		if cfgDir, err := screenshotUserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
			addCandidate(filepath.Join(strings.TrimSpace(cfgDir), "kankan", "screenshots"))
		}
	}
	return candidates
}

func createScreenshotStageInDir(dir string) (string, error) {
	mkTemp := screenshotMkdirTempFn
	if mkTemp == nil {
		mkTemp = os.MkdirTemp
	}
	stage, err := mkTemp(dir, ".kankan-shot-")
	if err != nil {
		if stage != "" {
			_ = os.RemoveAll(stage)
		}
		return "", err
	}
	return stage, nil
}

type screenshotStage struct {
	stagePath string
	stageRoot *os.Root
}

func (s *screenshotStage) cleanup() {
	if s == nil {
		return
	}
	if s.stageRoot != nil {
		_ = s.stageRoot.Close()
		s.stageRoot = nil
	}
	if s.stagePath != "" {
		_ = os.RemoveAll(s.stagePath)
		s.stagePath = ""
	}
}

// preparePrivateScreenshotStage creates an isolated 0700 staging directory in
// the OS temp directory and pins an *os.Root handle to it. Keeping staging out
// of destination directories ensures a parent rename, symlink retarget, or
// read-only chmod on ~/Pictures/CookieTV cannot interfere with capture or
// strand an unremovable staging directory inside the Pictures folder.
func preparePrivateScreenshotStage() (*screenshotStage, error) {
	stagePath, err := createScreenshotStageInDir("")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}
	stageRoot, err := os.OpenRoot(stagePath)
	if err != nil {
		_ = os.RemoveAll(stagePath)
		return nil, fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}
	return &screenshotStage{
		stagePath: stagePath,
		stageRoot: stageRoot,
	}, nil
}

func lstatNonSymlinkDir(dir string) (os.FileInfo, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: screenshot directory is a symlink", player.ErrScreenshotDirectory)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: screenshot path is not a directory", player.ErrScreenshotDirectory)
	}
	return info, nil
}

func sameScreenshotDirAsRoot(dir string, root *os.Root) error {
	if root == nil || strings.TrimSpace(dir) == "" {
		return player.ErrScreenshotDirectory
	}
	rootInfo, err := root.Stat(".")
	if err != nil {
		return fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}
	pathInfo, err := lstatNonSymlinkDir(dir)
	if err != nil {
		return fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}
	if !os.SameFile(rootInfo, pathInfo) {
		return fmt.Errorf("%w: destination directory changed during capture", player.ErrScreenshotDirectory)
	}
	return nil
}

// openNonSymlinkScreenshotDir ensures dir exists as a real (non-symlink)
// directory, opens a pinned *os.Root handle on it, and confirms path identity.
func openNonSymlinkScreenshotDir(dir string) (*os.Root, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, player.ErrScreenshotDirectory
	}
	if _, err := lstatNonSymlinkDir(dir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return nil, mkErr
		}
		if _, err := lstatNonSymlinkDir(dir); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if sameErr := sameScreenshotDirAsRoot(dir, root); sameErr != nil {
		_ = root.Close()
		return nil, sameErr
	}
	return root, nil
}

func verifyPublishedScreenshotPath(dstRoot *os.Root, dstDir, filename string) error {
	if dstRoot == nil || strings.TrimSpace(dstDir) == "" || strings.TrimSpace(filename) == "" {
		return player.ErrScreenshotDirectory
	}
	if err := sameScreenshotDirAsRoot(dstDir, dstRoot); err != nil {
		return err
	}
	rootFileInfo, err := dstRoot.Lstat(filename)
	if err != nil {
		return fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}
	if !rootFileInfo.Mode().IsRegular() {
		return fmt.Errorf("%w: published screenshot is not a regular file", player.ErrScreenshotDirectory)
	}
	destPath := filepath.Join(dstDir, filename)
	pathFileInfo, err := os.Lstat(destPath)
	if err != nil {
		return fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}
	if !pathFileInfo.Mode().IsRegular() || !os.SameFile(rootFileInfo, pathFileInfo) {
		return fmt.Errorf("%w: destination directory changed during publication", player.ErrScreenshotDirectory)
	}
	return nil
}

// probeWritableScreenshotDir ensures the first writable non-symlink candidate
// directory exists and verifies writability by creating and immediately
// removing an isolated probe directory via a pinned *os.Root handle.
func probeWritableScreenshotDir(candidates []string) (string, error) {
	var dirErr error
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		dirRoot, openErr := openNonSymlinkScreenshotDir(candidate)
		if openErr != nil {
			dirErr = errors.Join(dirErr, openErr)
			continue
		}
		stagePath, stageErr := createScreenshotStageInDir(candidate)
		if stageErr != nil {
			_ = dirRoot.Close()
			dirErr = errors.Join(dirErr, stageErr)
			continue
		}
		if rel, relErr := filepath.Rel(candidate, stagePath); relErr == nil &&
			rel != "." && rel != ".." && !strings.ContainsRune(rel, filepath.Separator) {
			_ = dirRoot.RemoveAll(rel)
		} else {
			_ = os.RemoveAll(stagePath)
		}
		_ = dirRoot.Close()
		return candidate, nil
	}
	return "", errors.Join(player.ErrScreenshotDirectory, dirErr)
}

// resolveDefaultScreenshotDir returns the platform screenshot folder:
//   - macOS / Linux: ~/Pictures/CookieTV
//   - Windows:       %USERPROFILE%\Pictures\CookieTV
//
// If the user's home/Pictures location is unavailable or unwritable (including
// an existing read-only directory), it falls back to
// <UserConfigDir>/kankan/screenshots.
func resolveDefaultScreenshotDir() (string, error) {
	return probeWritableScreenshotDir(defaultScreenshotDirCandidates())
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

func publishPlayerScreenshotToRoot(
	ctx context.Context,
	srcRoot *os.Root,
	srcName string,
	dstRoot *os.Root,
	dstDir string,
	sameRootRelSrc string,
	channelName string,
	now time.Time,
) (string, error) {
	publishFn := publishScreenshotPNGInRootFn
	if publishFn == nil {
		publishFn = player.PublishScreenshotPNGInRoot
	}
	stem := fmt.Sprintf("%s_%s", sanitizeScreenshotChannelName(channelName), now.Format(screenshotTimestampLayout))
	for i := 0; i <= screenshotMaxCollision; i++ {
		filename := screenshotFilename(stem, i)
		err := publishFn(ctx, srcRoot, srcName, dstRoot, filename, sameRootRelSrc)
		if err == nil {
			if verifyErr := verifyPublishedScreenshotPath(dstRoot, dstDir, filename); verifyErr != nil {
				_ = dstRoot.Remove(filename)
				return "", verifyErr
			}
			return filepath.Join(dstDir, filename), nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", os.ErrExist
}

// publishPlayerScreenshotToPinnedAndFallback publishes a validated staged PNG
// from srcRoot/srcName into primaryDir using its pre-capture pinned *os.Root
// (without recreating a renamed directory or following a symlink), falling back
// to remaining non-symlink candidate directories if primaryDir became
// unwritable, moved, or was replaced during capture or publication.
func publishPlayerScreenshotToPinnedAndFallback(
	ctx context.Context,
	srcRoot *os.Root,
	srcName string,
	primaryDir string,
	primaryRoot *os.Root,
	primaryPinErr error,
	remaining []string,
	channelName string,
	now time.Time,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if srcRoot == nil {
		return "", player.ErrScreenshotDirectory
	}

	var pubErr error
	if primaryRoot != nil {
		if sameErr := sameScreenshotDirAsRoot(primaryDir, primaryRoot); sameErr == nil {
			savedPath, err := publishPlayerScreenshotToRoot(
				ctx, srcRoot, srcName, primaryRoot, primaryDir, "", channelName, now,
			)
			if err == nil {
				return savedPath, nil
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			pubErr = errors.Join(pubErr, err)
		} else {
			pubErr = errors.Join(pubErr, sameErr)
		}
	} else if primaryPinErr != nil {
		pubErr = errors.Join(pubErr, primaryPinErr)
	}

	for _, candidate := range remaining {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		dstRoot, openErr := openNonSymlinkScreenshotDir(candidate)
		if openErr != nil {
			pubErr = errors.Join(pubErr, openErr)
			continue
		}
		savedPath, err := publishPlayerScreenshotToRoot(
			ctx, srcRoot, srcName, dstRoot, candidate, "", channelName, now,
		)
		_ = dstRoot.Close()
		if err == nil {
			return savedPath, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		pubErr = errors.Join(pubErr, err)
	}

	if pubErr != nil {
		return "", pubErr
	}
	return "", player.ErrScreenshotDirectory
}

// publishPlayerScreenshot takes the first available filename in the capture's
// timestamp series. Publication checks for collisions without overwriting files.
func publishPlayerScreenshot(ctx context.Context, stagedPath, dir, channelName string, now time.Time) (string, error) {
	srcRoot, err := os.OpenRoot(filepath.Dir(stagedPath))
	if err != nil {
		return "", err
	}
	defer srcRoot.Close()
	dstRoot, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer dstRoot.Close()
	return publishPlayerScreenshotToRoot(ctx, srcRoot, filepath.Base(stagedPath), dstRoot, dir, "", channelName, now)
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
	if strings.TrimSpace(dir) == "" {
		return "", player.ErrScreenshotDirectory
	}
	return capturePlayerScreenshotToCandidates(ctx, []string{dir}, channelName, now, native, fallback)
}

func capturePlayerScreenshotToCandidates(ctx context.Context, candidates []string, channelName string, now time.Time, native player.ScreenshotCapable, fallback func(context.Context, string) error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var (
		primaryDir string
		remaining  []string
	)
	for i, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		primaryDir = c
		remaining = candidates[i+1:]
		break
	}
	if primaryDir == "" {
		return "", player.ErrScreenshotDirectory
	}

	// Pin the primary destination directory before capture so a rename or
	// symlink replacement during capture is detected and falls back cleanly
	// instead of recreating a moved directory or writing through a symlink.
	primaryRoot, primaryPinErr := openNonSymlinkScreenshotDir(primaryDir)
	if primaryRoot != nil {
		defer primaryRoot.Close()
	}

	stage, err := preparePrivateScreenshotStage()
	if err != nil {
		return "", err
	}
	defer stage.cleanup()

	var captureErr error
	if native != nil {
		out := filepath.Join(stage.stagePath, "native.png")
		captureErr = native.CaptureScreenshot(ctx, out)
		if captureErr == nil {
			captureErr = player.ValidateScreenshotPNGInRoot(stage.stageRoot, "native.png")
		}
		if captureErr == nil {
			return publishPlayerScreenshotToPinnedAndFallback(ctx, stage.stageRoot, "native.png", primaryDir, primaryRoot, primaryPinErr, remaining, channelName, now)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}

	out := filepath.Join(stage.stagePath, "fallback.png")
	if fallbackErr := fallback(ctx, out); fallbackErr != nil {
		if errors.Is(fallbackErr, player.ErrScreenshotNoFrame) && captureErr != nil && !errors.Is(captureErr, errors.ErrUnsupported) {
			return "", captureErr
		}
		return "", fallbackErr
	}
	if err := player.ValidateScreenshotPNGInRoot(stage.stageRoot, "fallback.png"); err != nil {
		return "", err
	}
	return publishPlayerScreenshotToPinnedAndFallback(ctx, stage.stageRoot, "fallback.png", primaryDir, primaryRoot, primaryPinErr, remaining, channelName, now)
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
			a.dispatchUI(changeNotices, func() {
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

		var (
			savedPath string
			finalErr  error
		)
		if finalErr = ctx.Err(); finalErr == nil {
			captureFallback := func(ctx context.Context, path string) error {
				return ffmpegFn(ctx, fallbackOpts, path)
			}
			if resolveDir != nil {
				var dir string
				dir, finalErr = resolveDir()
				if finalErr == nil {
					savedPath, finalErr = capturePlayerScreenshot(ctx, dir, chName, nowFn(), capSurf, captureFallback)
				}
			} else {
				savedPath, finalErr = capturePlayerScreenshotToCandidates(ctx, defaultScreenshotDirCandidates(), chName, nowFn(), capSurf, captureFallback)
			}
		}

		a.dispatchUI(changePlayerChrome|changeNotices, func() {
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
