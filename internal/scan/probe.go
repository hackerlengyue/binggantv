package scan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"kankan/internal/netx"
	"kankan/internal/source"
)

// Mode selects the type of stream probe.
type Mode string

const (
	ModeHTTP     Mode = "http"
	ModeEnhanced Mode = "enhanced"
)

const (
	maxHTTPProbeBytes   = 64 * 1024
	maxFFprobeBytes     = 4 * 1024 * 1024
	defaultProbeTimeout = 15 * time.Second
)

var (
	// ErrNoMediaStream indicates ffprobe found no audio or video.
	ErrNoMediaStream = errors.New("no audio or video stream found")

	errUnsupportedContent = errors.New("HTTP response does not look like playable media")
	errFFprobeOutputLimit = errors.New("ffprobe exceeded the metadata output limit")
)

// ProbeMetadata contains the media and transport details available from a probe.
type ProbeMetadata struct {
	Codec       string
	Width       int
	Height      int
	DPI         string
	FPS         float64
	AudioLayout string
	ContentType string
	StatusCode  int
	Latency     time.Duration
}

// FormatDPI labels a video by its vertical resolution.
func FormatDPI(_ int, height int) string {
	switch {
	case height >= 2160:
		return "4K"
	case height >= 1080:
		return "1080P"
	case height >= 720:
		return "720P"
	case height > 0:
		return "SD"
	default:
		return ""
	}
}

func validateStreamURL(rawURL string, mode Mode) (*url.URL, error) {
	streamURL, err := url.Parse(rawURL)
	if err != nil || streamURL.Hostname() == "" {
		return nil, errors.New("invalid scan URL: expected an absolute URL with a host")
	}
	switch strings.ToLower(streamURL.Scheme) {
	case "http", "https":
		return streamURL, nil
	case "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp":
		if mode == ModeEnhanced {
			return streamURL, nil
		}
	}
	if mode == ModeHTTP {
		return nil, fmt.Errorf("HTTP mode requires an http or https URL (got %q)", streamURL.Scheme)
	}
	return nil, fmt.Errorf("enhanced mode does not support URL scheme %q", streamURL.Scheme)
}

func withProbeDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultProbeTimeout)
}

// HTTPProbe checks whether an HTTP response looks like a supported media stream.
// It closes the response after recognizing media or reading at most 64 KiB.
func HTTPProbe(ctx context.Context, client *http.Client, rawURL, userAgent string, headers map[string]string) (meta ProbeMetadata, err error) {
	if _, err := validateStreamURL(rawURL, ModeHTTP); err != nil {
		return meta, err
	}
	ctx, cancel := withProbeDeadline(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return meta, err
	}
	source.ApplyHeaders(req, headers, userAgent)
	addedRange := req.Header.Get("Range") == ""
	if addedRange {
		req.Header.Set("Range", "bytes=0-65535")
	}
	if client == nil {
		client = http.DefaultClient
	}
	client = source.SameOriginClient(client)
	started := time.Now()
	defer func() { meta.Latency = time.Since(started) }()
	for {
		resp, probeErr := netx.DoHTTPProbe(client, req, addedRange)
		if resp != nil {
			meta.StatusCode = resp.StatusCode
			meta.ContentType = resp.Header.Get("Content-Type")
		}
		if probeErr != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return meta, fmt.Errorf("HTTP media probe: %w", probeErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return meta, fmt.Errorf("HTTP media probe returned status %d", resp.StatusCode)
		}
		err = checkHTTPMedia(resp.Body, meta.ContentType)
		_ = resp.Body.Close()
		// The scanner reads beyond the shared probe sample when it needs more bytes.
		if !addedRange || resp.StatusCode != http.StatusPartialContent || !resp.Uncompressed ||
			resp.Request == nil || resp.Request.Header.Get("Range") == "" || !errors.Is(err, io.ErrUnexpectedEOF) {
			return meta, err
		}
		req = req.Clone(ctx)
		req.Header.Del("Range")
		addedRange = false
	}
}

