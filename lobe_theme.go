package main

import (
	"math"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// kankanLobeTheme configures Lobe MyGo's authentic light and dark design tokens once for the app lifetime.
var kankanLobeTheme = buildKankanLobeTheme()

func buildKankanLobeTheme() *theme.Config {
	light := *theme.Light()
	dark := *theme.Dark()
	return theme.NewConfig(light, dark)
}

// applyAPTVTheme applies Lobe MyGo's light or dark theme to the frame so every Lobe component
// and every native MyGo widget (Sidebar, GridView, List, Video, ContextMenu) share the exact tokens.
func applyAPTVTheme(c *ui.Context, forceDark bool, appearance string) *ui.Theme {
	dark := c.Theme().Dark
	switch {
	case forceDark || appearance == "深色":
		dark = true
	case appearance == "浅色":
		dark = false
	}
	th := kankanLobeTheme.Theme(dark)
	c.SetTheme(th)
	return th
}

func lobeTokens(c *ui.Context) *theme.Tokens {
	return theme.TokensOf(c)
}

// lobeActionIcon renders a compact Lobe ActionIcon (28x28) suitable for window titlebars and toolbars.
func lobeActionIcon(c *ui.Context, svg *ui.SVG, title string, active, disabled bool) bool {
	btn := action.ActionIcon(c, svg, action.ActionIconProps{
		Variant:   action.ActionIconBorderless,
		BlockSize: 28,
		GlyphSize: 15,
		Active:    active,
		Title:     title,
	}).Disabled(disabled)
	return btn.Clicked()
}

// lobeActionToggle renders a compact Lobe ActionIcon toggle bound to *on, returning true on click.
func lobeActionToggle(c *ui.Context, on *bool, svg *ui.SVG, title string) bool {
	btn := action.ActionIcon(c, svg, action.ActionIconProps{
		Variant:   action.ActionIconBorderless,
		BlockSize: 28,
		GlyphSize: 15,
		Active:    *on,
		Title:     title,
	})
	if btn.Clicked() {
		*on = !*on
		return true
	}
	return false
}

// lobeMenuButton renders a Lobe-styled compact button that opens a native MyGo Menu on click.
func lobeMenuButton(c *ui.Context, label, a11yLabel, tooltip string, active bool, build func(*ui.Menu)) ui.Element {
	tk := lobeTokens(c)
	variant := action.Filled
	if active {
		variant = action.Primary
	}
	b := action.StyleButton(c, ui.ButtonBase(c), "", action.ButtonProps{
		Variant: variant,
		Size:    theme.Small,
	}).PaddingX(7).Gap(4).MaxWidth(156)
	if a11yLabel != "" {
		b.Label(a11yLabel)
	}
	if tooltip != "" {
		b.Tooltip(tooltip)
	}
	b.Children(func() {
		ui.Text(c, label).SingleLine().MinWidth(0).Shrink(1)
		chevronColor := tk.TextSecondary
		if active {
			chevronColor = tk.PrimaryForeground
		}
		ui.Icon(c, lucide.ChevronDown()).FontSize(12).TextColor(chevronColor).Shrink(0)
	})
	b.Menu(build)
	return b
}

// lobeToolbarSearch renders a Lobe SearchBar inside a shrinkable width-bounded wrapper for toolbars.
func lobeToolbarSearch(c *ui.Context, query *string, placeholder, label string, w, minW float32) {
	ui.Column(c).Width(w).MinWidth(minW).Shrink(1).Children(func() {
		field.SearchBar(c, query, field.SearchBarProps{
			Placeholder: placeholder,
			Variant:     field.InputFilled,
			Size:        theme.Small,
		}).Label(label)
	})
}

// lobeInput renders a full-width Lobe outlined text input.
func lobeInput(c *ui.Context, value *string, placeholder string, disabled, invalid bool) ui.Element {
	var in ui.Element
	ui.Column(c).FillWidth().Children(func() {
		in = field.Input(c, value, field.InputProps{
			Variant:     field.InputOutlined,
			Size:        theme.Middle,
			Placeholder: placeholder,
			Invalid:     invalid,
		}).Disabled(disabled)
	})
	return in
}

// lobePasswordInput renders a full-width Lobe password input with visibility toggle.
func lobePasswordInput(c *ui.Context, value *string, placeholder string, disabled, invalid bool) ui.Element {
	var in ui.Element
	ui.Column(c).FillWidth().Children(func() {
		in = field.InputPassword(c, value, field.InputProps{
			Variant:     field.InputOutlined,
			Size:        theme.Middle,
			Placeholder: placeholder,
			Invalid:     invalid,
		}).Disabled(disabled)
	})
	return in
}

// lobeTextArea renders a full-width Lobe outlined text area.
func lobeTextArea(c *ui.Context, value *string, placeholder string, minRows, maxRows int, disabled, invalid bool) ui.Element {
	var area ui.Element
	ui.Column(c).FillWidth().Children(func() {
		area = field.TextArea(c, value, field.TextAreaProps{
			Variant:     field.InputOutlined,
			Placeholder: placeholder,
			MinRows:     minRows,
			MaxRows:     maxRows,
			Invalid:     invalid,
		}).Disabled(disabled)
	})
	return area
}

// lobeNumberInput renders a compact Lobe InputNumber and returns true if *value changed this frame.
// Stepper controls are hidden when disabled, and NaN/Inf inputs are rejected so persisted JSON stays valid.
func lobeNumberInput(c *ui.Context, value *float64, minVal, maxVal, step float64, disabled bool) bool {
	prev := *value
	if math.IsNaN(prev) || math.IsInf(prev, 0) {
		prev = minVal
		*value = prev
	}
	ui.Column(c).Width(116).Children(func() {
		field.InputNumber(c, value, field.InputNumberProps{
			Min:        minVal,
			Max:        maxVal,
			Step:       step,
			NoControls: disabled,
			Variant:    field.InputOutlined,
			Size:       theme.Middle,
		}).Disabled(disabled)
	})
	if disabled {
		*value = prev
		return false
	}
	if math.IsNaN(*value) || math.IsInf(*value, 0) {
		*value = prev
		return false
	}
	if minVal != maxVal {
		if *value < minVal {
			*value = minVal
		} else if *value > maxVal {
			*value = maxVal
		}
	}
	return *value != prev
}

// lobeSelectOptions renders a Lobe Select bound to *selected using explicit Value/Label pairs
// (so options with duplicate display labels remain uniquely selectable by ID).
func lobeSelectOptions(c *ui.Context, selected *string, options []field.SelectOption, width float32, disabled bool) bool {
	prev := *selected
	sel := field.Select(c, selected, field.SelectProps{
		Options:  options,
		Variant:  field.InputOutlined,
		Size:     theme.Middle,
		Disabled: disabled,
	})
	if width > 0 {
		sel.Width(width)
	} else {
		sel.FillWidth()
	}
	return *selected != prev
}

// lobeSelectString renders a Lobe Select bound to *selected from a list of string options.
// Returns true if *selected changed this frame.
func lobeSelectString(c *ui.Context, selected *string, options []string, width float32, disabled bool) bool {
	opts := make([]field.SelectOption, len(options))
	for i, s := range options {
		opts[i] = field.SelectOption{Value: s, Label: s}
	}
	return lobeSelectOptions(c, selected, opts, width, disabled)
}

// lobeModal wraps MyGo's synchronous Modal overlay with Lobe UI's elevated surface, border, and 12px radius.
func lobeModal(c *ui.Context, open *bool, fn func()) ui.Element {
	tk := lobeTokens(c)
	m := ui.Modal(c, open, fn)
	if *open {
		m.Background(tk.BgElevated).Border(1, tk.Border).Radius(tk.BorderRadiusLG).Padding(18, 20)
	}
	return m
}

// lobeModalHeader renders a clean Lobe modal title row with optional loading spinner and close button.
func lobeModalHeader(c *ui.Context, title string, busy bool, closeKey, closeLabel string, onClose func()) {
	tk := lobeTokens(c)
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
		ui.Text(c, title).FontSize(16).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
		if busy {
			feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil)
		}
		if action.Button(c.Key(closeKey), closeLabel, action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}).Clicked() {
			onClose()
		}
	})
	layout.Divider(c, layout.DividerProps{})
}

