package feedback

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ModalProps struct {
	// Title shows in the header; without one, the content starts at the top.
	Title string
	// Width is the panel's width, 520 DIPs when zero, and at most the window's.
	Width float32
	// OkText labels the primary button, "OK" when empty.
	OkText string
	// CancelText labels the other button, "Cancel" when empty.
	CancelText string
	// NoFooter hides both buttons.
	NoFooter bool
	// OnOK runs as the OK button is clicked; the modal stays open, for the caller to close once
	// the action succeeds.
	OnOK func()
	// OnDismiss runs once each time open goes from true to false, however it closes.
	OnDismiss func()
}

// Modal shows content in a dialog over the window while open is true. Cancel, the close button,
// Escape and a click on the backdrop set open to false. OK runs OnOK and leaves open to the caller.
func Modal(open *ui.Signal[bool], p ModalProps, content func()) {
	if open == nil {
		return
	}
	width := p.Width
	if width == 0 {
		width = 520
	}
	m := motion.Modal()
	in := m.Animation
	out := ui.Animation{Duration: m.ExitDuration, Ease: m.ExitEase}
	from := m.Enter.Scale
	if from == 0 {
		from = 0.97
	}
	away := m.Exit.Scale
	if away == 0 {
		away = 0.98
	}

	ui.DialogBase(open, func(backdrop, panel ui.Element) {
		// DialogBase's Exit keeps the backdrop and panel built, taking no
		// input, while they animate out. The backdrop fades its own mask
		// rather than the layer's opacity, so that the panel fades only as
		// its own Exit says, not with everything in it.
		backdrop.Style(
			s.Padding(32, 16),
			ui.Animate(&ui.Transition{Animation: in, ExitDuration: out.Duration, ExitEase: out.Ease, Colors: true}),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				mask := tk.BgContainer.Alpha(0.6)
				return s.Of(
					s.Background(mask),
					// Opacity(1) takes away the fade DialogBase adds to the
					// backdrop with the panel's Exit, which would fade the
					// panel's content with it more than its own Exit says.
					s.Enter(s.Background(mask.Alpha(0)), s.Opacity(1)),
					s.Exit(s.Background(mask.Alpha(0)), s.Opacity(1)),
				)
			}),
		)
		panel.Style(
			s.Width(width),
			s.MaxWidth(s.Percent(100)),
			s.MaxHeight(s.Percent(100)),
			s.Radius(12),
			s.Overflow(s.Clip),
			ui.Animate(&ui.Transition{Animation: in, ExitDuration: out.Duration, ExitEase: out.Ease, Opacity: true, Pose: true}),
			s.Enter(s.Opacity(0), s.Scale(from)),
			s.Exit(s.Opacity(0), s.Scale(away)),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Background(tk.BgElevated),
					s.TextColor(tk.Text),
					s.FontSize(tk.FontSize),
				)
			}),
		)
		if p.Title != "" {
			panel.Label(p.Title)
		}
		theme.Elevate(panel, theme.BoxShadow)
		panel.Children(func() {
			if p.Title != "" {
				ui.Row().Style(s.MinHeight(48), s.Padding(8), s.PaddingStart(16), s.PaddingEnd(56)).Children(func() {
					ui.Text(p.Title).Style(s.FontSize(14), s.FontWeight(s.Semibold))
				})
			}
			ui.ScrollView().Style(s.Shrink(1)).Children(func() {
				column := ui.Column()
				if p.Title == "" {
					column.Style(s.Padding(16))
				} else {
					column.Style(s.Padding(0, 16, 16, 16))
				}
				column.Children(content)
			})
			if !p.NoFooter {
				c := ui.Current()
				ui.Row().Style(s.Gap(8), s.Padding(12, 16), s.Justify(s.End)).Children(func() {
					action.Button(func() string { return textOr(p.CancelText, l10n.TextOf(c, "cancel")) }, action.ButtonProps{}).
						OnClick(func() { open.Set(false) })
					action.Button(func() string { return textOr(p.OkText, l10n.TextOf(c, "ok")) }, action.ButtonProps{Variant: action.Primary}).
						OnClick(func() {
							if p.OnOK != nil {
								p.OnOK()
							}
						})
				})
			}
			close := dialogClose(18)
			close.Style(s.Position(s.Absolute), s.Top(8), s.InsetEnd(12), s.Radius(12))
			close.OnClick(func() { open.Set(false) })
		})
	})
	// Registered after DialogBase's watch: closing gives the focus back before
	// OnDismiss runs, so what OnDismiss focuses then sticks instead of being
	// restored over by the closing layer.
	if p.OnDismiss != nil {
		dismiss := p.OnDismiss
		ui.Watch(open.Get, func(is, was bool) {
			if was && !is {
				dismiss()
			}
		})
	}
}
