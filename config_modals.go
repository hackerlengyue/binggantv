package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/source"
	"kankan/internal/store"
)

const proxyChoiceDirect = "__direct__"

func addConfigFormTitle(tab int) string {
	titles := []string{"添加订阅配置", "粘贴导入本地配置", "添加空白配置", "添加聚合配置", "添加 Xtream Codes", "添加 Stalker Portal"}
	if tab >= 0 && tab < len(titles) {
		return titles[tab]
	}
	return titles[0]
}

func (a *app) openAddConfigModal(tab int) {
	a.addModalGen++
	a.addModalOpen = true
	a.editCfgModalOpen = false
	a.addModalBusy = false
	a.addTabIndex = tab
	a.formTitle = ""
	a.formURL = ""
	a.formUA = ""
	a.formReferer = ""
	a.formHeaders = ""
	a.formEPGURL = ""
	a.formPasteText = ""
	a.formUsername = ""
	a.formPassword = ""
	a.formMAC = ""
	a.formAutoRefresh = true
	a.formRefreshMins = model.DefaultRefreshIntervalMinutes
	a.formNoPreview = tab == 5
	a.formAutoRefreshPreview = false
	a.formHideDelay = false
	a.formHideBuiltinLogo = false
	a.formHideGroup = false
	a.formFetchWithHeaders = true
	a.formProxyChoice = ""
	a.formAdvancedOpen = false
	a.mergeSelectedIDs = nil
	a.mergeSearchQuery = ""
	a.formError = ""
	if a.hasConfigFormWindow() {
		a.openConfigFormWindow(addConfigFormTitle(tab))
	}
}

func (a *app) closeAddConfigModal() {
	a.addModalOpen = false
	a.addModalBusy = false
	a.addModalGen++
	if !a.editCfgModalOpen {
		a.closeConfigFormWindow()
	}
}

func (a *app) closeEditConfigModal() {
	a.editCfgModalOpen = false
	if !a.addModalOpen {
		a.closeConfigFormWindow()
	}
}

func splitStandardHeaders(h map[string]string) (ua, ref, rest string) {
	if len(h) == 0 {
		return "", "", ""
	}
	other := make(map[string]string, len(h))
	for k, v := range h {
		switch {
		case strings.EqualFold(k, "User-Agent"):
			ua = v
		case strings.EqualFold(k, "Referer"):
			ref = v
		default:
			other[k] = v
		}
	}
	return ua, ref, formatHeadersString(other)
}

func combineStandardHeaders(ua, ref, rawRest string) map[string]string {
	hdrs := source.ParseCustomHeaders(rawRest)
	setCI := func(k, v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if hdrs == nil {
			hdrs = make(map[string]string)
		}
		for existing := range hdrs {
			if strings.EqualFold(existing, k) {
				delete(hdrs, existing)
				break
			}
		}
		hdrs[k] = v
	}
	setCI("User-Agent", ua)
	setCI("Referer", ref)
	if len(hdrs) == 0 {
		return nil
	}
	return hdrs
}

func (a *app) openEditConfigModal(cfg *model.Config) {
	if cfg == nil {
		return
	}
	a.editCfgModalOpen = true
	a.editCfgID = cfg.ID
	a.editCfgType = cfg.Type
	a.editCfgTitle = cfg.DisplayTitle()
	a.editCfgURL = cfg.RemoteURL
	ua, ref, rest := splitStandardHeaders(cfg.Headers)
	a.editCfgUA = ua
	a.editCfgReferer = ref
	a.editCfgHeaders = rest
	a.editCfgUsername = cfg.Username
	a.editCfgPassword = cfg.Password
	a.editCfgEPGURL = cfg.EPGURL
	if cfg.DirectProxy() {
		a.editCfgProxyID = proxyChoiceDirect
	} else {
		a.editCfgProxyID = cfg.ProxyID
	}
	mins := cfg.RefreshInterval
	if mins <= 0 {
		mins = model.DefaultRefreshIntervalMinutes
	}
	a.editCfgRefreshMins = float64(mins)
	a.editCfgAutoRefresh = cfg.AutoRefresh
	a.editCfgAutoRefreshPreview = cfg.AutoRefreshPreview
	a.editCfgNoPreview = cfg.NoPreview
	a.editCfgHideDelay = cfg.HideDelay
	a.editCfgHideBuiltinLogo = cfg.HideBuiltinLogo()
	a.editCfgHideGroup = cfg.HideGroup()
	a.editCfgFetchWithHeaders = cfg.FetchWithHeaders()
	a.editCfgAdvancedOpen = ua != "" || ref != "" || rest != "" || a.editCfgProxyID != "" || cfg.EPGURL != ""
	a.editCfgMergeSelectedIDs = slices.Clone(cfg.MergeSourceIDs)
	a.mergeSearchQuery = ""
	a.addModalOpen = false
	a.editCfgError = ""
	if a.hasConfigFormWindow() {
		a.openConfigFormWindow("修改配置")
	}
}

func formatHeadersString(h map[string]string) string {
	if len(h) == 0 {
		return ""
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+h[k])
	}
	return strings.Join(parts, "\n")
}

// buildProxySelectOptions builds ID-keyed SelectOptions for proxy pickers, disambiguating
// duplicate display names with their host:port so every named proxy remains uniquely selectable.
func (a *app) buildProxySelectOptions() []field.SelectOption {
	nameCount := make(map[string]int, len(a.userProxies))
	for _, p := range a.userProxies {
		nameCount[p.DisplayName()]++
	}
	opts := make([]field.SelectOption, 0, len(a.userProxies)+2)
	opts = append(opts,
		field.SelectOption{Value: "", Label: "跟随全局代理"},
		field.SelectOption{Value: proxyChoiceDirect, Label: "直连（不使用代理）"},
	)
	for _, p := range a.userProxies {
		lbl := p.DisplayName()
		if nameCount[lbl] > 1 {
			lbl = fmt.Sprintf("%s (%s:%s)", lbl, p.Host, p.Port)
		}
		opts = append(opts, field.SelectOption{Value: p.ID, Label: lbl})
	}
	return opts
}

func (a *app) openAddChannelModal(cfgID string) {
	a.openAddChannelModalTab(cfgID, 0)
}

func (a *app) openAddChannelModalTab(cfgID string, tab int) {
	a.channelModalGen++
	a.channelModalOpen = true
	a.channelModalBusy = false
	a.channelModalCfgID = cfgID
	a.channelModalTab = tab
	a.chFormURL = ""
	a.chFormName = ""
	a.chFormGroup = ""
	a.chFormTvgID = ""
	a.chFormTvgName = ""
	a.chFormLogo = ""
	a.chFormUA = ""
	a.chFormReferer = ""
	a.chFormHeaders = ""
	a.chFormCatchup = ""
	a.chFormCatchupSource = ""
	a.chFormHTTPProxy = ""
	a.chFormSOCKS5Proxy = ""
	a.chFormBatchText = ""
	a.chFusionVideoURL = ""
	a.chFusionAudioURL = ""
	a.chFusionVideoDelay = 0
	a.chFusionAudioDelay = 0
	a.channelFormError = ""
}

func (a *app) closeAddChannelModal() {
	a.channelModalOpen = false
	a.channelModalBusy = false
	a.channelModalGen++
}

func (a *app) syncLANPendingHead() {
	for len(a.lanPendingQueue) > 0 && a.lanPendingQueue[0].session != a.lanSessionID {
		a.lanPendingQueue = a.lanPendingQueue[1:]
	}
	if len(a.lanPendingQueue) == 0 {
		a.lanPendingSession = 0
		a.lanPendingPrepared = nil
		a.lanPendingTitle = ""
		a.lanPendingCount = 0
		return
	}
	head := a.lanPendingQueue[0]
	a.lanPendingSession = head.session
	a.lanPendingPrepared = head.prepared
	a.lanPendingTitle = head.title
	a.lanPendingCount = head.count
}

func (a *app) openLANUploadModal() {
	a.lanModalOpen = true
	a.lanError = ""
	a.lanStatus = "等待局域网浏览器使用下方带访问令牌的地址上传..."
	if a.lanServer != nil {
		a.lanURL = a.lanServer.URL()
		return
	}
	a.lanSessionID++
	mySession := a.lanSessionID
	a.lanPendingQueue = nil
	a.syncLANPendingHead()

	srv, err := source.StartLANUploadServer("", func(title string, raw []byte) error {
		cfg, parseErr := source.ImportLocalBytes(title, raw)
		if parseErr != nil {
			return parseErr
		}
		cfg.ID = store.NewID("cfg")
		cfg.Selected = false
		prepared, prepErr := store.PrepareConfigSaveNormalized(cfg)
		if prepErr != nil {
			return prepErr
		}

		// Queue in FIFO order for explicit desktop confirmation so sequential uploads never overwrite each other.
		const maxPendingLANUploads = 16
		var checkErr error
		a.dispatchSync(func() {
			if a.lanSessionID != mySession || !a.lanModalOpen {
				checkErr = errors.New("上传窗口已关闭，上传已取消")
				return
			}
			if len(a.lanPendingQueue) >= maxPendingLANUploads {
				checkErr = errors.New("待确认队列已满，请先在桌面端确认或忽略后再上传")
				return
			}
			a.lanPendingQueue = append(a.lanPendingQueue, lanPendingUpload{
				session:  mySession,
				title:    prepared.Config.DisplayTitle(),
				count:    prepared.Config.ChannelCount,
				prepared: prepared,
			})
			a.syncLANPendingHead()
			a.lanError = ""
			if len(a.lanPendingQueue) > 1 {
				a.lanStatus = fmt.Sprintf("共有 %d 份上传待桌面端确认（当前：「%s」）", len(a.lanPendingQueue), a.lanPendingTitle)
			} else {
				a.lanStatus = fmt.Sprintf("已收到「%s」（%d 个频道），请在桌面端点击确认导入", a.lanPendingTitle, a.lanPendingCount)
			}
		})
		return checkErr
	})
	if err != nil {
		a.lanError = err.Error()
		a.lanURL = ""
		return
	}
	a.lanServer = srv
	a.lanURL = srv.URL()
}

