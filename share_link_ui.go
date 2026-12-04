package main

import (
	"maps"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/source"
)

// pendingDeepLinkPlay holds an incoming play deep link that carries explicit
// proxy or credential headers (Authorization / Cookie) waiting for recipient
// confirmation before launching playback.
type pendingDeepLinkPlay struct {
	title            string
	url              string
	userAgent        string
	userAgentLiteral bool
	referer          string
	safeHeaders      string
	sensitiveHeaders string
	sensitiveNames   []string
	proxy            string
}

// openShareConfigDeepLink arms the share sheet for cfg. The default is always
// a credential-free link; the user must explicitly opt in to secrets.
func (a *app) openShareConfigDeepLink(cfg *model.Config) {
	if cfg == nil {
		return
	}
	cp := *cfg
	cp.Channels = nil
	cp.LastPlay = nil
	if len(cfg.Headers) > 0 {
		cp.Headers = maps.Clone(cfg.Headers)
	} else {
		cp.Headers = nil
	}
	if len(cfg.URLTvgs) > 0 {
		cp.URLTvgs = slices.Clone(cfg.URLTvgs)
	} else {
		cp.URLTvgs = nil
	}
	a.shareLinkCfg = &cp
	a.shareLinkChannel = nil
	a.shareLinkSecretCapable = a.configShareSecretCapable(&cp)
	a.shareIncludeSecrets = false
	a.shareLinkOpen = true
	a.shareLinkURL = ""
	a.shareLinkErr = ""
	a.regenerateShareLink()
	if a.shareLinkErr != "" {
		errMsg := i18n.T(a.settings.language, a.shareLinkErr)
		a.closeShareLinkModal()
		a.setNotice(i18n.T(a.settings.language, "生成分享链接失败：")+errMsg, true)
	}
}

// openShareChannelDeepLink arms the share sheet for one channel. A named
// per-route proxy is resolved here because the model formatter only sees the
// channel dictionary.
func (a *app) openShareChannelDeepLink(ch model.Channel) {
	if len(ch) == 0 {
		return
	}
	a.shareLinkCfg = nil
	a.shareLinkChannel = ch.Clone()
	a.shareLinkSecretCapable = a.channelShareSecretCapable(a.shareLinkChannel)
	a.shareIncludeSecrets = false
	a.shareLinkOpen = true
	a.shareLinkURL = ""
	a.shareLinkErr = ""
	a.regenerateShareLink()
	if a.shareLinkErr != "" {
		errMsg := i18n.T(a.settings.language, a.shareLinkErr)
		a.closeShareLinkModal()
		a.setNotice(i18n.T(a.settings.language, "生成分享链接失败：")+errMsg, true)
	}
}

func (a *app) closeShareLinkModal() {
	a.shareLinkOpen = false
	a.shareLinkCfg = nil
	a.shareLinkChannel = nil
	a.shareLinkURL = ""
	a.shareLinkErr = ""
	a.shareLinkReport = model.ShareDeepLinkReport{}
	a.shareLinkSecretCapable = false
	a.shareIncludeSecrets = false
	a.cancelDeepLinkPlay()
}

func (a *app) cancelDeepLinkPlay() {
	a.deepLinkPlayConfirmOpen = false
	a.deepLinkPlayPending = nil
}

// confirmDeepLinkPlay finishes an incoming play deep link after explicit
// recipient action. applySensitive=true applies the link's parsed proxy and
// Authorization/Cookie headers; applySensitive=false opens the stream without
// them.
func (a *app) confirmDeepLinkPlay(applySensitive bool) bool {
	if !a.deepLinkPlayConfirmOpen || a.deepLinkPlayPending == nil {
		return false
	}
	pending := a.deepLinkPlayPending
	a.cancelDeepLinkPlay()

	headers := source.ParseCustomHeaders(pending.safeHeaders)
	if applySensitive && pending.sensitiveHeaders != "" {
		for k, v := range source.ParseCustomHeaders(pending.sensitiveHeaders) {
			if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Cookie") {
				if clean := deepLinkRequestHeaderValue(v); clean != "" {
					headers[k] = clean
				}
			}
		}
	}
	ch := model.Channel{
		model.KeyName:              pending.title,
		model.KeyURL:               pending.url,
		model.KeyGroupTitle:        a.locText("快速播放"),
		model.KeyHTTPUserAgent:     pending.userAgent,
		model.KeyHTTPReferrer:      pending.referer,
		model.KeyHTTPHeader:        formatHeadersString(headers),
		model.KeySkipGlobalHeaders: "1",
	}
	if pending.userAgentLiteral && pending.userAgent != "" {
		ch[model.KeyHTTPUserAgentLiteral] = "1"
	}
	if applySensitive && pending.proxy != "" {
		u, err := source.ParseProxyURL("", pending.proxy)
		if err != nil {
			a.setNotice(a.locText("深链播放已拒绝：代理地址格式无效"), true)
			a.invalidateOtherWindows()
			return false
		}
		switch strings.ToLower(u.Scheme) {
		case "socks5", "socks5h":
			ch[model.KeySOCKS5Proxy] = u.String()
		default:
			ch[model.KeyHTTPProxy] = u.String()
		}
	}
	ch.EnsureKey()
	return a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
}

