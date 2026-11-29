package preview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	moegowebp "github.com/MoeForge/moego/webp"
)

// Round 58: bundled FFmpeg discovery, custom logo import, copyright-free
// generated badges, and memory-pressure protection.

// round58SetExecutablePath substitutes the running executable path for bundled
// tool discovery and restores it when the test ends.
func round58SetExecutablePath(t *testing.T, exePath string) {
	t.Helper()
	old := executablePathFn
	executablePathFn = func() (string, error) { return exePath, nil }
	t.Cleanup(func() { executablePathFn = old })
}

// round58WriteExec creates a minimal fake executable file.
func round58WriteExec(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func round58WriteBytes(t *testing.T, path string, data []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// waitRound58ActiveRuns waits until mgr has at least want running capture jobs.
func waitRound58ActiveRuns(t *testing.T, mgr *Manager, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mgr.mu.Lock()
		n := len(mgr.activeRun)
		mgr.mu.Unlock()
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d active capture runs (have %d)", want, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRound58FindFFmpegBundledPriority pins discovery order inside an install
// tree: explicit override, bundled bin/, bundled executable directory, macOS
// .app Resources/bin, then Resources/.
func TestRound58FindFFmpegBundledPriority(t *testing.T) {
	type tc struct {
		name     string
		create   []string // paths relative to the app dir
		wantRel  string   // path relative to the temp root
		override bool
	}
	cases := []tc{
		{
			name:     "override_wins_over_bundled",
			create:   []string{"bin/ffmpeg"},
			wantRel:  "override-ffmpeg",
			override: true,
		},
		{
			name:    "bundled_bin_before_executable_dir",
			create:  []string{"bin/ffmpeg", "ffmpeg"},
			wantRel: "app/bin/ffmpeg",
		},
		{
			name:    "executable_dir_before_resources",
			create:  []string{"ffmpeg", "../Resources/bin/ffmpeg"},
			wantRel: "app/ffmpeg",
		},
	}
	if runtime.GOOS == "darwin" {
		cases = append(cases,
			tc{
				name:    "resources_bin_before_resources_flat",
				create:  []string{"../Resources/bin/ffmpeg", "../Resources/ffmpeg"},
				wantRel: "Resources/bin/ffmpeg",
			},
			tc{
				name:    "resources_flat_last_bundled_candidate",
				create:  []string{"../Resources/ffmpeg"},
				wantRel: "Resources/ffmpeg",
			},
		)
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			appDir := filepath.Join(base, "app")
			round58SetExecutablePath(t, filepath.Join(appDir, "kankan"))
			override := filepath.Join(base, "override-ffmpeg")
			if c.override {
				round58WriteExec(t, override)
			}
			for _, rel := range c.create {
				round58WriteExec(t, filepath.Join(appDir, rel))
			}
			want := filepath.Join(base, c.wantRel)
			arg := ""
			if c.override {
				arg = override
			}
			if got := FindFFmpeg(arg); got != want {
				t.Fatalf("FindFFmpeg(%q) = %q, want %q", arg, got, want)
			}
		})
	}
}

// TestRound58FindFFmpegSkipsDirectories ensures a directory named like a
// bundled binary is not treated as an executable.
func TestRound58FindFFmpegSkipsDirectories(t *testing.T) {
	base := t.TempDir()
	appDir := filepath.Join(base, "app")
	if err := os.MkdirAll(filepath.Join(appDir, "bin", "ffmpeg"), 0o755); err != nil {
		t.Fatal(err)
	}
	round58WriteExec(t, filepath.Join(appDir, "ffmpeg"))
	round58SetExecutablePath(t, filepath.Join(appDir, "kankan"))
	if got := FindFFmpeg(""); got != filepath.Join(appDir, "ffmpeg") {
		t.Fatalf("FindFFmpeg(\"\") = %q, want executable-dir ffmpeg", got)
	}
}

// TestRound58FindFFmpegFallbackOrder verifies the fallback after bundled
// candidates is exec.LookPath (and then, on macOS, known install dirs).
func TestRound58FindFFmpegFallbackOrder(t *testing.T) {
	round58SetExecutablePath(t, filepath.Join(t.TempDir(), "app", "kankan"))
	got := FindFFmpeg("")
	want := ""
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		want = p
	}
	if want != "" {
		if got != want {
			t.Fatalf("FindFFmpeg(\"\") = %q, want PATH result %q", got, want)
		}
		return
	}
	if got == "" {
		return
	}
	allowed := map[string]bool{}
	if runtime.GOOS == "darwin" {
		allowed["/opt/homebrew/bin/ffmpeg"] = true
		allowed["/usr/local/bin/ffmpeg"] = true
	}
	if !allowed[got] {
		t.Fatalf("FindFFmpeg(\"\") = %q with no PATH ffmpeg; expected empty or a standard install path", got)
	}
}

