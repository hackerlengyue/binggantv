package player

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"binggantv/internal/source"
	"binggantv/internal/winproc"
)

// DefaultScreenshotTimeout bounds how long the FFmpeg single-frame screenshot
// fallback may spend connecting, probing, and decoding a frame before the
// process group is terminated.
const DefaultScreenshotTimeout = 10 * time.Second

const (
	screenshotMaxPNGBytes     = 128 << 20
	screenshotMaxPNGDimension = 8192
	screenshotMaxPNGPixels    = 36_000_000
)

var (
	ErrScreenshotNoFrame           = errors.New("当前暂无可截图的画面")
	ErrScreenshotFFmpegUnavailable = errors.New("未找到 FFmpeg，无法回退截图")
	ErrScreenshotLocalFileBlocked  = errors.New("远程直播源不允许访问本地文件路径")
	ErrScreenshotInvalidPNG        = errors.New("截图文件不是有效的 PNG 图片")
	ErrScreenshotDirectory         = errors.New("无法创建截图保存目录")
)

type screenshotProcessError struct {
	diagnostic string
	cause      error
}

func (e *screenshotProcessError) Error() string { return e.diagnostic }
func (e *screenshotProcessError) Unwrap() error { return e.cause }

// ScreenshotFallbackOptions configures a single-frame PNG capture via FFmpeg
// when the active playback backend does not support native frame capture or
// its native capture fails.
type ScreenshotFallbackOptions struct {
	FFmpegPath         string
	URL                string
	AllowLocalFile     bool
	UserAgent          string
	Referer            string
	Headers            map[string]string
	ProxyURL           string
	DisableSystemProxy bool
	RTSPOverTCP        bool
	SeekSec            float64
	Timeout            time.Duration
}

// CaptureScreenshotWithFFmpeg captures a single video frame as a PNG file at
// outputPath using FFmpeg, enforcing the same local-file provenance, proxy
// isolation, header sanitization, protocol allowlist, and process-group
// timeout protections as the playback relay.
func CaptureScreenshotWithFFmpeg(ctx context.Context, opts ScreenshotFallbackOptions, outputPath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	outPath := strings.TrimSpace(outputPath)
	if outPath == "" {
		return errors.New("截图输出路径为空")
	}
	rawURL := trimRemoteRelayInput(opts.URL)
	if rawURL == "" {
		return ErrScreenshotNoFrame
	}
	isLocal := isLocalRelayInput(rawURL)
	if isLocal && !opts.AllowLocalFile {
		return ErrScreenshotLocalFileBlocked
	}
	if strings.TrimSpace(rawURL) == "-" {
		return errors.New("截图不支持标准输入")
	}
	if err := validateRelayInput(rawURL, opts.ProxyURL, opts.AllowLocalFile); err != nil {
		return err
	}
	isHTTP := isHTTPRelayInput(rawURL)
	ff := FindFFmpeg(opts.FFmpegPath)
	if ff == "" {
		return ErrScreenshotFFmpegUnavailable
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultScreenshotTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	outPath, err := filepath.Abs(outPath)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrScreenshotDirectory, err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("%w: %w", ErrScreenshotDirectory, err)
	}

	useProxyUpstream := isHTTP && (requiresGuardedHTTPInput(rawURL) || hasCredentialHeaders(opts.Headers) || strings.TrimSpace(opts.Referer) != "")
	err = runScreenshotFFmpeg(runCtx, ff, opts, rawURL, isHTTP, isLocal, useProxyUpstream, outPath)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && runCtx.Err() == nil && errors.As(err, &exitErr) {
		err = runScreenshotFFmpeg(runCtx, ff, opts, rawURL, isHTTP, isLocal, true, outPath)
	}
	return err
}

