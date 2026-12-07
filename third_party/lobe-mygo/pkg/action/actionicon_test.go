package action

import (
	"math"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

var (
	solidGlyph = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><rect width="24" height="24" fill="currentColor"/></svg>`))
	emptyGlyph = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"></svg>`))
)

type actionIconHarness struct {
	t       *testing.T
	tt      *ui.Tester
	name    string
	clicked bool
}

func newActionIconHarness(t *testing.T, p ActionIconProps) *actionIconHarness {
	h := &actionIconHarness{t: t}
	if p.Title == "" && p.TitleText == nil {
		p.Title = "Settings"
	}
	name := p.Title
	if p.TitleText != nil {
		name = p.TitleText()
	}
	h.tt = testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Align(s.Center),
			s.Justify(s.Center),
		).Children(func() {
			ActionIcon(solidGlyph, p).OnClick(func() { h.clicked = true })
		})
	}, 200, 200)
	h.name = name
	return h
}

func (h *actionIconHarness) bounds() ui.Rect {
	h.t.Helper()
	info, ok := h.tt.AccessByRole(ui.RoleButton, h.name)
	if !ok {
		h.t.Fatalf("no button named %s", h.name)
	}
	return info.Bounds
}

func (h *actionIconHarness) pixel(x, y float32) s.Color {
	return testkit.PixelAt(h.tt, 200, x, y)
}

func (h *actionIconHarness) surface() s.Color {
	b := h.bounds()
	return h.pixel(b.X+2, b.Y+b.H/2)
}

func (h *actionIconHarness) glyph() s.Color {
	b := h.bounds()
	return h.pixel(b.X+b.W/2, b.Y+b.H/2)
}

func TestActionIconSizes(t *testing.T) {
	for _, c := range []struct {
		size theme.Size
		want float32
	}{{theme.Small, 24}, {theme.Middle, 36}, {theme.Large, 44}} {
		b := newActionIconHarness(t, ActionIconProps{Size: c.size}).bounds()
		if b.W != c.want || b.H != c.want {
			t.Errorf("size %v = %vx%v, want %v", c.size, b.W, b.H, c.want)
		}
	}
}

func TestActionIconGlyphColorFollowsState(t *testing.T) {
	tk := theme.Light()
	h := newActionIconHarness(t, ActionIconProps{})
	if got := h.glyph(); !testkit.Near(got, tk.TextTertiary) {
		t.Errorf("rest glyph = %+v, want TextTertiary %+v", got, tk.TextTertiary)
	}
	b := h.bounds()
	h.tt.MoveTo(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	h.tt.Advance(time.Second)
	if got := h.glyph(); !testkit.Near(got, tk.TextSecondary) {
		t.Errorf("hover glyph = %+v, want TextSecondary %+v", got, tk.TextSecondary)
	}
	if got, want := h.surface(), testkit.Over(tk.BgLayout, tk.FillSecondary); !testkit.Near(got, want) {
		t.Errorf("hover surface = %+v, want FillSecondary over BgLayout %+v", got, want)
	}
}

func TestActionIconDangerGlyph(t *testing.T) {
	tk := theme.Light()
	h := newActionIconHarness(t, ActionIconProps{Danger: true})
	if got, want := h.glyph(), testkit.Over(tk.BgLayout, tk.Error.Alpha(0.66)); !testkit.Near(got, want) {
		t.Errorf("danger glyph = %+v, want Error 66%% over BgLayout %+v", got, want)
	}
}

func TestActionIconFilledAndActiveSurfaces(t *testing.T) {
	tk := theme.Light()
	if got, want := newActionIconHarness(t, ActionIconProps{Variant: ActionIconFilled}).surface(), testkit.Over(tk.BgLayout, tk.FillTertiary); !testkit.Near(got, want) {
		t.Errorf("filled surface = %+v, want %+v", got, want)
	}
	if got, want := newActionIconHarness(t, ActionIconProps{Active: true}).surface(), testkit.Over(tk.BgLayout, tk.FillSecondary); !testkit.Near(got, want) {
		t.Errorf("active surface = %+v, want %+v", got, want)
	}
}

func TestActionIconActiveWhenFollows(t *testing.T) {
	tk := theme.Light()
	active := ui.NewSignal(false)
	h := newActionIconHarness(t, ActionIconProps{ActiveWhen: active.Get})
	if got := h.surface(); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("inactive surface = %+v, want BgLayout %+v", got, tk.BgLayout)
	}
	active.Set(true)
	h.tt.Advance(time.Second)
	if got, want := h.surface(), testkit.Over(tk.BgLayout, tk.FillSecondary); !testkit.Near(got, want) {
		t.Errorf("active surface = %+v, want FillSecondary over BgLayout %+v", got, want)
	}
}

