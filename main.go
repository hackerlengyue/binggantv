package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/parser/m3u"
	"kankan/internal/source"
	"kankan/internal/store"
)

type app struct {
	store      *store.Store
	httpClient *http.Client

	activeTab           string
	activeConfigID      string
	selectedFilter      string
	searchQuery         string
	configs             []*model.Config
	favorites           []model.Favorite
	favoriteKeys        map[string]bool
	sidebarWidth        float32
	defaultSidebarWidth float32
	sidebarSized        bool
	collapsed           bool
	onCollapsedChange   func(bool)

	dispatchMu sync.RWMutex
	dispatchFn func(func())
	mainWinFn  func() *mygo.Window

	// Async task feedback.
	busyMessage string
	noticeText  string
	noticeError bool

	// Add-config modal state (1-5).
	addModalOpen     bool
	addTabIndex      int // 0=remote, 1=local/blank, 2=merge, 3=xtream, 4=stalker
	formTitle        string
	formURL          string
	formHeaders      string
	formPasteText    string
	formUsername     string
	formPassword     string
	formMAC          string
	mergeSelectedIDs []string
	formError        string

	// Add-channel modal state (single / batch).
	channelModalOpen    bool
	channelModalCfgID   string
	channelModalTab     int // 0=single, 1=batch
	chFormURL           string
	chFormName          string
	chFormGroup         string
	chFormTvgID         string
	chFormLogo          string
	chFormBatchText     string
	channelFormError    string

	// LAN upload modal state.
	lanModalOpen bool
	lanServer    *source.LANUploadServer
	lanURL       string
	lanStatus    string
	lanError     string
}

func defaultDemoConfigs() ([]*model.Config, []model.Favorite) {
	categories := []string{"分类一", "分类二", "分类三"}
	const total = 48
	cards := make([]model.Channel, total)
	favs := make([]model.Favorite, 0, 16)
	for i := range cards {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("示例项目 %d", i+1),
			model.KeyURL:        fmt.Sprintf("http://[2409:8087::%d]/live/%d.m3u8", i+1, i+1),
			model.KeyGroupTitle: categories[i%len(categories)],
			model.KeyTvgID:      fmt.Sprintf("item-%d", i+1),
			model.KeyChannelKey: fmt.Sprintf("item-%d", i+1),
		}
		cards[i] = ch
		if i < 16 {
			favs = append(favs, model.Favorite{
				Key:     ch.Key(),
				Channel: ch.Clone(),
				Seq:     i,
			})
		}
	}

	cfg1 := &model.Config{
		ID:           "cfg-1",
		Title:        "示例配置 A",
		Type:         model.ConfigTypeRemote,
		RemoteURL:    "https://example.com/a.m3u",
		Channels:     cards,
		CategoryList: categories,
		ChannelCount: 120,
	}
	cfg2 := &model.Config{
		ID:           "cfg-2",
		Title:        "示例配置 B",
		Type:         model.ConfigTypeLocal,
		Channels:     cards,
		CategoryList: categories,
		ChannelCount: 48,
	}
	cfg3 := &model.Config{
		ID:           "cfg-3",
		Title:        "默认配置",
		Type:         model.ConfigTypeRemote,
		RemoteURL:    "https://example.com/default.m3u",
		Channels:     cards,
		CategoryList: categories,
		ChannelCount: 48,
		Selected:     true,
	}
	return []*model.Config{cfg1, cfg2, cfg3}, favs
}

// newApp builds an in-memory demo app (used by UI layout/interaction unit tests).
func newApp() *app {
	defaultSide := initialSidebarWidth(fallbackWindowWidth)
	configs, favs := defaultDemoConfigs()
	a := &app{
		httpClient:          source.DefaultHTTPClient(0),
		activeTab:           "home",
		activeConfigID:      "cfg-3",
		selectedFilter:      model.FilterAllChannels,
		configs:             configs,
		favorites:           favs,
		favoriteKeys:        make(map[string]bool, len(favs)),
		sidebarWidth:        defaultSide,
		defaultSidebarWidth: defaultSide,
	}
	a.rebuildFavoriteIndex()
	return a
}

