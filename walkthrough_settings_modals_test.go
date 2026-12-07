package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/store"
	"binggantv/internal/updater"
)

// newWalkthroughSettingsApp builds a Settings test app in Simplified Chinese,
// the language whose literals the walkthrough fixtures assert.
func newWalkthroughSettingsApp(t *testing.T) *app {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	return a
}

// newWalkthroughSettingsTester mounts the retained Settings window in either
// the default motion or ReduceMotion mode, the two paths every modal host must
// dismiss correctly.
func newWalkthroughSettingsTester(t *testing.T, a *app, reduceMotion bool, width, height float32) *ui.Tester {
	t.Helper()
	if reduceMotion {
		return newUITesterWith(t, a.settingsWindowView, width, height, ui.TesterOptions{ReduceMotion: true})
	}
	return newUITester(t, a.settingsWindowView, width, height)
}

func walkthroughTextCount(tt *ui.Tester, want string) int {
	count := 0
	for _, text := range tt.Texts() {
		if text == want {
			count++
		}
	}
	return count
}

// installFakeASREnglishModel lays out an installed English Sherpa model in a
// temp model root and points the catalog at it, so the Settings ASR sheet lists
// a selectable model without any download.
func installFakeASREnglishModel(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	modelDir := filepath.Join(root, "sherpa-onnx-streaming-zipformer-en-kroko-2025-08-06")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatalf("mkdir ASR model: %v", err)
	}
	weight := bytes.Repeat([]byte("x"), 65<<10) // above the 64 KiB verified-weight floor
	for _, name := range []string{
		"tokens.txt",
		"encoder-epoch-99-avg-1.int8.onnx",
		"decoder-epoch-99-avg-1.onnx",
		"joiner-epoch-99-avg-1.onnx",
	} {
		if err := os.WriteFile(filepath.Join(modelDir, name), weight, 0o644); err != nil {
			t.Fatalf("write ASR model file %q: %v", name, err)
		}
	}
	t.Setenv("KANKAN_ASR_MODEL_DIR", root)
}

// TestWalkthroughSettingsBackupReplaceKeepsUncheckedScope pins P0-2: the
// Replace confirmation must restore only the sections the user left checked in
// the Backup Scope sheet, not the stale selection from when the sheet opened.
func TestWalkthroughSettingsBackupReplaceKeepsUncheckedScope(t *testing.T) {
	a := newWalkthroughSettingsApp(t)
	a.backupScopeOpen = true
	a.backupScopeAction = "restore"
	a.backupScopePendingMode = store.BackupRestoreReplace
	a.backupScopePendingPath = filepath.Join(t.TempDir(), "backup.json")
	a.backupScopeHasCounts = true
	a.backupScopeCounts = store.BackupRestoreSummary{Configs: 2, Favorites: 3, Settings: 1}
	a.backupScopeSel = store.AllBackupSections()

	tt := newWalkthroughSettingsTester(t, a, false, 1000, 900)
	tt.Frame()
	if !tt.HasText("备份范围") {
		t.Fatalf("backup scope sheet missing, visible text: %v", tt.Texts())
	}
	if err := tt.Click("配置源"); err != nil {
		t.Fatalf("uncheck 配置源: %v", err)
	}
	tt.Frame()
	if err := tt.Click("继续"); err != nil {
		t.Fatalf("continue backup scope: %v", err)
	}
	tt.Frame()

	if a.backupScopeOpen {
		t.Fatal("backup scope sheet stayed open after 继续")
	}
	if !a.backupReplaceConfirmOpen {
		t.Fatal("Replace confirmation did not arm after 继续")
	}
	if !tt.HasText("确认覆盖还原") {
		t.Fatalf("Replace confirmation modal missing, visible text: %v", tt.Texts())
	}
	sel := a.effectiveBackupSelection()
	if sel.Configs {
		t.Fatal("Replace restore would wipe 配置源 the user unchecked")
	}
	if !sel.Favorites || !sel.Settings {
		t.Fatalf("Replace restore dropped kept sections: %+v", sel)
	}
	if a.backupScopeSel.Configs || !a.backupScopeSel.Favorites {
		t.Fatalf("persisted backup scope = %+v, want the kept-checked selection", a.backupScopeSel)
	}
}

