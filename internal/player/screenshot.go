package player

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

var pngFileSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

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
		return errors.New("当前没有可截图的媒体地址")
	}
	isLocal := isLocalRelayInput(rawURL)
	if isLocal && !opts.AllowLocalFile {
		return errors.New("远程直播源不允许访问本地文件路径")
	}
	isHTTP := isHTTPRelayInput(rawURL)
	if p := strings.TrimSpace(opts.ProxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return fmt.Errorf("代理配置无效：%w", pErr)
		}
		return errors.New("代理设置不支持非 HTTP/HTTPS 协议截图（禁止回退直连）")
	}
	ff := FindFFmpeg(opts.FFmpegPath)
	if ff == "" {
		return errors.New("未找到 ffmpeg")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultScreenshotTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("创建截图目录失败：%w", err)
	}

	useProxyUpstream := isHTTP && (requiresGuardedHTTPInput(rawURL) || hasCredentialHeaders(opts.Headers))
	err := runScreenshotFFmpeg(runCtx, ff, opts, rawURL, isHTTP, isLocal, useProxyUpstream, outPath)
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
	tmpFile, err := os.CreateTemp(dir, ".kankan-shot-*.png")
	if err != nil {
		return fmt.Errorf("创建截图临时文件失败：%w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	args := buildFFmpegScreenshotArgs(streamOpts, rawURL, inputURL, isHTTP, isLocal, useProxyUpstream, opts.SeekSec, tmpPath)
	cmd := newFFmpegCommand(ctx, ff, args...)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), rawURL, opts.ProxyURL, isHTTP, opts.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return fmt.Errorf("代理配置无效：%w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env

	stderr := &ffmpegStderr{}
	cmd.Stderr = stderr
	runErr := winproc.RunInKillOnCloseJob(cmd)
	if runtime.GOOS != "windows" && cmd.Cancel != nil {
		_ = cmd.Cancel()
	}
	if runErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("截图超时")
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		summary := strings.TrimSpace(stderr.summary(rawURL, inputURL))
		if summary != "" {
			return fmt.Errorf("ffmpeg 截图失败：%s", summary)
		}
		return fmt.Errorf("ffmpeg 截图失败：%w", runErr)
	}

	if err := ValidateScreenshotPNGFile(tmpPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, outputPath); err != nil {
		return fmt.Errorf("保存截图文件失败：%w", err)
	}
	cleanupTmp = false
	return nil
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

// ValidateScreenshotPNGFile verifies that path exists, is a non-empty regular
// file, and begins with the PNG file signature.
func ValidateScreenshotPNGFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return errors.New("截图文件生成失败")
	}
	if !info.Mode().IsRegular() || info.Size() <= int64(len(pngFileSignature)) {
		return errors.New("截图文件为空或无效")
	}
	f, err := os.Open(path)
	if err != nil {
		return errors.New("无法读取截图文件")
	}
	defer f.Close()
	var hdr [8]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil || !bytes.Equal(hdr[:], pngFileSignature) {
		return errors.New("截图文件不是有效的 PNG 图片")
	}
	return nil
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
