package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/preview"
)

// r58afTextFits fails unless every visible occurrence of text lies inside a w×h window.
// Labels scrolled out of a list stay in the label set with no area, and are not visible.
func r58afTextFits(t *testing.T, view *ui.Tester, text string, w, h float32) {
	t.Helper()
	r, ok := view.Find(text)
	if !ok {
		t.Fatalf("expected %q to render, texts=%q", text, view.Texts())
	}
	if r.W <= 0 || r.H <= 0 {
		return
	}
	if r.X < 0 || r.Y < 0 || r.X+r.W > w+0.5 || r.Y+r.H > h+0.5 {
		t.Fatalf("%q at %+v spills out of the %vx%v window", text, r, w, h)
	}
}

// r58afClickConfirm clicks the destructive confirmation's 确认删除 button. The dialog title names
// the deletion rather than the button, so the label is unique.
func r58afClickConfirm(t *testing.T, view *ui.Tester) {
	t.Helper()
	if err := view.Click("确认删除"); err != nil {
		t.Fatalf("click 确认删除: %v", err)
	}
}

// Round 58 audit (#1 / #3 P0-3): 删除选中 on the Channels page never deletes on the first click.
// It opens a confirmation that 取消 leaves the channels and selection untouched, and only
// 确认删除 removes the listed channels and clears the selection.
func TestRound58PagesAuditBatchDeleteConfirmChannels(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = false
	extra.batchDeleteIDs = nil
	extra.batchDeleteFav = false

	firstID := cur.Channels[0].EntryID()
	a.batchSelected[firstID] = true

	view := ui.NewTester(a.renderChannelsPage, 1000, 720)
	view.Frame()
	if !view.HasText("已选 1 / 3 个频道") {
		t.Fatalf("expected one selected channel, texts=%q", view.Texts())
	}
	if err := view.Click("删除选中"); err != nil {
		t.Fatalf("click 删除选中: %v", err)
	}
	view.Frame()
	if !extra.batchDeleteConfirmOpen {
		t.Fatal("删除选中 must ask before deleting")
	}
	if !view.HasText("删除后无法恢复") || !view.HasText("删除选中频道？") || !view.HasText("确认删除") || !view.HasText("取消") {
		t.Fatalf("expected the delete confirmation, texts=%q", view.Texts())
	}
	if len(cur.Channels) != 3 {
		t.Fatalf("channels deleted before confirmation: %d left", len(cur.Channels))
	}

	// 取消 keeps every channel and the selection, so the user can retry or leave the mode.
	if err := view.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	view.Frame()
	if extra.batchDeleteConfirmOpen {
		t.Fatal("取消 must close the confirmation")
	}
	if len(cur.Channels) != 3 {
		t.Fatalf("取消 deleted channels: %d left", len(cur.Channels))
	}
	if !a.batchSelected[firstID] {
		t.Fatal("取消 must keep the batch selection")
	}
	if view.HasText("确认删除") {
		t.Fatalf("the confirmation must be gone after 取消, texts=%q", view.Texts())
	}

	// 确认删除 deletes exactly the listed channel and clears the selection.
	if err := view.Click("删除选中"); err != nil {
		t.Fatalf("reopen the confirmation: %v", err)
	}
	view.Frame()
	r58afClickConfirm(t, view)
	view.Frame()
	if len(cur.Channels) != 2 {
		t.Fatalf("channels after 确认删除 = %d, want 2", len(cur.Channels))
	}
	if slices.ContainsFunc(cur.Channels, func(ch model.Channel) bool { return ch.EntryID() == firstID }) {
		t.Fatal("确认删除 must remove the selected channel")
	}
	if len(a.batchSelected) != 0 {
		t.Fatalf("确认删除 must clear the selection, got %v", a.batchSelected)
	}
	if extra.batchDeleteConfirmOpen {
		t.Fatal("确认删除 must close the confirmation")
	}
}

// Round 58 audit (#1 / #3 P0-3): the Favorites batch bar asks too, through the same guarded
// confirmation, and 取消 leaves SQLite and memory as they were.
func TestRound58PagesAuditBatchDeleteConfirmFavorites(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.activeTab = "favorites"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = false
	extra.batchDeleteIDs = nil

	view := ui.NewTester(a.renderFavoritesPage, 1000, 720)
	view.Frame()
	if !view.HasText("已选 0 / 2 个频道") {
		t.Fatalf("expected the favorites batch bar, texts=%q", view.Texts())
	}
	if err := view.Click("收藏甲"); err != nil {
		t.Fatalf("select 收藏甲: %v", err)
	}
	view.Frame()
	if err := view.Click("删除选中"); err != nil {
		t.Fatalf("click 删除选中: %v", err)
	}
	view.Frame()
	if !extra.batchDeleteConfirmOpen || !extra.batchDeleteFav {
		t.Fatal("favorites 删除选中 must ask first")
	}
	if len(a.favorites) != 2 {
		t.Fatalf("favorites deleted before confirmation: %d left", len(a.favorites))
	}
	if err := view.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	view.Frame()
	if len(a.favorites) != 2 {
		t.Fatalf("取消 deleted favorites: %d left", len(a.favorites))
	}

	if err := view.Click("删除选中"); err != nil {
		t.Fatalf("reopen the favorites confirmation: %v", err)
	}
	view.Frame()
	r58afClickConfirm(t, view)
	view.Frame()
	if len(a.favorites) != 1 || a.favorites[0].Channel.Name() != "收藏乙" {
		t.Fatalf("surviving favorites = %+v, want [收藏乙]", a.favorites)
	}
}

