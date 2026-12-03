package i18n

func init() {
	mergeInto(dictEn, map[string]string{
		// WebDAV cloud sync settings card.
		"WebDAV 云同步": "WebDAV Cloud Sync",
		"通过 WebDAV 服务器在多台设备间同步配置、收藏与偏好设置": "Sync configs, favorites, and preferences across devices through a WebDAV server",
		"远程文件名":                      "Remote file name",
		"留空使用 binggantv-backup.json": "Leave empty to use binggantv-backup.json",
		"测试连接":                       "Test Connection",
		"上传备份":                       "Upload Backup",
		"拉取并合并":                      "Pull and Merge",
		"云同步操作":                      "Cloud sync actions",
		"先测试连接，再上传备份或拉取合并":      "Test the connection first, then upload a backup or pull and merge",
		"WebDAV 连接成功":           "WebDAV connection succeeded",
		"WebDAV 连接失败：":          "WebDAV connection failed: ",
		"WebDAV 上传失败：":          "WebDAV upload failed: ",
		"已上传备份到 WebDAV 服务器":     "Backup uploaded to the WebDAV server",
		"WebDAV 拉取失败：":          "WebDAV download failed: ",
		"WebDAV 认证失败，请检查用户名和密码": "WebDAV authentication failed. Check the username and password",
		"WebDAV 服务器拒绝访问":        "The WebDAV server denied access",
		"WebDAV 服务器上不存在该备份文件":   "No such backup file exists on the WebDAV server",
		"WebDAV 备份文件超过大小上限":     "The WebDAV backup file exceeds the size limit",
		"WebDAV 请求失败：":          "WebDAV request failed: ",
		"WebDAV 设置无效，请检查服务器地址、用户名和远程文件名": "Invalid WebDAV settings. Check the server address, username, and remote file name",
		"无法连接 WebDAV 服务器，请检查服务器地址与网络连接":  "Could not connect to the WebDAV server. Check the server address and network connection",
		"WebDAV 服务器上不存在该文件夹":             "No such folder exists on the WebDAV server",
		"服务器不是有效的 WebDAV 服务":             "The server is not a valid WebDAV service",
		"WebDAV 服务器返回了不安全的跳转":            "The WebDAV server returned an unsafe redirect",
		"服务器返回 HTTP %d":                  "The server returned HTTP %d",
		"WebDAV 请求失败":                    "WebDAV request failed",
		"导出本地备份失败":                       "Failed to export the local backup",
		"导出本地备份失败：":                      "Failed to export the local backup: ",
	})
}
