package preview

import (
	"bytes"
	"container/list"
	"image"
	_ "image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

const (
	// maxLogoFileBytes bounds the on-disk size of a logo asset accepted for decoding.
	maxLogoFileBytes int64 = 16 << 20
	// maxLogoDimension bounds a single decoded logo edge.
	maxLogoDimension = 8192
	// maxLogoPixels bounds width*height so a crafted PNG header cannot request a huge allocation.
	maxLogoPixels int64 = 16 << 20
	// maxDecodedLogos bounds the decoded-image cache by entry count.
	maxDecodedLogos = 256
	// maxDecodedLogoBytes bounds the decoded-image cache by estimated pixel storage.
	maxDecodedLogoBytes int64 = 64 << 20
)

// logoEntry records one indexed logo asset together with the index of the
// directory it was found in (0 = highest priority). The directory index is what
// lets resolution tell a user-imported custom logo in a custom directory apart
// from a lower-priority built-in asset, so a built-in `CCTV1-light.png` can
// never shadow a higher-priority custom `cctv1.png`.
type logoEntry struct {
	path   string
	dirIdx int
}

// LogoResolver resolves built-in channel logo PNGs by normalized channel name (APTV Ch. 13.5).
// Supports both normal dark-friendly assets (`CCTV1.png`) and light-mode variants (`CCTV1-light.png`).
type LogoResolver struct {
	scanMu   sync.Mutex // orders rebuilds without blocking readers of the published index
	decodeMu sync.Mutex // serializes cold decodes of the same asset
	mu       sync.RWMutex
	normal   map[string]logoEntry // normalized key -> entry
	light    map[string]logoEntry // normalized key -> entry (-light variant)
	hashed   map[string]logoEntry // custom-logo hash stem ("h~...") -> entry
	decoded  map[string]image.Image
	// decodedBytes estimates the pixel storage held by decoded.
	decodedBytes int64
	// lru orders decoded cache keys by recency (front = most recently used)
	// and lruIndex maps a cached path to its element, so budget enforcement
	// evicts only the coldest logos in O(1) instead of clearing the whole
	// cache and forcing every visible logo to decode again.
	lru      *list.List
	lruIndex map[string]*list.Element
	dirs     []string
	// gen is bumped by Reload. A cold decode captures it while holding mu just
	// before reading the file and only publishes its result while the captured
	// generation is still current, so a decode that opened a logo file which was
	// then replaced (and Reloaded) cannot repopulate the cleared cache with the
	// stale image. Guarded by mu.
	gen uint64
	// testBeforeStoreDecoded runs before publishing a decoded logo or generated
	// badge so tests can interleave cache invalidation with the in-flight work.
	testBeforeStoreDecoded func()
	// indexed is set once the filename index has been published. It is atomic
	// so UI render passes can ask whether a non-blocking lookup is possible
	// without waiting on a concurrent Index scan.
	indexed atomic.Bool
}

// DefaultLogoDirs returns standard search paths for built-in channel logos.
func DefaultLogoDirs() []string {
	var dirs []string
	if dir, err := customLogoDirFn(); err == nil && dir != "" {
		dirs = append(dirs, dir)
	}
	if exe, err := executablePathFn(); err == nil {
		dirs = append(dirs, filepath.Join(filepath.Dir(exe), "resources", "logos"))
	}
	dirs = append(dirs, filepath.Join("resources", "logos"))
	if runtime.GOOS == "darwin" {
		// Reuse local APTV.app built-in 2,897 channel logo assets when installed on macOS.
		dirs = append(dirs, "/Applications/APTV.app/Contents/Resources")
	}
	return dirs
}

// customLogoDirFn resolves the highest-priority logo directory (the per-user
// imported-logo dir). It is a package variable so tests can point DefaultLogoDirs
// at a temp directory: the resolver's priority order puts a custom logo ahead of
// the built-ins, and no test may read or write the real user profile.
var customLogoDirFn = DefaultCustomLogoDir

// NewLogoResolver creates a LogoResolver scanning dirs in priority order.
func NewLogoResolver(dirs ...string) *LogoResolver {
	if len(dirs) == 0 {
		dirs = DefaultLogoDirs()
	}
	return &LogoResolver{
		normal:   make(map[string]logoEntry),
		light:    make(map[string]logoEntry),
		hashed:   make(map[string]logoEntry),
		decoded:  make(map[string]image.Image),
		lru:      list.New(),
		lruIndex: make(map[string]*list.Element),
		dirs:     append([]string(nil), dirs...),
	}
}

// IsIndexed reports whether the filename index has been published, so a
// non-blocking lookup (GetCachedImage) can resolve a channel to an asset path.
// It never triggers or waits for a scan.
func (r *LogoResolver) IsIndexed() bool {
	return r.indexed.Load()
}

// Index scans configured directories once to build the filename index. Concurrent callers block
// until the scan completes, so a lazy resolver never observes a partially built (empty) index and
// reports a false miss. Use Reload to pick up logo files added after the first scan.
func (r *LogoResolver) Index() {
	if r.indexed.Load() {
		return
	}
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	if !r.indexed.Load() {
		r.rebuild(false)
	}
}

// rebuild prepares new maps while renderers continue using the previous index.
// The caller serializes publications with scanMu.
func (r *LogoResolver) rebuild(reload bool) {
	normMap := make(map[string]logoEntry, 512)
	lightMap := make(map[string]logoEntry, 128)
	hashedMap := make(map[string]logoEntry, 8)
	for dirIdx, dir := range r.dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasSuffix(strings.ToLower(name), ".png") {
				continue
			}
			base := name[:len(name)-4]
			full := filepath.Join(dir, name)
			// Imported custom logos with names that cannot be embedded verbatim
			// are stored under a deterministic hash stem; index those by their
			// exact stem so two distinct channel names never collapse together.
			if isCustomLogoHashStem(base) {
				if _, exists := hashedMap[base]; !exists {
					hashedMap[base] = logoEntry{path: full, dirIdx: dirIdx}
				}
				continue
			}
			if strings.HasSuffix(strings.ToLower(base), "-light") {
				key := NormalizeLogoKey(base[:len(base)-len("-light")])
				if key != "" {
					if _, exists := lightMap[key]; !exists {
						lightMap[key] = logoEntry{path: full, dirIdx: dirIdx}
					}
				}
				continue
			}
			key := NormalizeLogoKey(base)
			if key != "" {
				if _, exists := normMap[key]; !exists {
					normMap[key] = logoEntry{path: full, dirIdx: dirIdx}
				}
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if reload {
		r.clearDecodedLocked()
	}
	r.normal = normMap
	r.light = lightMap
	r.hashed = hashedMap
	r.indexed.Store(true)
}

// ClearDecodedCache drops every decoded logo image and its byte/LRU
// accounting while keeping the filename index intact, so the next render pass
// can resolve and decode the same assets again. It is the memory-pressure and
// exit companion to Reload: it takes only r.mu and never scanMu, os.ReadDir or
// os.Stat, so a caller under memory pressure cannot block behind a directory
// scan or extend it.
//
// The resolver generation is advanced in the same acquisition, exactly like
// Reload, so a decode that read a logo file before this call and has not
// published its result yet cannot repopulate the cleared cache with an image
// that is now stale.
func (r *LogoResolver) ClearDecodedCache() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearDecodedLocked()
}

// clearDecodedLocked resets the decoded cache and advances the generation.
// Caller holds r.mu (or is the single publisher during construction).
func (r *LogoResolver) clearDecodedLocked() {
	r.gen++
	clear(r.decoded)
	r.decodedBytes = 0
	if r.lru != nil {
		r.lru.Init()
	}
	clear(r.lruIndex)
}

// Reload re-scans the configured directories and clears the decoded-image cache, so logos
// imported or deleted at runtime become visible without restarting the app. It
// also bumps the resolver generation, which invalidates any decode that already
// read a now-replaced logo file and has not published its result yet.
func (r *LogoResolver) Reload() {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	r.rebuild(true)
}

// Count returns total indexed built-in logo assets.
func (r *LogoResolver) Count() int {
	r.Index()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.normal) + len(r.light) + len(r.hashed)
}

