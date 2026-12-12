package player

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/klauspost/compress/gzip"
	"golang.org/x/net/idna"

	"binggantv/internal/netx"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/preview"
	"binggantv/internal/source"
	"binggantv/internal/winproc"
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
	// DynamicRange is the classified HDR kind ("SDR", "HDR10", "HLG",
	// "Dolby Vision", "HDR") derived from the probed color metadata, or "" when
	// it was not probed.
	DynamicRange string
	// ImageBitDepth is the decoded luma bit depth (8, 10, 12, 16), or 0 when
	// FFprobe did not report it.
	ImageBitDepth int
	// ColorTransfer and ColorPrimaries keep FFprobe's raw color metadata for
	// diagnostics; ClassifyDynamicRange already folded them into DynamicRange.
	ColorTransfer  string
	ColorPrimaries string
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
	CopyAudioAAC          bool
	DeinterlaceDoubleRate bool
	RTSPRedirect          bool
	RTSPOverTCP           bool
	FusionAudioURL        string
	FusionAudioOffsetMs   int
	AudioDelayMs          int
	AudioTrackIndex       int
	ExplicitAudioTrack    bool
	// ForceAVSync locks audio timestamps to the video clock (APTV Ch. 1.5 &
	// 7.6): FFmpeg keeps regenerating PTS and the audio encoder resamples with
	// async=1 so a drifting upstream clock cannot desynchronize playback.
	ForceAVSync            bool
	IsFinite               bool
	ForceTransmux          bool
	DisableProbeEscalation bool
	BindLAN                bool
	SecondOpen             bool
	MiniBufferTimeSec      int
	OptimizeMulticast      bool
	Timeout                time.Duration
	HTTPClient             *http.Client
	FFmpegPath             string
	FFprobePath            string
	disableHTTPSeeking     bool
	probedLiveMP4          bool
	probedPlaylist         bool
	probedDASH             bool
	cacheHTTPInput         bool
	proxyRTSPRedirect      bool
	fusionAudioProxied     bool
	fusionAudioPlaylist    bool
	fusionAudioFinite      bool
	mpegtsProgram          mpegtsProgramSelection
	// nominatedHeaders carries a Connection nomination computed before a
	// header set was filtered (for example the cross-origin fusion audio
	// headers). Without it, stripping Connection as a credential header would
	// silently un-nominate the fields it declared hop-by-hop, so they could
	// reappear on the filtered request.
	nominatedHeaders map[string]struct{}
}

// connectionNominated returns the hop-by-hop fields the origin's Connection
// header nominated. A nomination captured before a credential strip wins over
// recomputing from the filtered map, which no longer carries Connection.
func (opts StreamOptions) connectionNominated() map[string]struct{} {
	if opts.nominatedHeaders != nil {
		return opts.nominatedHeaders
	}
	return connectionNominatedHeaders(opts.Headers)
}

func (opts StreamOptions) usesVideoFilters() bool {
	return opts.AutoDeinterlace || opts.QualityEnhance || opts.FrameInterp
}

type mpegtsProgramSelection struct {
	set      bool
	id       int64
	videoPos int // 0-based video stream position within the programme
}

func (opts StreamOptions) mpegtsProgramMappingEligible() bool {
	return trimRemoteRelayInput(opts.FusionAudioURL) == "" &&
		!opts.ExplicitAudioTrack && opts.AudioTrackIndex <= 0
}

const (
	relaySpeedWindow      = 5 * time.Second
	relaySpeedBucketWidth = 20 * time.Millisecond
	relaySpeedBucketCount = relaySpeedWindow/relaySpeedBucketWidth + 1
)

type speedBucket struct {
	first time.Duration
	last  time.Duration
	bytes int64
}

type throughputWindow struct {
	epoch   time.Time
	buckets [relaySpeedBucketCount]speedBucket
}

func (m *throughputWindow) add(now time.Time, n int64) {
	if m.epoch.IsZero() {
		m.epoch = now
	}
	elapsed := now.Sub(m.epoch)
	tick := elapsed / relaySpeedBucketWidth
	bucket := &m.buckets[tick%relaySpeedBucketCount]
	if bucket.bytes == 0 || bucket.first/relaySpeedBucketWidth != tick {
		*bucket = speedBucket{first: elapsed}
	}
	bucket.last = elapsed
	bucket.bytes += n
}

func (m *throughputWindow) bytesPerSecond(now time.Time) float64 {
	if m.epoch.IsZero() {
		return 0
	}
	elapsed := now.Sub(m.epoch)
	cutoff := elapsed - relaySpeedWindow
	earliest := elapsed
	var sum int64
	for _, bucket := range m.buckets[:] {
		if bucket.bytes == 0 || bucket.last < cutoff {
			continue
		}
		sum += bucket.bytes
		// Only the oldest overlapping bucket can include expired samples.
		// Keep its bytes together and cap the elapsed time at the window.
		earliest = min(earliest, max(cutoff, bucket.first))
	}
	return float64(sum) / max(0.35, (elapsed-earliest).Seconds())
}

// Session represents one active relayed or FFmpeg-transmuxed playback stream.
type Session struct {
	ID              string
	LocalURL        string
	OriginalURL     string
	RelayMode       string // "hls-proxy" or "ffmpeg-hls"
	SkippedReason   string
	AudioOnly       bool
	TranscodesVideo bool // The HLS relay encodes video in software.

	client          *http.Client
	blockingClient  *http.Client
	releaseClient   func()
	releaseBlocking func()
	bodyReadTimeout time.Duration
	originHeaders   *relayRequestHeaders
	crossHeaders    *relayRequestHeaders
	jar             *originScopedCookieJar
	miniMasterBody  string
	entryIsPlaylist bool // identified by probing or HLS preselection, even without a URL suffix
	entryIsDASH     bool
	origOrigin      string // canonical scheme://host:port of configured source URL for credential headers
	initialURL      string // configured URL before HLS variant selection
	// nominatedHeaders is the origin's Connection nomination, captured before
	// any credential strip. Redirect hops must drop these fields too, because
	// Go re-adds Referer (and copies the request headers) on every hop.
	nominatedHeaders map[string]struct{}
	allowed          source.HLSProxyTargets
	dashScopes       dashScopeLeases // guarded by mu

	// Session cancellation & FFmpeg transmux state.
	sessCtx           context.Context
	tempDir           string
	tempDirHandle     *ffmpegHLSSessionDir
	isFinite          bool
	cancel            context.CancelFunc
	cmdDone           chan struct{}
	cleanupProxy      func()
	releaseSupervisor func()
	upstreamSess      *Session
	audioUpstreamSess *Session

	totalRead         atomic.Int64
	pendingSpeedBytes atomic.Int64
	lastSpeedFlushNs  atomic.Int64
	upstreamTTFBMs    atomic.Int64
	upstreamTTFBEmaMs atomic.Int64
	upstreamTTFBAtNs  atomic.Int64
	metricsMu         sync.Mutex
	speed             throughputWindow

	mu                sync.Mutex
	lastValidPlaylist string
	segmentReaders    map[*os.File]struct{}

	// manifestLiveness caches the liveness observed from proxied HLS/DASH
	// manifests served to playback (ManifestLiveness), avoiding redundant
	// post-open re-fetches on single-use URLs.
	manifestLiveness     atomic.Uint32
	nativeHLSPreselect   bool
	nativePreferredDPI   PreferredDPI
	nativeMediaURL       string
	nativeMediaObserved  atomic.Bool
	nativeMediaObserver  func(NativeMediaObservation)
	nativeMediaObs       NativeMediaObservation
	hasNativeMediaObs    bool
	nativeMediaDelivered bool

	// One-shot pre-open probe cache (guarded by mu): while preOpenProbeActive
	// is true, GET requests through handleProxy run under session ownership so
	// a probe timeout does not cancel a slow single-use upstream fetch, and
	// playback can take over or replay the exact same upstream response
	// (including startup Range requests).
	preOpenProbeActive      bool
	preOpenCache            map[string]*preOpenCachedResponse
	preOpenManifestRetired  map[string]struct{}
	preOpenManifestWriters  map[string]int
	preOpenManifestWriterCh map[string]chan struct{}
	stopped           bool
	stopDone          chan struct{} // closed after the caller that claimed Stop finishes teardown
	hasKnownLength    bool
	exited            bool
	endListWritten    bool
	exitErr           error
	// detachStop is installed by the owning RelayServer. Under the server lock
	// it atomically removes the session from the routable registry and records
	// a pending teardown that RelayServer.Close waits for, returning the
	// completion callback the cleanup must invoke once teardown has finished.
	// It is nil for sessions created outside a server (tests, standalone
	// probes).
	detachStop func() (finish func())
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

// RelayProcessRunning reports whether this session owns a live FFmpeg subprocess
// whose exit status (ExitErr / LiveEOFAfterEndList) has not yet been published.
func (s *Session) RelayProcessRunning() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cmdDone != nil && !s.exited
}

const relaySpeedFlushInterval = 250 * time.Millisecond

func (s *Session) recordBytes(n int64) {
	if s == nil || n <= 0 {
		return
	}
	s.totalRead.Add(n)
	s.pendingSpeedBytes.Add(n)
	nowNs := time.Now().UnixNano()
	last := s.lastSpeedFlushNs.Load()
	if last == 0 || nowNs-last >= int64(relaySpeedFlushInterval) {
		if s.lastSpeedFlushNs.CompareAndSwap(last, nowNs) {
			s.flushPendingSpeed(time.Unix(0, nowNs))
		}
	}
}

func (s *Session) flushPendingSpeed(now time.Time) {
	if s == nil {
		return
	}
	pending := s.pendingSpeedBytes.Swap(0)
	if pending <= 0 {
		return
	}
	s.lastSpeedFlushNs.Store(now.UnixNano())
	s.metricsMu.Lock()
	s.speed.add(now, pending)
	s.metricsMu.Unlock()
}

// BytesPerSecond returns the sliding-window live throughput in bytes/sec.
// An FFmpeg HLS relay uses the throughput of its video and audio HTTP input
// proxies when available, excluding the relay's local playlist and segment reads.
func (s *Session) BytesPerSecond() float64 {
	if s == nil {
		return 0
	}
	now := time.Now()
	if s.upstreamSess != nil || s.audioUpstreamSess != nil {
		return s.upstreamSess.bytesPerSecondSelf(now) + s.audioUpstreamSess.bytesPerSecondSelf(now)
	}
	return s.bytesPerSecondSelf(now)
}

func (s *Session) bytesPerSecondSelf(now time.Time) float64 {
	if s == nil {
		return 0
	}
	pending := s.pendingSpeedBytes.Swap(0)
	if pending > 0 {
		s.lastSpeedFlushNs.Store(now.UnixNano())
	}
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	if pending > 0 {
		s.speed.add(now, pending)
	}
	return s.speed.bytesPerSecond(now)
}

// TotalBytes returns cumulative bytes streamed through this relay session.
// An FFmpeg HLS relay counts all HTTP input proxy bytes when available, excluding
// local playlist and segment output so the same transfer is only counted once.
const relayUpstreamTTFBPublishInterval = 5 * time.Second

// UpstreamTTFBMs returns the passive upstream HTTP time-to-first-byte (ms)
// observed from real relay requests (excluding LL-HLS blocking reloads).
func (s *Session) UpstreamTTFBMs() int64 {
	if s == nil {
		return 0
	}
	if ms := s.upstreamTTFBMs.Load(); ms > 0 {
		return ms
	}
	if s.upstreamSess != nil {
		return s.upstreamSess.UpstreamTTFBMs()
	}
	return 0
}

func (s *Session) recordUpstreamTTFB(d time.Duration, blockingReload bool) {
	s.recordUpstreamTTFBAt(d, blockingReload, time.Now())
}

func (s *Session) recordUpstreamTTFBAt(d time.Duration, blockingReload bool, now time.Time) {
	if s == nil || blockingReload || d < 0 {
		return
	}
	ms := max(int64(1), d.Milliseconds())
	nowNs := now.UnixNano()
	prevEma := s.upstreamTTFBEmaMs.Load()
	if prevEma == 0 {
		if s.upstreamTTFBEmaMs.CompareAndSwap(0, ms) {
			s.upstreamTTFBMs.Store(ms)
			s.upstreamTTFBAtNs.Store(nowNs)
			return
		}
		prevEma = s.upstreamTTFBEmaMs.Load()
	}
	ema := max(int64(1), (prevEma*3+ms+2)/4)
	s.upstreamTTFBEmaMs.Store(ema)
	lastNs := s.upstreamTTFBAtNs.Load()
	if nowNs-lastNs >= int64(relayUpstreamTTFBPublishInterval) &&
		s.upstreamTTFBAtNs.CompareAndSwap(lastNs, nowNs) {
		s.upstreamTTFBMs.Store(ema)
	}
}

func (s *Session) TotalBytes() int64 {
	if s == nil {
		return 0
	}
	if s.upstreamSess != nil || s.audioUpstreamSess != nil {
		return s.upstreamSess.totalBytesSelf() + s.audioUpstreamSess.totalBytesSelf()
	}
	return s.totalBytesSelf()
}

func (s *Session) totalBytesSelf() int64 {
	if s == nil {
		return 0
	}
	return s.totalRead.Load()
}

// Stop terminates any background FFmpeg process, SOCKS bridge, temp directory, and unregisters the session.
// It waits for FFmpeg teardown (until the process has been reaped), so callers
// on the UI thread should prefer StopAsync.
func (s *Session) Stop() {
	cleanup, done := s.beginStop()
	if cleanup != nil {
		cleanup()
	} else if done != nil {
		<-done
	}
}

// StopAsync stops a session without waiting on background teardown. The
// session is detached from its relay server, its pending teardown is registered
// with the server, and its context is canceled before StopAsync returns, so no
// new request can enter and in-flight handlers see the cancellation
// immediately; the FFmpeg reap, proxy teardown and temp directory removal then
// run in a goroutine. RelayServer.Close waits for both routable sessions and
// pending teardowns, so a session that existed when shutdown began always has
// this teardown observed before Close returns.
// Stop and StopAsync are idempotent and safe to call concurrently.
func (s *Session) StopAsync() {
	if cleanup, _ := s.beginStop(); cleanup != nil {
		go cleanup()
	}
}

// beginStop claims the session's single stop transition. It detaches the
// session from its server and registers its pending teardown, then cancels its
// context; the returned cleanup releases the remaining resources. Registration
// and the stopped flag are set in one critical section, so a concurrent Stop,
// StopAsync or RelayServer.Close either still sees the session routable (and
// waits for or claims its stop itself) or sees its pending teardown, never
// neither. Synchronous callers can join an already claimed stop on stopDone.
func (s *Session) beginStop() (cleanup func(), stopDone <-chan struct{}) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	if s.stopped {
		done := s.stopDone
		s.mu.Unlock()
		return nil, done
	}
	cancel := s.cancel
	done := s.cmdDone
	tempDir := s.tempDir
	tempDirHandle := s.tempDirHandle
	s.tempDirHandle = nil
	readers := s.segmentReaders
	s.segmentReaders = nil
	var preOpenCached []*preOpenCachedResponse
	for _, entry := range s.preOpenCache {
		if entry != nil && entry.finished {
			preOpenCached = append(preOpenCached, entry)
		}
	}
	s.preOpenCache = nil
	s.preOpenProbeActive = false
	cleanupProxy := s.cleanupProxy
	releaseSupervisor := s.releaseSupervisor
	upstreamSess := s.upstreamSess
	audioUpstreamSess := s.audioUpstreamSess
	detach := s.detachStop
	// Register the pending teardown before marking the session stopped:
	// RelayServer.Close matches its registry snapshot against the pending set
	// under the server lock, so this ordering guarantees it waits for the
	// cleanup below even when another goroutine observed stopped first.
	var finish func()
	if detach != nil {
		finish = detach()
	}
	s.stopped = true
	s.nativeMediaObserver = nil
	s.dashScopes.clear()
	s.stopDone = make(chan struct{})
	// Every returning StopAsync must have detached and canceled the session,
	// including one that joins this transition while cleanup is pending.
	if cancel != nil {
		cancel()
	}
	s.mu.Unlock()

	cleanup = func() {
		// A slow downstream write can outlive cleanup's sharing-violation
		// retries. Release our segment handles before removing the directory.
		for f := range readers {
			_ = f.Close()
		}
		for _, cached := range preOpenCached {
			cached.close()
		}
		if upstreamSess != nil {
			upstreamSess.Stop()
		}
		if audioUpstreamSess != nil {
			audioUpstreamSess.Stop()
		}
		if done != nil {
			// cancel() above already terminated the process (SIGKILL /
			// TerminateProcess through exec.CommandContext), and cmd.Wait only
			// returns after the OS reaped it; WaitDelay bounds only leftover
			// pipe I/O. Wait unconditionally so teardown never returns while the
			// FFmpeg process is still alive or unreaped, which would otherwise
			// let temp-file removal and RelayServer.Close race the subprocess.
			<-done
		}
		if s.releaseClient != nil {
			s.releaseClient()
		} else if s.client != nil {
			s.client.CloseIdleConnections()
		}
		if s.releaseBlocking != nil {
			s.releaseBlocking()
		} else if s.blockingClient != nil && s.blockingClient != s.client {
			s.blockingClient.CloseIdleConnections()
		}
		if cleanupProxy != nil {
			cleanupProxy()
		}
		if tempDirHandle != nil {
			tempDirHandle.CleanupAndClose()
		} else {
			relayRemoveTempDir(tempDir)
		}
		if releaseSupervisor != nil {
			releaseSupervisor()
		}
		if finish != nil {
			finish()
		}
		close(s.stopDone)
	}

	s.allowed.Clear()
	return cleanup, s.stopDone
}

// isPublicOrigin reports whether this session's configured stream URL is a public
// origin, which is what decides if segment fetches and redirects may reach an
// internal destination. OriginalURL can name a selected HLS variant.
func (s *Session) isPublicOrigin() bool {
	if s == nil {
		return false
	}
	initialURL := s.initialURL
	if initialURL == "" {
		initialURL = s.OriginalURL
	}
	host := relayURLHostname(initialURL)
	return host != "" && !isRelayRestrictedHost(host)
}

// Temp-directory removal retry bounds. Windows refuses to delete a segment
// file while a handler still serves it, so a failed removal caused by a
// finishing response is retried briefly instead of leaking the whole dir.
const (
	relayTempDirRemovalAttempts = 5
	relayTempDirRemovalDelay    = 100 * time.Millisecond
)

// removeRelayTempDir removes dir, retrying a bounded number of times while it
// still exists. The retry is a no-op on systems where deletion succeeds
// immediately, and it lets a segment response that is still winding down
// release its handle before the directory is abandoned.
func removeRelayTempDir(dir string) {
	removeRelayTempDirWith(dir, os.RemoveAll, relayTempDirRemovalAttempts, relayTempDirRemovalDelay)
}

// relayRemoveTempDir is a seam so shutdown tests can hold a session's temp-dir
// cleanup open and observe RelayServer.Close waiting for it.
var relayRemoveTempDir = removeRelayTempDir

func removeRelayTempDirWith(dir string, remove func(string) error, attempts int, delay time.Duration) bool {
	if dir == "" || remove == nil {
		return true
	}
	for attempt := 1; ; attempt++ {
		if remove(dir) == nil {
			return true
		}
		if attempt >= attempts {
			return false
		}
		time.Sleep(delay)
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			return true
		}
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

	// pendingStops records every session whose stop transition was claimed but
	// whose teardown has not finished yet. A stopping session moves here from
	// sessions atomically under mu, so Close either finds it routable or waits
	// for its completion. pendingCond broadcasts on every completion.
	pendingStops map[*Session]struct{}
	pendingCond  *sync.Cond

	// closed is set (under mu) by the first Close and never cleared: a closed
	// server accepts no new sessions. closeCtx is canceled by Close so in-flight
	// startup attempts abort promptly. inFlightStarts counts StartSession /
	// StartHTTPProxySession calls that have not finished (including their
	// aborted-startup cleanup), and Close waits for it to reach zero.
	closed         bool
	closeCtx       context.Context
	closeCancel    context.CancelFunc
	inFlightStarts int

	// closeDone is created by the first Close and closed once that call has
	// finished session teardown, in-flight startup cleanup and HTTP server
	// shutdown. Every concurrent or later Close waits on it before returning,
	// so no caller can observe a half-shut-down server; closeErr is the result
	// they all share.
	closeDone     chan struct{}
	closeErr      error
	reclaimDone   <-chan struct{}
	detachReclaim func()
	transportPool *relayTransportPool
}

// NewRelayServer creates a new RelayServer. If bindLAN is true, listens on 0.0.0.0:0 for LAN TV access.
func NewRelayServer(bindLAN bool) *RelayServer {
	closeCtx, closeCancel := context.WithCancel(context.Background())
	reclaimDone, detachReclaim := attachStartupReclaimFFmpegHLSDirs()
	return &RelayServer{
		bindLAN:       bindLAN,
		sessions:      make(map[string]*Session),
		closeCtx:      closeCtx,
		closeCancel:   closeCancel,
		reclaimDone:   reclaimDone,
		detachReclaim: detachReclaim,
		transportPool: newRelayTransportPool(),
	}
}

// errRelayServerClosed is returned by StartSession and StartHTTPProxySession
// after RelayServer.Close.
var errRelayServerClosed = errors.New("本地流媒体中继服务已关闭")

// maxLANRelayConns bounds concurrent *network* connections accepted by a
// LAN-bound relay server. Local playback arrives over loopback through the same
// listener and is exempt, so this is the ceiling on everything another host can
// hold open at once; a handful of TVs stays far below it.
const maxLANRelayConns = 64

// boundedListener caps concurrently accepted non-loopback connections.
type boundedListener struct {
	net.Listener
	slots chan struct{}
}

func newBoundedListener(ln net.Listener, limit int) net.Listener {
	if limit <= 0 {
		return ln
	}
	return &boundedListener{Listener: ln, slots: make(chan struct{}, limit)}
}

func (l *boundedListener) Accept() (net.Conn, error) {
	// Accept first, then decide: a loopback peer is always the local player or
	// ffprobe, and it must never be made to wait behind (or be dropped by) the
	// pool that exists to bound *network* peers. Sizing the pool before the
	// accept would let 64 idle LAN sockets starve local 127.0.0.1 playback.
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if isLoopbackPeer(conn) {
			return conn, nil
		}
		// Drop excess network peers and keep accepting so loopback remains usable.
		select {
		case l.slots <- struct{}{}:
			return &boundedConn{Conn: conn, release: func() { <-l.slots }}, nil
		default:
			_ = conn.Close()
		}
	}
}

// isLoopbackPeer reports whether conn comes from the loopback interface, i.e. the
// local player rather than another host on the network.
func isLoopbackPeer(conn net.Conn) bool {
	if conn == nil {
		return false
	}
	remote := conn.RemoteAddr()
	if remote == nil {
		return false
	}
	host, _, err := net.SplitHostPort(remote.String())
	if err != nil {
		host = remote.String()
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	return ip.Unmap().IsLoopback()
}

// boundedConn returns the connection slot exactly once when the served
// connection is closed. net/http closes every connection it accepts, so a slot
// cannot leak for the lifetime of the process.
type boundedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *boundedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// RelayStartError wraps a StartSession failure with the concrete relay mode
// ("ffmpeg-hls" or "hls-proxy") that was actually attempted. StartSession can
// escalate to FFmpeg after probing the media even when ForceTransmux is false,
// so callers cannot infer the failed mode from their own options.
type RelayStartError struct {
	Mode string
	Err  error
}

// Error keeps the wrapped error's exact text: callers that surface or match the
// startup message see the same string as before the mode was attached.
func (e *RelayStartError) Error() string {
	if e == nil || e.Err == nil {
		return "本地流媒体中继启动失败"
	}
	return e.Err.Error()
}

// Unwrap preserves errors.Is / errors.As against the wrapped startup error.
func (e *RelayStartError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// FailedRelayMode returns the attempted relay mode carried by err, or "".
func FailedRelayMode(err error) string {
	var startErr *RelayStartError
	if errors.As(err, &startErr) && startErr != nil {
		return startErr.Mode
	}
	return ""
}

// beginStart registers one in-flight StartSession / StartHTTPProxySession
// attempt before any network or subprocess work begins. A closed server rejects
// it immediately. The returned finish callback must run exactly once, after an
// aborted startup has cleaned up its subprocess and temp directory; Close waits
// for every registered attempt to finish before it returns.
func (r *RelayServer) beginStart() (finish func(), closeCtx context.Context, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, nil, errRelayServerClosed
	}
	if r.pendingCond == nil {
		r.pendingCond = sync.NewCond(&r.mu)
	}
	r.inFlightStarts++
	return func() {
		r.mu.Lock()
		r.inFlightStarts--
		r.pendingCond.Broadcast()
		r.mu.Unlock()
	}, r.closeCtx, nil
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
	if r.closed {
		return "", 0, nil, errRelayServerClosed
	}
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
	// Bypass ServeMux's path cleaning for DASH-scoped proxy URLs so upstream
	// paths containing consecutive slashes (for example /video//) are forwarded
	// verbatim to handleProxy instead of being normalized via 301 before the
	// DASH directory scope check.
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if isDASHProxyPath(req.URL.EscapedPath()) {
			r.handleProxy(w, req)
			return
		}
		mux.ServeHTTP(w, req)
	})
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout caps a whole request body read, IdleTimeout reaps idle
		// keep-alive connections, and MaxHeaderBytes keeps a LAN peer from
		// pinning memory with an oversized header block. A relay for a live
		// stream has no request body worth waiting on, so a short read budget
		// costs playback nothing.
		ReadTimeout:    30 * time.Second,
		IdleTimeout:    30 * time.Second,
		MaxHeaderBytes: 16 << 10,
	}
	r.srv = srv
	// A LAN peer must never be able to starve local playback: when the relay is
	// bound to 0.0.0.0 the accepted connections are bounded, and excess peers
	// wait in the kernel accept queue instead of exhausting this process.
	serveLn := ln
	if r.bindLAN {
		serveLn = newBoundedListener(ln, maxLANRelayConns)
	}
	go r.serve(srv, serveLn)
	return r.baseAddr, r.epoch, srvCtx, nil
}

// A terminal Accept error ends Serve even if the application is still open.
// Retire that listener's sessions so a later start can bind a fresh port.
func (r *RelayServer) serve(srv *http.Server, ln net.Listener) {
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return
	}
	_ = srv.Close()
	r.mu.Lock()
	if r.srv != srv { // Close already owns this generation.
		r.mu.Unlock()
		return
	}
	r.srvCancel()
	r.srv, r.ln, r.srvCtx, r.srvCancel = nil, nil, nil, nil
	r.port, r.baseAddr = 0, ""
	sessions := make([]*Session, 0, len(r.sessions))
	for _, sess := range r.sessions {
		sessions = append(sessions, sess)
	}
	r.mu.Unlock()
	log.Printf("player: relay listener stopped: %v", err)
	for _, sess := range sessions {
		sess.Stop()
	}
}

// Close shuts down the relay HTTP server and all active sessions. It does not
// return until every session teardown it claimed, every in-flight
// StartSession / StartHTTPProxySession attempt, and the HTTP server shutdown
// have finished. Concurrent or later Close calls share that single shutdown
// and only return once it completed, so none of them can observe the server
// before its HTTP listener and sessions are fully gone.
func (r *RelayServer) Close() error {
	r.mu.Lock()
	if r.closeDone != nil {
		// Another Close owns the shutdown. Waiting on it (rather than on the
		// session counters, which may already be drained while the HTTP server
		// shutdown is still running) guarantees this caller returns only after
		// the whole shutdown finished.
		done := r.closeDone
		r.mu.Unlock()
		<-done
		r.mu.Lock()
		err := r.closeErr
		r.mu.Unlock()
		return err
	}
	r.closeDone = make(chan struct{})
	r.epoch++
	r.closed = true
	srv := r.srv
	ln := r.ln
	srvCancel := r.srvCancel
	closeCancel := r.closeCancel
	r.srv = nil
	r.ln = nil
	r.port = 0
	r.lastLANIP = ""
	r.baseAddr = ""
	r.srvCtx = nil
	r.srvCancel = nil
	if r.pendingCond == nil {
		r.pendingCond = sync.NewCond(&r.mu)
	}
	// Move every routable session directly into the pending set under the same
	// lock that clears the registry. A concurrent Close therefore either sees a
	// session routable and claims it itself, or sees its pending teardown, but
	// never an empty gap between the two. Every entry is registered before Stop
	// is called outside the lock, so no Close can observe it missing.
	active := make([]*Session, 0, len(r.sessions))
	var selfFinish []func()
	for id, s := range r.sessions {
		delete(r.sessions, id)
		if r.pendingStops == nil {
			r.pendingStops = make(map[*Session]struct{})
		}
		r.pendingStops[s] = struct{}{}
		active = append(active, s)
		// Sessions registered through registerSession install detachStop, whose
		// finish callback removes the pending entry when teardown completes. A
		// session placed in the registry directly (tests) has no such callback,
		// so Close clears its entry after the synchronous Stop below.
		if s.detachStop == nil {
			selfFinish = append(selfFinish, r.pendingStopFinish(s))
		}
	}
	r.mu.Unlock()

	// Abort in-flight startups: they derive their start context from closeCtx,
	// clean up any FFmpeg process and temp directory they created, and only then
	// release their inFlightStarts slot.
	if closeCancel != nil {
		closeCancel()
	}
	if srvCancel != nil {
		srvCancel()
	}
	for _, s := range active {
		s.Stop()
	}
	for _, finish := range selfFinish {
		finish()
	}
	// Wait for every claimed teardown and in-flight startup attempt. Sessions
	// stopped before Close detached themselves from the registry and moved to
	// pendingStops instead, and a stop running concurrently with the loop above
	// is either already pending or still routable (so Stop above claims it).
	// The condition releases mu while waiting, so completions can still take the
	// lock and broadcast.
	r.mu.Lock()
	for len(r.pendingStops) > 0 || r.inFlightStarts > 0 {
		r.pendingCond.Wait()
	}
	r.mu.Unlock()
	var closeErr error
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		closeErr = srv.Shutdown(ctx)
		cancel()
		if closeErr != nil {
			// A handler blocked writing to a stalled downstream connection keeps
			// Shutdown waiting for the whole grace period. Force the listener and
			// every open connection closed so those writes fail immediately
			// instead of leaking handlers and sockets past Close.
			_ = srv.Close()
		}
	}
	// Shutdown only closes listeners Serve already registered. Close the
	// socket here too in case shutdown won the race with the serving goroutine.
	if ln != nil {
		_ = ln.Close()
	}
	if r.detachReclaim != nil {
		r.detachReclaim()
	}
	if r.transportPool != nil {
		r.transportPool.Close()
	}
	r.mu.Lock()
	r.closeErr = closeErr
	r.mu.Unlock()
	// Wake every concurrent Close; closeErr is visible to them before this.
	close(r.closeDone)
	return closeErr
}

// pendingStopFinish returns an idempotent callback that removes sess from the
// pending set and wakes Close. It is created before Stop so a pending entry
// always has a matching remover.
func (r *RelayServer) pendingStopFinish(sess *Session) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.pendingStops, sess)
			r.pendingCond.Broadcast()
			r.mu.Unlock()
		})
	}
}

