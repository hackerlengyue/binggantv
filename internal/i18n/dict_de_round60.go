package i18n

// dictDeRound60 covers the Round 60 native player HUD additions in German.
var dictDeRound60 = map[string]string{
	"网速":   "Netzgeschwindigkeit",
	"正在缓冲": "Puffern",
	"丢帧":   "Verworfen",
	"已静音":  "Stumm",
	"音画偏移": "Audio-Versatz",
	"软解":   "Software-Dekodierung",
	"画中画不可用，已切换迷你窗口": "Bild-in-Bild nicht verfügbar; zum Mini-Fenster gewechselt",
	"隔空播放":    "AirPlay",
	"剩 %d 分钟": "Noch %d Min.",
	"原生引擎初始化失败，已切换兼容模式": "Initialisierung der nativen Engine fehlgeschlagen; zum Kompatibilitätsmodus gewechselt",
	"已结束":           "Beendet",
	"剩不到 1 分钟":      "Noch weniger als 1 Min.",
	"剩 %d 小时":       "Noch %d Std.",
	"剩 %d 小时 %d 分钟": "Noch %d Std. %d Min.",
	"当前发声：无":        "Aktives Audio: Keines",
	"已生效":           "Aktiv",
	"已回退":           "Fallback",
	"需要更高系统版本":      "Neuere OS-Version erforderlich",
}

func init() {
	for k, v := range dictDeRound60 {
		dictDe[k] = v
	}
}