func TestActionIconClicks(t *testing.T) {
	h := newActionIconHarness(t, ActionIconProps{})
	b := h.bounds()
	h.tt.ClickAt(ui.Point{X: b.X + b.W/2, Y: b.Y + b.H/2})
	if !h.clicked {
		t.Error("OnClick did not report the click")
	}
}

func TestActionIconTitleShowsTheLobeTooltip(t *testing.T) {
	tk := theme.Light()
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ActionIcon(solidGlyph, ActionIconProps{Title: "Copy"})
	}), 300, 200)
	tt.MoveTo(ui.Point{X: 150, Y: 100})
	tt.Advance(time.Second)
	if got := testkit.PixelAt(tt, 300, 150, 100-18-6-1.5); !testkit.Near(got, tk.BgElevated) {
		t.Errorf("tooltip surface above the icon %+v, want BgElevated %+v", got, tk.BgElevated)
	}
}

func TestActionIconTitleTextOverridesTitle(t *testing.T) {
	title := ui.NewSignal("Settings")
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ActionIcon(solidGlyph, ActionIconProps{Title: "Static", TitleText: title.Get})
	}), 200, 200)
	if _, ok := tt.AccessByRole(ui.RoleButton, "Settings"); !ok {
		t.Fatalf("TitleText did not override Title: %q", tt.Texts())
	}
	title.Set("General")
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleButton, "General"); !ok {
		t.Errorf("title did not follow its signal: %q", tt.Texts())
	}
}

func TestActionIconIconSourceFollows(t *testing.T) {
	tk := theme.Light()
	icon := ui.NewSignal(solidGlyph)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ActionIcon(solidGlyph, ActionIconProps{Title: "Glyph", IconSource: icon.Get})
	}), 200, 200)
	info, ok := tt.AccessByRole(ui.RoleButton, "Glyph")
	if !ok {
		t.Fatal("no Glyph button")
	}
	center := ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2}
	if got := testkit.PixelAt(tt, 200, center.X, center.Y); !testkit.Near(got, tk.TextTertiary) {
		t.Errorf("glyph pixel = %+v, want TextTertiary %+v", got, tk.TextTertiary)
	}
	icon.Set(emptyGlyph)
	tt.Frame()
	tt.Advance(time.Second)
	if got := testkit.PixelAt(tt, 200, center.X, center.Y); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("glyph did not follow IconSource: pixel %+v, want BgLayout %+v", got, tk.BgLayout)
	}
}

func TestActionIconCustomSizes(t *testing.T) {
	for _, c := range []struct {
		name       string
		p          ActionIconProps
		box, glyph float32
	}{
		{"glyph only", ActionIconProps{GlyphSize: 16}, 28.8, 16},
		{"block and glyph", ActionIconProps{BlockSize: 28, GlyphSize: 16}, 28, 16},
	} {
		h := newActionIconHarness(t, c.p)
		b := h.bounds()
		if math.Abs(float64(b.W-c.box)) > 0.01 || math.Abs(float64(b.H-c.box)) > 0.01 {
			t.Errorf("%s: box %vx%v, want %v", c.name, b.W, b.H, c.box)
		}
		mid := b.Y + b.H/2
		left, right := float32(-1), float32(-1)
		for x := b.X; x < b.X+b.W; x += 0.25 {
			if px := h.pixel(x, mid); px.R < 200 {
				if left < 0 {
					left = x
				}
				right = x
			}
		}
		if w := right - left; w < c.glyph-1.5 || w > c.glyph+0.5 {
			t.Errorf("%s: glyph %v wide, want %v", c.name, w, c.glyph)
		}
	}
}

func TestActionIconKeepsScopedThemeAcrossActiveWhenToggles(t *testing.T) {
	light, dark := *theme.Light(), *theme.Dark()
	light.FillSecondary = s.Hex("#e02424")
	scopedCfg := theme.NewConfig(light, dark)
	active := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.Themed(scopedCfg.Theme(false)).Style(s.Padding(12)).Children(func() {
			ActionIcon(solidGlyph, ActionIconProps{Title: "Pin", ActiveWhen: active.Get})
		})
	}), 240, 160)
	tt.Advance(time.Second)
	info, ok := tt.AccessByRole(ui.RoleButton, "Pin")
	if !ok {
		t.Fatal("Pin button not found")
	}
	sample := func() s.Color {
		return testkit.PixelAt(tt, 240, info.Bounds.X+3, info.Bounds.Y+3)
	}
	wantRed := testkit.Over(light.BgContainer, light.FillSecondary)
	if got := sample(); !testkit.Near(got, wantRed) {
		t.Fatalf("initial active color = %+v, want scoped red %+v", got, wantRed)
	}
	active.Set(false)
	tt.Advance(time.Second)
	active.Set(true)
	tt.Advance(time.Second)
	if got := sample(); !testkit.Near(got, wantRed) {
		t.Fatalf("re-activated color = %+v, want scoped red %+v", got, wantRed)
	}
}