// Round 58 audit (#1 / #3 P0-3): deleting a category takes two steps. The first click on the
// trash icon only arms the confirmation and the second click is the one that deletes.
func TestRound58PagesAuditCategoryDeleteTwoStep(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	a.openCategoryManageModal(cur)
	extra := a.pagesExtra()
	view := ui.NewTester(a.renderCategoryManageModal, 800, 700)
	view.Frame()
	if !view.HasText("频道分类") {
		t.Fatalf("expected the category modal, texts=%q", view.Texts())
	}
	if !slices.Contains(cur.CategoryList, "央视") {
		t.Fatalf("category list = %v, want 央视", cur.CategoryList)
	}

	// The trash icon has no visible label, so scan the row's action cluster: the growing name
	// column pushes the pause of icons against the 36-wide switch at the modal's right edge.
	nameRect, ok := view.Find("央视")
	if !ok {
		t.Fatalf("expected the 央视 row, texts=%q", view.Texts())
	}
	doneRect, ok := view.Find("完成")
	if !ok {
		t.Fatalf("expected the modal close button, texts=%q", view.Texts())
	}
	rowY := nameRect.Y + nameRect.H/2 + 8
	innerRight := doneRect.X + doneRect.W + 7 - 13 // content right, minus the list block's padding
	var trashX float32
	armed := false
	for x := innerRight - 100; x <= innerRight-30 && !armed; x += 2 {
		hadBan := slices.Contains(cur.BanCategoryList, "央视")
		view.ClickAt(x, rowY)
		view.Frame()
		if extra.catDeleteConfirmName == "央视" {
			trashX, armed = x, true
			break
		}
		if a.catRenameOrig != "" {
			// The scan crossed the rename icon: back out of the editor and keep looking right.
			if err := view.Click("取消"); err != nil {
				a.catRenameOrig = ""
			}
			view.Frame()
		}
		if slices.Contains(cur.BanCategoryList, "央视") != hadBan {
			a.toggleBanCategory(cur, "央视")
			view.Frame()
		}
	}
	if !armed {
		t.Fatalf("no trash icon armed the category delete in the row, texts=%q", view.Texts())
	}
	if !view.HasText("确认删除") || !view.HasText("取消") {
		t.Fatalf("expected the inline confirmation, texts=%q", view.Texts())
	}
	if !slices.Contains(cur.CategoryList, "央视") {
		t.Fatal("the first click must not delete the category")
	}

	// 取消 backs out and leaves the category alone.
	if err := view.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	view.Frame()
	if extra.catDeleteConfirmName != "" {
		t.Fatalf("取消 must clear the confirmation, got %q", extra.catDeleteConfirmName)
	}
	if !slices.Contains(cur.CategoryList, "央视") {
		t.Fatal("取消 must not delete the category")
	}

	// A fresh trash click and 确认删除 remove it.
	view.ClickAt(trashX, rowY)
	view.Frame()
	if extra.catDeleteConfirmName != "央视" {
		t.Fatalf("second arm failed, got %q", extra.catDeleteConfirmName)
	}
	if err := view.Click("确认删除"); err != nil {
		t.Fatalf("click 确认删除: %v", err)
	}
	view.Frame()
	if slices.Contains(cur.CategoryList, "央视") {
		t.Fatalf("category list = %v, want 央视 deleted", cur.CategoryList)
	}
	if extra.catDeleteConfirmName != "" {
		t.Fatal("确认删除 must clear the confirmation")
	}
}

// Round 58 audit (#1 / #3 P0-4): the category modal fits a 720×480 window instead of running off
// the bottom and right edges with its fixed 480-wide column and 280-high list.
func TestRound58PagesAuditCategoryModalFitsSmallWindow(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	a.openCategoryManageModal(cur)
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("扩展分类%02d", i)
		cur.CategoryList = append(cur.CategoryList, name)
	}
	view := ui.NewTester(a.renderCategoryManageModal, 720, 480)
	view.Frame()
	for _, text := range []string{"频道分类", "完成", "搜索分类", "全部启用", "全部禁用", "新增分类", "央视", "卫视", "影视", "扩展分类00", "扩展分类11"} {
		r58afTextFits(t, view, text, 720, 480)
	}
}

// Round 58 audit (#1 / #3 P1-6): the search page resets strip limits on every new query, starts
// each strip at 20 cards, expands by 20, and summarizes what it found above the results.
func TestRound58PagesAuditSearchStripResetsAndSummarizes(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	for i := 0; i < 22; i++ {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("扩展%02d一套", i),
			model.KeyURL:        fmt.Sprintf("http://live.example/r58-ext-%02d.m3u8", i),
			model.KeyGroupTitle: "扩展",
		}
		ch.EnsureKey()
		cur.Channels = append(cur.Channels, ch)
	}
	a.bumpConfigRev(cur.ID)
	a.searchStripLimit = nil
	a.globalSearchQuery = "一套"
	extra := a.pagesExtra()
	extra.globalSearchQuerySeen = ""

	view := ui.NewTester(a.renderSearchPage, 900, 600)
	view.Frame()
	if !view.HasText("找到 25 个频道 · 1 个配置") {
		t.Fatalf("expected the result summary, texts=%q", view.Texts())
	}
	if !view.HasText("剩余 5 个频道") {
		t.Fatalf("expected the first strip to hold 20 of 25 hits, texts=%q", view.Texts())
	}
	if got := a.searchStripLimit; got != nil && got[cur.ID] > 20 {
		t.Fatalf("a new query must start at 20 per strip, got %v", got)
	}
	if err := view.Click("展开更多 (+5)"); err != nil {
		t.Fatalf("click 展开更多: %v", err)
	}
	view.Frame()
	if got := a.searchStripLimit[cur.ID]; got != 40 {
		t.Fatalf("expanding must raise the strip limit by 20, limit = %d want 40", got)
	}
	if view.HasText("剩余 5 个频道") {
		t.Fatalf("expanded strip must show all hits, texts=%q", view.Texts())
	}

	// A different query is a different result set: the old 25-card limit must not survive it.
	a.globalSearchQuery = "央视"
	view.Frame()
	if a.searchStripLimit != nil {
		t.Fatalf("a query change must reset strip limits, got %v", a.searchStripLimit)
	}
	if !view.HasText("找到 1 个频道 · 1 个配置") {
		t.Fatalf("expected the narrowed summary, texts=%q", view.Texts())
	}
}

// Round 58 audit (#1 / #3 P0-2/P1-6): the Channels page projection is reused across frames and
// rebuilt only when the config generation, the filter or the query changes.
func TestRound58PagesAuditHomeProjectionCacheReuseAndInvalidation(t *testing.T) {
	a, _, _ := round58Seed(t)
	cur := a.findConfigByID("cfg-r58-pages")
	if cur == nil {
		t.Fatal("seed config missing")
	}
	a.searchQuery = ""
	a.selectedFilter = ""

	ids1 := a.homeChannelsProjection(cur).itemIDs
	if len(ids1) != 3 {
		t.Fatalf("projection holds %d channels, want 3", len(ids1))
	}
	ids2 := a.homeChannelsProjection(cur).itemIDs
	if &ids1[0] != &ids2[0] {
		t.Fatal("an unchanged config must reuse the cached projection")
	}
	second := a.homeChannelsProjection(cur)
	if got := second.indexOf(cur.Channels[1].EntryID()); got != 1 {
		t.Fatalf("indexOf(channel 2) = %d, want 1", got)
	}
	if got := second.indexOf("missing-entry"); got != -1 {
		t.Fatalf("indexOf(missing) = %d, want -1", got)
	}

	// A generation bump rebuilds it, and a query narrows the rebuilt list.
	a.bumpConfigRev(cur.ID)
	ids3 := a.homeChannelsProjection(cur).itemIDs
	if &ids2[0] == &ids3[0] {
		t.Fatal("bumpConfigRev must invalidate the cached projection")
	}
	a.searchQuery = "央视"
	fourth := a.homeChannelsProjection(cur)
	if len(fourth.items) != 1 || fourth.items[0].Name() != "央视一套" {
		t.Fatalf("query projection = %+v, want just 央视一套", fourth.items)
	}
	a.searchQuery = ""
	restored := a.homeChannelsProjection(cur)
	if len(restored.items) != 3 {
		t.Fatalf("clearing the query must restore all channels, got %d", len(restored.items))
	}

	// The probe key is memoized per (config, generation, network settings) and entry.
	extra := a.pagesExtra()
	extra.probeKeys = nil
	ch := cur.Channels[0]
	eid := ch.EntryID()
	k1 := a.channelProbeCacheKeyCached(cur, ch, eid)
	if len(extra.probeKeys) != 1 {
		t.Fatalf("memoized %d probe keys, want 1", len(extra.probeKeys))
	}
	if k2 := a.channelProbeCacheKeyCached(cur, ch, eid); k2 != k1 || len(extra.probeKeys) != 1 {
		t.Fatalf("second probe key = %q (keys=%d), want the memoized %q", k2, len(extra.probeKeys), k1)
	}
	a.bumpConfigRev(cur.ID)
	if _ = a.channelProbeCacheKeyCached(cur, ch, eid); len(extra.probeKeys) != 2 {
		t.Fatalf("a generation bump must memoize a fresh probe key, keys = %d", len(extra.probeKeys))
	}
}