// TestRound58ImportChannelLogoScalesAndReloads covers PNG import, aspect
// preserving downscale, atomic write, permissions, resolver Reload after a
// runtime import, and delete visibility after Reload.
func TestRound58ImportChannelLogoScalesAndReloads(t *testing.T) {
	dir := t.TempDir()
	src := writeLogoPNG(t, dir, "source.png", 600, 300)
	destDir := filepath.Join(dir, "logos")

	saved, err := ImportChannelLogo("CCTV-1 HD", src, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo: %v", err)
	}
	wantPath := filepath.Join(destDir, "cctv1.png")
	if saved != wantPath {
		t.Fatalf("saved path = %q, want %q", saved, wantPath)
	}
	fi, err := os.Stat(saved)
	if err != nil {
		t.Fatalf("stat saved logo: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("saved mode = %o, want 600", perm)
	}
	raw, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "png" {
		t.Fatalf("saved logo config: format=%q err=%v", format, err)
	}
	if cfg.Width != 256 || cfg.Height != 128 {
		t.Fatalf("saved logo size = %dx%d, want 256x128", cfg.Width, cfg.Height)
	}
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "cctv1.png" {
		t.Fatalf("unexpected files after atomic write: %v", entries)
	}

	res := NewLogoResolver(destDir)
	if img, ok := res.ResolveImage("CCTV 1 超清", false); !ok || img.Bounds().Dx() != 256 {
		t.Fatalf("resolver did not see imported logo: ok=%v", ok)
	}

	src2 := writeLogoPNG(t, dir, "hunan.png", 40, 40)
	if _, err := ImportChannelLogo("湖南卫视", src2, destDir); err != nil {
		t.Fatalf("second import: %v", err)
	}
	if _, ok := res.ResolveImage("湖南卫视", false); ok {
		t.Fatal("cached index unexpectedly saw a logo imported after resolver creation")
	}
	res.Reload()
	if img, ok := res.ResolveImage("湖南卫视", false); !ok || img.Bounds().Dx() != 40 {
		t.Fatalf("Reload did not pick up imported logo: ok=%v", ok)
	}

	if err := DeleteCustomChannelLogo("湖南卫视", destDir); err != nil {
		t.Fatalf("DeleteCustomChannelLogo: %v", err)
	}
	res.Reload()
	if _, ok := res.ResolveImage("湖南卫视", false); ok {
		t.Fatal("deleted logo still resolves after Reload")
	}
	if _, err := os.Stat(filepath.Join(destDir, "cctv1.png")); err != nil {
		t.Fatalf("delete removed an unrelated logo: %v", err)
	}
}

// TestRound58ImportChannelLogoFormats verifies PNG, JPEG, GIF, and WebP
// sources are all accepted and re-encoded as PNG.
func TestRound58ImportChannelLogoFormats(t *testing.T) {
	dir := t.TempDir()
	srcImg := image.NewNRGBA(image.Rect(0, 0, 64, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 64; x++ {
			srcImg.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 3), G: uint8(y * 5), B: 180, A: 255})
		}
	}
	encode := map[string]func(*bytes.Buffer) error{
		"PNG":  func(b *bytes.Buffer) error { return png.Encode(b, srcImg) },
		"JPEG": func(b *bytes.Buffer) error { return jpeg.Encode(b, srcImg, &jpeg.Options{Quality: 90}) },
		"GIF":  func(b *bytes.Buffer) error { return gif.Encode(b, srcImg, nil) },
		"WEBP": func(b *bytes.Buffer) error { return moegowebp.Encode(b, srcImg) },
	}
	for name, enc := range encode {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := enc(&buf); err != nil {
				t.Fatalf("encode %s fixture: %v", name, err)
			}
			src := round58WriteBytes(t, filepath.Join(dir, strings.ToLower(name)+"-src"), buf.Bytes())
			destDir := filepath.Join(dir, "logos-"+name)
			saved, err := ImportChannelLogo("FMT"+name+" 高清", src, destDir)
			if err != nil {
				t.Fatalf("ImportChannelLogo(%s): %v", name, err)
			}
			raw, err := os.ReadFile(saved)
			if err != nil {
				t.Fatal(err)
			}
			img, format, err := image.Decode(bytes.NewReader(raw))
			if err != nil || format != "png" {
				t.Fatalf("saved %s logo: format=%q err=%v", name, format, err)
			}
			if img.Bounds().Dx() != 64 || img.Bounds().Dy() != 32 {
				t.Fatalf("saved %s logo bounds = %v, want 64x32", name, img.Bounds())
			}
		})
	}
}

