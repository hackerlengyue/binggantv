package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"testing"

	"binggantv/internal/model"
	"binggantv/internal/netx"
)

func BenchmarkIsFavoriteChannelMiss(b *testing.B) {
	a := &app{}
	b.Cleanup(func() { pagesExtraByApp.Delete(a) })
	a.favorites = make([]model.Favorite, 200)
	for i := range 200 {
		ch := model.Channel{
			model.KeyName: fmt.Sprintf("Fav Channel %d", i),
			model.KeyURL:  fmt.Sprintf("http://fav.example.com/live/ch%03d.m3u8", i),
		}
		subs := make([]model.Channel, 4)
		for r := range 4 {
			sub := model.Channel{
				model.KeyName: fmt.Sprintf("Fav Channel %d Route %d", i, r),
				model.KeyURL:  fmt.Sprintf("http://fav%d.example.com/live/ch%03d.m3u8", r+1, i),
			}
			sub.EnsureKey()
			subs[r] = sub
		}
		ch.SetSubChannels(subs)
		ch.EnsureKey()
		a.favorites[i] = model.Favorite{
			Key:     ch.Key(),
			Channel: ch,
			Seq:     i,
		}
	}
	a.favoritesRev = 1
	a.rebuildFavoriteIndex()

	miss := model.Channel{
		model.KeyName: "Non Favorited Channel",
		model.KeyURL:  "http://other.example.com/live/miss.m3u8",
	}
	miss.EnsureKey()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if a.isFavoriteChannel(miss) {
			b.Fatal("expected miss")
		}
	}
}

func BenchmarkChannelIPv6Pages(b *testing.B) {
	a := &app{}
	b.Cleanup(func() { pagesExtraByApp.Delete(a) })
	a.pagesExtra().ipv6Checker = netx.NewIPv6Detector()
	ch := model.Channel{
		model.KeyName: "IPv4 Stream",
		model.KeyURL:  "http://192.168.10.20:8080/live/cctv1/index.m3u8",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		has, known, _ := a.channelIPv6(ch, false)
		if has || !known {
			b.Fatalf("channelIPv6 = (%v, %v), want (false, true)", has, known)
		}
	}
}

func makeBenchNRGBA512() *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, 512, 512))
	for y := range 512 {
		for x := range 512 {
			off := y*img.Stride + x*4
			img.Pix[off+0] = uint8((x*3 + y) & 0xff)
			img.Pix[off+1] = uint8((x + y*5) & 0xff)
			img.Pix[off+2] = uint8((x*7 ^ y*11) & 0xff)
			img.Pix[off+3] = uint8(((x + y) % 256))
		}
	}
	return img
}

func makeBenchYCbCr512() *image.YCbCr {
	img := image.NewYCbCr(image.Rect(0, 0, 512, 512), image.YCbCrSubsampleRatio420)
	for y := range 512 {
		for x := range 512 {
			img.Y[img.YOffset(x, y)] = uint8((x*3 + y*5) & 0xff)
		}
	}
	for cy := range 256 {
		for cx := range 256 {
			off := cy*img.CStride + cx
			img.Cb[off] = uint8((cx*7 + cy*3) & 0xff)
			img.Cr[off] = uint8((cx*11 ^ cy*13) & 0xff)
		}
	}
	return img
}

func BenchmarkDownscaleRemoteLogoNRGBA512(b *testing.B) {
	src := makeBenchNRGBA512()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		dst := downscaleRemoteLogo(src, 128)
		if dst == nil || dst.Bounds().Dx() != 128 {
			b.Fatal("unexpected downscale result")
		}
	}
}

func BenchmarkDownscaleRemoteLogoYCbCr512(b *testing.B) {
	src := makeBenchYCbCr512()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		dst := downscaleRemoteLogo(src, 128)
		if dst == nil || dst.Bounds().Dx() != 128 {
			b.Fatal("unexpected downscale result")
		}
	}
}

type genericImageWrapper struct{ image.Image }

func TestDownscaleRemoteLogoPixelExact(t *testing.T) {
	assertExact := func(t *testing.T, name string, src image.Image, maxDim int) {
		t.Helper()
		got := downscaleRemoteLogo(src, maxDim).(*image.RGBA)
		want := downscaleRemoteLogo(genericImageWrapper{src}, maxDim).(*image.RGBA)
		if got.Rect != want.Rect || !bytes.Equal(got.Pix, want.Pix) {
			t.Fatalf("%s: fast path differs from generic At().RGBA() output", name)
		}
	}

	assertExact(t, "NRGBA-512", makeBenchNRGBA512(), 128)
	// Non-zero Min rect NRGBA (e.g. cropped sub-image)
	subNRGBA := makeBenchNRGBA512().SubImage(image.Rect(13, 17, 300, 250)).(*image.NRGBA)
	assertExact(t, "NRGBA-subrect", subNRGBA, 96)

	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444,
		image.YCbCrSubsampleRatio422,
		image.YCbCrSubsampleRatio420,
		image.YCbCrSubsampleRatio440,
		image.YCbCrSubsampleRatio411,
		image.YCbCrSubsampleRatio410,
	} {
		img := image.NewYCbCr(image.Rect(3, 5, 211, 173), ratio)
		for y := img.Rect.Min.Y; y < img.Rect.Max.Y; y++ {
			for x := img.Rect.Min.X; x < img.Rect.Max.X; x++ {
				img.Y[img.YOffset(x, y)] = uint8((x*5 + y*7) & 0xff)
				ci := img.COffset(x, y)
				img.Cb[ci] = uint8((x*11 + y*3) & 0xff)
				img.Cr[ci] = uint8((x*13 ^ y*17) & 0xff)
			}
		}
		assertExact(t, fmt.Sprintf("YCbCr-%v", ratio), img, 64)
	}

	pal := color.Palette{
		color.NRGBA{0, 0, 0, 0},
		color.NRGBA{255, 10, 20, 128},
		color.NRGBA{40, 200, 80, 255},
		color.RGBA{10, 20, 30, 200},
	}
	palImg := image.NewPaletted(image.Rect(5, 7, 261, 207), pal)
	for y := palImg.Rect.Min.Y; y < palImg.Rect.Max.Y; y++ {
		for x := palImg.Rect.Min.X; x < palImg.Rect.Max.X; x++ {
			palImg.SetColorIndex(x, y, uint8((x+y*3)%len(pal)))
		}
	}
	assertExact(t, "Paletted", palImg, 64)
}
