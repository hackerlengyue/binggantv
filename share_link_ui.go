package main

import (
	"maps"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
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

func (a *app) openShareLinkSheet(cfg *model.Config, ch model.Channel, secretCapable bool) {
	a.shareLinkCfg = cfg
	a.shareLinkChannel = ch
	a.shareLinkSecretCapable = secretCapable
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

// openShareConfigDeepLink arms the share sheet for cfg. The default is always
// a credential-free link; the user must explicitly opt in to secrets.
func (a *app) openShareConfigDeepLink(cfg *model.Config) {
	defer a.publishUI(changeModal | changeNotices)
	defer a.bumpShareFormRev()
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
	a.openShareLinkSheet(&cp, nil, a.configShareSecretCapable(&cp))
}

// openShareChannelDeepLink arms the share sheet for one channel. A named
// per-route proxy is resolved here because the model formatter only sees the
// channel dictionary.
func (a *app) openShareChannelDeepLink(ch model.Channel) {
	defer a.publishUI(changeModal | changeNotices)
	defer a.bumpShareFormRev()
	if len(ch) == 0 {
		return
	}
	cloned := ch.Clone()
	a.openShareLinkSheet(nil, cloned, a.channelShareSecretCapable(cloned))
}

func (a *app) closeShareLinkModal() {
	defer a.publishUI(changeModal)
	defer a.bumpShareFormRev()
	a.shareLinkOpen = false
	a.shareLinkCfg = nil
	a.shareLinkChannel = nil
	a.shareLinkURL = ""
	a.shareLinkErr = ""
	a.shareLinkReport = model.ShareDeepLinkReport{}
	a.shareLinkSecretCapable = false
	a.shareIncludeSecrets = false
	// The incoming play-link confirmation is its own sheet: closing the share
	// sheet must not cancel it. Call cancelDeepLinkPlay explicitly only where
	// both sheets intentionally close together (a new deep link, Main close).
}

func (a *app) cancelDeepLinkPlay() {
	defer a.publishUI(changeModal)
	a.deepLinkPlayConfirmOpen = false
	a.deepLinkPlayPending = nil
}

// confirmDeepLinkPlay finishes an incoming play deep link after explicit
// recipient action. applySensitive=true applies the link's parsed proxy and
// Authorization/Cookie headers; applySensitive=false opens the stream without
// them.
func (a *app) confirmDeepLinkPlay(applySensitive bool) bool {
	defer a.publishUI(changeModal | changeNotices)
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
			a.publishUI(changeModal | changeNotices)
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
	defer a.publishUI(changeModal)
	defer a.bumpShareFormRev()
	a.shareLinkErr = ""
	a.shareLinkURL = ""
	a.shareLinkReport = model.ShareDeepLinkReport{}
	applyReport := func(rep model.ShareDeepLinkReport, missingNamedProxy bool, err error) {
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
	if a.shareLinkCfg != nil {
		proxyURL, missingNamedProxy := "", false
		if id := strings.TrimSpace(a.shareLinkCfg.ProxyID); id != "" && id != proxyChoiceDirect {
			if p, ok := a.userProxyByID(id); ok {
				proxyURL = p.URLString()
			} else {
				missingNamedProxy = true
			}
		}
		rep, err := model.InspectConfigDeepLinkWithProxy(a.shareLinkCfg, proxyURL, a.shareIncludeSecrets)
		applyReport(rep, missingNamedProxy, err)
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
		applyReport(rep, missingNamedProxy, err)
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
	type flagLabel struct {
		on  bool
		key string
	}
	appendGroup := func(prefixKey string, base []string, flags ...flagLabel) {
		items := append([]string(nil), base...)
		for _, fl := range flags {
			if fl.on {
				items = append(items, tr(fl.key))
			}
		}
		if len(items) > 0 {
			lines = append(lines, tr(prefixKey)+strings.Join(items, ", "))
		}
	}
	appendGroup("当前链接未包含（开启敏感凭据后可包含）：", rep.OmittedHeaders,
		flagLabel{rep.OmittedAccountCredentials, "账号/密码"},
		flagLabel{rep.OmittedURLCredentials, "地址内凭据"},
		flagLabel{rep.OmittedProxyCredentials, "代理凭据"},
	)
	appendGroup("打开链接时需接收端手动确认后才会应用：", rep.ConfirmationHeaders,
		flagLabel{rep.ProxyConfirmation, "专用代理"},
	)
	appendGroup("以下设置无法通过深链自动应用：", rep.UnsupportedHeaders,
		flagLabel{rep.ProxyIgnoredOnOpen, "专用代理（导入配置时需手动选择）"},
		flagLabel{rep.DirectProxyOmitted, "直连模式（不使用代理）"},
		flagLabel{rep.InvalidProxyOmitted, "无效或已失效的代理"},
	)
	return lines
}

// shareModalSignals is the window-local state of the share sheet and the
// incoming play deep-link confirmation dialog.
type shareModalSignals struct {
	url, err               *ui.Signal[string]
	secretCapable, secrets *ui.Signal[bool]
	notices                *ui.Signal[[]string]
	dlURL, dlProxy         *ui.Signal[string]
	dlAuth                 *ui.Signal[[]string]
}

func newShareModalSignals() *shareModalSignals {
	return &shareModalSignals{
		url:           ui.NewSignal(""),
		err:           ui.NewSignal(""),
		secretCapable: ui.NewSignal(false),
		secrets:       ui.NewSignal(false),
		notices:       ui.NewSignalFunc([]string(nil), slices.Equal),
		dlURL:         ui.NewSignal(""),
		dlProxy:       ui.NewSignal(""),
		dlAuth:        ui.NewSignalFunc([]string(nil), slices.Equal),
	}
}

func (a *app) projectShareModalSignals(w *windowSignals, sm *shareModalSignals) {
	if w == nil || sm == nil {
		return
	}
	w.modal.shareOpen.Set(a.shareLinkOpen)
	w.modal.deepLinkConfirmOpen.Set(a.deepLinkPlayConfirmOpen)
	sm.url.Set(a.shareLinkURL)
	sm.err.Set(a.shareLinkErr)
	sm.secretCapable.Set(a.shareLinkSecretCapable)
	sm.secrets.Set(a.shareIncludeSecrets)
	sm.notices.Set(a.shareLinkNoticeLines(func(key string) string {
		return i18n.TForLang(w.appearance.resolvedLang.Get(), key)
	}))
	if pending := a.deepLinkPlayPending; pending != nil {
		sm.dlURL.Set(redactDisplayURL(pending.url))
		sm.dlProxy.Set(redactDisplayEndpoint(pending.proxy))
		sm.dlAuth.Set(slices.Clone(pending.sensitiveNames))
		return
	}
	sm.dlURL.Set("")
	sm.dlProxy.Set("")
	sm.dlAuth.Set(nil)
}

// mountShareLinkModal mounts the share sheet and the deep-link play
// confirmation sheet for one window.
func (a *app) mountShareLinkModal(w *windowSignals) {
	if w == nil {
		return
	}
	a.ensureModalSignals(w)
	sm := newShareModalSignals()
	a.watchWindowUI(w, changeModal|changeAppearance|changeSettings|changeCatalog, func() {
		a.projectShareModalSignals(w, sm)
	})
	a.watchModalSeed(w, w.modal.shareRev, func() { a.projectShareModalSignals(w, sm) })
	a.mountShareLinkDialog(w, sm)
	a.mountDeepLinkConfirmDialog(w, sm)
}

// notifyUI queues a toast and wakes the notice consumers that flush it.
func (a *app) notifyUI(msg string, isErr bool) {
	a.setNotice(msg, isErr)
	a.publishUI(changeNotices)
}

// copyShareLink copies text and reports the clipboard outcome as a notice.
func (a *app) copyShareLink(text string) {
	c := ui.Current()
	c.WriteClipboardThen(text, func(err error) {
		if err != nil {
			a.notifyUI(a.locText("无法写入剪贴板"), true)
			return
		}
		a.notifyUI(a.locText("已复制分享链接"), false)
	})
}

func shareOutlinedBlock(radius s.Attr, padV, padH float32, children func()) {
	layout.Block(layout.BlockProps{Variant: layout.BlockOutlined}).
		Style(s.Width(s.Fill), radius, s.Padding(padV, padH)).
		Children(children)
}

func (a *app) mountShareDialogShell(
	w *windowSignals,
	modalKey string,
	open *ui.Signal[bool],
	titleKey, closeKey, actionsKey string,
	onDismiss, onClose func(),
	body func(lang i18n.Lang, tr func(string) func() string),
	actions func(tr func(string) func() string),
) {
	tr := trFunc(w)
	lobeModalKeyed(modalKey, open, onDismiss, func() {
		ui.DynamicOn(w.appearance.resolvedLang.Get, func(lang i18n.Lang) {
			ui.Column().Style(a9ModalWidth(w, 580), s.Gap(12)).Children(func() {
				lobeModalHeader(tr(titleKey), staticBool(false), closeKey, tr("关闭"), onClose)
				body(lang, tr)
				ui.Row().Key(actionsKey).
					Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.End), s.Gap(8)).
					Children(func() { actions(tr) })
			})
		})
	})
}

func (a *app) mountShareLinkDialog(w *windowSignals, sm *shareModalSignals) {
	a.mountShareDialogShell(w, "modal-share-link", w.modal.shareOpen,
		"分享链接", "share-link-close", "share-link-actions",
		func() {
			// The sheet's own dismiss can arrive after a deep link already closed
			// it; running close again then would republish and, before the split
			// above, cancel a just-armed play confirmation.
			if a.shareLinkOpen {
				a.closeShareLinkModal()
			}
		},
		a.closeShareLinkModal,
		func(lang i18n.Lang, tr func(string) func() string) {
			ui.Show(func() bool { return sm.err.Get() != "" }, func() {
				ui.Text(func() string {
					return i18n.TForLang(lang, "生成分享链接失败：") + i18n.TForLang(lang, sm.err.Get())
				}).Style(s.FontSize(12.5), a9ErrorTextStyle())
			}, func() {
				shareOutlinedBlock(a9RadiusLGStyle(), 10, 12, func() {
					layout.ScrollArea(layout.ScrollAreaProps{}, func() {
						ui.Text(func() string { return i18n.IsolateDisplayPathForLocale(string(lang), sm.url.Get()) }).
							Style(s.FontSize(12), a9PrimaryTextStyle())
					}).Style(s.Width(s.Fill), s.MaxHeight(108))
				})
				ui.Show(func() bool { return len(sm.notices.Get()) > 0 }, func() {
					shareOutlinedBlock(a9RadiusStyle(), 8, 10, func() {
						ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
							ui.For(sm.notices, func(line string) string { return line }, func(line string) {
								ui.Text(line).Style(s.FontSize(11.5), a9WarningTextStyle())
							})
						})
					})
				})
			})
			ui.Show(sm.secretCapable.Get, func() {
				lobeSettingsSwitchRow("share-link-secrets",
					tr("包含账号密码与敏感请求头"),
					tr("分享链接包含敏感凭据，请仅发送给可信的人。"),
					sm.secrets, false, func(on bool) {
						a.shareIncludeSecrets = on
						a.regenerateShareLink()
						a.publishUI(changeModal)
					})
			})
		},
		func(tr func(string) func() string) {
			action.Button(tr("复制链接"), action.ButtonProps{Variant: action.Filled, Size: theme.Small}).
				Disabled(func() bool { return sm.err.Get() != "" || sm.url.Get() == "" }).
				OnClick(func() { a.copyShareLink(sm.url.Peek()) })
			action.Button(tr("关闭"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).
				OnClick(a.closeShareLinkModal)
		},
	)
}

func (a *app) mountDeepLinkConfirmDialog(w *windowSignals, sm *shareModalSignals) {
	a.mountShareDialogShell(w, "modal-deeplink-play-confirm", w.modal.deepLinkConfirmOpen,
		"确认打开外部播放链接", "deeplink-play-close", "deeplink-play-actions",
		a.cancelDeepLinkPlay, a.cancelDeepLinkPlay,
		func(lang i18n.Lang, tr func(string) func() string) {
			ui.Text(tr("此播放链接包含自定义代理或认证请求头，请确认来源可信后再继续。")).
				Style(s.FontSize(12.5), a9WarningTextStyle())
			shareOutlinedBlock(a9RadiusLGStyle(), 10, 12, func() {
				ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
					ui.Text(func() string {
						return i18n.TForLang(lang, "目标地址：") + i18n.IsolateDisplayPathForLocale(string(lang), sm.dlURL.Get())
					}).Style(s.FontSize(12), a9PrimaryTextStyle())
					ui.Show(func() bool { return sm.dlProxy.Get() != "" }, func() {
						ui.Text(func() string {
							line := i18n.TForLang(lang, "专用代理：") + i18n.IsolateDisplayPathForLocale(string(lang), sm.dlProxy.Get())
							if model.ShareURLHasEmbeddedSecrets(a.deepLinkPendingProxy()) {
								line += " " + i18n.TForLang(lang, "（包含代理认证凭据，已隐藏）")
							}
							return line
						}).Style(s.FontSize(12), a9PrimaryTextStyle())
					})
					ui.Show(func() bool { return len(sm.dlAuth.Get()) > 0 }, func() {
						ui.Text(func() string {
							return i18n.TForLang(lang, "认证请求头：") + strings.Join(sm.dlAuth.Get(), ", ") + " " + i18n.TForLang(lang, "（凭据值已隐藏）")
						}).Style(s.FontSize(12), a9PrimaryTextStyle())
					})
				})
			})
		},
		func(tr func(string) func() string) {
			action.Button(tr("取消"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).
				OnClick(a.cancelDeepLinkPlay)
			action.Button(tr("忽略代理与认证播放"), action.ButtonProps{Variant: action.Default, Size: theme.Small}).
				OnClick(func() { a.confirmDeepLinkPlay(false) })
			action.Button(tr("应用并播放"), action.ButtonProps{Variant: action.Primary, Size: theme.Small}).
				OnClick(func() { a.confirmDeepLinkPlay(true) })
		},
	)
}

// deepLinkPendingProxy returns the pending deep link's proxy for the embedded
// secret check, or "" when nothing is pending.
func (a *app) deepLinkPendingProxy() string {
	if a.deepLinkPlayPending == nil {
		return ""
	}
	return a.deepLinkPlayPending.proxy
}

// renderShareLinkModal mounts the share and deep-link sheets for a standalone
// view such as a focused UI test.
func (a *app) renderShareLinkModal() {
	a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		ui.Current().Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout) }))
		a.mountShareLinkModal(w)
	})()
}
