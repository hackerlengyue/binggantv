package i18n

func init() {
	mergeInto(dictEs, map[string]string{
		// Tarjeta de sincronización en la nube WebDAV.
		"WebDAV 云同步": "Sincronización en la nube WebDAV",
		"通过 WebDAV 服务器在多台设备间同步配置、收藏与偏好设置": "Sincroniza configuraciones, favoritos y preferencias entre dispositivos mediante un servidor WebDAV",
		"远程文件名":                      "Nombre del archivo remoto",
		"留空使用 binggantv-backup.json": "Déjalo vacío para usar binggantv-backup.json",
		"测试连接":                       "Probar conexión",
		"上传备份":                       "Subir copia de seguridad",
		"拉取并合并":                      "Descargar y combinar",
		"云同步操作":                      "Acciones de sincronización",
		"先测试连接，再上传备份或拉取合并":      "Prueba primero la conexión y luego sube una copia o descarga y combina",
		"WebDAV 连接成功":           "Conexión WebDAV correcta",
		"WebDAV 连接失败：":          "Error de conexión WebDAV: ",
		"WebDAV 上传失败：":          "Error al subir a WebDAV: ",
		"已上传备份到 WebDAV 服务器":     "Copia de seguridad subida al servidor WebDAV",
		"WebDAV 拉取失败：":          "Error al descargar de WebDAV: ",
		"WebDAV 认证失败，请检查用户名和密码": "La autenticación WebDAV falló. Comprueba el usuario y la contraseña",
		"WebDAV 服务器拒绝访问":        "El servidor WebDAV denegó el acceso",
		"WebDAV 服务器上不存在该备份文件":   "El archivo de copia de seguridad no existe en el servidor WebDAV",
		"WebDAV 备份文件超过大小上限":     "El archivo de copia de seguridad de WebDAV supera el límite de tamaño",
		"WebDAV 请求失败：":          "Error en la solicitud WebDAV: ",
		"WebDAV 设置无效，请检查服务器地址、用户名和远程文件名": "Configuración de WebDAV no válida. Comprueba la dirección del servidor, el usuario y el nombre del archivo remoto",
		"无法连接 WebDAV 服务器，请检查服务器地址与网络连接":  "No se pudo conectar al servidor WebDAV. Comprueba la dirección del servidor y la conexión de red",
		"WebDAV 服务器上不存在该文件夹":             "La carpeta no existe en el servidor WebDAV",
		"服务器不是有效的 WebDAV 服务":             "El servidor no es un servicio WebDAV válido",
		"WebDAV 服务器返回了不安全的跳转":            "El servidor WebDAV devolvió una redirección no segura",
		"服务器返回 HTTP %d":                  "El servidor devolvió HTTP %d",
		"WebDAV 请求失败":                    "Error en la solicitud WebDAV",
		"导出本地备份失败":                       "No se pudo exportar la copia de seguridad local",
		"导出本地备份失败：":                      "No se pudo exportar la copia de seguridad local: ",
	})
}
