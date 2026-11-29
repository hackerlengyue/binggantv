package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/preview"
	"kankan/internal/store"
	"kankan/internal/subtitle"
)

// TestRound58SettingsASRCatalogRevRefreshesWithoutTTL proves a finished download (or a
// deletion) reaches every Settings window on its next frame: the catalog revision bypasses
// the probe TTL instead of leaving a stale model list for five seconds (Agy #2 P0-7).
func TestRound58SettingsASRCatalogRevRefreshesWithoutTTL(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)

	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "ai"
	a.settingsSubSheet = "asr"

	origTTL := settingsProbeTTL
	t.Cleanup(func() { settingsProbeTTL = origTTL })
	settingsProbeTTL = time.Hour

	exactTexts := func(v *ui.Tester, want string) int {
		n := 0
		for _, txt := range v.Texts() {
			if txt == want {
				n++
			}
		}
		return n
	}

	v := ui.NewTester(a.settingsWindowView, 840, 800)
	v.Frame()
	if got := exactTexts(v, "已安装"); got != 0 {
		t.Fatalf("expected no installed model tag before download, got %d; texts=%q", got, v.Texts())
	}

	// Seed the verified mandarin fixture, then advance the catalog revision the same way a
	// finished download does. The TTL is an hour away, so only the revision can show it.
	mandarinDir := filepath.Join(dir, "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30")
	if err := os.MkdirAll(mandarinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mandarinDir, "tokens.txt"), []byte("a 0\nb 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mandarinDir, "model.int8.onnx"), bytes.Repeat([]byte("w"), 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	asrCatalogRev.Add(1)
	v.Frame()

	if got := exactTexts(v, "已安装"); got < 1 {
		t.Fatalf("expected the ASR sheet to show 已安装 after the catalog revision, got %d; texts=%q", got, v.Texts())
	}
	if exactTexts(v, "删除") < 1 {
		t.Fatalf("expected a 删除 action for the newly installed model; texts=%q", v.Texts())
	}
	if !v.HasText("已安装 1 / 8 个本地模型") {
		t.Fatalf("expected the AI summary to count the new model, texts=%q", v.Texts())
	}
}

func newRound58SettingsApp(t *testing.T) *app {
	t.Helper()
	a := newAppWithStore(openMemoryStore(t))
	// Pin the language so the assertions do not depend on the host locale.
	a.settings.language = "简体中文"
	t.Cleanup(func() { a.shutdown() })
	return a
}

// TestRound58SettingsDLNAToggleDrivesReceiverState proves the DLNA switch acts on the
// click itself instead of a Changed() reading of a stale local snapshot: one click starts
// the receiver, an idle frame leaves it alone, and the next click stops it (Agy #2 P0-1).
func TestRound58SettingsDLNAToggleDrivesReceiverState(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.dlnaRecv = &dlna.Receiver{FriendlyName: "round58-settings", DisableSSDP: true}
	t.Cleanup(a.stopDLNAReceiver)
	a.settingsCategoryID = "advanced"

	v := ui.NewTester(a.settingsWindowView, 840, 1500)
	v.Frame()
	if a.dlnaRecvRunning {
		t.Fatal("DLNA receiver should start stopped")
	}

	if err := v.Click("开启本机投屏接收"); err != nil {
		t.Fatalf("click DLNA switch on: %v (texts=%q)", err, v.Texts())
	}
	v.Frame()
	if !a.dlnaRecvRunning {
		t.Fatalf("expected receiver running after switching on, err=%q", a.dlnaRecvErr)
	}
	if !v.HasText("监听 ") {
		t.Fatalf("expected listening address tag, texts=%q", v.Texts())
	}

	// The switch must not re-fire while untouched: a stale Changed() local used to flip it.
	v.Frame()
	if !a.dlnaRecvRunning {
		t.Fatal("receiver stopped on a frame without a click")
	}

	if err := v.Click("开启本机投屏接收"); err != nil {
		t.Fatalf("click DLNA switch off: %v", err)
	}
	v.Frame()
	if a.dlnaRecvRunning {
		t.Fatal("expected receiver stopped after switching off")
	}
}

// TestRound58SettingsLanguageSelectorListsAllOptionsAndTranslates covers the follow-system
// entry plus all 13 APTV languages, and that picking English re-renders the Settings shell
// through the i18n dictionaries while the picker itself keeps untranslated values.
func TestRound58SettingsLanguageSelectorListsAllOptionsAndTranslates(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "language"

	v := ui.NewTester(a.settingsWindowView, 900, 1300)
	v.Frame()

	langs := []string{
		"跟随系统", "简体中文", "繁體中文", "繁體中文（香港）",
		"English", "日本語", "Deutsch", "Español", "Português", "Русский",
		"العربية", "ไทย", "Türkçe", "Tiếng Việt",
	}
	for _, lang := range langs {
		if !v.HasText(lang) {
			t.Fatalf("language picker missing %q; texts=%q", lang, v.Texts())
		}
	}

	if err := v.Click("English"); err != nil {
		t.Fatalf("select English: %v", err)
	}
	v.Frame()
	if a.settings.language != "English" {
		t.Fatalf("settings.language = %q, want English", a.settings.language)
	}
	if want := i18n.T("English", "设置"); !v.HasText(want) {
		t.Fatalf("English rail should show %q, texts=%q", want, v.Texts())
	}
	if want := i18n.T("English", "语言"); !v.HasText(want) {
		t.Fatalf("English pane title should show %q, texts=%q", want, v.Texts())
	}

	// The picker values stay untranslated, so switching back works from the English UI.
	if err := v.Click("简体中文"); err != nil {
		t.Fatalf("switch back to 简体中文: %v", err)
	}
	v.Frame()
	if a.settings.language != "简体中文" {
		t.Fatalf("settings.language = %q, want 简体中文", a.settings.language)
	}
}

// TestRound58SettingsStartupAutoPlaySource covers the 启动时自动播放 switch and the
// 启动播放来源 selector that only appears while it is on (APTV Ch. 13.1).
func TestRound58SettingsStartupAutoPlaySource(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "general"
	a.settings.playOnLaunch = false
	a.settings.launchPlaySource = "recently"

	v := ui.NewTester(a.settingsWindowView, 900, 1100)
	v.Frame()
	if v.HasText("启动播放来源") {
		t.Fatal("launch source row should stay hidden while auto-play is off")
	}

	if err := v.Click("启动时自动播放"); err != nil {
		t.Fatalf("enable 启动时自动播放: %v", err)
	}
	v.Frame()
	if !a.settings.playOnLaunch {
		t.Fatal("playOnLaunch stayed false after clicking the switch")
	}
	if !v.HasText("启动播放来源") {
		t.Fatalf("launch source row missing while auto-play is on, texts=%q", v.Texts())
	}

	if err := v.Click("最近播放"); err != nil {
		t.Fatalf("open launch source select: %v", err)
	}
	v.Frame()
	if err := v.Click("当前配置"); err != nil {
		t.Fatalf("choose 当前配置 as launch source: %v (texts=%q)", err, v.Texts())
	}
	v.Frame()
	if a.settings.launchPlaySource != "config" {
		t.Fatalf("launchPlaySource = %q, want config", a.settings.launchPlaySource)
	}

	// Switching auto-play off keeps the saved source for the next launch.
	if err := v.Click("启动时自动播放"); err != nil {
		t.Fatalf("disable 启动时自动播放: %v", err)
	}
	v.Frame()
	if a.settings.playOnLaunch {
		t.Fatal("playOnLaunch stayed true after switching off")
	}
	if a.settings.launchPlaySource != "config" {
		t.Fatalf("launchPlaySource reset to %q while hiding the row", a.settings.launchPlaySource)
	}
}

