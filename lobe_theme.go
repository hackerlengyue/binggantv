package main

import (
	"math"
	"runtime"
	"strings"

	s "github.com/egoist/mygo/style"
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
// Derived theme pairs are cached once via theme.DeriveTheme so theme.Scope preserves full Lobe
// token provenance and live Light <-> Dark reactivity without per-frame allocations.
type kankanDerivedThemePair struct {
	light *ui.Theme
	dark  *ui.Theme
}

func (p kankanDerivedThemePair) theme(dark bool) *ui.Theme {
	if dark {
		return p.dark
	}
	return p.light
}

var (
	kankanLobeTheme                         = buildKankanLobeTheme("")
	kankanLobeThemeWinZhHant                = buildKankanLobeTheme(kankanWindowsTraditionalChineseFont)
	kankanSidebarLobeTheme                  = buildKankanSidebarThemePair(kankanLobeTheme)
	kankanSidebarLobeThemeWinZhHant         = buildKankanSidebarThemePair(kankanLobeThemeWinZhHant)
	kankanTransparentSelectionTheme         = buildKankanTransparentSelectionThemePair(kankanLobeTheme)
	kankanTransparentSelectionThemeWinZhHant = buildKankanTransparentSelectionThemePair(kankanLobeThemeWinZhHant)
)

func buildKankanSidebarThemePair(base *theme.Config) kankanDerivedThemePair {
	derive := func(dark bool) *ui.Theme {
		return theme.DeriveTheme(base.Theme(dark), func(th *ui.Theme, tk *theme.Tokens) {
			th.Accent = tk.Fill
			th.AccentHover = tk.Fill
			th.AccentPressed = tk.Fill
			th.AccentText = tk.TextHeading
			th.InactiveAccent = tk.FillSecondary
			th.SurfacePressed = tk.FillSecondary
		})
	}
	return kankanDerivedThemePair{
		light: derive(false),
		dark:  derive(true),
	}
}

func kankanSidebarThemeFor(base *ui.Theme) *ui.Theme {
	pair := kankanSidebarLobeTheme
	if base != nil && base.Font == kankanWindowsTraditionalChineseFont {
		pair = kankanSidebarLobeThemeWinZhHant
	}
	return pair.theme(base != nil && base.Dark)
}

func mutateTransparentSelectionTheme(th *ui.Theme, _ *theme.Tokens) {
	th.Accent = s.Transparent
	th.InactiveAccent = s.RGBA(1, 0, 0, 0)
	th.SurfaceHover = s.Transparent
	th.SurfacePressed = s.Transparent
	th.Border = s.Transparent
}

func buildKankanTransparentSelectionThemePair(base *theme.Config) kankanDerivedThemePair {
	return kankanDerivedThemePair{
		light: theme.DeriveTheme(base.Theme(false), mutateTransparentSelectionTheme),
		dark:  theme.DeriveTheme(base.Theme(true), mutateTransparentSelectionTheme),
	}
}

func kankanTransparentSelectionThemeFor(base *ui.Theme) *ui.Theme {
	if base == nil {
		return nil
	}
	switch base {
	case kankanLobeTheme.Theme(false):
		return kankanTransparentSelectionTheme.light
	case kankanLobeTheme.Theme(true):
		return kankanTransparentSelectionTheme.dark
	case kankanLobeThemeWinZhHant.Theme(false):
		return kankanTransparentSelectionThemeWinZhHant.light
	case kankanLobeThemeWinZhHant.Theme(true):
		return kankanTransparentSelectionThemeWinZhHant.dark
	default:
		return theme.DeriveTheme(base, mutateTransparentSelectionTheme)
	}
}

func buildKankanLobeTheme(font string) *theme.Config {
	light := *theme.Light()
	dark := *theme.Dark()
	cfg := theme.NewConfig(light, dark)
	// Override the default yellow selection tint in place (preserving *ui.Theme
	// pointer identity for theme.TokensFor) so text selection remains legible in
	// both light and dark modes.
	cfg.Theme(false).Selection = light.Info.Alpha(0.24)
	cfg.Theme(true).Selection = dark.Info.Alpha(0.38)
	// Set the font on the registered *ui.Theme itself, so theme.TokensFor keeps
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

// staticStr adapts a plain string to the dynamic text functions the retained
// facade takes, so static call sites stay readable.
func staticStr(v string) func() string { return func() string { return v } }

// staticBool adapts a plain bool to the dynamic predicates the retained facade
// takes.
func staticBool(v bool) func() bool { return func() bool { return v } }

// dynStr makes a dynamic text function nil-safe: a nil one says nothing.
func lobeDynStr(v func() string) func() string {
	if v == nil {
		return staticStr("")
	}
	return v
}

// signalStr reads a language or appearance signal, nil-safe.
func lobeSignalStr(sig *ui.Signal[string]) string {
	if sig == nil {
		return ""
	}
	return sig.Get()
}

// trFunc adapts the app's i18n to the display boundary: each key becomes a
// function following the window's retained language signal, so translated text
// never freezes the language it was built in.
func trFunc(w *windowSignals) func(key string) func() string {
	var language *ui.Signal[string]
	var resolved *ui.Signal[i18n.Lang]
	if w != nil {
		language = w.appearance.language
		resolved = w.appearance.resolvedLang
	}
	return func(key string) func() string {
		return func() string {
			if resolved != nil {
				return i18n.TForLang(resolved.Get(), key)
			}
			return i18n.T(lobeSignalStr(language), key)
		}
	}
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

// lobeThemeChoice is the appearance and language a window's tokens follow.
type lobeThemeChoice struct {
	appearance   string
	language     string
	resolvedLang i18n.Lang
}

// applyAPTVTheme installs Kankan's Lobe tokens on the current window and keeps
// them current while the window stays mounted: a forced dark or light window
// pins its variant, every other window follows the system's appearance through
// the installed light/dark pair, so a live OS flip re-themes without a remount.
// The window's reading direction follows its language the same way.
func applyAPTVTheme(w *windowSignals, forceDark bool) {
	c := ui.Current()
	var appearance, language *ui.Signal[string]
	var resolved *ui.Signal[i18n.Lang]
	if w != nil {
		appearance = w.appearance.appearance
		language = w.appearance.language
		resolved = w.appearance.resolvedLang
	}
	ui.Watch(func() lobeThemeChoice {
		ch := lobeThemeChoice{
			appearance: lobeSignalStr(appearance),
			language:   lobeSignalStr(language),
		}
		if resolved != nil {
			ch.resolvedLang = resolved.Get()
		}
		return ch
	}, func(cur, _ lobeThemeChoice) {
		cfg := kankanLobeTheme
		localeHint := c.Locale()
		if cur.resolvedLang != "" {
			localeHint = string(cur.resolvedLang)
		}
		if shouldUseWindowsTraditionalChineseFont(runtime.GOOS, cur.language, localeHint) {
			cfg = kankanLobeThemeWinZhHant
		}
		if forceDark {
			c.SetTheme(cfg.Theme(true))
			return
		}
		switch cur.appearance {
		case "浅色":
			c.SetTheme(cfg.Theme(false))
		case "深色":
			c.SetTheme(cfg.Theme(true))
		default:
			// Follow the system's appearance with the pair, so live OS dark/light
			// flips re-theme the open window automatically.
			c.SetThemes(cfg.Theme(false), cfg.Theme(true))
		}
	})
	ui.Watch(func() ui.Direction {
		if resolved != nil {
			if i18n.IsRTL(resolved.Get()) {
				return ui.RightToLeft
			}
			return ui.LeftToRight
		}
		return lobeLangDirection(lobeSignalStr(language))
	}, func(dir ui.Direction, _ ui.Direction) {
		c.Root().Direction(dir)
	})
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

// lobeCurrentDirection captures the current window's reading direction as a
// tracked read, or left to right outside any window: a facade helper probed
// without a view still answers.
func lobeCurrentDirection() (dir func() ui.Direction) {
	defer func() {
		if recover() != nil {
			dir = func() ui.Direction { return ui.LeftToRight }
		}
	}()
	c := ui.Current()
	return c.Direction
}

// lobeDirectionalIcon returns either icon depending on the reading direction of
// the window: forward is right in an LTR window and left in an RTL one, so an
// affordance that points along the line never points backwards. The returned
// function follows the direction as a binding.
func lobeDirectionalIcon(ltr, rtl *ui.SVG) func() *ui.SVG {
	dir := lobeCurrentDirection()
	return func() *ui.SVG {
		if dir() == ui.RightToLeft {
			return rtl
		}
		return ltr
	}
}

// lobeDisclosureChevron returns the horizontal chevron that points the way a
// disclosure row opens in the window's reading direction (BUG-065): forward is
// left in an Arabic window, so the collapsed affordance flips with it.
func lobeDisclosureChevron() func() *ui.SVG {
	return lobeDirectionalIcon(lucide.ChevronRight(), lucide.ChevronLeft())
}

// lobeBackIcon and lobeForwardIcon are the browser's history arrows in the
// reading direction of the window: Back goes toward the start of the line and
// Forward away from it, so RTL swaps the two glyphs (BUG-065).
func lobeBackIcon() func() *ui.SVG {
	return lobeDirectionalIcon(lucide.ArrowLeft(), lucide.ArrowRight())
}

func lobeForwardIcon() func() *ui.SVG {
	return lobeDirectionalIcon(lucide.ArrowRight(), lucide.ArrowLeft())
}

// titleBarEdgeInsets returns the physical (left, right) OS titlebar button insets
// that intrude on either the leading (sidebar) or trailing (content) pane of a
// split window. MyGo's s.Padding(top, right, bottom, left) uses physical edges
// while ui.Split flips leading/trailing horizontally in RTL, so RTL swaps which
// pane sits against bar.Left (macOS traffic lights) and bar.Right (Windows
// captions).
func titleBarEdgeInsets(dir ui.Direction, bar ui.TitleBar, isLeadingPane bool) (left, right float32) {
	if dir == ui.RightToLeft {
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

// lobeIconButton is a bare Lobe-styled button base with one icon, shared by the
// action-icon facades.
func lobeIconButton(svg *ui.SVG, props action.ActionIconProps, disabled func() bool) ui.Element {
	btn := ui.ButtonBase()
	if disabled != nil {
		btn.Disabled(disabled)
		btn.Style(s.When(disabled, s.Cursor(s.CursorDefault)))
	}
	btn = action.StyleActionIcon(btn, svg, props)
	btn.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		if disabled != nil && disabled() {
			return s.Of(
				s.Background(s.Transparent),
				s.BorderColor(s.Transparent),
				s.TextColor(tk.TextTertiary),
			)
		}
		return s.Attr{}
	}))
	return btn
}

// lobeActionIcon renders a compact Lobe ActionIcon (28x28) suitable for window
// titlebars and toolbars. The returned element carries onClick.
func lobeActionIcon(svg *ui.SVG, title func() string, active, disabled func() bool, onClick func()) ui.Element {
	btn := lobeIconButton(svg, action.ActionIconProps{
		Variant:    action.ActionIconBorderless,
		BlockSize:  28,
		GlyphSize:  15,
		ActiveWhen: active,
		TitleText:  title,
	}, disabled)
	if onClick != nil {
		btn.OnClick(onClick)
	}
	return btn
}

// lobeStyledActionIcon is lobeActionIcon with a full Lobe ActionIconProps.
func lobeStyledActionIcon(svg *ui.SVG, props action.ActionIconProps, disabled func() bool) ui.Element {
	return lobeIconButton(svg, props, disabled)
}

// lobeButton renders a Lobe Button whose disabled state follows disabled.
func lobeButton[L ui.StringValue](label L, props action.ButtonProps, disabled func() bool) ui.Element {
	btn := ui.ButtonBase()
	if disabled != nil {
		btn.Disabled(disabled)
	}
	btn = action.StyleButton(btn, label, props)
	if disabled != nil {
		btn.Style(s.When(disabled, s.Cursor(s.CursorDefault)))
	}
	return btn
}

// lobeToolbarSearchWithShortcut renders a Lobe-shaped SearchBar that focuses
// itself from anywhere in the window on shortKey (as display.Hotkey takes it,
// "mod+f"), showing the tag while it stays empty and unfocused. The field is
// mounted once, so the caret survives the hint changing with bindings, focus,
// popovers or the window's width.
func lobeToolbarSearchWithShortcut(query *ui.Signal[string], placeholder, label, shortKey func() string, w, minW float32) *ui.TextInputElement {
	return lobeToolbarSearch(query, placeholder, label, nil, shortKey, true, w, minW)
}

// lobeToolbarSearch renders a Lobe-shaped SearchBar with an optional shortcut
// hint tag. When registerShortcut is false, the caller owns the keyboard
// shortcut registration (e.g. via bindMainShortcut) while the tag stays reactive.
func lobeToolbarSearch(query *ui.Signal[string], placeholder, label, clearLabel, shortKey func() string, registerShortcut bool, w, minW float32) *ui.TextInputElement {
	if query == nil {
		query = ui.NewSignal("")
	}
	placeholder = lobeDynStr(placeholder)
	label = lobeDynStr(label)
	var in *ui.TextInputElement
	ui.Column().Style(s.Width(w), s.MinWidth(minW), s.Shrink(1)).Children(func() {
		root := ui.Row().Style(
			s.Width(s.Fill),
			s.MinHeight(24),
			s.PaddingX(8),
			s.Gap(4),
			s.Align(s.Center),
			s.FontSize(12),
			s.Cursor(s.CursorText),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				return s.Of(
					s.Background(tk.FillTertiary),
					s.Radius(tk.BorderRadiusSM),
					s.TextColor(tk.Text),
					s.Hover(s.Background(tk.FillSecondary)),
				)
			}),
		)
		root.Children(func() {
			ui.Icon(lucide.Search()).Style(
				s.MarginEnd(4),
				s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextPlaceholder) }),
			)
			in = ui.TextInputBase(query)
			in.Placeholder(placeholder)
			in.Label(label)
			in.FocusRing(false)
			c := ui.Current()
			in.OnKey(func(ev ui.KeyEvent) bool {
				if ev.Key == ui.KeyEscape && ev.Mods == 0 && !in.Composing() && query.Peek() != "" && in.Focused() && c.FocusTakesText() {
					query.Set("")
					in.SetChanged()
					return true
				}
				return false
			})
			in.Style(
				s.Grow(1),
				s.MinWidth(0),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.PlaceholderColor(tk.TextPlaceholder) }),
			)
			resolvedClearLabel := clearLabel
			if resolvedClearLabel == nil {
				resolvedClearLabel = func() string { return i18n.T(c.Locale(), "清除") }
			}
			ui.Show(func() bool { return query.Get() != "" }, func() {
				clear := ui.ButtonBase()
				clear.TabStop(false).KeepFocus()
				clear.Label(resolvedClearLabel)
				clear.Style(
					s.Width(16),
					s.Height(16),
					s.Radius(8),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.NoShrink(true),
					s.Cursor(s.CursorPointer),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Of(
							s.TextColor(tk.TextTertiary),
							s.Hover(s.TextColor(tk.TextSecondary)),
						)
					}),
				)
				clear.OnClick(func() {
					query.Set("")
					// The app cleared the text: tell the input's OnChange that
					// the user edited it.
					in.SetChanged()
					in.Focus()
				})
				clear.Children(func() { ui.Icon(lucide.CircleX()).Style(s.FontSize(14)) })
			}, func() {
				ui.Show(func() bool { return !in.Focused() }, func() {
					ui.Show(func() bool { return shortKey != nil && shortKey() != "" }, func() {
						display.Hotkey(func() string { return shortKey() }, display.HotkeyProps{
							Compact: true,
							Size:    theme.Small,
						}).Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
					})
				})
			})
		})
		root.OnPointer(func(ev ui.PointerEvent) {
			if ev.Kind == ui.PointerPress && ev.Button == 0 && in != nil && !in.FocusWithin() {
				in.Focus()
			}
		})
		if registerShortcut && shortKey != nil {
			ui.DynamicOn(func() string { return shortKey() }, func(keys string) {
				if keys == "" {
					return
				}
				if mods, key, ok := display.HotkeyBinding(keys, display.HotkeyAuto); ok {
					bareOrShiftOnly := normalizeShortcutModifiers(mods)&^ui.Shift == 0
					ui.Shortcut(mods, key, func() {
						if bareOrShiftOnly && ui.Current().FocusTakesText() {
							return
						}
						in.Focus()
					})
				}
			})
		}
	})
	return in
}

