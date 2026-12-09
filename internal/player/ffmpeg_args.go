package player

import (
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"binggantv/internal/source"
)

// sanitizeHeaderValue validates the original field value before trimming HTTP
// whitespace so a line terminator or NUL always rejects the field.
func sanitizeHeaderValue(raw string) (string, bool) {
	if !httpguts.ValidHeaderFieldValue(raw) {
		return "", false
	}
	return strings.Trim(raw, " \t"), true
}

// sanitizeHeaderName trims and validates an HTTP header field name.
func sanitizeHeaderName(raw string) (string, bool) {
	name := strings.Trim(raw, " \t")
	if !httpguts.ValidHeaderFieldName(name) {
		return "", false
	}
	return name, true
}

// sanitizedUserAgent returns a header-safe User-Agent or "" when the configured
// value is unusable, so callers can fall back to the default agent.
func sanitizedUserAgent(raw string) string {
	ua, ok := sanitizeHeaderValue(raw)
	if !ok {
		return ""
	}
	return ua
}

// ffmpegForbiddenHeaders are hop-by-hop and message-framing headers. They must
// never reach FFmpeg's -headers argument: forwarding Connection,
// Transfer-Encoding, Content-Length or Proxy-Authorization lets playlist
// metadata reconfigure how FFmpeg frames its own HTTP request, and Host would
// let a channel entry redirect the request to another virtual host.
var ffmpegForbiddenHeaders = map[string]struct{}{
	"content-length":      {},
	"transfer-encoding":   {},
	"connection":          {},
	"keep-alive":          {},
	"proxy-connection":    {},
	"proxy-authorization": {},
	"proxy-authenticate":  {},
	"te":                  {},
	"trailer":             {},
	"upgrade":             {},
	"host":                {},
}

// isForbiddenFFmpegHeader reports whether name must be dropped from the
// -headers block. name is expected to be lowercase.
func isForbiddenFFmpegHeader(name string) bool {
	_, forbidden := ffmpegForbiddenHeaders[name]
	return forbidden
}

// ffmpegRemoteProtocols is the -protocol_whitelist for a remote media input. It
// includes the network protocols IPTV playback needs, including the TLS and
// crypto layers used by encrypted HTTPS HLS.
const ffmpegRemoteProtocols = "http,https,tls,tcp,udp,rtp,rtsp,rtsps,rtmp,rtmps,srt,mms,mmsh,mmst,httpproxy,crypto"

// ffmpegOnlyStreamSchemes lists every supported non-HTTP remote stream URL
// scheme that must be carried by the FFmpeg relay pipeline rather than the
// HTTP/HLS proxy. Keep aligned with ffmpegRemoteProtocols.
var ffmpegOnlyStreamSchemes = []string{
	"rtsp://",
	"rtsps://",
	"rtmp://",
	"rtmps://",
	"rtp://",
	"udp://",
	"mms://",
	"mmsh://",
	"mmst://",
	"srt://",
}

// StreamSchemeRequiresFFmpeg reports whether raw uses a non-HTTP stream URL
// scheme that requires the FFmpeg relay pipeline and cannot be carried by an
// HTTP-only proxy.
func StreamSchemeRequiresFFmpeg(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range ffmpegOnlyStreamSchemes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// canonicalizeFFmpegInputScheme lowercases the URL scheme prefix for supported
// remote network protocols while preserving the rest of the URL byte-for-byte.
// FFmpeg looks up protocol names case-sensitively (for example "srt", "mmst",
// "rtsp", "http"), so uppercase schemes like "SRT://..." or "MMST://..." must
// be lowercased before reaching -i.
func canonicalizeFFmpegInputScheme(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || isLocalRelayInput(trimmed) {
		return raw
	}
	for _, prefix := range ffmpegOnlyStreamSchemes {
		if len(trimmed) >= len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix) {
			return prefix + trimmed[len(prefix):]
		}
	}
	for _, prefix := range []string{"http://", "https://"} {
		if len(trimmed) >= len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix) {
			return prefix + trimmed[len(prefix):]
		}
	}
	return raw
}