// TestRound58SettingsSubtitleModeAndPunctuationLiveSync covers the 字幕显示模式 selector,
// the 标点恢复 switch, and that either change restarts the live caption pipeline instead
// of waiting for the next session (Codex #2 P0-5).
func TestRound58SettingsSubtitleModeAndPunctuationLiveSync(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "ai"
	a.settings.subDisplayMode = "平滑模式"
	a.settings.enableSubPunctuation = true

	v := ui.NewTester(a.settingsWindowView, 900, 1200)
	v.Frame()
	if !v.HasText("字幕显示模式") || !v.HasText("标点恢复") {
		t.Fatalf("AI pane missing subtitle mode / punctuation rows, texts=%q", v.Texts())
	}

	if err := v.Click("平滑模式"); err != nil {
		t.Fatalf("open 字幕显示模式 select: %v", err)
	}
	v.Frame()
	if err := v.Click("实时模式"); err != nil {
		t.Fatalf("choose 实时模式: %v (texts=%q)", err, v.Texts())
	}
	v.Frame()
	if a.settings.subDisplayMode != "实时模式" {
		t.Fatalf("subDisplayMode = %q, want 实时模式", a.settings.subDisplayMode)
	}

	// Turning punctuation off must cancel the in-flight capture and translation.
	cancelled := false
	a.player.subASRCancel = func() { cancelled = true }
	a.player.subSession = &subtitle.LiveASRSession{}
	transGen := a.player.subTransGen

	if err := v.Click("切换标点恢复"); err != nil {
		t.Fatalf("toggle 标点恢复 off: %v", err)
	}
	v.Frame()
	if a.settings.enableSubPunctuation {
		t.Fatal("enableSubPunctuation stayed true after switching off")
	}
	if !cancelled || a.player.subSession != nil {
		t.Fatalf("live ASR not stopped on punctuation change: cancelled=%v subSession=%v", cancelled, a.player.subSession)
	}
	if a.player.subTransGen == transGen {
		t.Fatal("expected in-flight subtitle translation to be cancelled")
	}
}

// TestRound58SettingsSubtitleStyleFullscreenSizesAndFloatReset covers the substyle sheet's
// fullscreen size rows, the 44pt-capped preview note, the float position reset, and that
// 恢复默认样式 also restores the fullscreen sizes.
func TestRound58SettingsSubtitleStyleFullscreenSizesAndFloatReset(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "ai"
	a.settingsSubSheet = "substyle"
	a.settings.subMainFontSize = 60
	a.settings.subOrigFontSize = 50
	a.settings.subFloatCenterX = 0.1
	a.settings.subFloatCenterY = 0.1
	a.settings.subFloatFullCenterX = 0.1
	a.settings.subFloatFullCenterY = 0.1

	v := ui.NewTester(a.settingsWindowView, 900, 900)
	v.Frame()
	if !v.HasText("预览字号上限") {
		t.Fatalf("expected the capped-preview note, texts=%q", v.Texts())
	}
	if !v.HasText("全屏主字号") || !v.HasText("全屏原文字号") {
		t.Fatalf("fullscreen size rows missing, texts=%q", v.Texts())
	}
	// The preview clamps its own type only for the frame; the setting must survive it.
	if a.settings.subMainFontSize != 60 || a.settings.subOrigFontSize != 50 {
		t.Fatalf("preview clamp leaked into settings: main=%v orig=%v", a.settings.subMainFontSize, a.settings.subOrigFontSize)
	}

	if err := v.Click("重置浮动字幕位置"); err != nil {
		t.Fatalf("reset floating subtitle position: %v", err)
	}
	v.Frame()
	def := defaultUISettings()
	if a.settings.subFloatCenterX != def.subFloatCenterX || a.settings.subFloatCenterY != def.subFloatCenterY ||
		a.settings.subFloatFullCenterX != def.subFloatFullCenterX || a.settings.subFloatFullCenterY != def.subFloatFullCenterY {
		t.Fatalf("float centers not reset: %.2f/%.2f full %.2f/%.2f",
			a.settings.subFloatCenterX, a.settings.subFloatCenterY,
			a.settings.subFloatFullCenterX, a.settings.subFloatFullCenterY)
	}

	a.settings.subMainFontSizeFullscreen = 120
	a.settings.subOrigFontSizeFullscreen = 110
	if err := v.Click("恢复默认样式"); err != nil {
		t.Fatalf("restore default subtitle style: %v", err)
	}
	v.Frame()
	if a.settings.subMainFontSizeFullscreen != def.subMainFontSizeFullscreen ||
		a.settings.subOrigFontSizeFullscreen != def.subOrigFontSizeFullscreen {
		t.Fatalf("恢复默认样式 left fullscreen sizes at %.0f/%.0f, want %.0f/%.0f",
			a.settings.subMainFontSizeFullscreen, a.settings.subOrigFontSizeFullscreen,
			def.subMainFontSizeFullscreen, def.subOrigFontSizeFullscreen)
	}
}

// TestRound58SettingsLabEntriesAndAboutModals covers the split-window and sniffer-browser
// entries on the Lab page, plus the About page's 更新日志 and 常见问题 sheets.
func TestRound58SettingsLabEntriesAndAboutModals(t *testing.T) {
	a := newRound58SettingsApp(t)
	splitOpens, browserOpens := 0, 0
	a.dispatchMu.Lock()
	a.openSplitFn = func() { splitOpens++ }
	a.openBrowserFn = func() { browserOpens++ }
	a.dispatchMu.Unlock()

	a.settingsCategoryID = "lab"
	v := ui.NewTester(a.settingsWindowView, 900, 1200)
	v.Frame()
	if !v.HasText("分屏默认布局") {
		t.Fatalf("Lab page missing 分屏默认布局, texts=%q", v.Texts())
	}
	if err := v.Click("打开多屏分屏"); err != nil {
		t.Fatalf("open split window from Lab: %v", err)
	}
	v.Frame()
	if splitOpens != 1 {
		t.Fatalf("split window opener called %d times, want 1", splitOpens)
	}
	if err := v.Click("打开内置嗅探浏览器"); err != nil {
		t.Fatalf("open sniffer browser from Lab: %v", err)
	}
	v.Frame()
	if browserOpens != 1 {
		t.Fatalf("browser opener called %d times, want 1", browserOpens)
	}

	a.settingsCategoryID = "about"
	v.Frame()
	if err := v.Click("更新日志"); err != nil {
		t.Fatalf("open update log: %v", err)
	}
	v.Frame()
	if !a.updateLogModalOpen || !v.HasText("kankan 0.1.0") {
		t.Fatalf("update log sheet not shown: open=%v texts=%q", a.updateLogModalOpen, v.Texts())
	}
	if err := v.Click("完成"); err != nil {
		t.Fatalf("close update log: %v", err)
	}
	v.Frame()
	if a.updateLogModalOpen {
		t.Fatal("update log sheet stayed open after 完成")
	}

	if err := v.Click("常见问题 (FAQ)"); err != nil {
		t.Fatalf("open FAQ: %v", err)
	}
	v.Frame()
	if !a.faqModalOpen || !v.HasText("EPG 节目单为空？") {
		t.Fatalf("FAQ sheet not shown: open=%v texts=%q", a.faqModalOpen, v.Texts())
	}
	if err := v.Click("完成"); err != nil {
		t.Fatalf("close FAQ: %v", err)
	}
	v.Frame()
	if a.faqModalOpen {
		t.Fatal("FAQ sheet stayed open after 完成")
	}
}

