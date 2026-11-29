package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/scan"
	"kankan/internal/store"
)

const (
	round58LangZhHans  = "简体中文"
	round58LangEnglish = "English"
)

// round58HasCJK reports whether s contains any CJK ideograph.
func round58HasCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

// round58RequireLocalized asserts every zh-Hans source key renders through the
// i18n engine for the active language. Under English it also fails when the
// dictionary has no entry, so a missing tr() wrapper can never pass silently.
func round58RequireLocalized(t *testing.T, qt *ui.Tester, language string, keys ...string) {
	t.Helper()
	qt.Frame()
	for _, key := range keys {
		want := i18n.T(language, key)
		if strings.TrimSpace(want) == "" {
			t.Fatalf("language %q: empty translation for key %q", language, key)
		}
		if language == round58LangEnglish && want == key && round58HasCJK(key) {
			t.Fatalf("English dictionary is missing a translation for %q", key)
		}
		if !qt.HasText(want) {
			t.Fatalf("language %q: expected %q → %q to render; texts=%q", language, key, want, qt.Texts())
		}
	}
}

// round58RequireLocalizedAway asserts the zh-Hans literal is no longer rendered.
func round58RequireLocalizedAway(t *testing.T, qt *ui.Tester, zhHans string) {
	t.Helper()
	qt.Frame()
	if qt.HasText(zhHans) {
		t.Fatalf("expected zh-Hans text %q to be localized away; texts=%q", zhHans, qt.Texts())
	}
}

func round58NewI18nApp(t *testing.T, language string) *app {
	t.Helper()
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = language
	return a
}

func round58SeedLANPending(a *app) {
	a.lanModalOpen = true
	a.lanURL = "http://127.0.0.1:9/upload?token=round58"
	a.lanStatus = "waiting for upload"
	a.lanPendingPrepared = &store.PreparedConfigSave{Config: &model.Config{ID: "cfg-r58-lan", Title: "Round58"}}
	a.lanPendingSession = a.lanSessionID
	a.lanPendingTitle = "Round58"
	a.lanPendingCount = 1
}

// TestRound58ModalsI18nRendersCleanly renders every modal surface owned by this
// round under both Simplified Chinese and English without panicking or
// producing an empty tree.
func TestRound58ModalsI18nRendersCleanly(t *testing.T) {
	for _, language := range []string{round58LangZhHans, round58LangEnglish} {
		t.Run(language, func(t *testing.T) {
			a := round58NewI18nApp(t, language)

			a.addModalOpen = true
			a.addTabIndex = 0
			addCfg := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
			addCfg.Frame()
			if len(addCfg.Texts()) == 0 {
				t.Fatalf("add-config modal rendered no text under %q", language)
			}

			a.channelModalOpen = true
			a.channelModalTab = 0
			addCh := ui.NewTester(a.renderAddChannelModal, 720, 700)
			addCh.Frame()
			if len(addCh.Texts()) == 0 {
				t.Fatalf("add-channel modal rendered no text under %q", language)
			}

			a.editCfgModalOpen = true
			a.editCfgType = model.ConfigTypeRemote
			a.editCfgTitle = "Round58"
			a.editCfgURL = "https://example.com/round58.m3u"
			a.editCfgRefreshMins = 120
			a.editCfgAutoRefresh = true
			editCfg := ui.NewTester(func(c *ui.Context) { a.renderEditConfigModal(c) }, 760, 720)
			editCfg.Frame()
			if len(editCfg.Texts()) == 0 {
				t.Fatalf("edit-config modal rendered no text under %q", language)
			}

			a.editChModalOpen = true
			a.editChName = "Round58"
			a.editChURL = "http://live.example/round58.m3u8"
			editCh := ui.NewTester(a.renderEditChannelModal, 720, 700)
			editCh.Frame()
			if len(editCh.Texts()) == 0 {
				t.Fatalf("edit-channel modal rendered no text under %q", language)
			}

			round58SeedLANPending(a)
			lan := ui.NewTester(a.renderLANUploadModal, 640, 560)
			lan.Frame()
			if len(lan.Texts()) == 0 {
				t.Fatalf("LAN upload modal rendered no text under %q", language)
			}

			a.guideModalOpen = true
			guide := ui.NewTester(func(c *ui.Context) { a.renderGuideModal(c) }, 720, 560)
			guide.Frame()
			if len(guide.Texts()) == 0 {
				t.Fatalf("guide modal rendered no text under %q", language)
			}

			a.deleteConfirmOpen = true
			a.deleteConfirmCfgTitle = "Round58"
			del := ui.NewTester(func(c *ui.Context) { a.renderDeleteConfirmDialog(c) }, 720, 480)
			del.Frame()
			if len(del.Texts()) == 0 {
				t.Fatalf("delete confirmation dialog rendered no text under %q", language)
			}
		})
	}
}