// lobeFieldColumn starts the wrapper of a Lobe field: full width unless width says otherwise, and
// disabled as a whole when disabled so its hover border and I-beam cursor never answer.
func lobeFieldColumn(width float32, disabled func() bool) ui.Element {
	col := ui.Column()
	if width > 0 {
		col.Style(s.Width(width))
	} else {
		col.Style(s.Width(s.Fill))
	}
	if disabled != nil {
		// Disabled alone dims to half; show the field at 65% instead, so it still reads as
		// unavailable without turning illegible, and swap the text input's I-beam for the arrow.
		col.Disabled(disabled).DimDisabled(false)
		col.Style(s.When(disabled, s.Opacity(0.65), s.Cursor(s.CursorDefault)))
	}
	return col
}

// lobeInput renders a full-width Lobe outlined text input.
func lobeInput(value *ui.Signal[string], placeholder func() string, disabled, invalid func() bool) *ui.TextInputElement {
	var in *ui.TextInputElement
	lobeFieldColumn(0, disabled).Children(func() {
		in = field.Input(value, field.InputProps{
			Variant:         field.InputOutlined,
			Size:            theme.Middle,
			PlaceholderText: placeholder,
			InvalidWhen:     invalid,
		})
		if disabled != nil {
			in.Element.Disabled(disabled).DimDisabled(false)
			in.Style(s.When(disabled, s.Cursor(s.CursorDefault)))
		}
	})
	return in
}

