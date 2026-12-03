package i18n

func init() {
	mergeInto(dictVi, map[string]string{
		// Thẻ đồng bộ đám mây WebDAV.
		"WebDAV 云同步": "Đồng bộ đám mây WebDAV",
		"通过 WebDAV 服务器在多台设备间同步配置、收藏与偏好设置": "Đồng bộ cấu hình, mục yêu thích và tùy chọn giữa các thiết bị qua máy chủ WebDAV",
		"远程文件名":                      "Tên tệp từ xa",
		"留空使用 binggantv-backup.json": "Để trống để dùng binggantv-backup.json",
		"测试连接":                       "Kiểm tra kết nối",
		"上传备份":                       "Tải lên bản sao lưu",
		"拉取并合并":                      "Tải xuống và hợp nhất",
		"云同步操作":                      "Thao tác đồng bộ",
		"先测试连接，再上传备份或拉取合并":      "Hãy kiểm tra kết nối trước, sau đó tải lên bản sao lưu hoặc tải xuống và hợp nhất",
		"WebDAV 连接成功":           "Kết nối WebDAV thành công",
		"WebDAV 连接失败：":          "Kết nối WebDAV thất bại: ",
		"WebDAV 上传失败：":          "Tải lên WebDAV thất bại: ",
		"已上传备份到 WebDAV 服务器":     "Đã tải bản sao lưu lên máy chủ WebDAV",
		"WebDAV 拉取失败：":          "Tải xuống từ WebDAV thất bại: ",
		"WebDAV 认证失败，请检查用户名和密码": "Xác thực WebDAV thất bại. Hãy kiểm tra tên người dùng và mật khẩu",
		"WebDAV 服务器拒绝访问":        "Máy chủ WebDAV từ chối truy cập",
		"WebDAV 服务器上不存在该备份文件":   "Không có tệp sao lưu này trên máy chủ WebDAV",
		"WebDAV 备份文件超过大小上限":     "Tệp sao lưu WebDAV vượt quá giới hạn kích thước",
		"WebDAV 请求失败：":          "Yêu cầu WebDAV thất bại: ",
		"WebDAV 设置无效，请检查服务器地址、用户名和远程文件名": "Cài đặt WebDAV không hợp lệ. Hãy kiểm tra địa chỉ máy chủ, tên người dùng và tên tệp từ xa",
		"无法连接 WebDAV 服务器，请检查服务器地址与网络连接":  "Không thể kết nối tới máy chủ WebDAV. Hãy kiểm tra địa chỉ máy chủ và kết nối mạng",
		"WebDAV 服务器上不存在该文件夹":             "Không có thư mục này trên máy chủ WebDAV",
		"服务器不是有效的 WebDAV 服务":             "Máy chủ không phải là dịch vụ WebDAV hợp lệ",
		"WebDAV 服务器返回了不安全的跳转":            "Máy chủ WebDAV trả về chuyển hướng không an toàn",
		"服务器返回 HTTP %d":                  "Máy chủ trả về HTTP %d",
		"WebDAV 请求失败":                    "Yêu cầu WebDAV thất bại",
		"导出本地备份失败":                       "Không thể xuất bản sao lưu cục bộ",
		"导出本地备份失败：":                      "Không thể xuất bản sao lưu cục bộ: ",
	})
}
