package player

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"

	"kankan/internal/netx"
	"kankan/internal/parser/m3u"
	"kankan/internal/preview"
	"kankan/internal/source"
)

// TrackItem describes an audio or subtitle track probed from a media stream.
type TrackItem struct {
	Index         int
	Language      string
	Title         string
	Codec         string
	Channels      int
	ChannelLayout string
	SampleRate    int
}

// DisplayName formats a human-readable track label for the player track menus.
func (t TrackItem) DisplayName(kind string) string {
	var parts []string
	if strings.TrimSpace(t.Title) != "" {
		parts = append(parts, strings.TrimSpace(t.Title))
	}
	if strings.TrimSpace(t.Language) != "" && !strings.EqualFold(t.Language, "und") {
		parts = append(parts, strings.ToUpper(strings.TrimSpace(t.Language)))
	}
	if strings.TrimSpace(t.Codec) != "" {
		parts = append(parts, strings.ToUpper(strings.TrimSpace(t.Codec)))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%s #%d", kind, t.Index+1)
	}
	return strings.Join(parts, " · ")
}

// StreamMetrics holds real-time telemetry for the Channel Info drawer (APTV Ch. 6.5 & 7.3).
type StreamMetrics struct {
	BytesRead       int64
	BytesPerSec     float64
	Width           int
	Height          int
	FPS             float64
	VideoBitrate    int64
	VideoCodec      string
	AudioCodec      string
	AudioLayout     string
	AudioChannels   int
	AudioSampleRate int
	AudioTracks     []TrackItem
	SubtitleTracks  []TrackItem
	RelayMode       string // "direct", "hls-proxy", "ffmpeg-hls"
	HardwareDecode  bool
}

// FormatNetworkSpeed formats bytes/sec matching APTV's formatNetworkSpeed (Ch. 6.5).
func FormatNetworkSpeed(bps float64) string {
	switch {
	case bps <= 0:
		return "-- KB/s"
	case bps >= 1024*1024:
		return fmt.Sprintf("%.2f MB/s", bps/(1024*1024))
	case bps >= 1024:
		return fmt.Sprintf("%.1f KB/s", bps/1024)
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}

// FormatVideoBitrate formats bits/sec matching APTV's formatVideoBitrate (Ch. 6.5).
func FormatVideoBitrate(bps int64) string {
	switch {
	case bps <= 0:
		return "-- Mbps"
	case bps >= 1_000_000:
		return fmt.Sprintf("%.2f Mbps", float64(bps)/1_000_000)
	default:
		return fmt.Sprintf("%.0f Kbps", float64(bps)/1_000)
	}
}

// StreamOptions configures how a stream is relayed or transmuxed for playback / enhanced cast.
type StreamOptions struct {
	URL                   string
	Headers               map[string]string
	UserAgent             string
	Referer               string
	ProxyURL              string
	DisableSystemProxy    bool
	AllowLocalFile        bool
	PreferredDPI          PreferredDPI
	HLSPreselect          bool
	HardwareDecode        bool
	AutoDeinterlace       bool
	QualityEnhance        bool
	FrameInterp           bool
	TranscodeVideo        bool
	UseFMP4HLS            bool
	CopyVideoCodec        string
	DeinterlaceDoubleRate bool
	RTSPRedirect          bool
	RTSPOverTCP           bool
	FusionAudioURL        string
	FusionAudioOffsetMs   int
	AudioDelayMs          int
	AudioTrackIndex       int
	ExplicitAudioTrack    bool
	IsFinite              bool
	ForceTransmux         bool
	BindLAN               bool
	SecondOpen            bool
	MiniBufferTimeSec     int
	OptimizeMulticast     bool
	Timeout               time.Duration
	HTTPClient            *http.Client
	FFmpegPath            string
	FFprobePath           string
	disableHTTPSeeking    bool
	probedLiveMP4         bool
	cacheHTTPInput        bool
}

func (opts StreamOptions) usesVideoFilters() bool {
	return opts.AutoDeinterlace || opts.QualityEnhance || opts.FrameInterp
}

type speedSample struct {
	at    time.Time
	bytes int64
}

// Session represents one active relayed or FFmpeg-transmuxed playback stream.
type Session struct {
	ID            string
	LocalURL      string
	OriginalURL   string
	RelayMode     string // "hls-proxy" or "ffmpeg-hls"
	SkippedReason string
	AudioOnly     bool

	client         *http.Client
	blockingClient *http.Client
	headers        map[string]string
	ua             string
	jar            *originScopedCookieJar
	miniMasterBody string
	origOrigin     string // canonical scheme://host:port of configured source URL for credential headers
	allowed        source.HLSProxyTargets

	// Session cancellation & FFmpeg transmux state.
	sessCtx           context.Context
	tempDir           string
	isFinite          bool
	cancel            context.CancelFunc
	cmdDone           chan struct{}
	cleanupProxy      func()
	upstreamSess      *Session
	audioUpstreamSess *Session

	mu        sync.Mutex
	totalRead atomic.Int64
	samples   []speedSample
	stopped        bool
	hasKnownLength bool
	exited         bool
	endListWritten bool
	exitErr        error
	onStop         func()
}

var errLiveFFmpegEOF = errors.New("直播流已结束 (EOF)")

// ExitErr reports an FFmpeg process failure, including post-start failures and
// live clean EOFs that exited without closing the playlist with #EXT-X-ENDLIST.
func (s *Session) ExitErr() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exitErr != nil {
		return s.exitErr
	}
	if s.exited && !s.stopped && !s.isFinite && !s.endListWritten {
		return errLiveFFmpegEOF
	}
	return nil
}

// LiveEOFAfterEndList reports that a live (unknown-length) FFmpeg process exited cleanly
// after writing #EXT-X-ENDLIST, so the player should fail over once buffered segments finish.
func (s *Session) LiveEOFAfterEndList() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited && s.exitErr == nil && !s.stopped && !s.isFinite && !s.hasKnownLength && s.endListWritten
}

func (s *Session) recordBytes(n int64) {
	if n <= 0 {
		return
	}
	s.totalRead.Add(n)
	now := time.Now()
	s.mu.Lock()
	s.samples = append(s.samples, speedSample{at: now, bytes: n})
	cutoff := now.Add(-3 * time.Second)
	trim := 0
	for trim < len(s.samples) && s.samples[trim].at.Before(cutoff) {
		trim++
	}
	if trim > 0 {
		s.samples = append([]speedSample(nil), s.samples[trim:]...)
	}
	s.mu.Unlock()
}

// BytesPerSecond returns the sliding-window live throughput in bytes/sec.
func (s *Session) BytesPerSecond() float64 {
	if s == nil {
		return 0
	}
	now := time.Now()
	cutoff := now.Add(-3 * time.Second)
	s.mu.Lock()
	defer s.mu.Unlock()
	var sum int64
	var earliest time.Time
	for _, sm := range s.samples {
		if sm.at.Before(cutoff) {
			continue
		}
		sum += sm.bytes
		if earliest.IsZero() || sm.at.Before(earliest) {
			earliest = sm.at
		}
	}
	if sum == 0 {
		return 0
	}
	dur := now.Sub(earliest).Seconds()
	if dur < 0.35 {
		dur = 0.35
	}
	return float64(sum) / dur
}

// TotalBytes returns cumulative bytes streamed through this relay session.
func (s *Session) TotalBytes() int64 {
	if s == nil {
		return 0
	}
	return s.totalRead.Load()
}

// Stop terminates any background FFmpeg process, SOCKS bridge, temp directory, and unregisters the session.
func (s *Session) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	cancel := s.cancel
	done := s.cmdDone
	tempDir := s.tempDir
	cleanupProxy := s.cleanupProxy
	upstreamSess := s.upstreamSess
	audioUpstreamSess := s.audioUpstreamSess
	onStop := s.onStop
	s.mu.Unlock()

	if onStop != nil {
		onStop()
	}
	if cancel != nil {
		cancel()
	}
	s.allowed.Clear()
	if upstreamSess != nil {
		upstreamSess.Stop()
	}
	if audioUpstreamSess != nil {
		audioUpstreamSess.Stop()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(ffmpegWaitDelay):
		}
	}
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
	if s.blockingClient != nil && s.blockingClient != s.client {
		s.blockingClient.CloseIdleConnections()
	}
	if cleanupProxy != nil {
		cleanupProxy()
	}
	if tempDir != "" {
		_ = os.RemoveAll(tempDir)
	}
}

var relayLocalLANIPv4 = netx.LocalLANIPv4

// RelayServer hosts local HTTP/HLS proxy sessions (127.0.0.1 for playback, or 0.0.0.0 for LAN Enhanced Cast).
type RelayServer struct {
	bindLAN bool

	mu        sync.RWMutex
	ln        net.Listener
	srv       *http.Server
	srvCtx    context.Context
	srvCancel context.CancelFunc
	epoch     uint64
	port      int
	lastLANIP string
	baseAddr  string // host:port advertised to clients
	sessions  map[string]*Session
}

// NewRelayServer creates a new RelayServer. If bindLAN is true, listens on 0.0.0.0:0 for LAN TV access.
func NewRelayServer(bindLAN bool) *RelayServer {
	return &RelayServer{
		bindLAN:  bindLAN,
		sessions: make(map[string]*Session),
	}
}

func (r *RelayServer) pickLANHostLocked(probed string) string {
	if parsed := net.ParseIP(probed); parsed != nil {
		if v4 := parsed.To4(); v4 != nil && !v4.IsLoopback() && !v4.IsUnspecified() {
			host := v4.String()
			r.lastLANIP = host
			return host
		}
	}
	if r.lastLANIP != "" {
		return r.lastLANIP
	}
	return "127.0.0.1"
}