func (a *app) confirmPendingLANUpload() {
	if a.lanConfirmBusy {
		return
	}
	a.syncLANPendingHead()
	if a.lanPendingPrepared == nil || a.lanPendingSession != a.lanSessionID {
		return
	}
	mySession := a.lanSessionID
	a.lanConfirmGen++
	myConfirmGen := a.lanConfirmGen
	prepared := a.lanPendingPrepared
	a.lanConfirmBusy = true
	a.lanError = ""
	onOK := func(saved *model.Config) {
		if a.lanSessionID != mySession || a.lanConfirmGen != myConfirmGen {
			return
		}
		a.lanConfirmBusy = false
		if len(a.lanPendingQueue) > 0 && a.lanPendingQueue[0].prepared == prepared {
			a.lanPendingQueue = a.lanPendingQueue[1:]
		}
		a.syncLANPendingHead()
		status := fmt.Sprintf("已确认并导入「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount)
		if len(a.lanPendingQueue) > 0 {
			status = fmt.Sprintf("已导入「%s」，还有 %d 份待确认", saved.DisplayTitle(), len(a.lanPendingQueue))
		}
		a.lanStatus = status
		a.lanError = ""
		a.setNotice(status, false)
	}
	onErr := func(saveErr error) {
		if a.lanSessionID != mySession || a.lanConfirmGen != myConfirmGen {
			return
		}
		a.lanConfirmBusy = false
		a.syncLANPendingHead()
		a.lanError = "导入保存失败：" + saveErr.Error()
		a.setNotice(a.lanError, true)
	}
	if !a.hasDispatcher() {
		if a.store != nil {
			prepared.AutoAssignSeq = true
			prepared.Config.Selected = false
			if err := a.store.SavePreparedConfigWithDeps(prepared, nil); err != nil {
				onErr(err)
				return
			}
		} else if a.findConfigByID(prepared.Config.ID) == nil {
			prepared.Config.Seq = a.nextConfigSeq()
		}
		a.applyCommittedNewConfig(prepared.Config, false)
		onOK(prepared.Config)
		return
	}
	a.commitPreparedNewConfigAsync(prepared, onOK, onErr)
}

func (a *app) discardPendingLANUpload() {
	if a.lanConfirmBusy {
		return
	}
	if len(a.lanPendingQueue) > 0 {
		a.lanPendingQueue = a.lanPendingQueue[1:]
	}
	a.syncLANPendingHead()
	a.lanError = ""
	if len(a.lanPendingQueue) > 0 {
		a.lanStatus = fmt.Sprintf("已忽略上一份上传，还有 %d 份待确认", len(a.lanPendingQueue))
	} else {
		a.lanStatus = "已忽略该次上传，继续等待..."
	}
}

// stopLANUploadServer invalidates the session immediately and shuts down the HTTP server off the UI thread.
func (a *app) stopLANUploadServer() {
	a.lanSessionID++
	a.lanConfirmGen++
	a.lanModalOpen = false
	a.lanConfirmBusy = false
	a.lanPendingQueue = nil
	a.syncLANPendingHead()
	srv := a.lanServer
	a.lanServer = nil
	a.lanURL = ""
	if srv != nil {
		go func() {
			_ = srv.Close()
		}()
	}
}

func (a *app) openScanModal() {
	if a.scanConcurrency <= 0 {
		a.scanConcurrency = 8
	}
	if a.scanTimeout <= 0 {
		a.scanTimeout = 5
	}
	a.scanErr = ""
	a.setScanSaving(false)
	a.scanWinGen++
	a.scanModalOpen = true
	if a.hasScanWindow() {
		a.openScanWindow()
	}
}

func (a *app) requestDeleteConfig(cfg *model.Config) {
	if cfg == nil {
		return
	}
	a.deleteConfirmCfgID = cfg.ID
	a.deleteConfirmCfgTitle = cfg.DisplayTitle()
	a.deleteConfirmOpen = true
}

func (a *app) openEditChannelModal(cfgID string, ch model.Channel, isFav bool) {
	a.editChModalOpen = true
	a.editChIsFav = isFav
	a.editChCfgID = cfgID
	a.editChConfigRev = a.configRevs[cfgID]
	a.editChEntryID = ch.EntryID()
	a.editChOrigKey = ch.Key()
	a.editChOrigName = ch.Name()
	a.editChOrigURL = ch.URL()
	a.editChOrigGroup = ch.Group()
	a.editChOrigTvgID = ch.TvgID()
	a.editChOrigLogo = ch.TvgLogo()
	a.editChOrigStreamID = strings.TrimSpace(ch[model.KeyStreamID])
	a.editChOrigStalkerCmd = strings.TrimSpace(ch[model.KeyStalkerCmd])
	a.editChOrigSnap = ch.Clone()
	a.editChName = ch.Name()
	a.editChURL = ch.URL()
	a.editChGroup = ch.Group()
	a.editChTvgID = ch[model.KeyTvgID]
	a.editChTvgName = ch[model.KeyTvgName]
	a.editChLogo = ch[model.KeyTvgLogo]
	a.editChUA = ch[model.KeyHTTPUserAgent]
	a.editChReferer = ch[model.KeyHTTPReferrer]
	a.editChHeaders = ch[model.KeyHTTPHeader]
	a.editChCatchup = ch[model.KeyCatchup]
	a.editChCatchupSource = ch[model.KeyCatchupSource]
	a.editChHTTPProxy = ch[model.KeyHTTPProxy]
	a.editChSOCKS5Proxy = ch[model.KeySOCKS5Proxy]
	a.editChIsFusion = strings.TrimSpace(ch[model.KeyIsFusion]) == "1" || strings.TrimSpace(ch[model.KeyFusionAudio]) != ""
	a.editChFusionVideo = ch[model.KeyFusionVideo]
	if a.editChIsFusion && strings.TrimSpace(a.editChFusionVideo) == "" {
		a.editChFusionVideo = ch.URL()
	}
	a.editChFusionAudio = ch[model.KeyFusionAudio]
	a.editChVideoDelay = ch[model.KeyVideoDelay]
	a.editChAudioDelay = ch[model.KeyAudioDelay]
	a.editChError = ""
}

func (a *app) renderModals(c *ui.Context) {
	a.renderGuideModal(c)
	a.renderAddConfigModal(c)
	a.renderEditConfigModal(c)
	a.renderAddChannelModal(c)
	a.renderLANUploadModal(c)
	a.renderDeleteConfirmDialog(c)
	a.renderScanModal(c)
	a.renderEditChannelModal(c)
	a.renderCategoryManageModal(c)
	a.renderChannelDetailModal(c)
}

func (a *app) renderGuideModal(c *ui.Context) {
	tk := lobeTokens(c)
	lobeModal(c.Key("modal-guide"), &a.guideModalOpen, func() {
		title := a.guideModalTitle
		if title == "" {
			title = "如何开始?"
		}
		ui.Column(c).Width(440).Gap(14).Children(func() {
			lobeModalHeader(c, title, false, "guide-close", "关闭", func() {
				a.guideModalOpen = false
			})

			ui.Text(c, "点击「配置」页右上角添加按钮，导入 M3U/TXT 订阅、本地文件、Xtream Codes 或 Stalker Portal 直播源，即可播放直播、查看 EPG 节目单、回看、投屏及开启 AI 实时字幕。").
				FontSize(13).TextColor(tk.TextSecondary)

			ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
				if action.Button(c.Key("guide-goto-cfg"), "前往配置中心", action.ButtonProps{
					Variant: action.Default,
				}).Clicked() {
					a.guideModalOpen = false
					a.activeTab = "configs"
				}
				if action.Button(c.Key("guide-add-sub"), "添加订阅配置", action.ButtonProps{
					Variant: action.Primary,
				}).Clicked() {
					a.guideModalOpen = false
					a.openAddConfigModal(0)
				}
			})
		})
	})
}

func (a *app) renderConfigDisplaySwitches(
	c *ui.Context,
	keyPrefix string,
	showAutoRefresh bool,
	autoRefresh *bool,
	refreshMins *float64,
	showPreviewSwitches bool,
	noPreview *bool,
	autoRefreshPreview *bool,
	showHideDelay bool,
	hideDelay *bool,
	hideBuiltinLogo *bool,
	hideGroup *bool,
	disabled bool,
) {
	tk := lobeTokens(c)
	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadius).Padding(12, 14).Gap(8).Children(func() {
		ui.Text(c, "更新与显示").FontSize(12.5).FontWeight(600).TextColor(tk.TextHeading)
		if showAutoRefresh {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "自动刷新配置").FontSize(12.5).TextColor(tk.Text).Grow(1)
				choice.Switch(c.Key(keyPrefix+"-auto-ref"), autoRefresh, choice.SwitchProps{Size: 0}).Disabled(disabled)
			})
			if *autoRefresh && refreshMins != nil {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, "刷新间隔（分钟）").FontSize(11.5).TextColor(tk.TextDescription).Grow(1)
					lobeNumberInput(c.Key(keyPrefix+"-ref-mins"), refreshMins, 30, 1440, 30, disabled)
				})
			}
		}
		if showPreviewSwitches {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "关闭预览图").FontSize(12.5).TextColor(tk.Text).Grow(1)
				choice.Switch(c.Key(keyPrefix+"-no-prev"), noPreview, choice.SwitchProps{Size: 0}).Disabled(disabled)
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "自动刷新预览图").FontSize(12.5).TextColor(tk.Text).Grow(1)
				choice.Switch(c.Key(keyPrefix+"-auto-prev"), autoRefreshPreview, choice.SwitchProps{Size: 0}).Disabled(disabled || *noPreview)
			})
		}
		if showHideDelay {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "关闭延迟检测").FontSize(12.5).TextColor(tk.Text).Grow(1)
				choice.Switch(c.Key(keyPrefix+"-hide-delay"), hideDelay, choice.SwitchProps{Size: 0}).Disabled(disabled)
			})
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "关闭内置台标").FontSize(12.5).TextColor(tk.Text).Grow(1)
			choice.Switch(c.Key(keyPrefix+"-hide-logo"), hideBuiltinLogo, choice.SwitchProps{Size: 0}).Disabled(disabled)
		})
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "不显示分组").FontSize(12.5).TextColor(tk.Text).Grow(1)
			choice.Switch(c.Key(keyPrefix+"-hide-grp"), hideGroup, choice.SwitchProps{Size: 0}).Disabled(disabled)
		})
	})
}

func (a *app) renderConfigAdvancedSection(
	c *ui.Context,
	keyPrefix string,
	open *bool,
	ua, referer, headers, epgURL, proxyChoice *string,
	showFetchConsent bool,
	fetchWithHeaders *bool,
	showProxy bool,
	disabled bool,
) {
	tk := lobeTokens(c)
	toggle := ui.ButtonBase(c.Key(keyPrefix+"-adv-btn")).Row().AlignItems(ui.Center).Gap(5).
		Padding(2, 4).Radius(tk.BorderRadiusXS).Cursor(ui.CursorPointer).Label("高级设置")
	toggle.Children(func() {
		chev := lucide.ChevronRight()
		if *open {
			chev = lucide.ChevronDown()
		}
		ui.Icon(c, chev).FontSize(13).TextColor(tk.TextSecondary)
		ui.Text(c, "高级设置").FontSize(12.5).FontWeight(500).TextColor(tk.TextSecondary)
	})
	if toggle.Clicked() {
		*open = !*open
	}
	if !*open {
		return
	}

	layout.Block(c, layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).FillWidth().Radius(tk.BorderRadius).Padding(12, 14).Gap(10).Children(func() {
		ui.Row(c).FillWidth().Gap(10).Children(func() {
			ui.Field(c.Key(keyPrefix+"-f-ua"), "User-Agent", func() {
				lobeInput(c.Key(keyPrefix+"-ua"), ua, "可选", disabled, false)
			}).Grow(1)
			ui.Field(c.Key(keyPrefix+"-f-ref"), "Referer", func() {
				lobeInput(c.Key(keyPrefix+"-ref"), referer, "可选", disabled, false)
			}).Grow(1)
		})
		ui.Field(c.Key(keyPrefix+"-f-hdr"), "自定义 Header", func() {
			lobeTextArea(c.Key(keyPrefix+"-hdr"), headers, "每行一条 Name: Value 或 Name=Value", 2, 4, disabled, false)
		})
		if epgURL != nil {
			ui.Field(c.Key(keyPrefix+"-f-epg"), "专属 EPG 地址", func() {
				lobeInput(c.Key(keyPrefix+"-epg"), epgURL, "可选，优先于全局 EPG", disabled, false)
			})
		}
		if showFetchConsent && fetchWithHeaders != nil {
			choice.Checkbox(c.Key(keyPrefix+"-fetch-hdr"), fetchWithHeaders, "拉取订阅列表时也使用以上请求头", choice.CheckboxProps{}).Disabled(disabled)
		}
		if showProxy && proxyChoice != nil {
			// The chosen named proxy may have been deleted in Settings while this form stayed
			// open. field.Select shows a blank trigger for a value missing from its options, so
			// fall the choice back to the global proxy before it reaches the picker (Round 56).
			*proxyChoice = a.resolveNamedProxyChoice(*proxyChoice)
			opts := a.buildProxySelectOptions()
			ui.Field(c.Key(keyPrefix+"-f-proxy"), "配置专属代理", func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Children(func() {
						lobeSelectOptions(c.Key(keyPrefix+"-proxy"), proxyChoice, opts, 0, disabled)
					})
					if action.Button(c.Key(keyPrefix+"-add-proxy"), "+ 添加代理", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Disabled(disabled).Clicked() {
						a.openNewProxySheet()
						a.openSettingsWindow()
					}
				})
			})
		}
	})
}

// configFormWindowView renders the independent Add / Edit Config window (matching real APTV).
func (a *app) configFormWindowView(c *ui.Context) {
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)
	_, winH := c.Size()
	maxBodyH := float32(430)
	if winH > 0 {
		maxBodyH = max(220, winH-110)
	}
	ui.Column(c.Key("cfg-form-win-root")).Fill().Padding(16, 20, 18, 20).Gap(12).Children(func() {
		if a.addModalOpen {
			a.renderAddConfigFormBody(c, maxBodyH)
		} else if a.editCfgModalOpen {
			a.renderEditConfigFormBody(c, maxBodyH)
		}
	})
	a.flushToasts(c)
}

func (a *app) renderAddConfigFormBody(c *ui.Context, maxBodyH float32) {
	curTitle := addConfigFormTitle(a.addTabIndex)
	lobeModalHeader(c, curTitle, a.addModalBusy, "add-cfg-close", "取消", func() {
		a.closeAddConfigModal()
	})

	switch a.addTabIndex {
	case 0:
		a.renderAddRemoteForm(c, maxBodyH)
	case 1:
		a.renderAddLocalPasteForm(c, maxBodyH)
	case 2:
		a.renderAddBlankForm(c, maxBodyH)
	case 3:
		a.renderAddMergeForm(c, maxBodyH)
	case 4:
		a.renderAddXtreamForm(c, maxBodyH)
	case 5:
		a.renderAddStalkerForm(c, maxBodyH)
	}
}

func (a *app) renderAddConfigModal(c *ui.Context) {
	if a.hasConfigFormWindow() {
		return
	}
	// Headless / fallback modal when no independent window host is wired.
	winW, winH := c.Size()
	modalW := float32(660)
	if winW > 0 && winW-64 < modalW {
		modalW = max(460, winW-64)
	}
	maxBodyH := float32(430)
	if winH > 0 && winH-160 < maxBodyH {
		maxBodyH = max(210, winH-160)
	}

	m := lobeModal(c.Key("modal-add-cfg"), &a.addModalOpen, func() {
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			a.renderAddConfigFormBody(c, maxBodyH)
		})
	})
	if m.Dismissed() {
		a.closeAddConfigModal()
	}
}

