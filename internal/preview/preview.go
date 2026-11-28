package preview

import (
	"bytes"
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
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"kankan/internal/netx"
	"kankan/internal/source"
)

// FindFFmpeg locates ffmpeg across explicit override, PATH, and standard Homebrew/system folders.
func FindFFmpeg(override string) string {
	candidates := []string{override}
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

func isLocalMediaInput(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if isWindowsDrivePath(trimmed) || strings.HasPrefix(trimmed, `\\`) {
		return true
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "file://") {
		return true
	}
	return !strings.Contains(lower, "://")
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
	maxThumbDimension = 8192
	// maxThumbPixels bounds width*height so a crafted image header cannot
	// request a multi-gigabyte allocation inside image.Decode.
	maxThumbPixels int64 = 32 << 20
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
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("解析预览图尺寸失败：%w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxThumbDimension || cfg.Height > maxThumbDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxThumbPixels {
		return nil, fmt.Errorf("预览图尺寸超出限制：%dx%d", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	return img, err
}

// validateFFmpegMediaInput rejects stream inputs FFmpeg could misinterpret.
// FFmpeg consumes the token after -i as the input value even when it begins
// with "-", but argv handling differs across builds and forks, so a leading
// dash is rejected outright instead of trusted to be consumed as a filename.
// NUL can never appear in an exec argument. CR/LF inside a scheme-bearing URL
// smuggles control characters into FFmpeg's own protocol handlers (its HTTP
// request line is built from the raw URL), so such URLs are refused; bare
// local paths keep CR/LF because POSIX filenames may legally contain them.
func validateFFmpegMediaInput(target string) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("媒体输入为空")
	}
	if strings.HasPrefix(target, "-") {
		return fmt.Errorf("拒绝以“-”开头的媒体输入（疑似 FFmpeg 选项）：%q", target)
	}
	if strings.ContainsRune(target, 0) {
		return errors.New("媒体输入包含 NUL 字符")
	}
	if strings.Contains(target, "://") && strings.ContainsAny(target, "\r\n") {
		return fmt.Errorf("媒体地址包含换行符：%q", target)
	}
	return nil
}

type cachedThumb struct {
	img      image.Image
	path     string
	accessed time.Time
}

// Manager manages bounded concurrent FFmpeg thumbnail grabs, disk/memory caching, and latency probes.
type Manager struct {
	cacheDir   string
	ffmpegPath string

	mu                   sync.Mutex
	diskMu               sync.RWMutex
	concurrency          int
	timeout              time.Duration
	maxDiskFiles         int
	maxDiskBytes         int64
	thumbs               map[string]*cachedThumb
	thumbVer             map[string]uint64
	thumbVerEpoch        uint64
	capturedAt           map[string]time.Time
	stale                map[string]struct{}
	resolutions          map[string]string
	inFlight             map[string]struct{}
	failedAt             map[string]time.Time
	latencies            map[string]LatencyEntry
	latInFlight          map[string]struct{}
	activeRun            map[uint64]context.CancelFunc
	nextJobID            uint64
	gen                  uint64
	runCtx               context.Context
	runCancel            context.CancelFunc
	sem                  chan struct{}
	latencySem           chan struct{}
	testBeforeDiskCommit func()
	testAfterClearGen    func()
}

// NewManager creates a preview & latency manager storing JPEG thumbnails in cacheDir (memory-only if empty).
func NewManager(cacheDir, ffmpegPath string, concurrency int, timeout time.Duration) *Manager {
	if concurrency < 0 {
		concurrency = 2
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if cacheDir != "" {
		_ = os.MkdirAll(cacheDir, 0o755)
		sweepStaleTempFiles(cacheDir)
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	m := &Manager{
		cacheDir:     cacheDir,
		ffmpegPath:   ffmpegPath,
		concurrency:  concurrency,
		timeout:      timeout,
		maxDiskFiles: maxDiskCacheFiles,
		maxDiskBytes: maxDiskCacheBytes,
		thumbs:       make(map[string]*cachedThumb),
		thumbVer:     make(map[string]uint64),
		capturedAt:   make(map[string]time.Time),
		stale:        make(map[string]struct{}),
		resolutions:  make(map[string]string),
		inFlight:     make(map[string]struct{}),
		failedAt:     make(map[string]time.Time),
		latencies:    make(map[string]LatencyEntry),
		latInFlight:  make(map[string]struct{}),
		activeRun:    make(map[uint64]context.CancelFunc),
		runCtx:       runCtx,
		runCancel:    runCancel,
		latencySem:   make(chan struct{}, maxLatencyConcurrency),
	}
	if concurrency > 0 {
		m.sem = make(chan struct{}, concurrency)
	}
	return m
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
	m.mu.Unlock()
}

func (m *Manager) ensureRunCtxLocked() context.Context {
	if m.runCtx == nil {
		m.runCtx, m.runCancel = context.WithCancel(context.Background())
	}
	return m.runCtx
}

// Configure updates concurrency and timeout limits dynamically when user preferences change.
func (m *Manager) Configure(concurrency int, timeout time.Duration) {
	if concurrency < 0 {
		concurrency = 0
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.timeout = timeout
	if m.concurrency != concurrency {
		m.concurrency = concurrency
		if concurrency > 0 {
			m.sem = make(chan struct{}, concurrency)
		} else {
			m.sem = nil
		}
	}
}

// GetThumbnail returns an already-cached decoded image from memory or disk.
func (m *Manager) GetThumbnail(key string) (image.Image, bool) {
	if key == "" {
		return nil, false
	}
	m.mu.Lock()
	if ct, ok := m.thumbs[key]; ok {
		ct.accessed = time.Now()
		img := ct.img
		m.mu.Unlock()
		return img, true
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
		ct.accessed = time.Now()
		img := ct.img
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return img, true
	}
	snap := thumbDiskSnapshot{gen: m.gen, keyVer: m.thumbVer[key], epoch: m.thumbVerEpoch}
	m.mu.Unlock()

	p := m.diskPath(key)
	raw, fi, err := readBoundedRegularFileWithInfo(p, maxThumbFileBytes)
	m.diskMu.RUnlock()
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	modTime := fi.ModTime()
	img, err := decodeBoundedThumb(raw)
	if err != nil {
		return nil, false
	}
	if m.testBeforeDiskCommit != nil {
		m.testBeforeDiskCommit()
	}
	if !m.storeDiskThumbIfCurrent(key, img, p, modTime, snap) {
		return nil, false
	}
	return img, true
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

// InvalidateThumbnails marks cached thumbnails for keys as stale without clearing currently
// displayed bitmaps, and resets failure cooldowns so background refreshes run promptly.
func (m *Manager) InvalidateThumbnails(keys []string) {
	if len(keys) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range keys {
		if key == "" {
			continue
		}
		m.markStaleLocked(key)
		delete(m.failedAt, key)
	}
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
	f, err := os.Open(path)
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

// evictDiskCache enforces file-count and total-byte ceilings on cacheDir under
// m.diskMu.Lock() so concurrent disk commits cannot race with eviction.
func (m *Manager) evictDiskCache(cacheDir, keepBase string, maxFiles int, maxBytes int64) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.evictDiskCacheLocked(cacheDir, keepBase, maxFiles, maxBytes)
}

// evictDiskCacheLocked enforces file-count and total-byte ceilings on cacheDir
// by removing the oldest regular managed thumbnail files (by ModTime), skipping
// keepBase (the just-committed thumbnail) and any non-managed files. Caller
// must hold m.diskMu.Lock() (and must NOT hold m.mu).
func (m *Manager) evictDiskCacheLocked(cacheDir, keepBase string, maxFiles int, maxBytes int64) {
	if cacheDir == "" {
		return
	}
	if maxFiles <= 0 {
		maxFiles = maxDiskCacheFiles
	}
	if maxBytes <= 0 {
		maxBytes = maxDiskCacheBytes
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return
	}
	type diskThumbEntry struct {
		name    string
		size    int64
		modTime time.Time
	}
	candidates := make([]diskThumbEntry, 0, len(entries))
	var totalBytes int64
	for _, e := range entries {
		name := e.Name()
		if !isManagedThumbFileName(name) {
			continue
		}
		fi, infoErr := e.Info()
		if infoErr != nil || !fi.Mode().IsRegular() {
			continue
		}
		candidates = append(candidates, diskThumbEntry{
			name:    name,
			size:    fi.Size(),
			modTime: fi.ModTime(),
		})
		totalBytes += fi.Size()
	}
	totalFiles := len(candidates)
	if totalFiles <= maxFiles && totalBytes <= maxBytes {
		return
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].modTime.Equal(candidates[j].modTime) {
			return candidates[i].modTime.Before(candidates[j].modTime)
		}
		return candidates[i].name < candidates[j].name
	})
	for _, c := range candidates {
		if totalFiles <= maxFiles && totalBytes <= maxBytes {
			break
		}
		if c.name == keepBase {
			continue
		}
		if rmErr := os.Remove(filepath.Join(cacheDir, c.name)); rmErr == nil || os.IsNotExist(rmErr) {
			totalFiles--
			totalBytes -= c.size
		}
	}
}

func (m *Manager) storeMemThumb(key string, img image.Image, path string) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.mu.Lock()
	var committedBase, cacheDir string
	var maxFiles int
	var maxBytes int64
	if path != "" && m.cacheDir != "" && strings.HasPrefix(filepath.Base(path), ".tmp-") {
		dest := m.diskPath(key)
		if err := os.Rename(path, dest); err == nil {
			path = dest
			committedBase = filepath.Base(dest)
			cacheDir = m.cacheDir
			maxFiles = m.maxDiskFiles
			maxBytes = m.maxDiskBytes
		} else {
			_ = os.Remove(path)
			path = ""
		}
	}
	m.bumpThumbVerLocked(key)
	m.storeMemThumbLocked(key, img, path, time.Now(), false)
	m.mu.Unlock()
	if committedBase != "" {
		m.evictDiskCacheLocked(cacheDir, committedBase, maxFiles, maxBytes)
	}
}

// thumbDiskSnapshot captures the generation, per-key version, and version-map
// epoch observed when a disk thumbnail load starts; a commit is accepted only
// if all three still match, so a capture (version bump), cache clear
// (generation bump), or version-map reset (epoch bump) invalidates the load.
type thumbDiskSnapshot struct {
	gen    uint64
	keyVer uint64
	epoch  uint64
}

// storeResolutionLocked records a resolution label while bounding the map by
// entry count. On overflow the whole cache resets: these are short-lived UI
// labels that repopulate from the next capture, and tracking per-entry LRU
// order would cost more than the data is worth.
func (m *Manager) storeResolutionLocked(key, label string) {
	if m.resolutions == nil {
		m.resolutions = make(map[string]string)
	} else if len(m.resolutions) >= maxResolutionEntries {
		clear(m.resolutions)
	}
	m.resolutions[key] = label
}

// bumpThumbVerLocked advances the per-key version guarding disk-cache commits
// while bounding the counter map by entry count. A wholesale reset bumps
// thumbVerEpoch so an in-flight disk load holding a pre-reset version fails
// its epoch check and simply declines to commit (storeDiskThumbIfCurrent
// re-verifies under m.mu); without the epoch, versions restarting at zero
// could alias an older observer's snapshot.
func (m *Manager) bumpThumbVerLocked(key string) {
	if m.thumbVer == nil {
		m.thumbVer = make(map[string]uint64)
	}
	if len(m.thumbVer) >= maxThumbVersionEntries {
		clear(m.thumbVer)
		m.thumbVerEpoch++
	}
	m.thumbVer[key]++
}

// markStaleLocked bounds the stale invalidation map against unbounded growth
// under playlist/URL churn. When the map reaches maxStaleEntries, it first
// drops entries that are absent from both memory and disk so invalidating all
// disk-cached thumbnails never discards an active thumbnail's stale mark.
func (m *Manager) markStaleLocked(key string) {
	if m.stale == nil {
		m.stale = make(map[string]struct{})
	}
	if _, exists := m.stale[key]; !exists && len(m.stale) >= maxStaleEntries {
		var onDisk map[string]struct{}
		if m.cacheDir != "" {
			if entries, err := os.ReadDir(m.cacheDir); err == nil {
				onDisk = make(map[string]struct{}, len(entries))
				for _, e := range entries {
					if !e.IsDir() && isManagedThumbFileName(e.Name()) {
						onDisk[e.Name()] = struct{}{}
					}
				}
			}
		}
		for k := range m.stale {
			if _, inMem := m.thumbs[k]; inMem {
				continue
			}
			if onDisk != nil {
				if _, existsOnDisk := onDisk[thumbDiskName(k)]; existsOnDisk {
					continue
				}
			} else if m.cacheDir != "" {
				if fi, err := os.Stat(m.diskPath(k)); err == nil && !fi.IsDir() {
					continue
				}
			}
			delete(m.stale, k)
		}
		if len(m.stale) >= maxStaleEntries {
			var victim string
			for k := range m.stale {
				if _, inMem := m.thumbs[k]; !inMem {
					victim = k
					break
				}
				if victim == "" {
					victim = k
				}
			}
			if victim != "" {
				delete(m.stale, victim)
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

func (m *Manager) storeDiskThumbIfCurrent(key string, img image.Image, path string, captured time.Time, snap thumbDiskSnapshot) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != snap.gen || m.thumbVerEpoch != snap.epoch || m.thumbVer[key] != snap.keyVer {
		return false
	}
	if _, exists := m.thumbs[key]; exists {
		return false
	}
	m.storeMemThumbLocked(key, img, path, captured, true)
	return true
}

func (m *Manager) commitDiskThumbIfGen(key string, img image.Image, tempPath string, width, height int, expectedGen uint64) (string, bool) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	m.mu.Lock()
	if m.gen != expectedGen {
		m.mu.Unlock()
		if tempPath != "" {
			_ = os.Remove(tempPath)
		}
		return "", false
	}
	finalPath := ""
	cacheDir := m.cacheDir
	maxFiles := m.maxDiskFiles
	maxBytes := m.maxDiskBytes
	if tempPath != "" {
		if cacheDir != "" {
			dest := m.diskPath(key)
			if err := os.Rename(tempPath, dest); err == nil {
				finalPath = dest
			} else {
				_ = os.Remove(tempPath)
			}
		} else {
			_ = os.Remove(tempPath)
		}
	}
	m.bumpThumbVerLocked(key)
	m.storeMemThumbLocked(key, img, finalPath, time.Now(), false)
	if label := FormatResolutionLabel(width, height); label != "" {
		m.storeResolutionLocked(key, label)
	}
	m.mu.Unlock()
	if finalPath != "" && cacheDir != "" {
		m.evictDiskCacheLocked(cacheDir, filepath.Base(finalPath), maxFiles, maxBytes)
	}
	return finalPath, true
}

func (m *Manager) storeMemThumbLocked(key string, img image.Image, path string, captured time.Time, fromDisk bool) {
	now := time.Now()
	m.thumbs[key] = &cachedThumb{img: img, path: path, accessed: now}
	if m.capturedAt == nil {
		m.capturedAt = make(map[string]time.Time)
	}
	if captured.IsZero() && !fromDisk {
		captured = now
	}
	m.capturedAt[key] = captured
	if !fromDisk {
		delete(m.stale, key)
	}
	delete(m.failedAt, key)
	if len(m.thumbs) <= maxMemoryThumbs {
		return
	}
	// Evict oldest accessed thumbnail.
	var oldestKey string
	var oldestAt time.Time
	for k, v := range m.thumbs {
		if oldestKey == "" || v.accessed.Before(oldestAt) {
			oldestKey = k
			oldestAt = v.accessed
		}
	}
	if oldestKey != "" {
		delete(m.thumbs, oldestKey)
		delete(m.capturedAt, oldestKey)
	}
}

// RequestThumbnail schedules an asynchronous FFmpeg single-frame grab if not cached or recently failed.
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

func (m *Manager) requestThumbnail(parentCtx context.Context, req ThumbnailRequest, respectFailCooldown bool, onDone func(ThumbnailResult)) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if req.NoPreview || req.Key == "" || strings.TrimSpace(req.StreamURL) == "" {
		return
	}
	if !req.Force {
		if img, ok := m.GetThumbnail(req.Key); ok {
			if onDone != nil {
				onDone(ThumbnailResult{Key: req.Key, Image: img})
			}
			return
		}
	}
	m.mu.Lock()
	if m.concurrency == 0 || m.sem == nil {
		m.mu.Unlock()
		return
	}
	if _, busy := m.inFlight[req.Key]; busy {
		m.mu.Unlock()
		return
	}
	if respectFailCooldown {
		if tFail, ok := m.failedAt[req.Key]; ok {
			if time.Since(tFail) < thumbnailFailCooldown {
				m.mu.Unlock()
				return
			}
			delete(m.failedAt, req.Key)
		}
	}
	m.inFlight[req.Key] = struct{}{}
	sem := m.sem
	timeout := m.timeout
	ff := m.ffmpegPath
	gen := m.gen
	mgrCtx := m.ensureRunCtxLocked()
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.inFlight, req.Key)
			m.mu.Unlock()
		}()

		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-parentCtx.Done():
			return
		case <-mgrCtx.Done():
			return
		}

		m.mu.Lock()
		// The semaphore send and the cancellation cases can both be ready once
		// the slot frees after a cancel; re-check every context so a cancelled
		// request never spawns FFmpeg nor poisons the failure cooldown.
		if m.gen != gen || mgrCtx.Err() != nil || parentCtx.Err() != nil {
			m.mu.Unlock()
			return
		}
		ctx, cancel := context.WithTimeout(parentCtx, timeout)
		stopMgrCancel := context.AfterFunc(mgrCtx, cancel)
		m.nextJobID++
		jobID := m.nextJobID
		m.activeRun[jobID] = cancel
		m.mu.Unlock()
		defer func() {
			stopMgrCancel()
			cancel()
			m.mu.Lock()
			delete(m.activeRun, jobID)
			m.mu.Unlock()
		}()

		img, tempPath, width, height, err := m.grabFrameSyncWithRes(ctx, ff, req)
		m.mu.Lock()
		stale := m.gen != gen || mgrCtx.Err() != nil
		m.mu.Unlock()
		if stale {
			if tempPath != "" {
				_ = os.Remove(tempPath)
			}
			return
		}
		if err != nil {
			if tempPath != "" {
				_ = os.Remove(tempPath)
			}
			m.mu.Lock()
			if m.gen == gen {
				m.recordFailedLocked(req.Key, time.Now())
			}
			m.mu.Unlock()
			if onDone != nil {
				onDone(ThumbnailResult{Key: req.Key, Err: err})
			}
			return
		}
		finalPath, ok := m.commitDiskThumbIfGen(req.Key, img, tempPath, width, height, gen)
		if !ok {
			return
		}
		if onDone != nil {
			onDone(ThumbnailResult{Key: req.Key, Image: img, Path: finalPath})
		}
	}()
}

