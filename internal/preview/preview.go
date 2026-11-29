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
	"math"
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
	"sync/atomic"
	"time"

	"kankan/internal/netx"
	"kankan/internal/source"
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
		names = []string{"ffmpeg.exe", "ffmpeg"}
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
// the executable, PATH, and standard Homebrew/system folders.
func FindFFmpeg(override string) string {
	candidates := []string{override}
	if exe, err := executablePathFn(); err == nil && strings.TrimSpace(exe) != "" {
		candidates = append(candidates, bundledFFmpegPaths(filepath.Dir(exe))...)
	}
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
	// maxUnlimitedConcurrency is the active-capture cap used when previews are
	// configured with -1 ("不限", APTV Ch. 7.5). It is high enough to feel
	// uncapped for a visible grid while still bounding concurrent FFmpeg
	// processes on modest machines.
	maxUnlimitedConcurrency = 16
	// maxStderrBytes bounds the FFmpeg stderr retained per thumbnail grab so a
	// chatty or hostile stream cannot grow memory without limit.
	maxStderrBytes = 256 << 10
	// stderrTruncationMarker separates the retained stderr prefix from the
	// retained tail when FFmpeg produced more than maxStderrBytes.
	stderrTruncationMarker = "\n--- stderr truncated ---\n"
	// diskCacheReconcileEvery bounds how many thumbnail commits may pass
	// before the approximate on-disk cache counters are reconciled against a
	// real directory scan. Over-budget commits reconcile immediately.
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
	// storeDiskThumbIfCurrent is what keeps a pre-clear image out of m.thumbs,
	// so delivery needs no barrier of its own.
	concurrency   int
	timeout       time.Duration
	maxDiskFiles  int
	maxDiskBytes  int64
	thumbs        map[string]*cachedThumb
	thumbVer      map[string]uint64
	thumbVerEpoch uint64
	capturedAt    map[string]time.Time
	stale         map[string]struct{}
	resolutions   map[string]string
	// streamMeta caches the raw capture metadata (dimensions and frame rate)
	// behind the resolution label, so channel cards can show the APTV FPS badge
	// (25fps/50fps/60fps) without another FFmpeg process (APTV Ch. 7.5/12.3).
	streamMeta           map[string]StreamMeta
	inFlight             map[string]struct{}
	failedAt             map[string]time.Time
	latencies            map[string]LatencyEntry
	latInFlight          map[string]struct{}
	activeRun            map[uint64]context.CancelFunc
	nextJobID            uint64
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

	// Approximate on-disk thumbnail cache totals, guarded by diskMu. They are
	// updated incrementally on every commit and reconciled against a real
	// directory scan only when a ceiling is exceeded or every
	// diskCacheReconcileEvery commits.
	diskFiles          int
	diskBytes          int64
	diskSinceReconcile int
}

// resolvePreviewConcurrency maps the user-facing preview concurrency preference
// to the active capture cap. APTV Ch. 7.5: -1 means unlimited, 0 disables
// previews; every other value is taken literally.
func resolvePreviewConcurrency(concurrency int) int {
	if concurrency < 0 {
		return maxUnlimitedConcurrency
	}
	return concurrency
}