// CachedCount returns total indexed built-in logo assets without triggering or
// blocking on an Index scan. Reports (0, false) before the index is published.
func (r *LogoResolver) CachedCount() (int, bool) {
	if r == nil || !r.indexed.Load() {
		return 0, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.normal) + len(r.light) + len(r.hashed), true
}

// ResolvePath finds the best matching local logo PNG path for channelName.
func (r *LogoResolver) ResolvePath(channelName string, lightTheme bool) string {
	if !r.indexed.Load() {
		r.Index()
	}
	key := NormalizeLogoKey(channelName)
	if key == "" {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.resolvePathLocked(key, lightTheme)
}

// resolvePathLocked resolves an already-normalized channel key to its best
// matching asset path without touching the filesystem. Caller must hold r.mu.
func (r *LogoResolver) resolvePathLocked(key string, lightTheme bool) string {
	// Directory priority applies across variants. Within a directory, the hash
	// takes precedence over the plain name and light mode prefers the light asset.
	best, found := r.normal[key]
	if len(r.hashed) != 0 && !legacyLogoStemOK(key) {
		stem := hashedLogoStem(key)
		if e, ok := r.hashed[string(stem[:])]; ok && (!found || e.dirIdx <= best.dirIdx) {
			best, found = e, true
		}
	}
	if e, ok := r.light[key]; ok && (!found || e.dirIdx < best.dirIdx || (lightTheme && e.dirIdx == best.dirIdx)) {
		return e.path
	}
	return best.path
}

// GetCachedImage is the non-blocking render-path lookup: it resolves an
// already-indexed channel to its asset path and serves a decoded image only
// when it is already in memory. It never calls Index() itself, never performs
// os.Stat/os.Open/image.Decode, and answers immediately before the index is
// published, so a UI pass may call it for every visible card every frame.
//
// Returns hit=true with the cached image; otherwise it returns the indexed
// asset path (or "" when nothing matches) so the caller can dispatch
// DecodeLogoAtPath or ResolveOrGenerateBadge on a background worker. Before the
// index is published it returns (nil, "", false) rather than reporting a false
// miss.
func (r *LogoResolver) GetCachedImage(channelName string, lightTheme bool) (image.Image, string, bool) {
	key := NormalizeLogoKey(channelName)
	if key == "" || !r.indexed.Load() {
		return nil, "", false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.resolvePathLocked(key, lightTheme)
	if p == "" {
		return nil, "", false
	}
	img, ok := r.decoded[p]
	if !ok {
		return nil, p, false
	}
	r.touchLocked(p)
	return img, p, true
}

// ResolveImage resolves and decodes the built-in logo image (cached in memory).
func (r *LogoResolver) ResolveImage(channelName string, lightTheme bool) (image.Image, bool) {
	p := r.ResolvePath(channelName, lightTheme)
	if p == "" {
		return nil, false
	}
	r.mu.Lock()
	img, ok := r.decoded[p]
	if ok {
		r.touchLocked(p)
	}
	r.mu.Unlock()
	if ok {
		return img, true
	}

	// Serialize cold decodes: concurrent callers requesting the same asset wait for the
	// first decode instead of reading and allocating it independently, then hit the cache.
	r.decodeMu.Lock()
	defer r.decodeMu.Unlock()
	r.mu.Lock()
	img, ok = r.decoded[p]
	if ok {
		r.touchLocked(p)
	}
	// Capture the generation alongside the path: the caller about to read the
	// file must know which Reload epoch that read belongs to.
	gen := r.gen
	r.mu.Unlock()
	if ok {
		return img, true
	}
	img, ok = decodeLogoAsset(p)
	if !ok {
		return nil, false
	}
	if r.testBeforeStoreDecoded != nil {
		r.testBeforeStoreDecoded()
	}
	// A Reload that ran while the file was being decoded owns the cache now: the
	// bytes just decoded may belong to the logo it replaced, so hand them to this
	// caller but never publish them under the new generation.
	r.storeDecodedIfGen(p, img, gen)
	return img, true
}

// DecodeLogoAtPath decodes a logo PNG with the same size/dimension guards as
// ResolveImage, without consulting or populating the resolver's index or
// decoded cache. UI code hands a path obtained from GetCachedImage to a
// background goroutine and decodes it there.
func DecodeLogoAtPath(path string) (image.Image, bool) {
	if strings.TrimSpace(path) == "" {
		return nil, false
	}
	return decodeLogoAsset(path)
}

// decodeLogoAsset loads a logo with hard bounds on file size and decoded dimensions so a
// corrupt or malicious image cannot exhaust memory (for example a small PNG header that
// declares enormous dimensions and triggers a multi-GB allocation inside image.Decode).
// The file is read once and both decode passes run on that snapshot: re-reading the live
// descriptor would let a file swapped between the header check and the decode present a
// benign header and hostile pixels (a TOCTOU dimension-bomb bypass).
func decodeLogoAsset(path string) (image.Image, bool) {
	raw, _, err := readBoundedRegularFileWithInfo(path, maxLogoFileBytes)
	if err != nil {
		return nil, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, false
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxLogoDimension || cfg.Height > maxLogoDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxLogoPixels {
		return nil, false
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil || img == nil {
		return nil, false
	}
	// The container header bounds only the declared canvas: a GIF with a positive
	// logical screen and a zero-area first frame decodes to an empty image, so the
	// decoded bounds are validated too.
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 ||
		b.Dx() > maxLogoDimension || b.Dy() > maxLogoDimension ||
		int64(b.Dx())*int64(b.Dy()) > maxLogoPixels {
		return nil, false
	}
	return img, true
}

// logoImageBytes estimates pixel storage, allowing for 16-bit RGBA PNGs.
func logoImageBytes(img image.Image) int64 {
	if img == nil {
		return 0
	}
	b := img.Bounds()
	pixels := int64(b.Dx()) * int64(b.Dy())
	switch img.(type) {
	case *image.NRGBA64, *image.RGBA64:
		return pixels * 8
	default:
		return pixels * 4
	}
}

// ensureLRULocked lazily builds the recency list/index (zero-value resolvers
// and resolvers created before the LRU existed still work). Caller holds r.mu.
func (r *LogoResolver) ensureLRULocked() {
	if r.lru == nil {
		r.lru = list.New()
	}
	if r.lruIndex == nil {
		r.lruIndex = make(map[string]*list.Element, len(r.decoded))
		for path := range r.decoded {
			r.lruIndex[path] = r.lru.PushBack(path)
		}
	}
}

// touchLocked moves path to the most-recently-used end of the LRU. Caller holds r.mu.
func (r *LogoResolver) touchLocked(path string) {
	r.ensureLRULocked()
	if el, ok := r.lruIndex[path]; ok {
		r.lru.MoveToFront(el)
		return
	}
	r.lruIndex[path] = r.lru.PushFront(path)
}

// removeDecodedLocked evicts one decoded entry and its accounting. Caller holds r.mu.
func (r *LogoResolver) removeDecodedLocked(path string) {
	if img, ok := r.decoded[path]; ok {
		r.decodedBytes -= logoImageBytes(img)
		delete(r.decoded, path)
	}
	if r.lruIndex != nil {
		if el, ok := r.lruIndex[path]; ok {
			r.lru.Remove(el)
			delete(r.lruIndex, path)
		}
	}
}

// storeDecoded inserts a decoded logo while keeping both the entry count and the
// approximate memory footprint bounded. On overflow it evicts the least recently
// used entries one by one (O(1) each) instead of clearing the whole cache, so
// logos currently visible on screen stay resident and never thrash.
func (r *LogoResolver) storeDecoded(path string, img image.Image) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.storeDecodedLocked(path, img)
}

// storeDecodedIfGen publishes a decoded logo only when no Reload ran since gen
// was captured. Otherwise the decoded bytes may belong to a logo file that has
// already been replaced, and inserting them would serve the stale image for the
// rest of the process even though Reload cleared the cache.
func (r *LogoResolver) storeDecodedIfGen(path string, img image.Image, gen uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gen != gen {
		return
	}
	r.storeDecodedLocked(path, img)
}

// storeDecodedLocked is storeDecoded's body. Caller must hold r.mu.
func (r *LogoResolver) storeDecodedLocked(path string, img image.Image) {
	size := logoImageBytes(img)
	if size > maxDecodedLogoBytes {
		r.removeDecodedLocked(path)
		return
	}
	if r.decoded == nil {
		r.decoded = make(map[string]image.Image)
	}
	if old, ok := r.decoded[path]; ok {
		r.decodedBytes -= logoImageBytes(old)
	}
	r.decoded[path] = img
	r.decodedBytes += size
	r.touchLocked(path)
	for len(r.decoded) > maxDecodedLogos || r.decodedBytes > maxDecodedLogoBytes {
		oldest := r.lru.Back()
		if oldest == nil {
			break
		}
		oldPath, _ := oldest.Value.(string)
		r.removeDecodedLocked(oldPath)
	}
}

// NormalizeLogoKey normalizes a channel display name into its canonical logo lookup key:
// full-width -> half-width, lowercase, strips spaces/hyphens and common resolution tags while preserving '+'.
func NormalizeLogoKey(name string) string {
	var b strings.Builder
	s := name
	for i, r := range name {
		canonical := r
		if r >= 0xFF01 && r <= 0xFF5E {
			canonical = r - 0xFF01 + 0x21
		}
		skip := unicode.IsSpace(canonical) || canonical == '-' || canonical == '_'
		canonical = unicode.ToLower(canonical)
		if b.Cap() == 0 {
			// Reuse the original bytes until a rune changes. Invalid UTF-8
			// still goes through WriteRune, which emits a replacement rune.
			if !skip && canonical == r && r != utf8.RuneError {
				continue
			}
			b.Grow(len(name))
			b.WriteString(name[:i])
		}
		if !skip {
			b.WriteRune(canonical)
		}
	}
	if b.Cap() != 0 {
		s = b.String()
	}
	// Strip trailing quality/codec tags commonly appended in IPTV lists (e.g. "CCTV-1 HD" -> "cctv1").
	suffixes := []string{"uhd", "fhd", "hd", "sd", "超清", "高清", "标清", "蓝光", "hevc", "h265", "h264", "50fps", "60fps"}
	changed := true
	for changed {
		changed = false
		for _, suf := range suffixes {
			if !strings.HasSuffix(s, suf) {
				continue
			}
			// A name that is only a quality tag must stay intact: stripping a shorter
			// tag contained inside it ("UHD" via "HD") would collapse it to a bogus
			// single-letter key that could collide with an unrelated one-letter asset.
			if len(s) == len(suf) {
				return s
			}
			s = s[:len(s)-len(suf)]
			changed = true
			// Restart the scan from the longest tags: continuing the inner loop would
			// let a shorter suffix eat the tail of a longer one just exposed
			// ("UHD FHD" would strip "FHD" then "HD" out of "UHD", collapsing to "u").
			break
		}
	}
	return s
}
