package i18n

func init() {
	mergeInto(dictPt, map[string]string{
		// Cartão de sincronização na nuvem WebDAV.
		"WebDAV 云同步": "Sincronização na nuvem WebDAV",
		"通过 WebDAV 服务器在多台设备间同步配置、收藏与偏好设置": "Sincronize configurações, favoritos e preferências entre dispositivos por meio de um servidor WebDAV",
		"远程文件名":                      "Nome do arquivo remoto",
		"留空使用 binggantv-backup.json": "Deixe vazio para usar binggantv-backup.json",
		"测试连接":                       "Testar conexão",
		"上传备份":                       "Enviar backup",
		"拉取并合并":                      "Baixar e mesclar",
		"云同步操作":                      "Ações de sincronização",
		"先测试连接，再上传备份或拉取合并":      "Teste a conexão primeiro e depois envie um backup ou baixe e mescle",
		"WebDAV 连接成功":           "Conexão WebDAV bem-sucedida",
		"WebDAV 连接失败：":          "Falha na conexão WebDAV: ",
		"WebDAV 上传失败：":          "Falha no envio para o WebDAV: ",
		"已上传备份到 WebDAV 服务器":     "Backup enviado ao servidor WebDAV",
		"WebDAV 拉取失败：":          "Falha ao baixar do WebDAV: ",
		"WebDAV 认证失败，请检查用户名和密码": "Falha na autenticação WebDAV. Verifique o usuário e a senha",
		"WebDAV 服务器拒绝访问":        "O servidor WebDAV negou o acesso",
		"WebDAV 服务器上不存在该备份文件":   "O arquivo de backup não existe no servidor WebDAV",
		"WebDAV 备份文件超过大小上限":     "O arquivo de backup do WebDAV excede o limite de tamanho",
		"WebDAV 请求失败：":          "Falha na solicitação WebDAV: ",
		"WebDAV 设置无效，请检查服务器地址、用户名和远程文件名": "Configurações do WebDAV inválidas. Verifique o endereço do servidor, o usuário e o nome do arquivo remoto",
		"无法连接 WebDAV 服务器，请检查服务器地址与网络连接":  "Não foi possível conectar ao servidor WebDAV. Verifique o endereço do servidor e a conexão de rede",
		"WebDAV 服务器上不存在该文件夹":             "A pasta não existe no servidor WebDAV",
		"服务器不是有效的 WebDAV 服务":             "O servidor não é um serviço WebDAV válido",
		"WebDAV 服务器返回了不安全的跳转":            "O servidor WebDAV retornou um redirecionamento inseguro",
		"服务器返回 HTTP %d":                  "O servidor retornou HTTP %d",
		"WebDAV 请求失败":                    "Falha na solicitação WebDAV",
		"导出本地备份失败":                       "Falha ao exportar o backup local",
		"导出本地备份失败：":                      "Falha ao exportar o backup local: ",
	})
}