// detachSession atomically removes a stopping session from the routable
// registry and records it as a pending teardown for Close. The returned
// completion callback removes it from the pending set and wakes Close; it is
// safe to call more than once.
func (r *RelayServer) detachSession(sess *Session) (finish func()) {
	r.mu.Lock()
	if current, ok := r.sessions[sess.ID]; ok && current == sess {
		delete(r.sessions, sess.ID)
	}
	if r.pendingStops == nil {
		r.pendingStops = make(map[*Session]struct{})
	}
	if r.pendingCond == nil {
		r.pendingCond = sync.NewCond(&r.mu)
	}
	r.pendingStops[sess] = struct{}{}
	r.mu.Unlock()
	return r.pendingStopFinish(sess)
}

// NeedsFFmpegTransmux reports whether the stream URL or options require local FFmpeg HLS transmuxing
// for native GPU AVPlayer / Media Foundation playback.
func NeedsFFmpegTransmux(opts StreamOptions) bool {
	if opts.ForceTransmux || opts.ForceAVSync || strings.TrimSpace(opts.FusionAudioURL) != "" || opts.usesVideoFilters() || opts.TranscodeVideo || opts.AudioDelayMs != 0 || opts.AudioTrackIndex > 0 || opts.ExplicitAudioTrack {
		return true
	}
	raw := trimRemoteRelayInput(opts.URL)
	if opts.AllowLocalFile && raw != "" && isLocalRelayInput(raw) {
		return true
	}
	if !isLocalRelayInput(raw) && StreamSchemeRequiresFFmpeg(raw) {
		return true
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

type httpProxySessionInit struct {
	relayMode          string
	nativeHLSPreselect bool
	nativePreferredDPI PreferredDPI
}

// StartHTTPProxySession starts a pure same-origin HTTP/HLS proxy session (explicitly bypassing
// FFmpeg transmuxing), useful for securely proxying credentialed HTTP inputs to FFmpeg/FFprobe.
func (r *RelayServer) StartHTTPProxySession(ctx context.Context, opts StreamOptions) (*Session, error) {
	return r.startPublicHTTPProxySession(ctx, opts, httpProxySessionInit{relayMode: "hls-proxy"})
}

func (r *RelayServer) startPublicHTTPProxySession(ctx context.Context, opts StreamOptions, init httpProxySessionInit) (*Session, error) {
	mode := init.relayMode
	if mode == "" {
		mode = "hls-proxy"
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	finishStart, closeCtx, err := r.beginStart()
	if err != nil {
		return nil, err
	}
	defer finishStart()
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
	if closeCtx != nil {
		stopCancel := context.AfterFunc(closeCtx, cancelStart)
		defer stopCancel()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	opts.URL = strings.TrimSpace(opts.URL)
	if opts.URL == "" {
		return nil, &RelayStartError{Mode: mode, Err: errors.New("播放地址为空")}
	}
	sess, err := r.startHTTPProxySessionWithInit(startCtx, baseAddr, startEpoch, opts, "", nil, init)
	if err != nil {
		return nil, &RelayStartError{Mode: mode, Err: err}
	}
	return sess, nil
}

// StartSession prepares a local playback URL (either HTTP/HLS proxy or FFmpeg local HLS transmuxer).
func (r *RelayServer) StartSession(ctx context.Context, opts StreamOptions) (*Session, error) {
	return r.startSession(ctx, opts, DetectRTSPRedirect)
}

func (r *RelayServer) startSession(ctx context.Context, opts StreamOptions, detectRedirect func(context.Context, string, string) (string, error)) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	finishStart, closeCtx, err := r.beginStart()
	if err != nil {
		return nil, err
	}
	defer finishStart()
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
	if closeCtx != nil {
		stopCancel := context.AfterFunc(closeCtx, cancelStart)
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
		origURL := opts.URL
		redir, probeErr := detectRedirect(startCtx, origURL, opts.UserAgent)
		if errors.Is(probeErr, errRelayRestrictedTarget) {
			return nil, &RelayStartError{Mode: "ffmpeg-hls", Err: errRelayRedirectRefused}
		}
		if probeErr == nil && redir != "" {
			scoped := scopeRTSPRedirect(origURL, redir, opts)
			if scoped.Refused {
				return nil, &RelayStartError{Mode: "ffmpeg-hls", Err: errRelayRedirectRefused}
			}
			// The origin's Connection nomination is computed against the
			// original header map. scopeRTSPRedirect strips Connection (and the
			// fields it nominates) on a cross-origin hop, and the dedicated
			// UserAgent/Referer fields live outside that map, so they must be
			// cleared here too: otherwise the configured agent the origin
			// declared hop-by-hop is restored on the redirected request.
			nominated := opts.connectionNominated()
			opts.nominatedHeaders = nominated
			// Keep an HTTP target from a public RTSP origin on the guarded
			// Go transport even when it needs FFmpeg transmuxing.
			opts.proxyRTSPRedirect = isHTTPRelayInput(scoped.URL) && !isRelayRestrictedHost(relayURLHostname(origURL))
			opts.URL = scoped.URL
			opts.Headers = scoped.Headers
			opts.Referer = scoped.Referer
			if _, hopByHop := nominated["user-agent"]; hopByHop {
				opts.UserAgent = ""
			}
			if _, hopByHop := nominated["referer"]; hopByHop {
				opts.Referer = ""
			}
		}
	}

	// A system-engine retry (DisableProbeEscalation) must stay on the system
	// path: probing may refine how the HTTP proxy serves the stream, but it may
	// never switch back to the FFmpeg transmux the caller just fell back from.
	// ForceTransmux is an explicit request, so it still wins.
	systemOnly := opts.DisableProbeEscalation && !opts.ForceTransmux
	if NeedsFFmpegTransmux(opts) {
		if !systemOnly {
			sess, err := r.startFFmpegHLSSession(startCtx, baseAddr, startEpoch, opts)
			if err != nil {
				return nil, &RelayStartError{Mode: "ffmpeg-hls", Err: err}
			}
			return sess, nil
		}
		// HTTP(S) inputs can still be carried by the proxy for the system
		// player; explicit FFmpeg transformations and non-HTTP inputs cannot.
		// Fail such retries with the system path's mode so the caller moves on
		// instead of silently repeating the FFmpeg engine.
		if reason := systemOnlyUnservableReason(opts); reason != "" {
			return nil, &RelayStartError{Mode: "hls-proxy", Err: errors.New(reason)}
		}
	}
	proxyExt := ""
	audioOnlyProxy := false
	var preselection *probedHLSPreselection
	if isHTTPRelayInput(opts.URL) {
		ext := strings.ToLower(relayInputExtension(opts.URL))
		nativeHLS := isLikelyHLSURL(opts.URL)
		hintedHEVCHLS := runtime.GOOS == "darwin" && nativeHLS && hasHEVCURLHint(opts.URL)
		// A URL spelled with an MP4 extension can still answer with an HLS
		// master playlist (shift endpoints commonly do: `/live/ch1.mp4?utc=`).
		// When the caller asked for HLS preselection, sniff only the entry
		// response's prefix: a playlist is probed and preselected as before,
		// while an ordinary MP4 falls through to the same fast .mp4 proxy path
		// below even when the origin cannot serve byte ranges (a full media
		// probe would otherwise escalate a tail-moov MP4 to FFmpeg).
		preselectMP4 := opts.HLSPreselect && !nativeHLS && isNativeMP4Extension(ext)
		if preselectMP4 && !probeEntryPlaylistPrefixWithPool(startCtx, opts, r.transportPool) {
			// Only a sniff that actually received a 2xx body beginning with
			// #EXTM3U justifies the full media probe. A failed or inconclusive
			// sniff (network error, 4xx/5xx, timeout, non-playlist body, or
			// only a MIME/redirect-suffix hint) keeps the native .mp4 proxy
			// fast path, so an ordinary MP4 is never escalated to FFmpeg just
			// because HLSPreselect was requested.
			preselectMP4 = false
		}
		if (!nativeHLS && !isNativeMP4Extension(ext)) || hintedHEVCHLS || preselectMP4 {
			probe := probeHTTPMediaWithPool(startCtx, opts, r.transportPool)
			opts.probedPlaylist = probe.isPlaylist
			opts.probedDASH = probe.isDASH
			preselection = probe.hlsPreselection
			audioOnlyProxy = probe.audioOnly
			if probe.isPlaylist {
				// AVPlayer handles HEVC HLS natively; the FFmpeg fMP4 escalation
				// is probe-driven, so a system-only retry must not take it.
				if !systemOnly && runtime.GOOS == "darwin" && probe.hevcHint {
					sess, err := r.startFFmpegHLSSessionWithProbe(startCtx, baseAddr, startEpoch, opts, &probe)
					if err != nil {
						return nil, &RelayStartError{Mode: "ffmpeg-hls", Err: err}
					}
					return sess, nil
				}
			} else if probe.isDASH {
				proxyExt = ".mpd"
				opts.HLSPreselect = false
			} else if probe.needsFFmpeg || probe.transcodeVideo || probe.unknownMP4Codec {
				// Same rule for raw TS, legacy containers and undecodable
				// codecs: probing normally escalates to FFmpeg, but a
				// system-only retry keeps the HTTP proxy so 自动 1's System
				// fallback never silently repeats the engine that just failed.
				if !systemOnly {
					sess, err := r.startFFmpegHLSSessionWithProbe(startCtx, baseAddr, startEpoch, opts, &probe)
					if err != nil {
						return nil, &RelayStartError{Mode: "ffmpeg-hls", Err: err}
					}
					return sess, nil
				}
			} else if probe.isMP4 {
				proxyExt = ".mp4"
				opts.HLSPreselect = false
			}
		}
	}
	sess, err := r.startHTTPProxySession(startCtx, baseAddr, startEpoch, opts, proxyExt, preselection)
	if err != nil {
		return nil, &RelayStartError{Mode: "hls-proxy", Err: err}
	}
	if sess != nil && audioOnlyProxy {
		sess.AudioOnly = true
	}
	return sess, nil
}

// systemOnlyUnservableReason reports why a DisableProbeEscalation retry cannot
// be carried by the system HTTP proxy, or "" when the proxy can serve it. The
// proxy cannot read non-HTTP schemes or local files, and it must not silently
// drop FFmpeg-only transformations (fusion audio, video filters, compatibility
// transcode, audio delay or track selection). Those retries fail cleanly on
// the system path instead of falling back into FFmpeg.
func systemOnlyUnservableReason(opts StreamOptions) string {
	if !isHTTPRelayInput(opts.URL) {
		return "该直播源需要 FFmpeg 转封装，系统播放器无法直接播放"
	}
	if opts.FusionAudioURL != "" || opts.usesVideoFilters() || opts.TranscodeVideo ||
		opts.ForceAVSync || opts.AudioDelayMs != 0 || opts.AudioTrackIndex > 0 || opts.ExplicitAudioTrack {
		return "该直播源启用了 FFmpeg 专属的音视频处理，系统播放器无法直接播放"
	}
	return ""
}

func validateRelayInput(rawURL, proxyURL string, allowLocalFile bool) error {
	if strings.TrimSpace(rawURL) == "" {
		return errors.New("播放地址为空")
	}
	if isLocalRelayInput(rawURL) {
		if !allowLocalFile {
			return errors.New("非本地文件播放路径禁止访问本地文件地址")
		}
		_, err := ResolveMediaInput(rawURL)
		return err
	}
	if !m3u.IsSupportedStreamURL(rawURL) || source.NormalizeMediaHost(relayURLHostname(rawURL)) == "" {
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
	return hasWindowsDrivePrefix(raw) || isWindowsUNCPath(raw)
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

// ResolveMediaInput returns one literal argv or libmpv loadfile argument.
// File URLs are decoded once. Stream URLs retain their original escaping.
func ResolveMediaInput(raw string) (string, error) {
	return ResolveMediaInputForOS(raw, runtime.GOOS)
}

// ResolveMediaInputForOS is ResolveMediaInput with an explicit target OS, so
// the built-in player, the external launcher and the relay share one decoder
// and the Windows path rules stay testable on every host.
func ResolveMediaInputForOS(raw, goos string) (string, error) {
	return resolveMediaInput(raw, goos == "windows")
}

func resolveMediaInput(raw string, windows bool) (string, error) {
	if isFileURI(raw) {
		path, host, err := fileURIPathParts(raw, windows)
		if err != nil {
			return "", err
		}
		// A file URL with a non-local authority names a share host, not a
		// path, on every OS: `file://evil.example/share/x` makes the player
		// open an SMB connection. `file:////media.example/x` has an empty
		// authority and stays a valid POSIX path, so the authority is judged
		// separately from the path text.
		if host != "" && !strings.EqualFold(host, "localhost") && fileURLRemoteShareHostRejected(host) {
			return "", errors.New("本地文件地址指向远程网络共享主机，已拒绝打开")
		}
		raw = path
	}
	if strings.IndexByte(raw, 0) >= 0 {
		return "", errors.New("播放地址包含非法控制字符")
	}
	if windows {
		// Win32 unifies '/' and '\' before opening a normalized path, so both
		// the spelling the caller supplied and the canonical spelling handed
		// to the player must clear the guard. Judging only the canonical form
		// would accept `//?/C:/../Videos/clip.mp4`: Win32 normalizes it to
		// `\\.\C:\..\Videos\clip.mp4` (climbing above the volume root), while
		// the literal `\\?\C:\..\Videos\clip.mp4` spelling skips normalization.
		if isWindowsPath(raw) && RemoteShareLocalPath(raw) {
			return "", errors.New("本地文件地址指向远程网络共享主机，已拒绝打开")
		}
		canonical := canonicalWindowsLocalPath(raw)
		if canonical != raw && isWindowsPath(canonical) && RemoteShareLocalPath(canonical) {
			return "", errors.New("本地文件地址指向远程网络共享主机，已拒绝打开")
		}
		raw = canonical
	}
	return raw, nil
}

// canonicalWindowsLocalPath rewrites the leading-separator spelling Win32
// unifies before opening a path. Only paths that begin with '/' change, which
// is exactly the rewrite defuseLeadingOption applies to an external player
// target, so validation and hand-off always see the same string.
func canonicalWindowsLocalPath(localPath string) string {
	if strings.HasPrefix(localPath, "/") {
		return strings.ReplaceAll(localPath, "/", `\`)
	}
	return localPath
}

// fileURIPathParts decodes a file:// URL into the path the target OS opens and
// reports the URL authority separately, so a remote share host is judged from
// the authority (u.Host) instead of from path text. Legacy playlists also put
// literal percent signs in file names (`file:///tmp/100%.mp4`); a malformed
// escape falls back to the shared literal-percent repair, so the external
// launcher, the relay and the built-in guard decode file URLs identically.
func fileURIPathParts(raw string, windows bool) (localPath, host string, err error) {
	tail := raw[len("file://"):]
	// Legacy playlists sometimes put a raw Windows path after file://. Only
	// Windows resolves '\' as a separator: on POSIX it is an ordinary file-name
	// character, so `file:///\archive.example/clip.mp4` must keep its literal
	// backslashes instead of turning into a different path.
	if windows {
		tail = strings.ReplaceAll(tail, `\`, "/")
	}
	if windows && hasURLPrefix(tail, "localhost/") {
		tail = tail[len("localhost"):]
	}
	head, _, _ := strings.Cut(tail, "/")
	decodedHead, _ := url.PathUnescape(head)
	// A drive letter or UNC server is an authority only to Windows, where the
	// path text after it belongs to the local path. On POSIX the same text is
	// literal path characters, so the Windows reading is not applied.
	if windows && isWindowsPath(decodedHead) {
		tail = "/" + tail
	}
	// In a Windows namespace path the question mark is a path component.
	// Preserve both separators, including for file:/// followed by a UNC path.
	if windows {
		afterSlashes := strings.TrimLeft(tail, "/")
		switch {
		case strings.HasPrefix(afterSlashes, "?/"):
			tail = "//%3F/" + afterSlashes[2:]
		case hasURLPrefix(afterSlashes, "%3f/"):
			tail = "//" + afterSlashes
		case strings.HasPrefix(tail, "///"):
			tail = "//" + afterSlashes
		}
	}
	u, parseErr := url.Parse("file://" + tail)
	if parseErr != nil && strings.Contains(raw, "%") {
		if fixed := escapeLiteralFilePercents(raw); fixed != raw {
			return fileURIPathParts(fixed, windows)
		}
	}
	if parseErr != nil || u.Path == "" || u.User != nil {
		return "", "", errors.New("无效的本地文件地址")
	}
	p := u.Path
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		p = "//" + u.Host + p
	} else if windows && strings.HasPrefix(p, "/") && (hasWindowsDrivePrefix(p[1:]) || strings.HasPrefix(p[1:], `\\`)) {
		p = p[1:]
	}
	if windows {
		// Win32 unifies '/' and '\' before opening a path, so the spelling the
		// caller supplied is the one Windows normalizes. Judging only the
		// converted spelling lets a file URL hide the forward-slash form that
		// climbs through the device namespace: `file:////?/C:/../Videos/clip.mp4`
		// decodes to `//?/C:/../Videos/clip.mp4`, which Win32 resolves to a
		// device path above the volume root, while the converted literal
		// `\\?\C:\..\Videos\clip.mp4` spelling is matched verbatim and would
		// pass. Both spellings must reach the same decision as the bare path.
		if isWindowsPath(p) && RemoteShareLocalPath(p) {
			return "", "", errors.New("本地文件地址指向远程网络共享主机，已拒绝打开")
		}
		p = strings.ReplaceAll(p, "/", `\`)
		if isWindowsPath(p) && RemoteShareLocalPath(p) {
			return "", "", errors.New("本地文件地址指向远程网络共享主机，已拒绝打开")
		}
	}
	return p, u.Host, nil
}

func relayInputExtension(raw string) string {
	if isLocalRelayInput(raw) {
		p, _ := ResolveMediaInput(raw)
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
	return hasURLPrefix(rawURL, "http://") || hasURLPrefix(rawURL, "https://")
}

func requiresGuardedHTTPInput(rawURL string) bool {
	if !isHTTPRelayInput(rawURL) {
		return false
	}
	if !isRelayRestrictedHost(relayURLHostname(rawURL)) {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	return err == nil && u.User != nil
}

func newSessionID() string {
	// 128 bits of entropy: session IDs appear in LAN-visible URLs, so a
	// guessable value (the old 48 bits) would let another host on the network
	// address a local playback session it never created.
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Session) registerAllowedURL(absURL string) string {
	return s.allowed.Register(absURL, source.HLSVariables{})
}

// errRelayRestrictedTarget rejects a redirect or a playlist URI that would take a
// public stream to an internal destination.
var errRelayRestrictedTarget = errors.New("relay 拒绝访问受限地址")

// relayRedirectPermitted checks the target of a redirect returned by the client.
func relayRedirectPermitted(resp *http.Response) bool {
	u, err := resp.Location()
	return err != nil || relayHostAllowed(u.Hostname(), false)
}

// isRelayRestrictedAddr reports whether addr is an internal destination: loopback,
// RFC1918 / ULA, link-local, 0.0.0.0/8, limited broadcast, carrier-grade NAT, or
// any other non-global-unicast address. It also checks the IPv4 endpoints carried
// by IPv6 transition addresses.
func isRelayRestrictedAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	return source.IsRestrictedMediaAddr(addr)
}

// relayParseHostIP parses host as an IP literal, including legacy IPv4 spellings.
func relayParseHostIP(host string) netip.Addr {
	return netx.ParseHostIP(host)
}

// isRelayRestrictedHost reports whether host names — or literally is — an internal
// destination. It only judges the literal spelling: a name that resolves to an
// internal address is caught after DNS by the dial guard.
func isRelayRestrictedHost(host string) bool {
	return source.IsRestrictedMediaHost(host)
}

func relayHostAllowed(host string, allowRestricted bool) bool {
	name := source.NormalizeMediaHost(host)
	return name != "" && (allowRestricted || !source.IsRestrictedMediaHost(name))
}

// relayRestrictedDialGuard validates every DNS answer before dialing any of
// them. The dialer receives only IP literals; the transport still owns the
// original HTTP host and uses it for TLS verification.
func relayRestrictedDialGuard(
	base func(context.Context, string, string) (net.Conn, error),
	lookupIP func(context.Context, string, string) ([]netip.Addr, error),
) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if !relayHostAllowed(host, false) {
			return nil, errRelayRestrictedTarget
		}
		literal, err := netip.ParseAddr(host)
		if err != nil {
			literal = relayParseHostIP(source.NormalizeMediaHost(host))
		}
		if literal.IsValid() {
			return base(ctx, network, net.JoinHostPort(literal.String(), port))
		}

		family := "ip"
		switch network {
		case "tcp4":
			family = "ip4"
		case "tcp6":
			family = "ip6"
		}
		resolved, err := lookupIP(ctx, family, host)
		if err != nil {
			return nil, err
		}
		if len(resolved) == 0 {
			return nil, errRelayRestrictedTarget
		}
		for _, ip := range resolved {
			if isRelayRestrictedAddr(ip) {
				return nil, errRelayRestrictedTarget
			}
		}
		return netx.DialValidatedIPs(ctx, network, port, resolved, base)
	}
}

type relayDialTransport struct {
	policy        func(*http.Request) (*url.URL, error)
	direct        *http.Transport
	proxied       *http.Transport
	altProto      map[string]http.RoundTripper
	externalHTTP2 source.ExternalHTTP2Config
}

type relaySelectedProxyKey struct{}

func (t *relayDialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || !relayHostAllowed(req.URL.Hostname(), false) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errRelayRestrictedTarget
	}
	// net/http validates the request and dispatches a caller-registered
	// URL-scheme handler before it consults Transport.Proxy, so a handler that
	// answers the request must not be shadowed by a proxy-policy error, and a
	// malformed header or trailer must be rejected before any caller handler
	// sees it. The external HTTP/2 configuration with a caller-provided
	// ClientConnPool takes the same precedence net/http gives it over altProto.
	// The direct and proxied transports are built with
	// CloneHTTPTransportWithoutCallerProtocols, so a handler that returns
	// http.ErrSkipAltProtocol runs once here and never again.
	if len(t.altProto) > 0 || t.externalHTTP2 != nil {
		if err := source.ValidateRequestForAltProtocol(req); err != nil {
			return nil, err
		}
		if altRT := source.CallerProtocolRoundTripper(t.altProto, t.externalHTTP2, req); altRT != nil {
			resp, nextReq, skipped, err := source.DispatchCallerProtocol(req, altRT)
			if !skipped {
				return resp, err
			}
			req = nextReq
		}
	}
	if t.policy == nil {
		return t.direct.RoundTrip(req)
	}
	// A retry layer above the guard attaches a routing memo; reuse the route it
	// pinned so a stateful policy cannot switch routes between attempts.
	proxy, err := source.ResolveProxyRoute(req, t.policy)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	if proxy == nil {
		return t.direct.RoundTrip(req)
	}
	ctx := context.WithValue(req.Context(), relaySelectedProxyKey{}, proxy)
	return t.proxied.RoundTrip(req.WithContext(ctx))
}

func (t *relayDialTransport) Unwrap() http.RoundTripper { return t.direct }

func (t *relayDialTransport) CloseIdleConnections() {
	t.direct.CloseIdleConnections()
	if t.proxied != nil {
		t.proxied.CloseIdleConnections()
	}
}

// isRelayDialGuarded reports whether client's transport already carries the
// relayDialTransport installed by guardRelayTransportToPublicDial, including
// under retry or same-origin wrapper layers. Rebuilding a guard from an
// already guarded client unwraps only its direct (proxy-free) half and would
// silently drop the configured ProxyURL or system proxy.
func isRelayDialGuarded(client *http.Client) bool {
	if client == nil {
		return false
	}
	transport := client.Transport
	for depth := 0; transport != nil && depth < 16; depth++ {
		if guard, ok := transport.(*relayDialTransport); ok {
			return guard != nil
		}
		unwrapper, ok := transport.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			return false
		}
		transport = unwrapper.Unwrap()
	}
	return false
}

// guardRelayTransportToPublicDial protects direct connections for a public
// initial origin. A configured proxy retains control of its own connections.
func guardRelayTransportToPublicDial(client *http.Client, opts StreamOptions) {
	// A second wrap would unwrap the existing guard and rebuild it from the
	// proxy-free direct half, dropping the proxy policy the client was built
	// with. Either guard already protects direct dials.
	if client == nil || isRelayDialGuarded(client) || source.IsRestrictedDialGuarded(client) {
		return
	}
	host := relayURLHostname(opts.URL)
	if isRelayRestrictedHost(host) {
		return
	}
	if client.Transport == nil {
		// net/http resolves a nil transport through the replaceable
		// http.DefaultTransport on every request. A custom RoundTripper there
		// owns its own connections and exposes no dialer to guard; installing a
		// synthesized transport would silently replace it.
		return
	}
	// Rebuild the stack instead of flattening it: a retrying client keeps its
	// retry/backoff layer around the new public-dial guard, protocol handlers
	// registered through RegisterProtocol are carried onto the rebuilt
	// transport by CloneHTTPTransport, and an opaque transport is left
	// untouched.
	rebuilt, changed := source.CloneClientTransport(client, source.TransportCloneOptions{
		WrapBase: func(direct *http.Transport) http.RoundTripper {
			return relayPublicDialGuard(direct, opts)
		},
	})
	if !changed {
		return
	}
	client.Transport = rebuilt.Transport
}

// relayPublicDialGuard splits direct from proxied traffic for a public initial
// origin. Direct dials are checked after DNS; a configured proxy owns its own
// connections and is reached through the selected proxy URL pinned into the
// request context. direct must be owned by the caller (a clone), because this
// function rewrites its dial hooks.
func relayPublicDialGuard(direct *http.Transport, opts StreamOptions) *relayDialTransport {
	// The guard takes ownership of the caller-registered handlers and the
	// external HTTP/2 configuration: it dispatches them itself, before the proxy
	// decision, exactly where net/http would. Both halves are rebuilt without
	// them so a handler that returns http.ErrSkipAltProtocol is invoked once per
	// request, never twice.
	altProto := source.CallerRegisteredProtocols(direct)
	externalHTTP2 := source.CallerExternalHTTP2Config(direct)
	guard := &relayDialTransport{policy: direct.Proxy, altProto: altProto, externalHTTP2: externalHTTP2}
	guard.direct = source.CloneHTTPTransportWithoutCallerProtocols(direct)
	guard.direct.Proxy = nil
	if guard.policy != nil {
		guard.proxied = source.CloneHTTPTransportWithoutCallerProtocols(direct)
		guard.proxied.Proxy = func(req *http.Request) (*url.URL, error) {
			proxy, _ := req.Context().Value(relaySelectedProxyKey{}).(*url.URL)
			return proxy, nil
		}
	}
	direct = guard.direct
	baseDial := direct.DialContext
	if baseDial == nil {
		baseDial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	dial := relayRestrictedDialGuard(baseDial, net.DefaultResolver.LookupNetIP)
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	direct.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return dial(ctx, network, addr)
	}
	// TLS must use the guarded socket. The transport verifies the original host
	// even though DialContext connects to a verified literal IP address.
	direct.DialTLSContext = nil
	direct.DialTLS = nil
	return guard
}

// relayURLHostname returns the hostname of rawURL, or "" when it does not parse.
func relayURLHostname(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return ""
	}
	return u.Hostname()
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

const (
	relayTransportPoolMaxEntries = 16
	relayTransportMaxIdlePerHost = 6
	relayTransportIdleTimeout    = 60 * time.Second
)

type relayTransportKey struct {
	proxyURL           string
	disableSystemProxy bool
	skipTLSVerify      bool
	dialGuardPublic    bool
	disableCompression bool
	timeout            time.Duration
	blockingReload     bool
	retrying           bool
	baseTransport      *http.Transport
}

type relayTransportEntry struct {
	key       relayTransportKey
	transport http.RoundTripper
	refs      int
	evicted   bool
	prev      *relayTransportEntry
	next      *relayTransportEntry
}

// relayTransportPool caches warm HTTP transports scoped strictly by proxy,
// TLS verification, compression, timeout, and SSRF dial-guard policy so TCP/TLS
// keep-alive connections are reused across probes, sessions, and channel zaps.
// Cookie jars remain per-session on the wrapping http.Client.
type relayTransportPool struct {
	mu      sync.Mutex
	maxSize int
	entries map[relayTransportKey]*relayTransportEntry
	evicted map[*relayTransportEntry]struct{}
	lruHead *relayTransportEntry // most recently used
	lruTail *relayTransportEntry // least recently used
	closed  bool
}

func newRelayTransportPool() *relayTransportPool {
	return &relayTransportPool{
		maxSize: relayTransportPoolMaxEntries,
		entries: make(map[relayTransportKey]*relayTransportEntry),
		evicted: make(map[*relayTransportEntry]struct{}),
	}
}

func (p *relayTransportPool) capLocked() int {
	if p.maxSize > 0 {
		return p.maxSize
	}
	return relayTransportPoolMaxEntries
}

func (p *relayTransportPool) lruPushFrontLocked(e *relayTransportEntry) {
	e.prev = nil
	e.next = p.lruHead
	if p.lruHead != nil {
		p.lruHead.prev = e
	} else {
		p.lruTail = e
	}
	p.lruHead = e
}

func (p *relayTransportPool) lruRemoveLocked(e *relayTransportEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else if p.lruHead == e {
		p.lruHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else if p.lruTail == e {
		p.lruTail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (p *relayTransportPool) lruMoveToFrontLocked(e *relayTransportEntry) {
	if p.lruHead == e {
		return
	}
	p.lruRemoveLocked(e)
	p.lruPushFrontLocked(e)
}

func closeIdleTransport(rt http.RoundTripper) {
	if rt == nil {
		return
	}
	if closer, ok := rt.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (p *relayTransportPool) releaser(entry *relayTransportEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.release(entry)
		})
	}
}

func (p *relayTransportPool) release(entry *relayTransportEntry) {
	if p == nil || entry == nil {
		return
	}
	var toClose http.RoundTripper
	p.mu.Lock()
	if entry.refs > 0 {
		entry.refs--
	}
	if entry.refs == 0 && (entry.evicted || p.closed) {
		delete(p.evicted, entry)
		toClose = entry.transport
	}
	p.mu.Unlock()
	if toClose != nil {
		closeIdleTransport(toClose)
	}
}

func (p *relayTransportPool) getOrCreate(key relayTransportKey, create func() (http.RoundTripper, error)) (http.RoundTripper, bool, func(), error) {
	unpooledRelease := func(rt http.RoundTripper) func() {
		var once sync.Once
		return func() {
			once.Do(func() {
				closeIdleTransport(rt)
			})
		}
	}
	if p == nil {
		rt, err := create()
		if err != nil {
			return nil, false, nil, err
		}
		return rt, false, unpooledRelease(rt), nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		rt, err := create()
		if err != nil {
			return nil, false, nil, err
		}
		return rt, false, unpooledRelease(rt), nil
	}
	if entry, ok := p.entries[key]; ok {
		p.lruMoveToFrontLocked(entry)
		entry.refs++
		rt := entry.transport
		p.mu.Unlock()
		return rt, true, p.releaser(entry), nil
	}
	p.mu.Unlock()

	rt, err := create()
	if err != nil {
		return nil, false, nil, err
	}

	var evicted http.RoundTripper
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return rt, false, unpooledRelease(rt), nil
	}
	if existing, ok := p.entries[key]; ok {
		p.lruMoveToFrontLocked(existing)
		existing.refs++
		out := existing.transport
		p.mu.Unlock()
		closeIdleTransport(rt)
		return out, true, p.releaser(existing), nil
	}
	if len(p.entries) >= p.capLocked() {
		if oldest := p.lruTail; oldest != nil {
			p.lruRemoveLocked(oldest)
			delete(p.entries, oldest.key)
			oldest.evicted = true
			if oldest.refs > 0 {
				p.evicted[oldest] = struct{}{}
			}
			evicted = oldest.transport
		}
	}
	entry := &relayTransportEntry{
		key:       key,
		transport: rt,
		refs:      1,
	}
	p.entries[key] = entry
	p.lruPushFrontLocked(entry)
	p.mu.Unlock()

	if evicted != nil {
		closeIdleTransport(evicted)
	}
	return rt, true, p.releaser(entry), nil
}

func (p *relayTransportPool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	transports := make([]http.RoundTripper, 0, len(p.entries)+len(p.evicted))
	for k, e := range p.entries {
		e.evicted = true
		e.prev = nil
		e.next = nil
		transports = append(transports, e.transport)
		delete(p.entries, k)
	}
	p.lruHead = nil
	p.lruTail = nil
	for e := range p.evicted {
		transports = append(transports, e.transport)
		if e.refs == 0 {
			delete(p.evicted, e)
		}
	}
	p.mu.Unlock()
	for _, rt := range transports {
		closeIdleTransport(rt)
	}
}

// poolableClientBaseTransport extracts the underlying *http.Transport of an
// app-managed HTTP client (source.NewHTTPClient / DefaultHTTPClient /
// app.httpClientForChannel / app.pooledHTTPClient) when proxyURL == "".
// Clients carrying a CookieJar, CheckRedirect hook, browserHandoffCookieTransport,
// restrictedDialTransport, custom RoundTripper, or caller-owned bare
// *http.Transport remain unpooled so caller-owned connection lifecycles and
// ephemeral cookies are never shared across sessions.
func poolableClientBaseTransport(client *http.Client, defTr *http.Transport) (baseTr *http.Transport, retrying bool, ok bool) {
	if client == nil {
		return defTr, false, true
	}
	if client.Jar != nil || client.CheckRedirect != nil {
		return nil, false, false
	}
	if client.Transport == nil {
		if defTr == nil {
			return nil, false, false
		}
		return defTr, false, true
	}
	rtType := reflect.TypeOf(client.Transport)
	if rtType == nil || rtType.Kind() != reflect.Pointer {
		return nil, false, false
	}
	elem := rtType.Elem()
	if elem.Name() != "retryingRoundTripper" ||
		(elem.PkgPath() != "binggantv/internal/source" && !strings.HasSuffix(elem.PkgPath(), "/internal/source")) {
		return nil, false, false
	}
	rv := reflect.ValueOf(client.Transport).Elem()
	if backoff := rv.FieldByName("backoff"); backoff.IsValid() && !backoff.IsNil() {
		return nil, false, false
	}
	if sleepFn := rv.FieldByName("sleep"); sleepFn.IsValid() && !sleepFn.IsNil() {
		return nil, false, false
	}
	unwrapper, hasUnwrap := client.Transport.(interface{ Unwrap() http.RoundTripper })
	if !hasUnwrap {
		return nil, false, false
	}
	tr, isHTTPTr := unwrapper.Unwrap().(*http.Transport)
	if !isHTTPTr || tr == nil {
		return nil, false, false
	}
	return tr, true, true
}

func relayTransportPoolKey(opts StreamOptions, blockingReload bool) (relayTransportKey, bool) {
	proxyURL := strings.TrimSpace(opts.ProxyURL)
	var defTr *http.Transport
	if tr, ok := http.DefaultTransport.(*http.Transport); ok && tr != nil {
		defTr = tr
	}
	baseTr := defTr
	retrying := false
	if opts.HTTPClient != nil && proxyURL == "" {
		var ok bool
		baseTr, retrying, ok = poolableClientBaseTransport(opts.HTTPClient, defTr)
		if !ok {
			// Respect caller-supplied custom HTTPClient without pooling or mutating it.
			return relayTransportKey{}, false
		}
	}
	skipTLS := baseTr != nil && baseTr.TLSClientConfig != nil && baseTr.TLSClientConfig.InsecureSkipVerify
	return relayTransportKey{
		proxyURL:           proxyURL,
		disableSystemProxy: proxyURL == "" && opts.DisableSystemProxy,
		skipTLSVerify:      skipTLS,
		dialGuardPublic:    !isRelayRestrictedHost(relayURLHostname(opts.URL)),
		disableCompression: nominatedHas(opts.connectionNominated(), "accept-encoding"),
		timeout:            opts.Timeout,
		blockingReload:     blockingReload,
		retrying:           retrying,
		baseTransport:      baseTr,
	}, true
}

func configurePooledHTTPTransport(tr *http.Transport) {
	if tr == nil {
		return
	}
	tr.MaxIdleConnsPerHost = relayTransportMaxIdlePerHost
	tr.IdleConnTimeout = relayTransportIdleTimeout
}

func buildStreamHTTPClientPooled(opts StreamOptions, pool *relayTransportPool) (*http.Client, bool, func(), error) {
	if pool != nil {
		if key, ok := relayTransportPoolKey(opts, false); ok {
			rt, pooled, release, err := pool.getOrCreate(key, func() (http.RoundTripper, error) {
				c, err := buildStreamHTTPClientUnguarded(opts)
				if err != nil {
					return nil, err
				}
				configurePooledHTTPTransport(baseHTTPTransport(c.Transport))
				guardRelayTransportToPublicDial(c, opts)
				return c.Transport, nil
			})
			if err != nil {
				return nil, false, nil, err
			}
			return &http.Client{Transport: rt, Timeout: 0}, pooled, release, nil
		}
	}
	client, err := buildStreamHTTPClient(opts)
	if err != nil {
		return nil, false, nil, err
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			client.CloseIdleConnections()
		})
	}
	return client, false, release, nil
}

func buildStreamHTTPClientPairPooled(opts StreamOptions, pool *relayTransportPool) (client *http.Client, releaseClient func(), blockingClient *http.Client, releaseBlocking func(), err error) {
	if pool != nil {
		if key, ok := relayTransportPoolKey(opts, false); ok {
			rt, _, releaseBase, err := pool.getOrCreate(key, func() (http.RoundTripper, error) {
				c, err := buildStreamHTTPClientUnguarded(opts)
				if err != nil {
					return nil, err
				}
				configurePooledHTTPTransport(baseHTTPTransport(c.Transport))
				guardRelayTransportToPublicDial(c, opts)
				return c.Transport, nil
			})
			if err != nil {
				return nil, nil, nil, nil, err
			}
			baseClient := &http.Client{Transport: rt, Timeout: 0}
			// Match unpooled source.HLSBlockingReloadClient(client): allocate a
			// separate blocking-reload transport whenever either opts.Timeout or
			// the underlying transport's ResponseHeaderTimeout is shorter than 20s.
			const minBlockingReloadTimeout = 20 * time.Second
			needsBlockingReload := opts.Timeout > 0 && opts.Timeout < minBlockingReloadTimeout
			if !needsBlockingReload && opts.Timeout <= 0 {
				if tr := baseHTTPTransport(rt); tr != nil && tr.ResponseHeaderTimeout > 0 && tr.ResponseHeaderTimeout < minBlockingReloadTimeout {
					needsBlockingReload = true
				} else if key.baseTransport != nil && key.baseTransport.ResponseHeaderTimeout > 0 && key.baseTransport.ResponseHeaderTimeout < minBlockingReloadTimeout {
					needsBlockingReload = true
				}
			}
			if needsBlockingReload {
				bKey := key
				bKey.blockingReload = true
				bRT, _, releaseB, bErr := pool.getOrCreate(bKey, func() (http.RoundTripper, error) {
					c, err := buildStreamHTTPClientUnguarded(opts)
					if err != nil {
						return nil, err
					}
					configurePooledHTTPTransport(baseHTTPTransport(c.Transport))
					bc := source.HLSBlockingReloadClient(c)
					guardRelayTransportToPublicDial(bc, opts)
					return bc.Transport, nil
				})
				if bErr != nil {
					if releaseBase != nil {
						releaseBase()
					}
					return nil, nil, nil, nil, bErr
				}
				return baseClient, releaseBase, &http.Client{Transport: bRT, Timeout: 0}, releaseB, nil
			}
			return baseClient, releaseBase, baseClient, nil, nil
		}
	}
	client, err = buildStreamHTTPClientUnguarded(opts)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	blockingClient = source.HLSBlockingReloadClient(client)
	guardRelayTransportToPublicDial(client, opts)
	if blockingClient != client {
		guardRelayTransportToPublicDial(blockingClient, opts)
	}
	var clientOnce sync.Once
	releaseClient = func() {
		clientOnce.Do(func() {
			client.CloseIdleConnections()
		})
	}
	if blockingClient != client {
		var blockingOnce sync.Once
		releaseBlocking = func() {
			blockingOnce.Do(func() {
				blockingClient.CloseIdleConnections()
			})
		}
	}
	return client, releaseClient, blockingClient, releaseBlocking, nil
}

func buildStreamHTTPClient(opts StreamOptions) (*http.Client, error) {
	client, err := buildStreamHTTPClientUnguarded(opts)
	if err != nil {
		return nil, err
	}
	// A stream whose entry URL is a public origin may only ever reach public
	// destinations, so its direct dials are checked after DNS. Local, LAN and
	// test-loopback sources are left exactly as built.
	guardRelayTransportToPublicDial(client, opts)
	return client, nil
}

func buildStreamHTTPClientUnguarded(opts StreamOptions) (*http.Client, error) {
	disableCompression := nominatedHas(opts.connectionNominated(), "accept-encoding")
	applyTimeout := func(tr *http.Transport) { applyStartupHeaderTimeout(tr, opts.Timeout) }
	if opts.HTTPClient != nil && strings.TrimSpace(opts.ProxyURL) == "" {
		cp := *opts.HTTPClient
		// Active media streams must not be truncated by a whole-request HTTP client Timeout,
		// while initial connection and response headers MUST honor opts.Timeout.
		cp.Timeout = 0
		// Rebuild the caller's stack layer by layer: a restricted-dial guard or
		// retry/backoff wrapper must survive startup, and a caller-supplied
		// proxy policy stays in force unless system-proxy use is disabled.
		rebuilt, _ := source.CloneClientTransport(&cp, source.TransportCloneOptions{
			DisableSystemProxy: opts.DisableSystemProxy,
			DefaultProxy:       source.SystemProxyDynamic,
			DisableCompression: disableCompression,
			Transform:          applyTimeout,
		})
		return rebuilt, nil
	}
	if strings.TrimSpace(opts.ProxyURL) != "" {
		u, err := source.ParseProxyURL("", opts.ProxyURL)
		if err != nil {
			return nil, err
		}
		tr := cloneDefaultHTTPTransport()
		tr.Proxy = http.ProxyURL(u)
		if disableCompression {
			tr.DisableCompression = true
		}
		applyStartupHeaderTimeout(tr, opts.Timeout)
		return &http.Client{Transport: tr, Timeout: 0}, nil
	}
	tr := cloneDefaultHTTPTransport()
	if opts.DisableSystemProxy {
		tr.Proxy = nil
	} else {
		tr.Proxy = source.SystemProxyDynamic
	}
	if disableCompression {
		tr.DisableCompression = true
	}
	applyStartupHeaderTimeout(tr, opts.Timeout)
	return &http.Client{Transport: tr, Timeout: 0}, nil
}

// cloneDefaultHTTPTransport returns a clone of http.DefaultTransport. The
// variable is replaceable at runtime, so a custom RoundTripper installed there
// must never make stream startup panic by failing an unchecked *http.Transport
// assertion; a fresh transport with net/http's default connection settings is
// used instead.
func cloneDefaultHTTPTransport() *http.Transport {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok && tr != nil {
		// CloneHTTPTransport keeps protocol handlers a caller registered on
		// http.DefaultTransport instead of silently dropping them.
		return source.CloneHTTPTransport(tr)
	}
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// requestExplicitGzip asks the origin for a gzip-coded full-body response unless
// the caller already chose an encoding or the origin nominated Accept-Encoding
// hop-by-hop. net/http's transport only adds "Accept-Encoding: gzip" itself — and
// then transparently decodes the response into resp.Uncompressed without any
// wire-byte counter — when the request carries no Accept-Encoding. An opaque
// RoundTripper hides the inner *http.Transport, but it still forwards to a
// transport that follows that rule, so sending the header explicitly is what
// makes the relay's own decoder (netx.DecodeGzipResponse) always run and always
// record the coded byte count a Content-Range total can be verified against.
// Only a visible transport that disables compression opts out; an opaque one
// cannot say, so it gets the explicit gzip.
func requestExplicitGzip(req *http.Request, transport http.RoundTripper, nominated map[string]struct{}) {
	if req == nil || req.Header.Get("Accept-Encoding") != "" {
		return
	}
	if nominatedHas(nominated, "accept-encoding") {
		return
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	if tr := baseHTTPTransport(transport); tr != nil && tr.DisableCompression {
		return
	}
	req.Header.Set("Accept-Encoding", "gzip")
}

// baseHTTPTransport returns the *http.Transport behind rt, following Unwrap()
// links so clients wrapped in retry or same-origin layers can still be cloned
// and reconfigured (headers timeout, system-proxy policy).
func baseHTTPTransport(rt http.RoundTripper) *http.Transport {
	for rt != nil {
		if tr, ok := rt.(*http.Transport); ok {
			return tr
		}
		unwrapper, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			return nil
		}
		rt = unwrapper.Unwrap()
	}
	return nil
}

// hasDNSRootDot reports whether rawHost carries a DNS root dot either directly
// or after IDNA ASCII mapping (such as U+3002, U+FF0E, or U+FF61), matching
// how net/http normalizes hostnames before dialing.
func hasDNSRootDot(rawHost string) bool {
	rawHost = strings.TrimSpace(rawHost)
	if rawHost == "" {
		return false
	}
	if strings.HasSuffix(rawHost, ".") {
		return true
	}
	ascii, err := idna.Lookup.ToASCII(rawHost)
	return err == nil && strings.HasSuffix(ascii, ".")
}

func canonicalOrigin(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if isLocalRelayInput(rawURL) {
		return ""
	}
	origin := source.CanonicalOrigin(rawURL)
	if origin == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || u == nil {
		return origin
	}
	rawHost := strings.TrimSpace(u.Hostname())
	if hasDNSRootDot(rawHost) {
		// Preserve DNS root trailing dot so search-relative "cam.example"
		// and DNS-rooted "cam.example." (or IDNA equivalents like "cam.example。")
		// stay distinct across redirects, HLS variant probes, playback, and cookies.
		if parsed, err := url.Parse(origin); err == nil && parsed != nil {
			host := parsed.Hostname()
			if host != "" && !strings.HasSuffix(host, ".") {
				// A DNS-rooted numeric name ("127.0.0.1.") is still a hostname,
				// not an address: its root dot is part of the name and must
				// survive even though the undotted spelling parses as an IPv4
				// literal. source.CanonicalOrigin strips the dot before this
				// point, so no IP check may suppress restoring it.
				host += "."
				if port := parsed.Port(); port != "" {
					return parsed.Scheme + "://" + net.JoinHostPort(host, port)
				}
				return parsed.Scheme + "://" + host
			}
		}
	}
	return origin
}

// canonicalRedirectOrigin returns a normalized "scheme://host:port" origin for
// every scheme an RTSP 302 Location may adopt, using each scheme's default
// port. source.CanonicalOrigin only understands HTTP(S), so using it here would
// report an RTSP origin as uncanonicalizable and strip its credentials on every
// same-origin redirect.
func canonicalRedirectOrigin(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	var defaultPort string
	switch scheme {
	case "http":
		defaultPort = "80"
	case "https", "rtmps":
		defaultPort = "443"
	case "rtsp":
		defaultPort = "554"
	case "rtsps":
		defaultPort = "322"
	case "rtmp":
		defaultPort = "1935"
	default:
		return ""
	}
	rawHost := strings.TrimSpace(u.Hostname())
	hasTrailingDot := hasDNSRootDot(rawHost)
	host := source.NormalizeMediaHost(rawHost)
	if host == "" {
		return ""
	}
	if hasTrailingDot {
		// Preserve DNS root trailing dot so search-relative "cam.example" and
		// DNS-rooted "cam.example." are never treated as the same origin. The
		// root dot wins over IP normalization: NormalizeMediaHost strips it, and
		// "127.0.0.1." is a DNS name, not the IPv4 literal "127.0.0.1".
		if !strings.HasSuffix(host, ".") {
			host += "."
		}
	} else if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	}
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return ""
		}
		port = strconv.Itoa(p)
	} else {
		port = defaultPort
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func isCredentialHeader(name string) bool {
	return source.IsCredentialHeader(name)
}

var errRelayRedirectRefused = errors.New("relay 拒绝跟随指向受限地址的重定向")

// relayRedirectScope describes how the RTSP 302 Location discovered by
// DetectRTSPRedirect may be adopted: the URL to continue with, the header set
// that may still follow it, and whether the redirect must be refused outright.
type relayRedirectScope struct {
	URL     string
	Headers map[string]string
	Referer string
	Refused bool
}

// scopeRTSPRedirect applies the same origin confinement an HTTP redirect hop
// gets from wrapRelayScopedClient to the RTSP 302 Location that StartSession
// adopts as its new input URL. A public origin whose Location points at an
// internal, loopback or metadata host is refused (SSRF pivot); any redirect
// that changes origin drops the origin-scoped headers and Referer so the
// initial provider's credentials are never replayed to the redirect target.
func scopeRTSPRedirect(origURL, redir string, opts StreamOptions) relayRedirectScope {
	if strings.ContainsRune(origURL, '\\') || strings.ContainsRune(redir, '\\') {
		return relayRedirectScope{Refused: true}
	}
	scope := relayRedirectScope{URL: origURL, Headers: opts.Headers, Referer: opts.Referer}
	orig, origErr := url.Parse(strings.TrimSpace(origURL))
	target, targetErr := url.Parse(strings.TrimSpace(redir))
	if origErr != nil || targetErr != nil {
		return scope
	}
	if !target.IsAbs() {
		target = orig.ResolveReference(target)
	}
	if host := target.Hostname(); host != "" && !relayHostAllowed(host, isRelayRestrictedHost(orig.Hostname())) {
		return relayRedirectScope{Refused: true}
	}
	redir = target.String()
	// A scheme the relay cannot dial would only turn the redirect into a
	// confusing downstream failure; keep the working origin instead.
	if !isRelayRedirectScheme(redir) || !m3u.IsSupportedStreamURL(redir) {
		return scope
	}
	// Redirect targets can be rtsp://, rtmps:// or rtmp:// as well as HTTP(S),
	// so origin equality must compare those schemes and their default ports.
	origOrigin, redirOrigin := canonicalRedirectOrigin(origURL), canonicalRedirectOrigin(redir)
	// An origin either side cannot canonicalize can never be proven equal, so
	// it is treated as cross-origin and loses its scoped credentials.
	if origOrigin == "" || redirOrigin == "" || origOrigin != redirOrigin {
		// StripCredentialHeaders removes the Connection header, so capture the
		// origin's nomination first; otherwise a nominated cross-origin-safe
		// field (Accept, User-Agent, ...) would survive the strip.
		scope.Headers = stripNominatedHeaders(stripOriginScopedHeaders(opts.Headers), opts.connectionNominated())
		scope.Referer = ""
		target.User = nil
	} else if target.User == nil && orig != nil && orig.User != nil {
		// An absolute same-origin Location may omit the userinfo the original
		// input URL carried; those credentials still belong to this origin.
		target.User = orig.User
	}
	scope.URL = target.String()
	return scope
}

// isRelayRedirectScheme reports whether the relay can dial scheme at all. The
// redirect target must stay on a transport the proxy and FFmpeg know how to
// open; udp/rtp/mms locations are dropped rather than half-applied.
func isRelayRedirectScheme(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "rtsp", "rtsps", "http", "https", "rtmp", "rtmps":
		return true
	default:
		return false
	}
}

// stripOriginScopedHeaders clones headers keeping only the headers that are
// explicitly safe to send across origins, matching how a cross-origin HTTP
// redirect hop is scrubbed by wrapRelayScopedClient.
func stripOriginScopedHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return headers
	}
	var out map[string]string
	for k, v := range headers {
		if !source.IsCrossOriginSafeHeader(k) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(headers))
		}
		out[k] = v
	}
	return out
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

// isPartialHLSPrefix reports whether sniffed is a truncated beginning of an HLS
// playlist. A short range probe (for example AVPlayer's "Range: bytes=0-1") can
// stop inside the UTF-8 BOM or after only a few bytes of "#EXTM3U"; only such a
// prefix justifies fetching the same URI again without a Range header.
func isPartialHLSPrefix(sniffed []byte) bool {
	const playlistMagic = "#EXTM3U"
	// One or two bytes of the UTF-8 BOM are indistinguishable from the start
	// of a genuinely binary body without the rest of the manifest.
	if len(sniffed) > 0 && len(sniffed) < len("\xef\xbb\xbf") && bytes.HasPrefix([]byte("\xef\xbb\xbf"), sniffed) {
		return true
	}
	rest := bytes.TrimSpace(bytes.TrimPrefix(sniffed, []byte("\xef\xbb\xbf")))
	if len(rest) == 0 {
		return len(sniffed) < 16
	}
	// Up to the exact "#EXTM3U" token without a following delimiter may still
	// be "#EXTM3Ufoo" or a real playlist cut off by a short range (e.g. bytes=0-6).
	return len(rest) <= len(playlistMagic) && bytes.HasPrefix([]byte(playlistMagic), rest)
}

// partialResponseOffset returns the offset only when a 206 has a single,
// well-formed Content-Range.
func partialResponseOffset(resp *http.Response) (uint64, bool) {
	if resp == nil || resp.StatusCode != http.StatusPartialContent {
		return 0, false
	}
	values := resp.Header.Values("Content-Range")
	if len(values) != 1 {
		return 0, false
	}
	first, _, _, _, ok := netx.ParseByteContentRange(values[0])
	return first, ok
}

// relayReplayedBody replays the bytes an inspection sampled before continuing
// with the untouched upstream body, so a response that turns out not to be the
// inspected manifest still streams through byte for byte.
type relayReplayedBody struct {
	prefix   *bytes.Buffer
	upstream io.ReadCloser
}

func (b *relayReplayedBody) Read(p []byte) (int, error) {
	if b.prefix != nil && b.prefix.Len() > 0 {
		return b.prefix.Read(p)
	}
	return b.upstream.Read(p)
}

func (b *relayReplayedBody) Close() error {
	return b.upstream.Close()
}

const (
	// maxPartialGzipHLSSample matches netx's compressed sample cap for a
	// zero-offset partial response.
	maxPartialGzipHLSSample = 128 << 10
	// maxPartialGzipHLSPlaintext bounds the decompressed prefix examined for the
	// HLS signature, matching the relay's playlist budget.
	maxPartialGzipHLSPlaintext = 8 << 20
	// maxPartialGzipDASHPrefix bounds the decompressed XML preamble buffered to
	// classify a DASH manifest, matching the plaintext preamble budget.
	maxPartialGzipDASHPrefix = maxDASHXMLPreambleBytes
)

// relayGzipManifestKind classifies the manifest a gzip-encoded 206 body starts
// with.
type relayGzipManifestKind uint8

const (
	relayGzipNotManifest relayGzipManifestKind = iota
	relayGzipHLSManifest
	relayGzipDASHManifest
)

// inspectRelayPartialGzipManifest inspects a 206 for a gzip-encoded HLS
// playlist or DASH manifest, including ranges with a nonzero or unknown
// offset. A gzip member can begin anywhere. Every byte the inspection consumes
// is replayed on resp.Body. The boolean reports an inconclusive sample due
// to a truncated body or an exhausted sniff budget, so the caller can retry
// once without a Range. HLS and DASH are classified from the same sample, so a
// compressed partial DASH manifest is never treated as opaque media merely
// because it is not an HLS playlist.
func inspectRelayPartialGzipManifest(resp *http.Response, dashScoped bool) (relayGzipManifestKind, bool) {
	if resp == nil || !netx.HasGzipEncoding(resp) ||
		resp.StatusCode != http.StatusPartialContent {
		return relayGzipNotManifest, false
	}
	upstream := resp.Body
	var sampled bytes.Buffer
	resp.Body = &relayReplayedBody{prefix: &sampled, upstream: upstream}
	wire := io.TeeReader(io.LimitReader(upstream, maxPartialGzipHLSSample), &sampled)
	reader, err := gzip.NewReader(bufio.NewReader(wire))
	if err != nil {
		// A truncated gzip header is ambiguous; only bytes that do start like a
		// gzip member qualify as a cut-off manifest.
		if bytes.HasPrefix(sampled.Bytes(), []byte{0x1f, 0x8b}) &&
			(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return relayGzipNotManifest, true
		}
		return relayGzipNotManifest, false
	}
	defer func() { _ = reader.Close() }()
	var hls netx.HLSPrefixScanner
	hlsState := netx.HLSPrefixNeedMore
	dashPrefix := make([]byte, 0, 4096)
	dashDecided := false
	var buf [4096]byte
	total := 0
	for {
		n, readErr := reader.Read(buf[:])
		if n > 0 {
			total += n
			if hlsState == netx.HLSPrefixNeedMore {
				hlsState = hls.Feed(buf[:n])
				if hlsState == netx.HLSPrefixPlaylist {
					return relayGzipHLSManifest, false
				}
			}
			if !dashDecided {
				if room := maxPartialGzipDASHPrefix - len(dashPrefix); room > 0 {
					dashPrefix = append(dashPrefix, buf[:min(n, room)]...)
				}
				if looksLikeDASH(dashPrefix, dashScoped) {
					return relayGzipDASHManifest, false
				}
				if !dashXMLPreambleIncomplete(dashPrefix) {
					dashDecided = true
				} else if len(dashPrefix) >= maxPartialGzipDASHPrefix {
					return relayGzipNotManifest, true
				}
			}
			if hlsState != netx.HLSPrefixNeedMore && dashDecided {
				return relayGzipNotManifest, false
			}
			if total >= maxPartialGzipHLSPlaintext {
				return relayGzipNotManifest, true
			}
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.ErrUnexpectedEOF) {
			return relayGzipNotManifest, true
		}
		if !errors.Is(readErr, io.EOF) {
			return relayGzipNotManifest, false
		}
		// A complete gzip member ended before either manifest type was
		// confirmed and the other was ruled out.
		if hls.Finish() == netx.HLSPrefixPlaylist {
			return relayGzipHLSManifest, false
		}
		if !dashDecided && looksLikeDASH(dashPrefix, dashScoped) {
			return relayGzipDASHManifest, false
		}
		return relayGzipNotManifest, true
	}
}

// nominatedHas reports whether name is in the Connection nomination set.
// Names are normally stored lower-cased by connectionNominatedHeaders, but
// callers and tests may supply a hand-built set, so match case-insensitively.
func nominatedHas(nominated map[string]struct{}, name string) bool {
	if _, ok := nominated[name]; ok {
		return true
	}
	for candidate := range nominated {
		if strings.EqualFold(candidate, name) {
			return true
		}
	}
	return false
}

// wrapSameOriginClientWithJarNominated clones base with a same-origin redirect
// policy and the origin's Connection nomination. Callers that captured the
// nomination before a credential strip removed the Connection header (the HLS
// preselection request builder) must pass it here: Go re-adds Referer itself on
// every hop, and a deleted User-Agent key makes the transport fall back to its
// own agent.
func wrapSameOriginClientWithJarNominated(base *http.Client, jar *originScopedCookieJar, requestURL string, nominated map[string]struct{}) *http.Client {
	// An unknown request URL says nothing about whether the stream is public, and
	// only a stream known to be public has its redirects restricted.
	allowRestricted := true
	if host := relayURLHostname(requestURL); host != "" {
		allowRestricted = isRelayRestrictedHost(host)
	}
	return wrapRelayScopedClientNominated(base, jar, requestURL, allowRestricted, nominated)
}

// wrapRelayScopedClient strips cross-origin credentials and limits redirects
// from public streams to public destinations.
func wrapRelayScopedClient(base *http.Client, jar *originScopedCookieJar, requestURL string, allowRestrictedTargets bool) *http.Client {
	return wrapRelayScopedClientNominated(base, jar, requestURL, allowRestrictedTargets, nil)
}

// disableCompressionRoundTripper returns rt with every reachable
// *http.Transport cloned with DisableCompression set, rebuilding the relay's
// dial-guard wrapper instead of flattening it so its public-dial policy and
// proxy selection survive. It reports false when no transport had to change
// (or an opaque wrapper hides the connection setup). net/http's transport
// injects "Accept-Encoding: gzip" on any GET without a Range, regardless of
// which headers the caller set, so this is the only way to keep a
// Connection-nominated Accept-Encoding off the wire.
func disableCompressionRoundTripper(rt http.RoundTripper) (http.RoundTripper, bool) {
	switch layer := rt.(type) {
	case *http.Transport:
		if clone, changed := source.DisableTransportCompression(layer); changed {
			return clone, true
		}
		return rt, false
	case *relayDialTransport:
		if layer == nil || layer.direct == nil {
			return rt, false
		}
		direct, directChanged := disableCompressionRoundTripper(layer.direct)
		proxied, proxiedChanged := disableCompressionRoundTripper(layer.proxied)
		if !directChanged && !proxiedChanged {
			return rt, false
		}
		clone := *layer
		clone.direct = direct.(*http.Transport)
		if layer.proxied != nil {
			clone.proxied = proxied.(*http.Transport)
		} else {
			clone.proxied = nil
		}
		return &clone, true
	default:
		return rt, false
	}
}

// transportOwnsCookieJar reports whether any wrapper in rt's transport chain
// already manages request/response cookies (such as a browser handoff cookie
// transport). When true, the relay leaves cp.Jar nil so net/http neither runs
// a competing raw cookie jar alongside it nor strips explicitly configured
// Cookie headers across redirects when Set-Cookie sets a differently-scoped
// cookie of the same name.
func transportOwnsCookieJar(rt http.RoundTripper) bool {
	type cookieManager interface {
		ManagesCookies() bool
	}
	type unwrapper interface {
		Unwrap() http.RoundTripper
	}
	for seen := 0; rt != nil && seen < 16; seen++ {
		if cm, ok := rt.(cookieManager); ok && cm.ManagesCookies() {
			return true
		}
		u, ok := rt.(unwrapper)
		if !ok {
			break
		}
		rt = u.Unwrap()
	}
	return false
}

// wrapRelayScopedClientNominated is wrapRelayScopedClient with the origin's
// Connection nomination. The nomination is applied on every redirect hop:
// Go's client copies the previous request headers and re-adds Referer itself,
// so without this a nominated field (Referer included) reappears on the
// redirected upstream request even though the initial template dropped it.
func wrapRelayScopedClientNominated(base *http.Client, jar *originScopedCookieJar, requestURL string, allowRestrictedTargets bool, nominated map[string]struct{}) *http.Client {
	if base == nil {
		tr := cloneDefaultHTTPTransport()
		base = &http.Client{Transport: tr, Timeout: 0}
	}
	cp := *base
	// A nominated Accept-Encoding never reaches the origin. Deleting the header
	// is not enough: the transport would inject its own gzip on the wire, and an
	// empty header value still counts as unset. Cloning the transport with
	// DisableCompression is the only reliable suppression; the clone owns its
	// idle connections, which close on its IdleConnTimeout like any transport's.
	if nominatedHas(nominated, "accept-encoding") {
		if disabled, changed := disableCompressionRoundTripper(cp.Transport); changed {
			cp.Transport = disabled
		} else if disabledClient, changed := source.WithDisabledCompression(&cp); changed {
			cp.Transport = disabledClient.Transport
		}
	}
	origCheck := base.CheckRedirect
	// A nominated Cookie is hop-by-hop. Deleting the Cookie header inside
	// CheckRedirect is not enough: net/http adds jar cookies in Client.send
	// after CheckRedirect returns, so a Set-Cookie from the previous response
	// would be replayed on the next hop. Detaching the jar keeps it from both
	// storing and resending cookies for this redirect chain.
	nominatedCookie := nominatedHas(nominated, "cookie")
	var hopJar *hopScopedCookieJar
	if nominatedCookie || transportOwnsCookieJar(cp.Transport) {
		cp.Jar = nil
	} else if jar != nil {
		hopJar = &hopScopedCookieJar{base: jar, startOrigin: canonicalOrigin(requestURL)}
		cp.Jar = hopJar
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL == nil || !relayHostAllowed(req.URL.Hostname(), allowRestrictedTargets) {
			return errRelayRestrictedTarget
		}
		var redirectErr error
		if origCheck != nil {
			redirectErr = origCheck(req, via)
		} else if len(via) >= 10 {
			redirectErr = errors.New("stopped after 10 redirects")
		}
		if req.URL == nil || !relayHostAllowed(req.URL.Hostname(), allowRestrictedTargets) {
			return errRelayRestrictedTarget
		}
		if redirectErr != nil {
			return redirectErr
		}
		if len(via) > 0 {
			startOrigin := canonicalRedirectOrigin(via[0].URL.String())
			same := startOrigin != "" && canonicalRedirectOrigin(req.URL.String()) == startOrigin
			if same {
				for _, prev := range via[1:] {
					if canonicalRedirectOrigin(prev.URL.String()) != startOrigin {
						same = false
						break
					}
				}
			}
			if !same {
				if hopJar != nil {
					hopJar.leftOrigin.Store(true)
				}
				for k := range req.Header {
					if !source.IsCrossOriginSafeHeader(k) {
						delete(req.Header, k)
					}
				}
				if req.URL != nil {
					req.URL.User = nil
				}
				// Go carries a custom Host override across a non-absolute
				// redirect (a relative path, and also a scheme-relative
				// "//host/path" Location), so a cross-origin hop would send the
				// previous origin's virtual host to the new destination. Clear
				// it unconditionally; the transport then uses the destination's
				// own host.
				req.Host = ""
				for k := range req.Header {
					if strings.EqualFold(k, "host") {
						delete(req.Header, k)
					}
				}
			}
		}
		// A Connection header declares these fields hop-by-hop for the origin's
		// connection, so no redirect hop may carry them either. Scan map keys
		// directly so noncanonical keys inserted by a caller's CheckRedirect
		// cannot survive Header.Del.
		for k := range req.Header {
			if nominatedHas(nominated, k) {
				delete(req.Header, k)
			}
		}
		if nominatedHas(nominated, "user-agent") {
			// Deleting the key would make net/http fall back to its own
			// "Go-http-client/1.1" on this hop. An empty value keeps the key
			// present, so a nominated User-Agent stays absent across redirects.
			req.Header["User-Agent"] = []string{""}
		}
		if nominatedHas(nominated, "host") {
			req.Host = ""
		}
		if nominatedHas(nominated, "authorization") && req.URL != nil {
			// Prevent net/http from regenerating Basic Authorization from
			// URL userinfo on a same-origin hop when Authorization is nominated.
			req.URL.User = nil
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
	// A probed playlist outranks the file-name heuristic: a shift endpoint
	// spelled with a media extension (`/live/ch1.mp4?utc=...`) can serve a
	// live HLS playlist, and treating it as finite would keep every segment
	// (-hls_list_size 0, no delete_segments) while the origin keeps appending.
	// Only a probe that saw a plain finite file may fall back to the name.
	return !isOpenFlussonicStream(opts.URL) &&
		(opts.IsFinite || (!opts.probedLiveMP4 && !opts.probedPlaylist && !opts.probedDASH && isLikelyFiniteMedia(opts.URL)))
}

const (
	maxFinitePlaylistProbeBytes = 2 << 20
	maxDASHProbeBytes           = 64 << 10
)

type httpMediaProbe struct {
	hlsPreselection    *probedHLSPreselection
	finite             bool
	dashDynamic        bool
	knownLength        bool
	isPlaylist         bool
	isDASH             bool
	isMP4              bool
	isFLV              bool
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
	flvVideoCodec      string
	flvAudioCodec      string
	flvHasVideo        bool
	flvEightBitH264    bool
}

type probedHLSPreselection struct {
	resolution *HLSResolution
	jar        *originScopedCookieJar
}

type httpMediaSample struct {
	body           []byte
	complete       bool
	knownLength    bool
	mp4Signature   bool
	mp4            mp4Media
	flv            flvMedia
	transcodeVideo bool
	needsMore      bool
}

// probeHTTPMedia shares one deadline across byte sampling, playlist reads and the first variant.
func probeHTTPMedia(ctx context.Context, opts StreamOptions) httpMediaProbe {
	return probeHTTPMediaWithPool(ctx, opts, nil)
}

func probeHTTPMediaWithPool(ctx context.Context, opts StreamOptions, pool *relayTransportPool) httpMediaProbe {
	checkOtherCodecs := NeedsFFmpegTransmux(opts) && !opts.TranscodeVideo && !opts.usesVideoFilters()
	legacyContainer := isLegacyVideoExtension(strings.ToLower(relayInputExtension(opts.URL)))
	probe := httpMediaProbe{unknownVideoCodec: checkOtherCodecs && legacyContainer}
	client, _, releaseClient, err := buildStreamHTTPClientPooled(opts, pool)
	if err != nil {
		return probe
	}
	if releaseClient != nil {
		defer releaseClient()
	}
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
	// A probe of a public stream must not follow a redirect to an internal
	// destination, even though the variant URL itself came from a playlist.
	allowRestricted := isRelayRestrictedHost(relayURLHostname(opts.URL))
	nominated := opts.connectionNominated()
	requestWithCtx := func(reqCtx context.Context, method, target string, ranged bool) (*http.Response, error) {
		req, err := http.NewRequestWithContext(reqCtx, method, target, nil)
		if err != nil {
			return nil, err
		}
		if !relayHostAllowed(req.URL.Hostname(), allowRestricted) {
			return nil, errRelayRestrictedTarget
		}
		source.ForwardHLSDeliveryDirectives(req.URL, nil)
		applyRelayProbeHeaders(req, opts, nominated)
		if canonicalOrigin(target) != origin {
			req.Host = req.URL.Host
			req.URL.User = nil
			for k := range req.Header {
				if isCredentialHeader(k) {
					delete(req.Header, k)
				}
			}
		}
		req.Header.Del("Range")
		if ranged {
			// A Connection nomination makes Range hop-by-hop: the probe must not
			// restore a field the origin declared unusable on this connection.
			if !nominatedHas(nominated, "range") {
				req.Header.Set("Range", "bytes=0-511")
			}
		} else if method == http.MethodGet && req.Header.Get("Accept-Encoding") == "" &&
			!nominatedHas(nominated, "accept-encoding") {
			// Decode explicitly so the wire length is still visible to the probe.
			req.Header.Set("Accept-Encoding", "gzip")
		}
		return wrapRelayScopedClientNominated(client, jar, target, allowRestricted, nominated).Do(req)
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
				var limit int64 = maxFinitePlaylistProbeBytes
				incrementalRead := false
				incrementalEOF := false
				if !ranged && (knownHLS || probeIsHLS(resp)) {
					sample.body, err = io.ReadAll(io.LimitReader(resp.Body, limit))
				} else if resp.StatusCode == http.StatusOK && probeMediaType(resp) == dashMediaType {
					limit = maxDASHProbeBytes
					incrementalRead = true
					sample.body, incrementalEOF, err = readDASHProbePrefix(resp.Body, nil, int(limit), true)
				} else {
					limit = 512
					if retryRange && resp.Uncompressed {
						// Read past the initial signature to catch a cut-off gzip member.
						limit = 1 << 20
					}
					sample.body, err = io.ReadAll(io.LimitReader(resp.Body, limit))
					truncated = retryRange && resp.Uncompressed &&
						(errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, gzip.ErrChecksum) || (len(sample.body) == 0 && err == nil))
					if err == nil && !ranged && probePlaylist(sample.body) != nil {
						limit = maxFinitePlaylistProbeBytes
						rest, readErr := io.ReadAll(io.LimitReader(resp.Body, limit-int64(len(sample.body))))
						sample.body, err = append(sample.body, rest...), readErr
					} else if err == nil && resp.StatusCode == http.StatusOK && int64(len(sample.body)) == limit &&
						(probeMediaType(resp) == dashMediaType || looksLikeDASH(sample.body, false) || dashXMLPreambleIncomplete(sample.body)) &&
						dashMPDPresentationType(sample.body) == dashMPDUnknown {
						limit = maxDASHProbeBytes
						incrementalRead = true
						knownDASHResp := probeMediaType(resp) == dashMediaType || looksLikeDASH(sample.body, false)
						sample.body, incrementalEOF, err = readDASHProbePrefix(resp.Body, sample.body, int(limit), knownDASHResp)
					} else if err == nil {
						prefix := mediaPrefix{data: sample.body, rest: resp.Body}
						switch {
						case bytes.HasPrefix(sample.body, ebmlMagic):
							sample.transcodeVideo = probeEBMLVideo(&prefix, 0, maxContainerProbeBytes, 0)
						case bytes.HasPrefix(sample.body, []byte("FLV")):
							sample.flv = probeFLVMedia(&prefix)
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
				// A full OK response that reached EOF before the sampling cap
				// can be reused. A 206 or a body clipped at the cap cannot.
				reachedEOF := int64(len(sample.body)) < limit
				if incrementalRead {
					reachedEOF = incrementalEOF
				}
				sample.complete = err == nil && reachedEOF &&
					resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Range") == ""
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

	knownHLS := isLikelyHLSURL(opts.URL)
	// Skip synchronous HTTP HEAD: many IPTV origins reject, drop, or stall HEAD
	// before we immediately issue GET anyway. Go straight to GET (ranged for
	// non-HLS, full for known HLS) on the warm transport.
	var head *http.Response
	headHasLength := false
	headIsMP4 := false
	ranged := !knownHLS
	resp, sample, err := get(opts.URL, ranged, knownHLS, headHasLength, headIsMP4)
	if ranged && resp != nil && (resp.StatusCode == http.StatusRequestedRangeNotSatisfiable ||
		resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusMethodNotAllowed ||
		resp.StatusCode == http.StatusNotImplemented) {
		probe.rejectedRange = true
		ranged = false
		resp, sample, err = get(opts.URL, ranged, knownHLS, headHasLength, headIsMP4)
	}
	// The length and byte ranges describe the XML document, not the
	// presentation. Classify DASH before using either as a finite-media hint.
	dashResponse := resp != nil && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) &&
		probeMediaType(resp) == dashMediaType
	isDASH := dashResponse || looksLikeDASH(sample.body, false) || (head != nil && probeMediaType(head) == dashMediaType)
	dashBody := sample.body
	if (isDASH && dashMPDPresentationType(dashBody) == dashMPDUnknown && !sample.complete) ||
		(!isDASH && !sample.complete && dashXMLPreambleIncomplete(sample.body)) {
		if dashResp, dashErr := request(http.MethodGet, opts.URL, false); dashErr == nil {
			if dashResp.StatusCode == http.StatusOK && netx.DecodeGzipResponse(dashResp) == nil {
				knownDASHResp := isDASH || probeMediaType(dashResp) == dashMediaType
				fullBody, _, _ := readDASHProbePrefix(dashResp.Body, nil, maxDASHProbeBytes, knownDASHResp)
				if len(fullBody) > 0 {
					if dashMPDPresentationType(fullBody) != dashMPDUnknown ||
						looksLikeDASH(fullBody, false) ||
						len(fullBody) >= len(dashBody) {
						dashBody = fullBody
					}
					if !isDASH && (probeMediaType(dashResp) == dashMediaType || looksLikeDASH(fullBody, false)) {
						isDASH = true
					}
				}
			}
			_ = dashResp.Body.Close()
		}
	}
	if isDASH {
		dashType := dashMPDPresentationType(dashBody)
		return httpMediaProbe{
			isDASH:      true,
			finite:      dashType == dashMPDStatic,
			dashDynamic: dashType == dashMPDDynamic,
		}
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
			(probeMediaType(resp) == "video/mp2t" || source.HasMPEGTransportStreamPrefix(sample.body)) {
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
		probe.transcodeVideo = probe.transcodeVideo || sample.transcodeVideo || sample.mp4.transcodeVideo || sample.flv.transcodeVideo || probeIsWebM(resp)
		probe.isMP4 = sample.mp4Signature || sample.mp4.layout != mp4Unrecognized || probeIsMP4(resp) || headIsMP4
		probe.isFLV = sample.flv.recognized || bytes.HasPrefix(sample.body, []byte("FLV")) ||
			probeMediaType(resp) == "video/x-flv" || probeMediaType(resp) == "video/flv"
		if sample.flv.recognized {
			probe.flvVideoCodec = sample.flv.videoCodec
			probe.flvAudioCodec = sample.flv.audioCodec
			probe.flvHasVideo = sample.flv.hasVideo
			probe.flvEightBitH264 = sample.flv.h264EightBit
			if sample.flv.videoCodec == "hevc" {
				probe.isHEVC = true
			}
		}
		probe.isHEVC = probe.isHEVC || (sample.mp4.isHEVC && sample.mp4.videoCodecKnown)
		probe.audioOnly = (sample.mp4.videoCodecKnown && sample.mp4.hasAudio && !sample.mp4.hasVideo) ||
			(sample.flv.recognized && sample.flv.hasAudio && !sample.flv.hasVideo && !sample.flv.expectsVideo)
		probe.transcodeVideo = probe.transcodeVideo || (probe.isHEVC && runtime.GOOS != "darwin")
		probe.unknownMP4Codec = probe.unknownMP4Codec ||
			(sample.mp4.layout != mp4Unrecognized && !sample.mp4.videoCodecKnown)
		legacyMedia := probeNeedsFFmpeg(resp, sample.body) || (head != nil && probeNeedsFFmpeg(head, nil))
		flvCodecResolved := sample.flv.recognized && (sample.flv.transcodeVideo ||
			(sample.flv.videoCodec == "h264" && (runtime.GOOS == "darwin" || sample.flv.h264EightBit)) ||
			(sample.flv.videoCodec == "hevc" && runtime.GOOS == "darwin"))
		probe.unknownVideoCodec = !probe.isMP4 && !flvCodecResolved && (legacyMedia ||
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
	master, err := ParseMasterPlaylist(string(playlist), baseURL)
	if err != nil || master == nil {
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
	if opts.HLSPreselect && sample.complete && resp.Request != nil && resp.Request.URL != nil &&
		probePreselectionHeadersCompatible(opts) {
		if res, resolveErr := resolveHLSMaster(resp, opts.URL, master, variant); resolveErr == nil {
			probe.hlsPreselection = &probedHLSPreselection{resolution: res, jar: jar}
		}
	}
	probe.hevcHint = probe.hevcHint || hasHEVCCodec(variant.Attributes["CODECS"])
	variantURL, err := baseURL.Parse(variant.URI)
	if err != nil || (variantURL.Scheme != "http" && variantURL.Scheme != "https") || variantURL.Host == "" {
		return probe
	}
	probe.hevcHint = probe.hevcHint || hasHEVCURLHint(variantURL.String())
	if probe.hlsPreselection != nil {
		// Keep the master response's scoped cookies for playback. The variant
		// probe may use them, but its response must not overwrite them.
		jar = jar.clone()
	}
	variantResp, sample, err := get(variantURL.String(), false, isLikelyHLSURL(variantURL.String()), false, false)
	playlist = checkPlaylist(sample.body)
	if err == nil {
		probe.finite = probePlaylistIsFinite(playlist)
		probe.hevcHint = (probe.hevcHint || hasHEVCResponseHint(variantResp)) && !playlistHasMap(playlist)
	}
	return probe
}

// probeEntryPlaylistPrefixWithPool performs a bounded GET of an HTTP input's
// leading bytes and reports whether the origin confirmed an HLS playlist. It
// never inspects container structure or byte-range support, so an ordinary MP4
// keeps the native proxy fast path when HLSPreselect is enabled: a full media
// probe would escalate a tail-moov MP4 served without Range support to the
// FFmpeg cache/transmux path even though nothing about it is HLS.
//
// The result is true only for a successful HTTP response whose body prefix
// begins with #EXTM3U. A network error, a non-2xx status, or a body that is
// not a playlist — even when the response advertises an HLS MIME type or the
// request was redirected to a .m3u8 suffix — reports false, and the caller
// keeps the proxy fast path instead of running the full media probe.
func probeEntryPlaylistPrefixWithPool(ctx context.Context, opts StreamOptions, pool *relayTransportPool) bool {
	client, _, releaseClient, err := buildStreamHTTPClientPooled(opts, pool)
	if err != nil {
		return false
	}
	if releaseClient != nil {
		defer releaseClient()
	}
	probeBudget := 5 * time.Second
	if opts.Timeout > 0 && opts.Timeout < probeBudget {
		probeBudget = opts.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opts.URL, nil)
	if err != nil {
		return false
	}
	allowRestricted := isRelayRestrictedHost(relayURLHostname(opts.URL))
	if !relayHostAllowed(req.URL.Hostname(), allowRestricted) {
		return false
	}
	nominated := opts.connectionNominated()
	source.ForwardHLSDeliveryDirectives(req.URL, nil)
	applyRelayProbeHeaders(req, opts, nominated)
	req.Header.Del("Range")
	// Sniff and confirm the decoded body, so ask for gzip explicitly instead
	// of letting the transport decode it invisibly behind an opaque wrapper.
	requestExplicitGzip(req, client.Transport, nominated)
	jar := newOriginScopedCookieJar()
	resp, err := wrapRelayScopedClientNominated(client, jar, opts.URL, allowRestricted, nominated).Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	// The prefix sniff sends an unranged GET, so a 206 Partial Content or any
	// Content-Range header on a 200 response means the body is not proven to
	// be a complete playlist.
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Range")) > 0 {
		return false
	}
	if err := netx.DecodeGzipResponse(resp); err != nil {
		return false
	}
	var prefix [512]byte
	n := 0
	reachedEOF := false
	for n < len(prefix) {
		m, readErr := resp.Body.Read(prefix[n:])
		n += m
		if readErr != nil {
			// Only a clean end of body proves the prefix is everything the
			// origin meant to send. io.ErrUnexpectedEOF (net/http detected a
			// short Content-Length, or an interrupted chunked body), a reset,
			// and a timeout all mean the response was truncated: the bytes seen
			// so far cannot confirm an HLS entry, and treating them as one
			// would escalate an ordinary MP4 to the full media probe.
			if readErr != io.EOF {
				return false
			}
			reachedEOF = true
			break
		}
	}
	if probePlaylist(prefix[:n]) == nil {
		return false
	}
	if !reachedEOF {
		// Confirm the rest of the playlist arrives cleanly up to EOF (bounded
		// by the same 8 MiB playlist cap) so a response truncated after the
		// first 512 bytes cannot trigger full media probe escalation.
		const maxEntryPlaylistProbeBytes = 8 << 20
		remainingLimit := int64(maxEntryPlaylistProbeBytes-n) + 1
		if _, copyErr := io.CopyN(io.Discard, resp.Body, remainingLimit); copyErr != io.EOF {
			return false
		}
	}
	return true
}

func probePreselectionHeadersCompatible(opts StreamOptions) bool {
	// The probe and startHTTPProxySession share the same User-Agent precedence
	// (opts.Headers first, then opts.UserAgent) and normalize the dedicated
	// Referer with relayRefererHeader before folding it into the header map. A
	// differently spelled Referer entry can no longer win in the standalone
	// request; keep the conservative check anyway so an unusual map key can
	// never make the two requests disagree.
	referer := relayRefererHeader(opts.Referer, opts.connectionNominated())
	for name, value := range opts.Headers {
		if strings.EqualFold(strings.TrimSpace(name), "referer") &&
			name != "Referer" && referer != "" && strings.TrimSpace(value) != referer {
			return false
		}
	}
	return true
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
		(resp.Request != nil && resp.Request.URL != nil && strings.EqualFold(path.Ext(resp.Request.URL.Path), ".m3u8"))
}

func probeIsWebM(resp *http.Response) bool {
	return probeMediaType(resp) == "video/webm" ||
		(resp.Request != nil && resp.Request.URL != nil && strings.EqualFold(path.Ext(resp.Request.URL.Path), ".webm"))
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

func (r *RelayServer) startHTTPProxySession(ctx context.Context, baseAddr string, startEpoch uint64, opts StreamOptions, localExt string, preselection *probedHLSPreselection) (*Session, error) {
	return r.startHTTPProxySessionWithInit(ctx, baseAddr, startEpoch, opts, localExt, preselection, httpProxySessionInit{relayMode: "hls-proxy"})
}

func (r *RelayServer) startHTTPProxySessionWithInit(ctx context.Context, baseAddr string, startEpoch uint64, opts StreamOptions, localExt string, preselection *probedHLSPreselection, init httpProxySessionInit) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !isHTTPRelayInput(opts.URL) {
		return nil, fmt.Errorf("HTTP 代理中继仅支持 HTTP/HTTPS 直播源，无法承载 %s 地址", nativeProxyInputLabel(opts.URL))
	}
	client, releaseClient, blockingClient, releaseBlocking, err := buildStreamHTTPClientPairPooled(opts, r.transportPool)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			// Startup aborted (cancelled context, failed preselection, or a relay
			// shutdown race): release transports instead of leaving idle sockets
			// parked in the background until GC.
			if releaseClient != nil {
				releaseClient()
			}
			if releaseBlocking != nil {
				releaseBlocking()
			}
		}
	}()
	allowRestricted := isRelayRestrictedHost(relayURLHostname(opts.URL))
	// Capture the origin's hop-by-hop nomination once, before any credential
	// strip drops the Connection header that carries it.
	nominated := opts.connectionNominated()
	hdrs := make(map[string]string, len(opts.Headers)+1)
	for k, v := range opts.Headers {
		hdrs[k] = v
	}
	// Fold the dedicated Referer with the same normalization the probe uses, so
	// an unusable value cannot silently drop a valid Referer entry from one
	// request while the other keeps it.
	foldRelayReferer(hdrs, opts.Referer, nominated)
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = source.DefaultUserAgent()
	}

	origOrigin := canonicalOrigin(opts.URL)
	targetURL := opts.URL
	var miniBody string
	var inherited source.HLSVariables
	var skippedReason string
	var jar *originScopedCookieJar

	if opts.HLSPreselect && isHTTPRelayInput(targetURL) && (localExt == ".m3u8" || opts.probedPlaylist || !isLikelyFiniteMedia(targetURL)) {
		var res *HLSResolution
		if preselection != nil {
			res, jar = preselection.resolution, preselection.jar
		} else {
			jar = newOriginScopedCookieJar()
			pCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
			res, _ = resolveHLSPreselectNominated(pCtx, wrapRelayScopedClientNominated(client, jar, targetURL,
				allowRestricted, nominated), targetURL, opts.PreferredDPI, hdrs, ua, nominated)
			cancel()
		}
		if res != nil {
			targetURL = res.URL
			opts.probedPlaylist = true
			miniBody = res.MiniMasterBody
			inherited = res.variables
			skippedReason = res.SkippedReason
		}
	}
	if jar == nil {
		jar = newOriginScopedCookieJar()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := newSessionID()
	sessCtx, sessCancel := context.WithCancel(context.Background())
	originHeaders := relayHeaderTemplateNominated(hdrs, ua, nominated)
	crossHeaders := originHeaders
	if safeHeaders := source.StripCredentialHeaders(hdrs); len(safeHeaders) != len(hdrs) {
		// The filtered map no longer carries the Connection field, so keep
		// honoring the origin's nomination on the cross-origin hop too.
		crossHeaders = relayHeaderTemplateNominated(safeHeaders, ua, nominated)
	}
	relayMode := init.relayMode
	if relayMode == "" {
		relayMode = "hls-proxy"
	}
	sess := &Session{
		ID:                 id,
		OriginalURL:        targetURL,
		RelayMode:          relayMode,
		SkippedReason:      skippedReason,
		client:             client,
		blockingClient:     blockingClient,
		releaseClient:      releaseClient,
		releaseBlocking:    releaseBlocking,
		bodyReadTimeout:    opts.Timeout,
		originHeaders:      originHeaders,
		crossHeaders:       crossHeaders,
		jar:                jar,
		miniMasterBody:     miniBody,
		entryIsPlaylist:    opts.probedPlaylist,
		entryIsDASH:        opts.probedDASH,
		origOrigin:         origOrigin,
		initialURL:         opts.URL,
		nominatedHeaders:   nominated,
		sessCtx:            sessCtx,
		cancel:             sessCancel,
		nativeHLSPreselect: init.nativeHLSPreselect,
		nativePreferredDPI: init.nativePreferredDPI,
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
	committed = true
	return sess, nil
}

// relayRequestHeaders stores the immutable result of header validation and
// normalization. Each fetch clones its selected template before applying Range.
type relayRequestHeaders struct {
	header http.Header
	host   string
}

// applyRelayRequestHeadersNominated applies validated origin headers to one
// upstream request and then removes every field nominated as hop-by-hop by a
// Connection header (RFC 9110 §7.6.1), using the nomination set supplied by
// the caller so header maps whose Connection field was stripped earlier keep
// honoring it. A nominated Host is cleared from req.Host as well, because
// source.ApplyHeaders stores that field outside req.Header.
func applyRelayRequestHeadersNominated(req *http.Request, headers map[string]string, fallbackUA string, nominated map[string]struct{}) {
	source.ApplyHeaders(req, headers, fallbackUA)
	for name := range nominated {
		req.Header.Del(name)
	}
	if nominatedHas(nominated, "user-agent") {
		// Deleting the key makes net/http send its own "Go-http-client/1.1".
		// An empty value keeps the key present, so the nominated field stays
		// absent on the wire instead of being replaced by the transport agent.
		req.Header["User-Agent"] = []string{""}
	}
	if nominatedHas(nominated, "host") {
		req.Host = ""
	}
	if nominatedHas(nominated, "authorization") && req.URL != nil {
		req.URL.User = nil
	}
}

// relayRefererHeader normalizes the dedicated Referer field once for both the
// probe request and the standalone relay session. It passes the same
// field-value validation as every other header, so an unimpersonatable value
// ("\x01", CR/LF, NUL) never overrides a usable Referer entry in the header
// map. A Connection nomination makes Referer hop-by-hop for this hop, in which
// case neither path sends it.
func relayRefererHeader(referer string, nominated map[string]struct{}) string {
	if nominatedHas(nominated, "referer") {
		return ""
	}
	ref, ok := sanitizeHeaderValue(referer)
	if !ok {
		return ""
	}
	return ref
}

// foldRelayReferer applies the normalized dedicated Referer to a header map the
// same way applyRelayProbeHeaders applies it to a probe request, so the probe
// and the standalone session always send the same Referer. Every spelling of
// the field is replaced because source.ApplyHeaders canonicalizes and
// deduplicates them when the map is applied.
func foldRelayReferer(headers map[string]string, referer string, nominated map[string]struct{}) {
	ref := relayRefererHeader(referer, nominated)
	if ref == "" {
		return
	}
	for name := range headers {
		if strings.EqualFold(strings.TrimSpace(name), "Referer") {
			delete(headers, name)
		}
	}
	headers["Referer"] = ref
}

// applyRelayProbeHeaders applies the effective origin headers to one probe
// request: the configured header map, its User-Agent precedence, and the
// dedicated Referer override, with the origin's Connection nomination honored
// for every field (Host included). The entry-prefix sniff and the full media
// probe share this helper so the two requests can never disagree about the
// headers they send; an origin that only serves HLS to the configured Referer
// is detected by the prefix sniff exactly as by the full probe.
func applyRelayProbeHeaders(req *http.Request, opts StreamOptions, nominated map[string]struct{}) {
	// opts.UserAgent is the fallback only: a User-Agent entry in opts.Headers
	// wins, exactly as in startHTTPProxySession. Overwriting it here would
	// clobber a per-channel agent and bypass ApplyHeaders' value validation.
	applyRelayRequestHeadersNominated(req, opts.Headers, opts.UserAgent, nominated)
	// The dedicated Referer overrides the header map like startHTTPProxySession,
	// but it must pass the same field-value validation as every other header: an
	// invalid value would make net/http reject the entire probe request.
	if ref := relayRefererHeader(opts.Referer, nominated); ref != "" {
		req.Header.Set("Referer", ref)
	}
}

// NominatedHeaders returns the hop-by-hop field names a Connection header in
// headers nominates, lower-cased. Exported so a caller that filters the header
// map before applying it (the native HLS probe's cross-origin variant leg)
// can keep honoring the origin's nomination after Connection itself is gone.
func NominatedHeaders(headers map[string]string) map[string]struct{} {
	return connectionNominatedHeaders(headers)
}

// ApplyRelayHeadersNominated applies validated origin headers to req using the
// nomination set supplied by the caller, for header maps whose Connection field
// was stripped before the request was built.
func ApplyRelayHeadersNominated(req *http.Request, headers map[string]string, fallbackUA string, nominated map[string]struct{}) {
	applyRelayRequestHeadersNominated(req, headers, fallbackUA, nominated)
}

// FilterNominatedHeaders returns headers without the fields a Connection
// header nominated as hop-by-hop. Use it before stripping origin-scoped
// headers: the credential strip removes Connection itself, and the nomination
// would otherwise be lost on the filtered request.
func FilterNominatedHeaders(headers map[string]string) map[string]string {
	return stripNominatedHeaders(headers, connectionNominatedHeaders(headers))
}

// stripNominatedHeaders removes every field name in nominated from a copy of
// headers. Names are matched after the same trimming and validation
// ApplyHeaders uses, so a whitespace spelling cannot dodge a nomination.
func stripNominatedHeaders(headers map[string]string, nominated map[string]struct{}) map[string]string {
	if len(headers) == 0 || len(nominated) == 0 {
		return headers
	}
	var out map[string]string
	for k, v := range headers {
		if name, ok := sanitizeHeaderName(k); ok {
			if _, hopByHop := nominated[strings.ToLower(name)]; hopByHop {
				continue
			}
		}
		if out == nil {
			out = make(map[string]string, len(headers))
		}
		out[k] = v
	}
	return out
}

func relayHeaderTemplate(headers map[string]string, ua string) *relayRequestHeaders {
	return relayHeaderTemplateNominated(headers, ua, connectionNominatedHeaders(headers))
}

// relayHeaderTemplateNominated is relayHeaderTemplate with the nomination set
// supplied by the caller. Cross-origin templates filter the header map (so the
// Connection field itself is gone) but must still honor the origin's
// nomination, hence the separate set.
func relayHeaderTemplateNominated(headers map[string]string, ua string, nominated map[string]struct{}) *relayRequestHeaders {
	req := http.Request{Header: make(http.Header)}
	source.ApplyHeaders(&req, headers, ua)
	for name := range nominated {
		req.Header.Del(name)
	}
	if nominatedHas(nominated, "user-agent") {
		// A deleted key makes net/http inject its own agent on every proxied
		// request; the empty value keeps the field present but unsent.
		req.Header["User-Agent"] = []string{""}
	}
	host := req.Host
	if nominatedHas(nominated, "host") {
		host = ""
	}
	return &relayRequestHeaders{header: req.Header, host: host}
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
	sess.detachStop = func() func() { return r.detachSession(sess) }
	r.sessions[sess.ID] = sess
	return nil
}

func (r *RelayServer) startFFmpegHLSSession(ctx context.Context, baseAddr string, startEpoch uint64, opts StreamOptions) (*Session, error) {
	return r.startFFmpegHLSSessionWithProbe(ctx, baseAddr, startEpoch, opts, nil)
}

// fusionAudioOptions derives the fusion audio input's options from the primary
// ones. A cross-origin audio URL drops the primary's origin-scoped credential
// headers, but the primary's Connection nomination is captured first and the
// nominated fields are removed with it: StripCredentialHeaders deletes the
// Connection header itself, so recomputing the nomination from its output
// would let a nominated field (for example Accept) reappear on the audio hop.
// The capture must come from connectionNominated(), not from opts.Headers: an
// RTSP redirect adopts a header map whose Connection field was already
// stripped, and only opts.nominatedHeaders still remembers what it declared.
func fusionAudioOptions(opts StreamOptions) StreamOptions {
	audioOpts := opts
	audioOpts.URL = opts.FusionAudioURL
	audioOpts.HLSPreselect = false
	// Both the probe and relay treat this URL as the origin of their headers.
	if canonicalOrigin(audioOpts.URL) != canonicalOrigin(opts.URL) {
		audioOpts.nominatedHeaders = opts.connectionNominated()
		audioOpts.Headers = stripNominatedHeaders(source.StripCredentialHeaders(opts.Headers), audioOpts.nominatedHeaders)
		audioOpts.Referer = ""
	}
	return audioOpts
}

func (r *RelayServer) startFFmpegHLSSessionWithProbe(ctx context.Context, baseAddr string, startEpoch uint64, opts StreamOptions, media *httpMediaProbe) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ff := FindFFmpeg(opts.FFmpegPath)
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
			probe = probeHTTPMediaWithPool(ctx, opts, r.transportPool)
		}
		opts.IsFinite = opts.IsFinite || probe.finite || (probe.isRawTS && probe.knownLength)
		if probe.isDASH && probe.dashDynamic {
			opts.IsFinite = false
		}
		opts.probedLiveMP4 = probe.liveMP4
		opts.probedPlaylist = probe.isPlaylist
		opts.probedDASH = probe.isDASH
		opts.cacheHTTPInput = probe.cacheInput
		opts.disableHTTPSeeking = probe.disableHTTPSeeking || probe.cacheInput
		opts.TranscodeVideo = opts.TranscodeVideo || probe.transcodeVideo
		if !hasFusionAudio && probe.flvAudioCodec == "aac" {
			opts.CopyAudioAAC = true
		}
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
	flvCopyCodec := ""
	if copyVideo && probe.flvVideoCodec != "" {
		if probe.flvVideoCodec == "hevc" && runtime.GOOS == "darwin" {
			flvCopyCodec = "hevc"
		} else if probe.flvVideoCodec == "h264" && (runtime.GOOS == "darwin" || probe.flvEightBitH264) {
			flvCopyCodec = "h264"
		}
	}
	probeCodec := copyVideo && flvCopyCodec == "" && (opts.AllowLocalFile && isLocalRelayInput(opts.URL) ||
		probe.unknownMP4Codec || probe.unknownVideoCodec || probe.isRawTS || probe.isPlaylist ||
		(runtime.GOOS != "darwin" && probe.isMP4 && !probe.isHEVC && !probe.audioOnly))
	isMPEGTSProtocol := hasURLPrefix(opts.URL, "udp://") || hasURLPrefix(opts.URL, "rtp://") || hasURLPrefix(opts.URL, "srt://")
	probeMPEGTSProgram := !probeCodec && opts.mpegtsProgramMappingEligible() &&
		(probe.isRawTS || probe.unknownVideoCodec || isMPEGTSProtocol || (opts.AllowLocalFile && isLocalRelayInput(opts.URL)))
	useProxyUpstream := isHTTP && (requiresGuardedHTTPInput(opts.URL) || opts.proxyRTSPRedirect || probeCodec || probeMPEGTSProgram || flvCopyCodec != "" || hasFusionAudio || hasCredentialHeaders(opts.Headers) || opts.HTTPClient != nil ||
		strings.TrimSpace(opts.Referer) != "" || probe.isPlaylist || probe.isDASH || probe.isFLV || probe.rejectedRange || opts.cacheHTTPInput)
	localProxyAddr := baseAddr
	if r.bindLAN {
		if _, port, err := net.SplitHostPort(baseAddr); err == nil {
			localProxyAddr = net.JoinHostPort("127.0.0.1", port)
		}
	}
	startInputProxy := func(upOpts StreamOptions, media httpMediaProbe, primary bool) (*Session, error) {
		upOpts.probedPlaylist = media.isPlaylist
		upOpts.probedDASH = media.isDASH
		upOpts.HLSPreselect = primary && media.isPlaylist && upOpts.HLSPreselect
		if upOpts.disableHTTPSeeking && primary {
			headers := make(map[string]string, len(upOpts.Headers))
			for name, value := range upOpts.Headers {
				if !strings.EqualFold(strings.TrimSpace(name), "Range") {
					headers[name] = value
				}
			}
			upOpts.Headers = headers
		}
		ext := ""
		switch {
		case media.isPlaylist:
			ext = ".m3u8"
		case media.isDASH:
			ext = ".mpd"
		case media.isFLV:
			ext = ".flv"
		case media.isRawTS:
			ext = ".ts"
		case media.isMP4 && relayInputExtension(upOpts.URL) == "":
			ext = ".mp4"
		}
		return r.startHTTPProxySession(ctx, localProxyAddr, startEpoch, upOpts, ext, media.hlsPreselection)
	}
	var err error
	if useProxyUpstream {
		upSess, err = startInputProxy(opts, probe, true)
		if err != nil {
			return nil, err
		}
		ffmpegInput = upSess.LocalURL
	}
	// HTTP Fusion audio always uses its own proxy, including restricted hosts.
	if isHTTPRelayInput(opts.FusionAudioURL) {
		audioOpts := fusionAudioOptions(opts)
		audioProbe := probeHTTPMediaWithPool(ctx, audioOpts, r.transportPool)
		if audioProbe.flvAudioCodec == "aac" {
			opts.CopyAudioAAC = true
		}
		audioUpSess, err = startInputProxy(audioOpts, audioProbe, false)
		if err != nil {
			return nil, fmt.Errorf("融合音频：%w", err)
		}
		opts.fusionAudioProxied = true
		opts.fusionAudioPlaylist = audioProbe.isPlaylist || audioProbe.isDASH || isLikelyPlaylistURL(audioOpts.URL)
		opts.fusionAudioFinite = audioProbe.finite || (!opts.fusionAudioPlaylist && !audioProbe.liveMP4 &&
			(audioProbe.knownLength || isLikelyFiniteMedia(audioOpts.URL)))
		opts.FusionAudioURL = audioUpSess.LocalURL
	}

	audioOnly := probe.audioOnly
	switch {
	case copyVideo && flvCopyCodec == "hevc":
		opts.UseFMP4HLS, opts.CopyVideoCodec = true, "hevc"
	case copyVideo && flvCopyCodec == "h264":
		opts.CopyVideoCodec = "h264"
	case copyVideo && probe.isHEVC:
		opts.UseFMP4HLS, opts.CopyVideoCodec = true, "hevc"
	case probeCodec || probeMPEGTSProgram:
		// Use the same origin-scoped input proxy for FFprobe and FFmpeg.
		probeOpts := opts
		probeOpts.URL = ffmpegInput
		if useProxyUpstream {
			probeOpts.DisableSystemProxy = true
		}
		useFMP4, copyCodec, transcode, hasVideo, probedAudioOnly, needsFullProbe, mpegtsProg := probeVideoOutputStrategy(ctx, probeOpts)
		if probeOpts.mpegtsProgramMappingEligible() {
			opts.mpegtsProgram = mpegtsProg
		}
		if needsFullProbe {
			opts.SecondOpen = false
		}
		if probeCodec {
			opts.UseFMP4HLS, opts.CopyVideoCodec, opts.TranscodeVideo, audioOnly = useFMP4, copyCodec, transcode, probedAudioOnly
			if !hasVideo && probe.hevcHint && runtime.GOOS == "darwin" {
				opts.UseFMP4HLS, opts.CopyVideoCodec, opts.TranscodeVideo, audioOnly = true, "hevc", false, false
			}
		} else if probedAudioOnly {
			audioOnly = true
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
	tempDirHandle, err := createLockedFFmpegHLSSessionDir(os.TempDir())
	if err != nil {
		return nil, fmt.Errorf("初始化本地 HLS 临时目录失败：%w", err)
	}
	tempDir := tempDirHandle.Dir()
	id := newSessionID()
	sess := &Session{
		ID:              id,
		LocalURL:        fmt.Sprintf("http://%s/hls/%s/index.m3u8", baseAddr, id),
		OriginalURL:     opts.URL,
		RelayMode:       "ffmpeg-hls",
		AudioOnly:       audioOnly,
		TranscodesVideo: !audioOnly && (opts.TranscodeVideo || opts.usesVideoFilters()),
		tempDir:         tempDir,
		tempDirHandle:   tempDirHandle,
		isFinite:        opts.finiteHLS(),
		hasKnownLength:  knownLength,
	}
	ready := false
	defer func() {
		if !ready {
			sess.Stop()
		}
	}()
	// FFmpeg interprets the entire segment pattern (including its directory)
	// as a template. Use relative output leaves in a private working directory
	// so percent signs and Windows separators in TEMP never enter the manifest.
	for _, input := range []*string{&ffmpegInput, &opts.FusionAudioURL} {
		if *input == "" || !isLocalRelayInput(*input) {
			continue
		}
		local, err := ResolveMediaInput(*input)
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(local) {
			local, err = filepath.Abs(local)
			if err != nil {
				return nil, err
			}
		}
		*input = local
	}
	const playlistName = "index.m3u8"
	playlistPath := filepath.Join(tempDir, playlistName)
	segExt := ".ts"
	if opts.UseFMP4HLS {
		segExt = ".m4s"
	}
	segPattern := "seg_%05d" + segExt
	args := BuildFFmpegHLSArgs(opts, ffmpegInput, segPattern, playlistName, useProxyUpstream)
	if audioOnly && opts.finiteHLS() {
		// FFmpeg would otherwise auto-select an album cover as a video track.
		args = slices.Insert(args, len(args)-1, "-vn")
	}

	procCtx, cancel := context.WithCancel(context.Background())
	sess.cancel = cancel
	// An explicitly configured relative executable still belongs to the parent.
	if !filepath.IsAbs(ff) && strings.ContainsAny(ff, `/\`) {
		ff, err = filepath.Abs(ff)
		if err != nil {
			return nil, err
		}
	}
	cmd := newFFmpegCommand(procCtx, ff, args...)
	cmd.Dir = tempDir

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
	releaseJob, err := startFFmpegHLSProcess(cmd)
	if err != nil {
		return nil, fmt.Errorf("启动 ffmpeg 本地 HLS 中继失败：%w", err)
	}
	sess.releaseSupervisor = winproc.DetachProcessGroupCleanup(cmd)

	doneCh := make(chan struct{})
	sess.cmdDone = doneCh
	go func() {
		err := waitFFmpegHLSProcess(cmd, releaseJob)
		endList := false
		if err == nil {
			if raw, rErr := readRelayFile(playlistPath); rErr == nil {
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
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()

	checkReady := func() (bool, error) {
		raw, err := readRelayFile(playlistPath)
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
			msg := stderr.summary(opts.URL, opts.FusionAudioURL)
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

// ffprobeOutputLimit caps how much probe JSON is retained. Untrusted media
// metadata (tags, chained playlists, embedded cover art) can otherwise make
// ffprobe emit unbounded JSON straight into memory.
const ffprobeOutputLimit = 4 << 20

// boundedOutputWriter keeps at most limit bytes of a subprocess's stdout while
// continuing to accept (and discard) the rest, so the child never blocks on a
// full pipe.
type boundedOutputWriter struct {
	buf       []byte
	limit     int
	truncated bool
}

func (b *boundedOutputWriter) Write(p []byte) (int, error) {
	keep := min(b.limit-len(b.buf), len(p))
	b.buf = append(b.buf, p[:keep]...)
	b.truncated = b.truncated || keep < len(p)
	return len(p), nil
}

// runBoundedFFprobe runs a probe with a capped stdout and returns what it read.
// RunInProcessGroup anchors a private process group on Unix (an owned, unreaped
// PGID) and a kill-on-close job on Windows, so cancellation and post-exit
// teardown never signal a recycled PGID while still reaching descendants.
func runBoundedFFprobe(cmd *exec.Cmd) ([]byte, error) {
	out := &boundedOutputWriter{limit: ffprobeOutputLimit}
	cmd.Stdout = out
	if err := winproc.RunInProcessGroup(cmd); err != nil {
		return nil, err
	}
	if out.truncated {
		return nil, errors.New("ffprobe JSON exceeds output limit")
	}
	if !ojson.ValidBytes(out.buf) {
		return nil, errors.New("ffprobe emitted invalid JSON")
	}
	return out.buf, nil
}

const ffmpegStderrLimit = 64 << 10

// ffmpegStderr keeps the end of the diagnostic stream. Read it after cmd.Wait.
type ffmpegStderr struct {
	tail      []byte
	start     int // oldest byte when tail is full
	truncated bool
}

func (b *ffmpegStderr) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	if b.tail == nil {
		b.tail = make([]byte, 0, ffmpegStderrLimit)
	}
	b.truncated = b.truncated || n > ffmpegStderrLimit-len(b.tail)
	if n >= ffmpegStderrLimit {
		b.tail = append(b.tail[:0], p[n-ffmpegStderrLimit:]...)
		b.start = 0
		return n, nil
	}
	fill := min(n, ffmpegStderrLimit-len(b.tail))
	b.tail = append(b.tail, p[:fill]...)
	p = p[fill:]
	if len(p) > 0 {
		first := copy(b.tail[b.start:], p)
		copy(b.tail, p[first:])
		b.start = (b.start + len(p)) % ffmpegStderrLimit
	}
	return n, nil
}

func (b *ffmpegStderr) String() string {
	if b.start == 0 {
		return string(b.tail)
	}
	var msg strings.Builder
	msg.Grow(len(b.tail))
	msg.Write(b.tail[b.start:])
	msg.Write(b.tail[:b.start])
	return msg.String()
}

var (
	relayDiagnosticHeader = regexp.MustCompile(`(?i)(\b(?:proxy-authorization|authorization|set-cookie|cookie)[ \t]*[:=][ \t]*)[^\r\n]*(?:\r?\n[ \t]+[^\r\n]*)*`)
	relayDiagnosticURL    = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*(?:://|%3a%2f%2f)[^\s"'<>]+`)
)

func (b *ffmpegStderr) summary(targets ...string) string {
	msg := b.String()
	if b.truncated {
		// The first retained line may start inside a URL or header value.
		_, msg, _ = strings.Cut(msg, "\n")
		for strings.HasPrefix(msg, " ") || strings.HasPrefix(msg, "\t") {
			_, msg, _ = strings.Cut(msg, "\n")
		}
	}
	msg = relayDiagnosticHeader.ReplaceAllString(msg, "${1}***")
	for _, target := range targets {
		msg = scrubStreamSecrets(msg, target)
	}
	msg = relayDiagnosticURL.ReplaceAllString(msg, "<流地址>")
	var tail []string
	lines := strings.Split(msg, "\n")
	for i := len(lines) - 1; i >= 0 && len(tail) < 3; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			tail = append(tail, line)
		}
	}
	slices.Reverse(tail)
	return strings.Join(tail, "\n")
}

// probeVideoOutputStrategy inspects a local file or the loopback proxy used for playback.
// When a short probe reports audio without video, it confirms with FFprobe's default probe
// window before declaring the stream audio-only so late-starting video is not suppressed.
func probeVideoOutputStrategy(ctx context.Context, opts StreamOptions) (useFMP4 bool, copyCodec string, transcode bool, hasVideo bool, audioOnly bool, needsFullProbe bool, mpegtsProgram mpegtsProgramSelection) {
	ffprobe := FindFFprobe(opts.FFprobePath)
	if ffprobe == "" {
		return false, "", true, false, false, false, mpegtsProgramSelection{}
	}
	input, err := ResolveMediaInput(opts.URL)
	if err != nil {
		return false, "", true, false, false, false, mpegtsProgramSelection{}
	}
	input = canonicalizeFFmpegInputScheme(input)
	opts.cacheHTTPInput = opts.cacheHTTPInput && isHTTPRelayInput(input)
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
		args := []string{
			"-v", "error",
			"-show_entries", "format=format_name:program=program_id:program_stream=index,codec_type,codec_name,pix_fmt,width,height:program_stream_disposition=attached_pic:stream=codec_type,codec_name,pix_fmt,width,height:stream_disposition=attached_pic",
			"-of", "json",
		}
		if short {
			args = append(args, "-probesize", "1048576", "-analyzeduration", "1500000")
		}
		if opts.disableHTTPSeeking {
			args = append(args, "-seekable", "0")
		}
		if opts.cacheHTTPInput {
			args = append(args, "-read_ahead_limit", "-1")
		}
		args = append(args, "-protocol_whitelist", ffmpegProtocolWhitelistFor(opts.URL, opts.cacheHTTPInput), "-i", input)
		cmd := newFFmpegCommand(pctx, ffprobe, args...)
		if opts.DisableSystemProxy {
			cmd.Env = netx.NoProxyEnv(os.Environ())
		}
		return runBoundedFFprobe(cmd)
	}

	isMPEGTSProto := hasURLPrefix(opts.URL, "udp://") || hasURLPrefix(opts.URL, "rtp://") || hasURLPrefix(opts.URL, "srt://")
	shortProbe := opts.SecondOpen || (!opts.IsFinite && (isHTTPRelayInput(opts.URL) || isMPEGTSProto))
	budget := 5 * time.Second
	if !shortProbe {
		budget = 8 * time.Second
	}
	output, err := runProbe(shortProbe, budget)
	if err != nil {
		// Encode when the codec cannot be verified.
		return false, "", true, false, false, false, mpegtsProgramSelection{}
	}
	allowProgramMap := opts.mpegtsProgramMappingEligible()
	copyCodec, transcode, hasVideo, incompleteVideo, hasAudio, mpegtsProgram := parseVideoProbeOutput(output, allowProgramMap)
	if shortProbe && ((!hasVideo && hasAudio) || incompleteVideo) {
		fullOutput, fullErr := runProbe(false, 8*time.Second)
		if fullErr != nil {
			// Full probe failed or timed out: leave audioOnly=false so first-segment validation
			// and the player's no-video watchdog remain active.
			if hasVideo {
				return false, "", true, true, false, true, mpegtsProgram
			}
			return false, "", false, false, false, false, mpegtsProgramSelection{}
		}
		fullCodec, fullTranscode, fullHasVideo, fullIncompleteVideo, fullHasAudio, fullProgram := parseVideoProbeOutput(fullOutput, allowProgramMap)
		if fullHasVideo && (!hasVideo || (incompleteVideo && !fullIncompleteVideo)) {
			needsFullProbe = true
		}
		copyCodec, transcode, hasVideo, hasAudio, mpegtsProgram = fullCodec, fullTranscode, fullHasVideo, fullHasAudio, fullProgram
	}
	if !hasVideo {
		return false, "", !hasAudio, false, hasAudio, false, mpegtsProgramSelection{}
	}
	if transcode {
		return false, "", true, true, false, needsFullProbe, mpegtsProgram
	}
	return copyCodec == "hevc", copyCodec, false, true, false, needsFullProbe, mpegtsProgram
}

func isMPEGTSFormat(formatName string) bool {
	for part := range strings.SplitSeq(formatName, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "mpegts") {
			return true
		}
	}
	return false
}

// selectMPEGTSVideoProgram picks the MPEG-TS programme whose best video stream
// matches FFmpeg's default video selection (highest pixel area, tie-broken by
// lowest stream index) and records both the programme ID and the winning video
// stream's 0-based video position within that programme.
func selectMPEGTSVideoProgram(programs []ojson.Result) (sel mpegtsProgramSelection, streams []ojson.Result, bestVideo ojson.Result, ok bool) {
	var (
		bestArea  int64 = -1
		bestIndex int64 = math.MaxInt64
	)
	for _, prog := range programs {
		idVal := prog.Get("program_id")
		if !idVal.Exists() || idVal.Int() < 0 {
			continue
		}
		progStreams := prog.Get("streams").Array()
		progVideoPos := 0
		progBestArea := int64(-1)
		progBestIndex := int64(math.MaxInt64)
		progBestVideoPos := 0
		var progBestVideo ojson.Result
		for i, stream := range progStreams {
			if stream.Get("codec_type").String() != "video" {
				continue
			}
			curVideoPos := progVideoPos
			progVideoPos++
			if stream.Get("disposition.attached_pic").Bool() {
				continue
			}
			w := stream.Get("width").Int()
			h := stream.Get("height").Int()
			var area int64
			if w > 0 && h > 0 {
				area = w * h
			}
			idx := int64(i)
			if idxVal := stream.Get("index"); idxVal.Exists() && idxVal.Int() >= 0 {
				idx = idxVal.Int()
			}
			if area > progBestArea || (area == progBestArea && idx < progBestIndex) {
				progBestArea = area
				progBestIndex = idx
				progBestVideoPos = curVideoPos
				progBestVideo = stream
			}
		}
		if progBestArea < 0 {
			continue
		}
		if !ok || progBestArea > bestArea || (progBestArea == bestArea && progBestIndex < bestIndex) {
			ok = true
			bestArea = progBestArea
			bestIndex = progBestIndex
			sel = mpegtsProgramSelection{
				set:      true,
				id:       idVal.Int(),
				videoPos: progBestVideoPos,
			}
			streams = progStreams
			bestVideo = progBestVideo
		}
	}
	return sel, streams, bestVideo, ok
}

func evaluateVideoStreamCopy(stream ojson.Result) (codec string, transcode bool, incomplete bool) {
	codec = strings.ToLower(stream.Get("codec_name").String())
	format := strings.TrimSpace(stream.Get("pix_fmt").String())
	if format == "" || strings.EqualFold(format, "none") {
		incomplete = true
	}
	switch codec {
	case "h264":
		transcode = runtime.GOOS != "darwin" && format != "yuv420p" && format != "yuvj420p"
	case "hevc", "mpeg2video":
		transcode = runtime.GOOS != "darwin"
	default:
		transcode = true
	}
	return codec, transcode, incomplete
}

func parseVideoProbeOutput(output []byte, allowProgramMap bool) (codecOut string, transcodeOut bool, hasVideoOut bool, incompleteVideoOut bool, hasAudioOut bool, mpegtsProgram mpegtsProgramSelection) {
	doc := ojson.ParseBytes(output)
	streams := doc.Get("streams").Array()
	if allowProgramMap && isMPEGTSFormat(doc.Get("format.format_name").String()) {
		if programs := doc.Get("programs").Array(); len(programs) > 1 {
			if sel, progStreams, bestVideo, ok := selectMPEGTSVideoProgram(programs); ok {
				mpegtsProgram = sel
				codecOut, transcodeOut, incompleteVideoOut = evaluateVideoStreamCopy(bestVideo)
				hasVideoOut = true
				for _, stream := range progStreams {
					if stream.Get("codec_type").String() == "audio" {
						hasAudioOut = true
						break
					}
				}
				return codecOut, transcodeOut, hasVideoOut, incompleteVideoOut, hasAudioOut, mpegtsProgram
			}
		}
	}
	if !allowProgramMap {
		// Explicit audio track or Fusion maps 0:v:0 directly; evaluate codec
		// copy eligibility strictly on input 0's first video stream.
		for _, stream := range streams {
			switch stream.Get("codec_type").String() {
			case "audio":
				hasAudioOut = true
			case "video":
				if !hasVideoOut {
					codecOut, transcodeOut, incompleteVideoOut = evaluateVideoStreamCopy(stream)
					hasVideoOut = true
				}
			}
		}
		return codecOut, transcodeOut, hasVideoOut, incompleteVideoOut, hasAudioOut, mpegtsProgram
	}
	for _, stream := range streams {
		switch stream.Get("codec_type").String() {
		case "audio":
			hasAudioOut = true
		case "video":
			if stream.Get("disposition.attached_pic").Bool() {
				continue
			}
			codec, streamTranscode, streamIncomplete := evaluateVideoStreamCopy(stream)
			if streamIncomplete {
				incompleteVideoOut = true
			}
			transcodeOut = transcodeOut || streamTranscode
			// FFmpeg can select a video track other than the first one.
			transcodeOut = transcodeOut || (hasVideoOut && codec != codecOut)
			hasVideoOut, codecOut = true, codec
		}
	}
	return codecOut, transcodeOut, hasVideoOut, incompleteVideoOut, hasAudioOut, mpegtsProgram
}

func firstHLSSegment(raw []byte, useFMP4 bool) string {
	ext := ".ts"
	if useFMP4 {
		ext = ".m4s"
	}
	for line := range bytes.Lines(raw) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		uri := string(line)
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

// isMPEGTSVideoStreamType reports whether an ISO/IEC 13818-1 PMT stream_type
// unambiguously identifies a standard video elementary stream.
func isMPEGTSVideoStreamType(streamType byte) bool {
	switch streamType {
	case 0x01, // MPEG-1 Video
		0x02, // MPEG-2 Video
		0x10, // MPEG-4 Visual
		0x1B, // H.264 / AVC
		0x24, // H.265 / HEVC
		0x42, // AVS
		0xEA: // VC-1
		return true
	}
	return false
}

// isMPEGTSAudioStreamType reports whether an ISO/IEC 13818-1 PMT stream_type
// unambiguously identifies a standard audio elementary stream.
func isMPEGTSAudioStreamType(streamType byte) bool {
	switch streamType {
	case 0x03, // MPEG-1 Audio
		0x04, // MPEG-2 Audio
		0x0F, // AAC ADTS
		0x11, // AAC LATM
		0x81, // AC-3 (ATSC)
		0x82, // DTS
		0x86, // DTS-HD
		0x87: // E-AC-3 (ATSC)
		return true
	}
	return false
}

var mpeg2CRC32Table = func() [4][256]uint32 {
	var t [4][256]uint32
	for i := range 256 {
		crc := uint32(i) << 24
		for range 8 {
			if (crc & 0x80000000) != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
		t[0][i] = crc
	}
	for k := 1; k < 4; k++ {
		for i := range 256 {
			prev := t[k-1][i]
			t[k][i] = (prev << 8) ^ t[0][byte(prev>>24)]
		}
	}
	return t
}()

// mpeg2CRC32 computes the ISO/IEC 13818-1 Annex A MPEG-2 CRC-32
// (polynomial 0x04C11DB7, init 0xFFFFFFFF, MSB-first, no reflection, no final XOR)
// using a slicing-by-4 lookup table. For a valid PSI section including its
// trailing 4-byte big-endian CRC-32, mpeg2CRC32(sectionWithCRC) == 0.
func mpeg2CRC32(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	t0, t1, t2, t3 := &mpeg2CRC32Table[0], &mpeg2CRC32Table[1], &mpeg2CRC32Table[2], &mpeg2CRC32Table[3]
	for len(data) >= 4 {
		crc ^= binary.BigEndian.Uint32(data[:4])
		crc = t3[byte(crc>>24)] ^ t2[byte(crc>>16)] ^ t1[byte(crc>>8)] ^ t0[byte(crc)]
		data = data[4:]
	}
	for _, b := range data {
		crc = (crc << 8) ^ t0[byte(crc>>24)^b]
	}
	return crc
}

// inspectMPEGTSAudioOnly inspects a local 188-byte MPEG-TS stream in pure Go
// to report whether the segment carries audio packets without any video packets.
// ok is false when the input is not a valid single-packet-PMT MPEG-TS stream
// or contains any private/unrecognized elementary stream type (e.g. 0x06 private
// data such as SMPTE 302M or 0x21 JPEG 2000), signaling the caller to fall back
// to ffprobe.
func inspectMPEGTSAudioOnly(r io.Reader) (audioOnly bool, ok bool) {
	const packetSize = 188
	const chunkPackets = 174 // ~32 KiB per read
	buf := make([]byte, packetSize*chunkPackets)
	carry := 0

	patPrograms := make(map[uint16]map[uint16]struct{}, 2)
	seenPMTs := make(map[uint16]map[uint16]struct{}, 2)
	videoPIDs := make(map[uint16]struct{}, 2)
	audioPIDs := make(map[uint16]struct{}, 2)
	seenPIDs := make(map[uint16]struct{}, 8)
	sawTS := false

	for {
		n, err := r.Read(buf[carry:])
		total := carry + n
		if total >= packetSize {
			if !sawTS {
				if buf[0] != 0x47 || (total >= 2*packetSize && buf[packetSize] != 0x47) {
					return false, false
				}
				sawTS = true
			}
			full := (total / packetSize) * packetSize
			for off := 0; off < full; off += packetSize {
				pkt := buf[off : off+packetSize]
				if pkt[0] != 0x47 {
					return false, false
				}
				if (pkt[1]&0x80) != 0 || (pkt[3]&0xC0) != 0 {
					// Transport error or scrambled TS packet: defer to ffprobe.
					return false, false
				}
				pusi := (pkt[1] & 0x40) != 0
				pid := (uint16(pkt[1]&0x1F) << 8) | uint16(pkt[2])
				afc := (pkt[3] >> 4) & 0x03
				if afc == 0 {
					// Reserved adaptation_field_control value: defer to ffprobe.
					return false, false
				}
				if afc == 2 {
					// Per ITU-T H.222.0 §2.4.3.5 / Table 2-2, adaptation-only packets
					// MUST have adaptation_field_length == 183.
					if pkt[4] != 183 {
						return false, false
					}
					continue
				}
				payloadStart := 4
				if afc == 3 {
					afl := int(pkt[4])
					payloadStart = 5 + afl
					if payloadStart >= packetSize {
						return false, false
					}
				}

				if pid == 0x0000 {
					// Multi-packet PAT continuation or non-zero pointer_field: defer to ffprobe.
					if !pusi || pkt[payloadStart] != 0 {
						return false, false
					}
					pos := payloadStart + 1
					if pos+8 > packetSize || pkt[pos] != 0x00 || (pkt[pos+1]&0x80) == 0 {
						return false, false
					}
					secLen := (int(pkt[pos+1]&0x0F) << 8) | int(pkt[pos+2])
					if secLen < 9 || pos+3+secLen > packetSize {
						return false, false
					}
					if mpeg2CRC32(pkt[pos:pos+3+secLen]) != 0 {
						return false, false
					}
					// Multi-section or inactive PAT: defer to ffprobe.
					if (pkt[pos+5]&0x01) == 0 || pkt[pos+6] != 0 || pkt[pos+7] != 0 {
						return false, false
					}
					// Reject stacked PSI sections or any non-0xFF trailing bytes after PAT CRC.
					for pad := pos + 3 + secLen; pad < packetSize; pad++ {
						if pkt[pad] != 0xFF {
							return false, false
						}
					}
					secEnd := pos + 3 + secLen - 4
					if (secEnd-(pos+8))%4 != 0 {
						return false, false
					}
					patHasProgram := false
					for i := pos + 8; i < secEnd; i += 4 {
						progNum := (uint16(pkt[i]) << 8) | uint16(pkt[i+1])
						pmtPID := (uint16(pkt[i+2]&0x1F) << 8) | uint16(pkt[i+3])
						if progNum != 0 {
							patHasProgram = true
							progs := patPrograms[pmtPID]
							if progs == nil {
								progs = make(map[uint16]struct{}, 1)
								patPrograms[pmtPID] = progs
							}
							progs[progNum] = struct{}{}
						}
					}
					if !patHasProgram {
						return false, false
					}
					continue
				}

				if patProgs, isPMT := patPrograms[pid]; isPMT {
					// Multi-packet PMT continuation or non-zero pointer_field: defer to ffprobe.
					if !pusi || pkt[payloadStart] != 0 {
						return false, false
					}
					pos := payloadStart + 1
					if pos+12 > packetSize || pkt[pos] != 0x02 || (pkt[pos+1]&0x80) == 0 {
						return false, false
					}
					secLen := (int(pkt[pos+1]&0x0F) << 8) | int(pkt[pos+2])
					if secLen < 13 || pos+3+secLen > packetSize {
						// Multi-packet or malformed PMT: defer to ffprobe.
						return false, false
					}
					if mpeg2CRC32(pkt[pos:pos+3+secLen]) != 0 {
						return false, false
					}
					// Multi-section or inactive PMT: defer to ffprobe.
					if (pkt[pos+5]&0x01) == 0 || pkt[pos+6] != 0 || pkt[pos+7] != 0 {
						return false, false
					}
					// Reject stacked PSI sections or any non-0xFF trailing bytes after PMT CRC.
					for pad := pos + 3 + secLen; pad < packetSize; pad++ {
						if pkt[pad] != 0xFF {
							return false, false
						}
					}
					pmtProgNum := (uint16(pkt[pos+3]) << 8) | uint16(pkt[pos+4])
					if pmtProgNum == 0 {
						return false, false
					}
					if _, advertised := patProgs[pmtProgNum]; !advertised {
						return false, false
					}
					secEnd := pos + 3 + secLen - 4
					progInfoLen := (int(pkt[pos+10]&0x0F) << 8) | int(pkt[pos+11])
					i := pos + 12 + progInfoLen
					if i > secEnd {
						return false, false
					}
					for i+5 <= secEnd {
						streamType := pkt[i]
						esPID := (uint16(pkt[i+1]&0x1F) << 8) | uint16(pkt[i+2])
						esInfoLen := (int(pkt[i+3]&0x0F) << 8) | int(pkt[i+4])
						descStart := i + 5
						descEnd := descStart + esInfoLen
						if descEnd > secEnd {
							return false, false
						}
						if isMPEGTSVideoStreamType(streamType) {
							videoPIDs[esPID] = struct{}{}
						} else if isMPEGTSAudioStreamType(streamType) {
							audioPIDs[esPID] = struct{}{}
						} else {
							// Private (0x06), JPEG 2000 (0x21), or any non-standard
							// stream type: bail out conservatively to ffprobe.
							return false, false
						}
						i = descEnd
					}
					// Reject any unconsumed trailing bytes before the PMT CRC32.
					if i != secEnd {
						return false, false
					}
					seenProgs := seenPMTs[pid]
					if seenProgs == nil {
						seenProgs = make(map[uint16]struct{}, 1)
						seenPMTs[pid] = seenProgs
					}
					seenProgs[pmtProgNum] = struct{}{}
					continue
				}

				seenPIDs[pid] = struct{}{}
			}
			carry = total - full
			if carry > 0 {
				copy(buf[:carry], buf[full:total])
			}
		} else {
			carry = total
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return false, false
		}
	}

	if !sawTS || carry != 0 || len(patPrograms) == 0 {
		return false, false
	}
	for pmtPID, progs := range patPrograms {
		seenProgs := seenPMTs[pmtPID]
		for progNum := range progs {
			if _, ok := seenProgs[progNum]; !ok {
				return false, false
			}
		}
	}
	for vpid := range videoPIDs {
		if _, seen := seenPIDs[vpid]; seen {
			return false, true
		}
	}
	for apid := range audioPIDs {
		if _, seen := seenPIDs[apid]; seen {
			return true, true
		}
	}
	return false, false
}

func firstHLSSegmentAudioOnly(ctx context.Context, ffprobeOverride, dir, segment string, useFMP4 bool) bool {
	// Fast path (<0.2ms): parse local 188-byte MPEG-TS segment in pure Go
	// instead of spawning an external ffprobe subprocess (60-250ms).
	if !useFMP4 && segment != "" {
		if media, err := openRelayFile(filepath.Join(dir, segment)); err == nil {
			audioOnly, ok := inspectMPEGTSAudioOnly(media)
			_ = media.Close()
			if ok {
				return audioOnly
			}
		}
	}
	ffprobe := FindFFprobe(ffprobeOverride)
	if ffprobe == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-count_packets", "-show_entries", "stream=codec_type,nb_read_packets", "-of", "json"}
	// Give both segment types the same delete-sharing lifetime while FFprobe
	// counts packets. FFmpeg can rotate a live segment during this probe.
	media, err := openRelayFile(filepath.Join(dir, segment))
	if err != nil {
		return false
	}
	defer media.Close()
	var stdin io.Reader = media
	if useFMP4 {
		init, err := openRelayFile(filepath.Join(dir, "init.mp4"))
		if err != nil {
			return false
		}
		defer init.Close()
		stdin = io.MultiReader(init, media)
	}
	args = append(args, "-protocol_whitelist", ffmpegLocalProtocols, "-i", "pipe:0")
	cmd := newFFmpegCommand(ctx, ffprobe, args...)
	cmd.Stdin = stdin
	output, err := runBoundedFFprobe(cmd)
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
	// The response body is readable by every host on the LAN whenever the relay
	// is bound to 0.0.0.0, so only a small set of transport errors that cannot
	// name a host, port or URL is echoed. Everything else — url.Error (which
	// carries the full upstream URL), dial errors (which carry the resolved
	// address), and any other wrapped cause — collapses to one fixed sentence.
	// The caller logs the real cause locally.
	for _, benign := range []error{io.ErrUnexpectedEOF, io.EOF, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, benign) {
			return benign.Error()
		}
	}
	return relayUpstreamFailure
}

// relayUpstreamFailure is the fixed 502 body for a failed upstream fetch.
const relayUpstreamFailure = "upstream media fetch failed"

// relayWriteTimeout bounds a single downstream write. A player that stops
// reading (paused tab, sleeping TV, stalled LAN cast) must not pin the handler
// or RelayServer.Close indefinitely.
const relayWriteTimeout = 15 * time.Second

const (
	relayDeadlineRenewInterval = 250 * time.Millisecond
	relayWriteClockStrideMask  = 15
)

var errInvalidRelayWrite = errors.New("invalid relay write count")

// extendRelayWriteDeadline pushes the response writer's write deadline forward.
// httptest.ResponseRecorder and other non-network writers do not support
// deadlines; ResponseController reports that as an error, which is harmless.
func extendRelayWriteDeadline(w http.ResponseWriter) {
	if w == nil {
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(relayWriteTimeout))
}

// countingResponseWriter records the bytes a handler actually writes to the
// client while caching *http.ResponseController and throttling deadline
// extensions and speed-window updates so high-rate streams avoid per-chunk
// controller churn and lock contention.
type countingResponseWriter struct {
	http.ResponseWriter
	session             *Session
	rc                  *http.ResponseController
	epoch               time.Time
	epochUnixNs         int64
	nextDeadlineNs      int64
	nextSpeedFlushNs    int64
	writes              uint32
	deadlineUnsupported bool
}

func (c *countingResponseWriter) Unwrap() http.ResponseWriter {
	return c.ResponseWriter
}

func (c *countingResponseWriter) Flush() {
	if flusher, ok := c.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (c *countingResponseWriter) initClock() {
	if c.rc == nil && c.ResponseWriter != nil {
		c.rc = http.NewResponseController(c.ResponseWriter)
	}
	now := time.Now()
	c.epoch = now
	c.epochUnixNs = now.UnixNano()
	if c.rc != nil && !c.deadlineUnsupported {
		if err := c.rc.SetWriteDeadline(now.Add(relayWriteTimeout)); errors.Is(err, http.ErrNotSupported) {
			c.deadlineUnsupported = true
		}
	}
	c.nextDeadlineNs = int64(relayDeadlineRenewInterval)
	c.nextSpeedFlushNs = int64(relaySpeedFlushInterval)
}

func (c *countingResponseWriter) flush() {
	s := c.session
	if s == nil {
		return
	}
	var now time.Time
	if !c.epoch.IsZero() {
		now = c.epoch.Add(time.Since(c.epoch))
	} else {
		now = time.Now()
	}
	s.flushPendingSpeed(now)
}

func (c *countingResponseWriter) Write(p []byte) (int, error) {
	wIdx := c.writes
	c.writes = wIdx + 1
	var elapsedNs int64
	checkClock := false
	if wIdx == 0 && c.epoch.IsZero() {
		c.initClock()
	} else if (wIdx & relayWriteClockStrideMask) == 0 {
		checkClock = true
		elapsedNs = time.Since(c.epoch).Nanoseconds()
		if !c.deadlineUnsupported && c.rc != nil && elapsedNs >= c.nextDeadlineNs {
			if err := c.rc.SetWriteDeadline(c.epoch.Add(time.Duration(elapsedNs) + relayWriteTimeout)); errors.Is(err, http.ErrNotSupported) {
				c.deadlineUnsupported = true
			}
			c.nextDeadlineNs = elapsedNs + int64(relayDeadlineRenewInterval)
		}
	}
	n, err := c.ResponseWriter.Write(p)
	if n > 0 && c.session != nil {
		s := c.session
		s.totalRead.Add(int64(n))
		s.pendingSpeedBytes.Add(int64(n))
		if wIdx == 0 {
			last := s.lastSpeedFlushNs.Load()
			if last == 0 || c.epochUnixNs-last >= int64(relaySpeedFlushInterval) {
				if s.lastSpeedFlushNs.CompareAndSwap(last, c.epochUnixNs) {
					s.flushPendingSpeed(c.epoch)
				}
			}
		} else if checkClock && elapsedNs >= c.nextSpeedFlushNs {
			c.nextSpeedFlushNs = elapsedNs + int64(relaySpeedFlushInterval)
			nowUnixNs := c.epochUnixNs + elapsedNs
			last := s.lastSpeedFlushNs.Load()
			if last == 0 || nowUnixNs-last >= int64(relaySpeedFlushInterval) {
				if s.lastSpeedFlushNs.CompareAndSwap(last, nowUnixNs) {
					s.flushPendingSpeed(c.epoch.Add(time.Duration(elapsedNs)))
				}
			}
		}
	}
	return n, err
}

func (c *countingResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	buf := relayCopyBufPool.Get().(*[32 << 10]byte)
	defer relayCopyBufPool.Put(buf)
	defer c.flush()
	if c.epoch.IsZero() {
		c.initClock()
	}
	var total int64
	b := buf[:]
	for {
		nr, er := r.Read(b)
		if nr > 0 {
			nw, ew := c.Write(b[:nr])
			if nw < 0 || nr < nw {
				nw = 0
				if ew == nil {
					ew = errInvalidRelayWrite
				}
			}
			total += int64(nw)
			if ew != nil {
				return total, ew
			}
			if nr != nw {
				return total, io.ErrShortWrite
			}
		}
		if er != nil {
			if er != io.EOF {
				return total, er
			}
			return total, nil
		}
	}
}

// relayCopyBufPool recycles the 32 KiB buffers used to pump upstream bodies to
// downstream players; allocating one per stream churned the GC.
var relayCopyBufPool = sync.Pool{
	New: func() any { return new([32 << 10]byte) },
}

// testBeforeGzipRetryClassify is an optional test hook invoked after
// readProxyManifestPrefix reads a gzip-retry probe prefix and before those
// bytes are classified and copied out of the pooled buffer.
var testBeforeGzipRetryClassify func()

var errRelayReadIdle = errors.New("upstream media read timed out")

// relayIdleTransport arms the body timeout only when a read blocks. Wrapping
// each response also covers redirect bodies drained inside http.Client.Do.
type relayIdleTransport struct {
	base    http.RoundTripper
	timeout time.Duration
}

func (t relayIdleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	reqWithCtx := req.WithContext(ctx)
	resp, err := t.base.RoundTrip(reqWithCtx)
	if resp != nil && resp.Request == nil {
		resp.Request = reqWithCtx
	}
	if err != nil || resp == nil || resp.Body == nil {
		cancel(nil)
		return resp, err
	}
	resp.Body = &relayIdleBody{body: resp.Body, ctx: ctx, cancel: cancel, timeout: t.timeout}
	return resp, nil
}

const (
	relayIdleFlagTimerArmed uint32 = 1 << iota
	relayIdleFlagTimedOut
	relayIdleFlagClosed
)

// relayIdleBody bounds each blocked upstream read, including the reads made
// by the gzip decoder. Time waiting for headers or a downstream write never
// consumes this budget.
//
// Fast reads avoid per-chunk mutex locks, time.Now() calls, and timer-heap
// Reset/Stop churn: state's low bit marks an active Read while upper bits form
// a monotonic sequence counter, watched by a single coarse timer that arms once
// and disarms automatically once the stream goes idle.
type relayIdleBody struct {
	body    io.ReadCloser
	ctx     context.Context
	cancel  context.CancelCauseFunc
	timeout time.Duration

	state atomic.Uint64
	flags atomic.Uint32

	mu            sync.Mutex
	timer         *time.Timer
	observedState uint64
	observedSince time.Time
}

func (b *relayIdleBody) idleCheckStep() time.Duration {
	if b.timeout <= 0 {
		return 10 * time.Second
	}
	step := b.timeout / 5
	if step > 250*time.Millisecond {
		step = 250 * time.Millisecond
	}
	if step < time.Millisecond {
		if b.timeout < time.Millisecond {
			return max(time.Microsecond, b.timeout)
		}
		step = time.Millisecond
	}
	return step
}

func (b *relayIdleBody) armTimer() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.flags.Load()&(relayIdleFlagClosed|relayIdleFlagTimerArmed) != 0 {
		return
	}
	cur := b.state.Load()
	if cur&1 == 0 {
		return
	}
	if b.timeout <= 0 {
		b.flags.Or(relayIdleFlagTimedOut)
		b.cancel(errRelayReadIdle)
		return
	}
	b.observedState = cur
	b.observedSince = time.Now()
	b.flags.Or(relayIdleFlagTimerArmed)
	step := b.idleCheckStep()
	if b.timer == nil {
		b.timer = time.AfterFunc(step, b.expireRead)
	} else {
		b.timer.Reset(step)
	}
}

func (b *relayIdleBody) expireRead() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.flags.Load()&relayIdleFlagClosed != 0 {
		b.flags.And(^relayIdleFlagTimerArmed)
		return
	}
	cur := b.state.Load()
	if cur&1 == 0 {
		b.flags.And(^relayIdleFlagTimerArmed)
		// Re-check after clearing TimerArmed so a concurrent Read that stored an
		// odd state and observed TimerArmed != 0 cannot miss arming the timer.
		cur = b.state.Load()
		if cur&1 == 0 || b.flags.Load()&relayIdleFlagClosed != 0 {
			b.observedState = 0
			return
		}
		b.flags.Or(relayIdleFlagTimerArmed)
		b.observedState = cur
		b.observedSince = time.Now()
		b.timer.Reset(b.idleCheckStep())
		return
	}
	now := time.Now()
	if cur == b.observedState {
		elapsed := now.Sub(b.observedSince)
		if elapsed >= b.timeout {
			b.flags.Or(relayIdleFlagTimedOut)
			b.flags.And(^relayIdleFlagTimerArmed)
			b.cancel(errRelayReadIdle)
			return
		}
		b.timer.Reset(b.timeout - elapsed)
		return
	}
	b.observedState = cur
	b.observedSince = now
	b.timer.Reset(b.idleCheckStep())
}

func (b *relayIdleBody) Read(p []byte) (int, error) {
	if b.flags.Load()&relayIdleFlagClosed != 0 {
		return 0, net.ErrClosed
	}
	b.state.Add(1)
	fl := b.flags.Load()
	if fl&relayIdleFlagClosed != 0 {
		b.state.Add(1)
		return 0, net.ErrClosed
	}
	if fl&relayIdleFlagTimerArmed == 0 {
		b.armTimer()
	}

	n, err := b.body.Read(p)

	b.state.Add(1)
	if b.flags.Load()&relayIdleFlagTimedOut != 0 {
		return n, errRelayReadIdle
	}
	if err != nil && context.Cause(b.ctx) == errRelayReadIdle {
		return n, errRelayReadIdle
	}
	return n, err
}

func (b *relayIdleBody) Close() error {
	b.flags.Or(relayIdleFlagClosed)
	b.mu.Lock()
	b.flags.And(^relayIdleFlagTimerArmed)
	if b.timer != nil {
		b.timer.Stop()
	}
	b.mu.Unlock()
	b.cancel(nil)
	return b.body.Close()
}

func isDASHProxyPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/proxy/")
	if !ok {
		return false
	}
	id, tail, ok := strings.Cut(rest, "/")
	return ok && id != "" && strings.HasPrefix(tail, "dash/")
}

func (r *RelayServer) handleProxy(w http.ResponseWriter, req *http.Request) {
	// Exact targets use ?t=<token>. DASH URLs carry the directory token in
	// the path so that it survives relative URL resolution.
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
			writeHLSRewriteError(w, rwErr)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.Header().Set("Cache-Control", "no-cache")
		extendRelayWriteDeadline(w)
		if req.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.WriteString(w, rewritten)
		return
	}

	query := req.URL.Query()
	tok := strings.TrimSpace(query.Get("t"))
	var dashPath string
	if rest, ok := strings.CutPrefix(req.URL.EscapedPath(), "/proxy/"+id+"/dash/"); ok {
		tok, dashPath, _ = strings.Cut(rest, "/")
		dashPath = "/" + dashPath
	}
	var upstreamURL string
	var inherited source.HLSVariables
	var allowed bool
	var dashScopePersistent bool
	dashScoped := dashPath != ""
	isSteering := false
	if dashScoped {
		upstreamURL, dashScopePersistent, allowed = sess.resolveDASHRequest(tok, dashPath, req.URL.RawQuery, req.URL.ForceQuery)
		leaf = path.Base(req.URL.Path)
	} else {
		upstreamURL, inherited, allowed = sess.allowed.Lookup(tok)
		if stripped, ok := strings.CutPrefix(upstreamURL, hlsSteeringMarker); ok {
			isSteering = true
			upstreamURL = stripped
		}
		allowed = allowed && !strings.HasPrefix(upstreamURL, dashScopeMarker) &&
			!strings.HasPrefix(upstreamURL, dashNetPathScopeMarker) &&
			!strings.HasPrefix(upstreamURL, dashRootPathScopeMarker) &&
			!strings.HasPrefix(upstreamURL, dashRelativeScopeMarker) &&
			!strings.HasPrefix(upstreamURL, dashXLinkMarker)
	}
	if !allowed || upstreamURL == "" {
		http.Error(w, "forbidden target", http.StatusForbidden)
		return
	}
	// Segments of a public-origin session may only be fetched from public
	// destinations. The playlist rewrite already refuses to register an internal
	// URI, and the redirect policy below refuses to follow one there.
	allowRestricted := !sess.isPublicOrigin()

	rng := strings.TrimSpace(req.Header.Get("Range"))
	if nominatedHas(sess.nominatedHeaders, "range") || requestConnectionNominates(req, "range") {
		rng = ""
	}
	ifRange := ""
	if rng != "" && !nominatedHas(sess.nominatedHeaders, "if-range") && !requestConnectionNominates(req, "if-range") {
		ifRange = strings.TrimSpace(req.Header.Get("If-Range"))
	}
	headOnly := req.Method == http.MethodHead
	hasDeliveryDirectives := !dashScoped && !isSteering && hasHLSDeliveryDirectives(query, req.URL.RawQuery)
	preOpenProbing := !dashScoped && !isSteering && !hasDeliveryDirectives && !headOnly && req.Method == http.MethodGet && sess.isPreOpenProbeActive() && !sess.isPreOpenManifestRetired(tok)
	if preOpenProbing {
		if sess.sessCtx != nil && sess.sessCtx.Err() != nil {
			http.Error(w, "session closed", http.StatusGone)
			return
		}
		inFlight, isOwner := sess.claimPreOpenInFlight(tok, query, req.URL.RawQuery)
		if inFlight != nil {
			if isOwner {
				go func() {
					capture := &preOpenProbeCaptureWriter{header: make(http.Header)}
					defer func() {
						if rec := recover(); rec != nil {
							// Never re-panic outside net/http's handler recovery:
							// turn unexpected pre-open panics into a failed probe so
							// playback falls back cleanly to a fresh GET.
							inFlight.body = nil
							inFlight.isParked = false
							inFlight.close()
							inFlight.finish(sess, tok, http.StatusBadGateway)
							return
						}
						inFlight.finish(sess, tok, capture.statusCode)
					}()
					r.executeProxyRequest(capture, nil, sess, tok, leaf, upstreamURL, query, inherited, dashPath, dashScoped, dashScopePersistent, false, allowRestricted, "", "", false, inFlight)
				}()
			}
			if isOwner || inFlight.matchesRequestQuery(query, req.URL.RawQuery) {
				select {
				case <-inFlight.ready:
					finishWrite, ok := sess.tryBeginPreOpenProbeWrite(tok, inFlight)
					if !ok {
						if sess.isStopped() {
							http.Error(w, "session closed", http.StatusGone)
							return
						}
						// A concurrent LL-HLS delivery directive already retired this token
						// before we committed the probe write; fall through to fetch fresh
						// instead of regressing to the stale probed sequence.
						break
					}
					func() {
						defer finishWrite()
						sess.writePreOpenProbeResult(w, inFlight)
					}()
					return
				case <-req.Context().Done():
					// Probe timed out (e.g. 1.5s). Release the probe handler while the
					// session-owned upstream fetch continues so playback can take it over.
					return
				}
			} else {
				sess.retirePreOpenManifestCached(tok)
			}
		}
	}
	if !dashScoped && !isSteering && !headOnly && req.Method == http.MethodGet {
		if hasDeliveryDirectives {
			sess.retirePreOpenManifestForDirective(req.Context(), tok)
		} else if entry := sess.peekPreOpenCached(tok); entry != nil {
			if !entry.matchesRequestQuery(query, req.URL.RawQuery) {
				sess.retirePreOpenManifestCached(tok)
			} else {
				select {
				case <-entry.ready:
				case <-req.Context().Done():
					return
				}
				if entry.isReusable() {
					if sess.servePreOpenCached(w, req, tok, rng, ifRange, entry) {
						return
					}
				} else {
					sess.discardPreOpenCached(tok, entry)
				}
			}
		}
	}

	r.executeProxyRequest(w, req, sess, tok, leaf, upstreamURL, query, inherited, dashPath, dashScoped, dashScopePersistent, isSteering, allowRestricted, rng, ifRange, headOnly, nil)
}

func (r *RelayServer) executeProxyRequest(
	w http.ResponseWriter,
	req *http.Request,
	sess *Session,
	tok, leaf, upstreamURL string,
	query url.Values,
	inherited source.HLSVariables,
	dashPath string,
	dashScoped, dashScopePersistent, isSteering, allowRestricted bool,
	rng, ifRange string,
	headOnly bool,
	preOpenInFlight *preOpenCachedResponse,
) {
	preOpenProbing := preOpenInFlight != nil
	var upCtx context.Context
	var cancelUp context.CancelFunc
	parked := false
	if preOpenProbing {
		baseCtx := sess.sessCtx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		if baseCtx.Err() != nil {
			http.Error(w, "session closed", http.StatusGone)
			return
		}
		upCtx, cancelUp = context.WithCancel(baseCtx)
		defer func() {
			if !parked {
				cancelUp()
			}
		}()
	} else {
		upCtx, cancelUp = context.WithCancel(req.Context())
		defer cancelUp()
		if sess.sessCtx != nil {
			stopWatch := context.AfterFunc(sess.sessCtx, cancelUp)
			defer stopWatch()
			if sess.sessCtx.Err() != nil {
				http.Error(w, "session closed", http.StatusGone)
				return
			}
		}
	}

	headers := sess.originHeaders
	if headers != sess.crossHeaders && (sess.origOrigin == "" || canonicalOrigin(upstreamURL) != sess.origOrigin) {
		headers = sess.crossHeaders
	}
	knownPlaylist := isLikelyHLSURL(upstreamURL)
	// The parent manifest also identifies variant and rendition playlists
	// whose upstream URL has no HLS suffix. Fetch enough to rewrite them even
	// when a player probes with a two-byte range. The generic stream.m3u8
	// entry can still be ordinary seekable media.
	playlistHint := leaf == "seg.m3u8" || (sess.entryIsPlaylist && upstreamURL == sess.OriginalURL)
	var dashXLink, dashXLinkPersistent bool
	if dashScoped {
		dashXLink, dashXLinkPersistent = sess.lookupDASHXLink(upstreamURL, dashScopePersistent)
	}
	dashHint := sess.entryIsDASH && upstreamURL == sess.OriginalURL
	knownDASH := dashXLink || dashHint || strings.EqualFold(relayInputExtension(upstreamURL), ".mpd")
	withoutRange := knownPlaylist || playlistHint || knownDASH || isSteering
	synthesizeInitialRange := false
	var synthEnd int64
	if !headOnly && !preOpenProbing && !withoutRange &&
		sess.RelayMode == nativeProxyRelayMode &&
		upstreamURL == sess.OriginalURL &&
		relayInputExtension(upstreamURL) == "" &&
		rng != "" {
		if start, end, hasEnd, ok := parsePreOpenByteRange(rng); ok && start == 0 && hasEnd && end < maxPreOpenRangeSpool {
			withoutRange = true
			synthesizeInitialRange = true
			synthEnd = end
		}
	}

	var lastWireContentLength int64 = -1
	fetch := func(ctx context.Context, method string, withoutRange bool) (*http.Response, error) {
		upReq, err := http.NewRequestWithContext(ctx, method, upstreamURL, nil)
		if err != nil {
			return nil, err
		}
		if !relayHostAllowed(upReq.URL.Hostname(), allowRestricted) {
			return nil, errRelayRestrictedTarget
		}
		client := sess.client
		isBlockingReload := false
		if isSteering {
			forwardHLSSteeringQuery(upReq.URL, query)
		} else if !dashScoped && source.ForwardHLSDeliveryDirectives(upReq.URL, query) {
			isBlockingReload = true
			if sess.blockingClient != nil {
				client = sess.blockingClient
			}
		}
		upReq.Header = headers.header.Clone()
		if headers.host != "" {
			upReq.Host = headers.host
		}
		if nominatedHas(sess.nominatedHeaders, "authorization") && upReq.URL != nil {
			upReq.URL.User = nil
		}
		if withoutRange {
			upReq.Header.Del("Range")
			upReq.Header.Del("If-Range")
		} else if rng != "" {
			// rng and ifRange already honor Connection nomination policy.
			upReq.Header.Set("Range", rng)
			if ifRange != "" {
				upReq.Header.Set("If-Range", ifRange)
			}
		}
		reqClient := wrapRelayScopedClientNominated(client, sess.jar, upstreamURL, allowRestricted, sess.nominatedHeaders)
		transport := reqClient.Transport
		if transport == nil {
			transport = http.DefaultTransport
		}
		// Request gzip explicitly on full GETs so the timeout can wrap the wire
		// body before decompression starts, and so a transport hidden behind an
		// opaque RoundTripper never transparently decodes a manifest whose
		// Content-Range total is checked against the relay's wire-byte count. A
		// nominated Accept-Encoding stays off the wire: net/http's transport
		// would otherwise inject its own gzip. When synthesizeInitialRange is
		// active, request identity coding explicitly so a 2-byte startup probe
		// keeps upstream Content-Length and never triggers gzip auto-negotiation.
		if !headOnly && upReq.Header.Get("Range") == "" {
			if synthesizeInitialRange {
				if !nominatedHas(sess.nominatedHeaders, "accept-encoding") {
					upReq.Header.Set("Accept-Encoding", "identity")
				}
			} else {
				requestExplicitGzip(upReq, transport, sess.nominatedHeaders)
			}
		}
		readTimeout := sess.bodyReadTimeout
		if readTimeout <= 0 {
			readTimeout = 10 * time.Second
		}
		reqClient.Transport = relayIdleTransport{base: transport, timeout: readTimeout}
		reqStart := time.Now()
		resp, err := reqClient.Do(upReq)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			sess.recordUpstreamTTFB(time.Since(reqStart), isBlockingReload)
		}
		handedOff := false
		defer func() {
			if !handedOff && resp != nil && resp.Body != nil {
				safeCloseBody(resp.Body)
			}
		}()
		if resp.Request == nil {
			resp.Request = upReq
		}
		if !allowRestricted && resp.StatusCode/100 == 3 && !relayRedirectPermitted(resp) {
			return nil, errRelayRestrictedTarget
		}
		// "identity" is not a coding at all (RFC 9110 §8.4). Dropping it here
		// keeps the sniff and rewrite paths in charge of the body instead of
		// treating the response as an opaque, undecodable stream.
		netx.NormalizeIdentityContentEncoding(resp)
		// Capture the upstream wire Content-Length before gzip decompression
		// clears it, so bounded gzip-compressed recordings keep length evidence.
		lastWireContentLength = resp.ContentLength
		if !headOnly && resp.StatusCode == http.StatusOK {
			if err = netx.DecodeGzipResponse(resp); err != nil {
				return nil, err
			}
		}
		handedOff = true
		return resp, nil
	}

	fetchWithRangeRetry := func(ctx context.Context, method string) (*http.Response, error) {
		resp, err := fetch(ctx, method, withoutRange)
		if !withoutRange && err == nil && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable &&
			strings.EqualFold(strings.TrimSpace(resp.Request.Header.Get("Range")), "bytes=0-") {
			resp.Body.Close()
			withoutRange = true
			return fetch(ctx, method, true)
		}
		return resp, err
	}
	method := http.MethodGet
	if headOnly {
		method = http.MethodHead
	}
	resp, err := fetchWithRangeRetry(upCtx, method)
	if headOnly && err == nil && (resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented) {
		resp.Body.Close()
		// Some live origins implement only GET. Bound the wait for its headers
		// and close the response without reading or draining its live body.
		fallbackCtx, cancelFallback := context.WithTimeout(upCtx, 2*time.Second)
		defer cancelFallback()
		upCtx, method = fallbackCtx, http.MethodGet
		resp, err = fetchWithRangeRetry(upCtx, method)
	}
	isBoundedRangeProbe := false
	if rng != "" && !strings.EqualFold(rng, "bytes=0-") {
		if _, _, hasEnd, ok := parsePreOpenByteRange(rng); ok && hasEnd {
			isBoundedRangeProbe = true
		}
	}
	if err != nil {
		if !headOnly && !preOpenProbing && upstreamURL == sess.OriginalURL && !isBoundedRangeProbe {
			sess.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessUnknown})
		}
		http.Error(w, sanitizedRelayError(err), http.StatusBadGateway)
		return
	}
	defer func() {
		if resp != nil {
			resp.Body.Close()
		}
	}()

	ct := resp.Header.Get("Content-Type")
	finalURL := resp.Request.URL.String()
	redirected := resp.Request.Response != nil
	mediaType := netx.HTTPMediaType(ct)
	typedMedia := strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/")
	explicitHLS := strings.Contains(mediaType, "mpegurl")
	confirmedDASH := dashXLink || mediaType == dashMediaType
	isDASH := confirmedDASH || (!explicitHLS && !typedMedia &&
		(strings.EqualFold(relayInputExtension(finalURL), ".mpd") || (!redirected && dashHint)))
	isPlaylist := !isSteering && (explicitHLS ||
		(!typedMedia && (isLikelyHLSURL(finalURL) || (!redirected && playlistHint && (headOnly || partialHLSResponse(resp))))))
	if isSteering {
		isDASH = false
	}
	playlistRetried := false
	gzipRetryAdopted := false
	var sniffed []byte
	var sniffEOF bool
	var sniffedTS bool
	// gzipMediaDecided records that a single-gzip 206 was decompressed and
	// decisively ruled out as either manifest: the bytes are ordinary media and
	// may stream through in their original coding.
	gzipMediaDecided := false
	if !headOnly && !isPlaylist && !isDASH {
		gzipPartial := netx.HasGzipEncoding(resp) && resp.StatusCode == http.StatusPartialContent
		gzipKind, gzipTruncated := inspectRelayPartialGzipManifest(resp, dashScoped)
		switch gzipKind {
		case relayGzipHLSManifest:
			isPlaylist = true
		case relayGzipDASHManifest:
			// A compressed 206 DASH manifest is inspected exactly like an HLS
			// playlist: the partial body below is replaced by one unranged fetch
			// the relay can decode and rewrite.
			isDASH = true
		}
		if gzipPartial && gzipKind == relayGzipNotManifest && !gzipTruncated {
			gzipMediaDecided = true
		}
		if gzipTruncated && !isPlaylist && !isDASH && !withoutRange &&
			resp.Request != nil && resp.Request.Header.Get("Range") != "" {
			// The sample was cut off before either manifest type could be
			// confirmed or both ruled out. One unranged GET owns the
			// classification; its plaintext prefix must itself confirm a
			// manifest before it replaces the original partial response.
			withoutRange = true
			fullResp, fullErr := fetch(upCtx, http.MethodGet, true)
			if fullErr == nil && fullResp != nil {
				adopted := false
				if (fullResp.StatusCode == http.StatusOK || fullResp.StatusCode == http.StatusPartialContent) &&
					!netx.HasContentEncoding(fullResp) {
					func() {
						probeBufp := relayCopyBufPool.Get().(*[32 << 10]byte)
						defer relayCopyBufPool.Put(probeBufp)
						probeData, pErr := readProxyManifestPrefix(fullResp.Body, probeBufp[:512:512], true)
						if hook := testBeforeGzipRetryClassify; hook != nil {
							hook()
						}
						confirmed := pErr == nil || pErr == io.EOF
						fullIsDASH := confirmed && looksLikeDASH(probeData, dashScoped)
						fullIsHLS := !fullIsDASH && confirmed &&
							netx.HasExtendedM3UHeader(bytes.TrimPrefix(probeData, []byte("\xef\xbb\xbf")), pErr == io.EOF)
						if fullIsDASH || fullIsHLS {
							_ = resp.Body.Close()
							resp = fullResp
							ct = resp.Header.Get("Content-Type")
							sniffed = append([]byte(nil), probeData...)
							sniffEOF = pErr == io.EOF
							if fullIsDASH {
								isDASH = true
							} else {
								isPlaylist = true
								playlistRetried = true
							}
							adopted = true
							gzipRetryAdopted = true
						}
					}()
				}
				if !adopted {
					_ = fullResp.Body.Close()
				}
			}
		}
	}

	var bufp *[32 << 10]byte
	defer func() {
		if bufp != nil {
			relayCopyBufPool.Put(bufp)
		}
	}()
	// A 206 that begins after byte zero is a slice out of the middle of the
	// representation, so its first bytes cannot prove that a manifest starts
	// the representation: an MP4 `free` box payload is free to begin with
	// "#EXTM3U\n". Such a prefix only schedules the unranged confirmation
	// below; the response becomes a playlist or DASH manifest only when that
	// fetch shows a manifest at the start of the body.
	partialOffset, offsetKnown := partialResponseOffset(resp)
	partialAfterZero := !withoutRange && resp.Request != nil &&
		resp.Request.Header.Get("Range") != "" && offsetKnown && partialOffset > 0
	suspectHLS, suspectDASH := false, false
	// Sniff every forwardable body that may start a representation, including a
	// 206. Content-Range is untrusted, origin-supplied metadata: a manifest body
	// must never skip rewriting and URI validation just because the origin
	// claims to answer with a mid-representation slice. A genuine mid-stream 206
	// whose bytes are ordinary media still streams through with its status and
	// Content-Range intact.
	canSniff := resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent
	if !headOnly && !playlistRetried && !gzipRetryAdopted && canSniff && !netx.HasContentEncoding(resp) {
		// Sniff the initial prefix so extensionless HLS playlists served with generic content types
		// (even when the player/ffprobe sent Range: bytes=0-) are detected and have URIs rewritten.
		bufp = relayCopyBufPool.Get().(*[32 << 10]byte)
		var sErr error
		sniffed, sErr = readProxyManifestPrefix(resp.Body, bufp[:512:512], !confirmedDASH || (synthesizeInitialRange && !dashXLink))
		if len(sniffed) > 0 {
			if synthesizeInitialRange && !dashXLink && isDASH &&
				!strings.EqualFold(relayInputExtension(finalURL), ".mpd") &&
				!looksLikeDASH(sniffed, dashScoped) {
				isDASH = false
			}
			trimmed := bytes.TrimSpace(bytes.TrimPrefix(sniffed, []byte("\xef\xbb\xbf")))
			switch {
			case looksLikeDASH(sniffed, dashScoped):
				if partialAfterZero {
					suspectDASH = true
				} else {
					isDASH, isPlaylist = true, false
				}
			case !(dashXLink || isDASH) && netx.HasExtendedM3UHeader(bytes.TrimPrefix(sniffed, []byte("\xef\xbb\xbf")), sErr == io.EOF && resp.StatusCode != http.StatusPartialContent):
				if partialAfterZero {
					suspectHLS = true
				} else {
					isDASH, isPlaylist = false, true
				}
			case source.HasMPEGTransportStreamPrefix(sniffed):
				isPlaylist, sniffedTS = false, true
			case redirected && resp.StatusCode == http.StatusOK && !bytes.HasPrefix([]byte("#EXTM3U"), trimmed):
				// A redirect may advertise the entry's MIME type even when its
				// bytes describe another media format. Stream that body directly.
				isPlaylist = false
			}
		}
		if sErr == io.EOF {
			sniffEOF = true
		} else if sErr != nil {
			if errors.Is(sErr, errDASHManifest) {
				http.Error(w, "upstream XML preamble exceeds size limit", http.StatusBadGateway)
			} else {
				http.Error(w, sanitizedRelayError(sErr), http.StatusBadGateway)
			}
			return
		}
	}

	// An uncompressed manifest (HLS or DASH) cut off by a short range probe
	// cannot be recognized from a truncated preamble (for example "<!", UTF-8
	// BOM, or "#E"), and a manifest-looking prefix inside a mid-representation
	// slice may be ordinary media. Probe the same URI once without a Range and
	// adopt the full response only when its own bytes really are a manifest;
	// otherwise the original 206 body stays the answer. Short ambiguous
	// prefixes at a nonzero offset are not worth a retry: a one-byte "#" at an
	// offset can never be the beginning of a manifest. An empty sniffed prefix
	// means the body was never inspected (or was HEAD), so there is nothing to
	// recover.
	wantHLSPrefixRetry := isPartialHLSPrefix(sniffed) && !partialAfterZero
	wantDASHPrefixRetry := dashXMLPreambleIncomplete(sniffed) && !partialAfterZero
	wantManifestConfirm := suspectHLS || suspectDASH
	if len(sniffed) > 0 && !isDASH && !isPlaylist && !sniffedTS && resp.StatusCode == http.StatusPartialContent &&
		!withoutRange && resp.Request != nil && resp.Request.Header.Get("Range") != "" &&
		(wantHLSPrefixRetry || wantDASHPrefixRetry || wantManifestConfirm) {
		// The probe drops the Range, so the original response can no longer be
		// recovered by another unranged fetch: record that this is the final try.
		withoutRange = true
		fullResp, fullErr := fetch(upCtx, http.MethodGet, true)
		if fullErr == nil && fullResp != nil &&
			(fullResp.StatusCode == http.StatusOK || fullResp.StatusCode == http.StatusPartialContent) &&
			!netx.HasContentEncoding(fullResp) {
			// The probe must not share storage with sniffed: bufp still backs
			// the original 206 prefix, which is written out verbatim when the
			// probe does not confirm a manifest.
			probeBufp := relayCopyBufPool.Get().(*[32 << 10]byte)
			probeData, pErr := readProxyManifestPrefix(fullResp.Body, probeBufp[:512:512], wantDASHPrefixRetry || suspectDASH)
			if errors.Is(pErr, errDASHManifest) {
				relayCopyBufPool.Put(probeBufp)
				_ = fullResp.Body.Close()
				http.Error(w, "upstream XML preamble exceeds size limit", http.StatusBadGateway)
				return
			}
			// Adopt the retried response only when its bytes confirm a DASH
			// manifest or an HLS playlist at the start of the body. A
			// misleading Content-Type (for example application/dash+xml on
			// non-MPD HTML) and a 206 whose only manifest-looking bytes were the
			// original slice's payload must not discard the original range
			// response. A manifest-bearing 206 confirms that the resource is
			// a manifest, but is rejected as incomplete below.
			confirmedPrefix := pErr == nil || pErr == io.EOF
			fullIsDASH := (wantDASHPrefixRetry || suspectDASH) && confirmedPrefix &&
				looksLikeDASH(probeData, dashScoped)
			fullIsHLS := !fullIsDASH && (wantHLSPrefixRetry || suspectHLS) && confirmedPrefix &&
				netx.HasExtendedM3UHeader(bytes.TrimPrefix(probeData, []byte("\xef\xbb\xbf")), pErr == io.EOF)
			if fullIsDASH || fullIsHLS {
				_ = resp.Body.Close()
				resp = fullResp
				ct = resp.Header.Get("Content-Type")
				if fullIsDASH {
					isDASH = true
					isPlaylist = false
				} else {
					isPlaylist = true
					playlistRetried = true
				}
				sniffed = append([]byte(nil), probeData...)
				sniffEOF = pErr == io.EOF
			} else {
				_ = fullResp.Body.Close()
			}
			relayCopyBufPool.Put(probeBufp)
		} else if fullErr == nil && fullResp != nil {
			_ = fullResp.Body.Close()
		}
	}

	if isDASH {
		if partialHLSResponse(resp) && !withoutRange && resp.Request.Header.Get("Range") != "" {
			resp.Body.Close()
			resp, err = fetch(upCtx, method, true)
			if err != nil {
				http.Error(w, sanitizedRelayError(err), http.StatusBadGateway)
				return
			}
			sniffed = nil
		}
		if partialHLSResponse(resp) {
			http.Error(w, "upstream returned a partial DASH manifest", http.StatusBadGateway)
			return
		}
		if resp.StatusCode == http.StatusOK {
			sess.serveDASHManifest(w, resp, sniffed, headOnly, dashScoped, dashXLinkPersistent, preOpenInFlight)
			return
		}
	}

	if isPlaylist && partialHLSResponse(resp) {
		if !withoutRange && resp.Request.Header.Get("Range") != "" {
			resp.Body.Close()
			resp, err = fetch(upCtx, method, true)
			if err != nil {
				http.Error(w, sanitizedRelayError(err), http.StatusBadGateway)
				return
			}
			playlistRetried = true
			sniffed, sniffEOF = nil, false
			ct = resp.Header.Get("Content-Type")
		}
		if partialHLSResponse(resp) {
			http.Error(w, "upstream returned a partial HLS playlist without a range request", http.StatusBadGateway)
			return
		}
	}

	// An undecodable coding can hide a manifest under any URL or media type.
	// A single-gzip 206 may retain its coding once the decoded prefix rules
	// out both HLS and DASH.
	if canSniff && !gzipMediaDecided && !relayManifestBodyInspectable(resp) {
		http.Error(w, "upstream manifest has an unsupported content encoding", http.StatusBadGateway)
		return
	}

	if headOnly {
		setProxyResponseHeaders(w.Header(), resp, leaf)
		// A full GET decodes a single gzip coding before copying or rewriting
		// the body. Its decoded length is unavailable from upstream HEAD.
		if resp.StatusCode == http.StatusOK && netx.HasGzipEncoding(resp) {
			w.Header().Del("Content-Encoding")
			w.Header().Del("Content-Length")
		}
		if isSteering && resp.StatusCode == http.StatusOK && relayManifestBodyInspectable(resp) {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Del("Content-Length")
			w.Header().Del("Accept-Ranges")
		}
		if isPlaylist && resp.StatusCode == http.StatusOK && relayManifestBodyInspectable(resp) &&
			!netx.IsHTMLMediaType(netx.HTTPMediaType(ct)) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-cache")
			// The relay computes the rewritten playlist length from the body.
			w.Header().Del("Content-Length")
			w.Header().Del("Accept-Ranges")
		}
		extendRelayWriteDeadline(w)
		w.WriteHeader(resp.StatusCode)
		return
	}

	if isSteering && resp.StatusCode == http.StatusOK && !netx.HasContentEncoding(resp) {
		var raw []byte
		if sniffEOF {
			raw = sniffed
		} else {
			limit := int64(maxSteeringManifestBytes+1) - int64(len(sniffed))
			rest, err := io.ReadAll(io.LimitReader(resp.Body, limit))
			if err != nil {
				http.Error(w, sanitizedRelayError(err), http.StatusBadGateway)
				return
			}
			raw = rest
			if len(sniffed) > 0 {
				raw = append(sniffed, rest...)
			}
			if len(raw) > maxSteeringManifestBytes {
				http.Error(w, "upstream steering manifest exceeds size limit", http.StatusBadGateway)
				return
			}
		}
		sess.recordBytes(int64(len(raw)))
		if hlsRangeBodyLengthMismatch(resp, len(raw)) {
			http.Error(w, "upstream returned a partial steering manifest", http.StatusBadGateway)
			return
		}
		rewritten, rwErr := sess.rewriteSteeringManifestBounded(raw, resp.Request.URL)
		if rwErr != nil {
			writeHLSRewriteError(w, rwErr)
			return
		}
		respCT := ct
		if respCT == "" {
			respCT = "application/json"
		}
		w.Header().Set("Content-Type", respCT)
		w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.Header().Set("Cache-Control", "no-cache")
		extendRelayWriteDeadline(w)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rewritten)
		return
	}

	badPlaylistType := (isPlaylist || knownPlaylist || playlistHint) &&
		(netx.IsHTMLMediaType(netx.HTTPMediaType(ct)) || netx.LooksLikeHTML(sniffed))
	if resp.StatusCode == http.StatusOK && (badPlaylistType || (playlistRetried && netx.HasContentEncoding(resp))) {
		http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
		return
	}
	if isPlaylist && resp.StatusCode == http.StatusOK && !netx.HasContentEncoding(resp) {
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
			raw = rest
			if len(sniffed) > 0 {
				raw = append(sniffed, rest...)
			}
			if len(raw) > maxPlaylistBytes {
				http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
				return
			}
		}
		sess.recordBytes(int64(len(raw)))
		if hlsRangeBodyLengthMismatch(resp, len(raw)) {
			http.Error(w, "upstream returned a partial HLS playlist", http.StatusBadGateway)
			return
		}
		text := string(raw)
		hasPlaylistHeader := strings.Contains(text, "#EXTM3U")
		if netx.LooksLikeHTML(raw) || (playlistRetried && !hasPlaylistHeader) {
			http.Error(w, "upstream returned invalid HLS playlist", http.StatusBadGateway)
			return
		}
		if hasPlaylistHeader {
			if sess.nativeHLSPreselect && upstreamURL == sess.OriginalURL && strings.Contains(text, "#EXT-X-STREAM-INF") {
				text = sess.maybePreselectNativeMasterPlaylist(text, resp.Request.URL, allowRestricted)
			}
			sess.recordHLSManifestLiveness(text)
			rewritten, rwErr := sess.rewritePlaylistBounded(text, resp.Request.URL, inherited)
			if rwErr != nil {
				writeHLSRewriteError(w, rwErr)
				return
			}
			if preOpenProbing {
				hdr := make(http.Header)
				hdr.Set("Content-Type", "application/vnd.apple.mpegurl")
				hdr.Set("Content-Length", strconv.Itoa(len(rewritten)))
				hdr.Set("Cache-Control", "no-cache")
				preOpenInFlight.statusCode = http.StatusOK
				preOpenInFlight.header = hdr
				preOpenInFlight.body = []byte(rewritten)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Length", strconv.Itoa(len(rewritten)))
			w.Header().Set("Cache-Control", "no-cache")
			extendRelayWriteDeadline(w)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, rewritten)
			return
		}
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		extendRelayWriteDeadline(w)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return
	}

	if preOpenProbing && resp.StatusCode == http.StatusOK {
		// Park the already-open upstream stream and its sniffed prefix so
		// playback consumes the exact same upstream response (preserving
		// single-use URLs and avoiding any dropped initial bytes).
		const probePrefixCap = 564
		knownStreamType := false
		switch mediaType {
		case "video/mp2t", "video/vnd.dlna.mpeg-tts", "application/x-mpegts", "video/x-flv", "flv-application/octet-stream",
			"video/mp4", "video/x-matroska", "video/webm", "video/quicktime", "video/x-msvideo", "audio/mp4", "audio/flac", "audio/wav", "audio/x-wav":
			knownStreamType = true
		}
		if !knownStreamType && len(sniffed) < probePrefixCap && !sniffEOF {
			extra := make([]byte, probePrefixCap-len(sniffed))
			n, rErr := readPrefix(resp.Body, extra, len(extra))
			if n > 0 {
				combined := make([]byte, 0, len(sniffed)+n)
				combined = append(combined, sniffed...)
				combined = append(combined, extra[:n]...)
				sniffed = combined
			}
			if rErr == io.EOF {
				sniffEOF = true
			} else if rErr != nil {
				http.Error(w, sanitizedRelayError(rErr), http.StatusBadGateway)
				return
			}
		}
		prefixCopy := append([]byte(nil), sniffed...)
		// Capture immutable playback headers once while resp is exclusively owned,
		// so concurrent teardown/close can never race or nil-dereference parkedResp.
		playHdr := make(http.Header)
		setProxyResponseHeaders(playHdr, resp, leaf)
		if sniffedTS {
			playHdr.Set("Content-Type", "video/mp2t")
		}
		if !resp.Uncompressed && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) {
			for _, name := range []string{"ETag", "Last-Modified"} {
				if validator := resp.Header.Get(name); validator != "" {
					playHdr.Set(name, validator)
				}
			}
		}
		probeHdr := make(http.Header)
		setProxyResponseHeaders(probeHdr, resp, leaf)
		if sniffedTS {
			probeHdr.Set("Content-Type", "video/mp2t")
		}
		for _, h := range []string{"Icy-Name", "Icy-Metaint"} {
			if v := resp.Header.Get(h); v != "" {
				probeHdr.Set(h, v)
			}
		}
		upstreamLen := resp.ContentLength
		if upstreamLen < 0 && lastWireContentLength >= 0 {
			upstreamLen = lastWireContentLength
		}
		probeHdr.Del("Content-Length")
		probeHdr.Set("X-Kankan-Upstream-Content-Length", strconv.FormatInt(upstreamLen, 10))
		probeHdr.Set("Content-Length", strconv.Itoa(len(prefixCopy)))
		preOpenInFlight.statusCode = http.StatusOK
		preOpenInFlight.probeHeader = probeHdr
		preOpenInFlight.isParked = true
		preOpenInFlight.parkedStatus = resp.StatusCode
		preOpenInFlight.parkedHeader = playHdr
		preOpenInFlight.parkedOriginDate = strings.TrimSpace(resp.Header.Get("Date"))
		preOpenInFlight.parkedContentLength = resp.ContentLength
		preOpenInFlight.parkedResp = resp
		preOpenInFlight.parkedCancel = cancelUp
		preOpenInFlight.parkedPrefix = prefixCopy
		preOpenInFlight.parkedEOF = sniffEOF
		preOpenInFlight.parkedWireLen = upstreamLen
		parked = true
		resp = nil
		return
	}

	observeRawRoot := !headOnly && !preOpenProbing && upstreamURL == sess.OriginalURL && !partialAfterZero
	if synthesizeInitialRange && resp.StatusCode == http.StatusOK &&
		preOpenIfRangeMatches(ifRange, resp.Header, strings.TrimSpace(resp.Header.Get("Date"))) {
		if resp.ContentLength > 0 {
			totalLen := resp.ContentLength
			clampedEnd := min(synthEnd, totalLen-1)
			wantBytes := int(clampedEnd + 1)
			if len(sniffed) < wantBytes {
				if sniffEOF {
					http.Error(w, sanitizedRelayError(io.ErrUnexpectedEOF), http.StatusBadGateway)
					return
				}
				full := make([]byte, wantBytes)
				copy(full, sniffed)
				if _, rErr := io.ReadFull(resp.Body, full[len(sniffed):]); rErr != nil {
					http.Error(w, sanitizedRelayError(rErr), http.StatusBadGateway)
					return
				}
				sniffed = full
			}
			outSlice := sniffed[:wantBytes]
			if observeRawRoot {
				sess.observeNativeRawStream(resp, lastWireContentLength, sniffed, int64(len(sniffed)) >= totalLen)
			}
			setProxyResponseHeaders(w.Header(), resp, leaf)
			if sniffedTS {
				w.Header().Set("Content-Type", "video/mp2t")
			}
			if !resp.Uncompressed {
				for _, name := range []string{"ETag", "Last-Modified"} {
					if validator := resp.Header.Get(name); validator != "" {
						w.Header().Set(name, validator)
					}
				}
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", clampedEnd, totalLen))
			w.Header().Set("Content-Length", strconv.Itoa(len(outSlice)))
			cw := countingResponseWriter{ResponseWriter: w, session: sess}
			cw.initClock()
			defer cw.flush()
			extendRelayWriteDeadline(w)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = cw.Write(outSlice)
			return
		}
		isLiveRaw := sniffedTS ||
			(len(sniffed) >= 1 && sniffed[0] == 0x47) ||
			strings.TrimSpace(resp.Header.Get("Icy-Name")) != "" ||
			strings.TrimSpace(resp.Header.Get("Icy-Metaint")) != "" ||
			(len(sniffed) >= 4 && sniffed[0] == 'F' && sniffed[1] == 'L' && sniffed[2] == 'V' && sniffed[3] == 1) ||
			(len(sniffed) >= 2 && sniffed[0] == 0xff && (sniffed[1]&0xf6) == 0xf0) ||
			mediaType == "video/mp2t" || mediaType == "video/vnd.dlna.mpeg-tts" ||
			mediaType == "application/x-mpegts" || mediaType == "video/x-flv" || mediaType == "flv-application/octet-stream" ||
			mediaType == "audio/aac" || mediaType == "audio/aacp"
		isFiniteBinary := false
		if !isLiveRaw {
			switch mediaType {
			case "video/mp4", "video/x-matroska", "video/webm", "video/quicktime", "video/x-msvideo",
				"video/x-ms-asf", "video/x-ms-wmv", "audio/mp4", "audio/flac", "audio/x-flac",
				"audio/wav", "audio/x-wav", "audio/wave", "audio/aiff", "audio/x-aiff",
				"audio/midi", "audio/x-midi":
				isFiniteBinary = true
			}
			if !isFiniteBinary && relayHasFiniteContainerSignature(sniffed) {
				isFiniteBinary = true
			}
		}
		if shouldSynthesizeUnknownLengthRange(isLiveRaw, isFiniteBinary, resp.ContentLength, lastWireContentLength) {
			wantMax := int(synthEnd + 1)
			if len(sniffed) < wantMax && !sniffEOF {
				extra := make([]byte, wantMax-len(sniffed))
				n, rErr := readPrefix(resp.Body, extra, len(extra))
				if n > 0 {
					combined := make([]byte, 0, len(sniffed)+n)
					combined = append(combined, sniffed...)
					combined = append(combined, extra[:n]...)
					sniffed = combined
				}
				if rErr == io.EOF {
					sniffEOF = true
				} else if rErr != nil {
					http.Error(w, sanitizedRelayError(rErr), http.StatusBadGateway)
					return
				}
			}
			if sniffEOF && lastWireContentLength >= 0 {
				if wireRead, ok := netx.WireBytesRead(resp.Body); ok && wireRead < lastWireContentLength {
					http.Error(w, sanitizedRelayError(io.ErrUnexpectedEOF), http.StatusBadGateway)
					return
				}
			}
			if len(sniffed) > 0 {
				outLen := min(wantMax, len(sniffed))
				outSlice := sniffed[:outLen]
				if observeRawRoot {
					sess.observeNativeRawStream(resp, lastWireContentLength, sniffed, sniffEOF)
					if isFiniteBinary && !sess.nativeMediaObserved.Load() {
						sess.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessFinite})
					}
				}
				setProxyResponseHeaders(w.Header(), resp, leaf)
				if sniffedTS {
					w.Header().Set("Content-Type", "video/mp2t")
				}
				if !resp.Uncompressed {
					for _, name := range []string{"ETag", "Last-Modified"} {
						if validator := resp.Header.Get(name); validator != "" {
							w.Header().Set(name, validator)
						}
					}
				}
				totalStr := "*"
				if sniffEOF {
					totalStr = strconv.Itoa(len(sniffed))
				}
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%s", outLen-1, totalStr))
				w.Header().Set("Content-Length", strconv.Itoa(len(outSlice)))
				cw := countingResponseWriter{ResponseWriter: w, session: sess}
				cw.initClock()
				defer cw.flush()
				extendRelayWriteDeadline(w)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = cw.Write(outSlice)
				return
			}
		}
	}
	if observeRawRoot {
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			rejected := resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusForbidden ||
				resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound
			if !isBoundedRangeProbe || rejected {
				sess.reportNativeMediaObservation(NativeMediaObservation{Liveness: ManifestLivenessUnknown, Rejected: rejected})
			}
		} else {
			sess.observeNativeRawStream(resp, lastWireContentLength, sniffed, sniffEOF && !isBoundedRangeProbe)
		}
	}

	setProxyResponseHeaders(w.Header(), resp, leaf)
	if sniffedTS {
		w.Header().Set("Content-Type", "video/mp2t")
	}
	// These validators describe the upstream bytes. A rewritten manifest or
	// decoded body has a different representation and cannot reuse them.
	if !resp.Uncompressed && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) {
		for _, name := range []string{"ETag", "Last-Modified"} {
			if validator := resp.Header.Get(name); validator != "" {
				w.Header().Set(name, validator)
			}
		}
	}
	cw := countingResponseWriter{ResponseWriter: w, session: sess}
	cw.initClock()
	defer cw.flush()
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	if len(sniffed) > 0 {
		if _, wErr := cw.Write(sniffed); wErr != nil {
			return
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
	if sniffEOF {
		return
	}
	var obsBuf [564]byte
	obsLen := 0
	observeMore := observeRawRoot && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) && !sess.nativeMediaObserved.Load()
	if observeMore {
		obsLen = copy(obsBuf[:], sniffed)
		if obsLen >= len(obsBuf) {
			sess.observeNativeRawStream(resp, lastWireContentLength, obsBuf[:obsLen], !isBoundedRangeProbe)
			observeMore = false
		}
	}
	// The sniffed prefix has already been written, so its storage is reusable.
	if bufp == nil {
		bufp = relayCopyBufPool.Get().(*[32 << 10]byte)
	}
	buf := bufp[:]
	for {
		n, rErr := resp.Body.Read(buf)
		if observeMore && !sess.nativeMediaObserved.Load() {
			if n > 0 && obsLen < len(obsBuf) {
				obsLen += copy(obsBuf[obsLen:], buf[:n])
			}
			reachedCap := obsLen >= len(obsBuf) || rErr == io.EOF
			if reachedCap {
				sess.observeNativeRawStream(resp, lastWireContentLength, obsBuf[:obsLen], !isBoundedRangeProbe)
				observeMore = false
			} else if n > 0 {
				sess.observeNativeRawStream(resp, lastWireContentLength, obsBuf[:obsLen], false)
				if sess.nativeMediaObserved.Load() {
					observeMore = false
				}
			}
		}
		if n > 0 {
			if _, wErr := cw.Write(buf[:n]); wErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rErr == io.EOF {
			return
		}
		if rErr != nil {
			// Headers are already committed. Abort the HTTP stream so even
			// chunked responses surface a transport error to the player.
			panic(http.ErrAbortHandler)
		}
	}
}

func shouldSynthesizeUnknownLengthRange(isLiveRaw, isFiniteBinary bool, contentLength, lastWireContentLength int64) bool {
	return !isLiveRaw && contentLength < 0 && (isFiniteBinary || lastWireContentLength > 0)
}

func relayHasFiniteContainerSignature(b []byte) bool {
	if len(b) == 0 || b[0] == 0x47 {
		return false
	}
	if len(b) >= 4 && b[0] == 'F' && b[1] == 'L' && b[2] == 'V' && b[3] == 1 {
		return false
	}
	if len(b) >= 2 && b[0] == 0xff && (b[1]&0xf6) == 0xf0 {
		return false
	}
	switch {
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) &&
		(bytes.Equal(b[8:12], []byte("WAVE")) || bytes.Equal(b[8:12], []byte("AVI "))):
		return true
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("FORM")) &&
		(bytes.Equal(b[8:12], []byte("AIFF")) || bytes.Equal(b[8:12], []byte("AIFC"))):
		return true
	case len(b) >= 8 && bytes.Equal(b[4:8], []byte("ftyp")):
		return true
	case len(b) >= 8 && bytes.Equal(b[0:8], []byte{0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11}):
		return true
	case len(b) >= 4 && (bytes.Equal(b[0:4], ebmlMagic) ||
		bytes.Equal(b[0:4], []byte("fLaC")) ||
		bytes.Equal(b[0:4], []byte("OggS")) ||
		bytes.Equal(b[0:4], []byte("MThd"))):
		return true
	case len(b) >= 3 && bytes.Equal(b[0:3], []byte("ID3")):
		return true
	default:
		return false
	}
}