func (a *app) renderAddRemoteForm(c *ui.Context, maxBodyH float32) {
	tk := lobeTokens(c)
	layout.ScrollArea(c.Key("add-remote-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
				ui.Column(c).Grow(3).MinWidth(0).Gap(10).Children(func() {
					ui.Field(c.Key("f-remote-url"), "订阅地址 *", func() {
						lobeInput(c.Key("form-remote-url"), &a.formURL, "支持 M3U / TXT 远程地址", a.addModalBusy, a.formError != "")
					}).Error(a.formError)

					if strings.TrimSpace(a.formURL) != "" && !a.addModalBusy {
						det := source.DetectURL(a.formURL)
						switch det.Kind {
						case source.URLKindXtreamList, source.URLKindXtreamChannel:
							layout.Block(c, layout.BlockProps{
								Variant: layout.BlockFilled,
							}).FillWidth().Padding(8, 10).Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
									ui.Text(c, "检测到 Xtream Codes 配置").FontSize(12).TextColor(tk.Text).Grow(1)
									if action.Button(c.Key("convert-xtream"), "转为 Xtream", action.ButtonProps{
										Variant: action.Default,
										Size:    theme.Small,
									}).Clicked() {
										a.addTabIndex = 4
										a.formURL = det.ServerURL
										a.formUsername = det.Username
										a.formPassword = det.Password
										if a.formTitle == "" {
											a.formTitle = det.Title
										}
										a.formError = ""
									}
								})
							})
						case source.URLKindSingleChannel:
							if m3u.IsSupportedStreamURL(strings.TrimSpace(a.formURL)) {
								layout.Block(c, layout.BlockProps{
									Variant: layout.BlockFilled,
								}).FillWidth().Padding(8, 10).Children(func() {
									ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
										ui.Text(c, "检测到单频道地址").FontSize(12).TextColor(tk.Text).Grow(1)
										if action.Button(c.Key("convert-blank"), "存为空白配置", action.ButtonProps{
											Variant: action.Default,
											Size:    theme.Small,
										}).Clicked() {
											rawStream := strings.TrimSpace(a.formURL)
											if !m3u.IsSupportedStreamURL(rawStream) {
												a.formError = "请输入有效的直播流地址（请检查协议和端口）"
												return
											}
											title := strings.TrimSpace(a.formTitle)
											if title == "" {
												title = det.Title
											}
											ch := model.Channel{model.KeyName: title, model.KeyURL: rawStream}
											cfg := source.NewBlankConfig(title, &ch)
											a.applyFormOptionsToConfig(cfg, true)
											if err := a.saveAndActivateConfig(cfg, false); err != nil {
												a.formError = "保存失败：" + err.Error()
												return
											}
											a.closeAddConfigModal()
											a.setNotice("已添加空白配置「"+cfg.DisplayTitle()+"」", false)
										}
									})
								})
							}
						}
					}

					ui.Field(c.Key("f-remote-title"), "配置名称", func() {
						lobeInput(c.Key("form-remote-title"), &a.formTitle, "留空自动命名", a.addModalBusy, false)
					})
				})

				ui.Column(c).Grow(2).MinWidth(200).Children(func() {
					a.renderConfigDisplaySwitches(c, "add-rem", true, &a.formAutoRefresh, &a.formRefreshMins,
						true, &a.formNoPreview, &a.formAutoRefreshPreview, true, &a.formHideDelay,
						&a.formHideBuiltinLogo, &a.formHideGroup, a.addModalBusy)
				})
			})

			a.renderConfigAdvancedSection(c, "add-rem", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, &a.formProxyChoice,
				true, &a.formFetchWithHeaders, true, a.addModalBusy)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Gap(8).Shrink(0).Children(func() {
		lbl := "保存"
		if a.addModalBusy {
			lbl = "正在验证..."
		}
		if action.Button(c.Key("submit-remote"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitRemoteConfig()
		}
	})
}

func (a *app) renderAddLocalPasteForm(c *ui.Context, maxBodyH float32) {
	layout.ScrollArea(c.Key("add-local-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
			ui.Field(c.Key("f-local-title"), "配置名称", func() {
				lobeInput(c.Key("form-local-title"), &a.formTitle, "例如：本地直播源", a.addModalBusy, false)
			})
			ui.Field(c.Key("f-local-paste"), "M3U / TXT 内容", func() {
				lobeTextArea(c.Key("form-local-paste"), &a.formPasteText, "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://...", 6, 10, a.addModalBusy, a.formError != "")
			}).Error(a.formError)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
		if action.Button(c.Key("local-pick-file"), "选择本地文件...", action.ButtonProps{
			Variant: action.Default,
		}).Disabled(a.addModalBusy).Clicked() {
			a.importLocalFileDialogAsync(true)
		}
		ui.Spacer(c)
		lbl := "导入"
		if a.addModalBusy {
			lbl = "正在解析..."
		}
		if action.Button(c.Key("submit-local-paste"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitLocalPasteConfig()
		}
	})
}

func (a *app) submitLocalPasteConfig() {
	raw := a.formPasteText
	if strings.TrimSpace(raw) == "" {
		a.formError = "请粘贴 M3U/TXT 内容或点击选择本地文件"
		return
	}
	title := a.formTitle
	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	a.formError = ""
	a.addModalBusy = true

	go func() {
		cfg, parseErr := source.ImportLocalBytes(title, []byte(raw))
		var prepared *store.PreparedConfigSave
		if parseErr == nil {
			cfg.ID = store.NewID("cfg")
			cfg.Seq = seq
			cfg.Selected = true
			prepared, parseErr = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if parseErr != nil {
				a.addModalBusy = false
				a.formError = parseErr.Error()
				return
			}
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf("已导入本地配置「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(err error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = "保存失败：" + err.Error()
				}
			})
		})
	}()
}

func (a *app) renderAddBlankForm(c *ui.Context, maxBodyH float32) {
	layout.ScrollArea(c.Key("add-blank-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
				ui.Column(c).Grow(3).MinWidth(0).Gap(10).Children(func() {
					ui.Field(c.Key("f-blank-title"), "配置名称 *", func() {
						lobeInput(c.Key("form-blank-title"), &a.formTitle, "例如：自建频道", false, a.formError != "")
					}).Error(a.formError)
				})
				ui.Column(c).Grow(2).MinWidth(200).Children(func() {
					a.renderConfigDisplaySwitches(c, "add-blk", false, nil, nil,
						true, &a.formNoPreview, &a.formAutoRefreshPreview, true, &a.formHideDelay,
						&a.formHideBuiltinLogo, &a.formHideGroup, false)
				})
			})
			a.renderConfigAdvancedSection(c, "add-blk", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, &a.formProxyChoice,
				false, nil, true, false)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
		if action.Button(c.Key("submit-blank"), "创建", action.ButtonProps{
			Variant: action.Primary,
		}).Clicked() {
			cfg := source.NewBlankConfig(a.formTitle, nil)
			a.applyFormOptionsToConfig(cfg, true)
			if err := a.saveAndActivateConfig(cfg, false); err != nil {
				a.formError = err.Error()
				return
			}
			a.closeAddConfigModal()
			a.setNotice("已创建空白配置「"+cfg.DisplayTitle()+"」", false)
		}
	})
}

func (a *app) renderAddMergeForm(c *ui.Context, maxBodyH float32) {
	tk := lobeTokens(c)
	layout.ScrollArea(c.Key("add-merge-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
				ui.Column(c).Grow(3).MinWidth(0).Gap(10).Children(func() {
					ui.Field(c.Key("f-merge-title"), "配置名称", func() {
						lobeInput(c.Key("form-merge-title"), &a.formTitle, "例如：聚合配置", a.addModalBusy, a.formError != "")
					}).Error(a.formError)

					ui.Field(c.Key("f-merge-src"), "选择要聚合的配置（按选择顺序优先）", func() {
						ui.Column(c).FillWidth().Gap(6).Children(func() {
							field.SearchBar(c.Key("merge-src-search"), &a.mergeSearchQuery, field.SearchBarProps{
								Placeholder: "搜索配置",
								Variant:     field.InputOutlined,
								Size:        theme.Small,
							}).Label("搜索来源配置")
							layout.Block(c, layout.BlockProps{
								Variant: layout.BlockFilled,
							}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
								layout.ScrollArea(c.Key("merge-src-scroll"), layout.ScrollAreaProps{}, func() {
									ui.Column(c).FillWidth().Padding(8, 10).Gap(6).Children(func() {
										q := strings.TrimSpace(strings.ToLower(a.mergeSearchQuery))
										count := 0
										for _, cfg := range a.configs {
											if cfg.Archive || cfg.Type == model.ConfigTypeMerge {
												continue
											}
											if q != "" && !strings.Contains(strings.ToLower(cfg.DisplayTitle()), q) {
												continue
											}
											count++
											checked := slices.Contains(a.mergeSelectedIDs, cfg.ID)
											label := fmt.Sprintf("%s（%d 频道）", cfg.DisplayTitle(), cfg.ChannelCount)
											if idx := slices.Index(a.mergeSelectedIDs, cfg.ID); idx >= 0 {
												label = fmt.Sprintf("[%d] %s", idx+1, label)
											}
											cb := choice.Checkbox(c.Key("merge-cb-"+cfg.ID), &checked, label, choice.CheckboxProps{}).Disabled(a.addModalBusy)
											if cb.Changed() {
												if checked {
													a.mergeSelectedIDs = append(a.mergeSelectedIDs, cfg.ID)
												} else {
													a.mergeSelectedIDs = slices.DeleteFunc(a.mergeSelectedIDs, func(id string) bool { return id == cfg.ID })
												}
											}
										}
										if count == 0 {
											ui.Text(c, "暂无可聚合的非归档配置").FontSize(12).TextColor(tk.TextDescription)
										}
									})
								}).FillWidth().Height(150)
							})
						})
					})
				})

				ui.Column(c).Grow(2).MinWidth(200).Children(func() {
					a.renderConfigDisplaySwitches(c, "add-mrg", true, &a.formAutoRefresh, &a.formRefreshMins,
						true, &a.formNoPreview, &a.formAutoRefreshPreview, true, &a.formHideDelay,
						&a.formHideBuiltinLogo, &a.formHideGroup, a.addModalBusy)
				})
			})
			a.renderConfigAdvancedSection(c, "add-mrg", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, nil,
				false, nil, false, a.addModalBusy)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
		lbl := "保存"
		if a.addModalBusy {
			lbl = "正在聚合..."
		}
		if action.Button(c.Key("submit-merge"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitMergeConfigAsync()
		}
	})
}

// resolveNamedProxyChoice normalises a config-form proxy selection. A named proxy that
// no longer exists (deleted in Settings while the form stayed open) resolves to "" so
// the saved config follows the global proxy instead of keeping a dangling binding that
// would later fail playback with "配置绑定的代理 … 不存在或已被删除" (Round 56).
func (a *app) resolveNamedProxyChoice(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" || id == proxyChoiceDirect {
		return id
	}
	if _, ok := a.userProxyByID(id); !ok {
		return ""
	}
	return id
}

// rebindPreparedConfigProxy re-resolves the named proxy an in-flight Add Config was bound to
// when its fetch started. The proxy may have been deleted in Settings while the fetch ran, and
// the prepared snapshot still carries its ID, so the binding is re-resolved on the UI thread
// right before the commit: a deleted proxy clears ProxyID and the new config follows the global
// proxy instead of being saved with a dangling binding (Round 56).
func (a *app) rebindPreparedConfigProxy(prepared *store.PreparedConfigSave) {
	if prepared == nil || prepared.Config == nil {
		return
	}
	prepared.Config.ProxyID = a.resolveNamedProxyChoice(prepared.Config.ProxyID)
}

func (a *app) applyFormOptionsToConfig(cfg *model.Config, allowProxy bool) {
	if cfg == nil {
		return
	}
	cfg.Headers = combineStandardHeaders(a.formUA, a.formReferer, a.formHeaders)
	cfg.EPGURL = strings.TrimSpace(a.formEPGURL)
	cfg.AutoRefresh = a.formAutoRefresh
	if mins := int(a.formRefreshMins); mins >= 30 {
		cfg.RefreshInterval = mins
	}
	cfg.NoPreview = a.formNoPreview || cfg.Type == model.ConfigTypeStalker
	cfg.AutoRefreshPreview = !cfg.NoPreview && a.formAutoRefreshPreview
	cfg.HideDelay = a.formHideDelay
	cfg.SetHideBuiltinLogo(a.formHideBuiltinLogo)
	cfg.SetHideGroup(a.formHideGroup)
	cfg.SetFetchWithHeaders(a.formFetchWithHeaders)
	if allowProxy {
		if a.formProxyChoice == proxyChoiceDirect {
			cfg.ProxyID = ""
			cfg.SetDirectProxy(true)
		} else {
			cfg.ProxyID = a.resolveNamedProxyChoice(a.formProxyChoice)
			cfg.SetDirectProxy(false)
		}
	}
}

func (a *app) submitMergeConfigAsync() {
	if len(a.mergeSelectedIDs) == 0 {
		a.formError = "请至少选择一个配置进行聚合"
		return
	}
	title := a.formTitle
	selectedIDs := make([]string, 0, len(a.mergeSelectedIDs))
	seenSelected := make(map[string]struct{}, len(a.mergeSelectedIDs))
	for _, id := range a.mergeSelectedIDs {
		if _, dup := seenSelected[id]; dup {
			continue
		}
		seenSelected[id] = struct{}{}
		selectedIDs = append(selectedIDs, id)
	}
	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	srcSnaps := make([]*model.Config, 0, len(selectedIDs))
	startDepRevs := make(map[string]uint64, len(selectedIDs))
	for _, id := range selectedIDs {
		c := a.findConfigByID(id)
		if c == nil || c.Archive || c.Type == model.ConfigTypeMerge {
			a.formError = "所选来源配置中存在已归档或已删除的配置，请重新选择"
			return
		}
		srcSnaps = append(srcSnaps, shallowCloneConfig(c))
		startDepRevs[id] = a.configRevs[id]
	}
	// Capture display/header options on UI thread before launching worker goroutine.
	optDraft := &model.Config{Type: model.ConfigTypeMerge}
	a.applyFormOptionsToConfig(optDraft, false)

	a.formError = ""
	a.addModalBusy = true
	st := a.store

	if st != nil {
		if !a.beginStoreWrite() {
			a.addModalBusy = false
			return
		}
	}
	go func() {
		var buildErr error
		if st != nil {
			defer a.endStoreWrite()
			for i, s := range srcSnaps {
				dbRev, revErr := st.GetConfigRev(s.ID)
				if revErr != nil {
					if errors.Is(revErr, sql.ErrNoRows) {
						buildErr = store.ErrConfigConflict
					} else {
						buildErr = revErr
					}
					break
				}
				if dbRev != s.Rev {
					fresh, getErr := st.GetConfig(s.ID)
					if getErr != nil {
						if errors.Is(getErr, sql.ErrNoRows) {
							buildErr = store.ErrConfigConflict
						} else {
							buildErr = getErr
						}
						break
					}
					if fresh.Archive || fresh.Type == model.ConfigTypeMerge {
						buildErr = store.ErrConfigConflict
						break
					}
					fresh.NormalizeDefaults()
					srcSnaps[i] = fresh
				}
			}
		}
		var cfg *model.Config
		var prepared *store.PreparedConfigSave
		var expectedDeps map[string]store.ExpectedDepState
		if buildErr == nil {
			expectedDeps = make(map[string]store.ExpectedDepState, len(srcSnaps))
			for _, s := range srcSnaps {
				expectedDeps[s.ID] = store.ExpectedDepState{Exists: true, Archive: false, Rev: s.Rev}
			}
			cfg, buildErr = source.NewMergeConfig(title, selectedIDs, srcSnaps)
		}
		if buildErr == nil && len(cfg.MergeSourceIDs) != len(selectedIDs) {
			buildErr = store.ErrConfigConflict
		}
		if buildErr == nil {
			cfg.ID = store.NewID("cfg")
			cfg.Seq = seq
			cfg.Selected = true
			cfg.Headers = optDraft.Headers
			cfg.EPGURL = optDraft.EPGURL
			cfg.AutoRefresh = optDraft.AutoRefresh
			cfg.RefreshInterval = optDraft.RefreshInterval
			cfg.NoPreview = optDraft.NoPreview
			cfg.AutoRefreshPreview = optDraft.AutoRefreshPreview
			cfg.HideDelay = optDraft.HideDelay
			cfg.MetaData = optDraft.MetaData
			prepared, buildErr = store.PrepareConfigSaveNormalized(cfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if buildErr != nil {
				a.addModalBusy = false
				if errors.Is(buildErr, store.ErrConfigConflict) {
					a.formError = "所选来源配置在聚合期间已变更、归档或删除，请重试"
				} else {
					a.formError = buildErr.Error()
				}
				return
			}
			for depID, want := range expectedDeps {
				cur := a.findConfigByID(depID)
				if cur == nil || cur.Archive || cur.Type == model.ConfigTypeMerge ||
					(st == nil && (a.configRevs[depID] != startDepRevs[depID] || cur.Rev != want.Rev)) {
					a.addModalBusy = false
					a.formError = "所选来源配置在聚合期间已变更、归档或删除，请重试"
					return
				}
			}
			a.commitPreparedNewConfigWithDepsAsync(prepared, expectedDeps, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf("已创建聚合配置「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					if errors.Is(saveErr, store.ErrConfigConflict) {
						a.formError = "所选来源配置在聚合期间已变更、归档或删除，请重试"
					} else {
						a.formError = "保存失败：" + saveErr.Error()
					}
				}
			})
		})
	}()
}

