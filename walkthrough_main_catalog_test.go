package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/source"
)

// walkthroughCaptureMain mounts the Main window while capturing its window
// signals, so a test can drive the live locale and appearance projections
// directly instead of relying on the host OS locale.
func walkthroughCaptureMain(t *testing.T, a *app, width, height float32) (*ui.Tester, **windowSignals) {
	t.Helper()
	var win *windowSignals
	tt := newUITester(t, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			win = w
			a.mountMain(w)
		})()
	}, width, height)
	tt.Frame()
	holder := &win
	return tt, holder
}

func walkthroughCount(texts []string, want string) int {
	n := 0
	for _, text := range texts {
		if text == want {
			n++
		}
	}
	return n
}

// TestWalkthroughHomeChannelCardsRouteThroughAppliedConfig covers the Home
// channels collection being mounted with the applied config's ID: playing a
// card must bind the player to that config, not to "".
func TestWalkthroughHomeChannelCardsRouteThroughAppliedConfig(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	playerOpened := 0
	a.setWindowHooks(windowHooks{openPlayer: func() { playerOpened++ }})
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	if err := tt.Click("播放 示例项目 1"); err != nil {
		t.Fatalf("click Home channel card: %v", err)
	}
	if playerOpened != 1 {
		t.Fatalf("player opened %d times, want 1", playerOpened)
	}
	if a.player.configID != a.activeConfigID || a.player.configID == "" {
		t.Fatalf("player config = %q, want applied config %q", a.player.configID, a.activeConfigID)
	}
}

// TestWalkthroughHomeToolbarSwitchesMediaModes covers the Home toolbar being
// keyed on the media mode: the live-only sort/filter control must follow a
// Live <-> VOD switch in place, while typing in the toolbar search keeps focus.
func TestWalkthroughHomeToolbarSwitchesMediaModes(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	cfg := a.activeConfig()
	if cfg == nil {
		t.Fatal("demo app has no active config")
	}
	cfg.Type = model.ConfigTypeXtream
	entry := a.vodCacheEntryFor(cfg)
	entry.loaded = true
	entry.gen++
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	if !tt.HasText("排序与筛选") {
		t.Fatal("Live mode toolbar lost the sort/filter control")
	}
	// Typing in the main search publishes changeCatalog on every keystroke; the
	// toolbar must not remount and steal the caret.
	if err := tt.Click("搜索频道"); err != nil {
		t.Fatalf("focus Home search: %v", err)
	}
	tt.Type("示例")
	tt.Frame()
	if !tt.Focused("搜索频道") {
		t.Fatal("typing in the Home search remounted the toolbar and lost focus")
	}
	a.searchQuery = ""
	a.publishUI(changeCatalog)
	tt.Frame()

	a.setHomeMediaMode(cfg, homeModeVOD)
	tt.Frame()
	if tt.HasText("排序与筛选") {
		t.Fatal("VOD mode still shows the live-only sort/filter control")
	}
	if !tt.HasText("当前配置暂无点播内容") {
		t.Fatalf("VOD mode did not mount the VOD catalog: %q", tt.Texts())
	}

	a.setHomeMediaMode(cfg, homeModeLive)
	tt.Frame()
	if !tt.HasText("排序与筛选") {
		t.Fatal("returning to Live mode did not restore the sort/filter control")
	}
}

// TestWalkthroughHomeCategoryPopoverFiltersWhileTyping covers the category
// popover's option list filtering as the query is typed, and its trigger label
// following the chosen filter without a remount.
func TestWalkthroughHomeCategoryPopoverFiltersWhileTyping(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	cfg := a.activeConfig()
	cfg.CategoryList = append(cfg.CategoryList, "空分类")
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	if err := tt.Click("频道分类筛选"); err != nil {
		t.Fatalf("open category popover: %v", err)
	}
	if !tt.HasText("分类：空分类") {
		t.Fatalf("popover does not list the empty category: %q", tt.Texts())
	}
	tt.Type("空分")
	tt.Frame()
	if !tt.HasText("分类：空分类") || tt.HasText("分类：分类一") {
		t.Fatalf("typing did not filter the popover option list: %q", tt.Texts())
	}
	if !tt.Focused("搜索分类") {
		t.Fatal("typing in the popover search lost its focus")
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.selectedFilter != "空分类" {
		t.Fatalf("submitting the filtered option did not apply the filter: %q", a.selectedFilter)
	}
	// Only the trigger can show the filter name now: the list is empty and its
	// empty state does not repeat it.
	if !tt.HasExactText("空分类") {
		t.Fatalf("popover trigger label stayed stale after selecting a filter: %q", tt.Texts())
	}
}

// walkthroughFavoriteGroups builds favorites spread over seven groups, enough
// to give the favorites popover its search field.
func walkthroughFavoriteGroups(a *app) {
	a.favorites = nil
	for i := 1; i <= 7; i++ {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("收藏 %d", i),
			model.KeyURL:        fmt.Sprintf("https://example.test/fav%d.m3u8", i),
			model.KeyGroupTitle: fmt.Sprintf("分组%d", i),
		}
		ch.EnsureKey()
		a.favorites = append(a.favorites, model.Favorite{Key: ch.Key(), Channel: ch, Seq: i})
	}
	a.rebuildFavoriteIndex()
}

