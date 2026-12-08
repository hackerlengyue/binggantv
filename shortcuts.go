package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime"
	"strings"
	"unicode"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/display"

	"binggantv/internal/i18n"
)

const kvKeyShortcuts = "shortcuts_v1"

// ShortcutScope distinguishes Main Window and Player Window keybinding domains.
// Identical bindings in different scopes do not conflict.
type ShortcutScope string

const (
	ScopeMain   ShortcutScope = "main"
	ScopePlayer ShortcutScope = "player"
)

// ShortcutBinding is a platform-portable modifier + key chord.
// A zero Key (ui.KeyUnknown) represents an explicitly unbound action ("").
type ShortcutBinding struct {
	Mods ui.Modifiers
	Key  ui.Key
}

// IsEmpty reports whether the binding is unbound.
func (b ShortcutBinding) IsEmpty() bool {
	return b.Key == ui.KeyUnknown
}

// ShortcutAction describes one rebindable action in the default catalog.
type ShortcutAction struct {
	ID      string
	Scope   ShortcutScope
	Label   string // zh-Hans i18n key
	Default ShortcutBinding
}

// ErrShortcutUnknownAction is returned for unrecognized shortcut action IDs.
var ErrShortcutUnknownAction = errors.New("unknown shortcut action")

// ShortcutReservedError reports that a binding uses a system- or mode-reserved key.
type ShortcutReservedError struct {
	Scope     ShortcutScope
	Binding   ShortcutBinding
	ReasonKey string // zh-Hans i18n key
}

func (e *ShortcutReservedError) Error() string {
	return fmt.Sprintf("reserved shortcut %q in scope %s: %s", e.Binding.String(), e.Scope, e.ReasonKey)
}

// ShortcutConflictError reports an intra-scope keybinding collision.
type ShortcutConflictError struct {
	Scope              ShortcutScope
	Binding            ShortcutBinding
	ExistingActionID   string
	ExistingActionName string // zh-Hans i18n key
}

func (e *ShortcutConflictError) Error() string {
	return fmt.Sprintf("shortcut %q conflicts with %s (%s)", e.Binding.String(), e.ExistingActionID, e.ExistingActionName)
}

var defaultShortcutCatalog = []ShortcutAction{
	// Main Window shortcuts (main.go)
	{ID: "main.toggle_sidebar", Scope: ScopeMain, Label: "切换侧边栏", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyBackslash}},
	{ID: "main.open_settings", Scope: ScopeMain, Label: "打开设置", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyComma}},
	{ID: "main.open_quick_play", Scope: ScopeMain, Label: "快速播放", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyL}},
	{ID: "main.focus_search", Scope: ScopeMain, Label: "聚焦搜索框", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyF}},
	{ID: "main.tab_1", Scope: ScopeMain, Label: "切换到第 1 个标签页", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.Key1}},
	{ID: "main.tab_2", Scope: ScopeMain, Label: "切换到第 2 个标签页", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.Key2}},
	{ID: "main.tab_3", Scope: ScopeMain, Label: "切换到第 3 个标签页", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.Key3}},
	{ID: "main.tab_4", Scope: ScopeMain, Label: "切换到第 4 个标签页", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.Key4}},
	{ID: "main.refresh", Scope: ScopeMain, Label: "刷新当前列表", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyR}},
	{ID: "main.add_config", Scope: ScopeMain, Label: "添加配置源", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyN}},
	{ID: "main.open_browser", Scope: ScopeMain, Label: "网页嗅探浏览器", Default: ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyB}},
	{ID: "main.open_split", Scope: ScopeMain, Label: "多画面分屏", Default: ShortcutBinding{Mods: ui.Cmd | ui.Shift, Key: ui.KeyM}},

	// Player Window shortcuts (player_window.go)
	{ID: "player.play_pause", Scope: ScopePlayer, Label: "播放 / 暂停", Default: ShortcutBinding{Key: ui.KeySpace}},
	{ID: "player.prev_channel", Scope: ScopePlayer, Label: "上一频道", Default: ShortcutBinding{Key: ui.KeyUp}},
	{ID: "player.next_channel", Scope: ScopePlayer, Label: "下一频道", Default: ShortcutBinding{Key: ui.KeyDown}},
	{ID: "player.seek_backward", Scope: ScopePlayer, Label: "快退 10 秒", Default: ShortcutBinding{Key: ui.KeyLeft}},
	{ID: "player.seek_forward", Scope: ScopePlayer, Label: "快进 10 秒", Default: ShortcutBinding{Key: ui.KeyRight}},
	{ID: "player.toggle_mute", Scope: ScopePlayer, Label: "静音切换", Default: ShortcutBinding{Key: ui.KeyM}},
	{ID: "player.toggle_hud", Scope: ScopePlayer, Label: "显示 / 隐藏控制栏", Default: ShortcutBinding{Key: ui.KeyH}},
	{ID: "player.toggle_fullscreen", Scope: ScopePlayer, Label: "切换全屏", Default: ShortcutBinding{Key: ui.KeyF}},
	{ID: "player.volume_up", Scope: ScopePlayer, Label: "增大音量", Default: ShortcutBinding{Key: ui.KeyEqual}},
	{ID: "player.volume_down", Scope: ScopePlayer, Label: "减小音量", Default: ShortcutBinding{Key: ui.KeyMinus}},
	{ID: "player.toggle_info", Scope: ScopePlayer, Label: "频道信息", Default: ShortcutBinding{Key: ui.KeyI}},
	{ID: "player.toggle_epg", Scope: ScopePlayer, Label: "节目单", Default: ShortcutBinding{Key: ui.KeyE}},
	{ID: "player.toggle_channel_list", Scope: ScopePlayer, Label: "频道列表", Default: ShortcutBinding{Key: ui.KeyC}},
	{ID: "player.toggle_pip", Scope: ScopePlayer, Label: "画中画 / 迷你模式", Default: ShortcutBinding{Key: ui.KeyP}},
	{ID: "player.toggle_pin", Scope: ScopePlayer, Label: "窗口置顶", Default: ShortcutBinding{Key: ui.KeyT}},
	{ID: "player.reconnect", Scope: ScopePlayer, Label: "重新连接", Default: ShortcutBinding{Key: ui.KeyR}},
}

var shortcutActionIndex = func() map[string]ShortcutAction {
	m := make(map[string]ShortcutAction, len(defaultShortcutCatalog))
	for _, act := range defaultShortcutCatalog {
		m[act.ID] = act
	}
	return m
}()

type shortcutKeyInfo struct {
	key     ui.Key
	token   string
	display string
	accel   string
}

