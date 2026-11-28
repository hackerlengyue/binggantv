package player

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"kankan/internal/source"
)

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
		ua := strings.TrimSpace(opts.UserAgent)
		if ua == "" {
			ua = source.DefaultUserAgent()
		}
		args = append(args, "-user_agent", ua)
		var hdrBuf strings.Builder
		if ref := strings.TrimSpace(opts.Referer); ref != "" {
			hdrBuf.WriteString("Referer: " + ref + "\r\n")
		}
		for k, v := range opts.Headers {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "" || lk == "user-agent" || (lk == "referer" && opts.Referer != "") || (lk == "range" && opts.disableHTTPSeeking) {
				continue
			}
			hdrBuf.WriteString(strings.TrimSpace(k) + ": " + strings.TrimSpace(v) + "\r\n")
		}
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

	segSec := 2
	if opts.SecondOpen {
		segSec = 1
	}
	videoFilters := opts.usesVideoFilters()
	if videoFilters {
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
	if opts.AudioDelayMs > 0 {
		ms := strconv.Itoa(opts.AudioDelayMs)
		args = append(args, "-af", "adelay="+ms+":all=1", "-c:a", "aac", "-b:a", "128k")
	} else if opts.AudioDelayMs < 0 {
		sec := fmt.Sprintf("%.3f", float64(-opts.AudioDelayMs)/1000.0)
		args = append(args, "-af", "atrim=start="+sec+",asetpts=PTS-STARTPTS", "-c:a", "aac", "-b:a", "128k")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "128k")
	}

	if opts.UseFMP4HLS {
		args = append(args, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", "init.mp4")
	}
	finite := opts.finiteHLS()
	if finite {
		args = append(args,
			"-f", "hls",
			"-hls_time", strconv.Itoa(segSec),
			"-hls_playlist_type", "event",
			"-hls_list_size", "0",
			"-hls_flags", "independent_segments",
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
		listSize := max(3, min(30, (miniBuf+segSec-1)/segSec+4))
		hlsArgs := []string{
			"-f", "hls",
			"-hls_time", strconv.Itoa(segSec),
		}
		if opts.SecondOpen {
			hlsArgs = append(hlsArgs, "-hls_init_time", "1")
		}
		hlsArgs = append(hlsArgs,
			"-hls_list_size", strconv.Itoa(listSize),
			"-hls_flags", "delete_segments+append_list+independent_segments",
			"-hls_segment_filename", segPattern,
			playlistPath,
		)
		args = append(args, hlsArgs...)
	}
	return args
}
