package preview

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// writeLogoPNG writes a deterministic w x h PNG logo asset and returns its path.
func writeLogoPNG(t *testing.T, dir, name string, w, h int) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x*37 + 1), G: uint8(y*53 + 1), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode %s: %v", name, err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

// appendPNGChunk appends a length/type/data/CRC chunk to dst.
func appendPNGChunk(dst []byte, typ string, data []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	dst = append(dst, lenBuf[:]...)
	dst = append(dst, typ...)
	dst = append(dst, data...)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(typ))
	_, _ = crc.Write(data)
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc.Sum32())
	return append(dst, crcBuf[:]...)
}

// writeLogoHeaderPNG writes a PNG that declares w x h in IHDR but carries no pixel data.
// image.DecodeConfig accepts it, which lets tests prove the resolver's dimension guard
// rejects the file before image.Decode can allocate width*height pixels.
func writeLogoHeaderPNG(t *testing.T, path string, w, h uint32) {
	t.Helper()
	raw := []byte("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA truecolour
	raw = appendPNGChunk(raw, "IHDR", ihdr)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "png" || cfg.Width != int(w) || cfg.Height != int(h) {
		t.Fatalf("crafted %s header not parseable: cfg=%+v format=%q err=%v", filepath.Base(path), cfg, format, err)
	}
}

// TestRound55LogoResolverConcurrentColdStart verifies that every lazy resolver caller
// observes the fully built index. Index used to publish its "loaded" latch before the
// directory scan finished, so racing callers saw empty maps and reported false misses
// (which the app layer then cached as permanent "no logo" results).
func TestRound55LogoResolverConcurrentColdStart(t *testing.T) {
	const logoCount = 48
	dir := t.TempDir()
	for i := 0; i < logoCount; i++ {
		writeLogoPNG(t, dir, fmt.Sprintf("CH%02d.png", i), 4, 4)
	}

	for round := 0; round < 5; round++ {
		r := NewLogoResolver(dir)
		start := make(chan struct{})
		errs := make(chan string, logoCount*3)
		var wg sync.WaitGroup
		for i := 0; i < logoCount; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				name := fmt.Sprintf("CH%02d", i)
				if p := r.ResolvePath(name, false); p == "" {
					errs <- "path miss for " + name
					return
				}
				if img, ok := r.ResolveImage(name, false); !ok || img.Bounds().Dx() != 4 {
					errs <- "image miss for " + name
				}
				if n := r.Count(); n != logoCount {
					errs <- fmt.Sprintf("count=%d, want %d", n, logoCount)
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Errorf("round %d: %s", round, e)
		}
		if t.Failed() {
			t.Fatalf("round %d failed; stopping", round)
		}
	}
}

// TestRound55LogoResolverIndexPriorityAndVariants covers directory priority, case-insensitive
// extensions, light variants, fallbacks, ignored entries, and once-only indexing.
func TestRound55LogoResolverIndexPriorityAndVariants(t *testing.T) {
	dirA, dirB := t.TempDir(), t.TempDir()
	pCCTV1 := writeLogoPNG(t, dirA, "CCTV1.png", 6, 6)
	pCCTV2Light := writeLogoPNG(t, dirA, "CCTV2-LIGHT.PNG", 7, 7)
	writeLogoPNG(t, dirA, "CCTV3.png", 5, 5)
	pCCTV4Light := writeLogoPNG(t, dirA, "CCTV4-light.png", 9, 9)
	writeLogoPNG(t, dirB, "CCTV1.png", 10, 10) // shadowed by dirA
	writeLogoPNG(t, dirB, "CCTV3.png", 11, 11) // shadowed by dirA
	pCCTV3Light := writeLogoPNG(t, dirB, "CCTV3-light.png", 8, 8)
	if err := os.WriteFile(filepath.Join(dirA, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dirA, "Folder.png"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := NewLogoResolver(dirA, dirB)
	if got, want := r.Count(), 5; got != want {
		t.Fatalf("Count()=%d, want %d", got, want)
	}

	// Normal asset from the higher-priority directory wins.
	if p := r.ResolvePath("CCTV-1 HD", false); p != pCCTV1 {
		t.Fatalf("CCTV1 path=%q, want %q", p, pCCTV1)
	}
	if img, ok := r.ResolveImage("CCTV 1", false); !ok || img.Bounds().Dx() != 6 {
		t.Fatalf("CCTV1 image ok=%v, want decoded 6px logo", ok)
	}

	// Light variant is preferred in light mode and is also the fallback in dark mode.
	if p := r.ResolvePath("CCTV2", true); p != pCCTV2Light {
		t.Fatalf("CCTV2 light path=%q, want %q", p, pCCTV2Light)
	}
	if p := r.ResolvePath("CCTV2", false); p != pCCTV2Light {
		t.Fatalf("CCTV2 dark fallback=%q, want light-only asset %q", p, pCCTV2Light)
	}
	if img, ok := r.ResolveImage("CCTV2 超清", true); !ok || img.Bounds().Dx() != 7 {
		t.Fatalf("CCTV2 light image ok=%v, want decoded 7px logo", ok)
	}

	// Light mode prefers a light asset even when it comes from a lower-priority directory.
	if p := r.ResolvePath("CCTV3", true); p != pCCTV3Light {
		t.Fatalf("CCTV3 light path=%q, want %q", p, pCCTV3Light)
	}
	if p := r.ResolvePath("CCTV3", false); p != filepath.Join(dirA, "CCTV3.png") {
		t.Fatalf("CCTV3 dark path=%q, want dirA asset", p)
	}

	// A light-only asset is still returned in dark mode.
	if p := r.ResolvePath("CCTV4", false); p != pCCTV4Light {
		t.Fatalf("CCTV4 fallback path=%q, want %q", p, pCCTV4Light)
	}
	if p := r.ResolvePath("CCTV5", false); p != "" {
		t.Fatalf("unknown channel path=%q, want empty", p)
	}

	// Index is a one-shot scan; assets added later are not picked up.
	writeLogoPNG(t, dirA, "CCTV9.png", 3, 3)
	r.Index()
	if got := r.Count(); got != 5 {
		t.Fatalf("Count() after second Index=%d, want 5", got)
	}
	if p := r.ResolvePath("CCTV9", false); p != "" {
		t.Fatalf("asset added after indexing resolved to %q", p)
	}
}

// TestRound55LogoResolverEmptyAndMissingDirs pins the no-panic, no-result behavior for
// resolvers without usable directories.
func TestRound55LogoResolverEmptyAndMissingDirs(t *testing.T) {
	r := NewLogoResolver(filepath.Join(t.TempDir(), "does-not-exist"))
	if got := r.Count(); got != 0 {
		t.Fatalf("Count()=%d, want 0", got)
	}
	if p := r.ResolvePath("CCTV1", false); p != "" {
		t.Fatalf("ResolvePath=%q, want empty", p)
	}
	if img, ok := r.ResolveImage("CCTV1", false); ok || img != nil {
		t.Fatalf("ResolveImage ok=%v img=%v, want miss", ok, img)
	}
	if p := r.ResolvePath("", false); p != "" {
		t.Fatalf("empty name resolved to %q", p)
	}
}

// TestRound55LogoResolverRejectsOversizedImages verifies decode bounds: a small PNG header
// declaring huge dimensions must be rejected before image.Decode can allocate the pixels.
func TestRound55LogoResolverRejectsOversizedImages(t *testing.T) {
	dir := t.TempDir()
	writeLogoHeaderPNG(t, filepath.Join(dir, "Bomb.png"), 30000, 30000)
	writeLogoHeaderPNG(t, filepath.Join(dir, "Wide.png"), maxLogoDimension+1, 16)
	writeLogoHeaderPNG(t, filepath.Join(dir, "Tall.png"), 16, maxLogoDimension+1)
	writeLogoHeaderPNG(t, filepath.Join(dir, "Pixels.png"), 5000, 5000) // 25 MP > 16 MP budget
	writeLogoPNG(t, dir, "Good.png", 8, 8)

	r := NewLogoResolver(dir)
	for _, name := range []string{"Bomb", "Wide", "Tall", "Pixels"} {
		if img, ok := r.ResolveImage(name, false); ok || img != nil {
			t.Fatalf("%s: resolve ok=%v img=%v, want rejection", name, ok, img)
		}
	}
	if img, ok := r.ResolveImage("Good", false); !ok || img.Bounds().Dx() != 8 {
		t.Fatalf("good logo: ok=%v, want decoded 8px image", ok)
	}
}

// TestRound55LogoResolverRejectsOversizedFile verifies the on-disk size cap is enforced
// before any decoder reads the file.
func TestRound55LogoResolverRejectsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "Huge.png")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxLogoFileBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	r := NewLogoResolver(dir)
	if img, ok := r.ResolveImage("Huge", false); ok || img != nil {
		t.Fatalf("oversized file resolved ok=%v img=%v, want rejection", ok, img)
	}
}

// TestRound55LogoResolverCorruptAsset verifies corrupt files are a clean miss, repeatedly.
func TestRound55LogoResolverCorruptAsset(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Broken.png"), []byte("not a png"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLogoPNG(t, dir, "Fine.png", 5, 5)

	r := NewLogoResolver(dir)
	for i := 0; i < 3; i++ {
		if img, ok := r.ResolveImage("Broken", false); ok || img != nil {
			t.Fatalf("attempt %d: corrupt asset resolved ok=%v img=%v", i, ok, img)
		}
	}
	if img, ok := r.ResolveImage("Fine", false); !ok || img.Bounds().Dx() != 5 {
		t.Fatalf("valid asset after corrupt one: ok=%v", ok)
	}
}

// TestRound55LogoResolverDecodeCoalescing verifies concurrent cold lookups of the same
// asset all receive one shared decode instead of decoding the file independently.
func TestRound55LogoResolverDecodeCoalescing(t *testing.T) {
	dir := t.TempDir()
	writeLogoPNG(t, dir, "Shared.png", 16, 16)
	r := NewLogoResolver(dir)

	const workers = 16
	imgs := make([]image.Image, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			img, ok := r.ResolveImage("Shared", false)
			if !ok {
				t.Errorf("worker %d: resolve miss", i)
				return
			}
			imgs[i] = img
		}()
	}
	close(start)
	wg.Wait()
	if t.Failed() {
		return
	}
	first := imgs[0]
	if first == nil {
		t.Fatal("worker 0 returned nil image")
	}
	for i, img := range imgs {
		if img != first {
			t.Fatalf("worker %d received a distinct decode; concurrent decodes were not coalesced", i)
		}
	}
}