// relayManifestBodyInspectable reports whether the GET path decodes and
// inspects this response before a manifest is forwarded. Identity was
// normalized away during the fetch, and a single gzip coding on a full 200 is
// decoded (a 206 keeps its bytes for range handling, and any other object or
// multi-coding chain stays opaque). A HEAD probe mirrors that GET, so its
// headers must not promise a playlist body the GET path would reject.
func relayManifestBodyInspectable(resp *http.Response) bool {
	if resp == nil || !netx.HasContentEncoding(resp) {
		return true
	}
	return resp.StatusCode == http.StatusOK && netx.HasGzipEncoding(resp)
}

func setProxyResponseHeaders(dst http.Header, resp *http.Response, leaf string) {
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Retry-After"} {
		if v := resp.Header.Get(h); v != "" {
			dst.Set(h, v)
		}
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		mediaType := netx.HTTPMediaType(resp.Header.Get("Content-Type"))
		disguised := strings.HasPrefix(mediaType, "image/") || strings.HasPrefix(mediaType, "text/")
		switch strings.ToLower(path.Ext(leaf)) {
		case ".mp4", ".m4s":
			if disguised || mediaType == "" || mediaType == "application/octet-stream" {
				dst.Set("Content-Type", "video/mp4")
			}
		case ".ts":
			if disguised {
				dst.Set("Content-Type", "video/mp2t")
			}
		}
	}
	for _, encoding := range resp.Header.Values("Content-Encoding") {
		dst.Add("Content-Encoding", encoding)
	}
}