// regenerateShareLink rebuilds the displayed link when the secrets switch
// changes. A failure keeps the sheet open so the user sees the reason.
func (a *app) regenerateShareLink() {
	a.shareLinkErr = ""
	a.shareLinkURL = ""
	a.shareLinkReport = model.ShareDeepLinkReport{}
	if a.shareLinkCfg != nil {
		proxyURL := ""
		missingNamedProxy := false
		if id := strings.TrimSpace(a.shareLinkCfg.ProxyID); id != "" && id != proxyChoiceDirect {
			if p, ok := a.userProxyByID(id); ok {
				proxyURL = p.URLString()
			} else {
				missingNamedProxy = true
			}
		}
		rep, err := model.InspectConfigDeepLinkWithProxy(a.shareLinkCfg, proxyURL, a.shareIncludeSecrets)
		if err != nil {
			a.shareLinkErr = err.Error()
			return
		}
		if missingNamedProxy {
			rep.InvalidProxyOmitted = true
		}
		a.shareLinkReport = rep
		a.shareLinkURL = rep.URL
		return
	}
	if len(a.shareLinkChannel) != 0 {
		ch := a.shareLinkChannel.Clone()
		missingNamedProxy := false
		if strings.TrimSpace(ch[model.KeySOCKS5Proxy]) == "" && strings.TrimSpace(ch[model.KeyHTTPProxy]) == "" {
			if id := strings.TrimSpace(ch[model.KeySourceProxyID]); id != "" && id != proxyChoiceDirect {
				if p, ok := a.userProxyByID(id); ok {
					switch strings.ToUpper(strings.TrimSpace(p.Type)) {
					case "SOCKS5", "SOCKS5H":
						ch[model.KeySOCKS5Proxy] = p.URLString()
					default:
						ch[model.KeyHTTPProxy] = p.URLString()
					}
				} else {
					missingNamedProxy = true
				}
			}
		}
		rep, err := model.InspectChannelPlayDeepLink(ch, a.shareIncludeSecrets)
		if err != nil {
			a.shareLinkErr = err.Error()
			return
		}
		if missingNamedProxy {
			rep.InvalidProxyOmitted = true
		}
		a.shareLinkReport = rep
		a.shareLinkURL = rep.URL
	}
}

func (a *app) configShareSecretCapable(cfg *model.Config) bool {
	if cfg == nil {
		return false
	}
	switch cfg.Type {
	case model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker:
		if model.ShareURLHasEmbeddedSecrets(cfg.RemoteURL) || model.ShareURLHasEmbeddedSecrets(cfg.EPGURL) {
			return true
		}
		for _, epg := range cfg.URLTvgs {
			if model.ShareURLHasEmbeddedSecrets(epg) {
				return true
			}
		}
		for name, value := range cfg.Headers {
			if strings.EqualFold(strings.TrimSpace(name), "Referer") {
				if model.ShareURLHasEmbeddedSecrets(value) {
					return true
				}
			} else if model.IsSensitiveShareHeader(name) {
				return true
			}
		}
	}
	if cfg.Type == model.ConfigTypeXtream && (strings.TrimSpace(cfg.Username) != "" || strings.TrimSpace(cfg.Password) != "") {
		return true
	}
	if cfg.Type == model.ConfigTypeStalker && strings.TrimSpace(cfg.Password) != "" {
		return true
	}
	if id := strings.TrimSpace(cfg.ProxyID); id != "" && id != proxyChoiceDirect {
		if p, ok := a.userProxyByID(id); ok && (p.Username != "" || p.Password != "") {
			return true
		}
	}
	return false
}