// newAppWithStore initializes the production app backed by SQLite persistence.
func newAppWithStore(st *store.Store) *app {
	defaultSide := initialSidebarWidth(fallbackWindowWidth)
	a := &app{
		store:               st,
		httpClient:          source.DefaultHTTPClient(0),
		activeTab:           "home",
		selectedFilter:      model.FilterAllChannels,
		favoriteKeys:        make(map[string]bool),
		sidebarWidth:        defaultSide,
		defaultSidebarWidth: defaultSide,
	}
	a.reloadFromStore()
	return a
}

func (a *app) setDispatcher(fn func(func()), winFn func() *mygo.Window) {
	a.dispatchMu.Lock()
	a.dispatchFn = fn
	a.mainWinFn = winFn
	a.dispatchMu.Unlock()
}

func (a *app) dispatch(fn func()) {
	a.dispatchMu.RLock()
	d := a.dispatchFn
	a.dispatchMu.RUnlock()
	if d != nil {
		d(fn)
		return
	}
	fn()
}

func (a *app) mainWindow() *mygo.Window {
	a.dispatchMu.RLock()
	fn := a.mainWinFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return nil
}

func (a *app) reloadFromStore() {
	if a.store == nil {
		return
	}
	if cfgs, err := a.store.ListConfigs(); err == nil {
		a.configs = cfgs
	}
	if favs, err := a.store.ListFavorites(); err == nil {
		a.favorites = favs
	}
	a.rebuildFavoriteIndex()

	// Ensure activeConfigID points to an existing non-archived config if available.
	if a.findConfigByID(a.activeConfigID) == nil {
		a.activeConfigID = ""
		for _, c := range a.configs {
			if c.Selected && !c.Archive {
				a.activeConfigID = c.ID
				break
			}
		}
		if a.activeConfigID == "" {
			for _, c := range a.configs {
				if !c.Archive {
					a.activeConfigID = c.ID
					break
				}
			}
		}
	}
}

func (a *app) rebuildFavoriteIndex() {
	idx := make(map[string]bool, len(a.favorites))
	for _, f := range a.favorites {
		idx[f.Key] = true
	}
	a.favoriteKeys = idx
}

func (a *app) findConfigByID(id string) *model.Config {
	for _, cfg := range a.configs {
		if cfg.ID == id {
			return cfg
		}
	}
	return nil
}

func (a *app) activeConfig() *model.Config {
	if cfg := a.findConfigByID(a.activeConfigID); cfg != nil {
		return cfg
	}
	for _, cfg := range a.configs {
		if !cfg.Archive {
			return cfg
		}
	}
	if len(a.configs) > 0 {
		return a.configs[0]
	}
	return nil
}

func (a *app) selectConfig(id string) {
	a.activeConfigID = id
	a.selectedFilter = model.FilterAllChannels
	for _, cfg := range a.configs {
		cfg.Selected = cfg.ID == id
	}
	if a.store != nil {
		_ = a.store.SelectConfig(id)
	}
}

func (a *app) saveAndActivateConfig(cfg *model.Config, activate bool) error {
	if cfg.ID == "" {
		cfg.ID = store.NewID("cfg")
	}
	cfg.Seq = len(a.configs)
	cfg.NormalizeDefaults()
	if activate {
		cfg.Selected = true
	}
	if a.store != nil {
		if err := a.store.SaveConfig(cfg); err != nil {
			return err
		}
		if activate {
			_ = a.store.SelectConfig(cfg.ID)
		}
		a.reloadFromStore()
		if activate {
			a.activeConfigID = cfg.ID
			a.selectedFilter = model.FilterAllChannels
		}
		return nil
	}

	if existing := a.findConfigByID(cfg.ID); existing != nil {
		*existing = *cfg
	} else {
		a.configs = append(a.configs, cfg)
	}
	if activate {
		a.selectConfig(cfg.ID)
	}
	return nil
}

