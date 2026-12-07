package main

import (
	"encoding/json"
	"errors"
	"fmt"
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
	// 1. SetBinding must report an intra-scope conflict for Ctrl+F against
	// main.focus_search's default Cmd+F (even on macOS where ui.Cmd != ui.Ctrl)
	// so persisted overrides can never fail ValidateBackupShortcutsSetting.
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
