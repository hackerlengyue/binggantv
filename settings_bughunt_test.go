package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/store"
)

// settingsBughuntBackupAccepts reports whether the real backup validator
// accepts a ui_state_v1 carrying one field. It builds the smallest valid v2
// envelope so the case list below is checked against internal/store itself,
// not against a copy of its rules.
func settingsBughuntBackupAccepts(t *testing.T, field, value string) bool {
	t.Helper()
	uiState, err := json.Marshal(map[string]string{field: value})
	if err != nil {
		t.Fatalf("marshal ui_state_v1: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"version":     2,
		"exportedAt":  "2026-01-02T03:04:05Z",
		"settings":    map[string]string{"ui_state_v1": string(uiState)},
		"configs":     []any{},
		"favorites":   []any{},
		"userProxies": []any{},
	})
	if err != nil {
		t.Fatalf("marshal backup: %v", err)
	}
	_, err = store.InspectBackupSummary(payload)
	return err == nil
}

// TestSettingsBughuntProxyDraftMatchesBackupValidation pins the Settings
// customProxyAddr input to exactly what backup export/restore accepts: an
// address the UI commits must never be rejected by the next backup, and every
// address backup rejects (notably embedded user:secret@ credentials) must be
// refused by the UI too.
func TestSettingsBughuntProxyDraftMatchesBackupValidation(t *testing.T) {
	cases := []string{
		"",
		"host:8080",
		"example.com:1080",
		"host",
		"1.2.3.4:65535",
		"[::1]:8080",
		"http://host:8080",
		"https://host:8443/",
		"socks5://host:1080",
		"socks5h://proxy.example:1080",
		"http://[fe80::1%25eth0]:8080",
		"user:secret@host:8080",
		"http://user:secret@host:8080",
		"https://user:secret@proxy.example:443/",
		"@host:8080",
		"host:8080/path",
		"host:8080/",
		"host:8080//",
		"host:8080?x=1",
		"host:8080#frag",
		"ho st:8080",
		"host:",
		"host:0",
		"host:65536",
		"host:080",
		"http://host:abc",
		"ftp://host:8080",
		"file://host:8080",
		"data:text/plain,host:8080",
		"a^b:8080",
		"a|b:8080",
		"a<b:8080",
		"a{b}:8080",
		`a"b:8080`,
		"bad..host:8080",
		"-bad-.com:8080",
		"_srv._tcp.local:8080",
		"host.:8080",
		strings.Repeat("a", 64) + ".com:8080",
		"http://[::1]:080",
		"http://[::1]:99999",
		"http://example.com:8080/",
	}
	for _, value := range cases {
		t.Run("value="+value, func(t *testing.T) {
			wantOK := settingsBughuntBackupAccepts(t, "customProxyAddr", value)
			gotErr := settingsProxyAddrBackupError(value)
			if gotOK := gotErr == ""; gotOK != wantOK {
				t.Fatalf("settingsProxyAddrBackupError(%q) = %q; store accepts=%t", value, gotErr, wantOK)
			}
		})
	}
}

// TestSettingsBughuntTranslatorURLDraftMatchesBackupValidation pins each
// translation endpoint draft to the backup restore rules, including the
// no-credentials rule restore applies to subDeepLEndpoint, subMTranURL and
// subLLMBaseURL.
func TestSettingsBughuntTranslatorURLDraftMatchesBackupValidation(t *testing.T) {
	values := []string{
		"",
		"   ",
		"https://api.example.com/v1",
		"http://127.0.0.1:8989",
		"https://example.com/path?x=1",
		"HTTP://Example.com",
		" https://example.com ",
		"not a url",
		"ftp://host",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/plain,x",
		"https://user:secret@host",
		"https://user@host",
		"https://host/a/../b",
		"https://host/a/%2e%2e/b",
		`https://host/\evil`,
		"https://",
		"https://host/%00",
		"https://bad..host",
		"https://exa_mple.com/v1",
		"https://a^b.com",
		"https://[::1]:99999",
		"https://host:080",
		"https://host:0",
		"https://host:-1",
		"https://host/%2E%2E/x",
		"https://host/a/..",
		"https://host#frag",
		"https://host?q=1",
		"https://host/a b",
		"https://host/\u0085",
	}
	for _, field := range []string{"subDeepLEndpoint", "subMTranURL", "subLLMBaseURL"} {
		for _, value := range values {
			t.Run(field+"/value="+value, func(t *testing.T) {
				wantOK := settingsBughuntBackupAccepts(t, field, value)
				gotErr := settingsTranslatorURLError(value)
				if gotOK := gotErr == ""; gotOK != wantOK {
					t.Fatalf("settingsTranslatorURLError(%q) = %q; store accepts=%t", value, gotErr, wantOK)
				}
			})
		}
	}
}