// TestWalkthroughSettingsAboutModalDismissals pins P0-5 for the changelog: a
// backdrop or Escape dismissal must clear the model flag outside the Show
// branch, so a later changeSettings tick never resurrects the dialog, in both
// motion modes.
func TestWalkthroughSettingsAboutModalDismissals(t *testing.T) {
	for _, reduceMotion := range []bool{false, true} {
		t.Run(fmt.Sprintf("changelog-escape-reduce=%v", reduceMotion), func(t *testing.T) {
			a := newWalkthroughSettingsApp(t)
			a.settingsCategoryID = "about"
			a.updateLogModalOpen = true
			tt := newWalkthroughSettingsTester(t, a, reduceMotion, 1000, 900)
			tt.Frame()
			if !tt.HasText("当前版本") {
				t.Fatalf("changelog modal missing, visible text: %v", tt.Texts())
			}
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			if a.updateLogModalOpen {
				t.Fatal("Escape did not clear the changelog open flag")
			}
			a.publishUI(changeSettings)
			tt.Frame()
			if tt.HasText("当前版本") {
				t.Fatal("changelog resurrected on a later changeSettings tick")
			}
		})
		t.Run(fmt.Sprintf("changelog-backdrop-reduce=%v", reduceMotion), func(t *testing.T) {
			a := newWalkthroughSettingsApp(t)
			a.settingsCategoryID = "about"
			a.updateLogModalOpen = true
			tt := newWalkthroughSettingsTester(t, a, reduceMotion, 1000, 900)
			tt.Frame()
			tt.ClickAt(ui.Point{X: 4, Y: 4})
			tt.Frame()
			if a.updateLogModalOpen {
				t.Fatal("backdrop click did not clear the changelog open flag")
			}
			a.publishUI(changeSettings)
			tt.Frame()
			if tt.HasText("当前版本") {
				t.Fatal("changelog resurrected after a backdrop dismissal")
			}
		})
		t.Run(fmt.Sprintf("faq-escape-reduce=%v", reduceMotion), func(t *testing.T) {
			a := newWalkthroughSettingsApp(t)
			a.settingsCategoryID = "about"
			a.faqModalOpen = true
			tt := newWalkthroughSettingsTester(t, a, reduceMotion, 1000, 900)
			tt.Frame()
			if !tt.HasText("播放列表显示 0 个频道？") {
				t.Fatalf("FAQ modal missing, visible text: %v", tt.Texts())
			}
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			if a.faqModalOpen {
				t.Fatal("Escape did not clear the FAQ open flag")
			}
			a.publishUI(changeSettings)
			tt.Frame()
			if tt.HasText("播放列表显示 0 个频道？") {
				t.Fatal("FAQ resurrected on a later changeSettings tick")
			}
		})
		t.Run(fmt.Sprintf("backup-scope-backdrop-reduce=%v", reduceMotion), func(t *testing.T) {
			a := newWalkthroughSettingsApp(t)
			a.backupScopeOpen = true
			a.backupScopeAction = "export"
			tt := newWalkthroughSettingsTester(t, a, reduceMotion, 1000, 900)
			tt.Frame()
			if !tt.HasText("备份范围") {
				t.Fatalf("backup scope sheet missing, visible text: %v", tt.Texts())
			}
			tt.ClickAt(ui.Point{X: 4, Y: 4})
			tt.Frame()
			if a.backupScopeOpen {
				t.Fatal("backdrop click did not clear the backup scope open flag")
			}
			a.publishUI(changeSettings)
			tt.Frame()
			if tt.HasText("选择要导出或恢复的备份内容") {
				t.Fatal("backup scope sheet resurrected after a backdrop dismissal")
			}
		})
	}
}

