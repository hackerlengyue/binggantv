package preview

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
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

	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/source"
	"binggantv/internal/store/fileops"
	"binggantv/internal/winproc"
)

// executablePathFn resolves the running executable's path. It is a package
// variable so tests can substitute a fake install layout for bundled tool
// discovery without touching the real binary.
var executablePathFn = os.Executable

// syncDirectoryFn resolves the directory durability barrier. Tests may replace
// it (with cleanup after waiting for background workers) to simulate platforms
// or filesystems without directory sync support such as Windows.
var syncDirectoryFn = syncDirectory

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
	SkipWhenQueueFull  bool // background work leaves existing queued captures in place
	// SuppressReferer and SuppressUserAgent record that a Connection header in
	// Headers nominated the field as hop-by-hop for this hop (RFC 9110 §7.6.1).
	// RequestRefresh sets them after stripping the nominated fields, so neither
	// the dedicated field nor a client default can reintroduce what the
	// nomination removed.
	SuppressReferer   bool
	SuppressUserAgent bool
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

// ExpiresAt is the deadline for reusing this measurement.
func (e LatencyEntry) ExpiresAt() time.Time {
	return e.ProbedAt.Add(latencyCacheTTL)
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

func normalizeMediaInput(raw string) string {
	return model.NormalizeMediaInputForOS(raw, runtime.GOOS)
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
	if err != nil {
		return nil, err
	}
	if img == nil {
		return nil, errors.New("预览图解码结果为空")
	}
	// DecodeConfig validates only the container header. A crafted GIF can declare a
	// positive logical screen and carry a zero-area first frame, which decodes to an
	// empty image, so the decoded bounds are validated as well.
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 ||
		b.Dx() > maxThumbDimension || b.Dy() > maxThumbDimension ||
		int64(b.Dx())*int64(b.Dy()) > maxThumbPixels {
		return nil, fmt.Errorf("预览图尺寸超出限制：%dx%d", b.Dx(), b.Dy())
	}
	return img, nil
}

const (
	thumbMetaKeyword         = "kankan-stream-meta"
	thumbMetaJPEGPrefix      = thumbMetaKeyword + ":"
	thumbMetaPNGPrefix       = thumbMetaKeyword + "\x00"
	maxThumbMetaPayloadBytes = 128
	maxThumbMetaScanItems    = 64
	maxThumbMetaDimension    = 16384
)

var pngFileSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

func sanitizePersistedStreamMeta(meta StreamMeta) StreamMeta {
	var out StreamMeta
	if meta.Width > 0 && meta.Height > 0 &&
		meta.Width <= maxThumbMetaDimension && meta.Height <= maxThumbMetaDimension {
		out.Width = meta.Width
		out.Height = meta.Height
	}
	out.FPS = sanitizeFrameRate(meta.FPS)
	return out
}

func formatThumbStreamMeta(meta StreamMeta) (string, bool) {
	clean := sanitizePersistedStreamMeta(meta)
	if clean.Width == 0 && clean.FPS == 0 {
		return "", false
	}
	var b strings.Builder
	b.WriteString("v1")
	if clean.Width > 0 && clean.Height > 0 {
		fmt.Fprintf(&b, " w=%d h=%d", clean.Width, clean.Height)
	}
	if clean.FPS > 0 {
		fps := math.Round(clean.FPS*1000) / 1000
		if fps > 0 {
			b.WriteString(" fps=")
			b.WriteString(strconv.FormatFloat(fps, 'f', -1, 64))
		}
	}
	payload := b.String()
	if len(payload) > maxThumbMetaPayloadBytes {
		return "", false
	}
	return payload, true
}

func parseThumbStreamMeta(payload string) (StreamMeta, bool) {
	if len(payload) == 0 || len(payload) > maxThumbMetaPayloadBytes {
		return StreamMeta{}, false
	}
	fields := strings.Fields(payload)
	if len(fields) < 2 || fields[0] != "v1" {
		return StreamMeta{}, false
	}
	var meta StreamMeta
	var seenW, seenH, seenFPS bool
	for _, field := range fields[1:] {
		k, v, ok := strings.Cut(field, "=")
		if !ok || v == "" {
			return StreamMeta{}, false
		}
		switch k {
		case "w":
			if seenW {
				return StreamMeta{}, false
			}
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 || n > maxThumbMetaDimension {
				return StreamMeta{}, false
			}
			meta.Width = n
			seenW = true
		case "h":
			if seenH {
				return StreamMeta{}, false
			}
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 || n > maxThumbMetaDimension {
				return StreamMeta{}, false
			}
			meta.Height = n
			seenH = true
		case "fps":
			if seenFPS {
				return StreamMeta{}, false
			}
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return StreamMeta{}, false
			}
			fps := sanitizeFrameRate(f)
			if fps <= 0 {
				return StreamMeta{}, false
			}
			meta.FPS = fps
			seenFPS = true
		default:
			// Ignore unknown future v1 keys while keeping known fields validated.
		}
	}
	if seenW != seenH {
		return StreamMeta{}, false
	}
	if meta.Width == 0 && meta.FPS == 0 {
		return StreamMeta{}, false
	}
	return meta, true
}

// extractThumbStreamMeta reads bounded, validated source stream metadata
// embedded in a JPEG COM segment or PNG tEXt chunk.
func extractThumbStreamMeta(raw []byte) (StreamMeta, bool) {
	if len(raw) >= 4 && raw[0] == 0xFF && raw[1] == 0xD8 {
		i := 2
		for steps := 0; steps < maxThumbMetaScanItems && i < len(raw); steps++ {
			if raw[i] != 0xFF {
				break
			}
			for i < len(raw) && raw[i] == 0xFF {
				i++
			}
			if i >= len(raw) {
				break
			}
			marker := raw[i]
			i++
			if marker == 0xDA || marker == 0xD9 || marker == 0x00 {
				break
			}
			if (marker >= 0xD0 && marker <= 0xD8) || marker == 0x01 {
				continue
			}
			if i+2 > len(raw) {
				break
			}
			segLen := int(binary.BigEndian.Uint16(raw[i : i+2]))
			if segLen < 2 || i+segLen > len(raw) {
				break
			}
			if marker == 0xFE {
				body := raw[i+2 : i+segLen]
				if len(body) <= len(thumbMetaJPEGPrefix)+maxThumbMetaPayloadBytes && bytes.HasPrefix(body, []byte(thumbMetaJPEGPrefix)) {
					if meta, ok := parseThumbStreamMeta(string(body[len(thumbMetaJPEGPrefix):])); ok {
						return meta, true
					}
				}
			}
			i += segLen
		}
		return StreamMeta{}, false
	}
	if len(raw) >= len(pngFileSignature)+12 && bytes.Equal(raw[:len(pngFileSignature)], pngFileSignature) {
		i := len(pngFileSignature)
		for steps := 0; steps < maxThumbMetaScanItems && i+12 <= len(raw); steps++ {
			chunkLen := uint64(binary.BigEndian.Uint32(raw[i : i+4]))
			if chunkLen > uint64(len(raw)-i-12) {
				break
			}
			chunkType := string(raw[i+4 : i+8])
			dataStart := i + 8
			dataEnd := dataStart + int(chunkLen)
			if chunkType == "IDAT" || chunkType == "IEND" {
				break
			}
			if chunkType == "tEXt" && chunkLen <= uint64(len(thumbMetaPNGPrefix)+maxThumbMetaPayloadBytes) {
				wantCRC := binary.BigEndian.Uint32(raw[dataEnd : dataEnd+4])
				if crc32.ChecksumIEEE(raw[i+4:dataEnd]) == wantCRC {
					body := raw[dataStart:dataEnd]
					if bytes.HasPrefix(body, []byte(thumbMetaPNGPrefix)) {
						if meta, ok := parseThumbStreamMeta(string(body[len(thumbMetaPNGPrefix):])); ok {
							return meta, true
						}
					}
				}
			}
			i = dataEnd + 4
		}
	}
	return StreamMeta{}, false
}

// embedThumbStreamMetaBytes inserts a JPEG COM segment or PNG tEXt chunk
// carrying source video metadata while preserving standard image decoding.
func embedThumbStreamMetaBytes(raw []byte, meta StreamMeta) ([]byte, bool) {
	payload, ok := formatThumbStreamMeta(meta)
	if !ok {
		return nil, false
	}
	clean := sanitizePersistedStreamMeta(meta)
	if existing, ok := extractThumbStreamMeta(raw); ok && existing == clean {
		return nil, false
	}
	if len(raw) >= 4 && raw[0] == 0xFF && raw[1] == 0xD8 {
		comment := thumbMetaJPEGPrefix + payload
		segLen := 2 + len(comment)
		if segLen > 0xFFFF || int64(len(raw)+2+segLen) > maxThumbFileBytes {
			return nil, false
		}
		pos := 2
		// Keep a leading JFIF APP0 segment immediately after SOI.
		if pos+4 <= len(raw) && raw[pos] == 0xFF && raw[pos+1] == 0xE0 {
			app0Len := int(binary.BigEndian.Uint16(raw[pos+2 : pos+4]))
			if app0Len >= 2 && pos+2+app0Len <= len(raw) {
				pos += 2 + app0Len
			}
		}
		out := make([]byte, 0, len(raw)+2+segLen)
		out = append(out, raw[:pos]...)
		out = append(out, 0xFF, 0xFE, byte(segLen>>8), byte(segLen))
		out = append(out, comment...)
		out = append(out, raw[pos:]...)
		return out, true
	}
	if len(raw) >= len(pngFileSignature)+12 && bytes.Equal(raw[:len(pngFileSignature)], pngFileSignature) {
		ihdrLen := uint64(binary.BigEndian.Uint32(raw[8:12]))
		if string(raw[12:16]) != "IHDR" || ihdrLen > uint64(len(raw)-20) {
			return nil, false
		}
		pos := 20 + int(ihdrLen)
		chunkData := thumbMetaPNGPrefix + payload
		if int64(len(raw)+12+len(chunkData)) > maxThumbFileBytes {
			return nil, false
		}
		chunk := make([]byte, 12+len(chunkData))
		binary.BigEndian.PutUint32(chunk[0:4], uint32(len(chunkData)))
		copy(chunk[4:8], "tEXt")
		copy(chunk[8:8+len(chunkData)], chunkData)
		crc := crc32.ChecksumIEEE(chunk[4 : 8+len(chunkData)])
		binary.BigEndian.PutUint32(chunk[8+len(chunkData):], crc)
		out := make([]byte, 0, len(raw)+len(chunk))
		out = append(out, raw[:pos]...)
		out = append(out, chunk...)
		out = append(out, raw[pos:]...)
		return out, true
	}
	return nil, false
}