// Round 58 audit (#1 / #3 P0-1/P0-5): closed confirmations claim no keys, so the pages under
// them build cleanly, and pageModalOpen knows about every dialog the pages can open.
func TestRound58PagesAuditClosedModalsDoNotStealKeys(t *testing.T) {
	a, _, _ := round58Seed(t)
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = false
	extra.batchDeleteIDs = nil
	a.configsBatchDeleteOpen = false
	a.catModalOpen = false
	a.batchMoveModalOpen = false
	a.detailChModalOpen = false

	// Rendering every page twice with its dialogs closed must stay panic-free under the strict
	// tester, which panics on a duplicate key.
	for _, render := range []func(*ui.Context){
		func(c *ui.Context) { a.activeTab = "channels"; a.renderChannelsPage(c) },
		func(c *ui.Context) { a.activeTab = "favorites"; a.renderFavoritesPage(c) },
		func(c *ui.Context) { a.activeTab = "configs"; a.renderConfigsPage(c) },
	} {
		view := ui.NewTester(render, 900, 700)
		view.Frame()
		view.Frame()
	}

	// The batch delete alert opens and closes without leaving its key behind for the list.
	a.configsEditMode = true
	a.configsBatchDeleteOpen = true
	a.configsBatchDeleteIDs = []string{"cfg-r58-pages"}
	view := ui.NewTester(a.renderConfigsPage, 900, 700)
	view.Frame()
	if !view.HasText("删除选中配置？") {
		t.Fatalf("expected the configs confirmation, texts=%q", view.Texts())
	}
	if err := view.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	view.Frame()
	if a.configsBatchDeleteOpen {
		t.Fatal("取消 must close the configs confirmation")
	}
	if a.findConfigByID("cfg-r58-pages") == nil {
		t.Fatal("取消 must keep the config")
	}
	view.Frame()

	// The empty Configs page keys its centered column too, so a closed alert's key has nowhere
	// to land on the empty state.
	a.configs = nil
	emptyView := ui.NewTester(a.renderConfigsPage, 900, 700)
	emptyView.Frame()
	emptyView.Frame()
	if !emptyView.HasText("请点击右上角添加按钮添加配置") {
		t.Fatalf("expected the empty Configs state, texts=%q", emptyView.Texts())
	}

	// pageModalOpen covers the dialogs that live outside the app's older modal flags.
	checks := []struct {
		name string
		set  func(bool)
	}{
		{"lan", func(v bool) { a.lanModalOpen = v }},
		{"add", func(v bool) { a.addModalOpen = v }},
		{"scan", func(v bool) { a.scanModalOpen = v }},
		{"batch-delete", func(v bool) { extra.batchDeleteConfirmOpen = v }},
	}
	for _, tc := range checks {
		tc.set(true)
		if !a.pageModalOpen() {
			t.Fatalf("pageModalOpen must see the %s dialog", tc.name)
		}
		tc.set(false)
		if a.pageModalOpen() {
			t.Fatalf("pageModalOpen must clear the %s dialog", tc.name)
		}
	}
}

// r58afLeakyAlert reproduces the closed-alert key leak the pages guard against: keying a dialog
// that builds nothing leaves its key to the next unkeyed sibling, so a later keyed element
// collides with it.
func r58afLeakyAlert(c *ui.Context) {
	open := false
	ui.AlertDialog(c.Key("r58af-alert"), &open, "标题", "内容", "确定")
	ui.Text(c, "邻居")
	ui.Column(c.Key("r58af-alert")).FillWidth().Children(func() {
		ui.Text(c, "列")
	})
}

// Round 58 audit (#1 / #3 P0-1): the strict tester flags the unguarded pattern, which is why the
// pages only key their dialogs while they are open.
func TestRound58PagesAuditKeyLeakPatternIsDetected(t *testing.T) {
	msg := func() (recovered string) {
		defer func() { recovered, _ = recover().(string) }()
		view := ui.NewTester(r58afLeakyAlert, 300, 200)
		view.Frame()
		return ""
	}()
	if !strings.Contains(msg, "r58af-alert") {
		t.Fatalf("the strict tester must flag the leaked key, recovered %q", msg)
	}
}

// r58afWait fails the test when ch does not close within a generous timeout.
func r58afWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// r58afMutateLanguage rewrites lang in a loop until the returned stop function is called, so a
// worker that reads a.settings off the UI thread is caught by the race detector. stop is safe to
// call twice, so a failing test can also stop it from a cleanup.
func r58afMutateLanguage(lang *string) func() {
	stop := make(chan struct{})
	var once sync.Once
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		langs := []string{"简体中文", "English", "日本語"}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				*lang = langs[i%len(langs)]
			}
		}
	}()
	return func() {
		once.Do(func() { close(stop) })
		wg.Wait()
	}
}

// Round 58 audit A (#1 P0): clicking the batch-delete dialog's title must not arm its destructive
// button for Enter. A title click followed by Enter cancels, leaving every channel and the
// selection alone, while an explicit 确认删除 click deletes.
func TestRound58PagesAuditBatchDeleteDialogTitleThenEnterCancels(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = false
	extra.batchDeleteIDs = nil
	extra.batchDeleteFav = false

	firstID := cur.Channels[0].EntryID()
	a.batchSelected[firstID] = true

	view := ui.NewTester(a.renderChannelsPage, 1000, 720)
	view.Frame()
	if err := view.Click("删除选中"); err != nil {
		t.Fatalf("click 删除选中: %v", err)
	}
	view.Frame()
	if !view.HasText("删除选中频道？") {
		t.Fatalf("expected the guarded confirmation, texts=%q", view.Texts())
	}

	// Clicking the title moves the pointer focus; Enter must still choose 取消, never 确认删除.
	if err := view.Click("删除选中频道？"); err != nil {
		t.Fatalf("click the dialog title: %v", err)
	}
	view.Frame()
	view.Key(0, ui.KeyEnter)
	view.Frame()
	if len(cur.Channels) != 3 {
		t.Fatalf("Enter after a title click deleted channels: %d left", len(cur.Channels))
	}
	if extra.batchDeleteConfirmOpen {
		t.Fatal("Enter after a title click must cancel the confirmation")
	}
	if !a.batchSelected[firstID] {
		t.Fatal("canceling must keep the batch selection")
	}

	// Only the explicit 确认删除 click deletes the listed channel.
	if err := view.Click("删除选中"); err != nil {
		t.Fatalf("reopen the confirmation: %v", err)
	}
	view.Frame()
	r58afClickConfirm(t, view)
	view.Frame()
	if len(cur.Channels) != 2 {
		t.Fatalf("channels after 确认删除 = %d, want 2", len(cur.Channels))
	}
	if slices.ContainsFunc(cur.Channels, func(ch model.Channel) bool { return ch.EntryID() == firstID }) {
		t.Fatal("确认删除 must remove the selected channel")
	}
}

