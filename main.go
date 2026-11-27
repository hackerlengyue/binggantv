package main

import (
	"fmt"
	"log"
	"runtime"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

type sampleConfig struct {
	id    string
	name  string
	count int
}

type sampleCard struct {
	id        string
	title     string
	category  string
	tag       string
	latencyMs int
	favorite  bool
}

type app struct {
	activeTab           string
	activeConfigID      string
	selectedFilter      string
	searchQuery         string
	configs             []sampleConfig
	cards               []sampleCard
	sidebarWidth        float32
	defaultSidebarWidth float32
	sidebarSized        bool
	collapsed           bool
	onCollapsedChange   func(bool)
}

func defaultSampleConfigs() []sampleConfig {
	return []sampleConfig{
		{id: "cfg-1", name: "示例配置 A", count: 120},
		{id: "cfg-2", name: "示例配置 B", count: 48},
		{id: "cfg-3", name: "默认配置", count: 48},
	}
}

func defaultSampleCards() []sampleCard {
	categories := []string{"分类一", "分类二", "分类三"}
	latencies := []int{118, 132, 380, 126, 145, 520, 138, 121, 164, 460, 129, 142}
	const total = 48
	cards := make([]sampleCard, total)
	for i := range cards {
		cards[i] = sampleCard{
			id:        fmt.Sprintf("item-%d", i+1),
			title:     fmt.Sprintf("示例项目 %d", i+1),
			category:  categories[i%len(categories)],
			tag:       "IPV6",
			latencyMs: latencies[i%len(latencies)],
			favorite:  i < 16,
		}
	}
	return cards
}

func newApp() *app {
	defaultSide := initialSidebarWidth(fallbackWindowWidth)
	return &app{
		activeTab:           "home",
		activeConfigID:      "cfg-3",
		selectedFilter:      "全部频道",
		configs:             defaultSampleConfigs(),
		cards:               defaultSampleCards(),
		sidebarWidth:        defaultSide,
		defaultSidebarWidth: defaultSide,
	}
}

func (a *app) activeConfig() sampleConfig {
	for _, cfg := range a.configs {
		if cfg.id == a.activeConfigID {
			return cfg
		}
	}
	if len(a.configs) > 0 {
		return a.configs[0]
	}
	return sampleConfig{name: "默认配置"}
}

func clampSidebarWidth(w float32) float32 {
	if w < minSidebarWidth {
		return minSidebarWidth
	}
	if w > maxSidebarWidth {
		return maxSidebarWidth
	}
	return w
}

func (a *app) notifyCollapsedChange() {
	if a.onCollapsedChange != nil {
		a.onCollapsedChange(a.collapsed)
	}
}

func (a *app) setCollapsed(collapsed bool) {
	if a.collapsed == collapsed {
		return
	}
	a.collapsed = collapsed
	a.notifyCollapsedChange()
}

func (a *app) toggleSidebar() {
	a.setCollapsed(!a.collapsed)
}

func (a *app) resetWidth() float32 {
	if a.defaultSidebarWidth > 0 {
		return clampSidebarWidth(a.defaultSidebarWidth)
	}
	return initialSidebarWidth(fallbackWindowWidth)
}

func (a *app) view(c *ui.Context) {
	vibrant := c.Vibrancy()
	if vibrant {
		c.Root().Background(ui.Transparent)
	}

	// Menu accelerator handles CmdOrCtrl+Alt+S; view handles Cmd+\ / Ctrl+\.
	c.OnShortcut(ui.Cmd, ui.KeyBackslash, a.toggleSidebar)

	a.sidebarWidth = clampSidebarWidth(a.sidebarWidth)
	bar := c.TitleBar()
	barH := resolvedTitleBarHeight(bar)

	if a.collapsed {
		a.contentPane(c, bar, barH, true)
	} else {
		split := ui.Split(c.Key("main-split"), &a.sidebarWidth, func() {
			a.sidebarPane(c, vibrant, bar, barH)
		}, func() {
			a.contentPane(c, bar, barH, false)
		}).SplitReset(a.resetWidth()).Fill()
		if split.Changed() {
			a.sidebarWidth = clampSidebarWidth(a.sidebarWidth)
		}
	}
}

func (a *app) renderSidebarToggle(c *ui.Context) {
	t := c.Theme()
	label := "收起侧边栏"
	if a.collapsed {
		label = "展开侧边栏"
	}
	btn := ui.ButtonBase(c.Key("sidebar-toggle")).
		Size(30, 28).Radius(6).Center().
		TextColor(t.TextMuted).Label(label).
		Tooltip(label + " (" + toggleShortcutHint() + ")")
	if btn.Hovered() {
		btn.Background(t.SurfaceHover)
	}
	btn.Children(func() {
		ui.Icon(c, iconSidebar).Size(17, 17)
	})
	if btn.Clicked() {
		a.toggleSidebar()
	}
}

func (a *app) sidebarPane(c *ui.Context, vibrant bool, bar ui.TitleBar, barH float32) {
	t := c.Theme()
	col := ui.Column(c.Key("sidebar-pane")).Fill().MinWidth(0)
	if !vibrant {
		col.Background(t.Surface)
	}
	col.Children(func() {
		header := ui.Row(c).Height(barH).Shrink(0).AlignItems(ui.Center).
			Padding(0, 10, 0, max(bar.Left+6, 12)).DragWindow()
		header.Children(func() {
			if bar.Left == 0 {
				ui.Text(c, "kankan").FontSize(13).Bold().TextColor(t.TextMuted).SingleLine()
			}
			ui.Spacer(c)
			a.renderSidebarToggle(c)
		})

		ui.Scroll(c.Key("sidebar-scroll")).Grow(1).Padding(4, 8, 14, 8).Children(func() {
			ui.Column(c).Gap(3).Children(func() {
				for _, tab := range mainTabs {
					a.renderMainTabRow(c, tab)
				}
			})

			ui.Text(c, "我的配置").FontSize(11).Bold().TextColor(t.TextMuted).
				Margin(18, 0, 6, 8)
			ui.Column(c).Gap(2).Children(func() {
				for _, cfg := range a.configs {
					a.renderConfigRow(c, cfg)
				}
			})
		})
	})
}

func (a *app) renderMainTabRow(c *ui.Context, tab navTab) {
	t := c.Theme()
	selected := a.activeTab == tab.id

	row := ui.ButtonBase(c.Key("tab-" + tab.id)).
		FillWidth().Height(34).Padding(0, 10).Radius(8).
		Justify(ui.Start).AlignItems(ui.Center).Gap(9).Label(tab.title)

	active := c.WindowActive()
	iconColor := t.Accent
	if !active {
		iconColor = t.TextMuted
	}
	textColor := t.Text
	if selected {
		bg := t.Accent
		if !active {
			if t.InactiveAccent != ui.Transparent {
				bg = t.InactiveAccent
			} else {
				bg = ui.Hex("#8e8e93")
			}
		}
		row.Background(bg)
		iconColor = t.AccentText
		textColor = t.AccentText
	} else if row.Hovered() {
		row.Background(t.SurfaceHover)
	}

	row.Children(func() {
		ui.Icon(c, tab.icon).Size(16, 16).TextColor(iconColor)
		lbl := ui.Text(c, tab.title).FontSize(13).TextColor(textColor).SingleLine()
		if selected {
			lbl.Bold()
		}
	})
	if row.Clicked() {
		a.activeTab = tab.id
	}
}

func (a *app) renderConfigRow(c *ui.Context, cfg sampleConfig) {
	t := c.Theme()
	active := a.activeConfigID == cfg.id

	row := ui.ButtonBase(c.Key("cfg-" + cfg.id)).
		FillWidth().Padding(6, 8).Radius(8).
		Justify(ui.Start).AlignItems(ui.Center).Gap(9).Label(cfg.name)
	if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		dotColor := t.TextMuted.Alpha(0.5)
		if active {
			dotColor = ui.Hex("#ef4444")
		}
		ui.Box(c).Size(8, 8).Radius(999).Shrink(0).Background(dotColor)
		ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
			ui.Text(c, cfg.name).FontSize(12).Bold().SingleLine()
			ui.Text(c, fmt.Sprintf("共 %d 个频道", cfg.count)).
				FontSize(10).TextColor(t.TextMuted).SingleLine()
		})
		if active {
			ui.Icon(c, iconCheckBadge).Size(15, 15).Shrink(0).TextColor(ui.Hex("#22c55e"))
		}
	})
	if row.Clicked() {
		a.activeConfigID = cfg.id
		if a.activeTab != "home" {
			a.activeTab = "home"
		}
	}
}

