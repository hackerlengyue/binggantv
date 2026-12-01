package i18n

func init() {
	mergeInto(dictEn, map[string]string{
		// Browser notices and WebView2 load errors.
		"已添加到配置「%s」":        "Added to config \"%s\"",
		"网站的安全证书与其地址不匹配":    "The site's security certificate does not match its address",
		"网站的安全证书已过期":        "The site's security certificate has expired",
		"客户端证书无效":           "The client certificate is invalid",
		"网站的安全证书已被吊销":       "The site's security certificate was revoked",
		"网站的安全证书无效":         "The site's security certificate is invalid",
		"无法访问服务器":           "The server is unreachable",
		"服务器返回了无效的 HTTP 响应": "The server sent an invalid HTTP response",
		"服务器重置了连接":          "The connection was reset by the server",
		"无法连接到服务器":          "Could not connect to the server",
		"无法解析网站地址":          "Could not resolve the site's address",
		"无法重定向页面":           "The page could not be redirected",
		"浏览器发生意外错误":         "An unexpected browser error occurred",
		"网站要求登录":            "The site requires you to sign in",
		"代理服务器需要身份验证":       "The proxy server requires authentication",
	})
}