// TestRound58ImportChannelLogoRejectsUnreadable covers every failure mode that
// must surface as ErrUnreadableLogoImage, plus invalid channel names.
func TestRound58ImportChannelLogoRejectsUnreadable(t *testing.T) {
	dir := t.TempDir()
	destDir := filepath.Join(dir, "logos")

	missing := filepath.Join(dir, "missing.png")
	corrupt := round58WriteBytes(t, filepath.Join(dir, "corrupt.png"), []byte("definitely not an image"))
	unsupported := round58WriteBytes(t, filepath.Join(dir, "picture.bmp"), []byte("BM1234567890"))
	hugeDims := filepath.Join(dir, "huge-dims.png")
	writeLogoHeaderPNG(t, hugeDims, 20000, 20000)
	hugePixels := filepath.Join(dir, "huge-pixels.png")
	writeLogoHeaderPNG(t, hugePixels, 8000, 4000)

	oversizeFile := filepath.Join(dir, "oversize.png")
	f, err := os.Create(oversizeFile)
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

	good := writeLogoPNG(t, dir, "good.png", 8, 8)

	cases := map[string]string{
		"missing":         missing,
		"corrupt":         corrupt,
		"unsupported":     unsupported,
		"oversize_dims":   hugeDims,
		"oversize_pixels": hugePixels,
		"oversize_bytes":  oversizeFile,
		"directory_input": dir,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ImportChannelLogo("CCTV1", src, destDir); !errors.Is(err, ErrUnreadableLogoImage) {
				t.Fatalf("ImportChannelLogo(%s) error = %v, want ErrUnreadableLogoImage", name, err)
			}
		})
	}

	if _, err := ImportChannelLogo(" -  ", good, destDir); err == nil {
		t.Fatal("expected an error for a channel name that normalizes to empty")
	}
	entries, readErr := os.ReadDir(destDir)
	if readErr == nil && len(entries) != 0 {
		t.Fatalf("failed imports left files behind: %v", entries)
	}
}