// lobePasswordInput renders a full-width Lobe password input with visibility toggle.
func lobePasswordInput(value *ui.Signal[string], placeholder func() string, disabled, invalid func() bool) *ui.TextInputElement {
	var in *ui.TextInputElement
	lobeFieldColumn(0, disabled).Children(func() {
		in = field.InputPassword(value, field.InputProps{
			Variant:         field.InputOutlined,
			Size:            theme.Middle,
			PlaceholderText: placeholder,
			InvalidWhen:     invalid,
		})
		if disabled != nil {
			in.Element.Disabled(disabled).DimDisabled(false)
			in.Style(s.When(disabled, s.Cursor(s.CursorDefault)))
		}
	})
	return in
}

// lobeTextArea renders a full-width Lobe outlined text area.
func lobeTextArea(value *ui.Signal[string], placeholder func() string, minRows, maxRows int, disabled, invalid func() bool) *ui.TextAreaElement {
	var area *ui.TextAreaElement
	lobeFieldColumn(0, disabled).Children(func() {
		area = field.TextArea(value, field.TextAreaProps{
			Variant:         field.InputOutlined,
			PlaceholderText: placeholder,
			MinRows:         minRows,
			MaxRows:         maxRows,
			InvalidWhen:     invalid,
		})
		if disabled != nil {
			area.Element.Disabled(disabled).DimDisabled(false)
			area.Style(s.When(disabled, s.Cursor(s.CursorDefault)))
		}
	})
	return area
}