// Round 58 audit A (#1 P0): the Configs page uses the same guarded confirmation. Enter after a
// title click cancels, and only the explicit 确认删除 click deletes the captured configs.
func TestRound58PagesAuditConfigBatchDeleteDialogTitleThenEnterCancels(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.activeTab = "configs"

	second := &model.Config{ID: "cfg-r58-audit-second", Title: "审核第二配置", Type: model.ConfigTypeLocal}
	second.NormalizeDefaults()
	if err := a.saveAndActivateConfig(second, false); err != nil {
		t.Fatalf("save second config: %v", err)
	}
	a.configsEditMode = true
	a.configsEditSelected = map[string]bool{second.ID: true}
	a.configsBatchDeleteOpen = true
	a.configsBatchDeleteIDs = []string{second.ID}

	view := ui.NewTester(a.renderConfigsPage, 900, 700)
	view.Frame()
	if !view.HasText("删除选中配置？") {
		t.Fatalf("expected the guarded configs confirmation, texts=%q", view.Texts())
	}
	if err := view.Click("删除选中配置？"); err != nil {
		t.Fatalf("click the dialog title: %v", err)
	}
	view.Frame()
	view.Key(0, ui.KeyEnter)
	view.Frame()
	if a.configsBatchDeleteOpen {
		t.Fatal("Enter after a title click must cancel the configs confirmation")
	}
	if a.findConfigByID(second.ID) == nil {
		t.Fatal("Enter after a title click must not delete the config")
	}

	a.configsBatchDeleteOpen = true
	a.configsBatchDeleteIDs = []string{second.ID}
	view.Frame()
	r58afClickConfirm(t, view)
	view.Frame()
	if a.findConfigByID(second.ID) != nil {
		t.Fatal("确认删除 must delete the captured config")
	}
}

// Round 58 audit A (#2 P1): the network fingerprint encodes every proxy flag in a fixed position
// and every variable-length string with a length prefix, so the four proxy modes stay distinct
// even with identical proxy text, and moving text between fields changes the signature.
func TestRound58PagesAuditProxySignatureDistinguishesModes(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.customProxyType = "http"
	a.settings.customProxyAddr = "127.0.0.1:7890"

	modes := []struct {
		system, custom bool
	}{
		{false, false},
		{true, false},
		{false, true},
		{true, true},
	}
	sigs := make([]string, len(modes))
	for i, mode := range modes {
		a.settings.useSystemHTTPProxy = mode.system
		a.settings.useCustomProxy = mode.custom
		sigs[i] = a.pagesProbeNetSignature()
	}
	seen := make(map[string]int, len(sigs))
	for i, sig := range sigs {
		if j, ok := seen[sig]; ok {
			t.Fatalf("proxy modes %d and %d share the signature %q", j, i, sig)
		}
		seen[sig] = i
	}

	// Delimiters keep text from sliding across fields: "ab"+"c" and "a"+"bc" differ.
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false
	a.settings.customProxyType = "ab"
	a.settings.customProxyAddr = "c"
	moved := a.pagesProbeNetSignature()
	a.settings.customProxyType = "a"
	a.settings.customProxyAddr = "bc"
	if a.pagesProbeNetSignature() == moved {
		t.Fatal("moving a character between two proxy fields must change the signature")
	}

	// The memoized probe keys follow the signature, so switching proxy mode recomputes the card's
	// key instead of serving the previous route's cached one.
	cur := a.findConfigByID("cfg-r58-pages")
	ch := cur.Channels[0]
	eid := ch.EntryID()
	extra := a.pagesExtra()
	extra.probeKeys = nil
	extra.probeNetSig = ""
	a.settings.useSystemHTTPProxy = true
	a.settings.useCustomProxy = false
	_ = a.channelProbeCacheKeyCached(cur, ch, eid)
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = true
	extra.probeNetSig = ""
	_ = a.channelProbeCacheKeyCached(cur, ch, eid)
	if len(extra.probeKeys) != 2 {
		t.Fatalf("switching proxy mode must memoize under a new key, got %d entries", len(extra.probeKeys))
	}
}

// Round 58 audit A (#3 P1): the config list owns primary row clicks. A single click chooses the
// row, and Enter on the chosen row applies its config, as a double click does.
func TestRound58PagesAuditConfigRowSingleClickThenEnterApplies(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.activeTab = "configs"

	second := &model.Config{ID: "cfg-r58-audit-click", Title: "点击第二配置", Type: model.ConfigTypeLocal}
	second.NormalizeDefaults()
	if err := a.saveAndActivateConfig(second, false); err != nil {
		t.Fatalf("save second config: %v", err)
	}
	if a.activeConfigID != "cfg-r58-pages" {
		t.Fatalf("expected the first config active, got %q", a.activeConfigID)
	}
	extra := a.pagesExtra()
	extra.configsSelectedID = ""

	view := ui.NewTester(a.renderConfigsPage, 900, 700)
	view.Frame()
	title, ok := view.Find("点击第二配置")
	if !ok {
		t.Fatalf("config title not found, texts=%q", view.Texts())
	}
	// A click on the card's title text reaches the list row, which chooses it.
	view.ClickAt(title.X+6, title.Y+title.H/2)
	view.Frame()
	if extra.configsSelectedID != second.ID {
		t.Fatalf("a single click must choose its row, selected=%q want %q", extra.configsSelectedID, second.ID)
	}
	view.Key(0, ui.KeyEnter)
	view.Frame()
	if a.activeConfigID != second.ID {
		t.Fatalf("Enter on the chosen row must apply it, active=%q want %q", a.activeConfigID, second.ID)
	}
}