// TestRound58ModalsI18nEnglishCoreLabels verifies switching to English
// translates the labels, tabs, buttons, hints, and inline validation errors of
// the Add/Edit Config and Add/Edit Channel modals, the LAN upload modal, the
// guide modal, and the delete confirmation dialog.
func TestRound58ModalsI18nEnglishCoreLabels(t *testing.T) {
	a := round58NewI18nApp(t, round58LangEnglish)

	// Add Config (remote subscription) modal.
	a.addModalOpen = true
	a.addTabIndex = 0
	addCfg := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	round58RequireLocalized(t, addCfg, round58LangEnglish,
		"添加订阅配置", "取消", "订阅地址 *", "配置名称", "更新与显示",
		"自动刷新配置", "关闭预览图", "关闭内置台标", "不显示分组",
		"高级设置", "保存",
	)
	for _, zh := range []string{"添加订阅配置", "订阅地址 *", "更新与显示", "自动刷新配置"} {
		round58RequireLocalizedAway(t, addCfg, zh)
	}

	// Inline validation error is translated too.
	a.formURL = ""
	a.submitRemoteConfig()
	round58RequireLocalized(t, addCfg, round58LangEnglish, "请输入有效的 http:// 或 https:// 订阅地址")

	// Add Channel modal: header, tabs, fields, and primary action.
	a.channelModalOpen = true
	a.channelModalTab = 0
	addCh := ui.NewTester(a.renderAddChannelModal, 720, 700)
	round58RequireLocalized(t, addCh, round58LangEnglish,
		"添加频道", "关闭", "单个频道", "多个频道", "融合频道", "从收藏添加",
		"频道链接 *", "频道名称", "分组名称", "自定义请求头 (每行 Key: Value)",
		"回看模式 (catchup)", "HTTP 代理", "SOCKS5 代理", "保存频道",
	)
	for _, zh := range []string{"添加频道", "单个频道", "从收藏添加", "保存频道"} {
		round58RequireLocalizedAway(t, addCh, zh)
	}

	// Edit Config modal (remote): header, title/URL fields, footer actions.
	a.editCfgModalOpen = true
	a.editCfgType = model.ConfigTypeRemote
	a.editCfgTitle = "Round58"
	a.editCfgURL = "https://example.com/round58.m3u"
	a.editCfgRefreshMins = 120
	a.editCfgAutoRefresh = true
	editCfg := ui.NewTester(func(c *ui.Context) { a.renderEditConfigModal(c) }, 760, 720)
	round58RequireLocalized(t, editCfg, round58LangEnglish,
		"修改配置", "取消", "配置名称 *", "订阅地址 *", "保存修改", "保存并刷新",
	)
	for _, zh := range []string{"修改配置", "保存修改", "保存并刷新", "配置名称 *"} {
		round58RequireLocalizedAway(t, editCfg, zh)
	}

	// Edit Channel modal, including the favorites-only variant.
	a.editChModalOpen = true
	a.editChName = "Round58"
	a.editChURL = "http://live.example/round58.m3u8"
	a.editChGroup = "News"
	editCh := ui.NewTester(a.renderEditChannelModal, 720, 700)
	round58RequireLocalized(t, editCh, round58LangEnglish,
		"编辑频道", "取消", "频道名称 *", "频道链接 *", "分组名称",
		"台标链接 (tvg-logo)", "保存修改",
	)
	for _, zh := range []string{"编辑频道", "频道名称 *", "频道链接 *"} {
		round58RequireLocalizedAway(t, editCh, zh)
	}
	a.editChIsFav = true
	round58RequireLocalized(t, editCh, round58LangEnglish,
		"编辑收藏频道", "修改仅保存到收藏，不影响来源配置中的频道",
	)

	// LAN upload modal chrome and confirmation controls.
	round58SeedLANPending(a)
	lan := ui.NewTester(a.renderLANUploadModal, 640, 560)
	round58RequireLocalized(t, lan, round58LangEnglish,
		"局域网传源", "停止并关闭",
		"在同一局域网下的浏览器打开以下带临时令牌的地址上传 .m3u / .txt：",
		"忽略", "确认导入",
	)
	for _, zh := range []string{"局域网传源", "停止并关闭", "确认导入"} {
		round58RequireLocalizedAway(t, lan, zh)
	}

	// Guide modal.
	a.guideModalOpen = true
	guide := ui.NewTester(func(c *ui.Context) { a.renderGuideModal(c) }, 720, 560)
	round58RequireLocalized(t, guide, round58LangEnglish,
		"如何开始?", "关闭", "前往配置中心", "添加订阅配置",
	)

	// Delete confirmation dialog, including the config-name title prefix.
	a.deleteConfirmOpen = true
	a.deleteConfirmCfgTitle = "Round58"
	del := ui.NewTester(func(c *ui.Context) { a.renderDeleteConfirmDialog(c) }, 720, 480)
	round58RequireLocalized(t, del, round58LangEnglish,
		"删除后无法恢复，请问您确定删除该配置吗？", "确认删除", "取消",
	)
	del.Frame()
	if titlePrefix := i18n.T(round58LangEnglish, "删除配置「"); !del.HasText(titlePrefix + "Round58") {
		t.Fatalf("delete dialog title missing localized prefix %q; texts=%q", titlePrefix, del.Texts())
	}
}

