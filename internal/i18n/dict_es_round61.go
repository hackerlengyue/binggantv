package i18n

// dictEsRound61 covers the Round 61 audit additions in Spanish.
var dictEsRound61 = map[string]string{
	"已刷新全部 %d 个配置":             "Se actualizaron todas las configuraciones (%d)",
	"已跳过 %d 个已变更的配置":           "Se omitieron las configuraciones modificadas (%d)",
	"已刷新 %d 个配置，%d 个跳过":        "Configuraciones actualizadas: %d, omitidas: %d",
	"已刷新 %d 个配置，%d 个失败，%d 个跳过": "Configuraciones actualizadas: %d, fallidas: %d, omitidas: %d",
	"已刷新 %d 个配置，%d 个失败":        "Configuraciones actualizadas: %d, fallidas: %d",
	"%d 个配置刷新失败，%d 个跳过":        "Fallos de actualización: %d, configuraciones omitidas: %d",
	"%d 个配置刷新失败":               "Fallos de actualización: %d",
	"刷新中":                      "Actualizando",
	"正在刷新 %d 个配置...":           "Actualizando configuraciones (%d)…",
	"正在自动刷新 %d 个配置...":         "Actualizando configuraciones automáticamente (%d)…",
	"选择直播源文件":                  "Seleccionar un archivo de fuentes en directo",
	"直播源列表":                    "Listas de fuentes en directo",
	"选择本地视频文件":                 "Seleccionar un archivo de vídeo local",
	"视频文件":                     "Archivos de vídeo",
	"打开文件对话框失败：":               "No se pudo abrir el selector de archivos: ",
	"保存失败：":                    "No se pudo guardar: ",
	"选择视频文件失败：":                "No se pudo seleccionar el archivo de vídeo: ",
	"导入本地文件失败：":                "No se pudo importar el archivo local: ",

	"用 PotPlayer 打开":  "Abrir en PotPlayer",
	"用 mpv 打开":        "Abrir en mpv",
	"使用 PotPlayer 打开": "Abrir en PotPlayer",
	"使用 mpv 打开":       "Abrir en mpv",
	"用 VLC 打开":        "Abrir en VLC",
	"使用 VLC 打开":       "Abrir en VLC",
	"用 IINA 打开":       "Abrir en IINA",
	"使用 IINA 打开":      "Abrir en IINA",
	"外部播放器":           "Reproductor externo",
	"最小化":             "Minimizar",
	"最大化":             "Maximizar",
	"还原窗口":            "Restaurar ventana",
	"关闭窗口":            "Cerrar ventana",
	"帮助":              "Ayuda",

	"删除选中频道？": "¿Eliminar los canales seleccionados?",
	"删除后无法恢复，确定删除选中的 %d 个频道吗？": "Esta acción no se puede deshacer. ¿Eliminar los %d canales seleccionados?",
	"删除选中配置？": "¿Eliminar las configuraciones seleccionadas?",
	"删除后无法恢复，确定删除选中的 %d 项配置吗？": "Esta acción no se puede deshacer. ¿Eliminar las %d configuraciones seleccionadas?",

	"准备中": "Preparando",
	"投屏中": "Emitiendo",
	"停止中": "Deteniendo",
	"空闲":  "Inactivo",

	"系统 AirPlay 暂不可用": "AirPlay del sistema no está disponible en este momento",
	"字幕翻译失败：":         "Error al traducir los subtítulos: ",

	"模型未选择":        "Ningún modelo seleccionado",
	"模型目录不存在":      "El directorio del modelo no existe",
	"缺 tokens.txt": "Falta tokens.txt",
	"缺少模型权重文件":     "Faltan los archivos de pesos del modelo",
	"模型类型不支持":      "Tipo de modelo no compatible",
	"模型初始化失败":      "Error al inicializar el modelo",

	"最近播放为空":             "No hay reproducciones recientes",
	"找到 %d 个频道 · %d 个配置": "Se encontraron %d canales · %d configuraciones",
	"用 Infuse 打开":        "Abrir en Infuse",
	"频道编辑窗口已关闭或已切换，已取消台标导入": "La ventana de edición del canal se cerró o cambió; se canceló la importación del logotipo",

	"浅灰": "Gris claro",
	"黑色": "Negro",
	"深灰": "Gris oscuro",
	"深蓝": "Azul oscuro",

	"跨平台 GPU 渲染与原生桌面 UI 框架":      "Renderizado GPU multiplataforma y marco de interfaz de escritorio nativo",
	"现代化桌面设计系统与组件库":              "Sistema de diseño de escritorio moderno y biblioteca de componentes",
	"macOS 原生硬件解码与流媒体播放引擎":       "Motor nativo de decodificación por hardware y reproducción en streaming para macOS",
	"Windows 与 Linux 平台原生硬件播放引擎": "Motor de reproducción por hardware nativo para Windows y Linux",
	"本地离线与流式语音识别及标点恢复引擎":         "Motor local de reconocimiento de voz sin conexión y en streaming con restauración de puntuación",
	"零 CGO 嵌入式 SQLite 本地数据库引擎":   "Motor de base de datos local SQLite integrado sin CGO",
	"高性能 JSON 序列化与基础工具库":         "Biblioteca de serialización JSON y utilidades de alto rendimiento",
	"零 CGO 动态库调用桥接层":             "Puente de llamadas a bibliotecas dinámicas sin CGO",
	"EPG 与数据流高性能压缩解压库":           "Biblioteca de compresión de alto rendimiento para EPG y flujos de datos",
	"播放列表与字幕文本字符编码自动检测":          "Detección automática de codificación de caracteres en listas de reproducción y textos de subtítulos",
	"开源矢量界面图标集":                  "Conjunto de iconos vectoriales de código abierto para la interfaz",

	"正在删除模型：":          "Eliminando modelo: ",
	"正在切换投屏接收状态…":      "Cambiando el estado del receptor de emisiones…",
	"正在读取本地模型…":        "Cargando modelos locales…",
	"首次打开需要扫描模型目录，请稍候": "La primera vez se examina la carpeta de modelos. Espera un momento.",
	"外挂字幕":             "Subtítulos externos",

	// Round 70 BUG-067: the browser's recovery card and its WebView2 notices.
	"WebView2 未能在限定时间内启动完成，请选择重试重新启动。":          "WebView2 no terminó de iniciarse a tiempo. Selecciona Reintentar para iniciarlo de nuevo.",
	"Microsoft Edge WebView2 运行时不可用，请安装或修复后重试。": "El entorno de ejecución Microsoft Edge WebView2 no está disponible. Instálalo o repáralo y vuelve a intentarlo.",
	"下载 WebView2 运行时":    "Descargar el entorno WebView2",
	"页面加载已停止，请选择重试重新加载。": "Se detuvo la carga de la página. Selecciona Reintentar para cargarla de nuevo.",

	// Round 70 BUG-068: player subtitle picker, DLNA preload, retry, and PiP notices.
	"选择外挂字幕文件":                  "Seleccionar archivo de subtítulos externo",
	"字幕文件 (SRT / WebVTT / ASS)": "Archivos de subtítulos (SRT / WebVTT / ASS)",
	"已请求投屏设备预载：":                "Se solicitó al dispositivo de transmisión precargar: ",
	"请先开始投屏，再预载下一频道":            "Inicia la transmisión antes de precargar el siguiente canal",
	"播放列表中没有可预载的下一频道":           "No hay un canal siguiente en la lista para precargar",
	"下一频道需要经代理访问或发送自定义请求头，请开启「增强投屏」后再预载":   "El siguiente canal requiere proxy o encabezados personalizados. Activa «Transmisión mejorada» antes de precargar.",
	"下一频道包含独立音视频流，请开启「增强投屏」后再预载":           "El siguiente canal tiene flujos de audio y video separados. Activa «Transmisión mejorada» antes de precargar.",
	"下一频道需要特定的 header 才可以播放，请开启「增强投屏」后再预载": "El siguiente canal requiere encabezados específicos para reproducirse. Activa «Transmisión mejorada» antes de precargar.",
	"，正在切换系统引擎重试...":                       ", cambiando al motor del sistema para reintentar...",
	"当前引擎不支持画中画":                           "El motor actual no admite Imagen en imagen",
	"饼干TV":                                 "Cookie TV",

	// Round 70 BUG-176: etiquetas del estado de red en Ajustes.
	"检测中":            "Comprobando",
	"仅 IPv4":         "Solo IPv4",
	"仅 IPv6":         "Solo IPv6",
	"IPv4 / IPv6 双栈": "Doble pila IPv4 / IPv6",
	"网络不可用":          "Red no disponible",
	"等待网络连接":         "Esperando conexión de red",
}

func init() {
	for k, v := range dictEsRound61 {
		dictEs[k] = v
	}
}