// ffmpegLocalProtocols is the -protocol_whitelist for an explicitly permitted
// local file: FFmpeg may open that file, and nothing else.
const ffmpegLocalProtocols = "file,pipe"

// ffmpegProtocolWhitelistFor picks the -protocol_whitelist value for an input.
// A local file may only use file access. A remote input is limited to network
// protocols; when the relay itself wraps the URL in FFmpeg's cache: protocol
// (tail-moov MP4), cache is added because the wrapper is ours, and the wrapped
// URL stays subject to the same remote-only list.
func ffmpegProtocolWhitelistFor(input string, cacheInput bool) string {
	if isLocalRelayInput(strings.TrimSpace(input)) {
		return ffmpegLocalProtocols
	}
	if cacheInput {
		return ffmpegRemoteProtocols + ",cache"
	}
	return ffmpegRemoteProtocols
}

// connectionNominatedHeaders collects the lowercased field names every
// Connection header in headers nominates as hop-by-hop for this hop
// (RFC 9110 §7.6.1). Keys and tokens are validated and matched
// case-insensitively, so `connection` and `Connection` both count. A token
// that is not a valid field name — including a value carrying CR/LF/NUL —
// nominates nothing; valid tokens in the same value still count.
func connectionNominatedHeaders(headers map[string]string) map[string]struct{} {
	var nominated map[string]struct{}
	for k, v := range headers {
		name, ok := sanitizeHeaderName(k)
		if !ok || !strings.EqualFold(name, "Connection") {
			continue
		}
		for option := range strings.SplitSeq(v, ",") {
			option = strings.Trim(option, " \t")
			if !httpguts.ValidHeaderFieldName(option) {
				continue
			}
			if nominated == nil {
				nominated = make(map[string]struct{})
			}
			nominated[strings.ToLower(option)] = struct{}{}
		}
	}
	return nominated
}

// explicitUserAgentClear reports whether headers carries a User-Agent field
// whose value is deliberately empty (RFC 9110 "Name:" with no value). Header
// merging uses that spelling as the explicit clear sentinel, so the default
// application agent must not be reintroduced behind it.
func explicitUserAgentClear(headers map[string]string) bool {
	for k, v := range headers {
		name, ok := sanitizeHeaderName(k)
		if !ok || !strings.EqualFold(name, "User-Agent") {
			continue
		}
		if val, ok := sanitizeHeaderValue(v); ok && val == "" {
			return true
		}
	}
	return false
}

// appendHTTPInputHeaders appends the direct-HTTP input header arguments shared
// by the FFmpeg transmuxer and the FFprobe stream-info probe. A Connection
// header that nominates user-agent suppresses the dedicated -user_agent
// argument, exactly like writeFFmpegHeaderBlock suppresses the dedicated
// Referer line: the field was declared hop-by-hop for this hop, so the
// configured agent must not be reintroduced through a separate argument. An
// explicit empty User-Agent header is the same kind of clear: the app's default
// agent must not be injected over it.
func appendHTTPInputHeaders(args []string, opts StreamOptions, referer string, skipRange bool) []string {
	nominated := opts.connectionNominated()
	if _, hopByHop := nominated["user-agent"]; !hopByHop {
		ua := sanitizedUserAgent(opts.UserAgent)
		if ua == "" && !explicitUserAgentClear(opts.Headers) {
			ua = source.DefaultUserAgent()
		}
		if ua != "" {
			args = append(args, "-user_agent", ua)
		}
	}
	var hdrBuf strings.Builder
	writeFFmpegHeaderBlock(&hdrBuf, referer, opts.Headers, skipRange)
	if hdrBuf.Len() > 0 {
		args = append(args, "-headers", hdrBuf.String())
	}
	return args
}