func (a *app) channelShareSecretCapable(ch model.Channel) bool {
	if len(ch) == 0 {
		return false
	}
	if model.ShareURLHasEmbeddedSecrets(ch.URL()) || model.ShareURLHasEmbeddedSecrets(ch[model.KeyHTTPReferrer]) {
		return true
	}
	for _, item := range []struct {
		proxyType string
		raw       string
	}{
		{"SOCKS5", ch[model.KeySOCKS5Proxy]},
		{"HTTP", ch[model.KeyHTTPProxy]},
	} {
		if model.ShareProxyHasEmbeddedSecrets(item.proxyType, item.raw) {
			return true
		}
	}
	if model.ShareHeaderBlockHasSensitiveHeaders(ch[model.KeyHTTPHeader]) {
		return true
	}
	if id := strings.TrimSpace(ch[model.KeySourceProxyID]); id != "" && id != proxyChoiceDirect {
		if p, ok := a.userProxyByID(id); ok && (p.Username != "" || p.Password != "") {
			return true
		}
	}
	return false
}

// shareLinkNoticeLines summarizes omitted, confirmation-gated, and unsupported
// settings from the current share-link report so the sender sees exact fidelity
// before copying the link.
func (a *app) shareLinkNoticeLines(tr func(string) string) []string {
	rep := a.shareLinkReport
	if !rep.HasNotices() {
		return nil
	}
	var lines []string
	var omitted []string
	omitted = append(omitted, rep.OmittedHeaders...)
	if rep.OmittedAccountCredentials {
		omitted = append(omitted, tr("账号/密码"))
	}
	if rep.OmittedURLCredentials {
		omitted = append(omitted, tr("地址内凭据"))
	}
	if rep.OmittedProxyCredentials {
		omitted = append(omitted, tr("代理凭据"))
	}
	if len(omitted) > 0 {
		lines = append(lines, tr("当前链接未包含（开启敏感凭据后可包含）：")+strings.Join(omitted, ", "))
	}

	var confirm []string
	confirm = append(confirm, rep.ConfirmationHeaders...)
	if rep.ProxyConfirmation {
		confirm = append(confirm, tr("专用代理"))
	}
	if len(confirm) > 0 {
		lines = append(lines, tr("打开链接时需接收端手动确认后才会应用：")+strings.Join(confirm, ", "))
	}

	var unsupported []string
	unsupported = append(unsupported, rep.UnsupportedHeaders...)
	if rep.ProxyIgnoredOnOpen {
		unsupported = append(unsupported, tr("专用代理（导入配置时需手动选择）"))
	}
	if rep.DirectProxyOmitted {
		unsupported = append(unsupported, tr("直连模式（不使用代理）"))
	}
	if rep.InvalidProxyOmitted {
		unsupported = append(unsupported, tr("无效或已失效的代理"))
	}
	if len(unsupported) > 0 {
		lines = append(lines, tr("以下设置无法通过深链自动应用：")+strings.Join(unsupported, ", "))
	}
	return lines
}

