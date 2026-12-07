package main

import (
	"math"
	"runtime"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
)

// kankanWindowsTraditionalChineseFont is the Windows font list for Traditional
// Chinese. MyGo's theme leaves Font empty, so DirectWrite picks fallback faces by
// the UI locale: with zh-Hant or zh-HK it reaches Microsoft JhengHei UI / PMingLiU,
// whose regular strokes look markedly fainter than Microsoft YaHei UI's. Naming
// YaHei before the Traditional faces puts it first in DirectWrite's fallback chain
// for CJK glyphs while Segoe UI stays the Latin face.
const kankanWindowsTraditionalChineseFont = "Segoe UI, Microsoft YaHei UI, Microsoft YaHei, Microsoft JhengHei UI, Microsoft JhengHei"

// kankanLobeTheme configures Lobe MyGo's authentic light and dark design tokens once for the app lifetime.
// A second Config is registered for Windows Traditional Chinese, where the font fallback must differ.
var (
	kankanLobeTheme          = buildKankanLobeTheme("")
	kankanLobeThemeWinZhHant = buildKankanLobeTheme(kankanWindowsTraditionalChineseFont)
)

func buildKankanLobeTheme(font string) *theme.Config {
	light := *theme.Light()
	dark := *theme.Dark()
	cfg := theme.NewConfig(light, dark)
	// Override the default yellow selection tint in place (preserving *ui.Theme
	// pointer identity for theme.TokensOf) so text selection remains legible in
	// both light and dark modes.
	cfg.Theme(false).Selection = light.Info.Alpha(0.24)
	cfg.Theme(true).Selection = dark.Info.Alpha(0.38)
	// Set the font on the registered *ui.Theme itself, so theme.TokensOf keeps
	// resolving this Config's tokens by pointer identity.
	if font != "" {
		cfg.Theme(false).Font = font
		cfg.Theme(true).Font = font
	}
	// Match Lobe ScrollArea's slim translucent scrollbar across native ui.List views.
	cfg.Theme(false).ScrollbarStyle = ui.ScrollbarStyle{
		TrackWidth: 8,
		ThumbWidth: 4,
		MinLength:  28,
		Thumb:      light.TextQuaternary.Alpha(0.55),
		Hover:      light.TextTertiary.Alpha(0.8),
		Active:     light.TextSecondary.Alpha(0.9),
	}
	cfg.Theme(true).ScrollbarStyle = ui.ScrollbarStyle{
		TrackWidth: 8,
		ThumbWidth: 4,
		MinLength:  28,
		Thumb:      dark.TextQuaternary.Alpha(0.55),
		Hover:      dark.TextTertiary.Alpha(0.8),
		Active:     dark.TextSecondary.Alpha(0.9),
	}
	return cfg
}

// isTraditionalChineseLanguage reports whether a UI language setting or BCP 47
// locale names Traditional Chinese (zh-Hant, zh-HK and the regional spellings).
func isTraditionalChineseLanguage(tag string) bool {
	s := strings.TrimSpace(tag)
	if s == "" {
		return false
	}
	switch s {
	case "繁體中文", "繁體中文（香港）", "繁體中文(香港)", "繁體中文（台灣）", "繁體中文(台灣)",
		"繁體中文（澳門）", "繁體中文(澳門)", "粵語", "粤语":
		return true
	}
	switch i18n.ResolveLanguage(s) {
	case i18n.LangZhHant, i18n.LangZhHK:
		return true
	}
	return false
}

// shouldUseWindowsTraditionalChineseFont reports whether the Windows font list for
// Traditional Chinese should be used. An explicit language setting decides; with
// follow-system the locale the window resolved decides.
func shouldUseWindowsTraditionalChineseFont(goos, langSetting, contextLocale string) bool {
	if goos != "windows" {
		return false
	}
	lang := strings.TrimSpace(langSetting)
	if lang == "" || lang == i18n.FollowSystem {
		lang = strings.TrimSpace(contextLocale)
	}
	return isTraditionalChineseLanguage(lang)
}

