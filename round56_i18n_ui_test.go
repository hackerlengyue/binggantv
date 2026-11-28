package main

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"kankan/internal/scan"
)

// round56RequireTexts asserts every want substring renders and every notWant substring is absent.
func round56RequireTexts(t *testing.T, qt *ui.Tester, want, notWant []string) {
	t.Helper()
	qt.Frame()
	for _, w := range want {
		if !qt.HasText(w) {
			t.Fatalf("expected localized text %q to render, texts=%v", w, qt.Texts())
		}
	}
	for _, w := range notWant {
		if qt.HasText(w) {
			t.Fatalf("expected zh-Hans text %q to be localized away, texts=%v", w, qt.Texts())
		}
	}
}

// TestRound56I18nQuickPlayWindowLocalized verifies the Quick Play window renders fully
// localized chrome (headings, tabs, form labels, buttons, empty states, tooltips) in
// English and Traditional Chinese while Simplified Chinese stays the literal source keys.
func TestRound56I18nQuickPlayWindowLocalized(t *testing.T) {
	cases := []struct {
		name     string
		language string
	}{
		{name: "english", language: "English"},
		{name: "traditional", language: "繁體中文"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.settings.language = tc.language
			en := tc.language == "English"

			// Network tab with an empty history.
			qt := ui.NewTester(a.quickPlayWindowView, 640, 760)
			if en {
				round56RequireTexts(t, qt, []string{
					"Quick Play", "Network", "Local", "Stream URL *", "Channel Name",
					"HTTP Headers", "HTTP Proxy", "SOCKS5 Proxy", "Paste", "Cancel",
					"Play Now", "Playback History", "No playback history yet",
				}, []string{"快速播放", "网络播放", "本地播放", "播放地址", "取消", "立即播放", "播放历史", "暂无播放历史"})
			} else {
				round56RequireTexts(t, qt, []string{
					"快速播放", "網路播放", "本機播放", "播放位址 *", "頻道名稱",
					"HTTP 請求標頭", "貼上", "立即播放", "播放歷史", "暫無播放歷史",
				}, []string{"网络播放", "本地播放", "播放地址", "播放历史", "暂无播放历史"})
			}

			// One seeded history record renders translated row actions.
			a.quickPlayHistory = []quickPlayRecord{{
				ID: "qp-r56", Name: "Round56 Demo", URL: "http://live.example/round56.m3u8",
			}}
			if en {
				round56RequireTexts(t, qt, []string{
					"Load", "Delete record", "Clear", "Search playback history",
				}, []string{"填入", "删除记录", "清空"})
			} else {
				round56RequireTexts(t, qt, []string{
					"填入", "刪除記錄", "清空", "搜尋播放歷史",
				}, []string{"删除记录", "搜索播放历史"})
			}

			// Local video tab with nothing added yet.
			a.quickPlayTab = 1
			if en {
				round56RequireTexts(t, qt, []string{
					"Local Videos", "Choose Video File...", "Added Videos", "No videos added yet",
					"Selected videos stay on this device only and never sync elsewhere.",
				}, []string{"本地视频", "选择视频文件", "已添加视频", "暂无已添加视频"})
			} else {
				round56RequireTexts(t, qt, []string{
					"本機影片", "選擇影片檔案…", "已新增影片", "暫無已新增影片",
					"所選影片僅記錄於此裝置，不會同步到其他裝置。",
				}, []string{"本地视频", "选择视频文件", "已添加视频", "暂无已添加视频"})
			}
		})
	}
}

// TestRound56I18nScanWindowLocalized verifies the standalone Scanner window renders
// localized toolbar, advanced options, table headers, empty state, footer buttons,
// counters, and progress status in English and Traditional Chinese.
func TestRound56I18nScanWindowLocalized(t *testing.T) {
	cases := []struct {
		name     string
		language string
	}{
		{name: "english", language: "English"},
		{name: "traditional", language: "繁體中文"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.settings.language = tc.language
			a.scanTemplate = "http://192.168.1.1:8080/rtp/239.0.0.(1-2):5140"
			a.scanAdvancedOpen = true
			en := tc.language == "English"

			qt := ui.NewTester(a.scanWindowView, 900, 600)
			if en {
				round56RequireTexts(t, qt, []string{
					"Start Scan", "Advanced Options", "Concurrency", "Timeout (s)",
					"Enhanced mode (multicast/RTSP probing",
					"Will expand 2 candidate URLs (max 2000)",
					"No.", "Name", "Codec", "Resolution", "FPS", "Latency",
					"Enter a URL with a range expression and click Start Scan",
				}, []string{"开始扫描", "高级选项", "并发数", "序号", "名称", "编码", "分辨率", "输入包含区间"})
			} else {
				round56RequireTexts(t, qt, []string{
					"開始掃描", "進階選項", "併發數", "逾時（秒）",
					"增強模式（支援組播/RTSP 探測",
					"將展開 2 個候選位址（上限 2000）",
					"序號", "名稱", "編碼", "解析度", "幀率", "延遲",
					"輸入包含區間表達式的位址並點擊「開始掃描」",
				}, []string{"开始扫描", "高级选项", "并发数", "序号", "名称", "编码", "分辨率", "输入包含区间"})
			}

			// A reachable 4K hit renders the result row and every footer action.
			a.scanResults = []scan.Result{{
				Candidate: scan.Candidate{Index: 1, Name: "Round56 HD", URL: "http://live.example/round56.m3u8"},
				Reachable: true,
				Meta:      scan.ProbeMetadata{Height: 2160},
			}}
			if en {
				round56RequireTexts(t, qt, []string{
					"Preview", "Export M3U", "1080P+ Only", "4K+ Only", "Add All",
					"Success: 1  Failed: 0  Total: 0",
				}, []string{"试播", "导出 M3U", "全部添加", "成功: 1  失败: 0  共: 0"})
			} else {
				round56RequireTexts(t, qt, []string{
					"試播", "匯出 M3U", "僅 1080P+", "僅 4K+", "全部新增",
					"成功: 1  失敗: 0  共: 0",
				}, []string{"试播", "导出 M3U", "仅 1080P+", "仅 4K+", "全部添加"})
			}

			// Completed scan state renders the localized progress status line.
			a.scanTotal, a.scanCompleted, a.scanFound = 1, 1, 1
			a.scanPhase = scan.PhaseCompleted
			if en {
				round56RequireTexts(t, qt, []string{
					"Progress 1 / 1 · 1 reachable · 0 failed (done)",
				}, []string{"进度 1 / 1", "（已完成）"})
			} else {
				round56RequireTexts(t, qt, []string{
					"進度 1 / 1 · 發現可用 1 條 · 失敗 0（已完成）",
				}, []string{"进度 1 / 1", "发现可用"})
			}
		})
	}
}