var shortcutKeyTable = []shortcutKeyInfo{
	{ui.KeyA, "a", "A", "A"},
	{ui.KeyB, "b", "B", "B"},
	{ui.KeyC, "c", "C", "C"},
	{ui.KeyD, "d", "D", "D"},
	{ui.KeyE, "e", "E", "E"},
	{ui.KeyF, "f", "F", "F"},
	{ui.KeyG, "g", "G", "G"},
	{ui.KeyH, "h", "H", "H"},
	{ui.KeyI, "i", "I", "I"},
	{ui.KeyJ, "j", "J", "J"},
	{ui.KeyK, "k", "K", "K"},
	{ui.KeyL, "l", "L", "L"},
	{ui.KeyM, "m", "M", "M"},
	{ui.KeyN, "n", "N", "N"},
	{ui.KeyO, "o", "O", "O"},
	{ui.KeyP, "p", "P", "P"},
	{ui.KeyQ, "q", "Q", "Q"},
	{ui.KeyR, "r", "R", "R"},
	{ui.KeyS, "s", "S", "S"},
	{ui.KeyT, "t", "T", "T"},
	{ui.KeyU, "u", "U", "U"},
	{ui.KeyV, "v", "V", "V"},
	{ui.KeyW, "w", "W", "W"},
	{ui.KeyX, "x", "X", "X"},
	{ui.KeyY, "y", "Y", "Y"},
	{ui.KeyZ, "z", "Z", "Z"},
	{ui.Key0, "0", "0", "0"},
	{ui.Key1, "1", "1", "1"},
	{ui.Key2, "2", "2", "2"},
	{ui.Key3, "3", "3", "3"},
	{ui.Key4, "4", "4", "4"},
	{ui.Key5, "5", "5", "5"},
	{ui.Key6, "6", "6", "6"},
	{ui.Key7, "7", "7", "7"},
	{ui.Key8, "8", "8", "8"},
	{ui.Key9, "9", "9", "9"},
	{ui.KeyF1, "f1", "F1", "F1"},
	{ui.KeyF2, "f2", "F2", "F2"},
	{ui.KeyF3, "f3", "F3", "F3"},
	{ui.KeyF4, "f4", "F4", "F4"},
	{ui.KeyF5, "f5", "F5", "F5"},
	{ui.KeyF6, "f6", "F6", "F6"},
	{ui.KeyF7, "f7", "F7", "F7"},
	{ui.KeyF8, "f8", "F8", "F8"},
	{ui.KeyF9, "f9", "F9", "F9"},
	{ui.KeyF10, "f10", "F10", "F10"},
	{ui.KeyF11, "f11", "F11", "F11"},
	{ui.KeyF12, "f12", "F12", "F12"},
	{ui.KeySpace, "space", "Space", "Space"},
	{ui.KeyUp, "up", "↑", "Up"},
	{ui.KeyDown, "down", "↓", "Down"},
	{ui.KeyLeft, "left", "←", "Left"},
	{ui.KeyRight, "right", "→", "Right"},
	{ui.KeyHome, "home", "Home", "Home"},
	{ui.KeyEnd, "end", "End", "End"},
	{ui.KeyPageUp, "pageup", "PgUp", "PageUp"},
	{ui.KeyPageDown, "pagedown", "PgDn", "PageDown"},
	{ui.KeyInsert, "insert", "Ins", "Insert"},
	{ui.KeyDelete, "delete", "Del", "Delete"},
	{ui.KeyEnter, "enter", "Enter", "Enter"},
	{ui.KeyEscape, "escape", "Esc", "Escape"},
	{ui.KeyTab, "tab", "Tab", "Tab"},
	{ui.KeyBackspace, "backspace", "Backspace", "Backspace"},
	{ui.KeyMinus, "-", "-", "-"},
	{ui.KeyEqual, "=", "=", "="},
	{ui.KeyComma, ",", ",", ","},
	{ui.KeyPeriod, ".", ".", "."},
	{ui.KeySlash, "/", "/", "/"},
	{ui.KeySemicolon, ";", ";", ";"},
	{ui.KeyQuote, "'", "'", "'"},
	{ui.KeyBracketLeft, "[", "[", "["},
	{ui.KeyBracketRight, "]", "]", "]"},
	{ui.KeyBackslash, "\\", "\\", "\\"},
	{ui.KeyBackquote, "`", "`", "`"},
}

var (
	shortcutKeyToInfo   = make(map[ui.Key]shortcutKeyInfo, len(shortcutKeyTable))
	shortcutTokenToInfo = make(map[string]shortcutKeyInfo, len(shortcutKeyTable))
)

func init() {
	for _, info := range shortcutKeyTable {
		shortcutKeyToInfo[info.key] = info
		shortcutTokenToInfo[info.token] = info
	}
}

// shortcutRuntimeOS defaults to runtime.GOOS; tests may override it to verify
// cross-platform key-capture handling (such as rejecting ui.Super on
// Windows/Linux) and Ctrl/Cmd modifier equivalence.
var shortcutRuntimeOS = func() string { return runtime.GOOS }

// shortcutCtrlCmdAliasedForOS reports whether goos treats Ctrl and the
// platform shortcut modifier (Cmd) as the same physical key, as Windows and
// Linux do. macOS and iOS keep ⌃ and ⌘ distinct modifiers. It mirrors
// ui.Cmd == ui.Ctrl, in a form that other-platform semantics can test on any
// host.
func shortcutCtrlCmdAliasedForOS(goos string) bool {
	return goos != "darwin" && goos != "ios"
}

func isShortcutFunctionKey(k ui.Key) bool {
	return k >= ui.KeyF1 && k <= ui.KeyF12
}

// isUnsupportedShortcutCaptureModsForOS reports whether mods contains a
// modifier that cannot be represented canonically on goos (namely ui.Super on
// non-darwin hosts, where ui.Cmd aliases ui.Ctrl and ui.Super is the Win/Meta key).
func isUnsupportedShortcutCaptureModsForOS(goos string, mods ui.Modifiers) bool {
	return goos != "darwin" && mods&ui.Super != 0
}

// IsMenuAcceleratorEligible reports whether b can be safely attached to an OS
// menu bar item (must carry a non-Shift modifier or be a function key).
func (b ShortcutBinding) IsMenuAcceleratorEligible() bool {
	if b.IsEmpty() {
		return false
	}
	mods := normalizeShortcutModifiers(b.Mods)
	return mods&(ui.Cmd|ui.Ctrl|ui.Alt) != 0 || isShortcutFunctionKey(b.Key)
}

// normalizeShortcutModifiers strips unknown modifier bits.
func normalizeShortcutModifiers(mods ui.Modifiers) ui.Modifiers {
	return mods & (ui.Cmd | ui.Ctrl | ui.Alt | ui.Shift)
}

// String formats b into its canonical lowercase persistence token, such as
// "cmd+shift+m", "shift+r", "[", "space", or "" when unbound.
func (b ShortcutBinding) String() string {
	return shortcutBindingTokenForOS(runtime.GOOS, b)
}

// shortcutBindingTokenForOS formats b into the canonical persistence token for
// goos. Platforms that alias Ctrl with Cmd spell a Ctrl-only chord "cmd+…"
// (what a native build there persists), while macOS keeps "ctrl+…" and "cmd+…"
// distinct.
func shortcutBindingTokenForOS(goos string, b ShortcutBinding) string {
	if b.Key == ui.KeyUnknown {
		return ""
	}
	info, ok := shortcutKeyToInfo[b.Key]
	if !ok {
		return ""
	}
	mods := normalizeShortcutModifiers(b.Mods)
	var parts []string
	if mods&ui.Cmd != 0 {
		parts = append(parts, "cmd")
	} else if mods&ui.Ctrl != 0 {
		if shortcutCtrlCmdAliasedForOS(goos) {
			parts = append(parts, "cmd")
		} else {
			parts = append(parts, "ctrl")
		}
	}
	if mods&ui.Alt != 0 {
		parts = append(parts, "alt")
	}
	if mods&ui.Shift != 0 {
		parts = append(parts, "shift")
	}
	parts = append(parts, info.token)
	return strings.Join(parts, "+")
}

// DisplayString formats b for the running platform's UI badges.
func (b ShortcutBinding) DisplayString() string {
	return b.DisplayStringForOS(runtime.GOOS)
}

