package overlay

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type PopoverProps struct {
	// Placement is the side of the anchor the panel shows on, centered along it.
	Placement Placement
}

// Popover shows content in a panel by anchor while open is true. Clicking anchor opens and closes
// it; pressing outside it or Escape closes it. The panel takes the Lobe look, and content fills it,
// styling it further as it likes.
func Popover(anchor ui.Element, open *ui.Signal[bool], p PopoverProps, content func(panel ui.Element)) {
	if anchor.ID() == 0 || open == nil {
		return
	}
	anchor.OnClick(func() { open.Set(!open.Peek()) })
	ui.PopoverBase(anchor, open, func(panel ui.Element) {
		panel.Style(
			s.Padding(12),
			s.MinWidth(120),
			motion.Toward(motion.Popup(), p.Placement.side()).Attr(),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Radius(tk.BorderRadius),
					s.Background(tk.BgElevated),
					s.TextColor(tk.Text),
					s.FontSize(tk.FontSize),
				)
			}),
		)
		theme.Elevate(panel, theme.BoxShadowSecondary)
		if content != nil {
			content(panel)
		}
	}, p.Placement.place(6))
}