func (a *app) deleteConfig(id string) {
	if a.store != nil {
		_ = a.store.DeleteConfig(id)
		a.reloadFromStore()
	} else {
		a.configs = slices.DeleteFunc(a.configs, func(c *model.Config) bool { return c.ID == id })
		if a.activeConfigID == id {
			a.activeConfigID = ""
			if len(a.configs) > 0 {
				a.activeConfigID = a.configs[0].ID
			}
		}
	}
	a.selectedFilter = model.FilterAllChannels
	a.setNotice("已删除配置", false)
}

func (a *app) toggleArchiveConfig(cfg *model.Config) {
	cfg.Archive = !cfg.Archive
	if a.store != nil {
		_ = a.store.SaveConfig(cfg)
		a.reloadFromStore()
	}
	if cfg.Archive {
		a.setNotice("已归档「"+cfg.DisplayTitle()+"」", false)
	} else {
		a.setNotice("已移出归档「"+cfg.DisplayTitle()+"」", false)
	}
}

func (a *app) toggleFavorite(ch model.Channel) {
	cp := ch.Clone()
	cp.EnsureKey()
	key := cp.Key()
	if a.store != nil {
		if _, err := a.store.ToggleFavorite(cp); err == nil {
			a.reloadFromStore()
		}
		return
	}
	if a.favoriteKeys[key] {
		a.favorites = slices.DeleteFunc(a.favorites, func(f model.Favorite) bool { return f.Key == key })
	} else {
		a.favorites = append(a.favorites, model.Favorite{Key: key, Channel: cp})
	}
	a.rebuildFavoriteIndex()
}

func (a *app) filterOptionsForActive() []string {
	opts := []string{model.FilterAllChannels}
	cfg := a.activeConfig()
	if cfg == nil {
		return opts
	}
	banned := make(map[string]bool, len(cfg.BanCategoryList))
	for _, b := range cfg.BanCategoryList {
		banned[b] = true
	}
	for _, cat := range cfg.CategoryList {
		if !banned[cat] {
			opts = append(opts, cat)
		}
	}
	return opts
}

func (a *app) setNotice(msg string, isErr bool) {
	a.noticeText = msg
	a.noticeError = isErr
}

func (a *app) refreshConfigAsync(cfg *model.Config) {
	if cfg == nil {
		return
	}
	if a.busyMessage != "" {
		return
	}
	targetID := cfg.ID
	targetTitle := cfg.DisplayTitle()
	// Snapshot configs for merge refresh off UI thread.
	cfgCopy := *cfg
	allCopy := make([]*model.Config, len(a.configs))
	for i, c := range a.configs {
		cp := *c
		allCopy[i] = &cp
	}

	a.busyMessage = "正在刷新「" + targetTitle + "」..."
	a.noticeText = ""

	go func() {
		err := source.RefreshConfig(context.Background(), a.httpClient, &cfgCopy, allCopy)
		a.dispatch(func() {
			a.busyMessage = ""
			if err != nil {
				if cur := a.findConfigByID(targetID); cur != nil {
					cur.Invalid = true
					if a.store != nil {
						_ = a.store.SaveConfig(cur)
					}
				}
				a.setNotice("刷新失败："+err.Error(), true)
				return
			}
			_ = a.saveAndActivateConfig(&cfgCopy, false)
			a.setNotice(fmt.Sprintf("已刷新「%s」，共 %d 个频道", cfgCopy.DisplayTitle(), cfgCopy.ChannelCount), false)
		})
	}()
}

func (a *app) importLocalFileDialogAsync() {
	win := a.mainWindow()
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: win,
			Title:  "选择直播源文件",
			Filters: []mygo.FileFilter{
				{Name: "直播源列表", Extensions: []string{"m3u", "m3u8", "txt"}},
			},
		})
		if err != nil || len(paths) == 0 {
			return
		}
		cfg, importErr := source.ImportLocalFile(paths[0], "")
		a.dispatch(func() {
			if importErr != nil {
				a.setNotice("导入本地文件失败："+importErr.Error(), true)
				return
			}
			if err := a.saveAndActivateConfig(cfg, true); err != nil {
				a.setNotice("保存失败："+err.Error(), true)
				return
			}
			a.addModalOpen = false
			a.setNotice(fmt.Sprintf("已导入本地配置「%s」（%d 个频道）", cfg.DisplayTitle(), cfg.ChannelCount), false)
		})
	}()
}