// TestSettingsBughuntDraftValidationGatesSettings walks the write gate itself:
// an invalid credential-bearing proxy address or translator endpoint stays in
// its input draft and never reaches a.settings or the persisted ui_state_v1;
// a valid value commits and persists; clearing commits an empty value.
func TestSettingsBughuntDraftValidationGatesSettings(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	w := &windowSignals{kind: windowSettings, alive: true}
	st := newMountedSettingsState(a, w)

	persisted := func() string {
		t.Helper()
		raw, ok, err := a.store.GetSetting(kvKeyUIState)
		if err != nil || !ok {
			return ""
		}
		return raw
	}

	// Proxy: user:secret@host must not be persisted, and the draft must survive
	// so the user can keep editing instead of seeing it snap back.
	st.customProxyType.Set("HTTP")
	st.customProxyAddr.Set("user:secret@proxy.example:8080")
	st.applyCustomProxyAddrDraft()
	if got := a.settings.customProxyAddr; got != "" {
		t.Fatalf("invalid proxy draft reached settings: %q", got)
	}
	if got := st.customProxyAddr.Get(); got != "user:secret@proxy.example:8080" {
		t.Fatalf("invalid proxy draft was not retained in the input: %q", got)
	}
	if raw := persisted(); strings.Contains(raw, "user:secret@") {
		t.Fatalf("invalid proxy draft reached ui_state_v1: %s", raw)
	}

	// An in-progress incomplete port also stays in the draft.
	st.customProxyAddr.Set("proxy.example:")
	st.applyCustomProxyAddrDraft()
	if got := a.settings.customProxyAddr; got != "" {
		t.Fatalf("in-progress proxy draft reached settings: %q", got)
	}

	// A valid address commits and persists.
	st.customProxyAddr.Set("proxy.example:8080")
	st.applyCustomProxyAddrDraft()
	if got := a.settings.customProxyAddr; got != "proxy.example:8080" {
		t.Fatalf("valid proxy draft did not commit: %q", got)
	}
	if raw := persisted(); !strings.Contains(raw, "proxy.example:8080") {
		t.Fatalf("valid proxy draft was not persisted: %s", raw)
	}

	// Empty clears cleanly.
	st.customProxyAddr.Set("")
	st.applyCustomProxyAddrDraft()
	if got := a.settings.customProxyAddr; got != "" {
		t.Fatalf("clearing the proxy draft did not commit: %q", got)
	}

	// Translator endpoints: credentials are rejected, valid values commit and
	// persist, and empty clears.
	translators := []struct {
		name  string
		draft *ui.Signal[string]
		apply func(*uiSettings, string)
		get   func(uiSettings) string
	}{
		{"subDeepLEndpoint", st.subDeepLEndpoint,
			func(u *uiSettings, v string) { u.subDeepLEndpoint = v },
			func(s uiSettings) string { return s.subDeepLEndpoint }},
		{"subMTranURL", st.subMTranURL,
			func(u *uiSettings, v string) { u.subMTranURL = v },
			func(s uiSettings) string { return s.subMTranURL }},
		{"subLLMBaseURL", st.subLLMBaseURL,
			func(u *uiSettings, v string) { u.subLLMBaseURL = v },
			func(s uiSettings) string { return s.subLLMBaseURL }},
	}
	for _, tc := range translators {
		t.Run(tc.name, func(t *testing.T) {
			const invalid = "https://user:secret@api.example.com/v1"
			tc.draft.Set(invalid)
			st.commitTranslatorEndpointDraft(tc.draft, tc.apply)
			if got := tc.get(a.settings); got != "" {
				t.Fatalf("invalid draft reached settings: %q", got)
			}
			if got := tc.draft.Get(); got != invalid {
				t.Fatalf("invalid draft was not retained in the input: %q", got)
			}
			if raw := persisted(); strings.Contains(raw, "user:secret@api.example.com") {
				t.Fatalf("invalid draft reached ui_state_v1: %s", raw)
			}

			const valid = "https://api.example.com/v1"
			tc.draft.Set(valid)
			st.commitTranslatorEndpointDraft(tc.draft, tc.apply)
			if got := tc.get(a.settings); got != valid {
				t.Fatalf("valid draft did not commit: %q", got)
			}
			if raw := persisted(); !strings.Contains(raw, valid) {
				t.Fatalf("valid draft was not persisted: %s", raw)
			}

			tc.draft.Set("")
			st.commitTranslatorEndpointDraft(tc.draft, tc.apply)
			if got := tc.get(a.settings); got != "" {
				t.Fatalf("clearing the draft did not commit: %q", got)
			}
		})
	}
}