// lobeNumberInput renders a compact Lobe InputNumber whose user commits arrive
// through onChange. Stepper controls are hidden while disabled, and NaN/Inf
// values are replaced so persisted JSON stays valid.
func lobeNumberInput(value *ui.Signal[float64], minVal, maxVal, step float64, disabled func() bool, onChange func(float64)) ui.Element {
	return lobeNumberInputSized(value, minVal, maxVal, step, 116, disabled, onChange)
}

// lobeNumberInputSized is lobeNumberInput at width, for the narrow two-column config forms: 0 fills it.
func lobeNumberInputSized(value *ui.Signal[float64], minVal, maxVal, step float64, width float32, disabled func() bool, onChange func(float64)) ui.Element {
	if value != nil {
		// Keep the bound value finite and in range, whoever wrote it.
		ui.Watch(value.Get, func(v, _ float64) {
			switch {
			case math.IsNaN(v) || math.IsInf(v, 0):
				value.Set(minVal)
			case minVal != maxVal && v < minVal:
				value.Set(minVal)
			case minVal != maxVal && v > maxVal:
				value.Set(maxVal)
			}
		})
	}
	var in ui.Element
	lobeFieldColumn(width, disabled).Children(func() {
		in = field.InputNumber(value, field.InputNumberProps{
			Min:          minVal,
			Max:          maxVal,
			Step:         step,
			Variant:      field.InputOutlined,
			Size:         theme.Middle,
			DisabledWhen: disabled,
			OnChange:     onChange,
		})
	})
	if in.Valid() && disabled != nil {
		in.Disabled(disabled).DimDisabled(false)
		in.Style(s.When(disabled, s.Cursor(s.CursorDefault)))
	}
	return in
}

