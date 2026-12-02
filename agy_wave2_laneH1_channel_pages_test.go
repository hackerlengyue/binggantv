package main

// Wave-2 Lane H1 regressions for the Channels page and the channel context menu:
// - deleting a category must publish the 未分类 group it reassigns channels to,
//   and renaming a channel-only group must publish the new name, so the toolbar
//   filter, the category manager and 全部禁用 can see those channels;
// - 刷新无预览频道 must not spend its bounded batch on banned, search-filtered
//   or URL-less channels, and must not unpause previews on a NoPreview config;
// - the channel menu's 刷新预览图 must not announce a preview refresh when
//   cfg.NoPreview (every Stalker config) or Settings suppresses thumbnails.

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/preview"
)

func agyWave2LaneH1TestApp(cfg *model.Config) *app {
	return &app{
		configs:        []*model.Config{cfg},
		activeConfigID: cfg.ID,
		settings: uiSettings{
			language:    "简体中文",
			showPreview: true,
		},
	}
}

func agyWave2LaneH1Channel(name, group, url string) model.Channel {
	return model.Channel{
		model.KeyEntryID:    name,
		model.KeyName:       name,
		model.KeyGroupTitle: group,
		model.KeyURL:        url,
	}
}

func TestAgyWave2LaneH1DeleteCategoryPublishesReassignedGroup(t *testing.T) {
	cfg := &model.Config{
		ID:           "h1-delete",
		Type:         model.ConfigTypeLocal,
		CategoryList: []string{"Sports", "News"},
		Channels: []model.Channel{
			agyWave2LaneH1Channel("Sports 1", "Sports", "https://media.example.test/sports.m3u8"),
			agyWave2LaneH1Channel("News 1", "News", "https://media.example.test/news.m3u8"),
		},
	}
	a := agyWave2LaneH1TestApp(cfg)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })

	if err := a.deleteCategoryInConfig(cfg, "Sports"); err != nil {
		t.Fatalf("delete category: %v", err)
	}
	if got := cfg.Channels[0].Group(); got != model.DefaultUncategorizedGroup {
		t.Fatalf("reassigned channel group = %q, want %q", got, model.DefaultUncategorizedGroup)
	}
	if slices.Contains(cfg.CategoryList, "Sports") {
		t.Fatalf("deleted category survived in CategoryList: %v", cfg.CategoryList)
	}
	if !slices.Contains(cfg.CategoryList, model.DefaultUncategorizedGroup) {
		t.Fatalf("%q missing from CategoryList: %v", model.DefaultUncategorizedGroup, cfg.CategoryList)
	}
	if got := a.toolbarFilterStatsFor(cfg).groupLabels[model.DefaultUncategorizedGroup]; got == "" {
		t.Fatalf("toolbar filter has no entry for %q", model.DefaultUncategorizedGroup)
	}

	a.setAllCategoriesBanned(cfg, true)
	if items := a.homeChannelsProjection(cfg).items; len(items) != 0 {
		t.Fatalf("全部禁用 left %d channels visible, want 0 (groups %v)", len(items), cfg.CategoryList)
	}
}

func TestAgyWave2LaneH1DeleteEmptyCategoryDoesNotInventUncategorized(t *testing.T) {
	cfg := &model.Config{
		ID:           "h1-empty",
		Type:         model.ConfigTypeLocal,
		CategoryList: []string{"Sports", "News"},
		Channels: []model.Channel{
			agyWave2LaneH1Channel("News 1", "News", "https://media.example.test/news.m3u8"),
		},
	}
	a := agyWave2LaneH1TestApp(cfg)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })

	if err := a.deleteCategoryInConfig(cfg, "Sports"); err != nil {
		t.Fatalf("delete empty category: %v", err)
	}
	if slices.Contains(cfg.CategoryList, model.DefaultUncategorizedGroup) {
		t.Fatalf("deleting an empty category invented %q: %v", model.DefaultUncategorizedGroup, cfg.CategoryList)
	}
	if !slices.Equal(cfg.CategoryList, []string{"News"}) {
		t.Fatalf("CategoryList = %v, want [News]", cfg.CategoryList)
	}
}

