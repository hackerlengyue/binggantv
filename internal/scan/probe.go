package scan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/netx"
	"binggantv/internal/source"
	"binggantv/internal/winproc"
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

// probeProtocolWhitelist is the -protocol_whitelist handed to FFprobe. Scans
// only ever receive a validated remote URL (validateStreamURL rejects every
// scheme outside the network set), so the demuxer is limited to the network
// protocols IPTV playback needs. file, concat, subfile, data and cache are
// absent, so a scanned host cannot answer with a playlist that makes FFprobe
// open a local file or splice unrelated data into the probe.
const probeProtocolWhitelist = "http,https,tls,tcp,udp,rtp,rtsp,rtsps,rtmp,rtmps,srt,mms,mmsh,mmst,httpproxy,crypto"

// probeForbiddenHeaders are hop-by-hop and message-framing headers that must
// never be forwarded from scan configuration into FFprobe's -headers argument.
var probeForbiddenHeaders = map[string]struct{}{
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
	if strings.ContainsRune(rawURL, '\\') {
		return nil, errors.New("invalid scan URL: backslashes are not allowed")
	}
	streamURL, err := url.Parse(rawURL)
	if err != nil || source.NormalizeMediaHost(streamURL.Hostname()) == "" {
		return nil, errors.New("invalid scan URL: expected an absolute URL with a host")
	}
	switch strings.ToLower(streamURL.Scheme) {
	case "http", "https":
		return streamURL, nil
	case "rtsp", "rtsps", "rtmp", "rtmps", "rtp", "udp", "srt", "mmst":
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

// errProbeRestrictedRedirect refuses a redirect that would take a probe launched at a
// public origin onto loopback, RFC1918, link-local or cloud metadata.
var errProbeRestrictedRedirect = errors.New("探测禁止重定向到受限地址")

// probeClient clones base with the same-origin credential policy. A probe launched at a
// public origin additionally refuses redirects to restricted destinations and dials only
// verified public addresses, so neither a 302 nor a DNS answer can pivot the scan onto an
// internal service. A restricted origin (a user-scanned LAN address) keeps its behaviour,
// and a custom RoundTripper has no dialer to guard.
func probeClient(base *http.Client, initialRestricted bool) *http.Client {
	client := source.SameOriginClient(base)
	if initialRestricted {
		return client
	}
	cp := *client
	origCheck := client.CheckRedirect
	allow := func(u *url.URL) bool {
		return u != nil && source.NormalizeMediaHost(u.Hostname()) != "" && !source.IsRestrictedMediaHost(u.Hostname())
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !allow(req.URL) {
			return errProbeRestrictedRedirect
		}
		if err := origCheck(req, via); err != nil {
			return err
		}
		if !allow(req.URL) {
			return errProbeRestrictedRedirect
		}
		return nil
	}
	return source.WithRestrictedDialGuard(&cp)
}

// HTTPProbe checks whether an HTTP response looks like a supported media stream.
// It closes the response after recognizing media or reading at most 64 KiB.
func HTTPProbe(ctx context.Context, client *http.Client, rawURL, userAgent string, headers map[string]string) (meta ProbeMetadata, err error) {
	streamURL, err := validateStreamURL(rawURL, ModeHTTP)
	if err != nil {
		return meta, &ConfigurationError{Reason: ConfigurationReasonInvalidURL, Detail: err.Error(), Err: err}
	}
	if client == nil {
		client = http.DefaultClient
	}
	base := client
	initialRestricted := source.IsRestrictedMediaHost(streamURL.Hostname())
	client = probeClient(base, initialRestricted)
	// The guarded clone owns its own connection pools. A standalone probe must
	// hand them back when it finishes, or every probe leaves idle sockets (and
	// their read/write-loop goroutines) parked until GC. Run shares one guarded
	// client across all its workers and closes it after the pool drains, so it
	// passes an already-guarded client and skips this.
	if !source.IsRestrictedDialGuarded(base) && source.IsRestrictedDialGuarded(client) {
		defer client.CloseIdleConnections()
	}
	return httpProbeWithClient(ctx, client, rawURL, userAgent, headers)
}

// httpProbeWithClient uses a client with the redirect and dial policies already installed.
func httpProbeWithClient(ctx context.Context, client *http.Client, rawURL, userAgent string, headers map[string]string) (meta ProbeMetadata, err error) {
	ctx, cancel := withProbeDeadline(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		err = source.ScrubURLError(err)
		return meta, &ProbeError{Reason: ProbeReasonRequestFailed, Detail: err.Error(), Err: err}
	}
	source.ApplyHeaders(req, headers, userAgent)
	addedRange := req.Header.Get("Range") == ""
	if addedRange {
		req.Header.Set("Range", "bytes=0-65535")
	}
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
			return meta, newProbeTransportError(probeErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return meta, &ProbeError{
				Reason:     ProbeReasonHTTPStatus,
				StatusCode: resp.StatusCode,
				Detail:     fmt.Sprintf("HTTP media probe returned status %d", resp.StatusCode),
			}
		}
		err = checkHTTPMedia(resp.Body, meta.ContentType)
		_ = resp.Body.Close()
		// The scanner reads beyond the shared probe sample when it needs more bytes.
		if !addedRange || resp.StatusCode != http.StatusPartialContent || !resp.Uncompressed ||
			resp.Request == nil || resp.Request.Header.Get("Range") == "" || !errors.Is(err, io.ErrUnexpectedEOF) {
			return meta, newProbeContentError(err)
		}
		req = req.Clone(ctx)
		req.Header.Del("Range")
		addedRange = false
	}
}

var httpProbeSamplePool = sync.Pool{
	New: func() any { return new([maxHTTPProbeBytes]byte) },
}

func checkHTTPMedia(body io.Reader, contentType string) error {
	mediaType := netx.HTTPMediaType(contentType)
	if netx.IsHTMLMediaType(mediaType) || mediaType == "audio/x-scpls" || mediaType == "application/pls+xml" {
		return errUnsupportedContent
	}
	mediaTypeMatches := strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/")
	switch mediaType {
	case "audio/mpegurl", "audio/x-mpegurl":
		mediaTypeMatches = false
	}

	const bom = "\xef\xbb\xbf"
	sample := httpProbeSamplePool.Get().(*[maxHTTPProbeBytes]byte)
	defer httpProbeSamplePool.Put(sample)
	playlist := false
	var playlistLineStart, playlistScanned int
	for size := 0; size < len(sample); {
		n, readErr := body.Read(sample[size:])
		size += n
		data := sample[:size]
		prefix := bytes.TrimLeftFunc(data[:min(size, 512)], unicode.IsSpace)
		prefix = bytes.TrimLeftFunc(bytes.TrimPrefix(prefix, []byte(bom)), unicode.IsSpace)
		if netx.LooksLikeHTML(data[:min(size, netx.HTTPHTMLSampleSize)]) || isJSONText(prefix) {
			return errUnsupportedContent
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("reading HTTP media sample: %w", readErr)
		}
		last := readErr != nil || size == len(sample)
		if !playlist && netx.HasExtendedM3UHeader(prefix, last) {
			playlist = true
			playlistLineStart = len(data[:min(size, 512)]) - len(prefix)
			playlistScanned = playlistLineStart
		}
		if playlist {
			// Inspect each directive once, including when it spans two reads.
			for playlistScanned < size {
				end := bytes.IndexAny(data[playlistScanned:], "\r\n")
				if end < 0 {
					playlistScanned = size
					break
				}
				end += playlistScanned
				if source.IsHLSDirective(string(data[playlistLineStart:end])) {
					return nil
				}
				playlistLineStart, playlistScanned = end+1, end+1
			}
			if last {
				if source.IsHLSDirective(string(data[playlistLineStart:])) {
					return nil
				}
				return errUnsupportedContent
			}
			continue
		}
		// Wait for more bytes if the body could start with a split BOM, HTML/XML tag, or JSON.
		uncertainPrefix := len(prefix) == 0 || prefix[0] == '<' || prefix[0] == '{' || prefix[0] == '[' ||
			(len(prefix) < len(bom) && bytes.HasPrefix([]byte(bom), prefix)) ||
			bytes.HasPrefix([]byte("#EXTM3U"), prefix)
		if looksLikeMedia(data, last) ||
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

func looksLikeMedia(data []byte, last bool) bool {
	if isFLVHeader(data) ||
		bytes.HasPrefix(data, []byte("\x1a\x45\xdf\xa3")) || // EBML (MKV/WebM)
		(len(data) >= 5 && bytes.HasPrefix(data, []byte("OggS")) && data[4] == 0x00) ||
		(len(data) >= 5 && bytes.HasPrefix(data, []byte("fLaC")) && (data[4]&0x7f) <= 6) ||
		(len(data) >= 6 && bytes.HasPrefix(data, []byte("ID3")) && data[3] >= 2 && data[3] <= 4 && data[4] == 0x00) ||
		bytes.HasPrefix(data, []byte("\x30\x26\xb2\x75")) || // ASF/WMV
		bytes.HasPrefix(data, []byte("\x00\x00\x01\xba")) || // MPEG-PS
		bytes.HasPrefix(data, []byte("\x00\x00\x01\xb3")) || // MPEG video
		isISOBMFFHeader(data) ||
		isRIFFMediaHeader(data) ||
		isMP3FrameHeader(data) ||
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

func isMP3FrameHeader(data []byte) bool {
	return len(data) >= 4 && data[0] == 0xff && data[1]&0xe0 == 0xe0 &&
		data[1]&0x18 != 0x08 && data[1]&0x06 == 0x02 && // Valid version, Layer III.
		data[2]&0xf0 != 0xf0 && data[2]&0x0c != 0x0c && data[3]&0x03 != 0x02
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
		return ProbeMetadata{}, &ConfigurationError{Reason: ConfigurationReasonInvalidURL, Detail: err.Error(), Err: err}
	}
	ffprobe, err := locateFFprobe(ffprobePath)
	if err != nil {
		return ProbeMetadata{}, err
	}
	return probeMedia(ctx, ffprobe, streamURL, userAgent, headers, rtspOverTCP)
}

// lookPathFFprobe resolves an executable name. It is a variable so tests can
// simulate hosts where FFprobe is not installed.
var lookPathFFprobe = exec.LookPath

func locateFFprobe(path string) (string, error) {
	var bundled []string
	if exe, err := os.Executable(); err == nil {
		bundled = bundledFFprobePaths(filepath.Dir(exe), runtime.GOOS)
	}
	if runtime.GOOS == "windows" {
		if resolved := winproc.FindMediaTool("ffprobe", path, bundled...); resolved != "" {
			return resolved, nil
		}
	} else {
		candidates := append([]string{strings.TrimSpace(path)}, bundled...)
		candidates = append(candidates, "ffprobe", "/opt/homebrew/bin/ffprobe", "/usr/local/bin/ffprobe")
		for _, candidate := range candidates {
			if candidate != "" {
				if resolved, err := lookPathFFprobe(candidate); err == nil {
					return resolved, nil
				}
			}
		}
	}
	if path != "" {
		detail := fmt.Sprintf("ffprobe is unavailable (configured path %q)", path)
		return "", &MediaProbeError{Reason: MediaProbeReasonFFprobeUnavailable, Detail: detail}
	}
	detail := "ffprobe is unavailable. Install it or configure its executable path"
	return "", &MediaProbeError{Reason: MediaProbeReasonFFprobeUnavailable, Detail: detail}
}

// Match the packaging layout used by player.FindBundledBinary.
func bundledFFprobePaths(exeDir, goos string) []string {
	name := "ffprobe"
	if goos == "windows" {
		name += ".exe"
	}
	paths := []string{filepath.Join(exeDir, "bin", name), filepath.Join(exeDir, name)}
	if goos == "darwin" {
		resources := filepath.Join(exeDir, "..", "Resources")
		paths = append(paths, filepath.Join(resources, "bin", name), filepath.Join(resources, name))
	}
	return paths
}

func probeMedia(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, rtspOverTCP bool) (ProbeMetadata, error) {
	return probeMediaWithProxyOpts(ctx, ffprobe, streamURL, userAgent, headers, "", false, rtspOverTCP)
}

func probeMediaWithProxy(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, proxyURL string, rtspOverTCP bool) (ProbeMetadata, error) {
	return probeMediaWithProxyOpts(ctx, ffprobe, streamURL, userAgent, headers, proxyURL, false, rtspOverTCP)
}

// scanProbeOptions carries the scan policy that is not part of the standalone probe API.
type scanProbeOptions struct {
	proxyURL           string
	disableSystemProxy bool
	rtspOverTCP        bool
	// fast requests a small demuxer probe window, suitable for one-shot live scans.
	fast bool
}

func probeMediaWithProxyOpts(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy, rtspOverTCP bool) (ProbeMetadata, error) {
	return probeMediaWithScanOptions(ctx, ffprobe, streamURL, userAgent, headers, scanProbeOptions{
		proxyURL:           proxyURL,
		disableSystemProxy: disableSystemProxy,
		rtspOverTCP:        rtspOverTCP,
	})
}

func probeMediaWithScanOptions(ctx context.Context, ffprobe string, streamURL *url.URL, userAgent string, headers map[string]string, probeOpts scanProbeOptions) (ProbeMetadata, error) {
	ctx, cancel := withProbeDeadline(ctx)
	defer cancel()

	isHTTP := streamURL.Scheme == "http" || streamURL.Scheme == "https"
	if p := strings.TrimSpace(probeOpts.proxyURL); p != "" {
		parsedProxy, pErr := source.ParseProxyURL("", p)
		if pErr != nil {
			return ProbeMetadata{}, &ConfigurationError{
				Reason: ConfigurationReasonInvalidProxy,
				Detail: fmt.Sprintf("invalid scan proxy: %v", pErr),
				Err:    pErr,
			}
		}
		// Fail closed: ffprobe cannot enforce HTTP/SOCKS5 proxy settings on
		// RTSP/RTMP/UDP/RTP streams.
		if !isHTTP {
			return ProbeMetadata{}, &ConfigurationError{
				Reason: ConfigurationReasonInvalidProxy,
				Detail: fmt.Sprintf("proxy routing is not supported for %s scan streams", streamURL.Scheme),
			}
		}
		// Normalize so a bare "host:port" reaches the subprocess environment as a
		// complete proxy URL.
		probeOpts.proxyURL = parsedProxy.String()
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
		ProxyURL:           probeOpts.proxyURL,
		DisableSystemProxy: probeOpts.disableSystemProxy,
	}
	useProxyUpstream := isHTTP && (source.HasCredentialHeaders(headers) || !source.IsRestrictedMediaHost(streamURL.Hostname()) || streamURL.User != nil)
	meta, err := runMediaProbe(ctx, ffprobe, streamURL, httpArgs, opts, useProxyUpstream, probeOpts.rtspOverTCP, probeOpts.fast)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && ctx.Err() == nil && errors.As(err, &exitErr) && !errors.Is(err, errDefinitiveProbeHTTP) {
		// A playlist can reject FFprobe's initial Range request even when its URL
		// has no extension. The proxy retries that request without Range.
		retryMeta, retryErr := runMediaProbe(ctx, ffprobe, streamURL, httpArgs, opts, true, probeOpts.rtspOverTCP, probeOpts.fast)
		retryMeta.Latency += meta.Latency
		return retryMeta, classifyMediaProbeError(retryErr)
	}
	return meta, classifyMediaProbeError(err)
}

func runMediaProbe(ctx context.Context, ffprobe string, streamURL *url.URL, httpArgs []string, opts source.SameOriginProxyOptions, useProxyUpstream, rtspOverTCP, fast bool) (ProbeMetadata, error) {
	scheme := strings.ToLower(streamURL.Scheme)
	isHTTP := scheme == "http" || scheme == "https"
	inputTarget := streamURL.String()
	if useProxyUpstream {
		// ApplyHeaders ignores padded User-Agent names. Run passes the resolved
		// value separately, so omit those names before the proxy validates headers.
		opts.Headers = maps.Clone(opts.Headers)
		maps.DeleteFunc(opts.Headers, func(name, _ string) bool {
			trimmed := strings.TrimSpace(name)
			return name != trimmed && strings.EqualFold(trimmed, "User-Agent")
		})
		localURL, stopProxy, err := source.StartSameOriginHTTPProxyWithOptions(ctx, inputTarget, opts)
		if err != nil {
			return ProbeMetadata{}, err
		}
		defer stopProxy()
		inputTarget = localURL
	}
	argsHTTP := httpArgs
	if useProxyUpstream {
		// The loopback same-origin proxy supplies all headers; ffprobe must not send them.
		argsHTTP = nil
	}
	args := mediaProbeArgs(scheme, inputTarget, argsHTTP, rtspOverTCP, fast)
	cmd := exec.CommandContext(ctx, ffprobe, args...)
	configureScanSubprocess(cmd)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), streamURL.String(), opts.ProxyURL, isHTTP, opts.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return ProbeMetadata{}, fmt.Errorf("invalid scan proxy: %w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env
	var output ffprobeOutput
	var diagnostic probeDiagnostic
	cmd.Stderr = &diagnostic
	cmd.Stdout = &output
	started := time.Now()
	err := winproc.RunInProcessGroup(cmd)
	meta := ProbeMetadata{Latency: time.Since(started)}
	if output.truncated {
		return meta, errFFprobeOutputLimit
	}
	if err != nil {
		if ctx.Err() != nil {
			return meta, ctx.Err()
		}
		if code := probeHTTPStatus.FindSubmatch(diagnostic); len(code) > 0 {
			return meta, fmt.Errorf("running ffprobe: %w %s: %w", errDefinitiveProbeHTTP, code[1], err)
		}
		return meta, fmt.Errorf("running ffprobe: %w", err)
	}
	return parseMediaMetadata(meta, output.data.Bytes())
}

// mediaProbeArgs builds the FFprobe command line. Scan runs request a small demuxer
// probe window so a stalled live stream cannot occupy a worker for the whole timeout.
func mediaProbeArgs(scheme, inputTarget string, httpArgs []string, rtspOverTCP, fast bool) []string {
	args := []string{"-v", "warning", "-print_format", "json", "-show_entries", probeEntries}
	if fast {
		args = append(args, "-probesize", "512k", "-analyzeduration", "1000000")
	}
	switch scheme {
	case "http", "https":
		args = append(args, httpArgs...)
	case "rtsp", "rtsps":
		if rtspOverTCP {
			args = append(args, "-rtsp_transport", "tcp")
		}
	}
	return append(args, "-protocol_whitelist", probeProtocolWhitelist, "-i", inputTarget)
}

func mediaHTTPArgs(userAgent string, headers map[string]string) ([]string, error) {
	if strings.ContainsAny(userAgent, "\r\n\x00") {
		return nil, &ConfigurationError{
			Reason: ConfigurationReasonInvalidUserAgent,
			Detail: "invalid User-Agent for media probe",
		}
	}
	for name, value := range headers {
		if strings.ContainsAny(name+value, "\r\n\x00") {
			return nil, &ConfigurationError{
				Reason: ConfigurationReasonInvalidHeader,
				Detail: fmt.Sprintf("invalid media probe header %q", name),
			}
		}
	}
	req := &http.Request{Header: make(http.Header)}
	source.ApplyHeaders(req, headers, userAgent)
	args := []string{"-user_agent", req.Header.Get("User-Agent")}
	req.Header.Del("User-Agent")
	for name := range req.Header {
		if _, forbidden := probeForbiddenHeaders[strings.ToLower(strings.TrimSpace(name))]; forbidden {
			req.Header.Del(name)
		}
	}
	var lines strings.Builder
	if err := req.Header.Write(&lines); err != nil {
		return nil, fmt.Errorf("encoding media probe headers: %w", err)
	}
	return append(args, "-headers", lines.String()), nil
}

const probeEntries = "stream=codec_type,codec_name,width,height,avg_frame_rate,r_frame_rate,channel_layout,channels:stream_disposition=attached_pic"

var errDefinitiveProbeHTTP = errors.New("HTTP status")
var probeHTTPStatus = regexp.MustCompile(`(?:HTTP error |Server returned )(401|403|404|410)\b`)

// Retain only bounded diagnostics for retry classification. Raw stderr can
// include a credentialed URL and must never be included in the reported error.
type probeDiagnostic []byte

func (d *probeDiagnostic) Write(p []byte) (int, error) {
	const limit = 8192
	*d = append(*d, p[:min(len(p), limit-len(*d))]...)
	return len(p), nil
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
		return meta, &MediaProbeError{
			Reason: MediaProbeReasonDecodeFailed,
			Detail: "ffprobe returned invalid JSON metadata",
		}
	}
	var video, audio ojson.Result
	for _, stream := range ojson.ParseBytes(data).Get("streams").Array() {
		switch stream.Get("codec_type").String() {
		case "video":
			if !video.Exists() && stream.Get("disposition.attached_pic").Int() == 0 {
				video = stream
			}
		case "audio":
			if !audio.Exists() {
				audio = stream
			}
		}
	}
	if !video.Exists() && !audio.Exists() {
		return meta, &MediaProbeError{
			Reason: MediaProbeReasonNoMediaStream,
			Detail: ErrNoMediaStream.Error(),
			Err:    ErrNoMediaStream,
		}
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