func (m *Manager) grabFrameSync(ctx context.Context, ffmpegOverride string, req ThumbnailRequest) (image.Image, string, error) {
	img, output, width, height, err := m.grabFrameSyncWithRes(ctx, ffmpegOverride, req)
	if err == nil && req.Key != "" && width > 0 && height > 0 {
		m.SetResolution(req.Key, width, height)
	}
	return img, output, err
}

func (m *Manager) grabFrameSyncWithRes(ctx context.Context, ffmpegOverride string, req ThumbnailRequest) (image.Image, string, int, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateFFmpegMediaInput(req.StreamURL); err != nil {
		return nil, "", 0, 0, fmt.Errorf("预览输入无效：%w", err)
	}
	ff := FindFFmpeg(ffmpegOverride)
	if ff == "" {
		return nil, "", 0, 0, errors.New("未找到 ffmpeg，无法抓取预览图")
	}
	lowerURL := strings.ToLower(strings.TrimSpace(req.StreamURL))
	isHTTP := strings.HasPrefix(lowerURL, "http://") || strings.HasPrefix(lowerURL, "https://")
	opts := source.SameOriginProxyOptions{
		UserAgent: req.UserAgent, Referer: req.Referer, Headers: req.Headers,
		ProxyURL: req.ProxyURL, DisableSystemProxy: req.DisableSystemProxy,
	}
	if isHTTP {
		if err := opts.ValidateHeaders(); err != nil {
			return nil, "", 0, 0, fmt.Errorf("预览请求配置无效：%w", err)
		}
	}
	useProxyUpstream := isHTTP && (source.HasCredentialHeaders(req.Headers) || strings.TrimSpace(req.Referer) != "")
	img, output, width, height, err := m.grabFrame(ctx, ff, req, opts, isHTTP, useProxyUpstream)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && ctx.Err() == nil && errors.As(err, &exitErr) {
		// The proxy can recover playlists on any path that reject FFmpeg's initial Range.
		return m.grabFrame(ctx, ff, req, opts, true, true)
	}
	return img, output, width, height, err
}