// TestWalkthroughFavoritesGroupPopoverFiltersWhileTyping covers the favorites
// group popover filtering live as the query is typed, and its trigger label
// following the chosen group.
func TestWalkthroughFavoritesGroupPopoverFiltersWhileTyping(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	walkthroughFavoriteGroups(a)
	a.activeTab = "favorites"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	if err := tt.Click("收藏分组筛选"); err != nil {
		t.Fatalf("open favorites group popover: %v", err)
	}
	if !tt.Focused("搜索分组") {
		t.Fatal("favorites group search did not take focus on open")
	}
	tt.Type("分组3")
	tt.Frame()
	if !tt.HasText("分组：分组3") || tt.HasText("分组：分组2") {
		t.Fatalf("typing did not filter the favorites group options: %q", tt.Texts())
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.favGroupFilter != "分组3" {
		t.Fatalf("submitting the filtered group did not apply it: %q", a.favGroupFilter)
	}
	texts := tt.Texts()
	// The one matching card's badge plus the trigger label.
	if got := walkthroughCount(texts, "分组3"); got < 2 {
		t.Fatalf("favorites group trigger label stayed stale: %q", texts)
	}
}

// TestWalkthroughConfigsEditModeSelectionIsReactive covers the Configs edit
// toolbar: selecting rows must enable and re-count "删除所选" in place, and
// "全选"/"取消全选" must follow the selection.
func TestWalkthroughConfigsEditModeSelectionIsReactive(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.activeTab = "configs"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)

	if err := tt.Click("编辑"); err != nil {
		t.Fatalf("enter configs edit mode: %v", err)
	}
	tt.Frame()
	if !a.configsEditMode || !tt.HasText("全选") {
		t.Fatalf("edit toolbar did not mount: %q", tt.Texts())
	}
	if err := tt.Click("勾选 示例配置 A"); err != nil {
		t.Fatalf("check the first config row: %v", err)
	}
	tt.Frame()
	if !a.configsEditSelected["cfg-1"] {
		t.Fatalf("checkbox did not select cfg-1: %+v", a.configsEditSelected)
	}
	if !tt.HasText("删除所选 (1)") {
		t.Fatalf("delete label did not follow the selection: %q", tt.Texts())
	}
	if err := tt.Click("全选"); err != nil {
		t.Fatalf("select all: %v", err)
	}
	tt.Frame()
	if len(a.configsEditSelected) != 3 {
		t.Fatalf("select all selected %d configs, want 3", len(a.configsEditSelected))
	}
	if !tt.HasText("取消全选") || !tt.HasText("删除所选 (3)") {
		t.Fatalf("select-all labels did not follow the selection: %q", tt.Texts())
	}
	if err := tt.Click("删除所选 (3)"); err != nil {
		t.Fatalf("open batch delete: %v", err)
	}
	tt.Frame()
	if !a.configsBatchDeleteOpen || !tt.HasText("删除选中配置？") {
		t.Fatalf("batch delete confirmation did not open: %q", tt.Texts())
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("cancel batch delete: %v", err)
	}
	tt.Frame()
	if err := tt.Click("取消全选"); err != nil {
		t.Fatalf("clear the selection: %v", err)
	}
	tt.Frame()
	if len(a.configsEditSelected) != 0 {
		t.Fatalf("cancel select all left %d selected", len(a.configsEditSelected))
	}
	if !tt.HasText("全选") || tt.HasText("删除所选 (3)") {
		t.Fatalf("toolbar did not return to its empty-selection labels: %q", tt.Texts())
	}
}

