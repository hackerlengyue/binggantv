package mpvbackend

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"golang.org/x/net/http/httpguts"

	"binggantv/internal/player"
	"binggantv/internal/winproc"
)

// This file holds every decision the libmpv backend makes that does not need
// to talk to libmpv. Keeping it build-tag free lets the whole option plan,
// the track-list decoder, and the telemetry estimators be unit-tested on any
// platform (including macOS, where the backend is a stub).

const (
	defaultMiniBufferSec = 3.0
	minMiniBufferSec     = 0.5
	maxMiniBufferSec     = 30.0

	maxRenderWidth  = 1920
	maxRenderHeight = 1080

	// minRenderWidth/minRenderHeight floor a downscaled tile target: below these
	// the bitmap reads as mush and the savings are not worth the quality.
	minRenderWidth  = 320
	minRenderHeight = 180

	// loadTimeout bounds how long a stream may stay "loading" before the
	// backend reports a failure if mpv never supplies a matching END_FILE.
	loadTimeout = 20 * time.Second

	// defaultUserAgent is sent when the request does not pin one. It also
	// prevents the previous channel's User-Agent from leaking into a new
	// stream, which mpv would otherwise keep because properties persist
	// across loadfile.
	defaultUserAgent = "mpv"

	qualityEnhanceFilter = "unsharp=5:5:0.6:3:3:0.3"
	// Wrap the FFmpeg zscale+tonemap graph in mpv's lavfi=[...] syntax so
	// FFmpeg's format=gbrpf32le/yuv420p filters run inside libavfilter instead
	// of colliding with mpv's built-in vf_format option syntax.
	swHDRTonemapFilter = "lavfi=[zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,format=yuv420p]"
	loadFailureMessage   = "stream failed to load (timeout or unsupported format)"

	// maxVolumePercent is libmpv's volume ceiling with volume-max=200, which
	// baseOptions installs so the app can offer a 200% software boost.
	maxVolumePercent = 200.0
)

type option struct {
	Name  string
	Value string
}

// validWindowsLibMPVPath checks the raw path before filepath.Clean or Join
// can hide parent-directory segments. Drive-rooted syntax excludes UNC and
// device paths regardless of the host OS.
func validWindowsLibMPVPath(path string) bool {
	return winproc.IsAbsoluteWindowsDrivePath(path) &&
		!slices.Contains(strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }), "..")
}

// baseOptions are applied once, before mpv_initialize. config=no keeps a
// user's ~/.config/mpv/mpv.conf from overriding the embedded player.
func baseOptions() []option {
	return []option{
		{Name: "config", Value: "no"},
		{Name: "load-scripts", Value: "no"},
		{Name: "osc", Value: "no"},
		{Name: "input-default-bindings", Value: "no"},
		{Name: "input-vo-keyboard", Value: "no"},
		{Name: "vo", Value: "libmpv"},
		{Name: "hwdec", Value: hardwareDecodeValue(true)},
		{Name: "keep-open", Value: "yes"},
		{Name: "idle", Value: "yes"},
		{Name: "ytdl", Value: "no"},
		{Name: "terminal", Value: "no"},
		{Name: "msg-level", Value: "all=error"},
		{Name: "demuxer-max-bytes", Value: "64MiB"},
		{Name: "demuxer-max-back-bytes", Value: "16MiB"},
		{Name: "network-timeout", Value: "10"},
		// Allow the UI's 200% volume boost. Clamping still happens in
		// volumePercent so a persisted value can never exceed the ceiling.
		{Name: "volume-max", Value: "200"},
		{Name: "tls-verify", Value: "yes"},
		{Name: "http-proxy", Value: ""},
		{Name: "sub-auto", Value: "no"},
		// Start with mpv's own caption renderer off: the Go overlay draws
		// sidecar and AI-translated captions, and burning a second copy into
		// the software-rendered bitmap would stack two differently styled
		// tracks. Embedded tracks are only re-enabled by
		// SelectSubtitleTrack (see subtitleTrackOptions), which is exactly the
		// path the owner of the picture — the Go overlay or mpv itself —
		// chooses.
		{Name: "sub-visibility", Value: "no"},
	}
}

