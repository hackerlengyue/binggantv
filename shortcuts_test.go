package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/store"
)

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
	// Modified digit in ScopePlayer (Alt+0) is allowed.
	if err := reg.SetBinding("player.toggle_mute", ShortcutBinding{Mods: ui.Alt, Key: ui.Key0}); err != nil {
		t.Fatalf("Alt+0 in ScopePlayer should be allowed, got: %v", err)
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

func TestShortcutSettingsKeyCaptureUI(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ui_shortcuts.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"

	tt := ui.NewTester(a.settingsWindowView, 1000, 960)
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
	a.shortcutRecordingID = "player.toggle_mute"
	tt.Frame()
	tt.Key(ui.Shift, ui.KeyK)
	if got := a.shortcutReg().BindingFor("player.toggle_mute").String(); got != "shift+k" {
		t.Fatalf("after capture Shift+K, toggle_mute = %q, want shift+k", got)
	}
	if !tt.HasText("已自定义") {
		t.Fatal("expected 已自定义 badge after custom binding")
	}

	// Record a conflicting binding: H (owned by player.toggle_hud) -> conflict banner appears.
	a.shortcutRecordingID = "player.toggle_mute"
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
	a.shortcutRecordingID = "player.toggle_mute"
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

func TestShortcutRuntimeDispatchMainAndPlayer(t *testing.T) {
	// 1. Main Window: rebind main.toggle_sidebar to Alt+K.
	a := newApp()
	a.settings.language = "简体中文"
	if err := a.shortcutReg().SetBinding("main.toggle_sidebar", ShortcutBinding{Mods: ui.Alt, Key: ui.KeyK}); err != nil {
		t.Fatalf("SetBinding main.toggle_sidebar: %v", err)
	}
	ttMain := ui.NewTester(a.view, 960, 640)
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
	ttPlayer := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 540)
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
