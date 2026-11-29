package i18n

// dictTrRound60 covers the Round 60 native player HUD additions in Turkish.
var dictTrRound60 = map[string]string{
	"网速":   "Ağ hızı",
	"正在缓冲": "Arabelleğe alınıyor",
	"丢帧":   "Düşen",
	"已静音":  "Sessiz",
	"音画偏移": "Ses kayması",
	"软解":   "Yazılım kod çözme",
	"画中画不可用，已切换迷你窗口": "Resim içinde resim kullanılamıyor; mini pencereye geçildi",
	"隔空播放":    "AirPlay",
	"剩 %d 分钟": "%d dk kaldı",
	"原生引擎初始化失败，已切换兼容模式": "Yerel motor başlatılamadı; uyumluluk moduna geçildi",
	"已结束":           "Bitti",
	"剩不到 1 分钟":      "1 dakikadan az kaldı",
	"剩 %d 小时":       "%d sa kaldı",
	"剩 %d 小时 %d 分钟": "%d sa %d dk kaldı",
	"当前发声：无":        "Etkin ses: Yok",
	"已生效":           "Etkin",
	"已回退":           "Yedek mod",
	"需要更高系统版本":      "Daha yeni işletim sistemi gerekir",
}

func init() {
	for k, v := range dictTrRound60 {
		dictTr[k] = v
	}
}
