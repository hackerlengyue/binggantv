package preview

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestLogoResolverNormalizationAndVariants(t *testing.T) {
	dir := t.TempDir()
	writeTinyPNG := func(name string) {
		img := image.NewRGBA(image.Rect(0, 0, 8, 8))
		img.Set(0, 0, color.RGBA{R: 220, G: 30, B: 60, A: 255})
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if err := png.Encode(f, img); err != nil {
			t.Fatalf("encode %s: %v", name, err)
		}
		_ = f.Close()
	}
	writeTinyPNG("CCTV5+.png")
	writeTinyPNG("CCTV5+-light.png")
	writeTinyPNG("CCTV1.png")

	r := NewLogoResolver(dir)
	if r.Count() != 3 {
		t.Fatalf("expected 3 indexed logos, got %d", r.Count())
	}
	if p := r.ResolvePath("CCTV-5+ 高清", true); filepath.Base(p) != "CCTV5+-light.png" {
		t.Fatalf("expected light variant CCTV5+-light.png, got %q", p)
	}
	if p := r.ResolvePath("ＣＣＴＶ-5+ HD", false); filepath.Base(p) != "CCTV5+.png" {
		t.Fatalf("expected normal variant CCTV5+.png, got %q", p)
	}
	if img, ok := r.ResolveImage("CCTV 1 超清", false); !ok || img.Bounds().Dx() != 8 {
		t.Fatalf("expected decoded 8x8 CCTV1 logo, ok=%v", ok)
	}
}

func TestLatencyProbeAndThumbnailCacheStats(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n"))
	}))
	defer srv.Close()

	mgr := NewManager(t.TempDir(), "", 2, 3*time.Second)
	entry := ProbeStreamLatency(context.Background(), srv.Client(), srv.URL+"/live.m3u8", "", nil)
	if !entry.Reachable || entry.DelayMs <= 0 {
		t.Fatalf("expected reachable positive latency, got %+v", entry)
	}

	// Verify real FFmpeg single-frame thumbnail grab + disk cache + ClearCache when ffmpeg is available.
	if ff := FindFFmpeg(""); ff != "" {
		tmpMP4 := filepath.Join(t.TempDir(), "sample.mp4")
		gen := exec.Command(ff, "-y", "-f", "lavfi", "-i", "color=c=blue:s=160x90:d=0.5", "-c:v", "libx264", "-pix_fmt", "yuv420p", tmpMP4)
		if err := gen.Run(); err == nil {
			img, outPath, err := mgr.grabFrameSync(context.Background(), ff, ThumbnailRequest{
				Key:       "sample-key",
				StreamURL: tmpMP4,
			})
			if err != nil || img == nil || outPath == "" {
				t.Fatalf("grabFrameSync failed on generated clip: img=%v path=%q err=%v", img, outPath, err)
			}
			mgr.storeMemThumb("sample-key", img, outPath)
			files, bytes := mgr.CacheStats()
			if files != 1 || bytes <= 0 {
				t.Fatalf("expected 1 cached thumbnail file on disk, got files=%d bytes=%d", files, bytes)
			}
		}
	}
	if err := mgr.ClearCache(); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if files, bytes := mgr.CacheStats(); files != 0 || bytes != 0 {
		t.Fatalf("expected empty cache after ClearCache, got files=%d bytes=%d", files, bytes)
	}
}

func TestLogoResolverCachedCountNonBlocking(t *testing.T) {
	var nilResolver *LogoResolver
	if n, ok := nilResolver.CachedCount(); ok || n != 0 {
		t.Fatalf("nil CachedCount() = (%d, %v), want (0, false)", n, ok)
	}

	dir := t.TempDir()
	writePNG := func(name string) {
		img := image.NewRGBA(image.Rect(0, 0, 4, 4))
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if err := png.Encode(f, img); err != nil {
			t.Fatalf("encode %s: %v", name, err)
		}
		_ = f.Close()
	}
	writePNG("CCTV1.png")
	writePNG("CCTV1-light.png")

	r := NewLogoResolver(dir)
	if n, ok := r.CachedCount(); ok || n != 0 {
		t.Fatalf("before Index: CachedCount() = (%d, %v), want (0, false)", n, ok)
	}
	if r.IsIndexed() {
		t.Fatalf("CachedCount() unexpectedly triggered Index()")
	}
	r.Index()
	if n, ok := r.CachedCount(); !ok || n != 2 || n != r.Count() {
		t.Fatalf("after Index: CachedCount() = (%d, %v), Count() = %d, want (2, true)", n, ok, r.Count())
	}
}