func (m *Manager) grabFrame(ctx context.Context, ff string, req ThumbnailRequest, opts source.SameOriginProxyOptions, isHTTP, useProxyUpstream bool) (image.Image, string, int, int, error) {
	tempDir := ""
	pattern := "kankan-thumb-*.jpg"
	if m.cacheDir != "" {
		tempDir = m.cacheDir
		pattern = ".tmp-*.jpg"
	}
	f, err := os.CreateTemp(tempDir, pattern)
	if err != nil {
		return nil, "", 0, 0, err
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
	lowerURL := strings.ToLower(strings.TrimSpace(req.StreamURL))
	isRTSP := strings.HasPrefix(lowerURL, "rtsp://") || strings.HasPrefix(lowerURL, "rtsps://")
	isLocal := isLocalMediaInput(req.StreamURL)
	if p := strings.TrimSpace(req.ProxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return nil, "", 0, 0, fmt.Errorf("预览代理配置无效：%w", pErr)
		}
		return nil, "", 0, 0, errors.New("预览抓取暂不支持通过代理访问非 HTTP/HTTPS 协议流")
	}

	inputTarget := normalizeMediaInput(req.StreamURL)
	if useProxyUpstream {
		localURL, stopProxy, pErr := source.StartSameOriginHTTPProxyWithOptions(ctx, req.StreamURL, opts)
		if pErr != nil {
			return nil, "", 0, 0, fmt.Errorf("启动同源预览代理失败：%w", pErr)
		}
		defer stopProxy()
		inputTarget = localURL
	}
	// Belt-and-suspenders: the raw URL was validated in grabFrameSyncWithRes,
	// and normalization can only produce slash-, backslash-, or drive-prefixed
	// paths, but the argv construction site itself carries the invariant.
	if err := validateFFmpegMediaInput(inputTarget); err != nil {
		return nil, "", 0, 0, fmt.Errorf("预览输入无效：%w", err)
	}

	if isRTSP && req.RTSPOverTCP {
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
			ua := strings.TrimSpace(req.UserAgent)
			if ua == "" {
				ua = source.DefaultUserAgent()
			}
			args = append(args, "-user_agent", ua)
			var hdrBuf strings.Builder
			for _, key := range slices.Sorted(maps.Keys(req.Headers)) {
				if !strings.EqualFold(key, "user-agent") {
					fmt.Fprintf(&hdrBuf, "%s: %s\r\n", key, strings.TrimSpace(req.Headers[key]))
				}
			}
			if hdrBuf.Len() > 0 {
				args = append(args, "-headers", hdrBuf.String())
			}
		}
	}
	args = append(args,
		"-i", inputTarget,
		"-frames:v", "1",
		"-vf", "scale=360:-2",
		"-q:v", "4",
		outPath,
	)

	cmd := exec.CommandContext(ctx, ff, args...)
	configureSubprocess(cmd)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), req.StreamURL, req.ProxyURL, isHTTP, req.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return nil, "", 0, 0, fmt.Errorf("预览代理配置无效：%w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := summarizeFFmpegError(stderr.String())
		if msg != "" {
			return nil, "", 0, 0, fmt.Errorf("ffmpeg 抓帧失败：%s (%w)", msg, err)
		}
		return nil, "", 0, 0, fmt.Errorf("ffmpeg 抓帧失败：%w", err)
	}
	raw, err := readBoundedRegularFile(outPath, maxThumbFileBytes)
	if err != nil {
		if errors.Is(err, errFileTooLarge) {
			return nil, "", 0, 0, fmt.Errorf("解码预览图失败：预览图文件过大（%w）", err)
		}
		return nil, "", 0, 0, errors.New("预览图生成为空")
	}
	if len(raw) == 0 {
		return nil, "", 0, 0, errors.New("预览图生成为空")
	}
	img, err := decodeBoundedThumb(raw)
	if err != nil {
		return nil, "", 0, 0, fmt.Errorf("解码预览图失败：%w", err)
	}
	width, height := parseFFmpegVideoResolution(stderr.String())
	if (width <= 0 || height <= 0) && img != nil && img.Bounds().Dx() > 360 {
		width, height = img.Bounds().Dx(), img.Bounds().Dy()
	}
	keepOut = true
	return img, outPath, width, height, nil
}