func embedThumbStreamMetaFile(path string, meta StreamMeta) {
	if path == "" {
		return
	}
	if _, ok := formatThumbStreamMeta(meta); !ok {
		return
	}
	raw, _, err := readBoundedThumbFile(path, maxThumbFileBytes)
	if err != nil {
		return
	}
	updated, ok := embedThumbStreamMetaBytes(raw, meta)
	if !ok {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-meta-*.jpg")
	if err != nil {
		return
	}
	stage := f.Name()
	_, wErr := f.Write(updated)
	cErr := f.Close()
	if wErr != nil || cErr != nil {
		_ = fileops.Remove(stage)
		return
	}
	if err := fileops.Replace(stage, path); err != nil {
		_ = fileops.Remove(stage)
	}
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
	path, ok := model.FileURLToLocalPathForOS(raw, runtime.GOOS)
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

// resolvePreviewHeaderMap normalizes headers in sorted key order with last-usable
// winner precedence per lowercased name, dropping forbidden and Connection-nominated
// hop-by-hop fields. When splitReferer is true, Referer is extracted into
// (referer, hasReferer) instead of out and empty non-User-Agent values are retained
// so downstream canonicalization observes explicit clears; when false (proxy replay),
// User-Agent is omitted and empty values clear earlier winners except Accept.
func resolvePreviewHeaderMap(headers map[string]string, splitReferer bool) (referer string, hasReferer bool, out map[string]string, suppressReferer, suppressUserAgent bool) {
	if len(headers) == 0 {
		return "", false, nil, false, false
	}
	nominated := previewConnectionNominatedHeaders(headers)
	_, suppressReferer = nominated["referer"]
	_, suppressUserAgent = nominated["user-agent"]
	type winner struct {
		name  string
		value string
	}
	winners := make(map[string]winner, len(headers))
	for _, key := range slices.Sorted(maps.Keys(headers)) {
		name, ok := sanitizePreviewHeaderName(key)
		if !ok {
			continue
		}
		lk := strings.ToLower(name)
		if _, forbidden := previewForbiddenHeaders[lk]; forbidden {
			continue
		}
		if _, hopByHop := nominated[lk]; hopByHop {
			continue
		}
		if !splitReferer && lk == "user-agent" {
			continue
		}
		value, ok := sanitizePreviewHeaderValue(headers[key])
		if !ok {
			continue
		}
		if splitReferer {
			if lk == "referer" {
				if suppressReferer {
					continue
				}
				referer = value
				hasReferer = true
				continue
			}
			if lk == "user-agent" && value == "" {
				continue
			}
			winners[lk] = winner{name: name, value: value}
			continue
		}
		if value == "" && lk != "accept" {
			delete(winners, lk)
			continue
		}
		winners[lk] = winner{name: name, value: value}
	}
	if len(winners) == 0 {
		return referer, hasReferer, nil, suppressReferer, suppressUserAgent
	}
	out = make(map[string]string, len(winners))
	for _, w := range winners {
		out[w.name] = w.value
	}
	return referer, hasReferer, out, suppressReferer, suppressUserAgent
}

// previewSanitizedProxyHeaders returns the header map the loopback preview
// proxy replays upstream, matching writePreviewHeaderBlock normalization.
func previewSanitizedProxyHeaders(headers map[string]string) map[string]string {
	_, _, out, _, _ := resolvePreviewHeaderMap(headers, false)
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
	if opts.SuppressReferer {
		// The request already resolved a Connection nomination that removed the
		// field; the proxy must not reintroduce it from its own options either.
		out.Referer = ""
		out.SuppressReferer = true
	} else if _, hopByHop := nominated["referer"]; hopByHop {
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
	fromDisk     bool
	older, newer *cachedThumb
}

type thumbWarmupDone func(image.Image, bool, thumbDiskSnapshot)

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
	redraw    thumbWarmupDone
	redrawGen uint64
	done      thumbWarmupDone
	doneGen   uint64
}

// notify delivers the promotion outcome to the retained callbacks. A callback
// registered for a superseded generation never observes an image from the
// current one: it is told the promotion failed instead.
func (w *thumbWarmup) notify(gen uint64, img image.Image, ok bool, snap thumbDiskSnapshot) {
	if w.redraw != nil {
		if w.redrawGen != gen {
			w.redraw(nil, false, thumbDiskSnapshot{})
		} else {
			w.redraw(img, ok, snap)
		}
	}
	if w.done != nil {
		if w.doneGen != gen {
			w.done(nil, false, thumbDiskSnapshot{})
		} else {
			w.done(img, ok, snap)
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

type keyOrderNode struct {
	key  string
	prev *keyOrderNode
	next *keyOrderNode
}

// keyOrderList maintains insertion/access order for bounded maps in O(1) time
// with single-node recycling so steady-state eviction+insert performs zero heap
// allocations. Caller must hold Manager.mu.
type keyOrderList struct {
	nodes map[string]*keyOrderNode
	head  *keyOrderNode // oldest
	tail  *keyOrderNode // newest
	free  *keyOrderNode // single recycled node to avoid alloc on pop+touch
}

func (l *keyOrderList) touch(key string) {
	if l.nodes == nil {
		l.nodes = make(map[string]*keyOrderNode)
	}
	if n := l.nodes[key]; n != nil {
		if l.tail == n {
			return
		}
		l.unlink(n)
		l.appendTail(n)
		return
	}
	var n *keyOrderNode
	if l.free != nil {
		n = l.free
		l.free = nil
		n.key = key
	} else {
		n = &keyOrderNode{key: key}
	}
	l.nodes[key] = n
	l.appendTail(n)
}

func (l *keyOrderList) remove(key string) {
	n := l.nodes[key]
	if n == nil {
		return
	}
	delete(l.nodes, key)
	l.unlink(n)
	n.key = ""
	if l.free == nil {
		l.free = n
	}
}

func (l *keyOrderList) popOldest() (string, bool) {
	n := l.head
	if n == nil {
		return "", false
	}
	key := n.key
	delete(l.nodes, key)
	l.unlink(n)
	n.key = ""
	if l.free == nil {
		l.free = n
	}
	return key, true
}

func (l *keyOrderList) clear() {
	clear(l.nodes)
	l.head, l.tail, l.free = nil, nil, nil
}

func (l *keyOrderList) appendTail(n *keyOrderNode) {
	n.prev = l.tail
	n.next = nil
	if l.tail == nil {
		l.head = n
	} else {
		l.tail.next = n
	}
	l.tail = n
}

func (l *keyOrderList) unlink(n *keyOrderNode) {
	if n.prev == nil {
		l.head = n.next
	} else {
		n.prev.next = n.next
	}
	if n.next == nil {
		l.tail = n.prev
	} else {
		n.next.prev = n.prev
	}
	n.prev, n.next = nil, nil
}

type latencyNode struct {
	key   string
	entry LatencyEntry
	prev  *latencyNode
	next  *latencyNode
}

type staleNode struct {
	key       string
	diskName  string
	hasDisk   bool
	protected bool
	prev      *staleNode
	next      *staleNode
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
	memThumbBytes      int64
	thumbVer           map[string]uint64 // keyed by the thumbnail basename
	thumbVerEpoch      uint64
	thumbRecoveryEpoch uint64
	thumbInvalidVer    map[string]uint64 // keyed by channel key; bumped only by explicit invalidation
	thumbInvalidEpoch  uint64
	capturedAt            map[string]time.Time
	stale                 map[string]*staleNode
	staleEvictHead        *staleNode
	staleEvictTail        *staleNode
	staleProtHead         *staleNode
	staleProtTail         *staleNode
	staleFree             *staleNode
	staleProtectEpoch     uint64
	staleProtCheckedEpoch uint64
	resolutions           map[string]string
	// streamMeta caches the raw capture metadata (dimensions and frame rate)
	// behind the resolution label, so channel cards can show the APTV FPS badge
	// (25fps/50fps/60fps) without another FFmpeg process (APTV Ch. 7.5/12.3).
	streamMeta map[string]StreamMeta
	// metaProbed records keys whose live capture already ran in this session so
	// streams that legitimately expose no video dimensions are not re-probed in
	// a loop after a disk-cached thumbnail is warmed or re-warmed.
	metaProbed     map[string]struct{}
	inFlight       map[string]*thumbJob
	failedAt       map[string]time.Time
	failedOrder    keyOrderList
	latencies      map[string]*latencyNode
	latHead        *latencyNode
	latTail        *latencyNode
	latFree        *latencyNode
	latInFlight    map[string]*latencyProbeJob
	latPending     []*latencyProbeJob
	latDispatching bool
	// latSlotWake is called (never under m.mu) once after a latency slot frees
	// while latSlotWakePending says an automatic request was dropped for lack
	// of one. A canceled probe reports no completion of its own, so without
	// this wake a row rejected for slot saturation would never learn a slot
	// opened; the wake makes the mounted rows retry.
	latSlotWake        func()
	latSlotWakePending bool
	activeRun          map[*thumbJob]context.CancelFunc
	gen                uint64
	probeRev           atomic.Uint64
	// clearRev bumps once for every ClearCache, so mounted cards can reset
	// their settled thumbnail/latency state and probe again without waiting
	// for a network or settings change.
	clearRev             atomic.Uint64
	runCtx               context.Context
	runCancel            context.CancelFunc
	latencySem           chan struct{}
	testBeforeDiskCommit func()
	// testAfterThumbPublish runs after a captured thumbnail has been published
	// to its destination and before the commit re-verifies the capture
	// generation, so tests can land a supersession inside that window. It runs
	// with diskMu held, so it must only touch m.mu-guarded state (never call
	// back into manager APIs that take diskMu). Read under diskMu.
	testAfterThumbPublish func()
	// testDiskPublishOp runs in place of each file operation a disk commit uses
	// to protect, publish, restore or remove the live thumbnail path. op names
	// the step ("backup", "publish", "restore", "quarantine", "remove",
	// "cleanup"); a non-nil error is returned to the commit as that step's
	// failure. It runs with diskMu held, so it must only touch m.mu-guarded
	// state (never call back into manager APIs that take diskMu). Read under
	// diskMu.
	testDiskPublishOp    func(op, src, dst string) error
	testRestoreNoClobber func(src, dst string, prepare func() error, checkpoint func(os.FileInfo) error) error
	testAfterClearGen    func()
	// testThumbStaleAfterStat runs inside IsThumbnailStale after the candidate
	// frame has been stat'ed and before the transaction-marker and tombstone
	// decisions, with diskMu (read) held. Read under diskMu.
	testThumbStaleAfterStat func()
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
	// testBeforeStartupRecovery runs on the startup recovery goroutine right
	// before it acquires diskMu, so tests can race disk lookups against startup
	// recovery deterministically.
	testBeforeStartupRecovery func()
	// testRecoveryReadDir overrides os.ReadDir during startup transaction
	// recovery so tests can inject an unreadable cache directory.
	testRecoveryReadDir func(cacheDir string) ([]os.DirEntry, error)

	// pending holds queued thumbnail jobs (FIFO, bounded by
	// maxPendingThumbJobs). activeCount is the number of jobs currently
	// holding a concurrency slot; both are guarded by mu and together form the
	// single mutable scheduler that replaces the old per-request goroutines
	// blocking on a swappable semaphore.
	pending     []*thumbJob
	activeCount int

	// bgWorkers tracks every background goroutine spawned by Manager (startup
	// recovery/indexing, thumbnail captures, disk warmups, latency dispatcher
	// and latency probes) so Wait can drain them cleanly on shutdown without a
	// WaitGroup Add/Wait race. Guarded by mu.
	bgWorkers int
	bgIdleCh  chan struct{}

	// diskKeys mirrors the basenames of managed thumbnail files currently on
	// disk so markStaleLocked can tell disk-backed keys from churned ones
	// without touching the filesystem while holding mu. It is seeded by the
	// background startup scan, refreshed by InvalidateThumbnails and every
	// directory reconciliation, and updated on commits/evictions. Guarded by mu.
	diskKeys map[string]struct{}

	// diskRejected holds thumbnail basenames whose live cache file could not be
	// restored or removed after a superseded publication, so a frame the commit
	// reported as rejected must never be served from that path. Lookups treat a
	// rejected name as absent; a later successful commit for the key replaces
	// the file and clears the mark, ClearCache drops every mark, and startup
	// recovery seeds marks for rejected files a previous process left behind.
	// A mark is never evicted at a size cap while its file still exists; only
	// verified-gone marks retire. Guarded by mu.
	diskRejected map[string]struct{}
	// diskRejectedIdent binds a tombstone to the identity of the rejected file
	// (or a size/modTime fingerprint where the platform exposes no stable
	// identity). Eviction verifies that exact association under the shared
	// cache lock before unlinking anything, so a stale tombstone never deletes
	// another manager's valid replacement. Guarded by mu.
	diskRejectedIdent map[string]thumbFileStamp

	// diskKeysReady is set once diskKeys holds a complete snapshot: immediately
	// when no disk cache is configured, otherwise when the startup scan has
	// finished (or a full directory reconciliation has published one). Render
	// paths then treat "not in diskKeys" as "not on disk" and skip the two
	// ENOENT syscalls per uncached card per frame. Before it is set the answer
	// is unknown and lookups fall back to the filesystem.
	diskKeysReady atomic.Bool

	// Startup transaction recovery gating: every disk read and write waits for
	// recoveryDone before touching cacheDir so an interrupted publication left
	// by a crashed process can never be observed or cached. If startup recovery
	// cannot inspect cacheDir, recoveryOK stays false and the manager fails
	// closed into memory-only mode until cacheDir can be inspected cleanly.
	recoveryDone       chan struct{}
	recoveryOnce       sync.Once
	recoveryFinished   atomic.Bool
	recoveryOK         atomic.Bool
	startupRecoveryRan bool // guarded by diskMu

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
	diskEntries map[string]*diskThumbEntry
	// A backup retired without a confirmed directory barrier is kept for
	// recovery. A later startup can reclaim it after inspecting the directory.
	diskRetainedBackups map[string]struct{}
	// diskUnflushedBackupUnlinks records backup basenames whose unlink has not
	// yet been confirmed by a durable directory sync barrier. Until a later
	// durable directory sync succeeds, neither quota eviction nor ClearCache
	// may delete a live thumbnail whose backup unlink is still unflushed.
	// Guarded by diskMu.
	diskUnflushedBackupUnlinks map[string]struct{}
	diskOrder                  diskEvictionHeap
	diskBytes                  int64
	diskSinceReconcile         int

	// diskSeenGen/diskSeenStamp record the shared cache generation and the
	// cache-directory stamp that the manager's disk index reflects. A different
	// generation (another in-process manager committed) or stamp (another
	// process changed the directory) means quota admission and negative
	// lookups must reconcile the index instead of trusting it. Guarded by mu.
	diskSeenGen   uint64
	diskSeenStamp thumbCacheDirStamp
	diskSeenKnown bool
}

// thumbFileStamp identifies one concrete on-disk file so a tombstone can prove
// that the live path still holds the rejected frame rather than a replacement
// another manager committed. Unix exposes dev+inode from FileInfo; Windows
// reads the volume serial number and 64-bit file index through an open handle.
// Only a platform that can read neither falls back to size and modification
// time.
type thumbFileStamp struct {
	dev, ino uint64
	hasID    bool
	size     int64
	modTime  time.Time
}

// thumbStampForPath captures the identity of the regular file at path.
func thumbStampForPath(path string) (thumbFileStamp, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return thumbFileStamp{}, false
	}
	stamp := thumbFileStamp{size: info.Size(), modTime: info.ModTime()}
	if dev, ino, ok := thumbPathIdentity(path, info); ok {
		stamp.dev, stamp.ino, stamp.hasID = dev, ino, true
	}
	return stamp, true
}

// matchInfo reports whether info (obtained for path) describes the file the
// stamp captured. known is false when the platform could not read the file
// identity, in which case the caller must not treat the file as a replacement.
func (s thumbFileStamp) matchInfo(path string, info os.FileInfo) (match, known bool) {
	if info == nil || !info.Mode().IsRegular() {
		return false, true
	}
	if s.hasID {
		dev, ino, ok := thumbPathIdentity(path, info)
		if !ok {
			return false, false
		}
		return dev == s.dev && ino == s.ino, true
	}
	return info.Size() == s.size && info.ModTime().Equal(s.modTime), true
}

// provesReplacement reports whether path definitely holds a different file
// than the one the stamp captured. An unreadable identity proves nothing.
func (s thumbFileStamp) provesReplacement(path string, info os.FileInfo) bool {
	match, known := s.matchInfo(path, info)
	return known && !match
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
	return newManagerWithHooks(cacheDir, ffmpegPath, concurrency, timeout, nil, nil)
}

func newManagerWithHooks(
	cacheDir, ffmpegPath string,
	concurrency int,
	timeout time.Duration,
	beforeRecovery func(),
	recoveryReadDir func(string) ([]os.DirEntry, error),
) *Manager {
	concurrency = resolvePreviewConcurrency(concurrency)
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if cacheDir != "" {
		_ = os.MkdirAll(cacheDir, 0o700)
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	m := &Manager{
		cacheDir:                  cacheDir,
		ffmpegPath:                ffmpegPath,
		concurrency:               concurrency,
		timeout:                   timeout,
		maxDiskFiles:              maxDiskCacheFiles,
		maxDiskBytes:              maxDiskCacheBytes,
		thumbs:                    make(map[string]*cachedThumb),
		thumbVer:                  make(map[string]uint64),
		thumbInvalidVer:           make(map[string]uint64),
		capturedAt:                make(map[string]time.Time),
		stale:                     make(map[string]*staleNode),
		resolutions:               make(map[string]string),
		streamMeta:                make(map[string]StreamMeta),
		metaProbed:                make(map[string]struct{}),
		inFlight:                  make(map[string]*thumbJob),
		failedAt:                  make(map[string]time.Time),
		latencies:                 make(map[string]*latencyNode),
		latInFlight:               make(map[string]*latencyProbeJob),
		activeRun:                 make(map[*thumbJob]context.CancelFunc),
		runCtx:                    runCtx,
		runCancel:                 runCancel,
		latencySem:                make(chan struct{}, maxLatencyConcurrency),
		diskKeys:                  make(map[string]struct{}),
		recoveryDone:              make(chan struct{}),
		diskIndexDone:             make(chan struct{}),
		warmups:                   make(map[string]*thumbWarmup),
		testBeforeStartupRecovery: beforeRecovery,
		testRecoveryReadDir:       recoveryReadDir,
	}
	m.startDiskIndex()
	return m
}

// startDiskIndex resolves interrupted commit transactions, sweeps stale temp
// files, and seeds the in-memory disk index on a background goroutine. Every
// disk read and write is gated on startup recovery completion so no lookup can
// race ahead and return or cache an interrupted publication. If recovery cannot
// inspect cacheDir, disk access fails closed (memory-only).
func (m *Manager) startDiskIndex() {
	if m.cacheDir == "" {
		m.diskEntries = make(map[string]*diskThumbEntry)
		m.startupRecoveryRan = true
		m.recoveryOK.Store(true)
		m.recoveryFinished.Store(true)
		m.recoveryOnce.Do(func() { close(m.recoveryDone) })
		m.diskKeysReady.Store(true)
		close(m.diskIndexDone)
		return
	}
	m.mu.Lock()
	m.startWorkerLocked()
	m.mu.Unlock()
	go func() {
		defer m.finishWorker()
		defer close(m.diskIndexDone)
		if m.testBeforeStartupRecovery != nil {
			m.testBeforeStartupRecovery()
		}
		m.diskMu.Lock()
		defer m.diskMu.Unlock()
		unlockCache, err := lockThumbCache(m.cacheDir)
		if err != nil {
			if isCacheLockReadOnlyError(err) {
				m.startReadOnlyDiskIndexLocked()
				return
			}
			m.completeStartupRecoveryLocked(false)
			return
		}
		defer unlockCache()
		// Always run startup transaction recovery before checking cancellation
		// or opening the disk cache to readers/writers.
		if !m.ensureStartupRecoveryLocked() {
			m.mu.Lock()
			m.diskKeysReady.Store(false)
			m.mu.Unlock()
			return
		}
		m.mu.Lock()
		cancelled := m.runCtx != nil && m.runCtx.Err() != nil
		m.mu.Unlock()
		if cancelled {
			return
		}
		removedBackups, swept := sweepStaleTempFilesOlderThan(m.cacheDir, staleTempFileAge, m.diskRetainedBackups)
		for _, name := range removedBackups {
			m.markBackupUnlinkDirtyLocked(name)
		}
		m.installDiskIndexLocked(true)
		if swept {
			// The sweep removed staging files the installed index no longer
			// describes. Publish the mutation so managers sharing this
			// directory (in this process or another) reconcile instead of
			// trusting an index built before the deletions.
			m.noteSharedDiskMutationLocked()
		}
	}()
}

// startReadOnlyDiskIndexLocked opens a cache directory that cannot host the
// shared lock file (a read-only mount, or a lock file whose permissions deny
// opening) for reading. The fallback is scan-only: it never deletes, restores,
// or rewrites a file, because it could not verify the directory under the lock.
// Transaction-marked live names are tombstoned in memory and stay unservable
// until a writable start resolves their markers. Caller must hold m.diskMu
// (write).
func (m *Manager) startReadOnlyDiskIndexLocked() {
	if !m.ensureReadOnlyStartupRecoveryLocked() {
		m.mu.Lock()
		m.diskKeysReady.Store(false)
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	cancelled := m.runCtx != nil && m.runCtx.Err() != nil
	m.mu.Unlock()
	if cancelled {
		return
	}
	// The stale-temp sweep and quota eviction both remove files, which this
	// fallback must never do; publish the index for the frames that are there.
	if !m.installDiskIndexModeLocked(true, false) {
		m.mu.Lock()
		m.diskKeysReady.Store(false)
		m.mu.Unlock()
	}
}

// ensureStartupRecoveryLocked runs startup transaction recovery at most once
// under diskMu (write) and opens recoveryDone. It returns whether cacheDir was
// inspected cleanly and is safe for disk reads/writes.
// Caller must hold m.diskMu (write).
func (m *Manager) ensureStartupRecoveryLocked() bool {
	if m.startupRecoveryRan {
		return m.recoveryOK.Load()
	}
	ok := m.recoverThumbTransactions()
	m.completeStartupRecoveryLocked(ok)
	return ok
}

// ensureReadOnlyStartupRecoveryLocked runs the scan-only startup recovery at
// most once for a cache directory whose shared lock could not be acquired. It
// returns whether cacheDir could be inspected.
// Caller must hold m.diskMu (write).
func (m *Manager) ensureReadOnlyStartupRecoveryLocked() bool {
	if m.startupRecoveryRan {
		return m.recoveryOK.Load()
	}
	ok := m.scanThumbTransactions()
	m.completeStartupRecoveryLocked(ok)
	return ok
}

func (m *Manager) readRecoveryDir(cacheDir string) ([]os.DirEntry, error) {
	if m.testRecoveryReadDir != nil {
		return m.testRecoveryReadDir(cacheDir)
	}
	return os.ReadDir(cacheDir)
}

func (m *Manager) applyRecoveryTombstones(cacheDir string, blocked []string, bumpEpoch bool) {
	if !bumpEpoch && len(blocked) == 0 {
		return
	}
	stamps := make(map[string]thumbFileStamp, len(blocked))
	for _, name := range blocked {
		if stamp, ok := thumbStampForPath(filepath.Join(cacheDir, name)); ok {
			stamps[name] = stamp
		}
	}
	m.mu.Lock()
	m.thumbRecoveryEpoch++
	if len(blocked) > 0 && m.diskRejected == nil {
		m.diskRejected = make(map[string]struct{}, len(blocked))
	}
	for _, name := range blocked {
		m.diskRejected[name] = struct{}{}
		if stamp, ok := stamps[name]; ok {
			if m.diskRejectedIdent == nil {
				m.diskRejectedIdent = make(map[string]thumbFileStamp, len(blocked))
			}
			m.diskRejectedIdent[name] = stamp
		}
		m.deleteDiskKeyLocked(name)
	}
	m.mu.Unlock()
}

// scanThumbTransactions is the unlocked read-only startup fallback: it inspects
// transaction markers and tombstones the live names they guard, without
// deleting, restoring, or rewriting anything.
// Caller must hold m.diskMu (write).
func (m *Manager) scanThumbTransactions() bool {
	cacheDir := m.cacheDir
	if cacheDir == "" {
		return true
	}
	entries, err := m.readRecoveryDir(cacheDir)
	if err != nil {
		return os.IsNotExist(err)
	}
	seen := make(map[string]struct{})
	var blocked []string
	for _, e := range entries {
		name := e.Name()
		live, ok := thumbTxnLiveName(name, thumbPendingPrefix)
		if !ok {
			if live, ok = thumbTxnLiveName(name, thumbRejectedPrefix); !ok {
				continue
			}
		}
		info, err := os.Lstat(filepath.Join(cacheDir, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false
		}
		if !info.Mode().IsRegular() {
			continue
		}
		liveInfo, err := os.Lstat(filepath.Join(cacheDir, live))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false
		}
		if liveInfo.Mode().IsRegular() {
			if _, dup := seen[live]; !dup {
				seen[live] = struct{}{}
				blocked = append(blocked, live)
			}
		}
	}
	m.applyRecoveryTombstones(cacheDir, blocked, false)
	return true
}

func (m *Manager) completeStartupRecoveryLocked(ok bool) {
	m.startupRecoveryRan = true
	m.recoveryOK.Store(ok)
	m.recoveryFinished.Store(true)
	m.recoveryOnce.Do(func() {
		if m.recoveryDone != nil {
			close(m.recoveryDone)
		}
	})
}

// waitStartupRecovery blocks until startup transaction recovery completes and
// reports whether the disk cache is readable. Callers must NOT hold m.diskMu.
func (m *Manager) waitStartupRecovery() bool {
	if m.cacheDir == "" {
		return false
	}
	if m.recoveryDone != nil {
		<-m.recoveryDone
	}
	return m.recoveryOK.Load()
}

// startWorkerLocked increments the live background worker count. Caller must
// hold m.mu.
func (m *Manager) startWorkerLocked() {
	if m.bgWorkers == 0 {
		m.bgIdleCh = make(chan struct{})
	}
	m.bgWorkers++
}

// finishWorker decrements the live background worker count and wakes Wait once
// all background workers have exited.
func (m *Manager) finishWorker() {
	m.mu.Lock()
	if m.bgWorkers > 0 {
		m.bgWorkers--
		if m.bgWorkers == 0 && m.bgIdleCh != nil {
			close(m.bgIdleCh)
			m.bgIdleCh = nil
		}
	}
	m.mu.Unlock()
}

// Wait blocks until startup recovery, the disk index sweep, and every
// background thumbnail, warmup, and latency worker have finished, or ctx ends.
func (m *Manager) Wait(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m.recoveryDone != nil {
		select {
		case <-m.recoveryDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if m.diskIndexDone != nil {
		select {
		case <-m.diskIndexDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for {
		m.mu.Lock()
		ch := m.bgIdleCh
		if m.bgWorkers == 0 || ch == nil {
			m.mu.Unlock()
			return nil
		}
		m.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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
	return m.installDiskIndexModeLocked(merge, true)
}

// installDiskIndexModeLocked is installDiskIndexLocked with control over quota
// enforcement. The unlocked read-only fallback passes allowEvict=false: without
// the shared cache lock it may not remove any file, not even to enforce the
// quota.
// Caller must hold m.diskMu.
func (m *Manager) installDiskIndexModeLocked(merge, allowEvict bool) bool {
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
			} else {
				delete(names, name)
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
		// A tombstoned name must never look like a servable cached thumbnail,
		// however often the directory is rescanned: serving that frame is
		// exactly what the mark prevents. It stays in diskEntries so quota
		// accounting still matches the file on disk.
		for name := range m.diskRejected {
			delete(names, name)
		}
		m.diskKeys = names
		m.staleProtectEpoch++
		m.diskOrder = order
		m.diskEntries, m.diskBytes, m.diskSinceReconcile = entries, totalBytes, 0
		evicted := false
		if merge && allowEvict {
			files, bytes := m.maxDiskFiles, m.maxDiskBytes
			m.mu.Unlock()
			evicted = m.evictDiskCacheLocked("", files, bytes)
			if evicted {
				// Publish the deletions immediately, while the shared cache lock
				// is still held and before the generation check below can discard
				// this scan. A cancellation restarts the scan on a directory that
				// already fits the quota, so a later attempt would never report
				// these removals and managers that indexed the files would keep
				// serving them from a stale index.
				m.noteSharedDiskMutationLocked()
			}
			m.mu.Lock()
			if m.gen != startGen || (m.runCtx != nil && m.runCtx.Err() != nil) {
				m.mu.Unlock()
				continue
			}
		}
		m.diskKeysReady.Store(true)
		m.mu.Unlock()
		if !evicted {
			m.recordSharedDiskStateLocked()
		}
		return true
	}
	return false
}

// recordSharedDiskStateLocked remembers the shared cache generation and the
// directory stamp the manager's freshly installed index reflects. Caller must
// hold diskMu (write).
func (m *Manager) recordSharedDiskStateLocked() {
	if m.cacheDir == "" {
		return
	}
	gen, _, known := sharedThumbCacheState(m.cacheDir)
	stamp := thumbCacheChangeStamp(m.cacheDir)
	m.mu.Lock()
	if known {
		m.diskSeenGen = gen
	}
	m.diskSeenStamp = stamp
	m.diskSeenKnown = true
	m.mu.Unlock()
}

// noteSharedDiskMutationLocked records a directory change this manager made
// while holding the shared cache lock, so its own index stays the reference
// point and other managers see a generation change. Caller must hold diskMu
// (write) and the shared cache lock.
func (m *Manager) noteSharedDiskMutationLocked() {
	if m.cacheDir == "" {
		return
	}
	gen, stamp := noteSharedThumbCacheMutation(m.cacheDir)
	m.mu.Lock()
	m.diskSeenGen, m.diskSeenStamp, m.diskSeenKnown = gen, stamp, true
	m.mu.Unlock()
}

// sharedDiskStateChanged reports whether another manager or another process
// may have changed the cache directory since this manager last reconciled its
// disk index. It is the signal that turns a stale negative lookup (or a stale
// quota index) into a filesystem read/reconciliation. Callers must not hold
// m.mu.
func (m *Manager) sharedDiskStateChanged() bool {
	if m == nil || m.cacheDir == "" {
		return false
	}
	gen, _, known := sharedThumbCacheState(m.cacheDir)
	m.mu.Lock()
	seenGen, seenStamp, seenKnown := m.diskSeenGen, m.diskSeenStamp, m.diskSeenKnown
	m.mu.Unlock()
	if !seenKnown {
		return true
	}
	if known && gen != seenGen {
		return true
	}
	// The stamp comes from the shared lock file a writer extends under the lock,
	// so it reflects committed mutations only: this manager's staging files
	// change the directory mtime but never the lock file.
	return !seenStamp.equal(thumbCacheChangeStamp(m.cacheDir))
}

// reconcileSharedDiskStateLocked rebuilds the manager's disk index when another
// manager (in-process generation) or another process (directory stamp) changed
// the cache directory. Stale tombstones whose rejected file was replaced are
// retired first so the rebuilt index can serve the replacement. It reports
// whether a rebuild was attempted and whether the directory was scanned
// successfully: a failed scan (ok=false) proves nothing about the files another
// manager committed, so quota admission must not trust the stale index or
// publish to disk. Caller must hold diskMu (write) and the shared cache lock.
func (m *Manager) reconcileSharedDiskStateLocked() (changed, ok bool) {
	if m.cacheDir == "" {
		return false, true
	}
	gen, _, known := sharedThumbCacheState(m.cacheDir)
	m.mu.Lock()
	seenGen, seenStamp, seenKnown, ready := m.diskSeenGen, m.diskSeenStamp, m.diskSeenKnown, m.diskKeysReady.Load()
	m.mu.Unlock()
	changed = !ready || !seenKnown || (known && gen != seenGen)
	if !changed && !seenStamp.equal(thumbCacheChangeStamp(m.cacheDir)) {
		changed = true
	}
	if changed {
		m.retireStaleDiskRejectedLocked()
		if !m.installDiskIndexLocked(false) {
			m.mu.Lock()
			m.diskSeenKnown = false
			m.mu.Unlock()
			return true, false
		}
	}
	m.recordSharedDiskStateLocked()
	return changed, true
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
	name := thumbDiskName(key)
	if _, rejected := m.diskRejected[name]; rejected {
		// A superseded frame survived on the live path because the file system
		// refused both its restoration and its removal. It must never be served.
		return true
	}
	if m.recoveryFinished.Load() && !m.recoveryOK.Load() {
		// Startup recovery could not inspect the cache directory: fail closed
		// to memory-only rather than reading unrecovered disk files.
		return true
	}
	if !m.diskKeysReady.Load() {
		return false
	}
	_, onDisk := m.diskKeys[name]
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
		if e.Type().IsRegular() && isManagedThumbFileName(e.Name()) {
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

// NeedsMetadataProbe reports whether key currently holds a disk-warmed
// thumbnail that has no cached source video dimensions and has not yet been
// probed in this session.
func (m *Manager) NeedsMetadataProbe(key string) bool {
	if key == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.needsMetadataProbeLocked(key)
}

func (m *Manager) needsMetadataProbeLocked(key string) bool {
	ct, ok := m.thumbs[key]
	if !ok || !ct.fromDisk {
		return false
	}
	if meta, ok := m.streamMeta[key]; ok && meta.Height > 0 {
		return false
	}
	if label, ok := m.resolutions[key]; ok && strings.TrimSpace(label) != "" {
		return false
	}
	if _, probed := m.metaProbed[key]; probed {
		return false
	}
	return true
}

func (m *Manager) markMetaProbedLocked(key string) {
	if key == "" {
		return
	}
	if m.metaProbed == nil {
		m.metaProbed = make(map[string]struct{})
	} else if _, exists := m.metaProbed[key]; !exists && len(m.metaProbed) >= maxResolutionEntries {
		for k := range m.metaProbed {
			delete(m.metaProbed, k)
			break
		}
	}
	m.metaProbed[key] = struct{}{}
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
		latCancels := m.clearPendingLocked()
		staleWarmups := m.invalidateStaleWarmupsLocked()
		oldCancel := m.runCancel
		m.runCtx, m.runCancel = context.WithCancel(context.Background())
		cancels := make([]context.CancelFunc, 0, len(m.activeRun))
		for _, fn := range m.activeRun {
			cancels = append(cancels, fn)
		}
		slotWake := m.takeLatencySlotWakeLocked()
		m.mu.Unlock()
		for _, cb := range staleWarmups {
			cb(nil, false, thumbDiskSnapshot{})
		}
		if oldCancel != nil {
			oldCancel()
		}
		for _, fn := range cancels {
			fn()
		}
		for _, fn := range latCancels {
			fn()
		}
		if slotWake != nil {
			slotWake()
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

// FilterStateSnapshot captures per-channel latency, resolution/stream metadata,
// in-memory thumbnail presence, and probe busy/cooldown state under a single
// Manager.mu acquisition so callers rebuilding large channel lists avoid O(N)
// per-field lock acquisitions.
type FilterStateSnapshot struct {
	Latency        LatencyEntry
	StreamMeta     StreamMeta
	Resolution     string
	HasLatency     bool
	HasStreamMeta  bool
	HasMemoryThumb bool
	NeedsMetaProbe bool
	ThumbBusy      bool
	LatencyBusy    bool
}

// SnapshotFilterStates captures filter-relevant state for all keys under one
// Manager.mu acquisition.
func (m *Manager) SnapshotFilterStates(keys []string, now time.Time) []FilterStateSnapshot {
	if len(keys) == 0 {
		return nil
	}
	return m.SnapshotFilterStatesInto(make([]FilterStateSnapshot, len(keys)), keys, now)
}

// SnapshotFilterStatesInto fills dst (growing it if needed) with filter states
// for all keys under one Manager.mu acquisition.
func (m *Manager) SnapshotFilterStatesInto(dst []FilterStateSnapshot, keys []string, now time.Time) []FilterStateSnapshot {
	n := len(keys)
	if cap(dst) < n {
		dst = make([]FilterStateSnapshot, n)
	} else {
		dst = dst[:n]
		clear(dst)
	}
	if m == nil || n == 0 {
		return dst
	}
	if now.IsZero() {
		now = time.Now()
	}
	m.mu.Lock()
	hasLat := len(m.latencies) > 0
	hasMeta := len(m.streamMeta) > 0
	hasRes := len(m.resolutions) > 0
	hasThumbs := len(m.thumbs) > 0
	hasInFlight := len(m.inFlight) > 0
	hasFailed := len(m.failedAt) > 0
	hasLatInFlight := len(m.latInFlight) > 0
	expiredAny := false

	for i, key := range keys {
		if key == "" {
			continue
		}
		s := &dst[i]
		if hasLat {
			if node := m.latencies[key]; node != nil {
				if now.Before(node.entry.ExpiresAt()) {
					s.Latency = node.entry
					s.HasLatency = true
					s.LatencyBusy = true
				} else {
					m.deleteLatencyNodeLocked(node)
					expiredAny = true
				}
			}
		}
		if !s.LatencyBusy && hasLatInFlight {
			if job := m.latInFlight[key]; job != nil && job.hasLiveWaiterLocked() {
				s.LatencyBusy = true
			}
		}
		if hasMeta {
			if meta, ok := m.streamMeta[key]; ok && (meta.Width > 0 || meta.Height > 0 || meta.FPS > 0) {
				s.StreamMeta = meta
				s.HasStreamMeta = true
			}
		}
		if hasRes {
			if label, ok := m.resolutions[key]; ok && label != "" {
				s.Resolution = label
			}
		}
		if hasThumbs {
			if ct, ok := m.thumbs[key]; ok {
				s.HasMemoryThumb = true
				if ct.fromDisk && s.StreamMeta.Height <= 0 && strings.TrimSpace(s.Resolution) == "" {
					if _, probed := m.metaProbed[key]; !probed {
						s.NeedsMetaProbe = true
					}
				}
			}
		}
		if hasInFlight {
			if _, busy := m.inFlight[key]; busy {
				s.ThumbBusy = true
			}
		}
		if !s.ThumbBusy && hasFailed {
			if failedAt, cooling := m.failedAt[key]; cooling && now.Sub(failedAt) < thumbnailFailCooldown {
				s.ThumbBusy = true
			}
		}
	}
	if expiredAny {
		m.probeRev.Add(1)
	}
	m.mu.Unlock()
	return dst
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
	if job := m.latInFlight[key]; job != nil && job.hasLiveWaiterLocked() {
		latBusy = true
	} else if _, cached := m.getLatencyLocked(key); cached {
		latBusy = true
	}
	return thumbBusy, latBusy
}

// IsThumbnailCooling reports whether key recently failed thumbnail capture and
// is inside its failure cooldown window (and not currently in flight or warming).
func (m *Manager) IsThumbnailCooling(key string) bool {
	if key == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inFlight[key] != nil {
		return false
	}
	if _, warming := m.warmups[key]; warming {
		return false
	}
	failedAt, cooling := m.failedAt[key]
	return cooling && time.Since(failedAt) < thumbnailFailCooldown
}

// IsThumbnailWarming reports whether a background disk-cache promotion is
// currently scheduled or running for key.
func (m *Manager) IsThumbnailWarming(key string) bool {
	if key == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, warming := m.warmups[key]
	return warming
}

// LatencyPending reports whether a probe for key is queued or running, even
// when an earlier measurement is still in the cache.
func (m *Manager) LatencyPending(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	job := m.latInFlight[key]
	return job != nil && job.hasLiveWaiterLocked()
}

// GetThumbnail returns an already-cached decoded image from memory or disk.
// A disk read holds the shared cache lock, so it can never observe a frame a
// publishing manager has not committed (or is about to roll back), and it
// revalidates the transaction markers and file identity before promoting the
// decoded image into memory.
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
	knownAbsent := m.diskKeyKnownAbsentLocked(key)
	m.mu.Unlock()

	cacheDir := m.cacheDir
	if cacheDir == "" {
		return nil, false
	}
	forceDisk := false
	if knownAbsent {
		// A stale index from another manager's commit must not mask a frame that
		// is already on disk.
		if !m.sharedDiskStateChanged() {
			return nil, false
		}
		forceDisk = true
	}
	// Gate disk reads on startup recovery so an interrupted publication left by
	// a crashed process can never be observed or cached. If startup recovery
	// could not inspect cacheDir, fail closed to memory-only.
	if !m.waitStartupRecovery() {
		return nil, false
	}

	// Tests use this hook to land a competing promotion before the decode is
	// published. It must run before any cache lock is taken because it may call
	// back into the manager, including its disk paths.
	if hook := m.testBeforeDiskCommit; hook != nil {
		hook()
	}

	// Hold diskMu.RLock across reading the disk file and capturing (gen, keyVer, epoch) so ClearCache
	// cannot interleave its generation increment and os.Remove between our snapshot and ReadFile.
	m.diskMu.RLock()
	defer m.diskMu.RUnlock()
	if !m.recoveryOK.Load() {
		return nil, false
	}
	// Coordinate with publishers in this and other processes. A read-only cache
	// has no lock file; fall back to marker-checked reads there.
	unlockCache, _, err := lockThumbCacheForRead(context.Background(), cacheDir)
	if err != nil {
		return nil, false
	}
	if unlockCache != nil {
		defer unlockCache()
	}
	stale := m.sharedDiskStateChanged()

	m.mu.Lock()
	if ct, ok := m.thumbs[key]; ok {
		m.touchThumbLocked(ct)
		img := ct.img
		m.mu.Unlock()
		return img, true
	}
	// The index may have been published while we waited for diskMu; re-check so
	// a key the snapshot proves absent still skips the read.
	if !forceDisk && !stale && m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		return nil, false
	}
	snap := m.diskSnapshotLocked(thumbDiskName(key))
	m.mu.Unlock()

	p := m.diskPath(key)
	if thumbDiskTxnBlocksServe(p) {
		return nil, false
	}
	raw, fi, err := readBoundedThumbFile(p, maxThumbFileBytes)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	img, err := decodeBoundedThumb(raw)
	if err != nil {
		return nil, false
	}
	meta, _ := extractThumbStreamMeta(raw)
	// Revalidate before promoting: the lock makes this authoritative for
	// cooperating writers, and for a read-only fallback it is a best-effort
	// check that the file did not turn into a transaction or a replacement.
	if thumbDiskTxnBlocksServe(p) || !thumbDiskFileUnchanged(p, fi) {
		return nil, false
	}
	if m.thumbRejectedBlocksServe(p, fi) {
		return nil, false
	}
	return m.finishDiskThumbLoadMetaLocked(key, img, meta, p, fi.ModTime(), snap)
}

// thumbDiskTxnBlocksServe reports whether a pending or rejected transaction
// marker still guards path, so the frame at the live name is uncommitted or
// explicitly rejected and must not be served. Only regular marker files count:
// recovery ignores directories, symlinks and other non-regular files planted at
// a marker name, and a good live thumbnail next to one stays readable.
func thumbDiskTxnBlocksServe(path string) bool {
	return thumbRegularFile(thumbPendingName(path)) || thumbRegularFile(thumbRejectedName(path))
}

// thumbRejectedBlocksServe reports whether the tombstone for path's name still
// guards the file the read consumed. A read that a stale index let through (a
// negative lookup is bypassed as soon as another manager commits) must consult
// the tombstone identity independently of index freshness, or a rejected frame
// whose removal and persistent marker both failed could be served. When the
// live name now holds a different file, the mark can no longer protect anything
// and is retired; when the identity cannot be read, refusing stays the only
// safe answer.
func (m *Manager) thumbRejectedBlocksServe(path string, info os.FileInfo) bool {
	name := filepath.Base(path)
	m.mu.Lock()
	_, rejected := m.diskRejected[name]
	stamp, haveStamp := m.diskRejectedIdent[name]
	m.mu.Unlock()
	if !rejected {
		return false
	}
	if !haveStamp {
		return true
	}
	if !stamp.provesReplacement(path, info) {
		return true
	}
	m.mu.Lock()
	if cur, ok := m.diskRejectedIdent[name]; ok && cur == stamp {
		m.clearDiskRejectedLocked(name)
	}
	m.mu.Unlock()
	return false
}

// thumbDiskFileUnchanged reports whether path still names the regular file
// described by info, which is the file a decode consumed.
func thumbDiskFileUnchanged(path string, info os.FileInfo) bool {
	if info == nil {
		return false
	}
	cur, err := os.Lstat(path)
	if err != nil || !cur.Mode().IsRegular() {
		return false
	}
	return os.SameFile(info, cur)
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
	knownAbsent := m.diskKeyKnownAbsentLocked(key)
	cacheDir := m.cacheDir
	m.mu.Unlock()
	staleIndex := knownAbsent && m.sharedDiskStateChanged()
	if knownAbsent && !staleIndex {
		return false
	}

	if cacheDir == "" {
		return false
	}
	if !m.waitStartupRecovery() {
		return false
	}

	m.diskMu.RLock()
	if !m.recoveryOK.Load() {
		m.diskMu.RUnlock()
		return false
	}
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
	if !staleIndex && m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return false
	}
	_, invalidated := m.stale[key]
	m.mu.Unlock()

	p := m.diskPath(key)
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		m.diskMu.RUnlock()
		return false
	}
	if hook := m.testThumbStaleAfterStat; hook != nil {
		hook()
	}
	// Keep diskMu held across the stat and the unservable decisions. A
	// publication that replaces this frame and binds a tombstone to the
	// replacement must not interleave between them: comparing the older stat's
	// identity against the newer tombstone would look like a proven
	// replacement and clear the mark, making the rejected frame servable.
	// A file that readers would refuse is not a cached thumbnail: an
	// uncommitted or rejected transaction marker (which the index does not
	// reflect) and a tombstone bound to this exact file both make it
	// unservable, so report it absent instead of stale. Without this a shared
	// state change would bypass the tombstone check above and callers would
	// treat a rejected artifact as a cached frame.
	blocked := thumbDiskTxnBlocksServe(p) || m.thumbRejectedBlocksServe(p, fi)
	m.diskMu.RUnlock()
	if blocked {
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

// CachedThumbnailKeys returns up to limit distinct keys resident in memory or
// present in the disk index. Callers can prepare invalidation first to refresh
// the index without decoding thumbnails.
func (m *Manager) CachedThumbnailKeys(keys []string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	var cached []string
	seen := make(map[string]struct{}, min(len(keys), limit))
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			continue
		}
		var name string
		if m.cacheDir != "" {
			name = thumbDiskName(key)
		}
		m.mu.Lock()
		_, inMemory := m.thumbs[key]
		_, onDisk := m.diskKeys[name]
		m.mu.Unlock()
		if inMemory || onDisk {
			cached = append(cached, key)
			seen[key] = struct{}{}
			if len(cached) == limit {
				break
			}
		}
	}
	return cached
}

// InvalidateThumbnails marks cached thumbnails for keys as stale without clearing currently
// displayed bitmaps, and resets failure cooldowns so background refreshes run promptly.
func (m *Manager) InvalidateThumbnails(keys []string) {
	if invalidate := m.PrepareThumbnailInvalidation(keys); invalidate != nil {
		invalidate()
	}
}

// PrepareThumbnailInvalidation refreshes the disk index and returns the
// in-memory invalidation to apply once the caller has validated its request.
// The returned function does no disk I/O. The caller must keep keys immutable.
func (m *Manager) PrepareThumbnailInvalidation(keys []string) func() {
	if len(keys) == 0 {
		return nil
	}
	// Refresh the disk-cache mirror before taking m.mu: the stale-map eviction
	// below must be able to keep a mark for every disk-backed key, and the
	// directory scan must never happen while the render-path lock is held.
	m.refreshDiskKeys()
	// Prehash outside m.mu so a playlist refresh cannot stall lookups behind
	// thousands of hashes while the render-path lock is held. Short-circuit
	// when the disk-cache mirror is empty to skip 20k SHA-256 hashes altogether.
	var diskNames []string
	if m.cacheDir != "" {
		m.mu.Lock()
		hasDiskKeys := len(m.diskKeys) > 0
		m.mu.Unlock()
		if hasDiskKeys {
			diskNames = make([]string, len(keys))
			for i, key := range keys {
				if key != "" {
					diskNames[i] = thumbDiskName(key)
				}
			}
		}
	}
	return func() { m.invalidateThumbnails(keys, diskNames) }
}

func (m *Manager) invalidateThumbnails(keys, diskNames []string) {
	oversized := len(keys) > maxThumbVersionEntries
	m.mu.Lock()
	defer m.mu.Unlock()
	if oversized {
		// One epoch advance covers the whole batch. The version maps hold only
		// maxThumbVersionEntries keys, so bumping per key would clear them and
		// advance the epoch dozens of times while the batch runs; a single bump
		// already invalidates every snapshot taken before this call, and every
		// load that starts afterwards captures the new epoch.
		clear(m.thumbInvalidVer)
		m.thumbInvalidEpoch++
		clear(m.thumbVer)
		m.thumbVerEpoch++
		m.rebuildStaleForBatchLocked(keys, diskNames)
	} else if m.cacheDir != "" && len(diskNames) == 0 && len(m.diskKeys) == 0 {
		// Disk mirror was empty (no precomputed diskNames): advance the disk
		// version epoch once so any concurrent disk read snapshot is invalidated
		// without hashing every key under m.mu.
		clear(m.thumbVer)
		m.thumbVerEpoch++
	}
	hasPrehashed := len(diskNames) == len(keys)
	hasDiskKeys := len(m.diskKeys) > 0
	for i, key := range keys {
		if key == "" {
			continue
		}
		if !oversized {
			var dn string
			hasDN := false
			if hasPrehashed {
				dn = diskNames[i]
				hasDN = dn != ""
			} else if hasDiskKeys {
				dn = thumbDiskName(key)
				hasDN = true
			}
			m.markStaleWithDiskNameLocked(key, dn, hasDN)
			m.bumpThumbInvalidVerLocked(key)
			if m.cacheDir != "" && hasDN {
				m.bumpThumbVerLocked(dn)
			}
		}
		if _, ok := m.failedAt[key]; ok {
			delete(m.failedAt, key)
			m.failedOrder.remove(key)
		}
		delete(m.metaProbed, key)
		if job := m.inFlight[key]; job != nil {
			delete(m.inFlight, key)
			if cancel := m.activeRun[job]; cancel != nil {
				cancel()
			}
		}
	}
	m.pending = slices.DeleteFunc(m.pending, func(job *thumbJob) bool { return m.inFlight[job.key] != job })
}

// rebuildStaleForBatchLocked replaces the stale-mark set for an invalidation
// batch larger than the stale-map bound. Every mark that still matters survives
// (resident in memory or present in the mirrored disk cache) using precomputed
// diskName values so ZERO SHA-256 hashes execute under m.mu.
func (m *Manager) rebuildStaleForBatchLocked(keys, diskNames []string) {
	hasDiskKeys := len(m.diskKeys) > 0
	hasPrehashed := len(diskNames) == len(keys)
	oldStale := m.stale
	m.stale = make(map[string]*staleNode, min(len(oldStale)+len(keys), maxStaleEntries+len(m.thumbs)+len(m.diskKeys)))
	m.staleEvictHead, m.staleEvictTail = nil, nil
	m.staleProtHead, m.staleProtTail = nil, nil
	m.staleFree = nil

	for key, node := range oldStale {
		if node == nil {
			continue
		}
		dn := node.diskName
		hasDN := node.hasDisk
		if !hasDN && hasDiskKeys {
			dn = thumbDiskName(key)
			hasDN = true
		}
		if m.staleIsProtectedLocked(key, dn, hasDN) {
			node.diskName = dn
			node.hasDisk = hasDN
			node.prev, node.next = nil, nil
			m.staleLinkLocked(node, true)
			m.stale[key] = node
		}
	}
	for i, key := range keys {
		if key == "" {
			continue
		}
		if _, marked := m.stale[key]; marked {
			continue
		}
		var dn string
		hasDN := false
		if hasPrehashed {
			dn = diskNames[i]
			hasDN = dn != ""
		} else if hasDiskKeys {
			dn = thumbDiskName(key)
			hasDN = true
		}
		protected := m.staleIsProtectedLocked(key, dn, hasDN)
		if !protected && len(m.stale) >= maxStaleEntries {
			continue
		}
		node := &staleNode{key: key, diskName: dn, hasDisk: hasDN}
		m.staleLinkLocked(node, protected)
		m.stale[key] = node
	}
	m.staleProtCheckedEpoch = m.staleProtectEpoch
}

// InvalidateLatencies removes cached latency results for keys so subsequent
// probes measure fresh latency without disturbing other configs' caches.
func (m *Manager) InvalidateLatencies(keys []string) {
	if len(keys) == 0 {
		return
	}
	m.mu.Lock()
	invalidated := false
	var cancels []context.CancelFunc
	for _, key := range keys {
		if key == "" {
			continue
		}
		if node := m.latencies[key]; node != nil {
			m.deleteLatencyNodeLocked(node)
			invalidated = true
		}
		if job := m.latInFlight[key]; job != nil {
			delete(m.latInFlight, key)
			job.stopWaitersLocked()
			invalidated = true
			if job.probeCancel != nil {
				cancels = append(cancels, job.probeCancel)
			}
		}
	}
	if invalidated {
		m.probeRev.Add(1)
	}
	cancels = append(cancels, m.prunePendingLatencyLocked()...)
	slotWake := m.takeLatencySlotWakeLocked()
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	if slotWake != nil {
		slotWake()
	}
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
	defer m.diskMu.Unlock()
	unlockCache, err := lockThumbCache(m.cacheDir)
	if err != nil {
		return
	}
	defer unlockCache()
	if !m.ensureStartupRecoveryLocked() {
		// Retry inspecting cacheDir before exposing the disk index.
		if !m.recoverThumbTransactions() {
			m.mu.Lock()
			m.diskKeysReady.Store(false)
			m.mu.Unlock()
			return
		}
		m.recoveryOK.Store(true)
	}
	m.installDiskIndexLocked(false)
}

var (
	errFileNotRegular = errors.New("not a regular file")
	errFileTooLarge   = errors.New("file exceeds size limit")
)

// readBoundedRegularFile reads a regular file without trusting a pre-read Stat
// alone: it verifies regularity and size on the opened descriptor and bounds
// the read via io.LimitReader(f, maxBytes+1) so a growing or replaced file can
// never allocate past maxBytes+1.
func readBoundedRegularFileWithInfo(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	return readBoundedFile(path, maxBytes, os.Stat, openPreviewFile)
}

// readBoundedThumbFile checks the managed path without following symlinks,
// then checks the descriptor so a replacement between lookup and open is safe.
func readBoundedThumbFile(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	return readBoundedFile(path, maxBytes, os.Lstat, openPreviewFileNoFollow)
}

func readBoundedFile(path string, maxBytes int64, stat func(string) (os.FileInfo, error), open func(string) (*os.File, error)) ([]byte, os.FileInfo, error) {
	if maxBytes <= 0 {
		return nil, nil, errFileTooLarge
	}
	if pre, err := stat(path); err != nil {
		return nil, nil, err
	} else if !pre.Mode().IsRegular() {
		return nil, nil, errFileNotRegular
	}
	f, err := open(path)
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

// stageThumbBackupCopy copies a verified regular backup file into a synced
// temporary file in cacheDir so rollback can replace the live path without
// consuming the backup before transaction markers are retired.
func stageThumbBackupCopy(cacheDir, backupPath string) (string, error) {
	raw, info, err := readBoundedThumbFile(backupPath, maxThumbFileBytes)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", io.ErrUnexpectedEOF
	}
	f, err := os.CreateTemp(cacheDir, ".tmp-restore-*.jpg")
	if err != nil {
		return "", err
	}
	stagePath := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = fileops.Remove(stagePath)
		}
	}()
	if _, err := f.Write(raw); err != nil {
		return "", err
	}
	if err := os.Chtimes(stagePath, info.ModTime(), info.ModTime()); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return stagePath, nil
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
// recoverThumbTransactions resolves the durable transaction state a crashed or
// failed commit left in the cache directory, before the stale-temp sweep and
// the disk index run. A pending marker means a publication reached the live
// path but was never verified, so the previous thumbnail in the backup is put
// back (or the unverified frame is moved off the live path); a rejected marker
// means the commit refused the frame, with the same undo. A live name that can
// be neither restored nor cleared stays tombstoned for this manager, so a fresh
// start never serves a frame a commit reported as rejected. Plain backups with
// no marker are restored only when the live path is still empty, using an
// atomic no-clobber move. It returns whether cacheDir could be inspected; on
// read failure callers keep disk access failed closed (memory-only).
// Caller must hold m.diskMu (write) and the shared cache-directory lock.
func (m *Manager) recoverThumbTransactions() bool {
	cacheDir := m.cacheDir
	if cacheDir == "" {
		return true
	}
	entries, err := m.readRecoveryDir(cacheDir)
	if err != nil {
		return os.IsNotExist(err)
	}
	type thumbTxn struct {
		live     string
		pending  string
		rejected string
		backup   string
	}
	txns := make(map[string]*thumbTxn)
	get := func(live string) *thumbTxn {
		t := txns[live]
		if t == nil {
			t = &thumbTxn{live: live}
			txns[live] = t
		}
		return t
	}
	for _, e := range entries {
		name := e.Name()
		info, err := os.Lstat(filepath.Join(cacheDir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if live, ok := thumbTxnLiveName(name, thumbPendingPrefix); ok {
			get(live).pending = name
		} else if live, ok := thumbTxnLiveName(name, thumbRejectedPrefix); ok {
			get(live).rejected = name
		} else if live, ok := thumbTxnLiveName(name, thumbBackupPrefix); ok {
			get(live).backup = name
		}
	}
	changed := false
	var blocked []string
	for _, t := range txns {
		var modified, stuck bool
		switch {
		case t.pending != "":
			modified, stuck = m.resolveThumbPublication(cacheDir, t.live, t.pending, t.backup)
		case t.rejected != "":
			modified, stuck = m.resolveThumbRejection(cacheDir, t.live, t.backup)
		default:
			modified, stuck = m.restoreThumbBackupNoClobber(filepath.Join(cacheDir, t.live), filepath.Join(cacheDir, t.backup))
		}
		changed = changed || modified
		if stuck {
			blocked = append(blocked, t.live)
		}
	}
	m.applyRecoveryTombstones(cacheDir, blocked, changed)
	if changed {
		// Recovery restored or removed cache files. Publish that mutation to the
		// shared generation and lock-file stamp so a manager that already
		// indexed this directory (or another process holding the lock) notices
		// the directory changed under it instead of trusting a stale index.
		m.noteSharedDiskMutationLocked()
	}
	return true
}

// resolveThumbPublication undoes a publication whose pending marker proves the
// commit never verified the frame at the live path. The previous thumbnail in
// the backup is restored via a staged copy while preserving the backup until
// every marker is retired; otherwise the unverified frame is moved off the live
// name. It reports whether disk state changed and whether the live frame is
// stuck and must be tombstoned by the caller.
func (m *Manager) resolveThumbPublication(cacheDir, live, pending, backup string) (modified, stuck bool) {
	livePath := filepath.Join(cacheDir, live)
	pendingPath := filepath.Join(cacheDir, pending)
	rejectedPath := filepath.Join(cacheDir, thumbRejectedPrefix+live)
	if !thumbRegularFile(pendingPath) {
		return false, false
	}
	if info, err := os.Lstat(livePath); !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular()) {
		return false, true
	}
	if owned, matched := m.checkRestoreOwnerPending(livePath, pendingPath); owned {
		if !matched {
			if thumbPathExists(livePath) {
				// Another writer created livePath; retire our stale restore
				// marker without overwriting or removing their file.
				retired, _, _ := m.finishThumbTxn(livePath, pendingPath)
				return true, !retired
			}
			// livePath is absent: retire our restore-owner marker first, then
			// restore backup via atomic no-clobber so we never clobber a
			// concurrent writer.
			if retired, _, _ := m.finishThumbTxn(livePath, pendingPath); !retired {
				return true, true
			}
			if backup != "" {
				backupPath := filepath.Join(cacheDir, backup)
				_, restoreStuck := m.restoreThumbBackupNoClobber(livePath, backupPath)
				return true, restoreStuck
			}
			return true, false
		}
	}
	if backup != "" {
		backupPath := filepath.Join(cacheDir, backup)
		if restored, retired := m.restoreThumbBackupPreserve(livePath, backupPath, pendingPath); restored {
			return true, !retired
		}
	}
	if m.removeThumbLivePath(livePath, thumbQuarantineName(livePath)) {
		return true, !m.finishThumbRemovalAfterRecovery(livePath, pendingPath)
	}
	// The unverified frame is stuck at the live name. Promote the pending
	// marker to a rejection marker (only when the destination is absent or a
	// regular file) so the next start does not have to reconstruct the
	// transaction from the backup's presence; when promotion fails the pending
	// marker itself still blocks the name.
	if !thumbPathExists(rejectedPath) || thumbRegularFile(rejectedPath) {
		_ = m.publishDiskFile("mark-rejected", pendingPath, rejectedPath)
		syncDirBestEffort(cacheDir)
	}
	return true, true
}

// resolveThumbRejection undoes a rejected publication: the previous thumbnail
// is restored via a staged copy when a valid backup exists (keeping the backup
// intact until the marker is retired), otherwise the rejected frame is moved
// off the live path. It reports whether disk state changed and whether the
// rejected frame is stuck and must be tombstoned by the caller.
func (m *Manager) resolveThumbRejection(cacheDir, live, backup string) (modified, stuck bool) {
	livePath := filepath.Join(cacheDir, live)
	rejectedPath := filepath.Join(cacheDir, thumbRejectedPrefix+live)
	if !thumbRegularFile(rejectedPath) {
		return false, false
	}
	if info, err := os.Lstat(livePath); !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular()) {
		return false, true
	}
	if backup != "" {
		backupPath := filepath.Join(cacheDir, backup)
		if restored, retired := m.restoreThumbBackupPreserve(livePath, backupPath, ""); restored {
			return true, !retired
		}
	}
	if m.removeThumbLivePath(livePath, thumbQuarantineName(livePath)) {
		return true, !m.finishThumbRemovalAfterRecovery(livePath, "")
	}
	return true, true
}

const (
	thumbRestoreOwnerPrefix = "restore-owner:"
	thumbRestoreCopyIntent  = "restore-copy-intent\n"
)

func formatRestoreOwnerMarker(info os.FileInfo) ([]byte, bool) {
	dev, ino, ok := thumbFileIdentity(info)
	if !ok {
		return nil, false
	}
	return []byte(fmt.Sprintf("%s%d:%d\n", thumbRestoreOwnerPrefix, dev, ino)), true
}

func parseRestoreOwnerMarker(raw []byte) (dev, ino uint64, ok bool) {
	s := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(s, thumbRestoreOwnerPrefix) {
		return 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(s, thumbRestoreOwnerPrefix), ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	d, err1 := strconv.ParseUint(parts[0], 10, 64)
	i, err2 := strconv.ParseUint(parts[1], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return d, i, true
}

// checkRestoreOwnerPending identifies an exclusive-copy recovery marker.
// It matches an intent only to an empty live file, and matches an ownership
// checkpoint only to the file identity recorded in the marker.
func (m *Manager) checkRestoreOwnerPending(livePath, pendingPath string) (owned, matched bool) {
	f, err := openPreviewFileNoFollow(pendingPath)
	if err != nil {
		return false, false
	}
	raw, readErr := readBoundedReader(f, 256)
	_ = f.Close()
	if readErr != nil || len(raw) == 0 {
		return false, false
	}
	if string(raw) == thumbRestoreCopyIntent {
		// Before the identity checkpoint, an interrupted copy can leave
		// only an empty file. Preserve any usable frame from another writer.
		info, err := os.Lstat(livePath)
		return true, err == nil && info.Mode().IsRegular() && info.Size() == 0
	}
	wantDev, wantIno, ok := parseRestoreOwnerMarker(raw)
	if !ok {
		return false, false
	}
	info, err := os.Lstat(livePath)
	if err != nil || !info.Mode().IsRegular() {
		return true, false
	}
	gotDev, gotIno, idOK := thumbFileIdentity(info)
	return true, idOK && gotDev == wantDev && gotIno == wantIno
}

// restoreThumbBackupNoClobber puts a plain backup (no transaction marker) back
// only when the live path is still empty. The no-clobber move can never
// overwrite a live file another process created concurrently; a failed restore
// leaves the backup in place for the next start. A collision that retires this
// restore's own marker reports mutated even though the backup was not
// restored: the marker removal changed the shared directory state other
// managers' negative lookups depend on.
func (m *Manager) restoreThumbBackupNoClobber(live, backup string) (mutated, stuck bool) {
	if thumbPathExists(live) || !thumbRegularFile(backup) {
		return false, false
	}
	dir := filepath.Dir(live)
	stage, err := stageThumbBackupCopy(dir, backup)
	if err != nil {
		return false, false
	}
	defer fileops.Remove(stage)
	var pending string
	prepare := func() error {
		path := thumbPendingName(live)
		if thumbPathExists(path) {
			return os.ErrExist
		}
		if supported, err := syncDirectoryFn(dir); err != nil {
			return err
		} else if !supported {
			return errors.ErrUnsupported
		}
		if err := m.publishRestoreCopyMarker(path, []byte(thumbRestoreCopyIntent)); err != nil {
			// A marker that reached the directory despite the reported failure
			// must still be retired by the cleanup path below.
			if thumbPathExists(path) {
				pending = path
			}
			return err
		}
		pending = path
		return nil
	}
	checkpoint := func(created os.FileInfo) error {
		// Upgrade the copy intent to an identity claim before any bytes are
		// copied. Atomic marker replacement preserves a complete intent or
		// identity claim even if the process exits in this transition.
		payload, ok := formatRestoreOwnerMarker(created)
		if !ok {
			return errors.ErrUnsupported
		}
		pending = thumbPendingName(live)
		return m.publishRestoreCopyMarker(pending, payload)
	}
	if m.testRestoreNoClobber != nil {
		err = m.testRestoreNoClobber(stage, live, prepare, checkpoint)
	} else {
		err = fileops.RestoreNoClobberWithCopyRecovery(stage, live, prepare, checkpoint)
	}
	if err != nil {
		if pending == "" {
			// Atomic no-clobber failed or O_EXCL collided with another writer
			// before any recovery marker was created.
			return false, false
		}
		if !thumbPathExists(live) {
			return false, !m.finishThumbRemoval(live, pending)
		}
		// The destination exists although this restore did not publish it: an
		// exclusive-copy collision left another writer's valid thumbnail there.
		// Our intent/ownership marker no longer describes the live file, so
		// retire it instead of tombstoning a frame this restore never touched.
		if owned, matched := m.checkRestoreOwnerPending(live, pending); owned && !matched {
			if !m.retireThumbRestoreMarker(live, pending) {
				return false, true
			}
			// The retired marker is a directory mutation in its own right: a
			// manager that cached a negative lookup before the foreign frame
			// appeared must reconcile even though this restore did not publish
			// the backup.
			return true, false
		}
		return false, true
	}
	if _, err := m.syncThumbDir("sync-restore", dir); err != nil {
		m.retainThumbBackup(backup)
		return true, true
	}
	retired, durable, _ := m.finishThumbTxn(live, pending)
	m.cleanupThumbBackup(backup, retired && durable)
	return true, !retired
}

// publishRestoreCopyMarker writes a complete payload before it can be seen
// at the pending name. The copy may proceed only after the rename is durable.
func (m *Manager) publishRestoreCopyMarker(path string, payload []byte) error {
	durable, err := m.publishThumbMarkerData("restore-checkpoint", path, payload)
	if err == nil && !durable {
		return errors.ErrUnsupported
	}
	return err
}

func (m *Manager) publishThumbMarkerData(op, path string, payload []byte) (bool, error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-restore-marker-*.jpg")
	if err != nil {
		return false, err
	}
	defer fileops.Remove(f.Name())
	_, err = f.Write(payload)
	if err == nil {
		err = m.syncThumbFile("sync-marker", f)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return false, err
	}
	if err := m.publishDiskFile(op, f.Name(), path); err != nil {
		return false, err
	}
	return m.syncThumbDir("sync-checkpoint", dir)
}

// removeThumbLivePath moves a verified regular file at path off its live name
// into the sweepable quarantine name, falling back to an ordinary delete. It
// refuses to touch non-regular files and reports whether the live name is now
// free.
func (m *Manager) removeThumbLivePath(path, quarantine string) bool {
	if !thumbPathExists(path) {
		return true
	}
	if !thumbRegularFile(path) {
		return false
	}
	if !thumbPathExists(quarantine) || thumbRegularFile(quarantine) {
		if err := m.publishDiskFile("quarantine", path, quarantine); err == nil {
			syncDirBestEffort(filepath.Dir(path))
			_ = m.removeDiskFile("cleanup", quarantine)
			syncDirBestEffort(filepath.Dir(path))
			return true
		}
	}
	if err := m.removeDiskFile("remove", path); err == nil {
		syncDirBestEffort(filepath.Dir(path))
		return true
	}
	return !thumbPathExists(path)
}

// thumbRegularFile reports whether path is a regular file and not a symlink or
// directory. Recovery and the sweep refuse to move anything else.
func thumbRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// thumbPathExists also treats an inspection error as possible presence.
func thumbPathExists(path string) bool {
	_, err := os.Lstat(path)
	return !os.IsNotExist(err)
}

// sweepStaleTempFilesOlderThan removes staging files aged past maxAge and
// returns the backup names whose unlink the caller must track, plus whether any
// file was removed at all (the shared-cache mutation signal).
func sweepStaleTempFilesOlderThan(cacheDir string, maxAge time.Duration, protected ...map[string]struct{}) (removedBackups []string, removedAny bool) {
	if cacheDir == "" {
		return nil, false
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil, false
	}
	cutoff := time.Now().Add(-maxAge)
	dirSynced := false
	dirDurable := false
	for _, e := range entries {
		name := e.Name()
		if !isStaleTempThumbFileName(name) {
			continue
		}
		if _, ok := thumbTxnLiveName(name, thumbPendingPrefix); ok {
			// Durable transaction state: only recovery may resolve it.
			continue
		}
		if _, ok := thumbTxnLiveName(name, thumbRejectedPrefix); ok {
			continue
		}
		isBackup := false
		if live, ok := thumbTxnLiveName(name, thumbBackupPrefix); ok {
			isBackup = true
			var retained bool
			if len(protected) > 0 {
				_, retained = protected[0][name]
			}
			if retained || !thumbBackupObsolete(cacheDir, live) {
				continue
			}
		}
		fi, infoErr := e.Info()
		if infoErr != nil || !fi.Mode().IsRegular() {
			continue
		}
		if !fi.ModTime().Before(cutoff) {
			continue
		}
		if isBackup {
			// Only reclaim an obsolete backup when the directory actually
			// supports a durability barrier and the sync succeeds; on
			// platforms without directory sync (e.g. Windows) backups retained
			// by an earlier manager must survive restart.
			if !dirSynced {
				dirSynced = true
				durable, syncErr := syncDirectoryFn(cacheDir)
				dirDurable = syncErr == nil && durable
			}
			if !dirDurable {
				continue
			}
		}
		if err := os.Remove(filepath.Join(cacheDir, name)); err == nil {
			removedAny = true
			if isBackup {
				removedBackups = append(removedBackups, name)
			}
		}
	}
	if len(removedBackups) > 0 {
		// Sync the directory after unlinking aged backups so subsequent
		// ClearCache or quota eviction cannot remove a live file before its
		// backup removal is durable. Return any unflushed backup names so the
		// caller tracks them in diskUnflushedBackupUnlinks.
		if postDurable, postErr := syncDirectoryFn(cacheDir); postErr == nil && postDurable {
			return nil, removedAny
		}
	}
	return removedBackups, removedAny
}

// thumbBackupObsolete reports whether a backup can be reclaimed: its live name
// holds a nonempty regular file and no transaction marker refers to the pair.
func thumbBackupObsolete(cacheDir, live string) bool {
	path := filepath.Join(cacheDir, live)
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 && !thumbMarkersMayExist(path)
}

func thumbMarkersMayExist(live string) bool {
	return thumbPathExists(thumbPendingName(live)) || thumbPathExists(thumbRejectedName(live))
}

// recordDiskThumbEntryLocked updates the quota index (diskEntries, diskOrder,
// diskBytes) for path from the current regular file on disk without running
// eviction. Caller must hold diskMu (write).
func (m *Manager) recordDiskThumbEntryLocked(path string) {
	name := filepath.Base(path)
	if m.diskEntries == nil {
		m.diskEntries = make(map[string]*diskThumbEntry)
	}
	if previous := m.diskEntries[name]; previous != nil {
		heap.Remove(&m.diskOrder, previous.index)
		m.diskBytes -= previous.size
		if m.diskBytes < 0 {
			m.diskBytes = 0
		}
	}
	info, err := os.Lstat(path)
	if err == nil && info.Mode().IsRegular() {
		m.diskEntries[name] = &diskThumbEntry{name: name, size: info.Size(), modTime: info.ModTime()}
		heap.Push(&m.diskOrder, m.diskEntries[name])
		m.diskBytes += info.Size()
	} else {
		delete(m.diskEntries, name)
	}
}

// noteDiskCommitLocked updates quota accounting after a thumbnail rename.
// protect marks path as the just-committed thumbnail eviction must not touch;
// a rejected publication passes false so reclaiming its bytes may remove it
// instead of a valid thumbnail. Caller must hold diskMu.
func (m *Manager) noteDiskCommitLocked(path string, protect bool, maxFiles int, maxBytes int64) {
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
			m.deleteDiskKeyLocked(name)
			m.bumpThumbVerLocked(name)
			m.mu.Unlock()
		}
	}

	m.diskSinceReconcile++
	if needsSnapshot || m.diskSinceReconcile >= max(diskCacheReconcileEvery, len(m.diskEntries)) {
		m.diskSinceReconcile = 0
		m.installDiskIndexLocked(false)
	}
	keepBase := ""
	if protect {
		keepBase = name
	}
	m.evictDiskCacheLocked(keepBase, maxFiles, maxBytes)
	m.noteSharedDiskMutationLocked()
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

func resolveDiskQuota(maxFiles int, maxBytes int64) (int, int64) {
	if maxFiles <= 0 {
		maxFiles = maxDiskCacheFiles
	}
	if maxBytes <= 0 {
		maxBytes = maxDiskCacheBytes
	}
	return maxFiles, maxBytes
}

// prepareDiskQuotaForCommitLocked ensures the disk cache can stay within the
// configured file-count and byte ceilings once candName (size incomingBytes)
// is published. Entries that cannot be safely evicted (for example because
// they carry a retained backup without a working directory sync barrier) still
// count against the quota; when eviction cannot free enough room, the caller
// fails closed into memory-only mode instead of exceeding the quota.
// Caller must hold diskMu (write).
func (m *Manager) prepareDiskQuotaForCommitLocked(candName string, incomingBytes int64, maxFiles int, maxBytes int64) bool {
	maxFiles, maxBytes = resolveDiskQuota(maxFiles, maxBytes)
	if incomingBytes > maxBytes {
		return false
	}
	if m.diskEntries == nil {
		if !m.installDiskIndexLocked(false) {
			return false
		}
	}
	budget := func() (int, int64) {
		targetFiles := maxFiles - 1
		targetBytes := maxBytes - incomingBytes
		if existing := m.diskEntries[candName]; existing != nil {
			targetFiles = maxFiles
			targetBytes = maxBytes - incomingBytes + existing.size
		}
		return targetFiles, targetBytes
	}
	targetFiles, targetBytes := budget()
	if evicted := m.evictDiskCacheToCeilingLocked(candName, targetFiles, targetBytes); evicted {
		// The eviction already deleted live thumbnails another manager may have
		// indexed. The caller holds diskMu and the shared cache lock, but the
		// commit may still abort (for example a superseded capture), so publish
		// the mutation here instead of relying on the commit's own note.
		m.noteSharedDiskMutationLocked()
	}
	// Recompute the budget from actual remaining entries so admission can never
	// over-credit a destination entry that eviction removed.
	targetFiles, targetBytes = budget()
	return len(m.diskEntries) <= targetFiles && m.diskBytes <= targetBytes
}

// evictDiskCacheLocked removes the oldest indexed thumbnails until the
// cache meets both ceilings, protecting the just-committed thumbnail. Rejected
// thumbnails are retried first: their bytes are not a valid cache entry, so
// removing one is always preferable to evicting a good thumbnail. It reports
// whether any live thumbnail file was actually removed, which callers that
// hold the shared cache lock publish as a mutation.
func (m *Manager) evictDiskCacheLocked(keepBase string, maxFiles int, maxBytes int64) bool {
	maxFiles, maxBytes = resolveDiskQuota(maxFiles, maxBytes)
	return m.evictDiskCacheToCeilingLocked(keepBase, maxFiles, maxBytes)
}

func (m *Manager) evictDiskCacheToCeilingLocked(keepBase string, maxFiles int, maxBytes int64) bool {
	if len(m.diskEntries) <= maxFiles && m.diskBytes <= maxBytes {
		return false
	}
	removed := m.retryRejectedDiskThumbsLocked(keepBase)

	var skipped []*diskThumbEntry
	for len(m.diskOrder) > 0 && (len(m.diskEntries) > maxFiles || m.diskBytes > maxBytes) {
		entry := heap.Pop(&m.diskOrder).(*diskThumbEntry)
		name := entry.name
		if name == keepBase {
			skipped = append(skipped, entry)
			continue
		}
		path := filepath.Join(m.cacheDir, name)
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() {
			backupPath := thumbBackupName(path)
			backupBase := filepath.Base(backupPath)
			_, retained := m.diskRetainedBackups[backupBase]
			if retained || thumbMarkersMayExist(path) {
				skipped = append(skipped, entry)
				continue
			}
			_, dirtyUnlink := m.diskUnflushedBackupUnlinks[backupBase]
			backupInfo, backupErr := os.Lstat(backupPath)
			if !os.IsNotExist(backupErr) {
				if backupErr != nil || !backupInfo.Mode().IsRegular() || info.Size() == 0 {
					skipped = append(skipped, entry)
					continue
				}
				// Confirm directory durability before removing the backup so a
				// platform without directory sync (or an I/O failure) never
				// discards a backup retained for crash recovery.
				durable, syncErr := m.syncThumbDir("sync-evict-backup-check", m.cacheDir)
				if syncErr != nil || !durable {
					if syncErr == nil && !durable {
						m.retainThumbBackup(backupPath)
					}
					skipped = append(skipped, entry)
					continue
				}
				rmErr := m.removeDiskFile("evict-backup", backupPath)
				if rmErr != nil && !os.IsNotExist(rmErr) {
					skipped = append(skipped, entry)
					continue
				}
				if rmErr == nil {
					m.markBackupUnlinkDirtyLocked(backupBase)
					dirtyUnlink = true
				}
			}
			if dirtyUnlink {
				// Backup removal must be durable before removing the live file,
				// otherwise a crash could leave the backup intact and the live
				// file absent so startup resurrects the evicted thumbnail.
				durable, syncErr := m.syncThumbDir("sync-evict-backup", m.cacheDir)
				if syncErr != nil || !durable {
					skipped = append(skipped, entry)
					continue
				}
				m.clearBackupUnlinkDirtyLocked()
				delete(m.diskRetainedBackups, backupBase)
			}
			err = m.removeDiskFile("evict-live", path)
			if err == nil {
				removed = true
				_, _ = m.syncThumbDir("sync-evict-live", m.cacheDir)
			}
		}
		if err == nil || os.IsNotExist(err) {
			m.diskBytes -= m.diskEntries[name].size
			if m.diskBytes < 0 {
				m.diskBytes = 0
			}
			delete(m.diskEntries, name)
			markers := thumbMarkersMayExist(path)
			m.mu.Lock()
			m.deleteDiskKeyLocked(name)
			if !markers {
				m.clearDiskRejectedLocked(name)
			}
			m.bumpThumbVerLocked(name)
			m.mu.Unlock()
		} else {
			skipped = append(skipped, entry)
		}
	}
	for _, entry := range skipped {
		heap.Push(&m.diskOrder, entry)
	}
	return removed
}

// retryRejectedDiskThumbsLocked tries to remove every tombstoned thumbnail
// before quota eviction is allowed to touch a valid entry. A rejected file that
// is now removable retires its tombstone and its quota slice; one that still
// cannot be removed is left alone for the normal eviction pass. It reports
// whether any live file was removed. Caller must hold diskMu.
func (m *Manager) retryRejectedDiskThumbsLocked(keepBase string) bool {
	m.mu.Lock()
	names := make([]string, 0, len(m.diskRejected))
	stamps := make(map[string]thumbFileStamp, len(m.diskRejected))
	for name := range m.diskRejected {
		names = append(names, name)
		if stamp, ok := m.diskRejectedIdent[name]; ok {
			stamps[name] = stamp
		}
	}
	m.mu.Unlock()
	if len(names) == 0 {
		return false
	}
	removedAny := false
	slices.Sort(names)
	for _, name := range names {
		if name == keepBase {
			continue
		}
		path := filepath.Join(m.cacheDir, name)
		backupPath := thumbBackupName(path)
		backupBase := filepath.Base(backupPath)
		info, err := os.Lstat(path)
		if err == nil {
			if !info.Mode().IsRegular() {
				// Something other than the rejected file occupies the name; it
				// cannot be served as a thumbnail, but the mark is only retired
				// once the rejected file itself is verified gone.
				continue
			}
			if stamp, ok := stamps[name]; ok && stamp.provesReplacement(path, info) {
				// Another manager recovered the key and committed a fresh frame
				// over the file this tombstone was created for. The mark is
				// stale: clear it and refresh the quota entry from the
				// replacement so eviction orders the valid files correctly.
				m.mu.Lock()
				m.clearDiskRejectedLocked(name)
				m.mu.Unlock()
				m.recordDiskThumbEntryLocked(path)
				continue
			}
			if _, dirtyUnlink := m.diskUnflushedBackupUnlinks[backupBase]; dirtyUnlink {
				// Backup removal must be durable before removing the live file,
				// otherwise a crash could leave the backup intact and the live
				// file absent so startup resurrects the old backup.
				durable, syncErr := m.syncThumbDir("sync-evict-backup", m.cacheDir)
				if syncErr != nil || !durable {
					continue
				}
				m.clearBackupUnlinkDirtyLocked()
				delete(m.diskRetainedBackups, backupBase)
			}
			err = m.removeDiskFile("remove-rejected", path)
			if err == nil {
				removedAny = true
			}
		}
		if err != nil && !os.IsNotExist(err) {
			continue
		}
		retired := false
		if !thumbPathExists(backupPath) {
			// No backup remains to restore; retire stale markers only after
			// the live-removal barrier is durably synced.
			retired = m.finishThumbRemoval(path, thumbPendingName(path))
		} else {
			syncDirBestEffort(m.cacheDir)
		}
		if entry := m.diskEntries[name]; entry != nil {
			heap.Remove(&m.diskOrder, entry.index)
			m.diskBytes -= entry.size
			if m.diskBytes < 0 {
				m.diskBytes = 0
			}
			delete(m.diskEntries, name)
		}
		m.mu.Lock()
		m.deleteDiskKeyLocked(name)
		if retired {
			m.clearDiskRejectedLocked(name)
		}
		m.bumpThumbVerLocked(name)
		m.mu.Unlock()
	}
	return removedAny
}

func (m *Manager) storeMemThumb(key string, img image.Image, path string) {
	if path != "" && strings.HasPrefix(filepath.Base(path), ".tmp-") {
		m.mu.Lock()
		gen := m.gen
		m.mu.Unlock()
		m.commitDiskThumbIfGen(key, img, path, 0, 0, gen)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bumpThumbVerLocked(thumbDiskName(key))
	m.storeMemThumbLocked(key, img, time.Now(), false)
}

// thumbDiskSnapshot captures the generation, per-key version, and version-map
// epoch observed when a disk thumbnail load starts. A capture, invalidation or eviction
// bumps the version, a cache clear bumps the generation, and a version-map
// reset bumps the epoch. Any of these changes invalidates the load.
type thumbDiskSnapshot struct {
	gen           uint64
	keyVer        uint64
	epoch         uint64
	recoveryEpoch uint64
}

func (m *Manager) diskSnapshotLocked(name string) thumbDiskSnapshot {
	return thumbDiskSnapshot{gen: m.gen, keyVer: m.thumbVer[name], epoch: m.thumbVerEpoch, recoveryEpoch: m.thumbRecoveryEpoch}
}

// thumbInvalidSnapshot captures explicit invalidation state for one channel
// key: global generation bumps (CancelAll/ClearCache/HandleMemoryPressure/
// Configure(0)) and per-key InvalidateThumbnails calls. Unlike
// thumbDiskSnapshot, startup recovery and quota eviction do not advance it.
type thumbInvalidSnapshot struct {
	gen   uint64
	ver   uint64
	epoch uint64
}

func (m *Manager) thumbInvalidSnapshotLocked(key string) thumbInvalidSnapshot {
	return thumbInvalidSnapshot{
		gen:   m.gen,
		ver:   m.thumbInvalidVer[key],
		epoch: m.thumbInvalidEpoch,
	}
}

func (m *Manager) bumpThumbInvalidVerLocked(key string) {
	if m.thumbInvalidVer == nil {
		m.thumbInvalidVer = make(map[string]uint64)
	}
	if _, exists := m.thumbInvalidVer[key]; !exists && len(m.thumbInvalidVer) >= maxThumbVersionEntries {
		clear(m.thumbInvalidVer)
		m.thumbInvalidEpoch++
	}
	m.thumbInvalidVer[key]++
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
	m.probeRev.Add(1)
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
	m.probeRev.Add(1)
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

func (m *Manager) deleteDiskKeyLocked(name string) {
	if _, ok := m.diskKeys[name]; ok {
		delete(m.diskKeys, name)
		m.staleProtectEpoch++
	}
}

func (m *Manager) staleIsProtectedLocked(key, diskName string, hasDisk bool) bool {
	if _, inMem := m.thumbs[key]; inMem {
		return true
	}
	if !hasDisk || diskName == "" || len(m.diskKeys) == 0 {
		return false
	}
	_, onDisk := m.diskKeys[diskName]
	return onDisk
}

func (m *Manager) staleLinkLocked(n *staleNode, protected bool) {
	n.protected = protected
	n.next = nil
	if protected {
		n.prev = m.staleProtTail
		if m.staleProtTail == nil {
			m.staleProtHead = n
		} else {
			m.staleProtTail.next = n
		}
		m.staleProtTail = n
		return
	}
	n.prev = m.staleEvictTail
	if m.staleEvictTail == nil {
		m.staleEvictHead = n
	} else {
		m.staleEvictTail.next = n
	}
	m.staleEvictTail = n
}

func (m *Manager) staleUnlinkLocked(n *staleNode) {
	if n.protected {
		if n.prev == nil {
			m.staleProtHead = n.next
		} else {
			n.prev.next = n.next
		}
		if n.next == nil {
			m.staleProtTail = n.prev
		} else {
			n.next.prev = n.prev
		}
	} else {
		if n.prev == nil {
			m.staleEvictHead = n.next
		} else {
			n.prev.next = n.next
		}
		if n.next == nil {
			m.staleEvictTail = n.prev
		} else {
			n.next.prev = n.prev
		}
	}
	n.prev, n.next = nil, nil
}

func (m *Manager) deleteStaleLocked(key string) {
	n := m.stale[key]
	if n == nil {
		return
	}
	delete(m.stale, key)
	m.staleUnlinkLocked(n)
	n.key, n.diskName, n.hasDisk, n.protected = "", "", false, false
	if m.staleFree == nil {
		m.staleFree = n
	}
}

func (m *Manager) clearStaleLocked() {
	clear(m.stale)
	m.staleEvictHead, m.staleEvictTail = nil, nil
	m.staleProtHead, m.staleProtTail = nil, nil
	m.staleFree = nil
	m.staleProtCheckedEpoch = m.staleProtectEpoch
}

// markStaleLocked bounds the stale invalidation map against unbounded growth
// under playlist/URL churn using O(1) FIFO eviction and precomputed diskName
// hashes stored on each staleNode.
func (m *Manager) markStaleLocked(key string) {
	m.markStaleWithDiskNameLocked(key, "", false)
}

func (m *Manager) markStaleWithDiskNameLocked(key, diskName string, hasDisk bool) {
	if m.stale == nil {
		m.stale = make(map[string]*staleNode)
	}
	if existing := m.stale[key]; existing != nil {
		if !existing.hasDisk && hasDisk {
			existing.diskName = diskName
			existing.hasDisk = true
		}
		return
	}
	if !hasDisk && len(m.diskKeys) > 0 {
		diskName = thumbDiskName(key)
		hasDisk = true
	}
	if len(m.stale) >= maxStaleEntries {
		// Fast path: pop from unprotected FIFO in O(1) without hashing.
		for m.staleEvictHead != nil && len(m.stale) >= maxStaleEntries {
			n := m.staleEvictHead
			m.staleUnlinkLocked(n)
			if m.staleIsProtectedLocked(n.key, n.diskName, n.hasDisk) {
				m.staleLinkLocked(n, true)
				continue
			}
			delete(m.stale, n.key)
			n.key, n.diskName, n.hasDisk, n.protected = "", "", false, false
			if m.staleFree == nil {
				m.staleFree = n
			}
		}
		// Only rescan protected entries when a memory or disk eviction has
		// happened since the last full protected-set verification. Uses stored
		// diskName values (zero SHA-256 hashes).
		if len(m.stale) >= maxStaleEntries && m.staleProtCheckedEpoch != m.staleProtectEpoch {
			for n := m.staleProtHead; n != nil; {
				next := n.next
				if !m.staleIsProtectedLocked(n.key, n.diskName, n.hasDisk) {
					m.staleUnlinkLocked(n)
					if len(m.stale) >= maxStaleEntries {
						delete(m.stale, n.key)
						n.key, n.diskName, n.hasDisk, n.protected = "", "", false, false
						if m.staleFree == nil {
							m.staleFree = n
						}
					} else {
						m.staleLinkLocked(n, false)
					}
				}
				n = next
			}
			m.staleProtCheckedEpoch = m.staleProtectEpoch
		}
	}
	var node *staleNode
	if m.staleFree != nil {
		node = m.staleFree
		m.staleFree = nil
		node.key = key
		node.diskName = diskName
		node.hasDisk = hasDisk
	} else {
		node = &staleNode{key: key, diskName: diskName, hasDisk: hasDisk}
	}
	m.staleLinkLocked(node, m.staleIsProtectedLocked(key, diskName, hasDisk))
	m.stale[key] = node
}

// recordFailedLocked records a failed capture cooldown while pruning expired
// entries and capping total size to maxFailedEntries in O(1) amortized time.
func (m *Manager) recordFailedLocked(key string, now time.Time) {
	if m.failedAt == nil {
		m.failedAt = make(map[string]time.Time)
	}
	if _, exists := m.failedAt[key]; !exists && len(m.failedAt) >= maxFailedEntries {
		for m.failedOrder.head != nil {
			oldestKey := m.failedOrder.head.key
			ts, ok := m.failedAt[oldestKey]
			if !ok || now.Sub(ts) >= thumbnailFailCooldown {
				m.failedOrder.popOldest()
				delete(m.failedAt, oldestKey)
				continue
			}
			break
		}
		for len(m.failedAt) >= maxFailedEntries {
			if oldestKey, ok := m.failedOrder.popOldest(); ok {
				delete(m.failedAt, oldestKey)
				continue
			}
			for k := range m.failedAt {
				delete(m.failedAt, k)
				break
			}
		}
	}
	m.failedAt[key] = now
	m.failedOrder.touch(key)
}

func (m *Manager) unlinkLatencyNodeLocked(n *latencyNode) {
	if n.prev == nil {
		m.latHead = n.next
	} else {
		n.prev.next = n.next
	}
	if n.next == nil {
		m.latTail = n.prev
	} else {
		n.next.prev = n.prev
	}
	n.prev, n.next = nil, nil
}

func (m *Manager) appendLatencyNodeLocked(n *latencyNode) {
	n.prev = m.latTail
	n.next = nil
	if m.latTail == nil {
		m.latHead = n
	} else {
		m.latTail.next = n
	}
	m.latTail = n
}

func (m *Manager) deleteLatencyNodeLocked(n *latencyNode) {
	delete(m.latencies, n.key)
	m.unlinkLatencyNodeLocked(n)
	n.key = ""
	n.entry = LatencyEntry{}
	if m.latFree == nil {
		m.latFree = n
	}
}

func (m *Manager) clearLatenciesLocked() {
	clear(m.latencies)
	m.latHead, m.latTail, m.latFree = nil, nil, nil
}

// storeLatencyLocked records a latency probe while pruning expired entries and
// capping total size to maxLatencyEntries in O(1) amortized time with single-map
// intrusive FIFO storage and node recycling.
func (m *Manager) storeLatencyLocked(key string, entry LatencyEntry) {
	if m.latencies == nil {
		m.latencies = make(map[string]*latencyNode)
	}
	if existing := m.latencies[key]; existing != nil {
		existing.entry = entry
		if m.latTail != existing {
			m.unlinkLatencyNodeLocked(existing)
			m.appendLatencyNodeLocked(existing)
		}
		m.probeRev.Add(1)
		return
	}
	if len(m.latencies) >= maxLatencyEntries {
		// Evict expired entries from the oldest end of the FIFO first. Use
		// entry.ProbedAt when set to avoid an extra clock syscall on every insert.
		now := entry.ProbedAt
		if now.IsZero() {
			now = time.Now()
		}
		for m.latHead != nil && now.Sub(m.latHead.entry.ProbedAt) > latencyCacheTTL {
			m.deleteLatencyNodeLocked(m.latHead)
		}
		if len(m.latencies) >= maxLatencyEntries && m.latHead != nil {
			m.deleteLatencyNodeLocked(m.latHead)
		}
	}
	var node *latencyNode
	if m.latFree != nil {
		node = m.latFree
		m.latFree = nil
		node.key = key
		node.entry = entry
	} else {
		node = &latencyNode{key: key, entry: entry}
	}
	m.latencies[key] = node
	m.appendLatencyNodeLocked(node)
	m.probeRev.Add(1)
}

func (m *Manager) ensureLatencySemLocked() chan struct{} {
	if m.latencySem == nil {
		m.latencySem = make(chan struct{}, maxLatencyConcurrency)
	}
	return m.latencySem
}

// finishDiskThumbLoadLocked publishes a decoded thumbnail or, for a failed
// warmup (nil img), removes its index entry. Either operation requires the same
// disk version the reader observed. Caller must hold diskMu (read); GetThumbnail
// and loadDiskThumbForWarmup already hold the shared cache lock, so a version
// change after the read can only come from a local invalidation, which the
// snapshot check below rejects.
func (m *Manager) finishDiskThumbLoadLocked(key string, img image.Image, path string, captured time.Time, snap thumbDiskSnapshot) (image.Image, bool) {
	return m.finishDiskThumbLoadMetaLocked(key, img, StreamMeta{}, path, captured, snap)
}

func (m *Manager) finishDiskThumbLoadMetaLocked(key string, img image.Image, meta StreamMeta, path string, captured time.Time, snap thumbDiskSnapshot) (image.Image, bool) {
	if m.cacheDir != "" && !m.recoveryOK.Load() {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.diskSnapshotLocked(thumbDiskName(key)) != snap {
		return nil, false
	}
	applyDiskMeta := func(diskMeta StreamMeta) {
		cur := m.streamMeta[key]
		if cur.Width > 0 || cur.Height > 0 {
			return
		}
		if cur.FPS > 0 {
			diskMeta.FPS = 0
		}
		if diskMeta.Width > 0 || diskMeta.Height > 0 || diskMeta.FPS > 0 {
			m.storeStreamMetaLocked(key, diskMeta)
		}
	}
	if ct := m.thumbs[key]; ct != nil {
		// Another reader promoted this version while we were decoding.
		// Never overwrite metadata from a fresher live capture (!ct.fromDisk),
		// and do not clobber dimensions already recorded for a disk-backed thumb.
		m.touchThumbLocked(ct)
		if ct.fromDisk {
			applyDiskMeta(meta)
		}
		return ct.img, true
	}
	if img == nil {
		m.deleteDiskKeyLocked(thumbDiskName(key))
		return nil, true // A completed warmup verified the miss.
	}
	// A successful disk load proves the file exists, so record it in the mirror
	// even when the startup snapshot missed it (for example a file restored by
	// an external tool); later renders then keep the fast-path hit.
	if path != "" {
		m.addDiskKeyLocked(filepath.Base(path))
	}
	m.storeMemThumbLocked(key, img, captured, true)
	applyDiskMeta(meta)
	if m.needsMetadataProbeLocked(key) {
		m.probeRev.Add(1)
	}
	return img, true
}

// commitDiskThumbIfGen commits a captured frame with resolution metadata only.
// It keeps the older capture call shape working; callers that also parsed the
// frame rate use commitDiskThumbMetaIfGen.
func (m *Manager) commitDiskThumbIfGen(key string, img image.Image, tempPath string, width, height int, expectedGen uint64) (string, bool) {
	return m.commitDiskThumbMetaIfGen(key, img, tempPath, StreamMeta{Width: width, Height: height}, expectedGen, nil)
}

// mergeCancellation returns a context cancelled as soon as any parent is, plus
// a stop function that releases the parent registrations. It lets one lock wait
// honour both the capture's request context and the manager's run context, so
// neither a CancelAll nor an abandoned request strands a finished publisher
// behind a held shared lock.
func mergeCancellation(parents ...context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	stops := make([]func() bool, 0, len(parents))
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		for _, stopParent := range stops {
			stopParent()
		}
		cancel()
	}
	for _, parent := range parents {
		if parent == nil {
			continue
		}
		if parent.Err() != nil {
			stop()
			break
		}
		stops = append(stops, context.AfterFunc(parent, cancel))
	}
	return ctx, stop
}

// commitDiskThumbMetaIfGen atomically publishes a captured frame and its
// dimensions/FPS metadata when the capture generation is still current.
func (m *Manager) commitDiskThumbMetaIfGen(key string, img image.Image, tempPath string, meta StreamMeta, expectedGen uint64, job *thumbJob) (string, bool) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()

	superseded := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.gen != expectedGen || (job != nil && m.jobSupersededLocked(job))
	}

	// Lock before recovery or publication. If locking or recovery fails, the
	// captured image can still be committed to memory. Acquisition honours both
	// the capture's request context and the manager's run context so CancelAll
	// or an abandoned request releases a finished worker that is waiting behind
	// another publisher instead of stranding it (and its staging file) until
	// that publisher finishes.
	canDisk := false
	if tempPath != "" && m.cacheDir != "" && filepath.Dir(tempPath) == filepath.Clean(m.cacheDir) {
		m.mu.Lock()
		parents := make([]context.Context, 0, 2)
		if job != nil && job.mgrCtx != nil {
			parents = append(parents, job.mgrCtx)
		} else if m.runCtx != nil {
			parents = append(parents, m.runCtx)
		}
		if job != nil && job.parentCtx != nil {
			parents = append(parents, job.parentCtx)
		}
		m.mu.Unlock()
		lockCtx, stopLockCtx := mergeCancellation(parents...)
		defer stopLockCtx()
		if unlockCache, err := lockThumbCacheContext(lockCtx, m.cacheDir); err == nil {
			defer unlockCache()
			canDisk = m.ensureStartupRecoveryLocked()
			if canDisk {
				// Another manager may have committed into this directory since
				// this manager last looked; reconcile quota accounting and
				// negative-lookup state before admitting the new frame. When the
				// reconciliation scan fails, the committed files are unknown:
				// publishing anyway could exceed the quota, so fall back to a
				// memory-only commit instead.
				if _, reconciled := m.reconcileSharedDiskStateLocked(); !reconciled {
					canDisk = false
				}
			}
		}
	}

	var dest, backup, pending string
	var persisted bool
	var publishSyncErr error
	if canDisk && !superseded() {
		embedThumbStreamMetaFile(tempPath, meta)
		if incomingBytes, err := m.syncStagedThumb(tempPath); err == nil {
			m.mu.Lock()
			maxFiles, maxBytes := m.maxDiskFiles, m.maxDiskBytes
			m.mu.Unlock()
			_, resolvedMaxBytes := resolveDiskQuota(maxFiles, maxBytes)
			candidate := m.diskPath(key)
			if incomingBytes <= resolvedMaxBytes &&
				m.resolveExistingThumbTxnLocked(candidate, maxFiles, maxBytes) &&
				m.prepareDiskQuotaForCommitLocked(filepath.Base(candidate), incomingBytes, maxFiles, maxBytes) {
				supported, err := m.syncThumbDir("sync-before-checkpoint", m.cacheDir)
				if err == nil && !supported {
					defer fileops.Remove(tempPath)
					return m.commitAtomicThumb(key, img, tempPath, candidate, meta, expectedGen, job)
				}
				var backedUp bool
				if err == nil {
					backup, backedUp = m.backupLiveThumb(candidate)
				}
				if backedUp {
					dest, pending = candidate, thumbPendingName(candidate)
					checkpointDurable, err := m.writeTxnMarker("checkpoint", pending)
					if err != nil || !checkpointDurable {
						if err == nil {
							_ = m.removeTxnMarker("checkpoint-cleanup", pending)
						}
						// Keep the backup if the checkpoint or its cleanup failed.
						m.retainThumbBackup(backup)
						var restoreSyncErr error
						if backup != "" && m.restoreThumbBackupCopy(dest, backup) {
							_, restoreSyncErr = m.syncThumbDir("sync-restore", m.cacheDir)
						}
						if restoreSyncErr != nil || thumbPathExists(pending) {
							m.tombstoneDiskThumb(dest)
						} else if !thumbRegularFile(dest) {
							m.dropDiskThumb(dest)
						}
						dest, backup, pending = "", "", ""
					}
				}
				if dest != "" {
					if err := m.publishDiskFile("publish", tempPath, dest); err == nil {
						persisted = true
						tempPath = ""
						_, publishSyncErr = m.syncThumbDir("sync-publish", m.cacheDir)
						if hook := m.testAfterThumbPublish; hook != nil {
							hook()
						}
					}
				}
			}
		}
	}

	m.mu.Lock()
	if m.gen != expectedGen || (job != nil && m.jobSupersededLocked(job)) {
		m.mu.Unlock()
		// The capture lost its generation while the file was being published,
		// so the destination may now hold a thumbnail this commit must not
		// surface. Put the previous file back (or move the superseded frame off
		// the live path) and reconcile the disk index/quota before returning.
		if publishSyncErr != nil {
			m.retainThumbBackup(backup)
			m.tombstoneDiskThumb(dest)
		} else {
			m.rejectDiskPublish(dest, backup, pending, persisted, true)
		}
		if !persisted && tempPath != "" {
			_ = winproc.RetrySharingViolation(func() error { return os.Remove(tempPath) })
		}
		return "", false
	}
	maxFiles, maxBytes := m.maxDiskFiles, m.maxDiskBytes
	m.bumpThumbVerLocked(thumbDiskName(key))
	m.storeMemThumbLocked(key, img, time.Now(), false)
	m.storeStreamMetaLocked(key, meta)
	m.markMetaProbedLocked(key)
	m.mu.Unlock()

	var finalPath string
	switch {
	case persisted:
		var retired, durable, markerDurable bool
		if publishSyncErr == nil {
			retired, durable, markerDurable = m.finishThumbTxn(dest, pending)
		} else {
			markerDurable = thumbMarkersMayExist(dest)
		}
		m.cleanupThumbBackup(backup, retired && durable)
		if retired {
			finalPath = dest
			m.mu.Lock()
			m.addDiskKeyLocked(filepath.Base(dest))
			m.clearDiskRejectedLocked(filepath.Base(dest))
			m.bumpThumbVerLocked(filepath.Base(dest))
			m.mu.Unlock()
			m.noteDiskCommitLocked(finalPath, true, maxFiles, maxBytes)
		} else if !markerDurable || !thumbMarkersMayExist(dest) {
			// Neither the original pending marker nor a durably synced
			// recheckpoint is guaranteed to survive a crash; roll back the
			// unverified live frame immediately so a restart can never serve a
			// frame that returned memory-only success.
			m.rejectDiskPublish(dest, backup, pending, true, markerDurable)
		} else {
			m.tombstoneDiskThumb(dest)
		}
	case tempPath != "":
		if dest != "" {
			m.rejectDiskPublish(dest, backup, pending, false, true)
		}
		_ = winproc.RetrySharingViolation(func() error { return os.Remove(tempPath) })
	}
	return finalPath, true
}

// commitAtomicThumb accepts the generation before replacing the live name.
// Without a directory barrier a checkpoint cannot protect a speculative write.
func (m *Manager) commitAtomicThumb(key string, img image.Image, stage, dest string, meta StreamMeta, gen uint64, job *thumbJob) (string, bool) {
	m.mu.Lock()
	if m.gen != gen || (job != nil && m.jobSupersededLocked(job)) {
		m.mu.Unlock()
		return "", false
	}
	maxFiles, maxBytes := m.maxDiskFiles, m.maxDiskBytes
	name := filepath.Base(dest)
	m.bumpThumbVerLocked(name)
	m.storeMemThumbLocked(key, img, time.Now(), false)
	m.storeStreamMetaLocked(key, meta)
	m.markMetaProbedLocked(key)
	m.mu.Unlock()

	if err := m.publishDiskFile("publish", stage, dest); err != nil {
		return "", true
	}
	if hook := m.testAfterThumbPublish; hook != nil {
		hook()
	}
	m.mu.Lock()
	m.addDiskKeyLocked(name)
	m.clearDiskRejectedLocked(name)
	m.bumpThumbVerLocked(name)
	m.mu.Unlock()
	m.noteDiskCommitLocked(dest, true, maxFiles, maxBytes)
	return dest, true
}

// backupLiveThumb protects the previous live frame before creating a checkpoint.
func (m *Manager) backupLiveThumb(dest string) (string, bool) {
	backup := thumbBackupName(dest)
	info, err := os.Lstat(dest)
	switch {
	case os.IsNotExist(err):
		if thumbRegularFile(backup) {
			return backup, true
		}
		return "", !thumbPathExists(backup)
	case err != nil || !info.Mode().IsRegular():
		return "", false
	case thumbPathExists(backup) && !thumbRegularFile(backup):
		return "", false
	case info.Size() == 0 && thumbRegularFile(backup):
		return backup, true
	}
	if err := m.publishDiskFile("backup", dest, backup); err != nil {
		return "", false
	}
	return backup, true
}

// resolveExistingThumbTxnLocked resolves any incomplete or tombstoned
// transaction for dest before a new publication may back up dest or replace it.
// It returns true only when dest is verified clean (no unresolved tombstone or
// transaction marker remains) and safe for a new commit to proceed.
// Caller must hold diskMu (write).
func (m *Manager) resolveExistingThumbTxnLocked(dest string, maxFiles int, maxBytes int64) bool {
	if dest == "" {
		return false
	}
	name := filepath.Base(dest)
	pendingPath := thumbPendingName(dest)
	rejectedPath := thumbRejectedName(dest)
	backupPath := thumbBackupName(dest)

	m.mu.Lock()
	_, inMemRejected := m.diskRejected[name]
	m.mu.Unlock()

	pendingExists := thumbPathExists(pendingPath)
	rejectedExists := thumbPathExists(rejectedPath)
	backupExists := thumbPathExists(backupPath)

	// Refuse to touch non-regular markers or a non-regular live path.
	if (pendingExists && !thumbRegularFile(pendingPath)) || (rejectedExists && !thumbRegularFile(rejectedPath)) {
		return false
	}
	if info, err := os.Lstat(dest); err == nil && !info.Mode().IsRegular() {
		return false
	}
	if !inMemRejected && !pendingExists && !rejectedExists {
		// No active transaction; if a plain backup sits next to an absent live
		// path, restore it first so a subsequent publish does not lose it,
		// provided restoring it fits within the live-file quota.
		if backupExists && !thumbPathExists(dest) {
			backupInfo, err := os.Lstat(backupPath)
			if err != nil || !backupInfo.Mode().IsRegular() {
				return false
			}
			if !m.prepareDiskQuotaForCommitLocked(name, backupInfo.Size(), maxFiles, maxBytes) {
				return false
			}
			restored, stuck := m.restoreThumbBackupNoClobber(dest, backupPath)
			if restored {
				m.recordDiskThumbEntryLocked(dest)
			}
			if stuck {
				m.tombstoneDiskThumb(dest)
			}
			if !restored || stuck {
				return false
			}
			m.mu.Lock()
			m.addDiskKeyLocked(name)
			m.bumpThumbVerLocked(name)
			m.mu.Unlock()
		}
		return true
	}

	if pendingExists && !rejectedExists {
		if owned, matched := m.checkRestoreOwnerPending(dest, pendingPath); owned && !matched && thumbPathExists(dest) {
			retired, _, _ := m.finishThumbTxn(dest, pendingPath)
			if !retired {
				return false
			}
			m.recordDiskThumbEntryLocked(dest)
			m.mu.Lock()
			m.clearDiskRejectedLocked(name)
			m.addDiskKeyLocked(name)
			m.bumpThumbVerLocked(name)
			m.mu.Unlock()
			return true
		}
	}

	if backupExists && thumbRegularFile(backupPath) {
		backupInfo, err := os.Lstat(backupPath)
		if err != nil || !backupInfo.Mode().IsRegular() {
			return false
		}
		if !m.prepareDiskQuotaForCommitLocked(name, backupInfo.Size(), maxFiles, maxBytes) {
			return false
		}
		if restored, retired := m.restoreThumbBackupPreserve(dest, backupPath, pendingPath); restored {
			m.recordDiskThumbEntryLocked(dest)
			if !retired {
				return false
			}
			m.mu.Lock()
			m.clearDiskRejectedLocked(name)
			m.addDiskKeyLocked(name)
			m.bumpThumbVerLocked(name)
			m.mu.Unlock()
			return true
		}
	}
	if m.removeThumbLivePath(dest, thumbQuarantineName(dest)) {
		if !m.finishThumbRemoval(dest, pendingPath) {
			return false
		}
		m.mu.Lock()
		m.clearDiskRejectedLocked(name)
		m.forgetDiskThumbLocked(name)
		m.mu.Unlock()
		return true
	}
	return false
}

// restoreThumbBackupPreserve copies backup into a synced temporary file and
// replaces dest while keeping backup intact until every transaction marker is
// retired. If the process crashes or marker removal fails between the restore
// and marker retirement, backup survives alongside the marker so the next
// startup restores the good thumbnail again instead of deleting it.
// Caller must hold diskMu (write).
func (m *Manager) restoreThumbBackupPreserve(dest, backup, pending string) (restored, retired bool) {
	if !m.restoreThumbBackupCopy(dest, backup) {
		return false, false
	}
	durable, err := m.syncThumbDir("sync-restore", filepath.Dir(dest))
	if err != nil {
		m.retainThumbBackup(backup)
		return true, false
	}
	// The staged restore has replaced the live file. Where directory sync
	// is unavailable, retire the markers and retain the recovery copy.
	retired, unmarkDurable, _ := m.finishThumbTxn(dest, pending)
	m.cleanupThumbBackup(backup, retired && durable && unmarkDurable)
	return true, retired
}

func (m *Manager) restoreThumbBackupCopy(dest, backup string) bool {
	if dest == "" || !thumbRegularFile(backup) {
		return false
	}
	if info, err := os.Lstat(dest); !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular()) {
		return false
	}
	dir := filepath.Dir(dest)
	stage, err := stageThumbBackupCopy(dir, backup)
	if err != nil {
		return false
	}
	if err := m.publishDiskFile("restore", stage, dest); err != nil {
		_ = fileops.Remove(stage)
		return false
	}
	return true
}

func syncDirBestEffort(dir string) {
	if dir != "" {
		_, _ = syncDirectoryFn(dir)
	}
}

func (m *Manager) syncThumbDir(op, dir string) (bool, error) {
	if hook := m.testDiskPublishOp; hook != nil {
		if err := hook(op, dir, ""); err != nil {
			return false, err
		}
	}
	return syncDirectoryFn(dir)
}

func (m *Manager) syncStagedThumb(path string) (int64, error) {
	f, err := openPreviewFileForSync(path)
	if err != nil {
		return 0, err
	}
	var size int64
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errFileNotRegular
	} else if err == nil {
		size = info.Size()
	}
	if err == nil {
		err = m.syncThumbFile("sync-staged", f)
	}
	return size, errors.Join(err, f.Close())
}

func (m *Manager) syncThumbFile(op string, f *os.File) error {
	if hook := m.testDiskPublishOp; hook != nil {
		if err := hook(op, f.Name(), ""); err != nil {
			return err
		}
	}
	return f.Sync()
}

func (m *Manager) retainThumbBackup(path string) {
	if path == "" {
		return
	}
	if m.diskRetainedBackups == nil {
		m.diskRetainedBackups = make(map[string]struct{})
	}
	m.diskRetainedBackups[filepath.Base(path)] = struct{}{}
}

func (m *Manager) markBackupUnlinkDirtyLocked(name string) {
	if name == "" {
		return
	}
	if m.diskUnflushedBackupUnlinks == nil {
		m.diskUnflushedBackupUnlinks = make(map[string]struct{})
	}
	m.diskUnflushedBackupUnlinks[name] = struct{}{}
}

func (m *Manager) clearBackupUnlinkDirtyLocked() {
	for name := range m.diskUnflushedBackupUnlinks {
		delete(m.diskRetainedBackups, name)
	}
	clear(m.diskUnflushedBackupUnlinks)
}

func (m *Manager) cleanupThumbBackup(path string, durable bool) {
	if path == "" {
		return
	}
	dir := filepath.Dir(path)
	backupBase := filepath.Base(path)
	live, managed := thumbTxnLiveName(backupBase, thumbBackupPrefix)
	if !durable || !managed || !thumbBackupObsolete(dir, live) {
		m.retainThumbBackup(path)
		return
	}
	if err := m.removeDiskFile("cleanup", path); err == nil || os.IsNotExist(err) {
		delete(m.diskRetainedBackups, backupBase)
		if err == nil {
			if syncDurable, syncErr := syncDirectoryFn(dir); syncErr != nil || !syncDurable {
				m.markBackupUnlinkDirtyLocked(backupBase)
			}
		}
	}
}

// thumbBackupPrefix marks the temporary name holding the previous live
// thumbnail while a capture publishes over it. It uses the sweepable
// .tmp-*.jpg shape so a crash mid-commit leaves a file the startup recovery or
// stale-temp sweep reclaims, and the disk index never counts it as a thumbnail.
const thumbBackupPrefix = ".tmp-bak-"

// thumbPendingPrefix and thumbRejectedPrefix name the durable transaction
// markers a disk commit writes before it renames the live thumbnail. A pending
// marker means a publication may have reached the live path but the commit
// never verified it; a rejected marker means the commit refused the frame and
// could not move it off the live path. Startup recovery resolves both, so a
// crash between the live rename and the final generation check can never leave
// a rejected frame that a fresh manager serves.
const (
	thumbPendingPrefix  = ".tmp-pending-"
	thumbRejectedPrefix = ".tmp-rej-"
)

// thumbQuarantinePrefix holds a superseded frame moved off its live path when
// the previous thumbnail could not be restored.
const thumbQuarantinePrefix = ".tmp-bad-"

// thumbBackupName is the temporary name holding the previous live thumbnail
// while a capture publishes over it.
func thumbBackupName(dest string) string {
	return filepath.Join(filepath.Dir(dest), thumbBackupPrefix+filepath.Base(dest))
}

// thumbPendingName is the durable marker written before a capture renames the
// live thumbnail; its presence means the publication has not been verified.
func thumbPendingName(dest string) string {
	return filepath.Join(filepath.Dir(dest), thumbPendingPrefix+filepath.Base(dest))
}

// thumbRejectedName is the durable marker recording that the frame at dest was
// rejected and could not be moved off the live path.
func thumbRejectedName(dest string) string {
	return filepath.Join(filepath.Dir(dest), thumbRejectedPrefix+filepath.Base(dest))
}

// thumbQuarantineName holds a superseded frame moved off its live path when the
// previous thumbnail could not be restored. Like the backup it is swept later.
func thumbQuarantineName(dest string) string {
	return filepath.Join(filepath.Dir(dest), thumbQuarantinePrefix+filepath.Base(dest))
}

// thumbTxnLiveName matches a managed staging file name (a backup, a transaction
// marker, or a quarantine) and returns the live thumbnail basename it refers
// to. A name outside the managed shape is not staging this package created.
func thumbTxnLiveName(name, prefix string) (string, bool) {
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".jpg") {
		return "", false
	}
	live := strings.TrimPrefix(name, prefix)
	if !isManagedThumbFileName(live) {
		return "", false
	}
	return live, true
}

// isThumbStagingTempFileName reports whether name is a managed staging file a
// commit or a failed cleanup leaves behind: the previous thumbnail in its
// backup name, a durable transaction marker, or a rejected-frame quarantine.
func isThumbStagingTempFileName(name string) bool {
	for _, prefix := range [...]string{thumbBackupPrefix, thumbPendingPrefix, thumbRejectedPrefix, thumbQuarantinePrefix} {
		if _, ok := thumbTxnLiveName(name, prefix); ok {
			return true
		}
	}
	return false
}

// publishDiskFile renames src to dst, routing through testDiskPublishOp when a
// test injects a failure. Caller must hold diskMu.
func (m *Manager) publishDiskFile(op, src, dst string) error {
	if hook := m.testDiskPublishOp; hook != nil {
		if err := hook(op, src, dst); err != nil {
			return err
		}
	}
	return fileops.Replace(src, dst)
}

// removeDiskFile deletes path, routing through testDiskPublishOp when a test
// injects a failure. Caller must hold diskMu.
func (m *Manager) removeDiskFile(op, path string) error {
	if hook := m.testDiskPublishOp; hook != nil {
		if err := hook(op, path, ""); err != nil {
			return err
		}
	}
	return fileops.Remove(path)
}

// writeTxnMarker persists a durable commit marker at path exclusively without
// following symlinks. It syncs the file and reports whether the directory
// also supports a successful sync. Caller must hold diskMu.
func (m *Manager) writeTxnMarker(op, path string) (bool, error) {
	if hook := m.testDiskPublishOp; hook != nil {
		if err := hook(op, "", path); err != nil {
			return false, err
		}
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return false, errFileNotRegular
		}
		return false, os.ErrExist
	} else if !os.IsNotExist(err) {
		return false, err
	}
	f, err := createExclusiveRegularFile(path)
	if err != nil {
		return false, err
	}
	keepOnSyncFailure := op == "recheckpoint" || op == "mark-rejected"
	syncErr := m.syncThumbFile("sync-marker", f)
	closeErr := f.Close()
	if err := errors.Join(syncErr, closeErr); err != nil {
		if !keepOnSyncFailure {
			_ = m.removeTxnMarker("checkpoint-cleanup", path)
		} else {
			syncDirBestEffort(filepath.Dir(path))
		}
		return false, err
	}
	durable, err := m.syncThumbDir("sync-checkpoint", filepath.Dir(path))
	if err != nil {
		// A recheckpoint or rejection marker protects an already published live
		// name. Retain it even when the barrier fails, for inspection on the
		// next startup.
		if !keepOnSyncFailure {
			_ = m.removeTxnMarker("checkpoint-cleanup", path)
		}
		return false, err
	}
	return durable, nil
}

// removeTxnMarker deletes a verified regular durable commit marker, routing
// through testDiskPublishOp when a test injects a failure. Non-regular entries
// (symlinks or directories) are refused rather than unlinked. An already absent
// marker is a success: callers routinely retire both the pending and the
// rejected marker of a name that only ever had one. Caller must hold diskMu.
func (m *Manager) removeTxnMarker(op, path string) error {
	if hook := m.testDiskPublishOp; hook != nil {
		if err := hook(op, path, ""); err != nil {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return errFileNotRegular
	}
	if err := fileops.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// retireDiskTxnMarkers removes this publication's pending marker and any
// rejected marker an earlier failed cleanup left for dest, because the live
// path now holds a thumbnail that must survive the next start. It reports
// whether every marker is gone, so the caller can keep a backup the next start
// would use to undo a publication whose marker could not be retired. Caller
// must hold diskMu.
func (m *Manager) retireDiskTxnMarkers(dest, pending string) bool {
	// Keep the pending marker in place if retiring the rejection fails.
	if dest != "" {
		if err := m.removeTxnMarker("unmark-rejected", thumbRejectedName(dest)); err != nil {
			return false
		}
	}
	return pending == "" || m.removeTxnMarker("unmark", pending) == nil
}

// finishThumbTxn retires markers only after the live name has passed its
// publication barrier. It reports separately whether a directory flush could
// confirm that the marker removal is durable, and (when retirement fails)
// whether a durable transaction marker is still guaranteed to survive on disk.
func (m *Manager) finishThumbTxn(dest, pending string) (retired, durable, markerDurable bool) {
	var payload []byte
	if pending != "" {
		var err error
		payload, _, err = readBoundedThumbFile(pending, 256)
		if err != nil && !os.IsNotExist(err) {
			return false, false, thumbMarkersMayExist(dest)
		}
	}
	if !m.retireDiskTxnMarkers(dest, pending) {
		return false, false, thumbMarkersMayExist(dest)
	}
	durable, err := m.syncThumbDir("sync-unmark", filepath.Dir(dest))
	if err != nil {
		// If removal reached the directory despite the failed barrier, a
		// restart still needs a durable marker to retry the rollback.
		path := thumbPendingName(dest)
		var recheckDurable bool
		var recheckErr error
		if len(payload) > 0 {
			recheckDurable, recheckErr = m.publishThumbMarkerData("recheckpoint", path, payload)
		} else {
			recheckDurable, recheckErr = m.writeTxnMarker("recheckpoint", path)
		}
		return false, false, recheckErr == nil && recheckDurable
	}
	return true, durable, false
}

func (m *Manager) finishThumbRemoval(dest, pending string) bool {
	durable, err := m.syncThumbDir("sync-remove", filepath.Dir(dest))
	if err != nil || !durable {
		return false
	}
	retired, _, _ := m.finishThumbTxn(dest, pending)
	return retired
}

// retireThumbRestoreMarker removes only the pending marker a concurrent restore
// wrote, leaving an unrelated rejection marker for the same live name intact;
// finishThumbTxn would retire both and could unblock a frame another
// transaction rejected. The directory flush is best effort: if the removal is
// not durable, recovery sees a stale intent marker next to a live frame it
// does not own and retires the marker again without touching the frame.
// Caller must hold diskMu (write).
func (m *Manager) retireThumbRestoreMarker(dest, pending string) bool {
	if pending == "" {
		return true
	}
	if err := m.removeTxnMarker("unmark-restore", pending); err != nil {
		return false
	}
	_, _ = m.syncThumbDir("sync-unmark-restore", filepath.Dir(dest))
	return true
}

// finishThumbRemovalAfterRecovery retires a transaction marker once startup
// recovery has verified the live path absent under the shared cache lock. On a
// volume without a directory sync barrier ((false, nil)) marker removal can
// never be confirmed durable, so the marker is still retired: leaving it would
// block every later commit for the key even though the frame it guarded is
// gone (and a restart would simply repeat the verified removal). A real sync
// failure (err != nil) keeps the marker for the next start.
func (m *Manager) finishThumbRemovalAfterRecovery(dest, pending string) bool {
	if _, err := m.syncThumbDir("sync-remove", filepath.Dir(dest)); err != nil {
		return false
	}
	retired, _, _ := m.finishThumbTxn(dest, pending)
	return retired
}

// ensureDurableRejectionMarker persists a durable rejection marker for dest
// when an earlier unverified publication could not be durably rolled back and
// no durable transaction marker is guaranteed to survive power loss.
func (m *Manager) ensureDurableRejectionMarker(dest string, markerDurable bool) bool {
	if markerDurable && thumbMarkersMayExist(dest) {
		return true
	}
	rejectedPath := thumbRejectedName(dest)
	if durable, err := m.writeTxnMarker("mark-rejected", rejectedPath); err == nil && durable {
		return true
	} else if errors.Is(err, os.ErrExist) {
		if durable, syncErr := m.syncThumbDir("sync-checkpoint", filepath.Dir(dest)); syncErr == nil && durable {
			return true
		}
	}
	return false
}

// rejectDiskPublish undoes a publication whose capture was superseded before
// the commit could be finalized. The previous live thumbnail is restored over
// the superseded frame via a staged copy (retaining backup until every marker
// is retired); otherwise the superseded frame is moved off the live path (or
// deleted) and the disk index and quota are reconciled with what remains. If
// the file system refuses both the restore and the removal, or fails to make
// the rollback durable when no durable marker survives, a durable rejection
// marker is persisted and the live name is tombstoned, so a frame the commit
// reported as rejected or memory-only is never served by this manager or by a
// manager started after a restart. Caller must hold diskMu (write).
func (m *Manager) rejectDiskPublish(dest, backup, pending string, persisted, markerDurable bool) {
	if dest == "" {
		m.retireDiskTxnMarkers("", pending)
		syncDirBestEffort(m.cacheDir)
		return
	}
	if backup != "" {
		if restored, retired := m.restoreThumbBackupPreserve(dest, backup, pending); restored {
			if !retired {
				if persisted {
					m.ensureDurableRejectionMarker(dest, markerDurable)
				}
				m.tombstoneDiskThumb(dest)
			}
			return
		}
	}
	if !persisted {
		m.dropDiskThumb(dest)
		if !m.finishThumbRemoval(dest, pending) && thumbMarkersMayExist(dest) {
			m.tombstoneDiskThumb(dest)
		}
		return
	}
	// Get the superseded frame off the live path. A rename into the sweepable
	// temp namespace preserves the bytes while making the deterministic cache
	// name unreadable; an ordinary (retrying) delete is the fallback.
	moved := m.removeThumbLivePath(dest, thumbQuarantineName(dest))
	if moved {
		if backup != "" {
			// The live name is free again; retry the restore that could not run
			// while the superseded frame was in the way.
			if restored, retired := m.restoreThumbBackupPreserve(dest, backup, pending); restored {
				if !retired {
					m.ensureDurableRejectionMarker(dest, markerDurable)
					m.tombstoneDiskThumb(dest)
				}
				return
			}
		}
		m.dropDiskThumb(dest)
		if !m.finishThumbRemoval(dest, pending) {
			m.ensureDurableRejectionMarker(dest, markerDurable)
			m.tombstoneDiskThumb(dest)
		}
		return
	}
	// Both the restore and the removal failed. The superseded frame is still at
	// the live path, so persist the rejection before tombstoning the name: the
	// startup resolution must be able to refuse the frame even when the in-memory
	// mark dies with this process. A failed promotion leaves the pending marker,
	// which startup already treats as an unverified publication and undoes.
	rejectedPath := thumbRejectedName(dest)
	if markerDurable && pending != "" && thumbRegularFile(pending) && (!thumbPathExists(rejectedPath) || thumbRegularFile(rejectedPath)) {
		_ = m.publishDiskFile("mark-rejected", pending, rejectedPath)
		syncDirBestEffort(m.cacheDir)
	} else {
		m.ensureDurableRejectionMarker(dest, markerDurable)
	}
	m.tombstoneDiskThumb(dest)
}

// dropDiskThumb forgets dest as a cached thumbnail after its live path was
// removed: the disk mirror, eviction accounting and quota are reconciled with a
// name that no longer exists, and the per-key version advance makes any
// already-running disk load decline to publish the removed file. Caller must
// hold diskMu (write).
func (m *Manager) dropDiskThumb(dest string) {
	m.mu.Lock()
	m.forgetDiskThumbLocked(filepath.Base(dest))
	m.mu.Unlock()
	m.noteSharedDiskMutationLocked()
}

// tombstoneDiskThumb makes a live cache name permanently unservable after a
// superseded publication could be neither restored nor removed. Reads consult
// the tombstone under m.mu while disk I/O is serialized by diskMu, so the frame
// the commit reported as rejected is never handed out. The index and quota are
// reconciled with the file that remains on disk; a later successful commit for
// the key replaces the file and clears the mark, and ClearCache drops it.
// A tombstone is never evicted to make room: while its rejected file exists it
// is the only thing preventing that frame from being served. Only marks whose
// file is verified gone are retired, which keeps the map bounded in practice.
// The rejected file itself is not protected from quota eviction, which retries
// removing rejected frames before it touches a valid thumbnail. Caller must
// hold diskMu (write).
func (m *Manager) tombstoneDiskThumb(dest string) {
	name := filepath.Base(dest)
	stamp, haveStamp := thumbStampForPath(dest)
	m.mu.Lock()
	if m.diskRejected == nil {
		m.diskRejected = make(map[string]struct{})
	} else if _, exists := m.diskRejected[name]; !exists && len(m.diskRejected) >= maxThumbVersionEntries {
		m.mu.Unlock()
		m.retireGoneDiskRejected()
		m.mu.Lock()
	}
	m.diskRejected[name] = struct{}{}
	if haveStamp {
		if m.diskRejectedIdent == nil {
			m.diskRejectedIdent = make(map[string]thumbFileStamp)
		}
		m.diskRejectedIdent[name] = stamp
	} else {
		delete(m.diskRejectedIdent, name)
	}
	m.deleteDiskKeyLocked(name)
	m.bumpThumbVerLocked(name)
	maxFiles, maxBytes := m.maxDiskFiles, m.maxDiskBytes
	m.mu.Unlock()
	// Account for the file actually at the live path so the quota keeps matching
	// the cache directory instead of describing the replaced file. The rejected
	// file is not granted the just-committed exemption: quota pressure retries
	// removing it before evicting a valid thumbnail.
	m.noteDiskCommitLocked(dest, false, maxFiles, maxBytes)
}

// clearDiskRejectedLocked drops a tombstone and the identity that bound it to a
// specific rejected file. Caller must hold m.mu.
func (m *Manager) clearDiskRejectedLocked(name string) {
	delete(m.diskRejected, name)
	delete(m.diskRejectedIdent, name)
}

// retireGoneDiskRejected drops tombstone marks whose rejected file is verified
// gone, or whose live name another writer replaced with a different file (a
// valid replacement must not stay masked by this manager's stale mark). A mark
// whose rejected file still exists is never dropped, however many marks have
// accumulated: serving that frame is exactly what it prevents. Caller must hold
// diskMu so no commit or eviction can replace a file between the Lstat and the
// deletion of its mark. Takes m.mu itself.
func (m *Manager) retireGoneDiskRejected() {
	m.retireStaleDiskRejectedLocked()
}

// retireStaleDiskRejectedLocked implements retireGoneDiskRejected and is also
// reused by directory reconciliation. Caller must hold diskMu (write).
func (m *Manager) retireStaleDiskRejectedLocked() {
	m.mu.Lock()
	names := make([]string, 0, len(m.diskRejected))
	for name := range m.diskRejected {
		names = append(names, name)
	}
	m.mu.Unlock()
	for _, name := range names {
		path := filepath.Join(m.cacheDir, name)
		info, err := os.Lstat(path)
		if err != nil {
			if os.IsNotExist(err) && !thumbMarkersMayExist(path) {
				m.mu.Lock()
				m.clearDiskRejectedLocked(name)
				m.mu.Unlock()
			}
			continue
		}
		m.mu.Lock()
		stamp, haveStamp := m.diskRejectedIdent[name]
		if !info.Mode().IsRegular() || (haveStamp && stamp.provesReplacement(path, info)) {
			m.clearDiskRejectedLocked(name)
		}
		m.mu.Unlock()
	}
}

// forgetDiskThumbLocked removes name from the disk mirror and eviction
// accounting while advancing its version so a disk load that snapshotted the
// old entry cannot publish it. Caller must hold both diskMu (write) and m.mu.
func (m *Manager) forgetDiskThumbLocked(name string) {
	if entry := m.diskEntries[name]; entry != nil {
		heap.Remove(&m.diskOrder, entry.index)
		m.diskBytes -= entry.size
		if m.diskBytes < 0 {
			m.diskBytes = 0
		}
		delete(m.diskEntries, name)
	}
	m.deleteDiskKeyLocked(name)
	m.bumpThumbVerLocked(name)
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
			m.staleProtectEpoch++
		}
		delete(m.capturedAt, key)
		return
	}
	if ct == nil {
		ct = &cachedThumb{key: key}
		m.thumbs[key] = ct
	}
	ct.img = img
	ct.fromDisk = fromDisk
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
		m.deleteStaleLocked(key)
	}
	if _, ok := m.failedAt[key]; ok {
		delete(m.failedAt, key)
		m.failedOrder.remove(key)
	}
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
		m.staleProtectEpoch++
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
	if len(m.thumbs) > 0 {
		m.staleProtectEpoch++
	}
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

// splitPreviewRefererHeaders normalizes a refresh request's header map,
// extracting Referer and Connection-nominated suppressions via resolvePreviewHeaderMap.
func splitPreviewRefererHeaders(headers map[string]string) (referer string, hasReferer bool, out map[string]string, suppressReferer, suppressUserAgent bool) {
	return resolvePreviewHeaderMap(headers, true)
}

// RequestRefresh schedules a background thumbnail re-capture for key without deleting or clearing
// the currently cached thumbnail until the new frame succeeds. onDone is invoked with key on success.
func (m *Manager) RequestRefresh(key, streamURL, ua, referer string, headers map[string]string, client *http.Client, proxyURL string, disableSystemProxy, rtspTCP bool, onDone func(string)) {
	_ = client
	if key == "" || strings.TrimSpace(streamURL) == "" {
		return
	}
	headerReferer, hasHeaderReferer, hdrs, suppressReferer, suppressUserAgent := splitPreviewRefererHeaders(headers)
	switch {
	case suppressReferer:
		referer = ""
	case hasHeaderReferer:
		referer = headerReferer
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
		SuppressReferer:    suppressReferer,
		SuppressUserAgent:  suppressUserAgent,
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
		// A tombstoned name, or a recovery that could not inspect the cache,
		// makes the key known-absent: the raw mirror may still list the file
		// (quota accounting keeps it), but no read of it may be served.
		onDisk := !m.diskKeyKnownAbsentLocked(req.Key)
		snapshot := m.diskSnapshotLocked(name)
		invalidSnap := m.thumbInvalidSnapshotLocked(req.Key)
		m.mu.Unlock()
		// A negative lookup from this manager's index is stale as soon as another
		// manager commits a frame into the shared cache directory. In that case
		// schedule the promotion so the worker can serve (or verify the miss of)
		// the file under the shared lock instead of capturing over it.
		staleIndex := !onDisk && m.sharedDiskStateChanged()
		if !indexReady || onDisk || staleIndex {
			req.Headers = maps.Clone(req.Headers) // the warmup can fall back to capture after return
			scheduled := m.startDiskWarmupForGen(req.Key, snapshot.gen, func(img image.Image, ok bool, missSnap thumbDiskSnapshot) {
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
				// the request was not explicitly invalidated (clear/cancel/
				// key invalidation) and no newer disk state landed after the
				// warmup verified the miss.
				m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, &missSnap, &invalidSnap, onDone)
			}, false)
			if scheduled {
				return
			}
			// Nothing was scheduled because either the image landed in memory
			// or a ClearCache/CancelAll bumped the generation between our
			// snapshot and startDiskWarmup. Deliver if in memory; otherwise only
			// fall back to capture if this request is still valid and the disk
			// entry is now known absent.
			if img, ok := m.GetMemoryThumbnail(req.Key); ok {
				if onDone != nil {
					onDone(ThumbnailResult{Key: req.Key, Image: img})
				}
				return
			}
			m.mu.Lock()
			absent := m.diskKeyKnownAbsentLocked(req.Key)
			missSnap := m.diskSnapshotLocked(name)
			m.mu.Unlock()
			if absent {
				m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, &missSnap, &invalidSnap, onDone)
			}
			return
		}
		m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, &snapshot, &invalidSnap, onDone)
		return
	}
	m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, nil, nil, onDone)
}

// enqueueThumbCapture queues an FFmpeg capture, enforcing the disabled-preview
// state, failure cooldown, and duplicate suppression.
func (m *Manager) enqueueThumbCapture(parentCtx context.Context, req ThumbnailRequest, respectFailCooldown bool, snapshot *thumbDiskSnapshot, invalidSnap *thumbInvalidSnapshot, onDone func(ThumbnailResult)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if invalidSnap != nil && m.thumbInvalidSnapshotLocked(req.Key) != *invalidSnap {
		return
	}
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
			m.failedOrder.remove(req.Key)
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
	if req.SkipWhenQueueFull && len(m.pending) >= maxPendingThumbJobs {
		return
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
	var callback thumbWarmupDone
	if done != nil {
		callback = func(img image.Image, ok bool, _ thumbDiskSnapshot) { done(img, ok) }
	}
	return m.startDiskWarmupInternal(key, false, 0, callback, coalesceRedraw)
}

func (m *Manager) startDiskWarmupForGen(key string, expectedGen uint64, done thumbWarmupDone, coalesceRedraw bool) bool {
	return m.startDiskWarmupInternal(key, true, expectedGen, done, coalesceRedraw)
}

func (m *Manager) startDiskWarmupInternal(key string, checkGen bool, expectedGen uint64, done thumbWarmupDone, coalesceRedraw bool) bool {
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
		if !m.sharedDiskStateChanged() {
			return false
		}
		// Another manager or process may have committed a frame this index has
		// not seen yet. Re-validate the state that must still be current and
		// schedule the promotion anyway: the worker consults the filesystem
		// under the shared lock and reports a verified miss when the frame is
		// really absent.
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
				superseded(nil, false, thumbDiskSnapshot{})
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
		evicted.notify(evicted.gen, nil, false, thumbDiskSnapshot{})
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
		m.startWorkerLocked()
		go func(key string, w *thumbWarmup, gen uint64) {
			defer m.finishWorker()
			m.runDiskWarmupJob(key, w, gen)
		}(key, w, w.gen)
	}
}

// invalidateStaleWarmupsLocked drops queued promotions that belong to a
// superseded generation and returns their completion callbacks so the caller
// can report the supersession after releasing mu. Starting such a job would
// only occupy a worker slot to discover the generation moved on, and its
// callbacks must never be handed an image loaded for newer state. Started
// workers are left alone: they observe the generation change themselves and
// deliver (nil, false). Caller must hold m.mu.
func (m *Manager) invalidateStaleWarmupsLocked() []thumbWarmupDone {
	if len(m.warmups) == 0 {
		return nil
	}
	curGen := m.gen
	var stale []thumbWarmupDone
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
	img, ok, missSnap := m.loadDiskThumbForWarmup(key, gen)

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
		w.notify(gen, img, ok, missSnap)
	}
}

// loadDiskThumbIfGen is GetThumbnail restricted to one capture generation: it
// refuses to read the disk or publish into the memory cache once the manager
// generation has moved on, so a background promotion cannot resurrect
// thumbnails that a cancel or clear just evicted. The caller passes the
// generation captured when the promotion was requested. A true result with
// a nil image is a verified miss; false means the lookup was inconclusive.
func (m *Manager) loadDiskThumbIfGen(key string, gen uint64) (image.Image, bool) {
	img, ok, _ := m.loadDiskThumbForWarmup(key, gen)
	return img, ok
}

// loadDiskThumbForWarmup returns the disk snapshot observed under lock with
// the lookup so a verified miss can carry the post-recovery/post-eviction key
// version into its capture fallback.
//
// The read is coordinated with publishers through the shared cache lock so it
// can never observe a frame that another manager is still publishing or is
// about to roll back. A read-only cache has no lock file; marker checks and
// file-identity revalidation make the fallback read best-effort consistent.
func (m *Manager) loadDiskThumbForWarmup(key string, gen uint64) (image.Image, bool, thumbDiskSnapshot) {
	m.mu.Lock()
	snap := m.diskSnapshotLocked(thumbDiskName(key))
	lockCtx := m.runCtx
	m.mu.Unlock()
	if snap.gen != gen {
		return nil, false, snap
	}
	if lockCtx == nil {
		lockCtx = context.Background()
	}
	// CancelAll/ClearCache/HandleMemoryPressure cancel the run context and bump
	// the generation. A promotion must give up before taking the disk locks so
	// Wait can drain background workers even while another publisher holds the
	// shared cache lock.
	if lockCtx.Err() != nil {
		return nil, false, snap
	}

	m.waitStartupRecovery()
	if lockCtx.Err() != nil {
		return nil, false, snap
	}
	// The test hook lands a competing promotion before this read may take the
	// cache locks; it can call back into the manager, including its disk paths.
	if hook := m.testBeforeDiskCommit; hook != nil {
		hook()
	}

	m.diskMu.RLock()
	defer m.diskMu.RUnlock()
	cacheDir := m.cacheDir
	if cacheDir != "" {
		unlockCache, _, err := lockThumbCacheForRead(lockCtx, cacheDir)
		if err != nil {
			return nil, false, snap
		}
		if unlockCache != nil {
			defer unlockCache()
		}
	}
	// Re-read the shared state under the lock: a publisher that finished while
	// this worker waited invalidated the negative lookup captured above.
	stale := m.sharedDiskStateChanged()

	m.mu.Lock()
	snap = m.diskSnapshotLocked(thumbDiskName(key))
	if snap.gen != gen {
		m.mu.Unlock()
		return nil, false, snap
	}
	if ct, ok := m.thumbs[key]; ok {
		m.touchThumbLocked(ct)
		img := ct.img
		m.mu.Unlock()
		return img, true, snap
	}
	if !m.recoveryOK.Load() || (!stale && m.diskKeyKnownAbsentLocked(key)) {
		m.mu.Unlock()
		return nil, true, snap
	}
	m.mu.Unlock()

	p := m.diskPath(key)
	if thumbDiskTxnBlocksServe(p) {
		// The lock is held, so this is not a cooperating publisher's in-flight
		// marker: it is a stuck transaction a previous commit could not resolve
		// (or a read-only fallback's marker). Report a verified miss so the
		// request falls back to a capture whose commit can heal it, instead of
		// silently dropping the request forever.
		return nil, true, snap
	}
	raw, fi, err := readBoundedThumbFile(p, maxThumbFileBytes)
	if err != nil && !os.IsNotExist(err) && !errors.Is(err, errFileTooLarge) && !errors.Is(err, errFileNotRegular) && !errors.Is(err, os.ErrPermission) {
		return nil, false, snap
	}
	var img image.Image
	var meta StreamMeta
	var captured time.Time
	if err == nil && len(raw) > 0 {
		if img, err = decodeBoundedThumb(raw); err == nil {
			meta, _ = extractThumbStreamMeta(raw)
			captured = fi.ModTime()
		} else {
			img = nil
		}
	}
	if img != nil && (thumbDiskTxnBlocksServe(p) || !thumbDiskFileUnchanged(p, fi)) {
		return nil, false, snap
	}
	if img != nil && m.thumbRejectedBlocksServe(p, fi) {
		// The live name holds the rejected frame this manager already refused.
		// Report a verified miss (not a served image) so the request falls back
		// to a capture whose commit can resolve the tombstone and replace it.
		return nil, true, snap
	}
	img, ok := m.finishDiskThumbLoadMetaLocked(key, img, meta, p, captured, snap)
	return img, ok, snap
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
func (m *Manager) clearPendingLocked() []context.CancelFunc {
	clear(m.inFlight)
	var latCancels []context.CancelFunc
	for _, job := range m.latInFlight {
		if job != nil {
			job.stopWaitersLocked()
			if job.probeCancel != nil {
				latCancels = append(latCancels, job.probeCancel)
			}
		}
	}
	for _, job := range m.latPending {
		if job != nil {
			job.stopWaitersLocked()
			if job.probeCancel != nil {
				latCancels = append(latCancels, job.probeCancel)
			}
		}
	}
	clear(m.latInFlight)
	m.latPending = nil
	clear(m.pending)
	m.pending = m.pending[:0]
	return latCancels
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
		m.startWorkerLocked()
		go func(job *thumbJob) {
			defer m.finishWorker()
			m.runThumbJob(job)
		}(job)
	}
}

// runThumbJob executes one scheduled thumbnail capture. It holds a concurrency
// slot for its whole lifetime (including its completion callback) and only then
// schedules the next queued job, so no more than m.concurrency workers run at
// once. It deletes m.inFlight[job.key] BEFORE invoking job.onDone so a caller
// that immediately schedules a refresh/retry upon completion is queued instead
// of being silently dropped as a duplicate in-flight job.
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

	var res ThumbnailResult
	var deliver bool
	func() {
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
			if m.inFlight[job.key] == job {
				delete(m.inFlight, job.key)
			}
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
			res = ThumbnailResult{Key: job.key, Err: err}
			deliver = true
			return
		}
		finalPath, ok := m.commitDiskThumbMetaIfGen(job.key, img, tempPath, meta, job.gen, job)
		if !ok {
			return
		}
		res = ThumbnailResult{Key: job.key, Image: img, Path: finalPath}
		deliver = true
	}()
	if deliver && job.onDone != nil {
		job.onDone(res)
	}
}