// TestSettingsBughuntTranslatorEndpointUIWiresValidation mounts the translator
// sheet for each provider that owns a URL field and proves the validated draft
// input and its inline error binding render without untracked signal reads.
func TestSettingsBughuntTranslatorEndpointUIWiresValidation(t *testing.T) {
	cases := []struct {
		provider string
		label    string
		setup    func(*app)
	}{
		{"DeepL", "自定义端点（可选）", func(a *app) { a.settings.subDeepLCustom = true }},
		{"MTranServer", "服务器地址", func(a *app) { a.settings.subMTranCustom = true }},
		{"LLM", "OpenAI 兼容 Base URL", func(a *app) {}},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.settings.language = "简体中文"
			a.settingsCategoryID = "ai"
			a.settingsSubSheet = "translator"
			a.settings.subProvider = tc.provider
			tc.setup(a)

			tt := newUITester(t, a.settingsWindowView, 1000, 1100)
			tt.Frame()
			if !tt.HasText("翻译服务配置") {
				t.Fatalf("translator sheet missing, texts=%v", tt.Texts())
			}
			if !tt.HasText(tc.label) {
				t.Fatalf("endpoint field %q missing, texts=%v", tc.label, tt.Texts())
			}
		})
	}
}

// TestSettingsBughuntShortcutCategoryReselectClears pins the unconditional
// recorder cleanup: clicking the already-selected category must end a capture
// instead of leaving every shortcut disabled behind a zombie recorder.
func TestSettingsBughuntShortcutCategoryReselectClears(t *testing.T) {
	a := newApp()
	st := &settingsState{
		a:          a,
		categoryID: ui.NewSignal("shortcuts"),
		subSheet:   ui.NewSignal(""),
		sheetOpen:  ui.NewSignal(true),
	}
	a.settingsCategoryID = "shortcuts"
	a.startShortcutRecording("player.toggle_mute")
	a.shortcutConflict = &ShortcutConflictError{Scope: ScopePlayer, ExistingActionID: "player.toggle_hud"}
	a.shortcutConflictActionID = "player.toggle_mute"
	a.shortcutError = "old error"

	st.selectCategory("shortcuts")

	if a.shortcutRecordingID != "" || a.shortcutConflict != nil ||
		a.shortcutConflictActionID != "" || a.shortcutError != "" {
		t.Fatalf("re-selecting the active category left shortcut UI state behind: recording=%q conflict=%+v error=%q",
			a.shortcutRecordingID, a.shortcutConflict, a.shortcutError)
	}
}

// TestSettingsBughuntShortcutBlurClearsRecorder pins the focus-loss cleanup:
// moving focus to another widget while capturing ends the capture.
func TestSettingsBughuntShortcutBlurClearsRecorder(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"

	tt := newUITester(t, a.settingsWindowView, 1000, 960)
	tt.Frame()
	if err := tt.Click("M"); err != nil {
		t.Fatalf("click M badge: %v", err)
	}
	if a.shortcutRecordingID != "player.toggle_mute" {
		t.Fatalf("shortcutRecordingID = %q, want player.toggle_mute", a.shortcutRecordingID)
	}
	if !tt.HasText("请按下快捷键…") {
		t.Fatalf("recorder prompt missing, texts=%v", tt.Texts())
	}
	if err := tt.Focus("清除"); err != nil {
		t.Fatalf("focus another widget: %v", err)
	}
	if a.shortcutRecordingID != "" {
		t.Fatalf("focus loss left the recorder armed: %q", a.shortcutRecordingID)
	}
	if tt.HasText("请按下快捷键…") {
		t.Fatalf("recorder prompt survived focus loss, texts=%v", tt.Texts())
	}
}

// TestSettingsBughuntShortcutBlurKeepsSiblingClick pins that a blur-driven
// cancel does not rebuild the sibling buttons of the row being clicked: the
// click on 清除 both ends the capture and clears the binding.
func TestSettingsBughuntShortcutBlurKeepsSiblingClick(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"

	reg := a.shortcutReg()
	var target string
	for _, act := range reg.Actions(ScopeMain) {
		if !reg.BindingFor(act.ID).IsEmpty() {
			target = act.ID
			break
		}
	}
	if target == "" {
		t.Fatal("no bound main-scope action to test")
	}

	tt := newUITester(t, a.settingsWindowView, 1000, 960)
	tt.Frame()
	a.startShortcutRecording(target)
	tt.Frame()
	if a.shortcutRecordingID != target {
		t.Fatalf("shortcutRecordingID = %q, want %q", a.shortcutRecordingID, target)
	}
	if err := tt.Click("清除"); err != nil {
		t.Fatalf("click 清除 during recording: %v", err)
	}
	if a.shortcutRecordingID != "" {
		t.Fatalf("clicking another widget left the recorder armed: %q", a.shortcutRecordingID)
	}
	if got := reg.BindingFor(target); !got.IsEmpty() {
		t.Fatalf("the click was swallowed by the recorder cleanup; %s = %q", target, got.String())
	}
}