// mediaOptions is the complete, ordered property plan for one Open. Applying
// the same list every time keeps stale state from a previous channel from
// bleeding into the next one (UA, referrer, headers, filters, aspect, ...).
func mediaOptions(req player.BackendOpenRequest) []option {
	buf := planBuffer(req.MiniBufferSec, req.SecondOpen)
	asp := planAspect(req.AspectMode)
	// Dense split grids cap the demuxer cache and decoder threads, and force the
	// enhancement filters off. Every open writes these back, so a warm surface
	// that previously ran low-memory is restored to the full budget.
	demuxerMax, demuxerBack, decoderThreads := "64MiB", "16MiB", "0"
	if req.LowMemoryProfile {
		demuxerMax, demuxerBack, decoderThreads = "16MiB", "4MiB", "2"
	}
	transform := player.NormalizeVideoTransform(req.VideoTransform)
	abA, abB := req.ABLoopA, req.ABLoopB
	if !validABLoop(abA, abB) {
		// A zero request means "no A-B loop"; mpv needs both endpoints reset.
		abA, abB = -1, -1
	}
	// Reset fast-start live overrides on non-SecondOpen / VOD opens.
	// mpv enforces M_RANGE(32, INT_MAX) on demuxer-lavf-probesize (so "0" is
	// rejected by libmpv); 5000000 restores FFmpeg's standard 5 MB default.
	// demuxer-lavf-analyzeduration accepts 0 (FFmpeg's 5s default) and
	// cache-pause-wait defaults to 1s (clamped safely below the demuxer cache
	// budget so libmpv never stalls waiting for more data than the cache holds).
	fastStartLive := req.SecondOpen && req.LiveStream
	cachePauseWait := cachePauseWaitValue(buf, fastStartLive)
	lavfProbesize, lavfAnalyzeDuration := "5000000", "0"
	if fastStartLive {
		// Fast-start live opens: trim mpv's initial pause hold from 1.0s to 0.2s
		// and bound lavf probing to 1 MiB / 0.8s instead of 5 MiB / 5.0s.
		// Non-fast-start or VOD opens reset explicitly so warm backends never
		// leak live limits across loadfile.
		lavfProbesize = "1048576"
		lavfAnalyzeDuration = "0.8"
	}
	opts := []option{
		{Name: "hwdec", Value: hardwareDecodeValue(req.HardwareDecode)},
		{Name: "user-agent", Value: userAgentValue(req.UserAgent)},
		{Name: "referrer", Value: refererValue(req.Referer)},
		{Name: "http-header-fields", Value: headerFields(req.Headers)},
		{Name: "rtsp-transport", Value: rtspTransportValue(req.RTSPOverTCP)},
		{Name: "hls-bitrate", Value: hlsBitrateValue(req.PreferredDPI)},
		{Name: "network-timeout", Value: strconv.Itoa(networkTimeoutSec(req.TimeoutSec))},
		{Name: "demuxer-lavf-o", Value: demuxerLavfOptions(req.URL, req.TimeoutSec)},
		{Name: "cache-secs", Value: secondsValue(buf.CacheSecs)},
		{Name: "demuxer-readahead-secs", Value: secondsValue(buf.ReadaheadSecs)},
		// Fill the initial cache before advancing a live stream. mpv's default
		// (no) starts playback on the very first packet with an empty demuxer
		// cache, so a live HLS/TS feed freezes for several seconds right after
		// its first frame while the next chunk arrives. Finite/VOD/local opens
		// write "no" explicitly: the property survives loadfile, and a reused
		// backend must never carry a live open's "yes" onto a VOD seek.
		{Name: "cache-pause-initial", Value: yesNo(req.LiveStream)},
		{Name: "cache-pause-wait", Value: cachePauseWait},
		{Name: "demuxer-lavf-probesize", Value: lavfProbesize},
		{Name: "demuxer-lavf-analyzeduration", Value: lavfAnalyzeDuration},
		{Name: "demuxer-max-bytes", Value: demuxerMax},
		{Name: "demuxer-max-back-bytes", Value: demuxerBack},
		{Name: "vd-lavc-threads", Value: decoderThreads},
		{Name: "deinterlace", Value: deinterlaceValue(req)},
		{Name: "vf", Value: videoFilterChain(req)},
		// "0" preserves container display-matrix rotation (unlike "no", which
		// discards orientation metadata and leaves portrait videos sideways).
		{Name: "video-rotate", Value: "0"},
		{Name: "video-zoom", Value: videoZoomValue(transform)},
		{Name: "video-aspect-override", Value: asp.Override},
		{Name: "panscan", Value: secondsValue(asp.Panscan)},
		// Both A-B endpoints are always reset on Open: mpv properties survive a
		// loadfile, and a loop left over from the previous channel would trim the
		// next one.
		{Name: "loop-file", Value: loopFileValue(req.LoopFile)},
		{Name: "ab-loop-a", Value: abLoopPropertyValue(abA)},
		{Name: "ab-loop-b", Value: abLoopPropertyValue(abB)},
		{Name: "aid", Value: "auto"},
		{Name: "sid", Value: "auto"},
		// A new channel starts with mpv's own caption renderer hidden, even
		// though mpv may auto-select an embedded track (sid=auto). Both the
		// track choice and the visibility are properties that survive
		// loadfile, so without this reset the previous channel's enabled
		// subtitle would burn into the next channel's picture until Go
		// re-selects a track. SelectSubtitleTrack turns visibility back on
		// when an embedded track is really wanted.
		{Name: "sub-visibility", Value: "no"},
		// Subtitle delay also survives loadfile and belongs to the old route.
		{Name: "sub-delay", Value: "0"},
		{Name: "audio-delay", Value: secondsValue(audioDelaySeconds(req.AudioDelayMs))},
		{Name: "volume", Value: strconv.FormatFloat(volumePercent(req.Volume), 'f', 1, 64)},
		{Name: "mute", Value: yesNo(req.Muted)},
		{Name: "speed", Value: secondsValue(rateValue(req.Rate))},
		{Name: "pause", Value: yesNo(!req.AutoPlay)},
		{Name: "interpolation", Value: yesNo(req.FrameInterp && !req.LowMemoryProfile)},
		{Name: "video-sync", Value: "audio"},
	}
	if req.FrameInterp {
		// Keep the temporal scaler cheap: interpolation with the default
		// high-quality scaler is far too slow for the CPU path on embedded
		// boxes, while oversample still smooths 24/25 fps content.
		opts = append(opts, option{Name: "tscale", Value: "oversample"})
	}
	return opts
}

func hlsBitrateValue(preferredDPI string) string {
	switch strings.ToLower(strings.TrimSpace(preferredDPI)) {
	case "流畅优先", "low":
		return "min"
	case "默认", "main":
		return "no"
	default: // "高清优先" / "high", or mpv's default for older callers.
		return "max"
	}
}

func networkTimeoutSec(timeoutSec int) int {
	if timeoutSec > 0 {
		return timeoutSec
	}
	return 10
}

func isRTSPURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	return (len(trimmed) >= len("rtsp://") && strings.EqualFold(trimmed[:len("rtsp://")], "rtsp://")) ||
		(len(trimmed) >= len("rtsps://") && strings.EqualFold(trimmed[:len("rtsps://")], "rtsps://"))
}

// demuxerLavfOptions supplies FFmpeg's microsecond RTSP timeout on RTSP/RTSPS
// opens and resets demuxer-lavf-o to "" on non-RTSP warm reopens so an RTSP
// timeout never leaks onto HTTP/VOD/local loads.
func demuxerLavfOptions(rawURL string, timeoutSec int) string {
	if !isRTSPURL(rawURL) {
		return ""
	}
	sec := int64(networkTimeoutSec(timeoutSec))
	const maxSec = math.MaxInt64 / 1_000_000
	if sec > maxSec {
		sec = maxSec
	}
	return "timeout=" + strconv.FormatInt(sec*1_000_000, 10)
}