// TestRound55LogoResolverDecodedCacheBound verifies the decoded cache stays within both
// its entry limit and approximate byte budget while remaining usable afterwards.
func TestRound55LogoResolverDecodedCacheBound(t *testing.T) {
	dir := t.TempDir()
	const extra = 8
	total := maxDecodedLogos + extra
	for i := 0; i < total; i++ {
		writeLogoPNG(t, dir, fmt.Sprintf("L%03d.png", i), 2, 2)
	}
	r := NewLogoResolver(dir)

	var last image.Image
	for i := 0; i < total; i++ {
		img, ok := r.ResolveImage(fmt.Sprintf("L%03d", i), false)
		if !ok {
			t.Fatalf("resolve L%03d failed", i)
		}
		last = img
	}

	r.mu.RLock()
	entries, used := len(r.decoded), r.decodedBytes
	r.mu.RUnlock()
	if entries > maxDecodedLogos {
		t.Fatalf("decoded cache holds %d entries, limit %d", entries, maxDecodedLogos)
	}
	if used > maxDecodedLogoBytes {
		t.Fatalf("decoded cache uses ~%d bytes, limit %d", used, maxDecodedLogoBytes)
	}

	// The most recently resolved logo must still be a cache hit returning the same instance.
	again, ok := r.ResolveImage(fmt.Sprintf("L%03d", total-1), false)
	if !ok || again != last {
		t.Fatalf("last logo not served from cache: ok=%v same=%v", ok, again == last)
	}
}

