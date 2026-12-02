package preview

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"

	"binggantv/internal/netx"
	"binggantv/internal/source"
	"binggantv/internal/store/fileops"
	"binggantv/internal/winproc"
)

// executablePathFn resolves the running executable's path. It is a package
// variable so tests can substitute a fake install layout for bundled tool
// discovery without touching the real binary.
var executablePathFn = os.Executable

// bundledFFmpegPaths returns the ffmpeg locations shipped next to the app
// executable, in priority order: bin/ first, then the executable directory
// itself, then (macOS .app bundles) Contents/Resources/{bin,}.
func bundledFFmpegPaths(exeDir string) []string {
	names := []string{"ffmpeg"}
	if runtime.GOOS == "windows" {
		names = []string{"ffmpeg.exe"}
	}
	var out []string
	for _, n := range names {
		out = append(out, filepath.Join(exeDir, "bin", n))
	}
	for _, n := range names {
		out = append(out, filepath.Join(exeDir, n))
	}
	if runtime.GOOS == "darwin" {
		resDir := filepath.Join(exeDir, "..", "Resources")
		for _, n := range names {
			out = append(out, filepath.Join(resDir, "bin", n))
		}
		for _, n := range names {
			out = append(out, filepath.Join(resDir, n))
		}
	}
	return out
}

// FindFFmpeg locates ffmpeg across explicit override, binaries bundled next to
// the executable, PATH, and common installation folders.
func FindFFmpeg(override string) string {
	var bundled []string
	if exe, err := executablePathFn(); err == nil && strings.TrimSpace(exe) != "" {
		bundled = bundledFFmpegPaths(filepath.Dir(exe))
	}
	if runtime.GOOS == "windows" {
		return winproc.FindMediaTool("ffmpeg", override, bundled...)
	}
	candidates := append([]string{override}, bundled...)
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		candidates = append(candidates, p)
	}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, "/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg")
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

// ThumbnailRequest describes one channel thumbnail grab job (APTV Ch. 7.5 ACThumbnailGenerator).
type ThumbnailRequest struct {
	Key                string
	StreamURL          string
	UserAgent          string
	Referer            string
	Headers            map[string]string
	ProxyURL           string // http://... or socks5://...
	DisableSystemProxy bool
	RTSPOverTCP        bool
	NoPreview          bool
	Force              bool
}

// ThumbnailResult delivers the grabbed frame or failure reason.
type ThumbnailResult struct {
	Key   string
	Image image.Image
	Path  string
	Err   error
}

// LatencyEntry caches a channel's measured connection latency in milliseconds.
type LatencyEntry struct {
	DelayMs   int
	Reachable bool
	ProbedAt  time.Time
}

const (
	maxMemoryThumbs       = 96
	latencyCacheTTL       = 60 * time.Second
	thumbnailFailCooldown = 30 * time.Second
	subprocessWaitDelay   = 3 * time.Second
	staleTempFileAge      = 5 * time.Minute
	// maxPendingThumbJobs bounds the queued thumbnail captures so scrolling
	// through thousands of channels cannot accumulate an unbounded backlog of
	// blocked goroutines; when the queue is full the oldest queued key is
	// dropped so the newest visible channels keep their place.
	maxPendingThumbJobs = 64
	// MaxConcurrency is the maximum number of concurrent preview captures.
	MaxConcurrency = 32
	// maxUnlimitedConcurrency is the active-capture cap used when previews are
	// configured with -1 ("不限", APTV Ch. 7.5). It is high enough to feel
	// uncapped for a visible grid while still bounding concurrent FFmpeg
	// processes on modest machines.
	maxUnlimitedConcurrency = MaxConcurrency
	// maxStderrBytes bounds the FFmpeg stderr retained per thumbnail grab so a
	// chatty or hostile stream cannot grow memory without limit.
	maxStderrBytes = 256 << 10
	// stderrTruncationMarker separates the retained stderr prefix from the
	// retained tail when FFmpeg produced more than maxStderrBytes.
	stderrTruncationMarker = "\n--- stderr truncated ---\n"
	// diskCacheReconcileEvery is the minimum number of commits
	// before reconciling the on-disk cache index against external changes.
	diskCacheReconcileEvery = 32
	// maxWarmupWorkers bounds concurrent disk→memory thumbnail promotions so a
	// large visible grid cannot spawn one goroutine per cached card.
	maxWarmupWorkers = 4
	// maxQueuedWarmups bounds the promotions waiting for a worker; when the
	// queue is full the oldest queued key is dropped so continuous scrolling
	// keeps the newest visible channels.
	maxQueuedWarmups = 256
	// diskIndexScanAttempts bounds how often a directory scan is retaken when a
	// generation bump lands between the scan and its publication.
	diskIndexScanAttempts = 3
)

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isWindowsDrivePrefix(s string) bool {
	return len(s) == 2 && isASCIIAlpha(s[0]) && s[1] == ':'
}

func isWindowsDrivePath(p string) bool {
	if len(p) < 3 || !isASCIIAlpha(p[0]) || p[1] != ':' {
		return false
	}
	if p[2] != '\\' && p[2] != '/' {
		return false
	}
	// Reject hypothetical single-letter URL schemes such as "a://host".
	return !strings.HasPrefix(p[1:], "://")
}

func stripWindowsExtendedPrefix(p string) string {
	if len(p) >= 8 && (strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `//?/`)) &&
		strings.EqualFold(p[4:7], "UNC") && (p[7] == '\\' || p[7] == '/') {
		if p[0] == '/' {
			return "//" + p[8:]
		}
		return `\\` + p[8:]
	}
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `//?/`) {
		rest := p[4:]
		if isWindowsDrivePath(rest) {
			return rest
		}
	}
	return p
}

