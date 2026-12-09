package field

import (
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type InputVariant int

const (
	InputOutlined InputVariant = iota
	InputFilled
	InputBorderless
)

type InputProps struct {
	// Variant picks the surface: Outlined sits on the container with a border, Filled uses a
	// neutral fill, Borderless has neither.
	Variant InputVariant
	// Size sets the height (24, 32 or 40), padding, font size and corner radius.
	Size theme.Size
	// Placeholder shows while the input is empty.
	Placeholder string
	// PlaceholderText supplies the placeholder in place of Placeholder, following what it reads.
	PlaceholderText func() string
	// Prefix shows an icon before the text.
	Prefix *ui.SVG
	// Suffix shows an icon after the text.
	Suffix *ui.SVG
	// Invalid draws the error border, and the error ring while focused.
	Invalid bool
	// InvalidWhen supplies the invalid state in place of Invalid, following what it reads.
	InvalidWhen func() bool
}

type TextAreaProps struct {
	// Variant picks the surface, as Input's.
	Variant InputVariant
	// Placeholder shows while the text area is empty.
	Placeholder string
	// PlaceholderText supplies the placeholder in place of Placeholder, following what it reads.
	PlaceholderText func() string
	// MinRows is the height in lines when empty; 0 is 2.
	MinRows int
	// MaxRows is how many lines it grows to before it scrolls; 0 is 8.
	MaxRows int
	// Invalid draws the error border, and the error ring while focused.
	Invalid bool
	// InvalidWhen supplies the invalid state in place of Invalid, following what it reads.
	InvalidWhen func() bool
}

var fieldTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 150 * time.Millisecond, Ease: motion.EaseOut},
	Colors:    true,
	Shadow:    true,
})

// Input edits value in a field of p's surface. It returns the text input, so the app chains its
// own submission, change and paste handlers and reads its text selection.
func Input(value *ui.Signal[string], p InputProps) *ui.TextInputElement {
	invalid := boolOr(p.Invalid, p.InvalidWhen)
	var in *ui.TextInputElement
	root := fieldRow(p.Size)
	root.Children(func() {
		affix(p.Prefix)
		in = ui.TextInputBase(value)
		in.Placeholder(placeholderText(p.Placeholder, p.PlaceholderText))
		in.Invalid(invalid)
		in.FocusRing(false)
		in.Style(s.Grow(1), s.MinWidth(0), placeholderColor())
		root.Style(fieldSurface(p.Size, p.Variant, invalid, in.Focused))
		affix(p.Suffix)
	})
	root.OnPointer(func(ev ui.PointerEvent) {
		if ev.Kind == ui.PointerPress && ev.Button == 0 && !in.FocusWithin() {
			in.Focus()
		}
	})
	return in
}

// TextArea edits value in a field of p's surface that grows from p.MinRows to p.MaxRows lines.
// It returns the text area, as Input returns the input.
func TextArea(value *ui.Signal[string], p TextAreaProps) *ui.TextAreaElement {
	minRows, maxRows := p.MinRows, p.MaxRows
	if minRows <= 0 {
		minRows = 2
	}
	if maxRows <= 0 {
		maxRows = 8
	}
	invalid := boolOr(p.Invalid, p.InvalidWhen)
	var area *ui.TextAreaElement
	root := ui.Column()
	root.Style(
		s.Width(s.Fill),
		s.Padding(8, 12),
		s.FontSize(14),
		s.Cursor(s.CursorText),
		fieldTransition,
	)
	root.Children(func() {
		area = ui.TextAreaBase(value)
		area.Lines(minRows, maxRows)
		area.Placeholder(placeholderText(p.Placeholder, p.PlaceholderText))
		area.Invalid(invalid)
		area.FocusRing(false)
		area.Style(s.Width(s.Fill), s.Grow(1), s.MinWidth(0), placeholderColor())
		root.Style(fieldSurface(theme.Middle, p.Variant, invalid, func() bool { return area != nil && area.Focused() }))
	})
	root.OnPointer(func(ev ui.PointerEvent) {
		if ev.Kind == ui.PointerPress && ev.Button == 0 && !area.FocusWithin() {
			area.Focus()
		}
	})
	return area
}

// affix shows an icon before or after a field's text.
func affix(svg *ui.SVG) {
	if svg != nil {
		ui.Icon(svg).Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }))
	}
}