// lobeSectionCard renders a Lobe outlined Block card for Settings groups and structured panels.
func lobeSectionCard(c *ui.Context, title string, body func()) {
	tk := lobeTokens(c)
	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadiusLG).Padding(16, 18).Gap(14).Children(func() {
		if title != "" {
			ui.Column(c).FillWidth().Gap(10).Children(func() {
				ui.Text(c, title).FontSize(13.5).FontWeight(600).TextColor(tk.TextHeading)
				layout.Divider(c, layout.DividerProps{})
			})
		}
		ui.Column(c).FillWidth().Gap(14).Children(body)
	})
}

// lobeTag renders a crisp small Lobe Tag pill.
func lobeTag(c *ui.Context, label string, color display.TagColor, variant display.TagVariant) ui.Element {
	return display.Tag(c, label, display.TagProps{
		Color:   color,
		Variant: variant,
		Size:    theme.Small,
		Round:   false,
	})
}

// lobeSettingsGroup renders an APTV-style grouped Lobe settings card with an optional subtle header above it.
func lobeSettingsGroup(c *ui.Context, title string, body func()) {
	tk := lobeTokens(c)
	ui.Column(c).FillWidth().Gap(6).Children(func() {
		if title != "" {
			ui.Text(c, title).FontSize(12).FontWeight(600).TextColor(tk.TextDescription).Margin(0, 0, 0, 4)
		}
		layout.Block(c, layout.BlockProps{
			Variant: layout.BlockOutlined,
		}).FillWidth().Radius(tk.BorderRadiusLG).Clip().Children(func() {
			ui.Column(c).FillWidth().Children(body)
		})
	})
}

