package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/source"
)

func (a *app) openAddConfigModal(tab int) {
	a.addModalOpen = true
	a.addTabIndex = tab
	a.formTitle = ""
	a.formURL = ""
	a.formHeaders = ""
	a.formPasteText = ""
	a.formUsername = ""
	a.formPassword = ""
	a.formMAC = ""
	a.mergeSelectedIDs = nil
	a.formError = ""
}

func (a *app) openAddChannelModal(cfgID string) {
	a.channelModalOpen = true
	a.channelModalCfgID = cfgID
	a.channelModalTab = 0
	a.chFormURL = ""
	a.chFormName = ""
	a.chFormGroup = ""
	a.chFormTvgID = ""
	a.chFormLogo = ""
	a.chFormBatchText = ""
	a.channelFormError = ""
}

func (a *app) openLANUploadModal() {
	a.lanModalOpen = true
	a.lanError = ""
	a.lanStatus = "等待手机或电脑浏览器上传..."
	if a.lanServer != nil {
		a.lanURL = a.lanServer.URL()
		return
	}
	srv, err := source.StartLANUploadServer("", func(title string, raw []byte) error {
		cfg, parseErr := source.ImportLocalBytes(title, raw)
		if parseErr != nil {
			return parseErr
		}
		a.dispatch(func() {
			if saveErr := a.saveAndActivateConfig(cfg, true); saveErr != nil {
				a.lanError = saveErr.Error()
				return
			}
			a.lanStatus = fmt.Sprintf("已收到并导入「%s」（%d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount)
			a.setNotice(a.lanStatus, false)
		})
		return nil
	})
	if err != nil {
		a.lanError = err.Error()
		a.lanURL = ""
		return
	}
	a.lanServer = srv
	a.lanURL = srv.URL()
}

func (a *app) stopLANUploadServer() {
	if a.lanServer != nil {
		_ = a.lanServer.Close()
		a.lanServer = nil
	}
	a.lanURL = ""
}

func (a *app) renderModals(c *ui.Context) {
	a.renderAddConfigModal(c)
	a.renderAddChannelModal(c)
	a.renderLANUploadModal(c)
}

func (a *app) renderAddConfigModal(c *ui.Context) {
	t := c.Theme()
	ui.Modal(c.Key("modal-add-cfg"), &a.addModalOpen, func() {
		ui.Column(c).Width(520).Padding(20).Gap(14).Radius(12).
			Background(t.Background).Border(1, t.Border).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "添加直播源配置").FontSize(16).Bold().Grow(1)
				if ui.Button(c.Key("add-cfg-close"), "关闭").Clicked() {
					a.addModalOpen = false
				}
			})

			ui.Tabs(c.Key("add-cfg-tabs"), &a.addTabIndex, "订阅", "本地/空白", "聚合", "Xtream", "Stalker")

			if a.formError != "" {
				ui.Box(c).FillWidth().Padding(8, 10).Radius(6).
					Background(ui.Hex("#ef4444").Alpha(0.14)).Children(func() {
					ui.Text(c, a.formError).FontSize(12).TextColor(ui.Hex("#dc2626"))
				})
			}

			switch a.addTabIndex {
			case 0:
				a.renderAddRemoteTab(c)
			case 1:
				a.renderAddLocalBlankTab(c)
			case 2:
				a.renderAddMergeTab(c)
			case 3:
				a.renderAddXtreamTab(c)
			case 4:
				a.renderAddStalkerTab(c)
			}
		})
	})
}

