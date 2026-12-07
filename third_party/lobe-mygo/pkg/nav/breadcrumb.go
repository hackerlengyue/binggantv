package nav

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type BreadcrumbItem struct {
	// Title is the item's text.
	Title string
	// OnClick makes the item a button that runs it; the last item, the current page, never is.
	OnClick func()
}

type BreadcrumbProps struct {
	// Items are the path to the current page, which is the last.
	Items []BreadcrumbItem
	// Separator is the text between items, as "/"; SeparatorIcon shows when it is empty, and a
	// chevron when both are.
	Separator     string
	SeparatorIcon *ui.SVG
}

// Breadcrumb shows the path to the current page, in description color with the current page last
// in text color, each item a button when it has OnClick.
func Breadcrumb(p BreadcrumbProps) ui.Element {
	root := ui.Row()
	root.Label(func() string { return l10n.Text("breadcrumb") })
	root.Style(s.Gap(4), s.Align(s.Center), s.Wrap(true), s.FontSize(14), s.LineHeight(1.5))
	root.Children(func() {
		for i, it := range p.Items {
			last := i == len(p.Items)-1
			item := ui.Row().Key(i).Style(s.Gap(4), s.Align(s.Center))
			item.Children(func() {
				switch {
				case last:
					ui.Text(it.Title).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(s.TextColor(tk.Text), s.FontWeight(s.Medium))
					}))
				case it.OnClick != nil:
					b := ui.ButtonBase()
					b.Label(it.Title)
					b.OnClick(it.OnClick)
					b.Style(
						s.Radius(4),
						s.Cursor(s.CursorPointer),
						pageTransition,
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(
								s.TextColor(tk.TextDescription),
								s.Hover(s.TextColor(tk.Text)),
							)
						}),
					)
					b.Children(func() { ui.Text(it.Title) })
				default:
					ui.Text(it.Title).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.TextColor(tk.TextDescription)
					}))
				}
				if !last {
					breadcrumbSeparator(p)
				}
			})
		}
	})
	return root
}

func breadcrumbSeparator(p BreadcrumbProps) {
	if p.Separator != "" {
		ui.Text(p.Separator).Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.TextColor(tk.TextQuaternary)
		}))
		return
	}
	icon := p.SeparatorIcon
	if icon == nil {
		icon = lucide.ChevronRight()
	}
	ui.Icon(icon).Style(
		s.FontSize(14),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextQuaternary) }),
	)
}