// TestRound58SettingsDangerousToggleConfirm covers 反交错 / 帧率翻倍 / HomePod 模式 during
// active playback: each asks first and stays off until 确认开启 commits it, 取消 drops
// the request, and 帧率翻倍 also stays disabled until 反交错 is on.
func TestRound58SettingsDangerousToggleConfirm(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "advanced"
	a.player.sessionActive = true
	a.settings.autoDeinterlace = false
	a.settings.deinterlaceDoubleRate = false
	a.settings.homePodMode = false

	v := ui.NewTester(a.settingsWindowView, 840, 1500)
	v.Frame()

	// 帧率翻倍 is gated on 反交错.
	if v.HasText("需先开启反交错；输出倍帧 50/60fps 并显著升高 CPU 占用") == false {
		t.Fatalf("dependency hint missing, texts=%q", v.Texts())
	}
	if err := v.Click("切换帧率翻倍"); err == nil {
		v.Frame()
		if a.settings.deinterlaceDoubleRate || a.dangerConfirmKind != "" {
			t.Fatalf("帧率翻倍 toggled while 反交错 is off: on=%v kind=%q", a.settings.deinterlaceDoubleRate, a.dangerConfirmKind)
		}
	}

	// Clicking 反交错 during playback only queues the confirmation: the setting
	// never takes the unsafe value before the user answers (Codex sign-off P1).
	if err := v.Click("切换反交错"); err != nil {
		t.Fatalf("toggle 反交错 on: %v", err)
	}
	v.Frame()
	if a.settings.autoDeinterlace || a.dangerConfirmKind != "deinterlace" {
		t.Fatalf("expected guarded 反交错 request: on=%v kind=%q", a.settings.autoDeinterlace, a.dangerConfirmKind)
	}
	if !v.HasText("开启反交错？") {
		t.Fatalf("missing 反交错 confirmation dialog, texts=%q", v.Texts())
	}
	if err := v.Click("取消"); err != nil {
		t.Fatalf("cancel 反交错: %v", err)
	}
	v.Frame()
	if a.settings.autoDeinterlace || a.dangerConfirmKind != "" {
		t.Fatalf("cancel left 反交错 pending: on=%v kind=%q", a.settings.autoDeinterlace, a.dangerConfirmKind)
	}

	// Confirming commits it, then 帧率翻倍 becomes available and asks in turn.
	if err := v.Click("切换反交错"); err != nil {
		t.Fatalf("toggle 反交错 on again: %v", err)
	}
	v.Frame()
	if err := v.Click("确认开启"); err != nil {
		t.Fatalf("confirm 反交错: %v", err)
	}
	v.Frame()
	if !a.settings.autoDeinterlace || a.dangerConfirmKind != "" {
		t.Fatalf("confirm did not commit 反交错: on=%v kind=%q", a.settings.autoDeinterlace, a.dangerConfirmKind)
	}

	if err := v.Click("切换帧率翻倍"); err != nil {
		t.Fatalf("toggle 帧率翻倍 on: %v", err)
	}
	v.Frame()
	if a.settings.deinterlaceDoubleRate || a.dangerConfirmKind != "doubleRate" {
		t.Fatalf("expected guarded 帧率翻倍 request: on=%v kind=%q", a.settings.deinterlaceDoubleRate, a.dangerConfirmKind)
	}
	if err := v.Click("确认开启"); err != nil {
		t.Fatalf("confirm 帧率翻倍: %v", err)
	}
	v.Frame()
	if !a.settings.deinterlaceDoubleRate || a.dangerConfirmKind != "" {
		t.Fatalf("confirm did not commit 帧率翻倍: on=%v kind=%q", a.settings.deinterlaceDoubleRate, a.dangerConfirmKind)
	}

	// HomePod 模式 lives on the Lab page and asks too; 取消 drops the request.
	a.settingsCategoryID = "lab"
	v.Frame()
	if err := v.Click("切换 HomePod 模式"); err != nil {
		t.Fatalf("toggle HomePod mode: %v", err)
	}
	v.Frame()
	if a.settings.homePodMode || a.dangerConfirmKind != "homePod" {
		t.Fatalf("expected guarded HomePod request: on=%v kind=%q", a.settings.homePodMode, a.dangerConfirmKind)
	}
	if err := v.Click("取消"); err != nil {
		t.Fatalf("cancel HomePod: %v", err)
	}
	v.Frame()
	if a.settings.homePodMode || a.dangerConfirmKind != "" {
		t.Fatalf("cancel left HomePod pending: on=%v kind=%q", a.settings.homePodMode, a.dangerConfirmKind)
	}
}

// TestRound58SettingsResetStopsSubtitlePipelines proves 恢复所有设置 tears down a live ASR
// capture and every generation counter instead of leaving stale work running
// (Codex #2 P0-5).
func TestRound58SettingsResetStopsSubtitlePipelines(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "general"
	cancelled := false
	a.player.subASRCancel = func() { cancelled = true }
	a.player.subSession = &subtitle.LiveASRSession{}
	subGen := a.player.subGen
	transGen := a.player.subTransGen

	v := ui.NewTester(a.settingsWindowView, 900, 900)
	v.Frame()
	if err := v.Click("恢复所有设置"); err != nil {
		t.Fatalf("open reset confirmation: %v", err)
	}
	v.Frame()
	if !a.resetConfirmOpen {
		t.Fatal("reset confirmation did not open")
	}
	if err := v.Click("恢复默认"); err != nil {
		t.Fatalf("confirm reset: %v", err)
	}
	v.Frame()

	if !cancelled || a.player.subSession != nil {
		t.Fatalf("reset left the live ASR capture running: cancelled=%v subSession=%v", cancelled, a.player.subSession)
	}
	if a.player.subGen <= subGen || a.player.subTransGen <= transGen {
		t.Fatalf("reset did not advance pipeline generations: subGen %d->%d transGen %d->%d",
			subGen, a.player.subGen, transGen, a.player.subTransGen)
	}
	if a.settings.playOnLaunch || a.settings.launchPlaySource != "recently" {
		t.Fatalf("reset did not restore startup defaults: on=%v source=%q",
			a.settings.playOnLaunch, a.settings.launchPlaySource)
	}
}

