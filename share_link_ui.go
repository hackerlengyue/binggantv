package main

import (
	"maps"
	"slices"
	"strings"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
)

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
	a.shareLinkSecretCapable = false
	a.shareIncludeSecrets = false
}

// regenerateShareLink rebuilds the displayed link when the secrets switch
// changes. A failure keeps the sheet open so the user sees the reason.
func (a *app) regenerateShareLink() {
	a.shareLinkErr = ""
	a.shareLinkURL = ""
	if a.shareLinkCfg != nil {
		proxyURL := ""
		if p, ok := a.userProxyByID(a.shareLinkCfg.ProxyID); ok {
			proxyURL = p.URLString()
		}
		link, err := model.FormatConfigDeepLinkWithProxy(a.shareLinkCfg, proxyURL, a.shareIncludeSecrets)
		if err != nil {
			a.shareLinkErr = err.Error()
			return
		}
		a.shareLinkURL = link
		return
	}
	if len(a.shareLinkChannel) != 0 {
		ch := a.shareLinkChannel.Clone()
		if id := strings.TrimSpace(ch[model.KeySourceProxyID]); id != "" && id != proxyChoiceDirect {
			if p, ok := a.userProxyByID(id); ok {
				ch[model.KeyHTTPProxy] = p.URLString()
			}
		}
		link, err := model.FormatChannelPlayDeepLink(ch, a.shareIncludeSecrets)
		if err != nil {
			a.shareLinkErr = err.Error()
			return
		}
		a.shareLinkURL = link
	}
}

func (a *app) configShareSecretCapable(cfg *model.Config) bool {
	if cfg == nil {
		return false
	}
	switch cfg.Type {
	case model.ConfigTypeRemote:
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
	case model.ConfigTypeXtream:
		if strings.TrimSpace(cfg.Username) != "" || strings.TrimSpace(cfg.Password) != "" || model.ShareURLHasEmbeddedSecrets(cfg.RemoteURL) {
			return true
		}
	case model.ConfigTypeStalker:
		if strings.TrimSpace(cfg.Password) != "" || model.ShareURLHasEmbeddedSecrets(cfg.RemoteURL) {
			return true
		}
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
	for _, raw := range []string{ch[model.KeyHTTPProxy], ch[model.KeySOCKS5Proxy]} {
		if model.ShareURLHasEmbeddedSecrets(raw) {
			return true
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(ch[model.KeyHTTPHeader], "\r\n", "\n"), "\n") {
		name, _, ok := strings.Cut(line, ":")
		if ok && model.IsSensitiveShareHeader(name) {
			return true
		}
	}
	if id := strings.TrimSpace(ch[model.KeySourceProxyID]); id != "" && id != proxyChoiceDirect {
		if p, ok := a.userProxyByID(id); ok && (p.Username != "" || p.Password != "") {
			return true
		}
	}
	return false
}

// renderShareLinkModal shows the generated aptv:// link, a credential opt-in
// (unchecked by default), and a copy action.
func (a *app) renderShareLinkModal(c *ui.Context) {
	if !a.shareLinkOpen {
		return
	}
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
				return
			}
			layout.Block(c.Key("share-link-box"), layout.BlockProps{
				Variant: layout.BlockOutlined,
			}).FillWidth().Radius(tk.BorderRadiusLG).Padding(10, 12).Children(func() {
				layout.ScrollArea(c.Key("share-link-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Text(c, i18n.IsolateDisplayPath(a.shareLinkURL)).
						FontSize(12).TextColor(tk.Text)
				}).FillWidth().MaxHeight(120)
			})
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
				}).Clicked() {
					mygo.Clipboard.WriteText(a.shareLinkURL)
					a.setNotice(tr("已复制分享链接"), false)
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
