package choice

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func pickerTester(t *testing.T, v *ui.Signal[s.Color], p ColorPickerProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ColorPicker(v, p).Label("Accent")
		})
	}, 400, 500)
}

func role(t *testing.T, tt *ui.Tester, r ui.AccessRole, name string) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(r, name)
	if !ok {
		t.Fatalf("no %v %q in %+v", r, name, tt.AccessAll())
	}
	return info.Bounds
}

func openPicker(t *testing.T, tt *ui.Tester) {
	t.Helper()
	b := role(t, tt, ui.RoleButton, "Accent")
	tt.ClickAt(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	tt.Advance(time.Second)
	tt.Frame()
}

func TestColorPickerSwatchOpensPanel(t *testing.T) {
	v := ui.NewSignal(s.RGB(22, 119, 255))
	tt := pickerTester(t, v, ColorPickerProps{})
	b := role(t, tt, ui.RoleButton, "Accent")
	if b.W != 28 || b.H != 28 {
		t.Errorf("swatch trigger %vx%v, want 28", b.W, b.H)
	}
	if got := testkit.PixelAt(tt, 400, b.X+14, b.Y+14); !testkit.Near(got, v.Get()) {
		t.Errorf("trigger shows %+v, want the color", got)
	}
	openPicker(t, tt)
	if info, ok := tt.AccessByRole(ui.RoleTextField, "Hex"); !ok || info.Value != "#1677FF" {
		t.Errorf("hex field %+v, want #1677FF", info)
	}
	area := role(t, tt, ui.RoleSlider, "Saturation and brightness")
	if area.W != 240 || area.H != 150 {
		t.Errorf("saturation area %vx%v, want 240x150", area.W, area.H)
	}
}

func TestColorPickerSaturationAndHue(t *testing.T) {
	v := ui.NewSignal(s.RGB(22, 119, 255))
	tt := pickerTester(t, v, ColorPickerProps{})
	openPicker(t, tt)
	area := role(t, tt, ui.RoleSlider, "Saturation and brightness")
	tt.ClickAt(ui.Point{X: area.X + area.W - 1, Y: area.Y + 1})
	tt.Frame()
	if c := v.Get(); c.B < 250 || c.R > 3 {
		t.Errorf("top right of a blue hue: %+v, want the pure hue", c)
	}
	tt.ClickAt(ui.Point{X: area.X + 1, Y: area.Y + area.H - 1})
	tt.Frame()
	if c := v.Get(); c.R > 3 || c.G > 3 || c.B > 3 {
		t.Errorf("bottom left: %+v, want black", c)
	}
	tt.ClickAt(ui.Point{X: area.X + area.W - 1, Y: area.Y + 1})
	hue := role(t, tt, ui.RoleSlider, "Hue")
	tt.ClickAt(ui.Point{X: hue.X + 7 + (hue.W-14)/3, Y: hue.Y + hue.H/2})
	tt.Frame()
	if c := v.Get(); c.G < 250 || c.R > 10 || c.B > 10 {
		t.Errorf("hue at a third: %+v, want green", c)
	}
}

func TestColorPickerHexPresetsAndRestore(t *testing.T) {
	v := ui.NewSignal(s.RGB(22, 119, 255))
	red := s.RGB(245, 34, 45)
	tt := pickerTester(t, v, ColorPickerProps{Presets: []s.Color{red, s.RGB(82, 196, 26)}})
	openPicker(t, tt)
	hex := role(t, tt, ui.RoleTextField, "Hex")
	tt.ClickAt(ui.Point{X: hex.X + hex.W/2, Y: hex.Y + hex.H/2})
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("#00ff00")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if got := v.Get(); got != s.RGB(0, 255, 0) {
		t.Errorf("hex #00ff00 → %+v", got)
	}
	p := role(t, tt, ui.RoleButton, "#F5222D")
	tt.ClickAt(ui.Point{X: p.X + p.W/2, Y: p.Y + p.H/2})
	tt.Frame()
	if got := v.Get(); got != red {
		t.Errorf("preset → %+v, want red", got)
	}
	r := role(t, tt, ui.RoleButton, "Restore")
	tt.ClickAt(ui.Point{X: r.X + r.W/2, Y: r.Y + r.H/2})
	tt.Frame()
	if got := v.Get(); got != s.RGB(22, 119, 255) {
		t.Errorf("restore → %+v, want the color the picker opened with", got)
	}
}

func TestColorPickerAlpha(t *testing.T) {
	v := ui.NewSignal(s.RGB(22, 119, 255))
	tt := pickerTester(t, v, ColorPickerProps{Alpha: true})
	openPicker(t, tt)
	a := role(t, tt, ui.RoleSlider, "Alpha")
	tt.ClickAt(ui.Point{X: a.X + 7 + (a.W-14)/2, Y: a.Y + a.H/2})
	tt.Frame()
	if c := v.Get(); c.A < 120 || c.A > 135 || c.B != 255 {
		t.Errorf("alpha at half: %+v", c)
	}
	if info, ok := tt.AccessByRole(ui.RoleTextField, "Alpha percent"); !ok || info.Value != "50" {
		t.Errorf("alpha field %+v, want 50", info)
	}
}

func TestColorSwatchesCustomPicker(t *testing.T) {
	red := s.RGB(245, 34, 45)
	v := ui.NewSignal(red)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ColorSwatches(v, ColorSwatchesProps{Colors: []ColorSwatch{{Color: red, Title: "Red"}}, EnableColorPicker: true})
		})
	}, 400, 500)
	b := role(t, tt, ui.RoleButton, "Custom color")
	tt.ClickAt(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	tt.Advance(time.Second)
	tt.Frame()
	hex := role(t, tt, ui.RoleTextField, "Hex")
	tt.ClickAt(ui.Point{X: hex.X + hex.W/2, Y: hex.Y + hex.H/2})
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("#123456")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if got := v.Get(); got != s.RGB(0x12, 0x34, 0x56) {
		t.Fatalf("custom color → %+v", got)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	tt.Frame()
	chip, ok := tt.AccessByRole(ui.RoleButton, "#123456")
	if !ok {
		t.Fatal("no chip for the custom color")
	}
	tt.MoveTo(ui.Point{})
	tt.Advance(time.Second)
	tt.Frame()
	ink := 0
	cb := chip.Bounds
	for y := cb.Y + 6; y < cb.Y+cb.H-6; y++ {
		for x := cb.X + 6; x < cb.X+cb.W-6; x++ {
			if !testkit.Near(testkit.PixelAt(tt, 400, x, y), v.Get()) {
				ink++
			}
		}
	}
	if ink == 0 {
		t.Error("custom chip shows no check")
	}
}

func TestColorPickerPresetsFitNinePerRow(t *testing.T) {
	v := ui.NewSignal(s.RGB(22, 119, 255))
	var colors []s.Color
	for i := range 9 {
		colors = append(colors, s.RGB(uint8(i*20), 0, 0))
	}
	tt := pickerTester(t, v, ColorPickerProps{Presets: colors})
	openPicker(t, tt)
	first := role(t, tt, ui.RoleButton, formatHex(colors[0]))
	last := role(t, tt, ui.RoleButton, formatHex(colors[8]))
	if last.Y != first.Y {
		t.Errorf("9th preset at y %v, first at %v: want one row of nine", last.Y, first.Y)
	}
}

func TestColorPickerCompareShowsBothColors(t *testing.T) {
	v := ui.NewSignal(s.RGB(22, 119, 255))
	tt := pickerTester(t, v, ColorPickerProps{})
	openPicker(t, tt)
	area := role(t, tt, ui.RoleSlider, "Saturation and brightness")
	tt.ClickAt(ui.Point{X: area.X + 1, Y: area.Y + area.H - 1})
	tt.Frame()
	r := role(t, tt, ui.RoleButton, "Restore")
	if got := testkit.PixelAt(tt, 400, r.X+r.W/2, r.Y+r.H/2); !testkit.Near(got, s.RGB(22, 119, 255)) {
		t.Errorf("restore half %+v, want the color the picker opened with", got)
	}
	if got := testkit.PixelAt(tt, 400, r.X+r.W/2, r.Y+r.H+r.H/2); !testkit.Near(got, v.Get()) {
		t.Errorf("current half %+v, want %+v", got, v.Get())
	}
}

func TestColorPickerThumbShowsPastTheEdge(t *testing.T) {
	v := ui.NewSignal(s.RGB(22, 119, 255))
	tt := pickerTester(t, v, ColorPickerProps{})
	tt.SetDark(true)
	tt.Frame()
	openPicker(t, tt)
	area := role(t, tt, ui.RoleSlider, "Saturation and brightness")
	tt.ClickAt(ui.Point{X: area.X + area.W/2, Y: area.Y})
	tt.Frame()
	if got := testkit.PixelAt(tt, 400, area.X+area.W/2, area.Y-6); got.R < 240 || got.G < 240 || got.B < 240 {
		t.Errorf("above the top edge, over the thumb's white ring: %+v", got)
	}
}

func TestColorPickerFieldAndChipTriggers(t *testing.T) {
	v := ui.NewSignal(s.RGB(22, 119, 255))
	tt := pickerTester(t, v, ColorPickerProps{Trigger: ColorTriggerField})
	b := role(t, tt, ui.RoleButton, "Accent")
	if b.H != 32 {
		t.Errorf("field trigger height %v, want 32", b.H)
	}
	if !tt.HasText("#1677FF") {
		t.Fatalf("texts %q, want the hex in the trigger", tt.Texts())
	}
	openPicker(t, tt)
	role(t, tt, ui.RoleSlider, "Saturation and brightness")

	v = ui.NewSignal(s.RGB(22, 119, 255))
	tt = pickerTester(t, v, ColorPickerProps{Trigger: ColorTriggerChip})
	b = role(t, tt, ui.RoleButton, "Accent")
	if b.H != 32 || b.W < 60 {
		t.Errorf("chip trigger %vx%v, want 32 tall around its hex", b.W, b.H)
	}
	if !tt.HasText("#1677FF") {
		t.Errorf("texts %q, want the hex in the chip", tt.Texts())
	}
}

func TestColorSwatchesSquareTranslucent(t *testing.T) {
	clear := s.RGBA(0, 0, 0, 0)
	v := ui.NewSignal(clear)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ColorSwatches(v, ColorSwatchesProps{Colors: []ColorSwatch{{Color: clear, Title: "None"}}, Square: true})
		})
	}, 300, 100)
	b := role(t, tt, ui.RoleRadio, "None")
	if b.W != 24 || b.H != 24 {
		t.Errorf("square swatch %vx%v, want 24", b.W, b.H)
	}
	tk := theme.Light()
	if got := testkit.PixelAt(tt, 300, b.X+6, b.Y+6); !testkit.Near(got, testkit.Over(tk.BgContainer, tk.FillSecondary)) {
		t.Errorf("checker cell %+v, want FillSecondary over BgContainer", got)
	}
	if got := testkit.PixelAt(tt, 300, b.X+14, b.Y+4); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("other checker cell %+v, want BgContainer", got)
	}
}