// TestWalkthroughSettingsTabbarSheetDismissal pins P0-5 for the Settings
// sub-sheets: dismissing 标签栏 (the proxy sheet is covered below) must clear
// a.settingsSubSheet so the sheet does not come back on the next tick.
func TestWalkthroughSettingsTabbarSheetDismissal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dismiss func(tt *ui.Tester)
	}{
		{"escape", func(tt *ui.Tester) { tt.Key(0, ui.KeyEscape) }},
		{"backdrop", func(tt *ui.Tester) { tt.ClickAt(ui.Point{X: 4, Y: 4}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newWalkthroughSettingsApp(t)
			a.settingsSubSheet = "tabbar"
			tt := newWalkthroughSettingsTester(t, a, false, 1000, 900)
			tt.Frame()
			if !tt.HasText("默认启动标签页") {
				t.Fatalf("tab bar sheet missing, visible text: %v", tt.Texts())
			}
			tc.dismiss(tt)
			tt.Frame()
			if a.settingsSubSheet != "" {
				t.Fatalf("a.settingsSubSheet = %q after dismissing the tab bar sheet", a.settingsSubSheet)
			}
			a.publishUI(changeSettings)
			tt.Frame()
			if tt.HasText("默认启动标签页") {
				t.Fatal("tab bar sheet resurrected on a later changeSettings tick")
			}
		})
	}
}

// TestWalkthroughSettingsProxySheetDismissClearsPassword pins P0-5's
// credential leak: a backdrop/Escape dismissal of the Add Proxy sheet must run
// the same cleanup as its 取消 button, dropping a typed password.
func TestWalkthroughSettingsProxySheetDismissClearsPassword(t *testing.T) {
	for _, tc := range []struct {
		name    string
		dismiss func(tt *ui.Tester)
	}{
		{"escape", func(tt *ui.Tester) { tt.Key(0, ui.KeyEscape) }},
		{"backdrop", func(tt *ui.Tester) { tt.ClickAt(ui.Point{X: 4, Y: 4}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newWalkthroughSettingsApp(t)
			a.settingsSubSheet = "proxy"
			a.proxyFormName = "Line A"
			a.proxyFormHost = "proxy.example"
			a.proxyFormPort = "8080"
			a.proxyFormPass = "walkthrough-pass-1"
			tt := newWalkthroughSettingsTester(t, a, false, 1000, 900)
			tt.Frame()
			if !tt.HasText("服务器地址 *") {
				t.Fatalf("proxy sheet missing, visible text: %v", tt.Texts())
			}
			tc.dismiss(tt)
			tt.Frame()
			if a.settingsSubSheet != "" {
				t.Fatalf("a.settingsSubSheet = %q after dismissing the proxy sheet", a.settingsSubSheet)
			}
			if a.proxyFormPass != "" {
				t.Fatalf("typed proxy password survived the dismissal: %q", a.proxyFormPass)
			}
			if a.proxyFormHost != "" || a.proxyFormName != "" {
				t.Fatalf("proxy draft survived the dismissal: name=%q host=%q", a.proxyFormName, a.proxyFormHost)
			}
			a.publishUI(changeSettings)
			tt.Frame()
			if tt.HasText("服务器地址 *") {
				t.Fatal("proxy sheet resurrected on a later changeSettings tick")
			}
		})
	}
}

// TestWalkthroughSettingsASRSheetDownloadLock pins P0-5 and P1-7's dismiss
// lock: while a model download runs, a backdrop click cannot retire the sheet,
// and once the download ends the 完成 button closes it.
func TestWalkthroughSettingsASRSheetDownloadLock(t *testing.T) {
	installFakeASREnglishModel(t)
	a := newWalkthroughSettingsApp(t)
	a.settingsSubSheet = "asr"
	a.asrDownloading = true
	a.asrDownloadMsg = "正在下载并校验模型 English..."
	tt := newWalkthroughSettingsTester(t, a, false, 1000, 1000)
	tt.Frame()
	if !tt.HasText("语音识别模型") {
		t.Fatalf("ASR sheet missing, visible text: %v", tt.Texts())
	}
	tt.ClickAt(ui.Point{X: 4, Y: 4})
	tt.Frame()
	if a.settingsSubSheet != "asr" {
		t.Fatalf("backdrop click retired the ASR sheet mid-download: subSheet=%q", a.settingsSubSheet)
	}
	if !tt.HasText("语音识别模型") {
		t.Fatalf("ASR sheet unmounted during a download, visible text: %v", tt.Texts())
	}
	// Once the download ends, the reactive lock releases and 完成 closes it.
	a.asrDownloading = false
	a.publishUI(changeSettings)
	tt.Frame()
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("click 完成 after download ended: %v", err)
	}
	tt.Frame()
	if a.settingsSubSheet != "" {
		t.Fatalf("完成 did not close the ASR sheet after the download ended: subSheet=%q", a.settingsSubSheet)
	}
}

