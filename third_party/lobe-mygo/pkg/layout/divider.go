package layout

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type DividerProps struct {
	// Vertical draws a line one font size tall between inline items, in place of a line across
	// its column.
	Vertical bool
	// Dashed draws the line in dashes.
	Dashed bool
	// Label shows in the middle of a horizontal line.
	Label string
}

// Divider draws a thin line between content: across its column, or upright between the items of a
// row with Vertical.
func Divider(p DividerProps) ui.Element {
	if p.Vertical {
		return line(p.Dashed).Role(ui.RoleSeparator).Orientation(ui.Vertical).Style(
			s.Width(1),
			s.AlignSelf(s.Center),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Height(tk.FontSize) }),
		)
	}
	if p.Label == "" {
		return line(p.Dashed).Role(ui.RoleSeparator).Style(s.Height(1), s.AlignSelf(s.Stretch))
	}
	row := ui.Row().Role(ui.RoleSeparator).Style(s.Gap(12), s.AlignSelf(s.Stretch), s.Align(s.Center))
	row.Children(func() {
		line(p.Dashed).Style(s.Height(1), s.Grow(1))
		ui.Text(p.Label).Style(
			s.FontSize(12),
			s.SingleLine(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
		)
		line(p.Dashed).Style(s.Height(1), s.Grow(1))
	})
	return row
}

func line(dashed bool) ui.Element {
	if !dashed {
		return ui.Box().Style(
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BorderSecondary) }),
		)
	}
	tokens := theme.TokensReader()
	el := ui.Box().Style(s.NoShrink(true))
	ui.Effect(func() {
		_ = tokens.Get()
		el.Repaint()
	})
	return el.Draw(func(p *ui.Painter, r ui.Rect) {
		color := tokens.Peek().BorderSecondary
		const dash, gap = 4, 4
		if r.W >= r.H {
			for x := r.X; x < r.X+r.W; x += dash + gap {
				p.Line(x, r.Y+r.H/2, min(x+dash, r.X+r.W), r.Y+r.H/2, r.H, color)
			}
			return
		}
		for y := r.Y; y < r.Y+r.H; y += dash + gap {
			p.Line(r.X+r.W/2, y, r.X+r.W/2, min(y+dash, r.Y+r.H), r.W, color)
		}
	})
}
