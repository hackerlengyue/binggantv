package field

import (
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type AutoCompleteOption struct {
	// Value is what choosing the option writes into the field.
	Value string
	// Label shows in the popup instead of the value.
	Label string
	// Disabled dims the option and keeps it from being chosen.
	Disabled bool
}

type AutoCompleteProps struct {
	// Options are the suggestions; those whose value or label holds what was typed show.
	Options []AutoCompleteOption
	// EmptyText shows in the popup when no option matches; the popup closes without it.
	EmptyText string
	// Placeholder shows while the field is empty.
	Placeholder string
	// PlaceholderText supplies the placeholder in place of Placeholder, following what it reads.
	PlaceholderText func() string
	// Prefix shows an icon before the text.
	Prefix *ui.SVG
	// Variant picks the surface, as Input's.
	Variant InputVariant
	// Size sets the height (24, 32 or 40), padding and font size, as Input's.
	Size theme.Size
}

// AutoComplete is an Input that suggests p.Options below it as the user types, matching what was
// typed, and writes the one chosen into value. It returns the text input.
func AutoComplete(value *ui.Signal[string], p AutoCompleteProps) *ui.TextInputElement {
	var cb *ui.ComboboxParts
	var in *ui.TextInputElement
	// The input starts at the field's edge, so the popup it anchors lines up with the field; a
	// prefix icon draws over its padding instead.
	padStart := float32(12)
	if p.Prefix != nil {
		padStart = 12 + 14 + 8
	}
	root := fieldRow(p.Size)
	root.Style(s.PaddingX(0))
	root.Children(func() {
		cb = ui.ComboboxBase(value)
		in = cb.Input
		in.Placeholder(placeholderText(p.Placeholder, p.PlaceholderText))
		in.FocusRing(false)
		in.Style(s.Grow(1), s.MinWidth(0), s.PaddingStart(padStart), placeholderColor())
		if p.Prefix != nil {
			ui.Box().Style(
				s.Position(s.Absolute),
				s.InsetStart(12),
				s.Top(0),
				s.Height(s.Fill),
				s.Width(14),
				s.Direction(s.Vertical),
				s.Align(s.Center),
				s.Justify(s.Center),
			).IgnoreInput(true).Children(func() {
				ui.Icon(p.Prefix).Style(
					s.FontSize(14),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
				)
			})
		}
		root.Style(fieldSurface(p.Size, p.Variant, func() bool { return false }, in.Focused))
	})

	cb.Popup(func(panel ui.Element) {
		panel.Style(
			s.Padding(4),
			s.MaxHeight(256),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgElevated) }),
			motion.Popup().Attr(),
		)
		theme.Elevate(panel, theme.BoxShadowSecondary)
		if p.EmptyText != "" {
			cb.Empty(func() {
				ui.Text(p.EmptyText).Style(
					s.Padding(6, 12),
					s.FontSize(14),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
				)
			})
		}
		panel.Children(func() {
			ui.Dynamic(func() {
				q := strings.ToLower(strings.TrimSpace(cb.Filter()))
				filtered := q != "" && cb.Filtering()
				for _, o := range p.Options {
					if filtered && !strings.Contains(strings.ToLower(o.Value), q) && !strings.Contains(strings.ToLower(o.Label), q) {
						continue
					}
					completeOption(cb, o)
				}
			})
		})
	})
	return in
}

func completeOption(cb *ui.ComboboxParts, o AutoCompleteOption) {
	item := cb.Item(o.Value)
	item.Disabled(o.Disabled)
	item.Style(
		s.Padding(6, 12),
		s.MinHeight(32),
		s.Align(s.Center),
		s.AlignSelf(s.Stretch),
		s.FontSize(14),
		s.Cursor(s.CursorPointer),
		optionTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadiusSM),
				s.TextColor(tk.Text),
				s.Checked(s.Background(tk.FillTertiary)),
				s.Hover(s.Background(tk.FillTertiary)),
				s.Disabled(s.TextColor(tk.TextDisabled), s.Cursor(s.CursorNotAllowed)),
			)
		}),
	)
	label := o.Label
	if label == "" {
		label = o.Value
	}
	item.Children(func() { ui.Text(label).Style(s.Grow(1), s.SingleLine(true)) })
}
