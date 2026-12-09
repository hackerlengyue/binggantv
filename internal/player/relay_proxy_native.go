package player

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/source"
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
	passiveHLSPreselect := opts.HLSPreselect
	preferredDPI := opts.PreferredDPI
	// Perform master-playlist variant selection passively in handleProxy rather
	// than issuing a blocking startup HTTP fetch (which would stall surf.Open
	// and double-consume non-master single-use IPTV URLs).
	opts.HLSPreselect = false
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
	sess.nativeHLSPreselect = passiveHLSPreselect
	sess.nativePreferredDPI = preferredDPI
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

// ManifestLiveness describes the liveness observed from proxied HLS or DASH
// manifests served through a Session.
type ManifestLiveness uint8

const (
	ManifestLivenessUnknown ManifestLiveness = iota
	ManifestLivenessLive
	ManifestLivenessFinite
)

// NativeMediaObservation carries the one-shot passive liveness verdict observed
// from the upstream response that the native player itself fetched through the
// local proxy session (zero extra upstream HTTP requests).
type NativeMediaObservation struct {
	Liveness ManifestLiveness
	Rejected bool
}

// SetNativeMediaObserver installs a one-shot passive media classifier callback
// on s. The callback fires at most once when handleProxy observes a definitive
// Live or Finite verdict (or a terminal inconclusive root response).
func (s *Session) SetNativeMediaObserver(mediaURL string, fn func(NativeMediaObservation)) {
	if s == nil || fn == nil {
		return
	}
	var immediate NativeMediaObservation
	hasImmediate := false
	s.mu.Lock()
	if !s.stopped {
		s.nativeMediaURL = strings.TrimSpace(mediaURL)
		s.nativeMediaObserver = fn
		if v := ManifestLiveness(s.manifestLiveness.Load()); v != ManifestLivenessUnknown && s.nativeMediaObserved.CompareAndSwap(false, true) {
			immediate = NativeMediaObservation{Liveness: v}
			hasImmediate = true
		}
	}
	s.mu.Unlock()
	if hasImmediate {
		fn(immediate)
	}
}

func (s *Session) reportNativeMediaObservation(obs NativeMediaObservation) {
	if s == nil {
		return
	}
	if obs.Liveness != ManifestLivenessUnknown {
		s.manifestLiveness.Store(uint32(obs.Liveness))
	}
	if !s.nativeMediaObserved.CompareAndSwap(false, true) {
		return
	}
	s.mu.Lock()
	stopped := s.stopped
	fn := s.nativeMediaObserver
	s.mu.Unlock()
	if !stopped && fn != nil {
		fn(obs)
	}
}

func (s *Session) maybePreselectNativeMasterPlaylist(playlist string, baseURL *url.URL, allowRestricted bool) string {
	if s == nil || !s.nativeHLSPreselect || baseURL == nil {
		return playlist
	}
	mp, err := ParseMasterPlaylist(playlist, baseURL)
	if err != nil || mp == nil || len(mp.Variants) <= 1 {
		return playlist
	}
	chosen, ok := SelectVariant(mp, s.nativePreferredDPI)
	if !ok {
		return playlist
	}
	mini, err := buildMiniMasterBounded(mp, chosen, baseURL, source.MaxExpandedHLSPlaylistBytes, allowRestricted)
	if err != nil || mini == "" {
		return playlist
	}
	return mini
}

// ManifestLiveness returns the liveness verdict observed from proxied HLS or
// DASH manifests (or passively classified raw streams) served on this session.
func (s *Session) ManifestLiveness() ManifestLiveness {
	if s == nil {
		return ManifestLivenessUnknown
	}
	return ManifestLiveness(s.manifestLiveness.Load())
}

func (s *Session) recordHLSManifestLiveness(playlist string) {
	if s == nil {
		return
	}
	mediaPlaylist := false
	masterPlaylist := false
	for line := range strings.SplitSeq(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "#EXT-X-ENDLIST" || line == "#EXT-X-PLAYLIST-TYPE:VOD" {
			s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessFinite})
			return
		}
		if strings.HasPrefix(line, "#EXT-X-TARGETDURATION:") {
			mediaPlaylist = true
		} else if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			masterPlaylist = true
		}
	}
	if mediaPlaylist {
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessLive})
	} else if !masterPlaylist {
		// Neither a media playlist nor a master playlist: settle as inconclusive
		// rather than waiting forever for a child variant that will never arrive.
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessUnknown})
	}
}

func (s *Session) recordDASHManifestLiveness(raw []byte) {
	if s == nil {
		return
	}
	switch dashMPDPresentationType(raw) {
	case dashMPDDynamic:
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessLive})
	case dashMPDStatic:
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessFinite})
	default:
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessUnknown})
	}
}

