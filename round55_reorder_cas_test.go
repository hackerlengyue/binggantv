package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/store"
)

func round55App(t *testing.T) (*app, *store.Store) {
	t.Helper()
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	return a, st
}

// round55Channel builds a channel whose URL derives from n, as names may be Chinese.
func round55Channel(n int, name, group string) model.Channel {
	return model.Channel{
		model.KeyName:       name,
		model.KeyURL:        fmt.Sprintf("http://live.example/%d.m3u8", n),
		model.KeyGroupTitle: group,
	}
}

func round55Config(id, title string, archive bool) *model.Config {
	return &model.Config{ID: id, Title: title, Type: model.ConfigTypeLocal, Archive: archive}
}

// round55SaveConfigs persists cfgs in this order, which a.configs then follows. The first
// non-archived one becomes the applied config.
func round55SaveConfigs(t *testing.T, a *app, cfgs ...*model.Config) {
	t.Helper()
	applied := false
	for _, cfg := range cfgs {
		activate := !applied && !cfg.Archive
		if err := a.saveAndActivateConfig(cfg, activate); err != nil {
			t.Fatalf("save %s: %v", cfg.ID, err)
		}
		applied = applied || activate
	}
}

// round55ConcurrentConfigWrite commits another writer's revision of cur straight to SQLite,
// as a background refresh does, and returns the new persisted rev. The app keeps its stale
// copy, so a compare-and-swap against that rev is bound to conflict.
func round55ConcurrentConfigWrite(t *testing.T, st *store.Store, cur *model.Config, edit func(cp *model.Config)) int64 {
	t.Helper()
	cp := cloneConfig(cur)
	edit(cp)
	cp.NormalizeDefaults()
	prep, err := store.PrepareConfigSaveNormalized(cp)
	if err != nil {
		t.Fatalf("PrepareConfigSaveNormalized: %v", err)
	}
	newRev, err := st.SavePreparedConfigCAS(prep, cur.Rev)
	if err != nil {
		t.Fatalf("concurrent SavePreparedConfigCAS: %v", err)
	}
	return newRev
}

