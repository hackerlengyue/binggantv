package choice

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type SwitchProps struct {
	// Size is theme.Middle (36 by 22 DIPs) or theme.Small (28 by 16).
	Size theme.Size
	// Label names the switch to assistive technology.
	Label string
	// LabelText supplies the name in place of Label, following what it reads.
	LabelText func() string
}

type switchMetrics struct {
	w, h, thumb, checkedX, pressedCheckedX, pressedWidth float32
}

var switchTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 200 * time.Millisecond, Ease: motion.EaseOut},
	Colors:    true,
	Shadow:    true,
})

// Switch shows *on as a track with a knob that slides across it, turning on and off when clicked,
// or with Space or Enter while it has the focus. Label or LabelText names it to assistive
// technology. Attach .OnChange to hear the user's own changes, not the app's.
func Switch(on *ui.Signal[bool], p SwitchProps) ui.Element {
	m := switchMetrics{36, 22, 18, 14, 10, 22}
	if p.Size == theme.Small {
		m = switchMetrics{28, 16, 12, 12, 8, 16}
	}

	track := ui.SwitchBase(on)
	if p.LabelText != nil {
		track.Label(p.LabelText)
	} else if p.Label != "" {
		track.Label(p.Label)
	}
	track.Style(
		s.Width(m.w),
		s.Height(m.h),
		s.Padding(2),
		s.Radius(100),
		s.Cursor(s.CursorPointer),
		switchTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			if on.Get() {
				return s.Of(
					s.Background(tk.Primary),
					s.Hover(s.Background(tk.PrimaryHover)),
					s.Shadow(s.BoxShadow{Y: 1.5, Blur: 3, Color: s.RGBA(0, 0, 0, 0.18), Inset: true}),
				)
			}
			return s.Of(
				s.Background(tk.FillSecondary),
				s.Hover(s.Background(tk.Fill)),
				s.Shadow(s.BoxShadow{Y: 1.5, Blur: 2, Color: s.RGBA(0, 0, 0, 0.08), Inset: true}),
			)
		}),
	)

	pressed := ui.NewSignal(false)
	track.OnPress(pressed.Set)

	targetX, targetW := func() float32 {
		if on.Get() {
			if pressed.Get() {
				return m.pressedCheckedX
			}
			return m.checkedX
		}
		return 0
	}, func() float32 {
		if pressed.Get() {
			return m.pressedWidth
		}
		return m.thumb
	}

	track.Children(func() {
		ui.Box().Style(
			s.Height(m.thumb),
			s.Radius(m.thumb/2),
			s.Width(targetW),
			s.X(targetX),
			ui.Animate(&ui.Transition{Animation: motion.SwitchThumb, Width: true, Pose: true}),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Background(tk.BgContainer),
					s.Shadow(
						s.BoxShadow{Spread: 0.5, Color: s.RGBA(0, 0, 0, 0.04)},
						s.BoxShadow{Y: 1, Blur: 1, Color: s.RGBA(0, 0, 0, 0.06)},
						s.BoxShadow{Y: 3, Blur: 8, Color: s.RGBA(0, 30, 80, 0.16)},
					),
				)
			}),
		)
	})
	return track
}