// previewFFmpegProtocol returns the token FFmpeg would treat as the protocol of
// raw: the prefix before the first colon, excluding Windows drive letters.
// FFmpeg also recognizes comma-decorated subfile options before the colon.
// Keep those in the token so they cannot match the allowlist.
//
// A single-colon prefix that is not a URL ("pipe:0", "concat:a|b") is a
// pseudo-protocol just as much as a "scheme://host" form is, which is the
// distinction strings.Contains(raw, "://") could not make.
func previewFFmpegProtocol(raw string) (string, bool) {
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 {
		return "", false
	}
	_, subfile := cutFoldedPrefix(raw, "subfile,")
	if sep := strings.IndexAny(raw, `/\`); !subfile && sep >= 0 && sep < colon {
		// A path separator precedes the colon: a relative path, an absolute
		// POSIX path, or a UNC path, never a protocol.
		return "", false
	}
	if colon == 1 && isASCIIAlpha(raw[0]) && !strings.HasPrefix(raw[2:], "//") {
		// "C:" followed by a separator or a plain path is a drive letter;
		// "c://host" is a one-letter URL scheme and stays a protocol token.
		return "", false
	}
	return strings.ToLower(raw[:colon]), true
}

// cutFoldedPrefix splits a leading prefix off raw, comparing case-insensitively.
func cutFoldedPrefix(raw, prefix string) (string, bool) {
	if len(raw) < len(prefix) || !strings.EqualFold(raw[:len(prefix)], prefix) {
		return "", false
	}
	return raw[len(prefix):], true
}

// isLocalMediaInput reports whether raw denotes a filesystem path or local file URL.
func isLocalMediaInput(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(raw, 0) {
		return false
	}
	scheme, hasScheme := previewFFmpegProtocol(trimmed)
	if scheme == "file" {
		_, err := previewLocalFileURLPath(raw)
		return err == nil
	}
	return !hasScheme
}

// previewIsNetworkFilePath detects UNC and Windows device namespaces. Windows
// accepts forward and backward slashes as separators in file paths.
func previewIsNetworkFilePath(path string) bool {
	return len(path) >= 2 && (path[0] == '/' || path[0] == '\\') && (path[1] == '/' || path[1] == '\\')
}

// previewMediaSchemes is the strict allowlist of top-level media transport
// schemes a thumbnail grab accepts. It deliberately excludes FFmpeg's wrappers
// and internal sub-protocols. previewRemoteProtocols separately permits the
// layers FFmpeg needs to fetch media over those transports.
var previewMediaSchemes = map[string]struct{}{
	"http": {}, "https": {}, "rtsp": {}, "rtsps": {}, "rtmp": {}, "rtmps": {},
	"rtp": {}, "udp": {}, "mms": {}, "mmsh": {}, "mmst": {}, "srt": {},
}

// errPreviewUnsupportedProtocol reports a top-level input naming an FFmpeg
// protocol the thumbnail grab does not accept.
var errPreviewUnsupportedProtocol = errors.New("媒体输入使用了不支持的 FFmpeg 协议")

// previewFirstControlByte returns the index of the first ASCII control byte in
// s, or -1. FFmpeg's protocol handlers build request lines from the raw URL and
// interpreters (concat, subfile) parse it character by character, so every byte
// below 0x20 and DEL must be refused rather than only CR/LF.
func previewFirstControlByte(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] < ' ' || s[i] == 0x7f {
			return i
		}
	}
	return -1
}

func parseWindowsExtendedFileURL(rest, goos string) (string, bool) {
	s := rest
	if len(s) > len("localhost") && strings.EqualFold(s[:len("localhost")], "localhost") &&
		(s[len("localhost")] == '/' || s[len("localhost")] == '\\') {
		s = s[len("localhost"):]
	}
	var after string
	switch {
	case strings.HasPrefix(s, `/\\?\`):
		after = s[len(`/\\?\`):]
	case strings.HasPrefix(s, `\\?\`):
		after = s[len(`\\?\`):]
	case strings.HasPrefix(s, `/?/`):
		after = s[len(`/?/`):]
	case strings.HasPrefix(s, `?/`):
		after = s[len(`?/`):]
	case len(s) >= 5 && strings.EqualFold(s[:5], `/%3F/`):
		after = s[5:]
	case len(s) >= 4 && strings.EqualFold(s[:4], `%3F/`):
		after = s[4:]
	default:
		return "", false
	}
	if len(after) > 4 && strings.EqualFold(after[:3], "UNC") && (after[3] == '/' || after[3] == '\\') {
		tail := after[4:]
		if decoded, err := url.PathUnescape(tail); err == nil {
			tail = decoded
		}
		if tail == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + strings.ReplaceAll(tail, "/", `\`), true
		}
		return "//" + strings.ReplaceAll(tail, `\`, "/"), true
	}
	if isWindowsDrivePath(after) {
		decoded := after
		if d, err := url.PathUnescape(after); err == nil {
			decoded = d
		}
		if goos == "windows" {
			return strings.ReplaceAll(decoded, "/", `\`), true
		}
		return strings.ReplaceAll(decoded, `\`, "/"), true
	}
	return "", false
}

func fileURLToLocalPathForOS(rawURL, goos string) (string, bool) {
	// Trim only leading whitespace and trailing line breaks so trailing spaces in filenames survive.
	trimmed := strings.TrimRight(strings.TrimLeft(rawURL, " \t\r\n"), "\r\n")
	if len(trimmed) < len("file://") || !strings.EqualFold(trimmed[:len("file://")], "file://") {
		return "", false
	}
	rest := trimmed[len("file://"):]

	if extPath, ok := parseWindowsExtendedFileURL(rest, goos); ok {
		return extPath, true
	}

	parseTarget := trimmed
	if isWindowsDrivePath(rest) && strings.Contains(rest, `\`) {
		parseTarget = "file://" + strings.ReplaceAll(rest, `\`, "/")
	}

	u, err := url.Parse(parseTarget)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", false
	}

	p := u.Path
	if isWindowsDrivePrefix(u.Host) {
		if p == "" {
			return "", false
		}
		drivePath := u.Host + p
		if goos == "windows" {
			return strings.ReplaceAll(drivePath, "/", `\`), true
		}
		return drivePath, true
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		if p == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + u.Host + strings.ReplaceAll(p, "/", `\`), true
		}
		return "//" + u.Host + p, true
	}
	if p == "" {
		return "", false
	}
	if len(p) > 1 && p[0] == '/' && (strings.HasPrefix(p[1:], `\\?\`) || strings.HasPrefix(p[1:], `//?/`)) {
		stripped := stripWindowsExtendedPrefix(p[1:])
		if goos == "windows" {
			return strings.ReplaceAll(stripped, "/", `\`), true
		}
		return strings.ReplaceAll(stripped, `\`, "/"), true
	}
	if len(p) >= 4 && p[0] == '/' && isWindowsDrivePath(p[1:]) {
		if goos == "windows" {
			return strings.ReplaceAll(p[1:], "/", `\`), true
		}
	}
	if goos == "windows" {
		return strings.ReplaceAll(p, "/", `\`), true
	}
	return p, true
}

func normalizeMediaInputForOS(raw, goos string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	if localPath, ok := fileURLToLocalPathForOS(raw, goos); ok {
		return localPath
	}
	return stripWindowsExtendedPrefix(raw)
}

func normalizeMediaInput(raw string) string {
	return normalizeMediaInputForOS(raw, runtime.GOOS)
}

const (
	// maxThumbFileBytes bounds the encoded size of a captured or disk-cached
	// thumbnail accepted for decoding.
	maxThumbFileBytes int64 = 32 << 20
	// maxThumbDimension bounds a single decoded thumbnail edge.
	maxThumbDimension = 4096
	// maxThumbPixels bounds width*height so a crafted image header cannot
	// request a multi-gigabyte allocation inside image.Decode. Captured frames
	// are scaled to 360px wide; this budget is for cache and logo fixtures.
	maxThumbPixels int64 = 8 << 20
	// maxMemoryThumbBytes bounds the estimated decoded size of every thumbnail
	// held in memory, so cache pressure cannot follow the entry count alone: a
	// handful of large cached images is evicted just like a hundred small ones.
	maxMemoryThumbBytes int64 = 32 << 20
	// maxResolutionEntries bounds the resolution-label cache by entry count.
	maxResolutionEntries = 4 * maxMemoryThumbs
	// maxThumbVersionEntries bounds the per-key version counter map that
	// guards disk-cache commits against interleaved captures.
	maxThumbVersionEntries = 512
	// maxFailedEntries, maxStaleEntries, and maxLatencyEntries bound the
	// auxiliary per-key maps so long-running sessions with URL/header churn
	// cannot grow unboundedly in memory. maxStaleEntries is at least 4x
	// maxDiskCacheFiles so invalidating every disk-cached thumbnail never
	// forces eviction of active disk entries.
	maxFailedEntries  = 512
	maxStaleEntries   = 4096
	maxLatencyEntries = 512
	// maxLatencyConcurrency bounds concurrent latency probes so scrolling
	// hundreds of channels cannot exhaust OS file-descriptor limits.
	maxLatencyConcurrency = 16
	// maxDiskCacheFiles and maxDiskCacheBytes bound on-disk thumbnail cache
	// growth across long-running sessions.
	maxDiskCacheFiles       = 1000
	maxDiskCacheBytes int64 = 64 << 20
)

// decodeBoundedThumb decodes a captured or disk-cached thumbnail after
// verifying its header declares sane dimensions. FFmpeg output and cache files
// are small ~360px JPEGs, so a header claiming enormous dimensions means a
// corrupt capture or a crafted/planted file; rejecting it before image.Decode
// keeps the decoder from allocating width*height pixels for hostile buffers.
func decodeBoundedThumb(raw []byte) (image.Image, error) {
	if len(raw) == 0 {
		return nil, errors.New("预览图为空")
	}
	if int64(len(raw)) > maxThumbFileBytes {
		return nil, fmt.Errorf("预览图文件过大（%d 字节）", len(raw))
	}
	buffer := thumbDecodeBuffers.Get().(*thumbDecodeBuffer)
	buffer.input.Reset(raw)
	reader := buffer.reader
	reader.Reset(&buffer.input)
	defer func() {
		buffer.input.Reset(nil)
		thumbDecodeBuffers.Put(buffer)
	}()
	cfg, _, err := image.DecodeConfig(reader)
	if err != nil {
		return nil, fmt.Errorf("解析预览图尺寸失败：%w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxThumbDimension || cfg.Height > maxThumbDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxThumbPixels {
		return nil, fmt.Errorf("预览图尺寸超出限制：%dx%d", cfg.Width, cfg.Height)
	}
	buffer.input.Reset(raw)
	reader.Reset(&buffer.input)
	img, _, err := image.Decode(reader)
	return img, err
}

type thumbDecodeBuffer struct {
	input  bytes.Reader
	reader *bufio.Reader
}

var thumbDecodeBuffers = sync.Pool{New: func() any {
	buffer := new(thumbDecodeBuffer)
	buffer.reader = bufio.NewReader(&buffer.input)
	return buffer
}}

// validateFFmpegMediaInput checks whether target can be used as an FFmpeg input.
func validateFFmpegMediaInput(target string) error {
	_, err := previewNormalizedMediaInput(target)
	return err
}

// previewNormalizedMediaInput prepares the exact argument passed to FFmpeg -i.
// Controls are rejected in URLs and NUL is rejected in every input. Ordinary
// local filenames can contain other control bytes on POSIX.
func previewNormalizedMediaInput(target string) (string, error) {
	if strings.TrimSpace(target) == "" {
		return "", errors.New("媒体输入为空")
	}
	if strings.HasPrefix(target, "-") {
		return "", errors.New("拒绝以“-”开头的媒体输入（疑似 FFmpeg 选项）")
	}
	if strings.ContainsRune(target, 0) {
		return "", errors.New("媒体输入包含 NUL 字符")
	}
	scheme, hasScheme := previewFFmpegProtocol(target)
	if !hasScheme {
		input := normalizeMediaInput(target)
		if previewIsNetworkFilePath(target) || previewIsNetworkFilePath(input) {
			return "", errors.New("预览路径必须指向本地文件")
		}
		return input, nil
	}
	if previewFirstControlByte(target) >= 0 {
		return "", errors.New("媒体地址包含 ASCII 控制字符")
	}
	if scheme == "file" {
		return previewLocalFileURLPath(target)
	}
	if _, ok := previewMediaSchemes[scheme]; !ok {
		return "", fmt.Errorf("%w：%q", errPreviewUnsupportedProtocol, scheme+":")
	}
	if scheme == "http" || scheme == "https" {
		if _, err := url.Parse(target); err != nil {
			return "", fmt.Errorf("HTTP(S) 媒体地址格式无效：%w", err)
		}
	}
	return target, nil
}

func previewLocalFileURLPath(raw string) (string, error) {
	path, ok := fileURLToLocalPathForOS(raw, runtime.GOOS)
	if !ok {
		return "", errors.New("file: 媒体地址无法解析为本地路径")
	}
	// Decoding can expose escaped controls or a UNC path inside the URL path.
	if previewFirstControlByte(raw) >= 0 || previewFirstControlByte(path) >= 0 {
		return "", errors.New("媒体地址包含 ASCII 控制字符")
	}
	if previewIsNetworkFilePath(path) {
		return "", errors.New("file: 预览地址必须指向本地文件")
	}
	return path, nil
}

// previewRemoteProtocols is the -protocol_whitelist for a remote thumbnail
// source, including the TLS and crypto layers used by encrypted HTTPS HLS.
const previewRemoteProtocols = "http,https,tls,tcp,udp,rtp,rtsp,rtsps,rtmp,rtmps,srt,mms,mmsh,mmst,httpproxy,crypto"

// previewLocalProtocols is the -protocol_whitelist for local thumbnail sources.
const previewLocalProtocols = "file,pipe"

// previewProtocolWhitelistFor picks the -protocol_whitelist value for a grab.
func previewProtocolWhitelistFor(isLocal bool) string {
	if isLocal {
		return previewLocalProtocols
	}
	return previewRemoteProtocols
}

// previewForbiddenHeaders are hop-by-hop and message-framing headers. They
// describe the hop FFmpeg itself builds, so a channel entry or playlist
// metadata must not be able to set them through the thumbnail request.
var previewForbiddenHeaders = map[string]struct{}{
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

// previewHeaderOWS is the only whitespace HTTP permits around a field name or
// value (OWS, RFC 9110 §5.6.3): ASCII SP and HTAB. strings.TrimSpace would
// also strip Unicode whitespace such as U+00A0, which httpguts accepts as part
// of an obs-text value, so the direct argv path and the loopback proxy would
// disagree about the same User-Agent.
const previewHeaderOWS = " \t"

// sanitizePreviewHeaderValue validates the original field value before
// trimming HTTP whitespace so a line terminator or NUL always rejects the
// field.
func sanitizePreviewHeaderValue(raw string) (string, bool) {
	if !httpguts.ValidHeaderFieldValue(raw) {
		return "", false
	}
	return strings.Trim(raw, previewHeaderOWS), true
}

// sanitizePreviewHeaderName trims and validates an HTTP header field name.
func sanitizePreviewHeaderName(raw string) (string, bool) {
	name := strings.Trim(raw, previewHeaderOWS)
	if !httpguts.ValidHeaderFieldName(name) {
		return "", false
	}
	return name, true
}

// previewConnectionNominatedHeaders collects the lowercased field names every
// Connection header in headers nominates as hop-by-hop for this hop
// (RFC 9110 §7.6.1). Keys and tokens are validated and matched
// case-insensitively, so `connection` and `Connection` both count. A token
// that is not a valid field name — including a value carrying CR/LF/NUL —
// nominates nothing; valid tokens in the same value still count.
func previewConnectionNominatedHeaders(headers map[string]string) map[string]struct{} {
	var nominated map[string]struct{}
	for k, v := range headers {
		name, ok := sanitizePreviewHeaderName(k)
		if !ok || !strings.EqualFold(name, "Connection") {
			continue
		}
		for option := range strings.SplitSeq(v, ",") {
			option = strings.Trim(option, previewHeaderOWS)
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

// previewUserAgent resolves the single User-Agent a preview grab sends. It is
// the one policy both paths share: the direct FFmpeg grab passes the result as
// -user_agent, and previewProxyOptions carries it to the loopback proxy. A
// usable User-Agent in the header map (an M3U http-header entry) takes
// precedence over the dedicated ThumbnailRequest.UserAgent field; empty,
// whitespace-only, and malformed spellings are skipped so they fall back
// instead of injecting an unusable field. Names and values are trimmed to
// strict HTTP OWS only, never Unicode whitespace. Keys are visited in sorted
// order, so identical maps resolve identically however Go iterates them (the
// last usable spelling wins, exactly like ApplyHeaders' sorted Set calls). ok
// is false when a Connection header nominated user-agent as hop-by-hop for this
// hop: the field must then not be sent on either path.
func previewUserAgent(headers map[string]string, fallback string) (ua string, ok bool) {
	if _, hopByHop := previewConnectionNominatedHeaders(headers)["user-agent"]; hopByHop {
		return "", false
	}
	for _, key := range slices.Sorted(maps.Keys(headers)) {
		name, nameOK := sanitizePreviewHeaderName(key)
		if !nameOK || !strings.EqualFold(name, "User-Agent") {
			continue
		}
		if value, valueOK := sanitizePreviewHeaderValue(headers[key]); valueOK && value != "" {
			ua = value
		}
	}
	if ua != "" {
		return ua, true
	}
	if fallbackUA, fallbackOK := sanitizePreviewHeaderValue(fallback); fallbackOK && fallbackUA != "" {
		return fallbackUA, true
	}
	return source.DefaultUserAgent(), true
}

// previewSanitizedProxyHeaders returns the header map the loopback preview
// proxy replays upstream. It applies the same normalization as the direct
// FFmpeg argv path (writePreviewHeaderBlock): names and values are trimmed to
// strict HTTP OWS, an invalid entry is dropped, hop-by-hop and framing
// fields are removed, and every field a Connection header nominates for this
// hop (RFC 9110 §7.6.1) is removed with it. Duplicate spellings resolve
// case-insensitively in sorted key order exactly like the sorted Set calls
// source.ApplyHeaders makes on the proxied request: the last usable value
// wins, and a later valid-but-empty spelling clears the field as ApplyHeaders
// would, so the sanitizer never routes a cleared credential upstream. A
// malformed spelling is skipped instead, so it cannot shadow or erase an
// earlier usable value. User-Agent is never kept here: it is resolved once by
// previewUserAgent and attached by previewProxyOptions.
func previewSanitizedProxyHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	nominated := previewConnectionNominatedHeaders(headers)
	type winner struct {
		name  string
		value string
	}
	// One winner per lowercased field name: later usable spellings overwrite
	// earlier ones (last-usable precedence), and only the last usable
	// spelling's value survives. The original spelling is kept so the map
	// stays human-readable; ApplyHeaders canonicalizes it anyway.
	winners := make(map[string]winner, len(headers))
	for _, key := range slices.Sorted(maps.Keys(headers)) {
		name, ok := sanitizePreviewHeaderName(key)
		if !ok {
			continue
		}
		lk := strings.ToLower(name)
		if _, hopByHop := nominated[lk]; hopByHop {
			continue
		}
		if lk == "user-agent" {
			continue
		}
		if _, forbidden := previewForbiddenHeaders[lk]; forbidden {
			continue
		}
		value, ok := sanitizePreviewHeaderValue(headers[key])
		if !ok {
			// A malformed value must not erase the last usable value of the
			// same field: a later invalid duplicate is simply skipped.
			continue
		}
		if value == "" {
			if lk == "accept" {
				// ApplyHeaders initializes Accept to "*/*" and only replaces it
				// when the map explicitly carries an Accept key. Preserve an
				// explicitly empty Accept winner instead of deleting it so the
				// proxy does not silently restore "*/*".
				winners[lk] = winner{name: name, value: ""}
				continue
			}
			// ApplyHeaders applies the map in sorted key order, so a later
			// spelling with a valid-but-empty value clears the field. Dropping
			// the duplicate instead would restore the earlier credential on
			// the proxied request.
			delete(winners, lk)
			continue
		}
		winners[lk] = winner{name: name, value: value}
	}
	if len(winners) == 0 {
		return nil
	}
	out := make(map[string]string, len(winners))
	for _, w := range winners {
		out[w.name] = w.value
	}
	return out
}

// previewProxyOptions derives the options for the loopback preview proxy from
// the request's own options. The initial proxy routing and the retry after a
// direct FFmpeg failure both use it, so a field the direct path would have
// dropped (or a Connection header nominated as hop-by-hop) can never reach
// upstream through the proxy, and a direct grab that discarded a malformed
// field can still fall back to the proxy instead of failing at proxy startup.
// The proxy replays the same resolved User-Agent the direct path passes to
// -user_agent; when a Connection header nominates user-agent, no configured
// agent is sent at all, and SuppressUserAgent tells the proxy not to supply
// its own default either. A nominated Referer is cleared and suppressed: Go's
// client itself synthesizes a Referer from the previous URL on a same-origin
// redirect, so clearing the field only covers the first hop.
func previewProxyOptions(opts source.SameOriginProxyOptions) source.SameOriginProxyOptions {
	out := opts
	out.Headers = previewSanitizedProxyHeaders(opts.Headers)
	nominated := previewConnectionNominatedHeaders(opts.Headers)
	if _, hopByHop := nominated["referer"]; hopByHop {
		out.Referer = ""
		out.SuppressReferer = true
	} else if referer, ok := sanitizePreviewHeaderValue(opts.Referer); ok {
		out.Referer = referer
	} else {
		out.Referer = ""
	}
	if opts.SuppressUserAgent {
		out.UserAgent = ""
		out.SuppressUserAgent = true
	} else if ua, ok := previewUserAgent(opts.Headers, opts.UserAgent); ok {
		out.UserAgent = ua
		// ApplyHeaders trims its fallback with strings.TrimSpace, but a header
		// entry keeps strict HTTP OWS. Carrying the resolved value as the single
		// User-Agent entry makes the proxied request send exactly the bytes the
		// direct -user_agent argument carries.
		headers := out.Headers
		if headers == nil {
			headers = make(map[string]string, 1)
		}
		headers["User-Agent"] = ua
		out.Headers = headers
	} else {
		out.UserAgent = ""
		// Clearing only the dedicated field would make the proxy's
		// ApplyHeaders fall back to source.DefaultUserAgent(). Suppression must
		// be explicit so the hop carries no User-Agent at all.
		out.SuppressUserAgent = true
	}
	return out
}

// writePreviewHeaderBlock appends NAME: value lines for FFmpeg's -headers
// argument using the exact same sanitizer as the loopback proxy path
// (previewSanitizedProxyHeaders), so direct and proxied grabs can never
// disagree on duplicate precedence, explicitly empty Accept, hop-by-hop
// filtering, or Connection nominations. Keys are written in sorted order so
// the same map always produces the same block.
func writePreviewHeaderBlock(b *strings.Builder, headers map[string]string) {
	sanitized := previewSanitizedProxyHeaders(headers)
	if len(sanitized) == 0 {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(sanitized)) {
		fmt.Fprintf(b, "%s: %s\r\n", name, sanitized[name])
	}
}

type cachedThumb struct {
	key          string
	img          image.Image
	older, newer *cachedThumb
}

// thumbWarmup is one asynchronous disk→memory thumbnail promotion shared by
// every caller that asked for the same key while it was running. At most one
// redraw wakeup and one completion callback are retained (the newest wins), so
// a 60fps render loop asking for the same pending card every frame can never
// grow the callback set without bound. gen is the capture generation captured
// when the promotion was first requested; the worker refuses to read the disk,
// publish into the memory cache, or fire a wakeup once that generation has been
// superseded by a cancel/clear. Each callback also records the generation it
// was registered under, so a request made before a generation bump can never
// inherit an image loaded for the newer generation.
type thumbWarmup struct {
	gen       uint64
	started   bool
	redraw    func(image.Image, bool)
	redrawGen uint64
	done      func(image.Image, bool)
	doneGen   uint64
}

// notify delivers the promotion outcome to the retained callbacks. A callback
// registered for a superseded generation never observes an image from the
// current one: it is told the promotion failed instead.
func (w *thumbWarmup) notify(gen uint64, img image.Image, ok bool) {
	if w.redraw != nil {
		if w.redrawGen != gen {
			w.redraw(nil, false)
		} else {
			w.redraw(img, ok)
		}
	}
	if w.done != nil {
		if w.doneGen != gen {
			w.done(nil, false)
		} else {
			w.done(img, ok)
		}
	}
}

// thumbJob is one queued thumbnail capture. Jobs wait in Manager.pending until
// a concurrency slot frees up, then runThumbJob executes exactly one.
type thumbJob struct {
	key        string
	req        ThumbnailRequest
	parentCtx  context.Context
	mgrCtx     context.Context
	timeout    time.Duration
	ffmpegPath string
	gen        uint64
	onDone     func(ThumbnailResult)
}

// Manager manages bounded concurrent FFmpeg thumbnail grabs, disk/memory caching, and latency probes.
type Manager struct {
	cacheDir   string
	ffmpegPath string

	mu     sync.Mutex
	diskMu sync.RWMutex
	// No lock may be held across a warmup callback: render-path callbacks call
	// back into the manager (CancelAll, ClearCache, HandleMemoryPressure) and
	// would deadlock against any held lock. Generation-atomic publication in
	// finishDiskThumbLoad is what keeps a pre-clear image out of m.thumbs,
	// so delivery needs no barrier of its own.
	concurrency  int
	timeout      time.Duration
	maxDiskFiles int
	maxDiskBytes int64
	thumbs       map[string]*cachedThumb
	oldestThumb  *cachedThumb
	newestThumb  *cachedThumb
	// memThumbBytes tracks the estimated decoded size of every entry in
	// thumbs so the in-memory cache is bounded by bytes as well as by count.
	memThumbBytes int64
	thumbVer      map[string]uint64 // keyed by the thumbnail basename
	thumbVerEpoch uint64
	capturedAt    map[string]time.Time
	stale         map[string]struct{}
	resolutions   map[string]string
	// streamMeta caches the raw capture metadata (dimensions and frame rate)
	// behind the resolution label, so channel cards can show the APTV FPS badge
	// (25fps/50fps/60fps) without another FFmpeg process (APTV Ch. 7.5/12.3).
	streamMeta           map[string]StreamMeta
	inFlight             map[string]*thumbJob
	failedAt             map[string]time.Time
	latencies            map[string]LatencyEntry
	latInFlight          map[string]*latencyProbeJob
	latPending           []*latencyProbeJob
	latDispatching       bool
	activeRun            map[*thumbJob]context.CancelFunc
	gen                  uint64
	runCtx               context.Context
	runCancel            context.CancelFunc
	latencySem           chan struct{}
	testBeforeDiskCommit func()
	testAfterClearGen    func()
	// testDiskIndexScanned runs between a disk-index directory scan and the
	// publication of its snapshot so tests can land a generation bump in that
	// window. Read and written under mu.
	testDiskIndexScanned func()
	// testWarmupBeforeLoad runs at the start of a disk warmup worker, before
	// any generation check or disk read.
	testWarmupBeforeLoad func()
	// testWarmupBeforeDeliver runs after a disk warmup's final generation check
	// and before its callbacks fire, with no lock held. Read under mu.
	testWarmupBeforeDeliver func()
	// testScanDiskNames overrides the directory scan behind
	// installDiskIndexLocked so tests can inject a scan failure. Read under mu.
	testScanDiskNames func(cacheDir string) (map[string]struct{}, error)

	// pending holds queued thumbnail jobs (FIFO, bounded by
	// maxPendingThumbJobs). activeCount is the number of jobs currently
	// holding a concurrency slot; both are guarded by mu and together form the
	// single mutable scheduler that replaces the old per-request goroutines
	// blocking on a swappable semaphore.
	pending     []*thumbJob
	activeCount int

	// diskKeys mirrors the basenames of managed thumbnail files currently on
	// disk so markStaleLocked can tell disk-backed keys from churned ones
	// without touching the filesystem while holding mu. It is seeded by the
	// background startup scan, refreshed by InvalidateThumbnails and every
	// directory reconciliation, and updated on commits/evictions. Guarded by mu.
	diskKeys map[string]struct{}

	// diskKeysReady is set once diskKeys holds a complete snapshot: immediately
	// when no disk cache is configured, otherwise when the startup scan has
	// finished (or a full directory reconciliation has published one). Render
	// paths then treat "not in diskKeys" as "not on disk" and skip the two
	// ENOENT syscalls per uncached card per frame. Before it is set the answer
	// is unknown and lookups fall back to the filesystem.
	diskKeysReady atomic.Bool

	// diskIndexDone is closed when the startup sweep + index snapshot has
	// finished so tests and shutdown paths can wait deterministically.
	diskIndexDone chan struct{}

	// warmups coalesces asynchronous disk→memory thumbnail promotions: at most
	// one worker per key runs at a time and every caller that asked meanwhile
	// is notified when it finishes. warmupQueue holds the keys waiting for one
	// of the maxWarmupWorkers workers (FIFO, bounded by maxQueuedWarmups) and
	// warmupActive is the number of promotions currently reading the disk.
	// Guarded by mu.
	warmups      map[string]*thumbWarmup
	warmupQueue  []string
	warmupActive int

	// The eviction index contains regular managed files. Commits and
	// evictions update it under diskMu, and periodic scans reconcile changes
	// made by other processes.
	diskEntries        map[string]*diskThumbEntry
	diskOrder          diskEvictionHeap
	diskBytes          int64
	diskSinceReconcile int
}

type diskThumbEntry struct {
	name    string
	index   int
	size    int64
	modTime time.Time
}

// resolvePreviewConcurrency maps the user-facing preview concurrency preference
// to the active capture cap. APTV Ch. 7.5: -1 means unlimited, 0 disables
// previews; explicit limits use the same process ceiling as unlimited mode.
func resolvePreviewConcurrency(concurrency int) int {
	if concurrency < 0 {
		return maxUnlimitedConcurrency
	}
	return min(concurrency, maxUnlimitedConcurrency)
}

// NewManager creates a preview & latency manager storing JPEG thumbnails in cacheDir (memory-only if empty).
// The stale-temp sweep and the disk-cache index snapshot run on a background
// goroutine, so constructing a manager at startup never blocks the UI thread on
// directory I/O; call WaitDiskIndexReady for a deterministic sync point.
// A negative concurrency selects the high cap for the "不限" setting.
func NewManager(cacheDir, ffmpegPath string, concurrency int, timeout time.Duration) *Manager {
	concurrency = resolvePreviewConcurrency(concurrency)
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	freshCacheDir := false
	if cacheDir != "" {
		if _, statErr := os.Stat(cacheDir); os.IsNotExist(statErr) {
			freshCacheDir = true
		}
		_ = os.MkdirAll(cacheDir, 0o755)
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	m := &Manager{
		cacheDir:      cacheDir,
		ffmpegPath:    ffmpegPath,
		concurrency:   concurrency,
		timeout:       timeout,
		maxDiskFiles:  maxDiskCacheFiles,
		maxDiskBytes:  maxDiskCacheBytes,
		thumbs:        make(map[string]*cachedThumb),
		thumbVer:      make(map[string]uint64),
		capturedAt:    make(map[string]time.Time),
		stale:         make(map[string]struct{}),
		resolutions:   make(map[string]string),
		streamMeta:    make(map[string]StreamMeta),
		inFlight:      make(map[string]*thumbJob),
		failedAt:      make(map[string]time.Time),
		latencies:     make(map[string]LatencyEntry),
		latInFlight:   make(map[string]*latencyProbeJob),
		activeRun:     make(map[*thumbJob]context.CancelFunc),
		runCtx:        runCtx,
		runCancel:     runCancel,
		latencySem:    make(chan struct{}, maxLatencyConcurrency),
		diskKeys:      make(map[string]struct{}),
		diskIndexDone: make(chan struct{}),
		warmups:       make(map[string]*thumbWarmup),
	}
	m.startDiskIndex(freshCacheDir)
	return m
}

// startDiskIndex sweeps stale temp files and seeds the in-memory disk index on
// a background goroutine. The scan and the publication of its result both hold
// diskMu, so no concurrent commit (which takes diskMu) can slip between reading
// the directory and updating the mirror; keys committed before or after the
// snapshot survive either way. The index is only marked ready once a complete
// snapshot for the current generation has actually been installed: a cancel or
// clear that bumps the generation mid-scan forces a fresh scan, and a cancelled
// manager leaves the index unpublished so lookups fall back to the filesystem.
// An in-memory-only or freshly created empty cache dir marks the index ready
// immediately without spawning background disk I/O.
func (m *Manager) startDiskIndex(freshCacheDir bool) {
	if m.cacheDir == "" || freshCacheDir {
		m.diskEntries = make(map[string]*diskThumbEntry)
		m.diskKeysReady.Store(true)
		close(m.diskIndexDone)
		return
	}
	go func() {
		defer close(m.diskIndexDone)
		m.diskMu.Lock()
		defer m.diskMu.Unlock()
		m.mu.Lock()
		cancelled := m.runCtx != nil && m.runCtx.Err() != nil
		m.mu.Unlock()
		if cancelled {
			return
		}
		sweepStaleTempFiles(m.cacheDir)
		m.installDiskIndexLocked(true)
	}()
}

// installDiskIndexLocked scans the cache directory and publishes the result
// into m.diskKeys. A snapshot is installed only while the capture generation
// and run context observed before the scan are still current; when a
// cancel/clear bumps the generation in that window the directory is scanned
// again instead of publishing a snapshot that predates the clear (or that
// skipped installing its names). merge=true adds the scanned names to the
// existing mirror (startup: keys committed around the scan must survive);
// otherwise the scan replaces it (directory reconciliation). Returns true when
// a snapshot was installed and the index marked ready. A failed directory scan
// never publishes anything: the ready flag is withdrawn so lookups fail open to
// the filesystem instead of treating every existing thumbnail as absent.
// Caller must hold m.diskMu.
func (m *Manager) installDiskIndexLocked(merge bool) bool {
	for attempt := 0; attempt < diskIndexScanAttempts; attempt++ {
		m.mu.Lock()
		if m.runCtx != nil && m.runCtx.Err() != nil {
			m.mu.Unlock()
			return false
		}
		startGen := m.gen
		hook := m.testDiskIndexScanned
		scan := m.testScanDiskNames
		m.mu.Unlock()

		var names map[string]struct{}
		var scanErr error
		if scan != nil {
			names, scanErr = scan(m.cacheDir)
		} else {
			names, scanErr = scanDiskThumbNames(m.cacheDir)
		}
		if hook != nil {
			hook()
		}
		if scanErr != nil {
			// An unreadable directory proves nothing about the cache contents.
			// Withdraw the previous snapshot rather than publishing an
			// authoritative empty index: render paths then consult the disk
			// again instead of reporting every thumbnail absent until the next
			// successful scan.
			m.mu.Lock()
			m.diskKeysReady.Store(false)
			m.mu.Unlock()
			return false
		}

		entries := make(map[string]*diskThumbEntry, len(names))
		order := make(diskEvictionHeap, 0, len(names))
		var totalBytes int64
		for name := range names {
			info, err := os.Lstat(filepath.Join(m.cacheDir, name))
			if err == nil && info.Mode().IsRegular() {
				entries[name] = &diskThumbEntry{name: name, index: len(order), size: info.Size(), modTime: info.ModTime()}
				order = append(order, entries[name])
				totalBytes += info.Size()
			}
		}

		heap.Init(&order)
		m.mu.Lock()
		if m.gen != startGen || (m.runCtx != nil && m.runCtx.Err() != nil) {
			m.mu.Unlock()
			continue
		}
		if names == nil {
			names = make(map[string]struct{})
		}
		if merge {
			maps.Copy(names, m.diskKeys)
		}
		m.diskKeys = names
		m.diskOrder = order
		m.diskEntries, m.diskBytes, m.diskSinceReconcile = entries, totalBytes, 0
		if merge {
			files, bytes := m.maxDiskFiles, m.maxDiskBytes
			m.mu.Unlock()
			m.evictDiskCacheLocked("", files, bytes)
			m.mu.Lock()
			if m.gen != startGen || (m.runCtx != nil && m.runCtx.Err() != nil) {
				m.mu.Unlock()
				continue
			}
		}
		m.diskKeysReady.Store(true)
		m.mu.Unlock()
		return true
	}
	return false
}

// WaitDiskIndexReady blocks until the startup disk sweep and index snapshot
// have completed. Render paths never wait; tests and shutdown use it for a
// deterministic sync point.
func (m *Manager) WaitDiskIndexReady() {
	if m.diskIndexDone == nil {
		return
	}
	<-m.diskIndexDone
}

// diskKeyKnownAbsentLocked reports whether the published disk index proves key
// has no cached thumbnail file, letting render paths answer from memory instead
// of paying os.Stat + os.Open for every card that was never cached. Before the
// first complete snapshot the answer is always false (unknown → consult disk).
// Caller must hold m.mu.
func (m *Manager) diskKeyKnownAbsentLocked(key string) bool {
	if !m.diskKeysReady.Load() {
		return false
	}
	_, onDisk := m.diskKeys[thumbDiskName(key)]
	return !onDisk
}

// scanDiskThumbNames returns the basenames of managed thumbnail files present
// in cacheDir. A missing directory is an empty cache (empty set, nil error);
// every other read failure is reported so the caller can withhold the index
// instead of publishing an authoritative snapshot of nothing.
func scanDiskThumbNames(cacheDir string) (map[string]struct{}, error) {
	names := make(map[string]struct{})
	if cacheDir == "" {
		return names, nil
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		if os.IsNotExist(err) {
			return names, nil
		}
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() && isManagedThumbFileName(e.Name()) {
			names[e.Name()] = struct{}{}
		}
	}
	return names, nil
}

// FormatResolutionLabel formats video dimensions into a concise resolution label.
// Matches internal/scan.FormatDPI for 4K/1080P/720P and uses "<height>P" below 720p.
func FormatResolutionLabel(w, h int) string {
	if h <= 0 || w < 0 {
		return ""
	}
	switch {
	case h >= 2160:
		return "4K"
	case h >= 1080:
		return "1080P"
	case h >= 720:
		return "720P"
	default:
		return fmt.Sprintf("%dP", h)
	}
}

// StreamMeta is the capture metadata cached alongside a thumbnail: the source
// dimensions and frame rate parsed from the same FFmpeg stderr line that
// produced the resolution label, so the APTV FPS badge costs no extra process
// (APTV Ch. 7.5 & 12.3).
type StreamMeta struct {
	Width  int
	Height int
	FPS    float64
}

// GetFPS returns the cached frame rate for key, or 0 when none is known.
func (m *Manager) GetFPS(key string) float64 {
	if key == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streamMeta[key].FPS
}

// GetStreamMeta returns the cached capture metadata for key.
func (m *Manager) GetStreamMeta(key string) (StreamMeta, bool) {
	if key == "" {
		return StreamMeta{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	meta, ok := m.streamMeta[key]
	if !ok || (meta.Width <= 0 && meta.Height <= 0 && meta.FPS <= 0) {
		return StreamMeta{}, false
	}
	return meta, true
}

// SetFPS records a frame rate for key when it is a sane positive value,
// preserving any cached dimensions.
func (m *Manager) SetFPS(key string, fps float64) {
	if key == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	meta := m.streamMeta[key]
	meta.FPS = sanitizeFrameRate(fps)
	m.storeStreamMetaLocked(key, meta)
}

// SetStreamMeta records raw dimensions and a frame rate for key, merging with
// whatever is already cached and refreshing the formatted resolution label.
func (m *Manager) SetStreamMeta(key string, width, height int, fps float64) {
	if key == "" {
		return
	}
	meta := StreamMeta{Width: width, Height: height, FPS: sanitizeFrameRate(fps)}
	m.mu.Lock()
	m.storeStreamMetaLocked(key, meta)
	m.mu.Unlock()
}

// sanitizeFrameRate drops non-finite and out-of-range rates (FFmpeg prints 0.00
// fps for some still-image streams), so a zero never turns into a badge.
func sanitizeFrameRate(fps float64) float64 {
	if !(fps > 0) || fps > 1000 || math.IsNaN(fps) || math.IsInf(fps, 0) {
		return 0
	}
	return fps
}

// GetResolution returns the cached formatted resolution label for key.
func (m *Manager) GetResolution(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	label, ok := m.resolutions[key]
	if !ok || label == "" {
		return "", false
	}
	return label, true
}

// SetResolution records a formatted resolution label for key when dimensions are valid.
func (m *Manager) SetResolution(key string, width, height int) {
	if key == "" {
		return
	}
	label := FormatResolutionLabel(width, height)
	if label == "" {
		return
	}
	m.mu.Lock()
	m.storeResolutionLocked(key, label)
	meta := m.streamMeta[key]
	meta.Width, meta.Height = width, height
	m.storeStreamMetaLocked(key, meta)
	m.mu.Unlock()
}

func (m *Manager) ensureRunCtxLocked() context.Context {
	if m.runCtx == nil {
		m.runCtx, m.runCancel = context.WithCancel(context.Background())
	}
	return m.runCtx
}

// Configure updates concurrency and timeout limits dynamically when user preferences change.
// Disabling previews (concurrency 0) immediately drops every queued job, cancels all
// running captures, and starts a fresh run context, so nothing queued before the change
// can ever spawn FFmpeg afterwards. A concurrency of -1 means unlimited (APTV Ch. 7.5)
// and selects the high capped limit instead of disabling previews.
func (m *Manager) Configure(concurrency int, timeout time.Duration) {
	concurrency = resolvePreviewConcurrency(concurrency)
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	m.mu.Lock()
	m.timeout = timeout
	if concurrency == 0 {
		m.concurrency = 0
		m.gen++
		m.clearPendingLocked()
		staleWarmups := m.invalidateStaleWarmupsLocked()
		oldCancel := m.runCancel
		m.runCtx, m.runCancel = context.WithCancel(context.Background())
		cancels := make([]context.CancelFunc, 0, len(m.activeRun))
		for _, fn := range m.activeRun {
			cancels = append(cancels, fn)
		}
		m.mu.Unlock()
		for _, cb := range staleWarmups {
			cb(nil, false)
		}
		if oldCancel != nil {
			oldCancel()
		}
		for _, fn := range cancels {
			fn()
		}
		return
	}
	m.concurrency = concurrency
	m.scheduleLocked()
	m.mu.Unlock()
}

// GetMemoryThumbnail returns a decoded thumbnail only when it is already in the
// in-memory cache. Unlike GetThumbnail it never touches the filesystem and
// never decodes, so UI render passes can call it per card per frame without
// blocking the UI thread on disk I/O.
func (m *Manager) GetMemoryThumbnail(key string) (image.Image, bool) {
	if key == "" {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ct, ok := m.thumbs[key]
	if !ok {
		return nil, false
	}
	m.touchThumbLocked(ct)
	return ct.img, true
}

// IsPendingOrCooling reports whether work for key is already under way or
// recently failed, letting render passes skip re-resolving headers and proxy
// settings every frame. thumbBusy means a thumbnail capture is queued or
// running, or the key is inside its failure cooldown; latBusy means a latency
// probe is running or a fresh latency value is already cached. Neither check
// performs disk or network I/O.
func (m *Manager) IsPendingOrCooling(key string) (thumbBusy bool, latBusy bool) {
	if key == "" {
		return false, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.inFlight[key]; busy {
		thumbBusy = true
	} else if failedAt, cooling := m.failedAt[key]; cooling && time.Since(failedAt) < thumbnailFailCooldown {
		thumbBusy = true
	}
	if job := m.latInFlight[key]; job != nil && job.parentCtx.Err() == nil {
		latBusy = true
	} else if _, cached := m.getLatencyLocked(key); cached {
		latBusy = true
	}
	return thumbBusy, latBusy
}

// GetThumbnail returns an already-cached decoded image from memory or disk.
func (m *Manager) GetThumbnail(key string) (image.Image, bool) {
	if key == "" {
		return nil, false
	}
	m.mu.Lock()
	if ct, ok := m.thumbs[key]; ok {
		m.touchThumbLocked(ct)
		img := ct.img
		m.mu.Unlock()
		return img, true
	}
	if m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		return nil, false
	}
	cacheDir := m.cacheDir
	m.mu.Unlock()

	if cacheDir == "" {
		return nil, false
	}

	// Hold diskMu.RLock across reading the disk file and capturing (gen, keyVer, epoch) so ClearCache
	// cannot interleave its generation increment and os.Remove between our snapshot and ReadFile.
	m.diskMu.RLock()
	m.mu.Lock()
	if ct, ok := m.thumbs[key]; ok {
		m.touchThumbLocked(ct)
		img := ct.img
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return img, true
	}
	// The index may have been published while we waited for diskMu; re-check so
	// a key the snapshot proves absent still skips the read.
	if m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return nil, false
	}
	snap := m.diskSnapshotLocked(thumbDiskName(key))
	m.mu.Unlock()

	p := m.diskPath(key)
	raw, fi, err := readBoundedRegularFileWithInfo(p, maxThumbFileBytes)
	m.diskMu.RUnlock()
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	img, err := decodeBoundedThumb(raw)
	if err != nil {
		return nil, false
	}
	return m.finishDiskThumbLoad(key, img, p, fi.ModTime(), snap)
}

// IsThumbnailStale reports whether a cached thumbnail exists for key (in memory or on disk)
// and is either explicitly invalidated or older than maxAge.
func (m *Manager) IsThumbnailStale(key string, maxAge time.Duration) bool {
	if key == "" || maxAge <= 0 {
		return false
	}
	m.mu.Lock()
	if _, inMem := m.thumbs[key]; inMem {
		_, invalidated := m.stale[key]
		ts, hasTS := m.capturedAt[key]
		m.mu.Unlock()
		if invalidated || !hasTS || ts.IsZero() {
			return true
		}
		return time.Since(ts) > maxAge
	}
	if m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		return false
	}
	cacheDir := m.cacheDir
	m.mu.Unlock()

	if cacheDir == "" {
		return false
	}

	m.diskMu.RLock()
	m.mu.Lock()
	if _, inMem := m.thumbs[key]; inMem {
		_, invalidated := m.stale[key]
		ts, hasTS := m.capturedAt[key]
		m.mu.Unlock()
		m.diskMu.RUnlock()
		if invalidated || !hasTS || ts.IsZero() {
			return true
		}
		return time.Since(ts) > maxAge
	}
	if m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return false
	}
	_, invalidated := m.stale[key]
	m.mu.Unlock()

	fi, err := os.Stat(m.diskPath(key))
	m.diskMu.RUnlock()
	if err != nil || fi.IsDir() {
		return false
	}
	if invalidated {
		return true
	}
	return time.Since(fi.ModTime()) > maxAge
}

// IsMemoryThumbnailStale reports whether key is already in the in-memory
// thumbnail cache and, by the same rule IsThumbnailStale applies to memory
// entries, stale. It is the render-path-safe companion to IsThumbnailStale:
// everything happens under one m.mu acquisition and it never acquires diskMu,
// never calls os.Stat and never decodes.
//
// That atomicity is the point. A caller that pairs GetMemoryThumbnail with
// IsThumbnailStale takes two separate locks, and an LRU eviction in the window
// between them makes IsThumbnailStale fall through to the disk branch and issue
// a synchronous stat on the UI render thread. Here a key evicted from memory
// reports false (nothing in memory to be stale) with no filesystem fallback, so
// callers that only ever paint memory-resident thumbnails stay syscall-free.
//
// A key that exists only on disk reports false: asking about disk-backed
// staleness is IsThumbnailStale's job and would cost a stat.
func (m *Manager) IsMemoryThumbnailStale(key string, maxAge time.Duration) bool {
	if m == nil || key == "" || maxAge <= 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, inMem := m.thumbs[key]; !inMem {
		return false
	}
	if _, invalidated := m.stale[key]; invalidated {
		return true
	}
	ts, hasTS := m.capturedAt[key]
	if !hasTS || ts.IsZero() {
		// An in-memory entry with no capture timestamp cannot be proven fresh;
		// IsThumbnailStale treats it as stale and so do we.
		return true
	}
	return time.Since(ts) > maxAge
}

// InvalidateThumbnails marks cached thumbnails for keys as stale without clearing currently
// displayed bitmaps, and resets failure cooldowns so background refreshes run promptly.
func (m *Manager) InvalidateThumbnails(keys []string) {
	if len(keys) == 0 {
		return
	}
	// Refresh the disk-cache mirror before taking m.mu: the stale-map eviction
	// below must be able to keep a mark for every disk-backed key, and the
	// directory scan must never happen while the render-path lock is held.
	m.refreshDiskKeys()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range keys {
		if key == "" {
			continue
		}
		m.markStaleLocked(key)
		if m.cacheDir != "" {
			m.bumpThumbVerLocked(thumbDiskName(key))
		}
		delete(m.failedAt, key)
		if job := m.inFlight[key]; job != nil {
			delete(m.inFlight, key)
			if cancel := m.activeRun[job]; cancel != nil {
				cancel()
			}
		}
	}
	m.pending = slices.DeleteFunc(m.pending, func(job *thumbJob) bool { return m.inFlight[job.key] != job })
}

// InvalidateLatencies removes cached latency results for keys so subsequent
// probes measure fresh latency without disturbing other configs' caches.
func (m *Manager) InvalidateLatencies(keys []string) {
	if len(keys) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range keys {
		if key == "" {
			continue
		}
		delete(m.latencies, key)
		if job := m.latInFlight[key]; job != nil {
			delete(m.latInFlight, key)
			if job.cancel != nil {
				job.cancel()
			}
		}
	}
	m.prunePendingLatencyLocked()
}

// refreshDiskKeys rebuilds the in-memory mirror of the on-disk thumbnail cache
// without holding m.mu. diskMu is held across both the directory scan and the
// publication, so a thumbnail committed concurrently lands either before the
// scan (and is therefore part of it) or after the publication — never in the
// window where replacing the mirror would drop a key that is on disk.
func (m *Manager) refreshDiskKeys() {
	if m.cacheDir == "" {
		return
	}
	m.diskMu.Lock()
	m.installDiskIndexLocked(false)
	m.diskMu.Unlock()
}

var (
	errFileNotRegular = errors.New("not a regular file")
	errFileTooLarge   = errors.New("file exceeds size limit")
)

// readBoundedRegularFile reads a regular file without trusting a pre-read Stat
// alone: it verifies regularity and size on the opened descriptor and bounds
// the read via io.LimitReader(f, maxBytes+1) so a growing or replaced file can
// never allocate past maxBytes+1.
func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	data, _, err := readBoundedRegularFileWithInfo(path, maxBytes)
	return data, err
}

func readBoundedRegularFileWithInfo(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	if maxBytes <= 0 {
		return nil, nil, errFileTooLarge
	}
	// Pre-check regularity before os.Open so a planted FIFO cannot block.
	if pre, err := os.Stat(path); err != nil {
		return nil, nil, err
	} else if !pre.Mode().IsRegular() {
		return nil, nil, errFileNotRegular
	}
	f, err := openPreviewFile(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, errFileNotRegular
	}
	if fi.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w: %d bytes", errFileTooLarge, fi.Size())
	}
	data, err := readBoundedReader(f, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return data, fi, nil
}

func readBoundedReader(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, errFileTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: >%d bytes", errFileTooLarge, maxBytes)
	}
	return data, nil
}

func thumbDiskName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:12]) + ".jpg"
}

func (m *Manager) diskPath(key string) string {
	return filepath.Join(m.cacheDir, thumbDiskName(key))
}

// isManagedThumbFileName reports whether name matches the exact generated
// thumbnail cache basename: 24 lowercase hex characters followed by ".jpg".
func isManagedThumbFileName(name string) bool {
	if len(name) != 28 || !strings.HasSuffix(name, ".jpg") {
		return false
	}
	for i := 0; i < 24; i++ {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isStaleTempThumbFileName(name string) bool {
	return strings.HasPrefix(name, ".tmp-") && strings.HasSuffix(strings.ToLower(name), ".jpg")
}

// sweepStaleTempFiles removes aged regular .tmp-*.jpg files left behind by
// prior crashed FFmpeg runs while leaving fresh in-flight temp files, valid
// thumbnails, unrelated files, directories, and symlinks untouched.
func sweepStaleTempFiles(cacheDir string) {
	sweepStaleTempFilesOlderThan(cacheDir, staleTempFileAge)
}

func sweepStaleTempFilesOlderThan(cacheDir string, maxAge time.Duration) {
	if cacheDir == "" {
		return
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		name := e.Name()
		if !isStaleTempThumbFileName(name) {
			continue
		}
		fi, infoErr := e.Info()
		if infoErr != nil || !fi.Mode().IsRegular() {
			continue
		}
		if !fi.ModTime().Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(cacheDir, name))
	}
}

// noteDiskCommitLocked updates quota accounting after a thumbnail rename.
// Caller must hold diskMu.
func (m *Manager) noteDiskCommitLocked(path string, maxFiles int, maxBytes int64) {
	name := filepath.Base(path)
	needsSnapshot := m.diskEntries == nil
	if m.diskEntries == nil {
		m.diskEntries = make(map[string]*diskThumbEntry)
	}
	if previous := m.diskEntries[name]; previous != nil {
		heap.Remove(&m.diskOrder, previous.index)
		m.diskBytes -= previous.size
	}
	info, err := os.Lstat(path)
	if err == nil && info.Mode().IsRegular() {
		m.diskEntries[name] = &diskThumbEntry{name: name, size: info.Size(), modTime: info.ModTime()}
		heap.Push(&m.diskOrder, m.diskEntries[name])
		m.diskBytes += info.Size()
	} else {
		delete(m.diskEntries, name)
		if os.IsNotExist(err) {
			m.mu.Lock()
			delete(m.diskKeys, name)
			m.bumpThumbVerLocked(name)
			m.mu.Unlock()
		}
	}

	m.diskSinceReconcile++
	if needsSnapshot || m.diskSinceReconcile >= max(diskCacheReconcileEvery, len(m.diskEntries)) {
		m.diskSinceReconcile = 0
		m.installDiskIndexLocked(false)
	}
	m.evictDiskCacheLocked(name, maxFiles, maxBytes)
}

// addDiskKeyLocked records a newly committed thumbnail basename in the
// disk-cache mirror. Caller must hold m.mu.
func (m *Manager) addDiskKeyLocked(name string) {
	if name == "" {
		return
	}
	if m.diskKeys == nil {
		m.diskKeys = make(map[string]struct{})
	}
	m.diskKeys[name] = struct{}{}
}

// evictDiskCacheLocked removes the oldest indexed thumbnails until the
// cache meets both ceilings, protecting the just-committed thumbnail.
func (m *Manager) evictDiskCacheLocked(keepBase string, maxFiles int, maxBytes int64) {
	if maxFiles <= 0 {
		maxFiles = maxDiskCacheFiles
	}
	if maxBytes <= 0 {
		maxBytes = maxDiskCacheBytes
	}
	if len(m.diskEntries) <= maxFiles && m.diskBytes <= maxBytes {
		return
	}

	var skipped []*diskThumbEntry
	for len(m.diskOrder) > 0 && (len(m.diskEntries) > maxFiles || m.diskBytes > maxBytes) {
		entry := heap.Pop(&m.diskOrder).(*diskThumbEntry)
		name := entry.name
		if name == keepBase {
			skipped = append(skipped, entry)
			continue
		}
		path := filepath.Join(m.cacheDir, name)
		// An external process may have replaced this entry since the scan.
		// Check only eviction candidates and leave non-regular files alone.
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() {
			err = os.Remove(path)
		}
		if err == nil || os.IsNotExist(err) {
			m.diskBytes -= m.diskEntries[name].size
			delete(m.diskEntries, name)
			m.mu.Lock()
			delete(m.diskKeys, name)
			m.bumpThumbVerLocked(name)
			m.mu.Unlock()
		} else {
			skipped = append(skipped, entry)
		}
	}
	for _, entry := range skipped {
		heap.Push(&m.diskOrder, entry)
	}
}

func (m *Manager) storeMemThumb(key string, img image.Image, path string) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	var committedPath string
	var maxFiles int
	var maxBytes int64
	if path != "" && m.cacheDir != "" && strings.HasPrefix(filepath.Base(path), ".tmp-") {
		dest := m.diskPath(key)
		if err := fileops.Replace(path, dest); err == nil {
			committedPath = dest
		} else {
			_ = winproc.RetrySharingViolation(func() error { return os.Remove(path) })
		}
	}
	m.mu.Lock()
	if committedPath != "" {
		maxFiles = m.maxDiskFiles
		maxBytes = m.maxDiskBytes
		m.addDiskKeyLocked(filepath.Base(committedPath))
	}
	m.bumpThumbVerLocked(thumbDiskName(key))
	m.storeMemThumbLocked(key, img, time.Now(), false)
	m.mu.Unlock()
	if committedPath != "" {
		m.noteDiskCommitLocked(committedPath, maxFiles, maxBytes)
	}
}

// thumbDiskSnapshot captures the generation, per-key version, and version-map
// epoch observed when a disk thumbnail load starts. A capture, invalidation or eviction
// bumps the version, a cache clear bumps the generation, and a version-map
// reset bumps the epoch. Any of these changes invalidates the load.
type thumbDiskSnapshot struct {
	gen    uint64
	keyVer uint64
	epoch  uint64
}

func (m *Manager) diskSnapshotLocked(name string) thumbDiskSnapshot {
	return thumbDiskSnapshot{gen: m.gen, keyVer: m.thumbVer[name], epoch: m.thumbVerEpoch}
}

// storeResolutionLocked records a resolution label while bounding the map by
// entry count. A new key at capacity displaces one label.
func (m *Manager) storeResolutionLocked(key, label string) {
	if m.resolutions == nil {
		m.resolutions = make(map[string]string)
	} else if _, exists := m.resolutions[key]; !exists && len(m.resolutions) >= maxResolutionEntries {
		for k := range m.resolutions {
			delete(m.resolutions, k)
			break
		}
	}
	m.resolutions[key] = label
}

// storeStreamMetaLocked records capture metadata while bounding the map by
// entry count like the resolution labels. Zero fields in meta leave the cached
// value intact, and valid dimensions also refresh the resolution label. Caller
// must hold m.mu.
func (m *Manager) storeStreamMetaLocked(key string, meta StreamMeta) {
	current := m.streamMeta[key]
	if meta.Width > 0 {
		current.Width = meta.Width
	}
	if meta.Height > 0 {
		current.Height = meta.Height
	}
	if fps := sanitizeFrameRate(meta.FPS); fps > 0 {
		current.FPS = fps
	}
	if current.Width <= 0 && current.Height <= 0 && current.FPS <= 0 {
		return
	}
	if m.streamMeta == nil {
		m.streamMeta = make(map[string]StreamMeta)
	} else if _, exists := m.streamMeta[key]; !exists && len(m.streamMeta) >= maxResolutionEntries {
		for k := range m.streamMeta {
			delete(m.streamMeta, k)
			break
		}
	}
	m.streamMeta[key] = current
	if label := FormatResolutionLabel(current.Width, current.Height); label != "" {
		m.storeResolutionLocked(key, label)
	}
}

// bumpThumbVerLocked advances the per-key version guarding disk-cache commits
// while bounding the counter map by entry count. A wholesale reset bumps
// thumbVerEpoch so an in-flight disk load holding a pre-reset version fails
// its epoch check and simply declines to commit (finishDiskThumbLoad
// re-verifies under m.mu); without the epoch, versions restarting at zero
// could alias an older observer's snapshot.
func (m *Manager) bumpThumbVerLocked(name string) {
	if m.thumbVer == nil {
		m.thumbVer = make(map[string]uint64)
	}
	if _, exists := m.thumbVer[name]; !exists && len(m.thumbVer) >= maxThumbVersionEntries {
		clear(m.thumbVer)
		m.thumbVerEpoch++
	}
	m.thumbVer[name]++
}

// markStaleLocked bounds the stale invalidation map against unbounded growth
// under playlist/URL churn. Eviction is purely in-memory: m.mu guards every
// render-path thumbnail lookup, so scanning cacheDir (os.ReadDir/os.Stat) here
// would stall the UI behind disk I/O. When the map reaches maxStaleEntries it
// first drops keys that can be neither displayed nor reloaded — no in-memory
// thumbnail and no file in the mirrored disk cache — then falls back to one
// arbitrary key.
func (m *Manager) markStaleLocked(key string) {
	if m.stale == nil {
		m.stale = make(map[string]struct{})
	}
	if _, exists := m.stale[key]; !exists && len(m.stale) >= maxStaleEntries {
		for k := range m.stale {
			if _, inMem := m.thumbs[k]; inMem {
				continue
			}
			if _, onDisk := m.diskKeys[thumbDiskName(k)]; onDisk {
				continue
			}
			delete(m.stale, k)
			if len(m.stale) < maxStaleEntries {
				break
			}
		}
		if len(m.stale) >= maxStaleEntries {
			for k := range m.stale {
				delete(m.stale, k)
				break
			}
		}
	}
	m.stale[key] = struct{}{}
}

// recordFailedLocked records a failed capture cooldown while pruning expired
// entries and capping total size to maxFailedEntries.
func (m *Manager) recordFailedLocked(key string, now time.Time) {
	if m.failedAt == nil {
		m.failedAt = make(map[string]time.Time)
	}
	if _, exists := m.failedAt[key]; !exists && len(m.failedAt) >= maxFailedEntries {
		for k, ts := range m.failedAt {
			if now.Sub(ts) >= thumbnailFailCooldown {
				delete(m.failedAt, k)
			}
		}
		if len(m.failedAt) >= maxFailedEntries {
			var oldestKey string
			var oldestAt time.Time
			for k, ts := range m.failedAt {
				if oldestKey == "" || ts.Before(oldestAt) {
					oldestKey = k
					oldestAt = ts
				}
			}
			if oldestKey != "" {
				delete(m.failedAt, oldestKey)
			}
		}
	}
	m.failedAt[key] = now
}

// storeLatencyLocked records a latency probe while pruning expired entries and
// capping total size to maxLatencyEntries.
func (m *Manager) storeLatencyLocked(key string, entry LatencyEntry) {
	if m.latencies == nil {
		m.latencies = make(map[string]LatencyEntry)
	}
	if _, exists := m.latencies[key]; !exists && len(m.latencies) >= maxLatencyEntries {
		now := time.Now()
		for k, e := range m.latencies {
			if now.Sub(e.ProbedAt) > latencyCacheTTL {
				delete(m.latencies, k)
			}
		}
		if len(m.latencies) >= maxLatencyEntries {
			var oldestKey string
			var oldestAt time.Time
			for k, e := range m.latencies {
				if oldestKey == "" || e.ProbedAt.Before(oldestAt) {
					oldestKey = k
					oldestAt = e.ProbedAt
				}
			}
			if oldestKey != "" {
				delete(m.latencies, oldestKey)
			}
		}
	}
	m.latencies[key] = entry
}

func (m *Manager) ensureLatencySemLocked() chan struct{} {
	if m.latencySem == nil {
		m.latencySem = make(chan struct{}, maxLatencyConcurrency)
	}
	return m.latencySem
}

// finishDiskThumbLoad publishes a decoded thumbnail or, for a failed warmup
// (nil img), removes its index entry. Either operation requires the same disk
// version the reader observed.
func (m *Manager) finishDiskThumbLoad(key string, img image.Image, path string, captured time.Time, snap thumbDiskSnapshot) (image.Image, bool) {
	if img != nil && m.testBeforeDiskCommit != nil {
		m.testBeforeDiskCommit()
	}
	m.diskMu.RLock()
	defer m.diskMu.RUnlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.diskSnapshotLocked(thumbDiskName(key)) != snap {
		return nil, false
	}
	if ct := m.thumbs[key]; ct != nil {
		// Another reader promoted this version while we were decoding.
		m.touchThumbLocked(ct)
		return ct.img, true
	}
	if img == nil {
		delete(m.diskKeys, thumbDiskName(key))
		return nil, true // A completed warmup verified the miss.
	}
	// A successful disk load proves the file exists, so record it in the mirror
	// even when the startup snapshot missed it (for example a file restored by
	// an external tool); later renders then keep the fast-path hit.
	if path != "" {
		m.addDiskKeyLocked(filepath.Base(path))
	}
	m.storeMemThumbLocked(key, img, captured, true)
	return img, true
}

// commitDiskThumbIfGen commits a captured frame with resolution metadata only.
// It keeps the older capture call shape working; callers that also parsed the
// frame rate use commitDiskThumbMetaIfGen.
func (m *Manager) commitDiskThumbIfGen(key string, img image.Image, tempPath string, width, height int, expectedGen uint64) (string, bool) {
	return m.commitDiskThumbMetaIfGen(key, img, tempPath, StreamMeta{Width: width, Height: height}, expectedGen, nil)
}

// commitDiskThumbMetaIfGen atomically publishes a captured frame and its
// dimensions/FPS metadata when the capture generation is still current.
func (m *Manager) commitDiskThumbMetaIfGen(key string, img image.Image, tempPath string, meta StreamMeta, expectedGen uint64, job *thumbJob) (string, bool) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	var finalPath string
	var maxFiles int
	var maxBytes int64
	committed := false
	commit := func(persist bool) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.gen != expectedGen || (job != nil && m.jobSupersededLocked(job)) {
			return nil
		}
		if persist && tempPath != "" && m.cacheDir != "" {
			dest := m.diskPath(key)
			if err := os.Rename(tempPath, dest); err != nil {
				return err
			}
			finalPath = dest
			m.addDiskKeyLocked(filepath.Base(dest))
			maxFiles, maxBytes = m.maxDiskFiles, m.maxDiskBytes
		}
		m.bumpThumbVerLocked(thumbDiskName(key))
		m.storeMemThumbLocked(key, img, time.Now(), false)
		m.storeStreamMetaLocked(key, meta)
		committed = true
		return nil
	}
	// A viewer or indexer can hold the old file briefly. Release the UI lock
	// between attempts and check the capture generation again on each retry.
	if err := winproc.RetrySharingViolation(func() error { return commit(true) }); err != nil {
		_ = commit(false)
	}
	if finalPath != "" {
		m.noteDiskCommitLocked(finalPath, maxFiles, maxBytes)
	} else if tempPath != "" {
		_ = winproc.RetrySharingViolation(func() error { return os.Remove(tempPath) })
	}
	return finalPath, committed
}

func (m *Manager) storeMemThumbLocked(key string, img image.Image, captured time.Time, fromDisk bool) {
	ct := m.thumbs[key]
	if ct != nil {
		m.memThumbBytes -= thumbEstimateBytes(ct.img)
	}
	estimatedBytes := thumbEstimateBytes(img)
	if estimatedBytes > maxMemoryThumbBytes {
		if ct != nil {
			m.unlinkThumbLocked(ct)
			delete(m.thumbs, key)
		}
		delete(m.capturedAt, key)
		return
	}
	if ct == nil {
		ct = &cachedThumb{key: key}
		m.thumbs[key] = ct
	}
	ct.img = img
	m.touchThumbLocked(ct)
	m.memThumbBytes += estimatedBytes
	if m.memThumbBytes < 0 {
		m.memThumbBytes = 0
	}
	if m.capturedAt == nil {
		m.capturedAt = make(map[string]time.Time)
	}
	if captured.IsZero() && !fromDisk {
		captured = time.Now()
	}
	m.capturedAt[key] = captured
	if !fromDisk {
		delete(m.stale, key)
	}
	delete(m.failedAt, key)
	// Evict the least recently accessed thumbnails until both the entry-count
	// bound and the decoded-byte budget hold. Tracking bytes as well as entries
	// keeps a few large cached images from holding far more memory than the
	// count bound implies.
	for len(m.thumbs) > maxMemoryThumbs || m.memThumbBytes > maxMemoryThumbBytes {
		oldest := m.oldestThumb
		m.unlinkThumbLocked(oldest)
		m.memThumbBytes -= thumbEstimateBytes(oldest.img)
		delete(m.thumbs, oldest.key)
		delete(m.capturedAt, oldest.key)
	}
	if m.memThumbBytes < 0 {
		m.memThumbBytes = 0
	}
}

// touchThumbLocked puts a new or recently used thumbnail at the newest end.
func (m *Manager) touchThumbLocked(ct *cachedThumb) {
	if m.newestThumb == ct {
		return
	}
	if ct.newer != nil {
		m.unlinkThumbLocked(ct)
	}
	ct.older = m.newestThumb
	if m.newestThumb == nil {
		m.oldestThumb = ct
	} else {
		m.newestThumb.newer = ct
	}
	m.newestThumb = ct
}

func (m *Manager) unlinkThumbLocked(ct *cachedThumb) {
	if ct.older == nil {
		m.oldestThumb = ct.newer
	} else {
		ct.older.newer = ct.newer
	}
	if ct.newer == nil {
		m.newestThumb = ct.older
	} else {
		ct.newer.older = ct.older
	}
	ct.older, ct.newer = nil, nil
}

func (m *Manager) clearMemThumbsLocked() {
	clear(m.thumbs)
	m.oldestThumb, m.newestThumb = nil, nil
	m.memThumbBytes = 0
	clear(m.capturedAt)
}

// thumbEstimateBytes estimates the decoded footprint of an in-memory
// thumbnail. PNG can decode to an 8-byte-per-pixel 16-bit RGBA image.
func thumbEstimateBytes(img image.Image) int64 {
	if img == nil {
		return 0
	}
	b := img.Bounds()
	pixels := int64(b.Dx()) * int64(b.Dy())
	if pixels <= 0 {
		return 1
	}
	switch img.(type) {
	case *image.RGBA64, *image.NRGBA64:
		return pixels*8 + 64
	default:
		return pixels*4 + 64
	}
}

// RequestThumbnail schedules an asynchronous FFmpeg single-frame grab if not cached or recently failed.
// Jobs go through a bounded FIFO queue (maxPendingThumbJobs) served by at most
// the configured concurrency, so bulk requests for thousands of channels never
// pile up blocked goroutines.
func (m *Manager) RequestThumbnail(parentCtx context.Context, req ThumbnailRequest, onDone func(ThumbnailResult)) {
	m.requestThumbnail(parentCtx, req, !req.Force, onDone)
}

// RequestRefresh schedules a background thumbnail re-capture for key without deleting or clearing
// the currently cached thumbnail until the new frame succeeds. onDone is invoked with key on success.
func (m *Manager) RequestRefresh(key, streamURL, ua string, headers map[string]string, client *http.Client, proxyURL string, disableSystemProxy, rtspTCP bool, onDone func(string)) {
	_ = client
	if key == "" || strings.TrimSpace(streamURL) == "" {
		return
	}
	var referer string
	var hdrs map[string]string
	if len(headers) > 0 {
		hdrs = make(map[string]string, len(headers))
		for k, v := range headers {
			if strings.EqualFold(k, "referer") {
				referer = v
				continue
			}
			hdrs[k] = v
		}
	}
	req := ThumbnailRequest{
		Key:                key,
		StreamURL:          streamURL,
		UserAgent:          ua,
		Referer:            referer,
		Headers:            hdrs,
		ProxyURL:           proxyURL,
		DisableSystemProxy: disableSystemProxy,
		RTSPOverTCP:        rtspTCP,
		Force:              true,
	}
	m.requestThumbnail(context.Background(), req, true, func(res ThumbnailResult) {
		if res.Err == nil && res.Image != nil && onDone != nil {
			onDone(res.Key)
		}
	})
}

// requestThumbnail enqueues a capture job under the manager's bounded pending
// queue. No per-request goroutine is created: scheduleLocked launches jobs only
// while a concurrency slot is free, so requesting thousands of channels costs
// at most maxPendingThumbJobs queued entries instead of thousands of blocked
// goroutines.
//
// Thumbnails already cached in memory are delivered immediately, and once the
// disk index is published a disk-cached thumbnail is promoted on a background
// worker instead of being read and decoded on the caller's thread, so a render
// pass requesting every visible channel never blocks on the filesystem and
// never spawns FFmpeg for an image the cache already holds.
func (m *Manager) requestThumbnail(parentCtx context.Context, req ThumbnailRequest, respectFailCooldown bool, onDone func(ThumbnailResult)) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if req.NoPreview || req.Key == "" || strings.TrimSpace(req.StreamURL) == "" {
		return
	}
	if !req.Force {
		if img, ok := m.GetMemoryThumbnail(req.Key); ok {
			if onDone != nil {
				onDone(ThumbnailResult{Key: req.Key, Image: img})
			}
			return
		}
		m.mu.Lock()
		indexReady := m.diskKeysReady.Load()
		name := thumbDiskName(req.Key)
		_, onDisk := m.diskKeys[name]
		snapshot := m.diskSnapshotLocked(name)
		m.mu.Unlock()
		if !indexReady || onDisk {
			req.Headers = maps.Clone(req.Headers) // the warmup can fall back to capture after return
			scheduled := m.startDiskWarmupForGen(req.Key, snapshot.gen, func(img image.Image, ok bool) {
				if !ok {
					return
				} // Queued work was discarded or superseded.
				if img != nil {
					if onDone != nil {
						onDone(ThumbnailResult{Key: req.Key, Image: img})
					}
					return
				}
				// A missing or corrupt file can trigger a capture only while
				// the key still refers to the configuration that requested it.
				m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, &snapshot, onDone)
			}, false)
			if scheduled {
				return
			}
			// Nothing was scheduled because either the image landed in memory
			// or a ClearCache/CancelAll bumped the generation between our
			// snapshot and startDiskWarmup. Deliver if in memory; otherwise only
			// fall back to capture if this snapshot is still current.
			if img, ok := m.GetMemoryThumbnail(req.Key); ok {
				if onDone != nil {
					onDone(ThumbnailResult{Key: req.Key, Image: img})
				}
				return
			}
			m.mu.Lock()
			absent := m.diskKeyKnownAbsentLocked(req.Key)
			m.mu.Unlock()
			if absent {
				m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, &snapshot, onDone)
			}
			return
		}
		m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, &snapshot, onDone)
		return
	}
	m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, nil, onDone)
}

// enqueueThumbCapture queues an FFmpeg capture, enforcing the disabled-preview
// state, failure cooldown, and duplicate suppression.
func (m *Manager) enqueueThumbCapture(parentCtx context.Context, req ThumbnailRequest, respectFailCooldown bool, snapshot *thumbDiskSnapshot, onDone func(ThumbnailResult)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if snapshot != nil && m.diskSnapshotLocked(thumbDiskName(req.Key)) != *snapshot {
		return
	}
	if m.concurrency <= 0 || parentCtx.Err() != nil {
		return
	}
	if respectFailCooldown {
		if tFail, ok := m.failedAt[req.Key]; ok {
			if time.Since(tFail) < thumbnailFailCooldown {
				return
			}
			delete(m.failedAt, req.Key)
		}
	}
	if running := m.inFlight[req.Key]; running != nil {
		if !m.jobSupersededLocked(running) {
			return
		}
		if idx := m.pendingIndexLocked(req.Key); idx >= 0 {
			job := m.newThumbJobLocked(req, parentCtx, onDone)
			m.pending[idx] = job
			m.inFlight[req.Key] = job
			m.scheduleLocked()
			return
		}
		// A canceled capture may still be exiting. Its worker retains its
		// concurrency slot but cannot publish over the replacement.
	}
	// Bounded queue: drop the oldest queued key when full so continuous
	// scrolling ends up with the newest visible channels queued.
	for len(m.pending) >= maxPendingThumbJobs {
		evicted := m.pending[0]
		m.pending[0] = nil
		m.pending = m.pending[1:]
		delete(m.inFlight, evicted.key)
	}
	job := m.newThumbJobLocked(req, parentCtx, onDone)
	m.inFlight[req.Key] = job
	m.pending = append(m.pending, job)
	m.scheduleLocked()
}

// RequestDiskWarmup promotes an on-disk cached thumbnail into the in-memory
// cache on a background worker and runs onDone once it is available through
// GetMemoryThumbnail. It performs no filesystem I/O on the caller's thread,
// never spawns FFmpeg, and returns false when nothing was scheduled because the
// thumbnail is already in memory, the disk index proves it is not cached, or no
// disk cache is configured. Concurrent requests for the same key share one
// worker, and the redraw wakeups are coalesced: a render pass may call this for
// the same pending card every frame without accumulating callbacks.
func (m *Manager) RequestDiskWarmup(key string, onDone func()) bool {
	if key == "" {
		return false
	}
	return m.startDiskWarmup(key, func(img image.Image, ok bool) {
		if ok && img != nil && onDone != nil {
			onDone()
		}
	}, true)
}

// startDiskWarmup enqueues at most one background promotion per key and
// registers done (when non-nil) to observe its outcome, replacing any callback
// of the same kind registered by an earlier request for this key.
// coalesceRedraw marks a render-path wakeup rather than a completion callback,
// so the two kinds never displace each other; each key keeps at most one of
// each. Callers must not hold m.mu.
func (m *Manager) startDiskWarmup(key string, done func(image.Image, bool), coalesceRedraw bool) bool {
	return m.startDiskWarmupInternal(key, false, 0, done, coalesceRedraw)
}

func (m *Manager) startDiskWarmupForGen(key string, expectedGen uint64, done func(image.Image, bool), coalesceRedraw bool) bool {
	return m.startDiskWarmupInternal(key, true, expectedGen, done, coalesceRedraw)
}

func (m *Manager) startDiskWarmupInternal(key string, checkGen bool, expectedGen uint64, done func(image.Image, bool), coalesceRedraw bool) bool {
	m.mu.Lock()
	if checkGen && m.gen != expectedGen {
		m.mu.Unlock()
		return false
	}
	if m.cacheDir == "" {
		m.mu.Unlock()
		return false
	}
	if _, inMem := m.thumbs[key]; inMem {
		m.mu.Unlock()
		return false
	}
	if m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		return false
	}
	curGen := m.gen
	// A running worker captured its generation when it started and refuses to
	// deliver under any other one, but it may still be reading the disk long
	// after a cancel/clear. A request made now must start a fresh promotion for
	// the current generation instead of attaching to (or waiting on) a job
	// whose outcome can only be "superseded"; the stale worker keeps its own
	// callbacks and reports the supersession when it finishes.
	if w, ok := m.warmups[key]; ok && !(w.started && w.gen != curGen) {
		if w.gen != curGen {
			// The queued job will now run under the current generation, so
			// callbacks retained from before the generation bump must not
			// inherit it: drop them and report the supersession to the old
			// completion waiter outside the lock.
			superseded := w.done
			w.redraw, w.redrawGen = nil, 0
			w.done, w.doneGen = nil, 0
			w.gen = curGen
			if coalesceRedraw {
				w.redraw, w.redrawGen = done, curGen
			} else {
				w.done, w.doneGen = done, curGen
			}
			m.mu.Unlock()
			if superseded != nil {
				superseded(nil, false)
			}
			return true
		}
		if coalesceRedraw {
			w.redraw, w.redrawGen = done, curGen
		} else {
			w.done, w.doneGen = done, curGen
		}
		m.mu.Unlock()
		return true
	}
	w := &thumbWarmup{gen: curGen}
	if coalesceRedraw {
		w.redraw, w.redrawGen = done, curGen
	} else {
		w.done, w.doneGen = done, curGen
	}
	if m.warmups == nil {
		m.warmups = make(map[string]*thumbWarmup)
	}
	m.warmups[key] = w
	var evicted *thumbWarmup
	for len(m.warmupQueue) >= maxQueuedWarmups {
		old, ok := m.popWarmupLocked()
		if !ok {
			break
		}
		if ow, ok := m.warmups[old]; ok && !ow.started {
			delete(m.warmups, old)
			evicted = ow
		}
	}
	m.warmupQueue = append(m.warmupQueue, key)
	m.pumpWarmupsLocked()
	m.mu.Unlock()
	if evicted != nil {
		evicted.notify(evicted.gen, nil, false)
	}
	return true
}

// popWarmupLocked removes and returns the oldest queued promotion key. Caller
// must hold m.mu.
func (m *Manager) popWarmupLocked() (string, bool) {
	if len(m.warmupQueue) == 0 {
		return "", false
	}
	key := m.warmupQueue[0]
	m.warmupQueue[0] = ""
	m.warmupQueue = m.warmupQueue[1:]
	if len(m.warmupQueue) == 0 {
		m.warmupQueue = nil
	}
	return key, true
}

// pumpWarmupsLocked starts queued promotions while a worker slot is free.
// Caller must hold m.mu. Every worker releases its slot and pumps again before
// returning, so queued keys keep flowing without ever exceeding
// maxWarmupWorkers concurrent disk reads.
func (m *Manager) pumpWarmupsLocked() {
	for m.warmupActive < maxWarmupWorkers {
		key, ok := m.popWarmupLocked()
		if !ok {
			return
		}
		w, ok := m.warmups[key]
		if !ok {
			continue
		}
		w.started = true
		m.warmupActive++
		go m.runDiskWarmupJob(key, w, w.gen)
	}
}

// invalidateStaleWarmupsLocked drops queued promotions that belong to a
// superseded generation and returns their completion callbacks so the caller
// can report the supersession after releasing mu. Starting such a job would
// only occupy a worker slot to discover the generation moved on, and its
// callbacks must never be handed an image loaded for newer state. Started
// workers are left alone: they observe the generation change themselves and
// deliver (nil, false). Caller must hold m.mu.
func (m *Manager) invalidateStaleWarmupsLocked() []func(image.Image, bool) {
	if len(m.warmups) == 0 {
		return nil
	}
	curGen := m.gen
	var stale []func(image.Image, bool)
	if len(m.warmupQueue) > 0 {
		kept := make([]string, 0, len(m.warmupQueue))
		for _, key := range m.warmupQueue {
			w, ok := m.warmups[key]
			if !ok || w.started || w.gen == curGen {
				kept = append(kept, key)
				continue
			}
			delete(m.warmups, key)
			if w.done != nil && w.doneGen != curGen {
				stale = append(stale, w.done)
			}
		}
		if len(kept) == 0 {
			m.warmupQueue = nil
		} else {
			m.warmupQueue = kept
		}
	}
	// Defensive: an unstarted entry missing from the queue would otherwise
	// linger forever because pumpWarmupsLocked only pops from the queue.
	for key, w := range m.warmups {
		if w.started || w.gen == curGen {
			continue
		}
		delete(m.warmups, key)
		if w.done != nil && w.doneGen != curGen {
			stale = append(stale, w.done)
		}
	}
	return stale
}

// runDiskWarmup loads one disk-cached thumbnail on a bounded worker. It is the
// entry point for callers that are not draining the queue and delegates to
// runDiskWarmupJob with no queued entry of its own.
func (m *Manager) runDiskWarmup(key string, gen uint64) {
	m.runDiskWarmupJob(key, nil, gen)
}

// runDiskWarmupJob loads one disk-cached thumbnail on a bounded worker and
// notifies the coalesced callbacks. The generation captured when the promotion
// was requested is validated before the disk is read, before the image may be
// published into the memory cache, and before a wakeup fires: a promotion
// queued before a cancel or memory-pressure clear must never restore an
// evicted thumbnail to the memory cache. A missing or corrupt file is removed
// from the disk mirror only when the read still refers to the current version.
//
// job is the thumbWarmup the worker was started for. When the entry was
// replaced by a newer promotion for the same key after a generation bump, the
// stale worker must leave the replacement in m.warmups and deliver only to its
// own callbacks; deleting by key alone would strand the replacement's waiters.
//
// The callbacks run with no lock held: they are external UI code that may call
// CancelAll, ClearCache or HandleMemoryPressure synchronously, and holding any
// lock across them would deadlock. Nothing is lost by releasing mu first:
// finishDiskThumbLoad already refused to publish the image under a stale
// generation, so a clear that bumped the generation can never be undone by this
// delivery. A delivery that was already past its generation check may still be
// handed to its callback after the clear returned; the UI-side bitmap cache
// guards against showing it with its own generation counter.
func (m *Manager) runDiskWarmupJob(key string, job *thumbWarmup, gen uint64) {
	if m.testWarmupBeforeLoad != nil {
		m.testWarmupBeforeLoad()
	}
	img, ok := m.loadDiskThumbIfGen(key, gen)

	m.mu.Lock()
	current := m.gen == gen
	w := job
	if w == nil {
		w = m.warmups[key]
	}
	if w != nil && m.warmups[key] == w {
		delete(m.warmups, key)
	}
	if m.warmupActive > 0 {
		m.warmupActive--
	}
	m.pumpWarmupsLocked()
	beforeDeliver := m.testWarmupBeforeDeliver
	m.mu.Unlock()

	if w != nil {
		if !current {
			img, ok = nil, false
		}
		if beforeDeliver != nil {
			beforeDeliver()
		}
		w.notify(gen, img, ok)
	}
}

// loadDiskThumbIfGen is GetThumbnail restricted to one capture generation: it
// refuses to read the disk or publish into the memory cache once the manager
// generation has moved on, so a background promotion cannot resurrect
// thumbnails that a cancel or clear just evicted. The caller passes the
// generation captured when the promotion was requested. A true result with
// a nil image is a verified miss; false means the lookup was inconclusive.
func (m *Manager) loadDiskThumbIfGen(key string, gen uint64) (image.Image, bool) {
	m.diskMu.RLock()
	m.mu.Lock()
	if m.gen != gen {
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return nil, false
	}
	if ct, ok := m.thumbs[key]; ok {
		m.touchThumbLocked(ct)
		img := ct.img
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return img, true
	}
	if m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return nil, true
	}
	snap := m.diskSnapshotLocked(thumbDiskName(key))
	m.mu.Unlock()

	p := m.diskPath(key)
	raw, fi, err := readBoundedRegularFileWithInfo(p, maxThumbFileBytes)
	m.diskMu.RUnlock()
	if err != nil && !os.IsNotExist(err) && !errors.Is(err, errFileTooLarge) && !errors.Is(err, errFileNotRegular) {
		return nil, false
	}
	if err != nil || len(raw) == 0 {
		return m.finishDiskThumbLoad(key, nil, p, time.Time{}, snap)
	}
	img, err := decodeBoundedThumb(raw)
	if err != nil {
		return m.finishDiskThumbLoad(key, nil, p, time.Time{}, snap)
	}
	return m.finishDiskThumbLoad(key, img, p, fi.ModTime(), snap)
}

// newThumbJobLocked snapshots the manager state a queued capture needs to run.
// Caller must hold m.mu.
func (m *Manager) newThumbJobLocked(req ThumbnailRequest, parentCtx context.Context, onDone func(ThumbnailResult)) *thumbJob {
	req.Headers = maps.Clone(req.Headers)
	return &thumbJob{
		key:        req.Key,
		req:        req,
		parentCtx:  parentCtx,
		mgrCtx:     m.ensureRunCtxLocked(),
		timeout:    m.timeout,
		ffmpegPath: m.ffmpegPath,
		gen:        m.gen,
		onDone:     onDone,
	}
}

// pendingIndexLocked returns the index of the queued (not yet running) job for
// key, or -1 when the key has no queued entry. Caller must hold m.mu.
func (m *Manager) pendingIndexLocked(key string) int {
	for i, job := range m.pending {
		if job != nil && job.key == key {
			return i
		}
	}
	return -1
}

func (m *Manager) jobSupersededLocked(job *thumbJob) bool {
	return m.inFlight[job.key] != job || job.gen != m.gen || job.parentCtx.Err() != nil || job.mgrCtx.Err() != nil
}

// All callers advance the generation first. Detach its workers so they no
// longer block fresh requests, even while their subprocesses are exiting.
func (m *Manager) clearPendingLocked() {
	clear(m.inFlight)
	clear(m.latInFlight)
	m.latPending = nil
	clear(m.pending)
	m.pending = m.pending[:0]
}

// scheduleLocked launches queued jobs while a concurrency slot is free. Every
// launch decision is made under m.mu against the live concurrency/activeCount/
// generation state, so lowering the limit, disabling previews, or a cancel
// takes effect immediately for jobs that were already queued.
func (m *Manager) scheduleLocked() {
	for m.concurrency > 0 && m.activeCount < m.concurrency && len(m.pending) > 0 {
		job := m.pending[0]
		m.pending[0] = nil
		m.pending = m.pending[1:]
		if m.jobSupersededLocked(job) {
			if m.inFlight[job.key] == job {
				delete(m.inFlight, job.key)
			}
			continue
		}
		m.activeCount++
		go m.runThumbJob(job)
	}
}

// runThumbJob executes one scheduled thumbnail capture. It holds a concurrency
// slot for its whole lifetime and only then schedules the next queued job, so
// no more than m.concurrency FFmpeg processes can ever run at once.
func (m *Manager) runThumbJob(job *thumbJob) {
	defer func() {
		m.mu.Lock()
		if m.activeCount > 0 {
			m.activeCount--
		}
		if m.inFlight[job.key] == job {
			delete(m.inFlight, job.key)
		}
		m.scheduleLocked()
		m.mu.Unlock()
	}()

	// Re-check launcher state under m.mu: a Configure/cancel that landed
	// between scheduling and this goroutine starting must never let the job
	// spawn FFmpeg.
	m.mu.Lock()
	if m.concurrency <= 0 || m.jobSupersededLocked(job) {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(job.parentCtx, job.timeout)
	stopMgrCancel := context.AfterFunc(job.mgrCtx, cancel)
	m.activeRun[job] = cancel
	m.mu.Unlock()
	defer func() {
		stopMgrCancel()
		cancel()
		m.mu.Lock()
		delete(m.activeRun, job)
		m.mu.Unlock()
	}()

	img, tempPath, meta, err := m.grabFrameSyncWithRes(ctx, job.ffmpegPath, job.req)
	if err != nil {
		if tempPath != "" {
			_ = os.Remove(tempPath)
		}
		m.mu.Lock()
		if m.jobSupersededLocked(job) {
			m.mu.Unlock()
			return
		}
		m.recordFailedLocked(job.key, time.Now())
		m.mu.Unlock()
		if job.onDone != nil {
			job.onDone(ThumbnailResult{Key: job.key, Err: err})
		}
		return
	}
	finalPath, ok := m.commitDiskThumbMetaIfGen(job.key, img, tempPath, meta, job.gen, job)
	if !ok {
		return
	}
	if job.onDone != nil {
		job.onDone(ThumbnailResult{Key: job.key, Image: img, Path: finalPath})
	}
}

func (m *Manager) grabFrameSync(ctx context.Context, ffmpegOverride string, req ThumbnailRequest) (image.Image, string, error) {
	img, output, meta, err := m.grabFrameSyncWithRes(ctx, ffmpegOverride, req)
	if err == nil && req.Key != "" {
		m.SetStreamMeta(req.Key, meta.Width, meta.Height, meta.FPS)
	}
	return img, output, err
}

func (m *Manager) grabFrameSyncWithRes(ctx context.Context, ffmpegOverride string, req ThumbnailRequest) (image.Image, string, StreamMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateFFmpegMediaInput(req.StreamURL); err != nil {
		return nil, "", StreamMeta{}, fmt.Errorf("预览输入无效：%w", err)
	}
	ff := FindFFmpeg(ffmpegOverride)
	if ff == "" {
		return nil, "", StreamMeta{}, errors.New("未找到 ffmpeg，无法抓取预览图")
	}
	lowerURL := strings.ToLower(strings.TrimSpace(req.StreamURL))
	isHTTP := strings.HasPrefix(lowerURL, "http://") || strings.HasPrefix(lowerURL, "https://")
	opts := source.SameOriginProxyOptions{
		UserAgent: req.UserAgent, Referer: req.Referer, Headers: req.Headers,
		ProxyURL: req.ProxyURL, DisableSystemProxy: req.DisableSystemProxy,
	}
	useProxyUpstream := isHTTP && thumbnailHTTPInputNeedsProxy(req)
	if useProxyUpstream {
		// Requests initially routed through the loopback proxy fail closed on a
		// malformed field. The direct FFmpeg path sanitizes each field at the
		// argv construction site instead (see writePreviewHeaderBlock and
		// previewUserAgent): an unusable entry is dropped or falls back, so one
		// bad header from playlist metadata cannot abort an otherwise usable
		// thumbnail grab.
		if err := opts.ValidateHeaders(); err != nil {
			return nil, "", StreamMeta{}, fmt.Errorf("预览请求配置无效：%w", err)
		}
	}
	// The proxy replays the configured fields itself, so it gets the same
	// normalization the direct argv path applies field by field. This drops
	// fields a Connection header nominated as hop-by-hop for this hop (which
	// ApplyHeaders cannot know about), and it lets a direct grab that discarded
	// a malformed field retry through the proxy with those sanitized fields
	// instead of failing at proxy startup.
	proxyOpts := previewProxyOptions(opts)
	img, output, meta, err := m.grabFrame(ctx, ff, req, proxyOpts, isHTTP, useProxyUpstream)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && ctx.Err() == nil && errors.As(err, &exitErr) {
		// The proxy can recover playlists on any path that reject FFmpeg's initial Range.
		return m.grabFrame(ctx, ff, req, proxyOpts, true, true)
	}
	return img, output, meta, err
}

func thumbnailHTTPInputNeedsProxy(req ThumbnailRequest) bool {
	u, err := url.Parse(strings.TrimSpace(req.StreamURL))
	return err != nil || u.Hostname() == "" || u.User != nil ||
		!source.IsRestrictedMediaHost(u.Hostname()) || source.HasCredentialHeaders(req.Headers) ||
		strings.TrimSpace(req.Referer) != ""
}

// boundedStderrWriter is an io.Writer for FFmpeg stderr that retains a prefix
// and a rolling tail bounded by maxStderrBytes in total. The prefix keeps the
// "Input #0 ... Stream #0:0: Video ... 1920x1080" lines needed by resolution
// parsing; the tail keeps the final error lines summarized on failure.
type boundedStderrWriter struct {
	head      bytes.Buffer
	tail      []byte
	headLimit int
	tailLimit int
	written   int64
}

func newBoundedStderrWriter() *boundedStderrWriter {
	head := maxStderrBytes / 2
	tail := maxStderrBytes - head - len(stderrTruncationMarker)
	return &boundedStderrWriter{headLimit: head, tailLimit: tail}
}

func (w *boundedStderrWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	w.written += int64(n)
	if room := w.headLimit - w.head.Len(); room > 0 {
		take := min(room, len(p))
		_, _ = w.head.Write(p[:take])
		p = p[take:]
	}
	if len(p) == 0 {
		return n, nil
	}
	w.tail = append(w.tail, p...)
	if over := len(w.tail) - w.tailLimit; over > 0 {
		copy(w.tail, w.tail[over:])
		w.tail = w.tail[:w.tailLimit]
	}
	return n, nil
}

// truncated reports whether any bytes were dropped.
func (w *boundedStderrWriter) truncated() bool {
	return w.written > int64(w.head.Len()+len(w.tail))
}

// String returns the retained stderr, with a marker line between the prefix
// and the tail when content was dropped.
func (w *boundedStderrWriter) String() string {
	if !w.truncated() {
		return w.head.String() + string(w.tail)
	}
	return w.head.String() + stderrTruncationMarker + string(w.tail)
}

func (m *Manager) grabFrame(ctx context.Context, ff string, req ThumbnailRequest, proxyOpts source.SameOriginProxyOptions, isHTTP, useProxyUpstream bool) (image.Image, string, StreamMeta, error) {
	tempDir := ""
	pattern := "kankan-thumb-*.jpg"
	if m.cacheDir != "" {
		tempDir = m.cacheDir
		pattern = ".tmp-*.jpg"
	}
	f, err := os.CreateTemp(tempDir, pattern)
	if err != nil {
		return nil, "", StreamMeta{}, err
	}
	outPath := f.Name()
	_ = f.Close()
	keepOut := false
	defer func() {
		if !keepOut {
			_ = os.Remove(outPath)
		}
	}()

	args := []string{"-y", "-hide_banner", "-nostats", "-loglevel", "info"}
	inputTarget, err := previewNormalizedMediaInput(req.StreamURL)
	if err != nil {
		return nil, "", StreamMeta{}, fmt.Errorf("预览输入无效：%w", err)
	}
	lowerURL := strings.ToLower(strings.TrimSpace(req.StreamURL))
	isRTSP := strings.HasPrefix(lowerURL, "rtsp://") || strings.HasPrefix(lowerURL, "rtsps://")
	// The classification follows the normalized value: a "file:" URL is local
	// however it was spelled, and no pseudo-protocol can look remote or local
	// contrary to what FFmpeg will actually resolve.
	isLocal := isLocalMediaInput(inputTarget)
	if p := strings.TrimSpace(req.ProxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return nil, "", StreamMeta{}, fmt.Errorf("预览代理配置无效：%w", pErr)
		}
		return nil, "", StreamMeta{}, errors.New("预览抓取暂不支持通过代理访问非 HTTP/HTTPS 协议流")
	}

	if useProxyUpstream {
		localURL, stopProxy, pErr := source.StartSameOriginHTTPProxyWithOptions(ctx, req.StreamURL, proxyOpts)
		if pErr != nil {
			return nil, "", StreamMeta{}, fmt.Errorf("启动同源预览代理失败：%w", pErr)
		}
		defer stopProxy()
		inputTarget = localURL
	}
	// Belt-and-suspenders: the raw URL was validated above, and normalization
	// can only produce slash-, backslash-, or drive-prefixed paths, but the argv
	// construction site itself carries the invariant for the proxy URL too.
	if err := validateFFmpegMediaInput(inputTarget); err != nil {
		return nil, "", StreamMeta{}, fmt.Errorf("预览输入无效：%w", err)
	}

	// Thumbnail grabs always use RTSP interleaved TCP (APTV Ch. 7.5 L1515 &
	// Ch. 12.3 ACThumbnailGenerator): UDP RTP is unreliable across NAT and
	// loses the first frames before the single-frame grab can decode them, so
	// the per-request RTSPOverTCP preference does not apply here.
	if isRTSP {
		args = append(args, "-rtsp_transport", "tcp")
	}
	if isHTTP {
		if dl, ok := ctx.Deadline(); ok {
			us := time.Until(dl).Microseconds()
			if us > 0 {
				args = append(args, "-rw_timeout", strconv.FormatInt(us, 10))
			}
		}
		if !useProxyUpstream {
			// The header map can carry the channel's own User-Agent (an M3U
			// http-header entry). It takes precedence over the dedicated
			// field; previewProxyOptions resolves the same value for the
			// proxied path, and a Connection nomination suppresses the
			// argument entirely.
			if ua, sendUA := previewUserAgent(req.Headers, req.UserAgent); sendUA {
				args = append(args, "-user_agent", ua)
			}
			var hdrBuf strings.Builder
			writePreviewHeaderBlock(&hdrBuf, req.Headers)
			if hdrBuf.Len() > 0 {
				args = append(args, "-headers", hdrBuf.String())
			}
		}
	}
	// Network/live inputs: cap probing so a single-frame grab returns quickly
	// instead of analyzing the whole stream first. Local files keep FFmpeg's
	// defaults so format/stream detection stays exact.
	if !isLocal {
		args = append(args, "-probesize", "512k", "-analyzeduration", "1000000")
	}
	// Pass the input protocol allowlist before -i so remote playlists cannot
	// open file, pipe, or other excluded protocols.
	args = append(args,
		"-protocol_whitelist", previewProtocolWhitelistFor(isLocal),
		"-i", inputTarget,
		"-frames:v", "1",
		"-vf", "scale=360:-2",
		"-q:v", "4",
		"-update", "1", // image2 must treat % in the cache directory literally.
		outPath,
	)

	cmd := exec.CommandContext(ctx, ff, args...)
	configureSubprocess(cmd)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), req.StreamURL, req.ProxyURL, isHTTP, req.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return nil, "", StreamMeta{}, fmt.Errorf("预览代理配置无效：%w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env

	stderr := newBoundedStderrWriter()
	cmd.Stderr = stderr
	if err := winproc.RunInProcessGroup(cmd); err != nil {
		msg := summarizeFFmpegError(stderr.String())
		if msg != "" {
			return nil, "", StreamMeta{}, fmt.Errorf("ffmpeg 抓帧失败：%s (%w)", msg, err)
		}
		return nil, "", StreamMeta{}, fmt.Errorf("ffmpeg 抓帧失败：%w", err)
	}
	raw, err := readBoundedRegularFile(outPath, maxThumbFileBytes)
	if err != nil {
		if errors.Is(err, errFileTooLarge) {
			return nil, "", StreamMeta{}, fmt.Errorf("解码预览图失败：预览图文件过大（%w）", err)
		}
		return nil, "", StreamMeta{}, errors.New("预览图生成为空")
	}
	if len(raw) == 0 {
		return nil, "", StreamMeta{}, errors.New("预览图生成为空")
	}
	img, err := decodeBoundedThumb(raw)
	if err != nil {
		return nil, "", StreamMeta{}, fmt.Errorf("解码预览图失败：%w", err)
	}
	width, height, fps := parseFFmpegVideoStreamMeta(stderr.String())
	if (width <= 0 || height <= 0) && img != nil && img.Bounds().Dx() > 360 {
		width, height = img.Bounds().Dx(), img.Bounds().Dy()
	}
	keepOut = true
	return img, outPath, StreamMeta{Width: width, Height: height, FPS: fps}, nil
}

// parseFFmpegVideoResolution extracts the selected input video stream dimensions (WxH) from FFmpeg stderr.
func parseFFmpegVideoResolution(stderr string) (int, int) {
	width, height, _ := parseFFmpegVideoStreamMeta(stderr)
	return width, height
}

// parseFFmpegVideoStreamMeta extracts the selected input video stream dimensions
// and frame rate from FFmpeg stderr. It parses all input video streams keyed by
// stream ID (e.g. "0:0", "0:1") while ignoring Output # sections, then consults
// Stream mapping: to return the metadata of the stream FFmpeg actually selected
// for capture, falling back to the first input video stream only when no mapping
// line is found. The frame rate comes from the same "..., 1920x1080, 50 fps"
// field, so the FPS badge never needs a second FFmpeg probe.
func parseFFmpegVideoStreamMeta(stderr string) (int, int, float64) {
	type videoMeta struct {
		w, h int
		fps  float64
	}
	const (
		sectionInput = iota
		sectionMapping
		sectionOutput
	)
	section := sectionInput
	videoDims := make(map[string]videoMeta)
	var firstDim videoMeta
	var mappedPrimaryID, mappedFilterID string

	for _, line := range strings.Split(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Input #") {
			section = sectionInput
			continue
		}
		if strings.HasPrefix(trimmed, "Output #") {
			section = sectionOutput
			continue
		}
		if strings.HasPrefix(trimmed, "Stream mapping:") {
			section = sectionMapping
			continue
		}
		switch section {
		case sectionInput:
			if !strings.Contains(trimmed, "Stream #") {
				continue
			}
			idx := strings.Index(trimmed, "Video:")
			if idx < 0 {
				continue
			}
			rest := trimmed[idx+len("Video:"):]
			w, h, ok := parseVideoDimensions(rest)
			if !ok {
				continue
			}
			meta := videoMeta{w: w, h: h, fps: parseVideoFrameRate(rest)}
			if firstDim.w == 0 {
				firstDim = meta
			}
			if streamID, hasID := extractFFmpegStreamID(trimmed[:idx]); hasID {
				if _, exists := videoDims[streamID]; !exists {
					videoDims[streamID] = meta
				}
			}
		case sectionMapping:
			lhs, rhs, ok := strings.Cut(trimmed, "->")
			if !ok {
				if strings.HasPrefix(trimmed, "Press ") || strings.HasPrefix(trimmed, "[") {
					section = sectionOutput
				}
				continue
			}
			srcID, hasSrc := extractFFmpegStreamID(lhs)
			if !hasSrc {
				continue
			}
			if _, isVideo := videoDims[srcID]; !isVideo {
				continue
			}
			if mappingTargetsPrimaryOutput(rhs) {
				if mappedPrimaryID == "" {
					mappedPrimaryID = srcID
				}
			} else if mappedFilterID == "" {
				mappedFilterID = srcID
			}
		}
	}

	selected := firstDim
	if mappedPrimaryID != "" {
		selected = videoDims[mappedPrimaryID]
	} else if mappedFilterID != "" {
		selected = videoDims[mappedFilterID]
	}
	if selected.fps <= 0 {
		selected.fps = firstDim.fps
	}
	return selected.w, selected.h, selected.fps
}

// parseVideoFrameRate reads the frame rate from the comma-separated fields after
// "Video:", preferring the display rate ("50 fps", also printed as
// "25 fps (default)") and falling back to the base rate ("25 tbr").
func parseVideoFrameRate(rest string) float64 {
	fpsRate, tbrRate := 0.0, 0.0
	for _, part := range strings.Split(rest, ",") {
		field := strings.TrimSpace(part)
		if field == "" {
			continue
		}
		if fpsRate == 0 {
			if rate, ok := frameRateField(field, "fps"); ok {
				fpsRate = rate
				continue
			}
		}
		if tbrRate == 0 {
			if rate, ok := frameRateField(field, "tbr"); ok {
				tbrRate = rate
			}
		}
	}
	if fpsRate > 0 {
		return fpsRate
	}
	return tbrRate
}

// frameRateField parses one "<num> <unit>" ffmpeg field such as "50 fps" or
// "29.97 fps (default)".
func frameRateField(field, unit string) (float64, bool) {
	idx := strings.Index(field, unit)
	if idx <= 0 {
		return 0, false
	}
	number := strings.TrimSpace(field[:idx])
	if space := strings.LastIndexAny(number, " \t"); space >= 0 {
		number = strings.TrimSpace(number[space+1:])
	}
	if number == "" {
		return 0, false
	}
	rate, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return 0, false
	}
	if !(rate > 0) || rate > 1000 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0, false
	}
	return rate, true
}

func parseVideoDimensions(rest string) (int, int, bool) {
	for _, part := range strings.Split(rest, ",") {
		field := strings.TrimSpace(part)
		if field == "" {
			continue
		}
		if sp := strings.IndexAny(field, " \t[("); sp >= 0 {
			field = field[:sp]
		}
		if w, h, ok := parseWxH(field); ok {
			return w, h, true
		}
	}
	return 0, 0, false
}

func extractFFmpegStreamID(s string) (string, bool) {
	idx := strings.Index(s, "Stream #")
	if idx < 0 {
		return "", false
	}
	rest := s[idx+len("Stream #"):]
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(rest) || rest[i] != ':' {
		return "", false
	}
	j := i + 1
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	if j == i+1 {
		return "", false
	}
	return rest[:j], true
}

func mappingTargetsPrimaryOutput(rhs string) bool {
	trimmed := strings.TrimSpace(rhs)
	trimmed = strings.TrimPrefix(trimmed, "Stream ")
	if !strings.HasPrefix(trimmed, "#0:0") {
		return false
	}
	if len(trimmed) == len("#0:0") {
		return true
	}
	next := trimmed[len("#0:0")]
	return (next < '0' || next > '9') && next != ':'
}

func parseWxH(token string) (int, int, bool) {
	x := strings.IndexByte(token, 'x')
	if x <= 0 || x >= len(token)-1 {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(token[:x])
	h, err2 := strconv.Atoi(token[x+1:])
	if err1 != nil || err2 != nil || w < 16 || h < 16 || w > 16384 || h > 16384 {
		return 0, 0, false
	}
	return w, h, true
}

var (
	// Match the scheme and authority separator in literal or escaped form.
	ffmpegDiagnosticURL   = regexp.MustCompile(`(?i)((?:[a-z]|%[0-9a-f]{2})(?:[a-z0-9+.-]|%[0-9a-f]{2})*)(?::|%3a)(?:/|%2f){2}`)
	ffmpegDiagnosticQuery = regexp.MustCompile(`[?&;][a-zA-Z0-9_.+%~-]+=`)
)

func diagnosticURLEnd(line string, start, nextStart int) int {
	const openers = `'"[(<`
	const closers = `'"])>`
	var closer byte
	if start > 0 {
		if wrapper := strings.IndexByte(openers, line[start-1]); wrapper >= 0 {
			closer = closers[wrapper]
		}
	}

	for pos := start; ; {
		end := len(line)
		if space := strings.IndexFunc(line[pos:], unicode.IsSpace); space >= 0 {
			end = pos + space
		}
		if closer == 0 {
			return end
		}

		// Keep the closing wrapper in the diagnostic while consuming
		// punctuation inside the URL, including IPv6 authority brackets.
		if nextStart > pos && nextStart < end && strings.IndexByte(openers, line[nextStart-1]) >= 0 {
			beforeNext := strings.TrimRight(line[pos:nextStart-1], ",;:")
			if len(beforeNext) > 0 && beforeNext[len(beforeNext)-1] == closer {
				return pos + len(beforeNext) - 1
			}
		}
		trimmed := strings.TrimRight(line[pos:end], ".,:;!?")
		if len(trimmed) > 0 && trimmed[len(trimmed)-1] == closer {
			return pos + len(trimmed) - 1
		}
		if end == len(line) || (closer != '\'' && closer != '"') {
			return end
		}
		// FFmpeg can quote malformed URLs containing raw whitespace.
		_, width := utf8.DecodeRuneInString(line[end:])
		pos = end + width
	}
}

// redactDiagnosticURL keeps "scheme://host" only from a URL found in FFmpeg
// stderr. That drops userinfo (RTSP/RTMP credentials), path segments that can
// carry credentials (Xtream's /live/<user>/<pass>/...), query tokens and the
// fragment, while keeping the diagnostic useful. A URL url.Parse cannot make
// sense of is replaced with a plain marker.
func redactDiagnosticURL(raw string) string {
	prefix := ffmpegDiagnosticURL.FindStringSubmatchIndex(raw)
	if prefix == nil || prefix[0] != 0 {
		return "[URL]"
	}
	scheme, err := url.PathUnescape(raw[:prefix[3]])
	if err != nil {
		return "[URL]"
	}
	authorityAndTail := raw[prefix[1]:]
	// Decode a fully escaped URL as a unit. Literal delimiters indicate a
	// URL whose existing percent escapes must retain their original meaning.
	if strings.EqualFold(raw[prefix[3]:prefix[1]], "%3a%2f%2f") &&
		!strings.ContainsAny(authorityAndTail, "/?#@") {
		authorityAndTail, err = url.PathUnescape(authorityAndTail)
		if err != nil {
			return "[URL]"
		}
	}
	u, err := url.Parse(scheme + "://" + authorityAndTail)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return "[URL]"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

func summarizeFFmpegError(stderr string) string {
	if _, tail, truncated := strings.Cut(stderr, stderrTruncationMarker); truncated {
		// The start of the retained tail can be the middle of a credential.
		_, stderr, _ = strings.Cut(tail, "\n")
	}
	lines := strings.Split(stderr, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || (strings.Contains(line, "Opening ") && strings.HasSuffix(line, " for reading")) {
			continue
		}
		if matches := ffmpegDiagnosticURL.FindAllStringIndex(line, -1); matches != nil {
			var b strings.Builder
			prev := 0
			for i, match := range matches {
				start := match[0]
				if start < prev {
					continue
				}
				nextStart := len(line)
				if i+1 < len(matches) {
					nextStart = matches[i+1][0]
				}
				end := diagnosticURLEnd(line, start, nextStart)
				b.WriteString(line[prev:start])
				b.WriteString(redactDiagnosticURL(line[start:end]))
				prev = end
			}
			b.WriteString(line[prev:])
			line = b.String()
		}
		if loc := ffmpegDiagnosticQuery.FindStringIndex(line); loc != nil {
			line = line[:loc[1]] + "***"
		}
		return line
	}
	return ""
}

// CancelAll cancels all currently running AND queued thumbnail/latency sessions (e.g. on memory warning or config switch).
func (m *Manager) CancelAll() {
	m.mu.Lock()
	m.gen++
	m.clearPendingLocked()
	staleWarmups := m.invalidateStaleWarmupsLocked()
	oldCancel := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels = append(cancels, fn)
	}
	m.mu.Unlock()
	for _, cb := range staleWarmups {
		cb(nil, false)
	}
	if oldCancel != nil {
		oldCancel()
	}
	for _, fn := range cancels {
		fn()
	}
}

// HandleMemoryPressure reacts to a low-memory condition (APTV Ch. 1.1): it
// cancels every in-flight thumbnail capture job, drops every queued job so
// none can start afterwards, evicts the decoded in-memory thumbnail cache,
// and leaves the on-disk cache untouched so thumbnails can be reloaded lazily
// later. A fresh run context is installed so previews resume on demand. It
// returns the number of cancelled jobs (running plus queued) plus the number
// of evicted in-memory entries.
func (m *Manager) HandleMemoryPressure() int {
	m.mu.Lock()
	// Bump the generation so in-flight jobs abort and their disk commits are
	// rejected; disk cache files are not removed.
	m.gen++
	cancelled := len(m.inFlight)
	m.clearPendingLocked()
	staleWarmups := m.invalidateStaleWarmupsLocked()
	oldCancel := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels = append(cancels, fn)
	}
	evicted := len(m.thumbs)
	m.clearMemThumbsLocked()
	// The version-map epoch bump makes any disk load snapshotted before this
	// point decline to commit into the now-empty memory cache.
	clear(m.thumbVer)
	m.thumbVerEpoch++
	m.mu.Unlock()

	for _, cb := range staleWarmups {
		cb(nil, false)
	}
	if oldCancel != nil {
		oldCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	return cancelled + evicted
}

// GetLatency returns a cached latency probe if fresh.
func (m *Manager) GetLatency(key string) (LatencyEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getLatencyLocked(key)
}

func (m *Manager) getLatencyLocked(key string) (LatencyEntry, bool) {
	e, ok := m.latencies[key]
	if !ok {
		return LatencyEntry{}, false
	}
	if time.Since(e.ProbedAt) > latencyCacheTTL {
		delete(m.latencies, key)
		return LatencyEntry{}, false
	}
	return e, true
}

const maxPendingLatencyProbes = 4096

type latencyProbeJob struct {
	key, streamURL, ua string
	headers            map[string]string
	client             *http.Client
	parentCtx          context.Context
	onDone             func(LatencyEntry)
	cancel             context.CancelFunc // set only for active probes, under Manager.mu
}

// RequestLatency measures stream connect/response latency asynchronously (ms) for showDelay badges.
func (m *Manager) RequestLatency(parentCtx context.Context, client *http.Client, key, streamURL, ua string, headers map[string]string, onDone func(LatencyEntry)) {
	m.requestLatency(parentCtx, client, key, streamURL, ua, headers, false, onDone)
}

// RefreshLatency requests a new measurement even while a cached result is fresh.
// A probe already running for the same key still owns the measurement.
func (m *Manager) RefreshLatency(parentCtx context.Context, client *http.Client, key, streamURL, ua string, headers map[string]string, onDone func(LatencyEntry)) {
	m.requestLatency(parentCtx, client, key, streamURL, ua, headers, true, onDone)
}

func (m *Manager) requestLatency(parentCtx context.Context, client *http.Client, key, streamURL, ua string, headers map[string]string, force bool, onDone func(LatencyEntry)) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return
	}
	if key == "" || strings.TrimSpace(streamURL) == "" {
		return
	}
	m.mu.Lock()
	if !force {
		if e, ok := m.getLatencyLocked(key); ok {
			m.mu.Unlock()
			if onDone != nil {
				onDone(e)
			}
			return
		}
	}
	if m.latInFlight == nil {
		m.latInFlight = make(map[string]*latencyProbeJob)
	}
	if job := m.latInFlight[key]; job != nil && job.parentCtx.Err() == nil {
		m.mu.Unlock()
		return
	}
	sem := m.ensureLatencySemLocked()
	if force && len(m.latPending) >= maxPendingLatencyProbes {
		m.prunePendingLatencyLocked()
		if len(m.latPending) >= maxPendingLatencyProbes {
			m.mu.Unlock()
			if onDone != nil && parentCtx.Err() == nil {
				onDone(LatencyEntry{DelayMs: -1, ProbedAt: time.Now()})
			}
			return
		}
	}
	if !force {
		if len(m.latPending) > 0 {
			m.mu.Unlock()
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			// Automatic probes can retry on the next render pass.
			m.mu.Unlock()
			return
		}
	}
	job := &latencyProbeJob{
		key: key, streamURL: streamURL, ua: ua, headers: maps.Clone(headers),
		parentCtx: parentCtx, client: client, onDone: onDone,
	}
	m.latInFlight[key] = job
	if force {
		m.latPending = append(m.latPending, job)
		if !m.latDispatching {
			m.latDispatching = true
			go m.dispatchLatency(sem)
		}
	} else {
		m.startLatencyProbeLocked(job, sem)
	}
	m.mu.Unlock()
}

func (m *Manager) prunePendingLatencyLocked() {
	m.latPending = slices.DeleteFunc(m.latPending, func(job *latencyProbeJob) bool {
		if m.latInFlight[job.key] != job {
			return true
		}
		if job.parentCtx.Err() != nil {
			delete(m.latInFlight, job.key)
			return true
		}
		return false
	})
}

// One dispatcher waits for capacity on behalf of the entire manual FIFO.
// Cancelled entries are discarded before they acquire a probe context.
func (m *Manager) dispatchLatency(sem chan struct{}) {
	for {
		m.mu.Lock()
		if len(m.latPending) == 0 {
			m.latDispatching = false
			m.mu.Unlock()
			return
		}
		mgrCtx := m.ensureRunCtxLocked()
		m.mu.Unlock()

		select {
		case sem <- struct{}{}:
		case <-mgrCtx.Done():
			continue
		}

		m.mu.Lock()
		launched := false
		for len(m.latPending) != 0 {
			job := m.latPending[0]
			m.latPending[0] = nil
			m.latPending = m.latPending[1:]
			if m.latInFlight[job.key] != job {
				continue
			}
			if job.parentCtx.Err() != nil {
				delete(m.latInFlight, job.key)
				continue
			}
			m.startLatencyProbeLocked(job, sem)
			launched = true
			break
		}
		// A launched probe owns its slot until its callback returns.
		if !launched {
			<-sem
		}
		m.mu.Unlock()
	}
}

func (m *Manager) startLatencyProbeLocked(job *latencyProbeJob, sem chan struct{}) {
	ctx, cancel := context.WithCancel(job.parentCtx)
	job.cancel = cancel
	mgrCtx := m.ensureRunCtxLocked()
	stopMgrCancel := context.AfterFunc(mgrCtx, cancel)

	go func() {
		defer stopMgrCancel()
		defer cancel()
		defer func() {
			m.mu.Lock()
			if m.latInFlight[job.key] == job {
				delete(m.latInFlight, job.key)
			}
			m.mu.Unlock()
			<-sem
		}()
		if ctx.Err() != nil || mgrCtx.Err() != nil {
			return
		}
		probeCtx, stopProbe := context.WithTimeout(ctx, 4*time.Second)
		entry := ProbeStreamLatency(probeCtx, job.client, job.streamURL, job.ua, job.headers)
		stopProbe()
		m.mu.Lock()
		stale := m.latInFlight[job.key] != job || mgrCtx.Err() != nil || job.parentCtx.Err() != nil
		if !stale {
			m.storeLatencyLocked(job.key, entry)
		}
		m.mu.Unlock()
		if !stale && job.onDone != nil {
			job.onDone(entry)
		}
	}()
}

// errLatencyProbeRestrictedRedirect refuses a latency redirect that would take a
// probe launched at a public origin onto loopback, RFC1918, link-local or cloud
// metadata. It is a value so a test (and any future caller) can assert the
// refusal instead of matching a message.
var errLatencyProbeRestrictedRedirect = errors.New("延迟探测禁止重定向到受限地址")

// latencyProbeClient is the shared fallback client for HTTP latency probes
// launched at a public origin. Building a client per probe (DefaultHTTPClient
// clones http.DefaultTransport each time) threw away the connection pool for
// every channel and forced a fresh TCP/TLS handshake; one shared client keeps
// connections warm.
//
// The shared client is pre-guarded, both halves: a public origin's probe refuses
// redirects to restricted destinations and cannot dial a DNS name that resolves
// onto loopback / RFC1918 / link-local / cloud-metadata. Installing the guards
// once at construction keeps that pool, instead of cloning a transport per probe
// and leaking the idle connections of every clone.
var latencyProbeClient = sync.OnceValue(func() *http.Client {
	base := source.SameOriginClient(source.DefaultHTTPClient(4 * time.Second))
	return latencyProbeGuardRedirects(source.WithRestrictedDialGuard(base))
})

// latencyProbeLocalClient is the shared fallback for probes launched at a
// restricted origin (a LAN or loopback IPTV stream). It is deliberately
// unguarded: the user asked for that exact internal address, and the dial guard
// would refuse every connection it is supposed to make.
var latencyProbeLocalClient = sync.OnceValue(func() *http.Client {
	return source.SameOriginClient(source.DefaultHTTPClient(4 * time.Second))
})

// latencyProbeGuardRedirects refuses redirects from a public origin to a
// restricted destination while keeping the credential-stripping policy already
// installed by source.SameOriginClient.
func latencyProbeGuardRedirects(client *http.Client) *http.Client {
	cp := *client
	origCheck := client.CheckRedirect
	allow := func(u *url.URL) bool {
		return u != nil && source.NormalizeMediaHost(u.Hostname()) != "" && !source.IsRestrictedMediaHost(u.Hostname())
	}
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !allow(req.URL) {
			return errLatencyProbeRestrictedRedirect
		}
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		}
		if !allow(req.URL) {
			return errLatencyProbeRestrictedRedirect
		}
		return nil
	}
	return &cp
}

