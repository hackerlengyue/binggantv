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
	// Toggle via chained pointer and key handlers rather than OnClick so caller OnClick
	// handlers registered either before or after Popover are preserved.
	anchorSize := anchor.Size()
	pressed := false
	anchor.OnPointer(func(ev ui.PointerEvent) {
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
			sz := anchorSize.Peek()
			if ev.X >= 0 && ev.Y >= 0 && ev.X <= sz.Width && ev.Y <= sz.Height {
				open.Set(!open.Peek())
			}
		}
	})
	spaceHeld := false
	ui.Watch(anchor.Focused, func(in, _ bool) {
		if !in {
			spaceHeld = false
		}
	})
	anchor.OnKey(func(ev ui.KeyEvent) bool {
		if !anchor.Focused() || ev.Mods != 0 || ev.Repeat {
			return false
		}
		switch ev.Key {
		case ui.KeyEnter:
			open.Set(!open.Peek())
		case ui.KeySpace:
			spaceHeld = true
		}
		return false
	})
	anchor.OnKeyUp(func(ev ui.KeyEvent) bool {
		if ev.Key != ui.KeySpace || !spaceHeld {
			return false
		}
		spaceHeld = false
		if anchor.Focused() {
			open.Set(!open.Peek())
		}
		return false
	})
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