// Round 58 audit A (#4 P1): a logo picker that returns after the user closed the form and opened
// another channel must not write the file or the new form's logo; only the form that started the
// import takes the logo.
func TestRound58PagesAuditLateLogoImportLeavesNewFormAlone(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	dir := t.TempDir()
	prevDir := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = prevDir })

	src := filepath.Join(dir, "pick.png")
	if err := os.WriteFile(src, round58PNG(t, 32, 32), 0o600); err != nil {
		t.Fatalf("write source png: %v", err)
	}
	prevPick := pickLogoFile
	t.Cleanup(func() { pickLogoFile = prevPick })

	a.openAddChannelModalTab(cur.ID, 0)
	a.chFormName = "旧频道"
	a.chFormLogo = ""
	a.pendingToasts = nil

	entered := make(chan mygo.OpenDialogOptions, 1)
	release := make(chan []string, 1)
	pickLogoFile = func(opts mygo.OpenDialogOptions) ([]string, error) {
		entered <- opts
		return <-release, nil
	}
	scope := a.captureChannelLogoImport()
	done := make(chan struct{})
	go func() {
		a.runChannelLogoImport(scope)
		close(done)
	}()
	<-entered

	// The picker is still up when the user closes this form and opens another channel.
	a.closeAddChannelModal()
	a.openAddChannelModalTab(cur.ID, 1)
	a.chFormName = "新频道"
	release <- []string{src}
	r58afWait(t, done, "the stale logo import")

	if a.chFormLogo != "" {
		t.Fatalf("a stale picker result must not set the new form's logo, got %q", a.chFormLogo)
	}
	if a.chFormName != "新频道" {
		t.Fatalf("a stale picker result must not touch the new form, name = %q", a.chFormName)
	}
	// The import stores its logo in the user logo folder under a name derived from the channel;
	// a stale result must not add any file there for either channel.
	if entries, err := os.ReadDir(filepath.Join(dir, "kankan", "logos")); err == nil && len(entries) > 0 {
		t.Fatalf("a stale picker result must not store a logo, found %v", entries)
	}
	if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, "已取消台标导入") {
		t.Fatalf("expected a stale-import notice, toasts=%+v", a.pendingToasts)
	}

	// The same picker on the form it was started from still imports the logo.
	a.chFormLogo = ""
	a.pendingToasts = nil
	entered2 := make(chan mygo.OpenDialogOptions, 1)
	release2 := make(chan []string, 1)
	pickLogoFile = func(opts mygo.OpenDialogOptions) ([]string, error) {
		entered2 <- opts
		return <-release2, nil
	}
	scope2 := a.captureChannelLogoImport()
	done2 := make(chan struct{})
	go func() {
		a.runChannelLogoImport(scope2)
		close(done2)
	}()
	<-entered2
	release2 <- []string{src}
	r58afWait(t, done2, "the logo import")
	logosDir := filepath.Join(dir, "kankan", "logos")
	want := a.chFormLogo
	if want == "" || !strings.HasPrefix(want, logosDir) {
		t.Fatalf("chFormLogo = %q, want a file under %q", want, logosDir)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("the imported logo must be stored: %v", err)
	}
}

// Round 58 audit A (#5 P1): the logo import and the batch export snapshot their localized strings
// on the UI thread before their workers start, so changing the language while they run keeps
// their dialogs as they were and races with nothing.
func TestRound58PagesAuditLogoAndExportSnapshotLanguage(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	dir := t.TempDir()
	prevDir := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = prevDir })

	src := filepath.Join(dir, "pick.png")
	if err := os.WriteFile(src, round58PNG(t, 32, 32), 0o600); err != nil {
		t.Fatalf("write source png: %v", err)
	}
	prevPick := pickLogoFile
	t.Cleanup(func() { pickLogoFile = prevPick })

	a.openAddChannelModalTab(cur.ID, 0)
	a.chFormName = "语言快照频道"
	a.chFormLogo = ""

	entered := make(chan mygo.OpenDialogOptions, 1)
	release := make(chan []string, 1)
	pickLogoFile = func(opts mygo.OpenDialogOptions) ([]string, error) {
		entered <- opts
		return <-release, nil
	}
	scope := a.captureChannelLogoImport()
	done := make(chan struct{})
	go func() {
		a.runChannelLogoImport(scope)
		close(done)
	}()
	<-entered

	stop := r58afMutateLanguage(&a.settings.language)
	t.Cleanup(stop)
	release <- []string{src}
	r58afWait(t, done, "the logo import under a language change")
	stop()

	if scope.pickerTitle != "选择本地台标图片" || scope.pickerFilter != "台标图片" {
		t.Fatalf("the logo picker must snapshot the UI language, title=%q filter=%q", scope.pickerTitle, scope.pickerFilter)
	}
	if a.chFormLogo == "" {
		t.Fatal("the logo import must finish while the language changes")
	}

	// The batch export captures its save-dialog title the same way, before its worker starts.
	a.settings.language = "简体中文"
	prevSave := a.testSaveM3UDialog
	t.Cleanup(func() { a.testSaveM3UDialog = prevSave })
	saveEntered := make(chan mygo.SaveDialogOptions, 1)
	saveRelease := make(chan struct{})
	a.testSaveM3UDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		saveEntered <- opts
		<-saveRelease
		return "", nil
	}
	exportCfg := a.findConfigByID("cfg-r58-pages")
	exportTitle := a.locText("导出选中频道 M3U")
	exportCtx := a.baseContext()
	exportRequests := a.exportRequestSnapshot()
	exportWin := a.mainWindow()
	exportClone := shallowCloneConfig(exportCfg)
	exportChs := slices.Clone(exportCfg.Channels[:2])

	stop = r58afMutateLanguage(&a.settings.language)
	t.Cleanup(stop)
	exportDone := make(chan struct{})
	go func() {
		a.runExportSelectedChannelsM3U(exportCtx, exportRequests, exportWin, exportTitle, exportClone, exportChs)
		close(exportDone)
	}()
	opts := <-saveEntered
	close(saveRelease)
	r58afWait(t, exportDone, "the export worker to start")
	stop()

	if opts.Title != "导出选中频道 M3U" {
		t.Fatalf("the save dialog title must be the UI-thread snapshot, got %q", opts.Title)
	}
}

