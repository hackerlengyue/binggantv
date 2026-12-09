package feedback

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// Placement is the edge of the window a Drawer slides in from.
type Placement int

const (
	Right Placement = iota
	Left
	Top
	Bottom
)

type DrawerProps struct {
	// Placement is the edge the drawer slides in from.
	Placement Placement
	// Title shows in the header.
	Title string
	// Size is the drawer's width, or height at Top and Bottom: 378 DIPs when zero.
	Size float32
	// NoCloseButton hides the header's close button; Escape and the backdrop still close it.
	NoCloseButton bool
	// Footer, if set, builds a row of actions along the bottom, aligned to the end.
	Footer func()
}

// Drawer slides a panel in from an edge of the window over a dimmed backdrop while open is true.
// The close button, Escape and a click on the backdrop set open to false.
func Drawer(open *ui.Signal[bool], p DrawerProps, content func()) {
	if open == nil {
		return
	}
	size := p.Size
	if size == 0 {
		size = 378
	}
	d := motion.Drawer(p.Placement.side())
	in := d.Animation
	out := ui.Animation{Duration: d.ExitDuration, Ease: d.ExitEase}
	// Where the panel waits off the edge: the way it comes in and goes out.
	awayX, awayY := float32(100), float32(0)
	switch p.Placement {
	case Left:
		awayX = -100
	case Top:
		awayX, awayY = 0, -100
	case Bottom:
		awayX, awayY = 0, 100
	}

	ui.DialogBase(open, func(backdrop, panel ui.Element) {
		// The backdrop fades its own mask rather than the layer's opacity:
		// the drawer keeps its own opacity while it slides out.
		backdrop.Style(
			s.Padding(0),
			ui.Animate(&ui.Transition{Animation: in, ExitDuration: out.Duration, ExitEase: out.Ease, Colors: true}),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Background(tk.BgMask),
					// Opacity(1) takes away the fade DialogBase adds to the
					// backdrop with the panel's Exit, which would fade the
					// drawer with it.
					s.Enter(s.Background(tk.BgMask.Alpha(0)), s.Opacity(1)),
					s.Exit(s.Background(tk.BgMask.Alpha(0)), s.Opacity(1)),
				)
			}),
		)
		switch p.Placement {
		case Left:
			backdrop.Style(s.Direction(s.Horizontal), s.Justify(s.Start), s.Align(s.Stretch))
			panel.Style(s.Width(size), s.Height(s.Fill))
		case Top:
			backdrop.Style(s.Direction(s.Vertical), s.Justify(s.Start), s.Align(s.Stretch))
			panel.Style(s.Height(size), s.Width(s.Fill))
		case Bottom:
			backdrop.Style(s.Direction(s.Vertical), s.Justify(s.End), s.Align(s.Stretch))
			panel.Style(s.Height(size), s.Width(s.Fill))
		default:
			backdrop.Style(s.Direction(s.Horizontal), s.Justify(s.End), s.Align(s.Stretch))
			panel.Style(s.Width(size), s.Height(s.Fill))
		}
		panel.Style(
			ui.Animate(&ui.Transition{Animation: in, ExitDuration: out.Duration, ExitEase: out.Ease, Pose: true}),
			s.Enter(s.TranslatePercent(awayX, awayY)),
			s.Exit(s.TranslatePercent(awayX, awayY)),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Background(tk.BgContainer),
					s.TextColor(tk.Text),
					s.FontSize(tk.FontSize),
				)
			}),
		)
		if p.Title != "" {
			panel.Label(p.Title)
		}
		theme.Elevate(panel, theme.BoxShadowSecondary)

		panel.Children(func() {
			drawerEdge(p.Placement)
			if p.Title != "" || !p.NoCloseButton {
				ui.Row().Style(s.MinHeight(56), s.Padding(12, 16), s.Gap(8), s.Align(s.Center)).Children(func() {
					ui.Text(p.Title).Style(s.FontSize(17), s.FontWeight(s.Semibold), s.Grow(1))
					if !p.NoCloseButton {
						close := dialogClose(18)
						close.Style(s.Margin(-4, -8, -4, 0))
						close.OnClick(func() { open.Set(false) })
					}
				})
				drawerLine()
			}
			ui.ScrollView().Style(s.Grow(1), s.Shrink(1)).Children(func() {
				ui.Column().Style(s.Padding(12, 16)).Children(content)
			})
			if p.Footer != nil {
				drawerLine()
				ui.Row().Style(s.Gap(8), s.Padding(12, 16), s.Justify(s.End)).Children(p.Footer)
			}
		})
	})
}

func (p Placement) side() motion.Side {
	switch p {
	case Left:
		return motion.Left
	case Top:
		return motion.Top
	case Bottom:
		return motion.Bottom
	}
	return motion.Right
}

// drawerEdge draws the one-DIP line along the drawer's inside edge.
func drawerEdge(p Placement) {
	line := ui.Box().IgnoreInput(true)
	line.Style(
		s.Position(s.Absolute),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Border) }),
	)
	switch p {
	case Left:
		line.Style(s.Right(0), s.Top(0), s.Bottom(0), s.Width(1))
	case Top:
		line.Style(s.Bottom(0), s.Left(0), s.Right(0), s.Height(1))
	case Bottom:
		line.Style(s.Top(0), s.Left(0), s.Right(0), s.Height(1))
	default:
		line.Style(s.Left(0), s.Top(0), s.Bottom(0), s.Width(1))
	}
}

// drawerLine draws the line between a drawer's sections.
func drawerLine() {
	ui.Box().IgnoreInput(true).Style(
		s.Height(1),
		s.AlignSelf(s.Stretch),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.Split) }),
	)
}