// selectKankanLobeTheme picks the Lobe theme for the appearance and language.
// currentDark is the window's appearance before forceDark or an explicit
// appearance setting overrides it.
func selectKankanLobeTheme(goos string, currentDark, forceDark bool, appearance, langSetting, contextLocale string) *ui.Theme {
	dark := currentDark
	switch {
	case forceDark || appearance == "深色":
		dark = true
	case appearance == "浅色":
		dark = false
	}
	cfg := kankanLobeTheme
	if shouldUseWindowsTraditionalChineseFont(goos, langSetting, contextLocale) {
		cfg = kankanLobeThemeWinZhHant
	}
	return cfg.Theme(dark)
}

// applyAPTVTheme applies Lobe MyGo's light or dark theme to the frame so every Lobe component
// and every native MyGo widget (Sidebar, GridView, List, Video, ContextMenu) share the exact tokens.
// The optional lang is the persisted language setting; without it the window locale decides.
func applyAPTVTheme(c *ui.Context, forceDark bool, appearance string, lang ...string) *ui.Theme {
	langSetting := ""
	if len(lang) > 0 {
		langSetting = lang[0]
	}
	th := selectKankanLobeTheme(runtime.GOOS, c.Theme().Dark, forceDark, appearance, langSetting, c.Locale())
	c.SetTheme(th)
	return th
}

func lobeTokens(c *ui.Context) *theme.Tokens {
	return theme.TokensOf(c)
}

// lobeLangDirection resolves the reading direction of a UI language setting: a
// right-to-left language such as Arabic lays the whole interface out from the
// right, every other language from the left.
func lobeLangDirection(lang string) ui.Direction {
	if i18n.IsRTL(i18n.ResolveLanguage(lang)) {
		return ui.RightToLeft
	}
	return ui.LeftToRight
}

// applyLanguageDirection lays the window's root element out in the direction its
// language reads. It must run before the view builds any child, so every element
// (and every popup attached to it) inherits the direction.
func applyLanguageDirection(c *ui.Context, lang string) ui.Direction {
	dir := lobeLangDirection(lang)
	if c != nil {
		c.Root().Direction(dir)
	}
	return dir
}

// lobeApplyLangDirection is applyLanguageDirection under the Lobe-prefixed name
// used by the window wrappers, so a language change reaches every window.
func lobeApplyLangDirection(c *ui.Context, lang string) ui.Direction {
	return applyLanguageDirection(c, lang)
}

// lobeDirectionalIcon returns either icon depending on the reading direction of
// the element being built: forward is right in an LTR window and left in an RTL
// one, so an affordance that points along the line never points backwards.
// A nil context (no element, as in a pure helper probe) reads as left to right.
func lobeDirectionalIcon(c *ui.Context, ltr, rtl *ui.SVG) *ui.SVG {
	if c != nil && c.Direction() == ui.RightToLeft {
		return rtl
	}
	return ltr
}

// lobeDisclosureChevron returns the horizontal chevron that points the way a
// disclosure row opens in the element's reading direction (BUG-065): forward is
// left in an Arabic window, so the collapsed affordance flips with it.
func lobeDisclosureChevron(c *ui.Context) *ui.SVG {
	return lobeDirectionalIcon(c, lucide.ChevronRight(), lucide.ChevronLeft())
}

// lobeBackIcon and lobeForwardIcon are the browser's history arrows in the
// reading direction of the window: Back goes toward the start of the line and
// Forward away from it, so RTL swaps the two glyphs (BUG-065).
func lobeBackIcon(c *ui.Context) *ui.SVG {
	return lobeDirectionalIcon(c, lucide.ArrowLeft(), lucide.ArrowRight())
}

func lobeForwardIcon(c *ui.Context) *ui.SVG {
	return lobeDirectionalIcon(c, lucide.ArrowRight(), lucide.ArrowLeft())
}

// titleBarEdgeInsets returns the physical (left, right) OS titlebar button insets
// that intrude on either the leading (sidebar) or trailing (content) pane of a
// split window. MyGo's Padding(top, right, bottom, left) uses physical edges while
// ui.Split flips leading/trailing horizontally in RTL, so RTL swaps which pane
// sits against bar.Left (macOS traffic lights) and bar.Right (Windows captions).
func titleBarEdgeInsets(c *ui.Context, bar ui.TitleBar, isLeadingPane bool) (left, right float32) {
	if c != nil && c.Direction() == ui.RightToLeft {
		if isLeadingPane {
			return 0, bar.Right
		}
		return bar.Left, 0
	}
	if isLeadingPane {
		return bar.Left, 0
	}
	return 0, bar.Right
}

