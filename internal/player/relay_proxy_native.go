package player

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"kankan/internal/parser/m3u"
)

// nativeProxyRelayMode tags sessions created by StartNativeProxySession so the
// player layer can tell a native loopback proxy apart from "hls-proxy" (the
// FFmpeg-facing proxy) and "ffmpeg-hls" (local HLS transmuxing).
const nativeProxyRelayMode = "native-proxy"

// SessionRequest is the request type of StartNativeProxySession. It aliases
// StreamOptions so native-proxy callers provide the same fields (URL, headers,
// User-Agent, Referer, custom proxy, system-proxy policy) as every other relay
// entry point.
type SessionRequest = StreamOptions

// StartNativeProxySession starts a zero-FFmpeg loopback proxy session for an
// in-process native player (macOS KSPlayer/AVPlayer, Linux/Windows libmpv).
//
// A native backend normally opens distinctive streams itself, with the
// configured User-Agent/Referer/Headers and no local hop. It must go through
// this relay instead when the channel requires a custom SOCKS5/HTTP proxy, the
// system proxy must be bypassed, or origin-scoped credentials have to be
// stripped from cross-origin redirects and segment fetches
// (see NeedsNativeProxyRelay).
//
// The session reuses the same HTTP proxy endpoint as StartSession's hls-proxy
// path: M3U8 playlists are rewritten so every variant/segment flows back
// through the relay, while raw TS/FLV/MP4 bodies are pumped through unchanged
// and counted into TotalBytes / BytesPerSecond. No FFprobe probe, no FFmpeg
// subprocess and no HLS temp directory are ever created. Startup performs no
// upstream I/O unless the caller explicitly sets HLSPreselect, which only
// fetches the master playlist (still no FFmpeg).
//
// Only HTTP(S) inputs are accepted: the proxy cannot carry rtsp://, rtmp://,
// udp://, rtp://, srt:// or local files, and FFmpeg-only processing (fusion
// audio, video filters, compatibility transcode, audio delay/track selection)
// is rejected instead of being silently dropped.
//
// ctx bounds startup only. The returned session owns its own lifetime and is
// torn down by Session.Stop / Session.StopAsync or RelayServer.Close.
func (r *RelayServer) StartNativeProxySession(ctx context.Context, req SessionRequest) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts := req
	opts.URL = strings.TrimSpace(opts.URL)
	if err := validateNativeProxyInput(opts); err != nil {
		return nil, &RelayStartError{Mode: nativeProxyRelayMode, Err: err}
	}
	sess, err := r.StartHTTPProxySession(ctx, opts)
	if err != nil {
		// StartHTTPProxySession reports every failure as an "hls-proxy"
		// RelayStartError; keep the message and cause but advertise the mode that
		// the caller actually asked for.
		var startErr *RelayStartError
		if errors.As(err, &startErr) && startErr != nil && startErr.Err != nil {
			err = startErr.Err
		}
		return nil, &RelayStartError{Mode: nativeProxyRelayMode, Err: err}
	}
	sess.RelayMode = nativeProxyRelayMode
	return sess, nil
}

// validateNativeProxyInput rejects everything the loopback proxy cannot serve
// natively: it speaks HTTP(S) only and performs no FFmpeg work.
func validateNativeProxyInput(opts StreamOptions) error {
	raw := strings.TrimSpace(opts.URL)
	if raw == "" {
		return errors.New("播放地址为空")
	}
	if !isHTTPRelayInput(raw) {
		return fmt.Errorf("原生代理中继仅支持 HTTP/HTTPS 直播源，无法承载 %s 地址", nativeProxyInputLabel(raw))
	}
	if !m3u.IsSupportedStreamURL(raw) {
		return errors.New("HTTP/HTTPS 播放地址格式无效")
	}
	if strings.TrimSpace(opts.FusionAudioURL) != "" || opts.usesVideoFilters() || opts.TranscodeVideo ||
		opts.AudioDelayMs != 0 || opts.AudioTrackIndex > 0 || opts.ExplicitAudioTrack {
		return errors.New("该直播源启用了 FFmpeg 专属的音视频处理，原生播放器本地代理无法承载")
	}
	return nil
}

// nativeProxyInputLabel names the rejected input shape in the startup error
// without echoing a URL that may carry credentials.
func nativeProxyInputLabel(raw string) string {
	if !strings.Contains(raw, "://") {
		return "本地文件"
	}
	scheme, _, _ := strings.Cut(raw, "://")
	return strings.ToLower(strings.TrimSpace(scheme)) + "://"
}

// NeedsNativeProxyRelay reports whether a native player must load rawURL
// through RelayServer.StartNativeProxySession instead of opening it directly.
//
// Direct native playback is preferred: the backend opens the upstream itself
// with the configured User-Agent/Referer/Headers and no local hop. The proxy is
// required only when rawURL is HTTP(S) and at least one of the following holds:
//
//   - a custom SOCKS5/HTTP proxy is configured (proxyURL),
//   - the system proxy must be bypassed (disableSystemProxy),
//   - headers carry origin-scoped credentials (Authorization,
//     Proxy-Authorization, Cookie, custom API keys, ...) that a native backend
//     would otherwise replay to cross-origin redirects and segment hosts.
//
// Referer and User-Agent alone never force relaying: the native backend sends
// them itself and they carry no origin-scoped secret. Non-HTTP schemes
// (rtsp://, rtmp://, udp://, rtp://, srt://) and local files always return
// false because the HTTP proxy cannot carry them; those callers keep the
// FFmpeg path.
func NeedsNativeProxyRelay(rawURL, proxyURL string, disableSystemProxy bool, headers map[string]string) bool {
	if !isHTTPRelayInput(strings.TrimSpace(rawURL)) {
		return false
	}
	if strings.TrimSpace(proxyURL) != "" || disableSystemProxy {
		return true
	}
	for name, value := range headers {
		if strings.TrimSpace(value) == "" || nativeDirectPlaybackHeader(name) {
			continue
		}
		if isCredentialHeader(name) {
			return true
		}
	}
	return false
}

// nativeDirectPlaybackHeader reports headers that a native backend applies
// itself on direct playback and that never carry an origin-scoped secret.
// isCredentialHeader already treats User-Agent as cross-origin safe; Referer is
// exempted here because every direct native stream sends it anyway, so relaying
// for a Referer alone would add a hop without protecting a credential.
func nativeDirectPlaybackHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "referer", "referrer", "user-agent":
		return true
	default:
		return false
	}
}