// latencyProbePublicClient prepares client for a probe launched at origin.
//
// A restricted origin (a LAN or loopback IPTV stream, or a loopback test server)
// keeps its previous behaviour — same-origin credential stripping only, no dial
// or redirect guard — so local providers still work.
//
// A public origin gets both halves of the SSRF fix: the restricted-dial guard
// (a DNS answer pointing at loopback / RFC1918 / link-local / cloud-metadata is
// refused before the socket is opened) and the redirect guard (a 302 towards one
// of those is refused rather than followed). A nil client uses the shared
// pre-guarded client; a caller-supplied one is cloned for this single probe and
// the returned cleanup closes the clone's idle connections, because a per-call
// clone owns a private pool whose idle sockets would otherwise sit parked until
// GC. A caller client that already carries the guard keeps its shared pool.
func latencyProbePublicClient(client *http.Client, origin *url.URL) (*http.Client, func()) {
	noop := func() {}
	if origin == nil || source.IsRestrictedMediaHost(origin.Hostname()) {
		if client == nil {
			return latencyProbeLocalClient(), noop
		}
		return source.SameOriginClient(client), noop
	}
	if client == nil {
		return latencyProbeClient(), noop
	}
	guarded := latencyProbeGuardRedirects(source.WithRestrictedDialGuard(source.SameOriginClient(client)))
	if source.IsRestrictedDialGuarded(client) || !source.IsRestrictedDialGuarded(guarded) {
		// Either the caller already shares a guarded pool, or its transport is a
		// custom RoundTripper with no dialer to guard (existing tests rely on a
		// fake transport answering for public hostnames).
		return guarded, noop
	}
	return guarded, guarded.CloseIdleConnections
}