// TestSettingsBughuntShortcutBadgeSwitchSingleClick pins the badge-switch
// repro: with the Mute recorder armed, pressing (pointer-down) the sibling HUD
// badge blurs the recorder and bumps the shortcut epoch; the HUD badge must not
// remake on that bump, or the pointer-up is swallowed and a single click leaves
// no recorder. With the fix that one click switches recording straight to HUD.
func TestSettingsBughuntShortcutBadgeSwitchSingleClick(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"

	tt := newUITester(t, a.settingsWindowView, 1000, 1400)
	tt.Frame()
	if err := tt.Click("M"); err != nil {
		t.Fatalf("click M badge: %v", err)
	}
	if got := a.shortcutRecordingID; got != "player.toggle_mute" {
		t.Fatalf("shortcutRecordingID = %q, want player.toggle_mute", got)
	}

	hud, ok := tt.Find("H")
	if !ok {
		t.Fatalf("HUD badge not found, texts=%v", tt.Texts())
	}
	// Pointer-down over HUD blurs the Mute recorder; render one frame before
	// releasing, as the reported repro does.
	tt.PressButton(hud.Center(), 0, 1)
	if got := a.shortcutRecordingID; got != "" {
		t.Fatalf("pointer-down over the HUD badge left the Mute recorder armed: %q", got)
	}
	tt.ReleaseButton(hud.Center(), 0)
	if got := a.shortcutRecordingID; got != "player.toggle_hud" {
		t.Fatalf("single click on the HUD badge did not switch recording: %q", got)
	}
	if !tt.HasText("请按下快捷键…") {
		t.Fatalf("HUD recorder prompt missing after the click, texts=%v", tt.Texts())
	}
}

// TestSettingsBughuntRestoreCancelsPendingDeepLinkPlay pins that a backup
// restore retires a pending deep-link play confirmation itself: the Share Link
// dismiss must not retire an incoming deep-link confirmation, so the restore's
// modal reconciliation cancels the pre-restore pending link explicitly.
func TestSettingsBughuntRestoreCancelsPendingDeepLinkPlay(t *testing.T) {
	a := newTestAppWithStore(t)
	a.deepLinkPlayConfirmOpen = true
	a.deepLinkPlayPending = &pendingDeepLinkPlay{
		title: "待确认播放",
		url:   "https://example.com/live.m3u8",
	}

	a.reconcileRestoredModalState(store.BackupRestoreMerge, store.BackupSelection{Favorites: true}, "")

	if a.deepLinkPlayConfirmOpen || a.deepLinkPlayPending != nil {
		t.Fatalf("restore left a pending deep-link play confirmation: open=%t pending=%+v",
			a.deepLinkPlayConfirmOpen, a.deepLinkPlayPending)
	}
}

// TestSettingsBughuntResetFlushesWebDAVAndClearsTransient pins the reset race
// and the stale feedback leak: a debounced WebDAV edit is committed before the
// reload, and the UA preview / translation warnings do not survive a reset.
func TestSettingsBughuntResetFlushesWebDAVAndClearsTransient(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.webdavUsername = "saved-user"
	a.flushWebDAVLocalPersist()

	a.settings.webdavUsername = "typed-user"
	a.scheduleWebDAVLocalPersist()
	a.uaPreviewResult = "old UA preview"
	a.playerExtra().subTransError = "字幕翻译失败：stale warning"

	a.performResetSettings()

	if got := a.settings.webdavUsername; got != "typed-user" {
		t.Fatalf("reset reloaded a stale WebDAV username: %q", got)
	}
	if got := readWebDAVLocalSettings(t, a.store).Username; got != "typed-user" {
		t.Fatalf("pending WebDAV edit was not flushed before the reset: %q", got)
	}
	if a.uaPreviewResult != "" {
		t.Fatalf("UA preview survived the reset: %q", a.uaPreviewResult)
	}
	if got := a.playerExtra().subTransError; got != "" {
		t.Fatalf("translation warning survived the reset: %q", got)
	}
}

// TestSettingsBughuntBackupImportFlushesWebDAV pins the same race for a local
// backup import: the pending device-local WebDAV edit is committed before the
// restored state reloads that connection.
func TestSettingsBughuntBackupImportFlushesWebDAV(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	path := filepath.Join(t.TempDir(), "settings-backup.json")
	if err := a.exportBackupToPath(path); err != nil {
		t.Fatalf("export backup: %v", err)
	}

	a.settings.webdavUsername = "saved-user"
	a.flushWebDAVLocalPersist()
	a.settings.webdavUsername = "typed-user"
	a.scheduleWebDAVLocalPersist()

	if err := a.importBackupFromPath(path, store.BackupRestoreMerge); err != nil {
		t.Fatalf("import backup: %v", err)
	}
	if got := a.settings.webdavUsername; got != "typed-user" {
		t.Fatalf("restore reloaded a stale WebDAV username: %q", got)
	}
	if got := readWebDAVLocalSettings(t, a.store).Username; got != "typed-user" {
		t.Fatalf("pending WebDAV edit was not flushed before the restore: %q", got)
	}
}