// renderShareLinkModal shows the generated aptv:// link, a credential opt-in
// (unchecked by default), fidelity notices, and a copy action. It also renders
// the incoming play deep-link confirmation dialog when armed.
func (a *app) renderShareLinkModal(c *ui.Context) {
	if a.shareLinkOpen {
		tr := i18n.Translator(a.settings.language)
		tk := lobeTokens(c)
		open := a.shareLinkOpen
		m := lobeModalKeyed(c, "modal-share-link", &open, func() {
			ui.Column(c).Width(modalClampedWidth(c, 580)).Gap(12).Children(func() {
				lobeModalHeader(c, tr("分享链接"), false, "share-link-close", tr("关闭"), func() {
					a.closeShareLinkModal()
				})
				if a.shareLinkErr != "" {
					ui.Text(c, tr("生成分享链接失败：")+tr(a.shareLinkErr)).
						FontSize(12.5).TextColor(tk.Error)
				} else {
					layout.Block(c.Key("share-link-box"), layout.BlockProps{
						Variant: layout.BlockOutlined,
					}).FillWidth().Radius(tk.BorderRadiusLG).Padding(10, 12).Children(func() {
						layout.ScrollArea(c.Key("share-link-scroll"), layout.ScrollAreaProps{}, func() {
							ui.Text(c, i18n.IsolateDisplayPath(a.shareLinkURL)).
								FontSize(12).TextColor(tk.Text)
						}).FillWidth().MaxHeight(108)
					})
					if notices := a.shareLinkNoticeLines(tr); len(notices) > 0 {
						layout.Block(c.Key("share-link-notices"), layout.BlockProps{
							Variant: layout.BlockOutlined,
						}).FillWidth().Radius(tk.BorderRadius).Padding(8, 10).Children(func() {
							ui.Column(c).FillWidth().Gap(4).Children(func() {
								for i, line := range notices {
									ui.Text(c.Key(i), line).FontSize(11.5).TextColor(tk.Warning)
								}
							})
						})
					}
				}
				if a.shareLinkSecretCapable {
					if lobeSettingsSwitchRow(c, "share-link-secrets",
						tr("包含账号密码与敏感请求头"),
						tr("分享链接包含敏感凭据，请仅发送给可信的人。"),
						&a.shareIncludeSecrets, false) {
						a.regenerateShareLink()
					}
				}
				ui.Row(c.Key("share-link-actions")).FillWidth().AlignItems(ui.Center).Justify(ui.End).Gap(8).Children(func() {
					if action.Button(c.Key("share-link-copy"), tr("复制链接"), action.ButtonProps{
						Variant: action.Filled,
						Size:    theme.Small,
					}).Disabled(a.shareLinkErr != "" || a.shareLinkURL == "").Clicked() {
						a.copyToClipboard(c, a.shareLinkURL, "已复制分享链接")
					}
					if action.Button(c.Key("share-link-done"), tr("关闭"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Clicked() {
						a.closeShareLinkModal()
					}
				})
			})
		})
		if dismissedByFreshInput(c, m, &open) || !open {
			a.closeShareLinkModal()
		}
	}
	a.renderDeepLinkPlayConfirmModal(c)
}

func (a *app) renderDeepLinkPlayConfirmModal(c *ui.Context) {
	if !a.deepLinkPlayConfirmOpen || a.deepLinkPlayPending == nil {
		return
	}
	tr := i18n.Translator(a.settings.language)
	tk := lobeTokens(c)
	pending := a.deepLinkPlayPending
	open := a.deepLinkPlayConfirmOpen
	m := lobeModalKeyed(c, "modal-deeplink-play-confirm", &open, func() {
		ui.Column(c).Width(modalClampedWidth(c, 580)).Gap(12).Children(func() {
			lobeModalHeader(c, tr("确认打开外部播放链接"), false, "deeplink-play-close", tr("关闭"), func() {
				a.cancelDeepLinkPlay()
			})
			ui.Text(c, tr("此播放链接包含自定义代理或认证请求头，请确认来源可信后再继续。")).
				FontSize(12.5).TextColor(tk.Warning)
			layout.Block(c.Key("deeplink-play-details"), layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).FillWidth().Radius(tk.BorderRadiusLG).Padding(10, 12).Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					ui.Text(c.Key("dl-url"), tr("目标地址：")+i18n.IsolateDisplayPath(redactDisplayURL(pending.url))).
						FontSize(12).TextColor(tk.Text)
					if pending.proxy != "" {
						proxyLine := tr("专用代理：") + i18n.IsolateDisplayPath(redactDisplayEndpoint(pending.proxy))
						if model.ShareURLHasEmbeddedSecrets(pending.proxy) {
							proxyLine += " " + tr("（包含代理认证凭据，已隐藏）")
						}
						ui.Text(c.Key("dl-proxy"), proxyLine).FontSize(12).TextColor(tk.Text)
					}
					if len(pending.sensitiveNames) > 0 {
						ui.Text(c.Key("dl-auth"), tr("认证请求头：")+strings.Join(pending.sensitiveNames, ", ")+" "+tr("（凭据值已隐藏）")).
							FontSize(12).TextColor(tk.Text)
					}
				})
			})
			ui.Row(c.Key("deeplink-play-actions")).FillWidth().AlignItems(ui.Center).Justify(ui.End).Gap(8).Children(func() {
				if action.Button(c.Key("deeplink-play-cancel"), tr("取消"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					a.cancelDeepLinkPlay()
				}
				if action.Button(c.Key("deeplink-play-strip"), tr("忽略代理与认证播放"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					a.confirmDeepLinkPlay(false)
				}
				if action.Button(c.Key("deeplink-play-apply"), tr("应用并播放"), action.ButtonProps{
					Variant: action.Primary,
					Size:    theme.Small,
				}).Clicked() {
					a.confirmDeepLinkPlay(true)
				}
			})
		})
	})
	if dismissedByFreshInput(c, m, &open) || !open {
		a.cancelDeepLinkPlay()
	}
}