func parsePassiveContentRangeTotal(cr string) (int64, bool) {
	cr = strings.TrimSpace(cr)
	if cr == "" {
		return -1, false
	}
	_, totalStr, ok := strings.Cut(cr, "/")
	if !ok {
		return -1, false
	}
	totalStr = strings.TrimSpace(totalStr)
	if totalStr == "" || totalStr == "*" {
		return -1, true
	}
	total, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil || total < 0 {
		return -1, false
	}
	return total, true
}

func passiveNativeMediaURLPathExt(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.ToLower(path.Ext(u.Path))
}

func (s *Session) observeNativeRawStream(resp *http.Response, wireContentLength int64, prefix []byte, final bool) {
	if s == nil || resp == nil || s.nativeMediaObserved.Load() {
		return
	}
	if strings.TrimSpace(resp.Header.Get("Icy-Name")) != "" || strings.TrimSpace(resp.Header.Get("Icy-Metaint")) != "" {
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessLive})
		return
	}
	var upstreamLength int64 = -1
	if total, hasCR := parsePassiveContentRangeTotal(resp.Header.Get("Content-Range")); hasCR {
		upstreamLength = total
	} else if resp.StatusCode == http.StatusOK {
		upstreamLength = resp.ContentLength
		if upstreamLength < 0 && wireContentLength >= 0 {
			upstreamLength = wireContentLength
		}
	}
	classifyByLength := func() ManifestLiveness {
		if upstreamLength < 0 {
			return ManifestLivenessLive
		}
		return ManifestLivenessFinite
	}
	mediaType := netx.HTTPMediaType(resp.Header.Get("Content-Type"))
	switch mediaType {
	case "video/mp2t", "video/vnd.dlna.mpeg-tts", "application/x-mpegts", "video/x-flv", "flv-application/octet-stream":
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: classifyByLength()})
		return
	case "video/mp4", "video/x-matroska", "video/webm", "video/quicktime", "video/x-msvideo", "audio/mp4", "audio/flac", "audio/wav", "audio/x-wav":
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessFinite})
		return
	}
	if len(prefix) >= 4 && prefix[0] == 'F' && prefix[1] == 'L' && prefix[2] == 'V' && prefix[3] == 1 {
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: classifyByLength()})
		return
	}
	if (len(prefix) >= 377 && prefix[0] == 0x47 && prefix[188] == 0x47 && prefix[376] == 0x47) ||
		(len(prefix) >= 189 && prefix[0] == 0x47 && prefix[188] == 0x47 && upstreamLength < 0) {
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: classifyByLength()})
		return
	}
	if (len(prefix) >= 8 && string(prefix[4:8]) == "ftyp") ||
		(len(prefix) >= 4 && prefix[0] == 0x1a && prefix[1] == 0x45 && prefix[2] == 0xdf && prefix[3] == 0xa3) {
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessFinite})
		return
	}
	if !final {
		return
	}
	s.mu.Lock()
	mediaURL := s.nativeMediaURL
	s.mu.Unlock()
	if mediaURL == "" {
		mediaURL = s.initialURL
	}
	if mediaURL == "" {
		mediaURL = s.OriginalURL
	}
	switch passiveNativeMediaURLPathExt(mediaURL) {
	case ".ts", ".m2ts", ".mpegts", ".flv":
		s.reportNativeMediaObservation(NativeMediaObservation{Liveness: classifyByLength()})
		return
	}
	s.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessUnknown})
}

var errPreOpenNotReusable = errors.New("pre-open response is not reusable")

const maxPreOpenRangeSpool = 64 << 10

type preOpenProbeCaptureWriter struct {
	header     http.Header
	statusCode int
}

func (w *preOpenProbeCaptureWriter) Header() http.Header { return w.header }
func (w *preOpenProbeCaptureWriter) WriteHeader(code int) {
	if w.statusCode == 0 {
		w.statusCode = code
	}
}
func (w *preOpenProbeCaptureWriter) Write(p []byte) (int, error) {
	if w.statusCode == 0 {
		w.statusCode = http.StatusOK
	}
	return len(p), nil
}