func (s *Session) openSegment(path string) (*os.File, error) {
	f, err := openRelayFile(path)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		_ = f.Close()
		return nil, os.ErrClosed
	}
	if s.segmentReaders == nil {
		s.segmentReaders = make(map[*os.File]struct{})
	}
	s.segmentReaders[f] = struct{}{}
	return f, nil
}

func (s *Session) closeSegment(f *os.File) {
	_ = f.Close()
	s.mu.Lock()
	delete(s.segmentReaders, f)
	s.mu.Unlock()
}

func readRelayFile(path string) ([]byte, error) {
	f, err := openRelayFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func (r *RelayServer) handleLocalHLS(w http.ResponseWriter, req *http.Request) {
	rest := strings.TrimPrefix(req.URL.Path, "/hls/")
	id, file, ok := strings.Cut(rest, "/")
	if !ok || id == "" || strings.HasPrefix(file, ".") || !filepath.IsLocal(file) || strings.ContainsAny(file, `/\:`) || strings.Contains(file, "..") {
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
	if strings.HasSuffix(strings.ToLower(file), ".m3u8") {
		data, err := readRelayFile(full)
		if err != nil {
			http.NotFound(w, req)
			return
		}
		trimmed := bytes.TrimSpace(data)
		if !bytes.HasPrefix(trimmed, []byte("#EXTM3U")) {
			// Guard against any transient non-atomic manifest update on disk:
			// retry once briefly, then fall back to the last valid manifest so
			// AVPlayer never receives a 0-byte 200 OK that stalls playback.
			time.Sleep(20 * time.Millisecond)
			if retry, rErr := readRelayFile(full); rErr == nil && bytes.HasPrefix(bytes.TrimSpace(retry), []byte("#EXTM3U")) {
				data = retry
				trimmed = bytes.TrimSpace(data)
			}
		}
		var text string
		if bytes.HasPrefix(trimmed, []byte("#EXTM3U")) {
			text = annotateLocalHLSPlaylist(string(data), localHLSPlaylistIsFinite(sess, data))
			sess.mu.Lock()
			sess.lastValidPlaylist = text
			sess.mu.Unlock()
		} else {
			sess.mu.Lock()
			text = sess.lastValidPlaylist
			sess.mu.Unlock()
			if text == "" {
				http.Error(w, "playlist temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		extendRelayWriteDeadline(w)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Length", strconv.Itoa(len(text)))
		if req.Method != http.MethodHead {
			n, _ := io.WriteString(w, text)
			sess.recordBytes(int64(n))
		}
		return
	}
	// Media segments stream from disk with Range support instead of being read
	// whole into memory: segments can be several megabytes, and native players
	// issue ranged requests when seeking within them. Transferred bytes are
	// recorded from what ServeContent actually writes, so a 206 range response
	// or a HEAD probe does not count the full file. openRelayFile grants
	// delete sharing on Windows so temp-dir cleanup is not blocked by a
	// response that is still finishing.
	f, err := sess.openSegment(full)
	if err != nil {
		http.NotFound(w, req)
		return
	}
	defer sess.closeSegment(f)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, req)
		return
	}
	contentType := "video/mp2t"
	switch strings.ToLower(filepath.Ext(file)) {
	case ".mp4", ".m4s":
		contentType = "video/mp4"
	}
	w.Header().Set("Content-Type", contentType)
	cw := &countingResponseWriter{ResponseWriter: w, session: sess}
	defer cw.flush()
	http.ServeContent(cw, req, filepath.Base(file), info.ModTime(), f)
}

const (
	// localHLSAppMarker and localHLSTypeMarker identify a playlist as produced
	// by this app (APTV Ch. 5.8).
	localHLSAppMarker  = "#EXT-X-APP APTV"
	localHLSTypeMarker = "#EXT-X-APTV-TYPE"
)

// localHLSPlaylistIsFinite classifies a locally generated media playlist: a
// session flagged finite, an EVENT playlist, or one carrying ENDLIST/VOD is a
// finite archive; everything else is a live window.
func localHLSPlaylistIsFinite(sess *Session, data []byte) bool {
	if sess != nil && sess.isFinite {
		return true
	}
	return playlistHasTag(data, "#EXT-X-PLAYLIST-TYPE:EVENT") || probePlaylistIsFinite(data)
}

// clampLocalHLSTargetDuration enforces RFC 8216 §4.3.3.1: EXT-X-TARGETDURATION
// must be a positive integer (>= 1). As defense-in-depth against FFmpeg rounding
// sub-second initial segments down to 0, any #EXT-X-TARGETDURATION:0 (or negative)
// line is clamped to #EXT-X-TARGETDURATION:1.
func clampLocalHLSTargetDuration(text string) string {
	const (
		prefix     = "#EXT-X-TARGETDURATION:"
		leadPrefix = "#EXT-X-TARGET"
		needle     = "DURATION:"
	)
	// Search for "DURATION:" (leading byte 'D') rather than "#EXT-X-TARGETDURATION:"
	// so SIMD IndexByte('D') flies past thousands of "#EXTINF:" segment lines
	// without false prefix hits.
	needleIdx := strings.Index(text, needle)
	if needleIdx < 0 {
		return text
	}
	var b strings.Builder
	copied := 0
	changed := false
	for {
		if needleIdx >= len(leadPrefix) && text[needleIdx-len(leadPrefix):needleIdx] == leadPrefix {
			pos := needleIdx - len(leadPrefix)
			lineStart := strings.LastIndexByte(text[:pos], '\n') + 1
			leadingOK := true
			for j := lineStart; j < pos; j++ {
				c := text[j]
				if c != ' ' && c != '\t' && c != '\r' && c != '\v' && c != '\f' {
					leadingOK = false
					break
				}
			}
			if !leadingOK && strings.TrimSpace(text[lineStart:pos]) == "" {
				leadingOK = true
			}

			valStart := needleIdx + len(needle)
			nlRel := strings.IndexByte(text[valStart:], '\n')
			valEnd := len(text)
			lineEnd := len(text)
			if nlRel >= 0 {
				valEnd = valStart + nlRel
				lineEnd = valEnd + 1
				if valEnd > valStart && text[valEnd-1] == '\r' {
					valEnd--
				}
			}

			if leadingOK {
				if dur, err := strconv.Atoi(strings.TrimSpace(text[valStart:valEnd])); err == nil && dur <= 0 {
					if !changed {
						b.Grow(len(text))
						changed = true
					}
					b.WriteString(text[copied:lineStart])
					b.WriteString(prefix)
					b.WriteByte('1')
					if nlRel >= 0 {
						b.WriteString(text[valEnd:lineEnd])
					}
					copied = lineEnd
				}
			}
			nextRel := strings.Index(text[lineEnd:], needle)
			if nextRel < 0 {
				break
			}
			needleIdx = lineEnd + nextRel
			continue
		}
		searchFrom := needleIdx + len(needle)
		nextRel := strings.Index(text[searchFrom:], needle)
		if nextRel < 0 {
			break
		}
		needleIdx = searchFrom + nextRel
	}
	if !changed {
		return text
	}
	b.WriteString(text[copied:])
	return b.String()
}

// annotateLocalHLSPlaylist prepends APTV's identification markers to a locally
// generated playlist (APTV Ch. 5.8): #EXT-X-APP APTV plus the mandatory
// #EXT-X-APTV-TYPE live|vod classification, so every local playlist carries
// both. A playlist that already carries one marker gains only the missing line,
// and text without an #EXTM3U header is returned unchanged.
func annotateLocalHLSPlaylist(text string, finite bool) string {
	if !strings.HasPrefix(text, "#EXTM3U") {
		return text
	}
	text = clampLocalHLSTargetDuration(text)
	hasApp := strings.Contains(text, localHLSAppMarker)
	hasType := strings.Contains(text, localHLSTypeMarker)
	if hasApp && hasType {
		return text
	}
	newline := "\n"
	if strings.HasPrefix(text, "#EXTM3U\r\n") {
		newline = "\r\n"
	}
	playlistType := "live"
	if finite {
		playlistType = "vod"
	}
	var b strings.Builder
	b.Grow(len(text) + len(localHLSAppMarker) + len(localHLSTypeMarker) + len(playlistType) + 8)
	b.WriteString("#EXTM3U")
	b.WriteString(newline)
	if !hasApp {
		b.WriteString(localHLSAppMarker)
		b.WriteString(newline)
	}
	if !hasType {
		b.WriteString(localHLSTypeMarker + " " + playlistType)
		b.WriteString(newline)
	}
	b.WriteString(strings.TrimPrefix(strings.TrimPrefix(text, "#EXTM3U"), newline))
	return b.String()
}

const (
	hlsSteeringMarker        = "hls-steering:"
	maxSteeringManifestBytes = 1 << 20
)

// forwardHLSSteeringQuery merges client-supplied HLS Content Steering query
// parameters (_HLS_pathway, _HLS_throughput, and any other _HLS_* params) onto
// the upstream steering URL while preserving existing origin query parameters
// and never forwarding the relay proxy token "t".
func forwardHLSSteeringQuery(target *url.URL, incoming url.Values) {
	if target == nil || len(incoming) == 0 {
		return
	}
	forwarded := url.Values{}
	for name, vals := range incoming {
		if !strings.HasPrefix(name, "_HLS_") || len(vals) == 0 {
			continue
		}
		forwarded[name] = append([]string(nil), vals...)
	}
	if len(forwarded) == 0 {
		return
	}
	var fields []string
	if target.RawQuery != "" {
		for field := range strings.SplitSeq(target.RawQuery, "&") {
			if field == "" {
				continue
			}
			key, _, _ := strings.Cut(field, "=")
			name, err := url.PathUnescape(key)
			if err == nil && forwarded.Has(name) {
				continue
			}
			fields = append(fields, field)
		}
	}
	fields = append(fields, forwarded.Encode())
	target.RawQuery = strings.Join(fields, "&")
}

// rewriteSteeringManifestBounded validates and rewrites an HLS Content Steering
// JSON manifest, resolving and proxying any RELOAD-URI while preserving all
// unknown JSON fields per Apple's HLS Content Steering Specification.
func (s *Session) rewriteSteeringManifestBounded(raw []byte, baseURL *url.URL) ([]byte, error) {
	if s.sessCtx != nil && s.sessCtx.Err() != nil {
		return nil, s.sessCtx.Err()
	}
	manifest, absURL, err := parseAndValidateSteeringManifest(raw, baseURL, s.isPublicOrigin(), true)
	if err != nil {
		return nil, err
	}
	if absURL == "" {
		return raw, nil
	}
	batch := s.allowed.NewBatch()
	token, err := batch.Register(hlsSteeringMarker+absURL, source.HLSVariables{})
	if err != nil {
		batch.Abort()
		return nil, err
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		batch.Abort()
		return nil, context.Canceled
	}
	commitErr := batch.Commit()
	s.mu.Unlock()
	if commitErr != nil {
		return nil, commitErr
	}
	proxiedReload := "/proxy/" + s.ID + "/steer.json?t=" + token
	encodedReload, err := json.Marshal(proxiedReload)
	if err != nil {
		return nil, err
	}
	manifest["RELOAD-URI"] = encodedReload
	out, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// rewriteInlineSteeringDataLine validates every inline data: SERVER-URI inside
// an #EXT-X-CONTENT-STEERING tag and rewrites any RELOAD-URI through the same
// SSRF + relay proxy token pipeline as HTTP steering manifests. Valid inline
// manifests without a RELOAD-URI are preserved verbatim.
func (s *Session) rewriteInlineSteeringDataLine(line string, baseURL *url.URL, publicOrigin bool, batch *source.HLSProxyBatch) (string, error) {
	const tagPrefix = "#EXT-X-CONTENT-STEERING:"
	if !strings.HasPrefix(line, tagPrefix) {
		return line, nil
	}
	attrs := line[len(tagPrefix):]
	rewrittenAttrs, changed, err := rewriteHLSPreselectURIs(attrs, func(value string) (string, error) {
		if !isHLSDataURI(value) {
			return value, nil
		}
		meta, isBase64, decoded, parseErr := parseHLSContentSteeringDataURI(value)
		if parseErr != nil {
			return "", parseErr
		}
		manifest, absURL, valErr := parseAndValidateSteeringManifest(decoded, baseURL, publicOrigin, true)
		if valErr != nil {
			return "", valErr
		}
		if absURL == "" {
			return value, nil
		}
		steerTok, regErr := batch.Register(hlsSteeringMarker+absURL, source.HLSVariables{})
		if regErr != nil {
			return "", regErr
		}
		proxiedReload := "/proxy/" + s.ID + "/steer.json?t=" + steerTok
		encodedReload, mErr := json.Marshal(proxiedReload)
		if mErr != nil {
			return "", mErr
		}
		manifest["RELOAD-URI"] = encodedReload
		out, mErr := json.Marshal(manifest)
		if mErr != nil {
			return "", mErr
		}
		return encodeHLSContentSteeringDataURI(meta, isBase64, out)
	})
	if err != nil {
		return "", err
	}
	if !changed {
		return line, nil
	}
	return tagPrefix + rewrittenAttrs, nil
}

// extractInlineSteeringDataLines replaces valid inline data: SERVER-URI
// #EXT-X-CONTENT-STEERING lines with temporary comment placeholders so
// source.RewriteProxyHLSPlaylistWithVariablesBoundedErr can process the rest
// of the playlist without rejecting RFC 2397 inline steering manifests.
func extractInlineSteeringDataLines(text string) (working string, placeholders map[string]string, err error) {
	if !strings.Contains(text, "#EXT-X-CONTENT-STEERING:") {
		return text, nil, nil
	}
	lines := strings.Split(text, "\n")
	changed := false
	for i, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(trimmed, "#EXT-X-CONTENT-STEERING:") {
			continue
		}
		attrs := trimmed[len("#EXT-X-CONTENT-STEERING:"):]
		hasData := false
		hasNonData := false
		var dataErr error
		_ = forEachHLSPreselectURI(attrs, func(value string) error {
			if isHLSDataURI(value) {
				hasData = true
				if vErr := validateHLSContentSteeringDataURI(value); vErr != nil {
					dataErr = vErr
					return vErr
				}
			} else {
				hasNonData = true
			}
			return nil
		})
		if dataErr != nil {
			return "", nil, dataErr
		}
		if !hasData || hasNonData {
			continue
		}
		if hasControlByte(trimmed) {
			return "", nil, source.ErrHLSDisallowedURI
		}
		if placeholders == nil {
			placeholders = make(map[string]string)
		}
		placeholder := "#KANKAN-INLINE-STEERING-" + strconv.Itoa(i) + "-" + newSessionID()
		placeholders[placeholder] = trimmed
		lines[i] = placeholder
		changed = true
	}
	if !changed {
		return text, nil, nil
	}
	return strings.Join(lines, "\n"), placeholders, nil
}

// rewritePlaylistBounded rewrites one upstream manifest as a single atomic batch: every
// target the rewritten playlist hands to the player is published together (or not at
// all). A VOD playlist that cannot fit the proxy registry therefore fails the whole
// response instead of returning HTTP 200 with already-evicted early segments.
func (s *Session) rewritePlaylistBounded(text string, baseURL *url.URL, inherited source.HLSVariables) (string, error) {
	if s.sessCtx != nil && s.sessCtx.Err() != nil {
		return "", s.sessCtx.Err()
	}
	hasSteering := strings.Contains(text, "#EXT-X-CONTENT-STEERING:")
	workingText, inlineSteering, err := extractInlineSteeringDataLines(text)
	if err != nil {
		return "", err
	}
	publicOrigin := s.isPublicOrigin()
	batch := s.allowed.NewBatch()
	var publicAuthority string
	var stagedTokens map[string]string
	if hasSteering {
		stagedTokens = make(map[string]string)
	}
	rewritten, err := source.RewriteProxyHLSPlaylistWithVariablesBoundedErr(workingText, baseURL, inherited, source.MaxExpandedHLSPlaylistBytes, func(absURL, ext string, vars source.HLSVariables) (string, error) {
		if publicOrigin {
			var authorityErr error
			publicAuthority, authorityErr = checkPublicHLSAuthority(absURL, publicAuthority)
			if authorityErr != nil {
				return "", authorityErr
			}
		}
		token, regErr := batch.Register(absURL, vars)
		if regErr != nil {
			return "", regErr
		}
		if stagedTokens != nil {
			stagedTokens[token] = absURL
		}
		return "/proxy/" + s.ID + "/seg" + ext + "?t=" + token, nil
	})
	if err != nil {
		batch.Abort()
		return "", err
	}
	if hasSteering {
		lines := strings.Split(rewritten, "\n")
		modified := false
		for i, line := range lines {
			if orig, ok := inlineSteering[line]; ok {
				rewrittenLine, rwErr := s.rewriteInlineSteeringDataLine(orig, baseURL, publicOrigin, batch)
				if rwErr != nil {
					batch.Abort()
					return "", rwErr
				}
				lines[i] = rewrittenLine
				modified = true
				continue
			}
			if !strings.HasPrefix(line, "#EXT-X-CONTENT-STEERING:") {
				continue
			}
			attrs := line[len("#EXT-X-CONTENT-STEERING:"):]
			updatedLine := line
			var regErr error
			_ = forEachHLSPreselectURI(attrs, func(value string) error {
				u, parseErr := url.Parse(value)
				if parseErr != nil {
					return nil
				}
				tok := u.Query().Get("t")
				absURL, ok := stagedTokens[tok]
				if !ok {
					return nil
				}
				steerTok, rErr := batch.Register(hlsSteeringMarker+absURL, source.HLSVariables{})
				if rErr != nil {
					regErr = rErr
					return rErr
				}
				updatedLine = strings.Replace(updatedLine, "?t="+tok, "?t="+steerTok, 1)
				modified = true
				return nil
			})
			if regErr != nil {
				batch.Abort()
				return "", regErr
			}
			lines[i] = updatedLine
		}
		if modified {
			rewritten = strings.Join(lines, "\n")
			if len(rewritten) > source.MaxExpandedHLSPlaylistBytes {
				batch.Abort()
				return "", source.ErrHLSPlaylistTooLarge
			}
		}
	}
	// Stop clears the registry. A rewrite that already buffered the manifest
	// may finish staging after Stop, but must never publish fresh targets then.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return "", context.Canceled
	}
	if err := batch.Commit(); err != nil {
		return "", err
	}
	return rewritten, nil
}

// checkPublicHLSAuthority reuses the last parsed authority within this rewrite.
// A path or query boundary guarantees the authority ends at the same byte.
// Escapes, fragments and control bytes still go through net/url validation.
func checkPublicHLSAuthority(raw, previous string) (string, error) {
	if suffix, ok := strings.CutPrefix(raw, previous); previous != "" && ok {
		if suffix == "" || ((suffix[0] == '/' || suffix[0] == '?') && !strings.ContainsAny(suffix, "%#") && !hasControlByte(suffix)) {
			return previous, nil
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || !relayHostAllowed(u.Hostname(), false) {
		return "", source.ErrHLSDisallowedURI
	}
	if u.Scheme != "" {
		start := len(u.Scheme) + len("://")
		if end := strings.IndexAny(raw[start:], "/?#"); end >= 0 {
			return raw[:start+end], nil
		}
		return raw, nil
	}
	return previous, nil
}

// writeHLSRewriteError reports a failed manifest rewrite as 502, distinguishing a
// playlist that points at an internal destination from one whose protected target set
// cannot fit the proxy registry, and from one that exceeds the playlist byte budget.
func writeHLSRewriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, context.Canceled):
		http.Error(w, "session closed", http.StatusGone)
	case errors.Is(err, source.ErrHLSDisallowedURI):
		http.Error(w, "upstream HLS playlist references a disallowed URI", http.StatusBadGateway)
	case errors.Is(err, source.ErrHLSProxyBudgetExceeded):
		http.Error(w, "upstream HLS playlist references too many segments", http.StatusBadGateway)
	default:
		http.Error(w, "upstream HLS playlist exceeds size limit", http.StatusBadGateway)
	}
}

func isLikelyHLSURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	var ext string
	if isLocalRelayInput(raw) {
		ext = relayInputExtension(raw)
	} else if u, err := url.Parse(raw); err == nil {
		ext = path.Ext(u.Path)
	} else {
		return strings.Contains(strings.ToLower(raw), ".m3u8")
	}
	switch strings.ToLower(ext) {
	case ".m3u8", ".m3u":
		return true
	default:
		return false
	}
}

// Bounds for the unauthenticated RTSP DESCRIBE redirect probe. Servers on the
// local network or the internet may be hostile or broken and streaming an
// endless status/header block, so the probe reads a hard byte budget and only
// a fixed number of header lines.
const (
	rtspProbeResponseLimit = 16 << 10
	rtspProbeHeaderLimit   = 64
)

// DetectRTSPRedirect sends a lightweight RTSP DESCRIBE to follow 301/302 Location redirects (APTV Ch. 6.7).
func DetectRTSPRedirect(ctx context.Context, rawURL, userAgent string) (string, error) {
	return detectRTSPRedirect(ctx, rawURL, userAgent, net.DefaultResolver.LookupNetIP)
}

func detectRTSPRedirect(ctx context.Context, rawURL, userAgent string, lookupIP func(context.Context, string, string) ([]netip.Addr, error)) (location string, err error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "rtsp") || u.Host == "" {
		return "", errors.New("not an rtsp url")
	}
	hostPort := u.Host
	if _, _, err := net.SplitHostPort(hostPort); err != nil {
		hostPort = net.JoinHostPort(u.Hostname(), "554")
	}
	ua := sanitizedUserAgent(userAgent)
	if ua == "" {
		ua = source.DefaultUserAgent()
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, 3*time.Second)
	defer cancelDial()
	dial := (&net.Dialer{}).DialContext
	if !isRelayRestrictedHost(u.Hostname()) {
		dial = relayRestrictedDialGuard(dial, lookupIP)
	}
	conn, err := dial(dialCtx, "tcp", hostPort)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	// DialContext stops observing the context after the socket is connected.
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		stopClose()
		if ctxErr := ctx.Err(); ctxErr != nil {
			location, err = "", ctxErr
		}
	}()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	var req strings.Builder
	u.User = nil // The redirect probe is unauthenticated, including its request URI.
	req.WriteString("DESCRIBE " + u.String() + " RTSP/1.0\r\nCSeq: 1\r\n")
	req.WriteString("User-Agent: " + ua + "\r\n")
	req.WriteString("Accept: application/sdp\r\n\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		return "", err
	}
	br := bufio.NewReader(io.LimitReader(conn, rtspProbeResponseLimit))
	statusLine, err := br.ReadString('\n')
	if err != nil {
		// Truncated/oversized status line: treat as "no redirect" instead of
		// buffering unbounded untrusted input.
		return "", nil
	}
	fields := strings.Fields(statusLine)
	if len(fields) < 2 || (fields[1] != "301" && fields[1] != "302") {
		return "", nil
	}
	for lines := 0; lines < rtspProbeHeaderLimit; lines++ {
		line, err := br.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" || err != nil {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Location") {
			loc, ok := sanitizeHeaderValue(v)
			if !ok || loc == "" {
				return "", nil
			}
			return loc, nil
		}
	}
	return "", nil
}