func checkHTTPMedia(body io.Reader, contentType string) error {
	mediaType := netx.HTTPMediaType(contentType)
	if netx.IsHTMLMediaType(mediaType) {
		return errUnsupportedContent
	}
	mediaTypeMatches := strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/") ||
		mediaType == "application/vnd.apple.mpegurl" || mediaType == "application/x-mpegurl"

	const bom = "\xef\xbb\xbf"
	var sample [maxHTTPProbeBytes]byte
	for size := 0; size < len(sample); {
		n, readErr := body.Read(sample[size:])
		size += n
		data := sample[:size]
		prefix := bytes.TrimSpace(data[:min(size, 512)])
		prefix = bytes.TrimSpace(bytes.TrimPrefix(prefix, []byte(bom)))
		if netx.LooksLikeHTML(data[:min(size, netx.HTTPHTMLSampleSize)]) || isJSONText(prefix) {
			return errUnsupportedContent
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("reading HTTP media sample: %w", readErr)
		}
		last := readErr != nil || size == len(sample)
		// Wait for more bytes if the body could start with a split BOM, HTML/XML tag, or JSON.
		uncertainPrefix := len(prefix) == 0 || prefix[0] == '<' || prefix[0] == '{' || prefix[0] == '[' ||
			(len(prefix) < len(bom) && bytes.HasPrefix([]byte(bom), prefix))
		if looksLikeMedia(data, prefix, last) ||
			(mediaTypeMatches && len(prefix) > 0 && (!uncertainPrefix || last)) {
			return nil
		}
		if readErr != nil {
			break
		}
	}
	return errUnsupportedContent
}

func isJSONText(prefix []byte) bool {
	if len(prefix) == 0 {
		return false
	}
	if prefix[0] != '{' && prefix[0] != '[' {
		return false
	}
	// Check that the prefix consists of printable UTF-8 JSON-like text rather than binary container bytes.
	for _, b := range prefix {
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			return false
		}
	}
	return true
}

func looksLikeMedia(data, prefix []byte, last bool) bool {
	if isEXTM3U(prefix) ||
		isFLVHeader(data) ||
		bytes.HasPrefix(data, []byte("\x1a\x45\xdf\xa3")) || // EBML (MKV/WebM)
		(len(data) >= 5 && bytes.HasPrefix(data, []byte("OggS")) && data[4] == 0x00) ||
		(len(data) >= 5 && bytes.HasPrefix(data, []byte("fLaC")) && (data[4]&0x7f) <= 6) ||
		(len(data) >= 6 && bytes.HasPrefix(data, []byte("ID3")) && data[3] >= 2 && data[3] <= 4 && data[4] == 0x00) ||
		bytes.HasPrefix(data, []byte("\x30\x26\xb2\x75")) || // ASF/WMV
		bytes.HasPrefix(data, []byte("\x00\x00\x01\xba")) || // MPEG-PS
		bytes.HasPrefix(data, []byte("\x00\x00\x01\xb3")) || // MPEG video
		isISOBMFFHeader(data) ||
		isRIFFMediaHeader(data) ||
		(len(data) >= 7 && data[0] == 0xff && (data[1]&0xf6) == 0xf0 && ((data[2]&0x3c)>>2) < 13) { // AAC ADTS
		return true
	}
	// Check TS packet spacing and the four-byte timestamp prefix found in M2TS.
	for _, packet := range []struct{ offset, size int }{{0, 188}, {4, 192}, {0, 204}} {
		if len(data) > packet.offset+packet.size && data[packet.offset] == 0x47 && data[packet.offset+packet.size] == 0x47 {
			return true
		}
	}
	// Short single TS packet must have at least a full 4-byte MPEG-TS header with valid
	// adaptation_field_control (01/10/11) and non-text binary content (never plain "G").
	return last && len(data) >= 4 && len(data) <= 204 && data[0] == 0x47 && (data[3]&0x30) != 0 &&
		http.DetectContentType(data) == "application/octet-stream"
}

func isEXTM3U(prefix []byte) bool {
	if !bytes.HasPrefix(prefix, []byte("#EXTM3U")) {
		return false
	}
	if len(prefix) == len("#EXTM3U") {
		return true
	}
	b := prefix[len("#EXTM3U")]
	return b == '\n' || b == '\r' || b == ' ' || b == '\t'
}

func isFLVHeader(data []byte) bool {
	// FLV header: "FLV" + version(0x01) + flags(only audio 0x04 / video 0x01 bits allowed).
	return len(data) >= 5 && bytes.HasPrefix(data, []byte("FLV")) && data[3] == 0x01 && (data[4]&0xfa) == 0
}

func isISOBMFFHeader(data []byte) bool {
	if len(data) < 8 {
		return false
	}
	box := string(data[4:8])
	if box != "ftyp" && box != "moov" && box != "mdat" {
		return false
	}
	return data[0] == 0 && data[1] == 0 && (data[2] != 0 || data[3] >= 8)
}