// lobeSelectOptions renders a Lobe Select bound to selected using explicit Value/Label pairs
// (so options with duplicate display labels remain uniquely selectable by ID).
func lobeSelectOptions(selected *ui.Signal[string], options func() []field.SelectOption, width float32, disabled func() bool, onChange func(string)) ui.Element {
	sel := field.Select(selected, field.SelectProps{
		OptionsSource: options,
		Variant:       field.InputOutlined,
		Size:          theme.Middle,
		DisabledWhen:  disabled,
		OnChange:      onChange,
	})
	if disabled != nil {
		sel.DimDisabled(false)
		sel.Style(s.When(disabled, s.Opacity(0.65), s.Cursor(s.CursorDefault)))
	}
	if width > 0 {
		sel.Style(s.Width(width))
	} else {
		sel.Style(s.Width(s.Fill))
	}
	return sel
}

// lobeSelectString renders a Lobe Select bound to selected from a list of string options.
func lobeSelectString(selected *ui.Signal[string], options func() []string, width float32, disabled func() bool, onChange func(string)) ui.Element {
	var source func() []field.SelectOption
	if options != nil {
		source = func() []field.SelectOption {
			names := options()
			opts := make([]field.SelectOption, len(names))
			for i, name := range names {
				opts[i] = field.SelectOption{Value: name, Label: name}
			}
			return opts
		}
	}
	return lobeSelectOptions(selected, source, width, disabled, onChange)
}