// NewManager creates a preview & latency manager storing JPEG thumbnails in cacheDir (memory-only if empty).
// The stale-temp sweep and the disk-cache index snapshot run on a background
// goroutine, so constructing a manager at startup never blocks the UI thread on
// directory I/O; call WaitDiskIndexReady for a deterministic sync point.
// A negative concurrency selects the uncapped (-1 "不限") limit.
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
		inFlight:      make(map[string]struct{}),
		failedAt:      make(map[string]time.Time),
		latencies:     make(map[string]LatencyEntry),
		latInFlight:   make(map[string]struct{}),
		activeRun:     make(map[uint64]context.CancelFunc),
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

		m.mu.Lock()
		if m.gen != startGen || (m.runCtx != nil && m.runCtx.Err() != nil) {
			m.mu.Unlock()
			continue
		}
		if !merge || m.diskKeys == nil {
			m.diskKeys = make(map[string]struct{}, len(names))
		}
		for name := range names {
			m.diskKeys[name] = struct{}{}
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
	ct.accessed = time.Now()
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
	if _, busy := m.latInFlight[key]; busy {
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
		ct.accessed = time.Now()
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
		ct.accessed = time.Now()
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
		delete(m.failedAt, key)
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
	_, _ = m.evictDiskCacheLocked(cacheDir, keepBase, maxFiles, maxBytes)
}

// noteDiskCommitLocked accounts for a just-committed managed thumbnail of
// addedBytes and enforces the cache ceilings. Counts are maintained
// incrementally; a full cacheDir scan runs only when the totals come within
// one reconciliation window of a ceiling, exceed one, or the commit counter
// reaches diskCacheReconcileEvery — so a session that caches a few hundred of
// a 1,000-file budget never pays the directory scan per commit.
// Caller must hold m.diskMu.Lock() (and must NOT hold m.mu).
func (m *Manager) noteDiskCommitLocked(cacheDir, keepBase string, addedBytes int64, maxFiles int, maxBytes int64) {
	if cacheDir == "" {
		return
	}
	if maxFiles <= 0 {
		maxFiles = maxDiskCacheFiles
	}
	if maxBytes <= 0 {
		maxBytes = maxDiskCacheBytes
	}
	if addedBytes > 0 {
		m.diskBytes += addedBytes
	}
	m.diskFiles++
	m.diskSinceReconcile++
	fileHeadroom := int64(diskCacheReconcileEvery)
	byteHeadroom := maxBytes / 8
	nearCeiling := int64(m.diskFiles)+fileHeadroom > int64(maxFiles) ||
		m.diskBytes > maxBytes-byteHeadroom
	if !nearCeiling && m.diskSinceReconcile < diskCacheReconcileEvery {
		return
	}
	m.diskSinceReconcile = 0
	files, bytes := m.evictDiskCacheLocked(cacheDir, keepBase, maxFiles, maxBytes)
	m.diskFiles = files
	m.diskBytes = bytes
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

// setDiskKeys replaces the disk-cache mirror with the given basenames and marks
// it complete: the caller scanned the whole directory under diskMu, so misses
// against this snapshot are authoritative for render-path lookups.
func (m *Manager) setDiskKeys(names map[string]struct{}) {
	if names == nil {
		names = make(map[string]struct{})
	}
	m.mu.Lock()
	m.diskKeys = names
	m.mu.Unlock()
	m.diskKeysReady.Store(true)
}

// evictDiskCacheLocked enforces file-count and total-byte ceilings on cacheDir
// by removing the oldest regular managed thumbnail files (by ModTime), skipping
// keepBase (the just-committed thumbnail) and any non-managed files. It also
// refreshes the in-memory disk-cache mirror from the scan and returns the
// surviving managed file count and total bytes so the caller can update its
// approximate counters. Caller must hold m.diskMu.Lock() (and must NOT hold
// m.mu).
func (m *Manager) evictDiskCacheLocked(cacheDir, keepBase string, maxFiles int, maxBytes int64) (int, int64) {
	if cacheDir == "" {
		return 0, 0
	}
	if maxFiles <= 0 {
		maxFiles = maxDiskCacheFiles
	}
	if maxBytes <= 0 {
		maxBytes = maxDiskCacheBytes
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return m.diskFiles, m.diskBytes
	}
	type diskThumbEntry struct {
		name    string
		size    int64
		modTime time.Time
	}
	managed := make(map[string]struct{}, len(entries))
	candidates := make([]diskThumbEntry, 0, len(entries))
	var totalBytes int64
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !isManagedThumbFileName(name) {
			continue
		}
		managed[name] = struct{}{}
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
		m.setDiskKeys(managed)
		return totalFiles, totalBytes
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
			delete(managed, c.name)
		}
	}
	m.setDiskKeys(managed)
	return totalFiles, totalBytes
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
			m.addDiskKeyLocked(committedBase)
		} else {
			_ = os.Remove(path)
			path = ""
		}
	}
	m.bumpThumbVerLocked(key)
	m.storeMemThumbLocked(key, img, path, time.Now(), false)
	m.mu.Unlock()
	if committedBase != "" {
		m.noteDiskCommitLocked(cacheDir, committedBase, fileSize(filepath.Join(cacheDir, committedBase)), maxFiles, maxBytes)
	}
}

// fileSize returns the size of path, or 0 when it cannot be stat'd.
func fileSize(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size()
	}
	return 0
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
		clear(m.streamMeta)
	}
	m.resolutions[key] = label
}

