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

func TestPopoverPreservesAnchorOnClickBeforeAndAfter(t *testing.T) {
	openBefore := ui.NewSignal(false)
	openAfter := ui.NewSignal(false)
	clicksBefore, clicksAfter := 0, 0
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Row().Style(s.Gap(24)).Children(func() {
			a := ui.ButtonBase().Style(s.Padding(6, 12)).OnClick(func() { clicksBefore++ }).Children(func() {
				ui.Text("Before")
			})
			Popover(a, openBefore, PopoverProps{}, func(panel ui.Element) { ui.Text("PopBefore") })

			b := ui.ButtonBase().Style(s.Padding(6, 12)).Children(func() {
				ui.Text("After")
			})
			Popover(b, openAfter, PopoverProps{}, func(panel ui.Element) { ui.Text("PopAfter") })
			b.OnClick(func() { clicksAfter++ })
		})
	}), 400, 300)

	if err := tt.Click("Before"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if clicksBefore != 1 || !openBefore.Peek() || !tt.HasText("PopBefore") {
		t.Fatalf("before: clicks=%d open=%v hasText=%v", clicksBefore, openBefore.Peek(), tt.HasText("PopBefore"))
	}

	if err := tt.Click("After"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if clicksAfter != 1 || !openAfter.Peek() || !tt.HasText("PopAfter") {
		t.Fatalf("after: clicks=%d open=%v hasText=%v", clicksAfter, openAfter.Peek(), tt.HasText("PopAfter"))
	}
}

func TestPopoverIgnoresChildEnterAndTogglesSpaceOnRelease(t *testing.T) {
	open := ui.NewSignal(false)
	childClicks := 0
	tt := testkit.NewTester(t, testkit.Centered(func() {
		anchor := ui.ButtonBase().Style(s.Padding(8, 12)).Children(func() {
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.Text("Anchor")
				ui.ButtonBase().Style(s.Padding(2, 6)).OnClick(func() { childClicks++ }).Children(func() {
					ui.Text("Child")
				})
			})
		})
		Popover(anchor, open, PopoverProps{}, func(panel ui.Element) { ui.Text("PopBody") })
	}), 400, 300)

	// Tab to anchor, then Tab to child, press Enter: child clicks, popover stays closed.
	tt.Key(0, ui.KeyTab)
	tt.Key(0, ui.KeyTab)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(time.Second)
	if childClicks != 1 || open.Peek() {
		t.Fatalf("child Enter: childClicks=%d open=%v, want 1 and false", childClicks, open.Peek())
	}
}

func TestPopoverAndTooltipCoexistInEitherOrder(t *testing.T) {
	openA := ui.NewSignal(false)
	openB := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Row().Style(s.Gap(24)).Children(func() {
			a := ui.ButtonBase().Style(s.Padding(6, 12)).Children(func() { ui.Text("TipFirst") })
			Tooltip(a, "Tip A", TooltipProps{})
			Popover(a, openA, PopoverProps{}, func(panel ui.Element) { ui.Text("Pop A") })

			b := ui.ButtonBase().Style(s.Padding(6, 12)).Children(func() { ui.Text("PopFirst") })
			Popover(b, openB, PopoverProps{}, func(panel ui.Element) { ui.Text("Pop B") })
			Tooltip(b, "Tip B", TooltipProps{})
		})
	}), 400, 300)

	tt.Key(0, ui.KeyTab)
	tt.Advance(time.Second)
	if !tt.HasText("Tip A") {
		t.Fatalf("Tooltip registered before Popover did not show on Tab: %q", tt.Texts())
	}
	tt.Key(0, ui.KeySpace)
	tt.Advance(time.Second)
	if !openA.Peek() {
		t.Fatal("Popover registered after Tooltip did not open on Space")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)

	tt.Key(0, ui.KeyTab)
	tt.Advance(time.Second)
	if !tt.HasText("Tip B") {
		t.Fatalf("Tooltip registered after Popover did not show on Tab: %q", tt.Texts())
	}
	tt.Key(0, ui.KeySpace)
	tt.Advance(time.Second)
	if !openB.Peek() {
		t.Fatal("Popover registered before Tooltip did not open on Space")
	}
}

func TestPopoverSpaceTogglesOnReleaseAndBlurCancels(t *testing.T) {
	open := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Row().Style(s.Gap(12)).Children(func() {
			anchor := ui.ButtonBase().Style(s.Width(80), s.Height(32)).Label("Share")
			Popover(anchor, open, PopoverProps{}, func(panel ui.Element) { ui.Text("Invite people") })
			ui.ButtonBase().Style(s.Width(80), s.Height(32)).Label("Other")
		})
	}), 400, 300)

	tt.Key(0, ui.KeyTab)
	tt.KeyPress(0, ui.KeySpace)
	tt.Frame()
	if open.Peek() {
		t.Fatal("KeySpace toggled popover on KeyPress, want KeyRelease")
	}
	tt.KeyRelease(0, ui.KeySpace)
	tt.Advance(time.Second)
	if !open.Peek() {
		t.Fatal("KeySpace release did not open popover")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)

	// Blur while Space is held must cancel pending Space release toggle.
	tt.KeyPress(0, ui.KeySpace)
	tt.Frame()
	tt.Key(0, ui.KeyTab)
	tt.KeyRelease(0, ui.KeySpace)
	tt.Advance(time.Second)
	if open.Peek() {
		t.Fatal("KeySpace release after blur falsely toggled popover")
	}
}

func TestPopoverKeyboardActivationPreservesAnchorOnClickBeforeAndAfter(t *testing.T) {
	for _, key := range []struct {
		name string
		code ui.Key
	}{
		{name: "Enter", code: ui.KeyEnter},
		{name: "Space", code: ui.KeySpace},
	} {
		t.Run(key.name, func(t *testing.T) {
			openBefore := ui.NewSignal(false)
			openAfter := ui.NewSignal(false)
			clicksBefore, clicksAfter := 0, 0
			tt := testkit.NewTester(t, testkit.Centered(func() {
				ui.Row().Style(s.Gap(16)).Children(func() {
					a := ui.ButtonBase().Style(s.Padding(6, 12)).OnClick(func() { clicksBefore++ }).Children(func() {
						ui.Text("Before")
					})
					Popover(a, openBefore, PopoverProps{}, func(panel ui.Element) { ui.Text("PopBefore") })

					b := ui.ButtonBase().Style(s.Padding(6, 12)).Children(func() {
						ui.Text("After")
					})
					Popover(b, openAfter, PopoverProps{}, func(panel ui.Element) { ui.Text("PopAfter") })
					b.OnClick(func() { clicksAfter++ })
				})
			}), 400, 300)

			tt.Key(0, ui.KeyTab)
			tt.Key(0, key.code)
			tt.Advance(time.Second)
			if clicksBefore != 1 || !openBefore.Peek() {
				t.Fatalf("before (%s): clicks=%d open=%v, want 1 and true", key.name, clicksBefore, openBefore.Peek())
			}
			tt.Key(0, ui.KeyEscape)
			tt.Advance(time.Second)

			tt.Key(0, ui.KeyTab)
			tt.Key(0, key.code)
			tt.Advance(time.Second)
			if clicksAfter != 1 || !openAfter.Peek() {
				t.Fatalf("after (%s): clicks=%d open=%v, want 1 and true", key.name, clicksAfter, openAfter.Peek())
			}
		})
	}
}