var remoteURLSchemes = [...]string{
	"http://",
	"https://",
	"rtsp://",
	"rtsps://",
	"rtmp://",
	"rtmps://",
	"rtp://",
	"udp://",
	"srt://",
	"mms://",
	"mmsh://",
	"icy://",
}

// canonicalizeRemoteScheme lowercases only the scheme prefix of known remote
// stream URLs so libmpv protocol dispatch and loopback proxy bypass work on
// uppercase schemes (e.g. "HTTP://127.0.0.1:1234/live") without altering
// host/path/query/fragment case or local Windows drive paths ("C:\...").
func canonicalizeRemoteScheme(input string) string {
	trimmed := strings.TrimSpace(input)
	for _, scheme := range remoteURLSchemes {
		if len(trimmed) >= len(scheme) && strings.EqualFold(trimmed[:len(scheme)], scheme) {
			if trimmed == input && trimmed[:len(scheme)] == scheme {
				return input
			}
			return scheme + trimmed[len(scheme):]
		}
	}
	return input
}

// loadTimeoutDuration converts a request timeout in seconds to a time.Duration
// without overflowing int64 when a caller passes an extreme value.
func loadTimeoutDuration(timeoutSec int) time.Duration {
	if timeoutSec <= 0 {
		return loadTimeout
	}
	const maxTimeoutSec = math.MaxInt64 / int64(time.Second)
	if int64(timeoutSec) >= maxTimeoutSec {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(timeoutSec) * time.Second
}

// finiteFloat rejects the readings strconv.ParseFloat happily accepts but mpv
// numbers cannot mean: NaN and the infinities. A NaN position latched into a
// stall tracker poisons every later comparison (all of them are false), which
// turns the >12 s live-stall watchdog into an endless reconnect loop, and NaN
// frame dimensions or bitrates would show up in the HUD.
func finiteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func hardwareDecodeValue(enabled bool) string {
	if enabled {
		// The software renderer needs system-memory frames. This includes
		// D3D11VA copy-back on Windows and falls back to software if unavailable.
		return "auto-copy"
	}
	return "no"
}

// userAgentValue returns the User-Agent property value. A value carrying CR,
// LF or NUL would let a provider-scripted UA inject extra HTTP header lines
// into libmpv's request builder, so it falls back to the neutral default
// instead of being forwarded.
func userAgentValue(ua string) string {
	if httpguts.ValidHeaderFieldValue(ua) {
		if ua = strings.TrimSpace(ua); ua != "" {
			return ua
		}
	}
	return defaultUserAgent
}

// refererValue returns the referrer property value, or "" — mpv's "no
// referrer" — when the value is blank or cannot be a valid header field value.
func refererValue(ref string) string {
	if httpguts.ValidHeaderFieldValue(ref) {
		return strings.TrimSpace(ref)
	}
	return ""
}

func rtspTransportValue(tcp bool) string {
	if tcp {
		return "tcp"
	}
	// Let libavformat pick, as FFmpeg does when -rtsp_transport is absent.
	return "lavf"
}

// secondsValue formats a property value that libmpv reads as a number of
// seconds. NaN and infinities are not valid mpv numbers.
func secondsValue(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		v = 0
	}
	return strconv.FormatFloat(v, 'f', 3, 64)
}

func volumePercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 100
	}
	return math.Min(maxVolumePercent, math.Max(0, v)*100)
}

// videoZoomValue converts a linear zoom factor (1.0 = fit) into mpv's
// video-zoom, which is log2(zoom): 0 means no zoom, 1 doubles the picture.
func videoZoomValue(t player.VideoTransform) string {
	zoom := player.NormalizeVideoTransform(t).Zoom
	return strconv.FormatFloat(math.Log2(zoom), 'f', 4, 64)
}

// loopFileValue is mpv's loop-file property: "inf" loops the current entry,
// "no" disables looping.
func loopFileValue(enabled bool) string {
	if enabled {
		return "inf"
	}
	return "no"
}

// abLoopPropertyValue formats one A-B loop endpoint. Negative values and
// non-finite numbers mean "unset", which mpv spells "no".
func abLoopPropertyValue(sec float64) string {
	if math.IsNaN(sec) || math.IsInf(sec, 0) || sec < 0 {
		return "no"
	}
	return secondsValue(sec)
}

func rateValue(r float64) float64 {
	if math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 {
		return 1
	}
	return math.Min(100, math.Max(0.01, r))
}

func audioDelaySeconds(ms int) float64 {
	return float64(ms) / 1000
}

func seekSeconds(pos float64) (float64, bool) {
	if math.IsNaN(pos) || math.IsInf(pos, 0) {
		return 0, false
	}
	if pos < 0 {
		pos = 0
	}
	return pos, true
}

// trackSelectorValue maps the public track-ID convention (-1 = off, 0 = auto,
// >0 = explicit mpv track id) to the value of mpv's aid/sid property.
func trackSelectorValue(id int) string {
	switch {
	case id < 0:
		return "no"
	case id == 0:
		return "auto"
	default:
		return strconv.Itoa(id)
	}
}

// subtitleTrackOptions is the property plan for one SelectSubtitleTrack call.
// sid alone is not enough: baseOptions and mediaOptions both park mpv on
// sub-visibility=no so the Go overlay can own sidecar and AI-translated
// captions, and mpv keeps sid selected but unpainted while that is off. An
// explicit track therefore has to switch the renderer on with the selection,
// and turning subtitles off (a negative id: the Off menu entry or a sidecar
// file replacing the embedded track) has to switch it off again, or the
// previously selected track would keep burning in.
func subtitleTrackOptions(trackID int) []option {
	return []option{
		{Name: "sid", Value: trackSelectorValue(trackID)},
		{Name: "sub-visibility", Value: yesNo(trackID >= 0)},
	}
}