// probeBaseTransport returns the *http.Transport behind rt, following Unwrap()
// links so a client whose transport is wrapped in retry/same-origin layers can
// still have its proxy resolver consulted for non-HTTP probes.
func probeBaseTransport(rt http.RoundTripper) *http.Transport {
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

// ProbeStreamLatency measures TTFB (HTTP/HTTPS) or TCP handshake latency (RTSP/RTMP) in milliseconds.
func ProbeStreamLatency(ctx context.Context, client *http.Client, rawURL, ua string, headers map[string]string) LatencyEntry {
	return probeStreamLatency(ctx, client, rawURL, ua, headers, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
}

func probeStreamLatency(
	ctx context.Context,
	client *http.Client,
	rawURL, ua string,
	headers map[string]string,
	lookupIP func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) LatencyEntry {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.ContainsRune(rawURL, '\\') || isLocalMediaInput(rawURL) {
		return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
	}
	host := source.NormalizeMediaHost(u.Hostname())
	if host == "" {
		return LatencyEntry{ProbedAt: time.Now()}
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https":
		start := time.Now()
		client, cleanup := latencyProbePublicClient(client, u)
		defer cleanup()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
		}
		source.ApplyHeaders(req, headers, ua)
		addedRange := req.Header.Get("Range") == ""
		if addedRange {
			req.Header.Set("Range", "bytes=0-1023")
		}
		resp, err := netx.DoHTTPProbe(client, req, addedRange)
		if resp == nil {
			return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
		}
		defer resp.Body.Close()
		ms := max(1, int(time.Since(start).Milliseconds()))
		mediaType := netx.HTTPMediaType(resp.Header.Get("Content-Type"))
		reachable := err == nil && resp.StatusCode >= 200 && resp.StatusCode < 400 && !netx.IsHTMLMediaType(mediaType)
		if reachable {
			isHTML, readErr := netx.ReadResponseLooksLikeHTML(resp)
			reachable = readErr == nil && !isHTML
		}
		return LatencyEntry{DelayMs: ms, Reachable: reachable, ProbedAt: time.Now()}
	case "rtsp", "rtsps", "rtmp", "rtmps":
		if elapsed, ok := probeStreamTCPLatency(ctx, client, u, host, scheme, lookupIP, dial); ok {
			return LatencyEntry{DelayMs: max(1, int(elapsed.Milliseconds())), Reachable: true, ProbedAt: time.Now()}
		}
	}
	return LatencyEntry{ProbedAt: time.Now()}
}

func probeStreamTCPLatency(
	ctx context.Context,
	client *http.Client,
	u *url.URL,
	host, scheme string,
	lookupIP func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) (time.Duration, bool) {
	start := time.Now()
	dialCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	defaultPort := 554
	switch scheme {
	case "rtsps":
		defaultPort = 322
	case "rtmp":
		defaultPort = 1935
	case "rtmps":
		defaultPort = 443
	}
	port, ok := latencyProbePort(u, defaultPort)
	if !ok {
		return 0, false
	}
	portString := strconv.Itoa(port)
	restricted := source.IsRestrictedMediaHost(host)
	rawHost := u.Hostname()
	lastRune, _ := utf8.DecodeLastRuneInString(rawHost)
	if !strings.ContainsRune(host, ':') && strings.ContainsRune(".。．｡", lastRune) {
		// Keep absolute DNS names independent of the local search list.
		host += "."
	}
	targets := []string{net.JoinHostPort(host, portString)}
	if !restricted {
		addrs, err := lookupIP(dialCtx, "ip", host)
		if err != nil || len(addrs) == 0 {
			return 0, false
		}
		targets = make([]string, 0, len(addrs))
		for _, ip := range addrs {
			if !ip.IsValid() || source.IsRestrictedMediaAddr(ip) {
				return 0, false
			}
			targets = append(targets, net.JoinHostPort(ip.Unmap().WithZone("").String(), portString))
		}

		if client != nil {
			if tr := probeBaseTransport(client.Transport); tr != nil && tr.Proxy != nil {
				// Match proxy policy against the original hostname. CONNECT uses
				// the validated IP literal to keep DNS resolution in this process.
				proxyScheme := scheme
				if scheme == "rtmps" || scheme == "rtsps" {
					proxyScheme = "https"
				}
				req := &http.Request{URL: &url.URL{Scheme: proxyScheme, Host: net.JoinHostPort(rawHost, portString)}}
				proxy, err := tr.Proxy(req.WithContext(ctx))
				if err != nil {
					return 0, false
				}
				if proxy != nil {
					return probeStreamTCPProxy(ctx, proxy, targets)
				}
			}
		}
	}

	// Explicit LAN origins bypass the proxy. Public direct probes use the validated IPs above.
	for _, target := range targets {
		if dialCtx.Err() != nil {
			break
		}
		conn, err := dial(dialCtx, "tcp", target)
		if err == nil {
			_ = conn.Close()
			return time.Since(start), true
		}
	}
	return 0, false
}

func probeStreamTCPProxy(ctx context.Context, proxy *url.URL, targets []string) (time.Duration, bool) {
	scheme := strings.ToUpper(strings.TrimSpace(proxy.Scheme))
	var defaultPort int
	switch scheme {
	case "SOCKS5", "SOCKS5H":
		defaultPort = 1080
	case "HTTP":
		defaultPort = 80
	case "HTTPS":
		defaultPort = 443
	default:
		return 0, false
	}
	port, ok := latencyProbePort(proxy, defaultPort)
	if !ok {
		return 0, false
	}
	user, pass := "", ""
	if proxy.User != nil {
		user = proxy.User.Username()
		pass, _ = proxy.User.Password()
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		if elapsed, err := netx.TestProxyConnectivity(ctx, scheme, proxy.Hostname(), port, user, pass, target); err == nil {
			return elapsed, true
		}
	}
	return 0, false
}

func latencyProbePort(u *url.URL, defaultPort int) (int, bool) {
	// A custom proxy resolver can construct a URL without url.Parse. Read the
	// raw port as well, so a malformed explicit port cannot take the default.
	if _, port, err := net.SplitHostPort(u.Host); err == nil {
		n, err := strconv.ParseUint(port, 10, 16)
		return int(n), err == nil && n != 0
	}
	host := u.Hostname()
	if host == "" {
		return 0, false
	}
	return defaultPort, u.Host == "["+host+"]" || (u.Host == host && !strings.ContainsRune(host, ':'))
}

// CacheStats returns the number of cached thumbnail files and total disk bytes.
func (m *Manager) CacheStats() (files int, totalBytes int64) {
	if m.cacheDir == "" {
		return 0, 0
	}
	m.diskMu.RLock()
	defer m.diskMu.RUnlock()
	entries, err := os.ReadDir(m.cacheDir)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if !isManagedThumbFileName(e.Name()) {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
			files++
			totalBytes += fi.Size()
		}
	}
	return files, totalBytes
}