// TestWalkthroughSettingsASRModelSelectionBadge pins P1-7: 选用 commits through
// settingsCommit (which suppresses the ops bump), and the row badges must still
// flip to 使用中 immediately.
func TestWalkthroughSettingsASRModelSelectionBadge(t *testing.T) {
	installFakeASREnglishModel(t)
	a := newWalkthroughSettingsApp(t)
	a.settingsSubSheet = "asr"
	tt := newWalkthroughSettingsTester(t, a, false, 1000, 1000)
	tt.Frame()
	if !tt.HasText("选用") {
		t.Fatalf("ASR model row missing its 选用 badge, visible text: %v", tt.Texts())
	}
	if err := tt.Click("选用"); err != nil {
		t.Fatalf("click 选用: %v", err)
	}
	tt.Frame()
	if got := a.settings.asrModelName; got != "英语流式" {
		t.Fatalf("asrModelName = %q, want 英语流式", got)
	}
	if got := walkthroughTextCount(tt, "使用中"); got != 1 {
		t.Fatalf("使用中 badge count = %d, want 1 (the chosen row), visible text: %v", got, tt.Texts())
	}
}

// TestWalkthroughSettingsEditChannelFusionURLs pins P0-4: opening the Edit
// Channel sheet for a fusion channel must seed the Video & Audio URL signals;
// without it the inputs rendered blank/stale until the user retyped them.
func TestWalkthroughSettingsEditChannelFusionURLs(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	cfg, ch := newLegacyFusionConfig(t, a)
	a.openEditChannelModal(cfg.ID, ch, false)

	// The projection is the seam the sheet binds: a preview window watches the
	// same signals, so seeding them here covers both the fallback modal and the
	// independent config window.
	w := &windowSignals{}
	a.ensureModalSignals(w)
	f := newModalFormSignals()
	a.projectModalSignals(w, f)
	if !f.chFusion.Get() {
		t.Fatal("legacy fusion channel did not project as a fusion edit")
	}
	if got := f.chFusVideo.Get(); got != legacyFusionVideo {
		t.Fatalf("fusion video field = %q, want %q", got, legacyFusionVideo)
	}
	if got := f.chFusAudio.Get(); got != legacyFusionAudio {
		t.Fatalf("fusion audio field = %q, want %q", got, legacyFusionAudio)
	}

	tt := newUITester(t, a.renderEditChannelModal, 900, 900)
	tt.Frame()
	for _, want := range []string{"融合视频流地址 *", "融合音频流地址 *"} {
		if !tt.HasText(want) {
			t.Fatalf("Edit Channel fusion field %q missing, visible text: %v", want, tt.Texts())
		}
	}
}

// TestWalkthroughSettingsMergeSubmitShowsError pins P0-3: submitMergeConfigAsync
// must publish changeModal so its validation error lands on the sheet in the
// same frame.
func TestWalkthroughSettingsMergeSubmitShowsError(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	a.addModalOpen = true
	a.addTabIndex = 3
	tt := newUITester(t, a.renderAddConfigModal, 900, 900)
	tt.Frame()
	if err := tt.Click("保存"); err != nil {
		t.Fatalf("click 保存: %v", err)
	}
	tt.Frame()
	want := i18n.T("简体中文", "请至少选择一个配置进行聚合")
	if a.formError != want {
		t.Fatalf("formError = %q, want %q", a.formError, want)
	}
	if !tt.HasText(want) {
		t.Fatalf("merge validation error did not reach the sheet, visible text: %v", tt.Texts())
	}
}

