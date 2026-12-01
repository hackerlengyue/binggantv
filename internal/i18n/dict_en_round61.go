package i18n

// dictEnRound61 covers the Round 61 audit additions: destructive batch-delete
// confirmations, DLNA cast states, AirPlay and subtitle translation notices,
// ASR status reasons, the recent-playback empty state, global search summary,
// external Infuse action, subtitle colour swatches and the open-source credit
// role descriptions shown on the About page.
var dictEnRound61 = map[string]string{
	"不支持自动检测该地址": "Automatic detection is unavailable for this address",

	"用 PotPlayer 打开":  "Open in PotPlayer",
	"用 mpv 打开":        "Open in mpv",
	"使用 PotPlayer 打开": "Open in PotPlayer",
	"使用 mpv 打开":       "Open in mpv",

	"删除选中频道？": "Delete selected channels?",
	"删除后无法恢复，确定删除选中的 %d 个频道吗？": "This cannot be undone. Delete the %d selected channels?",
	"删除选中配置？": "Delete selected configs?",
	"删除后无法恢复，确定删除选中的 %d 项配置吗？": "This cannot be undone. Delete the %d selected configs?",

	"准备中": "Preparing",
	"投屏中": "Casting",
	"停止中": "Stopping",
	"空闲":  "Idle",

	"系统 AirPlay 暂不可用": "System AirPlay is currently unavailable",
	"字幕翻译失败：":         "Subtitle translation failed: ",

	"模型未选择":        "No model selected",
	"模型目录不存在":      "Model directory not found",
	"缺 tokens.txt": "Missing tokens.txt",
	"缺少模型权重文件":     "Missing model weight files",
	"模型类型不支持":      "Unsupported model type",
	"模型初始化失败":      "Model initialization failed",

	"最近播放为空":             "No recent playback",
	"找到 %d 个频道 · %d 个配置": "Found %d channels · %d configs",
	"用 Infuse 打开":        "Open in Infuse",
	"频道编辑窗口已关闭或已切换，已取消台标导入": "Channel editor was closed or switched; logo import canceled",

	"浅灰": "Light gray",
	"黑色": "Black",
	"深灰": "Dark gray",
	"深蓝": "Dark blue",

	"跨平台 GPU 渲染与原生桌面 UI 框架":      "Cross-platform GPU rendering and native desktop UI framework",
	"现代化桌面设计系统与组件库":              "Modern desktop design system and component library",
	"macOS 原生硬件解码与流媒体播放引擎":       "Native macOS hardware decoding and streaming playback engine",
	"Windows 与 Linux 平台原生硬件播放引擎": "Native hardware playback engine for Windows and Linux",
	"本地离线与流式语音识别及标点恢复引擎":         "Local offline and streaming speech recognition with punctuation restoration",
	"零 CGO 嵌入式 SQLite 本地数据库引擎":   "Zero-CGO embedded SQLite local database engine",
	"高性能 JSON 序列化与基础工具库":         "High-performance JSON serialization and utility library",
	"零 CGO 动态库调用桥接层":             "Zero-CGO dynamic library calling bridge",
	"EPG 与数据流高性能压缩解压库":           "High-performance compression library for EPG and data streams",
	"播放列表与字幕文本字符编码自动检测":          "Automatic character encoding detection for playlists and subtitle text",
	"开源矢量界面图标集":                  "Open-source vector interface icon set",

	"正在删除模型：":          "Deleting model: ",
	"正在切换投屏接收状态…":      "Changing cast receiver state…",
	"正在读取本地模型…":        "Loading local models…",
	"首次打开需要扫描模型目录，请稍候": "Scanning the model folder on first open. Please wait.",
	"外挂字幕":             "External subtitles",

	// Round 70 BUG-067: the browser's recovery card and its WebView2 notices.
	"WebView2 未能在限定时间内启动完成，请选择重试重新启动。":          "WebView2 did not finish starting in time. Select Retry to start it again.",
	"Microsoft Edge WebView2 运行时不可用，请安装或修复后重试。": "Microsoft Edge WebView2 Runtime is unavailable. Install or repair it, then retry.",
	"下载 WebView2 运行时":    "Download WebView2 Runtime",
	"页面加载已停止，请选择重试重新加载。": "Page loading was stopped. Select Retry to load it again.",

	// Round 70 BUG-068: player subtitle picker, DLNA preload, retry, and PiP notices.
	"已请求投屏设备预载：":      "Requested cast device to preload: ",
	"请先开始投屏，再预载下一频道":  "Start casting before preloading the next channel",
	"播放列表中没有可预载的下一频道": "No next channel in the playlist to preload",
	"下一频道需要经代理访问或发送自定义请求头，请开启「增强投屏」后再预载":   "The next channel needs proxy access or custom headers. Enable Enhanced Casting before preloading.",
	"下一频道包含独立音视频流，请开启「增强投屏」后再预载":           "The next channel has separate audio and video streams. Enable Enhanced Casting before preloading.",
	"下一频道需要特定的 header 才可以播放，请开启「增强投屏」后再预载": "The next channel requires specific headers to play. Enable Enhanced Casting before preloading.",
	"，正在切换系统引擎重试...":                       ", switching to the system engine to retry...",
	"当前引擎不支持画中画":                           "Picture-in-Picture is not supported by the current engine",
	"饼干TV":                                 "Cookie TV",

	// Round 70 BUG-176: Settings -> Network renders the detected stack label
	// through tr() instead of netx.NetworkStatus.DisplayName's raw Chinese.
	"检测中":            "Checking",
	"仅 IPv4":         "IPv4 only",
	"仅 IPv6":         "IPv6 only",
	"IPv4 / IPv6 双栈": "IPv4 / IPv6 dual stack",
	"网络不可用":          "Network unavailable",
	"等待网络连接":         "Waiting for a network connection",
	"请输入有效的 MAC 地址（如 00:1A:79:00:00:01）": "Enter a valid MAC address (for example, 00:1A:79:00:00:01)",
}
