package field

import (
	"math"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestDatePickerOpensPicksAndClears(t *testing.T) {
	v := ui.NewSignal(time.Time{})
	now := day(2026, time.November, 8)
	tt := testkit.NewTesterWith(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(260)).Children(func() {
			DatePicker(v, DatePickerProps{AllowClear: true}).Label("Due")
		})
	}, 400, 500, ui.TesterOptions{Now: now})
	if !tt.HasText("Select date") {
		t.Fatalf("texts %q, want the placeholder", tt.Texts())
	}
	b := role(t, tt, ui.RoleButton, "Due")
	tt.ClickAt(b.Center())
	tt.Advance(time.Second)
	tt.Frame()
	name := time.Date(now.Year(), now.Month(), 15, 0, 0, 0, 0, time.Local).Format("2006-01-02")
	d := role(t, tt, ui.RoleButton, name)
	tt.ClickAt(d.Center())
	tt.Advance(time.Second)
	tt.Frame()
	if v.Get().Format("2006-01-02") != name {
		t.Fatalf("value %v, want %s", v.Get(), name)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Today"); ok {
		t.Error("the calendar stays open after choosing a day")
	}
	if !tt.HasText(name) {
		t.Errorf("trigger shows %q, want %s", tt.Texts(), name)
	}
	c := role(t, tt, ui.RoleButton, "Clear")
	tt.ClickAt(c.Center())
	tt.Frame()
	if !v.Get().IsZero() || !tt.HasText("Select date") {
		t.Errorf("after Clear: value %v texts %q", v.Get(), tt.Texts())
	}
}

func TestDatePickerClearButtonCenteredAndStates(t *testing.T) {
	tk := theme.Light()
	picked := day(2026, time.November, 12)
	for _, tc := range []struct {
		name string
		size theme.Size
	}{
		{"small", theme.Small},
		{"middle", theme.Middle},
		{"large", theme.Large},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := ui.NewSignal(picked)
			tt := testkit.NewTester(t, func() {
				theme.Apply()
				ui.Column().Style(s.Padding(20), s.Width(260)).Children(func() {
					DatePicker(v, DatePickerProps{AllowClear: true, Size: tc.size}).Label("Due")
				})
			}, 400, 200)
			due := role(t, tt, ui.RoleButton, "Due")
			clear := role(t, tt, ui.RoleButton, "Clear")
			fieldCenterY := due.Y + due.H/2
			if d := math.Abs(float64((clear.Y + clear.H/2) - fieldCenterY)); d > 1 {
				t.Fatalf("clear button not vertically centered: clear=%v field=%v delta=%.2f", clear, due, (clear.Y+clear.H/2)-fieldCenterY)
			}
			// Also verify the rendered icon glyph inside the Clear button is vertically centered.
			img := tt.Image()
			scale := float32(img.Bounds().Dx()) / 400
			minY, maxY := img.Bounds().Max.Y, -1
			for py := int(clear.Y * scale); py < int((clear.Y+clear.H)*scale); py++ {
				for px := int(clear.X * scale); px < int((clear.X+clear.W)*scale); px++ {
					p := img.RGBAAt(px, py)
					if !testkit.Near(s.RGB(p.R, p.G, p.B), tk.BgContainer) {
						if py < minY {
							minY = py
						}
						if py > maxY {
							maxY = py
						}
					}
				}
			}
			if maxY < minY {
				t.Fatalf("no clear icon ink rendered inside %v", clear)
			}
			glyphCenterY := (float32(minY) + float32(maxY) + 1) / (2 * scale)
			if d := math.Abs(float64(glyphCenterY - fieldCenterY)); d > 1 {
				t.Fatalf("clear icon glyph not vertically centered: glyphCenterY=%.2f fieldCenterY=%.2f delta=%.2f", glyphCenterY, fieldCenterY, glyphCenterY-fieldCenterY)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		value    time.Time
		disabled bool
	}{
		{"empty", time.Time{}, false},
		{"disabled", picked, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := ui.NewSignal(tc.value)
			tt := testkit.NewTester(t, func() {
				theme.Apply()
				ui.Column().Style(s.Padding(20), s.Width(260)).Children(func() {
					DatePicker(v, DatePickerProps{AllowClear: true, Disabled: tc.disabled}).Label("Due")
				})
			}, 400, 200)
			if _, ok := tt.AccessByRole(ui.RoleButton, "Clear"); ok {
				t.Fatalf("%s DatePicker must not render a Clear button", tc.name)
			}
		})
	}
}

func TestDatePickerRightToLeftPutsClearAtTheEnd(t *testing.T) {
	v := ui.NewSignal(day(2026, time.November, 12))
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(260)).Children(func() {
			DatePicker(v, DatePickerProps{AllowClear: true}).Label("Due")
		})
	}, 400, 200)
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(time.Second)
	due := role(t, tt, ui.RoleButton, "Due")
	clear := role(t, tt, ui.RoleButton, "Clear")
	if clear.X+clear.W/2 > due.X+due.W/2 {
		t.Fatalf("Clear %v is not at the end %v right to left", clear, due)
	}
	tt.ClickAt(clear.Center())
	tt.Frame()
	if !v.Get().IsZero() {
		t.Errorf("value %v after Clear right to left", v.Get())
	}
}