// lobeSettingsRow renders a compact horizontal Settings row (label + optional short description on left,
// trailing control on right) separated cleanly by hairline dividers inside lobeSettingsGroup.
func lobeSettingsRow(c *ui.Context, label, desc string, showDivider bool, trailing func()) {
	tk := lobeTokens(c)
	if showDivider {
		layout.Divider(c, layout.DividerProps{})
	}
	ui.Row(c).FillWidth().Padding(11, 14).AlignItems(ui.Center).Gap(12).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(tk.Text).SingleLine()
			if desc != "" {
				ui.Text(c, desc).FontSize(11.5).TextColor(tk.TextDescription)
			}
		})
		if trailing != nil {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(trailing)
		}
	})
}

// lobeSettingsSwitchRow renders a Settings row whose label and trailing Switch both toggle *val cleanly.
func lobeSettingsSwitchRow(c *ui.Context, key, label, desc string, val *bool, showDivider bool) bool {
	tk := lobeTokens(c)
	if showDivider {
		layout.Divider(c, layout.DividerProps{})
	}
	prev := *val
	ui.Row(c).FillWidth().Padding(11, 14).AlignItems(ui.Center).Gap(12).Children(func() {
		lblBtn := ui.ButtonBase(c.Key(key + "-row-lbl")).Column().Grow(1).MinWidth(0).AlignItems(ui.Start).Gap(2).
			Cursor(ui.CursorPointer).Label(label)
		lblBtn.Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(tk.Text).SingleLine()
			if desc != "" {
				ui.Text(c, desc).FontSize(11.5).TextColor(tk.TextDescription)
			}
		})
		if lblBtn.Clicked() {
			*val = !*val
		}
		choice.Switch(c.Key(key), val, choice.SwitchProps{})
	})
	return *val != prev
}

// lobeSettingsLinkRow renders a clickable disclosure row inside a Settings group card.
func lobeSettingsLinkRow(c *ui.Context, key, label, desc, value string, showDivider bool) bool {
	tk := lobeTokens(c)
	if showDivider {
		layout.Divider(c, layout.DividerProps{})
	}
	btn := ui.ButtonBase(c.Key(key)).Row().FillWidth().Padding(11, 14).AlignItems(ui.Center).Justify(ui.Start).Gap(12).
		Cursor(ui.CursorPointer).Label(label)
	switch {
	case btn.Pressed():
		btn.Background(tk.FillSecondary)
	case btn.Hovered():
		btn.Background(tk.FillQuaternary)
	}
	btn.Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(tk.Text).SingleLine()
			if desc != "" {
				ui.Text(c, desc).FontSize(11.5).TextColor(tk.TextDescription)
			}
		})
		if value != "" {
			ui.Text(c, value).FontSize(12.5).TextColor(tk.TextDescription).SingleLine()
		}
		ui.Icon(c, lucide.ChevronRight()).FontSize(14).TextColor(tk.TextQuaternary)
	})
	return btn.Clicked()
}

// lobeSettingsNavRow renders an APTV-style rich icon-badge row in the Settings window sidebar.
func lobeSettingsNavRow(c *ui.Context, key string, icon *ui.SVG, badgeBg ui.Color, title, subtitle string, active, danger bool) bool {
	tk := lobeTokens(c)
	btn := ui.ButtonBase(c.Key(key)).Row().FillWidth().Padding(7, 10).AlignItems(ui.Center).Justify(ui.Start).Gap(10).
		Radius(tk.BorderRadius).Cursor(ui.CursorPointer).Label(title)
	switch {
	case active:
		btn.Background(tk.Primary)
	case btn.Pressed():
		btn.Background(tk.Fill)
	case btn.Hovered():
		btn.Background(tk.FillSecondary)
	}
	btn.Children(func() {
		iconBg := badgeBg
		iconFg := ui.Hex("#FFFFFF")
		ui.Box(c).Size(28, 28).Radius(7).Center().Shrink(0).Background(iconBg).Children(func() {
			ui.Icon(c, icon).FontSize(15).TextColor(iconFg)
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
			titleColor := tk.Text
			subColor := tk.TextDescription
			if active {
				titleColor = tk.PrimaryForeground
				subColor = tk.PrimaryForeground.Alpha(0.82)
			} else if danger {
				titleColor = tk.Error
			}
			ui.Text(c, title).FontSize(13).FontWeight(600).TextColor(titleColor).SingleLine()
			if subtitle != "" {
				ui.Text(c, subtitle).FontSize(10.5).TextColor(subColor).SingleLine()
			}
		})
	})
	return btn.Clicked()
}
