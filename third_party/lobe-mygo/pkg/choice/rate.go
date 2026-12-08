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

type RateProps struct {
	// Count is how many stars show: 5 when zero.
	Count int
	// AllowHalf lets a click on a star's left half choose half of it.
	AllowHalf bool
	// Size is a star's size in DIPs: 20 when zero. The stars are half of it apart.
	Size float32
	// Character replaces the star.
	Character *ui.SVG
	// Color fills the chosen stars: the warning color when unset.
	Color s.Color
	// Disabled shows the rating without letting it change.
	Disabled bool
}

var (
	starGlyph = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="currentColor" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M11.525 2.295a.53.53 0 0 1 .95 0l2.31 4.679a2.123 2.123 0 0 0 1.595 1.16l5.166.756a.53.53 0 0 1 .294.904l-3.736 3.638a2.123 2.123 0 0 0-.611 1.878l.882 5.14a.53.53 0 0 1-.771.56l-4.618-2.428a2.122 2.122 0 0 0-1.973 0L6.396 21.01a.53.53 0 0 1-.77-.56l.881-5.139a2.122 2.122 0 0 0-.611-1.879L2.16 9.795a.53.53 0 0 1 .294-.906l5.165-.755a2.122 2.122 0 0 0 1.597-1.16z"/></svg>`))
	starHover = ui.Animate(&ui.Transition{
		Animation: ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.CSSEase},
		Pose:      true,
	})
)

// Rate shows a rating of *value out of p.Count stars, which a click on a star sets and the
// pointer previews; the arrows, Home and End move it while it has the focus.
func Rate(value *ui.Signal[float64], p RateProps) ui.Element {
	count := p.Count
	if count <= 0 {
		count = 5
	}
	size := p.Size
	if size <= 0 {
		size = 20
	}
	gap := size / 2
	step := 1.0
	if p.AllowHalf {
		step = 0.5
	}
	glyph := p.Character
	if glyph == nil {
		glyph = starGlyph
	}
	starColor := func(tk *theme.Tokens) s.Color {
		if p.Color.IsSet() {
			return p.Color
		}
		return tk.Warning
	}
	clamp := func(v float64) float64 {
		return math.Min(math.Max(math.Round(v/step)*step, 0), float64(count))
	}
	at := func(x float32) float64 {
		i := min(int(x/(size+gap)), count-1)
		v := float64(i + 1)
		if p.AllowHalf && x-float32(i)*(size+gap) < size/2 {
			v -= 0.5
		}
		return v
	}

	root := ui.ButtonBase()
	root.Role(ui.RoleSlider)
	root.Style(
		s.Direction(s.Horizontal),
		s.Gap(gap),
		s.Align(s.Center),
		s.NoShrink(true),
		s.AlignSelf(s.Start),
	)
	if p.Disabled {
		root.Disabled(true).Style(s.Cursor(s.CursorNotAllowed), s.Opacity(0.5))
	} else {
		root.Style(s.Cursor(s.CursorPointer))
	}
	root.Range(0, float64(count), func() float64 { return value.Get() }).Step(step)

	hoverX := ui.NewSignal(float32(-1))
	over := ui.NewSignal(false)
	root.OnHover(over.Set)
	root.OnPointerMove(func(x, _ float32) { hoverX.Set(x) })
	rootSize := root.Size()
	var dir *ui.Signal[bool]
	// logicalX turns the pointer's x into the x the stars read it at: right to left, the row runs
	// from the right, and the first star is the rightmost.
	logicalX := func(x float32, rightToLeft bool) float32 {
		if x < 0 {
			return x
		}
		if rightToLeft {
			return rootSize.Peek().Width - x
		}
		return x
	}
	along := func(delta float64) float64 {
		if dir.Peek() {
			// The arrows point along the line: left raises the value, as the slider's do.
			delta = -delta
		}
		return value.Peek() + delta
	}
	if !p.Disabled {
		pressed := false
		root.OnPointer(func(ev ui.PointerEvent) {
			if ev.Button != 0 {
				return
			}
			switch ev.Kind {
			case ui.PointerPress:
				pressed = true
			case ui.PointerCancel:
				pressed = false
			case ui.PointerRelease:
				if !pressed {
					return
				}
				pressed = false
				sz := rootSize.Peek()
				if ev.X >= 0 && ev.Y >= 0 && ev.X <= sz.Width && ev.Y <= sz.Height {
					value.Set(at(logicalX(ev.X, dir.Peek())))
				}
			}
		})
		for _, k := range []struct {
			key ui.Key
			to  func() float64
		}{
			{ui.KeyRight, func() float64 { return along(step) }}, {ui.KeyUp, func() float64 { return value.Peek() + step }},
			{ui.KeyLeft, func() float64 { return along(-step) }}, {ui.KeyDown, func() float64 { return value.Peek() - step }},
			{ui.KeyHome, func() float64 { return 0 }}, {ui.KeyEnd, func() float64 { return float64(count) }},
		} {
			k := k
			root.OnShortcut(0, k.key, func() { value.Set(clamp(k.to())) })
		}
	}

	hoveredAt := func() int {
		if p.Disabled || !over.Get() {
			return -1
		}
		return min(int(logicalX(hoverX.Get(), dir.Get())/(size+gap)), count-1)
	}
	shown := func() float64 {
		if p.Disabled || !over.Get() {
			return value.Get()
		}
		return at(logicalX(hoverX.Get(), dir.Get()))
	}

	root.Children(func() {
		dir = rtl.Track()
		for i := range count {
			fill := func() float32 {
				return float32(math.Min(math.Max(shown()-float64(i), 0), 1))
			}
			star := ui.Box().Style(
				s.Width(size),
				s.Height(size),
				s.NoShrink(true),
				s.Scale(func() float32 {
					if hoveredAt() == i {
						return 1.1
					}
					return 1
				}),
				starHover,
			)
			star.Children(func() {
				ui.Icon(glyph).Style(
					s.FontSize(size),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
					s.Opacity(0.12),
					s.Position(s.Absolute),
					s.InsetStart(0), s.Top(0),
				)
				ui.Box().Style(
					s.Position(s.Absolute),
					s.InsetStart(0), s.Top(0),
					s.Height(size),
					s.Width(func() float32 { return size * fill() }),
					s.Overflow(s.Clip),
				).Children(func() {
					ui.Icon(glyph).Style(
						s.FontSize(size),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(starColor(tk)) }),
						s.Position(s.Absolute),
						s.InsetStart(0), s.Top(0),
					)
				})
			})
		}
	})
	return root
}
