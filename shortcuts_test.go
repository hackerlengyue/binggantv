package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/store"
)

func TestShortcutToolbarSearchFollowsBinding(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	const action = "main.focus_search"
	// main.focus_search drives the search field of the current primary tab; the
	// default home tab renders the channel toolbar search.
	const searchLabel = "搜索频道"
	original := a.shortcutReg().BindingFor(action)
	if got := shortcutSearchHotkey(original, true); got != "mod+f" {
		t.Fatalf("default hotkey = %q", got)
	}
	// The toolbar search registers the chord its registry holds when the Main
	// shell mounts and keeps that registration until the shell is remade, so
	// each registry state below is exercised by a fresh Main window.
	mountMain := func() *ui.Tester {
		tt := newUITester(t, a.view, 1200, 720)
		tt.Frame()
		return tt
	}
	tt := mountMain()
	if tt.Focused(searchLabel) {
		t.Fatal("toolbar search started focused")
	}
	binding := ShortcutBinding{Mods: ui.Cmd | ui.Alt, Key: ui.KeyG}
	if got := shortcutSearchHotkey(binding, false); got != "mod+alt+g" {
		t.Fatalf("rebound hotkey = %q", got)
	}
	if !a.applyCapturedShortcut(action, binding) {
		t.Fatal("rebinding main.focus_search failed")
	}
	tt = mountMain()
	// Old default Cmd+F should no longer focus search after rebinding.
	tt.Key(original.Mods, original.Key)
	if tt.Focused(searchLabel) {
		t.Fatal("default key still focused search after rebinding")
	}
	// New binding Alt+Cmd+G focuses it.
	tt.Key(binding.Mods, binding.Key)
	if !tt.Focused(searchLabel) {
		t.Fatal("rebound key did not focus search")
	}
	a.unbindShortcutAction(action)
	if got := shortcutSearchHotkey(a.shortcutReg().BindingFor(action), false); got != "" {
		t.Fatalf("unbound hotkey = %q", got)
	}
	tt = mountMain()
	tt.Key(0, ui.KeyEscape)
	tt.Key(binding.Mods, binding.Key)
	if tt.Focused(searchLabel) {
		t.Fatal("unbound key still focused search")
	}

	for _, mods := range []ui.Modifiers{0, ui.Shift} {
		bare := ShortcutBinding{Mods: mods, Key: ui.KeyG}
		if got := shortcutSearchHotkey(bare, false); got == "" {
			t.Fatal("bare or Shift-only key was hidden while idle")
		}
		if got := shortcutSearchHotkey(bare, true); got != "" {
			t.Fatalf("text focus did not suppress %q", got)
		}
	}
	if got := shortcutSearchHotkey(ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyBackslash}, false); got != "" {
		t.Fatalf("search advertised an unsupported key: %q", got)
	}
}

func TestShortcutSidebarHintsFollowBindingAndAlias(t *testing.T) {
	a := &app{}
	const action = "main.toggle_sidebar"
	alias := ShortcutBinding{Mods: ui.Cmd | ui.Alt, Key: ui.KeyS}
	if got := a.shortcutTooltipHotkey(action); got != `mod+\` {
		t.Fatalf("sidebar button hotkey = %q", got)
	}
	if got, want := a.toggleShortcutHint(), a.shortcutReg().BindingFor(action).DisplayString()+" / "+alias.DisplayString(); got != want {
		t.Fatalf("sidebar hint = %q, want %q", got, want)
	}
	if err := a.shortcutReg().SetBinding("main.open_quick_play", alias); err != nil {
		t.Fatal(err)
	}
	if got, want := a.toggleShortcutHint(), a.shortcutReg().BindingFor(action).DisplayString(); got != want {
		t.Fatalf("sidebar hint showed a claimed alias: %q, want %q", got, want)
	}
	if err := a.shortcutReg().SetBinding(action, ShortcutBinding{}); err != nil {
		t.Fatal(err)
	}
	if a.toggleShortcutHint() != "" || a.shortcutTooltipHotkey(action) != "" {
		t.Fatal("unbound sidebar shortcut still has a hint")
	}
}

func TestShortcutPlayerMenuLabelFollowsBindingAndLocale(t *testing.T) {
	a := &app{settings: uiSettings{language: "en"}}
	const action, key, suffix = "player.toggle_hud", "隐藏控制栏 (H)", " (H)"
	label := func() string {
		return a.playerShortcutMenuLabel(i18n.Translator(a.settings.language), key, suffix, action)
	}
	if got := label(); got != "Hide Controls (H)" {
		t.Fatalf("default player label = %q", got)
	}
	binding := ShortcutBinding{Mods: ui.Alt, Key: ui.KeyH}
	if err := a.shortcutReg().SetBinding(action, binding); err != nil {
		t.Fatal(err)
	}
	a.settings.language = "ar"
	base := strings.TrimSuffix(i18n.T("ar", key), suffix)
	if got, want := label(), base+" \u2066("+binding.DisplayString()+")\u2069"; got != want {
		t.Fatalf("Arabic player label = %q, want %q", got, want)
	}
	if err := a.shortcutReg().SetBinding(action, ShortcutBinding{}); err != nil {
		t.Fatal(err)
	}
	if got := label(); got != base {
		t.Fatalf("unbound player label = %q, want %q", got, base)
	}
}

func TestShortcutCanonicalParseAndFormatRoundTrip(t *testing.T) {
	cases := []struct {
		raw  string
		want ShortcutBinding
	}{
		{"", ShortcutBinding{}},
		{"cmd+shift+m", ShortcutBinding{Mods: ui.Cmd | ui.Shift, Key: ui.KeyM}},
		{"shift+r", ShortcutBinding{Mods: ui.Shift, Key: ui.KeyR}},
		{"[", ShortcutBinding{Key: ui.KeyBracketLeft}},
		{"space", ShortcutBinding{Key: ui.KeySpace}},
		{`cmd+\`, ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyBackslash}},
		{"cmd+,", ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyComma}},
		{"alt+f12", ShortcutBinding{Mods: ui.Alt, Key: ui.KeyF12}},
		{"=", ShortcutBinding{Key: ui.KeyEqual}},
		{"-", ShortcutBinding{Key: ui.KeyMinus}},
		{"up", ShortcutBinding{Key: ui.KeyUp}},
		{"down", ShortcutBinding{Key: ui.KeyDown}},
		{"left", ShortcutBinding{Key: ui.KeyLeft}},
		{"right", ShortcutBinding{Key: ui.KeyRight}},
	}
	for _, tc := range cases {
		got, err := ParseShortcutBinding(tc.raw)
		if err != nil {
			t.Fatalf("ParseShortcutBinding(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseShortcutBinding(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
		if formatted := got.String(); formatted != tc.raw {
			t.Fatalf("ShortcutBinding.String() = %q, want %q", formatted, tc.raw)
		}
	}

	invalid := []string{
		"Cmd+M",
		"shift+cmd+m",
		"cmd+cmd+m",
		"cmd + m",
		"cmd+\nm",
		"cmd+bogus",
		"super+k",
		"+",
		"cmd+",
	}
	for _, bad := range invalid {
		if _, err := ParseShortcutBinding(bad); err == nil {
			t.Errorf("ParseShortcutBinding(%q) succeeded, expected error", bad)
		}
	}
}

func TestShortcutReservedKeyRejection(t *testing.T) {
	reg := newShortcutRegistry()

	reservedAllScopes := []ShortcutBinding{
		{Mods: ui.Cmd, Key: ui.KeyQ},
		{Mods: ui.Cmd, Key: ui.KeyW},
		{Mods: ui.Cmd, Key: ui.KeyC},
		{Mods: ui.Cmd, Key: ui.KeyV},
		{Mods: ui.Cmd, Key: ui.KeyX},
		{Mods: ui.Cmd, Key: ui.KeyA},
		{Mods: ui.Cmd, Key: ui.KeyZ},
		{Key: ui.KeyEscape},
		{Key: ui.KeyEnter},
		{Key: ui.KeyTab},
		{Key: ui.KeyBackspace},
		{Mods: ui.Shift, Key: ui.KeyTab},
	}
	for _, b := range reservedAllScopes {
		for _, actID := range []string{"main.refresh", "player.toggle_mute"} {
			err := reg.SetBinding(actID, b)
			var resErr *ShortcutReservedError
			if !errors.As(err, &resErr) {
				t.Fatalf("SetBinding(%s, %q) = %v, want *ShortcutReservedError", actID, b.String(), err)
			}
			if err := reg.ReplaceBinding(actID, b); !errors.As(err, &resErr) {
				t.Fatalf("ReplaceBinding(%s, %q) = %v, want *ShortcutReservedError", actID, b.String(), err)
			}
		}
	}

	// Bare 0-9 reserved in ScopePlayer only.
	for k := ui.Key0; k <= ui.Key9; k++ {
		err := reg.SetBinding("player.toggle_mute", ShortcutBinding{Key: k})
		var resErr *ShortcutReservedError
		if !errors.As(err, &resErr) {
			t.Fatalf("SetBinding(player.toggle_mute, %q) = %v, want *ShortcutReservedError", ShortcutBinding{Key: k}.String(), err)
		}
	}
	// A modified digit without a fixed player action is available.
	if err := reg.SetBinding("player.toggle_mute", ShortcutBinding{Mods: ui.Alt, Key: ui.Key1}); err != nil {
		t.Fatalf("Alt+1 in ScopePlayer should be allowed, got: %v", err)
	}
}

func TestShortcutConflictDetectionReplaceAndCrossScope(t *testing.T) {
	reg := newShortcutRegistry()

	// Intra-scope conflict: player.toggle_mute -> H (currently player.toggle_hud).
	err := reg.SetBinding("player.toggle_mute", ShortcutBinding{Key: ui.KeyH})
	var conflictErr *ShortcutConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("expected *ShortcutConflictError, got %v", err)
	}
	if conflictErr.ExistingActionID != "player.toggle_hud" || conflictErr.ExistingActionName != "显示 / 隐藏控制栏" {
		t.Fatalf("unexpected conflict metadata: %+v", conflictErr)
	}

	// ReplaceBinding moves H to toggle_mute and unbinds toggle_hud.
	if err := reg.ReplaceBinding("player.toggle_mute", ShortcutBinding{Key: ui.KeyH}); err != nil {
		t.Fatalf("ReplaceBinding failed: %v", err)
	}
	if got := reg.BindingFor("player.toggle_mute"); got != (ShortcutBinding{Key: ui.KeyH}) {
		t.Fatalf("toggle_mute = %+v, want H", got)
	}
	if got := reg.BindingFor("player.toggle_hud"); !got.IsEmpty() {
		t.Fatalf("toggle_hud = %+v, want unbound", got)
	}

	// Cross-scope non-conflict: same chord in ScopeMain and ScopePlayer is legal.
	chord := ShortcutBinding{Mods: ui.Shift, Key: ui.KeyK}
	if err := reg.SetBinding("main.refresh", chord); err != nil {
		t.Fatalf("SetBinding(main.refresh, shift+k): %v", err)
	}
	if err := reg.SetBinding("player.reconnect", chord); err != nil {
		t.Fatalf("SetBinding(player.reconnect, shift+k) should not conflict cross-scope: %v", err)
	}
}

func TestShortcutOverrideOnlyPersistenceAndEpochReload(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shortcuts.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newAppWithStore(st)
	// Initially no overrides -> key absent.
	if _, ok, err := st.GetSetting(kvKeyShortcuts); err != nil || ok {
		t.Fatalf("expected no shortcuts_v1 key initially, got ok=%v err=%v", ok, err)
	}

	// Override one action -> persists ONLY that single override.
	if !a.applyCapturedShortcut("player.toggle_mute", ShortcutBinding{Mods: ui.Shift, Key: ui.KeyK}) {
		t.Fatal("applyCapturedShortcut failed")
	}
	raw, ok, err := st.GetSetting(kvKeyShortcuts)
	if err != nil || !ok {
		t.Fatalf("expected shortcuts_v1 persisted, ok=%v err=%v", ok, err)
	}
	var saved map[string]string
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatalf("unmarshal shortcuts_v1: %v", err)
	}
	if len(saved) != 1 || saved["player.toggle_mute"] != "shift+k" {
		t.Fatalf("saved overrides = %v, want only player.toggle_mute=shift+k", saved)
	}

	// Rebinding back to default deletes the kv_settings key completely.
	if !a.applyCapturedShortcut("player.toggle_mute", ShortcutBinding{Key: ui.KeyM}) {
		t.Fatal("restoring default binding failed")
	}
	if _, ok, err := st.GetSetting(kvKeyShortcuts); err != nil || ok {
		t.Fatalf("expected shortcuts_v1 deleted when all defaults restored, ok=%v err=%v", ok, err)
	}

	// External update + storeEpoch bump refreshes in-memory overrides automatically.
	if err := st.SetSetting(kvKeyShortcuts, `{"main.open_split":"cmd+alt+m"}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	a.storeEpoch.Add(1)
	if got := a.shortcutReg().BindingFor("main.open_split").String(); got != "cmd+alt+m" {
		t.Fatalf("after storeEpoch bump, main.open_split = %q, want cmd+alt+m", got)
	}

	// performResetSettings clears overrides and deletes shortcuts_v1.
	a.performResetSettings()
	if got := a.shortcutReg().BindingFor("main.open_split").String(); got != "cmd+shift+m" {
		t.Fatalf("after performResetSettings, main.open_split = %q, want cmd+shift+m", got)
	}
	if _, ok, err := st.GetSetting(kvKeyShortcuts); err != nil || ok {
		t.Fatalf("expected shortcuts_v1 deleted after performResetSettings, ok=%v err=%v", ok, err)
	}
}