// r58afWaitUntil polls cond until it turns true, failing the test after the deadline.
func r58afWaitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Round 58 (APTV Ch. 1.1/1.2): the Channels page carries the top horizontal category strip,
// and a chip chooses the same filter the toolbar popover does, banned categories included.
func TestRound58PagesCategoryChipBarRendersAndFilters(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	a.settings.listStyle = "宫格"
	a.batchSelectMode = false
	a.selectedFilter = ""
	view := ui.NewTester(a.renderChannelsPage, 1100, 720)
	view.Frame()
	for _, chip := range []string{"分类：全部频道", "分类：央视", "分类：卫视", "分类：影视", "分类：未分类"} {
		if !view.HasText(chip) {
			t.Fatalf("category chip %q missing, texts=%q", chip, view.Texts())
		}
	}

	if err := view.Click("分类：卫视"); err != nil {
		t.Fatalf("click 分类：卫视: %v", err)
	}
	view.Frame()
	if a.selectedFilter != "卫视" {
		t.Fatalf("selectedFilter = %q, want 卫视", a.selectedFilter)
	}
	if _, ok := view.Find("播放 卫视一套"); !ok {
		t.Fatalf("the 卫视 chip must keep its channel, texts=%q", view.Texts())
	}
	if _, ok := view.Find("播放 央视一套"); ok {
		t.Fatalf("the 卫视 chip must filter other groups out, texts=%q", view.Texts())
	}
	if _, ok := view.Find("播放 影视一套"); ok {
		t.Fatalf("the 卫视 chip must filter other groups out, texts=%q", view.Texts())
	}

	if err := view.Click("分类：全部频道"); err != nil {
		t.Fatalf("click 分类：全部频道: %v", err)
	}
	view.Frame()
	if a.selectedFilter != "" {
		t.Fatalf("selectedFilter = %q, want the empty 全部频道 value", a.selectedFilter)
	}
	for _, name := range []string{"央视一套", "卫视一套", "影视一套"} {
		if !view.HasText(name) {
			t.Fatalf("全部频道 must list %q again, texts=%q", name, view.Texts())
		}
	}

	// A banned category leaves the strip, exactly as it leaves the toolbar popover.
	cur.BanCategoryList = []string{"影视"}
	a.bumpConfigRev(cur.ID)
	view.Frame()
	if view.HasText("分类：影视") {
		t.Fatalf("a banned category must not get a chip, texts=%q", view.Texts())
	}
	if view.HasText("影视一套") {
		t.Fatalf("a banned group's channels must stay hidden, texts=%q", view.Texts())
	}
}

// Round 58 (APTV Ch. 14.2 GAP-HIGH): every category mutation reports a typed error, so the
// modal can explain a blank name, a duplicate, a separator or a protected category, while the
// valid paths still commit.
func TestRound58PagesCategoryMutationTypedErrors(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	check := func(what string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("%s: err = %v, want errors.Is(err, %v)", what, err, want)
		}
	}

	check("blank add", a.addCategoryToConfig(cur, "   "), ErrCategoryEmptyName)
	check("duplicate add", a.addCategoryToConfig(cur, "央视"), ErrCategoryDuplicateName)
	for _, bad := range []string{"新闻,综合", "新闻;综合", `"新闻"`, "新闻\n综合", "新闻\r综合"} {
		check("separator add "+bad, a.addCategoryToConfig(cur, bad), ErrCategoryInvalidSeparator)
	}
	for _, protected := range []string{model.FilterAllChannels, model.DefaultUncategorizedGroup} {
		check("protected add "+protected, a.addCategoryToConfig(cur, protected), ErrCategoryProtected)
	}

	check("blank rename target", a.renameCategoryInConfig(cur, "央视", "  "), ErrCategoryEmptyName)
	check("rename missing", a.renameCategoryInConfig(cur, "不存在", "新闻"), ErrCategoryNotFound)
	check("rename duplicate", a.renameCategoryInConfig(cur, "央视", "卫视"), ErrCategoryDuplicateName)
	check("rename to protected", a.renameCategoryInConfig(cur, "央视", model.DefaultUncategorizedGroup), ErrCategoryProtected)
	check("rename protected source", a.renameCategoryInConfig(cur, model.FilterAllChannels, "新闻"), ErrCategoryProtected)

	check("delete missing", a.deleteCategoryInConfig(cur, "不存在"), ErrCategoryNotFound)
	check("delete protected", a.deleteCategoryInConfig(cur, model.DefaultUncategorizedGroup), ErrCategoryProtected)

	if got := ErrCategoryDuplicateName.Error(); got != "分类已存在" {
		t.Fatalf("duplicate message = %q, want 分类已存在", got)
	}
	if got := ErrCategoryInvalidSeparator.Error(); !strings.Contains(got, "逗号") {
		t.Fatalf("separator message = %q, want it to name the separators", got)
	}

	// The historical no-op contract stays: nothing named means nothing to do.
	if err := a.renameCategoryInConfig(cur, "", "新闻"); err != nil {
		t.Fatalf("rename with an empty old name must be a no-op, got %v", err)
	}
	if err := a.deleteCategoryInConfig(cur, ""); err != nil {
		t.Fatalf("delete with an empty name must be a no-op, got %v", err)
	}

	// Valid mutations still commit, and the rename moves the group with the category.
	if err := a.addCategoryToConfig(cur, "新闻"); err != nil {
		t.Fatalf("add 新闻: %v", err)
	}
	if !slices.Contains(cur.CategoryList, "新闻") {
		t.Fatalf("CategoryList = %q, want 新闻", cur.CategoryList)
	}
	check("duplicate after add", a.addCategoryToConfig(cur, "新闻"), ErrCategoryDuplicateName)
	if err := a.renameCategoryInConfig(cur, "影视", "影视剧"); err != nil {
		t.Fatalf("rename 影视: %v", err)
	}
	if !slices.Contains(cur.CategoryList, "影视剧") || slices.Contains(cur.CategoryList, "影视") {
		t.Fatalf("CategoryList = %q, want 影视 renamed to 影视剧", cur.CategoryList)
	}
	idx := slices.IndexFunc(cur.Channels, func(ch model.Channel) bool { return ch.Name() == "影视一套" })
	if idx < 0 || cur.Channels[idx].Group() != "影视剧" {
		t.Fatalf("影视一套 group = %q, want 影视剧", cur.Channels[idx].Group())
	}
	a.selectedFilter = "新闻"
	if err := a.deleteCategoryInConfig(cur, "新闻"); err != nil {
		t.Fatalf("delete 新闻: %v", err)
	}
	if slices.Contains(cur.CategoryList, "新闻") {
		t.Fatalf("CategoryList = %q, want 新闻 deleted", cur.CategoryList)
	}
	if a.selectedFilter != "" {
		t.Fatalf("deleting the selected category must reset the filter, got %q", a.selectedFilter)
	}
}