func (a *app) contentPane(c *ui.Context, bar ui.TitleBar, barH float32, showToggle bool) {
	t := c.Theme()
	tab := findMainTab(a.activeTab)
	cfg := a.activeConfig()

	leftPad := float32(18)
	if showToggle {
		if bar.Left > 0 {
			leftPad = bar.Left + 10
		} else {
			leftPad = 12
		}
	}
	rightPad := bar.Right + 18

	ui.Column(c.Key("content-pane")).Fill().MinWidth(0).Background(t.Background).Children(func() {
		ui.Row(c).Height(barH).Shrink(0).AlignItems(ui.Center).
			Padding(0, rightPad, 0, leftPad).Gap(10).DragWindow().Children(func() {
			if showToggle {
				a.renderSidebarToggle(c)
			}

			if a.activeTab == "home" {
				ui.Column(c).Gap(2).Shrink(0).Children(func() {
					ui.Text(c, cfg.name).FontSize(12).Bold().SingleLine()
					ui.Text(c, fmt.Sprintf("共%d个频道", cfg.count)).
						FontSize(12).TextColor(t.TextMuted).SingleLine()
				})
				ui.Spacer(c)
				a.renderToolbarControls(c)
			} else {
				ui.Text(c, tab.title).FontSize(15).Bold().SingleLine()
				ui.Spacer(c)
			}
		})
		ui.Divider(c)

		ui.Scroll(c.Key("content-scroll-" + a.activeTab)).Grow(1).Children(func() {
			a.renderTabBody(c)
		})
	})
}