// lobeActionIcon renders a compact Lobe ActionIcon (28x28) suitable for window titlebars and toolbars.
func lobeActionIcon(c *ui.Context, svg *ui.SVG, title string, active, disabled bool) bool {
	return lobeStyledActionIcon(c, svg, action.ActionIconProps{
		Variant:   action.ActionIconBorderless,
		BlockSize: 28,
		GlyphSize: 15,
		Active:    active,
		Title:     title,
	}, disabled).Clicked()
}

func lobeStyledActionIcon(c *ui.Context, svg *ui.SVG, props action.ActionIconProps, disabled bool) ui.Element {
	btn := action.StyleActionIcon(c, ui.ButtonBase(c).Disabled(disabled), svg, props)
	if btn.IsDisabled() {
		btn.Cursor(ui.CursorDefault).Background(ui.Transparent).Border(1, ui.Transparent).
			TextColor(lobeTokens(c).TextTertiary)
	}
	return btn
}

func lobeButton(c *ui.Context, label string, props action.ButtonProps, disabled bool) ui.Element {
	btn := action.StyleButton(c, ui.ButtonBase(c).Disabled(disabled), label, props)
	if btn.IsDisabled() {
		btn.Cursor(ui.CursorDefault)
	}
	return btn
}

// lobeToolbarSearchWithShortcut renders a Lobe SearchBar that focuses itself from anywhere in the
// window on shortKey (as display.Hotkey takes it, "mod+f"), showing the tag while it stays empty.
func lobeToolbarSearchWithShortcut(c *ui.Context, query *string, placeholder, label, shortKey string, w, minW float32) ui.Element {
	var in ui.Element
	ui.Column(c).Width(w).MinWidth(minW).Shrink(1).Children(func() {
		in = field.SearchBar(c, query, field.SearchBarProps{
			Placeholder: placeholder,
			ShortKey:    shortKey,
			Variant:     field.InputFilled,
			Size:        theme.Small,
		}).Label(label)
	})
	return in
}

// lobeFieldColumn starts the wrapper of a Lobe field: full width unless width says otherwise, and
// disabled as a whole when disabled so its hover border and I-beam cursor never answer.
func lobeFieldColumn(c *ui.Context, width float32, disabled bool) ui.Element {
	col := ui.Column(c)
	if width > 0 {
		col.Width(width)
	} else {
		col.FillWidth()
	}
	if !disabled {
		return col
	}
	// Disabled alone dims to half; show the field at 65% instead, so it still reads as unavailable
	// without turning illegible, and swap the text input's I-beam for the arrow.
	return col.Disabled(true).DimDisabled(false).Opacity(0.65).Cursor(ui.CursorDefault)
}

// lobeInput renders a full-width Lobe outlined text input.
func lobeInput(c *ui.Context, value *string, placeholder string, disabled, invalid bool) ui.Element {
	var in ui.Element
	lobeFieldColumn(c, 0, disabled).Children(func() {
		in = field.Input(c, value, field.InputProps{
			Variant:     field.InputOutlined,
			Size:        theme.Middle,
			Placeholder: placeholder,
			Invalid:     invalid,
		}).Disabled(disabled).DimDisabled(!disabled)
		if disabled {
			in.Cursor(ui.CursorDefault)
		}
	})
	return in
}

// lobePasswordInput renders a full-width Lobe password input with visibility toggle.
func lobePasswordInput(c *ui.Context, value *string, placeholder string, disabled, invalid bool) ui.Element {
	var in ui.Element
	lobeFieldColumn(c, 0, disabled).Children(func() {
		in = field.InputPassword(c, value, field.InputProps{
			Variant:     field.InputOutlined,
			Size:        theme.Middle,
			Placeholder: placeholder,
			Invalid:     invalid,
		}).Disabled(disabled).DimDisabled(!disabled)
		if disabled {
			in.Cursor(ui.CursorDefault)
		}
	})
	return in
}

// lobeTextArea renders a full-width Lobe outlined text area.
func lobeTextArea(c *ui.Context, value *string, placeholder string, minRows, maxRows int, disabled, invalid bool) ui.Element {
	var area ui.Element
	lobeFieldColumn(c, 0, disabled).Children(func() {
		area = field.TextArea(c, value, field.TextAreaProps{
			Variant:     field.InputOutlined,
			Placeholder: placeholder,
			MinRows:     minRows,
			MaxRows:     maxRows,
			Invalid:     invalid,
		}).Disabled(disabled).DimDisabled(!disabled)
		if disabled {
			area.Cursor(ui.CursorDefault)
		}
	})
	return area
}

