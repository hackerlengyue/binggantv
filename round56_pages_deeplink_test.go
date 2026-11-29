package main

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/store"
)

func round56Channel(n int, name, group string) model.Channel {
	return model.Channel{
		model.KeyName:       name,
		model.KeyURL:        fmt.Sprintf("http://live.example/%d.m3u8", n),
		model.KeyGroupTitle: group,
	}
}

func round56ChannelNames(channels []model.Channel) string {
	names := make([]string, len(channels))
	for i, ch := range channels {
		names[i] = ch.Name()
	}
	return strings.Join(names, ",")
}

func round56ChannelGroups(channels []model.Channel) string {
	groups := make([]string, len(channels))
	for i, ch := range channels {
		groups[i] = ch.Group()
	}
	return strings.Join(groups, ",")
}

func round56ConfigIDs(cfgs []*model.Config) string {
	ids := make([]string, len(cfgs))
	for i, cfg := range cfgs {
		ids[i] = cfg.ID
	}
	return strings.Join(ids, ",")
}

// round56BatchMoveApp serves a writable config with one channel per group, enters batch mode and
// selects 央视一套 and 卫视一套 while all three channels are listed, as a user does before
// narrowing the list. It returns the config as the app holds it and the page's headless view.
func round56BatchMoveApp(t *testing.T) (*app, *store.Store, *model.Config, *ui.Tester) {
	t.Helper()
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	a.settings.listStyle = "简洁"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)

	cfg := &model.Config{
		ID:    "cfg-r56-batch-move",
		Title: "批量移动分组",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			round56Channel(1, "央视一套", "央视"),
			round56Channel(2, "央视二套", "央视"),
			round56Channel(3, "卫视一套", "卫视"),
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	view := ui.NewTester(a.renderChannelsPage, 900, 600)
	for _, name := range []string{"央视一套", "卫视一套"} {
		if err := view.Click("播放 " + name); err != nil {
			t.Fatalf("select %s in batch mode: %v", name, err)
		}
	}
	if !view.HasText("已选 2 / 3 个频道") {
		t.Fatalf("expected 2 / 3 selected before narrowing the list, texts=%q", view.Texts())
	}
	return a, st, a.findConfigByID(cfg.ID), view
}