// TestSettingsBughuntClosedSettingsWindowProgress pins the taskbar/Dock gating
// used by the ASR download progress callback: with only the Main window left it
// must not send progress (settingsWindow's fallback must not carry the task),
// and with the dedicated Settings window open it still does.
func TestSettingsBughuntClosedSettingsWindowProgress(t *testing.T) {
	a := newApp()
	var calls int
	appProgressMu.Lock()
	appProgressHandlers[a] = appProgressEntry{fn: func(windowScope, float64, mygo.ProgressState) { calls++ }}
	appProgressMu.Unlock()
	t.Cleanup(func() {
		appProgressMu.Lock()
		delete(appProgressHandlers, a)
		appProgressMu.Unlock()
	})

	mainWin := new(mygo.Window)
	a.setWindowHooks(windowHooks{
		mainWin:     func() *mygo.Window { return mainWin },
		settingsWin: func() *mygo.Window { return nil },
	})
	a.setSettingsWindowProgress(0.5, mygo.ProgressNormal)
	if calls != 0 {
		t.Fatalf("closed Settings window re-lit progress on Main %d times", calls)
	}

	settingsWin := new(mygo.Window)
	a.setWindowHooks(windowHooks{
		mainWin:     func() *mygo.Window { return mainWin },
		settingsWin: func() *mygo.Window { return settingsWin },
	})
	a.setSettingsWindowProgress(0.5, mygo.ProgressNormal)
	if calls != 1 {
		t.Fatalf("open Settings window progress calls = %d, want 1", calls)
	}
}

// TestSettingsBughuntOversizedDraftsStayBackupSafe pins the byte limit backup
// export/restore applies to every ui_state_v1 string member. A translator
// endpoint or proxy address longer than store.MaxBackupStringLen must be
// rejected inline and by the commit gate, leaving the last committed value and
// the user's draft intact.
func TestSettingsBughuntOversizedDraftsStayBackupSafe(t *testing.T) {
	oversizedTranslator := "https://example.com/" + strings.Repeat("a", store.MaxBackupStringLen)
	if len(oversizedTranslator) <= store.MaxBackupStringLen {
		t.Fatalf("fixture is not oversized: %d bytes", len(oversizedTranslator))
	}
	for _, field := range []string{"subDeepLEndpoint", "subMTranURL", "subLLMBaseURL"} {
		if settingsBughuntBackupAccepts(t, field, oversizedTranslator) {
			t.Fatalf("store accepted an oversized %s", field)
		}
	}
	if settingsTranslatorURLError(oversizedTranslator) == "" {
		t.Fatal("translator validator accepted an oversized draft")
	}

	oversizedProxy := "http://[fe80::1%25" + strings.Repeat("z", store.MaxBackupStringLen) + "]:8080"
	if settingsBughuntBackupAccepts(t, "customProxyAddr", oversizedProxy) {
		t.Fatal("store accepted an oversized customProxyAddr")
	}
	if settingsProxyAddrBackupError(oversizedProxy) == "" {
		t.Fatal("proxy backup validator accepted an oversized draft")
	}

	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "proxy.example:8080"
	a.settings.subMTranURL = "https://api.example.com/v1"
	w := &windowSignals{kind: windowSettings, alive: true}
	st := newMountedSettingsState(a, w)

	st.customProxyAddr.Set(oversizedProxy)
	if got := settingsProxyAddrUIError(st.customProxyType.Get(), st.customProxyAddr.Get()); got == "" {
		t.Fatal("proxy field did not flag the oversized draft")
	}
	st.applyCustomProxyAddrDraft()
	if got := a.settings.customProxyAddr; got != "proxy.example:8080" {
		t.Fatalf("oversized proxy draft replaced the committed address: %q", got)
	}
	if got := st.customProxyAddr.Get(); got != oversizedProxy {
		t.Fatal("oversized proxy draft was not retained in the input")
	}

	st.subMTranURL.Set(oversizedTranslator)
	if got := settingsTranslatorURLError(st.subMTranURL.Get()); got == "" {
		t.Fatal("translator field did not flag the oversized draft")
	}
	st.commitTranslatorEndpointDraft(st.subMTranURL, func(u *uiSettings, v string) { u.subMTranURL = v })
	if got := a.settings.subMTranURL; got != "https://api.example.com/v1" {
		t.Fatalf("oversized translator draft replaced the committed endpoint: %q", got)
	}
	if got := st.subMTranURL.Get(); got != oversizedTranslator {
		t.Fatal("oversized translator draft was not retained in the input")
	}
}