// round55AssertSingleCommit checks that the app committed exactly one revision on top of
// afterRev, and that its in-memory config is the saved row.
func round55AssertSingleCommit(t *testing.T, st *store.Store, cur *model.Config, afterRev int64) *model.Config {
	t.Helper()
	saved, err := st.GetConfig(cur.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if saved.Rev != afterRev+1 || cur.Rev != saved.Rev {
		t.Fatalf("expected exactly one commit on top of rev %d, got sqlite rev %d / in-memory rev %d",
			afterRev, saved.Rev, cur.Rev)
	}
	return saved
}

func round55ChannelField(chs []model.Channel, pick func(ch model.Channel) string) string {
	values := make([]string, len(chs))
	for i, ch := range chs {
		values[i] = pick(ch)
	}
	return strings.Join(values, ",")
}

func round55ConfigIDs(cfgs []*model.Config) string {
	ids := make([]string, len(cfgs))
	for i, cfg := range cfgs {
		ids[i] = cfg.ID
	}
	return strings.Join(ids, ",")
}

// round55AssertConfigOrder checks that a.configs and SQLite list the same order, numbered 0..n-1.
func round55AssertConfigOrder(t *testing.T, a *app, st *store.Store, step, want string) {
	t.Helper()
	if got := round55ConfigIDs(a.configs); got != want {
		t.Fatalf("%s: a.configs order = %q, want %q", step, got, want)
	}
	listed, err := st.ListConfigs()
	if err != nil {
		t.Fatalf("%s: ListConfigs: %v", step, err)
	}
	if got := round55ConfigIDs(listed); got != want {
		t.Fatalf("%s: SQLite order = %q, want %q", step, got, want)
	}
	for i, cfg := range listed {
		if cfg.Seq != i {
			t.Fatalf("%s: SQLite seq of %s = %d, want %d", step, cfg.ID, cfg.Seq, i)
		}
	}
}

// round55AssertChannelOrder checks that SQLite holds want, at the rev the app has in memory.
func round55AssertChannelOrder(t *testing.T, st *store.Store, cur *model.Config, step, want string) {
	t.Helper()
	if got := round55ChannelField(cur.Channels, model.Channel.Name); got != want {
		t.Fatalf("%s: in-memory order = %q, want %q", step, got, want)
	}
	saved, err := st.GetConfig(cur.ID)
	if err != nil {
		t.Fatalf("%s: GetConfig: %v", step, err)
	}
	if got := round55ChannelField(saved.Channels, model.Channel.Name); got != want {
		t.Fatalf("%s: SQLite order = %q, want %q", step, got, want)
	}
	if saved.Rev != cur.Rev {
		t.Fatalf("%s: rev drift, sqlite %d / in-memory %d", step, saved.Rev, cur.Rev)
	}
}

// round55Controls returns the controls named name, in reading order.
func round55Controls(view *ui.Tester, name string) []ui.AccessInfo {
	var out []ui.AccessInfo
	for _, info := range view.AccessAll() {
		if info.Name == name {
			out = append(out, info)
		}
	}
	return out
}

func round55DisabledStates(controls []ui.AccessInfo) []bool {
	out := make([]bool, len(controls))
	for i, control := range controls {
		out[i] = control.Disabled
	}
	return out
}

func newRound55CategoryApp(t *testing.T) (*app, *store.Store, *model.Config) {
	t.Helper()
	a, st := round55App(t)
	cfg := &model.Config{
		ID:           "cfg-r55-categories",
		Title:        "分类测试源",
		Type:         model.ConfigTypeLocal,
		CategoryList: []string{"央视", "卫视"},
		Channels: []model.Channel{
			round55Channel(1, "央视一套", "央视"),
			round55Channel(2, "卫视一套", "卫视"),
		},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	return a, st, a.findConfigByID(cfg.ID)
}

func TestRound55ReorderCategoryMutationsRetryAfterCASConflict(t *testing.T) {
	// A refresh that lands one more channel in the category the user is changing.
	landChannel := func(cp *model.Config) {
		cp.Channels = append(cp.Channels, round55Channel(3, "并发落地", "央视"))
	}

	t.Run("add", func(t *testing.T) {
		a, st, cur := newRound55CategoryApp(t)
		staleRev := cur.Rev
		afterRev := round55ConcurrentConfigWrite(t, st, cur, func(cp *model.Config) {
			cp.Title = "并发刷新后的标题"
			cp.CategoryList = append(cp.CategoryList, "并发新增")
		})
		if afterRev != staleRev+1 {
			t.Fatalf("concurrent write moved rev %d to %d; the app must be exactly one revision behind",
				staleRev, afterRev)
		}

		if err := a.addCategoryToConfig(cur, "新分类"); err != nil {
			t.Fatalf("addCategoryToConfig after a concurrent write: %v", err)
		}
		saved := round55AssertSingleCommit(t, st, cur, afterRev)
		if got := strings.Join(saved.CategoryList, ","); got != "央视,卫视,并发新增,新分类" {
			t.Fatalf("categories = %q, want the concurrent one kept and the new one added once", got)
		}
		if saved.Title != "并发刷新后的标题" || cur.Title != saved.Title ||
			!slices.Equal(cur.CategoryList, saved.CategoryList) {
			t.Fatalf("in-memory config must match the saved row: title=%q categories=%q",
				cur.Title, cur.CategoryList)
		}
	})

	t.Run("rename", func(t *testing.T) {
		a, st, cur := newRound55CategoryApp(t)
		a.toggleBanCategory(cur, "央视")
		a.selectedFilter = "央视"
		afterRev := round55ConcurrentConfigWrite(t, st, cur, landChannel)

		if err := a.renameCategoryInConfig(cur, "央视", "新闻"); err != nil {
			t.Fatalf("renameCategoryInConfig after a concurrent write: %v", err)
		}
		saved := round55AssertSingleCommit(t, st, cur, afterRev)
		if got := round55ChannelField(saved.Channels, model.Channel.Group); got != "新闻,卫视,新闻" {
			t.Fatalf("channel groups = %q, want the concurrently landed channel renamed too", got)
		}
		if got := strings.Join(saved.CategoryList, ","); got != "新闻,卫视" {
			t.Fatalf("categories = %q, want 新闻,卫视", got)
		}
		if got := strings.Join(saved.BanCategoryList, ","); got != "新闻" {
			t.Fatalf("banned categories = %q, want the renamed one kept banned", got)
		}
		if a.selectedFilter != "新闻" {
			t.Fatalf("selectedFilter = %q, want it to follow the rename", a.selectedFilter)
		}
	})

	t.Run("delete", func(t *testing.T) {
		a, st, cur := newRound55CategoryApp(t)
		a.toggleBanCategory(cur, "央视")
		a.selectedFilter = "央视"
		afterRev := round55ConcurrentConfigWrite(t, st, cur, landChannel)

		if err := a.deleteCategoryInConfig(cur, "央视"); err != nil {
			t.Fatalf("deleteCategoryInConfig after a concurrent write: %v", err)
		}
		saved := round55AssertSingleCommit(t, st, cur, afterRev)
		want := model.DefaultUncategorizedGroup + ",卫视," + model.DefaultUncategorizedGroup
		if got := round55ChannelField(saved.Channels, model.Channel.Group); got != want {
			t.Fatalf("channel groups = %q, want %q (the concurrently landed channel released too)", got, want)
		}
		if got := strings.Join(saved.CategoryList, ","); got != "卫视" {
			t.Fatalf("categories = %q, want 卫视", got)
		}
		if len(saved.BanCategoryList) != 0 {
			t.Fatalf("banned categories = %q, want the deleted one dropped", saved.BanCategoryList)
		}
		if a.selectedFilter != "" {
			t.Fatalf("selectedFilter = %q, want it cleared with the category", a.selectedFilter)
		}
	})

	t.Run("add is re-validated on the reloaded row", func(t *testing.T) {
		a, st, cur := newRound55CategoryApp(t)
		afterRev := round55ConcurrentConfigWrite(t, st, cur, func(cp *model.Config) {
			cp.CategoryList = append(cp.CategoryList, "新分类")
		})

		err := a.addCategoryToConfig(cur, "新分类")
		if err == nil || err.Error() != "分类已存在" {
			t.Fatalf("adding a category that landed concurrently = %v, want 分类已存在", err)
		}
		saved, err := st.GetConfig(cur.ID)
		if err != nil {
			t.Fatalf("GetConfig: %v", err)
		}
		if saved.Rev != afterRev {
			t.Fatalf("a rejected add must write nothing: sqlite rev %d, want %d", saved.Rev, afterRev)
		}
		if got := strings.Join(saved.CategoryList, ","); got != "央视,卫视,新分类" {
			t.Fatalf("categories = %q, want the category present exactly once", got)
		}
	})

	t.Run("without a store", func(t *testing.T) {
		a := newAppWithStore(nil)
		t.Cleanup(a.shutdown)
		cfg := &model.Config{
			ID:           "cfg-r55-memory",
			Title:        "内存配置",
			Type:         model.ConfigTypeLocal,
			CategoryList: []string{"央视", "卫视"},
			Channels: []model.Channel{
				round55Channel(1, "央视一套", "央视"),
				round55Channel(2, "卫视一套", "卫视"),
			},
		}
		cfg.NormalizeDefaults()
		a.configs = []*model.Config{cfg}
		a.selectedFilter = "央视"

		if err := a.addCategoryToConfig(cfg, "新分类"); err != nil {
			t.Fatalf("addCategoryToConfig: %v", err)
		}
		if err := a.renameCategoryInConfig(cfg, "央视", "新闻"); err != nil {
			t.Fatalf("renameCategoryInConfig: %v", err)
		}
		if err := a.deleteCategoryInConfig(cfg, "新分类"); err != nil {
			t.Fatalf("deleteCategoryInConfig: %v", err)
		}
		if got := strings.Join(cfg.CategoryList, ","); got != "新闻,卫视" {
			t.Fatalf("categories = %q, want 新闻,卫视", got)
		}
		if got := round55ChannelField(cfg.Channels, model.Channel.Group); got != "新闻,卫视" {
			t.Fatalf("channel groups = %q, want 新闻,卫视", got)
		}
		if a.selectedFilter != "新闻" {
			t.Fatalf("selectedFilter = %q, want it to follow the rename", a.selectedFilter)
		}
	})
}

func TestRound55ReorderConfigSkipsHiddenArchivedConfigs(t *testing.T) {
	a, st := round55App(t)
	round55SaveConfigs(t, a,
		round55Config("arc-top", "归档甲", true),
		round55Config("first", "可见甲", false),
		round55Config("arc-mid", "归档乙", true),
		round55Config("last", "可见丙", false),
		round55Config("arc-bottom", "归档丁", true),
	)
	// With archived configs hidden the page lists 可见甲 and 可见丙 only.
	a.showArchivedConfigs = false
	const initial = "arc-top,first,arc-mid,last,arc-bottom"
	round55AssertConfigOrder(t, a, st, "initial", initial)

	if got := a.configMoveTarget("first", -1); got != -1 {
		t.Fatalf("the first listed config must have no 上移 target, got index %d", got)
	}
	a.moveConfigOrder("first", -1)
	round55AssertConfigOrder(t, a, st, "上移 on the first listed config", initial)

	if got := a.configMoveTarget("last", 1); got != -1 {
		t.Fatalf("the last listed config must have no 下移 target, got index %d", got)
	}
	a.moveConfigOrder("last", 1)
	round55AssertConfigOrder(t, a, st, "下移 on the last listed config", initial)

	// 上移 swaps with the previous listed config and leaves the archived row where it is.
	if got := a.configMoveTarget("last", -1); got != 1 {
		t.Fatalf("上移 target of 可见丙 = index %d, want 1 (可见甲, past the archived row)", got)
	}
	a.moveConfigOrder("last", -1)
	round55AssertConfigOrder(t, a, st, "上移 past a hidden archived config", "arc-top,last,arc-mid,first,arc-bottom")

	// Listed again, archived configs are plain neighbors.
	a.showArchivedConfigs = true
	if got := a.configMoveTarget("last", -1); got != 0 {
		t.Fatalf("上移 target of 可见丙 with archived listed = index %d, want 0 (归档甲)", got)
	}
	a.moveConfigOrder("last", -1)
	round55AssertConfigOrder(t, a, st, "上移 with archived configs listed", "last,arc-top,arc-mid,first,arc-bottom")
	a.moveConfigOrder("first", 1)
	round55AssertConfigOrder(t, a, st, "下移 with archived configs listed", "last,arc-top,arc-mid,arc-bottom,first")

	a.moveConfigOrder("missing", -1)
	a.moveConfigOrder("first", 0)
	round55AssertConfigOrder(t, a, st, "unknown config and zero delta", "last,arc-top,arc-mid,arc-bottom,first")
}

func TestRound55ReorderConfigSkipsSearchFilteredConfigs(t *testing.T) {
	a, st := round55App(t)
	round55SaveConfigs(t, a,
		round55Config("news-a", "News-A", false),
		round55Config("sports", "Sports", false),
		round55Config("news-b", "News-B", false),
		round55Config("culture", "Culture", false),
	)
	// The search narrows the page to News-A and News-B.
	a.cfgSearchQuery = "news"

	a.moveConfigOrder("news-a", 1)
	round55AssertConfigOrder(t, a, st, "下移 past a filtered-out config", "news-b,sports,news-a,culture")

	a.moveConfigOrder("news-a", 1)
	round55AssertConfigOrder(t, a, st, "下移 on the last listed config", "news-b,sports,news-a,culture")
	a.moveConfigOrder("news-b", -1)
	round55AssertConfigOrder(t, a, st, "上移 on the first listed config", "news-b,sports,news-a,culture")

	// Without a search Sports is a neighbor again.
	a.cfgSearchQuery = ""
	a.moveConfigOrder("news-a", -1)
	round55AssertConfigOrder(t, a, st, "上移 without a search", "news-b,news-a,sports,culture")
}

func TestRound55ReorderConfigControlsFollowListedEdges(t *testing.T) {
	a, st := round55App(t)
	round55SaveConfigs(t, a,
		round55Config("arc-top", "归档甲", true),
		round55Config("first", "可见甲", false),
		round55Config("other", "其他源", false),
		round55Config("last", "可见乙", false),
		round55Config("arc-bottom", "归档乙", true),
	)
	a.activeTab = "configs"
	a.showArchivedConfigs = false
	view := ui.NewTester(a.view, fallbackWindowWidth, fallbackWindowHeight)

	assertOrder := func(step, want string) {
		t.Helper()
		round55AssertConfigOrder(t, a, st, step, want)
	}
	openMenu := func(title string) {
		t.Helper()
		view.Frame()
		if err := view.Click("配置操作：" + title); err != nil {
			t.Fatalf("open the menu of %s: %v", title, err)
		}
		if menu := view.Menu(); !slices.Contains(menu, "上移") || !slices.Contains(menu, "下移") {
			t.Fatalf("menu of %s = %q, want 上移 and 下移", title, menu)
		}
	}
	assertDisabled := func(title, item string) {
		t.Helper()
		if err := view.ChooseMenuItem(item); err == nil {
			t.Fatalf("%s must be disabled for %s", item, title)
		}
	}
	choose := func(item string) {
		t.Helper()
		if err := view.ChooseMenuItem(item); err != nil {
			t.Fatalf("choose %s: %v", item, err)
		}
	}
	assertChevrons := func(step string, wantUp, wantDown []bool) {
		t.Helper()
		if got := round55DisabledStates(round55Controls(view, "上移")); !slices.Equal(got, wantUp) {
			t.Fatalf("%s: 上移 chevrons disabled = %v, want %v", step, got, wantUp)
		}
		if got := round55DisabledStates(round55Controls(view, "下移")); !slices.Equal(got, wantDown) {
			t.Fatalf("%s: 下移 chevrons disabled = %v, want %v", step, got, wantDown)
		}
	}

	// A search narrows the page to 可见甲 and 可见乙.
	a.cfgSearchQuery = "可见"
	openMenu("可见甲")
	assertDisabled("可见甲", "上移")
	choose("下移")
	assertOrder("下移 past a filtered-out config", "arc-top,last,other,first,arc-bottom")
	openMenu("可见甲")
	assertDisabled("可见甲", "下移")
	view.CloseMenu()

	// Without a search the page lists 可见乙, 其他源, 可见甲, between two hidden archived rows.
	a.cfgSearchQuery = ""
	openMenu("可见乙")
	assertDisabled("可见乙", "上移")
	choose("下移")
	assertOrder("下移 on the second listed config", "arc-top,other,last,first,arc-bottom")
	openMenu("可见甲")
	assertDisabled("可见甲", "下移")
	choose("上移")
	assertOrder("上移 on the third listed config", "arc-top,other,first,last,arc-bottom")

	// The edit-mode chevrons follow the same edges, in the order the page lists the configs.
	a.configsEditMode = true
	view.Frame()
	assertChevrons("archived hidden", []bool{true, false, false}, []bool{false, false, true})
	// The chevrons share a name, so click the enabled 上移 of 可见甲 (second listed) by its box.
	up := round55Controls(view, "上移")[1]
	view.ClickAt(up.Bounds.X+up.Bounds.W/2, up.Bounds.Y+up.Bounds.H/2)
	assertOrder("chevron 上移 on 可见甲", "arc-top,first,other,last,arc-bottom")

	// Listing the archived rows makes them plain neighbors again.
	a.showArchivedConfigs = true
	view.Frame()
	assertChevrons("archived listed", []bool{true, false, false, false, false}, []bool{false, false, false, false, true})
}

func TestRound55ReorderChannelSkipsBannedCategoryChannels(t *testing.T) {
	a, st := round55App(t)
	cfg := &model.Config{
		ID:              "cfg-r55-channels",
		Title:           "频道排序",
		Type:            model.ConfigTypeLocal,
		BanCategoryList: []string{"隐藏"},
		Channels: []model.Channel{
			round55Channel(1, "隐藏甲", "隐藏"),
			round55Channel(2, "频道一", "可见"),
			round55Channel(3, "隐藏乙", "隐藏"),
			round55Channel(4, "隐藏丙", "隐藏"),
			round55Channel(5, "频道二", "可见"),
			round55Channel(6, "频道三", "可见"),
			round55Channel(7, "隐藏丁", "隐藏"),
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cur := a.findConfigByID(cfg.ID)
	if !slices.Equal(cur.BanCategoryList, []string{"隐藏"}) {
		t.Fatalf("banned categories = %q, want the hidden category persisted", cur.BanCategoryList)
	}
	entryID := func(name string) string {
		t.Helper()
		i := slices.IndexFunc(cur.Channels, func(ch model.Channel) bool { return ch.Name() == name })
		if i < 0 {
			t.Fatalf("channel %q not found", name)
		}
		return cur.Channels[i].EntryID()
	}
	move := func(step, name string, delta int, want string) {
		t.Helper()
		if err := a.moveChannelOrderInConfig(cur.ID, entryID(name), delta); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		round55AssertChannelOrder(t, st, cur, step, want)
	}

	// The page lists 频道一, 频道二, 频道三 only.
	const initial = "隐藏甲,频道一,隐藏乙,隐藏丙,频道二,频道三,隐藏丁"
	move("上移 on the first listed channel", "频道一", -1, initial)
	move("下移 on the last listed channel", "频道三", 1, initial)

	move("上移 past hidden channels", "频道二", -1, "隐藏甲,频道二,隐藏乙,隐藏丙,频道一,频道三,隐藏丁")
	move("下移 between adjacent listed channels", "频道一", 1, "隐藏甲,频道二,隐藏乙,隐藏丙,频道三,频道一,隐藏丁")
	move("上移 past hidden channels", "频道三", -1, "隐藏甲,频道三,隐藏乙,隐藏丙,频道二,频道一,隐藏丁")
	move("上移 between adjacent listed channels", "频道一", -1, "隐藏甲,频道三,隐藏乙,隐藏丙,频道一,频道二,隐藏丁")
	move("下移 on the last listed channel", "频道二", 1, "隐藏甲,频道三,隐藏乙,隐藏丙,频道一,频道二,隐藏丁")

	// Shown again, the hidden category is a plain neighbor.
	a.toggleBanCategory(cur, "隐藏")
	move("下移 with the category shown again", "频道二", 1, "隐藏甲,频道三,隐藏乙,隐藏丙,频道一,隐藏丁,频道二")
}

func TestRound55ReorderChannelRetargetsOnTheRowReloadedAfterCASConflict(t *testing.T) {
	a, st := round55App(t)
	cfg := &model.Config{
		ID:    "cfg-r55-channels-cas",
		Title: "频道排序并发",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			round55Channel(1, "频道甲", "分组一"),
			round55Channel(2, "频道乙", "分组二"),
			round55Channel(3, "频道丙", "分组一"),
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cur := a.findConfigByID(cfg.ID)
	entryC := cur.Channels[2].EntryID()

	// Another writer hides 分组二 after the app took its copy: the stale neighbor 频道乙 is gone.
	afterRev := round55ConcurrentConfigWrite(t, st, cur, func(cp *model.Config) {
		cp.BanCategoryList = []string{"分组二"}
	})
	if err := a.moveChannelOrderInConfig(cur.ID, entryC, -1); err != nil {
		t.Fatalf("moveChannelOrderInConfig after a concurrent write: %v", err)
	}
	round55AssertChannelOrder(t, st, cur, "上移 past a channel hidden by the concurrent write", "频道丙,频道乙,频道甲")
	round55AssertSingleCommit(t, st, cur, afterRev)
	if !slices.Equal(cur.BanCategoryList, []string{"分组二"}) {
		t.Fatalf("banned categories = %q, want the concurrently saved one", cur.BanCategoryList)
	}
}

func TestRound55ReorderChannelMenuFollowsListedEdges(t *testing.T) {
	a, _ := round55App(t)
	a.activeTab = "channels"
	a.settings.listStyle = "简洁"
	cfg := &model.Config{
		ID:              "cfg-r55-ch-menu",
		Title:           "频道菜单",
		Type:            model.ConfigTypeLocal,
		BanCategoryList: []string{"隐藏"},
		Channels: []model.Channel{
			round55Channel(1, "隐藏甲", "隐藏"),
			round55Channel(2, "频道一", "可见"),
			round55Channel(3, "隐藏乙", "隐藏"),
			round55Channel(4, "频道二", "可见"),
			round55Channel(5, "隐藏丙", "隐藏"),
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cur := a.findConfigByID(cfg.ID)
	view := ui.NewTester(a.renderChannelsPage, 900, 600)

	openMenu := func(name string) {
		t.Helper()
		a.channelMenuOpenKey = ""
		view.Frame()
		if err := view.Click("更多操作：" + name); err != nil {
			t.Fatalf("open the menu of %s: %v", name, err)
		}
		if menu := view.Menu(); !slices.Contains(menu, "上移") || !slices.Contains(menu, "下移") {
			t.Fatalf("menu of %s = %q, want 上移 and 下移", name, menu)
		}
	}
	assertDisabled := func(name, item string) {
		t.Helper()
		if err := view.ChooseMenuItem(item); err == nil {
			t.Fatalf("%s must be disabled for %s", item, name)
		}
	}
	choose := func(item string) {
		t.Helper()
		if err := view.ChooseMenuItem(item); err != nil {
			t.Fatalf("choose %s: %v", item, err)
		}
	}
	assertOrder := func(step, want string) {
		t.Helper()
		if got := round55ChannelField(cur.Channels, model.Channel.Name); got != want {
			t.Fatalf("%s: channel order = %q, want %q", step, got, want)
		}
	}

	// 频道一 is listed first although a hidden channel precedes it.
	openMenu("频道一")
	assertDisabled("频道一", "上移")
	choose("下移")
	assertOrder("下移 past a hidden channel", "隐藏甲,频道二,隐藏乙,频道一,隐藏丙")

	// 频道一 is now listed last although a hidden channel follows it.
	openMenu("频道一")
	assertDisabled("频道一", "下移")
	choose("上移")
	assertOrder("上移 past a hidden channel", "隐藏甲,频道一,隐藏乙,频道二,隐藏丙")
}