// Round 58 (APTV Ch. 1.8): the 聚合搜索 scope segment filters the aggregate to the active
// config, and switching back restores every config's hits.
func TestRound58PagesSearchScopeToggle(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	second := &model.Config{
		ID:    "cfg-r58-pages-2",
		Title: "第二配置",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "央视二套", model.KeyURL: "http://live.example/r58-2nd.m3u8", model.KeyGroupTitle: "央视"},
		},
	}
	second.NormalizeDefaults()
	if err := a.saveAndActivateConfig(second, false); err != nil {
		t.Fatalf("save the second config: %v", err)
	}
	if a.activeConfigID != cur.ID {
		t.Fatalf("the second config must not become active, active = %q", a.activeConfigID)
	}

	a.globalSearchQuery = "央视"
	extra := a.pagesExtra()
	extra.globalSearchQuerySeen = ""
	extra.searchScope = ""
	view := ui.NewTester(a.renderSearchPage, 900, 600)
	view.Frame()
	if !view.HasText("找到 2 个频道 · 2 个配置") {
		t.Fatalf("default scope must aggregate every config, texts=%q", view.Texts())
	}
	if !view.HasText("央视二套") {
		t.Fatalf("default scope must list the other config's hit, texts=%q", view.Texts())
	}

	if err := view.Click("搜索范围：当前配置"); err != nil {
		t.Fatalf("click 搜索范围：当前配置: %v", err)
	}
	view.Frame()
	if extra.searchScope != pagesSearchScopeCurrent {
		t.Fatalf("searchScope = %q, want %q", extra.searchScope, pagesSearchScopeCurrent)
	}
	if !view.HasText("找到 1 个频道 · 1 个配置") {
		t.Fatalf("current scope must count only the active config, texts=%q", view.Texts())
	}
	if view.HasText("央视二套") {
		t.Fatalf("current scope must hide the other config's hit, texts=%q", view.Texts())
	}

	if err := view.Click("搜索范围：所有配置"); err != nil {
		t.Fatalf("click 搜索范围：所有配置: %v", err)
	}
	view.Frame()
	if extra.searchScope != pagesSearchScopeAll {
		t.Fatalf("searchScope = %q, want %q", extra.searchScope, pagesSearchScopeAll)
	}
	if !view.HasText("找到 2 个频道 · 2 个配置") || !view.HasText("央视二套") {
		t.Fatalf("all scope must restore the aggregate, texts=%q", view.Texts())
	}
}

// Round 58 (APTV Ch. 1.4): the Favorites batch bar exports the chosen favorites only, and the
// button stays disabled with nothing chosen.
func TestRound58PagesFavoritesBatchExportM3U(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.settings.listStyle = "宫格"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)
	// The worker's completion notice runs a.dispatch on the export goroutine; keep it out of
	// the app's state so the test only observes the file.
	a.setWindowHooks(windowHooks{dispatch: func(func()) {}})

	var dialogCalls atomic.Int32
	a.testSaveM3UDialog = func(mygo.SaveDialogOptions) (string, error) {
		dialogCalls.Add(1)
		return "", nil
	}
	view := ui.NewTester(a.renderFavoritesPage, 1000, 720)
	view.Frame()
	if !view.HasText("已选 0 / 2 个频道") {
		t.Fatalf("batch bar must start at 0 of 2, texts=%q", view.Texts())
	}
	if info, ok := view.Access("导出 M3U"); !ok || !info.Disabled {
		t.Fatalf("导出 M3U must be disabled with nothing selected, access = %+v ok=%v", info, ok)
	}
	if got := dialogCalls.Load(); got != 0 {
		t.Fatalf("a disabled export opened %d save dialogs", got)
	}

	if err := view.Click("播放 收藏甲"); err != nil {
		t.Fatalf("select 收藏甲: %v", err)
	}
	view.Frame()
	if !view.HasText("已选 1 / 2 个频道") {
		t.Fatalf("selecting a favorite must count it, texts=%q", view.Texts())
	}

	fav := a.favorites[0].Channel
	for _, f := range a.favorites {
		if f.Channel.Name() == "收藏甲" {
			fav = f.Channel
		}
	}
	outPath := filepath.Join(t.TempDir(), "favorites.m3u")
	a.testSaveM3UDialog = func(mygo.SaveDialogOptions) (string, error) {
		dialogCalls.Add(1)
		return outPath, nil
	}
	if err := view.Click("导出 M3U"); err != nil {
		t.Fatalf("click 导出 M3U: %v", err)
	}
	r58afWaitUntil(t, "the favorites M3U export", func() bool {
		raw, err := os.ReadFile(outPath)
		return err == nil && strings.Contains(string(raw), "收藏甲")
	})
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read the export: %v", err)
	}
	if !strings.Contains(string(raw), fav.URL()) {
		t.Fatalf("export must carry 收藏甲's URL %q, got:\n%s", fav.URL(), raw)
	}
	if strings.Contains(string(raw), "收藏乙") {
		t.Fatalf("export must not carry an unselected favorite, got:\n%s", raw)
	}
	if got := dialogCalls.Load(); got != 1 {
		t.Fatalf("the enabled export opened %d save dialogs, want 1", got)
	}
}

// Round 58 (Perf #7 / APTV Ch. 13.5): a logo that is not decoded yet comes from a background
// pool, never from a synchronous disk read of the render path.
func TestRound58PagesLogoDecodeOffUIThread(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.useBuiltinLogo = true
	a.logoResolver = preview.NewLogoResolver(t.TempDir())
	a.logoResolver.Index()
	a.logoBitmaps = nil
	a.pagesExtra().resetLogoDecodes()

	const name = "异步台标测试台"
	// The first render-path lookup must miss: a synchronous decode would have generated the
	// fallback badge right here and returned a bitmap.
	if bm := a.getLogoBitmap(name, false); bm != nil {
		t.Fatal("the render path must not decode a logo synchronously")
	}
	r58afWaitUntil(t, "the background logo decode", func() bool {
		return a.getLogoBitmap(name, false) != nil
	})
}

// r58afIPv6Checker is a pagesIPv6Checker with an optional gate, so a test can hold the AAAA
// lookup open and prove the render path never waits on it.
type r58afIPv6Checker struct {
	mu      sync.Mutex
	has     bool
	known   bool
	probes  atomic.Int32
	started chan<- struct{}
	gate    <-chan struct{}
}

func (f *r58afIPv6Checker) CachedHasIPv6(string) (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.has, f.known
}

func (f *r58afIPv6Checker) HasIPv6(context.Context, string) bool {
	f.probes.Add(1)
	if f.started != nil {
		select {
		case f.started <- struct{}{}:
		default:
		}
	}
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	f.has, f.known = true, true
	f.mu.Unlock()
	return true
}

