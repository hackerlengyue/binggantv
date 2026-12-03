package i18n

func init() {
	mergeInto(dictEn, map[string]string{
		// Player subtitle extraction & FusionSync status labels.
		"媒体地址不可用":   "Media URL unavailable",
		"所有线路均无法播放": "All routes failed to play",
		"正在同步音画":    "Syncing A/V",
		"已同步":       "Synced",
		"未微调":       "Uncalibrated",
		"音频提前 %dms": "Audio ahead %dms",
		"音频延后 %dms": "Audio behind %dms",

		// DLNA casting errors and relay diagnostics.
		"增强投屏中继未提供电视可访问的局域网地址":          "Enhanced cast relay did not provide a LAN address reachable by the TV",
		"设备暂不支持查询当前曲目，已达到预加载保留上限":       "This device does not support querying the current track, and the preload retention limit has been reached",
		"该设备正在被另一个投屏占用，请先结束当前投屏。":       "This device is currently in use by another cast session. Please stop the current cast first.",
		"停止投屏失败。请检查设备网络连接，或在投屏设备上停止播放。": "Failed to stop casting. Please check the device's network connection or stop playback on the cast device.",
		"投屏设备控制地址无效":                    "Invalid cast device control URL",
		"投屏设备未提供音量控制":                   "The cast device does not support volume control",
		"投屏设备不支持设置下一集":                  "The cast device does not support preloading the next item",

		// EPG, bookmark limit, and browser address-bar validation.
		"请输入有效的 http:// 或 https:// 地址": "Enter a valid http:// or https:// URL",
		"网页书签数量已达上限（100 个）":            "Maximum number of web bookmarks reached (100)",
		"不支持本地文件地址":                    "Local file paths are not supported",
		"不支持 %s: 网页地址":                 "%s: web addresses are not supported",
		"不支持直接打开 %s: 协议的地址":            "Directly opening %s: protocol addresses is not supported",
		"网页地址无效：格式错误":                  "Invalid web address: malformed URL",
		"仅支持 http/https 网页地址：%q":       "Only http/https web addresses are supported: %q",
		"仅支持 http/https 网页地址：":         "Only http/https web URLs are supported: ",
		"网页地址缺少主机名":                    "Web address is missing a hostname",
		"网页地址端口无效":                     "Invalid port in web address",
		"网页地址不能为空":                     "Web address cannot be empty",
		"网页地址不能包含反斜杠":                  "Web address cannot contain backslashes",
		"不支持 javascript: 网页地址":         "javascript: web addresses are not supported",
		"不支持 data: 网页地址":               "data: web addresses are not supported",
		"不支持 file: 本地文件地址":             "file: local file paths are not supported",
		"检测到 Xtream Codes 频道地址":        "Xtream Codes channel URL detected",
	})
}
