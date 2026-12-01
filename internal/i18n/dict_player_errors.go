package i18n

func init() {
	mergeInto(dictEn, map[string]string{
		"当前频道需要特定的 header 才可以播放": "This channel requires specific headers to play",
		"下一频道没有可用的播放地址":          "The next channel has no playable URL",
	})
	mergeInto(dictZhHant, map[string]string{
		"当前频道需要特定的 header 才可以播放": "目前頻道需要特定的請求標頭才能播放",
		"下一频道没有可用的播放地址":          "下一個頻道沒有可用的播放網址",
	})
	mergeInto(dictAr, map[string]string{
		"缺少频道信息": "معلومات القناة مفقودة",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "تستخدم هذه القناة خادمًا وكيلاً مخصصًا. لا يمكن إلزام المشغّلات الخارجية باستخدامه. استخدم المشغّل المدمج.",
		"当前频道需要特定的 header 才可以播放":             "تتطلب هذه القناة ترويسات محددة للتشغيل",
		"增强投屏中继未启动":                          "لم يبدأ تشغيل مُرحِّل البث المحسّن",
		"下一频道没有可用的播放地址":                      "لا يوجد رابط تشغيل متاح للقناة التالية",
	})
	mergeInto(dictDe, map[string]string{
		"缺少频道信息": "Senderinformationen fehlen",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "Für diesen Sender ist ein eigener Proxy eingerichtet. Externe Player können seine Nutzung nicht erzwingen. Verwende den integrierten Player.",
		"当前频道需要特定的 header 才可以播放":             "Dieser Sender benötigt bestimmte Header zur Wiedergabe",
		"增强投屏中继未启动":                          "Das Relay für erweitertes Casting wurde nicht gestartet",
		"下一频道没有可用的播放地址":                      "Für den nächsten Sender ist keine Wiedergabe-URL verfügbar",
	})
	mergeInto(dictEs, map[string]string{
		"缺少频道信息": "Falta información del canal",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "Este canal tiene un proxy dedicado. Los reproductores externos no pueden garantizar su uso. Usa el reproductor integrado.",
		"当前频道需要特定的 header 才可以播放":             "Este canal requiere encabezados específicos para reproducirse",
		"增强投屏中继未启动":                          "No se ha iniciado el relé de transmisión mejorada",
		"下一频道没有可用的播放地址":                      "El siguiente canal no tiene una URL de reproducción disponible",
	})
	mergeInto(dictJa, map[string]string{
		"缺少频道信息": "チャンネル情報がありません",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "このチャンネルには専用プロキシが設定されています。外部プレーヤーではプロキシ経由の接続を強制できないため、内蔵プレーヤーを使用してください",
		"当前频道需要特定的 header 才可以播放":             "このチャンネルの再生には特定のヘッダーが必要です",
		"增强投屏中继未启动":                          "拡張キャストの中継が起動していません",
		"下一频道没有可用的播放地址":                      "次のチャンネルに使用できる再生 URL がありません",
	})
	mergeInto(dictPt, map[string]string{
		"缺少频道信息": "Faltam informações do canal",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "Este canal tem um proxy dedicado. Reprodutores externos não podem garantir o uso desse proxy. Use o reprodutor integrado.",
		"当前频道需要特定的 header 才可以播放":             "Este canal exige cabeçalhos específicos para a reprodução",
		"增强投屏中继未启动":                          "O relé da transmissão aprimorada não foi iniciado",
		"下一频道没有可用的播放地址":                      "Não há um URL de reprodução disponível para o próximo canal",
	})
	mergeInto(dictRu, map[string]string{
		"缺少频道信息": "Нет сведений о канале",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "Для этого канала настроен отдельный прокси-сервер. Внешний проигрыватель не может гарантировать подключение через него. Используйте встроенный проигрыватель.",
		"当前频道需要特定的 header 才可以播放":             "Для воспроизведения этого канала требуются специальные заголовки",
		"增强投屏中继未启动":                          "Ретранслятор улучшенной трансляции не запущен",
		"下一频道没有可用的播放地址":                      "Для следующего канала нет доступного адреса воспроизведения",
	})
	mergeInto(dictTh, map[string]string{
		"缺少频道信息": "ไม่มีข้อมูลช่อง",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "ช่องนี้ใช้พร็อกซีเฉพาะ เครื่องเล่นภายนอกไม่สามารถบังคับให้เชื่อมต่อผ่านพร็อกซีนี้ได้ โปรดใช้เครื่องเล่นในแอป",
		"当前频道需要特定的 header 才可以播放":             "ช่องนี้ต้องใช้ส่วนหัวคำขอเฉพาะเพื่อเล่น",
		"增强投屏中继未启动":                          "ตัวถ่ายทอดสำหรับแคสต์แบบขั้นสูงยังไม่เริ่มทำงาน",
		"下一频道没有可用的播放地址":                      "ไม่มี URL ที่ใช้เล่นช่องถัดไปได้",
	})
	mergeInto(dictTr, map[string]string{
		"缺少频道信息": "Kanal bilgileri eksik",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "Bu kanal için özel bir proxy yapılandırılmış. Harici oynatıcılar bu proxy üzerinden bağlanmayı zorunlu kılamaz. Yerleşik oynatıcıyı kullanın.",
		"当前频道需要特定的 header 才可以播放":             "Bu kanalı oynatmak için belirli istek üstbilgileri gerekiyor",
		"增强投屏中继未启动":                          "Gelişmiş yayın aktarıcısı başlatılmadı",
		"下一频道没有可用的播放地址":                      "Sonraki kanal için kullanılabilir oynatma adresi yok",
	})
	mergeInto(dictVi, map[string]string{
		"缺少频道信息": "Thiếu thông tin kênh",
		"该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器": "Kênh này đã được cấu hình proxy riêng. Trình phát bên ngoài không thể bắt buộc kết nối qua proxy này. Hãy dùng trình phát tích hợp.",
		"当前频道需要特定的 header 才可以播放":             "Kênh này cần các tiêu đề yêu cầu HTTP cụ thể để phát",
		"增强投屏中继未启动":                          "Bộ chuyển tiếp của tính năng chiếu nâng cao chưa khởi động",
		"下一频道没有可用的播放地址":                      "Kênh tiếp theo không có URL khả dụng để phát",
	})
}