// fixedLogoImage reports arbitrary bounds without allocating pixel storage, so cache
// accounting can be exercised with images far larger than the test could allocate.
type fixedLogoImage struct {
	bounds image.Rectangle
}

func (f fixedLogoImage) ColorModel() color.Model { return color.NRGBAModel }
func (f fixedLogoImage) Bounds() image.Rectangle { return f.bounds }
func (f fixedLogoImage) At(_, _ int) color.Color { return color.NRGBA{} }

// TestRound55LogoResolverDecodedCacheByteBudget verifies the memory budget, including
// replacement accounting, using synthetic images with zero storage cost.
func TestRound55LogoResolverDecodedCacheByteBudget(t *testing.T) {
	r := NewLogoResolver(t.TempDir())
	// 2048x2048 RGBA is ~16 MiB, a quarter of the byte budget.
	big := fixedLogoImage{bounds: image.Rect(0, 0, 2048, 2048)}
	const perImage = int64(2048 * 2048 * 4)

	for i := 0; i < 12; i++ {
		r.storeDecoded(fmt.Sprintf("path-%d", i), big)
		r.mu.RLock()
		entries, used := len(r.decoded), r.decodedBytes
		r.mu.RUnlock()
		if used > maxDecodedLogoBytes {
			t.Fatalf("insert %d: decoded bytes %d exceed budget %d", i, used, maxDecodedLogoBytes)
		}
		if entries > int(maxDecodedLogoBytes/perImage) {
			t.Fatalf("insert %d: decoded entries %d exceed byte budget capacity", i, entries)
		}
	}

	// Replacing an existing key must not double-count its footprint.
	r.mu.RLock()
	before := r.decodedBytes
	entriesBefore := len(r.decoded)
	r.mu.RUnlock()
	r.storeDecoded("path-11", big)
	r.mu.RLock()
	after := r.decodedBytes
	entriesAfter := len(r.decoded)
	r.mu.RUnlock()
	if entriesAfter != entriesBefore || after != before {
		t.Fatalf("replacement changed accounting: entries %d->%d bytes %d->%d", entriesBefore, entriesAfter, before, after)
	}
}

