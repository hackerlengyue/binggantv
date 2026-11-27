package main

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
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
	iconSidebar     = svgIcon(`<rect x="1.5" y="2.5" width="13" height="11" rx="2"/><path d="M5.8 2.5v11"/><path d="M3.5 5.2h.9M3.5 7.5h.9M3.5 9.8h.9"/>`)
	iconGlobe       = svgIcon(`<circle cx="8" cy="8" r="6"/><path d="M2.2 8h11.6M8 2a9.2 9.2 0 0 1 2.4 6A9.2 9.2 0 0 1 8 14a9.2 9.2 0 0 1-2.4-6A9.2 9.2 0 0 1 8 2z"/>`)
	iconHeart       = svgFillIcon(`<path d="M8 13.8s-5.4-3.3-6.4-6.4C1 5.2 2.4 3 4.8 3c1.3 0 2.4.7 3.2 1.7C8.8 3.7 9.9 3 11.2 3c2.4 0 3.8 2.2 3.2 4.4-1 3.1-6.4 6.4-6.4 6.4z"/>`)
	iconFolder      = svgFillIcon(`<path d="M2 4.3A1.8 1.8 0 0 1 3.8 2.5h2.6c.5 0 1 .2 1.3.6l.6.7h3.9A1.8 1.8 0 0 1 14 5.6v6.1a1.8 1.8 0 0 1-1.8 1.8H3.8A1.8 1.8 0 0 1 2 11.7V4.3z"/>`)
	iconSettings    = svgIcon(`<circle cx="8" cy="8" r="2.4"/><path d="M8 1.8v1.6M8 12.6v1.6M1.8 8h1.6M12.6 8h1.6M3.6 3.6l1.1 1.1M11.3 11.3l1.1 1.1M12.4 3.6l-1.1 1.1M4.7 11.3l-1.1 1.1"/>`)
	iconTrayBox     = svgIcon(`<rect x="2" y="3" width="12" height="10" rx="2"/><path d="M2 8.5h3.5l1 1.5h3l1-1.5H14"/>`)
	iconChevronDown = svgIcon(`<path d="M4 6l4 4 4-4"/>`)
	iconRefresh     = svgIcon(`<path d="M13 8a5 5 0 1 1-1.3-3.4"/><path d="M13 2.8v2.6h-2.6"/>`)
	iconCheckBadge  = svgIcon(`<path d="M8 1.8l1.6 1 1.9-.1.9 1.7 1.7.9-.1 1.9 1 1.6-1 1.6.1 1.9-1.7.9-.9 1.7-1.9-.1-1.6 1-1.6-1-1.9.1-.9-1.7-1.7-.9.1-1.9-1-1.6 1-1.6-.1-1.9 1.7-.9.9-1.7 1.9.1z"/><path d="M5.6 8.1l1.6 1.6 3.2-3.4"/>`)
	iconMedia       = svgIcon(`<rect x="2" y="3" width="12" height="10" rx="2"/><path d="M6.5 6.2l3.8 1.8-3.8 1.8z"/>`)
	ipv6BadgeSVG    = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="32" height="13" viewBox="0 0 32 13"><defs><linearGradient id="ipv6g" x1="0%" y1="100%" x2="100%" y2="0%"><stop offset="0%" stop-color="#2563eb"/><stop offset="28%" stop-color="#22d3ee"/><stop offset="56%" stop-color="#4ade80"/><stop offset="80%" stop-color="#facc15"/><stop offset="100%" stop-color="#f97316"/></linearGradient></defs><text x="0" y="10.5" font-family="sans-serif" font-size="10.5" font-weight="800" letter-spacing="0.3" fill="url(#ipv6g)">IPV6</text></svg>`))
)

var mainTabs = []navTab{
	{id: "home", title: "频道", icon: iconGlobe},
	{id: "favorites", title: "收藏", icon: iconHeart},
	{id: "configs", title: "配置", icon: iconFolder},
	{id: "settings", title: "设置", icon: iconSettings},
}

var filterOptions = []string{"全部频道", "分类一", "分类二", "分类三"}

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

	var items []sampleCard
	for _, item := range a.cards {
		if onlyFavorites && !item.favorite {
			continue
		}
		if !onlyFavorites && a.selectedFilter != "" && a.selectedFilter != "全部频道" && item.category != a.selectedFilter {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(item.title), q) && !strings.Contains(strings.ToLower(item.category), q) {
			continue
		}
		items = append(items, item)
	}

	ui.Column(c).Padding(16, 20, 24, 20).Gap(12).Children(func() {
		ui.Text(c, heading).FontSize(16).Bold()

		if len(items) == 0 {
			ui.Column(c).Padding(48, 20).Center().Radius(10).
				Background(t.Surface).Border(1, t.Border).Children(func() {
				ui.Text(c, "暂无匹配内容").TextColor(t.TextMuted)
			})
			return
		}

		ui.Grid(c.Key("content-grid")).Columns(cols).GapX(12).GapY(14).Children(func() {
			dark := t.Background.R < 128
			titleColor := ui.Hex("#09090b")
			if dark {
				titleColor = t.Text
			}

			// Translucent pill background with deeper mint-emerald green (normal) and vivid red (high latency).
			pillBg := ui.RGBA(18, 22, 26, 0.48)
			mintGreen := ui.Hex("#1AB862")
			vividRed := ui.Hex("#FF5E5E")

			for _, item := range items {
				tagText := mintGreen
				if item.latencyMs >= 300 {
					tagText = vividRed
				}

				ui.Column(c.Key("card-" + item.id)).FillWidth().Gap(6).Children(func() {
					// Clean 16:9 media placeholder with translucent latency pill and tag.
					ui.Box(c).FillWidth().AspectRatio(16.0/9.0).Radius(8).Clip().
						Background(t.Surface).Border(1, t.Border).Children(func() {
						ui.Box(c).Fill().Center().Children(func() {
							ui.Icon(c, iconMedia).Size(24, 24).TextColor(t.TextMuted.Alpha(0.45))
						})
						ui.Box(c).Absolute().Top(5).Right(5).Padding(2, 4).Radius(4).
							Background(pillBg).Children(func() {
							ui.Text(c, fmt.Sprintf("%d ms", item.latencyMs)).FontSize(9.5).Bold().TextColor(tagText)
						})
						if item.tag != "" {
							ui.Image(c, ipv6BadgeSVG).Absolute().Bottom(5).Left(6).Size(30, 12).
								Background(ui.Transparent).Fit(ui.Contain)
						}
					})

					// Footer row: deep dark bold title left + plain rectangular image placeholder block right.
					ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(0, 2).Gap(8).Children(func() {
						ui.Text(c, item.title).FontSize(13).Bold().TextColor(titleColor).SingleLine().Grow(1)
						ui.Box(c).Size(44, 16).Radius(4).Shrink(0).Background(t.Surface)
					})
				})
			}
		})
	})
}

func (a *app) renderConfigsPage(c *ui.Context) {
	t := c.Theme()

	ui.Column(c).Padding(20, 24).Gap(14).MaxWidth(760).Children(func() {
		ui.Text(c, "配置管理").FontSize(16).Bold()
		ui.Column(c).Radius(10).Background(t.Surface).Border(1, t.Border).Clip().Children(func() {
			for i, cfg := range a.configs {
				if i > 0 {
					ui.Divider(c)
				}
				active := cfg.id == a.activeConfigID
				ui.Row(c.Key("cfg-manage-" + cfg.id)).Padding(14, 18).AlignItems(ui.Center).Gap(12).Children(func() {
					ui.Column(c).Grow(1).Gap(2).Children(func() {
						ui.Text(c, cfg.name).FontSize(14).Bold()
						ui.Text(c, fmt.Sprintf("共 %d 个频道", cfg.count)).FontSize(12).TextColor(t.TextMuted)
					})
					if active {
						ui.Badge(c, "当前")
					} else if ui.Button(c.Key("use-" + cfg.id), "切换").Clicked() {
						a.activeConfigID = cfg.id
					}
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
