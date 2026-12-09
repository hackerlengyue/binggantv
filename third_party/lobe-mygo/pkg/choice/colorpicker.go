package choice

import (
	"strconv"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ColorPickerTrigger int

const (
	ColorTriggerSwatch ColorPickerTrigger = iota
	ColorTriggerField
	ColorTriggerChip
)

type ColorPickerProps struct {
	// Alpha adds an opacity slider and field.
	Alpha bool
	// Presets show as a grid of swatches under the inputs.
	Presets []s.Color
	// Trigger is what opens the picker: a color tile, an Input-like field with the hex value, or a
	// round chip for toolbars.
	Trigger ColorPickerTrigger
	// Size sets the trigger's size (24, 28 or 32 for the tile; Input's heights otherwise).
	Size theme.Size
	// Disabled keeps the picker from opening.
	Disabled bool
}

// ColorPicker chooses *value in a panel that opens below its trigger: a saturation and brightness
// area, a hue slider, an optional alpha slider, a hex field and presets. Its value changes as the
// controls move, and the half of the compare tile showing the color it opened with brings it back.
// It returns the trigger.
func ColorPicker(value *ui.Signal[s.Color], p ColorPickerProps) ui.Element {
	b := ui.ButtonBase()
	b.Style(
		s.Cursor(s.CursorPointer),
		s.Disabled(s.Cursor(s.CursorNotAllowed)),
		s.NoShrink(true),
		s.AlignSelf(s.Start),
	)
	if p.Disabled {
		b.Disabled(true)
	}
	switch p.Trigger {
	case ColorTriggerField:
		fieldTrigger(b, value, p)
	case ColorTriggerChip:
		chipTrigger(b, value, p.Size)
	default:
		b.Label(func() string { return formatHex(value.Get()) })
		side := float32(28)
		switch p.Size {
		case theme.Small:
			side = 24
		case theme.Large:
			side = 32
		}
		b.Style(
			s.Width(side),
			s.Height(side),
			s.Radius(8),
			s.Overflow(s.Clip),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Shadow(s.BoxShadow{Spread: 1, Color: tk.FillSecondary, Inset: true})
			}),
		)
		b.Children(func() { colorTile(value) })
	}
	ColorPopover(b, value, p)
	return b
}

// ColorPopover opens the ColorPicker panel by anchor, a button, when it is clicked, choosing
// *value; ColorPicker and ColorSwatches open theirs with it.
func ColorPopover(anchor ui.Element, value *ui.Signal[s.Color], p ColorPickerProps) {
	if p.Disabled {
		return
	}
	open := ui.NewSignal(false)
	overlay.Popover(anchor, open, overlay.PopoverProps{Placement: overlay.Bottom}, func(panel ui.Element) {
		colorPanel(open, value, p, panel)
	})
}

// colorTile shows *value as a color fill over a checkerboard where it is translucent.
func colorTile(value *ui.Signal[s.Color]) {
	ui.Show(func() bool { return value.Get().A < 255 }, func() {
		checkerboard(4)
	})
	ui.Box().Style(
		s.Position(s.Absolute),
		s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
		s.Background(func() s.Color { return value.Get() }),
	).IgnoreInput(true)
}

func fieldTrigger(b ui.Element, value *ui.Signal[s.Color], p ColorPickerProps) {
	height, font, padL, padR, minW := float32(32), float32(14), float32(8), float32(10), float32(140)
	switch p.Size {
	case theme.Small:
		height, font, padL, padR, minW = 24, 12, 5, 8, 112
	case theme.Large:
		height, font, padL, padR, minW = 40, 16, 10, 12, 168
	}
	b.Style(
		s.Height(height),
		s.MinWidth(minW),
		s.Padding(0, padR, 0, padL),
		s.Gap(8),
		s.Align(s.Center),
		s.FontSize(font),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadius),
				s.TextColor(tk.Text),
				s.BorderWidth(1),
				s.BorderColor(tk.BorderSecondary),
				s.Background(tk.BgContainer),
				s.Hover(s.BorderColor(tk.Border)),
			)
		}),
	)
	b.Children(func() {
		ui.Box().Style(
			s.Width(height-12),
			s.Height(height-12),
			s.Radius(4),
			s.Overflow(s.Clip),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Shadow(s.BoxShadow{Spread: 1, Color: tk.FillSecondary, Inset: true})
			}),
		).Children(func() { colorTile(value) })
		ui.Text(func() string { return formatHex(value.Get()) }).Style(
			s.FontFeatures("tnum"),
			s.SingleLine(true),
		)
		if p.Alpha {
			ui.Text(func() string {
				return strconv.Itoa(int(float32(value.Get().A)/255*100+0.5)) + "%"
			}).Style(
				s.FontFeatures("tnum"),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
			)
		}
		ui.Box().Style(s.Grow(1))
		ui.Icon(lucide.ChevronDown()).Style(
			s.FontSize(14),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
		)
	})
}

func chipTrigger(b ui.Element, value *ui.Signal[s.Color], size theme.Size) {
	height, font, padL, padR := float32(32), float32(13), float32(6), float32(11)
	switch size {
	case theme.Small:
		height, font, padL, padR = 24, 12, 4, 8
	case theme.Large:
		height, font, padL, padR = 40, 14, 8, 14
	}
	b.Style(
		s.Height(height),
		s.Padding(0, padR, 0, padL),
		s.Gap(6),
		s.Align(s.Center),
		s.Radius(height/2),
		s.FontSize(font),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.TextColor(tk.Text),
				s.Background(tk.FillTertiary),
				s.Hover(s.Background(tk.FillSecondary)),
			)
		}),
	)
	b.Children(func() {
		dot := height - 2*padL - 4
		ui.Box().Style(
			s.Width(dot),
			s.Height(dot),
			s.Radius(dot/2),
			s.Overflow(s.Clip),
			s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Shadow(s.BoxShadow{Spread: 1, Color: tk.FillSecondary, Inset: true})
			}),
		).Children(func() { colorTile(value) })
		ui.Text(func() string { return formatHex(value.Get()) }).Style(
			s.FontFeatures("tnum"),
			s.SingleLine(true),
		)
	})
}