type bufferPlan struct {
	CacheSecs     float64
	ReadaheadSecs float64
}

// planBuffer translates the app's "minimum buffer" setting into mpv's demuxer
// cache depth. SecondOpen ("起播秒开") halves the readahead so the first frame
// appears sooner at the cost of a shallower safety margin.
func planBuffer(miniBufferSec float64, secondOpen bool) bufferPlan {
	mini := miniBufferSec
	if !finiteFloat(mini) || mini <= 0 {
		mini = defaultMiniBufferSec
	}
	mini = math.Min(maxMiniBufferSec, math.Max(minMiniBufferSec, mini))

	readahead := mini
	if secondOpen {
		readahead = math.Max(minMiniBufferSec, mini/2)
	}
	return bufferPlan{CacheSecs: mini, ReadaheadSecs: readahead}
}

// cachePauseWaitValue picks mpv's cache-pause-wait in seconds, always clamped
// safely below the demuxer cache ceiling (0.8 * min(CacheSecs, ReadaheadSecs))
// so a small miniBufferSec can never deadlock libmpv waiting for more cached
// seconds than the demuxer cache will ever hold.
func cachePauseWaitValue(buf bufferPlan, fastStartLive bool) string {
	target := 1.0
	if fastStartLive {
		target = 0.2
	}
	ceiling := min(buf.CacheSecs, buf.ReadaheadSecs) * 0.8
	wait := min(target, ceiling)
	wait = math.Round(wait*1000) / 1000
	if wait < 0.1 {
		wait = 0.1
	}
	return strconv.FormatFloat(wait, 'f', -1, 64)
}

type aspectPlan struct {
	Override string
	Panscan  float64
}

// planAspect maps the app's aspect labels (0 自适应, 1 16:9, 2 铺满, 3 4:3)
// onto mpv's video-aspect-override + panscan pair. 铺满 (cover) keeps the
// source aspect and crops with panscan, matching the UI's Cover fit. "no" is
// mpv's current spelling for "use the container/bitstream aspect"; the old
// "-1" alias is deprecated and, unlike "no", flattens the bitstream PAR of TS
// streams, which would turn 720x576 anamorphic SD into 4:3.
func planAspect(mode int) aspectPlan {
	switch mode {
	case 1:
		return aspectPlan{Override: "16:9"}
	case 2:
		return aspectPlan{Override: "no", Panscan: 1}
	case 3:
		return aspectPlan{Override: "4:3"}
	default:
		return aspectPlan{Override: "no"}
	}
}

func wantsDoubleRateDeinterlace(req player.BackendOpenRequest) bool {
	return req.AutoDeinterlace && req.DeinterlaceDoubleRate && !req.LowMemoryProfile
}

// deinterlaceValue is mpv's built-in deinterlace switch. When a double-rate
// yadif is requested, the filter chain owns deinterlacing instead, so the
// built-in option must stay off or yadif would run twice.
func deinterlaceValue(req player.BackendOpenRequest) string {
	if !req.AutoDeinterlace || wantsDoubleRateDeinterlace(req) {
		return "no"
	}
	return "yes"
}

// normalizeRotationDeg maps any signed or accumulated rotation angle to one of
// 0, 90, 180, or 270 degrees clockwise.
func normalizeRotationDeg(deg int) int {
	normalized := ((deg % 360) + 360) % 360
	return ((normalized + 45) / 90) % 4 * 90
}

// composeVideoTransform combines the container's display rotation (applied
// first so portrait streams start upright) with the user's manual flips and
// rotation into a single pre-rotation flip pair plus total clockwise angle.
// In D4: R_m * Flip * R_c = R_(c+m) * Flip', where Flip' swaps H and V when c
// is a quarter turn (90 or 270 degrees).
func composeVideoTransform(containerRotate int, t player.VideoTransform) (flipH, flipV bool, totalRotate int) {
	c := normalizeRotationDeg(containerRotate)
	t = player.NormalizeVideoTransform(t)
	flipH, flipV = t.FlipH, t.FlipV
	if quarterTurn(c) {
		flipH, flipV = flipV, flipH
	}
	return flipH, flipV, (c + t.RotateDeg) % 360
}

// rotationSample holds the rotation metadata read from mpv during a stats poll.
type rotationSample struct {
	decRotate          int
	hasDecRotate       bool
	paramsRotate       int
	hasParamsRotate    bool
	unappliedOutRotate int
}

// rotationState tracks container display-matrix rotation ownership and a
// monotonic filter generation so pollStats cannot clobber a concurrent user
// transform or filter control with stale pre-takeover metadata.
type rotationState struct {
	sourceRotate           int  // normalized container display rotation (0/90/180/270)
	filterOwnsSourceRotate bool // true when vf applies sourceRotate with video-rotate=no
	swTonemap              bool // true when probed SW HDR-to-SDR tone-mapping is active in vf
	vfGen                  uint64
}

func (s *rotationState) reset() {
	s.sourceRotate = 0
	s.filterOwnsSourceRotate = false
	s.swTonemap = false
	s.vfGen++
}

func (s *rotationState) effectiveFilterChain(req player.BackendOpenRequest) string {
	containerRotate := 0
	if s.filterOwnsSourceRotate {
		containerRotate = s.sourceRotate
	}
	return buildVideoFilterChain(req, containerRotate, s.swTonemap)
}

// applyManualTransform updates rotation ownership for a user SetVideoTransform
// call and reports whether video-rotate="no" must be written before vf.
func (s *rotationState) applyManualTransform(req player.BackendOpenRequest) (needVideoRotateNo bool, vf string) {
	s.vfGen++
	if s.sourceRotate != 0 && !s.filterOwnsSourceRotate {
		s.filterOwnsSourceRotate = true
		needVideoRotateNo = true
	}
	return needVideoRotateNo, s.effectiveFilterChain(req)
}