// TestRound58SettingsNarrowWindowKeepsPanesAndSheetsUsable renders every pane and every
// sheet at the Settings minimum size (700x520): none may panic or push its primary action
// off screen after the sheet-width clamp (Agy #2 P2-4).
func TestRound58SettingsNarrowWindowKeepsPanesAndSheetsUsable(t *testing.T) {
	a := newRound58SettingsApp(t)
	v := ui.NewTester(a.settingsWindowView, 700, 520)

	panes := []struct {
		id    string
		group string
	}{
		{"general", "数据备份与恢复"},
		{"language", "界面语言"},
		{"cache", "缓存管理"},
		{"video", "播放器设置"},
		{"channel", "频道列表显示"},
		{"epg", "节目单配置"},
		{"advanced", "解码"},
		{"ai", "AI 字幕"},
		{"lab", "多画面分屏"},
		{"about", "关于 kankan"},
	}
	for _, pane := range panes {
		a.settingsCategoryID = pane.id
		v.Frame()
		if !v.HasText(pane.group) {
			t.Fatalf("pane %q at 700x520 missing %q; texts=%q", pane.id, pane.group, v.Texts())
		}
	}

	onScreen := func(label string) {
		t.Helper()
		r, ok := v.Find(label)
		if !ok {
			t.Fatalf("%q not found at 700x520; texts=%q", label, v.Texts())
		}
		if r.X < 0 || r.Y < 0 || r.X+r.W > 700 || r.Y+r.H > 520 {
			t.Fatalf("%q clipped at 700x520: %+v", label, r)
		}
	}
	for _, sheet := range []struct{ id, close string }{
		{"tabbar", "完成"},
		{"asr", "完成"},
		{"substyle", "完成"},
		{"translator", "完成"},
		{"proxy", "取消"},
	} {
		a.settingsSubSheet = sheet.id
		v.Frame()
		onScreen(sheet.close)
	}
}

// TestRound58SettingsDangerousToggleCancelLeavesDiskUntouched proves a guarded
// switch during live playback is only a request: 取消 leaves it off in memory,
// on disk and in the live HomePod engine with no playback restart, while
// 确认开启 commits, persists and restarts (Codex UI sign-off P1).
func TestRound58SettingsDangerousToggleCancelLeavesDiskUntouched(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.player.sessionActive = true
	a.player.channel = model.Channel{
		model.KeyName: "round58-guarded",
		model.KeyURL:  "http://127.0.0.1/live.m3u8",
	}
	a.settings.autoDeinterlace = false
	a.settings.deinterlaceDoubleRate = false
	a.settings.homePodMode = false
	if err := a.persistUIState(); err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	restarts := 0
	prevRestart := settingsHomePodRestart
	settingsHomePodRestart = func(*app) { restarts++ }
	t.Cleanup(func() { settingsHomePodRestart = prevRestart })

	disk := func() persistedSettingsDTO {
		t.Helper()
		raw, ok, err := a.store.GetSetting(kvKeyUIState)
		if err != nil || !ok {
			t.Fatalf("read ui state: ok=%v err=%v", ok, err)
		}
		var dto persistedSettingsDTO
		if err := json.Unmarshal([]byte(raw), &dto); err != nil {
			t.Fatalf("decode ui state: %v", err)
		}
		return dto
	}

	a.settingsCategoryID = "advanced"
	v := ui.NewTester(a.settingsWindowView, 840, 1500)
	v.Frame()

	// 反交错: the click only queues the confirmation.
	if err := v.Click("切换反交错"); err != nil {
		t.Fatalf("toggle 反交错 on: %v", err)
	}
	v.Frame()
	if a.settings.autoDeinterlace || a.dangerConfirmKind != "deinterlace" {
		t.Fatalf("反交错 applied before confirmation: on=%v kind=%q", a.settings.autoDeinterlace, a.dangerConfirmKind)
	}
	if disk().AutoDeinterlace {
		t.Fatal("pending 反交错 reached SQLite")
	}
	if err := v.Click("取消"); err != nil {
		t.Fatalf("cancel 反交错: %v", err)
	}
	v.Frame()
	if a.settings.autoDeinterlace || a.dangerConfirmKind != "" {
		t.Fatalf("cancel left 反交错 pending: on=%v kind=%q", a.settings.autoDeinterlace, a.dangerConfirmKind)
	}
	if disk().AutoDeinterlace {
		t.Fatal("cancelled 反交错 is true on disk")
	}

	// Confirming persists it.
	if err := v.Click("切换反交错"); err != nil {
		t.Fatalf("toggle 反交错 on again: %v", err)
	}
	v.Frame()
	if err := v.Click("确认开启"); err != nil {
		t.Fatalf("confirm 反交错: %v", err)
	}
	v.Frame()
	if !a.settings.autoDeinterlace || a.dangerConfirmKind != "" {
		t.Fatalf("confirm did not commit 反交错: on=%v kind=%q", a.settings.autoDeinterlace, a.dangerConfirmKind)
	}
	if !disk().AutoDeinterlace {
		t.Fatal("confirmed 反交错 was not persisted")
	}

	// 帧率翻倍 follows the same request, then commit.
	if err := v.Click("切换帧率翻倍"); err != nil {
		t.Fatalf("toggle 帧率翻倍 on: %v", err)
	}
	v.Frame()
	if a.settings.deinterlaceDoubleRate || a.dangerConfirmKind != "doubleRate" {
		t.Fatalf("帧率翻倍 applied before confirmation: on=%v kind=%q", a.settings.deinterlaceDoubleRate, a.dangerConfirmKind)
	}
	if disk().DeinterlaceDoubleRate {
		t.Fatal("pending 帧率翻倍 reached SQLite")
	}
	if err := v.Click("取消"); err != nil {
		t.Fatalf("cancel 帧率翻倍: %v", err)
	}
	v.Frame()
	if a.settings.deinterlaceDoubleRate || a.dangerConfirmKind != "" {
		t.Fatalf("cancel left 帧率翻倍 pending: on=%v kind=%q", a.settings.deinterlaceDoubleRate, a.dangerConfirmKind)
	}
	if disk().DeinterlaceDoubleRate {
		t.Fatal("cancelled 帧率翻倍 is true on disk")
	}
	if err := v.Click("切换帧率翻倍"); err != nil {
		t.Fatalf("toggle 帧率翻倍 on again: %v", err)
	}
	v.Frame()
	if err := v.Click("确认开启"); err != nil {
		t.Fatalf("confirm 帧率翻倍: %v", err)
	}
	v.Frame()
	if !a.settings.deinterlaceDoubleRate || !disk().DeinterlaceDoubleRate {
		t.Fatal("confirmed 帧率翻倍 was not committed and persisted")
	}

	// HomePod 模式: cancelling must not persist it or restart the stream.
	a.settingsCategoryID = "lab"
	v.Frame()
	if err := v.Click("切换 HomePod 模式"); err != nil {
		t.Fatalf("toggle HomePod mode: %v", err)
	}
	v.Frame()
	if a.settings.homePodMode || a.dangerConfirmKind != "homePod" {
		t.Fatalf("HomePod applied before confirmation: on=%v kind=%q", a.settings.homePodMode, a.dangerConfirmKind)
	}
	if disk().HomePodMode {
		t.Fatal("pending HomePod mode reached SQLite")
	}
	if restarts != 0 {
		t.Fatalf("pending HomePod mode restarted playback %d times", restarts)
	}
	if err := v.Click("取消"); err != nil {
		t.Fatalf("cancel HomePod: %v", err)
	}
	v.Frame()
	if a.settings.homePodMode || a.dangerConfirmKind != "" {
		t.Fatalf("cancel left HomePod pending: on=%v kind=%q", a.settings.homePodMode, a.dangerConfirmKind)
	}
	if disk().HomePodMode {
		t.Fatal("cancelled HomePod mode is true on disk")
	}
	if restarts != 0 {
		t.Fatalf("cancelled HomePod mode restarted playback %d times", restarts)
	}

	// Confirming applies, persists and restarts the single stream.
	if err := v.Click("切换 HomePod 模式"); err != nil {
		t.Fatalf("toggle HomePod mode again: %v", err)
	}
	v.Frame()
	if err := v.Click("确认开启"); err != nil {
		t.Fatalf("confirm HomePod mode: %v", err)
	}
	v.Frame()
	if !a.settings.homePodMode || a.dangerConfirmKind != "" {
		t.Fatalf("confirm did not commit HomePod: on=%v kind=%q", a.settings.homePodMode, a.dangerConfirmKind)
	}
	if !disk().HomePodMode {
		t.Fatal("confirmed HomePod mode was not persisted")
	}
	if restarts != 1 {
		t.Fatalf("confirmed HomePod mode restarted playback %d times, want 1", restarts)
	}
}

