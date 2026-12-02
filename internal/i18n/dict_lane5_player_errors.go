package i18n

// Lane 5 (AGY): player live-stream error/status strings, the database-recovery
// notice, and the scan summary phrase for every locale that lacked them.
func init() {
	mergeInto(dictEn, map[string]string{
		"直播流已中断 (EOF)":                "The live stream was interrupted (EOF)",
		"直播流持续卡顿，自动重连失败":              "The live stream kept stalling; automatic reconnect failed",
		"直播流卡顿，正在自动重连...":             "The live stream is stalling; reconnecting automatically...",
		"直播流已结束，正在重新连接...":            "The live stream has ended; reconnecting...",
		"原生引擎异常，自动切换至增强引擎重试...":       "The native engine failed; switching to the enhanced engine to retry...",
		"音画同步超时，已强制起播":                "A/V sync timed out; playback was forced to start",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "Local database corruption was detected; the backup was quarantined to %s and the database was rebuilt",
		"成功: %d  失败: 0  共: 0":         "Success: %d  Failed: 0  Total: 0",
	})
	mergeInto(dictZhHant, map[string]string{
		"直播流已中断 (EOF)":                "直播流已中斷 (EOF)",
		"直播流持续卡顿，自动重连失败":              "直播流持續卡頓，自動重新連線失敗",
		"直播流卡顿，正在自动重连...":             "直播流卡頓，正在自動重新連線…",
		"直播流已结束，正在重新连接...":            "直播流已結束，正在重新連線…",
		"原生引擎异常，自动切换至增强引擎重试...":       "原生引擎異常，自動切換至增強引擎重試…",
		"音画同步超时，已强制起播":                "影音同步逾時，已強制開始播放",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "偵測到本機資料庫損毀，已將備份隔離至 %s 並重建資料庫",
		"成功: %d  失败: 0  共: 0":         "成功: %d  失敗: 0  共: 0",
	})
	mergeInto(dictJa, map[string]string{
		"直播流已中断 (EOF)":                "ライブ配信が中断されました (EOF)",
		"直播流持续卡顿，自动重连失败":              "ライブ配信の停止が続き、自動再接続に失敗しました",
		"直播流卡顿，正在自动重连...":             "ライブ配信が停止しています。自動再接続中…",
		"直播流已结束，正在重新连接...":            "ライブ配信が終了しました。再接続中…",
		"原生引擎异常，自动切换至增强引擎重试...":       "ネイティブエンジンに問題が発生したため、拡張エンジンに切り替えて再試行します…",
		"音画同步超时，已强制起播":                "音声と映像の同期がタイムアウトしたため、再生を強制開始しました",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "ローカルデータベースの破損を検出しました。バックアップを %s に隔離し、データベースを再構築しました",
		"成功: %d  失败: 0  共: 0":         "成功: %d  失敗: 0  合計: 0",
	})
	mergeInto(dictDe, map[string]string{
		"直播流已中断 (EOF)":                "Der Livestream wurde unterbrochen (EOF)",
		"直播流持续卡顿，自动重连失败":              "Der Livestream stockte weiterhin; die automatische Wiederverbindung ist fehlgeschlagen",
		"直播流卡顿，正在自动重连...":             "Der Livestream stockt; automatische Wiederverbindung läuft...",
		"直播流已结束，正在重新连接...":            "Der Livestream ist beendet; Wiederverbindung läuft...",
		"原生引擎异常，自动切换至增强引擎重试...":       "Die native Engine ist ausgefallen; Wechsel zur erweiterten Engine für einen neuen Versuch...",
		"音画同步超时，已强制起播":                "Zeitüberschreitung bei der A/V-Synchronisierung; die Wiedergabe wurde erzwungen gestartet",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "Eine Beschädigung der lokalen Datenbank wurde erkannt; die Sicherung wurde nach %s isoliert und die Datenbank neu aufgebaut",
		"成功: %d  失败: 0  共: 0":         "Erfolg: %d  Fehlgeschlagen: 0  Gesamt: 0",
	})
	mergeInto(dictEs, map[string]string{
		"直播流已中断 (EOF)":                "La transmisión en vivo se interrumpió (EOF)",
		"直播流持续卡顿，自动重连失败":              "La transmisión en vivo siguió entrecortándose; la reconexión automática falló",
		"直播流卡顿，正在自动重连...":             "La transmisión en vivo se entrecorta; reconectando automáticamente...",
		"直播流已结束，正在重新连接...":            "La transmisión en vivo ha terminado; reconectando...",
		"原生引擎异常，自动切换至增强引擎重试...":       "El motor nativo falló; cambiando al motor mejorado para reintentar...",
		"音画同步超时，已强制起播":                "Se agotó el tiempo de sincronización A/V; se forzó el inicio de la reproducción",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "Se detectó corrupción en la base de datos local; la copia de seguridad se aisló en %s y la base de datos se reconstruyó",
		"成功: %d  失败: 0  共: 0":         "Correctos: %d  Fallidos: 0  Total: 0",
	})
	mergeInto(dictPt, map[string]string{
		"直播流已中断 (EOF)":                "A transmissão ao vivo foi interrompida (EOF)",
		"直播流持续卡顿，自动重连失败":              "A transmissão ao vivo continuou travando; a reconexão automática falhou",
		"直播流卡顿，正在自动重连...":             "A transmissão ao vivo está travando; reconectando automaticamente...",
		"直播流已结束，正在重新连接...":            "A transmissão ao vivo terminou; reconectando...",
		"原生引擎异常，自动切换至增强引擎重试...":       "O mecanismo nativo falhou; alternando para o mecanismo aprimorado para tentar novamente...",
		"音画同步超时，已强制起播":                "A sincronização A/V expirou; a reprodução foi iniciada à força",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "Foi detetada corrupção na base de dados local; o backup foi isolado em %s e a base de dados foi reconstruída",
		"成功: %d  失败: 0  共: 0":         "Sucesso: %d  Falhas: 0  Total: 0",
	})
	mergeInto(dictRu, map[string]string{
		"直播流已中断 (EOF)":                "Поток прямой трансляции прерван (EOF)",
		"直播流持续卡顿，自动重连失败":              "Поток прямой трансляции продолжал зависать; автоматическое переподключение не удалось",
		"直播流卡顿，正在自动重连...":             "Поток прямой трансляции зависает; идёт автоматическое переподключение...",
		"直播流已结束，正在重新连接...":            "Поток прямой трансляции завершён; переподключение...",
		"原生引擎异常，自动切换至增强引擎重试...":       "Собственный движок дал сбой; переключение на расширенный движок для повтора...",
		"音画同步超时，已强制起播":                "Время ожидания синхронизации аудио и видео истекло; воспроизведение принудительно запущено",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "Обнаружено повреждение локальной базы данных; резервная копия изолирована в %s, база данных пересоздана",
		"成功: %d  失败: 0  共: 0":         "Успешно: %d  Ошибок: 0  Всего: 0",
	})
	mergeInto(dictAr, map[string]string{
		"直播流已中断 (EOF)":                "انقطع البث المباشر (EOF)",
		"直播流持续卡顿，自动重连失败":              "استمر تقطّع البث المباشر، وفشلت إعادة الاتصال التلقائية",
		"直播流卡顿，正在自动重连...":             "يتقطّع البث المباشر، وتجري إعادة الاتصال تلقائيًا...",
		"直播流已结束，正在重新连接...":            "انتهى البث المباشر، وتجري إعادة الاتصال...",
		"原生引擎异常，自动切换至增强引擎重试...":       "حدث خطأ في المحرك الأصلي، ويجري التبديل إلى المحرك المحسّن لإعادة المحاولة...",
		"音画同步超时，已强制起播":                "انتهت مهلة مزامنة الصوت والصورة، وتم فرض بدء التشغيل",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "تم اكتشاف تلف في قاعدة البيانات المحلية؛ تم عزل النسخة الاحتياطية في %s وأُعيد إنشاء قاعدة البيانات",
		"成功: %d  失败: 0  共: 0":         "ناجح: %d  فشل: 0  الإجمالي: 0",
	})
	mergeInto(dictTh, map[string]string{
		"直播流已中断 (EOF)":                "การถ่ายทอดสดถูกขัดจังหวะ (EOF)",
		"直播流持续卡顿，自动重连失败":              "การถ่ายทอดสดสะดุดต่อเนื่อง การเชื่อมต่ออัตโนมัติล้มเหลว",
		"直播流卡顿，正在自动重连...":             "การถ่ายทอดสดสะดุด กำลังเชื่อมต่อใหม่โดยอัตโนมัติ...",
		"直播流已结束，正在重新连接...":            "การถ่ายทอดสดสิ้นสุดแล้ว กำลังเชื่อมต่อใหม่...",
		"原生引擎异常，自动切换至增强引擎重试...":       "เอนจินเนทีฟขัดข้อง กำลังสลับไปยังเอนจินขั้นสูงเพื่อลองใหม่...",
		"音画同步超时，已强制起播":                "การซิงค์เสียงกับภาพหมดเวลา เริ่มเล่นแบบบังคับแล้ว",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "ตรวจพบความเสียหายของฐานข้อมูลภายในเครื่อง สำรองข้อมูลไว้ที่ %s และสร้างฐานข้อมูลใหม่แล้ว",
		"成功: %d  失败: 0  共: 0":         "สำเร็จ: %d  ล้มเหลว: 0  ทั้งหมด: 0",
	})
	mergeInto(dictTr, map[string]string{
		"直播流已中断 (EOF)":                "Canlı yayın kesildi (EOF)",
		"直播流持续卡顿，自动重连失败":              "Canlı yayın takılmaya devam etti; otomatik yeniden bağlanma başarısız oldu",
		"直播流卡顿，正在自动重连...":             "Canlı yayın takılıyor; otomatik olarak yeniden bağlanılıyor...",
		"直播流已结束，正在重新连接...":            "Canlı yayın sona erdi; yeniden bağlanılıyor...",
		"原生引擎异常，自动切换至增强引擎重试...":       "Yerel motor hata verdi; yeniden denemek için gelişmiş motora geçiliyor...",
		"音画同步超时，已强制起播":                "Ses/görüntü eşitlemesi zaman aşımına uğradı; oynatma zorla başlatıldı",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "Yerel veritabanında bozulma algılandı; yedek %s konumuna taşındı ve veritabanı yeniden oluşturuldu",
		"成功: %d  失败: 0  共: 0":         "Başarılı: %d  Başarısız: 0  Toplam: 0",
	})
	mergeInto(dictVi, map[string]string{
		"直播流已中断 (EOF)":                "Luồng trực tiếp đã bị gián đoạn (EOF)",
		"直播流持续卡顿，自动重连失败":              "Luồng trực tiếp tiếp tục giật lag; tự động kết nối lại thất bại",
		"直播流卡顿，正在自动重连...":             "Luồng trực tiếp bị giật lag; đang tự động kết nối lại...",
		"直播流已结束，正在重新连接...":            "Luồng trực tiếp đã kết thúc; đang kết nối lại...",
		"原生引擎异常，自动切换至增强引擎重试...":       "Bộ máy gốc gặp lỗi; đang chuyển sang bộ máy nâng cao để thử lại...",
		"音画同步超时，已强制起播":                "Đồng bộ âm thanh/hình ảnh quá thời gian; đã buộc khởi động phát",
		"检测到本地数据库损坏，已隔离备份至 %s 并重建数据库": "Phát hiện cơ sở dữ liệu cục bộ bị hỏng; đã cách ly bản sao lưu tại %s và tạo lại cơ sở dữ liệu",
		"成功: %d  失败: 0  共: 0":         "Thành công: %d  Thất bại: 0  Tổng: 0",
	})
}
