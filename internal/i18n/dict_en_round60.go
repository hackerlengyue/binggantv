package i18n

// dictEnRound60 covers the Round 60 native player additions: the buffering
// capsule state word, dropped-frame and volume/mute gesture HUD labels, the
// audio-offset OSD, hardware/software decode badges, the native-engine
// compatibility fallback notice, Picture-in-Picture and AirPlay labels, and
// the compact EPG remaining-time labels used by the live capsule.
var dictEnRound60 = map[string]string{
	"正在缓冲": "Buffering",
	"丢帧":   "Dropped",
	"已静音":  "Muted",
	"音画偏移": "Audio Offset",
	"软解":   "SW Decode",
	"画中画不可用，已切换迷你窗口": "Picture in Picture unavailable; switched to mini window",
	"隔空播放":    "AirPlay",
	"剩 %d 分钟": "%d min left",
	"原生引擎初始化失败，已切换兼容模式": "Native engine initialization failed; switched to compatibility mode",
	"已结束":           "Ended",
	"剩不到 1 分钟":      "Less than 1 min left",
	"剩 %d 小时":       "%d h left",
	"剩 %d 小时 %d 分钟": "%d h %d min left",
	"AirPlay 投屏":    "AirPlay",
	"DLNA 投电视":      "DLNA Cast",
	"全屏":            "Full Screen",
	"原生播放器":         "Native Player",
	"原生播放器已停止输出":    "Native player stopped outputting",
	"画中画":           "Picture in Picture",
	"直播源返回 404，频道可能已下线或链接已失效":      "Stream returned 404; channel may be offline or expired",
	"直播源拒绝访问 (403)，可能需要特定请求头或地区权限": "Stream access denied (403); custom headers or region access may be required",
	"直播源鉴权失败 (401)，请检查账号或请求头设置":    "Stream authentication failed (401); check credentials or headers",
	"连接直播源超时，请检查网络或尝试切换线路":         "Stream connection timed out; check your network or switch route",
	"无法连接到直播源服务器，请检查网络或代理设置":       "Unable to reach stream server; check network or proxy settings",
	"当前发声：无":   "Active audio: None",
	"已生效":      "Active",
	"已回退":      "Fallback",
	"需要更高系统版本": "Requires newer OS",
}
