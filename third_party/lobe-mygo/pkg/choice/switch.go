package choice

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/rtl"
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
	w, h, thumb, checkedX, pressedWidth float32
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
	m := switchMetrics{36, 22, 18, 14, 22}
	if p.Size == theme.Small {
		m = switchMetrics{28, 16, 12, 12, 16}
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
		s.Disabled(s.Cursor(s.CursorNotAllowed)),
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

	// The thumb's travel is a progress from 0 (off) to 1 (on), independent of
	// the reading direction. A direction flip only changes the sign the
	// progress is read with, so the first frame after the flip paints the
	// thumb at the other end of the pill: animating the signed offset across
	// a flip would start it at the edge it just left, past the pill's border.
	onProgress := ui.AnimateTo(func() float32 {
		if on.Get() {
			return 1
		}
		return 0
	}, motion.SwitchThumb)
	targetW := func() float32 {
		if pressed.Get() {
			return m.pressedWidth
		}
		return m.thumb
	}
	// The width is animated here, not by a transition, so that the offset
	// below reads the width being painted. The pressed width's own spring
	// settles apart from the press's progress, and an offset taken from the
	// progress would carry the wider thumb past the pill's inset between
	// the two: the edge that stays put has to be read off the width itself.
	width := ui.AnimateTo(targetW, motion.SwitchThumb)

	track.Children(func() {
		dir := rtl.Track()
		ui.Box().Style(
			s.Height(m.thumb),
			s.Radius(m.thumb/2),
			s.Width(width.Get),
			s.X(func() float32 {
				// Checked, the thumb rests at its end of the track; pressed, it
				// pulls in as it widens so that edge of the pill holds still:
				// it grows into the track by however much wider it got.
				x := m.checkedX - (width.Get() - m.thumb)
				if dir.Get() {
					// The thumb starts at the right in a right-to-left row: checked, it moves left.
					x = -x
				}
				return onProgress.Get() * x
			}),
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
