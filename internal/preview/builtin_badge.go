package preview

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"math"
	"strings"

	moegopng "github.com/MoeForge/moego/png"
)

// Copyright-free built-in channel badges (APTV Ch. 14.1): when no logo PNG
// exists on disk, kankan draws its own emblem from the channel name, so no
// third-party artwork is ever bundled or redistributed.

const (
	// badgeSize is both edges of a generated badge, in pixels.
	badgeSize = 96
	// badgeCornerRadius rounds the badge plate into a squircle-ish tile.
	badgeCornerRadius = 20.0
)

// GenerateChannelBadge renders a deterministic 96x96 rounded-square station
// emblem from channelName: a monogram (up to five ASCII letters/digits) over a
// family-specific brand-inspired color, or a geometric broadcast mark for names
// without ASCII characters. lightTheme selects a darker plate that reads well
// on light backgrounds; the dark-theme plate is slightly brighter. The output
// is pure geometry with no bundled copyrighted imagery.
func GenerateChannelBadge(channelName string, lightTheme bool) image.Image {
	key := NormalizeLogoKey(channelName)
	img := image.NewNRGBA(image.Rect(0, 0, badgeSize, badgeSize))
	base := badgeThemeColor(channelBadgeBaseColor(key), lightTheme)

	// Plate.
	badgeFillRoundedRect(img, 0, 0, badgeSize, badgeSize, badgeCornerRadius,
		color.NRGBA{R: base.R, G: base.G, B: base.B, A: 255})
	// Subtle top-down sheen for depth, clipping to the plate silhouette.
	for y := 0; y < badgeSize; y++ {
		a := 26 * (1 - float64(y)/float64(badgeSize))
		if a < 0.5 {
			break
		}
		for x := 0; x < badgeSize; x++ {
			cov := badgeRoundedCoverage(float64(x)+0.5, float64(y)+0.5, 0, 0, badgeSize, badgeSize, badgeCornerRadius)
			badgeBlend(img, x, y, color.NRGBA{R: 255, G: 255, B: 255, A: uint8(math.Round(a))}, cov)
		}
	}
	// Crest behind the monogram.
	badgeFillCircle(img, 48, 38, 30, color.NRGBA{R: 255, G: 255, B: 255, A: 38})

	if mono := badgeMonogram(key); mono != "" {
		badgeDrawMonogram(img, mono)
	} else {
		badgeDrawPlayMark(img)
	}
	badgeDrawSignalBars(img)
	return img
}

// EncodeBadgePNG encodes img as PNG using the moego encoder.
func EncodeBadgePNG(img image.Image) ([]byte, error) {
	if img == nil {
		return nil, errors.New("台标图像为空")
	}
	var buf bytes.Buffer
	if err := moegopng.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("编码台标 PNG 失败：%w", err)
	}
	return buf.Bytes(), nil
}

// ResolveOrGenerateBadge resolves an on-disk logo first (same lookup as
// ResolveImage, which stays strictly disk-only) and otherwise returns a
// generated badge cached in the resolver's bounded decoded-image cache.
// It returns false only when channelName has no usable lookup key.
func (r *LogoResolver) ResolveOrGenerateBadge(channelName string, lightTheme bool) (image.Image, bool) {
	if img, ok := r.ResolveImage(channelName, lightTheme); ok {
		return img, true
	}
	key := NormalizeLogoKey(channelName)
	if key == "" {
		return nil, false
	}
	cacheKey := badgeCacheKey(key, lightTheme)
	r.mu.Lock()
	img, ok := r.decoded[cacheKey]
	if ok {
		r.touchLocked(cacheKey)
	}
	r.mu.Unlock()
	if ok {
		return img, true
	}

	// Serialize generation like cold decodes so concurrent callers share one result.
	r.decodeMu.Lock()
	defer r.decodeMu.Unlock()
	r.mu.Lock()
	img, ok = r.decoded[cacheKey]
	if ok {
		r.touchLocked(cacheKey)
	}
	gen := r.gen
	r.mu.Unlock()
	if ok {
		return img, true
	}
	img = GenerateChannelBadge(channelName, lightTheme)
	if r.testBeforeStoreDecoded != nil {
		r.testBeforeStoreDecoded()
	}
	r.storeDecodedIfGen(cacheKey, img, gen)
	return img, true
}

func badgeCacheKey(key string, lightTheme bool) string {
	if lightTheme {
		return "badge|" + key + "|light"
	}
	return "badge|" + key + "|dark"
}