// TestRound58SettingsDangerousToggleAppliesWithoutPlayback proves the danger confirmation is
// unconditional: APTV Ch. 1.5 warns before enabling even while idle, so the switch stays off
// until 确认开启, and only then applies and persists the new value.
func TestRound58SettingsDangerousToggleAppliesWithoutPlayback(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.player.sessionActive = false
	a.settings.homePodMode = false
	a.settingsCategoryID = "lab"

	v := ui.NewTester(a.settingsWindowView, 840, 1200)
	v.Frame()
	if err := v.Click("切换 HomePod 模式"); err != nil {
		t.Fatalf("toggle HomePod mode: %v", err)
	}
	v.Frame()
	if a.settings.homePodMode || a.dangerConfirmKind != "homePod" {
		t.Fatalf("idle HomePod toggle bypassed the warning: on=%v kind=%q", a.settings.homePodMode, a.dangerConfirmKind)
	}
	if !v.HasText("开启 HomePod 模式？") {
		t.Fatalf("missing idle HomePod confirmation, texts=%q", v.Texts())
	}
	if err := v.Click("确认开启"); err != nil {
		t.Fatalf("confirm idle HomePod: %v", err)
	}
	v.Frame()
	if !a.settings.homePodMode || a.dangerConfirmKind != "" {
		t.Fatalf("confirmed idle HomePod did not apply: on=%v kind=%q", a.settings.homePodMode, a.dangerConfirmKind)
	}
	raw, ok, err := a.store.GetSetting(kvKeyUIState)
	if err != nil || !ok {
		t.Fatalf("read ui state: ok=%v err=%v", ok, err)
	}
	var dto persistedSettingsDTO
	if err := json.Unmarshal([]byte(raw), &dto); err != nil {
		t.Fatalf("decode ui state: %v", err)
	}
	if !dto.HomePodMode {
		t.Fatal("confirmed idle HomePod toggle was not persisted")
	}
}