func (a *app) exportConfigM3UAsync(cfg *model.Config) {
	if cfg == nil {
		return
	}
	res := &model.PlaylistResult{
		Channels:      cfg.Channels,
		Categories:    cfg.CategoryList,
		URLTvgs:       cfg.URLTvgs,
		Catchup:       cfg.Catchup,
		CatchupSource: cfg.CatchupSource,
	}
	content := m3u.ExportM3U(res)
	defaultName := cfg.DisplayTitle() + ".m3u"
	win := a.mainWindow()

	go func() {
		outPath, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       "导出 M3U 播放列表",
			DefaultPath: defaultName,
			Filters: []mygo.FileFilter{
				{Name: "M3U 播放列表", Extensions: []string{"m3u"}},
			},
		})
		if err != nil || strings.TrimSpace(outPath) == "" {
			return
		}
		writeErr := os.WriteFile(outPath, []byte(content), 0o644)
		a.dispatch(func() {
			if writeErr != nil {
				a.setNotice("导出失败："+writeErr.Error(), true)
				return
			}
			a.setNotice("已导出到 "+outPath, false)
		})
	}()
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

	a.renderModals(c)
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

			ui.Row(c).AlignItems(ui.Center).Margin(18, 4, 6, 8).Children(func() {
				ui.Text(c, "我的配置").FontSize(11).Bold().TextColor(t.TextMuted).Grow(1)
				addBtn := ui.ButtonBase(c.Key("sidebar-add-cfg")).
					Size(20, 20).Radius(5).Center().
					TextColor(t.TextMuted).Label("添加配置").Tooltip("添加配置")
				if addBtn.Hovered() {
					addBtn.Background(t.SurfaceHover)
				}
				addBtn.Children(func() {
					ui.Text(c, "+").FontSize(14).Bold()
				})
				if addBtn.Clicked() {
					a.openAddConfigModal(0)
				}
			})

			ui.Column(c).Gap(2).Children(func() {
				hasVisible := false
				for _, cfg := range a.configs {
					if cfg.Archive {
						continue
					}
					hasVisible = true
					a.renderConfigRow(c, cfg)
				}
				if !hasVisible {
					ui.Text(c, "暂无配置，点右上角 + 添加").FontSize(11).TextColor(t.TextMuted).Margin(4, 8)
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

func (a *app) renderConfigRow(c *ui.Context, cfg *model.Config) {
	t := c.Theme()
	active := a.activeConfigID == cfg.ID

	row := ui.ButtonBase(c.Key("cfg-" + cfg.ID)).
		FillWidth().Padding(6, 8).Radius(8).
		Justify(ui.Start).AlignItems(ui.Center).Gap(9).Label(cfg.DisplayTitle())
	if row.Hovered() {
		row.Background(t.SurfaceHover)
	}
	row.Children(func() {
		dotColor := t.TextMuted.Alpha(0.5)
		if cfg.Invalid {
			dotColor = ui.Hex("#f59e0b")
		} else if active {
			dotColor = ui.Hex("#ef4444")
		}
		ui.Box(c).Size(8, 8).Radius(999).Shrink(0).Background(dotColor)
		ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
			ui.Text(c, cfg.DisplayTitle()).FontSize(12).Bold().SingleLine()
			ui.Text(c, fmt.Sprintf("共 %d 个频道", cfg.ChannelCount)).
				FontSize(10).TextColor(t.TextMuted).SingleLine()
		})
		if active {
			ui.Icon(c, iconCheckBadge).Size(15, 15).Shrink(0).TextColor(ui.Hex("#22c55e"))
		}
	})
	if row.Clicked() {
		a.selectConfig(cfg.ID)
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
				if cfg != nil {
					ui.Column(c).Gap(2).Shrink(0).Children(func() {
						ui.Text(c, cfg.DisplayTitle()).FontSize(12).Bold().SingleLine()
						ui.Text(c, fmt.Sprintf("共%d个频道", cfg.ChannelCount)).
							FontSize(12).TextColor(t.TextMuted).SingleLine()
					})
				} else {
					ui.Text(c, "未选择配置").FontSize(13).Bold().SingleLine()
				}
				ui.Spacer(c)
				a.renderToolbarControls(c)
			} else {
				ui.Text(c, tab.title).FontSize(15).Bold().SingleLine()
				ui.Spacer(c)
			}
		})
		ui.Divider(c)

		if a.busyMessage != "" || a.noticeText != "" {
			a.renderStatusBanner(c)
		}

		ui.Scroll(c.Key("content-scroll-" + a.activeTab)).Grow(1).Children(func() {
			a.renderTabBody(c)
		})
	})
}