// channelBadgeBaseColor picks a deterministic brand-inspired base color from
// the normalized channel key. Sports/news families are matched before the
// generic CCTV/卫视 branches so CCTV5 reads emerald rather than crimson.
func channelBadgeBaseColor(key string) color.NRGBA {
	switch {
	case strings.Contains(key, "cctv5"), strings.Contains(key, "sports"), strings.Contains(key, "espn"),
		strings.Contains(key, "体育"), strings.Contains(key, "赛事"), strings.Contains(key, "足球"), strings.Contains(key, "篮球"):
		return color.NRGBA{R: 0x0E, G: 0x9A, B: 0x5B, A: 255} // emerald
	case strings.Contains(key, "news"), strings.Contains(key, "cnn"), strings.Contains(key, "bbc"),
		strings.Contains(key, "nhk"), strings.Contains(key, "新闻"), strings.Contains(key, "资讯"), strings.Contains(key, "财经"):
		return color.NRGBA{R: 0x33, G: 0x46, B: 0x6B, A: 255} // slate indigo
	case strings.Contains(key, "凤凰"), strings.Contains(key, "翡翠"), strings.Contains(key, "jade"), strings.Contains(key, "phoenix"):
		return color.NRGBA{R: 0xC8, G: 0x9B, B: 0x3C, A: 255} // royal gold
	case strings.Contains(key, "tvb"):
		return color.NRGBA{R: 0x1B, G: 0x4F, B: 0x9C, A: 255} // royal blue
	case strings.Contains(key, "cctv"):
		return color.NRGBA{R: 0xC8, G: 0x10, B: 0x2E, A: 255} // crimson
	case strings.Contains(key, "湖南"):
		return color.NRGBA{R: 0xE0, G: 0x5A, B: 0x1E, A: 255} // orange
	case strings.Contains(key, "浙江"):
		return color.NRGBA{R: 0x1E, G: 0x63, B: 0xC8, A: 255} // blue
	case strings.Contains(key, "江苏"):
		return color.NRGBA{R: 0xC8, G: 0x1E, B: 0x3C, A: 255} // crimson red
	case strings.Contains(key, "东方"), strings.Contains(key, "上海"):
		return color.NRGBA{R: 0x7A, G: 0x3C, B: 0xC8, A: 255} // violet
	case strings.Contains(key, "北京"):
		return color.NRGBA{R: 0x8B, G: 0x1E, B: 0x3F, A: 255} // wine
	case strings.Contains(key, "广东"):
		return color.NRGBA{R: 0x0F, G: 0x8A, B: 0x6A, A: 255} // teal green
	default:
		h := float64(badgeHash(key) % 360)
		return badgeHSLToRGB(h, 0.62, 0.44)
	}
}

// badgeThemeColor shifts the base plate for light/dark UI contrast so the two
// variants are visibly distinct while keeping white emblems legible.
func badgeThemeColor(base color.NRGBA, lightTheme bool) color.NRGBA {
	h, s, l := badgeRGBToHSL(base)
	if lightTheme {
		l = clampFloat(l-0.09, 0.16, 0.52)
		s = clampFloat(s+0.03, 0, 0.92)
	} else {
		l = clampFloat(l+0.07, 0.34, 0.70)
	}
	return badgeHSLToRGB(h, s, l)
}

func badgeHash(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32()
}

// badgeMonogram extracts up to five uppercase ASCII letters/digits (and '+')
// from the normalized key. CJK-only names yield "" and get the broadcast mark.
func badgeMonogram(key string) string {
	out := make([]byte, 0, 5)
	for i := 0; i < len(key) && len(out) < 5; i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z':
			c = c - 'a' + 'A'
		case c >= '0' && c <= '9', c == '+':
		default:
			continue
		}
		if _, ok := badgeGlyphs[c]; !ok {
			continue
		}
		out = append(out, c)
	}
	return string(out)
}

func badgeDrawMonogram(dst *image.NRGBA, mono string) {
	const glyphW, glyphH = 5, 7
	n := len(mono)
	if n == 0 {
		return
	}
	scale := 5
	switch {
	case n >= 4:
		scale = 3
	case n == 3:
		scale = 4
	}
	gap := scale
	totalW := n*glyphW*scale + (n-1)*gap
	totalH := glyphH * scale
	startX := (badgeSize - totalW) / 2
	startY := 43 - totalH/2
	col := color.NRGBA{R: 255, G: 255, B: 255, A: 240}
	for i := 0; i < n; i++ {
		rows := badgeGlyphs[mono[i]]
		ox := startX + i*(glyphW*scale+gap)
		for gy := 0; gy < glyphH; gy++ {
			bits := rows[gy]
			if bits == 0 {
				continue
			}
			for gx := 0; gx < glyphW; gx++ {
				if bits&(1<<(glyphW-1-gx)) == 0 {
					continue
				}
				badgeFillRect(dst, ox+gx*scale, startY+gy*scale, ox+(gx+1)*scale, startY+(gy+1)*scale, col)
			}
		}
	}
}