// Round 56 R1: the move list came from every key in batchSelected, so a 移动分组 under a search
// or a category filter also moved the selected channels that had been filtered out, although the
// "已选 X / Y" badge and 删除选中 count the listed channels only.
func TestRound56PagesDeepLinkBatchMoveActsOnVisibleSelectionOnly(t *testing.T) {
	cases := []struct {
		name string
		// narrow keeps the selected channel listed and filters the selected channel hidden out.
		narrow         func(a *app, cur *model.Config)
		listed, hidden string
		// wantBadge is what the badge shows once the list is narrowed.
		wantBadge string
	}{
		{
			name:      "search",
			narrow:    func(a *app, _ *model.Config) { a.searchQuery = "央视" },
			listed:    "央视一套",
			hidden:    "卫视一套",
			wantBadge: "已选 1 / 2 个频道",
		},
		{
			name:      "category filter",
			narrow:    func(a *app, _ *model.Config) { a.selectedFilter = "卫视" },
			listed:    "卫视一套",
			hidden:    "央视一套",
			wantBadge: "已选 1 / 1 个频道",
		},
		{
			name:      "banned category",
			narrow:    func(_ *app, cur *model.Config) { cur.BanCategoryList = []string{"央视"} },
			listed:    "卫视一套",
			hidden:    "央视一套",
			wantBadge: "已选 1 / 1 个频道",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, st, cur, view := round56BatchMoveApp(t)
			tc.narrow(a, cur)
			view.Frame()
			if !view.HasText(tc.wantBadge) {
				t.Fatalf("expected the badge %q, texts=%q", tc.wantBadge, view.Texts())
			}
			if view.HasText(tc.hidden) || !view.HasText(tc.listed) {
				t.Fatalf("expected %s listed and %s filtered out, texts=%q", tc.listed, tc.hidden, view.Texts())
			}
			// The filtered-out channel is still marked as selected; only the list hides it.
			if len(a.batchSelected) != 2 {
				t.Fatalf("expected both selections kept in batchSelected, got %v", a.batchSelected)
			}
			groupsBefore := strings.Split(round56ChannelGroups(cur.Channels), ",")

			// Move through the modal, as a user does.
			round56OpenMoveModalWithTarget(t, view, "精选")
			if !a.batchMoveModalOpen || a.batchMoveGroup != "精选" {
				t.Fatalf("expected the move modal open with the target group typed in: open=%v target=%q",
					a.batchMoveModalOpen, a.batchMoveGroup)
			}
			if err := view.Click("移动"); err != nil {
				t.Fatalf("confirm the move: %v", err)
			}
			if a.batchMoveModalOpen {
				t.Fatal("expected the move modal to close after the move")
			}

			// Only the listed channel moves. The filtered-out selection and the unselected channel
			// keep their groups.
			want := slices.Clone(groupsBefore)
			listed := slices.IndexFunc(cur.Channels, func(ch model.Channel) bool { return ch.Name() == tc.listed })
			hidden := slices.IndexFunc(cur.Channels, func(ch model.Channel) bool { return ch.Name() == tc.hidden })
			if listed < 0 || hidden < 0 {
				t.Fatalf("channels = %q, want %s and %s", round56ChannelNames(cur.Channels), tc.listed, tc.hidden)
			}
			want[listed] = "精选"
			if got := round56ChannelGroups(cur.Channels); got != strings.Join(want, ",") {
				t.Fatalf("groups = %q, want %q: only the listed selection %s may move, %s is filtered out",
					got, strings.Join(want, ","), tc.listed, tc.hidden)
			}
			saved, err := st.GetConfig(cur.ID)
			if err != nil {
				t.Fatalf("GetConfig: %v", err)
			}
			if got := round56ChannelGroups(saved.Channels); got != strings.Join(want, ",") {
				t.Fatalf("SQLite groups = %q, want %q", got, strings.Join(want, ","))
			}
			if !slices.ContainsFunc(a.pendingToasts, func(toast ui.Toast) bool {
				return toast.Type == "success" && toast.Title == "已将 1 个频道移动到「精选」"
			}) {
				t.Fatalf("expected a toast for the single listed channel, toasts=%+v", a.pendingToasts)
			}
			// Like 删除选中, a finished move consumes the whole selection.
			if len(a.batchSelected) != 0 {
				t.Fatalf("expected the selection cleared after the move, got %v", a.batchSelected)
			}
		})
	}
}

// round56OpenMoveModalWithTarget opens the batch bar's 移动分组 modal from the page view and types
// group into its target group field, leaving 移动 to the caller.
func round56OpenMoveModalWithTarget(t *testing.T, view *ui.Tester, group string) {
	t.Helper()
	if err := view.Click("移动分组..."); err != nil {
		t.Fatalf("open the move modal: %v", err)
	}
	// A Field's label gives its click to the input.
	if err := view.Click("目标分组名称"); err != nil {
		t.Fatalf("focus the target group input: %v", err)
	}
	view.Type(group)
}