func (a *app) renderStatusBanner(c *ui.Context) {
	t := c.Theme()
	msg := a.busyMessage
	bg := t.Surface
	fg := t.Text
	if msg == "" {
		msg = a.noticeText
		if a.noticeError {
			bg = ui.Hex("#ef4444").Alpha(0.14)
			fg = ui.Hex("#dc2626")
		} else {
			bg = ui.Hex("#22c55e").Alpha(0.14)
			fg = ui.Hex("#15803d")
		}
	}
	ui.Row(c.Key("status-banner")).Padding(7, 18).AlignItems(ui.Center).Gap(10).Background(bg).Children(func() {
		ui.Text(c, msg).FontSize(12).TextColor(fg).Grow(1)
		if a.busyMessage == "" {
			if ui.Button(c.Key("dismiss-banner"), "关闭").Clicked() {
				a.noticeText = ""
			}
		}
	})
	ui.Divider(c)
}

func (a *app) renderToolbarControls(c *ui.Context) {
	t := c.Theme()
	opts := a.filterOptionsForActive()
	if !slices.Contains(opts, a.selectedFilter) {
		a.selectedFilter = model.FilterAllChannels
	}

	sel := ui.SelectBase(c.Key("filter-select"), &a.selectedFilter)
	sel.Trigger.Height(30).Padding(0, 10).Radius(7).Gap(7).AlignItems(ui.Center).
		Background(t.Background).Border(1, t.Border).Label("筛选分类").Children(func() {
		ui.Icon(c, iconTrayBox).Size(15, 15).TextColor(t.TextMuted)
		ui.Text(c, a.selectedFilter).FontSize(12).SingleLine()
		ui.Icon(c, iconChevronDown).Size(12, 12).TextColor(t.TextMuted)
	})
	sel.Popup(func(panel ui.Element) {
		panel.Margin(4, 0, 0, 0).Padding(4).Radius(9).MinWidth(130).
			Background(t.Background).Border(1, t.Border).
			Shadow(0, 8, 24, 0, ui.RGBA(0, 0, 0, 0.14))
		for _, opt := range opts {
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
		TextColor(t.TextMuted).Label("刷新").Tooltip("刷新当前配置").
		Disabled(a.busyMessage != "" || a.activeConfig() == nil)
	if refresh.Hovered() {
		refresh.Background(t.SurfaceHover)
	}
	refresh.Children(func() {
		ui.Icon(c, iconRefresh).Size(16, 16)
	})
	if refresh.Clicked() {
		a.refreshConfigAsync(a.activeConfig())
	}

	ui.SearchField(c.Key("toolbar-search"), &a.searchQuery).Placeholder("搜索").Label("搜索").Width(190)
}

func main() {
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}

	dbPath, err := store.DefaultDBPath()
	if err != nil {
		log.Fatalf("resolve db path: %v", err)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	a := newAppWithStore(st)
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
	a.stopLANUploadServer()
}
