package i18n

func init() {
	mergeInto(dictTr, map[string]string{
		// WebDAV bulut eşitleme kartı.
		"WebDAV 云同步": "WebDAV Bulut Eşitleme",
		"通过 WebDAV 服务器在多台设备间同步配置、收藏与偏好设置": "Yapılandırmaları, favorileri ve tercihleri bir WebDAV sunucusu üzerinden cihazlar arasında eşitleyin",
		"远程文件名":                      "Uzak dosya adı",
		"留空使用 binggantv-backup.json": "binggantv-backup.json kullanmak için boş bırakın",
		"测试连接":                       "Bağlantıyı test et",
		"上传备份":                       "Yedeği yükle",
		"拉取并合并":                      "İndir ve birleştir",
		"云同步操作":                      "Eşitleme işlemleri",
		"先测试连接，再上传备份或拉取合并":      "Önce bağlantıyı test edin, ardından yedek yükleyin veya indirip birleştirin",
		"WebDAV 连接成功":           "WebDAV bağlantısı başarılı",
		"WebDAV 连接失败：":          "WebDAV bağlantısı başarısız: ",
		"WebDAV 上传失败：":          "WebDAV yüklemesi başarısız: ",
		"已上传备份到 WebDAV 服务器":     "Yedek WebDAV sunucusuna yüklendi",
		"WebDAV 拉取失败：":          "WebDAV indirmesi başarısız: ",
		"WebDAV 认证失败，请检查用户名和密码": "WebDAV kimlik doğrulaması başarısız. Kullanıcı adını ve parolayı kontrol edin",
		"WebDAV 服务器拒绝访问":        "WebDAV sunucusu erişimi reddetti",
		"WebDAV 服务器上不存在该备份文件":   "Yedek dosyası WebDAV sunucusunda bulunmuyor",
		"WebDAV 备份文件超过大小上限":     "WebDAV yedek dosyası boyut sınırını aşıyor",
		"WebDAV 请求失败：":          "WebDAV isteği başarısız: ",
		"WebDAV 设置无效，请检查服务器地址、用户名和远程文件名": "Geçersiz WebDAV ayarları. Sunucu adresini, kullanıcı adını ve uzak dosya adını kontrol edin",
		"无法连接 WebDAV 服务器，请检查服务器地址与网络连接":  "WebDAV sunucusuna bağlanılamadı. Sunucu adresini ve ağ bağlantısını kontrol edin",
		"WebDAV 服务器上不存在该文件夹":             "Klasör WebDAV sunucusunda bulunmuyor",
		"服务器不是有效的 WebDAV 服务":             "Sunucu geçerli bir WebDAV hizmeti değil",
		"WebDAV 服务器返回了不安全的跳转":            "WebDAV sunucusu güvenli olmayan bir yönlendirme döndürdü",
		"服务器返回 HTTP %d":                  "Sunucu HTTP %d döndürdü",
		"WebDAV 请求失败":                    "WebDAV isteği başarısız",
		"导出本地备份失败":                       "Yerel yedek dışa aktarılamadı",
		"导出本地备份失败：":                      "Yerel yedek dışa aktarılamadı: ",
	})
}