func TestAgyWave2LaneH1RenameChannelOnlyCategoryPublishesIt(t *testing.T) {
	cfg := &model.Config{
		ID:           "h1-rename",
		Type:         model.ConfigTypeLocal,
		CategoryList: []string{"News"},
		Channels: []model.Channel{
			agyWave2LaneH1Channel("Legacy 1", "Legacy", "https://media.example.test/legacy.m3u8"),
			agyWave2LaneH1Channel("News 1", "News", "https://media.example.test/news.m3u8"),
		},
	}
	a := agyWave2LaneH1TestApp(cfg)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })

	if err := a.renameCategoryInConfig(cfg, "Legacy", "Docs"); err != nil {
		t.Fatalf("rename category: %v", err)
	}
	if got := cfg.Channels[0].Group(); got != "Docs" {
		t.Fatalf("renamed channel group = %q, want Docs", got)
	}
	if !slices.Contains(cfg.CategoryList, "Docs") {
		t.Fatalf("renamed channel-only category missing from CategoryList: %v", cfg.CategoryList)
	}
	if slices.Contains(cfg.CategoryList, "Legacy") {
		t.Fatalf("old category survived in CategoryList: %v", cfg.CategoryList)
	}
}

// agyWave2LaneH1PreviewApp builds an app with a real preview Manager and no
// dispatcher, so refreshMissingPreviewsForActive runs synchronously and every
// scheduled probe is visible through the Manager.
func agyWave2LaneH1PreviewApp(t *testing.T, cfg *model.Config) (*app, *preview.Manager) {
	t.Helper()
	a := agyWave2LaneH1TestApp(cfg)
	mgr := preview.NewManager("", "", 1, time.Second)
	a.previewMgr = mgr
	t.Cleanup(func() {
		mgr.CancelAll()
		pagesExtraByApp.Delete(a)
	})
	return a, mgr
}

func agyWave2LaneH1BusyChannelCount(a *app, cfg *model.Config, mgr *preview.Manager) int {
	busy := 0
	for _, ch := range cfg.Channels {
		if key := a.channelProbeCacheKey(cfg, ch); key != "" {
			if thumbBusy, _ := mgr.IsPendingOrCooling(key); thumbBusy {
				busy++
			}
		}
	}
	return busy
}

func agyWave2LaneH1PreviewChannels() []model.Channel {
	channels := make([]model.Channel, 0, 38)
	for i := range 35 {
		channels = append(channels, agyWave2LaneH1Channel(
			fmt.Sprintf("Hidden %02d", i), "Hidden", fmt.Sprintf("http://127.0.0.1:1/hidden-%02d.m3u8", i)))
	}
	channels = append(channels,
		agyWave2LaneH1Channel("News 1", "News", "http://127.0.0.1:1/news-1.m3u8"),
		agyWave2LaneH1Channel("News 2", "News", "http://127.0.0.1:1/news-2.m3u8"),
		agyWave2LaneH1Channel("News No URL", "News", ""),
	)
	return channels
}

func TestAgyWave2LaneH1RefreshMissingPreviewsSkipsHiddenChannels(t *testing.T) {
	cfg := &model.Config{
		ID:              "h2-probe",
		Type:            model.ConfigTypeLocal,
		BanCategoryList: []string{"Hidden"},
		Channels:        agyWave2LaneH1PreviewChannels(),
	}
	a, mgr := agyWave2LaneH1PreviewApp(t, cfg)
	a.settings.showDelay = false

	a.refreshMissingPreviewsForActive()

	if got := agyWave2LaneH1BusyChannelCount(a, cfg, mgr); got != 2 {
		t.Fatalf("%d channels were probed, want only the 2 visible News channels with URLs", got)
	}
	for _, ch := range cfg.Channels {
		key := a.channelProbeCacheKey(cfg, ch)
		if key == "" {
			continue
		}
		thumbBusy, _ := mgr.IsPendingOrCooling(key)
		switch {
		case ch.Group() == "Hidden" && thumbBusy:
			t.Fatalf("banned-category channel %q was probed", ch.Name())
		case ch.URL() == "" && thumbBusy:
			t.Fatalf("URL-less channel %q was probed", ch.Name())
		}
	}
	for _, name := range []string{"News 1", "News 2"} {
		idx := slices.IndexFunc(cfg.Channels, func(ch model.Channel) bool { return ch.Name() == name })
		if idx < 0 {
			t.Fatalf("fixture lost channel %q", name)
		}
		if thumbBusy, _ := mgr.IsPendingOrCooling(a.channelProbeCacheKey(cfg, cfg.Channels[idx])); !thumbBusy {
			t.Fatalf("visible channel %q was not probed", name)
		}
	}
}