// TestWalkthroughSettingsProxySummaryFollowsSelection pins P1-8: the named-line
// summary follows the projected selectProxyID signal, not a frozen Peek.
func TestWalkthroughSettingsProxySummaryFollowsSelection(t *testing.T) {
	a := newWalkthroughSettingsApp(t)
	a.settingsCategoryID = "advanced"
	a.userProxies = []model.UserProxy{
		{ID: "p1", Name: "Line A", Type: "HTTP", Host: "1.2.3.4", Port: "8080"},
		{ID: "p2", Name: "Line B", Type: "HTTP", Host: "5.6.7.8", Port: "9090"},
	}
	a.settings.useCustomProxy = true
	a.settings.selectProxyID = "p1"
	tt := newWalkthroughSettingsTester(t, a, false, 1000, 1400)
	tt.Frame()
	if !tt.HasText("http://1.2.3.4:8080") {
		t.Fatalf("proxy summary missing line A, visible text: %v", tt.Texts())
	}
	a.settings.selectProxyID = "p2"
	a.publishUI(changeSettings)
	tt.Frame()
	if !tt.HasText("http://5.6.7.8:9090") {
		t.Fatalf("proxy summary did not follow the new selection, visible text: %v", tt.Texts())
	}
	if tt.HasText("http://1.2.3.4:8080") {
		t.Fatal("proxy summary kept the previous line's address")
	}
}

// TestWalkthroughSettingsLanguagePaneFollowsResolvedLocale pins P1-6: under
// 跟随系统 a live OS locale change must rebuild the translated tree and the
// language rows' highlight/labels, without the stored setting changing.
func TestWalkthroughSettingsLanguagePaneFollowsResolvedLocale(t *testing.T) {
	prevLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevLocale) })
	i18n.SetRuntimeSystemLocale("en-US")

	a := newWalkthroughSettingsApp(t)
	a.settings.language = i18n.FollowSystem
	a.settingsCategoryID = "language"
	tt := newWalkthroughSettingsTester(t, a, false, 1000, 1000)
	tt.Frame()
	enFollow := i18n.TForLang(i18n.LangEn, i18n.FollowSystem)
	if !tt.HasText(enFollow) {
		t.Fatalf("language pane missing %q, visible text: %v", enFollow, tt.Texts())
	}

	i18n.SetRuntimeSystemLocale("ja-JP")
	a.publishUI(changeAppearance)
	tt.Frame()
	jaFollow := i18n.TForLang(i18n.LangJa, i18n.FollowSystem)
	if !tt.HasText(jaFollow) {
		t.Fatalf("language pane did not rebuild for the resolved locale, want %q, visible text: %v", jaFollow, tt.Texts())
	}
	if !tt.HasText(languageDisplayName(i18n.LangJa)) {
		t.Fatalf("follow-system subtitle did not follow the resolved locale, visible text: %v", tt.Texts())
	}
	if tt.HasText(enFollow) {
		t.Fatal("language pane kept the previous resolved language's label")
	}
}

// TestWalkthroughSettingsConfigFormTitles pins P1-11's inverted inWindow gate:
// the in-window fallback sheet shows its inline title, the independent config
// window draws it once in its title bar and not again in the body.
func TestWalkthroughSettingsConfigFormTitles(t *testing.T) {
	title := i18n.TForLang(i18n.LangZhHans, "添加订阅配置")

	t.Run("fallback shows one title", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		a.settings.language = "简体中文"
		a.addModalOpen = true
		a.addTabIndex = 0
		tt := newUITester(t, a.renderAddConfigModal, 900, 900)
		tt.Frame()
		if got := walkthroughTextCount(tt, title); got != 1 {
			t.Fatalf("fallback sheet title count = %d, want 1, visible text: %v", got, tt.Texts())
		}
	})

	t.Run("config window has no duplicate title", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		a.settings.language = "简体中文"
		a.addModalOpen = true
		a.addTabIndex = 0
		tt := newUITester(t, a.configFormWindowView, 900, 900)
		tt.Frame()
		if got := walkthroughTextCount(tt, title); got != 1 {
			t.Fatalf("config window title count = %d, want 1 (title bar only), visible text: %v", got, tt.Texts())
		}
	})
}