// storeStreamMetaLocked records capture metadata while bounding the map by
// entry count like the resolution labels. Zero fields in meta leave the cached
// value intact, and valid dimensions also refresh the resolution label. Caller
// must hold m.mu.
func (m *Manager) storeStreamMetaLocked(key string, meta StreamMeta) {
	if m.streamMeta == nil {
		m.streamMeta = make(map[string]StreamMeta)
	} else if _, exists := m.streamMeta[key]; !exists && len(m.streamMeta) >= maxResolutionEntries {
		clear(m.streamMeta)
	}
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
	m.streamMeta[key] = current
	if label := FormatResolutionLabel(current.Width, current.Height); label != "" {
		m.storeResolutionLocked(key, label)
	}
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

func (m *Manager) storeDiskThumbIfCurrent(key string, img image.Image, path string, captured time.Time, snap thumbDiskSnapshot) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != snap.gen || m.thumbVerEpoch != snap.epoch || m.thumbVer[key] != snap.keyVer {
		return false
	}
	if _, exists := m.thumbs[key]; exists {
		return false
	}
	// A successful disk load proves the file exists, so record it in the mirror
	// even when the startup snapshot missed it (for example a file restored by
	// an external tool); later renders then keep the fast-path hit.
	if path != "" {
		m.addDiskKeyLocked(filepath.Base(path))
	}
	m.storeMemThumbLocked(key, img, path, captured, true)
	return true
}

// commitDiskThumbIfGen commits a captured frame with resolution metadata only.
// It keeps the older capture call shape working; callers that also parsed the
// frame rate use commitDiskThumbMetaIfGen.
func (m *Manager) commitDiskThumbIfGen(key string, img image.Image, tempPath string, width, height int, expectedGen uint64) (string, bool) {
	return m.commitDiskThumbMetaIfGen(key, img, tempPath, StreamMeta{Width: width, Height: height}, expectedGen)
}

// commitDiskThumbMetaIfGen atomically publishes a captured frame and its
// dimensions/FPS metadata when the capture generation is still current.
func (m *Manager) commitDiskThumbMetaIfGen(key string, img image.Image, tempPath string, meta StreamMeta, expectedGen uint64) (string, bool) {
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
				m.addDiskKeyLocked(filepath.Base(dest))
			} else {
				_ = os.Remove(tempPath)
			}
		} else {
			_ = os.Remove(tempPath)
		}
	}
	m.bumpThumbVerLocked(key)
	m.storeMemThumbLocked(key, img, finalPath, time.Now(), false)
	m.storeStreamMetaLocked(key, meta)
	m.mu.Unlock()
	if finalPath != "" && cacheDir != "" {
		m.noteDiskCommitLocked(cacheDir, filepath.Base(finalPath), fileSize(finalPath), maxFiles, maxBytes)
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
		_, onDisk := m.diskKeys[thumbDiskName(req.Key)]
		requestGen := m.gen
		m.mu.Unlock()
		if indexReady && onDisk {
			scheduled := m.startDiskWarmupForGen(req.Key, requestGen, func(img image.Image, ok bool) {
				if ok {
					if onDone != nil {
						onDone(ThumbnailResult{Key: req.Key, Image: img})
					}
					return
				}
				// The disk entry vanished or could not be decoded. Fall back to
				// a capture atomically under m.mu only if no ClearCache/Configure/
				// cancel bumped the generation since this request was made.
				m.enqueueThumbCaptureIfGen(parentCtx, req, respectFailCooldown, requestGen, onDone)
			}, false)
			if scheduled {
				return
			}
			// Nothing was scheduled because either the image landed in memory
			// or a ClearCache/CancelAll bumped the generation between our
			// snapshot and startDiskWarmup. Deliver if in memory; otherwise only
			// fall back to capture if requestGen is still current.
			if img, ok := m.GetMemoryThumbnail(req.Key); ok {
				if onDone != nil {
					onDone(ThumbnailResult{Key: req.Key, Image: img})
				}
				return
			}
			m.enqueueThumbCaptureIfGen(parentCtx, req, respectFailCooldown, requestGen, onDone)
			return
		} else if !indexReady {
			// Startup index not published yet: preserve the traditional
			// synchronous cache probe for this brief window, so a disk-cached
			// thumbnail still avoids a redundant capture.
			if img, ok := m.GetThumbnail(req.Key); ok {
				if onDone != nil {
					onDone(ThumbnailResult{Key: req.Key, Image: img})
				}
				return
			}
		}
	}
	m.enqueueThumbCapture(parentCtx, req, respectFailCooldown, onDone)
}