// parseFFmpegVideoResolution extracts the selected input video stream dimensions (WxH) from FFmpeg stderr.
// It parses all input video streams keyed by stream ID (e.g. "0:0", "0:1") while ignoring Output # sections,
// then consults Stream mapping: to return the dimensions of the stream FFmpeg actually selected for capture,
// falling back to the first input video stream only when no mapping line is found.
func parseFFmpegVideoResolution(stderr string) (int, int) {
	type videoDim struct {
		w, h int
	}
	const (
		sectionInput = iota
		sectionMapping
		sectionOutput
	)
	section := sectionInput
	videoDims := make(map[string]videoDim)
	var firstDim videoDim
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
			w, h, ok := parseVideoDimensions(trimmed[idx+len("Video:"):])
			if !ok {
				continue
			}
			if firstDim.w == 0 {
				firstDim = videoDim{w: w, h: h}
			}
			if streamID, hasID := extractFFmpegStreamID(trimmed[:idx]); hasID {
				if _, exists := videoDims[streamID]; !exists {
					videoDims[streamID] = videoDim{w: w, h: h}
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

	if mappedPrimaryID != "" {
		d := videoDims[mappedPrimaryID]
		return d.w, d.h
	}
	if mappedFilterID != "" {
		d := videoDims[mappedFilterID]
		return d.w, d.h
	}
	return firstDim.w, firstDim.h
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

func summarizeFFmpegError(stderr string) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// CancelAll cancels all currently running AND queued thumbnail/latency sessions (e.g. on memory warning or config switch).
func (m *Manager) CancelAll() {
	m.mu.Lock()
	m.gen++
	oldCancel := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels = append(cancels, fn)
	}
	m.mu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}
	for _, fn := range cancels {
		fn()
	}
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

// RequestLatency measures stream connect/response latency asynchronously (ms) for showDelay badges.
func (m *Manager) RequestLatency(parentCtx context.Context, client *http.Client, key, streamURL, ua string, headers map[string]string, onDone func(LatencyEntry)) {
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
	if e, ok := m.getLatencyLocked(key); ok {
		m.mu.Unlock()
		if onDone != nil {
			onDone(e)
		}
		return
	}
	if m.latInFlight == nil {
		m.latInFlight = make(map[string]struct{})
	}
	if _, busy := m.latInFlight[key]; busy {
		m.mu.Unlock()
		return
	}
	sem := m.ensureLatencySemLocked()
	select {
	case sem <- struct{}{}:
	default:
		// All probe slots are occupied; skip without marking unreachable or
		// in-flight so the next render pass retries once a slot frees.
		m.mu.Unlock()
		return
	}
	m.latInFlight[key] = struct{}{}
	gen := m.gen
	mgrCtx := m.ensureRunCtxLocked()
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.latInFlight, key)
			<-sem
			m.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(parentCtx, 4*time.Second)
		stopMgrCancel := context.AfterFunc(mgrCtx, cancel)
		defer func() {
			stopMgrCancel()
			cancel()
		}()
		entry := ProbeStreamLatency(ctx, client, streamURL, ua, headers)
		m.mu.Lock()
		stale := m.gen != gen || mgrCtx.Err() != nil || parentCtx.Err() != nil
		if !stale {
			m.storeLatencyLocked(key, entry)
		}
		m.mu.Unlock()
		if !stale && onDone != nil {
			onDone(entry)
		}
	}()
}