// TestRound58SettingsBackupPickersAttachToSettingsWindow proves the export and
// restore sheets attach to the Settings window they belong to, falling back to
// Main only when no Settings window is open (Codex UI sign-off P1).
func TestRound58SettingsBackupPickersAttachToSettingsWindow(t *testing.T) {
	a := newRound58SettingsApp(t)
	mainWin, settingsWin := &mygo.Window{}, &mygo.Window{}

	prevSave, prevOpen := backupSaveDialog, backupOpenDialog
	t.Cleanup(func() { backupSaveDialog, backupOpenDialog = prevSave, prevOpen })
	saveParents := make(chan *mygo.Window, 4)
	backupSaveDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		saveParents <- opts.Parent
		return "", nil // cancelled
	}
	openParents := make(chan *mygo.Window, 4)
	backupOpenDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
		openParents <- opts.Parent
		return nil, nil // cancelled
	}

	// The pickers run off the UI thread; route everything they dispatch back to
	// the test goroutine so app state is read and written from one goroutine.
	dispatches := make(chan func(), 8)
	a.dispatchMu.Lock()
	a.mainWinFn = func() *mygo.Window { return mainWin }
	a.settingsWinFn = func() *mygo.Window { return settingsWin }
	a.dispatchFn = func(fn func()) { dispatches <- fn }
	a.dispatchMu.Unlock()
	t.Cleanup(func() {
		a.dispatchMu.Lock()
		a.mainWinFn, a.settingsWinFn, a.dispatchFn = nil, nil, nil
		a.dispatchMu.Unlock()
	})

	finishPicker := func(what string) {
		t.Helper()
		select {
		case fn := <-dispatches:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatalf("%s picker never finished", what)
		}
	}
	waitParent := func(ch <-chan *mygo.Window, what string, want *mygo.Window) {
		t.Helper()
		select {
		case parent := <-ch:
			if parent != want {
				t.Fatalf("%s sheet parent = %p, want %p", what, parent, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s picker never opened", what)
		}
	}

	a.exportBackupDialogAsync()
	waitParent(saveParents, "export", settingsWin)
	finishPicker("export")

	a.importBackupDialogAsync(store.BackupRestoreMerge)
	waitParent(openParents, "restore", settingsWin)
	finishPicker("restore")

	// No Settings window open: settingsWindow falls back to the Main window.
	a.dispatchMu.Lock()
	a.settingsWinFn = nil
	a.dispatchMu.Unlock()

	a.exportBackupDialogAsync()
	waitParent(saveParents, "fallback export", mainWin)
	finishPicker("fallback export")

	a.importBackupDialogAsync(store.BackupRestoreReplace)
	waitParent(openParents, "fallback restore", mainWin)
	finishPicker("fallback restore")
}

// TestRound58SettingsClosedAlertAppliesNoKey proves the Settings confirmation
// helper never gives its key to a closed alert. A closed lobeModalKeyed builds no
// element, so c.Key would stay pending and land on the next unkeyed widget: the
// probe's keyed twin would then share that key, which the strict Tester reports as
// a panic (Codex UI sign-off P2).
func TestRound58SettingsClosedAlertAppliesNoKey(t *testing.T) {
	for _, key := range []string{
		"alert-reset-settings",
		"alert-backup-replace",
		"alert-asr-delete",
		"alert-danger-deinterlace",
		"alert-delete-uproxy",
	} {
		var open bool
		chosen := 0
		var leakProbe, keyProbe, cancelProbe, confirmProbe bool
		view := func(c *ui.Context) {
			chosen = settingsAlertDialog(c, key, &open, "标题", "内容", "确认", "取消")
			// The unkeyed control takes whatever key is still pending...
			ui.SwitchBase(c, &leakProbe).Label("closed alert leak probe")
			// ...and a control given one of the alert's keys collides with it.
			ui.SwitchBase(c.Key(key), &keyProbe).Label("closed alert key probe")
			ui.SwitchBase(c.Key(key+"-cancel"), &cancelProbe).Label("closed alert cancel key probe")
			ui.SwitchBase(c.Key(key+"-confirm"), &confirmProbe).Label("closed alert confirm key probe")
		}
		v := ui.NewTester(view, 360, 240)
		v.Frame()
		if chosen != -1 {
			t.Fatalf("closed alert %q reported choice %d", key, chosen)
		}
	}
}

// TestRound58SettingsClosedAlertsLeakNoKey renders the whole Settings view with
// every confirmation closed and proves the alert keys stay off the next unkeyed
// widget. The last alert in the pass is the leak that can reach a widget (each
// later c.Key overwrites an earlier one), so the probe carries its key
// (Codex UI sign-off P2).
func TestRound58SettingsClosedAlertsLeakNoKey(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "general"
	a.resetConfirmOpen = false
	a.backupReplaceConfirmOpen = false
	a.asrDeleteConfirmOpen = false
	a.dangerConfirmKind = ""

	var leakProbe, keyProbe bool
	view := func(c *ui.Context) {
		a.settingsWindowView(c)
		ui.SwitchBase(c, &leakProbe).Label("closed alert leak probe")
		ui.SwitchBase(c.Key("alert-backup-replace"), &keyProbe).Label("closed alert key probe")
	}
	v := ui.NewTester(view, 860, 1200)
	v.Frame()
	v.Frame()
}

// TestRound58SettingsResetConfirmBodyClickThenEnterCancels covers the final Codex UI
// sign-off #2 P1: ui.AlertDialog moved the focus onto its first button when the alert's
// title or body was clicked, so a following Enter ran 恢复默认 and reset every
// preference the user never chose. The Settings confirmation builds 取消 first, which
// takes that fallback focus and is the dialog's Enter default, while 恢复默认 answers
// only an explicit click.
func TestRound58SettingsResetConfirmBodyClickThenEnterCancels(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "general"
	// Off its default, so a reset would be visible even without the dialog state.
	a.settings.playOnLaunch = true

	v := ui.NewTester(a.settingsWindowView, 900, 900)
	v.Frame()

	open := func() {
		t.Helper()
		if err := v.Click("恢复所有设置"); err != nil {
			t.Fatalf("open reset confirmation: %v (texts=%q)", err, v.Texts())
		}
		v.Frame()
		if !a.resetConfirmOpen {
			t.Fatalf("reset confirmation did not open, texts=%q", v.Texts())
		}
	}

	const body = "仅重置应用偏好设置与侧边栏布局，不会删除配置源、收藏、最近播放。部分设置需要重启 App 后生效。确定恢复默认吗？"

	// A click on the dialog body drops the focus, which the dialog hands back to its
	// first button: 取消, never 恢复默认.
	open()
	if err := v.Click(body); err != nil {
		t.Fatalf("click reset dialog body: %v (texts=%q)", err, v.Texts())
	}
	v.Frame()
	if !a.resetConfirmOpen {
		t.Fatal("a click on the dialog body must not answer the confirmation")
	}
	v.Key(0, ui.KeyEnter)
	v.Frame()
	if a.resetConfirmOpen {
		t.Fatal("Enter after a body click must cancel the reset confirmation")
	}
	if !a.settings.playOnLaunch {
		t.Fatal("Enter after a body click must not reset the preferences")
	}
	if v.HasText("已恢复全部默认设置") {
		t.Fatalf("a cancelled confirmation must not announce a reset, texts=%q", v.Texts())
	}

	// The dialog title repeats the rail row that opened it; clicking it cancels too.
	open()
	if err := v.Click("恢复所有设置"); err != nil {
		t.Fatalf("click reset dialog title: %v (texts=%q)", err, v.Texts())
	}
	v.Frame()
	if !a.resetConfirmOpen {
		t.Fatal("a click on the dialog title must not answer the confirmation")
	}
	v.Key(0, ui.KeyEnter)
	v.Frame()
	if a.resetConfirmOpen || !a.settings.playOnLaunch {
		t.Fatalf("Enter after a title click answered the dialog: open=%v playOnLaunch=%v",
			a.resetConfirmOpen, a.settings.playOnLaunch)
	}

	// Escape and a backdrop click are the same safe cancel.
	open()
	v.Key(0, ui.KeyEscape)
	v.Frame()
	if a.resetConfirmOpen || !a.settings.playOnLaunch {
		t.Fatalf("Escape answered the dialog as a reset: open=%v playOnLaunch=%v",
			a.resetConfirmOpen, a.settings.playOnLaunch)
	}

	// Only a pointer click on 恢复默认 resets.
	open()
	if err := v.Click("恢复默认"); err != nil {
		t.Fatalf("confirm reset: %v (texts=%q)", err, v.Texts())
	}
	v.Frame()
	if a.resetConfirmOpen {
		t.Fatal("an explicit 恢复默认 click must close the dialog")
	}
	if a.settings.playOnLaunch {
		t.Fatal("an explicit 恢复默认 click must reset the preferences")
	}
}

// TestRound58SettingsFollowSystemLabelTranslated covers P0-5: the follow-system
// option shows the current language's label ("Follow System" in English) while the
// value it stores stays the stable "跟随系统".
func TestRound58SettingsFollowSystemLabelTranslated(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settings.language = "English"
	a.settingsCategoryID = "language"

	v := ui.NewTester(a.settingsWindowView, 900, 1300)
	v.Frame()

	if !v.HasText("Follow System") {
		t.Fatalf("English picker should show %q; texts=%q", "Follow System", v.Texts())
	}
	if v.HasText(i18n.FollowSystem) {
		t.Fatalf("English picker still shows the untranslated %q; texts=%q", i18n.FollowSystem, v.Texts())
	}

	if err := v.Click("Follow System"); err != nil {
		t.Fatalf("select follow-system: %v (texts=%q)", err, v.Texts())
	}
	v.Frame()
	if a.settings.language != i18n.FollowSystem {
		t.Fatalf("settings.language = %q, want the stable follow-system value %q", a.settings.language, i18n.FollowSystem)
	}

	// Every other picker entry keeps its endonym, even in another language.
	a.settings.language = "简体中文"
	v.Frame()
	if !v.HasText("跟随系统") || !v.HasText("العربية") || !v.HasText("日本語") {
		t.Fatalf("Chinese picker lost the follow-system or endonym labels; texts=%q", v.Texts())
	}
}

// TestRound58SettingsArabicDirectionMirrorsWindow proves the Settings window lays
// itself out right to left when Arabic is chosen: the navigation rail moves to the
// right of the detail pane, while English keeps it on the left.
func TestRound58SettingsArabicDirectionMirrorsWindow(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "language"

	a.settings.language = "العربية"
	v := ui.NewTester(a.settingsWindowView, 900, 900)
	v.Frame()
	rail, ok := v.Find("عام")
	if !ok {
		t.Fatalf("Arabic Settings rail label missing; texts=%q", v.Texts())
	}
	detail, ok := v.Find("لغة الواجهة")
	if !ok {
		t.Fatalf("Arabic Settings pane title missing; texts=%q", v.Texts())
	}
	if rail.X <= detail.X {
		t.Fatalf("Arabic Settings window is not right-to-left: rail x=%.1f detail x=%.1f", rail.X, detail.X)
	}

	a.settings.language = "English"
	v.Frame()
	rail, ok = v.Find("General")
	if !ok {
		t.Fatalf("English Settings rail label missing; texts=%q", v.Texts())
	}
	detail, ok = v.Find("Interface Language")
	if !ok {
		t.Fatalf("English Settings pane title missing; texts=%q", v.Texts())
	}
	if rail.X >= detail.X {
		t.Fatalf("English Settings window is not left-to-right: rail x=%.1f detail x=%.1f", rail.X, detail.X)
	}
}

// TestRound58SettingsEscapeDismissesTopmostFirst covers P2-10: Escape closes an
// open sheet or About modal before the Settings window, a confirmation dialog owns
// the key itself, and only a press with nothing open closes the window.
func TestRound58SettingsEscapeDismissesTopmostFirst(t *testing.T) {
	a := newRound58SettingsApp(t)
	closes := 0
	prevCloser := settingsWindowCloser
	settingsWindowCloser = func(*mygo.Window) { closes++ }
	t.Cleanup(func() { settingsWindowCloser = prevCloser })

	fakeWin := &mygo.Window{}
	a.dispatchMu.Lock()
	a.settingsWinFn = func() *mygo.Window { return fakeWin }
	a.dispatchMu.Unlock()
	t.Cleanup(func() {
		a.dispatchMu.Lock()
		a.settingsWinFn = nil
		a.dispatchMu.Unlock()
	})

	a.settingsCategoryID = "about"
	v := ui.NewTester(a.settingsWindowView, 900, 900)

	escape := func() {
		t.Helper()
		v.Key(0, ui.KeyEscape)
		v.Frame()
	}

	// 更新日志 first.
	a.updateLogModalOpen = true
	v.Frame()
	escape()
	if a.updateLogModalOpen {
		t.Fatal("Escape did not close the update-log modal")
	}
	if closes != 0 {
		t.Fatalf("Escape closed the Settings window with the update log open (closes=%d)", closes)
	}

	// 常见问题 next.
	a.faqModalOpen = true
	v.Frame()
	escape()
	if a.faqModalOpen {
		t.Fatal("Escape did not close the FAQ modal")
	}
	if closes != 0 {
		t.Fatalf("Escape closed the Settings window with the FAQ open (closes=%d)", closes)
	}

	// A sub-sheet with a draft: Escape dismisses it and drops the draft.
	a.settingsSubSheet = "proxy"
	a.proxyFormName = "round58-draft"
	v.Frame()
	escape()
	if a.settingsSubSheet != "" {
		t.Fatalf("Escape left the proxy sheet open: %q", a.settingsSubSheet)
	}
	if a.proxyFormName != "" {
		t.Fatalf("Escape left the proxy draft behind: %q", a.proxyFormName)
	}
	if closes != 0 {
		t.Fatalf("Escape closed the Settings window with a sub-sheet open (closes=%d)", closes)
	}

	// A confirmation dialog answers Escape itself (safe cancel) and the window stays.
	a.settingsCategoryID = "general"
	a.resetConfirmOpen = true
	v.Frame()
	escape()
	if a.resetConfirmOpen {
		t.Fatal("Escape did not cancel the reset confirmation")
	}
	if closes != 0 {
		t.Fatalf("Escape closed the Settings window while a confirmation was armed (closes=%d)", closes)
	}

	// Nothing open: Escape closes the Settings window.
	escape()
	if closes != 1 {
		t.Fatalf("Escape with nothing open closed the window %d times, want 1", closes)
	}
}

// TestRound58SettingsBuiltinLogoFallbackDescription covers P0-1: an empty built-in
// logo resolver explains that the app still draws a generated station badge, while
// a populated resolver reports how many logos were loaded.
func TestRound58SettingsBuiltinLogoFallbackDescription(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "channel"
	a.logoResolver = preview.NewLogoResolver(t.TempDir())

	v := ui.NewTester(a.settingsWindowView, 900, 900)
	v.Frame()
	if !v.HasText("自动生成的台标占位") {
		t.Fatalf("empty logo resolver should explain the generated badge fallback; texts=%q", v.Texts())
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "CCTV1.png"), []byte("round58-logo"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.logoResolver = preview.NewLogoResolver(dir)
	v.Frame()
	if !v.HasText("已加载 1 个内置台标") {
		t.Fatalf("populated logo resolver should report one loaded logo; texts=%q", v.Texts())
	}
	if v.HasText("自动生成的台标占位") {
		t.Fatalf("loaded logos must replace the fallback description; texts=%q", v.Texts())
	}
}

// TestRound58SettingsLabDisclaimerAndHomePodPlacement covers APTV Ch. 1.5 / 10.5: the Lab
// page carries the unfinished-feature disclaimer, HomePod 模式 lives there (not on Video),
// and 组播 FCC 优化 / 增强版系统播放器 moved to Advanced.
func TestRound58SettingsLabDisclaimerAndHomePodPlacement(t *testing.T) {
	a := newRound58SettingsApp(t)
	v := ui.NewTester(a.settingsWindowView, 840, 1400)

	a.settingsCategoryID = "lab"
	v.Frame()
	if !v.HasText("暂未完成的新功能，仅为尝鲜使用") {
		t.Fatalf("Lab disclaimer missing, texts=%q", v.Texts())
	}
	if !v.HasText("HomePod 模式") {
		t.Fatalf("HomePod 模式 not on the Lab page, texts=%q", v.Texts())
	}

	a.settingsCategoryID = "video"
	v.Frame()
	if v.HasText("HomePod 模式") {
		t.Fatalf("HomePod 模式 must not stay on the Video page, texts=%q", v.Texts())
	}

	a.settingsCategoryID = "advanced"
	v.Frame()
	if !v.HasText("组播 FCC 优化") || !v.HasText("增强版系统播放器") {
		t.Fatalf("Advanced page missing relocated expert switches, texts=%q", v.Texts())
	}
}

// TestRound58SettingsPlaybackClampsAndAVSync covers APTV Ch. 1.6 / 5.9.2: 播放超时 clamps to
// 1–99, 预览并发 accepts -1 (unlimited), and 强制音画同步 binds to forceAVSync.
func TestRound58SettingsPlaybackClampsAndAVSync(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "video"
	a.settings.playTimeout = 0
	a.settings.previewConcurrency = -1
	a.settings.forceAVSync = false

	v := ui.NewTester(a.settingsWindowView, 840, 1600)
	v.Frame()
	if a.settings.playTimeout != 1 {
		t.Fatalf("播放超时 = %v, want the 1s lower clamp", a.settings.playTimeout)
	}

	if err := v.Click("切换强制音画同步"); err != nil {
		t.Fatalf("toggle 强制音画同步: %v", err)
	}
	v.Frame()
	if !a.settings.forceAVSync {
		t.Fatal("强制音画同步 did not bind to settings.forceAVSync")
	}

	// 预览并发 lives on the Advanced page; -1 must survive the render clamp.
	a.settingsCategoryID = "advanced"
	v.Frame()
	if a.settings.previewConcurrency != -1 {
		t.Fatalf("预览并发 = %v, want -1 preserved as unlimited", a.settings.previewConcurrency)
	}
	if !v.HasText("-1 表示不限") {
		t.Fatalf("preview concurrency hint missing, texts=%q", v.Texts())
	}
}

// TestRound58SettingsSubtitleStyleTrackSwitcher covers APTV Ch. 13.1: 译文 and 原文 tracks
// expose independent color / bold / background / outline controls, while the shared size
// rows stay visible on both.
func TestRound58SettingsSubtitleStyleTrackSwitcher(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.settingsCategoryID = "ai"
	a.settingsSubSheet = "substyle"
	a.settings.subBgMode = "color"

	v := ui.NewTester(a.settingsWindowView, 900, 1000)
	v.Frame()
	if !v.HasText("字幕轨道") || !v.HasText("译文") || !v.HasText("原文") {
		t.Fatalf("track switcher missing, texts=%q", v.Texts())
	}
	if !v.HasText("文字颜色") || !v.HasText("背景颜色") || !v.HasText("描边颜色") {
		t.Fatalf("translated track style rows missing, texts=%q", v.Texts())
	}
	if !v.HasText("全屏主字号") || !v.HasText("全屏原文字号") {
		t.Fatalf("shared size rows must stay visible, texts=%q", v.Texts())
	}

	// The translated track must not offer the original-only swatch.
	if err := v.Click("浅灰"); err == nil {
		t.Fatal("浅灰 belongs to the 原文 track and must not render for 译文")
	}

	if err := v.Click("原文"); err != nil {
		t.Fatalf("switch to 原文: %v", err)
	}
	v.Frame()
	if !v.HasText("全屏原文字号") {
		t.Fatalf("size rows disappeared after switching tracks, texts=%q", v.Texts())
	}
	if err := v.Click("黄色"); err != nil {
		t.Fatalf("pick an original-track color: %v", err)
	}
	v.Frame()
	if a.settings.subOrigTextColor != "#FDE047" {
		t.Fatalf("原文 color = %q, want #FDE047", a.settings.subOrigTextColor)
	}
	if a.settings.subTextColor == "#FDE047" {
		t.Fatal("原文 color leaked into the 译文 track")
	}

	if err := v.Click("译文"); err != nil {
		t.Fatalf("switch back to 译文: %v", err)
	}
	v.Frame()
	if err := v.Click("浅蓝"); err != nil {
		t.Fatalf("pick a translated-track color: %v", err)
	}
	v.Frame()
	if a.settings.subTextColor != "#7DD3FC" || a.settings.subOrigTextColor != "#FDE047" {
		t.Fatalf("track colors not independent: trans=%q orig=%q", a.settings.subTextColor, a.settings.subOrigTextColor)
	}

	// A transparent translated background hides its color row; the original track keeps its
	// own background controls regardless (APTV Ch. 8.5.2).
	a.settings.subBgMode = "transparent"
	v.Frame()
	if v.HasText("背景颜色") {
		t.Fatalf("transparent 译文 background must hide 背景颜色, texts=%q", v.Texts())
	}
	if err := v.Click("原文"); err != nil {
		t.Fatalf("switch to 原文 after transparent background: %v", err)
	}
	v.Frame()
	if !v.HasText("背景颜色") {
		t.Fatalf("原文 background color row missing, texts=%q", v.Texts())
	}
}

// TestRound58SettingsProxyAndTranslatorCustomSwitches covers APTV Ch. 13.1 / 9.3: a named
// proxy can drive the global proxy, and DeepL / MTranServer only show credential fields
// after opting into a custom service, with the built-in MTranServer address shown otherwise.
func TestRound58SettingsProxyAndTranslatorCustomSwitches(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.userProxies = []model.UserProxy{{ID: "p1", Name: "测试线路", Type: "HTTP", Host: "127.0.0.1", Port: "7890"}}
	a.settings.selectProxyID = "p1"
	a.settings.useCustomProxy = true
	a.settings.customProxyType = ""
	a.settings.customProxyAddr = ""
	a.applySelectProxySetting()
	if a.settings.customProxyType != "HTTP" || a.settings.customProxyAddr != "http://127.0.0.1:7890" {
		t.Fatalf("named proxy not resolved: type=%q addr=%q", a.settings.customProxyType, a.settings.customProxyAddr)
	}

	a.settingsCategoryID = "advanced"
	v := ui.NewTester(a.settingsWindowView, 840, 1600)
	v.Frame()
	if !v.HasText("全局代理线路") || !v.HasText("测试线路") || !v.HasText("http://127.0.0.1:7890") {
		t.Fatalf("named global proxy row missing, texts=%q", v.Texts())
	}

	a.settingsCategoryID = "ai"
	a.settingsSubSheet = "translator"
	a.settings.subProvider = "DeepL"
	a.settings.subDeepLCustom = false
	v.Frame()
	if !v.HasText("内置翻译服务") {
		t.Fatalf("built-in DeepL notice missing, texts=%q", v.Texts())
	}
	if v.HasText("DeepL Auth Key") {
		t.Fatalf("DeepL key must stay hidden until custom is on, texts=%q", v.Texts())
	}
	if err := v.Click("切换自定义 DeepL Key"); err != nil {
		t.Fatalf("toggle custom DeepL: %v", err)
	}
	v.Frame()
	if !a.settings.subDeepLCustom || !v.HasText("DeepL Auth Key") {
		t.Fatalf("custom DeepL fields missing: on=%v texts=%q", a.settings.subDeepLCustom, v.Texts())
	}

	a.settings.subProvider = "MTranServer"
	a.settings.subMTranCustom = false
	v.Frame()
	if !v.HasText("https://mt.aptv.app") {
		t.Fatalf("built-in MTranServer address missing, texts=%q", v.Texts())
	}
	if v.HasText("服务器地址") {
		t.Fatalf("MTranServer URL must stay hidden while the built-in service is used, texts=%q", v.Texts())
	}
	if err := v.Click("切换自定义 MTranServer"); err != nil {
		t.Fatalf("toggle custom MTranServer: %v", err)
	}
	v.Frame()
	if !a.settings.subMTranCustom || !v.HasText("服务器地址") {
		t.Fatalf("custom MTranServer fields missing: on=%v texts=%q", a.settings.subMTranCustom, v.Texts())
	}
}

// TestRound58SettingsDLNAReceiverIdentity covers APTV Ch. 9.3: the receiver section names the
// advertised renderer and its LAN address, and asks the sender to join the same network.
func TestRound58SettingsDLNAReceiverIdentity(t *testing.T) {
	a := newRound58SettingsApp(t)
	a.dlnaRecv = &dlna.Receiver{FriendlyName: "测试投屏", DisableSSDP: true}
	a.settingsCategoryID = "advanced"

	v := ui.NewTester(a.settingsWindowView, 840, 1600)
	v.Frame()
	if !v.HasText("投屏设备名称") || !v.HasText("测试投屏") {
		t.Fatalf("receiver friendly name missing, texts=%q", v.Texts())
	}
	if !v.HasText("将手机或电脑与本机连接到同一局域网") {
		t.Fatalf("LAN hint missing, texts=%q", v.Texts())
	}
	if !v.HasText("局域网地址") {
		t.Fatalf("LAN address row missing, texts=%q", v.Texts())
	}
}