// TestWalkthroughCategoryManagerOpensAndKeepsSearchFocus covers the category
// manager opening from a direct model call (it publishes changeModal), its
// search field surviving typed input, and the first Escape cancelling only the
// inline rename instead of dismissing the modal.
func TestWalkthroughCategoryManagerOpensAndKeepsSearchFocus(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	cfg := a.findConfigByID("cfg-2")
	if cfg == nil {
		t.Fatal("demo app has no cfg-2")
	}
	a.openCategoryManageModal(cfg)
	tt.Frame()
	if !tt.HasText("频道分类") {
		t.Fatalf("category manager did not open from openCategoryManageModal: %q", tt.Texts())
	}
	if err := tt.Focus("搜索分类"); err != nil {
		t.Fatalf("focus category search: %v", err)
	}
	tt.Type("分类")
	tt.Frame()
	if !tt.Focused("搜索分类") {
		t.Fatal("typing in the category search remounted the input and lost focus")
	}
	// Start an inline rename, then Escape once: the inline draft must cancel and
	// the manager must stay open.
	if err := tt.Click("重命名分类"); err != nil {
		t.Fatalf("start inline rename: %v", err)
	}
	tt.Frame()
	if a.catRenameOrig == "" {
		t.Fatal("inline rename did not start")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !a.catModalOpen {
		t.Fatal("first Escape dismissed the category manager instead of cancelling the rename")
	}
	if a.catRenameOrig != "" || a.catRenameNew != "" {
		t.Fatalf("first Escape did not cancel the inline rename: orig=%q new=%q", a.catRenameOrig, a.catRenameNew)
	}
	// Click a row's trash icon to open inline delete confirmation, then press
	// Escape: even if focus leaves the row, the first Escape must cancel only
	// the inline confirmation and keep the Category Manager open.
	if err := tt.Click("删除分类"); err != nil {
		t.Fatalf("start inline delete confirm: %v", err)
	}
	tt.Frame()
	if !tt.HasText("确认删除") {
		t.Fatalf("inline delete confirmation did not appear: %q", tt.Texts())
	}
	// Click non-focusable modal heading so e.focused == 0, exercising the
	// OverlayShortcut fallback as well.
	if err := tt.Click("频道分类"); err != nil {
		t.Fatalf("click modal title: %v", err)
	}
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if !a.catModalOpen {
		t.Fatal("Escape during inline delete confirmation dismissed the category manager")
	}
	if tt.HasText("确认删除") {
		t.Fatalf("Escape did not cancel inline delete confirmation: %q", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.catModalOpen {
		t.Fatal("second Escape did not dismiss the category manager")
	}
}

// TestWalkthroughCategoryRenameGenerationKeepsLaterDraft covers the delayed
// rename completion: a slow rename submitted for one row must not clear the
// rename draft opened for another row while it was in flight.
func TestWalkthroughCategoryRenameGenerationKeepsLaterDraft(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	pending := make(chan func(), 32)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { pending <- fn }})
	cfg := &model.Config{
		ID:           "cfg-race",
		Title:        "竞态配置",
		Type:         model.ConfigTypeLocal,
		CategoryList: []string{"甲组", "乙组", "丙组"},
		Channels: []model.Channel{
			{model.KeyName: "一", model.KeyURL: "https://example.test/1.m3u8", model.KeyGroupTitle: "甲组"},
			{model.KeyName: "二", model.KeyURL: "https://example.test/2.m3u8", model.KeyGroupTitle: "乙组"},
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	drain := func() {
		for {
			select {
			case <-pending:
			default:
				return
			}
		}
	}
	drain()
	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountCategoryManageModal), 900, 700)
	a.openCategoryManageModal(cfg)
	tt.Frame()
	if !tt.HasText("频道分类") {
		t.Fatalf("category manager did not open: %q", tt.Texts())
	}

	// Rename the first row to a new name and submit; its completion is held.
	if err := tt.Click("重命名分类"); err != nil {
		t.Fatalf("start rename on the first row: %v", err)
	}
	tt.Frame()
	if a.catRenameOrig != "甲组" {
		t.Fatalf("first rename bound to %q, want 甲组", a.catRenameOrig)
	}
	tt.Type("改")
	tt.Frame()
	if err := tt.Click("保存"); err != nil {
		t.Fatalf("submit the first rename: %v", err)
	}
	var complete func()
	deadline := time.Now().Add(5 * time.Second)
	for complete == nil {
		select {
		case fn := <-pending:
			complete = fn
		default:
			if time.Now().After(deadline) {
				t.Fatal("the submitted rename never dispatched its completion")
			}
			time.Sleep(time.Millisecond)
		}
	}

	// Open a rename on the second row while the first completion is pending.
	if err := tt.Click("重命名分类"); err != nil {
		t.Fatalf("start rename on the second row: %v", err)
	}
	tt.Frame()
	if a.catRenameOrig != "乙组" {
		t.Fatalf("second rename bound to %q, want 乙组", a.catRenameOrig)
	}

	// The stale completion must not clear the second row's live draft.
	complete()
	tt.Frame()
	if a.catRenameOrig != "乙组" || a.catRenameNew != "乙组" {
		t.Fatalf("stale rename completion cleared the later draft: orig=%q new=%q", a.catRenameOrig, a.catRenameNew)
	}
	live := a.findConfigByID("cfg-race")
	if live == nil || !slices.Contains(live.CategoryList, "甲组改") {
		t.Fatalf("the submitted rename did not land: %+v", live)
	}
}

// TestWalkthroughMainSearchShortcutRebindsInPlace covers main.focus_search
// being registered only through bindMainShortcut: rebinding and unbinding the
// action must take effect without remounting the Main shell.
func TestWalkthroughMainSearchShortcutRebindsInPlace(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	original := a.shortcutReg().BindingFor("main.focus_search")
	rebound := ShortcutBinding{Mods: ui.Cmd | ui.Alt, Key: ui.KeyG}
	if !a.applyCapturedShortcut("main.focus_search", rebound) {
		t.Fatal("rebinding main.focus_search failed")
	}
	tt.Frame()
	tt.Key(original.Mods, original.Key)
	if tt.Focused("搜索频道") {
		t.Fatal("the old chord still focuses the search after rebinding")
	}
	tt.Key(rebound.Mods, rebound.Key)
	if !tt.Focused("搜索频道") {
		t.Fatal("the rebound chord does not focus the search")
	}
	a.unbindShortcutAction("main.focus_search")
	tt.Frame()
	tt.Key(0, ui.KeyEscape) // leave the field first
	tt.Key(rebound.Mods, rebound.Key)
	if tt.Focused("搜索频道") {
		t.Fatal("an unbound main.focus_search still registers its old chord")
	}
}

// TestWalkthroughThemeKeepsSearchFocusAndResolvedLocaleRemounts covers the Main
// shell key: a theme-only change must re-theme in place (keeping the search
// box's caret), while a resolved-language change remounts the shell with the
// new language's labels.
func TestWalkthroughThemeKeepsSearchFocusAndResolvedLocaleRemounts(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	tt, win := walkthroughCaptureMain(t, a, fallbackWindowWidth, fallbackWindowHeight)
	if err := tt.Focus("搜索频道"); err != nil {
		t.Fatalf("focus Home search: %v", err)
	}
	(*win).appearance.appearance.Set("深色")
	tt.Frame()
	if !tt.Focused("搜索频道") {
		t.Fatal("a theme-only change remounted the Main shell and lost the search focus")
	}
	// The resolved language alone drives the remount: the raw setting stays as
	// it is, as a FollowSystem OS locale flip would leave it.
	(*win).appearance.resolvedLang.Set(i18n.LangAr)
	tt.Frame()
	if !tt.HasText("القنوات") {
		t.Fatalf("resolved-language change did not relabel the Main shell: %q", tt.Texts())
	}
}

// TestWalkthroughGlobalSearchScopeSubtitleAndExpandMore covers the Global
// Search header's scope subtitle following a scope switch and the "展开更多"
// button actually widening the strip past its first page.
func TestWalkthroughGlobalSearchScopeSubtitleAndExpandMore(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.activeTab = "search"
	a.globalSearchQuery = "示例项目"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()

	if !tt.HasText("在您添加的所有配置中搜索频道") {
		t.Fatalf("All Configs subtitle missing: %q", tt.Texts())
	}
	// The scope switcher is a native menu button, so its items are chosen
	// through the host menu model rather than as scene elements.
	if err := tt.Click("搜索范围"); err != nil {
		t.Fatalf("open the scope menu: %v", err)
	}
	if err := tt.ChooseMenuItem("当前配置"); err != nil {
		t.Fatalf("switch the search scope (menu %q): %v", tt.Menu(), err)
	}
	tt.Frame()
	if !tt.HasText("在当前配置中搜索频道") || tt.HasText("在您添加的所有配置中搜索频道") {
		t.Fatalf("scope subtitle did not follow the switch: %q", tt.Texts())
	}
	// Back to All Configs so the 48-hit strips below exist.
	if err := tt.Click("搜索范围"); err != nil {
		t.Fatalf("reopen the scope menu: %v", err)
	}
	if err := tt.ChooseMenuItem("全部配置"); err != nil {
		t.Fatalf("switch back to all configs (menu %q): %v", tt.Menu(), err)
	}
	tt.Frame()
	if !tt.HasText("展开更多 (+28)") {
		t.Fatalf("expected the first page of 20 hits with 28 more: %q", tt.Texts())
	}
	if err := tt.Click("展开更多 (+28)"); err != nil {
		t.Fatalf("expand the strip: %v", err)
	}
	tt.Frame()
	if !tt.HasText("展开更多 (+8)") {
		t.Fatalf("expanding did not raise the strip limit: %q", tt.Texts())
	}
	expanded := false
	for _, limit := range a.searchStripLimit {
		if limit == 40 {
			expanded = true
			break
		}
	}
	if !expanded {
		t.Fatalf("expand did not record a 40-hit limit: %+v", a.searchStripLimit)
	}
	if err := tt.Click("展开更多 (+8)"); err != nil {
		t.Fatalf("expand the strip again: %v", err)
	}
	tt.Frame()
	if tt.HasText("展开更多 (+8)") {
		t.Fatal("the expanded strip still advertises more hits")
	}
}

// TestWalkthroughSidebarAndConfigsRowsFollowInPlaceEdits covers value-typed
// projections: editing a config in place and publishing must update the
// sidebar title/count and the Configs row without remounting the window.
func TestWalkthroughSidebarAndConfigsRowsFollowInPlaceEdits(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.activeTab = "configs"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	cfg := a.findConfigByID("cfg-1")
	if cfg == nil {
		t.Fatal("demo app has no cfg-1")
	}
	if !tt.HasText("示例配置 A") {
		t.Fatalf("config row did not mount: %q", tt.Texts())
	}
	cfg.Title = "改后的配置"
	cfg.ChannelCount = 777
	a.bumpConfigRev(cfg.ID)
	a.publishUI(changeCatalog)
	tt.Frame()
	if !tt.HasText("改后的配置") || tt.HasText("示例配置 A") {
		t.Fatalf("in-place title edit did not reach the sidebar and Configs row: %q", tt.Texts())
	}
	if !tt.HasText("777") {
		t.Fatal("in-place channel-count edit did not reach the sidebar")
	}
	// Archiving hides the row from the sidebar but keeps it on the Configs page
	// (behind the archived filter), again without a remount.
	a.showArchivedConfigs = true
	cfg.Archive = true
	a.bumpConfigRev(cfg.ID)
	a.publishUI(changeCatalog)
	tt.Frame()
	if !tt.HasText("已归档") {
		t.Fatalf("archive toggle did not surface the archived tag: %q", tt.Texts())
	}
}

// TestWalkthroughVODSeriesLoadersPublishTransitions covers the loaders
// publishing their loading/error transitions instead of waiting for a network
// completion, and the Series picker localizing its fallback season and episode
// labels through the window's resolved language.
func TestWalkthroughVODSeriesLoadersPublishTransitions(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "invalid proxy address"
	rev := a.ensureRevisionSignal()
	cfg := &model.Config{ID: "cfg-loaders", Title: "加载配置", Type: model.ConfigTypeXtream}
	a.setConfigs([]*model.Config{cfg})
	item := source.SeriesItem{SeriesID: "series-1"}
	for _, load := range []func(){
		func() { a.ensureVODLoaded(cfg, true) },
		func() { a.ensureSeriesLoaded(cfg, true) },
		func() { a.ensureSeriesInfoLoaded(cfg, item, true) },
	} {
		before := rev.Peek()
		load()
		if after := rev.Peek(); after == before {
			t.Fatal("a loader transition did not publish changeCatalog")
		}
	}
	if vod := a.vodCacheEntryFor(cfg); !errors.Is(vod.err, errVODProxySetup) {
		t.Fatalf("VOD loader did not record the proxy error: %v", vod.err)
	}
	if series := a.seriesCacheEntryFor(cfg); !errors.Is(series.err, errVODProxySetup) {
		t.Fatalf("Series loader did not record the proxy error: %v", series.err)
	}

	// Localization: a season with no name falls back to the resolved language.
	a.settings.language = "简体中文"
	series := source.SeriesItem{SeriesID: "series-1"}
	info := a.seriesInfoCacheEntryFor(cfg, series.SeriesID)
	info.loaded = true
	info.info = &source.SeriesInfoResult{
		Series: series,
		Seasons: []source.SeriesSeason{{
			SeasonNumber: 1,
			Episodes:     []source.SeriesEpisode{{ID: "ep-1", EpisodeNum: 1, Channel: model.Channel{model.KeyURL: "https://example.test/ep1.m3u8"}}},
		}},
	}
	st := a.vodSeries()
	st.modalOpen = true
	st.modalCfgID = cfg.ID
	st.modalSeries = series
	var win *windowSignals
	tt := newUITester(t, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			win = w
			a.mountSeriesPickerModal(w)
		})()
	}, 900, 700)
	tt.Frame()
	if !tt.HasText(i18n.T("简体中文", "第 %d 季")) && !tt.HasText(fmt.Sprintf(i18n.T("简体中文", "第 %d 季"), 1)) {
		t.Fatalf("Series picker did not render its season label: %q", tt.Texts())
	}
	win.appearance.resolvedLang.Set(i18n.LangAr)
	tt.Frame()
	wantSeason := fmt.Sprintf(i18n.TForLang(i18n.LangAr, "第 %d 季"), 1)
	wantEpisode := fmt.Sprintf(i18n.TForLang(i18n.LangAr, "第 %d 集"), 1)
	if !tt.HasText(wantSeason) || !tt.HasText(wantEpisode) {
		t.Fatalf("Series picker did not follow the resolved locale: want %q / %q in %q", wantSeason, wantEpisode, tt.Texts())
	}
}

