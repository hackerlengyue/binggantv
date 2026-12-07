package choice

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

var (
	dotIn  = ui.Animation{Duration: 200 * time.Millisecond, Ease: motion.EaseOut}
	dotOut = ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.ExitEase}
)

type RadioProps struct {
	// Size is the circle's diameter in DIPs; 0 is 16.
	Size float32
	// Disabled dims the radio and keeps it from being chosen.
	Disabled bool
}

type RadioGroupProps struct {
	// Vertical stacks the radios; they sit in a wrapping row otherwise.
	Vertical bool
	// Gap is the space between the radios: 12 DIPs when zero.
	Gap float32
}

// Radio shows a radio button choosing value into selected, with a label. Build radios of one
// choice in a RadioGroup, where the arrows move between them.
func Radio[T comparable, L ui.StringValue](selected *ui.Signal[T], value T, label L, p RadioProps) ui.Element {
	size := p.Size
	if size <= 0 {
		size = 16
	}
	read := textReader(label)
	checked := func() bool { return selected.Get() == value }

	row := ui.RadioBase(selected, value)
	row.Style(
		s.Gap(float32(int(size/2))),
		s.Align(s.Center),
		s.Cursor(s.CursorPointer),
	).Unselectable().Group()
	if p.Disabled {
		row.Disabled(true).Style(s.Cursor(s.CursorNotAllowed))
	}

	start := float32(0)
	if selected.Peek() == value {
		start = 1
	}
	dot := ui.NewAnimated(start, dotIn)
	ui.Watch(checked, func(on, _ bool) {
		if on {
			dot.Animate(1, dotIn)
		} else {
			dot.Animate(0, dotOut)
		}
	})

	dotSize := float32(int(size*0.375 + 0.5))

	row.Children(func() {
		circle := ui.Box().Style(
			s.Width(size),
			s.Height(size),
			s.Radius(size/2),
			s.BorderWidth(1),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.NoShrink(true),
			checkboxTransition,
			theme.Style(func(tk *theme.Tokens) s.Attr {
				switch {
				case p.Disabled:
					return s.Of(
						s.BorderColor(tk.Fill),
						s.Background(tk.Fill),
						s.Opacity(0.25),
					)
				case checked():
					return s.Of(
						s.BorderColor(tk.Primary),
						s.Background(tk.Primary),
					)
				}
				return s.Of(
					s.BorderColor(tk.BorderSecondary),
					s.Background(tk.BgContainer),
					s.GroupHover(s.BorderColor(tk.Border)),
				)
			}),
		)
		circle.Children(func() {
			ui.Box().Style(
				s.Width(dotSize),
				s.Height(dotSize),
				s.Radius(dotSize/2),
				s.Scale(func() float32 { return dot.Get() }),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.PrimaryForeground) }),
			)
		})
		showText(label, read)
	})
	return row
}

// RadioGroup holds the radios fn builds as one choice: Tab stops at the chosen one and the arrows
// choose among them.
func RadioGroup(p RadioGroupProps, fn func()) ui.Element {
	gap := p.Gap
	if gap == 0 {
		gap = 12
	}
	g := ui.RadioGroup(fn)
	g.Style(s.Gap(gap))
	if !p.Vertical {
		g.Style(s.Direction(s.Horizontal), s.Wrap(true), s.Align(s.Center))
	}
	return g
}