// lobeModal wraps MyGo's retained DialogBase with Lobe UI's elevated surface,
// border, and 12px radius. onDismiss runs once on every open -> closed
// transition, whether the user dismissed the dialog or the app closed it.
func lobeModal(open *ui.Signal[bool], onDismiss func(), fn func()) {
	lobeModalKeyed("", open, onDismiss, fn)
}

// lobeModalKeyed is lobeModal with a stable key, keying the panel only while it
// is open: a closed dialog builds no element, so its key can never be claimed by
// the next sibling built.
func lobeModalKeyed(key string, open *ui.Signal[bool], onDismiss func(), fn func()) {
	if open == nil {
		return
	}
	ui.DialogBase(open, func(_, panel ui.Element) {
		panel.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Background(tk.BgElevated),
				s.BorderWidth(1),
				s.BorderColor(tk.Border),
				s.Radius(tk.BorderRadiusLG),
				s.Padding(18, 20),
				s.MinWidth(280),
				s.MaxWidth(s.Percent(92)),
				s.Gap(12),
			)
		}))
		if key != "" {
			panel.Key(key)
		}
		if fn != nil {
			panel.Children(fn)
		}
	})
	ui.Watch(func() bool { return open.Get() }, func(cur, prev bool) {
		if prev && !cur && onDismiss != nil {
			onDismiss()
		}
	})
}

// lobeModalHeader renders a clean Lobe modal title row with optional loading spinner and close button.
func lobeModalHeader(title func() string, busy func() bool, closeKey string, closeLabel func() string, onClose func()) {
	title = lobeDynStr(title)
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
		ui.Text(title).Style(
			s.FontSize(16),
			s.FontWeight(s.Semibold),
			s.Grow(1),
			s.MinWidth(0),
			s.Shrink(1),
			s.SingleLine(true),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
		)
		if busy != nil {
			ui.Show(busy, func() {
				feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.AlignSelf(s.Center), s.NoShrink(true))
			})
		}
		closeBtn := lobeButton(lobeDynStr(closeLabel), action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}, nil)
		closeBtn.Style(s.NoShrink(true))
		if closeKey != "" {
			closeBtn.Key(closeKey)
		}
		if onClose != nil {
			closeBtn.OnClick(onClose)
		}
	})
	layout.Divider(layout.DividerProps{})
}

// lobeTag renders a crisp small Lobe Tag pill.
func lobeTag[L ui.StringValue](label L, color display.TagColor, variant display.TagVariant) ui.Element {
	return display.Tag(label, display.TagProps{
		Color:   color,
		Variant: variant,
		Size:    theme.Small,
		Round:   false,
	})
}

// lobeSettingsGroup renders an APTV-style grouped Lobe settings card with an optional subtle header above it.
func lobeSettingsGroup(title func() string, body func()) {
	ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
		if title != nil {
			ui.Show(func() bool { return title() != "" }, func() {
				ui.Text(title).Style(
					s.FontSize(12),
					s.FontWeight(s.Semibold),
					s.PaddingX(12),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
			})
		}
		layout.Block(layout.BlockProps{
			Variant: layout.BlockOutlined,
		}).Style(
			s.Width(s.Fill),
			s.Overflow(s.Clip),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Radius(tk.BorderRadiusLG) }),
		).Children(func() {
			ui.Column().Style(s.Width(s.Fill)).Children(func() {
				if body != nil {
					body()
				}
			})
		})
	})
}