// TestRound58ImportChannelLogoFilenameSanitization ensures hostile channel
// names cannot escape destDir or collapse to "."/"..".
func TestRound58ImportChannelLogoFilenameSanitization(t *testing.T) {
	dir := t.TempDir()
	destDir := filepath.Join(dir, "logos")
	src := writeLogoPNG(t, dir, "safe.png", 10, 10)

	saved, err := ImportChannelLogo("../../evil", src, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo: %v", err)
	}
	if filepath.Dir(saved) != destDir {
		t.Fatalf("saved path %q escaped destDir %q", saved, destDir)
	}
	base := filepath.Base(saved)
	if strings.ContainsAny(base, `/\`) {
		t.Fatalf("saved basename still contains a path separator: %q", base)
	}

	saved, err = ImportChannelLogo("..", src, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(..): %v", err)
	}
	if want := filepath.Join(destDir, "channel.png"); saved == want {
		t.Fatalf("dot-only name still collides with the legacy channel placeholder: %q", saved)
	}
	if stem := strings.TrimSuffix(filepath.Base(saved), ".png"); !isCustomLogoHashStem(stem) {
		t.Fatalf("dot-only name saved as %q, want a hash stem", stem)
	}
}

func TestRound58DeleteCustomChannelLogo(t *testing.T) {
	dir := t.TempDir()
	destDir := filepath.Join(dir, "logos")
	src := writeLogoPNG(t, dir, "src.png", 12, 12)
	saved, err := ImportChannelLogo("CCTV5+", src, destDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(saved); err != nil {
		t.Fatalf("imported logo missing: %v", err)
	}
	if err := DeleteCustomChannelLogo("CCTV5+", destDir); err != nil {
		t.Fatalf("DeleteCustomChannelLogo: %v", err)
	}
	if _, err := os.Stat(saved); !os.IsNotExist(err) {
		t.Fatalf("logo still present after delete: %v", err)
	}
	// Deleting again is idempotent.
	if err := DeleteCustomChannelLogo("CCTV5+", destDir); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if err := DeleteCustomChannelLogo("  ", destDir); err == nil {
		t.Fatal("expected an error deleting a logo for an empty normalized name")
	}
}

func TestRound58DefaultCustomLogoDir(t *testing.T) {
	got, err := DefaultCustomLogoDir()
	if err != nil {
		t.Skipf("no user config dir: %v", err)
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		t.Skipf("no user config dir: %v", err)
	}
	want := filepath.Join(cfgDir, "kankan", "logos")
	if got != want {
		t.Fatalf("DefaultCustomLogoDir() = %q, want %q", got, want)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("DefaultCustomLogoDir() = %q, want an absolute path", got)
	}
}

// TestRound58GenerateChannelBadge pins size, theme contrast, determinism,
// rounded-corner transparency, and family-specific palettes.
func TestRound58GenerateChannelBadge(t *testing.T) {
	dark := GenerateChannelBadge("CCTV1", false)
	light := GenerateChannelBadge("CCTV1", true)
	for name, img := range map[string]image.Image{"dark": dark, "light": light} {
		if b := img.Bounds(); b.Dx() != badgeSize || b.Dy() != badgeSize {
			t.Fatalf("%s badge bounds = %v, want %dx%d", name, b, badgeSize, badgeSize)
		}
		if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
			t.Fatalf("%s badge corner alpha = %d, want transparent", name, a)
		}
		if _, _, _, a := img.At(badgeSize/2, badgeSize/2).RGBA(); a != 0xffff {
			t.Fatalf("%s badge center alpha = %d, want opaque", name, a)
		}
	}

	darkBytes, err := EncodeBadgePNG(dark)
	if err != nil {
		t.Fatalf("EncodeBadgePNG(dark): %v", err)
	}
	lightBytes, err := EncodeBadgePNG(light)
	if err != nil {
		t.Fatalf("EncodeBadgePNG(light): %v", err)
	}
	if bytes.Equal(darkBytes, lightBytes) {
		t.Fatal("light and dark badges must differ")
	}

	// Deterministic for identical input.
	again, err := EncodeBadgePNG(GenerateChannelBadge("CCTV1", false))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(darkBytes, again) {
		t.Fatal("badge generation is not deterministic")
	}

	// Family palettes and monograms make distinct channels visibly distinct.
	cctv5Bytes, err := EncodeBadgePNG(GenerateChannelBadge("CCTV5", false))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(darkBytes, cctv5Bytes) {
		t.Fatal("CCTV1 and CCTV5 badges should differ")
	}
	hunanBytes, err := EncodeBadgePNG(GenerateChannelBadge("湖南卫视", false))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(darkBytes, hunanBytes) {
		t.Fatal("CCTV1 and 湖南卫视 badges should differ")
	}

	hashedA, _ := EncodeBadgePNG(GenerateChannelBadge("Random Channel 7", false))
	hashedB, _ := EncodeBadgePNG(GenerateChannelBadge("Random Channel 7", false))
	if !bytes.Equal(hashedA, hashedB) {
		t.Fatal("hash-derived badge palette is not deterministic")
	}
}

func TestRound58EncodeBadgePNGRoundtrip(t *testing.T) {
	raw, err := EncodeBadgePNG(GenerateChannelBadge("CCTV1", false))
	if err != nil {
		t.Fatalf("EncodeBadgePNG: %v", err)
	}
	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode generated PNG: %v", err)
	}
	if format != "png" {
		t.Fatalf("encoded format = %q, want png", format)
	}
	if b := img.Bounds(); b.Dx() != badgeSize || b.Dy() != badgeSize {
		t.Fatalf("decoded bounds = %v, want %dx%d", b, badgeSize, badgeSize)
	}
	if _, err := EncodeBadgePNG(nil); err == nil {
		t.Fatal("EncodeBadgePNG(nil) must fail")
	}
}

// TestRound58ResolveOrGenerateBadge verifies disk logos still win, generated
// badges fill misses, ResolveImage stays strictly disk-only, and badges are
// cached per theme.
func TestRound58ResolveOrGenerateBadge(t *testing.T) {
	empty := t.TempDir()
	res := NewLogoResolver(empty)
	if _, ok := res.ResolveImage("CCTV1", false); ok {
		t.Fatal("ResolveImage must not synthesize logos")
	}
	img, ok := res.ResolveOrGenerateBadge("CCTV1", false)
	if !ok || img == nil {
		t.Fatal("expected a generated badge")
	}
	if b := img.Bounds(); b.Dx() != badgeSize || b.Dy() != badgeSize {
		t.Fatalf("generated badge bounds = %v", b)
	}
	first, err := EncodeBadgePNG(img)
	if err != nil {
		t.Fatal(err)
	}
	second, ok := res.ResolveOrGenerateBadge("CCTV1", false)
	if !ok {
		t.Fatal("second resolve failed")
	}
	secondBytes, err := EncodeBadgePNG(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, secondBytes) {
		t.Fatal("cached badge differs from first generation")
	}
	light, ok := res.ResolveOrGenerateBadge("CCTV1", true)
	if !ok {
		t.Fatal("light badge resolve failed")
	}
	lightBytes, err := EncodeBadgePNG(light)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first, lightBytes) {
		t.Fatal("light and dark cached badges must differ")
	}

	if _, ok := res.ResolveOrGenerateBadge("", false); ok {
		t.Fatal("empty channel name must not produce a badge")
	}
	if _, ok := res.ResolveOrGenerateBadge(" - ", false); ok {
		t.Fatal("quality-tag-only channel name must not produce a badge")
	}

	diskDir := t.TempDir()
	writeLogoPNG(t, diskDir, "CCTV1.png", 7, 5)
	diskRes := NewLogoResolver(diskDir)
	diskImg, ok := diskRes.ResolveOrGenerateBadge("CCTV 1", false)
	if !ok || diskImg.Bounds().Dx() != 7 || diskImg.Bounds().Dy() != 5 {
		t.Fatalf("disk logo should take precedence, bounds=%v ok=%v", diskImg.Bounds(), ok)
	}
}

// TestRound58LogoResolverReload exercises repeated Reload/resolve under
// concurrency (run with -race) and file removal visibility.
func TestRound58LogoResolverReload(t *testing.T) {
	dir := t.TempDir()
	logoPath := writeLogoPNG(t, dir, "CCTV1.png", 6, 6)
	res := NewLogoResolver(dir)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = res.ResolveImage("CCTV1", false)
					res.Reload()
				}
			}
		}()
	}
	time.Sleep(40 * time.Millisecond)
	close(stop)
	wg.Wait()

	if img, ok := res.ResolveImage("CCTV1", false); !ok || img.Bounds().Dx() != 6 {
		t.Fatalf("resolver lost the logo after concurrent reloads: ok=%v", ok)
	}
	if err := os.Remove(logoPath); err != nil {
		t.Fatal(err)
	}
	res.Reload()
	if _, ok := res.ResolveImage("CCTV1", false); ok {
		t.Fatal("deleted logo still resolves after Reload")
	}
}

func TestRound58MemoryPressureGuard(t *testing.T) {
	var callbackAlloc atomic.Uint64
	var callbackCalls atomic.Int32
	guard := NewMemoryPressureGuard(100, func(alloc uint64) {
		callbackAlloc.Store(alloc)
		callbackCalls.Add(1)
	})
	if guard.ThresholdBytes != 100 || guard.Cooldown != defaultMemoryPressureCooldown {
		t.Fatalf("constructor defaults = threshold %d cooldown %v", guard.ThresholdBytes, guard.Cooldown)
	}
	guard.readAllocFn = func() uint64 { return 100 }
	guard.Cooldown = time.Hour

	if !guard.Check() {
		t.Fatal("expected pressure at exactly the threshold")
	}
	if got := callbackAlloc.Load(); got != 100 {
		t.Fatalf("onPressure alloc = %d, want 100", got)
	}
	if guard.Check() {
		t.Fatal("cooldown must suppress a second report")
	}
	if callbackCalls.Load() != 1 {
		t.Fatalf("onPressure calls = %d, want 1", callbackCalls.Load())
	}

	// Simulate the cooldown elapsing.
	guard.mu.Lock()
	guard.lastFired = time.Now().Add(-2 * time.Hour)
	guard.mu.Unlock()
	if !guard.Check() {
		t.Fatal("expected pressure once the cooldown elapsed")
	}

	// Below threshold never reports.
	guard.mu.Lock()
	guard.lastFired = time.Time{}
	guard.mu.Unlock()
	guard.readAllocFn = func() uint64 { return 99 }
	if guard.Check() {
		t.Fatal("allocation below the threshold must not report pressure")
	}

	// A nil callback is safe and still reports.
	noop := NewMemoryPressureGuard(1, nil)
	noop.readAllocFn = func() uint64 { return 1 << 40 }
	if !noop.Check() {
		t.Fatal("expected pressure with a nil callback")
	}

	// Zero-value guard falls back to the 512 MiB default threshold.
	zero := &MemoryPressureGuard{readAllocFn: func() uint64 { return defaultMemoryPressureThreshold - 1 }}
	if zero.Check() {
		t.Fatal("zero-value guard reported pressure below the default threshold")
	}

	var nilGuard *MemoryPressureGuard
	if nilGuard.Check() {
		t.Fatal("nil guard must report no pressure")
	}

	if got := NewMemoryPressureGuard(0, nil); got.ThresholdBytes != defaultMemoryPressureThreshold {
		t.Fatalf("zero threshold constructor = %d, want %d", got.ThresholdBytes, defaultMemoryPressureThreshold)
	}
}

func TestRound58MemoryPressureGuardConcurrent(t *testing.T) {
	var calls atomic.Int32
	guard := NewMemoryPressureGuard(1, func(uint64) { calls.Add(1) })
	guard.readAllocFn = func() uint64 { return 42 }
	guard.Cooldown = time.Hour

	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if guard.Check() {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 {
		t.Fatalf("concurrent Check reports = %d, want exactly 1 within the cooldown", wins.Load())
	}
	if calls.Load() != 1 {
		t.Fatalf("onPressure calls = %d, want 1", calls.Load())
	}
}

// TestRound58ManagerHandleMemoryPressure verifies that a pressure event
// cancels running captures, evicts the memory thumbnail cache, and leaves the
// disk cache intact and loadable.
func TestRound58ManagerHandleMemoryPressure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell fixture")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	fakeFF := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(fakeFF, []byte("#!/bin/sh\nsleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(cacheDir, fakeFF, 2, 10*time.Second)
	defer mgr.CancelAll()

	// A disk-cached thumbnail that memory pressure must preserve.
	diskKey := "disk-survivor"
	jpegBytes := makeRound54JPEGBytes(t, 32, 18, color.RGBA{R: 30, G: 90, B: 160, A: 255})
	if err := os.WriteFile(mgr.diskPath(diskKey), jpegBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	registerDiskThumbForTest(t, mgr, diskKey)

	// Two memory entries that must be evicted.
	mgr.storeMemThumb("mem-a", image.NewRGBA(image.Rect(0, 0, 8, 8)), "")
	mgr.storeMemThumb("mem-b", image.NewRGBA(image.Rect(0, 0, 8, 8)), "")

	var fired atomic.Int32
	for i := 0; i < 2; i++ {
		key := fmt.Sprintf("job-%d", i)
		mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
			Key:       key,
			StreamURL: "http://example.test/live.ts",
			Force:     true,
		}, func(ThumbnailResult) { fired.Add(1) })
	}
	waitRound58ActiveRuns(t, mgr, 2)

	cancelledAndEvicted := mgr.HandleMemoryPressure()
	if cancelledAndEvicted < 4 {
		t.Fatalf("HandleMemoryPressure() = %d, want >= 4 (2 jobs + 2 memory entries)", cancelledAndEvicted)
	}
	waitRound56InFlightDrained(t, mgr, "job-0", "job-1")
	if fired.Load() != 0 {
		t.Fatal("cancelled capture jobs must not invoke onDone")
	}

	mgr.mu.Lock()
	memEntries := len(mgr.thumbs)
	memBytes := len(mgr.capturedAt)
	mgr.mu.Unlock()
	if memEntries != 0 || memBytes != 0 {
		t.Fatalf("memory cache not evicted: thumbs=%d capturedAt=%d", memEntries, memBytes)
	}

	if _, err := os.Stat(mgr.diskPath(diskKey)); err != nil {
		t.Fatalf("handle memory pressure removed the disk cache: %v", err)
	}
	img, ok := mgr.GetThumbnail(diskKey)
	if !ok || img == nil {
		t.Fatal("disk-cached thumbnail no longer loads after memory pressure")
	}
}

// TestRound58ImportChannelLogoOverwrites verifies re-importing a channel
// atomically replaces the existing asset without leaving temp files.
func TestRound58ImportChannelLogoOverwrites(t *testing.T) {
	dir := t.TempDir()
	destDir := filepath.Join(dir, "logos")
	first := writeLogoPNG(t, dir, "first.png", 300, 300)
	second := writeLogoPNG(t, dir, "second.png", 24, 12)

	firstPath, err := ImportChannelLogo("CCTV1", first, destDir)
	if err != nil {
		t.Fatal(err)
	}
	secondPath, err := ImportChannelLogo("CCTV1 HD", second, destDir)
	if err != nil {
		t.Fatal(err)
	}
	if firstPath != secondPath {
		t.Fatalf("re-import wrote %q, want overwrite of %q", secondPath, firstPath)
	}
	raw, err := os.ReadFile(secondPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "png" {
		t.Fatalf("overwritten logo: format=%q err=%v", format, err)
	}
	if cfg.Width != 24 || cfg.Height != 12 {
		t.Fatalf("overwritten logo size = %dx%d, want 24x12", cfg.Width, cfg.Height)
	}
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("overwrite left extra files: %v", entries)
	}
}
