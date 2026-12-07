package overlay

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func tooltipTester(t *testing.T, text string, p TooltipProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, testkit.Centered(func() {
		anchor := ui.Box().Style(s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)))
		Tooltip(anchor, text, p)
	}), 400, 300)
}

func hoverAnchor(tt *ui.Tester) {
	tt.MoveTo(ui.Point{X: 200, Y: 150})
	tt.Advance(time.Second)
}

func TestTooltipShowsOnTheSideAsked(t *testing.T) {
	anchorTop, anchorBottom := float32(150-16), float32(150+16)
	for _, c := range []struct {
		placement Placement
		check     func(r ui.Rect) bool
	}{
		{Top, func(r ui.Rect) bool { return r.Y+r.H < anchorTop-6 && r.Y+r.H > anchorTop-20 }},
		{Bottom, func(r ui.Rect) bool { return r.Y > anchorBottom+6 && r.Y < anchorBottom+20 }},
		{Left, func(r ui.Rect) bool { return r.X+r.W < 200-40-6 && r.Y < 150 && r.Y+r.H > 150 }},
		{Right, func(r ui.Rect) bool { return r.X > 200+40+6 && r.Y < 150 && r.Y+r.H > 150 }},
	} {
		tt := tooltipTester(t, "Copy link", TooltipProps{Placement: c.placement})
		if _, shown := tt.Find("Copy link"); shown {
			t.Fatalf("placement %v: tip shows before the pointer rests on the anchor", c.placement)
		}
		hoverAnchor(tt)
		r, ok := tt.Find("Copy link")
		if !ok {
			t.Fatalf("placement %v: no tip after hovering", c.placement)
		}
		if !c.check(r) {
			t.Errorf("placement %v: tip text at %+v", c.placement, r)
		}
	}
}

func TestTooltipUsesElevatedSurfaceAndHotkey(t *testing.T) {
	tk := theme.Light()
	tt := tooltipTester(t, "Search", TooltipProps{Hotkey: "mod+k"})
	hoverAnchor(tt)
	text, ok := tt.Find("Search")
	if !ok {
		t.Fatal("no tip text")
	}
	key, ok := tt.Find("K")
	if !ok {
		t.Fatalf("no hotkey in the tip: %q", tt.Texts())
	}
	if key.X <= text.X+text.W || key.Y > text.Y+text.H || key.Y+key.H < text.Y {
		t.Errorf("hotkey at %+v, want after the text %+v on its line", key, text)
	}
	if got := testkit.PixelAt(tt, 400, key.X+key.W+3, key.Y+key.H/2); !testkit.Near(got, testkit.Over(tk.BgElevated, tk.FillTertiary)) {
		t.Errorf("hotkey cap %+v, want FillTertiary on the tip", got)
	}
	if got := testkit.PixelAt(tt, 400, text.X-4, text.Y+text.H/2); !testkit.Near(got, tk.BgElevated) {
		t.Errorf("tip padding = %+v, want BgElevated %+v", got, tk.BgElevated)
	}
	if text.H > 18 {
		t.Errorf("tip text is %v tall, want the small font size", text.H)
	}
}

func TestTooltipFadesOutAfterThePointerLeaves(t *testing.T) {
	tt := tooltipTester(t, "Copy link", TooltipProps{})
	hoverAnchor(tt)
	r, _ := tt.Find("Copy link")
	x, y := r.X-4, r.Y+r.H/2
	bg := testkit.PixelAt(tt, 400, 5, 5)
	tt.MoveTo(ui.Point{X: 5, Y: 5})
	tt.Advance(30 * time.Millisecond)
	if got := testkit.PixelAt(tt, 400, x, y); testkit.Near(got, bg) {
		t.Errorf("tip gone at once, want it fading out")
	}
	tt.Advance(time.Second)
	if got := testkit.PixelAt(tt, 400, x, y); !testkit.Near(got, bg) {
		t.Errorf("tip still painted %+v after its exit, want background %+v", got, bg)
	}
}

func TestTooltipMovingToAnotherAnchorKeepsTheTextOnItsLines(t *testing.T) {
	const long = "Anyone with the link can view this page"
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Row().Style(s.Gap(12)).Children(func() {
			save := ui.Box().Style(s.Width(60), s.Height(32), s.Background(s.RGB(200, 200, 200)))
			Tooltip(save, "Save", TooltipProps{})
			share := ui.Box().Style(s.Width(60), s.Height(32), s.Background(s.RGB(200, 200, 200)))
			Tooltip(share, long, TooltipProps{})
		})
	}), 600, 300)
	tt.MoveTo(ui.Point{X: 300 - 36, Y: 150})
	tt.Advance(time.Second)
	if !tt.HasText("Save") {
		t.Fatal("no first tip")
	}
	tt.MoveTo(ui.Point{X: 300 + 36, Y: 150})
	for i := 0; i < 6; i++ {
		tt.Advance(16 * time.Millisecond)
		r, ok := tt.Find(long)
		if !ok {
			t.Fatalf("frame %d: second tip not shown at once on a warm move", i)
		}
		if r.H > 18 {
			t.Fatalf("frame %d: second tip text wraps to %v DIPs tall while moving, want one line", i, r.H)
		}
	}
}