func (a *app) renderAddXtreamForm(c *ui.Context, maxBodyH float32) {
	layout.ScrollArea(c.Key("add-xt-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
				// Matches real APTV 06-xtream-top.png: Server, Username, Password first, optional Name last.
				ui.Column(c).Grow(3).MinWidth(0).Gap(10).Children(func() {
					ui.Field(c.Key("f-xt-url"), "服务地址 *", func() {
						lobeInput(c.Key("form-xt-url"), &a.formURL, "http://域名或IP:端口", a.addModalBusy, a.formError != "")
					}).Error(a.formError)
					ui.Field(c.Key("f-xt-user"), "用户名 *", func() {
						lobeInput(c.Key("form-xt-user"), &a.formUsername, "username", a.addModalBusy, false)
					})
					ui.Field(c.Key("f-xt-pass"), "密码 *", func() {
						lobePasswordInput(c.Key("form-xt-pass"), &a.formPassword, "password", a.addModalBusy, false)
					})
					ui.Field(c.Key("f-xt-title"), "配置名称", func() {
						lobeInput(c.Key("form-xt-title"), &a.formTitle, "可选", a.addModalBusy, false)
					})
				})
				ui.Column(c).Grow(2).MinWidth(200).Children(func() {
					a.renderConfigDisplaySwitches(c, "add-xt", true, &a.formAutoRefresh, &a.formRefreshMins,
						true, &a.formNoPreview, &a.formAutoRefreshPreview, true, &a.formHideDelay,
						&a.formHideBuiltinLogo, &a.formHideGroup, a.addModalBusy)
				})
			})
			a.renderConfigAdvancedSection(c, "add-xt", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, &a.formProxyChoice,
				false, nil, true, a.addModalBusy)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
		lbl := "保存"
		if a.addModalBusy {
			lbl = "正在连接..."
		}
		if action.Button(c.Key("submit-xtream"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitXtreamConfig()
		}
	})
}

func (a *app) renderAddStalkerForm(c *ui.Context, maxBodyH float32) {
	tk := lobeTokens(c)
	layout.ScrollArea(c.Key("add-sp-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
				// Matches real APTV 07-stalker-top.png: Portal URL, MAC first, optional Name last.
				ui.Column(c).Grow(3).MinWidth(0).Gap(10).Children(func() {
					ui.Field(c.Key("f-sp-url"), "Portal 地址 *", func() {
						lobeInput(c.Key("form-sp-url"), &a.formURL, "http://portal.example.com/c/", a.addModalBusy, a.formError != "")
					}).Error(a.formError)
					ui.Field(c.Key("f-sp-mac"), "MAC 地址 *", func() {
						lobeInput(c.Key("form-sp-mac"), &a.formMAC, "00:1A:79:XX:XX:XX", a.addModalBusy, false)
					})
					ui.Field(c.Key("f-sp-title"), "配置名称", func() {
						lobeInput(c.Key("form-sp-title"), &a.formTitle, "可选", a.addModalBusy, false)
					})
				})
				ui.Column(c).Grow(2).MinWidth(200).Gap(8).Children(func() {
					a.renderConfigDisplaySwitches(c, "add-sp", true, &a.formAutoRefresh, &a.formRefreshMins,
						false, nil, nil, false, nil, &a.formHideBuiltinLogo, &a.formHideGroup, a.addModalBusy)
					ui.Text(c, "Stalker Portal 协议限制：默认关闭实时预览图。").FontSize(11).TextColor(tk.TextDescription)
				})
			})
			a.renderConfigAdvancedSection(c, "add-sp", &a.formAdvancedOpen,
				&a.formUA, &a.formReferer, &a.formHeaders, &a.formEPGURL, &a.formProxyChoice,
				false, nil, true, a.addModalBusy)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Shrink(0).Children(func() {
		lbl := "保存"
		if a.addModalBusy {
			lbl = "正在握手..."
		}
		if action.Button(c.Key("submit-stalker"), lbl, action.ButtonProps{
			Variant: action.Primary,
		}).Disabled(a.addModalBusy).Clicked() {
			a.submitStalkerConfig()
		}
	})
}

func (a *app) submitRemoteConfig() {
	rawURL := strings.TrimSpace(a.formURL)
	if !m3u.IsValidHTTPURL(rawURL) {
		a.formError = "请输入有效的 http:// 或 https:// 订阅地址"
		return
	}
	title := strings.TrimSpace(a.formTitle)
	if title == "" {
		det := source.DetectURL(rawURL)
		if det.Title != "" {
			title = det.Title
		} else {
			title = "订阅配置"
		}
	}
	draft := &model.Config{
		Title:     title,
		Type:      model.ConfigTypeRemote,
		RemoteURL: rawURL,
	}
	a.applyFormOptionsToConfig(draft, true)
	explicitHeaders := draft.Headers

	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = clientErr.Error()
		return
	}
	reqCtx := a.baseContext()

	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	a.formError = ""
	a.addModalBusy = true
	reqCfg := a.withEffectiveRequestHeaders(draft)

	go func() {
		err := source.RefreshConfig(reqCtx, client, reqCfg, nil)
		reqCfg.Headers = explicitHeaders
		var prepared *store.PreparedConfigSave
		if err == nil {
			reqCfg.ID = store.NewID("cfg")
			reqCfg.Seq = seq
			reqCfg.Selected = true
			prepared, err = store.PrepareConfigSaveNormalized(reqCfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if err != nil {
				a.addModalBusy = false
				a.formError = "拉取订阅失败：" + err.Error()
				return
			}
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf("已添加订阅「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = "保存失败：" + saveErr.Error()
				}
			})
		})
	}()
}

func (a *app) submitXtreamConfig() {
	serverURL := strings.TrimSpace(a.formURL)
	user := strings.TrimSpace(a.formUsername)
	pass := strings.TrimSpace(a.formPassword)
	if serverURL == "" || user == "" || pass == "" {
		a.formError = "请完整填写服务地址、用户名和密码"
		return
	}
	if !m3u.IsValidHTTPURL(serverURL) {
		a.formError = "请输入有效的 http:// 或 https:// 服务地址"
		return
	}
	title := strings.TrimSpace(a.formTitle)
	if title == "" {
		title = "Xtream - " + user
	}
	draft := &model.Config{
		Title:     title,
		Type:      model.ConfigTypeXtream,
		RemoteURL: serverURL,
		Username:  user,
		Password:  pass,
	}
	a.applyFormOptionsToConfig(draft, true)
	explicitHeaders := draft.Headers

	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = clientErr.Error()
		return
	}
	reqCtx := a.baseContext()

	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	a.formError = ""
	a.addModalBusy = true
	reqCfg := a.withEffectiveRequestHeaders(draft)

	go func() {
		err := source.RefreshConfig(reqCtx, client, reqCfg, nil)
		reqCfg.Headers = explicitHeaders
		var prepared *store.PreparedConfigSave
		if err == nil {
			reqCfg.ID = store.NewID("cfg")
			reqCfg.Seq = seq
			reqCfg.Selected = true
			prepared, err = store.PrepareConfigSaveNormalized(reqCfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if err != nil {
				a.addModalBusy = false
				a.formError = "Xtream 导入失败：" + err.Error()
				return
			}
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf("已导入 Xtream「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = "保存失败：" + saveErr.Error()
				}
			})
		})
	}()
}

func (a *app) submitStalkerConfig() {
	portalURL := strings.TrimSpace(a.formURL)
	mac := strings.TrimSpace(a.formMAC)
	if portalURL == "" || mac == "" {
		a.formError = "请填写 Portal 地址和 MAC 地址"
		return
	}
	if !m3u.IsValidHTTPURL(portalURL) {
		a.formError = "请输入有效的 http:// 或 https:// Portal 地址"
		return
	}
	title := strings.TrimSpace(a.formTitle)
	if title == "" {
		title = "Stalker"
	}
	draft := &model.Config{
		Title:     title,
		Type:      model.ConfigTypeStalker,
		RemoteURL: portalURL,
		Password:  mac,
		NoPreview: true,
	}
	a.applyFormOptionsToConfig(draft, true)
	explicitHeaders := draft.Headers

	client, clientErr := a.httpClientForConfig(draft)
	if clientErr != nil {
		a.formError = clientErr.Error()
		return
	}
	reqCtx := a.baseContext()

	myGen := a.addModalGen
	seq := a.nextConfigSeq()
	a.formError = ""
	a.addModalBusy = true
	reqCfg := a.withEffectiveRequestHeaders(draft)

	go func() {
		err := source.RefreshConfig(reqCtx, client, reqCfg, nil)
		reqCfg.Headers = explicitHeaders
		var prepared *store.PreparedConfigSave
		if err == nil {
			reqCfg.ID = store.NewID("cfg")
			reqCfg.Seq = seq
			reqCfg.Selected = true
			prepared, err = store.PrepareConfigSaveNormalized(reqCfg)
		}
		a.dispatch(func() {
			if a.addModalGen != myGen || !a.addModalOpen {
				return
			}
			if err != nil {
				a.addModalBusy = false
				a.formError = "Stalker 导入失败：" + err.Error()
				return
			}
			a.rebindPreparedConfigProxy(prepared)
			a.commitPreparedNewConfigAsync(prepared, func(saved *model.Config) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.closeAddConfigModal()
				}
				a.setNotice(fmt.Sprintf("已导入 Stalker「%s」（%d 个频道）", saved.DisplayTitle(), saved.ChannelCount), false)
			}, func(saveErr error) {
				if a.addModalOpen && a.addModalGen == myGen {
					a.addModalBusy = false
					a.formError = "保存失败：" + saveErr.Error()
				}
			})
		})
	}()
}