// ClearCache removes all cached thumbnails from both memory and disk, plus latency cache,
// cancelling both active and queued jobs so none can recreate evicted entries.
//
// The generation bump under m.mu is what keeps the cache empty: every path that
// repopulates m.thumbs (disk loads, warmup promotions, captures) publishes only
// when the generation it snapshotted is still current. No lock is held across
// the external callbacks below, so a callback invoking CancelAll/ClearCache/
// HandleMemoryPressure can never deadlock. In-flight temp files are cleaned up
// by their capture jobs. If the directory cannot be read or any cached
// thumbnail cannot be removed, the disk index is withdrawn instead of
// left authoritative over an empty mirror: surviving thumbnails then stay
// reachable through the normal filesystem fallback.
func (m *Manager) ClearCache() error {
	var allStaleWarmups []func(image.Image, bool)
	defer func() {
		for _, cb := range allStaleWarmups {
			cb(nil, false)
		}
	}()
	m.diskMu.Lock()
	defer m.diskMu.Unlock()

	m.mu.Lock()
	m.gen++
	m.clearPendingLocked()
	allStaleWarmups = append(allStaleWarmups, m.invalidateStaleWarmupsLocked()...)
	oldCancel := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels = append(cancels, fn)
	}
	m.clearMemThumbsLocked()
	clear(m.thumbVer)
	clear(m.stale)
	clear(m.resolutions)
	clear(m.streamMeta)
	clear(m.failedAt)
	clear(m.latencies)
	clear(m.diskKeys)
	cacheDir := m.cacheDir
	afterGen := m.testAfterClearGen
	m.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	if afterGen != nil {
		afterGen()
	}

	var firstErr error
	// diskIncomplete records that the emptied mirror may not match the disk:
	// a directory that could not be read or a managed file that could not be
	// removed leaves thumbnails behind, and treating them as provably absent
	// would make GetThumbnail/requestThumbnail skip them until the next
	// successful scan.
	diskIncomplete := false
	if cacheDir != "" {
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			if !os.IsNotExist(err) {
				firstErr = err
				diskIncomplete = true
			}
		} else {
			cutoff := time.Now().Add(-staleTempFileAge)
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() {
					continue
				}
				if isStaleTempThumbFileName(name) {
					if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(cutoff) {
						_ = os.Remove(filepath.Join(cacheDir, name))
					}
					continue
				}
				if !isManagedThumbFileName(name) {
					continue
				}
				if err := os.Remove(filepath.Join(cacheDir, name)); err != nil && !os.IsNotExist(err) {
					diskIncomplete = true
					if firstErr == nil {
						firstErr = err
					}
				}
			}
		}
	}
	// Reconcile on the next commit in case another process restores files
	// after this clear and before the next capture.
	m.diskOrder = nil
	m.diskEntries, m.diskBytes, m.diskSinceReconcile = nil, 0, 0
	m.mu.Lock()
	m.gen++
	m.clearPendingLocked()
	allStaleWarmups = append(allStaleWarmups, m.invalidateStaleWarmupsLocked()...)
	oldCancel2 := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels2 := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels2 = append(cancels2, fn)
	}
	m.clearMemThumbsLocked()
	clear(m.thumbVer)
	clear(m.stale)
	clear(m.resolutions)
	clear(m.streamMeta)
	clear(m.failedAt)
	clear(m.latencies)
	clear(m.diskKeys)
	if diskIncomplete {
		// A managed file survived the clear (or the directory could not be
		// listed). The emptied mirror no longer proves anything about the disk,
		// so withdraw its authority: lookups fall back to the filesystem and a
		// surviving thumbnail stays reachable instead of being reported absent.
		m.diskKeysReady.Store(false)
	}
	m.mu.Unlock()
	if oldCancel2 != nil {
		oldCancel2()
	}
	for _, fn := range cancels2 {
		fn()
	}
	return firstErr
}
