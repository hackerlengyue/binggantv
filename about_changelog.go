package main

import "binggantv/internal/i18n"

// aboutRelease is one shipped desktop release shown in the About window's
// update-log sheet. Notes are stored per UI language family so the sheet never
// has to run the runtime translator over free-form release prose.
type aboutRelease struct {
	Version     string
	Date        string
	NotesZH     []string
	NotesZHHant []string
	NotesEN     []string
}

// aboutReleases is the shipped release history, newest first. The first entry
// must match desktopAppVersion; about_changelog_test.go guards that invariant
// so a version bump cannot ship without user-facing notes.
var aboutReleases = []aboutRelease{
	{
		Version: "0.1.12",
		Date:    "2026-12-12",
		NotesZH: []string{
			"修复 Windows 播放时右上角 EPG 卡片点击无响应问题：卡片跨遥测与节目单刷新保持稳定挂载，点击直达当天实时节目单",
			"统一播放器伴随导航窗口：频道信息、节目单、线路、频道与投电视合并为单一停靠在播放器旁的伴随窗口，支持自动跟随移动/缩放/隐藏、无焦点重开、全屏与窄屏回退内置抽屉及拖离后一键重新停靠",
			"补齐非触控板鼠标滚动与拖拽体验：节目单日期条支持普通滚轮横向滑动与左右箭头，日期条、节目单、频道、线路与投屏列表支持 6 DIP 阈值左键拖拽平移且不误触点击",
			"重构播放器底部控制栏浮层与交互：收归单一瞬态浮层状态机，取消悬停误弹音量条改为点击弹出带静音键的音量卡，支持菜单一键切换、画质连续调节、Esc 逐层退出与点视频空白处仅收浮层不误停播放",
			"播放器延迟徽标改用播放中继被动观测上游 TTFB 并限频平滑更新，消除长时间播放的计时漂移，并将列表测速缓存延长至 5 分钟",
		},
		NotesZHHant: []string{
			"修復 Windows 播放時右上角 EPG 卡片點擊無回應問題：卡片跨遙測與節目單重新整理保持穩定掛載，點擊直達當天即時節目單",
			"統一播放器伴隨導覽視窗：頻道資訊、節目單、線路、頻道與投電視合併為單一停靠在播放器旁的伴隨視窗，支援自動跟隨移動/縮放/隱藏、無焦點重開、全螢幕與窄螢幕回退內建抽屜及拖離後一鍵重新停靠",
			"補齊非觸控板滑鼠捲動與拖曳體驗：節目單日期列支援普通滾輪橫向滑動與左右箭頭，日期列、節目單、頻道、線路與投屏清單支援 6 DIP 門檻左鍵拖曳平移且不誤觸點擊",
			"重構播放器底部控制列浮層與互動：收歸單一暫態浮層狀態機，取消懸停誤彈音量列改為點擊彈出帶靜音鍵的音量卡，支援選單一鍵切換、畫質連續調節、Esc 逐層退出與點影片空白處僅收浮層不誤停播放",
			"播放器延遲徽標改用播放中繼被動觀測上游 TTFB 並限頻平滑更新，消除長時間播放的計時漂移，並將清單測速快取延長至 5 分鐘",
		},
		NotesEN: []string{
			"Fixed Windows top-right HUD EPG card clicks being dropped during telemetry/guide refreshes; the card now stays stably mounted and opens today's live EPG directly",
			"Unified player navigation (Info, EPG, Routes, Channels, Cast) into a single player-owned companion window docked beside the player with move/resize/hide follow, inactive redocking, fullscreen/narrow drawer fallback, and one-click re-dock after manual detach",
			"Added non-trackpad mouse horizontal wheel mapping (DY to DX) and 6-DIP axis-dominant click-drag panning across the EPG date strip, programme/channel/route/cast lists, and compact scrollable tabs without accidental click activation",
			"Overhauled bottom player dock menus and popovers under a single transient-surface controller: click-anchored volume card with explicit mute button, one-click A-to-B menu switching, continuous picture adjustment, layered Escape focus restoration, and video outside-click dismissal without toggling playback",
			"Switched player HUD latency reporting to passive relay upstream TTFB with throttled EMA smoothing (eliminating stopwatch drift) and extended preview latency cache TTL to 5 minutes",
		},
	},
	{
		Version: "0.1.11",
		Date:    "2026-12-09",
		NotesZH: []string{
			"全仓核心热路径实现 10x 至 14,000x+ 级提速：预览失效与测速淘汰消除锁内 SHA-256 与全表扫描，本地收藏解析、分屏预设、Swift 字幕检索、合并源切台、IPv6 淘汰、macOS 静态代理缓存、浏览器历史检索与 M3U 导出大幅降耗时与内存分配",
			"无损精简 Go 与 Swift 生产代码约 7,900+ 行：清理 22 个零引用 KSPlayer 冗余文件与 22 个跨包重复 Go 文件，统一代理校验、文件锁、子进程组与多窗口控件骨架",
			"经形式化不变量证明与多轮独立验证根治 34 项隐蔽缺陷：加固 inline data: HLS Steering 代理校验、KSPlayer 直播丢音轨防死锁与切核音轨保持、macOS 代理缓存线性化失效、预览测速唤醒、分屏休眠锁、窗口跨屏恢复与 theme.Scope 初始挂载",
			"全仓补齐 21,700+ 行属性、BFS 状态机与 Fuzz 回归测试（含 scan、i18n、updater、Swift 与 lobe-mygo），守住全部核心并发与边界不变量",
		},
		NotesZHHant: []string{
			"全倉核心熱路徑實現 10x 至 14,000x+ 級提速：預覽失效與測速淘汰消除鎖內 SHA-256 與全表掃描，本機收藏解析、分割預設、Swift 字幕檢索、合併來源切台、IPv6 淘汰、macOS 靜態代理快取、瀏覽器歷史檢索與 M3U 匯出大幅降耗時與記憶體分配",
			"無損精簡 Go 與 Swift 生產程式碼約 7,900+ 行：清理 22 個零引用 KSPlayer 冗餘檔案與 22 個跨套件重複 Go 檔案，統一代理校驗、檔案鎖、子處理程序群組與多視窗元件骨架",
			"經形式化不變量證明與多輪獨立驗證根治 34 項隱蔽缺陷：加固 inline data: HLS Steering 代理校驗、KSPlayer 直播丟音軌防死鎖與切核音軌保持、macOS 代理快取線性化失效、預覽測速喚醒、分割休眠鎖、視窗跨螢幕恢復與 theme.Scope 初始掛載",
			"全倉補齊 21,700+ 行屬性、BFS 狀態機與 Fuzz 回歸測試（含 scan、i18n、updater、Swift 與 lobe-mygo），守住全部核心並行與邊界不變量",
		},
		NotesEN: []string{
			"10x to 14,000x+ hot-path speedups across preview stale/latency LRU, local favorite ownership batching, split preset resolution, Swift subtitle binary search, merged-source EPG lookup, IPv6 eviction, macOS static-proxy origin caching, browser history search, and M3U export",
			"Removed ~7,900+ net lines of redundant Go and Swift production code (22 dead vendored KSPlayer files and 22 duplicated cross-package Go files) with zero feature or safety regressions",
			"Fixed 34 formally uncovered edge-case bugs including inline data: HLS Content Steering proxy confinement, KSPlayer live audio-dropout deadlock and cutover audio-track persistence, linearizable macOS proxy cache invalidation, preview wake starvation, split sleep-lock leak, maximized multi-monitor restore, and nil-initial theme.Scope attachment",
			"Added 21,700+ lines of property-based, BFS model-checking, and fuzz tests across Go, Swift, and lobe-mygo covering every historical bug class",
		},
	},
	{
		Version: "0.1.10",
		Date:    "2026-12-09",
		NotesZH: []string{
			"大幅优化切台与起播速度：点击频道立即显示加载反馈并取消后台预览探测，复用中继 HTTP 长连接、优化 macOS 系统代理缓存、加速 KSPlayer 首帧出图并完善音轨与有限点播进度恢复",
			"全面统一多窗口与组件动态主题作用域，侧边栏主入口更名为「主页」（兼容旧版启动页配置），修复多处浅深色切换残留、半透明材质与单按 Esc 关闭弹窗体验",
			"针对 Windows 11 高分屏与多窗口实机体验集中打磨：自动约束弹窗工作区边界防标题栏越界，修复视图样式实时切换、首次添加配置自动激活、分屏 F11 全屏与频道选择器横向排版",
			"修复设置页 DLNA 接收行对齐、备份范围弹窗底部裁切、Windows 保存与打开对话框默认目录落入 System32、清除预览图缓存后测速唤醒及 13 语言 RTL 与错误提示本地化",
		},
		NotesZHHant: []string{
			"大幅優化切台與起播速度：點擊頻道立即顯示載入回饋並取消背景預覽探測，重用中繼 HTTP 長連線、優化 macOS 系統代理快取、加速 KSPlayer 首幀出圖並完善音軌與有限點播進度恢復",
			"全面統一多視窗與元件動態主題作用域，側邊欄主入口更名為「主頁」（相容舊版啟動頁設定），修復多處淺深色切換殘留、半透明材質與單按 Esc 關閉彈窗體驗",
			"針對 Windows 11 高分屏與多視窗實機體驗集中打磨：自動約束彈窗工作區邊界防標題列越界，修復檢視樣式即時切換、首次新增設定檔自動啟用、分割畫面 F11 全螢幕與頻道選擇器橫向排版",
			"修復設定頁 DLNA 接收列對齊、備份範圍彈窗底部裁切、Windows 儲存與開啟對話方塊預設目錄落入 System32、清除預覽圖快取後測速喚醒及 13 語言 RTL 與錯誤提示在地化",
		},
		NotesEN: []string{
			"Faster channel zapping and startup: instant loading feedback with preview probe cancellation, warm relay HTTP connection reuse, accurate macOS PAC proxy caching, faster KSPlayer first-frame display, and reliable audio-track and VOD progress restore",
			"Unified reactive theme scopes across all windows and widgets, renamed the primary navigation tab to Home while keeping legacy settings compatible, and fixed single-Escape dismissal on cards, episodes, dropdowns, and selects",
			"Windows 11 high-DPI and multi-window polish: clamped secondary window bounds inside the display work area, fixed live grid/list/compact view switching, first-config auto-activation, Split View F11 fullscreen, and horizontal split-picker rows",
			"Fixed Settings DLNA receiver row alignment, backup scope modal bottom clipping, Windows Save/Open dialogs defaulting to System32, latency probe wakeups after clearing preview cache, and 13-locale RTL and error localization",
		},
	},
	{
		Version: "0.1.9",
		Date:    "2026-12-08",
		NotesZH: []string{
			"两万频道规模下的主界面同步、播放器状态刷新、按位 UI 信号分发、弹窗与收藏判定全面提速，大幅降低内存占用与卡顿",
			"EPG XMLTV 流式解析、多语言词库查表、本地媒体转发泵、字幕剥离与 SQLite 备份合并导入实现数倍至数十倍性能提升",
			"全面精简自有代码 2.7 万余行，合并 113 个多语言字典文件为单文件内嵌并重构多窗口、弹窗与配置页重复逻辑",
			"修复跨系统快捷键保存丢失与写库回滚、命名代理并发防复活、线路抽屉代理超时同步、隐藏分屏瓦片息屏策略、DLNA 切曲实时验轨、LL-HLS 交付指令线性化与 TXT 引号解析等 8 项边界缺陷",
		},
		NotesZHHant: []string{
			"兩萬頻道規模下的主介面同步、播放器狀態重新整理、按位 UI 訊號分發、彈窗與收藏判定全面提速，大幅降低記憶體佔用與卡頓",
			"EPG XMLTV 串流解析、多語言詞庫查表、本機媒體轉發泵、字幕剝離與 SQLite 備份合併匯入實現數倍至數十倍效能提升",
			"全面精簡自有程式碼 2.7 萬餘行，合併 113 個多語言字典檔案為單檔案內嵌並重構多視窗、彈窗與設定頁重複邏輯",
			"修復跨系統快捷鍵儲存遺失與寫庫回滾、命名代理並發防復活、線路抽屜代理逾時同步、隱藏分屏畫面息屏策略、DLNA 切曲即時驗軌、LL-HLS 交付指令線性化與 TXT 引號解析等 8 項邊界缺陷",
		},
		NotesEN: []string{
			"Massive speedups across 20k-channel catalog sync, player chrome projection, per-bit UI signal dispatch, modal gating, and favorite lookups with near-zero hot-path allocations",
			"Up to 4x-50x faster streaming XMLTV EPG parsing, 13-language i18n lookup, local media relay I/O pump, caption markup stripping, and SQLite backup merge imports",
			"Trimmed over 27,000 lines of first-party boilerplate by collapsing 113 i18n dictionary files into a single embedded catalog.tsv and unifying window, modal, and catalog UI builders",
			"Fixed 8 verified edge-case bugs including cross-OS shortcut preservation & write-failure rollback, atomic named-proxy updates, Routes drawer proxy-edit invalidation, hidden split-tile sleep policy, live DLNA seek track verification, linearized LL-HLS pre-open retirement, and quoted TXT option parsing",
		},
	},
	{
		Version: "0.1.8",
		Date:    "2026-12-08",
		NotesZH: []string{
			"全量迁移至 MyGo 1.0 保留式响应式 UI 架构，界面重绘更稳、组件交互与 RTL 布局全面完善",
			"Linux 桌面端升级至 GTK 4.14 与 WebKitGTK 6.0，并新增可选「按视频比例调整窗口」开关与多版本更新日志",
			"全面修复 DLNA 投屏切曲拖拽、ApplePlayer 缩略图取消、macOS 遮挡自动释放防息屏与 HLS/DASH 压缩流校验问题",
			"全面加固 Stalker 过期会话自动恢复、M3U/TXT 源解析与备份清洗、字幕内存上限、快捷键跨平台区分及 13 语言校验提示",
		},
		NotesZHHant: []string{
			"全量遷移至 MyGo 1.0 保留式響應式 UI 架構，介面重繪更穩、元件互動與 RTL 佈局全面完善",
			"Linux 桌面端升級至 GTK 4.14 與 WebKitGTK 6.0，並新增可選「依影片比例調整視窗」開關與多版本更新日誌",
			"全面修復 DLNA 投屏切曲拖曳、ApplePlayer 縮圖取消、macOS 遮擋自動釋放防息屏與 HLS/DASH 壓縮串流校驗問題",
			"全面加固 Stalker 過期工作階段自動恢復、M3U/TXT 來源解析與備份清洗、字幕記憶體上限、快捷鍵跨平台區分及 13 語言校驗提示",
		},
		NotesEN: []string{
			"Migrated the entire desktop UI and lobe-mygo widget kit to MyGo 1.0 retained reactive architecture with full RTL support",
			"Upgraded Linux desktop to GTK 4.14 & WebKitGTK 6.0; added optional auto-fit player window setting and versioned release notes",
			"Fixed DLNA cast track-advance seek handling, cancellable ApplePlayer thumbnails, macOS occluded-window sleep release, and gzip stream validation",
			"Hardened Stalker session recovery, M3U/TXT parsing and backup sanitization, subtitle memory caps, cross-OS Ctrl/Cmd shortcuts, and 13-language validation hints",
		},
	},
	{
		Version: "0.1.7",
		Date:    "2026-12-07",
		NotesZH: []string{
			"Windows 右侧顶栏窗口拖拽修复",
			"Windows 繁体中文清晰字体优化",
			"频道与点播/剧集卡片纵横比锁定、多画面分屏布局对齐",
			"直播 LIVE 徽章三态识别与 libmpv 起播缓冲优化",
		},
		NotesZHHant: []string{
			"Windows 右側頂欄視窗拖曳修復",
			"Windows 繁體中文清晰字體優化",
			"頻道與點播/劇集卡片縱橫比鎖定、多畫面分屏佈局對齊",
			"直播 LIVE 徽章三態識別與 libmpv 起播緩衝優化",
		},
		NotesEN: []string{
			"Fixed window dragging from the right side of the Windows title bar",
			"Sharper Traditional Chinese font rendering on Windows",
			"Locked channel and VOD/series card aspect ratios; aligned multi-view split layouts",
			"Three-state LIVE badge detection and faster libmpv startup buffering",
		},
	},
	{
		Version: "0.1.6",
		Date:    "2026-12-06",
		NotesZH: []string{
			"全仓热路径提速与死代码精简",
			"分屏缩放音频归属与迷你窗恢复修复",
			"ASS 内嵌字幕定位、HLS 断点字幕与休眠唤醒直播重连增强",
			"临时目录安全回收与 DLNA 防护加固",
		},
		NotesZHHant: []string{
			"全倉熱路徑提速與死程式碼精簡",
			"分屏縮放音訊歸屬與迷你窗恢復修復",
			"ASS 內嵌字幕定位、HLS 斷點字幕與休眠喚醒直播重連增強",
			"臨時目錄安全回收與 DLNA 防護加固",
		},
		NotesEN: []string{
			"Faster hot paths across the codebase and leaner dead-code removal",
			"Fixed split-screen zoom audio ownership and mini-window bounds restoration",
			"Better ASS embedded subtitle positioning, HLS subtitle resume, and live reconnects after sleep",
			"Safer temporary-directory reclamation and hardened DLNA protections",
		},
	},
	{
		Version: "0.1.5",
		Date:    "2026-12-04",
		NotesZH: []string{
			"字幕时间偏移、无缝循环与回看控制增强",
			"时移 EPG 对齐与快捷键提示完善",
			"WebDAV 目录探测与分享链接兼容性改进",
		},
		NotesZHHant: []string{
			"字幕時間偏移、無縫循環與回看控制增強",
			"時移 EPG 對齊與快捷鍵提示完善",
			"WebDAV 目錄探測與分享連結相容性改進",
		},
		NotesEN: []string{
			"Enhanced subtitle timing offsets, seamless looping and catch-up controls",
			"Improved timeshift EPG alignment and shortcut hints",
			"Better WebDAV directory probing and share-link compatibility",
		},
	},
	{
		Version: "0.1.4",
		Date:    "2026-12-03",
		NotesZH: []string{
			"Windows 播放与安装包校验修复",
			"Linux 打包依赖完善",
			"播放器与设置页多项交互细节修正",
		},
		NotesZHHant: []string{
			"Windows 播放與安裝包校驗修復",
			"Linux 打包依賴完善",
			"播放器與設定頁多項互動細節修正",
		},
		NotesEN: []string{
			"Fixed playback and installer verification on Windows",
			"Completed Linux packaging dependencies",
			"Polished many player and Settings interactions",
		},
	},
	{
		Version: "0.1.3",
		Date:    "2026-12-02",
		NotesZH: []string{
			"内置嗅探浏览器新增多站点规则与 SPA 复探",
			"点播进度条拖动与内嵌翻译字幕提取",
			"全平台直连 HTTPS 证书校验与 13 语种完善",
		},
		NotesZHHant: []string{
			"內建嗅探瀏覽器新增多站點規則與 SPA 復探",
			"點播進度條拖曳與內嵌翻譯字幕提取",
			"全平台直連 HTTPS 憑證校驗與 13 語種完善",
		},
		NotesEN: []string{
			"Multi-site rules and SPA re-detection in the built-in sniffer browser",
			"Drag-to-seek on the VOD progress bar and embedded translated subtitle extraction",
			"Direct HTTPS certificate validation on all platforms and polished 13-language UI",
		},
	},
	{
		Version: "0.1.2",
		Date:    "2026-12-01",
		NotesZH: []string{
			"视频渲染与旋转方向适配修复",
			"Windows libmpv 稳定性改进",
			"订阅与备份导出可靠性提升",
		},
		NotesZHHant: []string{
			"影片渲染與旋轉方向適配修復",
			"Windows libmpv 穩定性改進",
			"訂閱與備份匯出可靠性提升",
		},
		NotesEN: []string{
			"Fixed video rendering and rotation orientation",
			"Improved libmpv stability on Windows",
			"More reliable subscription and backup exports",
		},
	},
	{
		Version: "0.1.1",
		Date:    "2026-12-01",
		NotesZH: []string{
			"Windows 与 Linux 内嵌字幕支持",
			"早期拖动跳转与多画面分屏修复",
			"GBK 编码 XMLTV 节目单解析优化",
		},
		NotesZHHant: []string{
			"Windows 與 Linux 內嵌字幕支援",
			"早期拖曳跳轉與多畫面分屏修復",
			"GBK 編碼 XMLTV 節目表解析優化",
		},
		NotesEN: []string{
			"Embedded subtitle support on Windows and Linux",
			"Early drag-to-seek and multi-view split fixes",
			"Better GBK-encoded XMLTV guide parsing",
		},
	},
	{
		Version: "0.1.0",
		Date:    "2026-11-30",
		NotesZH: []string{
			"首个跨平台桌面版本，内置 13 种界面语言、AI 实时字幕识别翻译、多源订阅管理、回看、多画面分屏、DLNA 投屏及内置嗅探浏览器",
		},
		NotesZHHant: []string{
			"首個跨平台桌面版本，內建 13 種介面語言、AI 即時字幕辨識翻譯、多源訂閱管理、回看、多畫面分屏、DLNA 投屏及內建嗅探瀏覽器",
		},
		NotesEN: []string{
			"First cross-platform desktop release with 13 UI languages, AI live subtitle recognition and translation, multi-source subscription management, catch-up, multi-view split screen, DLNA casting and a built-in sniffer browser",
		},
	},
}

// aboutReleaseNotesForLanguage picks the release notes matching the UI language
// setting: Simplified Chinese, Traditional Chinese (including Hong Kong), and
// English for every other locale.
func aboutReleaseNotesForLanguage(r aboutRelease, langSetting string) []string {
	switch i18n.ResolveLanguage(langSetting) {
	case i18n.LangZhHans:
		return r.NotesZH
	case i18n.LangZhHant, i18n.LangZhHK:
		return r.NotesZHHant
	default:
		return r.NotesEN
	}
}