func (r *RelayServer) ensureStarted() (string, uint64, context.Context, error) {
	var probedLANIP string
	if r.bindLAN {
		probedLANIP = strings.TrimSpace(relayLocalLANIPv4())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.srv != nil {
		if r.bindLAN {
			host := r.pickLANHostLocked(probedLANIP)
			r.baseAddr = net.JoinHostPort(host, strconv.Itoa(r.port))
		}
		return r.baseAddr, r.epoch, r.srvCtx, nil
	}
	bindAddr := "127.0.0.1:0"
	if r.bindLAN {
		bindAddr = "0.0.0.0:0"
	}
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return "", 0, nil, fmt.Errorf("启动本地流媒体中继服务失败：%w", err)
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	host := "127.0.0.1"
	if r.bindLAN {
		host = r.pickLANHostLocked(probedLANIP)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	r.epoch++
	r.ln = ln
	r.port = tcpAddr.Port
	r.baseAddr = net.JoinHostPort(host, strconv.Itoa(tcpAddr.Port))
	r.srvCtx = srvCtx
	r.srvCancel = srvCancel
	mux := http.NewServeMux()
	mux.HandleFunc("/proxy/", r.handleProxy)
	mux.HandleFunc("/hls/", r.handleLocalHLS)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	r.srv = srv
	go func(s *http.Server, l net.Listener) {
		_ = s.Serve(l)
	}(srv, ln)
	return r.baseAddr, r.epoch, srvCtx, nil
}

// Close shuts down the relay HTTP server and all active sessions.
func (r *RelayServer) Close() error {
	r.mu.Lock()
	r.epoch++
	srv := r.srv
	srvCancel := r.srvCancel
	r.srv = nil
	r.ln = nil
	r.port = 0
	r.lastLANIP = ""
	r.baseAddr = ""
	r.srvCtx = nil
	r.srvCancel = nil
	active := make([]*Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		active = append(active, s)
	}
	clear(r.sessions)
	r.mu.Unlock()

	if srvCancel != nil {
		srvCancel()
	}
	for _, s := range active {
		s.Stop()
	}
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return srv.Shutdown(ctx)
	}
	return nil
}

// NeedsFFmpegTransmux reports whether the stream URL or options require local FFmpeg HLS transmuxing
// for native GPU AVPlayer / Media Foundation playback.
func NeedsFFmpegTransmux(opts StreamOptions) bool {
	if opts.ForceTransmux || strings.TrimSpace(opts.FusionAudioURL) != "" || opts.usesVideoFilters() || opts.TranscodeVideo || opts.AudioDelayMs != 0 || opts.AudioTrackIndex > 0 || opts.ExplicitAudioTrack {
		return true
	}
	raw := trimRemoteRelayInput(opts.URL)
	if opts.AllowLocalFile && raw != "" && isLocalRelayInput(raw) {
		return true
	}
	if !isLocalRelayInput(raw) {
		lower := strings.ToLower(raw)
		switch {
		case strings.HasPrefix(lower, "rtsp://"),
			strings.HasPrefix(lower, "rtsps://"),
			strings.HasPrefix(lower, "rtmp://"),
			strings.HasPrefix(lower, "rtmps://"),
			strings.HasPrefix(lower, "rtp://"),
			strings.HasPrefix(lower, "udp://"),
			strings.HasPrefix(lower, "mms://"),
			strings.HasPrefix(lower, "mmsh://"):
			return true
		}
	}
	switch ext := strings.ToLower(relayInputExtension(raw)); ext {
	case ".ts", ".mkv", ".webm":
		return true
	default:
		return isLegacyVideoExtension(ext)
	}
}

func isLegacyVideoExtension(ext string) bool {
	switch ext {
	case ".avi", ".rm", ".rmvb", ".flv", ".wmv", ".asf", ".ogv":
		return true
	default:
		return false
	}
}

// StartHTTPProxySession starts a pure same-origin HTTP/HLS proxy session (explicitly bypassing
// FFmpeg transmuxing), useful for securely proxying credentialed HTTP inputs to FFmpeg/FFprobe.
func (r *RelayServer) StartHTTPProxySession(ctx context.Context, opts StreamOptions) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	baseAddr, startEpoch, srvCtx, err := r.ensureStarted()
	if err != nil {
		return nil, err
	}
	startCtx, cancelStart := context.WithCancel(ctx)
	defer cancelStart()
	if srvCtx != nil {
		stopCancel := context.AfterFunc(srvCtx, cancelStart)
		defer stopCancel()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	opts.URL = strings.TrimSpace(opts.URL)
	if opts.URL == "" {
		return nil, errors.New("播放地址为空")
	}
	return r.startHTTPProxySession(startCtx, baseAddr, startEpoch, opts, "")
}

// StartSession prepares a local playback URL (either HTTP/HLS proxy or FFmpeg local HLS transmuxer).
func (r *RelayServer) StartSession(ctx context.Context, opts StreamOptions) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	baseAddr, startEpoch, srvCtx, err := r.ensureStarted()
	if err != nil {
		return nil, err
	}
	startCtx, cancelStart := context.WithCancel(ctx)
	defer cancelStart()
	if srvCtx != nil {
		stopCancel := context.AfterFunc(srvCtx, cancelStart)
		defer stopCancel()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	opts.URL = trimRemoteRelayInput(opts.URL)
	opts.FusionAudioURL = trimRemoteRelayInput(opts.FusionAudioURL)
	if err := validateRelayInput(opts.URL, opts.ProxyURL, opts.AllowLocalFile); err != nil {
		return nil, err
	}
	if opts.FusionAudioURL != "" {
		if err := validateRelayInput(opts.FusionAudioURL, opts.ProxyURL, opts.AllowLocalFile); err != nil {
			return nil, fmt.Errorf("融合音频：%w", err)
		}
	}

	// Optional RTSP 302 redirect detection (APTV Ch. 6.7).
	if opts.RTSPRedirect && strings.HasPrefix(strings.ToLower(opts.URL), "rtsp://") {
		if redir, rErr := DetectRTSPRedirect(startCtx, opts.URL, opts.UserAgent); rErr == nil && redir != "" {
			if m3u.IsSupportedStreamURL(redir) {
				opts.URL = redir
			}
		}
	}

	if NeedsFFmpegTransmux(opts) {
		return r.startFFmpegHLSSession(startCtx, baseAddr, startEpoch, opts)
	}
	proxyExt := ""
	audioOnlyProxy := false
	if isHTTPRelayInput(opts.URL) {
		ext := strings.ToLower(relayInputExtension(opts.URL))
		nativeHLS := isLikelyHLSURL(opts.URL)
		hintedHEVCHLS := runtime.GOOS == "darwin" && nativeHLS && hasHEVCURLHint(opts.URL)
		if (!nativeHLS && !isNativeMP4Extension(ext)) || hintedHEVCHLS {
			probe := probeHTTPMedia(startCtx, opts)
			audioOnlyProxy = probe.audioOnly
			if probe.isPlaylist {
				if runtime.GOOS == "darwin" && probe.hevcHint {
					return r.startFFmpegHLSSessionWithProbe(startCtx, baseAddr, startEpoch, opts, &probe)
				}
			} else if probe.needsFFmpeg || probe.transcodeVideo || probe.unknownMP4Codec {
				return r.startFFmpegHLSSessionWithProbe(startCtx, baseAddr, startEpoch, opts, &probe)
			} else if probe.isMP4 {
				proxyExt = ".mp4"
				opts.HLSPreselect = false
			}
		}
	}
	sess, err := r.startHTTPProxySession(startCtx, baseAddr, startEpoch, opts, proxyExt)
	if err == nil && sess != nil && audioOnlyProxy {
		sess.AudioOnly = true
	}
	return sess, err
}

func validateRelayInput(rawURL, proxyURL string, allowLocalFile bool) error {
	if strings.TrimSpace(rawURL) == "" {
		return errors.New("播放地址为空")
	}
	if isLocalRelayInput(rawURL) {
		if !allowLocalFile {
			return errors.New("非本地文件播放路径禁止访问本地文件地址")
		}
		_, err := normalizeFFmpegInput(rawURL)
		return err
	}
	if !m3u.IsSupportedStreamURL(rawURL) {
		return errors.New("不支持的流媒体协议或地址格式")
	}
	if p := strings.TrimSpace(proxyURL); p != "" && !isHTTPRelayInput(rawURL) {
		if _, err := source.ParseProxyURL("", p); err != nil {
			return fmt.Errorf("代理配置无效：%w", err)
		}
		return errors.New("代理设置不支持非 HTTP/HTTPS 协议流（禁止回退直连）")
	}
	return nil
}

func hasWindowsDrivePrefix(raw string) bool {
	return len(raw) >= 2 && raw[1] == ':' &&
		(raw[0] >= 'A' && raw[0] <= 'Z' || raw[0] >= 'a' && raw[0] <= 'z')
}

func isWindowsPath(raw string) bool {
	return hasWindowsDrivePrefix(raw) || strings.HasPrefix(raw, `\\`) || strings.HasPrefix(raw, "//")
}

func isFileURI(raw string) bool {
	const prefix = "file://"
	return len(raw) >= len(prefix) && strings.EqualFold(raw[:len(prefix)], prefix)
}

func isLocalRelayInput(raw string) bool {
	return isWindowsPath(raw) || isFileURI(raw) || !strings.Contains(raw, "://")
}

func trimRemoteRelayInput(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !isLocalRelayInput(trimmed) {
		return trimmed
	}
	return raw
}

func normalizeFFmpegInput(raw string) (string, error) {
	if isFileURI(raw) {
		return fileURIPath(raw, runtime.GOOS == "windows")
	}
	return raw, nil
}

func fileURIPath(raw string, windows bool) (string, error) {
	tail := raw[len("file://"):]
	// Accept legacy drive and UNC paths written directly after file://.
	head, _, _ := strings.Cut(tail, "/")
	decodedHead, _ := url.PathUnescape(head)
	switch {
	case strings.HasPrefix(strings.TrimPrefix(tail, "/"), `\\`):
		tail = strings.ReplaceAll(strings.TrimPrefix(tail, "/"), `\`, "/")
	case isWindowsPath(decodedHead):
		tail = "/" + tail
	}
	// In an extended Windows path the question mark belongs to the path prefix.
	if rest, ok := strings.CutPrefix(tail, "//?/"); ok {
		tail = "//%3F/" + rest
	}
	u, err := url.Parse("file://" + tail)
	if err != nil || u.Path == "" || u.User != nil {
		return "", errors.New("无效的本地文件地址")
	}
	p := u.Path
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		p = "//" + u.Host + p
	} else if windows && strings.HasPrefix(p, "/") {
		withoutSlash := p[1:]
		if isWindowsPath(withoutSlash) {
			p = withoutSlash
		}
	}
	if windows {
		p = strings.ReplaceAll(p, "/", `\`)
	}
	return p, nil
}

func relayInputExtension(raw string) string {
	if isLocalRelayInput(raw) {
		p, _ := normalizeFFmpegInput(raw)
		if isWindowsPath(p) {
			p = strings.ReplaceAll(p, `\`, "/")
		}
		return strings.TrimSpace(filepath.Ext(p))
	}
	if u, err := url.Parse(raw); err == nil {
		return path.Ext(u.Path)
	}
	return ""
}

func isHTTPRelayInput(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func newSessionID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Session) registerAllowedURL(absURL string) string {
	return s.allowed.Register(absURL, source.HLSVariables{})
}

func (s *Session) lookupAllowedURL(tok string) (string, bool) {
	u, _, ok := s.allowed.Lookup(tok)
	return u, ok
}

func applyStartupHeaderTimeout(tr *http.Transport, timeout time.Duration) {
	if tr == nil || timeout <= 0 {
		return
	}
	tr.ResponseHeaderTimeout = timeout
	if timeout < 10*time.Second {
		tr.TLSHandshakeTimeout = timeout
	}
	baseDial := tr.DialContext
	if baseDial == nil {
		baseDial = (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext
	}
	tr.DialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		dCtx, cancel := context.WithTimeout(dialCtx, timeout)
		defer cancel()
		return baseDial(dCtx, network, addr)
	}
}

func buildStreamHTTPClient(opts StreamOptions) (*http.Client, error) {
	if opts.HTTPClient != nil && strings.TrimSpace(opts.ProxyURL) == "" {
		cp := *opts.HTTPClient
		// Active media streams must not be truncated by a whole-request HTTP client Timeout,
		// while initial connection and response headers MUST honor opts.Timeout.
		cp.Timeout = 0
		if baseTr, ok := cp.Transport.(*http.Transport); ok && baseTr != nil {
			tr := baseTr.Clone()
			if opts.DisableSystemProxy {
				tr.Proxy = nil
			}
			applyStartupHeaderTimeout(tr, opts.Timeout)
			cp.Transport = tr
		} else if cp.Transport == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			if opts.DisableSystemProxy {
				tr.Proxy = nil
			} else {
				tr.Proxy = source.SystemProxyDynamic
			}
			applyStartupHeaderTimeout(tr, opts.Timeout)
			cp.Transport = tr
		}
		return &cp, nil
	}
	if strings.TrimSpace(opts.ProxyURL) != "" {
		u, err := source.ParseProxyURL("", opts.ProxyURL)
		if err != nil {
			return nil, err
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = http.ProxyURL(u)
		applyStartupHeaderTimeout(tr, opts.Timeout)
		return &http.Client{Transport: tr, Timeout: 0}, nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if opts.DisableSystemProxy {
		tr.Proxy = nil
	} else {
		tr.Proxy = source.SystemProxyDynamic
	}
	applyStartupHeaderTimeout(tr, opts.Timeout)
	return &http.Client{Transport: tr, Timeout: 0}, nil
}

func canonicalOrigin(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if isLocalRelayInput(rawURL) {
		return ""
	}
	return source.CanonicalOrigin(rawURL)
}

func isCredentialHeader(name string) bool {
	return source.IsCredentialHeader(name)
}

func hasCredentialHeaders(headers map[string]string) bool {
	for k, v := range headers {
		if isCredentialHeader(k) && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// readPrefix reads up to len(buf) bytes, returning once at least minBytes have been
// read or EOF/error occurs (avoiding blocking a short playlist waiting for full buffer).
func readPrefix(r io.Reader, buf []byte, minBytes int) (int, error) {
	total := 0
	for total < minBytes && total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// wrapSameOriginClient clones base with a CheckRedirect policy that strips Authorization,
// Proxy-Authorization, Cookie, and Referer headers whenever a redirect crosses scheme, host, or port.
func wrapSameOriginClient(base *http.Client) *http.Client {
	return wrapSameOriginClientWithJar(base, nil)
}

func wrapSameOriginClientWithJar(base *http.Client, jar *originScopedCookieJar) *http.Client {
	if base == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		base = &http.Client{Transport: tr, Timeout: 0}
	}
	cp := *base
	origCheck := base.CheckRedirect
	var leftOrigin atomic.Bool
	if jar != nil {
		cp.Jar = &hopScopedCookieJar{base: jar, leftOrigin: &leftOrigin}
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 {
			startOrigin := canonicalOrigin(via[0].URL.String())
			same := startOrigin != "" && canonicalOrigin(req.URL.String()) == startOrigin
			if same {
				for _, prev := range via[1:] {
					if canonicalOrigin(prev.URL.String()) != startOrigin {
						same = false
						break
					}
				}
			}
			if !same {
				leftOrigin.Store(true)
				for k := range req.Header {
					if !source.IsCrossOriginSafeHeader(k) {
						delete(req.Header, k)
					}
				}
				if req.URL != nil {
					req.URL.User = nil
				}
			}
		}
		return nil
	}
	return &cp
}

func isLikelyFiniteMedia(rawURL string) bool {
	rawURL = trimRemoteRelayInput(rawURL)
	if isLocalRelayInput(rawURL) {
		return true
	}
	switch strings.ToLower(relayInputExtension(rawURL)) {
	case ".mp4", ".m4v", ".mov", ".m4a", ".avi", ".wav", ".flac", ".rmvb":
		return true
	default:
		return false
	}
}

func (opts StreamOptions) finiteHLS() bool {
	return opts.IsFinite || (!opts.probedLiveMP4 && isLikelyFiniteMedia(opts.URL))
}

const maxFinitePlaylistProbeBytes = 2 << 20

type httpMediaProbe struct {
	finite             bool
	knownLength        bool
	isPlaylist         bool
	isMP4              bool
	isRawTS            bool
	needsFFmpeg        bool
	isHEVC             bool
	hevcHint           bool
	audioOnly          bool
	rejectedRange      bool
	disableHTTPSeeking bool
	transcodeVideo     bool
	unknownMP4Codec    bool
	unknownVideoCodec  bool
	liveMP4            bool
	cacheInput         bool
}

type httpMediaSample struct {
	body           []byte
	knownLength    bool
	mp4Signature   bool
	mp4            mp4Media
	transcodeVideo bool
	needsMore      bool
}

// probeHTTPMedia shares one deadline across HEAD, playlist reads and the first variant.
func probeHTTPMedia(ctx context.Context, opts StreamOptions) httpMediaProbe {
	checkOtherCodecs := NeedsFFmpegTransmux(opts) && !opts.TranscodeVideo && !opts.usesVideoFilters()
	legacyContainer := isLegacyVideoExtension(strings.ToLower(relayInputExtension(opts.URL)))
	probe := httpMediaProbe{unknownVideoCodec: checkOtherCodecs && legacyContainer}
	client, err := buildStreamHTTPClient(opts)
	if err != nil {
		return probe
	}
	defer client.CloseIdleConnections()
	baseURL, err := url.Parse(opts.URL)
	if err != nil {
		return probe
	}
	jar := newOriginScopedCookieJar()
	probeBudget := 5 * time.Second
	if opts.Timeout > 0 && opts.Timeout < probeBudget {
		probeBudget = opts.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()

	origin := canonicalOrigin(opts.URL)
	requestWithCtx := func(reqCtx context.Context, method, target string, ranged bool) (*http.Response, error) {
		req, err := http.NewRequestWithContext(reqCtx, method, target, nil)
		if err != nil {
			return nil, err
		}
		source.ForwardHLSDeliveryDirectives(req.URL, nil)
		source.ApplyHeaders(req, opts.Headers, opts.UserAgent)
		if ref := strings.TrimSpace(opts.Referer); ref != "" {
			req.Header.Set("Referer", ref)
		}
		if ua := strings.TrimSpace(opts.UserAgent); ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		if canonicalOrigin(target) != origin {
			req.Host = req.URL.Host
			for k := range req.Header {
				if isCredentialHeader(k) {
					req.Header.Del(k)
				}
			}
		}
		req.Header.Del("Range")
		if ranged {
			req.Header.Set("Range", "bytes=0-511")
		} else if method == http.MethodGet && req.Header.Get("Accept-Encoding") == "" {
			// Decode explicitly so the wire length is still visible to the probe.
			req.Header.Set("Accept-Encoding", "gzip")
		}
		return wrapSameOriginClientWithJar(client, jar).Do(req)
	}
	request := func(method, target string, ranged bool) (*http.Response, error) {
		return requestWithCtx(ctx, method, target, ranged)
	}
	get := func(target string, ranged, knownHLS, headHasLength, headIsMP4 bool) (*http.Response, httpMediaSample, error) {
		var knownLength bool
		var retriedGzipRange bool
		for {
			resp, err := request(http.MethodGet, target, ranged)
			if err != nil {
				return nil, httpMediaSample{}, err
			}
			if resp.StatusCode != http.StatusOK && (!ranged || resp.StatusCode != http.StatusPartialContent) {
				_ = resp.Body.Close()
				return resp, httpMediaSample{}, fmt.Errorf("media probe: HTTP %d", resp.StatusCode)
			}
			knownLength = knownLength || probeHasKnownLength(resp)
			retryRange := ranged && resp.StatusCode == http.StatusPartialContent
			truncated := retryRange && netx.InspectPartialGzipHLS(resp) == netx.PartialGzipTruncated
			sample := httpMediaSample{knownLength: knownLength || headHasLength}
			if !truncated {
				err = netx.DecodeGzipResponse(resp)
				truncated = retryRange && err != nil
			}
			if !truncated && err == nil {
				if !ranged && (knownHLS || probeIsHLS(resp)) {
					sample.body, err = io.ReadAll(io.LimitReader(resp.Body, maxFinitePlaylistProbeBytes))
				} else {
					var limit int64 = 512
					if retryRange && resp.Uncompressed {
						// Read past the initial signature to catch a cut-off gzip member.
						limit = 1 << 20
					}
					sample.body, err = io.ReadAll(io.LimitReader(resp.Body, limit))
					truncated = retryRange && resp.Uncompressed &&
						(errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, gzip.ErrChecksum) || (len(sample.body) == 0 && err == nil))
					if err == nil && !ranged && probePlaylist(sample.body) != nil {
						rest, readErr := io.ReadAll(io.LimitReader(resp.Body, maxFinitePlaylistProbeBytes-int64(len(sample.body))))
						sample.body, err = append(sample.body, rest...), readErr
					} else if err == nil {
						prefix := mediaPrefix{data: sample.body, rest: resp.Body}
						switch {
						case bytes.HasPrefix(sample.body, ebmlMagic):
							sample.transcodeVideo = probeEBMLVideo(&prefix, 0, maxContainerProbeBytes, 0)
						case probeHasMP4FileType(sample.body):
							sample.mp4Signature = true
							sample.mp4 = probeMP4Media(&prefix)
						case probeHasMP4LeadingBox(sample.body):
							sample.mp4 = probeMP4Media(&prefix)
						}
						shortMP4 := len(sample.body) < 20 && (headIsMP4 || probeIsMP4(resp) || probeHasPartialMP4FileType(sample.body))
						sample.needsMore = retryRange && (errors.Is(prefix.err, io.EOF) ||
							errors.Is(prefix.err, io.ErrUnexpectedEOF) || shortMP4)
					} else if retryRange && errors.Is(err, io.ErrUnexpectedEOF) {
						sample.needsMore = true
					}
				}
			}
			_ = resp.Body.Close()
			if !truncated {
				if retriedGzipRange && err == nil {
					probe.disableHTTPSeeking = true
				}
				return resp, sample, err
			}
			retriedGzipRange = true
			knownHLS = knownHLS || probeIsHLS(resp)
			ranged = false
		}
	}
	checkPlaylist := func(body []byte) []byte {
		playlist := probePlaylist(body)
		if playlist != nil {
			probe.isPlaylist = true
		}
		return playlist
	}

	// Cap HEAD to at most half the probe budget (<= 2s) so a stalled HEAD never starves GET byte sampling.
	headBudget := min(2*time.Second, max(500*time.Millisecond, probeBudget/2))
	headCtx, cancelHead := context.WithTimeout(ctx, headBudget)
	head, err := requestWithCtx(headCtx, http.MethodHead, opts.URL, false)
	cancelHead()
	if err != nil {
		if ctx.Err() != nil {
			return probe
		}
		head = nil
	} else {
		_ = head.Body.Close()
	}
	knownHLS := isLikelyHLSURL(opts.URL)
	// Some origins serve the media with GET but reject HEAD.
	if head != nil && (head.StatusCode == http.StatusOK || head.StatusCode == http.StatusPartialContent) {
		knownHLS = knownHLS || probeIsHLS(head)
		probe.transcodeVideo = probeIsWebM(head)
		if !knownHLS && probeMediaType(head) == "video/mp2t" {
			probe.isRawTS, probe.needsFFmpeg = true, true
			probe.hevcHint = hasHEVCResponseHint(head)
			probe.knownLength = probeHasKnownLength(head)
			return probe
		}
	} else {
		head = nil
	}

	headHasLength := head != nil && probeHasKnownLength(head)
	headIsMP4 := head != nil && probeIsMP4(head)
	ranged := !knownHLS
	resp, sample, err := get(opts.URL, ranged, knownHLS, headHasLength, headIsMP4)
	if ranged && resp != nil && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		probe.rejectedRange = true
		ranged = false
		resp, sample, err = get(opts.URL, ranged, knownHLS, headHasLength, headIsMP4)
	}
	knownByteRanges := resp != nil && resp.StatusCode == http.StatusPartialContent && probeHasKnownLength(resp)
	playlist := checkPlaylist(sample.body)
	if ranged && resp != nil && resp.StatusCode == http.StatusPartialContent && probeIsHLS(resp) {
		knownHLS = true
	}
	if ranged && resp != nil && (resp.Request == nil || resp.Request.Header.Get("Range") != "") &&
		((resp.StatusCode == http.StatusPartialContent && (knownHLS || playlist != nil || sample.needsMore)) ||
			(playlist != nil && len(sample.body) == 512)) {
		mp4Range := sample.mp4Signature || sample.mp4.layout != mp4Unrecognized ||
			probeHasPartialMP4FileType(sample.body)
		incompleteMP4Range := !knownByteRanges && sample.needsMore && mp4Range
		retryResp, retrySample, retryErr := get(opts.URL, false, knownHLS, headHasLength || sample.knownLength, headIsMP4)
		if retryErr == nil || !mp4Range {
			resp, sample, err = retryResp, retrySample, retryErr
		} else {
			probe.unknownMP4Codec = !sample.mp4.videoCodecKnown
		}
		if retryErr == nil && incompleteMP4Range && !sample.knownLength {
			probe.disableHTTPSeeking = true
		}
		playlist = checkPlaylist(sample.body)
	}
	if playlist == nil && !knownHLS {
		if resp != nil && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) &&
			(probeMediaType(resp) == "video/mp2t" || probeHasMPEGTransportStream(sample.body)) {
			probe.isRawTS, probe.needsFFmpeg = true, true
			probe.hevcHint = hasHEVCResponseHint(resp)
			probe.knownLength = sample.knownLength || headHasLength
			return probe
		}
		if err != nil {
			if strings.EqualFold(relayInputExtension(opts.URL), ".ts") {
				probe.isRawTS, probe.needsFFmpeg = true, true
				probe.hevcHint = hasHEVCURLHint(opts.URL)
			} else {
				probe.needsFFmpeg = (head != nil && probeNeedsFFmpeg(head, nil)) ||
					(resp != nil && resp.StatusCode == http.StatusOK && probeNeedsFFmpeg(resp, sample.body))
				probe.unknownVideoCodec = probe.unknownVideoCodec || probe.needsFFmpeg
			}
		}
	}
	if err != nil {
		return probe
	}
	if playlist == nil {
		if knownHLS || probeIsHLS(resp) {
			probe.unknownVideoCodec = false
			return probe
		}
		probe.transcodeVideo = probe.transcodeVideo || sample.transcodeVideo || sample.mp4.transcodeVideo || probeIsWebM(resp)
		probe.isMP4 = sample.mp4Signature || sample.mp4.layout != mp4Unrecognized || probeIsMP4(resp) || headIsMP4
		probe.isHEVC = sample.mp4.isHEVC && sample.mp4.videoCodecKnown
		probe.audioOnly = sample.mp4.videoCodecKnown && sample.mp4.hasAudio && !sample.mp4.hasVideo
		probe.transcodeVideo = probe.transcodeVideo || (probe.isHEVC && runtime.GOOS != "darwin")
		probe.unknownMP4Codec = probe.unknownMP4Codec ||
			(sample.mp4.layout != mp4Unrecognized && !sample.mp4.videoCodecKnown)
		legacyMedia := probeNeedsFFmpeg(resp, sample.body) || (head != nil && probeNeedsFFmpeg(head, nil))
		probe.unknownVideoCodec = !probe.isMP4 && (legacyMedia ||
			(checkOtherCodecs && (len(sample.body) > 0 || legacyContainer)))
		if !sample.knownLength && sample.mp4.layout == mp4Fragmented {
			probe.liveMP4 = true
			probe.needsFFmpeg = true
			return probe
		}
		probe.cacheInput = sample.mp4.layout == mp4TailMoov && !knownByteRanges
		probe.needsFFmpeg = legacyMedia || probe.cacheInput
		probe.finite = sample.mp4.layout != mp4Unrecognized || (sample.mp4Signature && sample.knownLength) ||
			probeHasFiniteType(resp) || probeHasFinitePrefix(sample.body) ||
			probeHasFiniteLength(resp, sample.body, sample.knownLength) ||
			(head != nil && (probeHasFiniteType(head) || probeHasFiniteLength(head, nil, headHasLength)))
		return probe
	}
	probe.unknownVideoCodec = false
	probe.hevcHint = hasHEVCResponseHint(resp) && !playlistHasMap(playlist)
	if probePlaylistIsFinite(playlist) {
		probe.finite = true
		return probe
	}
	if resp.Request != nil && resp.Request.URL != nil {
		baseURL = resp.Request.URL
	}
	master, _ := ParseMasterPlaylist(string(playlist), baseURL)
	if master == nil {
		return probe
	}
	pref := DPIMain
	if opts.HLSPreselect {
		pref = opts.PreferredDPI
	}
	variant, ok := SelectVariant(master, pref)
	if !ok {
		return probe
	}
	probe.hevcHint = probe.hevcHint || hasHEVCCodec(variant.Attributes["CODECS"])
	variantURL, err := baseURL.Parse(variant.URI)
	if err != nil || (variantURL.Scheme != "http" && variantURL.Scheme != "https") || variantURL.Host == "" {
		return probe
	}
	probe.hevcHint = probe.hevcHint || hasHEVCURLHint(variantURL.String())
	variantResp, sample, err := get(variantURL.String(), false, isLikelyHLSURL(variantURL.String()), false, false)
	playlist = checkPlaylist(sample.body)
	if err == nil {
		probe.finite = probePlaylistIsFinite(playlist)
		probe.hevcHint = (probe.hevcHint || hasHEVCResponseHint(variantResp)) && !playlistHasMap(playlist)
	}
	return probe
}

func probeNeedsFFmpeg(resp *http.Response, prefix []byte) bool {
	switch probeMediaType(resp) {
	case "video/x-flv", "video/flv", "video/webm", "audio/webm", "video/x-matroska", "audio/x-matroska",
		"video/x-msvideo", "video/avi", "video/x-ms-wmv", "video/x-ms-asf", "application/vnd.rn-realmedia",
		"application/vnd.rn-realmedia-vbr", "video/ogg":
		return true
	}
	if resp.Request != nil && resp.Request.URL != nil &&
		isLegacyVideoExtension(strings.ToLower(path.Ext(resp.Request.URL.Path))) {
		return true
	}
	return bytes.HasPrefix(prefix, []byte("FLV")) || bytes.HasPrefix(prefix, ebmlMagic) ||
		bytes.HasPrefix(prefix, []byte(".RMF")) || bytes.HasPrefix(prefix, []byte("\x30\x26\xb2\x75\x8e\x66\xcf\x11")) ||
		(len(prefix) >= 12 && string(prefix[:4]) == "RIFF" && string(prefix[8:12]) == "AVI ")
}

func hasHEVCURLHint(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	hint := strings.ToLower(u.Path + "?" + u.RawQuery)
	return strings.Contains(hint, "h265") || strings.Contains(hint, "hd265") ||
		strings.Contains(hint, "hevc") || strings.Contains(hint, "hvc1") || strings.Contains(hint, "hev1")
}

func hasHEVCResponseHint(resp *http.Response) bool {
	return resp.Request != nil && resp.Request.URL != nil && hasHEVCURLHint(resp.Request.URL.String())
}

func hasHEVCCodec(codecs string) bool {
	for codec := range strings.SplitSeq(codecs, ",") {
		family, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(codec)), ".")
		if family == "hvc1" || family == "hev1" {
			return true
		}
	}
	return false
}

func playlistHasMap(playlist []byte) bool {
	for line := range bytes.Lines(playlist) {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("#EXT-X-MAP:")) {
			return true
		}
	}
	return false
}

func probeHasMPEGTransportStream(prefix []byte) bool {
	for _, size := range [...]int{188, 192, 204} {
		// M2TS packets start with a four-byte timestamp before the sync byte.
		offset := 0
		if size == 192 {
			offset = 4
		}
		if len(prefix) > offset+size && prefix[offset] == 0x47 && prefix[offset+size] == 0x47 &&
			(len(prefix) <= offset+2*size || prefix[offset+2*size] == 0x47) {
			return true
		}
	}
	return false
}

func probePlaylist(body []byte) []byte {
	playlist := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	if bytes.HasPrefix(playlist, []byte("#EXTM3U")) {
		return playlist
	}
	return nil
}

func probePlaylistIsFinite(playlist []byte) bool {
	return playlistHasTag(playlist, "#EXT-X-ENDLIST", "#EXT-X-PLAYLIST-TYPE:VOD")
}

func playlistHasTag(playlist []byte, tags ...string) bool {
	for line := range bytes.Lines(playlist) {
		if slices.Contains(tags, string(bytes.TrimSpace(line))) {
			return true
		}
	}
	return false
}

func probeMediaType(resp *http.Response) string {
	contentType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	return strings.ToLower(strings.TrimSpace(contentType))
}

func probeIsHLS(resp *http.Response) bool {
	return strings.Contains(probeMediaType(resp), "mpegurl") ||
		(resp.Request != nil && resp.Request.URL != nil && strings.EqualFold(filepath.Ext(resp.Request.URL.Path), ".m3u8"))
}

func probeIsWebM(resp *http.Response) bool {
	return probeMediaType(resp) == "video/webm" ||
		(resp.Request != nil && resp.Request.URL != nil && strings.EqualFold(filepath.Ext(resp.Request.URL.Path), ".webm"))
}

func probeHasFiniteType(resp *http.Response) bool {
	if resp.Request != nil && resp.Request.URL != nil && isLikelyFiniteMedia(resp.Request.URL.String()) {
		return true
	}
	switch probeMediaType(resp) {
	case "video/mp4", "video/quicktime", "video/x-m4v", "video/x-msvideo",
		"audio/mp4", "audio/wav", "audio/x-wav", "audio/flac":
		return true
	default:
		return false
	}
}

func probeIsLiveCapableType(resp *http.Response) bool {
	switch probeMediaType(resp) {
	case "video/x-flv", "audio/mpeg", "audio/aac", "audio/ogg", "video/ogg", "application/ogg",
		"video/webm", "audio/webm", "video/x-matroska", "audio/x-matroska":
		return true
	default:
		return false
	}
}

var probeContentRange = regexp.MustCompile(`^bytes 0-([0-9]+)/([0-9]+)$`)

func probeHasKnownLength(resp *http.Response) bool {
	if resp.StatusCode == http.StatusPartialContent {
		m := probeContentRange.FindStringSubmatch(strings.TrimSpace(resp.Header.Get("Content-Range")))
		if m == nil {
			return false
		}
		end, endErr := strconv.ParseInt(m[1], 10, 64)
		total, totalErr := strconv.ParseInt(m[2], 10, 64)
		return endErr == nil && totalErr == nil && end < total
	}
	return resp.StatusCode == http.StatusOK && resp.ContentLength > 0
}

func probeHasFiniteLength(resp *http.Response, prefix []byte, knownLength bool) bool {
	return knownLength && (resp.StatusCode == http.StatusPartialContent ||
		probeIsLiveCapableType(resp) || strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes") ||
		bytes.HasPrefix(prefix, ebmlMagic) || bytes.HasPrefix(prefix, []byte("OggS")) ||
		bytes.HasPrefix(prefix, []byte("FLV")) || bytes.HasPrefix(prefix, []byte("ID3")))
}

func probeHasFinitePrefix(prefix []byte) bool {
	if bytes.HasPrefix(prefix, []byte("fLaC")) {
		return true
	}
	if len(prefix) < 12 {
		return false
	}
	if string(prefix[:4]) == "RIFF" {
		return string(prefix[8:12]) == "AVI " || string(prefix[8:12]) == "WAVE"
	}
	return false
}

func probeIsMP4(resp *http.Response) bool {
	switch probeMediaType(resp) {
	case "video/mp4", "video/quicktime", "video/x-m4v", "audio/mp4":
		return true
	}
	if resp.Request != nil && resp.Request.URL != nil {
		return isNativeMP4Extension(strings.ToLower(path.Ext(resp.Request.URL.Path)))
	}
	return false
}

func isNativeMP4Extension(ext string) bool {
	switch ext {
	case ".mp4", ".m4v", ".mov", ".m4a":
		return true
	default:
		return false
	}
}

func probeHasPartialMP4FileType(prefix []byte) bool {
	if len(prefix) <= 4 {
		return false
	}
	kind := string(prefix[4:min(len(prefix), 8)])
	return strings.HasPrefix("ftyp", kind) || strings.HasPrefix("styp", kind)
}

func probeHasMP4LeadingBox(prefix []byte) bool {
	if len(prefix) < 8 {
		return false
	}
	size := binary.BigEndian.Uint32(prefix[:4])
	switch string(prefix[4:8]) {
	case "free", "skip", "wide", "moov", "moof":
		return size == 1 || size >= 8
	default:
		return false
	}
}

func probeHasMP4FileType(prefix []byte) bool {
	if len(prefix) < 12 || (string(prefix[4:8]) != "ftyp" && string(prefix[4:8]) != "styp") {
		return false
	}
	brand := prefix[8:12]
	switch size := binary.BigEndian.Uint32(prefix[:4]); {
	case size == 1:
		if len(prefix) < 20 || binary.BigEndian.Uint64(prefix[8:16]) < 20 {
			return false
		}
		brand = prefix[16:20]
	case size < 12:
		return false
	}
	for _, b := range brand {
		if b < ' ' || b > '~' {
			return false
		}
	}
	return true
}

func (r *RelayServer) startHTTPProxySession(ctx context.Context, baseAddr string, startEpoch uint64, opts StreamOptions, localExt string) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, err := buildStreamHTTPClient(opts)
	if err != nil {
		return nil, err
	}
	client = wrapSameOriginClient(client)
	hdrs := make(map[string]string, len(opts.Headers)+1)
	for k, v := range opts.Headers {
		hdrs[k] = v
	}
	if strings.TrimSpace(opts.Referer) != "" {
		hdrs["Referer"] = strings.TrimSpace(opts.Referer)
	}
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = source.DefaultUserAgent()
	}

	origOrigin := canonicalOrigin(opts.URL)
	targetURL := opts.URL
	var miniBody string
	var inherited source.HLSVariables
	var skippedReason string
	jar := newOriginScopedCookieJar()

	if opts.HLSPreselect && isHTTPRelayInput(targetURL) && (localExt == ".m3u8" || !isLikelyFiniteMedia(targetURL)) {
		pCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
		res, pErr := ResolveHLSPreselect(pCtx, wrapSameOriginClientWithJar(client, jar), targetURL, opts.PreferredDPI, hdrs, ua)
		cancel()
		if pErr == nil && res != nil {
			targetURL = res.URL
			miniBody = res.MiniMasterBody
			inherited = res.variables
			// Cookies returned during master fetch were already recorded by hopScopedCookieJar
			// against the exact response URL/path while respecting leftOrigin bounce protection.
			skippedReason = res.SkippedReason
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := newSessionID()
	sessCtx, sessCancel := context.WithCancel(context.Background())
	sess := &Session{
		ID:             id,
		OriginalURL:    targetURL,
		RelayMode:      "hls-proxy",
		SkippedReason:  skippedReason,
		client:         client,
		blockingClient: source.HLSBlockingReloadClient(client),
		headers:        hdrs,
		ua:             ua,
		jar:            jar,
		miniMasterBody: miniBody,
		origOrigin:     origOrigin,
		sessCtx:        sessCtx,
		cancel:         sessCancel,
	}
	ext := localExt
	if ext == "" {
		ext = ".m3u8"
		if !isLikelyHLSURL(targetURL) && miniBody == "" {
			if e := relayInputExtension(targetURL); e != "" && len(e) <= 6 {
				ext = e
			}
		}
	}
	tok := sess.allowed.RegisterRoot(targetURL, inherited)
	if miniBody != "" {
		sess.LocalURL = fmt.Sprintf("http://%s/proxy/%s/mini.m3u8", baseAddr, id)
	} else {
		sess.LocalURL = fmt.Sprintf("http://%s/proxy/%s/stream%s?t=%s", baseAddr, id, ext, tok)
	}
	if err := r.registerSession(ctx, startEpoch, sess); err != nil {
		sess.Stop()
		return nil, err
	}
	return sess, nil
}

func (r *RelayServer) registerSession(ctx context.Context, startEpoch uint64, sess *Session) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.srv == nil || r.epoch != startEpoch {
		return errors.New("本地流媒体中继服务已关闭")
	}
	sess.onStop = func() {
		r.mu.Lock()
		delete(r.sessions, sess.ID)
		r.mu.Unlock()
	}
	r.sessions[sess.ID] = sess
	return nil
}

func (r *RelayServer) startFFmpegHLSSession(ctx context.Context, baseAddr string, startEpoch uint64, opts StreamOptions) (*Session, error) {
	return r.startFFmpegHLSSessionWithProbe(ctx, baseAddr, startEpoch, opts, nil)
}

func (r *RelayServer) startFFmpegHLSSessionWithProbe(ctx context.Context, baseAddr string, startEpoch uint64, opts StreamOptions, media *httpMediaProbe) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ff := preview.FindFFmpeg(opts.FFmpegPath)
	if ff == "" {
		return nil, errors.New("未找到 ffmpeg，无法播放 RTSP/组播/TS 流或执行转封装")
	}
	isHTTP := isHTTPRelayInput(opts.URL)
	hasFusionAudio := opts.FusionAudioURL != ""
	var upSess, audioUpSess *Session
	transferred := false
	defer func() {
		if !transferred {
			upSess.Stop()
			audioUpSess.Stop()
		}
	}()

	var probe httpMediaProbe
	if isHTTP {
		if media != nil {
			probe = *media
		} else {
			probe = probeHTTPMedia(ctx, opts)
		}
		opts.IsFinite = opts.IsFinite || probe.finite || (probe.isRawTS && probe.knownLength)
		opts.probedLiveMP4 = probe.liveMP4
		opts.cacheHTTPInput = probe.cacheInput
		opts.disableHTTPSeeking = probe.disableHTTPSeeking || probe.cacheInput
		opts.TranscodeVideo = opts.TranscodeVideo || probe.transcodeVideo
		if strings.EqualFold(relayInputExtension(opts.URL), ".webm") {
			opts.TranscodeVideo = true
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// The local proxy normalizes HLS paths and MIME types, and scopes credentials to the origin.
	ffmpegInput := opts.URL
	copyVideo := !opts.TranscodeVideo && !opts.usesVideoFilters()
	probeCodec := copyVideo && (opts.AllowLocalFile && isLocalRelayInput(opts.URL) ||
		probe.unknownMP4Codec || probe.unknownVideoCodec || probe.isRawTS || probe.isPlaylist ||
		(runtime.GOOS != "darwin" && probe.isMP4 && !probe.isHEVC && !probe.audioOnly))
	useProxyUpstream := isHTTP && (probeCodec || hasFusionAudio || hasCredentialHeaders(opts.Headers) || opts.HTTPClient != nil ||
		strings.TrimSpace(opts.Referer) != "" || probe.isPlaylist || probe.rejectedRange || opts.cacheHTTPInput)
	localProxyAddr := baseAddr
	if r.bindLAN {
		if _, port, err := net.SplitHostPort(baseAddr); err == nil {
			localProxyAddr = net.JoinHostPort("127.0.0.1", port)
		}
	}
	startInputProxy := func(inputURL string, media httpMediaProbe, primary bool) (*Session, error) {
		upOpts := opts
		upOpts.URL = inputURL
		upOpts.HLSPreselect = primary && media.isPlaylist && opts.HLSPreselect
		if opts.disableHTTPSeeking && primary {
			upOpts.Headers = make(map[string]string, len(opts.Headers))
			for name, value := range opts.Headers {
				if !strings.EqualFold(strings.TrimSpace(name), "Range") {
					upOpts.Headers[name] = value
				}
			}
		}
		ext := ""
		switch {
		case media.isPlaylist:
			ext = ".m3u8"
		case media.isRawTS:
			ext = ".ts"
		case media.isMP4 && relayInputExtension(inputURL) == "":
			ext = ".mp4"
		}
		return r.startHTTPProxySession(ctx, localProxyAddr, startEpoch, upOpts, ext)
	}
	var err error
	if useProxyUpstream {
		upSess, err = startInputProxy(opts.URL, probe, true)
		if err != nil {
			return nil, err
		}
		ffmpegInput = upSess.LocalURL
	}
	if isHTTPRelayInput(opts.FusionAudioURL) {
		audioOpts := opts
		audioOpts.URL = opts.FusionAudioURL
		audioOpts.HLSPreselect = false
		audioProbe := probeHTTPMedia(ctx, audioOpts)
		audioUpSess, err = startInputProxy(audioOpts.URL, audioProbe, false)
		if err != nil {
			return nil, fmt.Errorf("融合音频：%w", err)
		}
		opts.FusionAudioURL = audioUpSess.LocalURL
	}

	audioOnly := probe.audioOnly
	switch {
	case copyVideo && probe.isHEVC:
		opts.UseFMP4HLS, opts.CopyVideoCodec = true, "hevc"
	case probeCodec:
		// Use the same origin-scoped input proxy for FFprobe and FFmpeg.
		probeOpts := opts
		probeOpts.URL = ffmpegInput
		if useProxyUpstream {
			probeOpts.DisableSystemProxy = true
		}
		var hasVideo, needsFullProbe bool
		opts.UseFMP4HLS, opts.CopyVideoCodec, opts.TranscodeVideo, hasVideo, audioOnly, needsFullProbe = probeVideoOutputStrategy(ctx, probeOpts)
		if needsFullProbe {
			opts.SecondOpen = false
		}
		if !hasVideo && probe.hevcHint && runtime.GOOS == "darwin" {
			opts.UseFMP4HLS, opts.CopyVideoCodec, opts.TranscodeVideo, audioOnly = true, "hevc", false, false
		}
	}

	knownLength := opts.IsFinite || probe.finite || probe.knownLength
	sess, err := startFFmpegHLSAttempt(ctx, baseAddr, ff, opts, ffmpegInput, useProxyUpstream, audioUpSess != nil, audioOnly, knownLength)
	if err != nil && ctx.Err() == nil && !opts.TranscodeVideo && !opts.usesVideoFilters() &&
		(errors.Is(err, errHLSFirstSegmentTimeout) || errors.Is(err, errHLSFirstSegmentAudioOnly)) {
		opts.SecondOpen, opts.TranscodeVideo = false, true
		opts.UseFMP4HLS, opts.CopyVideoCodec = false, ""
		sess, err = startFFmpegHLSAttempt(ctx, baseAddr, ff, opts, ffmpegInput, useProxyUpstream, audioUpSess != nil, false, knownLength)
	}
	if err != nil {
		return nil, err
	}
	sess.upstreamSess, sess.audioUpstreamSess = upSess, audioUpSess
	transferred = true
	if err := r.registerSession(ctx, startEpoch, sess); err != nil {
		sess.Stop()
		return nil, err
	}
	return sess, nil
}

var (
	errHLSFirstSegmentTimeout   = errors.New("等待本地 HLS 首片超时")
	errHLSFirstSegmentAudioOnly = errors.New("本地 HLS 首片缺少视频")
)

func startFFmpegHLSAttempt(ctx context.Context, baseAddr, ff string, opts StreamOptions, ffmpegInput string, useProxyUpstream, hasAudioProxy, audioOnly, knownLength bool) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tempDir, err := os.MkdirTemp("", "kankan-hls-*")
	if err != nil {
		return nil, err
	}
	id := newSessionID()
	sess := &Session{
		ID:             id,
		LocalURL:       fmt.Sprintf("http://%s/hls/%s/index.m3u8", baseAddr, id),
		OriginalURL:    opts.URL,
		RelayMode:      "ffmpeg-hls",
		AudioOnly:      audioOnly,
		tempDir:        tempDir,
		isFinite:       opts.finiteHLS(),
		hasKnownLength: knownLength,
	}
	ready := false
	defer func() {
		if !ready {
			sess.Stop()
		}
	}()
	playlistPath := filepath.Join(tempDir, "index.m3u8")
	segExt := ".ts"
	if opts.UseFMP4HLS {
		segExt = ".m4s"
	}
	segPattern := filepath.Join(tempDir, "seg_%05d"+segExt)
	args := BuildFFmpegHLSArgs(opts, ffmpegInput, segPattern, playlistPath, useProxyUpstream)

	procCtx, cancel := context.WithCancel(context.Background())
	sess.cancel = cancel
	cmd := newFFmpegCommand(procCtx, ff, args...)

	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), opts.URL, opts.ProxyURL, isHTTPRelayInput(opts.URL),
		opts.DisableSystemProxy, useProxyUpstream || hasAudioProxy)
	sess.cleanupProxy = cleanupProxy
	if pErr != nil {
		return nil, fmt.Errorf("代理配置无效：%w", pErr)
	}
	cmd.Env = env
	var stderr ffmpegStderr
	cmd.Stderr = &stderr

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 ffmpeg 本地 HLS 中继失败：%w", err)
	}

	doneCh := make(chan struct{})
	sess.cmdDone = doneCh
	go func() {
		err := cmd.Wait()
		endList := false
		if err == nil {
			if raw, rErr := os.ReadFile(playlistPath); rErr == nil {
				endList = bytes.Contains(raw, []byte("#EXT-X-ENDLIST"))
			}
		}
		sess.mu.Lock()
		sess.exited = true
		sess.exitErr = err
		sess.endListWritten = endList
		sess.mu.Unlock()
		close(doneCh)
	}()

	// In stream-copy mode the next input keyframe determines when the first segment can close.
	waitFloor := 6 * time.Second
	copyVideo := !opts.TranscodeVideo && !opts.usesVideoFilters()
	if !copyVideo {
		waitFloor = 8 * time.Second
	} else if !sess.isFinite {
		waitFloor = 12 * time.Second
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, max(waitFloor, opts.Timeout))
	defer waitCancel()
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()

	checkReady := func() (bool, error) {
		raw, err := os.ReadFile(playlistPath)
		if err != nil || !hasReadyHLSSegment(tempDir, raw, opts.UseFMP4HLS) {
			return false, nil
		}
		if !audioOnly && opts.SecondOpen && copyVideo &&
			firstHLSSegmentAudioOnly(waitCtx, opts.FFprobePath, tempDir, firstHLSSegment(raw, opts.UseFMP4HLS), opts.UseFMP4HLS) {
			return false, errHLSFirstSegmentAudioOnly
		}
		return true, nil
	}
	for {
		select {
		case <-doneCh:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// For short VOD or local files, ffmpeg can finish transmuxing cleanly before the first tick.
			sess.mu.Lock()
			cmdErr := sess.exitErr
			sess.mu.Unlock()
			if cmdErr == nil {
				ok, err := checkReady()
				if err != nil {
					return nil, err
				}
				if ok {
					ready = true
					return sess, nil
				}
			}
			msg := strings.TrimSpace(stderr.String())
			if msg == "" && cmdErr != nil {
				msg = cmdErr.Error()
			}
			if msg == "" {
				msg = "流媒体无法打开或解码失败"
			}
			return nil, fmt.Errorf("ffmpeg 转封装退出：%s", msg)
		case <-waitCtx.Done():
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, errHLSFirstSegmentTimeout
		case <-ticker.C:
			ok, err := checkReady()
			if err != nil {
				return nil, err
			}
			if ok {
				ready = true
				return sess, nil
			}
		}
	}
}

const ffmpegWaitDelay = 3 * time.Second

func newFFmpegCommand(ctx context.Context, executable string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.WaitDelay = ffmpegWaitDelay
	configureFFmpegProcess(cmd)
	return cmd
}

const ffmpegStderrLimit = 64 << 10

// ffmpegStderr keeps the end of the diagnostic stream. Read it after cmd.Wait.
type ffmpegStderr struct {
	tail []byte
}

func (b *ffmpegStderr) Write(p []byte) (int, error) {
	n := len(p)
	if n >= ffmpegStderrLimit {
		b.tail = b.tail[:0]
		p = p[n-ffmpegStderrLimit:]
	} else if overflow := len(b.tail) + n - ffmpegStderrLimit; overflow > 0 {
		b.tail = b.tail[:copy(b.tail, b.tail[overflow:])]
	}
	if cap(b.tail)-len(b.tail) < len(p) {
		tail := make([]byte, len(b.tail), ffmpegStderrLimit)
		copy(tail, b.tail)
		b.tail = tail
	}
	b.tail = append(b.tail, p...)
	return n, nil
}

func (b *ffmpegStderr) String() string { return string(b.tail) }

// probeVideoOutputStrategy inspects a local file or the loopback proxy used for playback.
// When a short probe reports audio without video, it confirms with FFprobe's default probe
// window before declaring the stream audio-only so late-starting video is not suppressed.
func probeVideoOutputStrategy(ctx context.Context, opts StreamOptions) (useFMP4 bool, copyCodec string, transcode bool, hasVideo bool, audioOnly bool, needsFullProbe bool) {
	ffprobe := FindFFprobe(opts.FFprobePath)
	if ffprobe == "" {
		return false, "", true, false, false, false
	}
	input, err := normalizeFFmpegInput(opts.URL)
	if err != nil {
		return false, "", true, false, false, false
	}
	if opts.cacheHTTPInput {
		// Match the playback input when the origin cannot seek back from a tail moov.
		input = "cache:" + input
	}
	runProbe := func(short bool, budget time.Duration) ([]byte, error) {
		if short {
			if opts.Timeout > 0 {
				budget = min(budget, opts.Timeout)
			}
		} else {
			// Default FFprobe analysis needs up to 5s of real-time media; do not clamp
			// below the confirmation budget with the default 5s playTimeout (parent ctx still bounds it).
			budget = max(budget, opts.Timeout)
		}
		pctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		args := []string{"-v", "error", "-show_entries", "stream=codec_type,codec_name,pix_fmt", "-of", "json"}
		if short {
			args = append(args, "-probesize", "1048576", "-analyzeduration", "1500000")
		}
		if opts.disableHTTPSeeking {
			args = append(args, "-seekable", "0")
		}
		if opts.cacheHTTPInput {
			args = append(args, "-read_ahead_limit", "-1")
		}
		cmd := newFFmpegCommand(pctx, ffprobe, append(args, "-i", input)...)
		if opts.DisableSystemProxy {
			cmd.Env = netx.NoProxyEnv(os.Environ())
		}
		return cmd.Output()
	}
	parseStreams := func(output []byte) (codecOut string, transcodeOut bool, hasVideoOut bool, incompleteVideoOut bool, hasAudioOut bool) {
		for _, stream := range ojson.ParseBytes(output).Get("streams").Array() {
			switch stream.Get("codec_type").String() {
			case "audio":
				hasAudioOut = true
			case "video":
				codec := strings.ToLower(stream.Get("codec_name").String())
				format := strings.TrimSpace(stream.Get("pix_fmt").String())
				if format == "" || strings.EqualFold(format, "none") {
					incompleteVideoOut = true
				}
				switch codec {
				case "h264":
					transcodeOut = transcodeOut || (runtime.GOOS != "darwin" && format != "yuv420p" && format != "yuvj420p")
				case "hevc", "mpeg2video":
					transcodeOut = transcodeOut || runtime.GOOS != "darwin"
				default:
					transcodeOut = true
				}
				// FFmpeg can select a video track other than the first one.
				transcodeOut = transcodeOut || (hasVideoOut && codec != codecOut)
				hasVideoOut, codecOut = true, codec
			}
		}
		return codecOut, transcodeOut, hasVideoOut, incompleteVideoOut, hasAudioOut
	}

	shortProbe := opts.SecondOpen || (!opts.IsFinite && isHTTPRelayInput(opts.URL))
	budget := 5 * time.Second
	if !shortProbe {
		budget = 8 * time.Second
	}
	output, err := runProbe(shortProbe, budget)
	if err != nil {
		// Encode when the codec cannot be verified.
		return false, "", true, false, false, false
	}
	copyCodec, transcode, hasVideo, incompleteVideo, hasAudio := parseStreams(output)
	if shortProbe && ((!hasVideo && hasAudio) || incompleteVideo) {
		fullOutput, fullErr := runProbe(false, 8*time.Second)
		if fullErr != nil {
			// Full probe failed or timed out: leave audioOnly=false so first-segment validation
			// and the player's no-video watchdog remain active.
			if hasVideo {
				return false, "", true, true, false, true
			}
			return false, "", false, false, false, false
		}
		fullCodec, fullTranscode, fullHasVideo, fullIncompleteVideo, fullHasAudio := parseStreams(fullOutput)
		if fullHasVideo && (!hasVideo || (incompleteVideo && !fullIncompleteVideo)) {
			needsFullProbe = true
		}
		copyCodec, transcode, hasVideo, hasAudio = fullCodec, fullTranscode, fullHasVideo, fullHasAudio
	}
	if !hasVideo {
		return false, "", !hasAudio, false, hasAudio, false
	}
	if transcode {
		return false, "", true, true, false, needsFullProbe
	}
	return copyCodec == "hevc", copyCodec, false, true, false, needsFullProbe
}

func firstHLSSegment(raw []byte, useFMP4 bool) string {
	ext := ".ts"
	if useFMP4 {
		ext = ".m4s"
	}
	for line := range bytes.Lines(raw) {
		uri := strings.TrimSpace(string(line))
		if uri == "" || strings.HasPrefix(uri, "#") {
			continue
		}
		if !strings.ContainsAny(uri, `/\`) && strings.EqualFold(filepath.Ext(uri), ext) && filepath.IsLocal(uri) {
			return uri
		}
		break
	}
	return ""
}

func hasReadyHLSSegment(dir string, raw []byte, useFMP4 bool) bool {
	nonEmptyFile := func(name string) bool {
		info, err := os.Stat(filepath.Join(dir, name))
		return err == nil && info.Mode().IsRegular() && info.Size() > 0
	}
	segment := firstHLSSegment(raw, useFMP4)
	return segment != "" && nonEmptyFile(segment) && (!useFMP4 || nonEmptyFile("init.mp4"))
}

func firstHLSSegmentAudioOnly(ctx context.Context, ffprobeOverride, dir, segment string, useFMP4 bool) bool {
	ffprobe := FindFFprobe(ffprobeOverride)
	if ffprobe == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-count_packets", "-show_entries", "stream=codec_type,nb_read_packets", "-of", "json"}
	input := filepath.Join(dir, segment)
	var stdin io.Reader
	if useFMP4 {
		init, err := os.Open(filepath.Join(dir, "init.mp4"))
		if err != nil {
			return false
		}
		defer init.Close()
		media, err := os.Open(input)
		if err != nil {
			return false
		}
		defer media.Close()
		input, stdin = "pipe:0", io.MultiReader(init, media)
	}
	cmd := newFFmpegCommand(ctx, ffprobe, append(args, "-i", input)...)
	cmd.Stdin = stdin
	output, err := cmd.Output()
	if err != nil {
		return false
	}
	hasAudio := false
	for _, stream := range ojson.ParseBytes(output).Get("streams").Array() {
		if stream.Get("nb_read_packets").Int() == 0 {
			continue
		}
		switch stream.Get("codec_type").String() {
		case "video":
			return false
		case "audio":
			hasAudio = true
		}
	}
	return hasAudio
}

func sanitizedRelayError(err error) string {
	if err == nil {
		return "upstream media fetch failed"
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	msg := strings.TrimSpace(err.Error())
	if msg == "" || strings.Contains(msg, "://") {
		return "upstream media fetch failed"
	}
	return msg
}

func (r *RelayServer) handleProxy(w http.ResponseWriter, req *http.Request) {
	// Path: /proxy/<id>/<filename>?u=<base64url>
	rest := strings.TrimPrefix(req.URL.Path, "/proxy/")
	id, leaf, ok := strings.Cut(rest, "/")
	if !ok || id == "" {
		http.NotFound(w, req)
		return
	}
	r.mu.RLock()
	sess := r.sessions[id]
	r.mu.RUnlock()
	if sess == nil {
		http.NotFound(w, req)
		return
	}

	// Serve pre-generated mini-master with rewritten URIs pointing back through this relay.
	if leaf == "mini.m3u8" && sess.miniMasterBody != "" {
		base, _ := url.Parse(sess.OriginalURL)
		rewritten, rwErr := sess.rewritePlaylistBounded(sess.miniMasterBody, base, source.HLSVariables{})
		if rwErr != nil {
			http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, rewritten)
		return
	}

	query := req.URL.Query()
	tok := strings.TrimSpace(query.Get("t"))
	upstreamURL, inherited, allowed := sess.allowed.Lookup(tok)
	if !allowed || upstreamURL == "" {
		http.Error(w, "forbidden target", http.StatusForbidden)
		return
	}

	upCtx, cancelUp := context.WithCancel(req.Context())
	defer cancelUp()
	if sess.sessCtx != nil {
		stopWatch := context.AfterFunc(sess.sessCtx, cancelUp)
		defer stopWatch()
		if sess.sessCtx.Err() != nil {
			http.Error(w, "session closed", http.StatusGone)
			return
		}
	}

	headers := sess.headers
	if sess.origOrigin == "" || canonicalOrigin(upstreamURL) != sess.origOrigin {
		headers = make(map[string]string, len(sess.headers))
		for k, v := range sess.headers {
			if !isCredentialHeader(k) {
				headers[k] = v
			}
		}
	}
	rng := strings.TrimSpace(req.Header.Get("Range"))
	fetch := func(withoutRange bool) (*http.Response, error) {
		upReq, err := http.NewRequestWithContext(upCtx, http.MethodGet, upstreamURL, nil)
		if err != nil {
			return nil, err
		}
		client := sess.client
		if source.ForwardHLSDeliveryDirectives(upReq.URL, query) && sess.blockingClient != nil {
			client = sess.blockingClient
		}
		source.ApplyHeaders(upReq, headers, sess.ua)
		if withoutRange {
			upReq.Header.Del("Range")
		} else if rng != "" {
			upReq.Header.Set("Range", rng)
		}
		// Redirect tracking is scoped to this request. The session jar retains cookies
		// from same-origin hops, with each cookie scoped to its origin and path.
		reqClient := wrapSameOriginClientWithJar(client, sess.jar)
		resp, err := reqClient.Do(upReq)
		if err == nil && resp.StatusCode == http.StatusOK {
			if err = netx.DecodeGzipResponse(resp); err != nil {
				resp.Body.Close()
				return nil, err
			}
		}
		return resp, err
	}

	knownPlaylist := isLikelyHLSURL(upstreamURL)
	withoutRange := knownPlaylist
	resp, err := fetch(withoutRange)
	if !withoutRange && err == nil && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Request.Header.Get("Range"))), "bytes=0-") {
		resp.Body.Close()
		withoutRange = true
		resp, err = fetch(withoutRange)
	}
	if err != nil {
		http.Error(w, sanitizedRelayError(err), http.StatusBadGateway)
		return
	}
	defer func() {
		if resp != nil {
			resp.Body.Close()
		}
	}()

	ct := resp.Header.Get("Content-Type")
	isPlaylist := knownPlaylist || isLikelyHLSURL(resp.Request.URL.String()) ||
		strings.Contains(strings.ToLower(ct), "mpegurl")
	playlistRetried := false
	if !isPlaylist {
		switch netx.InspectPartialGzipHLS(resp) {
		case netx.PartialGzipHLS:
			isPlaylist = true
		case netx.PartialGzipTruncated:
			if !withoutRange && resp.Request.Header.Get("Range") != "" {
				fullResp := netx.FetchFullGzipHLS(func() (*http.Response, error) { return fetch(true) })
				if fullResp != nil {
					_ = resp.Body.Close()
					resp = fullResp
					ct = resp.Header.Get("Content-Type")
					isPlaylist = true
					playlistRetried = true
				}
			}
		}
	}

	var sniffed []byte
	var sniffEOF bool
	canSniff := resp.StatusCode == http.StatusOK ||
		(resp.StatusCode == http.StatusPartialContent &&
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Range"))), "bytes 0-"))
	if !isPlaylist && canSniff && resp.Header.Get("Content-Encoding") == "" {
		// Sniff the initial prefix so extensionless HLS playlists served with generic content types
		// (even when the player/ffprobe sent Range: bytes=0-) are detected and have URIs rewritten.
		head := make([]byte, 512)
		n, sErr := readPrefix(resp.Body, head, 16)
		if n > 0 {
			sniffed = head[:n]
			trimmed := bytes.TrimSpace(bytes.TrimPrefix(sniffed, []byte("\xef\xbb\xbf")))
			if bytes.HasPrefix(trimmed, []byte("#EXTM3U")) {
				isPlaylist = true
			}
		}
		if sErr == io.EOF {
			sniffEOF = true
		} else if sErr != nil {
			http.Error(w, sanitizedRelayError(sErr), http.StatusBadGateway)
			return
		}
	}

	if isPlaylist && resp.StatusCode == http.StatusPartialContent {
		if !withoutRange && resp.Request.Header.Get("Range") != "" {
			resp.Body.Close()
			resp, err = fetch(true)
			if err != nil {
				http.Error(w, sanitizedRelayError(err), http.StatusBadGateway)
				return
			}
			playlistRetried = true
			sniffed, sniffEOF = nil, false
			ct = resp.Header.Get("Content-Type")
		}
		if resp.StatusCode == http.StatusPartialContent {
			http.Error(w, "upstream returned a partial HLS playlist without a range request", http.StatusBadGateway)
			return
		}
	}

	if isPlaylist && resp.StatusCode == http.StatusOK &&
		(netx.IsHTMLMediaType(netx.HTTPMediaType(ct)) || (playlistRetried && resp.Header.Get("Content-Encoding") != "")) {
		http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
		return
	}
	if isPlaylist && resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Encoding") == "" {
		const maxPlaylistBytes = 8 << 20
		var raw []byte
		if sniffEOF {
			raw = sniffed
		} else {
			limit := int64(maxPlaylistBytes+1) - int64(len(sniffed))
			rest, err := io.ReadAll(io.LimitReader(resp.Body, limit))
			if err != nil {
				http.Error(w, sanitizedRelayError(err), http.StatusBadGateway)
				return
			}
			raw = append(sniffed, rest...)
			if len(raw) > maxPlaylistBytes {
				http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
				return
			}
		}
		sess.recordBytes(int64(len(raw)))
		text := string(raw)
		hasPlaylistHeader := strings.Contains(text, "#EXTM3U")
		if netx.LooksLikeHTML(raw) || (playlistRetried && !hasPlaylistHeader) {
			http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
			return
		}
		if hasPlaylistHeader {
			rewritten, rwErr := sess.rewritePlaylistBounded(text, resp.Request.URL, inherited)
			if rwErr != nil {
				http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, rewritten)
			return
		}
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}

	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		mediaType := netx.HTTPMediaType(ct)
		disguised := strings.HasPrefix(mediaType, "image/") || strings.HasPrefix(mediaType, "text/")
		switch strings.ToLower(path.Ext(leaf)) {
		case ".mp4", ".m4s":
			if disguised || mediaType == "" || mediaType == "application/octet-stream" {
				w.Header().Set("Content-Type", "video/mp4")
			}
		case ".ts":
			if disguised {
				w.Header().Set("Content-Type", "video/mp2t")
			}
		}
	}
	for _, encoding := range resp.Header.Values("Content-Encoding") {
		w.Header().Add("Content-Encoding", encoding)
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	if len(sniffed) > 0 {
		sess.recordBytes(int64(len(sniffed)))
		if _, wErr := w.Write(sniffed); wErr != nil {
			return
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
	if sniffEOF {
		return
	}
	buf := make([]byte, 32*1024)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			sess.recordBytes(int64(n))
			if _, wErr := w.Write(buf[:n]); wErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rErr != nil {
			return
		}
	}
}

func (r *RelayServer) handleLocalHLS(w http.ResponseWriter, req *http.Request) {
	rest := strings.TrimPrefix(req.URL.Path, "/hls/")
	id, file, ok := strings.Cut(rest, "/")
	if !ok || id == "" || file == "" || strings.Contains(file, "/") || strings.Contains(file, "..") {
		http.NotFound(w, req)
		return
	}
	r.mu.RLock()
	sess := r.sessions[id]
	r.mu.RUnlock()
	if sess == nil || sess.tempDir == "" {
		http.NotFound(w, req)
		return
	}
	full := filepath.Join(sess.tempDir, filepath.Base(file))
	data, err := os.ReadFile(full)
	if err != nil {
		http.NotFound(w, req)
		return
	}
	sess.recordBytes(int64(len(data)))
	if strings.HasSuffix(strings.ToLower(file), ".m3u8") {
		text := string(data)
		if strings.HasPrefix(text, "#EXTM3U") && !strings.Contains(text, "#EXT-X-APP APTV") {
			markers := "#EXTM3U\n#EXT-X-APP APTV"
			if !sess.isFinite && !playlistHasTag(data, "#EXT-X-PLAYLIST-TYPE:EVENT") && !probePlaylistIsFinite(data) {
				markers += "\n#EXT-X-APTV-TYPE live"
			}
			text = strings.Replace(text, "#EXTM3U", markers, 1)
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, text)
		return
	}
	contentType := "video/mp2t"
	switch strings.ToLower(filepath.Ext(file)) {
	case ".mp4", ".m4s":
		contentType = "video/mp4"
	}
	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(data)
}

func (s *Session) rewritePlaylist(text string, baseURL *url.URL, inherited source.HLSVariables) string {
	out, err := s.rewritePlaylistBounded(text, baseURL, inherited)
	if err != nil {
		return ""
	}
	return out
}

func (s *Session) rewritePlaylistBounded(text string, baseURL *url.URL, inherited source.HLSVariables) (string, error) {
	return source.RewriteProxyHLSPlaylistWithVariablesBounded(text, baseURL, inherited, source.MaxExpandedHLSPlaylistBytes, func(absURL, ext string, vars source.HLSVariables) string {
		return fmt.Sprintf("/proxy/%s/seg%s?t=%s", s.ID, ext, s.allowed.Register(absURL, vars))
	})
}

func rewriteHLSPlaylist(text string, baseURL *url.URL, sessionID string, register func(absURL string) string) string {
	return source.RewriteProxyHLSPlaylist(text, baseURL, func(absURL, ext string) string {
		return fmt.Sprintf("/proxy/%s/seg%s?t=%s", sessionID, ext, register(absURL))
	})
}

func isLikelyHLSURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if !isLocalRelayInput(raw) {
		if _, err := url.Parse(raw); err != nil {
			return strings.Contains(strings.ToLower(raw), ".m3u8")
		}
	}
	ext := strings.ToLower(relayInputExtension(raw))
	return ext == ".m3u8" || ext == ".m3u"
}

// DetectRTSPRedirect sends a lightweight RTSP DESCRIBE to follow 301/302 Location redirects (APTV Ch. 6.7).
func DetectRTSPRedirect(ctx context.Context, rawURL, userAgent string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "rtsp") || u.Host == "" {
		return "", errors.New("not an rtsp url")
	}
	hostPort := u.Host
	if _, _, err := net.SplitHostPort(hostPort); err != nil {
		hostPort = net.JoinHostPort(u.Hostname(), "554")
	}
	if strings.TrimSpace(userAgent) == "" {
		userAgent = source.DefaultUserAgent()
	}
	d := &net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", hostPort)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	reqStr := fmt.Sprintf("DESCRIBE %s RTSP/1.0\r\nCSeq: 1\r\nUser-Agent: %s\r\nAccept: application/sdp\r\n\r\n", u.String(), userAgent)
	if _, err := io.WriteString(conn, reqStr); err != nil {
		return "", err
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return "", err
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 2 || (fields[1] != "301" && fields[1] != "302") {
		return "", nil
	}
	for {
		line, err := br.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" || err != nil {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Location") {
			return strings.TrimSpace(v), nil
		}
	}
	return "", nil
}

// FindFFprobe locates ffprobe across explicit override, PATH, and Homebrew folders.
func FindFFprobe(override string) string {
	candidates := []string{override}
	if p, err := exec.LookPath("ffprobe"); err == nil {
		candidates = append(candidates, p)
	}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, "/opt/homebrew/bin/ffprobe", "/usr/local/bin/ffprobe")
	}
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

// ProbeStreamInfo inspects stream codec, resolution, fps, bitrate, audio tracks, and subtitle tracks via ffprobe.
func ProbeStreamInfo(ctx context.Context, ffprobeOverride, rawURL, userAgent string, headers map[string]string, rtspOverTCP bool) (*StreamMetrics, error) {
	return ProbeStreamInfoWithProxy(ctx, ffprobeOverride, rawURL, userAgent, headers, "", rtspOverTCP)
}

// ProbeStreamInfoWithProxy inspects stream metadata via ffprobe with optional HTTP or SOCKS5 proxy support.
func ProbeStreamInfoWithProxy(ctx context.Context, ffprobeOverride, rawURL, userAgent string, headers map[string]string, proxyURL string, rtspOverTCP bool) (*StreamMetrics, error) {
	return ProbeStreamInfoWithProxyOpts(ctx, ffprobeOverride, rawURL, userAgent, headers, proxyURL, false, rtspOverTCP)
}

// ProbeStreamInfoWithProxyOpts inspects stream metadata via ffprobe with explicit proxy and system-proxy policy.
func ProbeStreamInfoWithProxyOpts(ctx context.Context, ffprobeOverride, rawURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy, rtspOverTCP bool) (*StreamMetrics, error) {
	fp := FindFFprobe(ffprobeOverride)
	if fp == "" {
		return nil, errors.New("未找到 ffprobe")
	}
	rawURL = trimRemoteRelayInput(rawURL)
	isHTTP := isHTTPRelayInput(rawURL)
	isLocal := isLocalRelayInput(rawURL)
	if p := strings.TrimSpace(proxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return nil, fmt.Errorf("代理配置无效：%w", pErr)
		}
		return nil, errors.New("代理设置不支持非 HTTP/HTTPS 协议探测（禁止回退直连）")
	}
	opts := StreamOptions{
		URL:                rawURL,
		Headers:            headers,
		UserAgent:          userAgent,
		ProxyURL:           proxyURL,
		DisableSystemProxy: disableSystemProxy,
		RTSPOverTCP:        rtspOverTCP,
		Timeout:            8 * time.Second,
	}
	useProxyUpstream := isHTTP && hasCredentialHeaders(headers)
	out, err := runStreamInfoProbe(ctx, fp, opts, isHTTP, useProxyUpstream)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && ctx.Err() == nil && errors.As(err, &exitErr) {
		out, err = runStreamInfoProbe(ctx, fp, opts, isHTTP, true)
	}
	if err != nil {
		return nil, err
	}
	return parseStreamMetrics(out), nil
}

func runStreamInfoProbe(ctx context.Context, fp string, opts StreamOptions, isHTTP, useProxyUpstream bool) ([]byte, error) {
	args := []string{"-v", "quiet", "-print_format", "json", "-show_streams", "-show_format"}
	probeURL, err := normalizeFFmpegInput(opts.URL)
	if err != nil {
		return nil, err
	}
	if useProxyUpstream {
		// Proxy HTTP media without transmuxing to keep credentials origin-scoped and
		// handle HLS manifests that reject FFprobe's initial Range request.
		tmpRelay := NewRelayServer(false)
		defer tmpRelay.Close()
		baseAddr, startEpoch, _, err := tmpRelay.ensureStarted()
		if err != nil {
			return nil, err
		}
		upSess, err := tmpRelay.startHTTPProxySession(ctx, baseAddr, startEpoch, opts, "")
		if err != nil {
			return nil, err
		}
		defer upSess.Stop()
		probeURL = upSess.LocalURL
	}
	lowerProbeURL := strings.ToLower(strings.TrimSpace(opts.URL))
	if opts.RTSPOverTCP && (strings.HasPrefix(lowerProbeURL, "rtsp://") || strings.HasPrefix(lowerProbeURL, "rtsps://")) {
		args = append(args, "-rtsp_transport", "tcp")
	}
	if isHTTP && !useProxyUpstream {
		ua := strings.TrimSpace(opts.UserAgent)
		if ua == "" {
			ua = source.DefaultUserAgent()
		}
		args = append(args, "-user_agent", ua)
		var hdrBuf strings.Builder
		for k, v := range opts.Headers {
			if strings.EqualFold(strings.TrimSpace(k), "user-agent") || strings.TrimSpace(k) == "" {
				continue
			}
			hdrBuf.WriteString(strings.TrimSpace(k) + ": " + strings.TrimSpace(v) + "\r\n")
		}
		if hdrBuf.Len() > 0 {
			args = append(args, "-headers", hdrBuf.String())
		}
	}
	args = append(args, probeURL)

	cmd := newFFmpegCommand(ctx, fp, args...)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), opts.URL, opts.ProxyURL, isHTTP, opts.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return nil, fmt.Errorf("代理配置无效：%w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env
	return cmd.Output()
}

func parseStreamMetrics(out []byte) *StreamMetrics {
	parsed := ojson.ParseBytes(out)
	m := &StreamMetrics{}
	if br, err := strconv.ParseInt(parsed.Get("format.bit_rate").String(), 10, 64); err == nil && br > 0 {
		m.VideoBitrate = br
	}
	for _, st := range parsed.Get("streams").Array() {
		ct := strings.ToLower(st.Get("codec_type").String())
		idx := int(st.Get("index").Int())
		codec := st.Get("codec_name").String()
		lang := st.Get("tags.language").String()
		title := st.Get("tags.title").String()
		switch ct {
		case "video":
			if m.Width == 0 {
				m.Width = int(st.Get("width").Int())
				m.Height = int(st.Get("height").Int())
				m.VideoCodec = codec
				m.FPS = parseFFprobeFPS(st.Get("avg_frame_rate").String())
				if m.FPS == 0 {
					m.FPS = parseFFprobeFPS(st.Get("r_frame_rate").String())
				}
				if vbr, err := strconv.ParseInt(st.Get("bit_rate").String(), 10, 64); err == nil && vbr > 0 {
					m.VideoBitrate = vbr
				}
			}
		case "audio":
			sampleRate, _ := strconv.Atoi(st.Get("sample_rate").String())
			m.AudioTracks = append(m.AudioTracks, TrackItem{
				Index: idx, Language: lang, Title: title, Codec: codec,
				Channels: int(st.Get("channels").Int()), ChannelLayout: st.Get("channel_layout").String(), SampleRate: sampleRate,
			})
		case "subtitle":
			m.SubtitleTracks = append(m.SubtitleTracks, TrackItem{
				Index: idx, Language: lang, Title: title, Codec: codec,
			})
		}
	}
	m.SetAudioTracks(m.AudioTracks, 0)
	return m
}

// SetAudioTracks updates the track list and the metadata for the selected track.
func (m *StreamMetrics) SetAudioTracks(tracks []TrackItem, selected int) {
	m.AudioTracks = tracks
	var track TrackItem
	if len(tracks) > 0 {
		track = tracks[min(max(selected, 0), len(tracks)-1)]
	}
	m.AudioCodec, m.AudioLayout = track.Codec, track.ChannelLayout
	m.AudioChannels, m.AudioSampleRate = track.Channels, track.SampleRate
}

func parseFFprobeFPS(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "0/0" {
		return 0
	}
	if numS, denS, ok := strings.Cut(raw, "/"); ok {
		num, err1 := strconv.ParseFloat(numS, 64)
		den, err2 := strconv.ParseFloat(denS, 64)
		if err1 == nil && err2 == nil && den > 0 {
			fps := num / den
			if fps > 0 && fps < 300 {
				return fps
			}
		}
		return 0
	}
	fps, _ := strconv.ParseFloat(raw, 64)
	if fps > 0 && fps < 300 {
		return fps
	}
	return 0
}