type preOpenCachedResponse struct {
	mu sync.Mutex // guards claimed, closed, spooling, spoolTarget, spoolErr, notify, parkedResp, parkedCancel, parkedPrefix, parkedEOF

	ready                  chan struct{}
	probedQuery            url.Values
	probedRawQuery         string
	finished               bool // guarded by Session.mu
	invalidatedByDirective bool // guarded by Session.mu
	err                    error
	probeStatus            int
	manifestUse            int // counts manifest range-probe peeks (guarded by Session.mu)

	statusCode  int
	header      http.Header
	probeHeader http.Header
	body        []byte

	// Immutable parked-response metadata (written once before ready closes):
	isParked            bool
	parkedStatus        int
	parkedHeader        http.Header
	parkedOriginDate    string
	parkedContentLength int64
	parkedWireLen       int64

	// Mutable parked-response ownership & single-owner spool state (guarded by mu):
	claimed      bool
	closed       bool
	spooling     bool
	spoolTarget  int
	spoolErr     error
	notify       chan struct{}
	parkedResp   *http.Response
	parkedCancel context.CancelFunc
	parkedPrefix []byte
	parkedEOF    bool
}

func (c *preOpenCachedResponse) isReusable() bool {
	if c == nil || c.err != nil {
		return false
	}
	if !c.isParked {
		return len(c.body) > 0
	}
	c.mu.Lock()
	ok := !c.closed && !c.claimed && c.parkedResp != nil
	c.mu.Unlock()
	return ok
}

// broadcastLocked wakes all range/full waiters. Caller must hold c.mu.
func (c *preOpenCachedResponse) broadcastLocked() {
	if c.notify != nil {
		close(c.notify)
		c.notify = nil
	}
}

// notifyChanLocked returns a channel closed on the next state transition.
// Caller must hold c.mu.
func (c *preOpenCachedResponse) notifyChanLocked() <-chan struct{} {
	if c.notify == nil {
		c.notify = make(chan struct{})
	}
	return c.notify
}

// isShortEOFLocked reports whether observing io.EOF on body falls short of
// either the fixed decoded Content-Length or, for gzip-decoded bodies, the
// fixed upstream wire Content-Length. Caller must hold c.mu.
func (c *preOpenCachedResponse) isShortEOFLocked(body io.Reader) bool {
	if c.parkedContentLength >= 0 && int64(len(c.parkedPrefix)) < c.parkedContentLength {
		return true
	}
	if c.parkedWireLen >= 0 && body != nil {
		if wireRead, ok := netx.WireBytesRead(body); ok && wireRead < c.parkedWireLen {
			return true
		}
	}
	return false
}

func safeCloseBody(body io.Closer) {
	if body == nil {
		return
	}
	defer func() { _ = recover() }()
	_ = body.Close()
}

func (c *preOpenCachedResponse) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	cancel := c.parkedCancel
	c.parkedCancel = nil
	var resp *http.Response
	// If runSpool is actively reading parkedResp.Body, let cancel() abort the
	// read and let runSpool close resp.Body upon exit so Read and Close never race.
	if !c.spooling {
		resp = c.parkedResp
		c.parkedResp = nil
	}
	c.broadcastLocked()
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if resp != nil && resp.Body != nil {
		safeCloseBody(resp.Body)
	}
}

func (c *preOpenCachedResponse) finish(s *Session, tok string, captureStatus int) {
	if c.body == nil && !c.isParked {
		c.err = errPreOpenNotReusable
		if captureStatus == 0 {
			captureStatus = http.StatusBadGateway
		}
		c.probeStatus = captureStatus
	}
	shouldClose := false
	s.mu.Lock()
	c.finished = true
	if s.stopped {
		shouldClose = true
	} else if c.invalidatedByDirective && !c.isParked {
		// An LL-HLS delivery directive already fetched a fresher manifest while
		// this probe was in flight; mark non-reusable and evict so neither
		// waiting probes nor subsequent plain GETs can regress in sequence.
		c.err = errPreOpenNotReusable
		if s.preOpenCache != nil && s.preOpenCache[tok] == c {
			delete(s.preOpenCache, tok)
		}
	} else if c.err != nil && s.preOpenCache != nil && s.preOpenCache[tok] == c {
		delete(s.preOpenCache, tok)
	} else if c.isParked && (s.preOpenCache == nil || s.preOpenCache[tok] != c) {
		shouldClose = true
	}
	s.mu.Unlock()
	if shouldClose {
		c.close()
	}
	close(c.ready)
}

// BeginPreOpenProbe marks the session so GET requests through handleProxy run
// under session ownership and retain a reusable one-shot response (buffered
// manifest or parked open stream) for the native backend's startup requests.
func (s *Session) BeginPreOpenProbe() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.stopped {
		s.preOpenProbeActive = true
	}
	s.mu.Unlock()
}

// EndPreOpenProbe finishes the pre-open probe phase. In-flight or completed
// entries remain available for playback to take over, and are always closed
// when the session stops if never consumed.
func (s *Session) EndPreOpenProbe() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.preOpenProbeActive = false
	s.mu.Unlock()
}

func (s *Session) isPreOpenProbeActive() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	active := s.preOpenProbeActive && !s.stopped
	s.mu.Unlock()
	return active
}