// Round 58 (APTV Ch. 6.7): IPv6 literals badge without any lookup, a cached AAAA answer badges
// without a probe, and an unknown domain is probed once off the UI thread.
func TestRound58PagesIPv6BadgeCachedAndOffThread(t *testing.T) {
	t.Run("cached answer renders the badge", func(t *testing.T) {
		a, _, cur := round58Seed(t)
		a.settings.language = "简体中文"
		a.settings.showIPv6Icon = true
		cur.Channels = append(cur.Channels, model.Channel{
			model.KeyName:       "六号频道",
			model.KeyURL:        "http://ipv6.example.test/live.m3u8",
			model.KeyGroupTitle: "默认",
		})
		cur.NormalizeDefaults()
		a.bumpConfigRev(cur.ID)
		fake := &r58afIPv6Checker{has: true, known: true}
		a.pagesExtra().ipv6Checker = fake
		view := ui.NewTester(a.renderChannelsPage, 1200, 800)
		view.Frame()
		if !view.HasText("IPv6") {
			t.Fatalf("a cached AAAA answer must badge the card, texts=%q", view.Texts())
		}
		if got := fake.probes.Load(); got != 0 {
			t.Fatalf("a cached answer must not probe, probes=%d", got)
		}
	})

	t.Run("literal IPv6 needs no detector", func(t *testing.T) {
		a, _, cur := round58Seed(t)
		a.settings.showIPv6Icon = true
		lit := model.Channel{
			model.KeyName:       "字面量六号",
			model.KeyURL:        "http://[2409:8087::1]/live/1.m3u8",
			model.KeyGroupTitle: "默认",
		}
		cur.Channels = append(cur.Channels, lit)
		cur.NormalizeDefaults()
		a.bumpConfigRev(cur.ID)
		fresh := &r58afIPv6Checker{}
		a.pagesExtra().ipv6Checker = fresh
		view := ui.NewTester(a.renderChannelsPage, 1200, 800)
		view.Frame()
		if !view.HasText("IPv6") {
			t.Fatalf("a literal IPv6 channel must badge, texts=%q", view.Texts())
		}
		if got := fresh.probes.Load(); got != 0 {
			t.Fatalf("a literal must not probe, probes=%d", got)
		}
	})

	t.Run("unknown domain probes once in the background", func(t *testing.T) {
		a, _, _ := round58Seed(t)
		a.settings.showIPv6Icon = true
		started := make(chan struct{}, 1)
		gate := make(chan struct{})
		fake := &r58afIPv6Checker{started: started, gate: gate}
		a.pagesExtra().ipv6Checker = fake
		var repaints atomic.Int32
		a.setWindowHooks(windowHooks{dispatch: func(func()) { repaints.Add(1) }})
		ch := model.Channel{
			model.KeyName:       "域名频道",
			model.KeyURL:        "http://ipv6.example.test/async.m3u8",
			model.KeyGroupTitle: "默认",
		}
		if a.channelShowsIPv6Badge(ch) {
			t.Fatal("an unknown domain must not badge before its AAAA answer")
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the AAAA lookup never started")
		}
		// Still unanswered: a repaint must not start a second lookup.
		if a.channelShowsIPv6Badge(ch) {
			t.Fatal("the badge must wait for the AAAA answer")
		}
		if got := fake.probes.Load(); got != 1 {
			t.Fatalf("a domain must be probed once, probes=%d", got)
		}
		close(gate)
		r58afWaitUntil(t, "the AAAA answer", func() bool {
			return a.channelShowsIPv6Badge(ch) && repaints.Load() >= 1
		})
	})
}

// Round 58 (APTV Ch. 1.2): the channel context menu offers the split-screen and Infuse paths.
func TestRound58PagesChannelMenuSplitAndInfuse(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.batchSelectMode = false
	view := ui.NewTester(a.renderChannelsPage, 1000, 720)
	view.Frame()
	if err := view.Click("更多操作：央视一套"); err != nil {
		t.Fatalf("open the channel menu: %v", err)
	}
	view.Frame()
	menu := view.Menu()
	if !slices.Contains(menu, "在分屏中打开") {
		t.Fatalf("channel menu = %q, want 在分屏中打开", menu)
	}
	if runtime.GOOS == "darwin" && !slices.Contains(menu, "用 Infuse 打开") {
		t.Fatalf("channel menu = %q, want 用 Infuse 打开 on darwin", menu)
	}
	view.CloseMenu()
}

// Round 58 (APTV Ch. 1.1 MacChannelMarqueeSelection): a drag box over the cards in batch mode
// selects every card it touches, and the release click never toggles the starting card back out.
func TestRound58PagesMarqueeDragSelectsCards(t *testing.T) {
	a, _, cur := round58Seed(t)
	a.settings.language = "简体中文"
	a.settings.listStyle = "宫格"
	a.batchSelectMode = true
	a.batchSelected = make(map[string]bool)
	idFor := func(name string) string {
		for _, ch := range cur.Channels {
			if ch.Name() == name {
				return ch.EntryID()
			}
		}
		t.Fatalf("channel %q not found", name)
		return ""
	}

	view := ui.NewTester(a.renderChannelsPage, 1200, 800)
	view.Frame()
	src, ok := view.Find("播放 央视一套")
	if !ok {
		t.Fatalf("source card not found, texts=%q", view.Texts())
	}
	dst, ok := view.Find("播放 影视一套")
	if !ok {
		t.Fatalf("destination card not found, texts=%q", view.Texts())
	}
	// Move first: a real pointer is over the card before it presses, which is what lets the
	// wrapper know where it is during the press frame.
	view.Move(src.X+src.W/2, src.Y+src.H/2)
	view.Frame()
	view.Press(src.X+src.W/2, src.Y+src.H/2)
	view.Frame()
	view.Move(dst.X+dst.W/2, dst.Y+dst.H/2)
	view.Frame()
	view.Release(dst.X+dst.W/2, dst.Y+dst.H/2)
	view.Frame()

	for _, name := range []string{"央视一套", "卫视一套", "影视一套"} {
		eid := idFor(name)
		if !a.batchSelected[eid] {
			t.Fatalf("the drag box must select %q, selected=%v", name, a.batchSelected)
		}
	}
	if !view.HasText("已选 3 / 3 个频道") {
		t.Fatalf("the batch bar must count the dragged selection, texts=%q", view.Texts())
	}

	// The drag's release click must not have swallowed the next real click.
	if err := view.Click("播放 央视一套"); err != nil {
		t.Fatalf("click 央视一套 after a drag: %v", err)
	}
	view.Frame()
	if a.batchSelected[idFor("央视一套")] {
		t.Fatalf("a click after a drag must still toggle a card, selected=%v", a.batchSelected)
	}
	if !view.HasText("已选 2 / 3 个频道") {
		t.Fatalf("a click after a drag must deselect one card, texts=%q", view.Texts())
	}
}

// Round 58 (APTV Ch. 1.8): an empty Recently Played strip keeps its slot with a muted line
// instead of disappearing and jumping the grid.
func TestRound58PagesRecentlyPlayedEmptyStrip(t *testing.T) {
	a, _, _ := round58Seed(t)
	a.settings.language = "简体中文"
	a.settings.showRecently = true
	a.recentPlayed = nil
	view := ui.NewTester(a.renderChannelsPage, 1100, 720)
	view.Frame()
	if !view.HasText("最近播放为空") {
		t.Fatalf("an empty strip must show its muted label, texts=%q", view.Texts())
	}
	if view.HasText("清空") {
		t.Fatalf("an empty strip must not offer 清空, texts=%q", view.Texts())
	}

	a.recentPlayed = []model.RecentlyPlay{{Key: "recent-1", ConfigID: "cfg-r58-pages", Channel: model.Channel{
		model.KeyName: "央视一套",
		model.KeyURL:  "http://live.example/r58-1.m3u8",
	}}}
	view.Frame()
	if view.HasText("最近播放为空") {
		t.Fatalf("a populated strip must drop the empty label, texts=%q", view.Texts())
	}
}