// applyFilterControl bumps vfGen for a non-transform vf update (quality
// enhance, video color) and returns the rebuilt filter chain.
func (s *rotationState) applyFilterControl(req player.BackendOpenRequest) string {
	s.vfGen++
	return s.effectiveFilterChain(req)
}

// reconcilePoll merges an unlocked rotationSample into s. startVFGen is the
// value of s.vfGen captured before the unlocked property reads.
func (s *rotationState) reconcilePoll(req player.BackendOpenRequest, startVFGen uint64, sample rotationSample) (applyRotateNo, applyVF, staleSample bool, nextVF string) {
	vfChangedDuringPoll := s.vfGen != startVFGen
	prevSourceRotate := s.sourceRotate
	switch {
	case sample.hasDecRotate:
		// Decoder-level display matrix rotation is unaffected by video-rotate=no.
		s.sourceRotate = normalizeRotationDeg(sample.decRotate)
	case !s.filterOwnsSourceRotate && !vfChangedDuringPoll && sample.hasParamsRotate:
		// video-params/rotate reflects container rotation only while
		// video-rotate stayed "0" across the entire sample.
		s.sourceRotate = normalizeRotationDeg(sample.paramsRotate)
	case !s.filterOwnsSourceRotate && !vfChangedDuringPoll && sample.unappliedOutRotate != 0:
		s.sourceRotate = normalizeRotationDeg(sample.unappliedOutRotate)
	}
	sourceChanged := s.sourceRotate != prevSourceRotate
	t := player.NormalizeVideoTransform(req.VideoTransform)
	hasManualGeom := t.RotateDeg != 0 || t.FlipH || t.FlipV
	hasUnappliedOut := !vfChangedDuringPoll && normalizeRotationDeg(sample.unappliedOutRotate) != 0
	if !s.filterOwnsSourceRotate && (hasUnappliedOut || (s.sourceRotate != 0 && hasManualGeom)) {
		s.filterOwnsSourceRotate = true
		applyRotateNo = true
		applyVF = true
		s.vfGen++
		nextVF = s.effectiveFilterChain(req)
	} else if s.filterOwnsSourceRotate && sourceChanged {
		applyVF = true
		s.vfGen++
		nextVF = s.effectiveFilterChain(req)
	}
	return applyRotateNo, applyVF, vfChangedDuringPoll, nextVF
}

// videoFilterChain applies geometry and color to the pixels before the
// software render API scales them and composites subtitles.
func videoFilterChain(req player.BackendOpenRequest) string {
	return videoFilterChainForRotation(req, 0)
}

// needsSWHDRTonemap reports whether a detected dynamic range should probe
// FFmpeg software HDR-to-SDR tone mapping under MPV_RENDER_API_TYPE_SW.
// LowMemoryProfile skips tone mapping to stay within dense-grid CPU budgets.
func needsSWHDRTonemap(kind string, lowMemory bool) bool {
	if lowMemory {
		return false
	}
	return kind == string(player.DynamicRangeHDR10) || kind == string(player.DynamicRangeHLG)
}

// isHDRTransferGamma reports whether a libmpv video-out-params/gamma value is
// an HDR transfer function (PQ or HLG). When swHDRTonemapFilter succeeds,
// zscale converts output frames to BT.709 SDR so gamma leaves this set.
func isHDRTransferGamma(gamma string) bool {
	switch strings.ToLower(strings.TrimSpace(gamma)) {
	case "pq", "hlg":
		return true
	default:
		return false
	}
}

const (
	swTonemapMinRawHDRPolls     = 2
	swTonemapGracePosAdvanceSec = 0.75
	swTonemapGracePosMinElapsed = 600 * time.Millisecond
	swTonemapGraceWallElapsed   = 1500 * time.Millisecond
)

// swTonemapMonitor continuously tracks raw HDR output persistence while
// software HDR-to-SDR tone mapping is active. Unlike a one-shot verification
// flag, seeing an SDR output frame resets the failure timer without disabling
// monitoring, so a draining SDR frame during an SDR -> HLG transition cannot
// hide a broken filter graph once raw HLG output arrives.
type swTonemapMonitor struct {
	rawHDRSince time.Time
	rawHDRPos   float64
	rawHDRPolls int
}

func (m *swTonemapMonitor) reset() {
	m.rawHDRSince = time.Time{}
	m.rawHDRPos = -1
	m.rawHDRPolls = 0
}

// observe records one video-out-params/gamma sample while swTonemap is active
// and reports whether raw PQ/HLG output has persisted past the filter
// startup/flush grace window, indicating libmpv bypassed or dropped the lavfi
// tone-map graph asynchronously.
func (m *swTonemapMonitor) observe(now time.Time, playing bool, outGamma string, posSec float64, hasPos bool) bool {
	if !playing {
		m.reset()
		return false
	}
	trimmed := strings.TrimSpace(outGamma)
	if trimmed == "" {
		return false
	}
	if !isHDRTransferGamma(trimmed) {
		// Output is SDR (either tone mapping is working or a previous SDR frame
		// is still draining during an SDR -> HLG switch). Reset persistence but
		// keep monitoring continuously.
		m.reset()
		return false
	}
	m.rawHDRPolls++
	if m.rawHDRSince.IsZero() {
		m.rawHDRSince = now
		if hasPos && posSec >= 0 {
			m.rawHDRPos = posSec
		} else {
			m.rawHDRPos = -1
		}
	}
	elapsed := now.Sub(m.rawHDRSince)
	posAdvanced := 0.0
	if hasPos && posSec >= 0 && m.rawHDRPos >= 0 && posSec >= m.rawHDRPos {
		posAdvanced = posSec - m.rawHDRPos
	}
	return m.rawHDRPolls >= swTonemapMinRawHDRPolls &&
		((posAdvanced >= swTonemapGracePosAdvanceSec && elapsed >= swTonemapGracePosMinElapsed) ||
			elapsed >= swTonemapGraceWallElapsed)
}

