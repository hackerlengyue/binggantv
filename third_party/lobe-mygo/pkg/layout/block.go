package layout

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type BlockVariant int

const (
	BlockFilled BlockVariant = iota
	BlockOutlined
	BlockBorderless
)

type BlockProps struct {
	// Variant picks the surface: Filled tints it, Outlined puts it on the container color inside a
	// border, Borderless has none.
	Variant BlockVariant
	// Clickable makes the block a button that deepens its surface under the pointer; give the
	// returned element its OnClick.
	Clickable bool
	// Shadow lifts the block with a soft layered shadow in the border colors.
	Shadow bool
}

var blockTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut},
	Colors:    true,
})

// Block is a rounded column on a Lobe UI surface; give it its size and children.
func Block(p BlockProps) ui.Element {
	var b ui.Element
	if p.Clickable {
		b = ui.ButtonBase().Style(
			s.Direction(s.Vertical),
			s.Align(s.Stretch),
			s.Justify(s.Start),
			s.Cursor(s.CursorPointer),
			s.Disabled(s.Cursor(s.CursorNotAllowed)),
		)
	} else {
		b = ui.Box()
	}
	b.Style(
		blockTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			attrs := []s.Attr{s.Radius(tk.BorderRadius)}
			if p.Shadow {
				attrs = append(attrs, blockShadow(tk))
			}
			return s.Of(append(attrs, blockAttrs(tk, p)...)...)
		}),
	)
	return b
}

// blockAttrs returns the surface of each of the block's variants, and the surface a clickable one
// shows under the pointer.
func blockAttrs(tk *theme.Tokens, p BlockProps) []s.Attr {
	switch p.Variant {
	case BlockOutlined:
		attrs := []s.Attr{
			s.BorderWidth(1),
			s.BorderColor(tk.BorderSecondary),
			s.Background(tk.BgContainer),
		}
		if p.Clickable {
			attrs = append(attrs, s.Hover(s.BorderColor(tk.Border)))
		}
		return attrs
	case BlockBorderless:
		if p.Clickable {
			return []s.Attr{
				s.Background(s.Transparent),
				s.Hover(s.Background(tk.FillTertiary)),
			}
		}
		return nil
	default:
		if p.Clickable {
			return []s.Attr{
				s.Background(tk.FillTertiary),
				s.Hover(s.Background(tk.FillSecondary)),
			}
		}
		return []s.Attr{s.Background(tk.FillTertiary)}
	}
}

// blockShadow is the soft layered shadow of a shadowed block, in the border colors.
func blockShadow(tk *theme.Tokens) s.Attr {
	return s.Shadow([]s.BoxShadow{
		{Y: 1, Spread: -1, Color: tk.Border},
		{Y: 1, Blur: 2, Spread: -0.5, Color: tk.Border},
		{Y: 2, Blur: 2, Spread: -1, Color: tk.BorderSecondary},
		{Y: 3, Blur: 6, Spread: -4, Color: tk.BorderSecondary},
	})
}