// TestWalkthroughSettingsMergeSourceCheckboxFollowsModel pins P1-11: a merge
// selection reseeded by a conflict reload must uncheck the row, so its next
// click selects instead of clearing.
func TestWalkthroughSettingsMergeSourceCheckboxFollowsModel(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	cfg, _ := newLegacyFusionConfig(t, a)
	a.addModalOpen = true
	a.addTabIndex = 3
	tt := newUITester(t, a.renderAddConfigModal, 900, 900)
	tt.Frame()
	rowLabel := fmt.Sprintf("%s（%d 频道）", "Local", 1)
	if err := tt.Click(rowLabel); err != nil {
		t.Fatalf("select merge source: %v", err)
	}
	tt.Frame()
	if len(a.mergeSelectedIDs) != 1 || a.mergeSelectedIDs[0] != cfg.ID {
		t.Fatalf("mergeSelectedIDs = %v, want [%s]", a.mergeSelectedIDs, cfg.ID)
	}
	// Simulate a conflict reload or a switch to another merge config: the app
	// reseeds the selection and bumps the form revision.
	a.mergeSelectedIDs = nil
	a.bumpConfigFormRev()
	tt.Frame()
	if err := tt.Click(rowLabel); err != nil {
		t.Fatalf("reselect merge source: %v", err)
	}
	tt.Frame()
	if len(a.mergeSelectedIDs) != 1 || a.mergeSelectedIDs[0] != cfg.ID {
		t.Fatalf("checkbox stayed checked after an external reseed: mergeSelectedIDs = %v", a.mergeSelectedIDs)
	}
}

// TestWalkthroughSettingsConfigModalStylesAcrossWindows pins P1-11's a9 style
// helpers: the config sheets build their token styles per window, so mounting
// the same modal under a light and then a dark window renders cleanly (a shared
// package-level theme.Style would bind to the first window that evaluated it).
func TestWalkthroughSettingsConfigModalStylesAcrossWindows(t *testing.T) {
	// Outside any window the helpers must stay inert rather than panic.
	if a9PrimaryTextStyle() == (s.Attr{}) || a9RadiusLGStyle() == (s.Attr{}) {
		t.Fatal("a9 style helpers returned the zero attr outside a window")
	}

	for _, appearance := range []string{"浅色", "深色"} {
		t.Run(appearance, func(t *testing.T) {
			a := newAppWithStore(openMemoryStore(t))
			a.settings.language = "简体中文"
			a.settings.appearance = appearance
			a.addModalOpen = true
			a.addTabIndex = 0
			tt := newUITesterWith(t, a.renderAddConfigModal, 900, 900, ui.TesterOptions{ReduceMotion: true})
			tt.Frame()
			if !tt.HasText("订阅地址 *") || !tt.HasText("配置名称") {
				t.Fatalf("%s: config modal text missing, visible text: %v", appearance, tt.Texts())
			}
		})
	}
}

// TestWalkthroughSettingsFallbackConfigDialogLocale pins P1-11's resolved
// locale binding for the fallback subscription form: a live OS locale switch
// while the dialog is open re-renders its labels.
func TestWalkthroughSettingsFallbackConfigDialogLocale(t *testing.T) {
	prevLocale := i18n.RuntimeSystemLocale()
	t.Cleanup(func() { i18n.SetRuntimeSystemLocale(prevLocale) })
	i18n.SetRuntimeSystemLocale("en-US")

	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = i18n.FollowSystem
	a.addModalOpen = true
	a.addTabIndex = 0
	tt := newUITester(t, a.renderAddConfigModal, 900, 900)
	tt.Frame()
	enLabel := i18n.TForLang(i18n.LangEn, "订阅地址 *")
	if !tt.HasText(enLabel) {
		t.Fatalf("fallback config dialog missing %q, visible text: %v", enLabel, tt.Texts())
	}

	i18n.SetRuntimeSystemLocale("ja-JP")
	a.publishUI(changeAppearance)
	tt.Frame()
	jaLabel := i18n.TForLang(i18n.LangJa, "订阅地址 *")
	if !tt.HasText(jaLabel) {
		t.Fatalf("fallback config dialog did not follow the resolved locale, want %q, visible text: %v", jaLabel, tt.Texts())
	}
}