func TestAgyWave2LaneH1RefreshMissingPreviewsHonorsSearchQuery(t *testing.T) {
	cfg := &model.Config{
		ID:              "h2-search",
		Type:            model.ConfigTypeLocal,
		BanCategoryList: []string{"Hidden"},
		Channels:        agyWave2LaneH1PreviewChannels(),
	}
	a, mgr := agyWave2LaneH1PreviewApp(t, cfg)
	a.settings.showDelay = false
	a.searchQuery = "News 2"

	a.refreshMissingPreviewsForActive()

	if got := agyWave2LaneH1BusyChannelCount(a, cfg, mgr); got != 1 {
		t.Fatalf("%d channels were probed, want only the single search match", got)
	}
	for _, ch := range cfg.Channels {
		thumbBusy, _ := mgr.IsPendingOrCooling(a.channelProbeCacheKey(cfg, ch))
		isMatch := newPagesLoweredChannel(ch).matches(normalizedChannelQuery(a.searchQuery))
		if isMatch != thumbBusy {
			t.Fatalf("channel %q: search match = %t, probed = %t", ch.Name(), isMatch, thumbBusy)
		}
	}
}

func TestAgyWave2LaneH1RefreshMissingPreviewsKeepsNoPreviewPaused(t *testing.T) {
	cfg := &model.Config{
		ID:        "h2-nopreview",
		Type:      model.ConfigTypeLocal,
		NoPreview: true,
		Channels:  agyWave2LaneH1PreviewChannels(),
	}
	a, mgr := agyWave2LaneH1PreviewApp(t, cfg)
	a.settings.showDelay = true
	a.previewPaused = true

	a.refreshMissingPreviewsForActive()

	if !a.previewPaused {
		t.Fatal("a NoPreview config unpaused background preview fetching")
	}
	if got := agyWave2LaneH1BusyChannelCount(a, cfg, mgr); got != 0 {
		t.Fatalf("%d channels were probed on a NoPreview config, want 0", got)
	}
	if len(a.pendingToasts) == 0 || a.pendingToasts[len(a.pendingToasts)-1].Title != "当前配置已关闭预览图" {
		t.Fatalf("notice = %v, want 当前配置已关闭预览图", a.pendingToasts)
	}
}

// agyWave2LaneH1ChooseChannelMenuPreviewRefresh renders a minimal view whose
// context menu is the real channel menu and chooses its 刷新预览图 item.
func agyWave2LaneH1ChooseChannelMenuPreviewRefresh(t *testing.T, a *app, cfg *model.Config, ch model.Channel) *ui.Tester {
	t.Helper()
	view := ui.NewTester(func(c *ui.Context) {
		ui.Text(c, "频道").ContextMenu(func(m *ui.Menu) {
			a.buildChannelMenu(m, cfg.ID, ch, []model.Channel{ch}, 0, false)
		})
	}, 320, 240)
	if err := view.RightClick("频道"); err != nil {
		t.Fatalf("open channel menu: %v", err)
	}
	if !slices.Contains(view.Menu(), "刷新预览图") {
		t.Fatalf("channel menu %v has no 刷新预览图 item", view.Menu())
	}
	if err := view.ChooseMenuItem("刷新预览图"); err != nil {
		t.Fatalf("choose 刷新预览图: %v", err)
	}
	return view
}

func agyWave2LaneH1NoticeTitles(a *app) []string {
	titles := make([]string, len(a.pendingToasts))
	for i, toast := range a.pendingToasts {
		titles[i] = toast.Title
	}
	return titles
}

func TestAgyWave2LaneH1ChannelMenuNoPreviewLatencyOnly(t *testing.T) {
	ch := agyWave2LaneH1Channel("H4", "News", "http://127.0.0.1:1/h4-latency.m3u8")
	cfg := &model.Config{
		ID:        "h4-latency",
		Type:      model.ConfigTypeLocal,
		NoPreview: true,
		Channels:  []model.Channel{ch},
	}
	a, mgr := agyWave2LaneH1PreviewApp(t, cfg)
	a.dispatchScopedFn = func(windowScope, func()) {}
	a.settings.showPreview = true
	a.settings.showDelay = true

	agyWave2LaneH1ChooseChannelMenuPreviewRefresh(t, a, cfg, ch)

	if titles := agyWave2LaneH1NoticeTitles(a); !slices.Contains(titles, "测速中...") {
		t.Fatalf("notices = %v, want 测速中...", titles)
	}
	thumbBusy, latBusy := mgr.IsPendingOrCooling(a.channelProbeCacheKey(cfg, ch))
	if thumbBusy {
		t.Fatal("a NoPreview config scheduled a thumbnail capture")
	}
	if !latBusy {
		t.Fatal("the latency-only refresh scheduled no latency probe")
	}
}

