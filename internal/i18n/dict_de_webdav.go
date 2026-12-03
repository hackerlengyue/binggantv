package i18n

func init() {
	mergeInto(dictDe, map[string]string{
		// WebDAV-Cloud-Synchronisierungskarte.
		"WebDAV 云同步": "WebDAV-Cloud-Synchronisierung",
		"通过 WebDAV 服务器在多台设备间同步配置、收藏与偏好设置": "Konfigurationen, Favoriten und Einstellungen über einen WebDAV-Server zwischen Geräten synchronisieren",
		"远程文件名":                      "Remote-Dateiname",
		"留空使用 binggantv-backup.json": "Leer lassen, um binggantv-backup.json zu verwenden",
		"测试连接":                       "Verbindung testen",
		"上传备份":                       "Backup hochladen",
		"拉取并合并":                      "Abrufen und zusammenführen",
		"云同步操作":                      "Cloud-Synchronisierung",
		"先测试连接，再上传备份或拉取合并":      "Zuerst die Verbindung testen, dann ein Backup hochladen oder abrufen und zusammenführen",
		"WebDAV 连接成功":           "WebDAV-Verbindung erfolgreich",
		"WebDAV 连接失败：":          "WebDAV-Verbindung fehlgeschlagen: ",
		"WebDAV 上传失败：":          "WebDAV-Upload fehlgeschlagen: ",
		"已上传备份到 WebDAV 服务器":     "Backup auf den WebDAV-Server hochgeladen",
		"WebDAV 拉取失败：":          "WebDAV-Download fehlgeschlagen: ",
		"WebDAV 认证失败，请检查用户名和密码": "WebDAV-Authentifizierung fehlgeschlagen. Benutzername und Passwort prüfen",
		"WebDAV 服务器拒绝访问":        "Der WebDAV-Server hat den Zugriff verweigert",
		"WebDAV 服务器上不存在该备份文件":   "Die Backup-Datei ist auf dem WebDAV-Server nicht vorhanden",
		"WebDAV 备份文件超过大小上限":     "Die WebDAV-Backup-Datei überschreitet die Größenbeschränkung",
		"WebDAV 请求失败：":          "WebDAV-Anfrage fehlgeschlagen: ",
		"WebDAV 设置无效，请检查服务器地址、用户名和远程文件名": "Ungültige WebDAV-Einstellungen. Serveradresse, Benutzername und Remote-Dateiname prüfen",
		"无法连接 WebDAV 服务器，请检查服务器地址与网络连接":  "Verbindung zum WebDAV-Server nicht möglich. Serveradresse und Netzwerkverbindung prüfen",
		"WebDAV 服务器上不存在该文件夹":             "Der Ordner ist auf dem WebDAV-Server nicht vorhanden",
		"服务器不是有效的 WebDAV 服务":             "Der Server ist kein gültiger WebDAV-Dienst",
		"WebDAV 服务器返回了不安全的跳转":            "Der WebDAV-Server hat eine unsichere Weiterleitung zurückgegeben",
		"服务器返回 HTTP %d":                  "Der Server hat HTTP %d zurückgegeben",
		"WebDAV 请求失败":                    "WebDAV-Anfrage fehlgeschlagen",
		"导出本地备份失败":                       "Lokales Backup konnte nicht exportiert werden",
		"导出本地备份失败：":                      "Lokales Backup konnte nicht exportiert werden: ",
	})
}