// writeFFmpegHeaderBlock appends sanitized NAME: value lines for FFmpeg's
// -headers argument. Invalid names and values are dropped instead of being
// written, which blocks CRLF/control-byte header injection from playlist
// metadata and user configuration. Hop-by-hop and message-framing headers are
// dropped as well: they describe the hop FFmpeg itself builds, so a channel
// entry must not be able to set them. A Connection header additionally
// nominates further hop-by-hop fields (RFC 9110 §7.6.1); those are dropped too,
// including the dedicated referer argument, which must not smuggle a field the
// playlist explicitly declared hop-by-hop.
//
// Keys are visited in sorted order and case-insensitively deduplicated, so the
// same map always produces the same block: only the first usable spelling of a
// field is written, and a spelling whose value is invalid or empty does not
// shadow a later usable one.
func writeFFmpegHeaderBlock(b *strings.Builder, referer string, headers map[string]string, skipRange bool) {
	nominated := connectionNominatedHeaders(headers)
	hasReferer := false
	if _, hopByHop := nominated["referer"]; !hopByHop {
		if ref, ok := sanitizeHeaderValue(referer); ok && ref != "" {
			b.WriteString("Referer: " + ref + "\r\n")
			hasReferer = true
		}
	}
	seen := make(map[string]struct{}, len(headers))
	if hasReferer {
		seen["referer"] = struct{}{}
	}
	for _, k := range slices.Sorted(maps.Keys(headers)) {
		name, ok := sanitizeHeaderName(k)
		if !ok {
			continue
		}
		lk := strings.ToLower(name)
		if _, hopByHop := nominated[lk]; hopByHop {
			continue
		}
		if _, duplicate := seen[lk]; duplicate {
			continue
		}
		switch {
		case lk == "user-agent",
			lk == "range" && skipRange,
			isForbiddenFFmpegHeader(lk):
			continue
		}
		val, ok := sanitizeHeaderValue(headers[k])
		if !ok || val == "" {
			// An unusable value must not mark the field as seen: a later
			// spelling of the same name with a usable value can still be sent.
			continue
		}
		b.WriteString(name + ": " + val + "\r\n")
		seen[lk] = struct{}{}
	}
}