// DisplayStringForOS formats b for the named GOOS ("darwin" uses macOS glyphs).
func (b ShortcutBinding) DisplayStringForOS(goos string) string {
	if b.Key == ui.KeyUnknown {
		return ""
	}
	info, ok := shortcutKeyToInfo[b.Key]
	if !ok {
		return ""
	}
	mods := normalizeShortcutModifiers(b.Mods)
	if goos == "darwin" {
		var sb strings.Builder
		if mods&ui.Ctrl != 0 && ui.Ctrl != ui.Cmd {
			sb.WriteString("⌃")
		}
		if mods&ui.Alt != 0 {
			sb.WriteString("⌥")
		}
		if mods&ui.Shift != 0 {
			sb.WriteString("⇧")
		}
		if mods&ui.Cmd != 0 {
			sb.WriteString("⌘")
		}
		sb.WriteString(info.display)
		return sb.String()
	}
	var parts []string
	if mods&(ui.Cmd|ui.Ctrl) != 0 {
		parts = append(parts, "Ctrl")
	}
	if mods&ui.Alt != 0 {
		parts = append(parts, "Alt")
	}
	if mods&ui.Shift != 0 {
		parts = append(parts, "Shift")
	}
	parts = append(parts, info.display)
	return strings.Join(parts, "+")
}

// MenuAccelerator formats b for mygo.MenuItem.Accelerator ("" when unbound).
func (b ShortcutBinding) MenuAccelerator() string {
	if b.Key == ui.KeyUnknown {
		return ""
	}
	info, ok := shortcutKeyToInfo[b.Key]
	if !ok {
		return ""
	}
	mods := normalizeShortcutModifiers(b.Mods)
	var parts []string
	if mods&ui.Cmd != 0 {
		parts = append(parts, "CmdOrCtrl")
	} else if mods&ui.Ctrl != 0 {
		parts = append(parts, "Ctrl")
	}
	if mods&ui.Alt != 0 {
		parts = append(parts, "Alt")
	}
	if mods&ui.Shift != 0 {
		parts = append(parts, "Shift")
	}
	parts = append(parts, info.accel)
	return strings.Join(parts, "+")
}

// ParseShortcutBinding parses a canonical shortcut binding string such as
// "cmd+shift+m", "shift+r", "[", "space", or "" (unbound).
func ParseShortcutBinding(raw string) (ShortcutBinding, error) {
	if raw == "" {
		return ShortcutBinding{}, nil
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return ShortcutBinding{}, fmt.Errorf("invalid shortcut %q: unexpected whitespace or control char", raw)
		}
	}
	parts := strings.Split(raw, "+")
	if len(parts) == 0 || len(parts) > 5 {
		return ShortcutBinding{}, fmt.Errorf("invalid shortcut %q", raw)
	}
	keyTok := parts[len(parts)-1]
	info, ok := shortcutTokenToInfo[keyTok]
	if !ok {
		return ShortcutBinding{}, fmt.Errorf("invalid shortcut key %q", keyTok)
	}
	var mods ui.Modifiers
	lastRank := 0
	hasCmd := false
	hasCtrl := false
	for _, modTok := range parts[:len(parts)-1] {
		var rank int
		var bit ui.Modifiers
		switch modTok {
		case "cmd":
			rank, bit = 1, ui.Cmd
			hasCmd = true
		case "ctrl":
			rank, bit = 2, ui.Ctrl
			hasCtrl = true
		case "alt":
			rank, bit = 3, ui.Alt
		case "shift":
			rank, bit = 4, ui.Shift
		default:
			return ShortcutBinding{}, fmt.Errorf("invalid shortcut modifier %q", modTok)
		}
		if rank <= lastRank {
			return ShortcutBinding{}, fmt.Errorf("non-canonical modifier order in %q", raw)
		}
		lastRank = rank
		mods |= bit
	}
	if hasCmd && hasCtrl {
		return ShortcutBinding{}, fmt.Errorf("invalid shortcut %q: cannot combine cmd and ctrl", raw)
	}
	return ShortcutBinding{Mods: mods, Key: info.key}, nil
}