// lobeSettingsRow renders a compact horizontal Settings row (label + optional short description on left,
// trailing control on right) separated cleanly by hairline dividers inside lobeSettingsGroup.
func lobeSettingsRow(label, desc func() string, showDivider bool, trailing func()) {
	if showDivider {
		layout.Divider(layout.DividerProps{})
	}
	label = lobeDynStr(label)
	ui.Row().Style(s.Width(s.Fill), s.Padding(11, 14), s.Align(s.Center), s.Gap(12)).Children(func() {
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
			ui.Text(label).Style(
				s.FontSize(13.5),
				s.FontWeight(s.Medium),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
			)
			if desc != nil {
				ui.Show(func() bool { return desc() != "" }, func() {
					ui.Text(desc).Style(
						s.FontSize(11.5),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
					)
				})
			}
		})
		if trailing != nil {
			ui.Row().Style(s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(trailing)
		}
	})
}

// lobeSettingsSwitchRow renders a Settings row whose label and trailing Switch both toggle val cleanly.
func lobeSettingsSwitchRow(key string, label, desc func() string, val *ui.Signal[bool], showDivider bool, onChange func(bool)) {
	lobeSettingsSwitchRowWithLabel(key, label, desc, nil, val, showDivider, nil, onChange)
}

// lobeSettingsSwitchRowDisabled is lobeSettingsSwitchRow with an explicit disabled state.
func lobeSettingsSwitchRowDisabled(key string, label, desc func() string, val *ui.Signal[bool], showDivider bool, disabled func() bool, onChange func(bool)) {
	lobeSettingsSwitchRowWithLabel(key, label, desc, nil, val, showDivider, disabled, onChange)
}

// lobeSettingsSwitchRowWithLabel renders a single-tab-stop Settings switch row whose label and
// trailing Switch both toggle val while preserving a distinct accessible switchLabel when needed.
// onChange hears only user edits: clicking the label row reports the value it set, and the
// Switch reports its own user change, never a programmatic signal update.
func lobeSettingsSwitchRowWithLabel(key string, label, desc, switchLabel func() string, val *ui.Signal[bool], showDivider bool, disabled func() bool, onChange func(bool)) {
	if showDivider {
		layout.Divider(layout.DividerProps{})
	}
	if val == nil {
		return
	}
	label = lobeDynStr(label)
	row := ui.Row().Key(key+"-row").Style(
		s.Width(s.Fill),
		s.Padding(11, 14),
		s.Align(s.Center),
		s.Gap(12),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			if disabled != nil && disabled() {
				return s.Of(s.Opacity(0.65), s.Cursor(s.CursorDefault))
			}
			return s.Of(s.Hover(s.Background(tk.FillTertiary)))
		}),
	)
	if disabled != nil {
		row.Disabled(disabled).DimDisabled(false)
	}
	row.Children(func() {
		lblBtn := ui.ButtonBase().Key(key+"-row-lbl").Style(
			s.Direction(s.Vertical),
			s.Grow(1),
			s.MinWidth(0),
			s.Align(s.Start),
			s.Gap(2),
			s.Cursor(s.CursorPointer),
		).TabStop(false).Label(label)
		if disabled != nil {
			lblBtn.Disabled(disabled).DimDisabled(false)
			lblBtn.Style(s.When(disabled, s.Cursor(s.CursorDefault)))
		}
		lblBtn.OnClick(func() {
			if disabled != nil && disabled() {
				return
			}
			next := !val.Peek()
			val.Set(next)
			if onChange != nil {
				onChange(next)
			}
		})
		lblBtn.Children(func() {
			ui.Text(label).Style(
				s.FontSize(13.5),
				s.FontWeight(s.Medium),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
			)
			if desc != nil {
				ui.Show(func() bool { return desc() != "" }, func() {
					ui.Text(desc).Style(
						s.FontSize(11.5),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
					)
				})
			}
		})
		labelText := func() string {
			if switchLabel != nil {
				if name := switchLabel(); name != "" {
					return name
				}
			}
			return label()
		}
		sw := choice.Switch(val, choice.SwitchProps{LabelText: labelText})
		sw.OnChange(func() {
			if onChange != nil {
				onChange(val.Peek())
			}
		})
		if disabled != nil {
			sw.Disabled(disabled).DimDisabled(false)
			sw.Style(s.When(disabled, s.Cursor(s.CursorDefault)))
		}
	})
}