// TestRound58ModalsI18nZhHansStable pins the Simplified Chinese rendering to the
// literal source strings so existing zh-Hans tests and users see identical text.
func TestRound58ModalsI18nZhHansStable(t *testing.T) {
	a := round58NewI18nApp(t, round58LangZhHans)

	a.addModalOpen = true
	a.addTabIndex = 0
	addCfg := ui.NewTester(func(c *ui.Context) { a.renderAddConfigModal(c) }, 760, 720)
	round58RequireLocalized(t, addCfg, round58LangZhHans,
		"添加订阅配置", "取消", "订阅地址 *", "配置名称", "更新与显示", "保存",
	)
	a.formURL = ""
	a.submitRemoteConfig()
	if a.formError != "请输入有效的 http:// 或 https:// 订阅地址" {
		t.Fatalf("zh-Hans validation error changed: %q", a.formError)
	}

	a.channelModalOpen = true
	a.channelModalTab = 0
	addCh := ui.NewTester(a.renderAddChannelModal, 720, 700)
	round58RequireLocalized(t, addCh, round58LangZhHans,
		"添加频道", "关闭", "单个频道", "多个频道", "融合频道", "从收藏添加",
		"频道链接 *", "频道名称", "HTTP 代理", "保存频道",
	)

	a.editCfgModalOpen = true
	a.editCfgType = model.ConfigTypeRemote
	a.editCfgTitle = "Round58"
	a.editCfgURL = "https://example.com/round58.m3u"
	a.editCfgRefreshMins = 120
	a.editCfgAutoRefresh = true
	editCfg := ui.NewTester(func(c *ui.Context) { a.renderEditConfigModal(c) }, 760, 720)
	round58RequireLocalized(t, editCfg, round58LangZhHans,
		"修改配置", "取消", "配置名称 *", "订阅地址 *", "保存修改", "保存并刷新",
	)

	a.editChModalOpen = true
	a.editChName = "Round58"
	a.editChURL = "http://live.example/round58.m3u8"
	editCh := ui.NewTester(a.renderEditChannelModal, 720, 700)
	round58RequireLocalized(t, editCh, round58LangZhHans,
		"编辑频道", "取消", "频道名称 *", "频道链接 *", "保存修改",
	)

	round58SeedLANPending(a)
	lan := ui.NewTester(a.renderLANUploadModal, 640, 560)
	round58RequireLocalized(t, lan, round58LangZhHans,
		"局域网传源", "停止并关闭", "忽略", "确认导入",
	)

	a.deleteConfirmOpen = true
	a.deleteConfirmCfgTitle = "Round58"
	del := ui.NewTester(func(c *ui.Context) { a.renderDeleteConfirmDialog(c) }, 720, 480)
	round58RequireLocalized(t, del, round58LangZhHans,
		"删除后无法恢复，请问您确定删除该配置吗？", "确认删除", "取消",
	)
}