func (m *Manager) grabFrameSync(ctx context.Context, ffmpegOverride string, req ThumbnailRequest) (image.Image, string, error) {
	img, output, meta, err := m.grabFrameSyncWithRes(ctx, ffmpegOverride, req)
	if err == nil && req.Key != "" {
		meta.FPS = sanitizeFrameRate(meta.FPS)
		m.mu.Lock()
		m.storeStreamMetaLocked(req.Key, meta)
		m.mu.Unlock()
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
		SuppressReferer: req.SuppressReferer, SuppressUserAgent: req.SuppressUserAgent,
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
	// A suppressed User-Agent or Referer must reach upstream absent. FFmpeg's
	// direct path can omit its -user_agent/-headers arguments, but it still
	// sends its own built-in Lavf/... agent, so only the loopback proxy can make
	// the hop carry no User-Agent at all.
	return err != nil || u.Hostname() == "" || u.User != nil ||
		!source.IsRestrictedMediaHost(u.Hostname()) || source.HasCredentialHeaders(req.Headers) ||
		strings.TrimSpace(req.Referer) != "" || req.SuppressReferer || req.SuppressUserAgent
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
	if m.recoveryDone != nil {
		select {
		case <-m.recoveryDone:
		case <-ctx.Done():
			return nil, "", StreamMeta{}, ctx.Err()
		}
	}
	var f *os.File
	if m.waitStartupRecovery() {
		f, _ = os.CreateTemp(m.cacheDir, ".tmp-*.jpg")
	}
	if err := ctx.Err(); err != nil {
		if f != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
		return nil, "", StreamMeta{}, err
	}
	var err error
	if f == nil {
		f, err = os.CreateTemp("", "kankan-thumb-*.jpg")
	}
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
			// argument entirely. The nomination itself is gone from
			// req.Headers by this point (RefreshRequest resolved it into
			// SuppressUserAgent), so the flag is authoritative.
			if !req.SuppressUserAgent {
				if ua, sendUA := previewUserAgent(req.Headers, req.UserAgent); sendUA {
					args = append(args, "-user_agent", ua)
				}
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
	raw, _, err := readBoundedThumbFile(outPath, maxThumbFileBytes)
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
	latCancels := m.clearPendingLocked()
	staleWarmups := m.invalidateStaleWarmupsLocked()
	oldCancel := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels = append(cancels, fn)
	}
	slotWake := m.takeLatencySlotWakeLocked()
	m.mu.Unlock()
	for _, cb := range staleWarmups {
		cb(nil, false, thumbDiskSnapshot{})
	}
	if oldCancel != nil {
		oldCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	for _, fn := range latCancels {
		fn()
	}
	if slotWake != nil {
		slotWake()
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
	latCancels := m.clearPendingLocked()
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
	clear(m.thumbInvalidVer)
	m.thumbInvalidEpoch++
	slotWake := m.takeLatencySlotWakeLocked()
	m.mu.Unlock()

	for _, cb := range staleWarmups {
		cb(nil, false, thumbDiskSnapshot{})
	}
	if oldCancel != nil {
		oldCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	for _, fn := range latCancels {
		fn()
	}
	if slotWake != nil {
		slotWake()
	}
	return cancelled + evicted
}

// ProbeRev returns a monotonic revision bumped whenever cached latency,
// resolution, or stream metadata changes.
func (m *Manager) ProbeRev() uint64 {
	if m == nil {
		return 0
	}
	return m.probeRev.Load()
}

// ClearRev returns a monotonic revision bumped by every ClearCache call.
func (m *Manager) ClearRev() uint64 {
	if m == nil {
		return 0
	}
	return m.clearRev.Load()
}

// SetLatency records a latency probe entry in the cache.
func (m *Manager) SetLatency(key string, entry LatencyEntry) {
	if m == nil || key == "" {
		return
	}
	if entry.ProbedAt.IsZero() {
		entry.ProbedAt = time.Now()
	}
	m.mu.Lock()
	m.storeLatencyLocked(key, entry)
	m.mu.Unlock()
}

// GetLatency returns a cached latency probe if fresh.
func (m *Manager) GetLatency(key string) (LatencyEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.getLatencyLocked(key)
}

func (m *Manager) getLatencyLocked(key string) (LatencyEntry, bool) {
	node := m.latencies[key]
	if node == nil {
		return LatencyEntry{}, false
	}
	if !time.Now().Before(node.entry.ExpiresAt()) {
		m.deleteLatencyNodeLocked(node)
		m.probeRev.Add(1)
		return LatencyEntry{}, false
	}
	return node.entry, true
}

const maxPendingLatencyProbes = 4096

type latencyWaiter struct {
	ctx    context.Context
	onDone func(LatencyEntry)
	stop   func() bool
}

type latencyProbeJob struct {
	key, streamURL, ua string
	headers            map[string]string
	client             *http.Client

	// Guarded by Manager.mu. probeCtx stays live as long as at least one waiter
	// has a live context and the job has not been canceled/invalidated.
	waiters     []*latencyWaiter
	probeCtx    context.Context
	probeCancel context.CancelFunc
}

func (job *latencyProbeJob) hasLiveWaiterLocked() bool {
	if job == nil {
		return false
	}
	for _, w := range job.waiters {
		if w.ctx.Err() == nil {
			return true
		}
	}
	return false
}

func (job *latencyProbeJob) stopWaitersLocked() {
	if job == nil {
		return
	}
	for _, w := range job.waiters {
		if w.stop != nil {
			w.stop()
			w.stop = nil
		}
	}
}

func sameContext(a, b context.Context) bool {
	if a == nil || b == nil {
		return a == b
	}
	// Context implementations in Go are conventionally comparable pointers, but
	// guard against uncomparable custom context values just in case.
	defer func() { _ = recover() }()
	return a == b
}

func (m *Manager) addLatencyWaiterLocked(job *latencyProbeJob, parentCtx context.Context, onDone func(LatencyEntry)) {
	for _, existing := range job.waiters {
		if sameContext(existing.ctx, parentCtx) {
			if existing.onDone == nil && onDone != nil {
				existing.onDone = onDone
			}
			return
		}
	}
	w := &latencyWaiter{ctx: parentCtx, onDone: onDone}
	job.waiters = append(job.waiters, w)
	if parentCtx.Done() != nil {
		w.stop = context.AfterFunc(parentCtx, func() {
			m.onLatencyWaiterCanceled(job)
		})
	}
}

func (m *Manager) onLatencyWaiterCanceled(job *latencyProbeJob) {
	m.mu.Lock()
	if job.hasLiveWaiterLocked() {
		m.mu.Unlock()
		return
	}
	var cancels []context.CancelFunc
	if m.latInFlight[job.key] == job {
		delete(m.latInFlight, job.key)
	}
	job.stopWaitersLocked()
	if job.probeCancel != nil {
		cancels = append(cancels, job.probeCancel)
	}
	cancels = append(cancels, m.prunePendingLatencyLocked()...)
	wake := m.takeLatencySlotWakeLocked()
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	if wake != nil {
		wake()
	}
}

// RequestLatency measures stream connect/response latency asynchronously (ms) for showDelay badges.
func (m *Manager) RequestLatency(parentCtx context.Context, client *http.Client, key, streamURL, ua string, headers map[string]string, onDone func(LatencyEntry)) {
	m.requestLatency(parentCtx, client, key, streamURL, ua, headers, false, onDone)
}

// RefreshLatency requests a new measurement even while a cached result is fresh.
// It reports whether the request was queued or coalesced with existing work.
func (m *Manager) RefreshLatency(parentCtx context.Context, client *http.Client, key, streamURL, ua string, headers map[string]string, onDone func(LatencyEntry)) bool {
	return m.requestLatency(parentCtx, client, key, streamURL, ua, headers, true, onDone)
}

func (m *Manager) requestLatency(parentCtx context.Context, client *http.Client, key, streamURL, ua string, headers map[string]string, force bool, onDone func(LatencyEntry)) bool {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return false
	}
	if key == "" || strings.TrimSpace(streamURL) == "" {
		return false
	}
	m.mu.Lock()
	if parentCtx.Err() != nil {
		m.mu.Unlock()
		return false
	}
	if !force {
		if e, ok := m.getLatencyLocked(key); ok {
			m.mu.Unlock()
			if onDone != nil {
				onDone(e)
			}
			return true
		}
	}
	if m.latInFlight == nil {
		m.latInFlight = make(map[string]*latencyProbeJob)
	}
	if job := m.latInFlight[key]; job != nil && job.hasLiveWaiterLocked() {
		m.addLatencyWaiterLocked(job, parentCtx, onDone)
		m.mu.Unlock()
		return true
	}
	sem := m.ensureLatencySemLocked()
	var prunedCancels []context.CancelFunc
	if force && len(m.latPending) >= maxPendingLatencyProbes {
		prunedCancels = m.prunePendingLatencyLocked()
		if len(m.latPending) >= maxPendingLatencyProbes {
			wake := m.takeLatencySlotWakeLocked()
			m.mu.Unlock()
			for _, fn := range prunedCancels {
				fn()
			}
			if wake != nil {
				wake()
			}
			return false
		}
	}
	if !force {
		if len(m.latPending) > 0 {
			m.noteLatencySlotDroppedLocked()
			m.mu.Unlock()
			return false
		}
		select {
		case sem <- struct{}{}:
		default:
			// Automatic probes may retry on the next render pass. Arm one
			// coalesced slot-freed wake so a row whose request found every slot
			// busy is told to retry when a probe (possibly a canceled one that
			// never reports completion) releases its slot.
			m.noteLatencySlotDroppedLocked()
			m.mu.Unlock()
			return false
		}
	}
	probeCtx, probeCancel := context.WithCancel(context.Background())
	job := &latencyProbeJob{
		key: key, streamURL: streamURL, ua: ua, headers: maps.Clone(headers),
		client: client, probeCtx: probeCtx, probeCancel: probeCancel,
	}
	m.addLatencyWaiterLocked(job, parentCtx, onDone)
	m.latInFlight[key] = job
	if force {
		m.latPending = append(m.latPending, job)
		if !m.latDispatching {
			m.latDispatching = true
			m.startWorkerLocked()
			go func() {
				defer m.finishWorker()
				m.dispatchLatency(sem)
			}()
		}
	} else {
		m.startLatencyProbeLocked(job, sem)
	}
	m.mu.Unlock()
	for _, fn := range prunedCancels {
		fn()
	}
	return true
}

// SetLatencySlotWake installs the callback fired when a latency probe releases
// its slot while an automatic request had been rejected for lack of one. Rows
// mounted on a saturated manager call this once, then request again when the
// wake arrives; the newest callback wins. It is safe to call from the UI
// thread and never runs under Manager.mu.
func (m *Manager) SetLatencySlotWake(fn func()) {
	m.mu.Lock()
	m.latSlotWake = fn
	wake := m.takeLatencySlotWakeLocked()
	m.mu.Unlock()
	if wake != nil {
		wake()
	}
}

// noteLatencySlotDroppedLocked coalesces the wake owed to automatic requests
// rejected while every latency slot was busy. The caller holds m.mu.
func (m *Manager) noteLatencySlotDroppedLocked() {
	m.latSlotWakePending = true
}

// canAcceptAutoLatencyLocked reports whether an automatic latency request can
// immediately acquire a slot without being rejected by a non-empty manual queue
// or a saturated semaphore. The caller holds m.mu.
func (m *Manager) canAcceptAutoLatencyLocked() bool {
	if len(m.latPending) > 0 {
		return false
	}
	sem := m.latencySem
	return sem == nil || len(sem) < cap(sem)
}

// takeLatencySlotWakeLocked consumes the coalesced slot-freed wake once
// automatic latency requests can make progress again (manual queue empty and
// at least one semaphore slot free). The caller holds m.mu.
func (m *Manager) takeLatencySlotWakeLocked() func() {
	if !m.latSlotWakePending || m.latSlotWake == nil || !m.canAcceptAutoLatencyLocked() {
		return nil
	}
	m.latSlotWakePending = false
	return m.latSlotWake
}

// fireLatencySlotWake runs the slot-freed wake installed by SetLatencySlotWake,
// if one is owed. It takes m.mu itself and always invokes the callback with no
// lock held: the wake ends in UI code that re-enters the manager, and
// ClearCache's cancellation path must never observe a lock cycle.
func (m *Manager) fireLatencySlotWake() {
	m.mu.Lock()
	wake := m.takeLatencySlotWakeLocked()
	m.mu.Unlock()
	if wake != nil {
		wake()
	}
}

// PruneCanceledLatency removes manual jobs whose owners have canceled them,
// so stale queue entries cannot block automatic probes.
func (m *Manager) PruneCanceledLatency() {
	m.mu.Lock()
	cancels := m.prunePendingLatencyLocked()
	wake := m.takeLatencySlotWakeLocked()
	m.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	if wake != nil {
		wake()
	}
}

func (m *Manager) prunePendingLatencyLocked() []context.CancelFunc {
	var cancels []context.CancelFunc
	m.latPending = slices.DeleteFunc(m.latPending, func(job *latencyProbeJob) bool {
		if m.latInFlight[job.key] != job {
			if job != nil {
				job.stopWaitersLocked()
				if job.probeCancel != nil {
					cancels = append(cancels, job.probeCancel)
				}
			}
			return true
		}
		if !job.hasLiveWaiterLocked() {
			delete(m.latInFlight, job.key)
			job.stopWaitersLocked()
			if job.probeCancel != nil {
				cancels = append(cancels, job.probeCancel)
			}
			return true
		}
		return false
	})
	return cancels
}

// One dispatcher waits for capacity on behalf of the entire manual FIFO.
// Cancelled entries are discarded before they acquire a probe context.
func (m *Manager) dispatchLatency(sem chan struct{}) {
	for {
		m.mu.Lock()
		if len(m.latPending) == 0 {
			m.latDispatching = false
			wake := m.takeLatencySlotWakeLocked()
			m.mu.Unlock()
			if wake != nil {
				wake()
			}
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
		var canceled []context.CancelFunc
		for len(m.latPending) != 0 {
			job := m.latPending[0]
			m.latPending[0] = nil
			m.latPending = m.latPending[1:]
			if m.latInFlight[job.key] != job {
				if job != nil {
					job.stopWaitersLocked()
					if job.probeCancel != nil {
						canceled = append(canceled, job.probeCancel)
					}
				}
				continue
			}
			if !job.hasLiveWaiterLocked() {
				delete(m.latInFlight, job.key)
				job.stopWaitersLocked()
				if job.probeCancel != nil {
					canceled = append(canceled, job.probeCancel)
				}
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
		for _, fn := range canceled {
			fn()
		}
		if !launched {
			m.fireLatencySlotWake()
		}
	}
}

func (m *Manager) startLatencyProbeLocked(job *latencyProbeJob, sem chan struct{}) {
	ctx := job.probeCtx
	cancel := job.probeCancel
	mgrCtx := m.ensureRunCtxLocked()
	stopMgrCancel := context.AfterFunc(mgrCtx, cancel)

	m.startWorkerLocked()
	go func() {
		defer m.finishWorker()
		defer stopMgrCancel()
		defer cancel()
		defer func() {
			m.mu.Lock()
			if m.latInFlight[job.key] == job {
				delete(m.latInFlight, job.key)
			}
			job.stopWaitersLocked()
			m.mu.Unlock()
			<-sem
			// The slot is free now: wake rows whose automatic request found it
			// busy. A canceled probe reports no completion of its own, so this
			// is the only notification those rows get.
			m.fireLatencySlotWake()
		}()
		if ctx.Err() != nil || mgrCtx.Err() != nil {
			return
		}
		probeCtx, stopProbe := context.WithTimeout(ctx, 4*time.Second)
		entry := ProbeStreamLatency(probeCtx, job.client, job.streamURL, job.ua, job.headers)
		stopProbe()
		var callbacks []func(LatencyEntry)
		m.mu.Lock()
		stale := m.latInFlight[job.key] != job || mgrCtx.Err() != nil || !job.hasLiveWaiterLocked()
		if !stale {
			m.storeLatencyLocked(job.key, entry)
			delete(m.latInFlight, job.key)
			for _, w := range job.waiters {
				if w.ctx.Err() == nil && w.onDone != nil {
					callbacks = append(callbacks, w.onDone)
				}
			}
		}
		job.stopWaitersLocked()
		m.mu.Unlock()
		for _, cb := range callbacks {
			cb(entry)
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

// SupportsThumbnailInput reports whether a stream can be passed to the thumbnail decoder.
func SupportsThumbnailInput(rawURL string) bool {
	return validateFFmpegMediaInput(rawURL) == nil
}

// SupportsLatencyProbe reports whether the latency probe handles the stream's protocol.
func SupportsLatencyProbe(rawURL string) bool {
	_, _, scheme := latencyProbeTarget(rawURL)
	switch scheme {
	case "http", "https", "rtsp", "rtsps", "rtmp", "rtmps":
		return true
	}
	return false
}

func latencyProbeTarget(rawURL string) (u *url.URL, host, scheme string) {
	if strings.ContainsRune(rawURL, '\\') || isLocalMediaInput(rawURL) {
		return nil, "", ""
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return nil, "", ""
	}
	host = source.NormalizeMediaHost(u.Hostname())
	if host == "" {
		return nil, "", ""
	}
	return u, host, strings.ToLower(u.Scheme)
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
	u, host, scheme := latencyProbeTarget(rawURL)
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
	// Explicit LAN origins bypass the proxy. Public probes use validated IPs.
	var conn net.Conn
	var err error
	if err := dialCtx.Err(); err != nil {
		return 0, false
	}
	if restricted {
		conn, err = dial(dialCtx, "tcp", net.JoinHostPort(host, portString))
	} else {
		addrs, lookupErr := lookupIP(dialCtx, "ip", host)
		if lookupErr != nil || len(addrs) == 0 {
			return 0, false
		}
		ips := make([]netip.Addr, 0, len(addrs))
		for _, ip := range addrs {
			if !ip.IsValid() || source.IsRestrictedMediaAddr(ip) {
				return 0, false
			}
			ips = append(ips, ip.Unmap().WithZone(""))
		}

		if client != nil {
			// Match proxy policy against the original hostname. CONNECT uses the
			// validated IP literal to keep DNS resolution in this process.
			primary, fallback := "http", "https"
			if scheme == "rtmps" || scheme == "rtsps" {
				primary, fallback = "https", "http"
			}
			req := &http.Request{URL: &url.URL{Scheme: primary, Host: net.JoinHostPort(rawHost, portString)}}
			proxy, err := source.ResolveStreamProbeProxy(client.Transport, req.WithContext(ctx), fallback)
			if err != nil {
				return 0, false
			}
			if proxy != nil {
				return probeStreamTCPProxy(ctx, proxy, ips, portString)
			}
		}
		conn, err = netx.DialValidatedIPs(dialCtx, "tcp", portString, ips, dial)
	}
	if err != nil {
		return 0, false
	}
	_ = conn.Close()
	return time.Since(start), true
}

func probeStreamTCPProxy(ctx context.Context, proxy *url.URL, ips []netip.Addr, targetPort string) (time.Duration, bool) {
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
	// IPv4-only proxies can stall when asked to connect to an IPv6 literal.
	slices.SortStableFunc(ips, func(a, b netip.Addr) int {
		switch {
		case a.Is4() == b.Is4():
			return 0
		case a.Is4():
			return -1
		default:
			return 1
		}
	})
	for i, ip := range ips {
		if ctx.Err() != nil {
			break
		}
		attempt, cancel := netx.DialAttemptContext(ctx, len(ips)-i)
		target := net.JoinHostPort(ip.String(), targetPort)
		elapsed, err := netx.TestProxyConnectivity(attempt, scheme, proxy.Hostname(), port, user, pass, target)
		cancel()
		if err == nil {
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
	if !m.waitStartupRecovery() {
		return 0, 0
	}
	m.diskMu.RLock()
	defer m.diskMu.RUnlock()
	if !m.recoveryOK.Load() {
		return 0, 0
	}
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
	var allStaleWarmups []thumbWarmupDone
	var slotWake func()
	defer func() {
		for _, cb := range allStaleWarmups {
			cb(nil, false, thumbDiskSnapshot{})
		}
		if slotWake != nil {
			slotWake()
		}
	}()
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	unlockCache, lockErr := lockThumbCache(m.cacheDir)
	if lockErr == nil {
		defer unlockCache()
	}
	if lockErr == nil && !m.ensureStartupRecoveryLocked() && m.cacheDir != "" {
		if m.recoverThumbTransactions() {
			m.recoveryOK.Store(true)
		}
	}

	m.mu.Lock()
	m.gen++
	latCancels := m.clearPendingLocked()
	allStaleWarmups = append(allStaleWarmups, m.invalidateStaleWarmupsLocked()...)
	oldCancel := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels = append(cancels, fn)
	}
	m.clearMemThumbsLocked()
	clear(m.thumbVer)
	clear(m.thumbInvalidVer)
	m.clearStaleLocked()
	clear(m.resolutions)
	clear(m.streamMeta)
	clear(m.metaProbed)
	clear(m.failedAt)
	m.failedOrder.clear()
	m.clearLatenciesLocked()
	clear(m.diskKeys)
	m.staleProtectEpoch++
	m.probeRev.Add(1)
	m.clearRev.Add(1)
	if w := m.takeLatencySlotWakeLocked(); w != nil {
		slotWake = w
	}
	cacheDir := m.cacheDir
	afterGen := m.testAfterClearGen
	m.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	for _, fn := range cancels {
		fn()
	}
	for _, fn := range latCancels {
		fn()
	}
	if afterGen != nil {
		afterGen()
	}

	var errs []error
	// diskIncomplete records that the emptied mirror may not match the disk:
	// a directory that could not be read or a managed file that could not be
	// removed leaves thumbnails behind, and treating them as provably absent
	// would make GetThumbnail/requestThumbnail skip them until the next
	// successful scan.
	diskIncomplete := lockErr != nil
	if lockErr != nil && !os.IsNotExist(lockErr) {
		errs = append(errs, lockErr)
	}
	if cacheDir != "" && lockErr == nil {
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, err)
				diskIncomplete = true
			}
		} else {
			cutoff := time.Now().Add(-staleTempFileAge)
			// blocked holds live basenames whose previous thumbnail could not be
			// removed. Their live file is kept so a restart can never restore a
			// cleared backup over it; their transaction markers are kept too, so
			// a rejected frame is not exposed by a half-applied clear.
			blocked := make(map[string]bool)
			var removedBackups []string
			hasMarkers := false
			// Phase 1: staging files other than the transaction markers. The
			// previous thumbnail in a backup name must be gone before the live
			// name is cleared, or a crash between the two could be undone by the
			// next start. Removed regardless of age.
			for _, e := range entries {
				name := e.Name()
				if live, ok := thumbTxnLiveName(name, thumbBackupPrefix); ok {
					rmErr := m.removeDiskFile("clear-backup", filepath.Join(cacheDir, name))
					if rmErr != nil && !os.IsNotExist(rmErr) {
						blocked[live] = true
						diskIncomplete = true
						errs = append(errs, rmErr)
					} else {
						removedBackups = append(removedBackups, name)
						if rmErr == nil {
							m.markBackupUnlinkDirtyLocked(name)
						}
					}
					continue
				}
				if _, ok := thumbTxnLiveName(name, thumbQuarantinePrefix); ok {
					// Report quarantine removal errors while continuing to clear
					// the rest of the cache directory.
					if err := m.removeDiskFile("clear-quarantine", filepath.Join(cacheDir, name)); err != nil && !os.IsNotExist(err) {
						errs = append(errs, err)
					}
					continue
				}
				if _, ok := thumbTxnLiveName(name, thumbPendingPrefix); ok {
					hasMarkers = true
				} else if _, ok := thumbTxnLiveName(name, thumbRejectedPrefix); ok {
					hasMarkers = true
				}
			}
			// Flush backup unlinks before removing live files where the
			// filesystem supports directory sync. Carry unlinks across I/O
			// failures so retries still enforce the ordering.
			phase1SyncOK := true
			if len(removedBackups) > 0 || len(m.diskUnflushedBackupUnlinks) > 0 {
				if _, err := m.syncThumbDir("sync-clear-backups", cacheDir); err != nil {
					phase1SyncOK = false
					diskIncomplete = true
					errs = append(errs, err)
				} else {
					for _, name := range removedBackups {
						delete(m.diskRetainedBackups, name)
					}
					m.clearBackupUnlinkDirtyLocked()
				}
			}
			// Phase 2: live thumbnails and non-managed in-flight temps. Every
			// managed live file is removed regardless of age unless its backup
			// could not be removed or synced above.
			removedLive := false
			if phase1SyncOK {
				for _, e := range entries {
					name := e.Name()
					if e.IsDir() {
						continue
					}
					if isThumbStagingTempFileName(name) {
						continue // handled in phases 1 and 3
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
					if blocked[name] {
						continue
					}
					if err := m.removeDiskFile("clear-live", filepath.Join(cacheDir, name)); err != nil && !os.IsNotExist(err) {
						blocked[name] = true
						diskIncomplete = true
						errs = append(errs, err)
					} else {
						removedLive = true
					}
				}
			}
			// Flush live removals before deleting transaction markers where
			// directory sync is available.
			phase2SyncOK := phase1SyncOK
			if phase1SyncOK && (removedLive || hasMarkers) {
				if _, err := m.syncThumbDir("sync-clear-live", cacheDir); err != nil {
					phase2SyncOK = false
					diskIncomplete = true
					errs = append(errs, err)
				}
			}
			// Phase 3: durable transaction markers, only once their live name is
			// clear and the live-removal barrier succeeded. A marker left over a
			// still-present rejected frame must keep blocking that frame.
			removedMarkers := false
			if phase2SyncOK {
				for _, e := range entries {
					name := e.Name()
					live, ok := thumbTxnLiveName(name, thumbPendingPrefix)
					if !ok {
						live, ok = thumbTxnLiveName(name, thumbRejectedPrefix)
					}
					if !ok || blocked[live] {
						continue
					}
					if err := m.removeDiskFile("clear-marker", filepath.Join(cacheDir, name)); err != nil && !os.IsNotExist(err) {
						diskIncomplete = true
						errs = append(errs, err)
					} else {
						removedMarkers = true
					}
				}
			}
			if removedMarkers {
				if _, err := m.syncThumbDir("sync-clear-markers", cacheDir); err != nil {
					diskIncomplete = true
					errs = append(errs, err)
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
	latCancels2 := m.clearPendingLocked()
	allStaleWarmups = append(allStaleWarmups, m.invalidateStaleWarmupsLocked()...)
	oldCancel2 := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels2 := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels2 = append(cancels2, fn)
	}
	m.clearMemThumbsLocked()
	clear(m.thumbVer)
	clear(m.thumbInvalidVer)
	m.clearStaleLocked()
	clear(m.resolutions)
	clear(m.streamMeta)
	clear(m.metaProbed)
	clear(m.failedAt)
	m.failedOrder.clear()
	m.clearLatenciesLocked()
	clear(m.diskKeys)
	m.staleProtectEpoch++
	m.probeRev.Add(1)
	// Latency entries stored while the disk phase ran were cleared again
	// above, so wake settled cards once more.
	m.clearRev.Add(1)
	if w := m.takeLatencySlotWakeLocked(); w != nil {
		slotWake = w
	}
	if diskIncomplete {
		// A managed file survived the clear (or the directory could not be
		// listed). The emptied mirror no longer proves anything about the disk,
		// so withdraw its authority: lookups fall back to the filesystem and a
		// surviving thumbnail stays reachable instead of being reported absent.
		m.diskKeysReady.Store(false)
	} else {
		// Every managed file is gone, so marks protecting readers from a
		// superseded frame that could not be cleaned up no longer apply.
		clear(m.diskRejected)
		clear(m.diskRejectedIdent)
	}
	m.mu.Unlock()
	if oldCancel2 != nil {
		oldCancel2()
	}
	for _, fn := range cancels2 {
		fn()
	}
	for _, fn := range latCancels2 {
		fn()
	}
	if lockErr == nil {
		// Only a clear that held the shared lock mutated the cache directory,
		// and only then is this manager's touch descriptor still valid. Calling
		// the mutation note after a failed lock acquisition would race another
		// manager's release (a use-after-close on the lock file) and bump the
		// shared generation without any disk change.
		m.noteSharedDiskMutationLocked()
	}
	return errors.Join(errs...)
}