// lobeNumberInput renders a compact Lobe InputNumber and returns true if *value changed this frame.
// Stepper controls are hidden when disabled, and NaN/Inf inputs are rejected so persisted JSON stays valid.
func lobeNumberInput(c *ui.Context, value *float64, minVal, maxVal, step float64, disabled bool) bool {
	return lobeNumberInputSized(c, value, minVal, maxVal, step, 116, disabled)
}

// lobeNumberInputSized is lobeNumberInput at width, for the narrow two-column config forms: 0 fills it.
func lobeNumberInputSized(c *ui.Context, value *float64, minVal, maxVal, step float64, width float32, disabled bool) bool {
	prev := *value
	if math.IsNaN(prev) || math.IsInf(prev, 0) {
		prev = minVal
		*value = prev
	}
	lobeFieldColumn(c, width, disabled).Children(func() {
		in := field.InputNumber(c, value, field.InputNumberProps{
			Min:        minVal,
			Max:        maxVal,
			Step:       step,
			NoControls: disabled,
			Variant:    field.InputOutlined,
			Size:       theme.Middle,
		}).Disabled(disabled).DimDisabled(!disabled)
		if disabled {
			in.Cursor(ui.CursorDefault)
		}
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
	if disabled {
		sel.DimDisabled(false).Opacity(0.65).Cursor(ui.CursorDefault)
	}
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
	if open == nil {
		return ui.Element{}
	}
	tk := lobeTokens(c)
	m := ui.Modal(c, open, fn)
	if *open || m.Dismissed() {
		m.Background(tk.BgElevated).Border(1, tk.Border).Radius(tk.BorderRadiusLG).Padding(18, 20)
	}
	return m
}

// lobeModalKeyed is lobeModal with a stable key, keying the modal only while it is open: a closed
// modal hands MyGo no element, so its key would otherwise be claimed by the next sibling built.
func lobeModalKeyed(c *ui.Context, key string, open *bool, fn func()) ui.Element {
	if open == nil || !*open {
		return ui.Element{}
	}
	return lobeModal(c.Key(key), open, fn)
}

// lobeModalHeader renders a clean Lobe modal title row with optional loading spinner and close button.
func lobeModalHeader(c *ui.Context, title string, busy bool, closeKey, closeLabel string, onClose func()) {
	tk := lobeTokens(c)
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
		ui.Text(c, title).FontSize(16).FontWeight(600).TextColor(tk.TextHeading).Grow(1).MinWidth(0).Shrink(1).SingleLine()
		if busy {
			feedback.Spin(c, feedback.SpinProps{Size: theme.Small}, nil).AlignSelf(ui.Center).Shrink(0)
		}
		if lobeButton(c.Key(closeKey), closeLabel, action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}, false).Shrink(0).Clicked() {
			onClose()
		}
	})
	layout.Divider(c, layout.DividerProps{})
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
			ui.Text(c, title).FontSize(12).FontWeight(600).TextColor(tk.TextDescription).PaddingX(12)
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
	return lobeSettingsSwitchRowWithLabel(c, key, label, desc, label, val, showDivider, false)
}

// lobeSettingsSwitchRowDisabled is lobeSettingsSwitchRow with an explicit disabled state.
func lobeSettingsSwitchRowDisabled(c *ui.Context, key, label, desc string, val *bool, showDivider, disabled bool) bool {
	return lobeSettingsSwitchRowWithLabel(c, key, label, desc, label, val, showDivider, disabled)
}