func (a *app) renderEditConfigFormBody(c *ui.Context, maxBodyH float32) {
	tk := lobeTokens(c)
	canRefresh := a.editCfgType == model.ConfigTypeRemote || a.editCfgType == model.ConfigTypeXtream || a.editCfgType == model.ConfigTypeStalker || a.editCfgType == model.ConfigTypeMerge
	lobeModalHeader(c, "修改配置", false, "edit-cfg-close", "取消", func() {
		a.closeEditConfigModal()
	})

	layout.ScrollArea(c.Key("ecfg-scroll"), layout.ScrollAreaProps{}, func() {
		ui.Column(c).FillWidth().Gap(12).Padding(0, 4, 4, 0).Children(func() {
			ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Start).Children(func() {
				ui.Column(c).Grow(3).MinWidth(0).Gap(10).Children(func() {
					ui.Field(c.Key("f-ecfg-title"), "配置名称 *", func() {
						lobeInput(c.Key("ecfg-title"), &a.editCfgTitle, "", false, a.editCfgError != "")
					}).Error(a.editCfgError)

					switch a.editCfgType {
					case model.ConfigTypeRemote:
						ui.Field(c.Key("f-ecfg-url"), "订阅地址 *", func() {
							lobeInput(c.Key("ecfg-url"), &a.editCfgURL, "", false, false)
						})
					case model.ConfigTypeXtream:
						ui.Field(c.Key("f-ecfg-xurl"), "服务地址 *", func() {
							lobeInput(c.Key("ecfg-xurl"), &a.editCfgURL, "", false, false)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ecfg-user"), "用户名 *", func() {
								lobeInput(c.Key("ecfg-user"), &a.editCfgUsername, "", false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ecfg-pass"), "密码 *", func() {
								lobePasswordInput(c.Key("ecfg-pass"), &a.editCfgPassword, "", false, false)
							}).Grow(1)
						})
					case model.ConfigTypeStalker:
						ui.Field(c.Key("f-ecfg-surl"), "Portal 地址 *", func() {
							lobeInput(c.Key("ecfg-surl"), &a.editCfgURL, "", false, false)
						})
						ui.Field(c.Key("f-ecfg-mac"), "MAC 地址 *", func() {
							lobeInput(c.Key("ecfg-mac"), &a.editCfgPassword, "", false, false)
						})
					case model.ConfigTypeMerge:
						ui.Field(c.Key("f-ecfg-merge-src"), "聚合成员（按顺序优先）", func() {
							ui.Column(c).FillWidth().Gap(6).Children(func() {
								field.SearchBar(c.Key("ecfg-merge-search"), &a.mergeSearchQuery, field.SearchBarProps{
									Placeholder: "搜索来源配置",
									Variant:     field.InputOutlined,
									Size:        theme.Small,
								}).Label("搜索来源配置")
								layout.Block(c, layout.BlockProps{
									Variant: layout.BlockFilled,
								}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
									layout.ScrollArea(c.Key("ecfg-merge-scroll"), layout.ScrollAreaProps{}, func() {
										ui.Column(c).FillWidth().Padding(8, 10).Gap(6).Children(func() {
											q := strings.TrimSpace(strings.ToLower(a.mergeSearchQuery))
											count := 0
											for _, cfg := range a.configs {
												if cfg.ID == a.editCfgID || cfg.Archive || cfg.Type == model.ConfigTypeMerge {
													continue
												}
												if q != "" && !strings.Contains(strings.ToLower(cfg.DisplayTitle()), q) {
													continue
												}
												count++
												idx := slices.Index(a.editCfgMergeSelectedIDs, cfg.ID)
												checked := idx >= 0
												label := fmt.Sprintf("%s（%d 频道）", cfg.DisplayTitle(), cfg.ChannelCount)
												if checked {
													label = fmt.Sprintf("[%d] %s", idx+1, label)
												}
												ui.Row(c.Key("ecfg-mrow-" + cfg.ID)).FillWidth().AlignItems(ui.Center).Gap(4).Children(func() {
													cb := choice.Checkbox(c.Key("ecfg-mcb-"+cfg.ID), &checked, label, choice.CheckboxProps{})
													if cb.Changed() {
														if checked {
															a.editCfgMergeSelectedIDs = append(a.editCfgMergeSelectedIDs, cfg.ID)
														} else {
															a.editCfgMergeSelectedIDs = slices.DeleteFunc(a.editCfgMergeSelectedIDs, func(id string) bool { return id == cfg.ID })
														}
													}
													ui.Spacer(c)
													if checked && len(a.editCfgMergeSelectedIDs) > 1 {
														if action.Button(c.Key("ecfg-mup-"+cfg.ID), "↑", action.ButtonProps{
															Variant: action.Text,
															Size:    theme.Small,
														}).Disabled(idx <= 0).Clicked() {
															a.editCfgMergeSelectedIDs[idx-1], a.editCfgMergeSelectedIDs[idx] = a.editCfgMergeSelectedIDs[idx], a.editCfgMergeSelectedIDs[idx-1]
														}
														if action.Button(c.Key("ecfg-mdn-"+cfg.ID), "↓", action.ButtonProps{
															Variant: action.Text,
															Size:    theme.Small,
														}).Disabled(idx >= len(a.editCfgMergeSelectedIDs)-1).Clicked() {
															a.editCfgMergeSelectedIDs[idx+1], a.editCfgMergeSelectedIDs[idx] = a.editCfgMergeSelectedIDs[idx], a.editCfgMergeSelectedIDs[idx+1]
														}
													}
												})
											}
											if count == 0 {
												ui.Text(c, "暂无可聚合的非归档配置").FontSize(12).TextColor(tk.TextDescription)
											}
										})
									}).FillWidth().Height(150)
								})
							})
						})
					}
				})

				ui.Column(c).Grow(2).MinWidth(200).Children(func() {
					isStalker := a.editCfgType == model.ConfigTypeStalker
					a.renderConfigDisplaySwitches(c, "ecfg", canRefresh, &a.editCfgAutoRefresh, &a.editCfgRefreshMins,
						!isStalker, &a.editCfgNoPreview, &a.editCfgAutoRefreshPreview, !isStalker, &a.editCfgHideDelay,
						&a.editCfgHideBuiltinLogo, &a.editCfgHideGroup, false)
				})
			})

			a.renderConfigAdvancedSection(c, "ecfg", &a.editCfgAdvancedOpen,
				&a.editCfgUA, &a.editCfgReferer, &a.editCfgHeaders, &a.editCfgEPGURL, &a.editCfgProxyID,
				a.editCfgType == model.ConfigTypeRemote, &a.editCfgFetchWithHeaders,
				a.editCfgType != model.ConfigTypeMerge, false)
		})
	}).FillWidth().MaxHeight(maxBodyH)

	ui.Row(c).Justify(ui.End).Gap(8).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
		if canRefresh {
			if action.Button(c.Key("edit-cfg-save"), "保存修改", action.ButtonProps{
				Variant: action.Default,
			}).Clicked() {
				a.saveEditedConfigWithRefresh(false)
			}
			if action.Button(c.Key("edit-cfg-save-refresh"), "保存并刷新", action.ButtonProps{
				Variant: action.Primary,
			}).Disabled(a.busyMessage != "").Clicked() {
				a.saveEditedConfigWithRefresh(true)
			}
		} else {
			if action.Button(c.Key("edit-cfg-save"), "保存修改", action.ButtonProps{
				Variant: action.Primary,
			}).Clicked() {
				a.saveEditedConfigWithRefresh(false)
			}
		}
	})
}

func (a *app) renderEditConfigModal(c *ui.Context) {
	if a.hasConfigFormWindow() {
		return
	}
	winW, winH := c.Size()
	modalW := float32(660)
	if winW > 0 && winW-64 < modalW {
		modalW = max(460, winW-64)
	}
	maxBodyH := float32(430)
	if winH > 0 && winH-160 < maxBodyH {
		maxBodyH = max(210, winH-160)
	}

	lobeModal(c.Key("modal-edit-cfg"), &a.editCfgModalOpen, func() {
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			a.renderEditConfigFormBody(c, maxBodyH)
		})
	})
}

func (a *app) saveEditedConfig() {
	a.saveEditedConfigWithRefresh(false)
}

func (a *app) saveEditedConfigWithRefresh(andRefresh bool) {
	cur := a.findConfigByID(a.editCfgID)
	if cur == nil {
		a.editCfgError = "目标配置不存在或已被删除"
		return
	}
	title := strings.TrimSpace(a.editCfgTitle)
	if title == "" {
		a.editCfgError = "配置名称不能为空"
		return
	}
	epgURL := strings.TrimSpace(a.editCfgEPGURL)
	if epgURL != "" && !m3u.IsValidHTTPURL(epgURL) {
		a.editCfgError = "专属 EPG 地址必须为有效的 http:// 或 https:// 地址"
		return
	}
	// Prepare metadata-only copy with cloned MetaData so editing never mutates shared maps or channels_json.
	meta := *cur
	if cur.MetaData != nil {
		meta.MetaData = make(map[string]string, len(cur.MetaData))
		for k, v := range cur.MetaData {
			meta.MetaData[k] = v
		}
	}
	meta.Title = title
	meta.EPGURL = epgURL
	if a.editCfgProxyID == proxyChoiceDirect {
		meta.ProxyID = ""
		meta.SetDirectProxy(true)
	} else {
		// The bound named proxy may have been deleted in Settings while this edit form
		// stayed open: never resurrect a dangling ProxyID, fall back to the global proxy.
		meta.ProxyID = a.resolveNamedProxyChoice(a.editCfgProxyID)
		meta.SetDirectProxy(false)
	}
	meta.RefreshInterval = int(a.editCfgRefreshMins)
	if meta.RefreshInterval <= 0 {
		meta.RefreshInterval = model.DefaultRefreshIntervalMinutes
	}
	switch meta.Type {
	case model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker, model.ConfigTypeMerge:
		meta.AutoRefresh = a.editCfgAutoRefresh
	}
	meta.NoPreview = a.editCfgNoPreview || meta.Type == model.ConfigTypeStalker
	meta.AutoRefreshPreview = !meta.NoPreview && a.editCfgAutoRefreshPreview
	meta.HideDelay = a.editCfgHideDelay
	meta.SetHideBuiltinLogo(a.editCfgHideBuiltinLogo)
	meta.SetHideGroup(a.editCfgHideGroup)
	meta.SetFetchWithHeaders(a.editCfgFetchWithHeaders)
	meta.Headers = combineStandardHeaders(a.editCfgUA, a.editCfgReferer, a.editCfgHeaders)

	stalkerConnectionChanged := false
	switch meta.Type {
	case model.ConfigTypeRemote:
		u := strings.TrimSpace(a.editCfgURL)
		if !m3u.IsValidHTTPURL(u) {
			a.editCfgError = "订阅地址必须为有效的 http:// 或 https:// 地址"
			return
		}
		meta.RemoteURL = u
	case model.ConfigTypeXtream:
		u := strings.TrimSpace(a.editCfgURL)
		user := strings.TrimSpace(a.editCfgUsername)
		pass := strings.TrimSpace(a.editCfgPassword)
		if u == "" || user == "" || pass == "" {
			a.editCfgError = "请完整填写服务地址、用户名和密码"
			return
		}
		if !m3u.IsValidHTTPURL(u) {
			a.editCfgError = "服务地址必须为有效的 http:// 或 https:// 地址"
			return
		}
		meta.RemoteURL = u
		meta.Username = user
		meta.Password = pass
	case model.ConfigTypeStalker:
		u := strings.TrimSpace(a.editCfgURL)
		mac := strings.TrimSpace(a.editCfgPassword)
		if u == "" || mac == "" {
			a.editCfgError = "请填写 Portal 地址和 MAC 地址"
			return
		}
		if !m3u.IsValidHTTPURL(u) {
			a.editCfgError = "Portal 地址必须为有效的 http:// 或 https:// 地址"
			return
		}
		// Clear cached Stalker endpoint & token whenever portal URL or MAC changes so the new MAC
		// is never sent to the previous portal (Round 17 P1-3).
		stalkerConnectionChanged = u != cur.RemoteURL || mac != cur.Password
		if stalkerConnectionChanged {
			delete(meta.MetaData, "endpoint")
			delete(meta.MetaData, "token")
		}
		meta.RemoteURL = u
		meta.Password = mac
	case model.ConfigTypeMerge:
		var validIDs []string
		for _, id := range a.editCfgMergeSelectedIDs {
			src := a.findConfigByID(id)
			if src != nil && !src.Archive && src.ID != cur.ID && src.Type != model.ConfigTypeMerge {
				validIDs = append(validIDs, id)
			}
		}
		if len(validIDs) == 0 {
			a.editCfgError = "请至少选择一个有效的来源配置"
			return
		}
		meta.MergeSourceIDs = validIDs
	}

	mergeMembersChanged := meta.Type == model.ConfigTypeMerge && !slices.Equal(cur.MergeSourceIDs, meta.MergeSourceIDs)
	if mergeMembersChanged {
		rebuilt := cloneConfig(cur)
		applyConfigMetadata(rebuilt, &meta, cur.Rev)
		memberSources := a.configs
		var expectedDeps map[string]store.ExpectedDepState
		if a.store != nil {
			// Load fresh member rows from SQLite and verify their revisions atomically via CASWithDeps
			// so a pending UI refresh callback cannot cause stale member channels to be persisted (Round 17 P2-8).
			freshMembers := make([]*model.Config, 0, len(meta.MergeSourceIDs))
			expectedDeps = make(map[string]store.ExpectedDepState, len(meta.MergeSourceIDs))
			for _, id := range meta.MergeSourceIDs {
				fresh, getErr := a.store.GetConfig(id)
				if getErr != nil || fresh.Archive || fresh.Type == model.ConfigTypeMerge {
					a.editCfgError = "部分来源配置已被删除或归档，请重新选择"
					return
				}
				fresh.NormalizeDefaults()
				freshMembers = append(freshMembers, fresh)
				expectedDeps[id] = store.ExpectedDepState{Exists: true, Archive: fresh.Archive, Rev: fresh.Rev}
				if mem := a.findConfigByID(id); mem != nil && mem.Rev < fresh.Rev {
					freshCopy := *fresh
					freshCopy.Selected = mem.Selected
					freshCopy.Seq = mem.Seq
					*mem = freshCopy
					a.bumpConfigRev(id)
				}
			}
			memberSources = freshMembers
		}
		if err := source.RefreshConfig(a.baseContext(), nil, rebuilt, memberSources); err != nil {
			a.editCfgError = "重新聚合失败：" + err.Error()
			return
		}
		if a.store != nil {
			prep, prepErr := store.PrepareConfigSaveNormalized(rebuilt)
			if prepErr != nil {
				a.editCfgError = "保存失败：" + prepErr.Error()
				return
			}
			newRev, err := a.store.SavePreparedConfigCASWithDeps(prep, cur.Rev, expectedDeps)
			if err != nil {
				a.editCfgError = "保存失败：" + err.Error()
				return
			}
			rebuilt.Rev = newRev
		}
		rebuilt.Selected = cur.Selected
		rebuilt.Seq = cur.Seq
		*cur = *rebuilt
		a.bumpConfigRev(cur.ID)
		a.closeEditConfigModal()
		a.setNotice("已更新聚合配置「"+cur.DisplayTitle()+"」", false)
		return
	}

	if stalkerConnectionChanged {
		if err := a.saveEditedStalkerConnection(cur, &meta); err != nil {
			a.editCfgError = "保存失败：" + err.Error()
			return
		}
	} else if a.store != nil {
		newRev, err := a.store.UpdateConfigMetadata(&meta)
		if err != nil {
			a.editCfgError = "保存失败：" + err.Error()
			return
		}
		if newRev != cur.Rev+1 {
			if fresh, getErr := a.store.GetConfig(cur.ID); getErr == nil {
				fresh.NormalizeDefaults()
				fresh.Selected = cur.Selected
				*cur = *fresh
			} else {
				applyConfigMetadata(cur, &meta, newRev)
			}
		} else {
			applyConfigMetadata(cur, &meta, newRev)
		}
	} else {
		applyConfigMetadata(cur, &meta, cur.Rev)
	}
	a.bumpConfigRev(cur.ID)
	a.closeEditConfigModal()
	a.setNotice("已更新配置「"+cur.DisplayTitle()+"」", false)
	if andRefresh && isConfigRefreshable(cur) {
		a.refreshConfigAsync(cur)
	}
}