// videoFilterChainForRotation builds the vf chain when containerRotate is
// composed directly into the software filter chain alongside manual controls.
func videoFilterChainForRotation(req player.BackendOpenRequest, containerRotate int) string {
	return buildVideoFilterChain(req, containerRotate, false)
}

func buildVideoFilterChain(req player.BackendOpenRequest, containerRotate int, swTonemap bool) string {
	var filters []string
	if wantsDoubleRateDeinterlace(req) {
		filters = append(filters, "yadif=mode=send_field:deint=interlaced")
	}
	if swTonemap && !req.LowMemoryProfile {
		filters = append(filters, swHDRTonemapFilter)
	}
	if req.QualityEnhance && !req.LowMemoryProfile {
		filters = append(filters, qualityEnhanceFilter)
	}
	flipH, flipV, totalRotate := composeVideoTransform(containerRotate, req.VideoTransform)
	if flipH {
		filters = append(filters, "hflip")
	}
	if flipV {
		filters = append(filters, "vflip")
	}
	switch totalRotate {
	case 90:
		filters = append(filters, "transpose=dir=clock")
	case 180:
		filters = append(filters, "hflip", "vflip")
	case 270:
		filters = append(filters, "transpose=dir=cclock")
	}
	if color := player.ClampVideoColor(req.VideoColor); !color.IsNeutral() {
		filters = append(filters, fmt.Sprintf("eq=brightness=%.3f:contrast=%.3f:saturation=%.3f",
			float64(color.Brightness)/200, 1+float64(color.Contrast)/100, 1+float64(color.Saturation)/100))
	}
	return strings.Join(filters, ",")
}

