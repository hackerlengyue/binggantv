package i18n

// Player-window aspect fitting (Settings -> 视频 -> 播放器设置 -> 按视频比例调整窗口)
// across every supported language: en, zh-Hant, zh-HK, ja, de, es, pt, ru, ar,
// th, tr and vi. zh-Hans is the source text and needs no entry.
func init() {
	mergeInto(dictEn, map[string]string{
		"按视频比例调整窗口": "Adjust Window to Video Aspect",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "When off, the window keeps its default or last size; when on, switching channels adjusts the height to the video aspect",
	})
	mergeInto(dictZhHant, map[string]string{
		"按视频比例调整窗口": "依影片比例調整視窗",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "關閉時保持預設或上次視窗大小不變，開啟後切換頻道依影片比例調整高度",
	})
	mergeInto(zhHKOverrides, map[string]string{
		"按视频比例调整窗口": "依影片比例調整視窗",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "關閉時保持預設或上次視窗大小不變，開啟後切換頻道依影片比例調整高度",
	})
	mergeInto(dictJa, map[string]string{
		"按视频比例调整窗口": "動画のアスペクト比に合わせてウィンドウを調整",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "オフの場合は既定または前回のウィンドウサイズを維持し、オンの場合はチャンネル切り替え時に動画のアスペクト比に合わせて高さを調整します",
	})
	mergeInto(dictDe, map[string]string{
		"按视频比例调整窗口": "Fenster an Videoseitenverhältnis anpassen",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "Deaktiviert behält das Fenster seine Standard- oder letzte Größe bei; aktiviert wird beim Kanalwechsel die Höhe an das Videoseitenverhältnis angepasst",
	})
	mergeInto(dictEs, map[string]string{
		"按视频比例调整窗口": "Ajustar la ventana a la proporción del vídeo",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "Desactivado, la ventana mantiene su tamaño predeterminado o el último; activado, al cambiar de canal se ajusta la altura a la proporción del vídeo",
	})
	mergeInto(dictPt, map[string]string{
		"按视频比例调整窗口": "Ajustar a janela à proporção do vídeo",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "Desativado, a janela mantém o tamanho predefinido ou o último; ativado, ao mudar de canal a altura é ajustada à proporção do vídeo",
	})
	mergeInto(dictRu, map[string]string{
		"按视频比例调整窗口": "Подстраивать окно под пропорции видео",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "Выключено: окно сохраняет размер по умолчанию или последний; включено: при переключении каналов высота подстраивается под пропорции видео",
	})
	mergeInto(dictAr, map[string]string{
		"按视频比例调整窗口": "ضبط حجم النافذة حسب نسبة الفيديو",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "عند الإيقاف، تحتفظ النافذة بالحجم الافتراضي أو الأخير؛ وعند التشغيل، يُضبط الارتفاع حسب نسبة الفيديو عند تبديل القنوات",
	})
	mergeInto(dictTh, map[string]string{
		"按视频比例调整窗口": "ปรับหน้าต่างตามอัตราส่วนวิดีโอ",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "เมื่อปิด หน้าต่างจะคงขนาดเริ่มต้นหรือขนาดล่าสุดไว้ เมื่อเปิด จะปรับความสูงตามอัตราส่วนวิดีโอเมื่อสลับช่อง",
	})
	mergeInto(dictTr, map[string]string{
		"按视频比例调整窗口": "Pencereyi video en-boy oranına göre ayarla",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "Kapalıyken pencere varsayılan veya son boyutunu korur; açıkken kanal değiştirirken yükseklik video en-boy oranına göre ayarlanır",
	})
	mergeInto(dictVi, map[string]string{
		"按视频比例调整窗口": "Điều chỉnh cửa sổ theo tỷ lệ video",
		"关闭时保持默认或上次窗口大小不变，开启后切换频道按视频比例调整高度": "Khi tắt, cửa sổ giữ kích thước mặc định hoặc lần trước; khi bật, chiều cao được điều chỉnh theo tỷ lệ video khi chuyển kênh",
	})
}