// placeholderColor styles the placeholder with the theme's placeholder color, as the appearance
// changes.
func placeholderColor() s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr {
		return s.PlaceholderColor(tk.TextPlaceholder)
	})
}

// boolOr returns a function OR-ing a static flag with its dynamic counterpart.
func boolOr(static bool, dynamic func() bool) func() bool {
	if dynamic == nil {
		return func() bool { return static }
	}
	return func() bool { return static || dynamic() }
}

// placeholderText returns the placeholder to give a text input: PlaceholderText when it is set,
// Placeholder otherwise.
func placeholderText(static string, dynamic func() string) func() string {
	return func() string {
		if dynamic != nil {
			return dynamic()
		}
		return static
	}
}

// fieldRow returns a row with the metrics of a field of size. The caller gives it its surface once
// the field inside it exists, with fieldSurface.
func fieldRow(size theme.Size) ui.Element {
	row := ui.Row()
	minHeight, fontSize, paddingX := float32(32), float32(14), float32(12)
	switch size {
	case theme.Small:
		minHeight, fontSize, paddingX = 24, 12, 8
	case theme.Large:
		minHeight, fontSize, paddingX = 40, 16, 12
	}
	return row.Style(
		s.Width(s.Fill),
		s.MinHeight(minHeight),
		s.PaddingX(paddingX),
		s.Gap(8),
		s.Align(s.Center),
		s.FontSize(fontSize),
		s.Cursor(s.CursorText),
		fieldTransition,
	)
}

// styleFieldRow styles row as the field of size, surface included.
func styleFieldRow(row ui.Element, size theme.Size, variant InputVariant, invalid, focused func() bool) ui.Element {
	minHeight, fontSize, paddingX := float32(32), float32(14), float32(12)
	switch size {
	case theme.Small:
		minHeight, fontSize, paddingX = 24, 12, 8
	case theme.Large:
		minHeight, fontSize, paddingX = 40, 16, 12
	}
	return row.Style(
		s.Width(s.Fill),
		s.MinHeight(minHeight),
		s.PaddingX(paddingX),
		s.Gap(8),
		s.Align(s.Center),
		s.FontSize(fontSize),
		s.Cursor(s.CursorText),
		fieldTransition,
		fieldSurface(size, variant, invalid, focused),
	)
}

// fieldSurface styles the surface of a field: its fill, border, hover, focus ring and disabled
// state, as the variant, size, invalid and focused state call for. invalid and focused are read
// in the binding, so the surface follows them.
func fieldSurface(size theme.Size, variant InputVariant, invalid, focused func() bool) s.Attr {
	return theme.Style(func(tk *theme.Tokens) s.Attr {
		radius := tk.BorderRadius
		switch size {
		case theme.Small:
			radius = tk.BorderRadiusSM
		case theme.Large:
			radius = tk.BorderRadiusLG
		}
		bad, foc := invalid(), focused()
		bg := tk.BgContainer
		border := s.Transparent
		switch variant {
		case InputFilled:
			bg = tk.FillTertiary
		case InputBorderless:
			bg = s.Transparent
		default:
			border = tk.BorderSecondary
		}
		if bad {
			border = tk.Error
		}
		if foc {
			switch {
			case bad:
				border = tk.Error
			case variant == InputOutlined:
				border = tk.Primary
			}
		}
		attrs := []s.Attr{
			s.Background(bg),
			s.BorderWidth(1),
			s.BorderColor(border),
			s.Radius(radius),
			s.TextColor(tk.Text),
		}
		if foc {
			switch {
			case bad:
				attrs = append(attrs, s.Shadow(s.BoxShadow{Spread: 2, Color: tk.ErrorBg}))
			case variant == InputOutlined:
				attrs = append(attrs, s.Shadow(s.BoxShadow{Spread: 2, Color: tk.PrimaryBg}))
			}
			return s.Of(attrs...)
		}
		hoverBg, hoverBorder := bg, border
		switch variant {
		case InputFilled:
			hoverBg = tk.FillSecondary
		case InputOutlined:
			hoverBorder = tk.Border
		default:
			hoverBorder = s.Transparent
		}
		if bad {
			hoverBorder = s.Transparent
			if variant == InputOutlined {
				hoverBorder = tk.Border
			}
		}
		attrs = append(attrs, s.Hover(s.Background(hoverBg), s.BorderColor(hoverBorder)))
		return s.Of(attrs...)
	})
}