// Round 56 R1: the modal is rendered whatever the list looks like by the time 移动 is pressed, so
// it goes by the list then, not by the selection the bar showed when it opened the modal.
func TestRound56PagesDeepLinkBatchMoveModalRefusesEmptyListedSelection(t *testing.T) {
	a, _, cur, view := round56BatchMoveApp(t)
	if err := view.Click("移动分组..."); err != nil {
		t.Fatalf("open the move modal: %v", err)
	}
	// The list narrows under the open modal, as a refresh can narrow it: 央视二套 is the only
	// channel listed, and it is not selected.
	a.searchQuery = "央视二套"
	view.Frame()
	if !view.HasText("已选 0 / 1 个频道") {
		t.Fatalf("expected the badge to count 0 / 1, texts=%q", view.Texts())
	}
	if err := view.Click("目标分组名称"); err != nil {
		t.Fatalf("focus the target group input: %v", err)
	}
	view.Type("精选")

	move, ok := view.Access("移动")
	if !ok || !move.Disabled {
		t.Fatalf("移动 must be disabled while no listed channel is selected, got %+v (found=%v)", move, ok)
	}
	groupsBefore := round56ChannelGroups(cur.Channels)
	if err := view.Click("移动"); err != nil {
		t.Fatalf("click the disabled 移动: %v", err)
	}
	if got := round56ChannelGroups(cur.Channels); got != groupsBefore {
		t.Fatalf("groups = %q, want %q: the two filtered-out selections must not move", got, groupsBefore)
	}
	if !a.batchMoveModalOpen || len(a.batchSelected) != 2 {
		t.Fatalf("a refused move must leave the modal and the selection as they are: open=%v selected=%v",
			a.batchMoveModalOpen, a.batchSelected)
	}
}

// Round 56 R4: a play deep link comes from another app, so it reaches network streams only. A
// file:// URL used to open any local file without asking, because the channel had no config and
// was taken for a local one.
func TestRound56PagesDeepLinkPlayRejectsLocalAndNonNetworkURLs(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)
	var opened, focused, invalidated int
	a.setWindowHooks(windowHooks{
		openPlayer:    func() { opened++ },
		focusMain:     func() { focused++ },
		invalidateAll: func() { invalidated++ },
	})

	rejected := []string{
		"file:///etc/passwd",
		"file://localhost/etc/passwd",
		"file:/etc/passwd",
		"FILE:///etc/passwd",
		"file:///tmp/movie.mp4",
		"/etc/passwd",
		`C:\Windows\win.ini`,
		"smb://nas/share/movie.mp4",
		"nfs://nas/share/movie.mp4",
		"ftp://example.com/movie.mp4",
		"sftp://example.com/movie.mp4",
		"dvd://1",
		"bd://",
		"cdda://",
		"avdevice://0",
		"javascript:alert(1)",
		"data:video/mp4;base64,AAAA",
		"http://",
		"http://example.com:/live.ts",
		"http://exa mple.com/live.ts",
	}
	for i, raw := range rejected {
		scheme := "kankan"
		if i%2 == 1 {
			scheme = "aptv"
		}
		before := len(a.pendingToasts)
		a.handleDeepLink(scheme + "://play?url=" + url.QueryEscape(raw) + "&name=Refused")
		if a.player.sessionActive || a.player.channel != nil || opened != 0 || len(a.recentPlayed) != 0 {
			t.Fatalf("rejected[%d] %q opened playback: active=%v channel=%+v opened=%d recent=%d",
				i, raw, a.player.sessionActive, a.player.channel, opened, len(a.recentPlayed))
		}
		if len(a.pendingToasts) != before+1 {
			t.Fatalf("rejected[%d] %q: toasts %d -> %d, want exactly one new toast", i, raw, before, len(a.pendingToasts))
		}
		if toast := a.pendingToasts[len(a.pendingToasts)-1]; toast.Type != "error" ||
			toast.Title != deepLinkPlayUnsupportedURLNotice {
			t.Fatalf("rejected[%d] %q: toast = %+v, want the error %q", i, raw, toast, deepLinkPlayUnsupportedURLNotice)
		}
	}

	// The refusal is not silent: the main window is brought up and every window repaints to show it.
	if focused != len(rejected) || invalidated != len(rejected) {
		t.Fatalf("each refused deep link must show its notice: focusMain=%d invalidateAll=%d, want %d each",
			focused, invalidated, len(rejected))
	}

	// Network streams keep opening, for every scheme a stream may use and for both URL schemes.
	allowed := []string{
		"http://stream.example/live.m3u8",
		"https://stream.example/live.m3u8",
		"rtsp://stream.example:554/live.sdp",
		"rtmp://stream.example/live/stream",
		"rtmps://stream.example/live/stream",
		"udp://239.0.0.1:1234",
		"rtp://239.0.0.1:1234",
		"mms://stream.example/live",
		"mmsh://stream.example/live",
	}
	for i, raw := range allowed {
		scheme := "kankan"
		if i%2 == 1 {
			scheme = "aptv"
		}
		a.handleDeepLink(scheme + "://play?url=" + url.QueryEscape(raw) + "&name=Allowed")
		if !a.player.sessionActive || a.player.channel == nil || a.player.channel.URL() != raw || opened != i+1 {
			t.Fatalf("allowed[%d] %q: active=%v channel=%+v opened=%d, want it playing",
				i, raw, a.player.sessionActive, a.player.channel, opened)
		}
	}

	// A refused link leaves what is playing alone, and still says so.
	playing := a.player.channel.URL()
	toastsBefore := len(a.pendingToasts)
	a.handleDeepLink("kankan://play?url=file:///etc/passwd")
	if !a.player.sessionActive || a.player.channel.URL() != playing || opened != len(allowed) {
		t.Fatalf("a refused deep link must not touch the current playback: active=%v channel=%+v opened=%d",
			a.player.sessionActive, a.player.channel, opened)
	}
	if len(a.pendingToasts) != toastsBefore+1 {
		t.Fatalf("a refused deep link during playback must still report the refusal: toasts %d -> %d",
			toastsBefore, len(a.pendingToasts))
	}
}