func isRIFFMediaHeader(data []byte) bool {
	if len(data) < 12 || !bytes.HasPrefix(data, []byte("RIFF")) {
		return false
	}
	kind := string(data[8:12])
	if kind != "WAVE" && kind != "AVI " {
		return false
	}
	return http.DetectContentType(data) != "text/plain; charset=utf-8"
}

// MediaProbe runs ffprobe to identify streams and extract their metadata.
func MediaProbe(ctx context.Context, ffprobePath, rawURL, userAgent string, headers map[string]string, rtspOverTCP bool) (ProbeMetadata, error) {
	streamURL, err := validateStreamURL(rawURL, ModeEnhanced)
	if err != nil {
		return ProbeMetadata{}, err
	}
	ffprobe, err := locateFFprobe(ffprobePath)
	if err != nil {
		return ProbeMetadata{}, err
	}
	return probeMedia(ctx, ffprobe, streamURL, userAgent, headers, rtspOverTCP)
}

func locateFFprobe(path string) (string, error) {
	for _, candidate := range []string{strings.TrimSpace(path), "ffprobe", "/opt/homebrew/bin/ffprobe", "/usr/local/bin/ffprobe"} {
		if candidate != "" {
			if resolved, err := exec.LookPath(candidate); err == nil {
				return resolved, nil
			}
		}
	}
	if path != "" {
		return "", fmt.Errorf("ffprobe is unavailable (configured path %q)", path)
	}
	return "", errors.New("ffprobe is unavailable. Install it or configure its executable path")
}

func probeMedia(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, rtspOverTCP bool) (ProbeMetadata, error) {
	return probeMediaWithProxyOpts(ctx, ffprobe, streamURL, userAgent, headers, "", false, rtspOverTCP)
}

func probeMediaWithProxy(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, proxyURL string, rtspOverTCP bool) (ProbeMetadata, error) {
	return probeMediaWithProxyOpts(ctx, ffprobe, streamURL, userAgent, headers, proxyURL, false, rtspOverTCP)
}

func probeMediaWithProxyOpts(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy, rtspOverTCP bool) (ProbeMetadata, error) {
	ctx, cancel := withProbeDeadline(ctx)
	defer cancel()

	isHTTP := streamURL.Scheme == "http" || streamURL.Scheme == "https"
	if p := strings.TrimSpace(proxyURL); p != "" && !isHTTP {
		// Fail closed: ffprobe cannot enforce HTTP/SOCKS5 proxy settings on RTSP/RTMP/UDP/RTP streams.
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return ProbeMetadata{}, fmt.Errorf("invalid scan proxy: %w", pErr)
		}
		return ProbeMetadata{}, fmt.Errorf("proxy routing is not supported for %s scan streams", streamURL.Scheme)
	}

	var httpArgs []string
	if isHTTP {
		var err error
		httpArgs, err = mediaHTTPArgs(userAgent, headers)
		if err != nil {
			return ProbeMetadata{}, err
		}
	}
	opts := source.SameOriginProxyOptions{
		UserAgent:          userAgent,
		Headers:            headers,
		ProxyURL:           proxyURL,
		DisableSystemProxy: disableSystemProxy,
	}
	useProxyUpstream := isHTTP && source.HasCredentialHeaders(headers)
	meta, err := runMediaProbe(ctx, ffprobe, streamURL, httpArgs, opts, useProxyUpstream, rtspOverTCP)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && ctx.Err() == nil && errors.As(err, &exitErr) {
		// A playlist can reject FFprobe's initial Range request even when its URL
		// has no extension. The proxy retries that request without Range.
		retryMeta, retryErr := runMediaProbe(ctx, ffprobe, streamURL, httpArgs, opts, true, rtspOverTCP)
		retryMeta.Latency += meta.Latency
		return retryMeta, retryErr
	}
	return meta, err
}

