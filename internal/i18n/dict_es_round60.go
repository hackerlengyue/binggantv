package i18n

// dictEsRound60 covers the Round 60 native player HUD additions in Spanish.
var dictEsRound60 = map[string]string{
	"网速":   "Velocidad de red",
	"正在缓冲": "Almacenando en búfer",
	"丢帧":   "Perdidos",
	"已静音":  "Silenciado",
	"音画偏移": "Desfase de audio",
	"软解":   "Decodificación por software",
	"画中画不可用，已切换迷你窗口": "Imagen en imagen no disponible; se cambió a la mini ventana",
	"隔空播放":    "AirPlay",
	"剩 %d 分钟": "Quedan %d min",
	"原生引擎初始化失败，已切换兼容模式": "Error al iniciar el motor nativo; se cambió al modo de compatibilidad",
	"已结束":           "Finalizado",
	"剩不到 1 分钟":      "Queda menos de 1 min",
	"剩 %d 小时":       "Quedan %d h",
	"剩 %d 小时 %d 分钟": "Quedan %d h %d min",
	"当前发声：无":        "Audio activo: ninguno",
	"已生效":           "Activo",
	"已回退":           "Modo alternativo",
	"需要更高系统版本":      "Requiere un SO más reciente",
}

func init() {
	for k, v := range dictEsRound60 {
		dictEs[k] = v
	}
}
