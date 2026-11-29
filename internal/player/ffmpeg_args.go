package player

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpguts"

	"kankan/internal/source"
)

// sanitizeHeaderValue strips the bytes that could terminate or corrupt a header
// line (CR, LF, NUL) and then verifies the remainder is a legal HTTP header field
// value. Callers must drop the value (or fall back to a default) when ok is false:
// values that still contain other control bytes are never forwarded into
// FFmpeg's -headers/-user_agent arguments or a raw RTSP request line.
func sanitizeHeaderValue(raw string) (string, bool) {
	v := strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(raw))
	if !httpguts.ValidHeaderFieldValue(v) {
		return "", false
	}
	return v, true
}

// sanitizeHeaderName trims and validates an HTTP header field name.
func sanitizeHeaderName(raw string) (string, bool) {
	name := strings.TrimSpace(raw)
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

// writeFFmpegHeaderBlock appends sanitized NAME: value lines for FFmpeg's
// -headers argument. Invalid names and values are dropped instead of being
// written, which blocks CRLF/control-byte header injection from playlist
// metadata and user configuration.
func writeFFmpegHeaderBlock(b *strings.Builder, referer string, headers map[string]string, skipRange bool) {
	hasReferer := false
	if ref, ok := sanitizeHeaderValue(referer); ok && ref != "" {
		b.WriteString("Referer: " + ref + "\r\n")
		hasReferer = true
	}
	for k, v := range headers {
		name, ok := sanitizeHeaderName(k)
		if !ok {
			continue
		}
		switch lk := strings.ToLower(name); {
		case lk == "user-agent",
			lk == "referer" && hasReferer,
			lk == "range" && skipRange:
			continue
		}
		if val, ok := sanitizeHeaderValue(v); ok {
			b.WriteString(name + ": " + val + "\r\n")
		}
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
		q.Set("fifo_size", "5000000")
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

// BuildFFmpegHLSArgs builds the FFmpeg transmuxing arguments for startFFmpegHLSSession,
// honoring SecondOpen (fast startup probe & shorter initial segments), MiniBufferTimeSec
// (live HLS playlist buffer window), and OptimizeMulticast (UDP/RTP FCC/FIFO tuning).
// The caller can set IsFinite after probing inputs with no recognizable media extension.
func BuildFFmpegHLSArgs(opts StreamOptions, ffmpegInput, segPattern, playlistPath string, useProxyUpstream bool) []string {
	lowerURL := strings.ToLower(strings.TrimSpace(opts.URL))
	isHTTP := strings.HasPrefix(lowerURL, "http://") || strings.HasPrefix(lowerURL, "https://")
	isRTSP := strings.HasPrefix(lowerURL, "rtsp://") || strings.HasPrefix(lowerURL, "rtsps://")
	isMulticast := strings.HasPrefix(lowerURL, "udp://") || strings.HasPrefix(lowerURL, "rtp://")

	effInput, _ := normalizeFFmpegInput(ffmpegInput)
	fflags := "+genpts+discardcorrupt"
	if isMulticast && opts.OptimizeMulticast {
		effInput = applyMulticastFCCParams(effInput)
		fflags += "+nobuffer"
	}

	args := []string{"-y", "-loglevel", "error", "-fflags", fflags}
	if isMulticast && opts.OptimizeMulticast {
		args = append(args, "-flags", "low_delay", "-max_delay", "500000")
	}
	if opts.SecondOpen {
		args = append(args, "-probesize", "1048576", "-analyzeduration", "1500000")
	}
	if opts.HardwareDecode && opts.usesVideoFilters() {
		args = append(args, "-hwaccel", "auto")
	}
	if isRTSP && opts.RTSPOverTCP {
		args = append(args, "-rtsp_transport", "tcp")
	}
	if isHTTP && !opts.finiteHLS() && !opts.cacheHTTPInput {
		// Auto-reconnect dropped live HTTP connections instead of writing
		// #EXT-X-ENDLIST and freezing playback after a few seconds.
		args = append(args, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_on_network_error", "1", "-reconnect_delay_max", "2")
		if !opts.probedPlaylist && !isLikelyHLSURL(opts.URL) {
			args = append(args, "-reconnect_at_eof", "1")
		}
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
		ua := sanitizedUserAgent(opts.UserAgent)
		if ua == "" {
			ua = source.DefaultUserAgent()
		}
		args = append(args, "-user_agent", ua)
		var hdrBuf strings.Builder
		writeFFmpegHeaderBlock(&hdrBuf, opts.Referer, opts.Headers, opts.disableHTTPSeeking)
		if hdrBuf.Len() > 0 {
			args = append(args, "-headers", hdrBuf.String())
		}
	}
	args = append(args, "-i", effInput)

	if audioInput := trimRemoteRelayInput(opts.FusionAudioURL); audioInput != "" {
		if opts.FusionAudioOffsetMs != 0 {
			offset := strconv.FormatFloat(float64(opts.FusionAudioOffsetMs)/1000, 'f', 3, 64)
			args = append(args, "-itsoffset", offset)
		}
		lowerAudio := strings.ToLower(audioInput)
		if opts.RTSPOverTCP && (strings.HasPrefix(lowerAudio, "rtsp://") || strings.HasPrefix(lowerAudio, "rtsps://")) {
			args = append(args, "-rtsp_transport", "tcp")
		}
		audioInput, _ = normalizeFFmpegInput(audioInput)
		args = append(args, "-i", audioInput, "-map", "0:v:0", "-map", fmt.Sprintf("1:a:%d", max(0, opts.AudioTrackIndex)))
	} else if opts.ExplicitAudioTrack || opts.AudioTrackIndex > 0 {
		// Split Fusion audio sources may have no video stream.
		args = append(args, "-map", "0:v:0?", "-map", fmt.Sprintf("0:a:%d?", max(0, opts.AudioTrackIndex)))
	}

	videoFilters := opts.usesVideoFilters()
	segSec := 2
	if opts.SecondOpen && (videoFilters || opts.TranscodeVideo) {
		// Only shorten segment duration to 1s when transcoding forces 1s keyframes;
		// in stream-copy mode, keyframes control cuts and 2s avoids TARGETDURATION churn.
		segSec = 1
	}
	if videoFilters {
		if opts.QualityEnhance {
			// Clean lanczos resampling for any implicit scaling plus the unsharp
			// pass below (APTV Ch. 1.5 quality enhancement).
			args = append(args, "-sws_flags", "lanczos")
		}
		filters := "yadif=0:-1:0"
		if opts.DeinterlaceDoubleRate || opts.FrameInterp {
			filters = "yadif=1:-1:0"
		}
		if opts.QualityEnhance {
			filters += ",unsharp=5:5:0.8:3:3:0.4"
		}
		args = append(args, "-vf", filters)
	}
	if videoFilters || opts.TranscodeVideo {
		if opts.ForceAVSync {
			// Lock the output timestamps to a constant frame rate so audio and
			// video can never fan apart (APTV Ch. 1.5 & 7.6). -fps_mode is the
			// current spelling of the removed -vsync cfr option.
			args = append(args, "-fps_mode", "cfr")
		}
		args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "yuv420p",
			"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segSec))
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
	// is continuously re-locked to the first video timestamp instead of drifting.
	var audioFilters []string
	if opts.AudioDelayMs > 0 {
		audioFilters = append(audioFilters, "adelay="+strconv.Itoa(opts.AudioDelayMs)+":all=1")
	} else if opts.AudioDelayMs < 0 {
		sec := fmt.Sprintf("%.3f", float64(-opts.AudioDelayMs)/1000.0)
		audioFilters = append(audioFilters, "atrim=start="+sec+",asetpts=PTS-STARTPTS")
	}
	if opts.ForceAVSync {
		audioFilters = append(audioFilters, "aresample=async=1:first_pts=0")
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
	finite := opts.finiteHLS()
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
		hlsArgs := []string{
			"-f", "hls",
			"-hls_time", strconv.Itoa(segSec),
		}
		if opts.SecondOpen {
			hlsArgs = append(hlsArgs, "-hls_init_time", "1")
		}
		hlsArgs = append(hlsArgs,
			"-hls_list_size", strconv.Itoa(listSize),
			"-hls_delete_threshold", "4",
			"-hls_flags", "delete_segments+independent_segments+temp_file",
			"-hls_segment_filename", segPattern,
			playlistPath,
		)
		args = append(args, hlsArgs...)
	}
	return args
}