// TestSettingsBughuntDraftCommitValidationMatchesRawDraft pins the agreement
// between the inline draft error and the commit gate: a raw draft with leading
// whitespace or a trailing control rune is flagged invalid, and the commit
// handler must refuse to trim it into a silent save.
func TestSettingsBughuntDraftCommitValidationMatchesRawDraft(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "proxy.example:8080"
	w := &windowSignals{kind: windowSettings, alive: true}
	st := newMountedSettingsState(a, w)

	for _, raw := range []string{"\tproxy.example:8080", "proxy.example:8080\u0085"} {
		st.customProxyAddr.Set(raw)
		if got := settingsProxyAddrUIError(st.customProxyType.Get(), raw); got == "" {
			t.Fatalf("proxy field accepted %q", raw)
		}
		if settingsBughuntBackupAccepts(t, "customProxyAddr", raw) {
			t.Fatalf("store accepted raw proxy draft %q that its own rules reject", raw)
		}
		st.applyCustomProxyAddrDraft()
		if got := a.settings.customProxyAddr; got != "proxy.example:8080" {
			t.Fatalf("proxy commit trimmed %q into settings: %q", raw, got)
		}
		if got := st.customProxyAddr.Get(); got != raw {
			t.Fatalf("invalid proxy draft was not retained: %q", got)
		}
	}

	const valid = "https://api.example.com/v1"
	st.subDeepLEndpoint.Set(valid)
	st.commitTranslatorEndpointDraft(st.subDeepLEndpoint, func(u *uiSettings, v string) { u.subDeepLEndpoint = v })
	if got := a.settings.subDeepLEndpoint; got != valid {
		t.Fatalf("baseline endpoint did not commit: %q", got)
	}
	for _, raw := range []string{"\t" + valid, valid + "\u0085"} {
		st.subDeepLEndpoint.Set(raw)
		if got := settingsTranslatorURLError(raw); got == "" {
			t.Fatalf("translator field accepted %q", raw)
		}
		if settingsBughuntBackupAccepts(t, "subDeepLEndpoint", raw) {
			t.Fatalf("store accepted raw translator draft %q that its own rules reject", raw)
		}
		st.commitTranslatorEndpointDraft(st.subDeepLEndpoint, func(u *uiSettings, v string) { u.subDeepLEndpoint = v })
		if got := a.settings.subDeepLEndpoint; got != valid {
			t.Fatalf("translator commit trimmed %q into settings: %q", raw, got)
		}
		if got := st.subDeepLEndpoint.Get(); got != raw {
			t.Fatalf("invalid translator draft was not retained: %q", got)
		}
	}
}

// TestSettingsBughuntInvalidProxyDraftSurvivesUnrelatedUIUpdates pins the draft
// projection: an unrelated player/settings UI tick must keep a visible invalid
// proxy draft, while a real committed change, a reset/restore epoch or a
// category switch still resyncs it.
func TestSettingsBughuntInvalidProxyDraftSurvivesUnrelatedUIUpdates(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.customProxyAddr = "proxy.example:8080"
	w := &windowSignals{kind: windowSettings, alive: true}
	st := newMountedSettingsState(a, w)
	st.project()

	const invalid = "[::1]:65536"
	st.customProxyAddr.Set(invalid)
	if got := settingsProxyAddrDraftError("HTTP", invalid); got == "" {
		t.Fatalf("%q should be an invalid draft", invalid)
	}

	// An unrelated player/settings UI publication leaves the visible draft alone.
	st.project()
	if got := st.customProxyAddr.Get(); got != invalid {
		t.Fatalf("unrelated projection overwrote the invalid proxy draft: %q", got)
	}

	// A committed change from elsewhere (reset/import/external edit) still syncs.
	a.settings.customProxyAddr = "other.example:1080"
	st.project()
	if got := st.customProxyAddr.Get(); got != "other.example:1080" {
		t.Fatalf("committed proxy change did not reach the draft: %q", got)
	}

	// A reset/restore epoch retires a dirty draft even when the value is unchanged.
	st.customProxyAddr.Set(invalid)
	a.resetSettingsEPGURLDrafts()
	st.project()
	if got := st.customProxyAddr.Get(); got != "other.example:1080" {
		t.Fatalf("reset epoch left the invalid proxy draft in place: %q", got)
	}

	// Switching category retires it too.
	st.customProxyAddr.Set(invalid)
	st.selectCategory("shortcuts")
	st.project()
	if got := st.customProxyAddr.Get(); got != "other.example:1080" {
		t.Fatalf("category switch left the invalid proxy draft in place: %q", got)
	}

	// The same projection rule covers the validated translator drafts.
	const invalidURL = "not a url"
	st.subLLMBaseURL.Set(invalidURL)
	st.project()
	if got := st.subLLMBaseURL.Get(); got != invalidURL {
		t.Fatalf("unrelated projection overwrote the invalid translator draft: %q", got)
	}
	a.settings.subLLMBaseURL = "https://api.example.com/v1"
	st.project()
	if got := st.subLLMBaseURL.Get(); got != "https://api.example.com/v1" {
		t.Fatalf("committed translator change did not reach the draft: %q", got)
	}
}

// settingsBughuntExactTexts counts the texts shown exactly as want.
func settingsBughuntExactTexts(tt *ui.Tester, want string) int {
	n := 0
	for _, text := range tt.Texts() {
		if text == want {
			n++
		}
	}
	return n
}

