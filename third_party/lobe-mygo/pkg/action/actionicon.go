package action

import (
	"math"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ActionIconVariant int

const (
	ActionIconBorderless ActionIconVariant = iota
	ActionIconFilled
	ActionIconOutlined
)

type ActionIconProps struct {
	// Variant picks the surface: Borderless shows a fill only on hover, Filled keeps a neutral
	// fill, Outlined sits on the container with a border.
	Variant ActionIconVariant
	// Size sets the box (24, 36 or 44), corner radius and glyph size (14, 20 or 24).
	Size theme.Size
	// GlyphSize sets the glyph in DIPs, as Lobe UI's numeric size: the box is 1.8 times it, rounded
	// by a sixth of the box, unless BlockSize sets the box.
	GlyphSize float32
	// BlockSize sets the box in DIPs, rounded by 6, as Lobe UI's size object.
	BlockSize float32
	// Active keeps the hover fill, for a toggled or open state. ActiveWhen, when not nil, supplies
	// it instead, read as the button is styled.
	Active bool
	// ActiveWhen supplies the active state in place of Active, following what it reads.
	ActiveWhen func() bool
	// Danger colors the glyph with the error color.
	Danger bool
	// Title names the button for assistive technology and shows as its tooltip. TitleText, when
	// not nil, supplies it instead, following what it reads.
	Title string
	// TitleText supplies the title in place of Title, following what it reads.
	TitleText func() string
	// IconSource supplies the glyph in place of the svg ActionIcon is given, following what it
	// reads.
	IconSource func() *ui.SVG
}

func ActionIcon(svg *ui.SVG, p ActionIconProps) ui.Element {
	return StyleActionIcon(ui.ButtonBase(), svg, p)
}

// StyleActionIcon gives b, a button of any kind, as a menu's trigger (ui.MenuBase), the look of
// ActionIcon with svg. It styles the element it is given and installs no control of its own.
func StyleActionIcon(b ui.Element, svg *ui.SVG, p ActionIconProps) ui.Element {
	box, radius, glyph := actionIconSize(p.Size)
	if p.GlyphSize > 0 {
		glyph = p.GlyphSize
		box = p.GlyphSize * 1.8
		radius = float32(math.Floor(float64(box / 6)))
	}
	if p.BlockSize > 0 {
		box, radius = p.BlockSize, 6
	}

	b.Style(
		s.Width(box),
		s.Height(box),
		s.Radius(radius),
		s.Cursor(s.CursorPointer),
		s.Disabled(s.Cursor(s.CursorNotAllowed)),
		buttonTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return actionIconAttrs(tk, p, actionIconActive(p))
		}),
	)

	title := p.TitleText
	if title == nil && p.Title != "" {
		title = func() string { return p.Title }
	}
	if title != nil {
		b.Label(title)
		overlay.Tooltip(b, title, overlay.TooltipProps{})
	}

	b.Children(func() {
		if p.IconSource != nil {
			ui.Icon(p.IconSource).Style(s.FontSize(glyph))
			return
		}
		ui.Icon(svg).Style(s.FontSize(glyph))
	})
	return b
}

// actionIconActive reads the button's active state.
func actionIconActive(p ActionIconProps) bool {
	if p.ActiveWhen != nil {
		return p.ActiveWhen()
	}
	return p.Active
}

// actionIconAttrs returns the surface and glyph colors of each of the button's states, as the
// style states Hover and Pressed show them.
func actionIconAttrs(tk *theme.Tokens, p ActionIconProps, active bool) s.Attr {
	surface := actionIconSurface(p.Variant)
	restBg, restBorder, _ := buttonColors(tk, surface, buttonRest)
	hoverBg, hoverBorder, _ := buttonColors(tk, surface, buttonHover)
	pressBg, pressBorder, _ := buttonColors(tk, surface, buttonActive)
	if active {
		restBg = actionIconActiveFill(tk, p.Variant, buttonRest)
		hoverBg = actionIconActiveFill(tk, p.Variant, buttonHover)
		pressBg = actionIconActiveFill(tk, p.Variant, buttonActive)
	}
	return s.Of(
		s.Background(restBg),
		s.BorderWidth(1),
		s.BorderColor(restBorder),
		s.TextColor(actionIconGlyphColor(tk, p.Danger, buttonRest)),
		s.Hover(
			s.Background(hoverBg),
			s.BorderColor(hoverBorder),
			s.TextColor(actionIconGlyphColor(tk, p.Danger, buttonHover)),
		),
		s.Pressed(
			s.Background(pressBg),
			s.BorderColor(pressBorder),
			s.TextColor(actionIconGlyphColor(tk, p.Danger, buttonActive)),
		),
	)
}

func actionIconSize(sz theme.Size) (box, radius, glyph float32) {
	switch sz {
	case theme.Small:
		return 24, 4, 14
	case theme.Large:
		return 44, 8, 24
	}
	return 36, 6, 20
}

func actionIconSurface(v ActionIconVariant) ButtonVariant {
	switch v {
	case ActionIconFilled:
		return Filled
	case ActionIconOutlined:
		return Default
	}
	return Text
}

func actionIconActiveFill(tk *theme.Tokens, v ActionIconVariant, st buttonState) s.Color {
	switch {
	case v == ActionIconFilled && st == buttonActive:
		return tk.Fill
	case v == ActionIconOutlined && st != buttonRest:
		return tk.Fill
	}
	return tk.FillSecondary
}

func actionIconGlyphColor(tk *theme.Tokens, danger bool, st buttonState) s.Color {
	if danger {
		switch st {
		case buttonActive:
			return tk.ErrorActive
		case buttonHover:
			return tk.Error
		}
		return tk.Error.Alpha(0.66)
	}
	switch st {
	case buttonActive:
		return tk.Text
	case buttonHover:
		return tk.TextSecondary
	}
	return tk.TextTertiary
}