func (a *app) renderAddRemoteTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(10).Children(func() {
		ui.Text(c, "订阅地址（M3U / TXT）").FontSize(12).Bold()
		ui.TextInput(c.Key("form-remote-url"), &a.formURL).Placeholder("https://example.com/live.m3u").FillWidth()

		// Smart URL detection banner (APTV chapter 4.2 decision tree).
		if strings.TrimSpace(a.formURL) != "" {
			det := source.DetectURL(a.formURL)
			switch det.Kind {
			case source.URLKindXtreamList, source.URLKindXtreamChannel:
				ui.Row(c).FillWidth().Padding(8, 10).Radius(6).AlignItems(ui.Center).Gap(8).
					Background(t.Surface).Border(1, t.Border).Children(func() {
					ui.Text(c, "检测到 Xtream Codes 链接，可一键切换为 Xtream 配置").FontSize(11).Grow(1)
					if ui.Button(c.Key("convert-xtream"), "转为 Xtream").Clicked() {
						a.addTabIndex = 3
						a.formURL = det.ServerURL
						a.formUsername = det.Username
						a.formPassword = det.Password
						if a.formTitle == "" {
							a.formTitle = det.Title
						}
						a.formError = ""
					}
				})
			case source.URLKindSingleChannel:
				ui.Row(c).FillWidth().Padding(8, 10).Radius(6).AlignItems(ui.Center).Gap(8).
					Background(t.Surface).Border(1, t.Border).Children(func() {
					ui.Text(c, "检测到单频道直链，建议以空白配置添加").FontSize(11).Grow(1)
					if ui.Button(c.Key("convert-blank"), "存为空白配置").Clicked() {
						title := strings.TrimSpace(a.formTitle)
						if title == "" {
							title = det.Title
						}
						ch := model.Channel{
							model.KeyName: title,
							model.KeyURL:  strings.TrimSpace(a.formURL),
						}
						cfg := source.NewBlankConfig(title, &ch)
						_ = a.saveAndActivateConfig(cfg, true)
						a.addModalOpen = false
						a.setNotice("已添加单频道空白配置「"+cfg.DisplayTitle()+"」", false)
					}
				})
			}
		}

		ui.Text(c, "配置名称（可选）").FontSize(12).Bold()
		ui.TextInput(c.Key("form-remote-title"), &a.formTitle).Placeholder("留空自动命名").FillWidth()

		ui.Text(c, "自定义请求头（可选，Header=Value，分号或换行分隔）").FontSize(12).Bold()
		ui.TextInput(c.Key("form-remote-headers"), &a.formHeaders).Placeholder("User-Agent=AptvPlayer;Referer=https://...").FillWidth()

		ui.Row(c).Justify(ui.End).Gap(8).Margin(6, 0, 0, 0).Children(func() {
			if ui.Button(c.Key("submit-remote"), "添加并拉取").Disabled(a.busyMessage != "").Clicked() {
				a.submitRemoteConfig()
			}
		})
	})
}