// enqueueThumbCapture queues an FFmpeg capture, enforcing the disabled-preview
// state, failure cooldown, and duplicate suppression.
func (m *Manager) enqueueThumbCapture(parentCtx context.Context, req ThumbnailRequest, respectFailCooldown bool, onDone func(ThumbnailResult)) {
	m.enqueueThumbCaptureInternal(parentCtx, req, respectFailCooldown, false, 0, onDone)
}

func (m *Manager) enqueueThumbCaptureIfGen(parentCtx context.Context, req ThumbnailRequest, respectFailCooldown bool, expectedGen uint64, onDone func(ThumbnailResult)) {
	m.enqueueThumbCaptureInternal(parentCtx, req, respectFailCooldown, true, expectedGen, onDone)
}

func (m *Manager) enqueueThumbCaptureInternal(parentCtx context.Context, req ThumbnailRequest, respectFailCooldown, checkGen bool, expectedGen uint64, onDone func(ThumbnailResult)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if checkGen && m.gen != expectedGen {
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
	if _, busy := m.inFlight[req.Key]; busy {
		// A job for this key can still hold the in-flight marker while being
		// unable to run: its requester context was cancelled (view scrolled away),
		// a Configure/cancel replaced the manager run context, or a generation bump
		// superseded it, but it is still waiting in the bounded queue. Dropping the
		// fresh request here would lose the retry entirely: the scheduler later
		// discards the dead entry without ever running anything for this key.
		// Replace the dead queued job in place with this request instead.
		if idx := m.pendingIndexLocked(req.Key); idx >= 0 && m.pendingJobDeadLocked(m.pending[idx]) {
			m.pending[idx] = m.newThumbJobLocked(req, parentCtx, onDone)
			m.scheduleLocked()
		}
		// Otherwise a running capture already covers this key; the request is a
		// genuine duplicate.
		return
	}
	m.inFlight[req.Key] = struct{}{}
	// Bounded queue: drop the oldest queued key when full so continuous
	// scrolling ends up with the newest visible channels queued.
	for len(m.pending) >= maxPendingThumbJobs {
		evicted := m.pending[0]
		m.pending[0] = nil
		m.pending = m.pending[1:]
		delete(m.inFlight, evicted.key)
	}
	m.pending = append(m.pending, m.newThumbJobLocked(req, parentCtx, onDone))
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
	return m.startDiskWarmup(key, func(_ image.Image, ok bool) {
		if ok && onDone != nil {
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
	if w, ok := m.warmups[key]; ok {
		if w.started {
			// A running worker captured its generation when it started and
			// refuses to deliver under any other one. A request made after a
			// cancel/clear must start a fresh promotion instead of attaching
			// to a job whose outcome can only be "superseded".
			if w.gen != curGen {
				m.mu.Unlock()
				return false
			}
		} else if w.gen != curGen {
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
		go m.runDiskWarmup(key, w.gen)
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

// runDiskWarmup loads one disk-cached thumbnail on a bounded worker and
// notifies the coalesced callbacks. The generation captured when the promotion
// was requested is validated before the disk is read, before the image may be
// published into the memory cache, and before a wakeup fires: a promotion
// queued before a cancel or memory-pressure clear must never restore an
// evicted thumbnail to the memory cache. A failed load (file vanished, corrupt,
// or a cache generation change) drops the key from the disk mirror so later
// requests fall through to a real capture instead of re-reading the same bad
// file; the mirror is left alone when the generation moved on, because that
// path (ClearCache, Configure, cancel) already owns the cache contents.
//
// The callbacks run with no lock held: they are external UI code that may call
// CancelAll, ClearCache or HandleMemoryPressure synchronously, and holding any
// lock across them would deadlock. Nothing is lost by releasing mu first:
// storeDiskThumbIfCurrent already refused to publish the image under a stale
// generation, so a clear that bumped the generation can never be undone by this
// delivery. A delivery that was already past its generation check may still be
// handed to its callback after the clear returned; the UI-side bitmap cache
// guards against showing it with its own generation counter.
func (m *Manager) runDiskWarmup(key string, gen uint64) {
	if m.testWarmupBeforeLoad != nil {
		m.testWarmupBeforeLoad()
	}
	img, ok := m.loadDiskThumbIfGen(key, gen)

	m.mu.Lock()
	current := m.gen == gen
	if !ok && current {
		if _, inMem := m.thumbs[key]; !inMem {
			delete(m.diskKeys, thumbDiskName(key))
		}
	}
	w := m.warmups[key]
	delete(m.warmups, key)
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
// generation captured when the promotion was requested.
func (m *Manager) loadDiskThumbIfGen(key string, gen uint64) (image.Image, bool) {
	m.diskMu.RLock()
	m.mu.Lock()
	if m.gen != gen {
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return nil, false
	}
	if ct, ok := m.thumbs[key]; ok {
		ct.accessed = time.Now()
		img := ct.img
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return img, true
	}
	if m.diskKeyKnownAbsentLocked(key) {
		m.mu.Unlock()
		m.diskMu.RUnlock()
		return nil, false
	}
	snap := thumbDiskSnapshot{gen: gen, keyVer: m.thumbVer[key], epoch: m.thumbVerEpoch}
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
	if !m.storeDiskThumbIfCurrent(key, img, p, fi.ModTime(), snap) {
		return nil, false
	}
	return img, true
}

// newThumbJobLocked snapshots the manager state a queued capture needs to run.
// Caller must hold m.mu.
func (m *Manager) newThumbJobLocked(req ThumbnailRequest, parentCtx context.Context, onDone func(ThumbnailResult)) *thumbJob {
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

// pendingJobDeadLocked reports whether a queued job can no longer run, so a
// fresh request for its key may safely replace it. Caller must hold m.mu.
func (m *Manager) pendingJobDeadLocked(job *thumbJob) bool {
	if job == nil {
		return true
	}
	return job.gen != m.gen || job.parentCtx.Err() != nil || job.mgrCtx.Err() != nil
}

// clearPendingLocked drops every queued job and its in-flight marker. Caller
// must hold m.mu; jobs already holding a slot are unaffected (they observe the
// generation bump and abort before launching FFmpeg).
func (m *Manager) clearPendingLocked() {
	for i := range m.pending {
		delete(m.inFlight, m.pending[i].key)
		m.pending[i] = nil
	}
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
		if job.gen != m.gen || job.parentCtx.Err() != nil || job.mgrCtx.Err() != nil {
			delete(m.inFlight, job.key)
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
		delete(m.inFlight, job.key)
		m.scheduleLocked()
		m.mu.Unlock()
	}()

	// Re-check launcher state under m.mu: a Configure/cancel that landed
	// between scheduling and this goroutine starting must never let the job
	// spawn FFmpeg.
	m.mu.Lock()
	if job.gen != m.gen || m.concurrency <= 0 || job.mgrCtx.Err() != nil || job.parentCtx.Err() != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(job.parentCtx, job.timeout)
	stopMgrCancel := context.AfterFunc(job.mgrCtx, cancel)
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

	img, tempPath, meta, err := m.grabFrameSyncWithRes(ctx, job.ffmpegPath, job.req)
	m.mu.Lock()
	stale := job.gen != m.gen || job.mgrCtx.Err() != nil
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
		if m.gen == job.gen {
			m.recordFailedLocked(job.key, time.Now())
		}
		m.mu.Unlock()
		if job.onDone != nil {
			job.onDone(ThumbnailResult{Key: job.key, Err: err})
		}
		return
	}
	finalPath, ok := m.commitDiskThumbMetaIfGen(job.key, img, tempPath, meta, job.gen)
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
	if isHTTP {
		if err := opts.ValidateHeaders(); err != nil {
			return nil, "", StreamMeta{}, fmt.Errorf("预览请求配置无效：%w", err)
		}
	}
	useProxyUpstream := isHTTP && (source.HasCredentialHeaders(req.Headers) || strings.TrimSpace(req.Referer) != "")
	img, output, meta, err := m.grabFrame(ctx, ff, req, opts, isHTTP, useProxyUpstream)
	var exitErr *exec.ExitError
	if isHTTP && !useProxyUpstream && ctx.Err() == nil && errors.As(err, &exitErr) {
		// The proxy can recover playlists on any path that reject FFmpeg's initial Range.
		return m.grabFrame(ctx, ff, req, opts, true, true)
	}
	return img, output, meta, err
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
		return w.head.String()
	}
	return w.head.String() + stderrTruncationMarker + string(w.tail)
}

func (m *Manager) grabFrame(ctx context.Context, ff string, req ThumbnailRequest, opts source.SameOriginProxyOptions, isHTTP, useProxyUpstream bool) (image.Image, string, StreamMeta, error) {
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
	lowerURL := strings.ToLower(strings.TrimSpace(req.StreamURL))
	isRTSP := strings.HasPrefix(lowerURL, "rtsp://") || strings.HasPrefix(lowerURL, "rtsps://")
	isLocal := isLocalMediaInput(req.StreamURL)
	if p := strings.TrimSpace(req.ProxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return nil, "", StreamMeta{}, fmt.Errorf("预览代理配置无效：%w", pErr)
		}
		return nil, "", StreamMeta{}, errors.New("预览抓取暂不支持通过代理访问非 HTTP/HTTPS 协议流")
	}

	inputTarget := normalizeMediaInput(req.StreamURL)
	if useProxyUpstream {
		localURL, stopProxy, pErr := source.StartSameOriginHTTPProxyWithOptions(ctx, req.StreamURL, opts)
		if pErr != nil {
			return nil, "", StreamMeta{}, fmt.Errorf("启动同源预览代理失败：%w", pErr)
		}
		defer stopProxy()
		inputTarget = localURL
	}
	// Belt-and-suspenders: the raw URL was validated in grabFrameSyncWithRes,
	// and normalization can only produce slash-, backslash-, or drive-prefixed
	// paths, but the argv construction site itself carries the invariant.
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
	// Network/live inputs: cap probing so a single-frame grab returns quickly
	// instead of analyzing the whole stream first. Local files keep FFmpeg's
	// defaults so format/stream detection stays exact.
	if !isLocal {
		args = append(args, "-probesize", "512k", "-analyzeduration", "1000000")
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
		return nil, "", StreamMeta{}, fmt.Errorf("预览代理配置无效：%w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env

	stderr := newBoundedStderrWriter()
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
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
	clear(m.thumbs)
	clear(m.capturedAt)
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

// latencyProbeClient is the shared fallback client for HTTP latency probes.
// Building a client per probe (DefaultHTTPClient clones http.DefaultTransport
// each time) threw away the connection pool for every channel and forced a
// fresh TCP/TLS handshake; one shared client keeps connections warm.
var latencyProbeClient = sync.OnceValue(func() *http.Client {
	return source.SameOriginClient(source.DefaultHTTPClient(4 * time.Second))
})

// ProbeStreamLatency measures TTFB (HTTP/HTTPS) or TCP handshake latency (RTSP/RTMP) in milliseconds.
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
			client = latencyProbeClient()
		} else {
			client = source.SameOriginClient(client)
		}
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
			if tr := probeBaseTransport(client.Transport); tr != nil && tr.Proxy != nil {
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
//
// The generation bump under m.mu is what keeps the cache empty: every path that
// repopulates m.thumbs (disk loads, warmup promotions, captures) publishes only
// when the generation it snapshotted is still current. No lock is held across
// the external callbacks below, so a callback invoking CancelAll/ClearCache/
// HandleMemoryPressure can never deadlock. If the directory cannot be read or
// any managed file cannot be removed, the disk index is withdrawn instead of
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
	clear(m.thumbs)
	clear(m.thumbVer)
	clear(m.capturedAt)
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
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				name := e.Name()
				if !e.IsDir() && (isManagedThumbFileName(name) || isStaleTempThumbFileName(name)) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			for _, name := range names {
				if err := os.Remove(filepath.Join(cacheDir, name)); err != nil && !os.IsNotExist(err) {
					diskIncomplete = true
					if firstErr == nil {
						firstErr = err
					}
				}
			}
		}
	}
	m.diskFiles, m.diskBytes, m.diskSinceReconcile = 0, 0, 0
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
	clear(m.thumbs)
	clear(m.thumbVer)
	clear(m.capturedAt)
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