// badgeDrawPlayMark centers an anti-aliased right-pointing triangle, used when
// the channel name has no ASCII characters to monogram.
func badgeDrawPlayMark(dst *image.NRGBA) {
	const cx, cy = 48.0, 44.0
	const halfH, width = 20.0, 30.0
	col := color.NRGBA{R: 255, G: 255, B: 255, A: 240}
	for y := int(cy - halfH - 1); y <= int(cy+halfH)+1; y++ {
		for x := int(cx-width/2) - 1; x <= int(cx+width/2)+1; x++ {
			cov := badgeTriangleCoverage(float64(x), float64(y), cx, cy, halfH, width)
			badgeBlend(dst, x, y, col, cov)
		}
	}
}

// badgeTriangleCoverage analytically covers one pixel of a right-pointing
// triangle, supersampled vertically for smooth top/bottom edges.
func badgeTriangleCoverage(px, py, cx, cy, halfH, width float64) float64 {
	const sub = 4
	x0 := cx - width/2
	sum := 0.0
	for i := 0; i < sub; i++ {
		y := py + (float64(i)+0.5)/sub
		dy := math.Abs(y - cy)
		if dy >= halfH {
			continue
		}
		span := width * (1 - dy/halfH)
		lo := math.Max(px, x0)
		hi := math.Min(px+1, x0+span)
		if hi > lo {
			sum += (hi - lo) / float64(sub)
		}
	}
	return clampFloat(sum, 0, 1)
}

// badgeDrawSignalBars draws four ascending "broadcast signal" bars centered at
// the bottom of the badge.
func badgeDrawSignalBars(dst *image.NRGBA) {
	col := color.NRGBA{R: 255, G: 255, B: 255, A: 226}
	const barW, gap = 4, 2
	heights := [4]int{5, 8, 11, 14}
	totalW := len(heights)*barW + (len(heights)-1)*gap
	x := (badgeSize - totalW) / 2
	bottom := 82
	for i, h := range heights {
		bx := x + i*(barW+gap)
		badgeFillRect(dst, bx, bottom-h, bx+barW, bottom, col)
	}
}

// badgeFillRect fills an integer-aligned rectangle.
func badgeFillRect(dst *image.NRGBA, x0, y0, x1, y1 int, c color.NRGBA) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			badgeBlend(dst, x, y, c, 1)
		}
	}
}

// badgeFillCircle fills an anti-aliased circle.
func badgeFillCircle(dst *image.NRGBA, cx, cy, r float64, c color.NRGBA) {
	for y := int(math.Floor(cy-r)) - 1; y <= int(math.Ceil(cy+r))+1; y++ {
		for x := int(math.Floor(cx-r)) - 1; x <= int(math.Ceil(cx+r))+1; x++ {
			d := math.Hypot(float64(x)+0.5-cx, float64(y)+0.5-cy)
			badgeBlend(dst, x, y, c, clampFloat(r+0.5-d, 0, 1))
		}
	}
}

// badgeFillRoundedRect fills an anti-aliased rounded rectangle.
func badgeFillRoundedRect(dst *image.NRGBA, x0, y0, x1, y1, r float64, c color.NRGBA) {
	for y := int(math.Floor(y0)); y < int(math.Ceil(y1)); y++ {
		for x := int(math.Floor(x0)); x < int(math.Ceil(x1)); x++ {
			cov := badgeRoundedCoverage(float64(x)+0.5, float64(y)+0.5, x0, y0, x1, y1, r)
			badgeBlend(dst, x, y, c, cov)
		}
	}
}

// badgeRoundedCoverage returns the anti-aliased coverage of a pixel center for
// a rounded rectangle, using a signed-distance approximation.
func badgeRoundedCoverage(px, py, x0, y0, x1, y1, r float64) float64 {
	qx := clampFloat(px, x0+r, x1-r)
	qy := clampFloat(py, y0+r, y1-r)
	d := math.Hypot(px-qx, py-qy)
	return clampFloat(r+0.5-d, 0, 1)
}

