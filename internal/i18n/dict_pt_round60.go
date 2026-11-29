package i18n

// dictPtRound60 covers the Round 60 native player HUD additions in Portuguese.
var dictPtRound60 = map[string]string{
	"网速":   "Velocidade da rede",
	"正在缓冲": "Armazenando em buffer",
	"丢帧":   "Descartados",
	"已静音":  "Silenciado",
	"音画偏移": "Deslocamento de áudio",
	"软解":   "Decodificação por software",
	"画中画不可用，已切换迷你窗口": "Imagem em imagem indisponível; alternado para a mini janela",
	"隔空播放":    "AirPlay",
	"剩 %d 分钟": "Faltam %d min",
	"原生引擎初始化失败，已切换兼容模式": "Falha ao iniciar o mecanismo nativo; alternado para o modo de compatibilidade",
	"已结束":           "Encerrado",
	"剩不到 1 分钟":      "Falta menos de 1 min",
	"剩 %d 小时":       "Faltam %d h",
	"剩 %d 小时 %d 分钟": "Faltam %d h %d min",
	"当前发声：无":        "Áudio ativo: nenhum",
	"已生效":           "Ativo",
	"已回退":           "Alternativo",
	"需要更高系统版本":      "Requer SO mais recente",
}

func init() {
	for k, v := range dictPtRound60 {
		dictPt[k] = v
	}
}
