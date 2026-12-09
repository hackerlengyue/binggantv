package field

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

const inputWidth = 320

type inputHarness struct {
	t     *testing.T
	tt    *ui.Tester
	value *ui.Signal[string]
}

func newInputHarness(t *testing.T, p InputProps) *inputHarness {
	h := &inputHarness{t: t, value: ui.NewSignal("")}
	h.tt = testkit.NewTester(t, testkit.Centered(func() {
		Input(h.value, p).Label("Name")
	}), inputWidth, 140)
	return h
}

func (h *inputHarness) field() ui.Rect {
	h.t.Helper()
	info, ok := h.tt.AccessByRole(ui.RoleTextField, "Name")
	if !ok {
		h.t.Fatal("no text field named Name")
	}
	return info.Bounds
}

func (h *inputHarness) px(x, y float32) s.Color { return testkit.PixelAt(h.tt, inputWidth, x, y) }

func (h *inputHarness) frame() (top, bottom float32, border s.Color) {
	h.t.Helper()
	f := h.field()
	x := f.X + f.W/2
	inside := h.px(x, f.Y+f.H/2)
	top = f.Y + f.H/2
	for top > 0 && h.px(x, top-1) == inside {
		top--
	}
	bottom = f.Y + f.H/2
	for bottom < 140 && h.px(x, bottom+1) == inside {
		bottom++
	}
	return top - 1, bottom + 1, h.px(x, top-0.5)
}

func (h *inputHarness) focus() {
	f := h.field()
	h.tt.ClickAt(ui.Point{X: f.X + f.W/2, Y: f.Y + f.H/2})
	h.tt.MoveTo(ui.Point{})
	h.tt.Advance(time.Second)
}

func TestInputHeights(t *testing.T) {
	for _, c := range []struct {
		size theme.Size
		want float32
	}{{theme.Small, 24}, {theme.Middle, 32}, {theme.Large, 40}} {
		top, bottom, _ := newInputHarness(t, InputProps{Size: c.size}).frame()
		if got := bottom - top + 1; got != c.want {
			t.Errorf("size %v height = %v, want %v", c.size, got, c.want)
		}
	}
}

func TestInputTyping(t *testing.T) {
	h := newInputHarness(t, InputProps{Placeholder: "Your name"})
	h.focus()
	h.tt.Type("Ada")
	if h.value.Get() != "Ada" {
		t.Errorf("value = %q, want Ada", h.value.Get())
	}
}

func TestInputOutlinedBorderFollowsFocus(t *testing.T) {
	tk := theme.Light()
	h := newInputHarness(t, InputProps{})
	f := h.field()
	if got := h.px(f.X-6, f.Y+f.H/2); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("outlined surface = %+v, want BgContainer", got)
	}
	if _, _, border := h.frame(); !testkit.Near(border, tk.BorderSecondary) {
		t.Errorf("rest border = %+v, want BorderSecondary %+v", border, tk.BorderSecondary)
	}
	h.focus()
	top, _, border := h.frame()
	if !testkit.Near(border, tk.Primary) {
		t.Errorf("focused border = %+v, want Primary %+v", border, tk.Primary)
	}
	if got, want := h.px(f.X+f.W/2, top-1.5), testkit.Over(tk.BgLayout, tk.PrimaryBg); !testkit.Near(got, want) {
		t.Errorf("focus ring = %+v, want PrimaryBg %+v", got, want)
	}
}

func TestInputFilledAndInvalid(t *testing.T) {
	tk := theme.Light()
	h := newInputHarness(t, InputProps{Variant: InputFilled})
	f := h.field()
	if got, want := h.px(f.X-6, f.Y+f.H/2), testkit.Over(tk.BgLayout, tk.FillTertiary); !testkit.Near(got, want) {
		t.Errorf("filled surface = %+v, want %+v", got, want)
	}
	if _, _, border := newInputHarness(t, InputProps{Invalid: true}).frame(); !testkit.Near(border, tk.Error) {
		t.Errorf("invalid border = %+v, want Error %+v", border, tk.Error)
	}
}