func TestShortcutBackupValidationAndCatalogParity(t *testing.T) {
	// Every action in defaultShortcutCatalog must be accepted by store validator
	// (including explicit unbinding and valid overrides).
	for _, act := range defaultShortcutCatalog {
		payload := fmt.Sprintf(`{%q:""}`, act.ID)
		if err := store.ValidateBackupShortcutsSetting(payload); err != nil {
			t.Fatalf("catalog action %q rejected by backup validator: %v", act.ID, err)
		}
	}

	// Valid swap within same scope passes.
	if err := store.ValidateBackupShortcutsSetting(`{"player.toggle_mute":"h","player.toggle_hud":"m"}`); err != nil {
		t.Fatalf("valid swap rejected: %v", err)
	}
	// Valid cross-scope same binding passes.
	if err := store.ValidateBackupShortcutsSetting(`{"main.refresh":"shift+k","player.reconnect":"shift+k"}`); err != nil {
		t.Fatalf("valid cross-scope binding rejected: %v", err)
	}

	// Rejections:
	oversizedEntries := make([]string, 0, 130)
	for i := 0; i < 130; i++ {
		oversizedEntries = append(oversizedEntries, fmt.Sprintf(`"main.fake_%d":"alt+a"`, i))
	}
	oversized := "{" + strings.Join(oversizedEntries, ",") + "}"

	badPayloads := []struct {
		name string
		raw  string
	}{
		{"not-object", `["cmd+k"]`},
		{"unknown-action", `{"player.does_not_exist":"k"}`},
		{"reserved-cmd-q", `{"main.refresh":"cmd+q"}`},
		{"reserved-ctrl-w", `{"main.refresh":"ctrl+w"}`},
		{"reserved-escape", `{"player.toggle_mute":"escape"}`},
		{"reserved-enter", `{"player.toggle_mute":"enter"}`},
		{"reserved-tab", `{"player.toggle_mute":"tab"}`},
		{"reserved-backspace", `{"player.toggle_mute":"backspace"}`},
		{"reserved-player-digit", `{"player.toggle_mute":"5"}`},
		{"intra-scope-dup-overrides", `{"player.toggle_mute":"k","player.toggle_hud":"k"}`},
		{"intra-scope-dup-against-default", `{"player.toggle_mute":"h"}`},
		{"non-canonical-order", `{"main.open_split":"shift+cmd+m"}`},
		{"control-char-in-value", "{\"player.toggle_mute\":\"k\\u0000\"}"},
		{"control-char-in-key", "{\"player.toggle_mute\\n\":\"k\"}"},
		{"oversized-map", oversized},
	}
	for _, tc := range badPayloads {
		if err := store.ValidateBackupShortcutsSetting(tc.raw); err == nil {
			t.Errorf("ValidateBackupShortcutsSetting(%s) succeeded, expected error", tc.name)
		}
	}

	// Full store ExportBackup -> ImportBackup round-trip.
	st1, err := store.Open(filepath.Join(t.TempDir(), "s1.db"))
	if err != nil {
		t.Fatalf("store.Open s1: %v", err)
	}
	t.Cleanup(func() { _ = st1.Close() })
	if err := st1.SetSetting(kvKeyShortcuts, `{"player.toggle_mute":"shift+k","main.open_split":"cmd+alt+m"}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rawBackup, err := st1.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}

	st2, err := store.Open(filepath.Join(t.TempDir(), "s2.db"))
	if err != nil {
		t.Fatalf("store.Open s2: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	if _, err := st2.ImportBackup(rawBackup, store.BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	a2 := newAppWithStore(st2)
	if got := a2.shortcutReg().BindingFor("player.toggle_mute").String(); got != "shift+k" {
		t.Fatalf("restored player.toggle_mute = %q, want shift+k", got)
	}
	if got := a2.shortcutReg().BindingFor("main.open_split").String(); got != "cmd+alt+m" {
		t.Fatalf("restored main.open_split = %q, want cmd+alt+m", got)
	}
}

func TestFixedPlayerShortcutsAreReservedOnlyInPlayerScope(t *testing.T) {
	for _, chord := range []string{
		"s", "shift+r", "shift+h", "shift+v", "shift+c",
		"alt+=", "alt+-", "alt+0", "l", "[", "]", `\`,
	} {
		t.Run(chord, func(t *testing.T) {
			binding, err := ParseShortcutBinding(chord)
			if err != nil {
				t.Fatal(err)
			}
			registry := newShortcutRegistry()
			var reserved *ShortcutReservedError
			if err := registry.SetBinding("player.toggle_mute", binding); !errors.As(err, &reserved) {
				t.Fatalf("expected reserved player shortcut, got %v", err)
			}
			playerOverride := fmt.Sprintf(`{"player.toggle_mute":%q}`, chord)
			if err := registry.LoadOverridesJSON(playerOverride); err != nil {
				t.Fatal(err)
			}
			if registry.IsOverridden("player.toggle_mute") {
				t.Fatal("loading local overrides accepted a fixed player shortcut")
			}
			if err := store.ValidateBackupShortcutsSetting(playerOverride); err == nil {
				t.Fatal("backup accepted a fixed player shortcut as a player override")
			}
			if err := registry.SetBinding("main.refresh", binding); err != nil {
				t.Fatalf("main shortcut rejected: %v", err)
			}
			mainOverride := fmt.Sprintf(`{"main.refresh":%q}`, chord)
			if err := store.ValidateBackupShortcutsSetting(mainOverride); err != nil {
				t.Fatalf("backup rejected main shortcut: %v", err)
			}
		})
	}
}

func TestShortcutSettingsKeyCaptureUI(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ui_shortcuts.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"

	tt := newUITester(t, a.settingsWindowView, 1000, 960)
	tt.Frame()

	if !tt.HasText("主窗口") || !tt.HasText("播放器") {
		t.Fatalf("expected scope headings 主窗口 and 播放器, texts=%v", tt.Texts())
	}

	// Click the "M" badge directly to arm recording for player.toggle_mute.
	if err := tt.Click("M"); err != nil {
		t.Fatalf("Click M badge failed: %v", err)
	}
	if a.shortcutRecordingID != "player.toggle_mute" {
		t.Fatalf("shortcutRecordingID = %q, want player.toggle_mute", a.shortcutRecordingID)
	}
	if !tt.HasText("请按下快捷键…") {
		t.Fatalf("expected capture prompt 请按下快捷键…, texts=%v", tt.Texts())
	}

	// Pressing Escape cancels recording without error.
	tt.Key(0, ui.KeyEscape)
	if a.shortcutRecordingID != "" {
		t.Fatalf("expected Escape to cancel recording, got %q", a.shortcutRecordingID)
	}

	// Record a valid binding: Shift+K.
	a.startShortcutRecording("player.toggle_mute")
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyK)
	if got := a.shortcutReg().BindingFor("player.toggle_mute").String(); got != "shift+k" {
		t.Fatalf("after capture Shift+K, toggle_mute = %q, want shift+k", got)
	}
	if !tt.HasText("已自定义") {
		t.Fatal("expected 已自定义 badge after custom binding")
	}

	// Record a conflicting binding: H (owned by player.toggle_hud) -> conflict banner appears.
	a.startShortcutRecording("player.toggle_mute")
	tt.Frame()
	tt.Key(0, ui.KeyH)
	if a.shortcutConflict == nil || a.shortcutConflict.ExistingActionID != "player.toggle_hud" {
		t.Fatalf("expected conflict with player.toggle_hud, got %+v", a.shortcutConflict)
	}
	if !tt.HasText("替换原有绑定") {
		t.Fatalf("expected conflict banner with 替换原有绑定 button, texts=%v", tt.Texts())
	}

	// Click "替换原有绑定" -> conflict resolved, toggle_hud becomes unbound.
	if err := tt.Click("替换原有绑定"); err != nil {
		t.Fatalf("Click 替换原有绑定 failed: %v", err)
	}
	if got := a.shortcutReg().BindingFor("player.toggle_mute").String(); got != "h" {
		t.Fatalf("after replace, toggle_mute = %q, want h", got)
	}
	if got := a.shortcutReg().BindingFor("player.toggle_hud"); !got.IsEmpty() {
		t.Fatalf("after replace, toggle_hud = %q, want unbound", got.String())
	}

	// Record a reserved key: Cmd+Q -> error banner appears, binding untouched.
	a.startShortcutRecording("player.toggle_mute")
	tt.Frame()
	tt.Key(ui.Cmd, ui.KeyQ)
	if a.shortcutError == "" {
		t.Fatal("expected reserved shortcut error")
	}
	if !tt.HasText("该系统保留快捷键不可修改") {
		t.Fatalf("expected reserved-key alert text, texts=%v", tt.Texts())
	}
	if got := a.shortcutReg().BindingFor("player.toggle_mute").String(); got != "h" {
		t.Fatalf("reserved key must not alter binding, got %q", got)
	}

	// Reset all shortcuts via top "恢复默认" button -> deletes persisted key.
	if err := tt.Click("恢复默认"); err != nil {
		t.Fatalf("Click 恢复默认 failed: %v", err)
	}
	if a.shortcutReg().HasOverrides() {
		t.Fatal("expected all overrides cleared after clicking 恢复默认")
	}
	if _, ok, err := st.GetSetting(kvKeyShortcuts); err != nil || ok {
		t.Fatalf("expected shortcuts_v1 deleted after reset, ok=%v err=%v", ok, err)
	}
}

func TestDeepLinkCancelsShortcutRecordingBeforeFocusingWindow(t *testing.T) {
	a := newApp()
	a.startShortcutRecording("main.open_settings")
	if a.shortcutRecordingID == "" {
		t.Fatal("shortcut recorder did not start")
	}
	a.shortcutConflict = &ShortcutConflictError{Scope: ScopeMain, ExistingActionID: "main.open_split"}
	a.shortcutConflictActionID = "main.open_settings"
	a.shortcutError = "shortcut conflict"
	a.shareLinkOpen = true
	focused := false
	a.focusMainFn = func() {
		focused = true
		if a.shortcutRecordingID != "" || a.shortcutConflict != nil ||
			a.shortcutConflictActionID != "" || a.shortcutError != "" || a.shareLinkOpen {
			t.Fatal("deep link focused the window with transient shortcut or share UI still active")
		}
	}

	a.handleDeepLink("invalid deep link")
	if !focused {
		t.Fatal("deep link did not reach the window focus callback")
	}
}

func TestShortcutRuntimeDispatchMainAndPlayer(t *testing.T) {
	// 1. Main Window: rebind main.toggle_sidebar to Alt+K.
	a := newApp()
	a.settings.language = "简体中文"
	if err := a.shortcutReg().SetBinding("main.toggle_sidebar", ShortcutBinding{Mods: ui.Alt, Key: ui.KeyK}); err != nil {
		t.Fatalf("SetBinding main.toggle_sidebar: %v", err)
	}
	ttMain := newUITester(t, a.view, 960, 640)
	ttMain.Frame()
	initialCollapsed := a.collapsed

	// Old default Cmd+\ should no longer toggle sidebar.
	ttMain.Key(ui.Cmd, ui.KeyBackslash)
	if a.collapsed != initialCollapsed {
		t.Fatal("old default Cmd+\\ toggled sidebar after rebind")
	}
	// New binding Alt+K toggles sidebar.
	ttMain.Key(ui.Alt, ui.KeyK)
	if a.collapsed == initialCollapsed {
		t.Fatal("rebound Alt+K did not toggle sidebar")
	}

	// 2. Player Window: rebind player.toggle_mute to K.
	ch := model.Channel{model.KeyName: "Test Channel", model.KeyURL: "https://example.com/live.m3u8"}
	a.player.sessionActive = true
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	a.player.muted = false
	if err := a.shortcutReg().SetBinding("player.toggle_mute", ShortcutBinding{Key: ui.KeyK}); err != nil {
		t.Fatalf("SetBinding player.toggle_mute: %v", err)
	}
	ttPlayer := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	ttPlayer.Frame()

	// Old default M should no longer mute.
	ttPlayer.Key(0, ui.KeyM)
	if a.player.muted {
		t.Fatal("old default M toggled mute after rebind")
	}
	// New binding K toggles mute.
	ttPlayer.Key(0, ui.KeyK)
	if !a.player.muted {
		t.Fatal("rebound K did not toggle mute")
	}
}

func findAppMenuItemByID(items []*mygo.MenuItem, id string) *mygo.MenuItem {
	for _, it := range items {
		if it == nil {
			continue
		}
		if it.ID == id {
			return it
		}
		if found := findAppMenuItemByID(it.Submenu, id); found != nil {
			return found
		}
	}
	return nil
}

func findAppMenuItemWithAccel(items []*mygo.MenuItem, accel string) *mygo.MenuItem {
	for _, it := range items {
		if it == nil {
			continue
		}
		if it.Accelerator == accel {
			return it
		}
		if found := findAppMenuItemWithAccel(it.Submenu, accel); found != nil {
			return found
		}
	}
	return nil
}

func TestMenuBarAcceleratorsReflectCustomShortcutsAndSuppressDuringRecording(t *testing.T) {
	a := newApp()
	a.settings.language = "English"
	wm := &windowManager{app: a}
	registerWindowManager(a, wm)
	t.Cleanup(func() { unregisterWindowManager(a) })

	rebuilds := 0
	origRebuild := rebuildOSMenuBar
	rebuildOSMenuBar = func(m *windowManager) {
		if m == wm {
			rebuilds++
		}
	}
	t.Cleanup(func() { rebuildOSMenuBar = origRebuild })

	// Default accelerators follow defaultShortcutCatalog.
	items := wm.buildApplicationMenuItems("English", "windows")
	if got := findAppMenuItemByID(items, "toggle-sidebar").Accelerator; got != `CmdOrCtrl+\` {
		t.Fatalf("default toggle-sidebar accel = %q, want CmdOrCtrl+\\", got)
	}
	if got := findAppMenuItemByID(items, "open-settings").Accelerator; got != "CmdOrCtrl+," {
		t.Fatalf("default open-settings accel = %q, want CmdOrCtrl+,", got)
	}
	if findAppMenuItemWithAccel(items, "F11") == nil {
		t.Fatal("expected F11 accelerator on windows by default")
	}

	// Custom bindings propagate to menu bar; bare/Shift-only bindings are omitted
	// from menu accelerators while function keys (F5) and modified chords are emitted.
	if !a.applyCapturedShortcut("main.open_settings", ShortcutBinding{Mods: ui.Alt, Key: ui.KeyP}) {
		t.Fatal("applyCapturedShortcut(main.open_settings, Alt+P) failed")
	}
	if !a.applyCapturedShortcut("main.open_quick_play", ShortcutBinding{Key: ui.KeyF5}) {
		t.Fatal("applyCapturedShortcut(main.open_quick_play, F5) failed")
	}
	if !a.applyCapturedShortcut("main.open_browser", ShortcutBinding{Mods: ui.Shift, Key: ui.KeyB}) {
		t.Fatal("applyCapturedShortcut(main.open_browser, Shift+B) failed")
	}
	if !a.applyCapturedShortcut("main.open_split", ShortcutBinding{Key: ui.KeyK}) {
		t.Fatal("applyCapturedShortcut(main.open_split, K) failed")
	}
	if rebuilds < 4 {
		t.Fatalf("expected menu bar rebuilds on shortcut changes, got %d", rebuilds)
	}

	items = wm.buildApplicationMenuItems("English", "windows")
	if got := findAppMenuItemByID(items, "open-settings").Accelerator; got != "Alt+P" {
		t.Fatalf("custom open-settings accel = %q, want Alt+P", got)
	}
	if got := findAppMenuItemByID(items, "open-quick-play").Accelerator; got != "F5" {
		t.Fatalf("custom open-quick-play accel = %q, want F5", got)
	}
	if got := findAppMenuItemByID(items, "open-browser").Accelerator; got != "" {
		t.Fatalf("Shift-only open-browser accel = %q, want empty", got)
	}
	if got := findAppMenuItemByID(items, "open-split").Accelerator; got != "" {
		t.Fatalf("bare open-split accel = %q, want empty", got)
	}

	// Rebinding F11 to another player action removes non-darwin F11 menu accelerator.
	if !a.applyCapturedShortcut("player.toggle_mute", ShortcutBinding{Key: ui.KeyF11}) {
		t.Fatal("applyCapturedShortcut(player.toggle_mute, F11) failed")
	}
	items = wm.buildApplicationMenuItems("English", "windows")
	if findAppMenuItemWithAccel(items, "F11") != nil {
		t.Fatal("expected F11 menu accelerator suppressed when F11 is rebound in ScopePlayer")
	}
	a.resetShortcutAction("player.toggle_mute")
	a.unbindShortcutAction("player.toggle_fullscreen")
	items = wm.buildApplicationMenuItems("English", "windows")
	if findAppMenuItemWithAccel(items, "F11") != nil {
		t.Fatal("expected F11 menu accelerator suppressed when player.toggle_fullscreen is unbound")
	}
	a.resetShortcutAction("player.toggle_fullscreen")

	// Entering recording mode rebuilds menu bar and suppresses all customizable accelerators + F11.
	beforeRec := rebuilds
	a.startShortcutRecording("main.open_settings")
	if rebuilds != beforeRec+1 {
		t.Fatalf("entering recording did not trigger menu bar rebuild (before=%d after=%d)", beforeRec, rebuilds)
	}
	items = wm.buildApplicationMenuItems("English", "windows")
	for _, id := range []string{"toggle-sidebar", "open-settings", "open-quick-play", "open-browser", "open-split"} {
		if got := findAppMenuItemByID(items, id).Accelerator; got != "" {
			t.Fatalf("during recording, %s accel = %q, want empty", id, got)
		}
	}
	if findAppMenuItemWithAccel(items, "F11") != nil {
		t.Fatal("during recording, F11 accel should be suppressed")
	}

	// Exiting recording via clearSettingsWindowTransientState clears all UI state and rebuilds menu bar.
	a.shortcutConflict = &ShortcutConflictError{Scope: ScopeMain, Binding: ShortcutBinding{Key: ui.KeyK}, ExistingActionID: "main.open_split"}
	a.shortcutConflictActionID = "main.refresh"
	a.shortcutError = "该系统保留快捷键不可修改"
	beforeClear := rebuilds
	wm.clearSettingsWindowTransientState()
	if a.shortcutRecordingID != "" || a.shortcutConflict != nil || a.shortcutConflictActionID != "" || a.shortcutError != "" {
		t.Fatalf("clearSettingsWindowTransientState left shortcut UI state armed: rec=%q conflict=%v err=%q",
			a.shortcutRecordingID, a.shortcutConflict, a.shortcutError)
	}
	if rebuilds != beforeClear+1 {
		t.Fatalf("exiting recording via clearSettingsWindowTransientState did not rebuild menu bar (before=%d after=%d)", beforeClear, rebuilds)
	}

	// Resetting all shortcuts triggers rebuild and restores defaults.
	beforeReset := rebuilds
	a.resetAllShortcuts()
	if rebuilds <= beforeReset {
		t.Fatalf("resetAllShortcuts did not trigger menu bar rebuild (before=%d after=%d)", beforeReset, rebuilds)
	}

	// Settings window sidebar shortcut honors custom main.toggle_sidebar binding.
	if !a.applyCapturedShortcut("main.toggle_sidebar", ShortcutBinding{Mods: ui.Alt, Key: ui.KeyS}) {
		t.Fatal("applyCapturedShortcut(main.toggle_sidebar, Alt+S) failed")
	}
	ttSettings := newUITester(t, a.settingsWindowView, 960, 720)
	ttSettings.Frame()
	startCollapsed := a.collapsed
	ttSettings.Key(ui.Cmd, ui.KeyBackslash)
	if a.collapsed != startCollapsed {
		t.Fatal("old default Cmd+\\ toggled sidebar in Settings window after rebind")
	}
	ttSettings.Key(ui.Alt, ui.KeyS)
	if a.collapsed == startCollapsed {
		t.Fatal("rebound Alt+S did not toggle sidebar in Settings window")
	}
}

func TestPlayerF11FallbackTracksMainRebinding(t *testing.T) {
	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			a := newApp()
			wm := &windowManager{app: a}
			win := &playerViewWindow{menuHandlesF11: func() bool { return wm.menuOwnsPlayerF11(goos) }}
			playerView := newUITester(t, func() { a.playerView(win) }, 960, 540)
			mainView := newUITester(t, a.view, 960, 640)
			playerView.Frame()
			mainView.Frame()
			if findAppMenuItemWithAccel(wm.buildApplicationMenuItems("English", goos), "F11") == nil {
				t.Fatal("View menu should initially own F11")
			}
			playerView.Key(0, ui.KeyF11)
			if a.player.fullScreen {
				t.Fatal("player handled F11 while the native menu owned it")
			}

			if !a.applyCapturedShortcut("main.toggle_sidebar", ShortcutBinding{Key: ui.KeyF11}) {
				t.Fatal("rebinding main.toggle_sidebar to F11 failed")
			}
			if findAppMenuItemWithAccel(wm.buildApplicationMenuItems("English", goos), "F11") != nil {
				t.Fatal("global menu still intercepts F11 after rebinding in Main")
			}
			playerView.Frame()
			mainView.Frame()
			playerView.Key(0, ui.KeyF11)
			if !a.player.fullScreen {
				t.Fatal("player did not take over F11")
			}
			collapsed := a.collapsed
			mainView.Key(0, ui.KeyF11)
			if a.collapsed == collapsed {
				t.Fatal("rebinding F11 did not toggle the sidebar in Main")
			}
		})
	}
}

func TestMainMenuAcceleratorYieldsToPlayerShortcut(t *testing.T) {
	a := newApp()
	wm := &windowManager{app: a}
	binding := ShortcutBinding{Mods: ui.Alt, Key: ui.KeyK}
	if err := a.shortcutReg().SetBinding("main.toggle_sidebar", binding); err != nil {
		t.Fatal(err)
	}
	sidebarAccelerator := func(goos string) string {
		items := wm.buildApplicationMenuItems("English", goos)
		return findAppMenuItemByID(items, "toggle-sidebar").Accelerator
	}
	if got := sidebarAccelerator("windows"); got != "Alt+K" {
		t.Fatalf("noncolliding main menu accelerator = %q", got)
	}
	if err := a.shortcutReg().SetBinding("player.toggle_mute", binding); err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"windows", "linux"} {
		if got := sidebarAccelerator(goos); got != "" {
			t.Errorf("%s main menu still intercepts the Player binding: %q", goos, got)
		}
	}
	if got := sidebarAccelerator("darwin"); got != "Alt+K" {
		t.Fatalf("macOS sidebar accelerator = %q", got)
	}

	mainView := newUITester(t, a.view, 960, 640)
	collapsed := a.collapsed
	mainView.Key(binding.Mods, binding.Key)
	if a.collapsed == collapsed {
		t.Fatal("main window lost its local sidebar binding")
	}
	playerView := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	muted := a.player.muted
	playerView.Key(binding.Mods, binding.Key)
	if a.player.muted == muted {
		t.Fatal("player window lost its local mute binding")
	}
}

func TestShortcutScopeMainBareAndShiftOnlyGuardFocusAndModal(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.activeTab = "home"

	settingsOpened := 0
	quickPlayOpened := 0
	a.setWindowHooks(windowHooks{
		openSettings: func() { settingsOpened++ },
		openQuick:    func() { quickPlayOpened++ },
	})

	if err := a.shortcutReg().SetBinding("main.toggle_sidebar", ShortcutBinding{Key: ui.KeyK}); err != nil {
		t.Fatalf("SetBinding main.toggle_sidebar: %v", err)
	}
	if err := a.shortcutReg().SetBinding("main.open_settings", ShortcutBinding{Mods: ui.Shift, Key: ui.KeyO}); err != nil {
		t.Fatalf("SetBinding main.open_settings: %v", err)
	}
	if err := a.shortcutReg().SetBinding("main.open_quick_play", ShortcutBinding{Key: ui.KeyJ}); err != nil {
		t.Fatalf("SetBinding main.open_quick_play: %v", err)
	}

	tt := newUITester(t, a.view, 1080, 720)
	tt.Frame()

	// 1. Focus search input (FocusTakesText() == true) -> bare K and Shift+O must NOT fire shortcuts.
	tt.Key(ui.Cmd, ui.KeyF)
	tt.Frame()
	collapsedBefore := a.collapsed
	tt.Key(0, ui.KeyK)
	tt.Key(ui.Shift, ui.KeyO)
	tt.Key(0, ui.KeyJ)
	if a.collapsed != collapsedBefore || settingsOpened != 0 || quickPlayOpened != 0 {
		t.Fatalf("bare/Shift-only ScopeMain shortcuts fired while text input focused (collapsed=%v->%v settings=%d quick=%d)",
			collapsedBefore, a.collapsed, settingsOpened, quickPlayOpened)
	}

	// 2. Blur text input, open a page modal -> bare/Shift-only global main commands must NOT fire.
	tt.ClickAt(ui.Point{X: 10, Y: 10})
	tt.Frame()
	a.addModalOpen = true
	a.publishUI(changeModal)
	tt.Frame()
	tt.Key(0, ui.KeyK)
	tt.Key(ui.Shift, ui.KeyO)
	tt.Key(0, ui.KeyJ)
	if a.collapsed != collapsedBefore || settingsOpened != 0 || quickPlayOpened != 0 {
		t.Fatalf("bare/Shift-only ScopeMain shortcuts fired while modal open (collapsed=%v->%v settings=%d quick=%d)",
			collapsedBefore, a.collapsed, settingsOpened, quickPlayOpened)
	}

	// 3. Close modal with no text input focused -> rebound bare/Shift-only shortcuts fire normally.
	a.addModalOpen = false
	a.publishUI(changeModal)
	tt.Frame()
	tt.ClickAt(ui.Point{X: 4, Y: 4})
	tt.Frame()
	tt.Key(0, ui.KeyK)
	if a.collapsed == collapsedBefore {
		t.Fatal("bare K did not toggle sidebar when idle")
	}
	tt.Key(ui.Shift, ui.KeyO)
	if settingsOpened != 1 {
		t.Fatalf("Shift+O settingsOpened = %d, want 1", settingsOpened)
	}
	tt.Key(0, ui.KeyJ)
	if quickPlayOpened != 1 {
		t.Fatalf("bare J quickPlayOpened = %d, want 1", quickPlayOpened)
	}
}

// TestShortcutBindingDeliveryGuards pins the retained bindings' delivery-time
// guards: a blocked player shortcut never runs, a capture session removes the
// registrations, and a bare main shortcut yields to a focused text input.
func TestShortcutBindingDeliveryGuards(t *testing.T) {
	a := newApp()
	w := lobeTestWindowSignals("", "")
	blocked := true
	playerFired := 0
	player := newUITester(t, func() {
		a.bindPlayerShortcut(w, func() bool { return blocked }, "player.toggle_mute", func() { playerFired++ })
	}, 240, 120)
	player.Key(0, ui.KeyM)
	if playerFired != 0 {
		t.Fatal("blocked player shortcut ran")
	}
	blocked = false
	player.Key(0, ui.KeyM)
	if playerFired != 1 {
		t.Fatalf("unblocked player shortcut ran %d times, want 1", playerFired)
	}

	// Entering capture mode unregisters the binding, exiting re-registers it.
	w.appearance.shortcutRecordingID.Set("player.toggle_mute")
	player.Frame()
	player.Key(0, ui.KeyM)
	if playerFired != 1 {
		t.Fatal("player shortcut ran while recording a chord")
	}
	w.appearance.shortcutRecordingID.Set("")
	player.Frame()
	player.Key(0, ui.KeyM)
	if playerFired != 2 {
		t.Fatalf("player shortcut after capture ran %d times, want 2", playerFired)
	}

	// A bare main shortcut yields to a focused text input, then fires once the
	// focus leaves it.
	if err := a.shortcutReg().SetBinding("main.toggle_sidebar", ShortcutBinding{Key: ui.KeyK}); err != nil {
		t.Fatalf("SetBinding main.toggle_sidebar: %v", err)
	}
	mainFired := 0
	query := ui.NewSignal("")
	main := newUITester(t, func() {
		ui.TextInputBase(query).Label("probe-input")
		a.bindMainShortcut(w, "main.toggle_sidebar", func() { mainFired++ })
	}, 320, 160)
	main.Frame()
	if err := main.Focus("probe-input"); err != nil {
		t.Fatalf("Focus probe-input: %v", err)
	}
	main.Frame()
	main.Key(0, ui.KeyK)
	if mainFired != 0 {
		t.Fatal("bare main shortcut fired while a text input had the focus")
	}
	main.Key(0, ui.KeyEscape)
	main.Frame()
	main.Key(0, ui.KeyK)
	if mainFired != 1 {
		t.Fatalf("bare main shortcut fired %d times after the text focus left, want 1", mainFired)
	}
}

func TestShortcutCrossPlatformCmdCtrlAliasingAndSuperCapture(t *testing.T) {
	// ParseShortcutBinding rejects simultaneous cmd+ctrl.
	if _, err := ParseShortcutBinding("cmd+ctrl+k"); err == nil {
		t.Fatal("ParseShortcutBinding(cmd+ctrl+k) succeeded, expected error")
	}

	// DisplayStringForOS("windows") and MenuAccelerator() deduplicate Ctrl/Cmd.
	both := ShortcutBinding{Mods: ui.Cmd | ui.Ctrl, Key: ui.KeyK}
	if got := both.DisplayStringForOS("windows"); got != "Ctrl+K" {
		t.Fatalf("DisplayStringForOS(windows) for Cmd|Ctrl+K = %q, want Ctrl+K", got)
	}
	if got := both.DisplayStringForOS("linux"); got != "Ctrl+K" {
		t.Fatalf("DisplayStringForOS(linux) for Cmd|Ctrl+K = %q, want Ctrl+K", got)
	}
	if got := both.MenuAccelerator(); got != "CmdOrCtrl+K" {
		t.Fatalf("MenuAccelerator() for Cmd|Ctrl+K = %q, want CmdOrCtrl+K", got)
	}

	// Non-darwin capture rejects ui.Super instead of silently stripping it into a bare key.
	origOS := shortcutRuntimeOS
	shortcutRuntimeOS = func() string { return "windows" }
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	a := newApp()
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"
	tt := newUITester(t, a.settingsWindowView, 1000, 960)
	tt.Frame()

	a.startShortcutRecording("player.toggle_mute")
	tt.Frame()
	tt.Key(ui.Super, ui.KeyK)
	if a.shortcutRecordingID != "" {
		t.Fatalf("expected recording to stop after rejected Super chord, got %q", a.shortcutRecordingID)
	}
	if a.shortcutError == "" {
		t.Fatal("expected reserved/unsupported shortcut error for non-darwin ui.Super capture")
	}
	if got := a.shortcutReg().BindingFor("player.toggle_mute").String(); got != "m" {
		t.Fatalf("non-darwin Super+K must not rebind player.toggle_mute, got %q", got)
	}
}

func TestShortcutRegistryCtrlCmdConflictSymmetryWithBackup(t *testing.T) {
	// The backup validator keeps "ctrl+…" and "cmd+…" as distinct portable
	// tokens (⌃F and ⌘F are different chords on macOS), so a macOS backup may
	// carry Refresh=⌃F alongside Focus Search's default ⌘F. On Windows/Linux,
	// where Ctrl aliases Cmd, the registry must still never leave two active
	// actions on one physical chord: LoadOverridesJSON resolves the collision.
	// Run the registry under Windows/Linux semantics; macOS distinctness is
	// covered by TestShortcutDarwinKeepsCtrlAndCmdDistinct and
	// TestShortcutRegistryCtrlCmdDistinctBackupAcrossOS.
	origOS := shortcutRuntimeOS
	shortcutRuntimeOS = func() string { return "windows" }
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	// 1. SetBinding must report an intra-scope conflict for Ctrl+F against
	// main.focus_search's default Cmd+F so persisted overrides can never fail
	// ValidateBackupShortcutsSetting.
	reg := newShortcutRegistry()
	err := reg.SetBinding("main.refresh", ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyF})
	var conflictErr *ShortcutConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("SetBinding(main.refresh, Ctrl+F) = %v, want *ShortcutConflictError against main.focus_search", err)
	}
	if conflictErr.ExistingActionID != "main.focus_search" {
		t.Fatalf("conflict ExistingActionID = %q, want main.focus_search", conflictErr.ExistingActionID)
	}

	// 2. ReplaceBinding(main.refresh, Ctrl+F) must unbind main.focus_search,
	// producing overrides that pass ValidateBackupShortcutsSetting and full
	// SQLite ExportBackup -> ImportBackup round-trip.
	st1, err := store.Open(filepath.Join(t.TempDir(), "sym_src.db"))
	if err != nil {
		t.Fatalf("store.Open src: %v", err)
	}
	t.Cleanup(func() { _ = st1.Close() })

	a := newAppWithStore(st1)
	if err := a.shortcutReg().ReplaceBinding("main.refresh", ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyF}); err != nil {
		t.Fatalf("ReplaceBinding(main.refresh, Ctrl+F): %v", err)
	}
	if got := a.shortcutReg().BindingFor("main.focus_search"); !got.IsEmpty() {
		t.Fatalf("expected main.focus_search unbound after Ctrl+F replace, got %q", got.String())
	}
	a.persistShortcuts()

	encoded, err := a.shortcutReg().MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides: %v", err)
	}
	if err := store.ValidateBackupShortcutsSetting(encoded); err != nil {
		t.Fatalf("persisted overrides %s rejected by ValidateBackupShortcutsSetting: %v", encoded, err)
	}

	backupRaw, err := st1.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	st2, err := store.Open(filepath.Join(t.TempDir(), "sym_dst.db"))
	if err != nil {
		t.Fatalf("store.Open dst: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	if _, err := st2.ImportBackup(backupRaw, store.BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup failed for Ctrl+F replace backup: %v", err)
	}

	// 3. ResetAction on main.focus_search restores Cmd+F and unbinds main.refresh (Ctrl+F).
	if !a.shortcutReg().ResetAction("main.focus_search") {
		t.Fatal("ResetAction(main.focus_search) returned false")
	}
	if got := a.shortcutReg().BindingFor("main.refresh"); !got.IsEmpty() {
		t.Fatalf("expected main.refresh unbound when main.focus_search reset to Cmd+F, got %q", got.String())
	}
	encodedAfterReset, err := a.shortcutReg().MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides after reset: %v", err)
	}
	if err := store.ValidateBackupShortcutsSetting(encodedAfterReset); err != nil {
		t.Fatalf("post-reset overrides %s rejected by ValidateBackupShortcutsSetting: %v", encodedAfterReset, err)
	}

	// 4. LoadOverridesJSON drops legacy/corrupt ctrl+f entries colliding with default cmd+f.
	loaded := newShortcutRegistry()
	if err := loaded.LoadOverridesJSON(`{"main.refresh":"ctrl+f"}`); err != nil {
		t.Fatalf("LoadOverridesJSON: %v", err)
	}
	if got := loaded.BindingFor("main.refresh").String(); got != "cmd+r" {
		t.Fatalf("colliding ctrl+f override should be skipped on load, got main.refresh=%q", got)
	}
}

// TestShortcutDarwinKeepsCtrlAndCmdDistinct pins macOS modifier semantics:
// ⌃F and ⌘F are different chords, so they never conflict, and resolving a
// conflict must never unbind the default ⌘F action.
func TestShortcutDarwinKeepsCtrlAndCmdDistinct(t *testing.T) {
	if ui.Cmd == ui.Ctrl {
		t.Skip("Cmd and Ctrl share a modifier bit on this platform")
	}
	ctrlF := ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyF}
	cmdF := ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyF}
	if got := ctrlF.String(); got != "ctrl+f" {
		t.Fatalf("Ctrl+F String() = %q, want ctrl+f", got)
	}
	if got := cmdF.String(); got != "cmd+f" {
		t.Fatalf("Cmd+F String() = %q, want cmd+f", got)
	}

	reg := newShortcutRegistry()
	if act, conflict := reg.FindConflict(ScopeMain, ctrlF, "main.refresh"); conflict {
		t.Fatalf("Ctrl+F falsely conflicts with %s (%s)", act.ID, act.Label)
	}
	if err := reg.SetBinding("main.refresh", ctrlF); err != nil {
		t.Fatalf("SetBinding(main.refresh, Ctrl+F): %v", err)
	}
	if got := reg.BindingFor("main.focus_search"); got != cmdF {
		t.Fatalf("setting Ctrl+F altered the default Cmd+F binding to %q", got.String())
	}
	if err := reg.ReplaceBinding("main.add_config", ctrlF); err != nil {
		t.Fatalf("ReplaceBinding(main.add_config, Ctrl+F): %v", err)
	}
	if got := reg.BindingFor("main.focus_search"); got != cmdF {
		t.Fatalf("replacing with Ctrl+F unbound the default Cmd+F binding (now %q)", got.String())
	}

	// Load and save must keep the ⌃ and ⌘ spellings completely distinct.
	loaded := newShortcutRegistry()
	if err := loaded.LoadOverridesJSON(`{"main.refresh":"ctrl+f"}`); err != nil {
		t.Fatalf("LoadOverridesJSON: %v", err)
	}
	if got := loaded.BindingFor("main.refresh"); got != ctrlF {
		t.Fatalf("loaded main.refresh = %q, want ctrl+f", got.String())
	}
	if got := loaded.BindingFor("main.focus_search"); got != cmdF {
		t.Fatalf("loading ctrl+f altered the default Cmd+F binding to %q", got.String())
	}
	encoded, err := loaded.MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides: %v", err)
	}
	if encoded != `{"main.refresh":"ctrl+f"}` {
		t.Fatalf("persisted overrides = %s, want exactly ctrl+f", encoded)
	}

	// A same-chord "cmd+f" override still conflicts with the default Cmd+F and
	// is dropped on load, as before.
	colliding := newShortcutRegistry()
	if err := colliding.LoadOverridesJSON(`{"main.refresh":"cmd+f"}`); err != nil {
		t.Fatalf("LoadOverridesJSON(cmd+f): %v", err)
	}
	if got := colliding.BindingFor("main.refresh").String(); got != "cmd+r" {
		t.Fatalf("cmd+f override should still collide with default Cmd+F, got main.refresh=%q", got)
	}

	// Restoring the default Cmd+F must not unbind a Ctrl+F override.
	resetting := newShortcutRegistry()
	if err := resetting.SetBinding("main.focus_search", ShortcutBinding{Mods: ui.Alt, Key: ui.KeyF}); err != nil {
		t.Fatalf("SetBinding(main.focus_search, Alt+F): %v", err)
	}
	if err := resetting.SetBinding("main.refresh", ctrlF); err != nil {
		t.Fatalf("SetBinding(main.refresh, Ctrl+F): %v", err)
	}
	if !resetting.ResetAction("main.focus_search") {
		t.Fatal("ResetAction(main.focus_search) returned false")
	}
	if got := resetting.BindingFor("main.refresh"); got != ctrlF {
		t.Fatalf("restoring default Cmd+F unbound the Ctrl+F override (now %q)", got.String())
	}
}

// assertNoDuplicateActiveChords fails when two actions in one scope hold the
// same physical chord on goos.
func assertNoDuplicateActiveChords(t *testing.T, goos string, reg *shortcutRegistry) {
	t.Helper()
	seen := map[ShortcutScope]map[ShortcutBinding]string{}
	for _, act := range defaultShortcutCatalog {
		b := reg.BindingFor(act.ID)
		if b.IsEmpty() {
			continue
		}
		if seen[act.Scope] == nil {
			seen[act.Scope] = make(map[ShortcutBinding]string)
		}
		collapsed := collapseShortcutCtrlToCmdForOS(goos, b)
		if owner, dup := seen[act.Scope][collapsed]; dup {
			t.Fatalf("scope %s: actions %s and %s both hold %s on %s", act.Scope, owner, act.ID, collapsed, goos)
		}
		seen[act.Scope][collapsed] = act.ID
	}
}

// TestShortcutRegistryCtrlCmdDistinctBackupAcrossOS restores a macOS layout
// that binds main.refresh to ⌃F while main.focus_search keeps its default ⌘F.
// The store must export and import it on any host, macOS must keep both chords
// active, and Windows/Linux must resolve the Ctrl==Cmd alias to zero duplicate
// active chords.
func TestShortcutRegistryCtrlCmdDistinctBackupAcrossOS(t *testing.T) {
	if ui.Cmd == ui.Ctrl {
		t.Skip("Cmd and Ctrl share a modifier bit on this platform")
	}
	const macBackup = `{"main.refresh":"ctrl+f"}`

	restoredRegistry := func(t *testing.T) *shortcutRegistry {
		t.Helper()
		src, err := store.Open(filepath.Join(t.TempDir(), "ctrlcmd_src.db"))
		if err != nil {
			t.Fatalf("store.Open src: %v", err)
		}
		t.Cleanup(func() { _ = src.Close() })
		if err := src.SetSetting(kvKeyShortcuts, macBackup); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		raw, err := src.ExportBackup()
		if err != nil {
			t.Fatalf("ExportBackup with ctrl+f alongside default cmd+f: %v", err)
		}
		dst, err := store.Open(filepath.Join(t.TempDir(), "ctrlcmd_dst.db"))
		if err != nil {
			t.Fatalf("store.Open dst: %v", err)
		}
		t.Cleanup(func() { _ = dst.Close() })
		if _, err := dst.ImportBackup(raw, store.BackupRestoreReplace); err != nil {
			t.Fatalf("ImportBackup with ctrl+f alongside default cmd+f: %v", err)
		}
		return newAppWithStore(dst).shortcutReg()
	}

	t.Run("darwin", func(t *testing.T) {
		origOS := shortcutRuntimeOS
		shortcutRuntimeOS = func() string { return "darwin" }
		t.Cleanup(func() { shortcutRuntimeOS = origOS })

		reg := restoredRegistry(t)
		if got := shortcutBindingTokenForOS("darwin", reg.BindingFor("main.refresh")); got != "ctrl+f" {
			t.Fatalf("main.refresh = %q, want ctrl+f", got)
		}
		if got := shortcutBindingTokenForOS("darwin", reg.BindingFor("main.focus_search")); got != "cmd+f" {
			t.Fatalf("main.focus_search = %q, want cmd+f", got)
		}
		assertNoDuplicateActiveChords(t, "darwin", reg)
		encoded, err := reg.MarshalOverrides()
		if err != nil {
			t.Fatalf("MarshalOverrides: %v", err)
		}
		if encoded != macBackup {
			t.Fatalf("MarshalOverrides = %s, want %s preserved", encoded, macBackup)
		}
		if err := store.ValidateBackupShortcutsSetting(encoded); err != nil {
			t.Fatalf("re-encoded overrides rejected by backup validator: %v", err)
		}
	})

	for _, goos := range []string{"windows", "linux"} {
		t.Run(goos, func(t *testing.T) {
			origOS := shortcutRuntimeOS
			shortcutRuntimeOS = func() string { return goos }
			t.Cleanup(func() { shortcutRuntimeOS = origOS })

			reg := restoredRegistry(t)
			// Ctrl aliases Cmd here, so the ⌃F relocation cannot coexist with
			// Focus Search's default ⌘F: main.refresh falls back to its own
			// default and no physical chord is shared.
			if got := shortcutBindingTokenForOS(goos, reg.BindingFor("main.focus_search")); got != "cmd+f" {
				t.Fatalf("main.focus_search = %q, want cmd+f", got)
			}
			if got := shortcutBindingTokenForOS(goos, reg.BindingFor("main.refresh")); got != "cmd+r" {
				t.Fatalf("main.refresh = %q, want its default cmd+r after alias-safe load", got)
			}
			assertNoDuplicateActiveChords(t, goos, reg)
		})
	}

	// True duplicates are still rejected at the backup boundary on every OS.
	for _, raw := range []string{
		`{"main.refresh":"cmd+f"}`,
		`{"main.refresh":"ctrl+f","main.focus_search":"ctrl+f"}`,
	} {
		if err := store.ValidateBackupShortcutsSetting(raw); err == nil {
			t.Fatalf("ValidateBackupShortcutsSetting(%s) succeeded, want duplicate rejection", raw)
		}
	}
}

// TestShortcutNonDarwinCtrlCmdEquivalenceAndPersistence pins Windows/Linux
// semantics on any host: Ctrl and Cmd are one physical shortcut modifier, so
// they conflict, while a "ctrl+…" spelling loaded from disk is written back
// verbatim instead of being rewritten to "cmd+…" (which would mutate a macOS
// binding during a WebDAV round-trip).
func TestShortcutNonDarwinCtrlCmdEquivalenceAndPersistence(t *testing.T) {
	origOS := shortcutRuntimeOS
	shortcutRuntimeOS = func() string { return "windows" }
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	ctrlF := ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyF}
	ctrlK := ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyK}
	savedOverride := func(t *testing.T, reg *shortcutRegistry, actionID string) string {
		t.Helper()
		encoded, err := reg.MarshalOverrides()
		if err != nil {
			t.Fatalf("MarshalOverrides: %v", err)
		}
		var saved map[string]string
		if err := json.Unmarshal([]byte(encoded), &saved); err != nil {
			t.Fatalf("unmarshal overrides %s: %v", encoded, err)
		}
		return saved[actionID]
	}

	reg := newShortcutRegistry()
	var conflictErr *ShortcutConflictError
	if err := reg.SetBinding("main.refresh", ctrlF); !errors.As(err, &conflictErr) ||
		conflictErr.ExistingActionID != "main.focus_search" {
		t.Fatalf("SetBinding(main.refresh, Ctrl+F) = %v, want conflict with main.focus_search", err)
	}

	replacing := newShortcutRegistry()
	if err := replacing.ReplaceBinding("main.refresh", ctrlF); err != nil {
		t.Fatalf("ReplaceBinding(main.refresh, Ctrl+F): %v", err)
	}
	if got := replacing.BindingFor("main.focus_search"); !got.IsEmpty() {
		t.Fatalf("ReplaceBinding(Ctrl+F) must unbind Cmd+F on non-darwin, got %q", got.String())
	}
	if got := savedOverride(t, replacing, "main.refresh"); got != "cmd+f" {
		t.Fatalf("capture-assigned Ctrl+F persisted as %q, want cmd+f", got)
	}

	// A macOS backup's "ctrl+…" token survives the load -> save round-trip.
	loaded := newShortcutRegistry()
	if err := loaded.LoadOverridesJSON(`{"main.refresh":"ctrl+k"}`); err != nil {
		t.Fatalf("LoadOverridesJSON(ctrl+k): %v", err)
	}
	if got := loaded.BindingFor("main.refresh"); got != ctrlK {
		t.Fatalf("loaded main.refresh = %q, want ctrl+k", got.String())
	}
	if got := savedOverride(t, loaded, "main.refresh"); got != "ctrl+k" {
		t.Fatalf("loaded ctrl+k persisted as %q, want ctrl+k (macOS token mutated)", got)
	}

	// Loading a ctrl+f override still loses to the default Ctrl/Cmd+F chord.
	colliding := newShortcutRegistry()
	if err := colliding.LoadOverridesJSON(`{"main.refresh":"ctrl+f"}`); err != nil {
		t.Fatalf("LoadOverridesJSON(ctrl+f): %v", err)
	}
	if got := colliding.BindingFor("main.refresh").String(); got != "cmd+r" {
		t.Fatalf("colliding ctrl+f override should be skipped on load, got main.refresh=%q", got)
	}
}

// shortcutActiveChordViolations reports every pair of active actions that
// share one physical chord in the same scope under goos semantics.
func shortcutActiveChordViolations(reg *shortcutRegistry, goos string) []string {
	var violations []string
	for _, scope := range []ShortcutScope{ScopeMain, ScopePlayer} {
		owners := make(map[ShortcutBinding]string)
		for _, act := range defaultShortcutCatalog {
			if act.Scope != scope {
				continue
			}
			b := reg.BindingFor(act.ID)
			if b.IsEmpty() {
				continue
			}
			chord := collapseShortcutCtrlToCmdForOS(goos, b)
			if other, taken := owners[chord]; taken {
				violations = append(violations, fmt.Sprintf("%s and %s share %q in %s", other, act.ID, chord, scope))
				continue
			}
			owners[chord] = act.ID
		}
	}
	return violations
}

// TestShortcutNonDarwinDefaultSpellingSurvivesRoundTrip pins the Windows/Linux
// half of the WebDAV round-trip: a "ctrl+f" token that resolves to the local
// Ctrl/Cmd+F default must still persist, so saving an unrelated rebind does not
// rewrite the synced macOS ⌃F back to ⌘F.
func TestShortcutNonDarwinDefaultSpellingSurvivesRoundTrip(t *testing.T) {
	origOS := shortcutRuntimeOS
	shortcutRuntimeOS = func() string { return "windows" }
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	reg := newShortcutRegistry()
	if err := reg.LoadOverridesJSON(`{"main.focus_search":"ctrl+f"}`); err != nil {
		t.Fatalf("LoadOverridesJSON: %v", err)
	}
	if got := reg.BindingFor("main.focus_search"); got != (ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyF}) {
		t.Fatalf("main.focus_search effective binding = %#v, want the local Ctrl/Cmd+F default", got)
	}
	if got := reg.OverridesMap()["main.focus_search"]; got != "ctrl+f" {
		t.Fatalf("OverridesMap()[main.focus_search] = %q, want ctrl+f", got)
	}
	encoded, err := reg.MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides: %v", err)
	}
	if encoded != `{"main.focus_search":"ctrl+f"}` {
		t.Fatalf("MarshalOverrides() = %s, want exactly main.focus_search=ctrl+f", encoded)
	}

	// An unrelated rebind must not drop or rewrite the loaded spelling.
	if err := reg.SetBinding("player.toggle_mute", ShortcutBinding{Mods: ui.Shift, Key: ui.KeyK}); err != nil {
		t.Fatalf("SetBinding(player.toggle_mute, Shift+K): %v", err)
	}
	encoded, err = reg.MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides after rebind: %v", err)
	}
	var saved map[string]string
	if err := json.Unmarshal([]byte(encoded), &saved); err != nil {
		t.Fatalf("unmarshal overrides %s: %v", encoded, err)
	}
	if len(saved) != 2 || saved["main.focus_search"] != "ctrl+f" || saved["player.toggle_mute"] != "shift+k" {
		t.Fatalf("saved overrides = %v, want main.focus_search=ctrl+f and player.toggle_mute=shift+k", saved)
	}
	// The spelling-only entry is not a user customization of the local chord.
	if reg.IsOverridden("main.focus_search") {
		t.Fatal("cross-OS default spelling reported as a user customization")
	}

	// Resetting the action removes the spelling even though it never showed as
	// an override; ResetAll removes it as well.
	if !reg.ResetAction("main.focus_search") {
		t.Fatal("ResetAction(main.focus_search) returned false for a loaded cross-OS spelling")
	}
	if _, ok := reg.OverridesMap()["main.focus_search"]; ok {
		t.Fatal("ResetAction left the loaded ctrl+f spelling behind")
	}
	if err := reg.LoadOverridesJSON(`{"main.focus_search":"ctrl+f"}`); err != nil {
		t.Fatalf("LoadOverridesJSON: %v", err)
	}
	if !reg.ResetAll() {
		t.Fatal("ResetAll returned false with only a cross-OS spelling loaded")
	}
	encoded, err = reg.MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides after ResetAll: %v", err)
	}
	if encoded != "" {
		t.Fatalf("MarshalOverrides after ResetAll = %s, want empty", encoded)
	}
}

// TestShortcutLoadResolvesDefaultAliasCollisions pins that a persisted map can
// never leave two actions on one physical chord after load. On Windows/Linux an
// override onto another action's untouched default loses, while macOS keeps ⌃R
// and ⌘R distinct.
func TestShortcutLoadResolvesDefaultAliasCollisions(t *testing.T) {
	const payload = `{"main.focus_search":"ctrl+r","main.refresh":"cmd+r"}`

	origOS := shortcutRuntimeOS
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	shortcutRuntimeOS = func() string { return "windows" }
	winReg := newShortcutRegistry()
	if err := winReg.LoadOverridesJSON(payload); err != nil {
		t.Fatalf("LoadOverridesJSON: %v", err)
	}
	if violations := shortcutActiveChordViolations(winReg, "windows"); len(violations) != 0 {
		t.Fatalf("duplicate active chords after load on Windows/Linux: %v", violations)
	}
	// main.refresh keeps its default, so main.focus_search must not take it.
	if got := winReg.BindingFor("main.focus_search"); got != (ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyF}) {
		t.Fatalf("Windows/Linux main.focus_search = %#v, want the Cmd+F default", got)
	}
	if got := winReg.BindingFor("main.refresh"); got != (ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyR}) {
		t.Fatalf("Windows/Linux main.refresh = %#v, want the Cmd+R default", got)
	}
	if encoded, err := winReg.MarshalOverrides(); err != nil || encoded != `{"main.focus_search":"ctrl+r"}` {
		t.Fatalf("Windows/Linux MarshalOverrides = %q, %v; want preserved cross-OS ctrl+r", encoded, err)
	}

	// Two overrides fighting for one new chord keep only one winner; the loser
	// rests on its default instead of sharing the key.
	dupReg := newShortcutRegistry()
	if err := dupReg.LoadOverridesJSON(`{"main.focus_search":"ctrl+k","main.refresh":"cmd+k"}`); err != nil {
		t.Fatalf("LoadOverridesJSON(duplicate targets): %v", err)
	}
	if violations := shortcutActiveChordViolations(dupReg, "windows"); len(violations) != 0 {
		t.Fatalf("duplicate active chords after duplicate-target load: %v", violations)
	}
	if got := dupReg.BindingFor("main.refresh"); got != (ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyR}) {
		t.Fatalf("duplicate-target loser main.refresh = %#v, want its Cmd+R default", got)
	}

	// A swap moves both actions off their defaults and must still load intact.
	swapReg := newShortcutRegistry()
	if err := swapReg.LoadOverridesJSON(`{"main.focus_search":"cmd+r","main.refresh":"cmd+f"}`); err != nil {
		t.Fatalf("LoadOverridesJSON(swap): %v", err)
	}
	if violations := shortcutActiveChordViolations(swapReg, "windows"); len(violations) != 0 {
		t.Fatalf("duplicate active chords after swap load: %v", violations)
	}
	if got := swapReg.BindingFor("main.focus_search"); got != (ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyR}) {
		t.Fatalf("swap main.focus_search = %#v, want Cmd+R", got)
	}
	if got := swapReg.BindingFor("main.refresh"); got != (ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyF}) {
		t.Fatalf("swap main.refresh = %#v, want Cmd+F", got)
	}

	// macOS keeps ⌃ and ⌘ distinct, so the same payload is a valid pair.
	if ui.Cmd == ui.Ctrl {
		t.Skip("host aliases Cmd with Ctrl; macOS ⌃R/⌘R are indistinguishable here")
	}
	shortcutRuntimeOS = func() string { return "darwin" }
	macReg := newShortcutRegistry()
	if err := macReg.LoadOverridesJSON(payload); err != nil {
		t.Fatalf("LoadOverridesJSON on darwin: %v", err)
	}
	if violations := shortcutActiveChordViolations(macReg, "darwin"); len(violations) != 0 {
		t.Fatalf("duplicate active chords after load on macOS: %v", violations)
	}
	if got := macReg.BindingFor("main.focus_search"); got != (ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyR}) {
		t.Fatalf("macOS main.focus_search = %#v, want ctrl+r", got)
	}
	if got := macReg.BindingFor("main.refresh"); got != (ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyR}) {
		t.Fatalf("macOS main.refresh = %#v, want cmd+r", got)
	}
	encoded, err := macReg.MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides on darwin: %v", err)
	}
	if encoded != `{"main.focus_search":"ctrl+r"}` {
		t.Fatalf("macOS MarshalOverrides = %s, want only main.focus_search=ctrl+r", encoded)
	}
}

// TestShortcutLoadPreservesExplicitUnbind keeps the "" persisted form intact
// through the same load -> marshal path that resolves alias conflicts.
func TestShortcutLoadPreservesExplicitUnbind(t *testing.T) {
	reg := newShortcutRegistry()
	if err := reg.LoadOverridesJSON(`{"player.toggle_mute":""}`); err != nil {
		t.Fatalf("LoadOverridesJSON: %v", err)
	}
	if got := reg.BindingFor("player.toggle_mute"); !got.IsEmpty() {
		t.Fatalf("loaded unbind has binding %q, want unbound", got.String())
	}
	if !reg.IsOverridden("player.toggle_mute") {
		t.Fatal("explicit unbind not reported as an override")
	}
	encoded, err := reg.MarshalOverrides()
	if err != nil {
		t.Fatalf("MarshalOverrides: %v", err)
	}
	if encoded != `{"player.toggle_mute":""}` {
		t.Fatalf("MarshalOverrides = %s, want the explicit unbind preserved", encoded)
	}
}

// TestShortcutReplaceBindingSurvivesReload pins the T5-R3 regression: after
// ReplaceBinding moves main.refresh's Cmd+R onto main.focus_search (leaving
// main.refresh explicitly unbound), a restart must preserve that exact pair.
// An action saved as "" no longer keeps its default chord, so the loader must
// neither reserve Cmd+R for main.refresh nor drop main.focus_search back to
// Cmd+F. Both macOS and Windows/Linux semantics are covered.
func TestShortcutReplaceBindingSurvivesReload(t *testing.T) {
	const payload = `{"main.focus_search":"cmd+r","main.refresh":""}`

	origOS := shortcutRuntimeOS
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	for _, goos := range []string{"darwin", "windows"} {
		goos := goos
		shortcutRuntimeOS = func() string { return goos }
		t.Run(goos, func(t *testing.T) {
			cmdR := ShortcutBinding{Mods: ui.Cmd, Key: ui.KeyR}
			reg := newShortcutRegistry()
			if err := reg.ReplaceBinding("main.focus_search", cmdR); err != nil {
				t.Fatalf("ReplaceBinding(main.focus_search, Cmd+R): %v", err)
			}
			if got := reg.BindingFor("main.focus_search"); got != cmdR {
				t.Fatalf("main.focus_search = %#v, want Cmd+R", got)
			}
			if got := reg.BindingFor("main.refresh"); !got.IsEmpty() {
				t.Fatalf("main.refresh = %q, want unbound after replacement", got.String())
			}
			encoded, err := reg.MarshalOverrides()
			if err != nil {
				t.Fatalf("MarshalOverrides: %v", err)
			}
			if encoded != payload {
				t.Fatalf("MarshalOverrides = %s, want %s", encoded, payload)
			}

			// A restart loads the saved map, whether produced by ReplaceBinding
			// or restored verbatim from disk.
			for _, raw := range []string{encoded, payload} {
				reloaded := newShortcutRegistry()
				if err := reloaded.LoadOverridesJSON(raw); err != nil {
					t.Fatalf("LoadOverridesJSON(%s): %v", raw, err)
				}
				if got := reloaded.BindingFor("main.focus_search"); got != cmdR {
					t.Fatalf("reloaded main.focus_search = %#v, want Cmd+R (new binding lost on restart)", got)
				}
				if got := reloaded.BindingFor("main.refresh"); !got.IsEmpty() {
					t.Fatalf("reloaded main.refresh = %q, want still unbound", got.String())
				}
				if !reloaded.IsOverridden("main.refresh") {
					t.Fatal("reloaded explicit unbind not reported as an override")
				}
				if violations := shortcutActiveChordViolations(reloaded, goos); len(violations) != 0 {
					t.Fatalf("duplicate active chords after reload: %v", violations)
				}
				reencoded, err := reloaded.MarshalOverrides()
				if err != nil {
					t.Fatalf("MarshalOverrides after reload: %v", err)
				}
				if reencoded != payload {
					t.Fatalf("round-trip MarshalOverrides = %s, want %s", reencoded, payload)
				}
			}
		})
	}
}

// TestShortcutSpellingOnlyOverrideEnablesRestoreDefaults pins the T5-R3 bonus:
// a loaded cross-OS spelling ({"main.focus_search":"ctrl+f"} under Windows/Linux
// semantics) is not a physical customization, but it still needs persisting, so
// the Settings "恢复默认" control must be enabled (settings_page.go gates it on
// HasOverrides) and clicking it must clear the spelling through ResetAll.
func TestShortcutSpellingOnlyOverrideEnablesRestoreDefaults(t *testing.T) {
	origOS := shortcutRuntimeOS
	shortcutRuntimeOS = func() string { return "windows" }
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	st, err := store.Open(filepath.Join(t.TempDir(), "spelling_only.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SetSetting(kvKeyShortcuts, `{"main.focus_search":"ctrl+f"}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"

	reg := a.shortcutReg()
	if reg.IsOverridden("main.focus_search") {
		t.Fatal("spelling-only entry reported as a physical customization")
	}
	if !reg.HasOverrides() {
		t.Fatal("HasOverrides() = false for a spelling-only entry; 恢复默认 would stay disabled")
	}
	if got := reg.OverridesMap()["main.focus_search"]; got != "ctrl+f" {
		t.Fatalf("OverridesMap()[main.focus_search] = %q, want ctrl+f", got)
	}

	tt := newUITester(t, a.settingsWindowView, 1000, 960)
	tt.Frame()
	info, ok := tt.AccessNamed("恢复默认")
	if !ok {
		t.Fatalf("恢复默认 missing from the shortcuts pane: %q", tt.Texts())
	}
	if info.Disabled {
		t.Fatal("恢复默认 disabled with a spelling-only loaded override; the entry could never be cleared")
	}

	if err := tt.Click("恢复默认"); err != nil {
		t.Fatalf("Click 恢复默认 failed: %v", err)
	}
	if a.shortcutReg().HasOverrides() {
		t.Fatal("HasOverrides() still true after 恢复默认")
	}
	if m := a.shortcutReg().OverridesMap(); len(m) != 0 {
		t.Fatalf("恢复默认 left overrides %v", m)
	}
	if _, ok, err := st.GetSetting(kvKeyShortcuts); err != nil || ok {
		t.Fatalf("expected shortcuts_v1 deleted after 恢复默认, ok=%v err=%v", ok, err)
	}
	tt.Frame()
	if info, ok := tt.AccessNamed("恢复默认"); !ok || !info.Disabled {
		t.Fatalf("恢复默认 after reset = %+v (found=%v), want disabled", info, ok)
	}
}

func TestShortcutReboundToggleHUDExcludedFromWakeAndArabicBiDi(t *testing.T) {
	// 1. Rebound player.toggle_hud key (G) is excluded from HUD wake, while old H wakes HUD.
	a := newApp()
	ch := model.Channel{model.KeyName: "Test Channel", model.KeyURL: "https://example.com/live.m3u8"}
	a.player.sessionActive = true
	a.player.channel = ch
	a.player.playlist = []model.Channel{ch}
	if err := a.shortcutReg().SetBinding("player.toggle_hud", ShortcutBinding{Key: ui.KeyG}); err != nil {
		t.Fatalf("SetBinding player.toggle_hud: %v", err)
	}

	a.player.playing = true
	a.player.controlsHidden = false
	ttPlayer := newUITester(t, func() { a.playerView(nil) }, 960, 540)
	ttPlayer.Frame()
	ex := a.playerExtra()

	// Holding rebound G must stay excluded from HUD wake (keyWasDown stays false,
	// shortExitTimeout stays true).
	ex.shortExitTimeout = true
	ttPlayer.KeyPress(0, ui.KeyG)
	if ex.keyWasDown || !ex.shortExitTimeout {
		t.Fatalf("rebound player.toggle_hud key G unexpectedly triggered HUD wake (keyWasDown=%v shortExitTimeout=%v)",
			ex.keyWasDown, ex.shortExitTimeout)
	}
	ttPlayer.KeyRelease(0, ui.KeyG)

	// Holding old H (now an ordinary key) must wake HUD (keyWasDown becomes true
	// and shortExitTimeout is cleared).
	ex.shortExitTimeout = true
	ttPlayer.KeyPress(0, ui.KeyH)
	if !ex.keyWasDown || ex.shortExitTimeout {
		t.Fatalf("old key H should wake HUD once player.toggle_hud is rebound to G (keyWasDown=%v shortExitTimeout=%v)",
			ex.keyWasDown, ex.shortExitTimeout)
	}
	ttPlayer.KeyRelease(0, ui.KeyH)

	// 2. Arabic RTL wraps non-empty shortcut badge labels in LTR BiDi isolate (\u2066...\u2069).
	a.settings.language = "العربية"
	a.settingsCategoryID = "shortcuts"
	ttSettings := newUITester(t, a.settingsWindowView, 1000, 960)
	ttSettings.Frame()

	wantBadge := "\u2066" + a.shortcutReg().BindingFor("main.open_split").DisplayString() + "\u2069"
	if !ttSettings.HasText(wantBadge) {
		t.Fatalf("expected Arabic RTL shortcut badge wrapped in LTR BiDi isolate %q, texts=%v", wantBadge, ttSettings.Texts())
	}
}

func TestSettingsResetDismissesShortcutRecorder(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"
	a.startShortcutRecording("player.toggle_mute")
	view := newUITester(t, a.settingsWindowView, 1000, 960)
	view.Frame()
	if _, ok := view.AccessByRole(ui.RoleTextField, "请按下快捷键…"); !ok {
		t.Fatal("shortcut recorder has no accessible field label")
	}
	if err := view.Click("恢复所有设置"); err != nil {
		t.Fatal(err)
	}
	if !a.resetConfirmOpen || a.shortcutRecordingID != "" {
		t.Fatal("settings reset left the shortcut recorder active")
	}
	view.Key(0, ui.KeyEscape)
	if a.resetConfirmOpen {
		t.Fatal("Escape did not dismiss the confirmation")
	}
}

// TestShortcutCrossOSCollidingOverridePreservedAcrossUnrelatedEdit reproduces CE#1:
// On macOS, Focus Search is bound to Ctrl+R while Refresh stays on Cmd+R.
// Restoring that backup on Windows/Linux (where Ctrl aliases Cmd), editing an
// unrelated shortcut (player.toggle_hud), and restoring back on macOS must
// preserve Ctrl+R on Focus Search, while an explicit local edit to Focus Search
// properly replaces it.
func TestShortcutCrossOSCollidingOverridePreservedAcrossUnrelatedEdit(t *testing.T) {
	if ui.Cmd == ui.Ctrl {
		t.Skip("Cmd and Ctrl share a modifier bit on this host; darwin check requires distinct bits")
	}
	origOS := shortcutRuntimeOS
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	// 1. macOS user binds Focus Search to Ctrl+R (Refresh remains default Cmd+R).
	shortcutRuntimeOS = func() string { return "darwin" }
	macSrcDB, err := store.Open(filepath.Join(t.TempDir(), "mac_src.db"))
	if err != nil {
		t.Fatalf("store.Open mac_src: %v", err)
	}
	t.Cleanup(func() { _ = macSrcDB.Close() })
	macApp := newAppWithStore(macSrcDB)
	if !macApp.applyCapturedShortcut("main.focus_search", ShortcutBinding{Mods: ui.Ctrl, Key: ui.KeyR}) {
		t.Fatal("macOS applyCapturedShortcut(main.focus_search, Ctrl+R) failed")
	}
	macBackup1, err := macSrcDB.ExportBackup()
	if err != nil {
		t.Fatalf("macSrcDB.ExportBackup: %v", err)
	}

	// 2. Restore backup on Windows, change unrelated player.toggle_hud to F9, export backup.
	shortcutRuntimeOS = func() string { return "windows" }
	winDB, err := store.Open(filepath.Join(t.TempDir(), "win.db"))
	if err != nil {
		t.Fatalf("store.Open win: %v", err)
	}
	t.Cleanup(func() { _ = winDB.Close() })
	if _, err := winDB.ImportBackup(macBackup1, store.BackupRestoreReplace); err != nil {
		t.Fatalf("winDB.ImportBackup: %v", err)
	}
	winApp := newAppWithStore(winDB)
	// Locally on Windows, Refresh holds Cmd/Ctrl+R and Focus Search falls back to Cmd/Ctrl+F.
	if got := shortcutBindingTokenForOS("windows", winApp.shortcutReg().BindingFor("main.focus_search")); got != "cmd+f" {
		t.Fatalf("Windows effective main.focus_search = %q, want cmd+f", got)
	}
	assertNoDuplicateActiveChords(t, "windows", winApp.shortcutReg())

	if !winApp.applyCapturedShortcut("player.toggle_hud", ShortcutBinding{Key: ui.KeyF9}) {
		t.Fatal("Windows applyCapturedShortcut(player.toggle_hud, F9) failed")
	}
	winBackup, err := winDB.ExportBackup()
	if err != nil {
		t.Fatalf("winDB.ExportBackup: %v", err)
	}

	// 3. Restore Windows backup back on macOS: Focus Search must still be Ctrl+R and HUD must be F9.
	shortcutRuntimeOS = func() string { return "darwin" }
	macDstDB, err := store.Open(filepath.Join(t.TempDir(), "mac_dst.db"))
	if err != nil {
		t.Fatalf("store.Open mac_dst: %v", err)
	}
	t.Cleanup(func() { _ = macDstDB.Close() })
	if _, err := macDstDB.ImportBackup(winBackup, store.BackupRestoreReplace); err != nil {
		t.Fatalf("macDstDB.ImportBackup: %v", err)
	}
	macRestored := newAppWithStore(macDstDB)
	if got := shortcutBindingTokenForOS("darwin", macRestored.shortcutReg().BindingFor("main.focus_search")); got != "ctrl+r" {
		t.Fatalf("CE#1: macOS restored main.focus_search = %q, want ctrl+r", got)
	}
	if got := shortcutBindingTokenForOS("darwin", macRestored.shortcutReg().BindingFor("main.refresh")); got != "cmd+r" {
		t.Fatalf("macOS restored main.refresh = %q, want cmd+r", got)
	}
	if got := shortcutBindingTokenForOS("darwin", macRestored.shortcutReg().BindingFor("player.toggle_hud")); got != "f9" {
		t.Fatalf("macOS restored player.toggle_hud = %q, want f9", got)
	}

	// 4. Explicit local edit to Focus Search on Windows properly replaces preserved Ctrl+R.
	shortcutRuntimeOS = func() string { return "windows" }
	if !winApp.applyCapturedShortcut("main.focus_search", ShortcutBinding{Mods: ui.Alt, Key: ui.KeyF}) {
		t.Fatal("Windows explicit edit main.focus_search -> Alt+F failed")
	}
	winEditedBackup, err := winDB.ExportBackup()
	if err != nil {
		t.Fatalf("winDB.ExportBackup after explicit edit: %v", err)
	}
	shortcutRuntimeOS = func() string { return "darwin" }
	if _, err := macDstDB.ImportBackup(winEditedBackup, store.BackupRestoreReplace); err != nil {
		t.Fatalf("macDstDB.ImportBackup after explicit edit: %v", err)
	}
	macAfterEdit := newAppWithStore(macDstDB)
	if got := shortcutBindingTokenForOS("darwin", macAfterEdit.shortcutReg().BindingFor("main.focus_search")); got != "alt+f" {
		t.Fatalf("macOS main.focus_search after explicit Windows edit = %q, want alt+f", got)
	}
}

// TestShortcutPersistenceFailureRollsBackRegistry reproduces CE#2:
// When SQLite fails to write shortcuts_v1, applyCapturedShortcut (and replace /
// reset / unbind mutations) must return false, roll back the in-memory registry
// to the prior binding, set a non-empty shortcutError, and not advance shortcutEpoch.
func TestShortcutPersistenceFailureRollsBackRegistry(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shortcuts_fail.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	a := newAppWithStore(st)
	// Seed one valid persisted binding first so rollback from non-default state is tested too.
	if !a.applyCapturedShortcut("player.toggle_mute", ShortcutBinding{Key: ui.KeyF8}) {
		t.Fatal("initial applyCapturedShortcut(player.toggle_mute, F8) failed")
	}
	priorHUD := a.shortcutReg().BindingFor("player.toggle_hud")
	priorEpoch := a.shortcutEpoch

	// Close the underlying store to inject a deterministic SQLite write failure.
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	a.startShortcutRecording("player.toggle_hud")
	epochBeforeCapture := a.shortcutEpoch
	if ok := a.applyCapturedShortcut("player.toggle_hud", ShortcutBinding{Key: ui.KeyF9}); ok {
		t.Fatal("CE#2: applyCapturedShortcut succeeded despite closed SQLite store")
	}
	if got := a.shortcutReg().BindingFor("player.toggle_hud"); got != priorHUD {
		t.Fatalf("CE#2: player.toggle_hud not rolled back after persistence failure: got %q, want %q", got.String(), priorHUD.String())
	}
	if a.shortcutError == "" {
		t.Fatal("CE#2: expected non-empty a.shortcutError on persistence failure")
	}
	if a.shortcutRecordingID != "" {
		t.Fatalf("expected recording to end on persistence failure, got %q", a.shortcutRecordingID)
	}
	if a.shortcutEpoch != epochBeforeCapture || a.shortcutEpoch < priorEpoch {
		t.Fatalf("CE#2: shortcutEpoch advanced on failed commit: before=%d after=%d", epochBeforeCapture, a.shortcutEpoch)
	}

	// Conflict replace, unbind, resetAction, and resetAll must also roll back on write failure.
	a.shortcutError = ""
	a.shortcutConflict = &ShortcutConflictError{
		Scope:            ScopePlayer,
		Binding:          ShortcutBinding{Key: ui.KeyF8},
		ExistingActionID: "player.toggle_mute",
	}
	a.shortcutConflictActionID = "player.toggle_hud"
	if ok := a.confirmReplaceShortcutConflict(); ok {
		t.Fatal("confirmReplaceShortcutConflict succeeded despite closed SQLite store")
	}
	if got := a.shortcutReg().BindingFor("player.toggle_mute"); got != (ShortcutBinding{Key: ui.KeyF8}) {
		t.Fatalf("player.toggle_mute lost binding after failed conflict replace: got %q", got.String())
	}
	if got := a.shortcutReg().BindingFor("player.toggle_hud"); got != priorHUD {
		t.Fatalf("player.toggle_hud mutated after failed conflict replace: got %q", got.String())
	}
	if a.shortcutError == "" {
		t.Fatal("expected shortcutError after failed confirmReplaceShortcutConflict")
	}

	a.shortcutError = ""
	a.resetShortcutAction("player.toggle_mute")
	if got := a.shortcutReg().BindingFor("player.toggle_mute"); got != (ShortcutBinding{Key: ui.KeyF8}) {
		t.Fatalf("player.toggle_mute mutated after failed resetShortcutAction: got %q", got.String())
	}
	if a.shortcutError == "" {
		t.Fatal("expected shortcutError after failed resetShortcutAction")
	}

	a.shortcutError = ""
	a.resetAllShortcuts()
	if got := a.shortcutReg().BindingFor("player.toggle_mute"); got != (ShortcutBinding{Key: ui.KeyF8}) {
		t.Fatalf("player.toggle_mute mutated after failed resetAllShortcuts: got %q", got.String())
	}
	if a.shortcutError == "" {
		t.Fatal("expected shortcutError after failed resetAllShortcuts")
	}
}

// ============================================================================
// R7: Restored Property & BFS Tests for Menu Accelerators and Shortcut Reload
// ============================================================================

func TestPropCanonicalMenuAccelerator(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xacce1e4a, 0x70905))
	platforms := []string{"darwin", "windows", "linux"}

	cmdAliases := []string{"Cmd", "Command", "Super", "Meta", "Win", "cmd", "COMMAND"}
	ctrlAliases := []string{"Ctrl", "Control", "ctrl", "CONTROL"}
	cmdOrCtrlAliases := []string{"CmdOrCtrl", "CommandOrControl", "cmdorctrl", "COMMANDORCONTROL"}
	altAliases := []string{"Alt", "Option", "AltGr", "alt", "OPTION"}
	shiftAliases := []string{"Shift", "shift", "SHIFT"}
	keyTokens := []string{
		"A", "b", "X", "Y", "Z", "0", "9", "F1", "F12",
		"Plus", "+", "Return", "Enter", "Esc", "Escape",
		"Del", "Delete", "Ins", "Insert", "Spacebar", "Space", "Left", "Right",
	}

	// 1. 320 random modifier combinations: idempotence + modifier permutation invariance.
	for trial := range 320 {
		goos := platforms[rng.IntN(len(platforms))]
		var mods []string
		if rng.IntN(2) == 0 {
			mods = append(mods, cmdAliases[rng.IntN(len(cmdAliases))])
		}
		if rng.IntN(2) == 0 {
			mods = append(mods, ctrlAliases[rng.IntN(len(ctrlAliases))])
		}
		if rng.IntN(2) == 0 {
			mods = append(mods, cmdOrCtrlAliases[rng.IntN(len(cmdOrCtrlAliases))])
		}
		if rng.IntN(2) == 0 {
			mods = append(mods, altAliases[rng.IntN(len(altAliases))])
		}
		if rng.IntN(2) == 0 {
			mods = append(mods, shiftAliases[rng.IntN(len(shiftAliases))])
		}
		key := keyTokens[rng.IntN(len(keyTokens))]

		raw := strings.Join(append(append([]string(nil), mods...), key), "+")
		if rng.IntN(3) == 0 {
			raw = "  " + raw + "  "
		}
		canon := canonicalMenuAccelerator(raw, goos)
		if canon == "" {
			t.Fatalf("trial %d: canonicalMenuAccelerator(%q, %q) = \"\", want non-empty", trial, raw, goos)
		}
		if again := canonicalMenuAccelerator(canon, goos); again != canon {
			t.Fatalf("trial %d: not idempotent on %q (%s): f=%q f(f)=%q", trial, raw, goos, canon, again)
		}

		perm := append([]string(nil), mods...)
		rng.Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		rawPerm := strings.Join(append(perm, key), "+")
		if gotPerm := canonicalMenuAccelerator(rawPerm, goos); gotPerm != canon {
			t.Fatalf("trial %d: modifier permutation mismatch (%s): %q -> %q vs %q -> %q",
				trial, goos, raw, canon, rawPerm, gotPerm)
		}
	}

	// 2. Idempotence on malformed inputs (must return "" and stay "").
	malformed := []string{"", "   ", "++", "Cmd+", "+A", "Bogus+A", "Cmd++A", "Cmd+ +A", "Foo+Bar+X"}
	for _, raw := range malformed {
		for _, goos := range platforms {
			c1 := canonicalMenuAccelerator(raw, goos)
			c2 := canonicalMenuAccelerator(c1, goos)
			if c1 != "" || c2 != "" {
				t.Fatalf("malformed %q (%s): got %q -> %q, want \"\"", raw, goos, c1, c2)
			}
		}
	}

	// 3. Platform semantics across darwin, windows, linux.
	shortcutKeys := []ui.Key{
		ui.KeyA, ui.KeyB, ui.KeyF, ui.KeyK, ui.KeyL, ui.KeyM, ui.KeyO,
		ui.KeyP, ui.KeyR, ui.KeyS, ui.KeyT, ui.KeyW, ui.KeyX, ui.KeyY, ui.KeyZ,
	}
	extraMods := []ui.Modifiers{0, ui.Alt, ui.Shift, ui.Alt | ui.Shift}
	for _, k := range shortcutKeys {
		for _, em := range extraMods {
			cmdBind := ShortcutBinding{Mods: ui.Cmd | em, Key: k}
			ctrlBind := ShortcutBinding{Mods: ui.Ctrl | em, Key: k}
			cmdAccel := cmdBind.MenuAccelerator()
			ctrlAccel := ctrlBind.MenuAccelerator()

			if ui.Cmd != ui.Ctrl {
				darCmd := canonicalMenuAccelerator(cmdAccel, "darwin")
				darCtrl := canonicalMenuAccelerator(ctrlAccel, "darwin")
				if darCmd == "" || darCtrl == "" || darCmd == darCtrl {
					t.Fatalf("darwin collision for %v: Cmd(%q)=%q Ctrl(%q)=%q", k, cmdAccel, darCmd, ctrlAccel, darCtrl)
				}
			}
			for _, nonMac := range []string{"windows", "linux"} {
				cCmd := canonicalMenuAccelerator(cmdAccel, nonMac)
				cCtrl := canonicalMenuAccelerator(ctrlAccel, nonMac)
				if cCmd == "" || cCmd != cCtrl {
					t.Fatalf("%s mismatch for %v: Cmd(%q)=%q != Ctrl(%q)=%q", nonMac, k, cmdAccel, cCmd, ctrlAccel, cCtrl)
				}
			}
		}
	}
	for _, k := range []string{"X", "Y", "L", "Plus", "Return", "Esc"} {
		if canonicalMenuAccelerator("Cmd+"+k, "darwin") == canonicalMenuAccelerator("Ctrl+"+k, "darwin") {
			t.Fatalf("darwin Cmd+%s == Ctrl+%s", k, k)
		}
		if canonicalMenuAccelerator("CmdOrCtrl+"+k, "darwin") != canonicalMenuAccelerator("Cmd+"+k, "darwin") {
			t.Fatalf("darwin CmdOrCtrl+%s != Cmd+%s", k, k)
		}
		for _, nonMac := range []string{"windows", "linux"} {
			if canonicalMenuAccelerator("CmdOrCtrl+"+k, nonMac) != canonicalMenuAccelerator("Ctrl+"+k, nonMac) {
				t.Fatalf("%s CmdOrCtrl+%s != Ctrl+%s", nonMac, k, k)
			}
		}
	}
}