// ProbeStreamLatency measures TTFB (HTTP/HTTPS) or TCP handshake latency (RTSP/RTMP) in milliseconds.
func ProbeStreamLatency(ctx context.Context, client *http.Client, rawURL, ua string, headers map[string]string) LatencyEntry {
	if ctx == nil {
		ctx = context.Background()
	}
	if isLocalMediaInput(rawURL) {
		return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
	}
	scheme := strings.ToLower(u.Scheme)
	start := time.Now()
	switch scheme {
	case "http", "https":
		if client == nil {
			client = source.DefaultHTTPClient(4 * time.Second)
		}
		client = source.SameOriginClient(client)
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
		hostPort := u.Host
		if _, _, err := net.SplitHostPort(hostPort); err != nil {
			defPort := "554"
			switch scheme {
			case "rtsps":
				defPort = "322"
			case "rtmp":
				defPort = "1935"
			case "rtmps":
				defPort = "443"
			}
			hostPort = net.JoinHostPort(u.Hostname(), defPort)
		}
		if client != nil {
			if tr, ok := client.Transport.(*http.Transport); ok && tr != nil && tr.Proxy != nil {
				// Resolve system/custom proxies using the actual non-HTTP scheme
				// (mapping TLS-wrapped rtmps/rtsps to "https") so rtmps/rtsps honor HTTPS_PROXY/ALL_PROXY
				// and rtsp/rtmp consult ALL_PROXY without spuriously matching HTTP_PROXY.
				proxyScheme := scheme
				if scheme == "rtmps" || scheme == "rtsps" {
					proxyScheme = "https"
				}
				pu, pErr := tr.Proxy(&http.Request{URL: &url.URL{Scheme: proxyScheme, Host: hostPort}})
				if pErr != nil {
					return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
				}
				if pu != nil {
					pScheme := strings.ToLower(strings.TrimSpace(pu.Scheme))
					user, pass := "", ""
					if pu.User != nil {
						user = pu.User.Username()
						pass, _ = pu.User.Password()
					}
					switch pScheme {
					case "socks5", "socks5h":
						pPort := pu.Port()
						if pPort == "" {
							return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
						}
						conn, dErr := netx.DialSOCKS5(ctx, nil, net.JoinHostPort(pu.Hostname(), pPort), user, pass, hostPort)
						if dErr != nil {
							return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
						}
						_ = conn.Close()
						ms := max(1, int(time.Since(start).Milliseconds()))
						return LatencyEntry{DelayMs: ms, Reachable: true, ProbedAt: time.Now()}
					case "http", "https":
						pPort := 80
						if pScheme == "https" {
							pPort = 443
						}
						if ps := pu.Port(); ps != "" {
							n, nErr := strconv.Atoi(ps)
							if nErr != nil || n <= 0 || n > 65535 {
								return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
							}
							pPort = n
						}
						dur, tErr := netx.TestProxyConnectivity(ctx, strings.ToUpper(pScheme), pu.Hostname(), pPort, user, pass, hostPort)
						if tErr != nil {
							return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
						}
						return LatencyEntry{DelayMs: max(1, int(dur.Milliseconds())), Reachable: true, ProbedAt: time.Now()}
					default:
						return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
					}
				}
			}
		}
		d := &net.Dialer{Timeout: 3 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", hostPort)
		if err != nil {
			return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
		}
		_ = conn.Close()
		ms := max(1, int(time.Since(start).Milliseconds()))
		return LatencyEntry{DelayMs: ms, Reachable: true, ProbedAt: time.Now()}
	default:
		return LatencyEntry{Reachable: false, ProbedAt: time.Now()}
	}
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
func (m *Manager) ClearCache() error {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()

	m.mu.Lock()
	m.gen++
	oldCancel := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels = append(cancels, fn)
	}
	clear(m.thumbs)
	clear(m.thumbVer)
	clear(m.capturedAt)
	clear(m.stale)
	clear(m.resolutions)
	clear(m.failedAt)
	clear(m.latencies)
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
	if cacheDir != "" {
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			if !os.IsNotExist(err) {
				firstErr = err
			}
		} else {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				name := e.Name()
				if !e.IsDir() && (isManagedThumbFileName(name) || isStaleTempThumbFileName(name)) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			for _, name := range names {
				if err := os.Remove(filepath.Join(cacheDir, name)); err != nil && !os.IsNotExist(err) && firstErr == nil {
					firstErr = err
				}
			}
		}
	}
	m.mu.Lock()
	m.gen++
	oldCancel2 := m.runCancel
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	cancels2 := make([]context.CancelFunc, 0, len(m.activeRun))
	for _, fn := range m.activeRun {
		cancels2 = append(cancels2, fn)
	}
	clear(m.thumbs)
	clear(m.thumbVer)
	clear(m.capturedAt)
	clear(m.stale)
	clear(m.resolutions)
	clear(m.failedAt)
	clear(m.latencies)
	m.mu.Unlock()
	if oldCancel2 != nil {
		oldCancel2()
	}
	for _, fn := range cancels2 {
		fn()
	}
	return firstErr
}