// round56InvalidationApp returns an app over an in-memory store whose only window hook counts how
// often the app asks the other windows to repaint, and that counter.
func round56InvalidationApp(t *testing.T) (*app, *store.Store, *int) {
	t.Helper()
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	invalidations := new(int)
	a.setWindowHooks(windowHooks{invalidateAll: func() { *invalidations++ }})
	return a, st, invalidations
}

func round56SaveConfig(t *testing.T, a *app, cfg *model.Config, activate bool) *model.Config {
	t.Helper()
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, activate); err != nil {
		t.Fatalf("save %s: %v", cfg.ID, err)
	}
	return a.findConfigByID(cfg.ID)
}

// Round 56 R4: the mutators below change what the Player, Main and Settings windows show, but
// only the window whose frame ran the click used to repaint. A call that changes nothing must not
// ask for a repaint either.
func TestRound56PagesDeepLinkMutationsInvalidateOtherWindows(t *testing.T) {
	assertRepainted := func(t *testing.T, step string, invalidations *int, before int) {
		t.Helper()
		if *invalidations <= before {
			t.Fatalf("%s: invalidateOtherWindows was not called (%d -> %d)", step, before, *invalidations)
		}
	}
	assertNoRepaint := func(t *testing.T, step string, invalidations *int, before int) {
		t.Helper()
		if *invalidations != before {
			t.Fatalf("%s: nothing changed, but invalidateOtherWindows ran %d times", step, *invalidations-before)
		}
	}

	t.Run("configs and channels", func(t *testing.T) {
		a, st, inv := round56InvalidationApp(t)
		first := &model.Config{ID: "cfg-r56-first", Title: "甲", Type: model.ConfigTypeLocal, Channels: []model.Channel{
			round56Channel(1, "频道甲", "分组一"),
			round56Channel(2, "频道乙", "分组二"),
			round56Channel(3, "频道丙", "分组一"),
		}}
		second := &model.Config{ID: "cfg-r56-second", Title: "乙", Type: model.ConfigTypeLocal}
		cur := round56SaveConfig(t, a, first, true)
		round56SaveConfig(t, a, second, false)
		entry := func(name string) string {
			i := slices.IndexFunc(cur.Channels, func(ch model.Channel) bool { return ch.Name() == name })
			if i < 0 {
				t.Fatalf("channel %q not found in %q", name, round56ChannelNames(cur.Channels))
			}
			return cur.Channels[i].EntryID()
		}
		ids := func(names ...string) map[string]bool {
			set := make(map[string]bool, len(names))
			for _, name := range names {
				set[entry(name)] = true
			}
			return set
		}

		before := *inv
		a.moveConfigOrder(second.ID, -1)
		if got := round56ConfigIDs(a.configs); got != "cfg-r56-second,cfg-r56-first" {
			t.Fatalf("config order = %q, want cfg-r56-second first", got)
		}
		assertRepainted(t, "config 上移", inv, before)
		before = *inv
		a.moveConfigOrder(second.ID, -1) // Already listed first: nothing to swap.
		a.moveConfigOrder("missing", -1)
		assertNoRepaint(t, "config order unchanged", inv, before)

		before = *inv
		if err := a.moveChannelOrderInConfig(cur.ID, entry("频道乙"), -1); err != nil {
			t.Fatalf("channel 上移: %v", err)
		}
		if got := round56ChannelNames(cur.Channels); got != "频道乙,频道甲,频道丙" {
			t.Fatalf("channel order = %q, want 频道乙 first", got)
		}
		assertRepainted(t, "channel 上移", inv, before)
		before = *inv
		if err := a.moveChannelOrderInConfig(cur.ID, entry("频道乙"), -1); err != nil {
			t.Fatalf("channel 上移 on the first listed channel: %v", err)
		}
		assertNoRepaint(t, "channel order unchanged", inv, before)

		before = *inv
		if err := a.batchMoveChannelsGroup(cur.ID, ids("频道甲"), "精选"); err != nil {
			t.Fatalf("batch move: %v", err)
		}
		if got := round56ChannelGroups(cur.Channels); got != "分组二,精选,分组一" {
			t.Fatalf("groups = %q, want only 频道甲 moved", got)
		}
		assertRepainted(t, "batch move", inv, before)
		before = *inv
		if err := a.batchMoveChannelsGroup(cur.ID, map[string]bool{"no-such-entry": true}, "精选"); err != nil {
			t.Fatalf("batch move of an unknown entry: %v", err)
		}
		assertNoRepaint(t, "batch move matched nothing", inv, before)

		before = *inv
		if err := a.batchDeleteChannelsFromConfig(cur.ID, ids("频道丙")); err != nil {
			t.Fatalf("batch delete: %v", err)
		}
		if got := round56ChannelNames(cur.Channels); got != "频道乙,频道甲" {
			t.Fatalf("channels = %q, want 频道丙 deleted", got)
		}
		assertRepainted(t, "batch delete", inv, before)
		before = *inv
		if err := a.batchDeleteChannelsFromConfig(cur.ID, map[string]bool{"no-such-entry": true}); err != nil {
			t.Fatalf("batch delete of an unknown entry: %v", err)
		}
		assertNoRepaint(t, "batch delete matched nothing", inv, before)

		saved, err := st.GetConfig(cur.ID)
		if err != nil || saved.Rev != cur.Rev {
			t.Fatalf("SQLite rev %d / in-memory rev %d (err=%v), want them equal", saved.Rev, cur.Rev, err)
		}
	})

	t.Run("categories", func(t *testing.T) {
		a, _, inv := round56InvalidationApp(t)
		cur := round56SaveConfig(t, a, &model.Config{
			ID:           "cfg-r56-categories",
			Title:        "分类",
			Type:         model.ConfigTypeLocal,
			CategoryList: []string{"央视", "卫视"},
			Channels: []model.Channel{
				round56Channel(1, "央视一套", "央视"),
				round56Channel(2, "卫视一套", "卫视"),
			},
		}, true)

		before := *inv
		if err := a.addCategoryToConfig(cur, "新增"); err != nil {
			t.Fatalf("add category: %v", err)
		}
		assertRepainted(t, "add category", inv, before)
		before = *inv
		if err := a.addCategoryToConfig(cur, "新增"); err == nil {
			t.Fatal("adding the same category twice must fail")
		}
		assertNoRepaint(t, "add category rejected", inv, before)

		before = *inv
		if err := a.renameCategoryInConfig(cur, "央视", "新闻"); err != nil {
			t.Fatalf("rename category: %v", err)
		}
		if got := round56ChannelGroups(cur.Channels); got != "新闻,卫视" {
			t.Fatalf("groups = %q, want 央视 renamed", got)
		}
		assertRepainted(t, "rename category", inv, before)
		before = *inv
		if err := a.renameCategoryInConfig(cur, "", "新闻"); err != nil {
			t.Fatalf("rename of an empty name: %v", err)
		}
		assertNoRepaint(t, "rename category no-op", inv, before)

		before = *inv
		if err := a.deleteCategoryInConfig(cur, "新闻"); err != nil {
			t.Fatalf("delete category: %v", err)
		}
		if got := round56ChannelGroups(cur.Channels); got != model.DefaultUncategorizedGroup+",卫视" {
			t.Fatalf("groups = %q, want 新闻 released", got)
		}
		assertRepainted(t, "delete category", inv, before)
		before = *inv
		if err := a.deleteCategoryInConfig(cur, ""); err != nil {
			t.Fatalf("delete of an empty name: %v", err)
		}
		assertNoRepaint(t, "delete category no-op", inv, before)

		before = *inv
		a.toggleBanCategory(cur, "卫视")
		if !slices.Contains(cur.BanCategoryList, "卫视") {
			t.Fatalf("banned categories = %q, want 卫视", cur.BanCategoryList)
		}
		assertRepainted(t, "ban category", inv, before)
		before = *inv
		a.toggleBanCategory(nil, "卫视")
		a.toggleBanCategory(cur, "")
		assertNoRepaint(t, "ban category no-op", inv, before)

		before = *inv
		a.setAllCategoriesBanned(cur, true)
		if len(cur.BanCategoryList) != len(cur.CategoryList) || len(cur.BanCategoryList) == 0 {
			t.Fatalf("banned categories = %q, want all of %q", cur.BanCategoryList, cur.CategoryList)
		}
		assertRepainted(t, "disable all categories", inv, before)
		before = *inv
		a.setAllCategoriesBanned(cur, false)
		if len(cur.BanCategoryList) != 0 {
			t.Fatalf("banned categories = %q, want none", cur.BanCategoryList)
		}
		assertRepainted(t, "enable all categories", inv, before)
		before = *inv
		a.setAllCategoriesBanned(nil, true)
		assertNoRepaint(t, "disable all without a config", inv, before)
	})

	t.Run("favorites and recently played", func(t *testing.T) {
		a, st, inv := round56InvalidationApp(t)
		cur := round56SaveConfig(t, a, &model.Config{
			ID: "cfg-r56-favorites", Title: "收藏", Type: model.ConfigTypeLocal,
			Channels: []model.Channel{
				round56Channel(1, "收藏甲", "分组一"),
				round56Channel(2, "收藏乙", "分组一"),
				round56Channel(3, "收藏丙", "分组一"),
			},
		}, true)
		for i := range cur.Channels {
			if err := a.toggleFavoriteFromConfig(cur, cur.Channels[i]); err != nil {
				t.Fatalf("favorite %s: %v", cur.Channels[i].Name(), err)
			}
		}
		favoriteNames := func() string {
			favs := make([]model.Channel, len(a.favorites))
			for i, f := range a.favorites {
				favs[i] = f.Channel
			}
			return round56ChannelNames(favs)
		}
		if got := favoriteNames(); got != "收藏甲,收藏乙,收藏丙" {
			t.Fatalf("favorites = %q", got)
		}

		before := *inv
		a.moveFavoriteOrder(a.favorites[1].Key, -1)
		if got := favoriteNames(); got != "收藏乙,收藏甲,收藏丙" {
			t.Fatalf("favorites after 上移 = %q", got)
		}
		assertRepainted(t, "favorite 上移", inv, before)
		listed, err := st.ListFavorites()
		if err != nil || len(listed) != 3 || listed[0].Channel.Name() != "收藏乙" {
			t.Fatalf("SQLite favorites = %+v (err=%v), want 收藏乙 first", listed, err)
		}
		before = *inv
		a.moveFavoriteOrder(a.favorites[0].Key, -1) // Already first.
		a.moveFavoriteOrder("missing", -1)
		a.moveFavoriteOrder(a.favorites[0].Key, 0)
		assertNoRepaint(t, "favorite order unchanged", inv, before)

		// Started from the Player, Quick Play or Scan window, a playback changes the Channels page.
		before = *inv
		a.recordRecentlyPlayed(cur.ID, cur.Channels[2])
		if len(a.recentPlayed) != 1 || a.recentPlayed[0].Channel.Name() != "收藏丙" {
			t.Fatalf("recently played = %+v, want 收藏丙", a.recentPlayed)
		}
		assertRepainted(t, "record recently played", inv, before)
	})

	t.Run("from the channels page", func(t *testing.T) {
		a, _, inv := round56InvalidationApp(t)
		a.settings.listStyle = "简洁"
		cur := round56SaveConfig(t, a, &model.Config{
			ID: "cfg-r56-page", Title: "频道页", Type: model.ConfigTypeLocal,
			Channels: []model.Channel{
				round56Channel(1, "频道甲", "分组一"),
				round56Channel(2, "频道乙", "分组二"),
				round56Channel(3, "频道丙", "分组三"),
			},
		}, true)
		view := ui.NewTester(a.renderChannelsPage, 900, 600)

		// The channel menu's 删除频道.
		before := *inv
		if err := view.Click("更多操作：频道乙"); err != nil {
			t.Fatalf("open the channel menu: %v", err)
		}
		if err := view.ChooseMenuItem("删除频道"); err != nil {
			t.Fatalf("choose 删除频道: %v", err)
		}
		if got := round56ChannelNames(cur.Channels); got != "频道甲,频道丙" {
			t.Fatalf("channels = %q, want 频道乙 deleted", got)
		}
		assertRepainted(t, "删除频道 menu item", inv, before)

		// The batch bar's 删除选中.
		a.channelMenuOpenKey = ""
		a.batchSelectMode = true
		view.Frame()
		if err := view.Click("播放 频道甲"); err != nil {
			t.Fatalf("select the channel in batch mode: %v", err)
		}
		before = *inv
		if err := view.Click("删除选中"); err != nil {
			t.Fatalf("click 删除选中: %v", err)
		}
		// Round 58: the batch bar asks for confirmation before deleting.
		view.Frame()
		if got := round56ChannelNames(cur.Channels); got != "频道甲,频道丙" || !view.HasText("确认删除") {
			t.Fatalf("删除选中 must wait for confirmation, channels = %q texts=%q", got, view.Texts())
		}
		if err := view.Click("确认删除"); err != nil {
			t.Fatalf("click 确认删除: %v", err)
		}
		if got := round56ChannelNames(cur.Channels); got != "频道丙" {
			t.Fatalf("channels = %q, want 频道甲 deleted", got)
		}
		assertRepainted(t, "删除选中", inv, before)

		// The batch bar's 移动分组.
		if err := view.Click("播放 频道丙"); err != nil {
			t.Fatalf("select the remaining channel in batch mode: %v", err)
		}
		if !view.HasText("已选 1 / 1 个频道") {
			t.Fatalf("expected 1 / 1 selected, texts=%q", view.Texts())
		}
		round56OpenMoveModalWithTarget(t, view, "新组")
		before = *inv
		if err := view.Click("移动"); err != nil {
			t.Fatalf("confirm the move: %v", err)
		}
		if got := round56ChannelGroups(cur.Channels); got != "新组" {
			t.Fatalf("groups = %q, want the channel moved to 新组", got)
		}
		assertRepainted(t, "移动分组", inv, before)
	})
}
