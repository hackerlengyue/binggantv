package i18n

// dictViRound60 covers the Round 60 native player HUD additions in Vietnamese.
var dictViRound60 = map[string]string{
	"网速":   "Tốc độ mạng",
	"正在缓冲": "Đang đệm",
	"丢帧":   "Rớt khung",
	"已静音":  "Đã tắt tiếng",
	"音画偏移": "Độ lệch âm thanh",
	"软解":   "Giải mã phần mềm",
	"画中画不可用，已切换迷你窗口": "Không hỗ trợ hình trong hình; đã chuyển sang cửa sổ thu nhỏ",
	"隔空播放":    "AirPlay",
	"剩 %d 分钟": "Còn %d phút",
	"原生引擎初始化失败，已切换兼容模式": "Khởi tạo bộ máy gốc thất bại; đã chuyển sang chế độ tương thích",
	"已结束":           "Đã kết thúc",
	"剩不到 1 分钟":      "Còn dưới 1 phút",
	"剩 %d 小时":       "Còn %d giờ",
	"剩 %d 小时 %d 分钟": "Còn %d giờ %d phút",
	"当前发声：无":        "Âm thanh đang phát: Không",
	"已生效":           "Đang bật",
	"已回退":           "Chế độ dự phòng",
	"需要更高系统版本":      "Cần hệ điều hành mới hơn",
}

func init() {
	for k, v := range dictViRound60 {
		dictVi[k] = v
	}
}