func applyMulticastFCCParams(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return rawURL
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "udp" && scheme != "rtp" {
		return rawURL
	}
	q := u.Query()
	if !q.Has("fifo_size") {
		// FFmpeg counts 188-byte packets, so 85,000 packets take about 15 MiB.
		q.Set("fifo_size", "85000")
	}
	if !q.Has("overrun_nonfatal") {
		q.Set("overrun_nonfatal", "1")
	}
	if !q.Has("buffer_size") {
		q.Set("buffer_size", "2097152")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func appendLiveHTTPReconnect(args []string, playlist bool) []string {
	args = append(args, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_on_network_error", "1", "-reconnect_on_http_error", "5xx", "-reconnect_delay_max", "2")
	if !playlist {
		args = append(args, "-reconnect_at_eof", "1")
	}
	return args
}

func appendFiniteHTTPReconnect(args []string) []string {
	// Omit -reconnect_streamed and -reconnect_at_eof on finite inputs so HTTP
	// byte-range resume works cleanly and normal EOF terminates the muxer.
	return append(args, "-reconnect", "1", "-reconnect_on_network_error", "1", "-reconnect_on_http_error", "5xx", "-reconnect_delay_max", "2")
}

func ffmpegNetworkIOTimeoutUS(timeout time.Duration) string {
	return strconv.FormatInt(max(15*time.Second, timeout).Microseconds(), 10)
}

func isLikelyPlaylistURL(raw string) bool {
	return isLikelyHLSURL(raw) || strings.EqualFold(relayInputExtension(raw), ".mpd")
}

// BuildFFmpegHLSArgs builds the FFmpeg transmuxing arguments for startFFmpegHLSSession,
// honoring SecondOpen (fast startup probe & shorter initial segments), MiniBufferTimeSec
// (live HLS playlist buffer window), and OptimizeMulticast (UDP/RTP FCC/FIFO tuning).
// The caller can set IsFinite after probing inputs with no recognizable media extension.
func BuildFFmpegHLSArgs(opts StreamOptions, ffmpegInput, segPattern, playlistPath string, useProxyUpstream bool) []string {
	origin := strings.TrimSpace(opts.URL)
	isHTTP := isHTTPRelayInput(origin)
	isRTSP := hasURLPrefix(origin, "rtsp://") || hasURLPrefix(origin, "rtsps://")
	isMulticast := hasURLPrefix(origin, "udp://") || hasURLPrefix(origin, "rtp://")

	effInput, _ := ResolveMediaInput(ffmpegInput)
	effInput = canonicalizeFFmpegInputScheme(effInput)
	opts.cacheHTTPInput = opts.cacheHTTPInput && isHTTP && isHTTPRelayInput(effInput)
	fflags := "+genpts+discardcorrupt"
	if isMulticast && opts.OptimizeMulticast {
		effInput = applyMulticastFCCParams(effInput)
		fflags += "+nobuffer"
	}

	videoFilters := opts.usesVideoFilters()
	finite := opts.finiteHLS()
	// Fusion and video processing can add another input and several filters.
	argCapacity := 56
	if opts.FusionAudioURL != "" || opts.TranscodeVideo || videoFilters {
		argCapacity = 80
	}
	args := make([]string, 0, argCapacity)
	// -nostdin is a global option: FFmpeg must never read the parent's stdin,
	// even for an input that names a pipe or a bare "-".
	args = append(args, "-y", "-nostdin", "-loglevel", "error", "-fflags", fflags)
	if isMulticast && opts.OptimizeMulticast {
		args = append(args, "-flags", "low_delay", "-max_delay", "500000")
	}
	if opts.SecondOpen {
		args = append(args, "-probesize", "1048576", "-analyzeduration", "1500000")
	}
	if opts.HardwareDecode && videoFilters {
		args = append(args, "-hwaccel", "auto")
	}
	ioTimeoutUS := ffmpegNetworkIOTimeoutUS(opts.Timeout)
	if isRTSP {
		if opts.RTSPOverTCP {
			args = append(args, "-rtsp_transport", "tcp")
		}
		args = append(args, "-timeout", ioTimeoutUS)
	}
	if isHTTP && !useProxyUpstream {
		args = append(args, "-rw_timeout", ioTimeoutUS)
	}
	if isHTTP && !finite && !opts.cacheHTTPInput {
		// Auto-reconnect dropped live HTTP connections instead of writing
		// #EXT-X-ENDLIST and freezing playback after a few seconds.
		playlist := opts.probedPlaylist || opts.probedDASH || isLikelyPlaylistURL(origin)
		if !useProxyUpstream {
			playlist = playlist || isLikelyPlaylistURL(effInput)
		}
		args = appendLiveHTTPReconnect(args, playlist)
	} else if isHTTP && finite && !opts.cacheHTTPInput {
		args = appendFiniteHTTPReconnect(args)
	}
	if isHTTP && opts.disableHTTPSeeking {
		// Read from the start when upstream cannot serve usable byte ranges.
		args = append(args, "-seekable", "0")
	}
	if opts.cacheHTTPInput {
		// A tail moov requires seeking back to mdat after consuming the response.
		args = append(args, "-read_ahead_limit", "-1")
		effInput = "cache:" + effInput
	}
	if isHTTP && !useProxyUpstream {
		args = appendHTTPInputHeaders(args, opts, opts.Referer, opts.disableHTTPSeeking)
	}
	// With useProxyUpstream the loopback proxy is the HTTP client: it owns the
	// origin's User-Agent and every origin-scoped header (Authorization, Cookie,
	// X-Api-Key, Referer, ...). Nothing credential-bearing may appear in argv,
	// because FFmpeg would send it to the local proxy and replay it on redirects.
	// The demuxer's protocol allowlist is passed before -i so neither the input
	// nor a playlist it loads can reach a local-file, concat, subfile or data
	// demuxer. cache is permitted only when this relay added the wrapper itself.
	args = append(args, "-protocol_whitelist", ffmpegProtocolWhitelistFor(ffmpegInput, opts.cacheHTTPInput), "-i", effInput)

	padFusionAudio := false
	if audioInput := trimRemoteRelayInput(opts.FusionAudioURL); audioInput != "" {
		if opts.FusionAudioOffsetMs != 0 {
			offset := strconv.FormatFloat(float64(opts.FusionAudioOffsetMs)/1000, 'f', 3, 64)
			args = append(args, "-itsoffset", offset)
		}
		if hasURLPrefix(audioInput, "rtsp://") || hasURLPrefix(audioInput, "rtsps://") {
			if opts.RTSPOverTCP {
				args = append(args, "-rtsp_transport", "tcp")
			}
			args = append(args, "-timeout", ioTimeoutUS)
		}
		audioFinite, audioPlaylist := opts.fusionAudioFinite, opts.fusionAudioPlaylist
		if !opts.fusionAudioProxied {
			audioFinite = isLikelyFiniteMedia(audioInput)
			audioPlaylist = audioPlaylist || isLikelyPlaylistURL(audioInput)
		}
		if isHTTPRelayInput(audioInput) {
			if !opts.fusionAudioProxied {
				args = append(args, "-rw_timeout", ioTimeoutUS)
			}
			if !finite && !audioFinite {
				args = appendLiveHTTPReconnect(args, audioPlaylist)
			} else {
				args = appendFiniteHTTPReconnect(args)
			}
		}
		audioInput, _ = ResolveMediaInput(audioInput)
		audioInput = canonicalizeFFmpegInputScheme(audioInput)
		args = append(args, "-protocol_whitelist", ffmpegProtocolWhitelistFor(audioInput, false),
			"-i", audioInput, "-map", "0:v:0", "-map", "1:a:"+strconv.Itoa(max(0, opts.AudioTrackIndex))+"?")
		padFusionAudio = finite
	} else if opts.ExplicitAudioTrack || opts.AudioTrackIndex > 0 {
		// Split Fusion audio sources may have no video stream.
		args = append(args, "-map", "0:v:0?", "-map", "0:a:"+strconv.Itoa(max(0, opts.AudioTrackIndex))+"?")
	} else if opts.mpegtsProgram.set {
		// Multi-programme MPEG-TS: lock video and audio to the same service and
		// map the exact winning video stream within that programme.
		progSpec := "0:p:" + strconv.FormatInt(opts.mpegtsProgram.id, 10)
		args = append(args,
			"-map", progSpec+":v:"+strconv.Itoa(max(0, opts.mpegtsProgram.videoPos)),
			"-map", progSpec+":a:0?",
		)
	}

	segSec := 2
	if opts.SecondOpen && (videoFilters || opts.TranscodeVideo) {
		// Only shorten segment duration to 1s when transcoding forces 1s keyframes;
		// in stream-copy mode, keyframes control cuts and 2s avoids TARGETDURATION churn.
		segSec = 1
	}
	if videoFilters {
		var filterStorage [3]string
		filters := filterStorage[:0]
		if opts.AutoDeinterlace || opts.FrameInterp {
			mode := "send_frame"
			if opts.DeinterlaceDoubleRate || opts.FrameInterp {
				mode = "send_field"
			}
			filters = append(filters, "yadif=mode="+mode+":deint=interlaced")
		}
		if opts.FrameInterp {
			// yadif with deint=interlaced passes progressive frames through at 1x.
			// Follow with real-time linear temporal interpolation capped at 60fps
			// so 24/25/30p progressive sources double cleanly without exploding
			// 60p inputs to 120fps.
			filters = append(filters, "framerate=fps=60")
		}
		if opts.QualityEnhance {
			// Clean lanczos resampling for any implicit scaling plus the unsharp
			// pass below (APTV Ch. 1.5 quality enhancement).
			args = append(args, "-sws_flags", "lanczos")
			filters = append(filters, "unsharp=5:5:0.8:3:3:0.4")
		}
		args = append(args, "-vf", strings.Join(filters, ","))
	}
	if videoFilters || opts.TranscodeVideo {
		if opts.ForceAVSync {
			// Lock the output timestamps to a constant frame rate so audio and
			// video can never fan apart (APTV Ch. 1.5 & 7.6). -fps_mode is the
			// current spelling of the removed -vsync cfr option.
			args = append(args, "-fps_mode", "cfr")
		}
		args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "yuv420p",
			"-force_key_frames", "expr:gte(t,n_forced*"+strconv.Itoa(segSec)+")")
	} else {
		args = append(args, "-c:v", "copy")
		if opts.UseFMP4HLS && strings.EqualFold(opts.CopyVideoCodec, "hevc") {
			args = append(args, "-tag:v", "hvc1")
		}
	}

	// Skip incompatible subtitle/data streams (e.g. FLV script/text or DVB teletext) in HLS muxing;
	// embedded subtitles are extracted separately via extractEmbeddedSubtitlesAsync.
	args = append(args, "-sn")

	// Audio codec + optional manual/HomePod delay compensation (APTV Ch. 7.4).
	// ForceAVSync appends an async resampler so a jittering upstream audio clock
	// is continuously re-locked to the output timestamps instead of drifting.
	var audioFilterStorage [3]string
	audioFilters := audioFilterStorage[:0]
	if opts.AudioDelayMs > 0 {
		audioFilters = append(audioFilters, "adelay="+strconv.Itoa(opts.AudioDelayMs)+":all=1")
	} else if opts.AudioDelayMs < 0 {
		// Advance audio by shifting every timestamp on its own clock. atrim=start
		// compares against the absolute PTS, which drops no samples on a live
		// stream whose clock starts at a large non-zero value, and a PTS-STARTPTS
		// rebase would then move audio to zero while stream-copy video keeps the
		// original clock. Shifting and trimming negative timestamps preserves the
		// video/audio offset for both 0-based and non-zero live PTS.
		sec := strconv.FormatFloat(float64(-opts.AudioDelayMs)/1000.0, 'f', 3, 64)
		audioFilters = append(audioFilters, "asetpts=PTS-"+sec+"/TB,atrim=start=0")
	}
	if opts.ForceAVSync {
		// first_pts=0 would rebase audio to zero while video timestamps stay on
		// their original (possibly non-zero live) clock, so only enable the
		// async drift compensation.
		audioFilters = append(audioFilters, "aresample=async=1")
	}
	if padFusionAudio {
		// Pad an early companion EOF with silence so the video is always
		// the stream that ends the mux, even when the companion is live.
		audioFilters = append(audioFilters, "apad")
		args = append(args, "-shortest")
	}
	if len(audioFilters) > 0 {
		args = append(args, "-af", strings.Join(audioFilters, ","))
		args = append(args, "-c:a", "aac", "-b:a", "128k")
	} else if opts.CopyAudioAAC {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "128k")
	}

	if opts.UseFMP4HLS {
		args = append(args, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4")
	}
	// Finite archives keep every segment (EVENT playlist, hls_list_size=0) so the
	// player can seek anywhere within them. Live-following playback — including
	// catchup sessions whose window still grows (see IsFiniteCatchup and
	// LookBackSession.IsFinite) — must instead roll a bounded segment list with
	// delete_segments, otherwise the temp HLS directory grows without limit.
	if finite {
		args = append(args,
			"-f", "hls",
			"-hls_time", strconv.Itoa(segSec),
			"-hls_playlist_type", "event",
			"-hls_list_size", "0",
			"-hls_flags", "independent_segments+temp_file",
			"-hls_segment_filename", segPattern,
			playlistPath,
		)
	} else {
		miniBuf := opts.MiniBufferTimeSec
		if miniBuf <= 0 {
			miniBuf = 3
		}
		// Compute playlist window directly from MiniBufferTimeSec and segment duration so
		// increasing Minimum Buffer enlarges the live HLS buffer window.
		listSize := max(5, min(30, (miniBuf+segSec-1)/segSec+4))
		args = append(args,
			"-f", "hls",
			"-hls_time", strconv.Itoa(segSec),
		)
		if opts.SecondOpen {
			// Use 0.6s (not 0.4s) so FFmpeg 9.1 rounds #EXT-X-TARGETDURATION
			// up to 1 instead of emitting RFC-8216-invalid TARGETDURATION:0
			// on 400ms-keyframe streams.
			args = append(args, "-hls_init_time", "0.6")
		}
		args = append(args,
			"-hls_list_size", strconv.Itoa(listSize),
			"-hls_delete_threshold", "4",
			"-hls_flags", "delete_segments+independent_segments+temp_file",
			"-hls_segment_filename", segPattern,
			playlistPath,
		)
	}
	return args
}
