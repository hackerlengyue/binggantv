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

// dialogShow follows open through a presence signal, so that a DialogBase keeps its panel built
// while it animates out: open shows it at once and animates shown to 1, and open false animates
// shown to 0 and takes present false once it settles, which closes the layer. DialogBase's own
// Exit would not do: it unbuilds its layer before the exit tracks it starts can move.
func dialogShow(open *ui.Signal[bool], in, out ui.Animation) (present *ui.Signal[bool], shown *ui.Animated) {
	c := ui.Current()
	start := float32(0)
	if open.Peek() {
		start = 1
	}
	present = ui.NewSignal(open.Peek())
	shown = ui.NewAnimated(start, in)
	ui.Watch(open.Get, func(is, _ bool) {
		if is {
			present.Set(true)
			shown.Animate(1, in)
		} else {
			shown.Animate(0, out)
			if c.Preferences().ReduceMotion || out.Duration <= 0 {
				present.Set(false)
			}
		}
	})
	ui.Watch(shown.Settled, func(settled, _ bool) {
		if settled && !open.Peek() {
			present.Set(false)
		}
	})
	// DialogBase's backdrop press and Escape set present to false. A dialog the caller still has
	// open closes that way: take the caller's open false and keep the layer for its exit (when
	// motion is not reduced), which the next watch closes once shown settles.
	ui.Watch(present.Get, func(is, was bool) {
		if was && !is && open.Peek() {
			open.Set(false)
			if !c.Preferences().ReduceMotion && out.Duration > 0 {
				present.Set(true)
			}
		}
	})
	return present, shown
}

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
