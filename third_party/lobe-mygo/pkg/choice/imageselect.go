package choice

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ImageSelectItem[T comparable] struct {
	// Value is what choosing the option stores.
	Value T
	// Label is the text under the picture, which also names the option.
	Label string
	// LabelText, when not nil, supplies the text in place of Label, following what it reads.
	LabelText func() string
	// Image is the option's picture, covering its frame.
	Image ui.ImageSource
	// Icon shows before the Label.
	Icon func() *ui.SVG
}

type ImageSelectProps[T comparable] struct {
	// Options are the choices, in a row.
	Options []ImageSelectItem[T]
	// Width is a picture's width in DIPs: 144 when zero.
	Width float32
	// Height is a picture's height in DIPs: 86 when zero.
	Height float32
}

// ImageSelect chooses one of p.Options into *value from a row of pictures with labels, as a theme
// or layout picker; the chosen picture shows a ring and the arrows move among them.
func ImageSelect[T comparable](value *ui.Signal[T], p ImageSelectProps[T]) ui.Element {
	w, h := p.Width, p.Height
	if w <= 0 {
		w = 144
	}
	if h <= 0 {
		h = 86
	}
	items := p.Options
	return ui.RadioGroup(func() {
		for i, it := range items {
			it := it
			read := func() string {
				if it.LabelText != nil {
					return it.LabelText()
				}
				return it.Label
			}
			b := ui.RadioBase(value, it.Value)
			b.Key(i)
			b.Label(read)
			b.Style(
				s.Direction(s.Vertical),
				s.Align(s.Center),
				s.Gap(4),
				s.Cursor(s.CursorPointer),
				checkboxTransition,
				theme.Style(func(tk *theme.Tokens) s.Attr {
					if value.Get() == it.Value {
						return s.TextColor(tk.Text)
					}
					return s.TextColor(tk.TextDescription)
				}),
			).Unselectable().Group()
			b.Children(func() {
				frame := ui.Box().Style(
					s.Width(w),
					s.Height(h),
					s.Overflow(s.Clip),
					checkboxTransition,
					theme.Style(func(tk *theme.Tokens) s.Attr {
						chosen := value.Get() == it.Value
						switch {
						case chosen:
							return s.Of(
								s.Radius(tk.BorderRadius),
								s.Background(tk.FillSecondary),
								s.GroupHover(
									s.Background(tk.Fill),
									s.Shadow(s.BoxShadow{Spread: 2, Color: tk.Text}),
								),
								s.Shadow(s.BoxShadow{Spread: 2, Color: tk.TextTertiary}),
							)
						}
						return s.Of(
							s.Radius(tk.BorderRadius),
							s.Background(tk.FillTertiary),
							s.GroupHover(
								s.Background(tk.FillSecondary),
								s.Shadow(s.BoxShadow{Spread: 2, Color: tk.Text}),
							),
						)
					}),
				)
				frame.Children(func() {
					if it.Image != nil {
						ui.Image(func() ui.ImageSource { return it.Image }).Fit(ui.Cover).Style(
							s.Width(s.Fill),
							s.Height(s.Fill),
						)
					}
				})
				ui.Row().Style(s.Align(s.Center), s.Gap(4)).Children(func() {
					if it.Icon != nil {
						ui.Icon(it.Icon).Style(s.FontSize(14))
					}
					ui.Show(func() bool { return read() != "" }, func() {
						ui.Text(read).Style(s.FontSize(14), s.SingleLine(true))
					})
				})
			})
		}
	}).Style(
		s.Direction(s.Horizontal),
		s.Wrap(true),
		s.Gap(16),
	)
}