// IsReservedShortcut reports whether b is reserved and non-rebindable in scope.
func IsReservedShortcut(scope ShortcutScope, b ShortcutBinding) (bool, string) {
	if b.IsEmpty() {
		return false, ""
	}
	if _, ok := shortcutKeyToInfo[b.Key]; !ok {
		return true, "该系统保留快捷键不可修改"
	}
	switch b.Key {
	case ui.KeyEscape, ui.KeyEnter, ui.KeyTab, ui.KeyBackspace:
		return true, "该系统保留快捷键不可修改"
	}
	mods := normalizeShortcutModifiers(b.Mods)
	if ui.Cmd != ui.Ctrl && mods&ui.Cmd != 0 && mods&ui.Ctrl != 0 {
		return true, "该系统保留快捷键不可修改"
	}
	if mods == ui.Cmd || mods == ui.Ctrl {
		switch b.Key {
		case ui.KeyQ, ui.KeyW, ui.KeyC, ui.KeyV, ui.KeyX, ui.KeyA, ui.KeyZ:
			return true, "该系统保留快捷键不可修改"
		}
	}
	if scope == ScopePlayer {
		if mods == 0 && b.Key >= ui.Key0 && b.Key <= ui.Key9 {
			return true, "播放器中数字键 0-9 保留用于频道号快速切台"
		}
		// Fixed playerView commands for screenshots and picture/loop controls.
		// Keep in sync with validateCanonicalBackupShortcut.
		switch b.String() {
		case "s", "shift+r", "shift+h", "shift+v", "shift+c",
			"alt+=", "alt+-", "alt+0", "l", "[", "]", `\`:
			return true, "该快捷键已保留给播放器内置操作"
		}
	}
	return false, ""
}

// shortcutRegistry manages effective bindings and override-only persistence for
// all cataloged Main Window and Player Window actions.
type shortcutRegistry struct {
	overrides map[string]ShortcutBinding
	// loadedTokens preserves the canonical modifier spelling of overrides read
	// from JSON (for example "ctrl+f" versus "cmd+f"). Where ui.Cmd and ui.Ctrl
	// share a modifier bit, String() cannot tell those spellings apart, so
	// without this a macOS "ctrl+…" binding synced through Windows/Linux would
	// be saved back as "cmd+…" and mutated on the WebDAV round-trip. An entry
	// may also stand alone: "ctrl+f" for an action whose local default chord is
	// already Ctrl/Cmd+F persists as a spelling even though it is not listed in
	// overrides. Any direct set, replace, or reset drops the spelling.
	loadedTokens map[string]string
}

func newShortcutRegistry() *shortcutRegistry {
	return &shortcutRegistry{
		overrides:    make(map[string]ShortcutBinding),
		loadedTokens: make(map[string]string),
	}
}

// Actions returns all cataloged actions in scope in deterministic display order.
func (r *shortcutRegistry) Actions(scope ShortcutScope) []ShortcutAction {
	var out []ShortcutAction
	for _, act := range defaultShortcutCatalog {
		if act.Scope == scope {
			out = append(out, act)
		}
	}
	return out
}

// BindingFor returns the effective binding for actionID (override if set, else default).
func (r *shortcutRegistry) BindingFor(actionID string) ShortcutBinding {
	if r != nil {
		if b, ok := r.overrides[actionID]; ok {
			return b
		}
	}
	if act, ok := shortcutActionIndex[actionID]; ok {
		return act.Default
	}
	return ShortcutBinding{}
}

// IsOverridden reports whether actionID currently differs from its default binding.
func (r *shortcutRegistry) IsOverridden(actionID string) bool {
	if r == nil {
		return false
	}
	_, ok := r.overrides[actionID]
	return ok
}

// HasOverrides reports whether any action has a custom override or a loaded
// cross-OS spelling that still needs to be persisted (or cleared by ResetAll).
// Callers gate the global "restore defaults" control on this, so a spelling-only
// entry such as "ctrl+f" loaded on Windows/Linux counts even though it resolves
// to the local Ctrl/Cmd+F default and is not a user customization of that chord.
func (r *shortcutRegistry) HasOverrides() bool {
	return r != nil && (len(r.overrides) > 0 || len(r.loadedTokens) > 0)
}

// collapseShortcutCtrlToCmdForOS normalizes modifiers and, only on platforms
// that alias Ctrl with Cmd, maps ui.Ctrl onto ui.Cmd so intra-scope conflict
// checks treat "ctrl+…" and "cmd+…" as one chord. On macOS and iOS ⌃ and ⌘
// are distinct keys and must never be collapsed into each other.
func collapseShortcutCtrlToCmdForOS(goos string, b ShortcutBinding) ShortcutBinding {
	if b.IsEmpty() {
		return ShortcutBinding{}
	}
	mods := normalizeShortcutModifiers(b.Mods)
	if shortcutCtrlCmdAliasedForOS(goos) && mods&ui.Ctrl != 0 {
		mods = (mods &^ ui.Ctrl) | ui.Cmd
	}
	return ShortcutBinding{Mods: mods, Key: b.Key}
}

// shortcutBindingsEquivalentForOS reports whether a and b are the same physical
// chord on goos: Windows and Linux alias Ctrl with the Cmd/Ctrl shortcut
// modifier, while macOS and iOS keep ⌃ and ⌘ distinct.
func shortcutBindingsEquivalentForOS(goos string, a, b ShortcutBinding) bool {
	return collapseShortcutCtrlToCmdForOS(goos, a) == collapseShortcutCtrlToCmdForOS(goos, b)
}

// FindConflict checks whether binding is already bound to another action in scope.
func (r *shortcutRegistry) FindConflict(scope ShortcutScope, binding ShortcutBinding, excludeActionID string) (ShortcutAction, bool) {
	if binding.IsEmpty() {
		return ShortcutAction{}, false
	}
	goos := shortcutRuntimeOS()
	target := collapseShortcutCtrlToCmdForOS(goos, binding)
	for _, act := range defaultShortcutCatalog {
		if act.Scope != scope || act.ID == excludeActionID {
			continue
		}
		eff := r.BindingFor(act.ID)
		if !eff.IsEmpty() && collapseShortcutCtrlToCmdForOS(goos, eff) == target {
			return act, true
		}
	}
	return ShortcutAction{}, false
}

// SetBinding assigns binding to actionID (or unbinds when binding.IsEmpty()),
// enforcing reserved key guards and intra-scope conflict detection.
func (r *shortcutRegistry) SetBinding(actionID string, binding ShortcutBinding) error {
	act, ok := shortcutActionIndex[actionID]
	if !ok {
		return ErrShortcutUnknownAction
	}
	binding.Mods = normalizeShortcutModifiers(binding.Mods)
	if binding.IsEmpty() {
		binding.Mods = 0
	}
	if reserved, reason := IsReservedShortcut(act.Scope, binding); reserved {
		return &ShortcutReservedError{Scope: act.Scope, Binding: binding, ReasonKey: reason}
	}
	if conflict, exists := r.FindConflict(act.Scope, binding, actionID); exists {
		return &ShortcutConflictError{
			Scope:              act.Scope,
			Binding:            binding,
			ExistingActionID:   conflict.ID,
			ExistingActionName: conflict.Label,
		}
	}
	r.setOverrideLocked(act, binding)
	return nil
}

// ReplaceBinding assigns binding to actionID and unbinds any conflicting action
// in the same scope ("替换原有绑定").
func (r *shortcutRegistry) ReplaceBinding(actionID string, binding ShortcutBinding) error {
	act, ok := shortcutActionIndex[actionID]
	if !ok {
		return ErrShortcutUnknownAction
	}
	binding.Mods = normalizeShortcutModifiers(binding.Mods)
	if binding.IsEmpty() {
		binding.Mods = 0
	}
	if reserved, reason := IsReservedShortcut(act.Scope, binding); reserved {
		return &ShortcutReservedError{Scope: act.Scope, Binding: binding, ReasonKey: reason}
	}
	if !binding.IsEmpty() {
		goos := shortcutRuntimeOS()
		target := collapseShortcutCtrlToCmdForOS(goos, binding)
		for _, other := range defaultShortcutCatalog {
			if other.Scope != act.Scope || other.ID == actionID {
				continue
			}
			eff := r.BindingFor(other.ID)
			if !eff.IsEmpty() && collapseShortcutCtrlToCmdForOS(goos, eff) == target {
				r.setOverrideLocked(other, ShortcutBinding{})
			}
		}
	}
	r.setOverrideLocked(act, binding)
	return nil
}

type shortcutRegistrySnapshot struct {
	overrides    map[string]ShortcutBinding
	loadedTokens map[string]string
}

func (r *shortcutRegistry) snapshot() shortcutRegistrySnapshot {
	if r == nil {
		return shortcutRegistrySnapshot{}
	}
	ov := make(map[string]ShortcutBinding, len(r.overrides))
	for k, v := range r.overrides {
		ov[k] = v
	}
	lt := make(map[string]string, len(r.loadedTokens))
	for k, v := range r.loadedTokens {
		lt[k] = v
	}
	return shortcutRegistrySnapshot{overrides: ov, loadedTokens: lt}
}

func (r *shortcutRegistry) restore(snap shortcutRegistrySnapshot) {
	if r == nil {
		return
	}
	clear(r.overrides)
	for k, v := range snap.overrides {
		r.overrides[k] = v
	}
	clear(r.loadedTokens)
	for k, v := range snap.loadedTokens {
		r.loadedTokens[k] = v
	}
}

func portableDefaultShortcutToken(act ShortcutAction) string {
	return shortcutBindingTokenForOS("darwin", act.Default)
}

func (r *shortcutRegistry) dropCollidingPreservedTokens(scope ShortcutScope, excludeID, claimedToken string) {
	if r == nil || claimedToken == "" {
		return
	}
	for id, tok := range r.loadedTokens {
		if id == excludeID || tok != claimedToken || r.IsOverridden(id) {
			continue
		}
		if other, ok := shortcutActionIndex[id]; ok && other.Scope == scope {
			delete(r.loadedTokens, id)
		}
	}
}

func (r *shortcutRegistry) setOverrideLocked(act ShortcutAction, binding ShortcutBinding) {
	if r.overrides == nil {
		r.overrides = make(map[string]ShortcutBinding)
	}
	// Any direct set, replace, unbound, or reset invalidates the spelling that
	// was loaded from disk; only LoadOverridesJSON re-records it.
	delete(r.loadedTokens, act.ID)
	goos := shortcutRuntimeOS()
	// A binding that only reaches the default through the platform's Ctrl/Cmd
	// alias (Ctrl+R for a Cmd+R default on Windows/Linux) changes nothing on
	// this host, so it must not persist as an override.
	if shortcutBindingsEquivalentForOS(goos, binding, act.Default) {
		delete(r.overrides, act.ID)
		r.dropCollidingPreservedTokens(act.Scope, act.ID, portableDefaultShortcutToken(act))
		return
	}
	r.overrides[act.ID] = binding
	r.dropCollidingPreservedTokens(act.Scope, act.ID, shortcutBindingTokenForOS(goos, binding))
}

// ResetAction reverts a single action back to its default binding. If another
// action in the same scope currently occupies that default binding, that other
// action is unbound so intra-scope uniqueness stays intact.
func (r *shortcutRegistry) ResetAction(actionID string) bool {
	act, ok := shortcutActionIndex[actionID]
	if !ok || r == nil {
		return false
	}
	// A loaded cross-OS spelling can be pending even when the effective
	// binding already equals the local default; resetting the action must drop
	// that spelling too.
	if _, hasToken := r.loadedTokens[actionID]; !r.IsOverridden(actionID) && !hasToken {
		return false
	}
	if conflict, exists := r.FindConflict(act.Scope, act.Default, actionID); exists {
		r.setOverrideLocked(conflict, ShortcutBinding{})
	}
	delete(r.overrides, actionID)
	delete(r.loadedTokens, actionID)
	r.dropCollidingPreservedTokens(act.Scope, actionID, portableDefaultShortcutToken(act))
	return true
}

// ResetAll clears every override, restoring the full default catalog.
func (r *shortcutRegistry) ResetAll() bool {
	if r == nil || (len(r.overrides) == 0 && len(r.loadedTokens) == 0) {
		return false
	}
	clear(r.overrides)
	clear(r.loadedTokens)
	return true
}

// resolvePortableShortcutTokens resolves non-colliding relocating portable
// tokens across unaliased modifier space ("ctrl+…" != "cmd+…"). Entries marked
// in locked (active local overrides) are placed before unlocked preserved
// cross-OS tokens so an explicit local edit always takes precedence.
func resolvePortableShortcutTokens(candidates map[string]string, locked map[string]bool) map[string]bool {
	if len(candidates) == 0 {
		return nil
	}
	isRelocating := func(act ShortcutAction, tok string) bool {
		return tok != "" && tok != portableDefaultShortcutToken(act)
	}
	usedByScope := map[ShortcutScope]map[string]string{
		ScopeMain:   make(map[string]string),
		ScopePlayer: make(map[string]string),
	}
	dropped := make(map[string]bool, len(candidates))
	var applied map[string]bool
	for {
		for _, used := range usedByScope {
			clear(used)
		}
		for _, act := range defaultShortcutCatalog {
			tok, has := candidates[act.ID]
			if has && (tok == "" || (isRelocating(act, tok) && !dropped[act.ID])) {
				continue
			}
			if defTok := portableDefaultShortcutToken(act); defTok != "" {
				usedByScope[act.Scope][defTok] = act.ID
			}
		}
		applied = make(map[string]bool, len(candidates))
		applyPass := func(wantLocked bool) {
			for _, act := range defaultShortcutCatalog {
				if (locked != nil && locked[act.ID]) != wantLocked {
					continue
				}
				tok, has := candidates[act.ID]
				if !has || !isRelocating(act, tok) || dropped[act.ID] {
					continue
				}
				if _, taken := usedByScope[act.Scope][tok]; taken {
					continue
				}
				usedByScope[act.Scope][tok] = act.ID
				applied[act.ID] = true
			}
		}
		applyPass(true)
		applyPass(false)

		var losers []string
		for _, act := range defaultShortcutCatalog {
			tok, has := candidates[act.ID]
			defTok := portableDefaultShortcutToken(act)
			if !has || !isRelocating(act, tok) || applied[act.ID] || dropped[act.ID] || defTok == "" {
				continue
			}
			if owner := usedByScope[act.Scope][defTok]; owner != "" && owner != act.ID && applied[owner] {
				losers = append(losers, owner)
			}
		}
		if len(losers) == 0 {
			break
		}
		for _, id := range losers {
			dropped[id] = true
		}
	}
	return applied
}

// OverridesMap returns a fresh map containing what must persist: effective
// non-default overrides ("" means explicitly unbound), loaded cross-OS
// spellings such as "ctrl+f" that resolve to the local Ctrl/Cmd+F default, and
// untouched cross-OS relocating tokens (such as macOS "ctrl+r" alongside
// default "cmd+r") that fell back locally due to Ctrl/Cmd aliasing.
func (r *shortcutRegistry) OverridesMap() map[string]string {
	if r == nil || (len(r.overrides) == 0 && len(r.loadedTokens) == 0) {
		return nil
	}
	goos := shortcutRuntimeOS()
	out := make(map[string]string, len(r.overrides)+len(r.loadedTokens))
	candidates := make(map[string]string, len(r.overrides)+len(r.loadedTokens))
	locked := make(map[string]bool, len(r.overrides)+len(r.loadedTokens))
	for id, b := range r.overrides {
		act, ok := shortcutActionIndex[id]
		if !ok || shortcutBindingsEquivalentForOS(goos, b, act.Default) {
			continue
		}
		tok := r.overrideToken(goos, id, b)
		out[id] = tok
		candidates[id] = tok
		locked[id] = true
	}
	hasPreservedRelocating := false
	for id, tok := range r.loadedTokens {
		if _, persisted := out[id]; persisted {
			continue
		}
		if _, overridden := r.overrides[id]; overridden {
			continue
		}
		if spTok, ok := r.spellingOnlyToken(goos, id); ok {
			out[id] = spTok
			candidates[id] = spTok
			locked[id] = true
			continue
		}
		if act, ok := shortcutActionIndex[id]; ok && tok != "" && tok != portableDefaultShortcutToken(act) {
			candidates[id] = tok
			hasPreservedRelocating = true
		}
	}
	if hasPreservedRelocating {
		portableApplied := resolvePortableShortcutTokens(candidates, locked)
		for id, tok := range candidates {
			if !locked[id] && portableApplied[id] {
				out[id] = tok
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// spellingOnlyToken returns the loaded spelling that must survive even though
// it resolves to actionID's local default chord: a "ctrl+…" token loaded on
// Windows/Linux, where the same chord persists natively as "cmd+…".
func (r *shortcutRegistry) spellingOnlyToken(goos, actionID string) (string, bool) {
	token, ok := r.loadedTokens[actionID]
	if !ok {
		return "", false
	}
	parsed, err := ParseShortcutBinding(token)
	if err != nil {
		return "", false
	}
	eff := r.BindingFor(actionID)
	if !shortcutBindingsEquivalentForOS(goos, parsed, eff) {
		return "", false
	}
	if token == shortcutBindingTokenForOS(goos, eff) {
		return "", false
	}
	return token, true
}

// overrideToken returns the persisted spelling for an override: the token
// originally loaded from disk while it still parses to the same effective
// binding, otherwise the platform's canonical spelling.
func (r *shortcutRegistry) overrideToken(goos, actionID string, b ShortcutBinding) string {
	if token, ok := r.loadedTokens[actionID]; ok {
		if parsed, err := ParseShortcutBinding(token); err == nil && parsed == b {
			return token
		}
	}
	return shortcutBindingTokenForOS(goos, b)
}

// MarshalOverrides encodes ONLY non-default overrides as JSON, returning ""
// when no overrides are active so callers delete the kv_settings key.
func (r *shortcutRegistry) MarshalOverrides() (string, error) {
	m := r.OverridesMap()
	if len(m) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// LoadOverridesJSON replaces the registry's overrides from a persisted JSON
// map, validating every entry against the catalog, reserved keys, and
// intra-scope uniqueness. Invalid, redundant, or conflicting entries are
// skipped so a corrupt row cannot break startup, and the registry it leaves
// behind never has two active actions on one physical chord in a scope.
func (r *shortcutRegistry) LoadOverridesJSON(raw string) error {
	if r == nil {
		return nil
	}
	clear(r.overrides)
	clear(r.loadedTokens)
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return err
	}
	goos := shortcutRuntimeOS()

	type shortcutLoadEntry struct {
		binding ShortcutBinding
		token   string
		unbind  bool
		// relocating entries vacate their default chord and claim a different
		// one; everything else leaves the action on its default.
		relocating bool
	}
	entries := make(map[string]*shortcutLoadEntry, len(parsed))
	for id, val := range parsed {
		act, ok := shortcutActionIndex[id]
		if !ok {
			continue
		}
		b, err := ParseShortcutBinding(val)
		if err != nil {
			continue
		}
		b.Mods = normalizeShortcutModifiers(b.Mods)
		if reserved, _ := IsReservedShortcut(act.Scope, b); reserved {
			continue
		}
		entry := &shortcutLoadEntry{binding: b, token: val, unbind: b.IsEmpty()}
		entry.relocating = !entry.unbind && !shortcutBindingsEquivalentForOS(goos, b, act.Default)
		entries[id] = entry
	}

	usedByScope := map[ShortcutScope]map[ShortcutBinding]string{
		ScopeMain:   make(map[ShortcutBinding]string),
		ScopePlayer: make(map[ShortcutBinding]string),
	}
	// dropped records relocating entries that lost conflict resolution; their
	// actions fall back to their defaults.
	dropped := make(map[string]bool, len(entries))
	var applied map[string]bool
	for {
		for _, used := range usedByScope {
			clear(used)
		}
		// Reserve the default chords of every action that stays put: no loaded
		// entry, an entry restating the default, or a dropped entry. Relocating
		// entries vacate their defaults so swaps (A->B, B->A) load cleanly, and
		// explicitly unbound entries vacate theirs too: an action saved as ""
		// no longer keeps its default, so it must not block another action's
		// claim to that old default chord (ReplaceBinding then restart).
		for _, act := range defaultShortcutCatalog {
			entry, hasEntry := entries[act.ID]
			if hasEntry && (entry.unbind || (entry.relocating && !dropped[act.ID])) {
				continue
			}
			if act.Default.IsEmpty() {
				continue
			}
			usedByScope[act.Scope][collapseShortcutCtrlToCmdForOS(goos, act.Default)] = act.ID
		}
		applied = make(map[string]bool, len(entries))
		for _, act := range defaultShortcutCatalog {
			entry, hasEntry := entries[act.ID]
			if !hasEntry || entry.unbind || !entry.relocating || dropped[act.ID] {
				continue
			}
			collapsed := collapseShortcutCtrlToCmdForOS(goos, entry.binding)
			if _, taken := usedByScope[act.Scope][collapsed]; taken {
				continue
			}
			usedByScope[act.Scope][collapsed] = act.ID
			applied[act.ID] = true
		}
		// A skipped entry rests on its default chord. If a winning override now
		// sits on that chord, the two actions would share one physical key, so
		// the winner yields and resolution runs again.
		var losers []string
		for _, act := range defaultShortcutCatalog {
			entry, hasEntry := entries[act.ID]
			if !hasEntry || entry.unbind || !entry.relocating || applied[act.ID] || dropped[act.ID] || act.Default.IsEmpty() {
				continue
			}
			owner := usedByScope[act.Scope][collapseShortcutCtrlToCmdForOS(goos, act.Default)]
			if owner != "" && owner != act.ID && applied[owner] {
				losers = append(losers, owner)
			}
		}
		if len(losers) == 0 {
			break
		}
		for _, id := range losers {
			dropped[id] = true
		}
	}

	var portableApplied map[string]bool
	if shortcutCtrlCmdAliasedForOS(goos) && len(entries) > 0 {
		rawTokens := make(map[string]string, len(entries))
		for id, entry := range entries {
			rawTokens[id] = entry.token
		}
		portableApplied = resolvePortableShortcutTokens(rawTokens, nil)
	}

	for _, act := range defaultShortcutCatalog {
		entry, hasEntry := entries[act.ID]
		if !hasEntry {
			continue
		}
		if dropped[act.ID] {
			if !entry.unbind && entry.relocating && portableApplied[act.ID] {
				r.loadedTokens[act.ID] = entry.token
			}
			continue
		}
		if entry.unbind {
			r.setOverrideLocked(act, ShortcutBinding{})
			continue
		}
		if !entry.relocating {
			// The loaded spelling resolves to the local default chord on this
			// platform, so nothing changed physically. Keep a distinct cross-OS
			// spelling ("ctrl+f" loaded where the default persists as "cmd+f")
			// so syncing back to macOS restores ⌃F instead of rewriting it, but
			// do not materialize an override.
			if entry.token != shortcutBindingTokenForOS(goos, act.Default) {
				r.loadedTokens[act.ID] = entry.token
			}
			continue
		}
		if !applied[act.ID] {
			// Preserve valid cross-OS relocating tokens (such as macOS "ctrl+r"
			// alongside default "cmd+r") when they collide locally only due to
			// Ctrl/Cmd aliasing, so unrelated saves never discard them.
			if portableApplied[act.ID] {
				r.loadedTokens[act.ID] = entry.token
			}
			continue
		}
		r.setOverrideLocked(act, entry.binding)
		// Remember the exact loaded spelling so a WebDAV round-trip through a
		// platform that aliases Ctrl with Cmd keeps "ctrl+…" as written.
		r.loadedTokens[act.ID] = entry.token
	}
	return nil
}

// shortcutReg returns a's live shortcut registry, automatically refreshing from
// SQLite whenever a.storeEpoch advances (for example after a backup restore).
func (a *app) shortcutReg() *shortcutRegistry {
	if a == nil {
		return newShortcutRegistry()
	}
	if a.shortcuts == nil {
		a.shortcuts = newShortcutRegistry()
	}
	if a.store != nil {
		epoch := a.storeEpoch.Load()
		if !a.shortcutsLoaded || a.shortcutsEpoch != epoch {
			a.loadShortcutsFromStore()
		}
	}
	return a.shortcuts
}

func (a *app) loadShortcutsFromStore() {
	if a == nil {
		return
	}
	if a.shortcuts == nil {
		a.shortcuts = newShortcutRegistry()
	}
	if a.store == nil {
		a.shortcutsLoaded = true
		return
	}
	epoch := a.storeEpoch.Load()
	raw, ok, err := a.store.GetSetting(kvKeyShortcuts)
	if err != nil || !ok {
		a.shortcuts.ResetAll()
	} else {
		_ = a.shortcuts.LoadOverridesJSON(raw)
	}
	a.shortcutsEpoch = epoch
	a.shortcutsLoaded = true
}

var errShortcutRestorePending = errors.New("shortcut persistence blocked during backup restore")

func (a *app) shortcutPersistErrorKey(err error) string {
	if a != nil && a.isShuttingDown() {
		return "应用正在退出"
	}
	if errors.Is(err, errShortcutRestorePending) || (a != nil && a.storeRestorePending.Load()) {
		return "正在导入..."
	}
	return "本地存储不可用"
}

// persistShortcuts writes ONLY non-default overrides to kv_settings under
// "shortcuts_v1", deleting the key when all bindings are at their defaults.
func (a *app) persistShortcuts() error {
	if a == nil || a.store == nil {
		return nil
	}
	expectedEpoch := a.storeEpoch.Load()
	if a.storeRestorePending.Load() {
		return errShortcutRestorePending
	}
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		return err
	}
	defer finish()
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
		return errShortcutRestorePending
	}
	encoded, err := a.shortcutReg().MarshalOverrides()
	if err != nil {
		log.Printf("kankan: 序列化快捷键配置失败: %v", err)
		return err
	}
	if encoded == "" {
		if err := a.store.DeleteSetting(kvKeyShortcuts); err != nil {
			log.Printf("kankan: 清除快捷键配置失败: %v", err)
			return err
		}
		return nil
	}
	if err := a.store.SetSetting(kvKeyShortcuts, encoded); err != nil {
		log.Printf("kankan: 保存快捷键配置失败: %v", err)
		return err
	}
	return nil
}

// shortcutSearchHotkey formats a binding that the search bar can display and register.
func shortcutSearchHotkey(b ShortcutBinding, focusTakesText bool) string {
	if b.IsEmpty() || (focusTakesText && normalizeShortcutModifiers(b.Mods)&^ui.Shift == 0) {
		return ""
	}
	hotkey, ok := display.FormatHotkey(b.Mods, b.Key, display.HotkeyAuto)
	if !ok {
		return ""
	}
	return hotkey
}

func (a *app) shortcutTooltipHotkey(actionID string) string {
	b := a.shortcutReg().BindingFor(actionID)
	if hotkey, ok := display.FormatHotkey(b.Mods, b.Key, display.HotkeyAuto); ok {
		return hotkey
	}
	// Tooltips only display the chord, so they can show punctuation such as backslash.
	token := b.String()
	if key, ok := strings.CutPrefix(token, "cmd+"); ok {
		return "mod+" + key
	}
	return token
}

func (a *app) playerShortcutMenuLabel(tr func(string) string, key, defaultSuffix, actionID string) string {
	label := strings.TrimSuffix(tr(key), defaultSuffix)
	if disp := a.shortcutReg().BindingFor(actionID).DisplayString(); disp != "" {
		label += " " + i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), "("+disp+")")
	}
	return label
}

// shortcutBindKey is what a retained shortcut binding follows: the registry
// epoch (so any shortcut change re-registers), the capture state (no shortcut
// fires while the user records a chord), and the effective binding.
type shortcutBindKey struct {
	epoch     uint64
	mods      ui.Modifiers
	key       ui.Key
	recording bool
}

// shortcutBindingKey reads the current binding key for actionID from the
// window's published shortcut state. Read as a DynamicOn key, so a shortcut
// edit or a capture transition updates the registration without a remount.
func (a *app) shortcutBindingKey(w *windowSignals, actionID string) shortcutBindKey {
	var k shortcutBindKey
	if w != nil {
		if w.appearance.shortcutEpoch != nil {
			k.epoch = w.appearance.shortcutEpoch.Get()
		}
		if w.appearance.shortcutRecordingID != nil {
			k.recording = w.appearance.shortcutRecordingID.Get() != ""
		}
	}
	if k.recording {
		return k
	}
	b := a.shortcutReg().BindingFor(actionID)
	k.mods = normalizeShortcutModifiers(b.Mods)
	k.key = b.Key
	return k
}

// publishShortcutChange advances the retained shortcut epoch and publishes the
// change so every open window re-registers its bindings and re-renders its
// shortcut UI. Main-thread-only, like publishUI.
func (a *app) publishShortcutChange() {
	if a == nil {
		return
	}
	a.shortcutEpoch++
	a.publishUI(changeShortcuts)
}

// bindMainShortcut registers a ScopeMain shortcut through the custom registry.
// The registration follows the effective binding and the capture state through
// ui.DynamicOn, so a rebind or a recording session updates it in place. When
// bound to a bare or Shift-only key (no Cmd/Ctrl/Alt modifier), it yields to
// focused text inputs at delivery so normal typing is never hijacked.
func (a *app) bindMainShortcut(w *windowSignals, actionID string, fn func()) {
	if fn == nil {
		return
	}
	ui.DynamicOn(func() shortcutBindKey {
		return a.shortcutBindingKey(w, actionID)
	}, func(k shortcutBindKey) {
		if k.recording || k.key == ui.KeyUnknown {
			return
		}
		bareOrShiftOnly := normalizeShortcutModifiers(k.mods)&^ui.Shift == 0
		c := ui.Current()
		ui.Shortcut(k.mods, k.key, func() {
			if bareOrShiftOnly && c.FocusTakesText() {
				return
			}
			fn()
		})
	})
}

// bindPlayerShortcut registers a ScopePlayer shortcut through the custom
// registry, re-registering in place as the binding or capture state changes.
// blocked is read at delivery time, preserving the player's focus, modal and
// menu guards. For the fullscreen action it also carries the bare F11 alias
// while the Main window claims F11: the native View menu then no longer owns
// the key, so the player must take it over without a remount.
func (a *app) bindPlayerShortcut(w *windowSignals, blocked func() bool, actionID string, fn func()) {
	if fn == nil {
		return
	}
	ui.DynamicOn(func() shortcutBindKey {
		return a.shortcutBindingKey(w, actionID)
	}, func(k shortcutBindKey) {
		if k.recording || k.key == ui.KeyUnknown {
			return
		}
		ui.Shortcut(k.mods, k.key, func() {
			if blocked != nil && blocked() {
				return
			}
			fn()
		})
		if actionID != "player.toggle_fullscreen" || !a.playerFullscreenF11Available() ||
			a.shortcutReg().BindingFor(actionID) == (ShortcutBinding{Key: ui.KeyF11}) {
			return
		}
		// The View menu exposes F11 only while Main leaves that chord free.
		// Once Main takes F11 the menu stops owning it, and the mounted player
		// registers its own alias for the new shortcut epoch.
		if a.isShortcutBindingFreeInScope(ScopeMain, ShortcutBinding{Key: ui.KeyF11}) {
			return
		}
		ui.Shortcut(0, ui.KeyF11, func() {
			if blocked != nil && blocked() {
				return
			}
			fn()
		})
	})
}

// isShortcutBindingFreeInScope reports whether b is unassigned in scope (used
// for secondary compatibility aliases like Cmd+Alt+S, F11, and Shift+=).
func (a *app) isShortcutBindingFreeInScope(scope ShortcutScope, b ShortcutBinding) bool {
	_, taken := a.shortcutReg().FindConflict(scope, b, "")
	return !taken
}

// playerClaimedMenuAccelerators returns the set of canonical OS menu
// accelerators (for goos) currently claimed by active ScopePlayer shortcuts,
// fixed menu-eligible player shortcuts (Alt+=, Alt+-, Alt+0), and the player's
// F11 fullscreen alias when available. Matching uses goos-specific canonical
// keys so Cmd+B and Ctrl+B remain distinct on macOS while aliasing on
// Windows/Linux.
func (a *app) playerClaimedMenuAccelerators(goos string) map[string]struct{} {
	if a == nil {
		return nil
	}
	reg := a.shortcutReg()
	claimed := make(map[string]struct{})
	add := func(b ShortcutBinding) {
		if !b.IsMenuAcceleratorEligible() {
			return
		}
		if key := canonicalMenuAccelerator(b.MenuAccelerator(), goos); key != "" {
			claimed[key] = struct{}{}
		}
	}
	for _, act := range defaultShortcutCatalog {
		if act.Scope != ScopePlayer {
			continue
		}
		add(reg.BindingFor(act.ID))
	}
	// Fixed menu-eligible playerView zoom/reset chords.
	add(ShortcutBinding{Mods: ui.Alt, Key: ui.KeyEqual})
	add(ShortcutBinding{Mods: ui.Alt, Key: ui.KeyMinus})
	add(ShortcutBinding{Mods: ui.Alt, Key: ui.Key0})
	// F11 is also a Player fullscreen alias outside the registry.
	if a.playerFullscreenF11Available() {
		claimed["f11"] = struct{}{}
	}
	return claimed
}

// notifyShortcutsMenuBarChanged rebuilds the OS menu bar so its accelerators
// match the live shortcut registry and suppress themselves while recording.
func (a *app) notifyShortcutsMenuBarChanged() {
	if a == nil || a.isShuttingDown() {
		return
	}
	if v, ok := windowManagers.Load(a); ok {
		if m, _ := v.(*windowManager); m != nil && !m.quitting.Load() {
			rebuildMenuBar(m)
		}
	}
}

// startShortcutRecording arms the key-capture recorder for actionID and
// rebuilds the OS menu bar without shortcut accelerators so native menu items
// cannot swallow chords being recorded.
func (a *app) startShortcutRecording(actionID string) {
	if a == nil {
		return
	}
	if a.shortcutRecordingID == actionID && a.shortcutConflict == nil &&
		a.shortcutConflictActionID == "" && a.shortcutError == "" {
		return
	}
	a.shortcutConflict = nil
	a.shortcutConflictActionID = ""
	a.shortcutError = ""
	a.shortcutRecordingID = actionID
	a.notifyShortcutsMenuBarChanged()
	a.publishShortcutChange()
}

// rejectUnsupportedShortcutCapture ends an active capture when the user presses
// a platform-unsupported modifier (such as the Windows/Super key on non-darwin)
// and displays the reserved-key banner without altering the existing binding.
func (a *app) rejectUnsupportedShortcutCapture() {
	if a == nil {
		return
	}
	wasRecording := a.shortcutRecordingID != ""
	a.shortcutRecordingID = ""
	a.shortcutConflict = nil
	a.shortcutConflictActionID = ""
	a.shortcutError = "该系统保留快捷键不可修改"
	if wasRecording {
		a.notifyShortcutsMenuBarChanged()
	}
	a.publishShortcutChange()
}

// clearShortcutSettingsUIState resets any active key-capture recorder, conflict
// banner, or reserved-key error in the Settings → 快捷键 pane.
func (a *app) clearShortcutSettingsUIState() {
	if a == nil {
		return
	}
	wasRecording := a.shortcutRecordingID != ""
	a.shortcutRecordingID = ""
	a.shortcutConflict = nil
	a.shortcutConflictActionID = ""
	a.shortcutError = ""
	if wasRecording {
		a.notifyShortcutsMenuBarChanged()
	}
	a.publishShortcutChange()
}

// applyCapturedShortcut attempts to bind a captured key chord to actionID from
// the Settings → 快捷键 recorder.
func (a *app) applyCapturedShortcut(actionID string, binding ShortcutBinding) bool {
	if a == nil {
		return false
	}
	wasRecording := a.shortcutRecordingID != ""
	a.shortcutRecordingID = ""
	a.shortcutConflict = nil
	a.shortcutConflictActionID = ""
	a.shortcutError = ""

	reg := a.shortcutReg()
	snap := reg.snapshot()
	err := reg.SetBinding(actionID, binding)
	if err == nil {
		if persistErr := a.persistShortcuts(); persistErr != nil {
			reg.restore(snap)
			a.shortcutError = a.shortcutPersistErrorKey(persistErr)
			if wasRecording {
				a.notifyShortcutsMenuBarChanged()
			}
			a.publishUI(changeShortcuts)
			return false
		}
		a.notifyShortcutsMenuBarChanged()
		a.publishShortcutChange()
		return true
	}
	if wasRecording {
		a.notifyShortcutsMenuBarChanged()
	}
	var reservedErr *ShortcutReservedError
	if errors.As(err, &reservedErr) {
		a.shortcutError = reservedErr.ReasonKey
		a.publishShortcutChange()
		return false
	}
	var conflictErr *ShortcutConflictError
	if errors.As(err, &conflictErr) {
		a.shortcutConflict = conflictErr
		a.shortcutConflictActionID = actionID
		a.publishShortcutChange()
		return false
	}
	a.publishShortcutChange()
	return false
}

// confirmReplaceShortcutConflict resolves an active conflict banner by
// unbinding the previously conflicting action and applying the new binding.
func (a *app) confirmReplaceShortcutConflict() bool {
	if a == nil || a.shortcutConflict == nil || a.shortcutConflictActionID == "" {
		return false
	}
	actionID := a.shortcutConflictActionID
	binding := a.shortcutConflict.Binding
	wasRecording := a.shortcutRecordingID != ""
	reg := a.shortcutReg()
	snap := reg.snapshot()
	if err := reg.ReplaceBinding(actionID, binding); err != nil {
		return false
	}
	a.shortcutRecordingID = ""
	a.shortcutConflict = nil
	a.shortcutConflictActionID = ""
	a.shortcutError = ""
	if persistErr := a.persistShortcuts(); persistErr != nil {
		reg.restore(snap)
		a.shortcutError = a.shortcutPersistErrorKey(persistErr)
		if wasRecording {
			a.notifyShortcutsMenuBarChanged()
		}
		a.publishUI(changeShortcuts)
		return false
	}
	a.notifyShortcutsMenuBarChanged()
	a.publishShortcutChange()
	return true
}

// commitShortcutMutation runs fn on a's shortcutRegistry and persists the
// result, rolling back in-memory state and setting shortcutError on failure.
func (a *app) commitShortcutMutation(alwaysPersist bool, fn func(*shortcutRegistry) bool) bool {
	if a == nil {
		return false
	}
	wasRecording := a.shortcutRecordingID != ""
	a.shortcutRecordingID = ""
	a.shortcutConflict = nil
	a.shortcutConflictActionID = ""
	a.shortcutError = ""

	reg := a.shortcutReg()
	snap := reg.snapshot()
	changed := fn(reg)
	if !changed && !alwaysPersist {
		if wasRecording {
			a.notifyShortcutsMenuBarChanged()
		}
		a.publishShortcutChange()
		return false
	}
	if persistErr := a.persistShortcuts(); persistErr != nil {
		reg.restore(snap)
		a.shortcutError = a.shortcutPersistErrorKey(persistErr)
		if wasRecording {
			a.notifyShortcutsMenuBarChanged()
		}
		a.publishUI(changeShortcuts)
		return false
	}
	a.notifyShortcutsMenuBarChanged()
	a.publishShortcutChange()
	return true
}

// unbindShortcutAction explicitly unbinds actionID and persists the change.
func (a *app) unbindShortcutAction(actionID string) {
	a.commitShortcutMutation(false, func(reg *shortcutRegistry) bool {
		return reg.SetBinding(actionID, ShortcutBinding{}) == nil
	})
}

// resetShortcutAction restores one action to its default binding.
func (a *app) resetShortcutAction(actionID string) {
	a.commitShortcutMutation(false, func(reg *shortcutRegistry) bool {
		return reg.ResetAction(actionID)
	})
}

// resetAllShortcuts restores every action to its default binding and removes
// the shortcuts_v1 setting key.
func (a *app) resetAllShortcuts() bool {
	return a.commitShortcutMutation(true, func(reg *shortcutRegistry) bool {
		return reg.ResetAll()
	})
}