// TestRound56I18nScanModalFallbackLocalized verifies the headless fallback Scan modal
// (renderScanModal) renders a localized header and body in English and Traditional Chinese.
func TestRound56I18nScanModalFallbackLocalized(t *testing.T) {
	cases := []struct {
		name     string
		language string
	}{
		{name: "english", language: "English"},
		{name: "traditional", language: "繁體中文"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.settings.language = tc.language
			a.scanModalOpen = true

			qt := ui.NewTester(func(c *ui.Context) { a.renderScanModal(c) }, 900, 640)
			if tc.language == "English" {
				round56RequireTexts(t, qt, []string{
					"Stream Scanner", "Close", "Start Scan", "Advanced Options", "No.",
				}, []string{"扫源工具", "开始扫描", "高级选项"})
			} else {
				round56RequireTexts(t, qt, []string{
					"掃源工具", "關閉", "開始掃描", "進階選項", "序號",
				}, []string{"扫源工具", "关闭", "开始扫描", "高级选项", "序号"})
			}
		})
	}
}

// TestRound56I18nQuickPlayScanInlineErrors verifies the inline validation
// errors of the Quick Play URL form and the Scan tool submit render localized
// in English and Traditional Chinese, with the zh-Hans literals localized away.
func TestRound56I18nQuickPlayScanInlineErrors(t *testing.T) {
	cases := []struct {
		name     string
		language string
	}{
		{name: "english", language: "English"},
		{name: "traditional", language: "繁體中文"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.settings.language = tc.language
			en := tc.language == "English"

			// Quick Play: an invalid stream URL submit renders the localized
			// inline form error.
			a.quickPlayURL = "not a stream url"
			qt := ui.NewTester(a.quickPlayWindowView, 640, 760)
			qt.Frame()
			playLabel := "立即播放"
			if en {
				playLabel = "Play Now"
			}
			if err := qt.Click(playLabel); err != nil {
				t.Fatalf("click %s: %v", playLabel, err)
			}
			if en {
				round56RequireTexts(t, qt, []string{
					"Enter a valid live stream URL starting with http, rtp, rtsp, rtmp, etc.",
				}, []string{"请输入以 http"})
			} else {
				round56RequireTexts(t, qt, []string{
					"請輸入以 http、rtp、rtsp、rtmp 等開頭的有效直播串流位址",
				}, []string{"请输入以 http"})
			}

			// Scan window: an empty template submit renders the localized
			// inline error, and the guarded export / add-as-config actions
			// surface their localized errors as well.
			a.scanTemplate = ""
			sqt := ui.NewTester(a.scanWindowView, 900, 600)
			sqt.Frame()
			startLabel := "開始掃描"
			if en {
				startLabel = "Start Scan"
			}
			if err := sqt.Click(startLabel); err != nil {
				t.Fatalf("click %s: %v", startLabel, err)
			}
			if en {
				round56RequireTexts(t, sqt, []string{
					"Enter a URL template containing a range such as (0-9) or (0-f)",
				}, []string{"请填写包含区间"})
			} else {
				round56RequireTexts(t, sqt, []string{
					"請填寫包含區間如 (0-9) 或 (0-f) 的備掃連結範本",
				}, []string{"请填写包含区间"})
			}

			a.exportScanResultsM3UAsync()
			if en {
				round56RequireTexts(t, sqt, []string{"No scan results to export yet"}, []string{"暂无可导出"})
			} else {
				round56RequireTexts(t, sqt, []string{"暫無可匯出的掃描結果"}, []string{"暂无可导出"})
			}

			a.saveScanResultsAsConfig(0, "全部")
			if en {
				round56RequireTexts(t, sqt, []string{"No reachable channels matching the filter (全部)"}, []string{"没有符合条件"})
			} else {
				round56RequireTexts(t, sqt, []string{"沒有符合條件（全部）的可用頻道"}, []string{"没有符合条件"})
			}
		})
	}
}