func (a *app) saveEditedStalkerConnection(cur, meta *model.Config) error {
	base := cur
	// Save the channel identities and connection metadata in the same revision.
	// Retry with the current channel list if a refresh commits before this edit.
	for attempt := range 4 {
		if attempt > 0 {
			fresh, err := a.store.GetConfig(cur.ID)
			if err != nil {
				return err
			}
			base = fresh
		}
		cp := cloneConfig(base)
		applyConfigMetadata(cp, meta, base.Rev)
		for _, ch := range cp.Channels {
			if strings.TrimSpace(ch[model.KeyStalkerCmd]) == "" {
				continue
			}
			ch[model.KeyStalkerPortal] = cp.RemoteURL
			ch[model.KeyStalkerMAC] = cp.Password
			delete(ch, model.KeyStalkerEndpt)
			ch.RecomputeKey()
		}
		if a.store != nil {
			prep, err := store.PrepareConfigSaveNormalized(cp)
			if err != nil {
				return err
			}
			if _, err := a.store.SavePreparedConfigCAS(prep, base.Rev); err != nil {
				if errors.Is(err, store.ErrConfigConflict) {
					continue
				}
				return err
			}
		}
		cp.Selected = cur.Selected
		*cur = *cp
		return nil
	}
	return store.ErrConfigConflict
}

func applyConfigMetadata(dst, src *model.Config, newRev int64) {
	dst.Title = src.Title
	dst.EPGURL = src.EPGURL
	dst.RefreshInterval = src.RefreshInterval
	dst.AutoRefresh = src.AutoRefresh
	dst.AutoRefreshPreview = src.AutoRefreshPreview
	dst.NoPreview = src.NoPreview
	dst.HideDelay = src.HideDelay
	dst.RemoteURL = src.RemoteURL
	dst.Headers = src.Headers
	dst.MetaData = src.MetaData
	dst.Username = src.Username
	dst.Password = src.Password
	dst.ProxyID = src.ProxyID
	dst.MergeSourceIDs = slices.Clone(src.MergeSourceIDs)
	dst.UpdatedAt = src.UpdatedAt
	dst.Rev = newRev
}

func catchupModeSelectOptions(current string) []field.SelectOption {
	opts := []field.SelectOption{
		{Value: "", Label: "默认"},
		{Value: "default", Label: "default"},
		{Value: "append", Label: "append"},
		{Value: "shift", Label: "shift"},
		{Value: "flussonic", Label: "flussonic"},
	}
	cur := strings.TrimSpace(current)
	if cur != "" {
		found := false
		for _, o := range opts {
			if o.Value == cur {
				found = true
				break
			}
		}
		if !found {
			opts = append(opts, field.SelectOption{Value: cur, Label: cur})
		}
	}
	return opts
}

func (a *app) renderAddChannelModal(c *ui.Context) {
	tk := lobeTokens(c)
	winW, winH := c.Size()
	modalW := float32(520)
	if winW > 0 {
		modalW = min(modalW, max(float32(320), winW-48))
	}
	maxBodyH := float32(310)
	if winH > 0 {
		maxBodyH = min(maxBodyH, max(float32(150), winH-210))
	}
	m := lobeModal(c.Key("modal-add-ch"), &a.channelModalOpen, func() {
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			lobeModalHeader(c, "添加频道", a.channelModalBusy, "add-ch-close", "关闭", func() {
				a.closeAddChannelModal()
			})

			prevTab := a.channelModalTab
			action.Segmented(c.Key("add-ch-seg"), &a.channelModalTab, []string{"单个频道", "多个频道", "融合频道", "从收藏添加"}, action.SegmentedProps{
				Variant: action.SegmentedFilled,
				Size:    theme.Small,
				Block:   true,
			}).Disabled(a.channelModalBusy)
			if a.channelModalTab != prevTab {
				if a.channelModalBusy {
					a.channelModalTab = prevTab
				} else {
					a.channelFormError = ""
				}
			}

			switch a.channelModalTab {
			case 0:
				layout.ScrollArea(c.Key("add-ch-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
						ui.Field(c.Key("f-ch-url"), "频道链接 *", func() {
							lobeInput(c.Key("ch-url"), &a.chFormURL, "http:// / rtsp:// / rtmp:// / rtp://", false, a.channelFormError != "")
						}).Error(a.channelFormError)
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-name"), "频道名称", func() {
								lobeInput(c.Key("ch-name"), &a.chFormName, "例如：CCTV-1", false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ch-group"), "分组名称", func() {
								lobeInput(c.Key("ch-group"), &a.chFormGroup, "留空归入「未分类」", false, false)
							}).Grow(1)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-tvgid"), "EPG ID (tvg-id)", func() {
								lobeInput(c.Key("ch-tvgid"), &a.chFormTvgID, "可选", false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ch-tvgname"), "EPG 名称 (tvg-name)", func() {
								lobeInput(c.Key("ch-tvgname"), &a.chFormTvgName, "可选", false, false)
							}).Grow(1)
						})
						ui.Field(c.Key("f-ch-logo"), "台标链接 (tvg-logo)", func() {
							lobeInput(c.Key("ch-logo"), &a.chFormLogo, "https://...（可选）", false, false)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-ua"), "User-Agent", func() {
								lobeInput(c.Key("ch-ua"), &a.chFormUA, "可选", false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ch-ref"), "Referer", func() {
								lobeInput(c.Key("ch-ref"), &a.chFormReferer, "可选", false, false)
							}).Grow(1)
						})
						ui.Field(c.Key("f-ch-headers"), "自定义请求头 (每行 Key: Value)", func() {
							lobeTextArea(c.Key("ch-headers"), &a.chFormHeaders, "每行一条 Key: Value", 2, 4, false, false)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-catchup-mode"), "回看模式 (catchup)", func() {
								lobeSelectOptions(c.Key("ch-catchup-mode"), &a.chFormCatchup, catchupModeSelectOptions(a.chFormCatchup), 0, false)
							}).Width(150)
							ui.Field(c.Key("f-ch-catchup"), "回看地址模板 (catchup-source)", func() {
								lobeInput(c.Key("ch-catchup"), &a.chFormCatchupSource, "可选", false, false)
							}).Grow(1)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-ch-hproxy"), "HTTP 代理", func() {
								lobeInput(c.Key("ch-hproxy"), &a.chFormHTTPProxy, "host:port（可选）", false, false)
							}).Grow(1)
							ui.Field(c.Key("f-ch-s5proxy"), "SOCKS5 代理", func() {
								lobeInput(c.Key("ch-s5proxy"), &a.chFormSOCKS5Proxy, "host:port（可选）", false, false)
							}).Grow(1)
						})
					})
				}).FillWidth().MaxHeight(maxBodyH)

				ui.Row(c).Justify(ui.End).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
					if action.Button(c.Key("submit-single-ch"), "保存频道", action.ButtonProps{
						Variant: action.Primary,
					}).Clicked() {
						a.submitSingleChannel()
					}
				})

			case 1:
				ui.Field(c.Key("f-ch-batch"), "M3U / TXT 频道内容", func() {
					lobeTextArea(c.Key("ch-batch"), &a.chFormBatchText, "CCTV-1,http://...\nCCTV-2,http://...", 8, 12, a.channelModalBusy, a.channelFormError != "")
				}).Error(a.channelFormError)

				ui.Row(c).Justify(ui.End).Margin(4, 0, 0, 0).Children(func() {
					lbl := "批量添加"
					if a.channelModalBusy {
						lbl = "正在解析..."
					}
					if action.Button(c.Key("submit-batch-ch"), lbl, action.ButtonProps{
						Variant: action.Primary,
					}).Disabled(a.channelModalBusy).Clicked() {
						a.submitBatchChannelsAsync()
					}
				})

			case 2:
				// Fusion Channel Creator (APTV 27-add-fusion-top.png): video + audio streams with A/V offsets.
				layout.ScrollArea(c.Key("add-fusion-scroll"), layout.ScrollAreaProps{}, func() {
					ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-fus-name"), "频道名称 *", func() {
								lobeInput(c.Key("fus-name"), &a.chFormName, "例如：CCTV-1 融合流", false, a.channelFormError != "")
							}).Grow(1)
							ui.Field(c.Key("f-fus-grp"), "分组名称", func() {
								lobeInput(c.Key("fus-grp"), &a.chFormGroup, "留空归入「未分类」", false, false)
							}).Grow(1)
						})
						ui.Field(c.Key("f-fus-vid"), "视频流地址 *", func() {
							lobeInput(c.Key("fus-vid"), &a.chFusionVideoURL, "http://...（高画质视频源）", false, false)
						}).Error(a.channelFormError)
						ui.Field(c.Key("f-fus-aud"), "音频流地址 *", func() {
							lobeInput(c.Key("fus-aud"), &a.chFusionAudioURL, "http://...（独立音轨源）", false, false)
						})
						ui.Row(c).Gap(12).FillWidth().Children(func() {
							ui.Field(c.Key("f-fus-vdel"), "视频偏移（ms）", func() {
								lobeNumberInput(c.Key("fus-vdel"), &a.chFusionVideoDelay, -5000, 5000, 50, false)
							}).Grow(1)
							ui.Field(c.Key("f-fus-adel"), "音频偏移（ms）", func() {
								lobeNumberInput(c.Key("fus-adel"), &a.chFusionAudioDelay, -5000, 5000, 50, false)
							}).Grow(1)
						})
					})
				}).FillWidth().MaxHeight(maxBodyH)

				ui.Row(c).Justify(ui.End).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
					if action.Button(c.Key("submit-fusion-ch"), "保存融合频道", action.ButtonProps{
						Variant: action.Primary,
					}).Clicked() {
						a.submitFusionChannel()
					}
				})

			case 3:
				if a.channelFormError != "" {
					feedback.Alert(c.Key("add-fav-ch-err"), a.channelFormError, feedback.AlertProps{Type: feedback.Error})
				}
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockOutlined,
				}).FillWidth().Radius(tk.BorderRadius).Clip().Children(func() {
					layout.ScrollArea(c.Key("add-fav-ch-scroll"), layout.ScrollAreaProps{}, func() {
						ui.Column(c).FillWidth().Padding(6, 12).Gap(4).Children(func() {
							if len(a.favorites) == 0 {
								ui.Column(c).FillWidth().Padding(24, 8).Center().Children(func() {
									ui.Text(c, "暂无收藏频道，请先在频道列表中收藏频道").FontSize(13).TextColor(tk.TextDescription)
								})
								return
							}
							for i, fav := range a.favorites {
								if i > 0 {
									layout.Divider(c, layout.DividerProps{})
								}
								favCh := fav.Channel
								rowKey := fmt.Sprintf("add-fav-row-%d-%s", i, fav.Key)
								btnKey := fmt.Sprintf("add-fav-btn-%d-%s", i, fav.Key)
								ui.Row(c.Key(rowKey)).FillWidth().AlignItems(ui.Center).Gap(8).Padding(5, 0).Children(func() {
									ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
										ui.Text(c, favCh.Name()).FontSize(13).FontWeight(500).TextColor(tk.Text).SingleLine()
										sub := favCh.Group()
										if u := favCh.URL(); u != "" {
											sub = sub + " · " + u
										}
										ui.Text(c, sub).FontSize(11).TextColor(tk.TextDescription).SingleLine()
									})
									if action.Button(c.Key(btnKey), "添加", action.ButtonProps{
										Variant: action.Primary,
										Size:    theme.Small,
									}).Disabled(a.channelModalBusy).Clicked() {
										a.submitFavoriteChannel(favCh)
									}
								})
							}
						})
					}).FillWidth().MaxHeight(maxBodyH)
				})
			}
		})
	})
	if m.Dismissed() {
		a.closeAddChannelModal()
	}
}

func (a *app) submitSingleChannel() {
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = "目标配置不存在"
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = "仅本地配置和空白配置支持手动添加频道"
		return
	}
	ch := model.Channel{
		model.KeyURL:        strings.TrimSpace(a.chFormURL),
		model.KeyName:       strings.TrimSpace(a.chFormName),
		model.KeyGroupTitle: strings.TrimSpace(a.chFormGroup),
		model.KeyTvgID:      strings.TrimSpace(a.chFormTvgID),
		model.KeyTvgName:    strings.TrimSpace(a.chFormTvgName),
		model.KeyTvgLogo:    strings.TrimSpace(a.chFormLogo),
	}
	setOpt := func(k, v string) {
		if v = strings.TrimSpace(v); v != "" {
			ch[k] = v
		}
	}
	setOpt(model.KeyHTTPUserAgent, a.chFormUA)
	setOpt(model.KeyHTTPReferrer, a.chFormReferer)
	setOpt(model.KeyHTTPHeader, a.chFormHeaders)
	setOpt(model.KeyCatchup, a.chFormCatchup)
	setOpt(model.KeyCatchupSource, a.chFormCatchupSource)
	if ch[model.KeyCatchupSource] != "" && ch[model.KeyCatchup] == "" {
		ch[model.KeyCatchup] = "default"
	}
	setOpt(model.KeyHTTPProxy, a.chFormHTTPProxy)
	setOpt(model.KeySOCKS5Proxy, a.chFormSOCKS5Proxy)

	a.commitAddedChannelToConfig(cur, ch)
}