// badgeBlend composites c over dst with the given coverage (source-over, NRGBA).
func badgeBlend(dst *image.NRGBA, x, y int, c color.NRGBA, coverage float64) {
	if coverage <= 0 {
		return
	}
	b := dst.Bounds()
	if x < b.Min.X || x >= b.Max.X || y < b.Min.Y || y >= b.Max.Y {
		return
	}
	a := float64(c.A) / 255 * coverage
	if a <= 0 {
		return
	}
	if a > 1 {
		a = 1
	}
	i := dst.PixOffset(x, y)
	da := float64(dst.Pix[i+3]) / 255
	oa := a + da*(1-a)
	if oa <= 0 {
		return
	}
	dst.Pix[i+0] = badgeBlendChannel(dst.Pix[i+0], c.R, a, da, oa)
	dst.Pix[i+1] = badgeBlendChannel(dst.Pix[i+1], c.G, a, da, oa)
	dst.Pix[i+2] = badgeBlendChannel(dst.Pix[i+2], c.B, a, da, oa)
	dst.Pix[i+3] = uint8(math.Round(oa * 255))
}

func badgeBlendChannel(dst, src uint8, a, da, oa float64) uint8 {
	out := (float64(src)/255*a + float64(dst)/255*da*(1-a)) / oa
	return uint8(math.Round(clampFloat(out, 0, 1) * 255))
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func badgeHSLToRGB(h, s, l float64) color.NRGBA {
	h = math.Mod(h, 360)
	if h < 0 {
		h += 360
	}
	s = clampFloat(s, 0, 1)
	l = clampFloat(l, 0, 1)
	c := (1 - math.Abs(2*l-1)) * s
	hp := h / 60
	x := c * (1 - math.Abs(math.Mod(hp, 2)-1))
	var r, g, b float64
	switch int(hp) {
	case 0:
		r, g, b = c, x, 0
	case 1:
		r, g, b = x, c, 0
	case 2:
		r, g, b = 0, c, x
	case 3:
		r, g, b = 0, x, c
	case 4:
		r, g, b = x, 0, c
	default:
		r, g, b = c, 0, x
	}
	m := l - c/2
	return color.NRGBA{
		R: uint8(math.Round((r + m) * 255)),
		G: uint8(math.Round((g + m) * 255)),
		B: uint8(math.Round((b + m) * 255)),
		A: 255,
	}
}

func badgeRGBToHSL(c color.NRGBA) (h, s, l float64) {
	r := float64(c.R) / 255
	g := float64(c.G) / 255
	b := float64(c.B) / 255
	maxC := math.Max(r, math.Max(g, b))
	minC := math.Min(r, math.Min(g, b))
	l = (maxC + minC) / 2
	d := maxC - minC
	if d == 0 {
		return 0, 0, l
	}
	s = d / (1 - math.Abs(2*l-1))
	switch maxC {
	case r:
		h = math.Mod((g-b)/d, 6)
	case g:
		h = (b-r)/d + 2
	default:
		h = (r-g)/d + 4
	}
	h *= 60
	if h < 0 {
		h += 360
	}
	return h, s, l
}

// badgeGlyphs is a public-domain-style 5x7 bitmap font for the monogram.
// Each row uses five bits, most significant bit leftmost.
var badgeGlyphs = map[byte][7]uint8{
	'0': {0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E},
	'1': {0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'2': {0x0E, 0x11, 0x01, 0x02, 0x04, 0x08, 0x1F},
	'3': {0x1F, 0x02, 0x04, 0x02, 0x01, 0x11, 0x0E},
	'4': {0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
	'5': {0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
	'6': {0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
	'7': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	'8': {0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
	'9': {0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
	'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'B': {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
	'C': {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
	'D': {0x1C, 0x12, 0x11, 0x11, 0x11, 0x12, 0x1C},
	'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
	'F': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	'G': {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0F},
	'H': {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'I': {0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'J': {0x07, 0x02, 0x02, 0x02, 0x02, 0x12, 0x0C},
	'K': {0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11},
	'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	'M': {0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11},
	'N': {0x11, 0x11, 0x19, 0x15, 0x13, 0x11, 0x11},
	'O': {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'P': {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
	'Q': {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
	'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	'S': {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
	'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'V': {0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
	'W': {0x11, 0x11, 0x11, 0x15, 0x15, 0x15, 0x0A},
	'X': {0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
	'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
	'Z': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
	'+': {0x00, 0x04, 0x04, 0x1F, 0x04, 0x04, 0x00},
}
