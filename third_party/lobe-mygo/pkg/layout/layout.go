package layout

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type LayoutProps struct {
	// Header builds the bar across the top, as Header, held there as the page scrolls.
	Header func()
	// HeaderHeight is the bar's height: 64 DIPs when zero.
	HeaderHeight float32
	// Sidebar builds the navigation at the left in a DraggablePanel, scrolling on its own.
	Sidebar func()
	// AsideWidth is the sidebar's width and the most a drag gives it: 240 DIPs, unbounded,
	// when zero.
	AsideWidth float32
	// Toc builds the table of contents at the right, held at the top as the page scrolls.
	Toc func()
	// TocWidth is the width of the table of contents, and of the room kept at the left in its
	// place without a Sidebar: as wide as Toc builds when zero.
	TocWidth float32
	// Footer builds the end of the page, under the content.
	Footer func()
	// Mobile leaves out the sidebar and moves the table of contents into the header.
	Mobile bool
}

// Layout is a documentation site's page: a header over a sidebar, the content and its table of
// contents, then a footer. The content, table of contents and footer scroll under the header.
func Layout(p LayoutProps, content func()) ui.Element {
	height := p.HeaderHeight
	if height <= 0 {
		height = 64
	}
	aside := p.AsideWidth
	if aside <= 0 {
		aside = 240
	}
	asideWidth := ui.NewSignal(aside)
	expanded := ui.NewSignal(true)

	root := ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill))
	root.Children(func() {
		if p.Header != nil {
			ui.Column().Style(s.Height(height), s.NoShrink(true), s.ZIndex(2)).Children(func() {
				p.Header()
				if p.Mobile && p.Toc != nil {
					p.Toc()
				}
			})
		}
		ui.Row().Style(s.Grow(1), s.Basis(0), s.Align(s.Stretch)).Children(func() {
			if !p.Mobile && p.Sidebar != nil {
				DraggablePanel(asideWidth, expanded, DraggablePanelProps{Placement: Left, MaxSize: p.AsideWidth}, func() {
					ui.ScrollView().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(p.Sidebar)
				})
			}
			ui.ScrollView().Style(s.Grow(1), s.Basis(0)).Children(func() {
				ui.Row().Style(s.Align(s.Start)).Children(func() {
					if !p.Mobile && p.Sidebar == nil {
						ui.Box().Style(s.Width(p.TocWidth), s.NoShrink(true))
					}
					ui.Column().Style(s.Grow(1), s.Basis(0)).Children(content)
					if !p.Mobile && p.Toc != nil {
						toc := ui.Column().Style(s.NoShrink(true), s.Position(s.Sticky), s.Top(0))
						if p.TocWidth > 0 {
							toc.Style(s.Width(p.TocWidth))
						}
						toc.Children(p.Toc)
					}
				})
				if p.Footer != nil {
					ui.Column().Children(p.Footer)
				}
			})
		})
	})
	return root
}