func (a *app) submitFavoriteChannel(favCh model.Channel) {
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = "目标配置不存在"
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = "仅本地配置和空白配置支持手动添加频道"
		return
	}
	if favCh == nil {
		a.channelFormError = "目标收藏频道无效"
		return
	}
	cloned := favCh.Clone()
	delete(cloned, model.KeyEntryID)
	a.channelFormError = ""
	a.commitAddedChannelToConfig(cur, cloned)
}

func (a *app) submitFusionChannel() {
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = "目标配置不存在"
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = "仅本地配置和空白配置支持手动添加频道"
		return
	}
	vid := strings.TrimSpace(a.chFusionVideoURL)
	aud := strings.TrimSpace(a.chFusionAudioURL)
	if !m3u.IsSupportedStreamURL(vid) || !m3u.IsSupportedStreamURL(aud) {
		a.channelFormError = "请填写有效的视频流地址与音频流地址"
		return
	}
	name := strings.TrimSpace(a.chFormName)
	if name == "" {
		name = "融合频道"
	}
	ch := model.Channel{
		model.KeyURL:         vid,
		model.KeyName:        name,
		model.KeyGroupTitle:  strings.TrimSpace(a.chFormGroup),
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: vid,
		model.KeyFusionAudio: aud,
		model.KeyVideoDelay:  strconv.Itoa(int(a.chFusionVideoDelay)),
		model.KeyAudioDelay:  strconv.Itoa(int(a.chFusionAudioDelay)),
	}
	a.commitAddedChannelToConfig(cur, ch)
}

func (a *app) commitAddedChannelToConfig(cur *model.Config, ch model.Channel) {
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		cp := cloneConfig(cur)
		if err := source.AddSingleChannel(cp, ch); err != nil {
			a.channelFormError = err.Error()
			return
		}
		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.closeAddChannelModal()
			a.setNotice("已添加频道「"+ch.Name()+"」", false)
			return
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			a.channelFormError = "保存失败：" + prepErr.Error()
			return
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.closeAddChannelModal()
			a.setNotice("已添加频道「"+ch.Name()+"」", false)
			return
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			a.channelFormError = "保存失败：" + err.Error()
			return
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			a.channelFormError = "目标配置不存在或已被删除"
			return
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.bumpConfigRev(cur.ID)
		if !isConfigWritable(cur) {
			a.channelFormError = "仅本地配置和空白配置支持手动添加频道"
			return
		}
	}
	a.channelFormError = "目标配置正在被其他操作修改，请重试"
}

func (a *app) submitBatchChannelsAsync() {
	cur := a.findConfigByID(a.channelModalCfgID)
	if cur == nil {
		a.channelFormError = "目标配置不存在"
		return
	}
	if !isConfigWritable(cur) {
		a.channelFormError = "仅本地配置和空白配置支持手动添加频道"
		return
	}
	snippet := a.chFormBatchText
	if strings.TrimSpace(snippet) == "" {
		a.channelFormError = "请先粘贴 M3U 或 TXT 频道内容"
		return
	}
	cfgID := cur.ID
	startRev := a.configRevs[cfgID]
	expectedDBRev := cur.Rev
	myGen := a.channelModalGen
	baseSnap := shallowCloneConfig(cur)

	a.channelFormError = ""
	a.channelModalBusy = true

	go func() {
		res, parseErr := m3u.ParseString(snippet)
		var prepared *store.PreparedConfigSave
		var prepErr error
		if parseErr == nil {
			combined := make([]model.Channel, 0, len(baseSnap.Channels)+len(res.Channels))
			combined = append(combined, baseSnap.Channels...)
			combined = append(combined, res.Channels...)
			baseSnap.Channels = combined
			baseSnap.CategoryList = model.MergeCategoriesPreservingExisting(baseSnap.CategoryList, baseSnap.Channels)
			prepared, prepErr = store.PrepareConfigSave(baseSnap)
		}
		a.dispatch(func() {
			if !a.channelModalOpen || a.channelModalGen != myGen {
				return
			}
			if parseErr != nil {
				a.channelModalBusy = false
				a.channelFormError = parseErr.Error()
				return
			}
			if prepErr != nil {
				a.channelModalBusy = false
				a.channelFormError = "保存准备失败：" + prepErr.Error()
				return
			}
			live := a.findConfigByID(cfgID)
			if live == nil {
				a.channelModalBusy = false
				a.channelFormError = "目标配置不存在或已被删除"
				return
			}
			if !isConfigWritable(live) {
				a.channelModalBusy = false
				a.channelFormError = "仅本地配置和空白配置支持手动添加频道"
				return
			}
			if a.configRevs[cfgID] != startRev {
				a.channelModalBusy = false
				a.channelFormError = "目标配置在解析期间已变更，请重试"
				return
			}
			prepared.Config.Selected = live.Selected
			if a.store == nil {
				*live = *prepared.Config
				a.bumpConfigRev(cfgID)
				a.closeAddChannelModal()
				a.setNotice(fmt.Sprintf("已批量添加 %d 个频道", len(res.Channels)), false)
				return
			}
			st := a.store
			addedCount := len(res.Channels)
			if !a.beginStoreWrite() {
				a.channelModalBusy = false
				return
			}
			go func() {
				newRev, saveErr := st.SavePreparedConfigCAS(prepared, expectedDBRev)
				a.endStoreWrite()
				a.dispatch(func() {
					if saveErr != nil {
						if a.channelModalOpen && a.channelModalGen == myGen {
							a.channelModalBusy = false
							if errors.Is(saveErr, store.ErrConfigConflict) {
								a.channelFormError = "目标配置在保存期间已变更或被删除，请重试"
							} else {
								a.channelFormError = "保存失败：" + saveErr.Error()
							}
						}
						return
					}
					if liveNow := a.findConfigByID(cfgID); liveNow != nil {
						if a.configRevs[cfgID] == startRev {
							prepared.Config.Selected = liveNow.Selected
							prepared.Config.Rev = newRev
							*liveNow = *prepared.Config
							a.bumpConfigRev(cfgID)
						} else if liveNow.Rev < newRev {
							a.reloadConfigFromStoreAsync(cfgID, newRev)
						}
						if a.channelModalOpen && a.channelModalGen == myGen {
							a.closeAddChannelModal()
						}
						a.setNotice(fmt.Sprintf("已批量添加 %d 个频道", addedCount), false)
					} else if a.channelModalOpen && a.channelModalGen == myGen {
						a.channelModalBusy = false
						a.channelFormError = "目标配置已被删除"
					}
				})
			}()
		})
	}()
}

func (a *app) renderLANUploadModal(c *ui.Context) {
	tk := lobeTokens(c)
	m := lobeModal(c.Key("modal-lan-upload"), &a.lanModalOpen, func() {
		ui.Column(c).Width(460).Gap(12).Children(func() {
			lobeModalHeader(c, "局域网传源", false, "lan-close", "停止并关闭", func() {
				a.stopLANUploadServer()
			})

			if a.lanError != "" {
				feedback.Alert(c, a.lanError, feedback.AlertProps{Type: feedback.Error})
			}
			if a.lanURL != "" {
				ui.Text(c, "在同一局域网下的浏览器打开以下带临时令牌的地址上传 .m3u / .txt：").FontSize(12.5).TextColor(tk.TextSecondary)
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockFilled,
				}).FillWidth().Padding(10, 12).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, a.lanURL).FontSize(12.5).FontWeight(600).Font("monospace").TextColor(tk.Text).Selectable().Grow(1).MinWidth(0)
						action.CopyButton(c.Key("lan-copy-url"), a.lanURL, action.CopyButtonProps{Size: theme.Small}).Shrink(0)
					})
				})
				ui.Text(c, a.lanStatus).FontSize(12).TextColor(tk.TextDescription)
			}

			// Explicit desktop approval card before persisting any LAN-uploaded playlist (Round 15 P1-6).
			// Kept visible even after a transient save error so the user can retry or discard queued uploads.
			if a.lanPendingPrepared != nil && a.lanPendingSession == a.lanSessionID {
				pendingHeading := fmt.Sprintf("待确认导入：「%s」（%d 个频道）", a.lanPendingTitle, a.lanPendingCount)
				if len(a.lanPendingQueue) > 1 {
					pendingHeading = fmt.Sprintf("待确认导入（剩余 %d 份）：「%s」（%d 个频道）", len(a.lanPendingQueue), a.lanPendingTitle, a.lanPendingCount)
				}
				layout.Block(c, layout.BlockProps{
					Variant: layout.BlockOutlined,
				}).FillWidth().Radius(tk.BorderRadius).Padding(12, 14).Gap(8).Background(tk.InfoFillTertiary).Border(1, tk.InfoBorder).Children(func() {
					ui.Text(c, pendingHeading).
						FontSize(13).FontWeight(600).TextColor(tk.TextHeading)
					ui.Row(c).Justify(ui.End).Gap(8).Children(func() {
						if action.Button(c.Key("lan-discard"), "忽略", action.ButtonProps{
							Variant: action.Default,
							Size:    theme.Small,
						}).Disabled(a.lanConfirmBusy).Clicked() {
							a.discardPendingLANUpload()
						}
						if action.Button(c.Key("lan-confirm"), "确认导入", action.ButtonProps{
							Variant: action.Primary,
							Size:    theme.Small,
						}).Disabled(a.lanConfirmBusy).Clicked() {
							a.confirmPendingLANUpload()
						}
					})
				})
			}
		})
	})
	if m.Dismissed() {
		a.stopLANUploadServer()
	}
}

// renderDeleteConfirmDialog uses standard AlertDialog with safe default ("取消" last, so Enter cancels).
func (a *app) renderDeleteConfirmDialog(c *ui.Context) {
	title := "删除配置「" + a.deleteConfirmCfgTitle + "」"
	switch ui.AlertDialog(c.Key("alert-delete-cfg"), &a.deleteConfirmOpen, title, "删除后无法恢复，请问您确定删除该配置吗？", "确认删除", "取消") {
	case 0:
		if err := a.deleteConfig(a.deleteConfirmCfgID); err != nil {
			a.deleteConfirmOpen = true
		}
	}
}

func (a *app) renderEditChannelModal(c *ui.Context) {
	winW, winH := c.Size()
	modalW := float32(500)
	if winW > 0 {
		modalW = min(modalW, max(float32(320), winW-48))
	}
	maxBodyH := float32(310)
	if winH > 0 {
		overhead := float32(180)
		if a.editChIsFav {
			overhead = 230
		}
		maxBodyH = min(maxBodyH, max(float32(140), winH-overhead))
	}
	lobeModal(c.Key("modal-edit-ch"), &a.editChModalOpen, func() {
		ui.Column(c).Width(modalW).Gap(12).Children(func() {
			title := "编辑频道"
			if a.editChIsFav {
				title = "编辑收藏频道"
			}
			lobeModalHeader(c, title, false, "edit-ch-close", "取消", func() {
				a.editChModalOpen = false
			})

			if a.editChIsFav {
				feedback.Alert(c.Key("edit-ch-fav-note"), "修改仅保存到收藏，不影响来源配置中的频道", feedback.AlertProps{
					Type: feedback.Info,
				})
			}

			layout.ScrollArea(c.Key("edit-ch-scroll"), layout.ScrollAreaProps{}, func() {
				ui.Column(c).FillWidth().Gap(10).Padding(0, 4, 4, 0).Children(func() {
					ui.Field(c.Key("f-edit-name"), "频道名称 *", func() {
						lobeInput(c.Key("edit-ch-name"), &a.editChName, "", false, a.editChError != "")
					}).Error(a.editChError)

					if a.editChIsFusion {
						ui.Field(c.Key("f-edit-fusion-video"), "融合视频流地址 *", func() {
							lobeInput(c.Key("edit-ch-fusion-video"), &a.editChFusionVideo, "https://...", false, false)
						})
						ui.Field(c.Key("f-edit-fusion-audio"), "融合音频流地址 *", func() {
							lobeInput(c.Key("edit-ch-fusion-audio"), &a.editChFusionAudio, "https://...", false, false)
						})
						ui.Row(c).Gap(10).FillWidth().Children(func() {
							ui.Field(c.Key("f-edit-vdelay"), "视频延迟 (ms)", func() {
								lobeInput(c.Key("edit-ch-vdelay"), &a.editChVideoDelay, "0", false, false)
							}).Grow(1)
							ui.Field(c.Key("f-edit-adelay"), "音频延迟 (ms)", func() {
								lobeInput(c.Key("edit-ch-adelay"), &a.editChAudioDelay, "0", false, false)
							}).Grow(1)
						})
					} else {
						ui.Field(c.Key("f-edit-url"), "频道链接 *", func() {
							lobeInput(c.Key("edit-ch-url"), &a.editChURL, "", false, false)
						})
					}

					ui.Field(c.Key("f-edit-group"), "分组名称", func() {
						lobeInput(c.Key("edit-ch-group"), &a.editChGroup, "", false, false)
					})

					ui.Row(c).Gap(10).FillWidth().Children(func() {
						ui.Field(c.Key("f-edit-tvgid"), "EPG ID (tvg-id)", func() {
							lobeInput(c.Key("edit-ch-tvgid"), &a.editChTvgID, "", false, false)
						}).Grow(1)
						ui.Field(c.Key("f-edit-tvgname"), "EPG 名称 (tvg-name)", func() {
							lobeInput(c.Key("edit-ch-tvgname"), &a.editChTvgName, "", false, false)
						}).Grow(1)
					})

					ui.Field(c.Key("f-edit-logo"), "台标链接 (tvg-logo)", func() {
						lobeInput(c.Key("edit-ch-logo"), &a.editChLogo, "", false, false)
					})

					ui.Row(c).Gap(10).FillWidth().Children(func() {
						ui.Field(c.Key("f-edit-ua"), "User-Agent", func() {
							lobeInput(c.Key("edit-ch-ua"), &a.editChUA, "可选", false, false)
						}).Grow(1)
						ui.Field(c.Key("f-edit-ref"), "Referer", func() {
							lobeInput(c.Key("edit-ch-ref"), &a.editChReferer, "可选", false, false)
						}).Grow(1)
					})

					ui.Field(c.Key("f-edit-headers"), "自定义请求头 (每行 Key: Value)", func() {
						lobeTextArea(c.Key("edit-ch-headers"), &a.editChHeaders, "每行一条 Key: Value", 2, 4, false, false)
					})

					ui.Row(c).Gap(10).FillWidth().Children(func() {
						ui.Field(c.Key("f-edit-catchup-mode"), "回看模式 (catchup)", func() {
							lobeSelectOptions(c.Key("edit-ch-catchup-mode"), &a.editChCatchup, catchupModeSelectOptions(a.editChCatchup), 0, false)
						}).Width(150)
						ui.Field(c.Key("f-edit-catchup"), "回看模板 (catchup-source)", func() {
							lobeInput(c.Key("edit-ch-catchup"), &a.editChCatchupSource, "可选", false, false)
						}).Grow(1)
					})

					ui.Row(c).Gap(10).FillWidth().Children(func() {
						ui.Field(c.Key("f-edit-hproxy"), "HTTP 代理", func() {
							lobeInput(c.Key("edit-ch-hproxy"), &a.editChHTTPProxy, "可选", false, false)
						}).Grow(1)
						ui.Field(c.Key("f-edit-s5proxy"), "SOCKS5 代理", func() {
							lobeInput(c.Key("edit-ch-s5proxy"), &a.editChSOCKS5Proxy, "可选", false, false)
						}).Grow(1)
					})
				})
			}).FillWidth().MaxHeight(maxBodyH)

			ui.Row(c).Justify(ui.End).Shrink(0).Margin(2, 0, 0, 0).Children(func() {
				if action.Button(c.Key("edit-ch-save"), "保存修改", action.ButtonProps{
					Variant: action.Primary,
				}).Clicked() {
					a.saveEditedChannel()
				}
			})
		})
	})
}