func (a *app) renderAddLocalBlankTab(c *ui.Context) {
	ui.Column(c).Gap(10).Children(func() {
		ui.Text(c, "配置名称").FontSize(12).Bold()
		ui.TextInput(c.Key("form-local-title"), &a.formTitle).Placeholder("例如：家庭直播源 / 自建空白配置").FillWidth()

		ui.Text(c, "直接粘贴 M3U 或 TXT 内容（留空则创建空白配置）").FontSize(12).Bold()
		ui.TextArea(c.Key("form-local-paste"), &a.formPasteText).Placeholder("#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://...").FillWidth().Height(120)

		ui.Row(c).AlignItems(ui.Center).Gap(8).Margin(6, 0, 0, 0).Children(func() {
			if ui.Button(c.Key("local-pick-file"), "选择本地文件...").Clicked() {
				a.importLocalFileDialogAsync()
			}
			ui.Spacer(c)
			if ui.Button(c.Key("submit-blank"), "创建空白配置").Clicked() {
				cfg := source.NewBlankConfig(a.formTitle, nil)
				if err := a.saveAndActivateConfig(cfg, true); err != nil {
					a.formError = err.Error()
					return
				}
				a.addModalOpen = false
				a.setNotice("已创建空白配置「"+cfg.DisplayTitle()+"」", false)
			}
			if ui.Button(c.Key("submit-local-paste"), "导入文本").Clicked() {
				if strings.TrimSpace(a.formPasteText) == "" {
					a.formError = "请粘贴 M3U/TXT 内容，或点击「创建空白配置」"
					return
				}
				cfg, err := source.ImportLocalBytes(a.formTitle, []byte(a.formPasteText))
				if err != nil {
					a.formError = err.Error()
					return
				}
				if err := a.saveAndActivateConfig(cfg, true); err != nil {
					a.formError = err.Error()
					return
				}
				a.addModalOpen = false
				a.setNotice(fmt.Sprintf("已导入本地配置「%s」（%d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount), false)
			}
		})
	})
}

func (a *app) renderAddMergeTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(10).Children(func() {
		ui.Text(c, "聚合配置名称").FontSize(12).Bold()
		ui.TextInput(c.Key("form-merge-title"), &a.formTitle).Placeholder("例如：多源聚合").FillWidth()

		ui.Text(c, "按点击顺序选择要合并的配置（同名频道按顺序合并为主/备线路）").FontSize(12).TextColor(t.TextMuted)

		ui.Scroll(c.Key("merge-src-scroll")).Height(160).Children(func() {
			ui.Column(c).Gap(6).Children(func() {
				count := 0
				for _, cfg := range a.configs {
					if cfg.Archive || cfg.Type == model.ConfigTypeMerge {
						continue
					}
					count++
					checked := slices.Contains(a.mergeSelectedIDs, cfg.ID)
					label := fmt.Sprintf("%s（%d 频道）", cfg.DisplayTitle(), cfg.ChannelCount)
					if idx := slices.Index(a.mergeSelectedIDs, cfg.ID); idx >= 0 {
						label = fmt.Sprintf("[%d] %s", idx+1, label)
					}
					cb := ui.Checkbox(c.Key("merge-cb-"+cfg.ID), &checked, label)
					if cb.Changed() {
						if checked {
							a.mergeSelectedIDs = append(a.mergeSelectedIDs, cfg.ID)
						} else {
							a.mergeSelectedIDs = slices.DeleteFunc(a.mergeSelectedIDs, func(id string) bool { return id == cfg.ID })
						}
					}
				}
				if count == 0 {
					ui.Text(c, "暂无可聚合的配置，请先添加至少一个订阅/本地/空白配置").FontSize(12).TextColor(t.TextMuted)
				}
			})
		})

		ui.Row(c).Justify(ui.End).Margin(6, 0, 0, 0).Children(func() {
			if ui.Button(c.Key("submit-merge"), "创建聚合配置").Clicked() {
				cfg, err := source.NewMergeConfig(a.formTitle, a.mergeSelectedIDs, a.configs)
				if err != nil {
					a.formError = err.Error()
					return
				}
				if err := a.saveAndActivateConfig(cfg, true); err != nil {
					a.formError = err.Error()
					return
				}
				a.addModalOpen = false
				a.setNotice(fmt.Sprintf("已创建聚合配置「%s」（合并后 %d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount), false)
			}
		})
	})
}

func (a *app) renderAddXtreamTab(c *ui.Context) {
	ui.Column(c).Gap(10).Children(func() {
		ui.Text(c, "配置名称（可选）").FontSize(12).Bold()
		ui.TextInput(c.Key("form-xt-title"), &a.formTitle).Placeholder("例如：Xtream 直播").FillWidth()

		ui.Text(c, "服务地址（http://域名或IP:端口）").FontSize(12).Bold()
		ui.TextInput(c.Key("form-xt-url"), &a.formURL).Placeholder("http://panel.example.com:8080").FillWidth()

		ui.Text(c, "用户名").FontSize(12).Bold()
		ui.TextInput(c.Key("form-xt-user"), &a.formUsername).Placeholder("username").FillWidth()

		ui.Text(c, "密码").FontSize(12).Bold()
		ui.TextInput(c.Key("form-xt-pass"), &a.formPassword).Placeholder("password").FillWidth()

		ui.Row(c).Justify(ui.End).Margin(6, 0, 0, 0).Children(func() {
			if ui.Button(c.Key("submit-xtream"), "验证并导入直播").Disabled(a.busyMessage != "").Clicked() {
				a.submitXtreamConfig()
			}
		})
	})
}

func (a *app) renderAddStalkerTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(10).Children(func() {
		ui.Text(c, "配置名称（可选）").FontSize(12).Bold()
		ui.TextInput(c.Key("form-sp-title"), &a.formTitle).Placeholder("例如：Stalker 门户").FillWidth()

		ui.Text(c, "Portal 地址").FontSize(12).Bold()
		ui.TextInput(c.Key("form-sp-url"), &a.formURL).Placeholder("http://portal.example.com/c/").FillWidth()

		ui.Text(c, "MAC 地址").FontSize(12).Bold()
		ui.TextInput(c.Key("form-sp-mac"), &a.formMAC).Placeholder("00:1A:79:XX:XX:XX").FillWidth()

		ui.Text(c, "说明：Stalker 协议将模拟 MAG250 握手，并自动关闭预览图抓取。").FontSize(11).TextColor(t.TextMuted)

		ui.Row(c).Justify(ui.End).Margin(6, 0, 0, 0).Children(func() {
			if ui.Button(c.Key("submit-stalker"), "连接并导入").Disabled(a.busyMessage != "").Clicked() {
				a.submitStalkerConfig()
			}
		})
	})
}

func (a *app) submitRemoteConfig() {
	rawURL := strings.TrimSpace(a.formURL)
	if rawURL == "" {
		a.formError = "请先输入直播源地址"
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
	headers := source.ParseCustomHeaders(a.formHeaders)

	a.formError = ""
	a.addModalOpen = false
	a.busyMessage = "正在拉取订阅「" + title + "」..."

	go func() {
		cfg := &model.Config{
			Title:       title,
			Type:        model.ConfigTypeRemote,
			RemoteURL:   rawURL,
			Headers:     headers,
			AutoRefresh: true,
		}
		err := source.RefreshConfig(context.Background(), a.httpClient, cfg, nil)
		a.dispatch(func() {
			a.busyMessage = ""
			if err != nil {
				a.setNotice("添加订阅失败："+err.Error(), true)
				return
			}
			if saveErr := a.saveAndActivateConfig(cfg, true); saveErr != nil {
				a.setNotice("保存失败："+saveErr.Error(), true)
				return
			}
			a.setNotice(fmt.Sprintf("已添加订阅「%s」（%d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount), false)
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
	title := strings.TrimSpace(a.formTitle)
	if title == "" {
		title = "Xtream - " + user
	}

	a.formError = ""
	a.addModalOpen = false
	a.busyMessage = "正在连接 Xtream「" + title + "」..."

	go func() {
		cfg := &model.Config{
			Title:       title,
			Type:        model.ConfigTypeXtream,
			RemoteURL:   serverURL,
			Username:    user,
			Password:    pass,
			AutoRefresh: true,
		}
		err := source.RefreshConfig(context.Background(), a.httpClient, cfg, nil)
		a.dispatch(func() {
			a.busyMessage = ""
			if err != nil {
				a.setNotice("Xtream 导入失败："+err.Error(), true)
				return
			}
			if saveErr := a.saveAndActivateConfig(cfg, true); saveErr != nil {
				a.setNotice("保存失败："+saveErr.Error(), true)
				return
			}
			a.setNotice(fmt.Sprintf("已导入 Xtream「%s」（%d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount), false)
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
	title := strings.TrimSpace(a.formTitle)
	if title == "" {
		title = "Stalker"
	}

	a.formError = ""
	a.addModalOpen = false
	a.busyMessage = "正在握手 Stalker「" + title + "」..."

	go func() {
		cfg := &model.Config{
			Title:     title,
			Type:      model.ConfigTypeStalker,
			RemoteURL: portalURL,
			Password:  mac,
			NoPreview: true,
		}
		err := source.RefreshConfig(context.Background(), a.httpClient, cfg, nil)
		a.dispatch(func() {
			a.busyMessage = ""
			if err != nil {
				a.setNotice("Stalker 导入失败："+err.Error(), true)
				return
			}
			if saveErr := a.saveAndActivateConfig(cfg, true); saveErr != nil {
				a.setNotice("保存失败："+saveErr.Error(), true)
				return
			}
			a.setNotice(fmt.Sprintf("已导入 Stalker「%s」（%d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount), false)
		})
	}()
}

func (a *app) renderAddChannelModal(c *ui.Context) {
	t := c.Theme()
	ui.Modal(c.Key("modal-add-ch"), &a.channelModalOpen, func() {
		ui.Column(c).Width(480).Padding(20).Gap(12).Radius(12).
			Background(t.Background).Border(1, t.Border).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "添加频道").FontSize(16).Bold().Grow(1)
				if ui.Button(c.Key("add-ch-close"), "关闭").Clicked() {
					a.channelModalOpen = false
				}
			})

			ui.Tabs(c.Key("add-ch-tabs"), &a.channelModalTab, "单个频道", "批量粘贴")

			if a.channelFormError != "" {
				ui.Box(c).FillWidth().Padding(8, 10).Radius(6).
					Background(ui.Hex("#ef4444").Alpha(0.14)).Children(func() {
					ui.Text(c, a.channelFormError).FontSize(12).TextColor(ui.Hex("#dc2626"))
				})
			}

			if a.channelModalTab == 0 {
				ui.Text(c, "频道链接（必填）").FontSize(12).Bold()
				ui.TextInput(c.Key("ch-url"), &a.chFormURL).Placeholder("http:// / rtsp:// / rtmp:// / rtp://").FillWidth()

				ui.Text(c, "频道名称").FontSize(12).Bold()
				ui.TextInput(c.Key("ch-name"), &a.chFormName).Placeholder("例如：CCTV-1").FillWidth()

				ui.Text(c, "分组名称").FontSize(12).Bold()
				ui.TextInput(c.Key("ch-group"), &a.chFormGroup).Placeholder("留空归入「未分类」").FillWidth()

				ui.Text(c, "节目单 ID（tvg-id，可选）").FontSize(12).Bold()
				ui.TextInput(c.Key("ch-tvgid"), &a.chFormTvgID).Placeholder("例如：cctv1").FillWidth()

				ui.Text(c, "台标链接（tvg-logo，可选）").FontSize(12).Bold()
				ui.TextInput(c.Key("ch-logo"), &a.chFormLogo).Placeholder("https://...").FillWidth()

				ui.Row(c).Justify(ui.End).Margin(6, 0, 0, 0).Children(func() {
					if ui.Button(c.Key("submit-single-ch"), "保存频道").Clicked() {
						cfg := a.findConfigByID(a.channelModalCfgID)
						if cfg == nil {
							a.channelFormError = "目标配置不存在"
							return
						}
						ch := model.Channel{
							model.KeyURL:        strings.TrimSpace(a.chFormURL),
							model.KeyName:       strings.TrimSpace(a.chFormName),
							model.KeyGroupTitle: strings.TrimSpace(a.chFormGroup),
							model.KeyTvgID:      strings.TrimSpace(a.chFormTvgID),
							model.KeyTvgLogo:    strings.TrimSpace(a.chFormLogo),
						}
						if err := source.AddSingleChannel(cfg, ch); err != nil {
							a.channelFormError = err.Error()
							return
						}
						_ = a.saveAndActivateConfig(cfg, false)
						a.channelModalOpen = false
						a.setNotice("已添加频道「"+ch.Name()+"」", false)
					}
				})
			} else {
				ui.Text(c, "粘贴 M3U 或 TXT 片段").FontSize(12).Bold()
				ui.TextArea(c.Key("ch-batch"), &a.chFormBatchText).Placeholder("CCTV-1,http://...\nCCTV-2,http://...").FillWidth().Height(150)

				ui.Row(c).Justify(ui.End).Margin(6, 0, 0, 0).Children(func() {
					if ui.Button(c.Key("submit-batch-ch"), "批量添加").Clicked() {
						cfg := a.findConfigByID(a.channelModalCfgID)
						if cfg == nil {
							a.channelFormError = "目标配置不存在"
							return
						}
						n, err := source.AddBatchChannels(cfg, a.chFormBatchText)
						if err != nil {
							a.channelFormError = err.Error()
							return
						}
						_ = a.saveAndActivateConfig(cfg, false)
						a.channelModalOpen = false
						a.setNotice(fmt.Sprintf("已批量添加 %d 个频道", n), false)
					}
				})
			}
		})
	})
}

func (a *app) renderLANUploadModal(c *ui.Context) {
	t := c.Theme()
	m := ui.Modal(c.Key("modal-lan-upload"), &a.lanModalOpen, func() {
		ui.Column(c).Width(440).Padding(20).Gap(12).Radius(12).
			Background(t.Background).Border(1, t.Border).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "局域网传源").FontSize(16).Bold().Grow(1)
				if ui.Button(c.Key("lan-close"), "停止并关闭").Clicked() {
					a.lanModalOpen = false
					a.stopLANUploadServer()
				}
			})

			if a.lanError != "" {
				ui.Text(c, a.lanError).FontSize(12).TextColor(ui.Hex("#dc2626"))
			} else {
				ui.Text(c, "在同一局域网下的手机或电脑浏览器中打开以下地址上传 .m3u / .txt：").FontSize(12).TextColor(t.TextMuted)
				ui.Box(c).FillWidth().Padding(12, 14).Radius(8).
					Background(t.Surface).Border(1, t.Border).Children(func() {
					ui.Text(c, a.lanURL).FontSize(15).Bold()
				})
				ui.Text(c, a.lanStatus).FontSize(12).TextColor(t.TextMuted)
			}
		})
	})
	if m.Dismissed() {
		a.stopLANUploadServer()
	}
}
