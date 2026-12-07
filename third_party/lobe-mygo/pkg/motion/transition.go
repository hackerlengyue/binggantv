package motion

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Side is where a panel comes from and goes to, as Drawer, Toast and Toward take it.
type Side int

const (
	Bottom Side = iota
	Top
	Left
	Right
)

// Motion is where an element appears from, or where one going goes, from its
// place in the layout, as Lobe UI's Motion does: an opacity of 0 is
// transparent, and a scale of 0 keeps the size, as MyGo's former ui.Motion
// took them.
type Motion struct {
	X, Y               float32
	XPercent, YPercent float32
	Opacity            float32
	Scale              float32
	Collapse           bool
}

// Preset is one of Lobe UI's motion presets: how an element enters and
// leaves, and the transition that plays it. Attr gives it to Style:
//
//	ui.Box().Style(s.Background(tk.BgElevated), motion.Popup().Attr())
type Preset struct {
	Animation    ui.Animation
	ExitDuration time.Duration
	ExitEase     ui.Easing
	Enter, Exit  Motion
	Flip         bool
}

// Attr returns the style attributes of the preset: ui.Animate with the
// Transition Lobe UI's presets use (animating every property the former
// ElementTransition did), and the Enter and Exit poses around it.
// For collapsing presets, Preferences.ReduceMotion disables the presence
// animation completely (matching MyGo <1.0, where collapsing entries did not
// fade in place under reduced motion).
func (p Preset) Attr() s.Attr {
	tr := &ui.Transition{
		Animation:    p.Animation,
		ExitDuration: p.ExitDuration,
		ExitEase:     p.ExitEase,
		Flip:         p.Flip,
		Position:     true,
		Size:         true,
		Colors:       true,
		Shadow:       true,
	}
	full := s.Of(ui.Animate(tr), s.Enter(p.Enter.attrs()...), s.Exit(p.Exit.attrs()...))
	if p.Enter.Collapse || p.Exit.Collapse {
		return s.Dynamic(func() s.Attr {
			if ui.Current().Preferences().ReduceMotion {
				return s.Attr{}
			}
			return full
		})
	}
	return full
}

// attrs returns the style attributes of a pose. Opacity == 1 means "keep the
// element's own opacity", so no Opacity override is emitted.
func (m Motion) attrs() []s.Attr {
	attrs := make([]s.Attr, 0, 5)
	if m.X != 0 || m.Y != 0 {
		attrs = append(attrs, s.Translate(m.X, m.Y))
	}
	if m.XPercent != 0 || m.YPercent != 0 {
		attrs = append(attrs, s.TranslatePercent(m.XPercent, m.YPercent))
	}
	if m.Opacity != 1 {
		attrs = append(attrs, s.Opacity(m.Opacity))
	}
	if m.Scale != 0 {
		attrs = append(attrs, s.Scale(m.Scale))
	}
	if m.Collapse {
		attrs = append(attrs, s.Collapse(true))
	}
	return attrs
}

// Popup is Lobe UI's popover and menu arrival: a short fade with a slight
// scale-up from above the anchor.
func Popup() Preset {
	return Preset{
		Animation:    ui.Animation{Duration: 150 * time.Millisecond, Ease: EaseOut},
		ExitDuration: 75 * time.Millisecond,
		ExitEase:     CSSEaseIn,
		Enter:        Motion{Scale: 0.96, Y: -6},
		Exit:         Motion{Scale: 0.96, Y: -6},
		Flip:         true,
	}
}

// Tooltip is Lobe UI's tooltip arrival: a bouncy spring with a smaller
// scale-up, leaving fast.
func Tooltip() Preset {
	return Preset{
		Animation:    Bouncy(280 * time.Millisecond),
		ExitDuration: 100 * time.Millisecond,
		ExitEase:     ExitEase,
		Enter:        Motion{Scale: 0.97, Y: -3},
		Exit:         Motion{Scale: 0.97, Y: -3},
		Flip:         true,
	}
}

// Modal is Lobe UI's dialog arrival: a soft fade with a slight scale-up,
// leaving a little faster.
func Modal() Preset {
	return Preset{
		Animation:    ui.Animation{Duration: 220 * time.Millisecond, Ease: SoftEase},
		ExitDuration: 120 * time.Millisecond,
		ExitEase:     ExitEase,
		Enter:        Motion{Scale: 0.97},
		Exit:         Motion{Scale: 0.98},
	}
}

// Backdrop is Lobe UI's fade of what dims behind a dialog.
func Backdrop() Preset {
	return Preset{
		Animation: ui.Animation{Duration: 180 * time.Millisecond, Ease: SoftEase},
		Enter:     Motion{},
		Exit:      Motion{},
	}
}

// Drawer is Lobe UI's panel sliding in from a side, keeping its opacity.
func Drawer(from Side) Preset {
	offscreen := func() Motion {
		m := Motion{Opacity: 1}
		switch from {
		case Right:
			m.XPercent = 100
		case Left:
			m.XPercent = -100
		case Top:
			m.YPercent = -100
		default:
			m.YPercent = 100
		}
		return m
	}
	return Preset{
		Animation:    ui.Animation{Duration: 300 * time.Millisecond, Ease: SoftEase},
		ExitDuration: 220 * time.Millisecond,
		ExitEase:     ExitEase,
		Enter:        offscreen(),
		Exit:         offscreen(),
	}
}

// Toast is Lobe UI's toast sliding in from the top or the bottom with a fade.
func Toast(from Side) Preset {
	offset := float32(150)
	if from == Top {
		offset = -150
	}
	return Preset{
		Animation: ui.Animation{Duration: 400 * time.Millisecond, Ease: ToastEase},
		Enter:     Motion{YPercent: offset},
		Exit:      Motion{YPercent: offset},
	}
}

// Collapse is Lobe UI's disclosure: an element growing in and collapsing
// out along its parent's direction, with a small offset and a fade.
func Collapse() Preset {
	return Preset{
		Animation: ui.Animation{Duration: 200 * time.Millisecond, Ease: EaseOut},
		Enter:     Motion{Collapse: true, Y: 6},
		Exit:      Motion{Collapse: true, Y: -6},
	}
}

// Toward turns the offset of a preset made for an element below its anchor, as Popup and Tooltip
// are, so that it starts at the anchor from side.
func Toward(p Preset, side Side) Preset {
	turn := func(m Motion) Motion {
		switch side {
		case Top:
			m.Y = -m.Y
		case Right:
			m.X, m.Y = m.Y, 0
		case Left:
			m.X, m.Y = -m.Y, 0
		}
		return m
	}
	p.Enter, p.Exit = turn(p.Enter), turn(p.Exit)
	return p
}
