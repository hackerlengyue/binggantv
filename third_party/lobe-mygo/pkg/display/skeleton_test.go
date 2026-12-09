package display

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestSkeletonFillsAndPulses(t *testing.T) {
	tk := theme.Light()
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(200)).Children(func() { Skeleton(SkeletonProps{Height: 20}) })
	}, 200, 100)
	tt.Frame()
	rest := testkit.PixelAt(tt, 200, 100, 10)
	if !testkit.Near(rest, testkit.Over(tk.BgLayout, tk.FillContent)) {
		t.Errorf("skeleton %+v, want FillContent", rest)
	}
	tt.Advance(800 * time.Millisecond)
	if half := testkit.PixelAt(tt, 200, 100, 10); testkit.Near(half, rest) {
		t.Errorf("skeleton at the middle of its pulse %+v, want it faded from %+v", half, rest)
	}
	if !tt.FrameRequested() {
		t.Error("pulse stopped asking for frames")
	}
}

func TestSkeletonTextRows(t *testing.T) {
	tk := theme.Light()
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(200)).Children(func() { SkeletonText(SkeletonTextProps{Rows: 3, Animation: SkeletonStatic}) })
	}, 200, 100)
	fill := testkit.Over(tk.BgLayout, tk.FillContent)
	for i, y := range []float32{2 + 9, 22 + 2 + 9, 44 + 2 + 9} {
		if got := testkit.PixelAt(tt, 200, 50, y); !testkit.Near(got, fill) {
			t.Errorf("row %d at y %v: %+v, want FillContent", i, y, got)
		}
	}
	if got := testkit.PixelAt(tt, 200, 150, 44+2+9); testkit.Near(got, fill) {
		t.Errorf("last row reaches 150 of 200, want it 66%% wide")
	}
	if got := testkit.PixelAt(tt, 200, 150, 22+2+9); !testkit.Near(got, fill) {
		t.Errorf("middle row stops before 150, want it full width")
	}
}

// skeletonFonts makes two Configs whose themes differ only in FontSize, the
// size Skeleton's blocks and SkeletonText's lines take.
func skeletonFonts(small, large float32) (a, b *theme.Config) {
	aLight, aDark := *theme.Light(), *theme.Dark()
	aLight.FontSize, aDark.FontSize = small, small
	bLight, bDark := *theme.Light(), *theme.Dark()
	bLight.FontSize, bDark.FontSize = large, large
	return theme.NewConfig(aLight, aDark), theme.NewConfig(bLight, bDark)
}

func TestSkeletonFollowsScopedFontSize(t *testing.T) {
	small, large := skeletonFonts(20, 30)
	grown := ui.NewSignal(false)
	fill := testkit.Over(theme.Light().BgLayout, theme.Light().FillContent)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		theme.Scope(func() *ui.Theme {
			if grown.Get() {
				return large.Theme(false)
			}
			return small.Theme(false)
		}).Children(func() {
			ui.Column().Style(s.Width(200)).Children(func() {
				Skeleton(SkeletonProps{Animation: SkeletonStatic})
			})
		})
	}, 200, 100)
	if got := testkit.PixelAt(tt, 200, 100, 10); !testkit.Near(got, fill) {
		t.Fatalf("skeleton at y 10 = %+v, want FillContent", got)
	}
	if got := testkit.PixelAt(tt, 200, 100, 25); testkit.Near(got, fill) {
		t.Fatalf("skeleton reaches y 25, want the scope's 20 DIP font size")
	}
	grown.Set(true)
	tt.Frame()
	if got := testkit.PixelAt(tt, 200, 100, 25); !testkit.Near(got, fill) {
		t.Fatalf("skeleton at y 25 after the scope grew = %+v, want FillContent to 30 DIPs", got)
	}
	if got := testkit.PixelAt(tt, 200, 100, 35); testkit.Near(got, fill) {
		t.Fatalf("skeleton reaches y 35, want the scope's 30 DIP font size")
	}
}

func TestSkeletonTextFollowsScopedFontSize(t *testing.T) {
	small, large := skeletonFonts(20, 30)
	grown := ui.NewSignal(false)
	fill := testkit.Over(theme.Light().BgLayout, theme.Light().FillContent)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		theme.Scope(func() *ui.Theme {
			if grown.Get() {
				return large.Theme(false)
			}
			return small.Theme(false)
		}).Children(func() {
			ui.Column().Style(s.Width(200)).Children(func() {
				SkeletonText(SkeletonTextProps{Rows: 1, Animation: SkeletonStatic})
			})
		})
	}, 200, 100)
	// A 20 DIP line is 26 DIPs tall after 3 DIPs of padding: it ends by y 32.
	if got := testkit.PixelAt(tt, 200, 100, 20); !testkit.Near(got, fill) {
		t.Fatalf("line at y 20 = %+v, want FillContent", got)
	}
	if got := testkit.PixelAt(tt, 200, 100, 40); testkit.Near(got, fill) {
		t.Fatalf("line reaches y 40, want the scope's 20 DIP font size")
	}
	grown.Set(true)
	tt.Frame()
	// A 30 DIP line is 39 DIPs tall after 5 DIPs of padding: it reaches y 44.
	if got := testkit.PixelAt(tt, 200, 100, 40); !testkit.Near(got, fill) {
		t.Fatalf("line at y 40 after the scope grew = %+v, want FillContent", got)
	}
	if got := testkit.PixelAt(tt, 200, 100, 50); testkit.Near(got, fill) {
		t.Fatalf("line reaches y 50, want the scope's 30 DIP font size")
	}
}