func isHLSDeliveryDirectiveName(name string) bool {
	return name == "_HLS_msn" || name == "_HLS_part" || name == "_HLS_skip"
}

func hasHLSDeliveryDirectives(query url.Values, rawQuery string) bool {
	if query.Has("_HLS_msn") || query.Has("_HLS_part") || query.Has("_HLS_skip") {
		return true
	}
	if rawQuery == "" {
		return false
	}
	for field := range strings.SplitSeq(rawQuery, "&") {
		if field == "" {
			continue
		}
		key, _, _ := strings.Cut(field, "=")
		if isHLSDeliveryDirectiveName(key) {
			return true
		}
		if name, err := url.QueryUnescape(key); err == nil && isHLSDeliveryDirectiveName(name) {
			return true
		}
		if name, err := url.PathUnescape(key); err == nil && isHLSDeliveryDirectiveName(name) {
			return true
		}
	}
	return false
}

func cloneURLValues(in url.Values) url.Values {
	if len(in) == 0 {
		return nil
	}
	out := make(url.Values, len(in))
	for k, vals := range in {
		out[k] = slices.Clone(vals)
	}
	return out
}

func (c *preOpenCachedResponse) matchesRequestQuery(query url.Values, rawQuery string) bool {
	if c == nil || hasHLSDeliveryDirectives(query, rawQuery) {
		return false
	}
	if rawQuery == c.probedRawQuery {
		return true
	}
	if _, err := url.ParseQuery(rawQuery); err != nil {
		return false
	}
	if _, err := url.ParseQuery(c.probedRawQuery); err != nil {
		return false
	}
	if len(query) != len(c.probedQuery) {
		return false
	}
	for k, vals := range query {
		pVals, ok := c.probedQuery[k]
		if !ok || !slices.Equal(vals, pVals) {
			return false
		}
	}
	return true
}

func (s *Session) isPreOpenManifestRetired(tok string) bool {
	if s == nil || tok == "" {
		return false
	}
	s.mu.Lock()
	_, retired := s.preOpenManifestRetired[tok]
	s.mu.Unlock()
	return retired
}

func (s *Session) claimPreOpenInFlight(tok string, query url.Values, rawQuery string) (*preOpenCachedResponse, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, retired := s.preOpenManifestRetired[tok]; retired {
		return nil, false
	}
	if s.preOpenCache == nil {
		s.preOpenCache = make(map[string]*preOpenCachedResponse, 2)
	}
	if existing := s.preOpenCache[tok]; existing != nil {
		if existing.finished && existing.invalidatedByDirective && !existing.isParked {
			delete(s.preOpenCache, tok)
		} else {
			return existing, false
		}
	}
	entry := &preOpenCachedResponse{
		ready:          make(chan struct{}),
		probedQuery:    cloneURLValues(query),
		probedRawQuery: rawQuery,
		parkedWireLen:  -1,
	}
	if !s.stopped {
		s.preOpenCache[tok] = entry
	}
	return entry, true
}

func (s *Session) retirePreOpenManifestForDirective(ctx context.Context, tok string) {
	if s == nil || tok == "" {
		return
	}
	s.mu.Lock()
	if s.preOpenManifestRetired == nil {
		s.preOpenManifestRetired = make(map[string]struct{}, 2)
	}
	s.preOpenManifestRetired[tok] = struct{}{}
	if entry := s.preOpenCache[tok]; entry != nil {
		entry.invalidatedByDirective = true
		if entry.finished && !entry.isParked {
			delete(s.preOpenCache, tok)
		}
	}
	waitCh := s.preOpenManifestWriterCh[tok]
	s.mu.Unlock()
	if waitCh != nil {
		if ctx == nil {
			<-waitCh
			return
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
		}
	}
}

func (s *Session) retirePreOpenManifestCached(tok string) {
	if s == nil || tok == "" {
		return
	}
	s.mu.Lock()
	if entry := s.preOpenCache[tok]; entry != nil {
		entry.invalidatedByDirective = true
		if entry.finished && !entry.isParked {
			delete(s.preOpenCache, tok)
		}
	}
	s.mu.Unlock()
}

func (s *Session) acquirePreOpenManifestWriterLocked(tok string) func() {
	if s.preOpenManifestWriters == nil {
		s.preOpenManifestWriters = make(map[string]int, 2)
		s.preOpenManifestWriterCh = make(map[string]chan struct{}, 2)
	}
	if s.preOpenManifestWriters[tok] == 0 {
		s.preOpenManifestWriterCh[tok] = make(chan struct{})
	}
	s.preOpenManifestWriters[tok]++
	return func() {
		s.mu.Lock()
		if n := s.preOpenManifestWriters[tok] - 1; n <= 0 {
			delete(s.preOpenManifestWriters, tok)
			if ch := s.preOpenManifestWriterCh[tok]; ch != nil {
				close(ch)
				delete(s.preOpenManifestWriterCh, tok)
			}
		} else {
			s.preOpenManifestWriters[tok] = n
		}
		s.mu.Unlock()
	}
}