// lobeSettingsLinkRow renders a clickable disclosure row inside a Settings group card.
func lobeSettingsLinkRow(key string, label, desc, value func() string, showDivider bool, onClick func()) ui.Element {
	if showDivider {
		layout.Divider(layout.DividerProps{})
	}
	label = lobeDynStr(label)
	btn := ui.ButtonBase().Key(key).Style(
		s.Width(s.Fill),
		s.Padding(11, 14),
		s.Align(s.Center),
		s.Justify(s.Start),
		s.Gap(12),
		s.Cursor(s.CursorPointer),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			// Hover uses a subtler fill so the hovered row stays distinct from a
			// selected one.
			return s.Of(
				s.Hover(s.Background(tk.FillTertiary)),
				s.Pressed(s.Background(tk.FillSecondary)),
			)
		}),
	).Label(label)
	if onClick != nil {
		btn.OnClick(onClick)
	}
	btn.Children(func() {
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
			ui.Text(label).Style(
				s.FontSize(13.5),
				s.FontWeight(s.Medium),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
			)
			if desc != nil {
				ui.Show(func() bool { return desc() != "" }, func() {
					ui.Text(desc).Style(
						s.FontSize(11.5),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
					)
				})
			}
		})
		if value != nil {
			ui.Show(func() bool { return value() != "" }, func() {
				ui.Text(value).Style(
					s.FontSize(12.5),
					s.SingleLine(true),
					s.MaxWidth(160),
					s.MinWidth(0),
					s.Shrink(1),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
			})
		}
		ui.Icon(lobeDisclosureChevron()).Style(
			s.FontSize(14),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextQuaternary) }),
		)
	})
	return btn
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
func lobeSettingsNavRow(key string, icon *ui.SVG, badgeBg s.Color, title, subtitle func() string, active, danger func() bool, onClick func()) ui.Element {
	title = lobeDynStr(title)
	activeNow := func() bool { return active != nil && active() }
	dangerNow := func() bool { return danger != nil && danger() }
	btn := ui.ButtonBase().Key(key).Style(
		s.Width(s.Fill),
		s.Padding(6, 10),
		s.Align(s.Center),
		s.Justify(s.Start),
		s.Gap(10),
		s.Cursor(s.CursorPointer),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			// The active row uses the native Lobe/macOS selection fill, not the brand
			// color: every badge keeps its own hue, and the title stays legible in both
			// appearances. Hover uses a subtler FillTertiary so the hovered item stays
			// visually distinct from the selected category.
			if activeNow() {
				return s.Of(
					s.Radius(tk.BorderRadius),
					s.Background(tk.FillSecondary),
					s.Hover(s.Background(tk.FillSecondary)),
					s.Pressed(s.Background(tk.Fill)),
				)
			}
			return s.Of(
				s.Radius(tk.BorderRadius),
				s.Background(s.Transparent),
				s.Hover(s.Background(tk.FillTertiary)),
				s.Pressed(s.Background(tk.Fill)),
			)
		}),
	).Label(title)
	if onClick != nil {
		btn.OnClick(onClick)
	}
	btn.Children(func() {
		ui.Box().Style(
			s.Width(24),
			s.Height(24),
			s.Radius(6),
			s.Align(s.Center),
			s.Justify(s.Center),
			s.NoShrink(true),
			s.Background(badgeBg),
		).Children(func() {
			ui.Icon(icon).Style(s.FontSize(14), s.TextColor(s.Hex("#FFFFFF")))
		})
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
			ui.Text(title).Style(
				s.FontSize(sidebarNavFontSize),
				s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					fg := tk.Text
					if activeNow() {
						fg = tk.TextHeading
					}
					if dangerNow() {
						fg = tk.Error
					}
					return s.Of(
						s.FontWeight(sidebarNavWeight(activeNow())),
						s.TextColor(fg),
					)
				}),
			)
			if subtitle != nil {
				ui.Show(func() bool { return subtitle() != "" }, func() {
					ui.Text(subtitle).Style(
						s.FontSize(10.5),
						s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
					)
				})
			}
		})
	})
	return btn
}