func TestAgyWave2LaneH1ChannelMenuNoPreviewWithoutLabeledLatency(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hideDelay bool
		showDelay bool
	}{
		{name: "config hides delay", hideDelay: true, showDelay: true},
		{name: "settings hide delay", hideDelay: false, showDelay: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := agyWave2LaneH1Channel("H4", "News", "http://127.0.0.1:1/h4-nopreview.m3u8")
			cfg := &model.Config{
				ID:        "h4-nopreview",
				Type:      model.ConfigTypeLocal,
				NoPreview: true,
				HideDelay: tc.hideDelay,
				Channels:  []model.Channel{ch},
			}
			a, mgr := agyWave2LaneH1PreviewApp(t, cfg)
			a.settings.showPreview = true
			a.settings.showDelay = tc.showDelay

			agyWave2LaneH1ChooseChannelMenuPreviewRefresh(t, a, cfg, ch)

			titles := agyWave2LaneH1NoticeTitles(a)
			if !slices.Contains(titles, "当前配置已关闭预览图") {
				t.Fatalf("notices = %v, want 当前配置已关闭预览图", titles)
			}
			if slices.Contains(titles, "测速中...") {
				t.Fatalf("notices = %v, want no latency probe", titles)
			}
			if thumbBusy, latBusy := mgr.IsPendingOrCooling(a.channelProbeCacheKey(cfg, ch)); thumbBusy || latBusy {
				t.Fatalf("no probe should run: thumb busy = %t, latency busy = %t", thumbBusy, latBusy)
			}
		})
	}
}

func TestAgyWave2LaneH1ChannelMenuPreviewsStillRefresh(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hideDelay bool
		showDelay bool
		want      string
	}{
		{name: "preview and delay", hideDelay: false, showDelay: true, want: "正在刷新「H4」预览图与延迟..."},
		{name: "preview only config hideDelay", hideDelay: true, showDelay: true, want: "刷新预览图 · H4"},
		{name: "preview only settings hideDelay", hideDelay: false, showDelay: false, want: "刷新预览图 · H4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := agyWave2LaneH1Channel("H4", "News", "http://127.0.0.1:1/h4-preview.m3u8")
			cfg := &model.Config{
				ID:        "h4-preview",
				Type:      model.ConfigTypeLocal,
				HideDelay: tc.hideDelay,
				Channels:  []model.Channel{ch},
			}
			a, mgr := agyWave2LaneH1PreviewApp(t, cfg)
			// Hold background probe completion callbacks off the test goroutine so
			// reading pendingToasts never races a fast thumbnail failure callback.
			a.dispatchScopedFn = func(windowScope, func()) {}
			a.settings.showPreview = true
			a.settings.showDelay = tc.showDelay

			agyWave2LaneH1ChooseChannelMenuPreviewRefresh(t, a, cfg, ch)

			if titles := agyWave2LaneH1NoticeTitles(a); !slices.Contains(titles, tc.want) {
				t.Fatalf("notices = %v, want %q", titles, tc.want)
			}
			if thumbBusy, _ := mgr.IsPendingOrCooling(a.channelProbeCacheKey(cfg, ch)); !thumbBusy {
				t.Fatal("a preview-enabled refresh scheduled no thumbnail capture")
			}
		})
	}
}

func TestAgyWave2LaneH1RefreshMissingPreviewsAllURLLess(t *testing.T) {
	cfg := &model.Config{
		ID:   "h2-empty-urls",
		Type: model.ConfigTypeLocal,
		Channels: []model.Channel{
			agyWave2LaneH1Channel("No URL 1", "News", ""),
			agyWave2LaneH1Channel("No URL 2", "News", "   "),
		},
	}
	a, mgr := agyWave2LaneH1PreviewApp(t, cfg)
	a.settings.showPreview = true

	a.refreshMissingPreviewsForActive()

	if got := agyWave2LaneH1BusyChannelCount(a, cfg, mgr); got != 0 {
		t.Fatalf("%d URL-less channels were probed, want 0", got)
	}
	titles := agyWave2LaneH1NoticeTitles(a)
	if !slices.Contains(titles, "暂无可用线路") {
		t.Fatalf("notices = %v, want 暂无可用线路", titles)
	}
	if slices.Contains(titles, "当前列表频道均已有预览图") {
		t.Fatalf("notices = %v must not claim URL-less channels already have previews", titles)
	}
}
