package preview

import (
	"image"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode"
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
	// maxDecodedLogoBytes bounds the decoded-image cache by approximate RGBA footprint.
	maxDecodedLogoBytes int64 = 64 << 20
)

// LogoResolver resolves built-in channel logo PNGs by normalized channel name (APTV Ch. 13.5).
// Supports both normal dark-friendly assets (`CCTV1.png`) and light-mode variants (`CCTV1-light.png`).
type LogoResolver struct {
	indexOnce sync.Once
	decodeMu  sync.Mutex // serializes cold decodes of the same asset
	mu        sync.RWMutex
	normal    map[string]string // normalized key -> path
	light     map[string]string // normalized key -> path (-light variant)
	decoded   map[string]image.Image
	// decodedBytes approximates the memory held by decoded, in RGBA bytes.
	decodedBytes int64
	dirs         []string
}

// DefaultLogoDirs returns standard search paths for built-in channel logos.
func DefaultLogoDirs() []string {
	var dirs []string
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		dirs = append(dirs, filepath.Join(cfgDir, "kankan", "logos"))
	}
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Join(filepath.Dir(exe), "resources", "logos"))
	}
	dirs = append(dirs, filepath.Join("resources", "logos"))
	if runtime.GOOS == "darwin" {
		// Reuse local APTV.app built-in 2,897 channel logo assets when installed on macOS.
		dirs = append(dirs, "/Applications/APTV.app/Contents/Resources")
	}
	return dirs
}

// NewLogoResolver creates a LogoResolver scanning dirs in priority order.
func NewLogoResolver(dirs ...string) *LogoResolver {
	if len(dirs) == 0 {
		dirs = DefaultLogoDirs()
	}
	return &LogoResolver{
		normal:  make(map[string]string),
		light:   make(map[string]string),
		decoded: make(map[string]image.Image),
		dirs:    append([]string(nil), dirs...),
	}
}

// Index scans configured directories once to build the filename index.
// Concurrent callers block until the scan completes, so a lazy resolver never observes
// a partially built (empty) index and reports a false miss.
func (r *LogoResolver) Index() {
	r.indexOnce.Do(func() {
		r.mu.RLock()
		dirs := append([]string(nil), r.dirs...)
		r.mu.RUnlock()

		normMap := make(map[string]string, 512)
		lightMap := make(map[string]string, 128)
		for _, dir := range dirs {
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
				if strings.HasSuffix(strings.ToLower(base), "-light") {
					key := NormalizeLogoKey(base[:len(base)-len("-light")])
					if key != "" {
						if _, exists := lightMap[key]; !exists {
							lightMap[key] = full
						}
					}
					continue
				}
				key := NormalizeLogoKey(base)
				if key != "" {
					if _, exists := normMap[key]; !exists {
						normMap[key] = full
					}
				}
			}
		}

		r.mu.Lock()
		r.normal = normMap
		r.light = lightMap
		r.mu.Unlock()
	})
}

// Count returns total indexed built-in logo assets.
func (r *LogoResolver) Count() int {
	r.Index()
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.normal) + len(r.light)
}

// ResolvePath finds the best matching local logo PNG path for channelName.
func (r *LogoResolver) ResolvePath(channelName string, lightTheme bool) string {
	r.Index()
	key := NormalizeLogoKey(channelName)
	if key == "" {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if lightTheme {
		if p, ok := r.light[key]; ok {
			return p
		}
	}
	if p, ok := r.normal[key]; ok {
		return p
	}
	if p, ok := r.light[key]; ok {
		return p
	}
	return ""
}

// ResolveImage resolves and decodes the built-in logo image (cached in memory).
func (r *LogoResolver) ResolveImage(channelName string, lightTheme bool) (image.Image, bool) {
	p := r.ResolvePath(channelName, lightTheme)
	if p == "" {
		return nil, false
	}
	r.mu.RLock()
	img, ok := r.decoded[p]
	r.mu.RUnlock()
	if ok {
		return img, true
	}

	// Serialize cold decodes: concurrent callers requesting the same asset wait for the
	// first decode instead of reading and allocating it independently, then hit the cache.
	r.decodeMu.Lock()
	defer r.decodeMu.Unlock()
	r.mu.RLock()
	img, ok = r.decoded[p]
	r.mu.RUnlock()
	if ok {
		return img, true
	}
	img, ok = decodeLogoAsset(p)
	if !ok {
		return nil, false
	}
	r.storeDecoded(p, img)
	return img, true
}

// decodeLogoAsset loads a logo with hard bounds on file size and decoded dimensions so a
// corrupt or malicious image cannot exhaust memory (for example a small PNG header that
// declares enormous dimensions and triggers a multi-GB allocation inside image.Decode).
func decodeLogoAsset(path string) (image.Image, bool) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxLogoFileBytes {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	cfg, _, err := image.DecodeConfig(io.LimitReader(f, maxLogoFileBytes))
	if err != nil {
		return nil, false
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxLogoDimension || cfg.Height > maxLogoDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxLogoPixels {
		return nil, false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false
	}
	img, _, err := image.Decode(io.LimitReader(f, maxLogoFileBytes))
	if err != nil || img == nil {
		return nil, false
	}
	return img, true
}

// logoImageBytes approximates the decoded pixel memory of img (RGBA, 4 bytes per pixel).
func logoImageBytes(img image.Image) int64 {
	if img == nil {
		return 0
	}
	b := img.Bounds()
	return int64(b.Dx()) * int64(b.Dy()) * 4
}

// storeDecoded inserts a decoded logo while keeping both the entry count and the
// approximate memory footprint bounded; the whole cache is dropped when either budget
// is exceeded so large logo packs cannot grow memory without limit.
func (r *LogoResolver) storeDecoded(path string, img image.Image) {
	size := logoImageBytes(img)
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.decoded[path]; ok {
		r.decodedBytes -= logoImageBytes(old)
	}
	if len(r.decoded) >= maxDecodedLogos || r.decodedBytes+size > maxDecodedLogoBytes {
		clear(r.decoded)
		r.decodedBytes = 0
	}
	r.decoded[path] = img
	r.decodedBytes += size
}

// NormalizeLogoKey normalizes a channel display name into its canonical logo lookup key:
// full-width -> half-width, lowercase, strips spaces/hyphens and common resolution tags while preserving '+'.
func NormalizeLogoKey(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		// Convert full-width ASCII variants (FF01..FF5E) and full-width space (3000).
		if r == 0x3000 {
			continue
		}
		if r >= 0xFF01 && r <= 0xFF5E {
			r = r - 0xFF01 + 0x21
		}
		if unicode.IsSpace(r) || r == '-' || r == '_' {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	s := b.String()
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
