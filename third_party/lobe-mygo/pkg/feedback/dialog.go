package feedback

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

var dialogCloseTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 160 * time.Millisecond, Ease: motion.SoftEase},
	Colors:    true,
})

// dialogClose makes a dialog's close button, which sets whatever its caller has it close.
func dialogClose(glyph float32) ui.Element {
	b := ui.ButtonBase().Label(l10n.Bind("close"))
	b.Style(
		s.Width(32),
		s.Height(32),
		s.Radius(8),
		s.Cursor(s.CursorPointer),
		dialogCloseTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.TextColor(tk.TextTertiary),
				s.Hover(s.Background(tk.FillSecondary), s.TextColor(tk.Text)),
			)
		}),
	)
	b.Children(func() { ui.Icon(lucide.X()).Style(s.FontSize(glyph)) })
	return b
}

// textOr returns v, or fallback when v is empty.
func textOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