func TestInputInvalidWhenFollowsItsSignal(t *testing.T) {
	tk := theme.Light()
	invalid := ui.NewSignal(false)
	value := ui.NewSignal("")
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Input(value, InputProps{InvalidWhen: invalid.Get}).Label("Name")
	}), inputWidth, 140)
	field := func() ui.Rect {
		info, ok := tt.AccessByRole(ui.RoleTextField, "Name")
		if !ok {
			t.Fatal("no text field named Name")
		}
		return info.Bounds
	}
	borderAt := func(r ui.Rect) s.Color {
		x := r.X + r.W/2
		inside := testkit.PixelAt(tt, inputWidth, x, r.Y+r.H/2)
		top := r.Y + r.H/2
		for top > 0 && testkit.PixelAt(tt, inputWidth, x, top-1) == inside {
			top--
		}
		return testkit.PixelAt(tt, inputWidth, x, top-0.5)
	}
	if got := borderAt(field()); !testkit.Near(got, tk.BorderSecondary) {
		t.Errorf("rest border = %+v, want BorderSecondary", got)
	}
	invalid.Set(true)
	tt.Advance(time.Second)
	if got := borderAt(field()); !testkit.Near(got, tk.Error) {
		t.Errorf("invalid border = %+v, want Error", got)
	}
	invalid.Set(false)
	tt.Advance(time.Second)
	if got := borderAt(field()); !testkit.Near(got, tk.BorderSecondary) {
		t.Errorf("border after clearing = %+v, want BorderSecondary", got)
	}
}

func TestTextAreaGrowsWithLines(t *testing.T) {
	value := ui.NewSignal("")
	tt := testkit.NewTester(t, testkit.Centered(func() {
		TextArea(value, TextAreaProps{MinRows: 2, MaxRows: 6}).Label("Notes")
	}), inputWidth, 300)
	info, ok := tt.AccessByRole(ui.RoleTextField, "Notes")
	if !ok {
		t.Fatal("no text field named Notes")
	}
	before := info.Bounds.H
	tt.ClickAt(ui.Point{X: info.Bounds.X + 10, Y: info.Bounds.Y + info.Bounds.H/2})
	tt.Type("one\ntwo\nthree\nfour")
	tt.Advance(time.Second)
	after, _ := tt.AccessByRole(ui.RoleTextField, "Notes")
	if value.Get() != "one\ntwo\nthree\nfour" {
		t.Errorf("value = %q", value.Get())
	}
	if after.Bounds.H <= before {
		t.Errorf("textarea stayed %v tall after four lines (was %v)", after.Bounds.H, before)
	}
}

func TestInputOuterChromeFocusesInput(t *testing.T) {
	value := ui.NewSignal("")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Gap(8)).Children(func() {
			Input(value, InputProps{
				Prefix: lucide.Search(),
				Suffix: lucide.Check(),
			}).Label("Name")
			ui.Button("Elsewhere")
		})
	}, inputWidth, 160)

	info, ok := tt.AccessByRole(ui.RoleTextField, "Name")
	if !ok {
		t.Fatal("no text field named Name")
	}
	cy := info.Bounds.Y + info.Bounds.H/2

	// Clicking the prefix icon area to the left of the text field focuses the input.
	tt.ClickAt(ui.Point{X: info.Bounds.X - 12, Y: cy})
	tt.Frame()
	if !tt.Focused("Name") {
		t.Fatal("clicking Input prefix icon did not focus the text input")
	}

	// Move focus away, then click the suffix/right padding area.
	if err := tt.Click("Elsewhere"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.Focused("Name") {
		t.Fatal("Elsewhere did not take focus away")
	}
	tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W + 12, Y: cy})
	tt.Frame()
	if !tt.Focused("Name") {
		t.Fatal("clicking Input suffix/padding area did not focus the text input")
	}
}

func TestInputOuterChromeRespectsDisabled(t *testing.T) {
	value := ui.NewSignal("")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Input(value, InputProps{Prefix: lucide.Search()}).Label("Name").Disabled(true)
		})
	}, inputWidth, 140)

	info, ok := tt.AccessByRole(ui.RoleTextField, "Name")
	if !ok {
		t.Fatal("no text field named Name")
	}
	tt.ClickAt(ui.Point{X: info.Bounds.X - 12, Y: info.Bounds.Y + info.Bounds.H/2})
	tt.Frame()
	if tt.Focused("Name") {
		t.Fatal("clicking outer chrome focused a disabled Input")
	}
}