func runScreenshotFFmpeg(ctx context.Context, ff string, opts ScreenshotFallbackOptions, rawURL string, isHTTP, isLocal, useProxyUpstream bool, outputPath string) error {
	inputURL, err := ResolveMediaInput(rawURL)
	if err != nil {
		return errors.New("媒体地址无效")
	}

	if isLocal && !filepath.IsAbs(inputURL) && !hasWindowsDrivePrefix(inputURL) {
		// Keep relative names containing ':' literal to FFmpeg.
		inputURL = "." + string(os.PathSeparator) + inputURL
	}

	streamOpts := StreamOptions{
		URL:                rawURL,
		AllowLocalFile:     opts.AllowLocalFile,
		Headers:            opts.Headers,
		UserAgent:          opts.UserAgent,
		Referer:            opts.Referer,
		ProxyURL:           opts.ProxyURL,
		DisableSystemProxy: opts.DisableSystemProxy,
		RTSPOverTCP:        opts.RTSPOverTCP,
		Timeout:            opts.Timeout,
	}

	if useProxyUpstream {
		tmpRelay := NewRelayServer(false)
		defer tmpRelay.Close()
		baseAddr, startEpoch, _, startErr := tmpRelay.ensureStarted()
		if startErr != nil {
			return fmt.Errorf("截图本地代理启动失败：%w", startErr)
		}
		upSess, upErr := tmpRelay.startHTTPProxySession(ctx, baseAddr, startEpoch, streamOpts, "", nil)
		if upErr != nil {
			return fmt.Errorf("截图本地代理初始化失败：%w", upErr)
		}
		defer upSess.Stop()
		inputURL = upSess.LocalURL
	}

	dir := filepath.Dir(outputPath)
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrScreenshotDirectory, err)
	}
	defer dirRoot.Close()

	tmpFile, err := os.CreateTemp(dir, ".kankan-shot-*.png")
	if err != nil {
		return fmt.Errorf("创建截图临时文件失败：%w", err)
	}
	tmpPath := tmpFile.Name()
	tmpName := filepath.Base(tmpPath)
	defer dirRoot.Remove(tmpName)
	if err := tmpFile.Close(); err != nil {
		return err
	}

	args := buildFFmpegScreenshotArgs(streamOpts, rawURL, inputURL, isHTTP, isLocal, useProxyUpstream, opts.SeekSec, tmpPath)
	// The owned process-group runner supplies Unix group cancellation. Keep
	// os/exec's process-handle cancellation for the direct child.
	cmd := exec.CommandContext(ctx, ff, args...)
	cmd.WaitDelay = ffmpegWaitDelay
	if runtime.GOOS == "windows" {
		configureFFmpegProcess(cmd)
	}
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), rawURL, opts.ProxyURL, isHTTP, opts.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return fmt.Errorf("代理配置无效：%w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env

	stderr := &ffmpegStderr{}
	cmd.Stderr = stderr
	runErr := winproc.RunInProcessGroup(cmd)
	if runErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		diagnostic := "ffmpeg 截图失败"
		if summary := strings.TrimSpace(stderr.summary(rawURL, inputURL)); summary != "" {
			diagnostic += "：" + summary
		}
		return &screenshotProcessError{diagnostic: diagnostic, cause: runErr}
	}

	if err := ValidateScreenshotPNGInRoot(dirRoot, tmpName); err != nil {
		return err
	}
	return PublishScreenshotPNGInRoot(ctx, dirRoot, tmpName, dirRoot, filepath.Base(outputPath), tmpName)
}

func buildFFmpegScreenshotArgs(opts StreamOptions, rawURL, inputURL string, isHTTP, isLocal, useProxyUpstream bool, seekSec float64, outPath string) []string {
	args := make([]string, 0, 28)
	args = append(args, "-y", "-nostdin", "-loglevel", "error")
	if !isLocal {
		args = append(args, "-probesize", "1048576", "-analyzeduration", "2000000")
	}
	if opts.RTSPOverTCP && (hasURLPrefix(rawURL, "rtsp://") || hasURLPrefix(rawURL, "rtsps://")) {
		args = append(args, "-rtsp_transport", "tcp")
	}
	if isHTTP && !useProxyUpstream {
		args = appendHTTPInputHeaders(args, opts, opts.Referer, false)
	}
	if seekSec > 0 && !math.IsNaN(seekSec) && !math.IsInf(seekSec, 0) {
		args = append(args, "-ss", strconv.FormatFloat(seekSec, 'f', 3, 64))
	}
	if !isLocal {
		inputURL = canonicalizeFFmpegInputScheme(inputURL)
	}
	args = append(args,
		"-protocol_whitelist", ffmpegProtocolWhitelistFor(inputURL, false),
		"-i", inputURL,
		"-frames:v", "1",
		"-f", "image2",
		"-vcodec", "png",
		"-update", "1",
		outPath,
	)
	return args
}

// ValidateScreenshotPNGFile bounds the work before decoding the complete PNG.
func ValidateScreenshotPNGFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > screenshotMaxPNGBytes {
		return ErrScreenshotInvalidPNG
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return validateScreenshotPNG(f)
}