func assertShortcutRegistryInvariants(t *testing.T, goos, ctx string, reg *shortcutRegistry) {
	t.Helper()
	// 1. Zero intra-scope physical chord collisions.
	usedByScope := map[ShortcutScope]map[ShortcutBinding]string{
		ScopeMain:   make(map[ShortcutBinding]string),
		ScopePlayer: make(map[ShortcutBinding]string),
	}
	for _, act := range defaultShortcutCatalog {
		b := reg.BindingFor(act.ID)
		if b.IsEmpty() {
			continue
		}
		if reserved, reason := IsReservedShortcut(act.Scope, b); reserved {
			t.Fatalf("%s (%s): action %s holds reserved binding %q (%s)", ctx, goos, act.ID, b.String(), reason)
		}
		collapsed := collapseShortcutCtrlToCmdForOS(goos, b)
		if other, dup := usedByScope[act.Scope][collapsed]; dup {
			t.Fatalf("%s (%s): intra-scope collision in %s on %q between %s and %s",
				ctx, goos, act.Scope, collapsed.String(), other, act.ID)
		}
		usedByScope[act.Scope][collapsed] = act.ID
	}

	// 2. HasOverrides() biconditional with OverridesMap() and MarshalOverrides().
	ovMap := reg.OverridesMap()
	raw, err := reg.MarshalOverrides()
	if err != nil {
		t.Fatalf("%s (%s): MarshalOverrides failed: %v", ctx, goos, err)
	}
	if reg.HasOverrides() != (len(ovMap) > 0) {
		t.Fatalf("%s (%s): HasOverrides()=%t != (len(OverridesMap())=%d > 0)", ctx, goos, reg.HasOverrides(), len(ovMap))
	}
	if reg.HasOverrides() != (raw != "") {
		t.Fatalf("%s (%s): HasOverrides()=%t != (MarshalOverrides()=%q != \"\")", ctx, goos, reg.HasOverrides(), raw)
	}

	// 3. Reload round-trip fidelity: explicitly unbound actions NEVER reserve
	//    their defaults on reload, and every effective binding + HasOverrides() matches.
	reloaded := newShortcutRegistry()
	if err := reloaded.LoadOverridesJSON(raw); err != nil {
		t.Fatalf("%s (%s): LoadOverridesJSON(%s) failed: %v", ctx, goos, raw, err)
	}
	if reloaded.HasOverrides() != reg.HasOverrides() {
		t.Fatalf("%s (%s): reloaded.HasOverrides()=%t != %t (raw=%s)", ctx, goos, reloaded.HasOverrides(), reg.HasOverrides(), raw)
	}
	for _, act := range defaultShortcutCatalog {
		want := reg.BindingFor(act.ID)
		got := reloaded.BindingFor(act.ID)
		if !shortcutBindingsEquivalentForOS(goos, got, want) {
			t.Fatalf("%s (%s): reload drift on %s: got %q, want %q (raw=%s)", ctx, goos, act.ID, got.String(), want.String(), raw)
		}
		if want.IsEmpty() != got.IsEmpty() {
			t.Fatalf("%s (%s): unbound action %s resurrected on reload as %q (raw=%s)", ctx, goos, act.ID, got.String(), raw)
		}
	}
}

