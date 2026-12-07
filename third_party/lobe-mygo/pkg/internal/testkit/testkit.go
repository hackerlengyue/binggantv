package testkit

import (
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// NewTester creates a MyGo 1.0 ui.Tester and registers cleanup assertions that
// fail the test if any untracked signal reads, static effects, or owned writes
// were observed. MyGo records those diagnostics globally from construction
// until cleanup, so tests that intentionally trigger diagnostics in a separate
// ui.NewTester should isolate that case in its own subtest.
func NewTester(t testing.TB, view func(), width, height float32) *ui.Tester {
	t.Helper()
	return NewTesterWith(t, view, width, height, ui.TesterOptions{})
}

// NewTesterWith creates a MyGo 1.0 ui.Tester with options, clearing any prior
// Tester locale override first (matching ui.NewTester), and registers reactive
// cleanliness cleanup assertions.
func NewTesterWith(t testing.TB, view func(), width, height float32, opts ui.TesterOptions) *ui.Tester {
	t.Helper()
	var tt *ui.Tester
	if opts == (ui.TesterOptions{}) {
		tt = ui.NewTester(view, width, height)
	} else {
		// ui.NewTesterWith omits resetting the previous Tester's locale
		// override; a lightweight ui.NewTester clears it before mounting view.
		ui.NewTester(func() {}, 1, 1)
		tt = ui.NewTesterWith(view, width, height, opts)
	}
	t.Cleanup(func() {
		if u := tt.Untracked(); len(u) > 0 {
			t.Errorf("untracked signal reads: %v", u)
		}
		if se := tt.StaticEffects(); len(se) > 0 {
			t.Errorf("static effects: %v", se)
		}
		if ow := tt.OwnedWrites(); len(ow) > 0 {
			t.Errorf("owned writes: %v", ow)
		}
		// Clear any tester locale override without remounting tt.
		ui.NewTester(func() {}, 1, 1)
	})
	return tt
}

func Over(dst, src s.Color) s.Color {
	a := float32(src.A) / 255
	ch := func(d, x uint8) uint8 { return uint8(float32(x)*a + float32(d)*(1-a) + 0.5) }
	return s.RGB(ch(dst.R, src.R), ch(dst.G, src.G), ch(dst.B, src.B))
}

func Near(a, b s.Color) bool {
	d := func(x, y uint8) int {
		if x > y {
			return int(x - y)
		}
		return int(y - x)
	}
	return d(a.R, b.R) <= 2 && d(a.G, b.G) <= 2 && d(a.B, b.B) <= 2
}

func PixelAt(tt *ui.Tester, width int, x, y float32) s.Color {
	img := tt.Image()
	scale := float32(img.Bounds().Dx()) / float32(width)
	px := img.RGBAAt(int(x*scale), int(y*scale))
	return s.RGB(px.R, px.G, px.B)
}

// Centered makes a view that applies Lobe UI's theme and shows view centered
// in the window with 20 DIPs of padding around it.
func Centered(view func()) func() {
	return func() {
		theme.Apply()
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Justify(s.Center),
			s.Align(s.Center),
			s.Padding(20),
		).Children(view)
	}
}

func Ink(tt *ui.Tester, width int, r ui.Rect, bg s.Color) s.Color {
	img := tt.Image()
	scale := float32(img.Bounds().Dx()) / float32(width)
	best, far := bg, -1
	for y := int(r.Y * scale); y < int((r.Y+r.H)*scale); y++ {
		for x := int(r.X * scale); x < int((r.X+r.W)*scale); x++ {
			px := img.RGBAAt(x, y)
			d := absDiff(px.R, bg.R) + absDiff(px.G, bg.G) + absDiff(px.B, bg.B)
			if d > far {
				best, far = s.RGB(px.R, px.G, px.B), d
			}
		}
	}
	return best
}

func absDiff(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}
