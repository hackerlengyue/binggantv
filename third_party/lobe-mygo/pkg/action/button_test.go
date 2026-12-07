package action

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type buttonHarness struct {
	t       *testing.T
	tt      *ui.Tester
	clicked bool
}

func newButtonHarness(t *testing.T, props ButtonProps) *buttonHarness {
	h := &buttonHarness{t: t}
	h.tt = testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
		).Children(func() {
			Button("Save", props).OnClick(func() { h.clicked = true })
		})
	}, 320, 200)
	return h
}

func (h *buttonHarness) bounds() ui.Rect {
	h.t.Helper()
	info, ok := h.tt.AccessByRole(ui.RoleButton, "Save")
	if !ok {
		h.t.Fatalf("no button named Save; texts %q", h.tt.Texts())
	}
	return info.Bounds
}

func (h *buttonHarness) fill() s.Color {
	h.t.Helper()
	b := h.bounds()
	return testkit.PixelAt(h.tt, 320, b.X+5, b.Y+b.H/2)
}

func (h *buttonHarness) center() ui.Point {
	b := h.bounds()
	return ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2}
}

func TestPrimaryButtonPaintsPrimary(t *testing.T) {
	h := newButtonHarness(t, ButtonProps{Variant: Primary})
	if got, want := h.fill(), theme.Light().Primary; !testkit.Near(got, want) {
		t.Errorf("fill = %+v, want Primary %+v", got, want)
	}
}

func TestPrimaryButtonFollowsDarkAppearance(t *testing.T) {
	h := newButtonHarness(t, ButtonProps{Variant: Primary})
	h.tt.SetDark(true)
	h.tt.Advance(time.Second)
	if got, want := h.fill(), theme.Dark().Primary; !testkit.Near(got, want) {
		t.Errorf("dark fill = %+v, want Primary %+v", got, want)
	}
}

func TestFilledButtonWashesOnHoverAndPress(t *testing.T) {
	tk := theme.Light()
	h := newButtonHarness(t, ButtonProps{Variant: Filled})
	if got, want := h.fill(), testkit.Over(tk.BgLayout, tk.FillTertiary); !testkit.Near(got, want) {
		t.Errorf("rest = %+v, want FillTertiary over BgLayout %+v", got, want)
	}

	p := h.center()
	h.tt.MoveTo(p)
	h.tt.Advance(time.Second)
	if got, want := h.fill(), testkit.Over(tk.BgLayout, tk.FillSecondary); !testkit.Near(got, want) {
		t.Errorf("hover = %+v, want FillSecondary over BgLayout %+v", got, want)
	}

	h.tt.Press(p, 0)
	h.tt.Advance(time.Second)
	if got, want := h.fill(), testkit.Over(tk.BgLayout, tk.Fill); !testkit.Near(got, want) {
		t.Errorf("pressed = %+v, want Fill over BgLayout %+v", got, want)
	}
}

func TestButtonHeightsMatchLobeSizes(t *testing.T) {
	for _, c := range []struct {
		size   theme.Size
		height float32
	}{{theme.Small, 24}, {theme.Middle, 32}, {theme.Large, 40}} {
		h := newButtonHarness(t, ButtonProps{Size: c.size})
		if got := h.bounds().H; got != c.height {
			t.Errorf("size %v height = %v, want %v", c.size, got, c.height)
		}
	}
}

func TestButtonReportsClicked(t *testing.T) {
	h := newButtonHarness(t, ButtonProps{})
	if err := h.tt.Click("Save"); err != nil {
		t.Fatal(err)
	}
	if !h.clicked {
		t.Error("OnClick did not report the click")
	}
}

func TestButtonLabelFollowsItsValue(t *testing.T) {
	label := ui.NewSignal("Save")
	tt := testkit.NewTester(t, testkit.Centered(func() { Button(label, ButtonProps{}) }), 320, 200)
	if _, ok := tt.AccessByRole(ui.RoleButton, "Save"); !ok {
		t.Fatal("no button named Save")
	}
	label.Set("Publish")
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleButton, "Publish"); !ok {
		t.Errorf("label did not follow the signal: %q", tt.Texts())
	}
}

type localizedLabel string

func TestButtonTakesANamedStringLabel(t *testing.T) {
	tt := testkit.NewTester(t, testkit.Centered(func() { Button(localizedLabel("保存"), ButtonProps{}) }), 320, 200)
	if _, ok := tt.AccessByRole(ui.RoleButton, "保存"); !ok {
		t.Errorf("no button named 保存 in %q", tt.Texts())
	}
}

func TestPrimaryButtonDrawsAConfigsBrand(t *testing.T) {
	light, dark := *theme.Light(), *theme.Dark()
	light.Primary, dark.Primary = s.Hex("#0559ff"), s.Hex("#1e61e6")
	light.PrimaryForeground, dark.PrimaryForeground = light.TextLightSolid, dark.TextLightSolid
	cfg := theme.NewConfig(light, dark)
	tt := testkit.NewTester(t, func() {
		cfg.Apply()
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
		).Children(func() { Button("Save", ButtonProps{Variant: Primary}) })
	}, 320, 200)
	for _, isDark := range []bool{false, true} {
		tt.SetDark(isDark)
		tt.Advance(time.Second)
		info, ok := tt.AccessByRole(ui.RoleButton, "Save")
		if !ok {
			t.Fatal("no button named Save")
		}
		b := info.Bounds
		want := cfg.Tokens(isDark)
		if got := testkit.PixelAt(tt, 320, b.X+5, b.Y+b.H/2); !testkit.Near(got, want.Primary) {
			t.Errorf("dark=%v fill = %+v, want brand Primary %+v", isDark, got, want.Primary)
		}
		if got := testkit.Ink(tt, 320, b, want.Primary); !testkit.Near(got, want.PrimaryForeground) {
			t.Errorf("dark=%v label = %+v, want PrimaryForeground %+v", isDark, got, want.PrimaryForeground)
		}
	}
}

func TestStyleButtonLeavesAnEmptyLabelToItsChildren(t *testing.T) {
	tt := testkit.NewTester(t, testkit.Centered(func() {
		StyleButton(ui.ButtonBase(), "", ButtonProps{}).Children(func() { ui.Text("Open") })
	}), 300, 100)
	if got := tt.Texts(); len(got) != 1 || got[0] != "Open" {
		t.Errorf("texts %q, want only the children's", got)
	}
}
