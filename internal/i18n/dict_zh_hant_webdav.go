package i18n

func init() {
	mergeInto(dictZhHant, map[string]string{
		// WebDAV 雲端同步設定卡片。
		"WebDAV 云同步": "WebDAV 雲端同步",
		"通过 WebDAV 服务器在多台设备间同步配置、收藏与偏好设置": "透過 WebDAV 伺服器在多台裝置間同步設定檔、收藏與偏好設定",
		"远程文件名":                      "遠端檔案名稱",
		"留空使用 binggantv-backup.json": "留空則使用 binggantv-backup.json",
		"测试连接":                       "測試連線",
		"上传备份":                       "上傳備份",
		"拉取并合并":                      "下載並合併",
		"云同步操作":                      "雲端同步操作",
		"先测试连接，再上传备份或拉取合并":      "請先測試連線，再上傳備份或下載並合併",
		"WebDAV 连接成功":           "WebDAV 連線成功",
		"WebDAV 连接失败：":          "WebDAV 連線失敗：",
		"WebDAV 上传失败：":          "WebDAV 上傳失敗：",
		"已上传备份到 WebDAV 服务器":     "已將備份上傳至 WebDAV 伺服器",
		"WebDAV 拉取失败：":          "WebDAV 下載失敗：",
		"WebDAV 认证失败，请检查用户名和密码": "WebDAV 驗證失敗，請檢查使用者名稱與密碼",
		"WebDAV 服务器拒绝访问":        "WebDAV 伺服器拒絕存取",
		"WebDAV 服务器上不存在该备份文件":   "WebDAV 伺服器上沒有此備份檔案",
		"WebDAV 备份文件超过大小上限":     "WebDAV 備份檔案超過大小上限",
		"WebDAV 请求失败：":          "WebDAV 請求失敗：",
		"WebDAV 设置无效，请检查服务器地址、用户名和远程文件名": "WebDAV 設定無效，請檢查伺服器位址、使用者名稱與遠端檔案名稱",
		"无法连接 WebDAV 服务器，请检查服务器地址与网络连接":  "無法連線至 WebDAV 伺服器，請檢查伺服器位址與網路連線",
		"WebDAV 服务器上不存在该文件夹":             "WebDAV 伺服器上不存在該資料夾",
		"服务器不是有效的 WebDAV 服务":             "伺服器不是有效的 WebDAV 服務",
		"WebDAV 服务器返回了不安全的跳转":            "WebDAV 伺服器傳回了不安全的重新導向",
		"服务器返回 HTTP %d":                  "伺服器傳回 HTTP %d",
		"WebDAV 请求失败":                    "WebDAV 請求失敗",
		"导出本地备份失败":                       "匯出本機備份失敗",
		"导出本地备份失败：":                      "匯出本機備份失敗：",
	})
}