// TestSettingsBughuntShortcutBadgesFollowRegistryEdits pins the live badge
// repaint after 恢复默认, 清除 and a conflict replacement: the registry changes,
// so every affected row badge must show the new chord without a remount.
func TestSettingsBughuntShortcutBadgesFollowRegistryEdits(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "shortcuts"

	tt := newUITester(t, a.settingsWindowView, 1000, 960)
	tt.Frame()

	shiftK := ShortcutBinding{Mods: ui.Shift, Key: ui.KeyK}
	chord := shiftK.DisplayString()
	if chord == "" {
		t.Fatal("test chord has no display string")
	}
	if !a.applyCapturedShortcut("player.toggle_mute", shiftK) {
		t.Fatalf("binding player.toggle_mute to %s failed", shiftK)
	}
	tt.Frame()
	if got := settingsBughuntExactTexts(tt, chord); got != 1 {
		t.Fatalf("badge did not show the new chord %q exactly once, got %d, texts=%v", chord, got, tt.Texts())
	}

	// 恢复默认 (ResetAll) must repaint the mute badge to its default chord.
	if err := tt.Click("恢复默认"); err != nil {
		t.Fatalf("click 恢复默认: %v", err)
	}
	tt.Frame()
	if got := settingsBughuntExactTexts(tt, chord); got != 0 {
		t.Fatalf("badge kept the reset chord %q, texts=%v", chord, tt.Texts())
	}
	muteDefault := ShortcutBinding{Key: ui.KeyM}.DisplayString()
	if got := settingsBughuntExactTexts(tt, muteDefault); got != 1 {
		t.Fatalf("badge did not repaint to default %q, got %d, texts=%v", muteDefault, got, tt.Texts())
	}

	// 清除 must repaint the clicked row's badge to 未绑定.
	unboundBefore := settingsBughuntExactTexts(tt, "未绑定")
	if err := tt.Click("清除"); err != nil {
		t.Fatalf("click 清除: %v", err)
	}
	tt.Frame()
	if got := settingsBughuntExactTexts(tt, "未绑定"); got != unboundBefore+1 {
		t.Fatalf("badge did not repaint to 未绑定 after 清除, got %d want %d, texts=%v", got, unboundBefore+1, tt.Texts())
	}

	// A conflict replacement rebinds both rows; their badges must follow.
	if !a.applyCapturedShortcut("player.toggle_mute", shiftK) {
		t.Fatal("rebinding mute to the test chord failed")
	}
	if a.applyCapturedShortcut("player.toggle_hud", shiftK) {
		t.Fatal("expected a shortcut conflict for player.toggle_hud")
	}
	tt.Frame()
	if err := tt.Click("替换原有绑定"); err != nil {
		t.Fatalf("click 替换原有绑定: %v", err)
	}
	tt.Frame()
	if got := settingsBughuntExactTexts(tt, chord); got != 1 {
		t.Fatalf("conflict replacement did not repaint the new chord %q, got %d, texts=%v", chord, got, tt.Texts())
	}
	if got := settingsBughuntExactTexts(tt, "未绑定"); got != unboundBefore+2 {
		t.Fatalf("conflict replacement did not repaint the unbound loser badge, got %d want %d, texts=%v", got, unboundBefore+2, tt.Texts())
	}
}

// TestSettingsBughuntAsyncBackupImportFlushesWebDAV pins the same debounce race
// for the asynchronous local restore used by the Merge and Replace buttons: the
// pending device-local WebDAV edit is committed before the worker starts, so the
// restored state does not reload the stale stored connection.
func TestSettingsBughuntAsyncBackupImportFlushesWebDAV(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	path := filepath.Join(t.TempDir(), "settings-backup.json")
	if err := a.exportBackupToPath(path); err != nil {
		t.Fatalf("export backup: %v", err)
	}

	a.settings.webdavUsername = "saved-user"
	a.flushWebDAVLocalPersist()
	a.settings.webdavUsername = "typed-user"
	a.scheduleWebDAVLocalPersist()

	uiJobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatchUI: func(changes uiChange, fn func()) {
		uiJobs <- func() {
			fn()
			a.publishUI(changes)
		}
	}})
	a.importBackupFromPathAsync(a.store, path, store.BackupRestoreMerge, "简体中文", store.BackupSelection{Settings: true})

	var apply func()
	select {
	case apply = <-uiJobs:
	case <-time.After(10 * time.Second):
		t.Fatal("async backup import never dispatched its UI update")
	}
	apply()

	if got := a.settings.webdavUsername; got != "typed-user" {
		t.Fatalf("async restore reloaded a stale WebDAV username: %q", got)
	}
	if got := readWebDAVLocalSettings(t, a.store).Username; got != "typed-user" {
		t.Fatalf("pending WebDAV edit was not flushed before the async restore: %q", got)
	}
}

// TestSettingsBughuntTrsFollowsResolvedLanguage pins the live OS locale:
// translations built through the Settings state use the resolved language, so
// under 跟随系统 a locale switch updates labels without a stored-setting change.
func TestSettingsBughuntTrsFollowsResolvedLanguage(t *testing.T) {
	a := newApp()
	w := &windowSignals{}
	w.appearance.language = ui.NewSignal(i18n.FollowSystem)
	w.appearance.resolvedLang = ui.NewSignal(i18n.LangEn)
	st := &settingsState{a: a, w: w}

	if got, want := st.trs("设置"), i18n.TForLang(i18n.LangEn, "设置"); got != want {
		t.Fatalf("trs(设置) = %q, want resolved-English %q", got, want)
	}

	w.appearance.resolvedLang.Set(i18n.LangZhHans)
	if got, want := st.trs("设置"), "设置"; got != want {
		t.Fatalf("trs(设置) after locale switch = %q, want %q", got, want)
	}
}