// FindFFmpeg locates ffmpeg across explicit override, the copy packaged beside
// the executable, PATH, and Homebrew folders. The bundled build wins over PATH
// so packaged .app / .AppImage / Windows builds keep the pinned ffmpeg they
// shipped and were tested with.
func FindFFmpeg(override string) string {
	if runtime.GOOS == "windows" {
		return winproc.FindMediaTool("ffmpeg", override, FindBundledBinary("ffmpeg"))
	}
	if p := strings.TrimSpace(override); p != "" {
		if fi, err := os.Stat(p); err == nil && fi != nil && !fi.IsDir() {
			return p
		}
	}
	if p := FindBundledBinary("ffmpeg"); p != "" {
		return p
	}
	return preview.FindFFmpeg("")
}

// FindFFprobe locates ffprobe across explicit override, the copy packaged
// beside the executable, PATH, and Homebrew folders.
func FindFFprobe(override string) string {
	if runtime.GOOS == "windows" {
		return winproc.FindMediaTool("ffprobe", override, FindBundledBinary("ffprobe"))
	}
	candidates := []string{override, FindBundledBinary("ffprobe")}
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

// isProbePseudoProtocol reports whether input names an FFmpeg protocol that
// demultiplexes another stream (pipe:, fd:, concat:) instead of a media
// resource. These spellings pass isLocalRelayInput because they carry no
// "://", so the probe must reject them by name before ffprobe opens them. A
// literal local path that merely contains the same text (for example
// "/media/pipe:0.ts") is not a protocol prefix and stays probeable.
func isProbePseudoProtocol(input string) bool {
	for _, prefix := range []string{"pipe:", "fd:", "concat:"} {
		if hasURLPrefix(input, prefix) {
			return true
		}
	}
	return false
}

// ProbeStreamInfoWithProxyOpts inspects stream metadata via ffprobe with explicit proxy and system-proxy policy.
func ProbeStreamInfoWithProxyOpts(ctx context.Context, ffprobeOverride, rawURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy, rtspOverTCP bool) (*StreamMetrics, error) {
	fp := FindFFprobe(ffprobeOverride)
	if fp == "" {
		return nil, errors.New("未找到 ffprobe")
	}
	rawURL = trimRemoteRelayInput(rawURL)
	trimmedInput := strings.TrimSpace(rawURL)
	// FFprobe must never receive an input outside the same allowlist StartSession
	// enforces: an unvalidated scheme (tcp://, tls://, httpproxy://, ...) would
	// bypass the HTTP SSRF guard, and "-", an empty input, or an FFmpeg
	// protocol-demultiplexer (pipe:, fd:, concat:) names something other than a
	// media resource. Local files stay probeable because callers use this API
	// for local playback, but the path still goes through the shared
	// media-input decoder.
	if trimmedInput == "" || trimmedInput == "-" || isProbePseudoProtocol(trimmedInput) {
		return nil, errors.New("不支持的探测地址")
	}
	isHTTP := isHTTPRelayInput(rawURL)
	isLocal := isLocalRelayInput(rawURL)
	if !isLocal && (!m3u.IsSupportedStreamURL(rawURL) || source.NormalizeMediaHost(relayURLHostname(rawURL)) == "") {
		return nil, errors.New("不支持的流媒体协议或地址格式")
	}
	if isLocal {
		if _, err := ResolveMediaInput(rawURL); err != nil {
			return nil, err
		}
	}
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
	useProxyUpstream := isHTTP && (requiresGuardedHTTPInput(rawURL) || hasCredentialHeaders(headers))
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
	// FFprobe has no -nostdin option; it is never handed stdin because "-" is
	// rejected by ProbeStreamInfoWithProxyOpts and os/exec defaults Stdin to the
	// null device.
	args := []string{"-v", "quiet", "-print_format", "json", "-show_streams", "-show_format"}
	probeURL, err := ResolveMediaInput(opts.URL)
	if err != nil {
		return nil, err
	}
	probeURL = canonicalizeFFmpegInputScheme(probeURL)
	if useProxyUpstream {
		// Proxy HTTP media without transmuxing to keep credentials origin-scoped and
		// handle HLS manifests that reject FFprobe's initial Range request.
		tmpRelay := NewRelayServer(false)
		defer tmpRelay.Close()
		baseAddr, startEpoch, _, err := tmpRelay.ensureStarted()
		if err != nil {
			return nil, err
		}
		upSess, err := tmpRelay.startHTTPProxySession(ctx, baseAddr, startEpoch, opts, "", nil)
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
		args = appendHTTPInputHeaders(args, opts, "", false)
	}
	args = append(args, "-protocol_whitelist", ffmpegProtocolWhitelistFor(probeURL, false), "-i", probeURL)

	cmd := newFFmpegCommand(ctx, fp, args...)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), opts.URL, opts.ProxyURL, isHTTP, opts.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return nil, fmt.Errorf("代理配置无效：%w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env
	return runBoundedFFprobe(cmd)
}

func parseStreamMetrics(out []byte) *StreamMetrics {
	parsed := ojson.ParseBytes(out)
	m := &StreamMetrics{}
	if br, err := strconv.ParseInt(parsed.Get("format.bit_rate").String(), 10, 64); err == nil && br > 0 {
		m.VideoBitrate = br
	}
	addStream := func(_, st ojson.Result) bool {
		ct := strings.ToLower(st.Get("codec_type").String())
		idx := int(st.Get("index").Int())
		codec := st.Get("codec_name").String()
		lang := st.Get("tags.language").String()
		title := st.Get("tags.title").String()
		switch ct {
		case "video":
			if m.Width == 0 && !st.Get("disposition.attached_pic").Bool() {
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
				m.ColorTransfer = st.Get("color_transfer").String()
				m.ColorPrimaries = st.Get("color_primaries").String()
				m.ImageBitDepth = ffprobeImageBitDepth(st.Get("pix_fmt").String(), st.Get("bits_per_raw_sample").String())
				m.DynamicRange = string(ClassifyDynamicRange(
					m.ColorTransfer,
					m.ColorPrimaries,
					st.Get("profile").String(),
					m.ImageBitDepth,
					false,
				))
			}
		case "audio":
			sampleRate, _ := strconv.Atoi(st.Get("sample_rate").String())
			m.AudioTracks = append(m.AudioTracks, TrackItem{
				Index: idx, Language: lang, Title: title, Codec: codec,
				Channels: int(st.Get("channels").Int()), ChannelLayout: st.Get("channel_layout").String(), SampleRate: sampleRate,
			})
		case "subtitle":
			// FLV live streams (Huya/Douyu) expose an untitled script-data track as
			// codec_type="subtitle", codec_name="text"; ignore it so auto-subtitle
			// does not open a permanent second live connection trying to decode it.
			if strings.EqualFold(codec, "text") && strings.TrimSpace(lang) == "" && strings.TrimSpace(title) == "" {
				return true
			}
			m.SubtitleTracks = append(m.SubtitleTracks, TrackItem{
				Index: idx, Language: lang, Title: title, Codec: codec,
			})
		}
		return true
	}
	streams := parsed.Get("streams")
	if streams.IsArray() {
		streams.ForEach(addStream)
	} else if streams.Exists() {
		// Keep accepting a lone stream object from lenient probe output.
		addStream(ojson.Result{}, streams)
	}
	m.SetAudioTracks(m.AudioTracks, 0)
	return m
}

// ffprobeImageBitDepth resolves the decoded luma bit depth from FFprobe's
// stream facts. bits_per_raw_sample is authoritative when present; otherwise
// the pixel format name carries the depth (yuv420p10le, p010le, nv12, ...).
func ffprobeImageBitDepth(pixFmt, bitsPerRawSample string) int {
	if depth, err := strconv.Atoi(strings.TrimSpace(bitsPerRawSample)); err == nil && depth > 0 && depth <= 16 {
		return depth
	}
	return pixelFormatBitDepth(pixFmt)
}

// pixelFormatBitDepth extracts the sample depth encoded in an FFmpeg pixel
// format name. Plain 8-bit formats such as "nv12" and "yuv420p" must not be
// misread as 12- or 10-bit, so only the explicit depth spellings match.
func pixelFormatBitDepth(pixFmt string) int {
	lower := strings.ToLower(strings.TrimSpace(pixFmt))
	if lower == "" {
		return 0
	}
	switch {
	case strings.Contains(lower, "p016"), strings.Contains(lower, "p216"), strings.Contains(lower, "p416"),
		strings.Contains(lower, "p16"), strings.Contains(lower, "gray16"):
		return 16
	case strings.Contains(lower, "p012"), strings.Contains(lower, "p212"), strings.Contains(lower, "p412"),
		strings.Contains(lower, "p12"), strings.Contains(lower, "gray12"):
		return 12
	case strings.Contains(lower, "p010"), strings.Contains(lower, "p210"), strings.Contains(lower, "p410"),
		strings.Contains(lower, "p10"), strings.Contains(lower, "y210"), strings.Contains(lower, "gray10"),
		strings.Contains(lower, "rgb10"):
		return 10
	case strings.Contains(lower, "p9"):
		return 9
	default:
		return 8
	}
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