func isValidEditableChannelURL(rawURL, origURL string) bool {
	if m3u.IsSupportedStreamURL(rawURL) {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(origURL)), "file://") &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "file://") {
		raw := strings.TrimSpace(rawURL)
		if strings.ContainsAny(raw, "\r\n\t") {
			return false
		}
		u, err := url.Parse(raw)
		return err == nil && strings.EqualFold(u.Scheme, "file") && u.Path != ""
	}
	return false
}

func (a *app) applyEditedChannelExtras(ch model.Channel) {
	setOrDel := func(k, v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			delete(ch, k)
		} else {
			ch[k] = v
		}
	}
	setOrDel(model.KeyTvgID, a.editChTvgID)
	setOrDel(model.KeyTvgName, a.editChTvgName)
	setOrDel(model.KeyTvgLogo, a.editChLogo)
	setOrDel(model.KeyHTTPUserAgent, a.editChUA)
	setOrDel(model.KeyHTTPReferrer, a.editChReferer)
	setOrDel(model.KeyHTTPHeader, a.editChHeaders)
	setOrDel(model.KeyCatchup, a.editChCatchup)
	setOrDel(model.KeyCatchupSource, a.editChCatchupSource)
	if ch[model.KeyCatchupSource] != "" && strings.TrimSpace(ch[model.KeyCatchup]) == "" {
		ch[model.KeyCatchup] = "default"
	}
	setOrDel(model.KeyHTTPProxy, a.editChHTTPProxy)
	setOrDel(model.KeySOCKS5Proxy, a.editChSOCKS5Proxy)
	if a.editChIsFusion {
		ch[model.KeyIsFusion] = "1"
		setOrDel(model.KeyFusionVideo, a.editChFusionVideo)
		setOrDel(model.KeyFusionAudio, a.editChFusionAudio)
		setOrDel(model.KeyVideoDelay, a.editChVideoDelay)
		setOrDel(model.KeyAudioDelay, a.editChAudioDelay)
	}
}

func (a *app) saveEditedChannel() {
	name := strings.TrimSpace(a.editChName)
	rawURL := strings.TrimSpace(a.editChURL)
	if name == "" {
		a.editChError = "频道名称不能为空"
		return
	}
	if a.editChIsFusion {
		vid := strings.TrimSpace(a.editChFusionVideo)
		aud := strings.TrimSpace(a.editChFusionAudio)
		origVid := a.editChOrigSnap[model.KeyFusionVideo]
		if origVid == "" {
			origVid = a.editChOrigURL
		}
		if !isValidEditableChannelURL(vid, origVid) || !isValidEditableChannelURL(aud, a.editChOrigSnap[model.KeyFusionAudio]) {
			a.editChError = "请填写有效的视频流地址与音频流地址"
			return
		}
		if vd := strings.TrimSpace(a.editChVideoDelay); vd != "" {
			if _, err := strconv.Atoi(vd); err != nil {
				a.editChError = "视频延迟必须为整数（毫秒）"
				return
			}
		}
		if ad := strings.TrimSpace(a.editChAudioDelay); ad != "" {
			if _, err := strconv.Atoi(ad); err != nil {
				a.editChError = "音频延迟必须为整数（毫秒）"
				return
			}
		}
		rawURL = vid
		a.editChURL = vid
	} else if !isValidEditableChannelURL(rawURL, a.editChOrigURL) {
		a.editChError = "请输入有效的直播流地址（http/https/rtsp/rtmp/rtp 等）"
		return
	}
	group := strings.TrimSpace(a.editChGroup)
	if group == "" {
		group = model.DefaultUncategorizedGroup
	}

	if a.editChIsFav {
		idx := -1
		for i := range a.favorites {
			if a.favorites[i].Key == a.editChOrigKey {
				idx = i
				break
			}
		}
		if idx < 0 {
			a.editChError = "目标收藏频道不存在或已被取消收藏"
			return
		}
		updated := a.favorites[idx].Channel.Clone()
		updated[model.KeyName] = name
		updated[model.KeyURL] = rawURL
		updated[model.KeyGroupTitle] = group
		a.applyEditedChannelExtras(updated)
		newKey := updated.RecomputeKey()
		updated[model.KeyEntryID] = newKey
		updatedFav := model.Favorite{
			Key:       newKey,
			Channel:   updated,
			Seq:       a.favorites[idx].Seq,
			CreatedAt: a.favorites[idx].CreatedAt,
		}
		if a.store != nil {
			if err := a.store.UpdateFavorite(a.editChOrigKey, updatedFav); err != nil {
				a.editChError = "保存失败：" + err.Error()
				return
			}
			if reloaded, err := a.store.ListFavorites(); err == nil {
				a.favorites = reloaded
			} else {
				a.favorites[idx] = updatedFav
			}
		} else {
			var merged []model.Favorite
			for i, f := range a.favorites {
				if i == idx {
					merged = append(merged, updatedFav)
					continue
				}
				if f.Key == newKey {
					continue
				}
				merged = append(merged, f)
			}
			a.favorites = merged
		}
		a.favoritesRev++
		a.rebuildFavoriteIndex()
		a.favSelectedID = newKey
		a.editChModalOpen = false
		a.setNotice("已更新收藏频道「"+name+"」", false)
		return
	}

	cur := a.findConfigByID(a.editChCfgID)
	if cur == nil {
		a.editChError = "目标配置不存在或已被删除"
		return
	}

	// 3-way field merge: preserve freshly refreshed fields the user didn't edit, and reject competing edits.
	mergeField := func(ch model.Channel, key, curVal, origVal, newVal string, optional bool) bool {
		origT := strings.TrimSpace(origVal)
		newT := strings.TrimSpace(newVal)
		curT := strings.TrimSpace(curVal)
		if newT == origT || newT == curT {
			return true
		}
		if curT != origT {
			return false
		}
		if optional && newT == "" {
			delete(ch, key)
		} else {
			ch[key] = newT
		}
		return true
	}

	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt == 0 && a.configRevs[cur.ID] != a.editChConfigRev {
			if a.store != nil {
				if fresh, err := a.store.GetConfig(cur.ID); err == nil {
					fresh.NormalizeDefaults()
					fresh.Selected = cur.Selected
					*cur = *fresh
					a.bumpConfigRev(cur.ID)
				}
			}
		}
		cp := cloneConfig(cur)
		idx := -1
		for i, ch := range cp.Channels {
			if ch.EntryID() == a.editChEntryID {
				idx = i
				break
			}
		}
		if idx < 0 {
			a.editChError = "目标频道在刷新后已变更或被移除，请关闭后重新选择"
			return
		}
		ch := cp.Channels[idx]
		orig := a.editChOrigSnap
		ok := mergeField(ch, model.KeyName, ch.Name(), a.editChOrigName, name, false) &&
			mergeField(ch, model.KeyURL, ch.URL(), a.editChOrigURL, rawURL, false) &&
			mergeField(ch, model.KeyGroupTitle, ch.Group(), a.editChOrigGroup, group, false) &&
			mergeField(ch, model.KeyTvgID, ch[model.KeyTvgID], a.editChOrigTvgID, a.editChTvgID, true) &&
			mergeField(ch, model.KeyTvgName, ch[model.KeyTvgName], orig[model.KeyTvgName], a.editChTvgName, true) &&
			mergeField(ch, model.KeyTvgLogo, ch[model.KeyTvgLogo], a.editChOrigLogo, a.editChLogo, true) &&
			mergeField(ch, model.KeyHTTPUserAgent, ch[model.KeyHTTPUserAgent], orig[model.KeyHTTPUserAgent], a.editChUA, true) &&
			mergeField(ch, model.KeyHTTPReferrer, ch[model.KeyHTTPReferrer], orig[model.KeyHTTPReferrer], a.editChReferer, true) &&
			mergeField(ch, model.KeyHTTPHeader, ch[model.KeyHTTPHeader], orig[model.KeyHTTPHeader], a.editChHeaders, true) &&
			mergeField(ch, model.KeyCatchup, ch[model.KeyCatchup], orig[model.KeyCatchup], a.editChCatchup, true) &&
			mergeField(ch, model.KeyCatchupSource, ch[model.KeyCatchupSource], orig[model.KeyCatchupSource], a.editChCatchupSource, true) &&
			mergeField(ch, model.KeyHTTPProxy, ch[model.KeyHTTPProxy], orig[model.KeyHTTPProxy], a.editChHTTPProxy, true) &&
			mergeField(ch, model.KeySOCKS5Proxy, ch[model.KeySOCKS5Proxy], orig[model.KeySOCKS5Proxy], a.editChSOCKS5Proxy, true)
		if ok && a.editChIsFusion {
			origVid := orig[model.KeyFusionVideo]
			if origVid == "" {
				origVid = a.editChOrigURL
			}
			curVid := ch[model.KeyFusionVideo]
			if curVid == "" {
				curVid = ch.URL()
			}
			ch[model.KeyIsFusion] = "1"
			ok = mergeField(ch, model.KeyFusionVideo, curVid, origVid, a.editChFusionVideo, false) &&
				mergeField(ch, model.KeyFusionAudio, ch[model.KeyFusionAudio], orig[model.KeyFusionAudio], a.editChFusionAudio, false) &&
				mergeField(ch, model.KeyVideoDelay, ch[model.KeyVideoDelay], orig[model.KeyVideoDelay], a.editChVideoDelay, true) &&
				mergeField(ch, model.KeyAudioDelay, ch[model.KeyAudioDelay], orig[model.KeyAudioDelay], a.editChAudioDelay, true)
		}
		if !ok {
			a.editChError = "目标频道在刷新后已变更，请关闭后重新编辑"
			return
		}
		if strings.TrimSpace(ch[model.KeyCatchupSource]) != "" && strings.TrimSpace(ch[model.KeyCatchup]) == "" {
			ch[model.KeyCatchup] = "default"
		}
		ch.RecomputeKey()
		cp.Channels[idx] = ch
		cp.CategoryList = model.MergeCategoriesPreservingExisting(cp.CategoryList, cp.Channels)
		cp.NormalizeDefaults()

		if a.store == nil {
			cp.Selected = cur.Selected
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.editChModalOpen = false
			a.setNotice("已更新频道「"+name+"」", false)
			return
		}
		prep, prepErr := store.PrepareConfigSaveNormalized(cp)
		if prepErr != nil {
			a.editChError = "保存失败：" + prepErr.Error()
			return
		}
		newRev, err := a.store.SavePreparedConfigCAS(prep, cur.Rev)
		if err == nil {
			cp.Selected = cur.Selected
			cp.Rev = newRev
			*cur = *cp
			a.bumpConfigRev(cur.ID)
			a.editChModalOpen = false
			a.setNotice("已更新频道「"+name+"」", false)
			return
		}
		if !errors.Is(err, store.ErrConfigConflict) {
			a.editChError = "保存失败：" + err.Error()
			return
		}
		fresh, getErr := a.store.GetConfig(cur.ID)
		if getErr != nil {
			a.editChError = "目标配置不存在或已被删除"
			return
		}
		fresh.NormalizeDefaults()
		fresh.Selected = cur.Selected
		*cur = *fresh
		a.bumpConfigRev(cur.ID)
	}
	a.editChError = "目标配置正在被其他操作修改，请重试"
}
