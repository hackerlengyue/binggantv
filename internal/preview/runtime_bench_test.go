package preview

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkLogoLookup10K(b *testing.B) {
	for _, custom := range []bool{false, true} {
		b.Run(fmt.Sprintf("custom=%t", custom), func(b *testing.B) {
			r := NewLogoResolver(b.TempDir())
			r.Index()
			names := make([]string, 10_000)
			for i := range names {
				switch i % 4 {
				case 0:
					names[i] = fmt.Sprintf("CCTV-%d HD", i)
				case 1:
					names[i] = fmt.Sprintf("station%d", i)
				case 2:
					names[i] = fmt.Sprintf("地方频道%d 高清", i)
				case 3:
					names[i] = fmt.Sprintf("ＮＥＷＳ　%d", i)
				}
				if i%5 == 0 {
					key := NormalizeLogoKey(names[i])
					path := key + ".png"
					r.normal[key] = logoEntry{path: path}
					if i%100 == 0 {
						r.storeDecoded(path, image.NewRGBA(image.Rect(0, 0, 64, 32)))
					}
				}
			}
			if custom {
				r.hashed[customLogoStem("地方频道2")] = logoEntry{path: "custom.png"}
			}
			b.ReportAllocs()
			for b.Loop() {
				for _, name := range names {
					r.GetCachedImage(name, false)
				}
			}
		})
	}
}

func BenchmarkDecodeThumbnailJPEG(b *testing.B) {
	img := image.NewRGBA(image.Rect(0, 0, 360, 202))
	for y := range img.Bounds().Dy() {
		for x := range img.Bounds().Dx() {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x ^ y), G: uint8(3 * x), B: uint8(2 * y), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		b.Fatal(err)
	}
	raw := buf.Bytes()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeBoundedThumb(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeLogoPNG(b *testing.B) {
	path := filepath.Join(b.TempDir(), "logo.png")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 128, 64))); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := DecodeLogoAtPath(path); !ok {
			b.Fatal("logo decode failed")
		}
	}
}

func BenchmarkResolveLogoPath(b *testing.B) {
	r := NewLogoResolver(b.TempDir())
	r.Index()
	r.normal["station1"] = logoEntry{path: "station1.png"}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if r.ResolvePath("station1", false) != "station1.png" {
				b.Fatal("expected a logo")
			}
		}
	})
}

func BenchmarkRound2ThumbnailLRU(b *testing.B) {
	img := image.NewRGBA(image.Rect(0, 0, 360, 202))
	for _, hit := range []bool{true, false} {
		name := "Eviction"
		if hit {
			name = "Hit"
		}
		b.Run(name, func(b *testing.B) {
			mgr := NewManager("", "", 0, 0)
			keys := make([]string, maxMemoryThumbs+1)
			for i := range keys {
				keys[i] = fmt.Sprintf("channel-%d", i)
				if i < maxMemoryThumbs {
					mgr.storeMemThumbLocked(keys[i], img, time.Time{}, false)
				}
			}
			i := 0
			if !hit {
				i = maxMemoryThumbs
			}
			for b.Loop() {
				if hit {
					if _, ok := mgr.GetMemoryThumbnail(keys[i]); !ok {
						b.Fatal("thumbnail missing")
					}
					i = (i + 1) % maxMemoryThumbs
				} else {
					mgr.storeMemThumbLocked(keys[i], img, time.Time{}, false)
					i = (i + 1) % len(keys)
				}
			}
		})
	}
}