// ValidateScreenshotPNGInRoot validates a regular PNG file relative to a pinned
// directory root without re-resolving parent paths.
func ValidateScreenshotPNGInRoot(root *os.Root, name string) error {
	if root == nil {
		return ErrScreenshotDirectory
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > screenshotMaxPNGBytes {
		return ErrScreenshotInvalidPNG
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return validateScreenshotPNG(f)
}

func validateScreenshotPNG(f *os.File) error {
	reader := bufio.NewReader(io.LimitReader(f, screenshotMaxPNGBytes+1))
	config, err := png.DecodeConfig(reader)
	if err != nil || config.Width > screenshotMaxPNGDimension || config.Height > screenshotMaxPNGDimension ||
		int64(config.Width)*int64(config.Height) > screenshotMaxPNGPixels {
		return ErrScreenshotInvalidPNG
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	reader.Reset(io.LimitReader(f, screenshotMaxPNGBytes+1))
	if _, err := png.Decode(reader); err != nil {
		return ErrScreenshotInvalidPNG
	}
	if _, err := reader.Peek(1); err != io.EOF {
		return ErrScreenshotInvalidPNG
	}
	return nil
}

// PublishScreenshotPNG publishes a validated staging file without overwriting
// an existing destination. The caller owns cleanup of the staging file.
func PublishScreenshotPNG(ctx context.Context, stagedPath, destination string) error {
	return publishScreenshotPNG(ctx, stagedPath, destination, os.Link)
}

// PublishScreenshotPNGInRoot publishes a validated staging file from
// srcRoot/srcName into dstRoot/dstName without overwriting an existing file or
// re-resolving parent directory paths. When sameRootRelSrc is non-empty (i.e.
// the source file lives inside dstRoot), a root-scoped hard link is attempted
// first before falling back to an exclusive copy. The caller owns cleanup of
// the staging file.
func PublishScreenshotPNGInRoot(
	ctx context.Context,
	srcRoot *os.Root,
	srcName string,
	dstRoot *os.Root,
	dstName string,
	sameRootRelSrc string,
) error {
	if srcRoot == nil || dstRoot == nil {
		return ErrScreenshotDirectory
	}
	var linkFn func(string, string) error
	if sameRootRelSrc != "" {
		linkFn = dstRoot.Link
	}
	return publishScreenshotPNGInRoot(ctx, srcRoot, srcName, dstRoot, dstName, sameRootRelSrc, linkFn)
}

func publishScreenshotPNGInRoot(
	ctx context.Context,
	srcRoot *os.Root,
	srcName string,
	dstRoot *os.Root,
	dstName string,
	sameRootRelSrc string,
	link func(string, string) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if link != nil && sameRootRelSrc != "" {
		if err := link(sameRootRelSrc, dstName); err == nil || errors.Is(err, os.ErrExist) {
			return err
		}
	}

	// Filesystems without hard links (or cross-directory fallback publication)
	// still support exclusive file creation. O_EXCL detects collisions even
	// when a failed link couldn't report one.
	src, err := srcRoot.Open(srcName)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	dst, err := dstRoot.OpenFile(dstName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err == nil {
		err = dst.Sync()
	}
	err = errors.Join(err, dst.Close(), ctx.Err())
	if err != nil {
		_ = dstRoot.Remove(dstName)
	}
	return err
}

func publishScreenshotPNG(ctx context.Context, stagedPath, destination string, link func(string, string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := link(stagedPath, destination); err == nil || errors.Is(err, os.ErrExist) {
		return err
	}

	// Filesystems without hard links still support exclusive file creation.
	// O_EXCL detects collisions even when the failed link couldn't report one.
	src, err := os.Open(stagedPath)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	dst, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err == nil {
		err = dst.Sync()
	}
	err = errors.Join(err, dst.Close(), ctx.Err())
	if err != nil {
		_ = os.Remove(destination)
	}
	return err
}

// RedactScreenshotError scrubs URLs, query tokens, and credential headers from
// an error string so neither logs nor UI toasts can expose stream secrets.
func RedactScreenshotError(raw string, targets ...string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	b := &ffmpegStderr{}
	_, _ = b.Write([]byte(s))
	out := strings.TrimSpace(b.summary(targets...))
	if out == "" {
		return "截图失败"
	}
	return out
}