func runMediaProbe(ctx context.Context, ffprobe string, streamURL *url.URL, httpArgs []string, opts source.SameOriginProxyOptions, useProxyUpstream, rtspOverTCP bool) (ProbeMetadata, error) {
	args := []string{"-v", "quiet", "-print_format", "json", "-show_streams", "-show_format"}
	scheme := strings.ToLower(streamURL.Scheme)
	isHTTP := scheme == "http" || scheme == "https"
	inputTarget := streamURL.String()
	if useProxyUpstream {
		localURL, stopProxy, err := source.StartSameOriginHTTPProxyWithOptions(ctx, inputTarget, opts)
		if err != nil {
			return ProbeMetadata{}, err
		}
		defer stopProxy()
		inputTarget = localURL
	}
	switch scheme {
	case "http", "https":
		if !useProxyUpstream {
			args = append(args, httpArgs...)
		}
	case "rtsp", "rtsps":
		if rtspOverTCP {
			args = append(args, "-rtsp_transport", "tcp")
		}
	}
	args = append(args, "-i", inputTarget)
	cmd := exec.CommandContext(ctx, ffprobe, args...)
	cmd.WaitDelay = 100 * time.Millisecond
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), streamURL.String(), opts.ProxyURL, isHTTP, opts.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return ProbeMetadata{}, fmt.Errorf("invalid scan proxy: %w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env
	var output ffprobeOutput
	cmd.Stdout = &output
	started := time.Now()
	err := cmd.Run()
	meta := ProbeMetadata{Latency: time.Since(started)}
	if output.truncated {
		return meta, errFFprobeOutputLimit
	}
	if err != nil {
		if ctx.Err() != nil {
			return meta, ctx.Err()
		}
		return meta, fmt.Errorf("running ffprobe: %w", err)
	}
	return parseMediaMetadata(meta, output.data.Bytes())
}

func mediaHTTPArgs(userAgent string, headers map[string]string) ([]string, error) {
	if strings.ContainsAny(userAgent, "\r\n\x00") {
		return nil, errors.New("invalid User-Agent for media probe")
	}
	for name, value := range headers {
		if strings.ContainsAny(name+value, "\r\n\x00") {
			return nil, fmt.Errorf("invalid media probe header %q", name)
		}
	}
	req := &http.Request{Header: make(http.Header)}
	source.ApplyHeaders(req, headers, userAgent)
	if req.Host != "" {
		req.Header.Set("Host", req.Host)
	}
	args := []string{"-user_agent", req.Header.Get("User-Agent")}
	req.Header.Del("User-Agent")
	var lines strings.Builder
	if err := req.Header.Write(&lines); err != nil {
		return nil, fmt.Errorf("encoding media probe headers: %w", err)
	}
	return append(args, "-headers", lines.String()), nil
}

type ffprobeOutput struct {
	data      bytes.Buffer
	truncated bool
}

func (out *ffprobeOutput) Write(p []byte) (int, error) {
	limit := maxFFprobeBytes - out.data.Len()
	if len(p) > limit {
		out.truncated = true
		n, _ := out.data.Write(p[:limit])
		return n, errFFprobeOutputLimit
	}
	return out.data.Write(p)
}

func parseMediaMetadata(meta ProbeMetadata, data []byte) (ProbeMetadata, error) {
	if !ojson.ValidBytes(data) {
		return meta, errors.New("ffprobe returned invalid JSON metadata")
	}
	var video, audio ojson.Result
	for _, stream := range ojson.ParseBytes(data).Get("streams").Array() {
		switch stream.Get("codec_type").String() {
		case "video":
			if !video.Exists() || (video.Get("disposition.attached_pic").Int() != 0 && stream.Get("disposition.attached_pic").Int() == 0) {
				video = stream
			}
		case "audio":
			if !audio.Exists() {
				audio = stream
			}
		}
	}
	if !video.Exists() && !audio.Exists() {
		return meta, ErrNoMediaStream
	}
	if video.Exists() {
		meta.Codec = video.Get("codec_name").String()
		meta.Width = int(video.Get("width").Int())
		meta.Height = int(video.Get("height").Int())
		meta.DPI = FormatDPI(meta.Width, meta.Height)
		meta.FPS = parseFrameRate(video.Get("avg_frame_rate").String())
		if meta.FPS == 0 {
			meta.FPS = parseFrameRate(video.Get("r_frame_rate").String())
		}
	} else {
		meta.Codec = audio.Get("codec_name").String()
	}
	meta.AudioLayout = strings.TrimSpace(audio.Get("channel_layout").String())
	if meta.AudioLayout == "" || meta.AudioLayout == "unknown" {
		meta.AudioLayout = ""
		switch channels := audio.Get("channels").Int(); {
		case channels == 1:
			meta.AudioLayout = "1 channel"
		case channels > 1:
			meta.AudioLayout = strconv.FormatInt(channels, 10) + " channels"
		}
	}
	return meta, nil
}

func parseFrameRate(value string) float64 {
	numerator, denominator, fraction := strings.Cut(value, "/")
	rate, err := strconv.ParseFloat(numerator, 64)
	if err != nil {
		return 0
	}
	if fraction {
		divisor, err := strconv.ParseFloat(denominator, 64)
		if err != nil || divisor <= 0 {
			return 0
		}
		rate /= divisor
	}
	if rate <= 0 || math.IsInf(rate, 0) || math.IsNaN(rate) {
		return 0
	}
	return rate
}