// tryBeginPreOpenProbeWrite linearizes writing a buffered manifest probe result
// against retirePreOpenManifestForDirective so a probe cannot check !retired,
// pause, and then write sequence 1 after an LL-HLS directive has returned sequence 2.
func (s *Session) isStopped() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	stopped := s.stopped
	s.mu.Unlock()
	return stopped
}

func (s *Session) tryBeginPreOpenProbeWrite(tok string, c *preOpenCachedResponse) (func(), bool) {
	if s == nil || c == nil {
		return nil, false
	}
	s.mu.Lock()
	if s.stopped || !c.finished {
		s.mu.Unlock()
		return nil, false
	}
	if c.isParked {
		s.mu.Unlock()
		return func() {}, true
	}
	_, retired := s.preOpenManifestRetired[tok]
	if c.invalidatedByDirective || retired {
		s.mu.Unlock()
		return nil, false
	}
	done := s.acquirePreOpenManifestWriterLocked(tok)
	s.mu.Unlock()
	return done, true
}

func (s *Session) peekPreOpenCached(tok string) *preOpenCachedResponse {
	if s == nil || tok == "" {
		return nil
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	if _, retired := s.preOpenManifestRetired[tok]; retired {
		s.mu.Unlock()
		return nil
	}
	entry := s.preOpenCache[tok]
	if entry != nil && entry.finished && !entry.isParked && entry.invalidatedByDirective {
		entry = nil
	}
	s.mu.Unlock()
	return entry
}

func (s *Session) takePreOpenCachedIfMatch(tok string, want *preOpenCachedResponse) bool {
	if s == nil || tok == "" || want == nil {
		return false
	}
	s.mu.Lock()
	matched := s.preOpenCache != nil && s.preOpenCache[tok] == want
	if matched {
		delete(s.preOpenCache, tok)
	}
	s.mu.Unlock()
	return matched
}

func (s *Session) discardPreOpenCached(tok string, want *preOpenCachedResponse) {
	if s.takePreOpenCachedIfMatch(tok, want) {
		want.close()
	}
}

func (s *Session) writePreOpenProbeResult(w http.ResponseWriter, entry *preOpenCachedResponse) {
	if entry == nil || entry.err != nil {
		status := http.StatusBadGateway
		if entry != nil && entry.probeStatus != 0 {
			status = entry.probeStatus
		}
		w.WriteHeader(status)
		return
	}
	if !entry.isParked {
		for k, vals := range entry.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		extendRelayWriteDeadline(w)
		status := entry.statusCode
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write(entry.body)
		return
	}
	for k, vals := range entry.probeHeader {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	entry.mu.Lock()
	prefix := append([]byte(nil), entry.parkedPrefix...)
	entry.mu.Unlock()
	// probeHeader was frozen while the parked prefix was still the sniffed
	// slice, but a concurrent range request can drive runSpool to append more
	// bytes while parked. net/http truncates a body that exceeds the declared
	// Content-Length (http.ErrContentLength), so the length must track the
	// snapshot actually written.
	w.Header().Set("Content-Length", strconv.Itoa(len(prefix)))
	extendRelayWriteDeadline(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(prefix)
}

// requestConnectionNominates reports whether the HTTP request's own Connection
// header nominates headerName as hop-by-hop.
func requestConnectionNominates(req *http.Request, headerName string) bool {
	if req == nil {
		return false
	}
	for _, raw := range req.Header.Values("Connection") {
		for token := range strings.SplitSeq(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(token), headerName) {
				return true
			}
		}
	}
	return false
}

// preOpenIfRangeMatches validates an HTTP If-Range validator against the parked
// representation's ETag or Last-Modified per RFC 9110 §13.1.5 and §8.8.2.2.
// When absent it returns true; weak ETags, unparseable dates, Last-Modified
// values not proven strong by origin Date (Date - Last-Modified >= 60s), and
// mismatched validators return false so the caller ignores Range and serves
// the full 200 representation.
func preOpenIfRangeMatches(ifRange string, hdr http.Header, originDate string) bool {
	ifRange = strings.TrimSpace(ifRange)
	if ifRange == "" {
		return true
	}
	if strings.HasPrefix(ifRange, "\"") {
		etag := strings.TrimSpace(hdr.Get("ETag"))
		return strings.HasPrefix(etag, "\"") && etag == ifRange
	}
	if strings.HasPrefix(ifRange, "W/") || strings.HasPrefix(ifRange, "w/") {
		return false
	}
	tIf, err1 := http.ParseTime(ifRange)
	if err1 != nil {
		return false
	}
	tLM, err2 := http.ParseTime(strings.TrimSpace(hdr.Get("Last-Modified")))
	if err2 != nil {
		return false
	}
	tDate, err3 := http.ParseTime(strings.TrimSpace(originDate))
	if err3 != nil {
		return false
	}
	// RFC 9110 §8.8.2.2: a Last-Modified value is only a strong validator when
	// the origin Date is at least 60 seconds after Last-Modified.
	if tDate.Sub(tLM) < 60*time.Second {
		return false
	}
	return tIf.Equal(tLM)
}

// parsePreOpenByteRange parses a single HTTP byte range ("bytes=start-end" or
// "bytes=start-"). Multi-range and suffix ranges return ok=false.
func parsePreOpenByteRange(rng string) (start, end int64, hasEnd, ok bool) {
	rng = strings.TrimSpace(rng)
	if !strings.HasPrefix(strings.ToLower(rng), "bytes=") {
		return 0, 0, false, false
	}
	spec := strings.TrimSpace(rng[len("bytes="):])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, false, false
	}
	lo, hi, found := strings.Cut(spec, "-")
	if !found || lo == "" {
		return 0, 0, false, false
	}
	sv, err := strconv.ParseInt(strings.TrimSpace(lo), 10, 64)
	if err != nil || sv < 0 {
		return 0, 0, false, false
	}
	hi = strings.TrimSpace(hi)
	if hi == "" {
		return sv, 0, false, true
	}
	ev, err := strconv.ParseInt(hi, 10, 64)
	if err != nil || ev < sv {
		return 0, 0, false, false
	}
	return sv, ev, true, true
}

func (s *Session) servePreOpenCached(w http.ResponseWriter, req *http.Request, tok, rng, ifRange string, cached *preOpenCachedResponse) bool {
	if cached == nil {
		return false
	}
	// Buffered HLS/DASH manifests: always reuse for startup Range probes
	// (returning 200 OK full manifest, matching handleProxy's withoutRange
	// manifest contract). Keep the entry for one follow-up unranged GET if the
	// first request was a bounded startup probe range (e.g. bytes=0-1).
	if !cached.isParked {
		isBoundedProbeRange := false
		if _, _, hasEnd, ok := parsePreOpenByteRange(rng); ok && hasEnd {
			isBoundedProbeRange = true
		}
		var finishWrite func()
		s.mu.Lock()
		_, retired := s.preOpenManifestRetired[tok]
		if !s.stopped && s.preOpenCache != nil && s.preOpenCache[tok] == cached && !cached.invalidatedByDirective && !retired {
			finishWrite = s.acquirePreOpenManifestWriterLocked(tok)
			if isBoundedProbeRange && cached.manifestUse == 0 {
				cached.manifestUse++
			} else {
				delete(s.preOpenCache, tok)
			}
		}
		s.mu.Unlock()
		if finishWrite == nil {
			return false
		}
		defer finishWrite()
		for k, vals := range cached.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		extendRelayWriteDeadline(w)
		status := cached.statusCode
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write(cached.body)
		return true
	}

	// Parked media stream: support bounded startup Range probes (such as
	// bytes=0-1) from the retained prefix / bounded 64 KiB spool WITHOUT
	// consuming the parked stream so the follow-up full GET still starts at byte 0.
	// Per RFC 9110 §13.1.5, when If-Range does not match the parked
	// representation's validator, ignore Range and serve the full 200 response.
	ifRangeMatches := preOpenIfRangeMatches(ifRange, cached.parkedHeader, cached.parkedOriginDate)
	if rng != "" && !strings.EqualFold(rng, "bytes=0-") && ifRangeMatches {
		start, end, hasEnd, ok := parsePreOpenByteRange(rng)
		if ok && hasEnd && end < maxPreOpenRangeSpool {
			slice, hdr, totalLen, served := cached.serveSpoolRange(req.Context(), start, end)
			if served {
				for k, vals := range hdr {
					for _, v := range vals {
						w.Header().Add(k, v)
					}
				}
				w.Header().Del("Content-Length")
				w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
				totalStr := "*"
				if totalLen > 0 {
					totalStr = strconv.FormatInt(totalLen, 10)
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", start, start+int64(len(slice))-1, totalStr))
				extendRelayWriteDeadline(w)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(slice)
				return true
			}
			// If ownership already moved to a full GET or the range request was
			// canceled, do NOT discard the entry (full GET owns it, or a follow-up
			// full GET still needs the saved prefix and parked stream).
			if req.Context().Err() != nil {
				return true
			}
			cached.mu.Lock()
			alreadyClaimed := cached.claimed || cached.closed
			cached.mu.Unlock()
			if alreadyClaimed {
				return false
			}
		}
		s.discardPreOpenCached(tok, cached)
		return false
	}

	// Atomically claim ownership for the full playback GET (preventing any
	// concurrent range handler from reading from the transferred stream).
	// If an earlier spool read already errored (e.g. origin timed out after a
	// canceled range), discard the broken entry so playback falls back to a
	// fresh upstream GET instead of committing a truncated 200.
	var (
		prefix       []byte
		eof          bool
		cancelUp     context.CancelFunc
		claimed      bool
		shouldClose  bool
	)
	s.mu.Lock()
	if s.preOpenCache != nil && s.preOpenCache[tok] == cached {
		cached.mu.Lock()
		var body io.Reader
		if cached.parkedResp != nil {
			body = cached.parkedResp.Body
		}
		if cached.parkedEOF && cached.isShortEOFLocked(body) {
			cached.spoolErr = io.ErrUnexpectedEOF
		}
		if cached.spoolErr != nil {
			delete(s.preOpenCache, tok)
			shouldClose = true
		} else if !cached.claimed && !cached.closed && cached.parkedResp != nil {
			cached.claimed = true
			delete(s.preOpenCache, tok)
			prefix = append([]byte(nil), cached.parkedPrefix...)
			eof = cached.parkedEOF
			cancelUp = cached.parkedCancel
			cached.broadcastLocked()
			claimed = true
		}
		cached.mu.Unlock()
	}
	s.mu.Unlock()
	if shouldClose {
		cached.close()
	}
	if !claimed {
		return false
	}
	defer cached.close()

	// Tie the parked upstream request's lifetime to playback's HTTP request once
	// playback takes ownership, so disconnecting playback cancels a stalled origin.
	if cancelUp != nil && req != nil {
		stopWatch := context.AfterFunc(req.Context(), cancelUp)
		defer stopWatch()
	}

	// For bounded responses (either fixed decoded Content-Length or fixed wire
	// Content-Length before gzip decoding) with an in-flight spool read from an
	// earlier canceled range, wait for that single read to settle BEFORE
	// committing 200 headers so a dropped upstream can fall back to a fresh GET.
	if cached.parkedContentLength >= 0 || cached.parkedWireLen >= 0 {
		for {
			cached.mu.Lock()
			spoolDone := !cached.spooling
			sErr := cached.spoolErr
			var waitCh <-chan struct{}
			if !spoolDone {
				waitCh = cached.notifyChanLocked()
			} else {
				prefix = append([]byte(nil), cached.parkedPrefix...)
				eof = cached.parkedEOF
			}
			cached.mu.Unlock()
			if spoolDone {
				if sErr != nil {
					return false
				}
				break
			}
			select {
			case <-waitCh:
			case <-req.Context().Done():
				return true
			}
		}
	}

	// Immediately commit immutable headers and flush the already-saved prefix
	// without blocking on any in-flight spool read left behind by a canceled range.
	for k, vals := range cached.parkedHeader {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	cw := countingResponseWriter{ResponseWriter: w, session: s}
	cw.initClock()
	defer cw.flush()
	status := cached.parkedStatus
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	flusher, _ := w.(http.Flusher)
	sent := 0
	if len(prefix) > 0 {
		if _, wErr := cw.Write(prefix); wErr != nil {
			return true
		}
		sent = len(prefix)
	}
	if flusher != nil {
		flusher.Flush()
	}
	if eof {
		return true
	}

	// If a canceled range request still has the single-owner runSpool read in
	// flight, wait cleanly for it to exit while flushing any new bytes it reads
	// so resp.Body is never read concurrently and zero bytes are dropped.
	var resp *http.Response
	for {
		cached.mu.Lock()
		var more []byte
		if len(cached.parkedPrefix) > sent {
			more = append([]byte(nil), cached.parkedPrefix[sent:]...)
			sent = len(cached.parkedPrefix)
		}
		spoolDone := !cached.spooling
		eofNow := cached.parkedEOF
		sErr := cached.spoolErr
		if spoolDone {
			resp = cached.parkedResp
		}
		var waitCh <-chan struct{}
		if !spoolDone {
			waitCh = cached.notifyChanLocked()
		}
		cached.mu.Unlock()

		if len(more) > 0 {
			if _, wErr := cw.Write(more); wErr != nil {
				return true
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if eofNow {
			return true
		}
		if spoolDone {
			if sErr != nil {
				panic(http.ErrAbortHandler)
			}
			break
		}
		select {
		case <-waitCh:
		case <-req.Context().Done():
			return true
		}
	}
	if resp == nil {
		return true
	}

	bufp := relayCopyBufPool.Get().(*[32 << 10]byte)
	defer relayCopyBufPool.Put(bufp)
	buf := bufp[:]
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			sent += n
			if _, wErr := cw.Write(buf[:n]); wErr != nil {
				return true
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rErr == io.EOF {
			if cached.parkedContentLength >= 0 && int64(sent) < cached.parkedContentLength {
				panic(http.ErrAbortHandler)
			}
			if cached.parkedWireLen >= 0 {
				if wireRead, ok := netx.WireBytesRead(resp.Body); ok && wireRead < cached.parkedWireLen {
					panic(http.ErrAbortHandler)
				}
			}
			return true
		}
		if rErr != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

func (c *preOpenCachedResponse) serveSpoolRange(ctx context.Context, start, end int64) (slice []byte, hdr http.Header, totalLen int64, ok bool) {
	need := int(end + 1)
	for {
		c.mu.Lock()
		if c.claimed || c.closed || c.parkedResp == nil {
			c.mu.Unlock()
			return nil, nil, -1, false
		}
		if c.parkedEOF && c.isShortEOFLocked(c.parkedResp.Body) {
			c.spoolErr = io.ErrUnexpectedEOF
			c.parkedEOF = false
		}
		if c.spoolErr != nil {
			c.mu.Unlock()
			return nil, nil, -1, false
		}
		if len(c.parkedPrefix) >= need || c.parkedEOF {
			if int(start) >= len(c.parkedPrefix) {
				c.mu.Unlock()
				return nil, nil, -1, false
			}
			hi := min(need, len(c.parkedPrefix))
			slice = append([]byte(nil), c.parkedPrefix[start:hi]...)
			hdr = c.parkedHeader.Clone()
			totalLen = c.parkedContentLength
			if totalLen < 0 && c.parkedEOF {
				totalLen = int64(len(c.parkedPrefix))
			}
			c.mu.Unlock()
			return slice, hdr, totalLen, true
		}
		if need > c.spoolTarget {
			c.spoolTarget = need
		}
		if !c.spooling {
			c.spooling = true
			body := c.parkedResp.Body
			go c.runSpool(body)
		}
		waitCh := c.notifyChanLocked()
		c.mu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, nil, -1, false
		}
	}
}

// runSpool is the sole reader of body while c.spooling is true. It reads
// without holding c.mu so range cancellation never blocks a follow-up full GET,
// and exits as soon as spoolTarget is reached or a full GET claims ownership.
func (c *preOpenCachedResponse) runSpool(body io.ReadCloser) {
	defer func() {
		if rec := recover(); rec != nil {
			c.mu.Lock()
			c.spoolErr = fmt.Errorf("pre-open spool panic: %v", rec)
			c.spooling = false
			c.closed = true
			toClose := c.parkedResp
			c.parkedResp = nil
			cancel := c.parkedCancel
			c.parkedCancel = nil
			c.broadcastLocked()
			c.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			if toClose != nil && toClose.Body != nil {
				safeCloseBody(toClose.Body)
			} else {
				safeCloseBody(body)
			}
		}
	}()
	var buf [4096]byte
	for {
		c.mu.Lock()
		if c.closed || c.claimed || c.parkedEOF || len(c.parkedPrefix) >= c.spoolTarget {
			c.spooling = false
			var toClose *http.Response
			if c.closed && c.parkedResp != nil {
				toClose = c.parkedResp
				c.parkedResp = nil
			}
			c.broadcastLocked()
			c.mu.Unlock()
			if toClose != nil && toClose.Body != nil {
				safeCloseBody(toClose.Body)
			}
			return
		}
		want := min(len(buf), c.spoolTarget-len(c.parkedPrefix))
		c.mu.Unlock()

		n, err := body.Read(buf[:want])
		c.mu.Lock()
		if n > 0 {
			c.parkedPrefix = append(c.parkedPrefix, buf[:n]...)
		}
		if err == io.EOF {
			if c.isShortEOFLocked(body) {
				c.spoolErr = io.ErrUnexpectedEOF
			} else {
				c.parkedEOF = true
			}
		} else if err != nil {
			c.spoolErr = err
		}
		if err != nil || c.closed || c.claimed || len(c.parkedPrefix) >= c.spoolTarget {
			c.spooling = false
			var toClose *http.Response
			if c.closed && c.parkedResp != nil {
				toClose = c.parkedResp
				c.parkedResp = nil
			}
			c.broadcastLocked()
			c.mu.Unlock()
			if toClose != nil && toClose.Body != nil {
				safeCloseBody(toClose.Body)
			}
			return
		}
		c.broadcastLocked()
		c.mu.Unlock()
	}
}
