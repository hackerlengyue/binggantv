package player

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"runtime"
	"strings"

	"binggantv/internal/parser/m3u"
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
// Windows and Linux native backends do not apply this app's proxy policy
// themselves: Windows libmpv resolves the OS proxy separately from Go's
// transport, and Linux libmpv only honors the legacy environment variables, so
// a per-URL bypass list, PAC result, or credential-scoped proxy never reaches
// it. Any HTTP(S) input that is not already an active relay endpoint therefore
// goes through the loopback relay, where the user's system-proxy setting and
// proxy policy are applied consistently. macOS native playback is preferred
// directly unless one of the credential conditions below applies.
//
// The proxy is required when rawURL is HTTP(S) and at least one of the
// following holds:
//
//   - the host is Windows or Linux and rawURL is not an app-owned relay URL,
//   - a custom SOCKS5/HTTP proxy is configured (proxyURL),
//   - the system proxy must be bypassed (disableSystemProxy),
//   - the stream URL includes userinfo,
//   - headers carry origin-scoped credentials (Authorization,
//     Proxy-Authorization, Cookie, custom API keys, ...) that a native backend
//     would otherwise replay to cross-origin redirects and segment hosts.
//
// Referer and User-Agent alone never force relaying when they are plain,
// credential-free values: the native backend sends them itself. A Referer that
// carries a query string, URL userinfo, or fragment, or fails URL parsing, is treated as
// origin-scoped: the loopback relay strips it on cross-origin redirects and
// segment fetches, which a native backend replaying it would not. Non-HTTP
// schemes (rtsp://, rtmp://, udp://, rtp://, srt://) and local files always
// return false because the HTTP proxy cannot carry them; those callers keep the
// FFmpeg path.
func NeedsNativeProxyRelay(rawURL, proxyURL string, disableSystemProxy bool, headers map[string]string) bool {
	return NeedsNativeProxyRelayForOS(runtime.GOOS, rawURL, proxyURL, disableSystemProxy, headers)
}

// NeedsNativeProxyRelayForOS is NeedsNativeProxyRelay with an explicit GOOS,
// so platform policy can be exercised in table tests and shared by callers
// that already evaluated the target OS. It never mutates its inputs.
func NeedsNativeProxyRelayForOS(goos, rawURL, proxyURL string, disableSystemProxy bool, headers map[string]string) bool {
	return needsNativeProxyRelayForOS(goos, rawURL, proxyURL, disableSystemProxy, headers)
}

// IsLoopbackHTTPURL recognizes literal loopback addresses and localhost without DNS.
func IsLoopbackHTTPURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	return err == nil && isLoopbackHTTP(u)
}

func isLoopbackHTTP(u *url.URL) bool {
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// Both HTTP proxy sessions and transmuxed HLS sessions publish plain HTTP
// endpoints on the relay's local listener.
func isLoopbackRelayOutput(u *url.URL) bool {
	return u != nil && u.Scheme == "http" && u.Port() != "" && isLoopbackHTTP(u) &&
		(strings.HasPrefix(u.Path, "/proxy/") || strings.HasPrefix(u.Path, "/hls/"))
}

func needsNativeProxyRelayForOS(goos, rawURL, proxyURL string, disableSystemProxy bool, headers map[string]string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if !isHTTPRelayInput(rawURL) {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		// An HTTP(S) URL that Go's parser rejects (for example a bad escape
		// beside URL userinfo) cannot be inspected for credentials, so it must
		// not go straight to a native engine. Fail closed: the loopback relay's
		// startup validation rejects the malformed address with a clear error
		// instead of a native player receiving it raw.
		return true
	}
	switch goos {
	case "windows", "linux":
		// Windows and Linux native engines do not share Go's proxy policy.
		// Every non-owned HTTP(S) target takes the loopback hop; a relay-shaped
		// loopback URL is already local and falls through to the credential
		// checks below.
		if !isLoopbackRelayOutput(u) {
			return true
		}
	default:
		if strings.TrimSpace(proxyURL) != "" || disableSystemProxy {
			return true
		}
	}
	if u.User != nil {
		return true
	}
	for name, value := range headers {
		if strings.TrimSpace(value) == "" {
			continue
		}
		if nativeDirectPlaybackHeader(name) {
			if nativeSafeDirectHeaderValue(name, value) {
				continue
			}
			return true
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
// for a Referer alone would add a hop without protecting a credential. Callers
// must still check the value with nativeSafeDirectHeaderValue.
func nativeDirectPlaybackHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "referer", "referrer", "user-agent":
		return true
	default:
		return false
	}
}

// nativeSafeDirectHeaderValue reports whether a header that
// nativeDirectPlaybackHeader exempts is actually free of origin-scoped
// secrets. User-Agent is always safe. A Referer is only safe when it is a plain
// URL: a query string, URL userinfo, or fragment can embed a provider token or
// password that a native backend would replay to every redirect and segment
// host, so those values require the relay, which strips them cross-origin.
func nativeSafeDirectHeaderValue(name, value string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "referer", "referrer":
		return refererIsCredentialFree(value)
	default:
		return true
	}
}

// refererIsCredentialFree reports whether a Referer value is a plain URL with
// no query, userinfo, or fragment that could carry a credential.
func refererIsCredentialFree(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	// Check the original delimiters, including empty queries and fragments.
	if strings.ContainsAny(value, "?#") {
		return false
	}
	u, err := url.Parse(value)
	if err != nil || u.User != nil {
		return false
	}
	if (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() == "" {
		return false
	}
	// url.Parse is lenient about scheme-less and opaque inputs, where userinfo
	// can hide in the path-like text ("user:pw@host/x"). Treat any "@" in the
	// authority-looking prefix as credentialed.
	authority := value
	if idx := strings.Index(authority, "://"); idx >= 0 {
		authority = authority[idx+3:]
	}
	if slash := strings.IndexByte(authority, '/'); slash >= 0 {
		authority = authority[:slash]
	}
	return !strings.Contains(authority, "@")
}