func (a *app) renderToolbarControls(c *ui.Context) {
	t := c.Theme()

	sel := ui.SelectBase(c.Key("filter-select"), &a.selectedFilter)
	sel.Trigger.Height(30).Padding(0, 10).Radius(7).Gap(7).AlignItems(ui.Center).
		Background(t.Background).Border(1, t.Border).Label("筛选分类").Children(func() {
		ui.Icon(c, iconTrayBox).Size(15, 15).TextColor(t.TextMuted)
		ui.Text(c, a.selectedFilter).FontSize(12).SingleLine()
		ui.Icon(c, iconChevronDown).Size(12, 12).TextColor(t.TextMuted)
	})
	sel.Popup(func(panel ui.Element) {
		panel.Margin(4, 0, 0, 0).Padding(4).Radius(9).MinWidth(120).
			Background(t.Background).Border(1, t.Border).
			Shadow(0, 8, 24, 0, ui.RGBA(0, 0, 0, 0.14))
		for _, opt := range filterOptions {
			item := sel.Item(opt).Padding(6, 10).Radius(6).AlignItems(ui.Center)
			if item.Highlighted() {
				item.Background(t.Accent).TextColor(t.AccentText)
			}
			item.Children(func() {
				ui.Text(c, opt).FontSize(12).SingleLine()
			})
		}
	})

	refresh := ui.ButtonBase(c.Key("toolbar-refresh")).
		Size(30, 30).Radius(7).Center().
		TextColor(t.TextMuted).Label("刷新").Tooltip("刷新")
	if refresh.Hovered() {
		refresh.Background(t.SurfaceHover)
	}
	refresh.Children(func() {
		ui.Icon(c, iconRefresh).Size(16, 16)
	})

	ui.SearchField(c.Key("toolbar-search"), &a.searchQuery).Placeholder("搜索").Label("搜索").Width(190)
}

func main() {
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}

	a := newApp()
	wm := &windowManager{app: a}
	a.onCollapsedChange = wm.syncSidebarMenu
	wm.setupMenu()

	mygo.App.OnSecondInstance(func(_ []string, _ string) {
		wm.openMainWindow()
	})
	mygo.App.OnWindowAllClosed(func() {
		if runtime.GOOS != "darwin" {
			mygo.App.Quit()
		}
	})
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			wm.openMainWindow()
		}
	})
	mygo.App.WhenReady(func() {
		wm.openMainWindow()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