// TestWalkthroughSettingsUpdateCheckErrorRetranslates pins P2-14: the status
// row re-translates the structured update-check failure for the window's
// resolved language instead of freezing the language active at failure time.
func TestWalkthroughSettingsUpdateCheckErrorRetranslates(t *testing.T) {
	a := newWalkthroughSettingsApp(t)
	a.settingsCategoryID = "about"
	a.updateCheckBusy = false
	a.updateCheckErr = updaterErrorText("English", updater.ErrNoStableRelease)
	a.updateCheckExtra().lastErr = updater.ErrNoStableRelease
	tt := newWalkthroughSettingsTester(t, a, false, 1000, 900)
	tt.Frame()
	want := i18n.TForLang(i18n.LangZhHans, "暂无可用的正式版本")
	if !tt.HasText(want) {
		t.Fatalf("update error did not re-translate, want %q, visible text: %v", want, tt.Texts())
	}
	if tt.HasText("No stable release available") {
		t.Fatal("update status row kept the pre-translated English error")
	}
}

// TestWalkthroughSettingsEditChannelBusyDismissGuard pins P2-13: a save in
// flight owns the Edit Channel sheet, matching the Add Channel and LAN sheets.
func TestWalkthroughSettingsEditChannelBusyDismissGuard(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	cfg, ch := newLegacyFusionConfig(t, a)
	a.openEditChannelModal(cfg.ID, ch, false)
	gen := a.editChannelModalGen()
	if !a.beginModalWrite(modalWriteEditChannel, gen) {
		t.Fatal("could not claim the edit-channel write slot")
	}
	a.publishUI(changeModal)
	tt := newUITester(t, a.renderEditChannelModal, 900, 900)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !a.editChModalOpen {
		t.Fatal("Escape dismissed the Edit Channel sheet while a save was in flight")
	}
	a.endModalWrite(modalWriteEditChannel, gen)
	a.publishUI(changeModal)
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.editChModalOpen {
		t.Fatal("Escape did not dismiss the Edit Channel sheet after the save finished")
	}
}

// TestWalkthroughSettingsResetClearsEPGDraft pins P1-9: Reset All (and a
// settings backup restore) bump a real draft reset epoch, so an invalid
// uncommitted EPG draft is cleared even when the committed URL already equals
// the default.
func TestWalkthroughSettingsResetClearsEPGDraft(t *testing.T) {
	a := newWalkthroughSettingsApp(t)
	a.settingsCategoryID = "epg"
	tt := newWalkthroughSettingsTester(t, a, false, 1000, 1300)
	tt.Frame()
	// Click the field to place the caret; Focus() cannot target it because the
	// Field label node comes first in tree order. A backslash is rejected
	// wherever it lands, unlike appended text that can stay a valid URL.
	if err := tt.Click("默认 EPG 地址"); err != nil {
		t.Fatalf("click EPG input: %v", err)
	}
	tt.Type("\\")
	tt.Frame()
	invalid := i18n.T("简体中文", "请输入有效的 http:// 或 https:// 地址")
	if !tt.HasText(invalid) {
		t.Fatalf("invalid EPG draft did not show its error, visible text: %v", tt.Texts())
	}
	// Reset All calls resetSettingsEPGURLDrafts before publishing. The committed
	// URLs stay at their defaults here, so only the reset epoch can clear the draft.
	a.resetSettingsEPGURLDrafts()
	a.publishUI(changeSettings)
	tt.Frame()
	if tt.HasText(invalid) {
		t.Fatalf("reset did not clear the invalid EPG draft, visible text: %v", tt.Texts())
	}
}

// TestWalkthroughSettingsDynamicStylesStayInsideWindow pins P0-1: the config
// sheets must not evaluate lobeTokens() (ui.Current()) from a style Dynamic.
// Async conflict/error callbacks evaluate those bindings outside any window,
// where that read panics. Building a theme.Style binding outside a window stays
// inert instead, which the static scan below enforces for the owned files.
func TestWalkthroughSettingsDynamicStylesStayInsideWindow(t *testing.T) {
	// Constructing a theme.Style attr outside a window must not panic and must
	// not latch a window: that is the safe replacement the sheets now use.
	if attr := theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }); attr == (s.Attr{}) {
		t.Fatal("theme.Style returned the zero attr outside a window")
	}
	for _, path := range []string{"config_modals.go", "settings_page.go", "updater_ui.go"} {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if bytes.Contains(src, []byte("lobeTokens()")) {
			t.Fatalf("%s still evaluates lobeTokens() in a dynamic style; async callbacks would panic outside a window", path)
		}
	}
}
