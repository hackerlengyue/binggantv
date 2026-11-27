package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
)

type navTab struct {
	id    string
	title string
	icon  *ui.SVG
}

func svgIcon(shapes string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round">` + shapes + `</svg>`))
}

func svgFillIcon(shapes string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16" fill="currentColor">` + shapes + `</svg>`))
}

var (
	iconSidebar      = svgIcon(`<rect x="1.5" y="2.5" width="13" height="11" rx="2"/><path d="M5.8 2.5v11"/><path d="M3.5 5.2h.9M3.5 7.5h.9M3.5 9.8h.9"/>`)
	iconGlobe        = svgIcon(`<circle cx="8" cy="8" r="6"/><path d="M2.2 8h11.6M8 2a9.2 9.2 0 0 1 2.4 6A9.2 9.2 0 0 1 8 14a9.2 9.2 0 0 1-2.4-6A9.2 9.2 0 0 1 8 2z"/>`)
	iconHeart        = svgFillIcon(`<path d="M8 13.8s-5.4-3.3-6.4-6.4C1 5.2 2.4 3 4.8 3c1.3 0 2.4.7 3.2 1.7C8.8 3.7 9.9 3 11.2 3c2.4 0 3.8 2.2 3.2 4.4-1 3.1-6.4 6.4-6.4 6.4z"/>`)
	iconHeartOutline = svgIcon(`<path d="M8 13.4s-5-3.1-5.9-6C1.5 5.3 2.8 3.3 5 3.3c1.2 0 2.3.7 3 1.7.7-1 1.8-1.7 3-1.7 2.2 0 3.5 2 2.9 4.1-.9 2.9-5.9 6-5.9 6z"/>`)
	iconFolder       = svgFillIcon(`<path d="M2 4.3A1.8 1.8 0 0 1 3.8 2.5h2.6c.5 0 1 .2 1.3.6l.6.7h3.9A1.8 1.8 0 0 1 14 5.6v6.1a1.8 1.8 0 0 1-1.8 1.8H3.8A1.8 1.8 0 0 1 2 11.7V4.3z"/>`)
	iconSettings     = svgIcon(`<circle cx="8" cy="8" r="2.4"/><path d="M8 1.8v1.6M8 12.6v1.6M1.8 8h1.6M12.6 8h1.6M3.6 3.6l1.1 1.1M11.3 11.3l1.1 1.1M12.4 3.6l-1.1 1.1M4.7 11.3l-1.1 1.1"/>`)
	iconTrayBox      = svgIcon(`<rect x="2" y="3" width="12" height="10" rx="2"/><path d="M2 8.5h3.5l1 1.5h3l1-1.5H14"/>`)
	iconChevronDown  = svgIcon(`<path d="M4 6l4 4 4-4"/>`)
	iconRefresh      = svgIcon(`<path d="M13 8a5 5 0 1 1-1.3-3.4"/><path d="M13 2.8v2.6h-2.6"/>`)
	iconCheckBadge   = svgIcon(`<path d="M8 1.8l1.6 1 1.9-.1.9 1.7 1.7.9-.1 1.9 1 1.6-1 1.6.1 1.9-1.7.9-.9 1.7-1.9-.1-1.6 1-1.6-1-1.9.1-.9-1.7-1.7-.9.1-1.9-1-1.6 1-1.6-.1-1.9 1.7-.9.9-1.7 1.9.1z"/><path d="M5.6 8.1l1.6 1.6 3.2-3.4"/>`)
	iconMedia        = svgIcon(`<rect x="2" y="3" width="12" height="10" rx="2"/><path d="M6.5 6.2l3.8 1.8-3.8 1.8z"/>`)
	ipv6BadgeSVG     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="32" height="13" viewBox="0 0 32 13"><defs><linearGradient id="ipv6g" x1="0%" y1="100%" x2="100%" y2="0%"><stop offset="0%" stop-color="#2563eb"/><stop offset="28%" stop-color="#22d3ee"/><stop offset="56%" stop-color="#4ade80"/><stop offset="80%" stop-color="#facc15"/><stop offset="100%" stop-color="#f97316"/></linearGradient></defs><text x="0" y="10.5" font-family="sans-serif" font-size="10.5" font-weight="800" letter-spacing="0.3" fill="url(#ipv6g)">IPV6</text></svg>`))
)

var mainTabs = []navTab{
	{id: "home", title: "频道", icon: iconGlobe},
	{id: "favorites", title: "收藏", icon: iconHeart},
	{id: "configs", title: "配置", icon: iconFolder},
	{id: "settings", title: "设置", icon: iconSettings},
}

func findMainTab(id string) navTab {
	for _, tab := range mainTabs {
		if tab.id == id {
			return tab
		}
	}
	return mainTabs[0]
}

func (a *app) renderTabBody(c *ui.Context) {
	switch a.activeTab {
	case "favorites":
		a.renderCardGridPage(c, "收藏列表", true)
	case "configs":
		a.renderConfigsPage(c)
	case "settings":
		a.renderSettingsPage(c)
	default:
		a.renderCardGridPage(c, "频道列表", false)
	}
}

func (a *app) gridColumnCount(c *ui.Context) int {
	winW, _ := c.Size()
	contentW := winW
	if !a.collapsed {
		contentW -= a.sidebarWidth
	}
	available := contentW - 40
	switch {
	case available >= 1060:
		return 5
	case available >= 720:
		return 4
	case available >= 500:
		return 3
	default:
		return 2
	}
}

func (a *app) renderCardGridPage(c *ui.Context, heading string, onlyFavorites bool) {
	t := c.Theme()
	cols := a.gridColumnCount(c)
	q := strings.TrimSpace(strings.ToLower(a.searchQuery))

	var sourceChannels []model.Channel
	cfg := a.activeConfig()
	if onlyFavorites {
		sourceChannels = make([]model.Channel, 0, len(a.favorites))
		for _, fav := range a.favorites {
			sourceChannels = append(sourceChannels, fav.Channel)
		}
	} else if cfg != nil {
		sourceChannels = cfg.Channels
	}

	var items []model.Channel
	for _, ch := range sourceChannels {
		if !onlyFavorites && a.selectedFilter != "" && a.selectedFilter != model.FilterAllChannels && ch.Group() != a.selectedFilter {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(ch.Name()), q) && !strings.Contains(strings.ToLower(ch.Group()), q) {
			continue
		}
		items = append(items, ch)
	}

	ui.Column(c).Padding(16, 20, 24, 20).Gap(12).Children(func() {
		ui.Text(c, heading).FontSize(16).Bold()

		if !onlyFavorites && cfg == nil {
			ui.Column(c).Padding(48, 20).Gap(12).Center().Radius(10).
				Background(t.Surface).Border(1, t.Border).Children(func() {
				ui.Text(c, "还没有直播源配置").FontSize(14).Bold()
				ui.Text(c, "支持 M3U/TXT 订阅、本地文件、局域网传源、聚合、Xtream 和 Stalker").FontSize(12).TextColor(t.TextMuted)
				ui.Row(c).Gap(8).Children(func() {
					if ui.Button(c.Key("empty-add-cfg"), "添加配置").Clicked() {
						a.openAddConfigModal(0)
					}
					if ui.Button(c.Key("empty-import-file"), "导入本地文件").Clicked() {
						a.importLocalFileDialogAsync()
					}
				})
			})
			return
		}

		if len(items) == 0 {
			emptyMsg := "暂无匹配内容"
			if onlyFavorites && len(a.favorites) == 0 {
				emptyMsg = "暂无收藏频道，在频道卡片右上角点爱心即可收藏"
			} else if !onlyFavorites && len(sourceChannels) == 0 {
				emptyMsg = "当前配置暂无频道"
			}
			ui.Column(c).Padding(48, 20).Gap(10).Center().Radius(10).
				Background(t.Surface).Border(1, t.Border).Children(func() {
				ui.Text(c, emptyMsg).TextColor(t.TextMuted)
				if !onlyFavorites && cfg != nil && len(sourceChannels) == 0 {
					if ui.Button(c.Key("empty-add-ch"), "添加频道").Clicked() {
						a.openAddChannelModal(cfg.ID)
					}
				}
			})
			return
		}

		ui.Grid(c.Key("content-grid")).Columns(cols).GapX(12).GapY(14).Children(func() {
			dark := t.Background.R < 128
			titleColor := ui.Hex("#09090b")
			if dark {
				titleColor = t.Text
			}

			pillBg := ui.RGBA(18, 22, 26, 0.56)

			for i, ch := range items {
				key := ch.Key()
				cardKey := fmt.Sprintf("card-%d-%s", i, key)
				isFav := a.favoriteKeys[key]
				subCount := ch.SubChannelCount()

				ui.Column(c.Key(cardKey)).FillWidth().Gap(6).Children(func() {
					ui.Box(c).FillWidth().AspectRatio(16.0/9.0).Radius(8).Clip().
						Background(t.Surface).Border(1, t.Border).Children(func() {
						ui.Box(c).Fill().Center().Children(func() {
							ui.Icon(c, iconMedia).Size(24, 24).TextColor(t.TextMuted.Alpha(0.45))
						})

						// Top-left group badge.
						ui.Box(c).Absolute().Top(5).Left(5).Padding(2, 5).Radius(4).
							Background(pillBg).Children(func() {
							ui.Text(c, ch.Group()).FontSize(9.5).TextColor(ui.Hex("#f4f4f5")).SingleLine()
						})

						// Top-right favorite toggle button.
						favBtn := ui.ButtonBase(c.Key(cardKey+"-fav")).
							Absolute().Top(5).Right(5).Size(22, 22).Radius(999).Center().
							Background(pillBg).Label("收藏 " + ch.Name()).Tooltip("收藏 / 取消收藏")
						favIcon := iconHeartOutline
						favColor := ui.Hex("#e4e4e7")
						if isFav {
							favIcon = iconHeart
							favColor = ui.Hex("#ef4444")
						}
						favBtn.Children(func() {
							ui.Icon(c, favIcon).Size(12, 12).TextColor(favColor)
						})
						if favBtn.Clicked() {
							a.toggleFavorite(ch)
						}

						if ch.IsIPv6() {
							ui.Image(c, ipv6BadgeSVG).Absolute().Bottom(5).Left(6).Size(30, 12).
								Background(ui.Transparent).Fit(ui.Contain)
						}
						if subCount > 0 {
							ui.Box(c).Absolute().Bottom(5).Right(5).Padding(2, 5).Radius(4).
								Background(pillBg).Children(func() {
								ui.Text(c, fmt.Sprintf("%d 线路", subCount+1)).FontSize(9.5).Bold().TextColor(ui.Hex("#38bdf8"))
							})
						}
					})

					ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(0, 2).Gap(8).Children(func() {
						ui.Text(c, ch.Name()).FontSize(13).Bold().TextColor(titleColor).SingleLine().Grow(1)
					})
				})
			}
		})
	})
}

func (a *app) renderConfigsPage(c *ui.Context) {
	t := c.Theme()

	ui.Column(c).Padding(20, 24).Gap(14).MaxWidth(880).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "配置管理").FontSize(16).Bold().Grow(1)
			if ui.Button(c.Key("cfg-open-add"), "+ 添加配置").Clicked() {
				a.openAddConfigModal(0)
			}
			if ui.Button(c.Key("cfg-open-file"), "导入本地文件").Clicked() {
				a.importLocalFileDialogAsync()
			}
			if ui.Button(c.Key("cfg-open-lan"), "局域网传源").Clicked() {
				a.openLANUploadModal()
			}
		})

		if len(a.configs) == 0 {
			ui.Column(c).Padding(40, 20).Gap(8).Center().Radius(10).
				Background(t.Surface).Border(1, t.Border).Children(func() {
				ui.Text(c, "暂无直播源配置").FontSize(14).Bold()
				ui.Text(c, "点击上方「+ 添加配置」支持订阅、本地/空白、聚合、Xtream、Stalker").FontSize(12).TextColor(t.TextMuted)
			})
			return
		}

		ui.Column(c).Radius(10).Background(t.Surface).Border(1, t.Border).Clip().Children(func() {
			for i, cfg := range a.configs {
				if i > 0 {
					ui.Divider(c)
				}
				active := cfg.ID == a.activeConfigID
				canRefresh := cfg.Type == model.ConfigTypeRemote || cfg.Type == model.ConfigTypeMerge ||
					cfg.Type == model.ConfigTypeXtream || cfg.Type == model.ConfigTypeStalker

				ui.Row(c.Key("cfg-manage-"+cfg.ID)).Padding(14, 18).AlignItems(ui.Center).Gap(12).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(4).Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
							ui.Text(c, cfg.DisplayTitle()).FontSize(14).Bold().SingleLine()
							ui.Badge(c, cfg.Type.DisplayName())
							if active {
								ui.Badge(c, "当前")
							}
							if cfg.Invalid {
								ui.Badge(c, "已失效")
							}
							if cfg.Archive {
								ui.Badge(c, "已归档")
							}
						})

						meta := fmt.Sprintf("共 %d 个频道 · %d 个分组", cfg.ChannelCount, len(cfg.CategoryList))
						if cfg.ExpDate != "" {
							meta += " · 到期 " + cfg.ExpDate
						}
						if !cfg.UpdatedAt.IsZero() {
							meta += " · 更新于 " + cfg.UpdatedAt.Format("01-02 15:04")
						}
						ui.Text(c, meta).FontSize(12).TextColor(t.TextMuted).SingleLine()

						if cfg.RemoteURL != "" {
							ui.Text(c, cfg.RemoteURL).FontSize(11).TextColor(t.TextMuted.Alpha(0.8)).SingleLine()
						}
					})

					ui.Row(c).Gap(6).Shrink(0).AlignItems(ui.Center).Children(func() {
						if !active && !cfg.Archive {
							if ui.Button(c.Key("use-"+cfg.ID), "切换").Clicked() {
								a.selectConfig(cfg.ID)
							}
						}
						if canRefresh {
							if ui.Button(c.Key("refresh-"+cfg.ID), "刷新").Disabled(a.busyMessage != "").Clicked() {
								a.refreshConfigAsync(cfg)
							}
						}
						if cfg.Type == model.ConfigTypeBlank || cfg.Type == model.ConfigTypeLocal {
							if ui.Button(c.Key("addch-"+cfg.ID), "加频道").Clicked() {
								a.openAddChannelModal(cfg.ID)
							}
						}
						if ui.Button(c.Key("export-"+cfg.ID), "导出").Clicked() {
							a.exportConfigM3UAsync(cfg)
						}
						archLabel := "归档"
						if cfg.Archive {
							archLabel = "恢复"
						}
						if ui.Button(c.Key("arch-"+cfg.ID), archLabel).Clicked() {
							a.toggleArchiveConfig(cfg)
						}
						if ui.Button(c.Key("del-"+cfg.ID), "删除").Clicked() {
							a.deleteConfig(cfg.ID)
						}
					})
				})
			}
		})
	})
}

func (a *app) renderSettingsPage(c *ui.Context) {
	t := c.Theme()
	resetW := a.resetWidth()

	ui.Column(c).Padding(20, 24).Gap(14).MaxWidth(760).Children(func() {
		ui.Text(c, "设置").FontSize(16).Bold()
		ui.Column(c).Radius(10).Background(t.Surface).Border(1, t.Border).Clip().Children(func() {
			ui.Row(c).Padding(14, 18).AlignItems(ui.Center).Gap(12).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, "收起左侧菜单").FontSize(14)
					ui.Text(c, fmt.Sprintf("快捷键 %s", toggleShortcutHint())).
						FontSize(12).TextColor(t.TextMuted)
				})
				sw := ui.Switch(c.Key("settings-collapse"), &a.collapsed).Label("切换左侧菜单显示")
				if sw.Changed() {
					a.notifyCollapsedChange()
				}
			})

			ui.Divider(c)

			ui.Row(c).Padding(14, 18).AlignItems(ui.Center).Gap(12).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, "侧边栏宽度").FontSize(14)
					ui.Text(c, fmt.Sprintf("当前 %.0f DIP（默认 %.0f DIP）", a.sidebarWidth, resetW)).
						FontSize(12).TextColor(t.TextMuted)
				})
				if ui.Button(c.Key("reset-sidebar-width"), "恢复默认").
					Disabled(a.sidebarWidth == resetW).Clicked() {
					a.sidebarWidth = resetW
				}
			})
		})
	})
}
