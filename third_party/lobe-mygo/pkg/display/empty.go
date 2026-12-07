package display

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type EmptyProps struct {
	// Icon shows above the title, 32 DIPs in the quaternary text color.
	Icon *ui.SVG
	// Title and Description say what is missing and what to do about it.
	Title, Description string
	// Action builds a button or link below the text.
	Action func()
	// Page lays it out for a whole page: the icon beside larger text, aligned to the start.
	Page bool
}

// Empty fills the place of content there is none of yet.
func Empty(p EmptyProps) ui.Element {
	if p.Page {
		root := ui.Row()
		root.Style(s.Padding(8), s.Gap(20), s.Align(s.Start), s.Width(s.Fill))
		root.Children(func() {
			if p.Icon != nil {
				ui.Icon(p.Icon).Style(
					s.FontSize(36),
					s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextQuaternary) }),
				)
			}
			ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
				if p.Title != "" {
					ui.Text(p.Title).Style(
						s.FontSize(18),
						s.FontWeight(s.Semibold),
						s.Margin(0, 0, 4, 0),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
					)
				}
				if p.Description != "" {
					ui.Text(p.Description).Style(
						s.FontSize(13),
						s.MaxWidth(13*0.55*52),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
					)
				}
				if p.Action != nil {
					ui.Row().Style(s.Gap(8), s.Margin(14, 0, 0, 0)).Children(p.Action)
				}
			})
		})
		return root
	}
	root := ui.Column()
	root.Style(s.Gap(4), s.Padding(16, 8), s.Align(s.Center), s.Width(s.Fill))
	root.Children(func() {
		if p.Icon != nil {
			ui.Icon(p.Icon).Style(
				s.FontSize(32),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextQuaternary) }),
			)
		}
		if p.Title != "" {
			ui.Text(p.Title).Style(
				s.FontWeight(s.Medium),
				s.TextAlign(s.Center),
				s.Margin(8, 0, 0, 0),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
			)
		}
		if p.Description != "" {
			ui.Text(p.Description).Style(
				s.FontSize(13),
				s.TextAlign(s.Center),
				s.MaxWidth(13*0.55*34),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
			)
		}
		if p.Action != nil {
			ui.Row().Style(s.Margin(8, 0, 0, 0)).Children(p.Action)
		}
	})
	return root
}