// TestRound55NormalizeLogoKey pins name normalization used to match channel names to assets.
func TestRound55NormalizeLogoKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"CCTV-5+ 高清", "cctv5+"},
		{"ＣＣＴＶ-5+ HD", "cctv5+"},
		{"CCTV 1 超清", "cctv1"},
		{"CCTV1-HD-FHD", "cctv1"},
		{"CCTV1 HEVC 50fps", "cctv1"},
		{"CCTV_1", "cctv1"},
		{"CCTV-5+", "cctv5+"},
		{"CCTV1标清", "cctv1"},
		{"CCTV1 蓝光 H265", "cctv1"},
		// Stacked quality tags must strip cleanly: after removing one tag the scan has
		// to restart from the longest tags, or a shorter suffix eats the tail of a
		// longer one just exposed ("UHD FHD" used to collapse to "u").
		{"CCTV-1 UHD FHD", "cctv1"},
		{"CCTV-1 UHD UHD", "cctv1"},
		{"CCTV-1 FHD FHD", "cctv1"},
		{"UHD FHD", "uhd"},
		{"UHD UHD", "uhd"},
		{"FHD FHD", "fhd"},
		{"ＮＨＫ　Ｗｏｒｌｄ", "nhkworld"},
		{"ＡＢＣ　１２３", "abc123"},
		{"HD", "hd"},   // a tag-only name must not normalize to empty
		{"UHD", "uhd"}, // same, for multi-letter tags
		{"高清", "高清"},   // guard also applies to CJK tags
		{"", ""},
		{"  -\t_ ", ""},
		{"a\xffb", "a�b"}, // invalid UTF-8 must not panic or truncate
	}
	for _, tc := range cases {
		if got := NormalizeLogoKey(tc.in); got != tc.want {
			t.Errorf("NormalizeLogoKey(%q)=%q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestRound55NormalizeLogoKeyMatchesAssetNames verifies filename-derived keys line up with
// realistic channel display names across separators and quality suffixes.
func TestRound55NormalizeLogoKeyMatchesAssetNames(t *testing.T) {
	pairs := [][2]string{
		{"CCTV-5+.png", "CCTV 5 + 高清"},
		{"CCTV1.png", "ＣＣＴＶ-1 FHD"},
		{"Phoenix-HD.png", "Phoenix HD 60fps"},
	}
	for _, p := range pairs {
		fileKey := NormalizeLogoKey(p[0][:len(p[0])-4])
		nameKey := NormalizeLogoKey(p[1])
		if fileKey != nameKey {
			t.Errorf("asset %q key %q != channel %q key %q", p[0], fileKey, p[1], nameKey)
		}
	}
}