// headerFields renders mpv's StringList property for http-header-fields.
// Fields are sorted by case-insensitive name. When callers supply multiple
// spellings of a name, the lexicographically first valid spelling wins.
func headerFields(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	type field struct {
		name  string
		lower string
		value string
	}
	fields := make([]field, 0, len(headers))
	var connectionOptions map[string]struct{}
	for name, value := range headers {
		if !strings.EqualFold(name, "Connection") || !httpguts.ValidHeaderFieldValue(value) {
			continue
		}
		for token := range strings.SplitSeq(value, ",") {
			token = strings.Trim(token, " \t")
			if validHeaderName(token) {
				if connectionOptions == nil {
					connectionOptions = make(map[string]struct{})
				}
				connectionOptions[strings.ToLower(token)] = struct{}{}
			}
		}
	}
	for name, value := range headers {
		if !validHeaderName(name) || !httpguts.ValidHeaderFieldValue(value) {
			continue
		}
		lower := strings.ToLower(name)
		if _, nominated := connectionOptions[lower]; nominated || httpStackOwnedHeader(lower) {
			continue
		}
		switch lower {
		case "user-agent", "referer", "referrer":
			// Carried by the dedicated user-agent / referrer properties.
			continue
		}
		if value = strings.TrimSpace(value); value != "" {
			fields = append(fields, field{name: name, lower: lower, value: value})
		}
	}
	if len(fields) == 0 {
		return ""
	}
	slices.SortFunc(fields, func(a, b field) int {
		if order := strings.Compare(a.lower, b.lower); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	fields = slices.CompactFunc(fields, func(a, b field) bool { return a.lower == b.lower })
	size := len(fields) - 1
	for _, f := range fields {
		size += len(f.name) + len(": ") + len(f.value) + strings.Count(f.value, "\\") + strings.Count(f.value, ",")
	}
	var out strings.Builder
	out.Grow(size)
	for i, f := range fields {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(f.name)
		out.WriteString(": ")
		listValueEscaper.WriteString(&out, f.value)
	}
	return out.String()
}

// httpStackOwnedHeader reports headers that the HTTP stack sets itself and that
// a caller must never supply in mpv's http-header-fields. This covers request
// routing, framing, hop-by-hop behavior, and proxy authentication. The name
// must already be lowercase.
func httpStackOwnedHeader(lower string) bool {
	switch lower {
	case "host", "content-length", "transfer-encoding", "connection",
		"keep-alive", "proxy-connection", "proxy-authorization", "proxy-authenticate",
		"te", "trailer", "upgrade", "expect":
		return true
	default:
		return false
	}
}

func validHeaderName(name string) bool {
	return httpguts.ValidHeaderFieldName(name)
}

var listValueEscaper = strings.NewReplacer(`\`, `\\`, ",", `\,`)

// totalBitrateBps reports the stream's approximate total bitrate, which is
// what the HUD shows. Negative or non-finite readings are treated as missing.
func totalBitrateBps(video, audio float64) int64 {
	var sum float64
	if finiteFloat(video) && video > 0 {
		sum += video
	}
	if finiteFloat(audio) && audio > 0 {
		sum += audio
	}
	if sum <= 0 {
		return 0
	}
	if !finiteFloat(sum) || sum > 9e18 {
		return math.MaxInt64
	}
	return int64(sum)
}

// byteEstimator integrates the main network demuxer's measured input rate.
// libmpv exposes a one-second I/O rate, so this is an estimate. Playback
// position, file size and cached packet counts can all jump on a seek.
type byteEstimator struct {
	total float64
}

func (e *byteEstimator) reset() {
	e.total = 0
}

func (e *byteEstimator) observe(cacheBps, dtSec float64) int64 {
	if cacheBps > 0 && !math.IsInf(cacheBps, 0) && dtSec > 0 && !math.IsInf(dtSec, 0) {
		// A single rate sample cannot account for a longer gap between polls,
		// such as system sleep. Keep fractional bytes between observations.
		e.total += cacheBps * min(dtSec, 1)
	}
	if e.total >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(e.total)
}

// playbackFlags is the raw mpv state polled by the backend, reduced to the
// minimum needed to derive a player state.
type playbackFlags struct {
	EOF                bool
	IdleActive         bool
	Stopped            bool
	PausedForCache     bool
	CoreIdle           bool
	Pause              bool
	Width              int
	EverStarted        bool
	SawBusy            bool // mpv reached the new entry, even if playback never started
	AwaitingSibling    bool // an entry failed and another owned entry can still load
	HasPlaylistSibling bool // another owned entry remains in the playlist
	LoadElapsed        time.Duration
	LoadTimeout        time.Duration
}

// playbackState maps mpv's flags onto player.BackendSnapshot.State. The
// second return value is a user-facing failure reason when the state is
// "failed" because the stream never started.
func playbackState(f playbackFlags) (string, string) {
	if f.LoadTimeout <= 0 {
		f.LoadTimeout = loadTimeout
	}
	switch {
	case f.AwaitingSibling:
		if f.LoadElapsed < f.LoadTimeout {
			return "loading", ""
		}
		return "failed", loadFailureMessage
	case f.EOF:
		return "ended", ""
	case f.IdleActive && f.Stopped:
		return "idle", ""
	case f.IdleActive:
		if ((!f.SawBusy && !f.EverStarted) || f.HasPlaylistSibling) && f.LoadElapsed < f.LoadTimeout {
			return "loading", ""
		}
		return "failed", loadFailureMessage
	case !f.EverStarted && f.CoreIdle && f.LoadElapsed >= f.LoadTimeout:
		return "failed", loadFailureMessage
	case f.PausedForCache:
		return "buffering", ""
	case f.Pause && f.EverStarted:
		return "paused", ""
	case f.CoreIdle && f.Width == 0:
		return "loading", ""
	case f.Pause:
		return "paused", ""
	default:
		return "playing", ""
	}
}

// renderTargetSize caps the software render target while preserving aspect
// ratio. The UI scales the bitmap; rendering a 4K frame on the CPU would cost
// far more than the display can show.
func renderTargetSize(w, h, maxW, maxH int) (int, int) {
	if w <= 0 || h <= 0 || maxW <= 0 || maxH <= 0 {
		return 0, 0
	}
	if w <= maxW && h <= maxH {
		return w, h
	}
	scale := math.Min(float64(maxW)/float64(w), float64(maxH)/float64(h))
	nw := int(math.Round(float64(w) * scale))
	nh := int(math.Round(float64(h) * scale))
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	return nw, nh
}

// renderTargetForAspect picks the software-render surface size for an aspect
// mode. Modes 1 (16:9) and 3 (4:3) force a display aspect through
// video-aspect-override; the render target must use the same aspect or mpv
// would letterbox inside the bitmap and the UI would then stretch those bars
// into the picture. Contain and Fill without a display size keep the source
// aspect and let the UI frame the bitmap.
func renderTargetForAspect(videoW, videoH, aspectMode int) (int, int) {
	if videoW <= 0 || videoH <= 0 {
		return 0, 0
	}
	w, h := videoW, videoH
	switch aspectMode {
	case 1:
		h = int(math.Round(float64(w) * 9 / 16))
	case 3:
		h = int(math.Round(float64(w) * 3 / 4))
	}
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	return renderTargetSize(w, h, maxRenderWidth, maxRenderHeight)
}

// renderTargetForDisplay picks the software-render surface size for one tile.
// The tile size is in DIPs, so doubling it keeps the bitmap crisp on HiDPI.
// Fit and forced-aspect modes downscale the source into that budget.
func renderTargetForDisplay(videoW, videoH, aspectMode, displayW, displayH int) (int, int) {
	baseW, baseH := renderTargetForAspect(videoW, videoH, aspectMode)
	if baseW <= 0 || baseH <= 0 || displayW <= 0 || displayH <= 0 {
		return baseW, baseH
	}
	if aspectMode == 2 {
		// Fill keeps the tile's aspect so mpv panscan crops the video before
		// compositing subtitles. Scale both axes together through floor and cap.
		w, h := float64(displayW), float64(displayH)
		scale := max(2, minRenderWidth/w, minRenderHeight/h)
		scale = min(scale, maxRenderWidth/w, maxRenderHeight/h)
		return max(1, int(math.Round(w*scale))), max(1, int(math.Round(h*scale)))
	}
	maxW, maxH := displayW*2, displayH*2
	if baseW <= maxW && baseH <= maxH {
		return baseW, baseH
	}
	scale := math.Min(float64(maxW)/float64(baseW), float64(maxH)/float64(baseH))
	w := max(1, int(math.Round(float64(baseW)*scale)))
	h := max(1, int(math.Round(float64(baseH)*scale)))
	// Floor the downscaled target, never growing past the source dimensions.
	floorScale := 1.0
	if w < minRenderWidth {
		floorScale = math.Max(floorScale, float64(minRenderWidth)/float64(w))
	}
	if h < minRenderHeight {
		floorScale = math.Max(floorScale, float64(minRenderHeight)/float64(h))
	}
	if floorScale > 1 {
		// Never let the floor overshoot the source: capping the factor keeps the
		// bitmap aspect exact instead of clamping one axis independently.
		floorScale = math.Min(floorScale, math.Min(float64(baseW)/float64(w), float64(baseH)/float64(h)))
		w = max(1, int(math.Round(float64(w)*floorScale)))
		h = max(1, int(math.Round(float64(h)*floorScale)))
	}
	return renderTargetSize(w, h, maxRenderWidth, maxRenderHeight)
}

// frameDisplaySize resolves the frame's display dimensions from mpv's video
// parameters. It prefers video-params/dw and dh, which already apply the pixel
// aspect ratio (a 720x576 PAR 64:45 SD stream reports 1024x576) and any
// display crop; video-params/w and h are the coded size, and width/height are
// the last-resort copies older mpv builds keep for the same values. Rotation
// is reported separately from the size, so a quarter turn swaps the axes to
// keep the rendered bitmap upright.
func frameDisplaySize(displayW, displayH, videoW, videoH, fallbackW, fallbackH, rotate int) (int, int) {
	w, h := displayW, displayH
	if w <= 0 || h <= 0 {
		w, h = videoW, videoH
	}
	if w <= 0 || h <= 0 {
		w, h = fallbackW, fallbackH
	}
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	if quarterTurn(rotate) {
		w, h = h, w
	}
	return w, h
}

// resolveFrameDisplaySize pairs mpv's post-filter (video-out-params) or
// pre-filter (video-params/width/height) dimensions with the matching residual
// rotation angle so already-rotated output dimensions are never double-swapped,
// while unapplied container rotation still swaps axes to upright dimensions.
// When video-out-params is temporarily unavailable (such as during vf
// reconfiguration), manualTransform is composed with the pre-filter container
// rotation so the fallback keeps the effective post-filter orientation.
func resolveFrameDisplaySize(
	outDW, outDH, outW, outH, outRotate int,
	paramsDW, paramsDH, paramsW, paramsH, paramsRotate int,
	fallbackW, fallbackH, containerRotate int,
	manualTransform player.VideoTransform,
) (int, int) {
	if (outDW > 0 && outDH > 0) || (outW > 0 && outH > 0) {
		return frameDisplaySize(outDW, outDH, outW, outH, fallbackW, fallbackH, outRotate)
	}
	baseRotate := paramsRotate
	if baseRotate == 0 {
		baseRotate = containerRotate
	}
	_, _, effectiveRotate := composeVideoTransform(baseRotate, manualTransform)
	return frameDisplaySize(paramsDW, paramsDH, paramsW, paramsH, fallbackW, fallbackH, effectiveRotate)
}

// preserveStaleDisplaySize keeps the previously published dimensions (including
// initial 0x0) when a stats poll's rotation sample raced with a concurrent
// filter/transform mutation, so stale orientations are never flashed or rendered
// before the follow-up poll samples fresh dimensions.
func preserveStaleDisplaySize(prevW, prevH, sampledW, sampledH int, stale bool) (int, int) {
	if stale {
		return prevW, prevH
	}
	return sampledW, sampledH
}

// quarterTurn reports whether rotate is an odd multiple of 90 degrees once
// normalized into [0, 360). mpv normalizes most rotation values itself, but a
// signed or accumulated angle can arrive here, so the modulo is floored.
func quarterTurn(rotate int) bool {
	normalized := ((rotate % 360) + 360) % 360
	return normalized%180 == 90
}

// pixelFormatBitDepth extracts the sample depth from mpv's pixelformat name
// (for example "yuv420p10"). Plain 8-bit formats such as "nv12" must not read
// as 12-bit, so only explicit depth spellings match.
func pixelFormatBitDepth(pixelFormat string) int {
	lower := strings.ToLower(strings.TrimSpace(pixelFormat))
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

// dynamicRangeKind maps mpv's color parameters onto the player package's HDR
// classification. gamma is mpv's transfer function ("pq", "hlg", "bt.1886"),
// primaries its color space ("bt.2020", "bt.709"), pixelFormat the decoded
// format whose name carries the bit depth, and codec mpv's video-codec string
// ("hevc (Main 10)", "Dolby Vision, ..."), which carries the profile markers.
func dynamicRangeKind(gamma, primaries, codec, pixelFormat string) player.DynamicRangeKind {
	return player.ClassifyDynamicRange(gamma, primaries, codec, pixelFormatBitDepth(pixelFormat), false)
}

// parseTrackList decodes mpv's track-list property into the backend's track
// descriptors. It is deliberately lenient: malformed JSON or entries without
// a usable id are ignored rather than failing the whole poll.
func parseTrackList(raw string) (audio, subs []player.BackendTrack) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	addTrack := func(_, item ojson.Result) bool {
		kind := item.Get("type").String()
		if kind != "audio" && kind != "sub" {
			return true
		}
		id := int(item.Get("id").Int())
		if id <= 0 {
			return true
		}
		track := player.BackendTrack{
			ID:         id,
			Name:       trackName(item),
			Language:   item.Get("lang").String(),
			Codec:      item.Get("codec").String(),
			Selected:   item.Get("selected").Bool(),
			Channels:   int(item.Get("demux-channel-count").Int()),
			SampleRate: int(item.Get("demux-samplerate").Int()),
		}
		if kind == "sub" {
			subs = append(subs, track)
			return true
		}
		track.ChannelLayout = channelLayoutName(track.Channels, item.Get("demux-channels").String())
		audio = append(audio, track)
		return true
	}
	tracks := ojson.Parse(raw)
	if tracks.IsArray() {
		tracks.ForEach(addTrack)
	} else if tracks.Exists() {
		// Keep accepting a lone track object as well as a track array.
		addTrack(ojson.Result{}, tracks)
	}
	byID := func(a, b player.BackendTrack) int { return cmp.Compare(a.ID, b.ID) }
	slices.SortStableFunc(audio, byID)
	slices.SortStableFunc(subs, byID)
	return audio, subs
}

func trackName(item ojson.Result) string {
	if title := item.Get("title").String(); title != "" {
		return title
	}
	return item.Get("description").String()
}

// channelLayoutName prefers mpv's reported layout and otherwise derives a
// conventional name from the channel count.
func channelLayoutName(channels int, reported string) string {
	if reported = strings.TrimSpace(reported); reported != "" {
		return reported
	}
	switch channels {
	case 0:
		return ""
	case 1:
		return "mono"
	case 2:
		return "stereo"
	case 3:
		return "2.1"
	case 6:
		return "5.1"
	case 8:
		return "7.1"
	default:
		return strconv.Itoa(channels) + "ch"
	}
}

// validABLoop reports whether a pair really arms a loop.
func validABLoop(aSec, bSec float64) bool {
	return aSec >= 0 && bSec > aSec && !math.IsNaN(aSec) && !math.IsNaN(bSec) &&
		!math.IsInf(aSec, 0) && !math.IsInf(bSec, 0)
}