// TestSettingsBughuntEgressValidationErrorsLocalized pins that both translator
// URL and custom proxy inline validation messages localize (including %d byte
// limit templates) in non-zh-Hans locales instead of rendering raw Chinese.
func TestSettingsBughuntEgressValidationErrorsLocalized(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "English"
	w := &windowSignals{}
	w.appearance.language = ui.NewSignal("English")
	w.appearance.resolvedLang = ui.NewSignal(i18n.LangEn)
	st := &settingsState{a: a, w: w}

	oversizedTranslator := "https://api.example.com/" + strings.Repeat("a", store.MaxBackupStringLen)
	tmpl, args := settingsTranslatorURLValidation(oversizedTranslator)
	if got, want := st.formatValidationMsg(tmpl, args), fmt.Sprintf(i18n.TForLang(i18n.LangEn, "翻译服务地址过长（最大 %d 字节）"), store.MaxBackupStringLen); got != want {
		t.Fatalf("oversized translator error = %q, want %q", got, want)
	}
	tmpl, args = settingsTranslatorURLValidation("https://user:pass@api.example.com/v1")
	if got, want := st.formatValidationMsg(tmpl, args), i18n.TForLang(i18n.LangEn, "翻译服务地址不能包含用户名或口令"); got != want {
		t.Fatalf("translator userinfo error = %q, want %q", got, want)
	}

	oversizedProxy := "proxy.example:8080" + strings.Repeat("x", store.MaxBackupStringLen)
	for _, tc := range []struct {
		raw string
		key string
		fmt bool
	}{
		{raw: oversizedProxy, key: "代理地址过长（最大 %d 字节）", fmt: true},
		{raw: "proxy.example:8080\t", key: "代理地址包含控制字符"},
		{raw: "proxy example:8080", key: "代理地址不能包含空白字符"},
		{raw: "javascript:alert(1)", key: "代理地址使用了不支持的 URL 协议"},
		{raw: "ftp://proxy.example:21", key: "代理地址使用了不支持的代理协议"},
		{raw: "http://proxy.example:8080/path", key: "代理地址只能包含主机与端口"},
		{raw: "http://user:pass@proxy.example:8080", key: "代理地址不能包含用户名或口令"},
		{raw: "proxy.example:99999", key: "代理端口无效"},
		{raw: "bad$host:8080", key: "代理主机无效"},
	} {
		tmpl, args := settingsProxyAddrUIValidation("HTTP", tc.raw)
		got := st.formatValidationMsg(tmpl, args)
		want := i18n.TForLang(i18n.LangEn, tc.key)
		if tc.fmt {
			want = fmt.Sprintf(want, store.MaxBackupStringLen)
		}
		if got != want {
			t.Errorf("proxy UI error for %q = %q, want %q", tc.raw, got, want)
		}
	}

	// Also verify the three source.ParseProxyURL inline validation paths
	// (empty address, scheme conflict, missing SOCKS5 port) localize in English.
	for _, tc := range []struct {
		proxyType string
		raw       string
		want      string
	}{
		{
			proxyType: "HTTP",
			raw:       "",
			want:      i18n.TForLang(i18n.LangEn, "已启用自定义代理，但代理地址为空（请填写 host:port）"),
		},
		{
			proxyType: "HTTP",
			raw:       "socks5://proxy.example:1080",
			want:      fmt.Sprintf(i18n.TForLang(i18n.LangEn, "当前已选择 %s 代理，地址协议与所选类型冲突：%s"), "HTTP", "socks5"),
		},
		{
			proxyType: "SOCKS5",
			raw:       "proxy.example",
			want:      i18n.TForLang(i18n.LangEn, "SOCKS5 代理地址必须包含端口号（格式 host:port）"),
		},
	} {
		tmpl, args := settingsProxyAddrUIValidation(tc.proxyType, tc.raw)
		if got := st.formatValidationMsg(tmpl, args); got != tc.want {
			t.Errorf("proxy UI error for (%s, %q) = %q, want %q", tc.proxyType, tc.raw, got, tc.want)
		}
	}

	// Also verify the rendered Settings UI displays localized inline errors in English.
	a.settingsCategoryID = "advanced"
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "http://user:pass@proxy.example:8080"
	tt := newUITester(t, a.settingsWindowView, 1000, 1200)
	tt.Frame()
	wantProxyText := i18n.TForLang(i18n.LangEn, "代理地址不能包含用户名或口令")
	if got := settingsBughuntExactTexts(tt, wantProxyText); got != 1 {
		t.Fatalf("rendered Settings advanced UI did not show localized proxy error %q (count=%d), texts=%v", wantProxyText, got, tt.Texts())
	}
}