// lobeSettingsSwitchRowWithLabel renders a single-tab-stop Settings switch row whose label and
// trailing Switch both toggle *val while preserving a distinct accessible switchLabel when needed.
func lobeSettingsSwitchRowWithLabel(c *ui.Context, key, label, desc, switchLabel string, val *bool, showDivider, disabled bool) bool {
	tk := lobeTokens(c)
	if showDivider {
		layout.Divider(c, layout.DividerProps{})
	}
	if switchLabel == "" {
		switchLabel = label
	}
	prev := *val
	row := ui.Row(c.Key(key+"-row")).FillWidth().Padding(11, 14).AlignItems(ui.Center).Gap(12)
	if disabled {
		row.DimDisabled(false).Opacity(0.65).Cursor(ui.CursorDefault)
	} else if row.Hovered() {
		row.Background(tk.FillTertiary)
	}
	row.Children(func() {
		lblBtn := ui.ButtonBase(c.Key(key + "-row-lbl")).Column().Grow(1).MinWidth(0).AlignItems(ui.Start).Gap(2).
			TabStop(false).Label(label).Disabled(disabled).DimDisabled(false)
		if disabled {
			lblBtn.Cursor(ui.CursorDefault)
		} else {
			lblBtn.Cursor(ui.CursorPointer)
		}
		lblBtn.Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(tk.Text).SingleLine()
			if desc != "" {
				ui.Text(c, desc).FontSize(11.5).TextColor(tk.TextDescription)
			}
		})
		if !disabled && lblBtn.Clicked() {
			*val = !*val
		}
		sw := choice.Switch(c.Key(key), val, choice.SwitchProps{}).Label(switchLabel).Disabled(disabled).DimDisabled(false)
		if disabled {
			sw.Cursor(ui.CursorDefault)
		}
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
		btn.Background(tk.FillTertiary)
	}
	btn.Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, label).FontSize(13.5).FontWeight(500).TextColor(tk.Text).SingleLine()
			if desc != "" {
				ui.Text(c, desc).FontSize(11.5).TextColor(tk.TextDescription)
			}
		})
		if value != "" {
			ui.Text(c, value).FontSize(12.5).TextColor(tk.TextDescription).SingleLine().
				MaxWidth(160).MinWidth(0).Shrink(1)
		}
		ui.Icon(c, lobeDisclosureChevron(c)).FontSize(14).TextColor(tk.TextQuaternary)
	})
	return btn.Clicked()
}

// Shared sidebar navigation label metrics. The main APTV sidebar, its inline
// 设置 launcher, and the Settings rail render one type scale, so the two
// sidebars read as a single navigation system.
const (
	sidebarNavFontSize       float32 = 13
	sidebarNavWeightIdle     int     = 500
	sidebarNavWeightSelected int     = 600
)

// sidebarNavWeight reports the label weight of a sidebar navigation row for its
// selected state: 600 whenever the row is selected, independently of keyboard
// focus, and 500 otherwise.
func sidebarNavWeight(selected bool) int {
	if selected {
		return sidebarNavWeightSelected
	}
	return sidebarNavWeightIdle
}

// lobeSettingsNavRow renders an APTV-style rich icon-badge row in the Settings window sidebar.
func lobeSettingsNavRow(c *ui.Context, key string, icon *ui.SVG, badgeBg ui.Color, title, subtitle string, active, danger bool) bool {
	tk := lobeTokens(c)
	btn := ui.ButtonBase(c.Key(key)).Row().FillWidth().Padding(6, 10).AlignItems(ui.Center).Justify(ui.Start).Gap(10).
		Radius(tk.BorderRadius).Cursor(ui.CursorPointer).Label(title)
	// The active row uses the native Lobe/macOS selection fill, not the brand color: every badge keeps
	// its own hue, and the title stays legible in both appearances. Hover uses a subtler FillTertiary
	// so the hovered item stays visually distinct from the selected category.
	switch {
	case active && btn.Pressed():
		btn.Background(tk.Fill)
	case active:
		btn.Background(tk.FillSecondary)
	case btn.Pressed():
		btn.Background(tk.Fill)
	case btn.Hovered():
		btn.Background(tk.FillTertiary)
	}
	btn.Children(func() {
		iconBg := badgeBg
		iconFg := ui.Hex("#FFFFFF")
		ui.Box(c).Size(24, 24).Radius(6).Center().Shrink(0).Background(iconBg).Children(func() {
			ui.Icon(c, icon).FontSize(14).TextColor(iconFg)
		})
		ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
			titleColor := tk.Text
			subColor := tk.TextDescription
			if active {
				titleColor = tk.TextHeading
			}
			if danger {
				titleColor = tk.Error
			}
			ui.Text(c, title).FontSize(sidebarNavFontSize).FontWeight(sidebarNavWeight(active)).TextColor(titleColor).SingleLine()
			if subtitle != "" {
				ui.Text(c, subtitle).FontSize(10.5).TextColor(subColor).SingleLine()
			}
		})
	})
	return btn.Clicked()
}