// TestRound58ModalsI18nQuickPlayScanEnglish verifies the Quick Play window and
// the scan window/modal translate their chrome, tabs, labels, empty states,
// formatted progress lines, and inline validation errors in English.
func TestRound58ModalsI18nQuickPlayScanEnglish(t *testing.T) {
	a := round58NewI18nApp(t, round58LangEnglish)
	a.disableVideoOpen = true

	// Quick Play, network tab with an empty history.
	qt := ui.NewTester(a.quickPlayWindowView, 640, 760)
	round58RequireLocalized(t, qt, round58LangEnglish,
		"快速播放", "网络播放", "本地播放", "快速播放模式", "播放地址 *",
		"频道名称", "HTTP 请求头", "HTTP 代理", "SOCKS5 代理",
		"取消", "立即播放", "播放历史", "暂无播放历史",
	)
	for _, zh := range []string{"快速播放", "网络播放", "本地播放", "立即播放", "暂无播放历史"} {
		round58RequireLocalizedAway(t, qt, zh)
	}

	// Inline URL validation error.
	a.quickPlayURL = "not a stream url"
	a.submitQuickPlayNetwork()
	round58RequireLocalized(t, qt, round58LangEnglish, "请输入以 http、rtp、rtsp、rtmp 等开头的有效直播流地址")

	// Local video tab with nothing added yet.
	a.quickPlayTab = 1
	round58RequireLocalized(t, qt, round58LangEnglish,
		"本地视频", "选择视频文件...", "已添加视频", "暂无已添加视频",
		"所选视频只记录在此设备，不会同步到其他设备。",
	)
	round58RequireLocalizedAway(t, qt, "选择视频文件...")

	// Scan window with a range template and advanced options open.
	a.scanTemplate = "http://192.168.1.1:8080/rtp/239.0.0.(1-2):5140"
	a.scanAdvancedOpen = true
	sqt := ui.NewTester(a.scanWindowView, 900, 600)
	round58RequireLocalized(t, sqt, round58LangEnglish,
		"开始扫描", "高级选项", "并发数", "超时（秒）",
		"增强模式（支持组播/RTSP 探测与分辨率/编码识别）",
		"序号", "名称", "编码", "分辨率", "帧率", "延迟", "地址",
		"输入包含区间表达式的地址并点击「开始扫描」",
	)
	for _, zh := range []string{"开始扫描", "高级选项", "并发数", "序号", "分辨率"} {
		round58RequireLocalizedAway(t, sqt, zh)
	}
	wantHint := fmt.Sprintf(i18n.T(round58LangEnglish, "将展开 %d 个候选地址（上限 %d）"), 2, defaultScanMaxCandidates)
	sqt.Frame()
	if !sqt.HasText(wantHint) {
		t.Fatalf("scan candidate hint missing translation %q; texts=%q", wantHint, sqt.Texts())
	}

	// Results, filter buttons, and the completed progress status line.
	a.scanResults = []scan.Result{{
		Candidate: scan.Candidate{Index: 1, Name: "Round58 HD", URL: "http://live.example/round58.m3u8"},
		Reachable: true,
		Meta:      scan.ProbeMetadata{Height: 2160},
	}}
	a.scanTotal, a.scanCompleted, a.scanFound = 1, 1, 1
	a.scanPhase = scan.PhaseCompleted
	round58RequireLocalized(t, sqt, round58LangEnglish,
		"试播", "导出 M3U", "仅 1080P+", "仅 4K+", "全部添加", "（已完成）",
	)
	wantProgress := fmt.Sprintf(i18n.T(round58LangEnglish, "进度 %d / %d · 发现可用 %d 条 · 失败 %d"), 1, 1, 1, 0) +
		i18n.T(round58LangEnglish, "（已完成）")
	sqt.Frame()
	if !sqt.HasText(wantProgress) {
		t.Fatalf("scan progress line missing translation %q; texts=%q", wantProgress, sqt.Texts())
	}

	// Empty-template inline error.
	a.scanTemplate = ""
	a.startScanTool()
	round58RequireLocalized(t, sqt, round58LangEnglish, "请填写包含区间如 (0-9) 或 (0-f) 的备扫链接模板")

	// Headless fallback scan modal chrome.
	a.scanModalOpen = true
	mt := ui.NewTester(func(c *ui.Context) { a.renderScanModal(c) }, 900, 640)
	round58RequireLocalized(t, mt, round58LangEnglish, "扫源工具", "关闭")
	round58RequireLocalizedAway(t, mt, "扫源工具")
}