func TestBFS_ShortcutsReplaceBindingAndUnbindReload(t *testing.T) {
	origOS := shortcutRuntimeOS
	t.Cleanup(func() { shortcutRuntimeOS = origOS })

	// Part A: Bounded exhaustive BFS over a 3-action slice per scope on every OS profile.
	// Proves every reachable combination of SetBinding / ReplaceBinding / Unbind("") /
	// ResetAction / ResetAll survives MarshalOverrides -> LoadOverridesJSON cleanly.
	for _, goos := range []string{"darwin", "windows", "linux"} {
		t.Run("BFS_"+goos, func(t *testing.T) {
			shortcutRuntimeOS = func() string { return goos }
			type scopeSlice struct {
				name    string
				actions [3]string
				chords  []ShortcutBinding
			}
			slicesCfg := []scopeSlice{
				{
					name:    "main",
					actions: [3]string{"main.focus_search", "main.refresh", "main.add_config"},
					chords: []ShortcutBinding{
						{Mods: ui.Cmd, Key: ui.KeyF},
						{Mods: ui.Cmd, Key: ui.KeyR},
						{Mods: ui.Cmd, Key: ui.KeyN},
						{Mods: ui.Ctrl, Key: ui.KeyF},
						{Key: ui.KeyF9},
						{}, // explicit unbind ""
					},
				},
				{
					name:    "player",
					actions: [3]string{"player.toggle_mute", "player.toggle_hud", "player.toggle_fullscreen"},
					chords: []ShortcutBinding{
						{Key: ui.KeyM},
						{Key: ui.KeyH},
						{Key: ui.KeyF},
						{Key: ui.KeyK},
						{Mods: ui.Shift, Key: ui.KeyO},
						{}, // explicit unbind ""
					},
				},
			}
			for _, sc := range slicesCfg {
				type bfsKey [3]ShortcutBinding
				encodeKey := func(r *shortcutRegistry) bfsKey {
					var k bfsKey
					for i, id := range sc.actions {
						k[i] = collapseShortcutCtrlToCmdForOS(goos, r.BindingFor(id))
					}
					return k
				}
				start := newShortcutRegistry()
				visited := map[bfsKey]bool{encodeKey(start): true}
				queue := []*shortcutRegistry{start}
				const maxStates = 180
				transitions := 0

				for head := 0; head < len(queue); head++ {
					cur := queue[head]
					assertShortcutRegistryInvariants(t, goos, fmt.Sprintf("BFS-%s-state-%d", sc.name, head), cur)

					tryNext := func(op string, mutate func(r *shortcutRegistry) bool) {
						transitions++
						next := newShortcutRegistry()
						next.restore(cur.snapshot())
						if !mutate(next) {
							return
						}
						assertShortcutRegistryInvariants(t, goos, op, next)
						k := encodeKey(next)
						if !visited[k] && len(queue) < maxStates {
							visited[k] = true
							queue = append(queue, next)
						}
					}

					for _, id := range sc.actions {
						id := id
						for _, ch := range sc.chords {
							ch := ch
							tryNext("SetBinding:"+id+":"+ch.String(), func(r *shortcutRegistry) bool {
								return r.SetBinding(id, ch) == nil
							})
							tryNext("ReplaceBinding:"+id+":"+ch.String(), func(r *shortcutRegistry) bool {
								return r.ReplaceBinding(id, ch) == nil
							})
						}
						tryNext("ResetAction:"+id, func(r *shortcutRegistry) bool {
							return r.ResetAction(id)
						})
					}
					tryNext("ResetAll", func(r *shortcutRegistry) bool {
						return r.ResetAll()
					})
				}
				t.Logf("BFS shortcuts (%s/%s): explored %d unique states, %d transitions", goos, sc.name, len(queue), transitions)
			}
		})
	}

	// Part B: Randomized 250-step stateful PBT across the FULL catalog on all 3 OS profiles.
	for idx, goos := range []string{"darwin", "windows", "linux"} {
		t.Run("RandomizedPBT_"+goos, func(t *testing.T) {
			shortcutRuntimeOS = func() string { return goos }
			rng := rand.New(rand.NewPCG(0x5407c07+uint64(idx), 0xbeefcafe))
			reg := newShortcutRegistry()

			chordPool := []ShortcutBinding{
				{}, // unbind
				{Mods: ui.Cmd, Key: ui.KeyF},
				{Mods: ui.Cmd, Key: ui.KeyR},
				{Mods: ui.Cmd, Key: ui.KeyL},
				{Mods: ui.Cmd, Key: ui.KeyN},
				{Mods: ui.Ctrl, Key: ui.KeyF},
				{Mods: ui.Ctrl, Key: ui.KeyR},
				{Mods: ui.Cmd | ui.Shift, Key: ui.KeyK},
				{Mods: ui.Alt, Key: ui.KeyJ},
				{Key: ui.KeyK},
				{Key: ui.KeyJ},
				{Key: ui.KeyM},
				{Key: ui.KeyH},
				{Key: ui.KeyF},
				{Key: ui.KeyF8},
				{Key: ui.KeyF9},
				{Mods: ui.Shift, Key: ui.KeyO},
				{Mods: ui.Cmd, Key: ui.KeyQ}, // reserved on main/player
				{Key: ui.KeyEscape},         // reserved everywhere
			}

			for step := range 250 {
				act := defaultShortcutCatalog[rng.IntN(len(defaultShortcutCatalog))]
				switch rng.IntN(6) {
				case 0, 1:
					ch := chordPool[rng.IntN(len(chordPool))]
					_ = reg.SetBinding(act.ID, ch)
				case 2, 3:
					ch := chordPool[rng.IntN(len(chordPool))]
					_ = reg.ReplaceBinding(act.ID, ch)
				case 4:
					_ = reg.ResetAction(act.ID)
				case 5:
					if rng.IntN(4) == 0 {
						_ = reg.ResetAll()
					} else {
						// Explicitly unbind A, then claim A's default with another action in the same scope!
						_ = reg.SetBinding(act.ID, ShortcutBinding{})
						for _, other := range defaultShortcutCatalog {
							if other.Scope == act.Scope && other.ID != act.ID && !act.Default.IsEmpty() {
								_ = reg.ReplaceBinding(other.ID, act.Default)
								break
							}
						}
					}
				}
				assertShortcutRegistryInvariants(t, goos, fmt.Sprintf("PBT-step-%d", step), reg)
			}
		})
	}

	// Part C: Typing keys must NEVER steal from focused inputs across main, player, split, and browser scopes.
	t.Run("FocusedInputsNeverStolenAcrossAllScopes", func(t *testing.T) {
		shortcutRuntimeOS = origOS

		// 1. Main & Player scopes: bare K and Shift+O bound to actions must yield when input has focus.
		a := newApp()
		if err := a.shortcutReg().ReplaceBinding("main.toggle_sidebar", ShortcutBinding{Key: ui.KeyK}); err != nil {
			t.Fatalf("rebind main.toggle_sidebar to K: %v", err)
		}
		if err := a.shortcutReg().ReplaceBinding("player.toggle_mute", ShortcutBinding{Mods: ui.Shift, Key: ui.KeyO}); err != nil {
			t.Fatalf("rebind player.toggle_mute to Shift+O: %v", err)
		}
		if got := shortcutSearchHotkey(ShortcutBinding{Key: ui.KeyK}, true); got != "" {
			t.Fatalf("shortcutSearchHotkey(bare K, focusTakesText=true) = %q, want empty", got)
		}
		if got := shortcutSearchHotkey(ShortcutBinding{Mods: ui.Shift, Key: ui.KeyO}, true); got != "" {
			t.Fatalf("shortcutSearchHotkey(Shift+O, focusTakesText=true) = %q, want empty", got)
		}

		mainFired, playerFired := 0, 0
		typed := ui.NewSignal("")
		tt := newUITester(t, a.mountWindowUI(windowMain, func(w *windowSignals) {
			a.bindMainShortcut(w, "main.toggle_sidebar", func() { mainFired++ })
			a.bindPlayerShortcut(w, func() bool { return ui.Current().FocusTakesText() }, "player.toggle_mute", func() { playerFired++ })
			in := ui.TextInput(typed).Label("ScopeInput")
			in.AutoFocus()
		}), 640, 240)
		tt.Frame()
		tt.Key(0, ui.KeyK)
		tt.Type("k")
		tt.Key(ui.Shift, ui.KeyO)
		tt.Type("O")
		tt.Frame()
		if mainFired != 0 || playerFired != 0 {
			t.Fatalf("focused input stolen: mainFired=%d playerFired=%d, want 0/0", mainFired, playerFired)
		}
		if got := typed.Peek(); !strings.Contains(got, "k") || !strings.Contains(got, "O") {
			t.Fatalf("focused input text = %q, want typed k and O", got)
		}

		// 2. Browser scope: bare K remapped on main.open_quick_play must not hijack focused Address bar.
		ba, bst, btab := wave20LaneBBrowser(t)
		bst.mu.Lock()
		bst.hostWin = &mygo.Window{}
		btab.url = "https://example.com"
		btab.addressInput = "https://example.com"
		bst.addressFocus = btab.id
		bst.mu.Unlock()
		origSurface := browserSurfaceFocus
		browserSurfaceFocus = func(*mygo.Window) {}
		t.Cleanup(func() { browserSurfaceFocus = origSurface })
		if err := ba.shortcutReg().ReplaceBinding("main.open_quick_play", ShortcutBinding{Key: ui.KeyK}); err != nil {
			t.Fatalf("browser rebind main.open_quick_play: %v", err)
		}
		bView := newUITester(t, ba.browserWindowView, 1080, 720)
		bView.Frame()
		bView.Key(0, ui.KeyK)
		bView.Type("k")
		bView.Frame()
		if !bView.Focused("Address bar") {
			t.Fatal("browser Address bar lost focus when pressing bare K")
		}

		// 3. Split scope: open picker search input must receive typing keys without triggering slot actions.
		sa := newApp()
		sa.settings.language = "en"
		cfg := &model.Config{
			ID:    "split-scope-cfg",
			Title: "Split Scope",
			Channels: []model.Channel{
				{model.KeyName: "Alpha", model.KeyURL: "https://example.test/a.m3u8"},
				{model.KeyName: "Bravo", model.KeyURL: "https://example.test/b.m3u8"},
			},
		}
		sa.setConfigs([]*model.Config{cfg})
		sst := sa.splitState()
		sst.pickerSlot = 0
		sst.activeSlot = 0
		sView := newUITester(t, sa.splitWindowView, 1100, 720)
		sView.Frame()
		sView.Key(0, ui.Key2)
		sView.Key(0, ui.KeyM)
		sView.Type("2m")
		sView.Frame()
		if sst.activeSlot != 0 {
			t.Fatalf("split typing in picker search changed activeSlot to %d, want 0", sst.activeSlot)
		}
		if sst.globalMuted {
			t.Fatal("split typing 'm' in picker search toggled globalMuted")
		}
	})
}