// TestWalkthroughMarqueeSelectionUsesTheWindowBatchSet covers a drag-box
// selecting Home cards: the touched cards land in the batch selection and the
// published state follows, without the old per-card publication storm.
func TestWalkthroughMarqueeSelectionUsesTheWindowBatchSet(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.batchSelectMode = true
	var win *windowSignals
	tt := newUITester(t, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			win = w
			a.mountMain(w)
		})()
	}, fallbackWindowWidth, fallbackWindowHeight)
	win.catalog.batchSelectMode.Set(true)
	tt.Frame()

	first, ok := tt.Find("播放 示例项目 1")
	if !ok {
		t.Fatalf("first card not found: %q", tt.Texts())
	}
	last, ok := tt.Find("播放 示例项目 4")
	if !ok {
		t.Fatalf("fourth card not found: %q", tt.Texts())
	}
	from := ui.Point{X: first.X + 4, Y: first.Y + 4}
	to := ui.Point{X: last.X + last.W - 4, Y: last.Y + last.H - 4}
	tt.Drag(from, to)
	tt.Frame()
	if len(a.batchSelected) < 2 {
		t.Fatalf("marquee drag selected %d cards, want at least 2 (selection=%v)", len(a.batchSelected), a.batchSelected)
	}
	if win.catalog.batchSelected.PeekLen() != len(a.batchSelected) {
		t.Fatalf("window batch set and model diverged: window=%d model=%d", win.catalog.batchSelected.PeekLen(), len(a.batchSelected))
	}
}

// TestWalkthroughAppearanceDispatchDoesNotPanic covers the Main root style
// living on theme-bound attributes: an appearance publication outside the
// window (as a background dispatch would run it) must not panic on
// ui.Current().
func TestWalkthroughAppearanceDispatchDoesNotPanic(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("appearance dispatch panicked: %v", r)
		}
	}()
	a.dispatchUI(changeAll, func() {
		a.settings.appearance = "深色"
		a.publishUI(changeAppearance)
	})
	tt.Frame()
	if !strings.Contains(strings.Join(tt.Texts(), " "), "频道") {
		t.Fatal("Main shell did not survive an appearance dispatch")
	}
}
