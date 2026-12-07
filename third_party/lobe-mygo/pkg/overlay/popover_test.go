package overlay

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func popoverTester(t *testing.T, open *ui.Signal[bool], p PopoverProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, testkit.Centered(func() {
		anchor := ui.ButtonBase().Style(
			s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)),
		).Label("Share")
		Popover(anchor, open, p, func(panel ui.Element) { ui.Text("Invite people") })
	}), 400, 300)
}

func TestPopoverOpensFromItsAnchorAndClosesOutside(t *testing.T) {
	open := ui.NewSignal(false)
	tt := popoverTester(t, open, PopoverProps{})
	if tt.HasText("Invite people") {
		t.Fatal("content shows while closed")
	}
	tt.ClickAt(ui.Point{X: 200, Y: 150})
	tt.Advance(time.Second)
	if !open.Peek() {
		t.Fatal("clicking the anchor did not open the popover")
	}
	r, ok := tt.Find("Invite people")
	if !ok {
		t.Fatal("no content while open")
	}
	if anchorTop := float32(150 - 16); r.Y+r.H > anchorTop-6-12 {
		t.Errorf("content at %+v, want above the anchor past the 6 DIP gap and 12 DIP padding", r)
	}
	tt.ClickAt(ui.Point{X: 10, Y: 290})
	tt.Advance(time.Second)
	if open.Peek() {
		t.Error("pressing outside did not close the popover")
	}
}

func TestPopoverClosesWhenItsAnchorIsClickedAgainOrEscape(t *testing.T) {
	open := ui.NewSignal(true)
	tt := popoverTester(t, open, PopoverProps{Placement: Bottom})
	tt.Advance(time.Second)
	tt.ClickAt(ui.Point{X: 200, Y: 150})
	tt.Advance(time.Second)
	if open.Peek() {
		t.Fatal("clicking the anchor of an open popover did not close it")
	}
	open.Set(true)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	if open.Peek() {
		t.Error("Escape did not close the popover")
	}
}

func TestPopoverPanelLook(t *testing.T) {
	tk := theme.Light()
	open := ui.NewSignal(true)
	tt := popoverTester(t, open, PopoverProps{Placement: Bottom})
	tt.Advance(time.Second)
	r, ok := tt.Find("Invite people")
	if !ok {
		t.Fatal("no content")
	}
	if r.Y < 150+16+6+12-1 {
		t.Errorf("content at %+v, want below the anchor past the gap and padding", r)
	}
	if got := testkit.PixelAt(tt, 400, r.X-6, r.Y+r.H/2); !testkit.Near(got, tk.BgElevated) {
		t.Errorf("panel padding = %+v, want BgElevated %+v", got, tk.BgElevated)
	}
}

func TestPopoverAnimatesOutAfterClosing(t *testing.T) {
	open := ui.NewSignal(true)
	tt := popoverTester(t, open, PopoverProps{Placement: Bottom})
	tt.Advance(time.Second)
	r, _ := tt.Find("Invite people")
	x, y := r.X-6, r.Y+r.H/2
	bg := testkit.PixelAt(tt, 400, 5, 5)
	tt.Key(0, ui.KeyEscape)
	tt.Advance(20 * time.Millisecond)
	if got := testkit.PixelAt(tt, 400, x, y); testkit.Near(got, bg) {
		t.Error("panel gone at once, want it animating out")
	}
	tt.Advance(time.Second)
	if got := testkit.PixelAt(tt, 400, x, y); !testkit.Near(got, bg) {
		t.Errorf("panel still painted %+v after its exit", got)
	}
}

func TestPopoverPanelTakesTheWindowsConfig(t *testing.T) {
	light, dark := *theme.Light(), *theme.Dark()
	light.BgElevated = s.Hex("#f2f4f8")
	cfg := theme.NewConfig(light, dark)
	open := ui.NewSignal(true)
	tt := testkit.NewTester(t, func() {
		cfg.Apply()
		ui.Column().Style(
			s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(20),
		).Children(func() {
			anchor := ui.ButtonBase().Style(
				s.Width(80), s.Height(32), s.Background(s.RGB(200, 200, 200)),
			).Label("Share")
			Popover(anchor, open, PopoverProps{Placement: Bottom}, func(panel ui.Element) {
				ui.Text("Invite people")
			})
		})
	}, 400, 300)
	tt.Advance(time.Second)
	r, ok := tt.Find("Invite people")
	if !ok {
		t.Fatal("no content")
	}
	if got := testkit.PixelAt(tt, 400, r.X-6, r.Y+r.H/2); !testkit.Near(got, light.BgElevated) {
		t.Errorf("panel = %+v, want the Config's BgElevated %+v", got, light.BgElevated)
	}
}
