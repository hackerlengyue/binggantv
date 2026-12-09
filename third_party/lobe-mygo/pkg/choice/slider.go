package choice

import (
	"math"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/rtl"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type SliderProps struct {
	// Min and Max bound the value: 0 to 100 when both are zero.
	Min, Max float64
	// Step snaps the value to Min and its multiples from it; 0 moves freely by a hundredth.
	Step float64
	// Disabled grays the slider out and keeps it from moving.
	Disabled bool
	// DisabledWhen, when non-nil, dynamically disables the slider in place of Disabled.
	DisabledWhen func() bool
}

const (
	thumbW = 8
	thumbH = 16
)

var thumbRing = ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut}

// Slider sets *value between p.Min and p.Max by dragging or clicking along its track, or with the
// arrows, Home and End while it has the focus. Attach .OnChange to hear the user's own changes,
// not the app's.
func Slider(value *ui.Signal[float64], p SliderProps) ui.Element {
	lo, hi := p.Min, p.Max
	if lo == 0 && hi == 0 {
		hi = 100
	}
	var sl ui.Element
	if p.Step > 0 {
		sl = ui.SliderBase(value, lo, hi, ui.SliderOptions{Step: p.Step})
	} else {
		sl = ui.SliderBase(value, lo, hi)
	}
	tokens := theme.TokensReader()
	sl.Style(
		s.Height(20),
		s.PaddingX(thumbW/2),
		s.Width(s.Fill),
		s.Cursor(s.CursorPointer),
		s.Disabled(s.Cursor(s.CursorNotAllowed)),
	).DimDisabled(false)
	if p.DisabledWhen != nil {
		sl.Disabled(p.DisabledWhen)
	} else if p.Disabled {
		sl.Disabled(true)
	}
	var dir *ui.Signal[bool]
	sl.Children(func() { dir = rtl.Track() })

	hovered, pressed := ui.NewSignal(false), ui.NewSignal(false)
	sl.OnHover(hovered.Set)
	sl.OnPress(pressed.Set)
	disabledProp := func() bool {
		if p.DisabledWhen != nil {
			return p.DisabledWhen()
		}
		return p.Disabled
	}
	ring := ui.AnimateTo(func() float32 {
		if !disabledProp() && (hovered.Get() || pressed.Get()) {
			return 1
		}
		return 0
	}, thumbRing)

	// The track, fill and thumb are painted from *value, so repaint as it moves: the slider's own
	// drag and keys write the same signal the app holds.
	ui.Effect(func() {
		value.Get()
		ring.Get()
		dir.Get()
		_ = tokens.Get()
		sl.Repaint()
	})

	frac := func() float32 {
		if hi <= lo {
			return 0
		}
		return float32(math.Min(math.Max((value.Peek()-lo)/(hi-lo), 0), 1))
	}

	sl.Draw(func(pt *ui.Painter, r ui.Rect) {
		tk := tokens.Peek()
		disabled := pt.Disabled()
		fill := tk.Primary
		if disabled {
			fill = tk.TextQuaternary
		}
		track, ringColor, gap := tk.FillSecondary, tk.PrimaryBorder, tk.BgContainer

		x0, w := r.X+thumbW/2, r.W-thumbW
		cy := r.Y + r.H/2
		x := x0 + w*frac()
		rightToLeft := dir.Peek()
		if rightToLeft {
			// SliderBase reads right to left: the value fills from the right, as it is set from
			// there.
			x = x0 + w*(1-frac())
		}
		pt.Fill(ui.Rect{X: x0, Y: cy - 2, W: w, H: 4}, track, 2)
		if rightToLeft {
			pt.Fill(ui.Rect{X: x, Y: cy - 2, W: x0 + w - x, H: 4}, fill, 2)
		} else {
			pt.Fill(ui.Rect{X: x0, Y: cy - 2, W: x - x0, H: 4}, fill, 2)
		}
		thumb := ui.Rect{X: x - thumbW/2, Y: cy - thumbH/2, W: thumbW, H: thumbH}
		if ring := ring.Peek(); ring > 0 && !disabled {
			o := 2 * ring
			pt.Fill(ui.Rect{X: thumb.X - o, Y: thumb.Y - o, W: thumb.W + 2*o, H: thumb.H + 2*o}, ringColor, thumbW/2+o)
		} else {
			pt.Fill(ui.Rect{X: thumb.X - 1, Y: thumb.Y - 1, W: thumb.W + 2, H: thumb.H + 2}, gap, thumbW/2+1)
		}
		pt.Fill(thumb, fill, thumbW/2)
	})
	return sl
}
