package main

import (
	"fmt"
	"maps"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/preview"
)

// bughuntInputValue returns the value assistive technology reads for the text
// field named name, so a test can assert a draft was re-seeded instead of
// leaking across modal sessions.
func bughuntInputValue(t *testing.T, tt *ui.Tester, name string) (string, bool) {
	t.Helper()
	info, ok := tt.AccessNamed(name)
	if !ok {
		return "", false
	}
	return info.Value, true
}

// bughuntMarqueeMain mounts Main on Home with batch selection on and the page's
// marquee registries live.
func bughuntMarqueeMain(t *testing.T) (*app, *ui.Tester, *windowSignals) {
	t.Helper()
	a := newApp()
	t.Cleanup(a.shutdown)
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
	return a, tt, win
}

// bughuntMarqueeCardPoint returns the center of demo card n's play area, the
// surface a drag-box press starts on.
func bughuntMarqueeCardPoint(t *testing.T, tt *ui.Tester, n int) ui.Point {
	t.Helper()
	return bughuntMarqueeCardPointLang(t, tt, i18n.LangZhHans, n)
}

// bughuntMarqueeCardPointLang returns the center of demo card n's play area at
// one resolved UI language: the play button's accessible label follows the
// language the window paints in.
func bughuntMarqueeCardPointLang(t *testing.T, tt *ui.Tester, lang i18n.Lang, n int) ui.Point {
	t.Helper()
	label := i18n.TForLang(lang, "播放") + " " + fmt.Sprintf("示例项目 %d", n)
	r, ok := tt.Find(label)
	if !ok {
		t.Fatalf("demo card %d (%q) is not painted: %q", n, label, tt.Texts())
	}
	return r.Center()
}

// bughuntWantFavoritesBatchSelected asserts the batch selection is exactly the
// first want favorites, keyed the way the Favorites page keys its batch set.
func bughuntWantFavoritesBatchSelected(t *testing.T, a *app, want ...int) {
	t.Helper()
	got := make(map[string]bool, len(a.batchSelected))
	for id := range a.batchSelected {
		got[id] = true
	}
	expected := make(map[string]bool, len(want))
	for _, n := range want {
		if n < 1 || n > len(a.favorites) {
			t.Fatalf("favorite %d is outside the %d seeded favorites", n, len(a.favorites))
		}
		expected[itemSelectionID(a.favorites[n-1].Channel, true)] = true
	}
	if !maps.Equal(got, expected) {
		t.Fatalf("favorite batch selection = %v, want %v", got, expected)
	}
}

// bughuntWantBatchSelected asserts the batch selection is exactly the demo
// channels n... (the model's authoritative copy, not the window mirror).
func bughuntWantBatchSelected(t *testing.T, a *app, want ...int) {
	t.Helper()
	got := make(map[string]bool, len(a.batchSelected))
	for id := range a.batchSelected {
		got[id] = true
	}
	expected := make(map[string]bool, len(want))
	for _, n := range want {
		expected[fmt.Sprintf("demo-entry-%d", n)] = true
	}
	if !maps.Equal(got, expected) {
		t.Fatalf("batch selection = %v, want %v", got, expected)
	}
}

// bughuntMarqueeRegistrySize returns the mounted card and exclusion counts of
// Home's marquee registries.
func bughuntMarqueeRegistrySize(a *app) (cards, excluded int) {
	extra := a.pagesExtra()
	return len(extra.marqueeCards["home"]), len(extra.marqueeExcluded["home"])
}

// TestMainPagesBughuntMarqueeHeldDragSurvivesPartialRepaints covers P0-1 repro
// 1: a drag held across frames that repaint only part of the grid (the selected
// card's style, the drag box) must keep every mounted card in the hit-test
// registry. Rotating a paint-frame registry lost the unrepainted cards, so
// extending the drag to card 8 selected nothing new.
func TestMainPagesBughuntMarqueeHeldDragSurvivesPartialRepaints(t *testing.T) {
	a, tt, win := bughuntMarqueeMain(t)
	start := bughuntMarqueeCardPoint(t, tt, 1)
	tt.Press(start, 0)
	// Three small moves, each ending a frame: the selection style repaints card
	// 1 while the other visible cards reuse their cached paint.
	for _, d := range []float32{10, 20, 30} {
		tt.MoveTo(ui.Point{X: start.X + d, Y: start.Y + d})
	}
	end := bughuntMarqueeCardPoint(t, tt, 8)
	tt.MoveTo(end)
	tt.Release(end)
	tt.Frame()
	bughuntWantBatchSelected(t, a, 1, 2, 3, 4, 5, 6, 7, 8)
	if got, want := win.catalog.batchSelected.PeekLen(), len(a.batchSelected); got != want {
		t.Fatalf("window batch set has %d entries, model has %d", got, want)
	}
}

// TestMainPagesBughuntMarqueeBackToBackDrags covers P0-1 repro 2: a second drag
// started right after the first must hit-test every mounted card again, not the
// handful the last partial repaint happened to touch.
func TestMainPagesBughuntMarqueeBackToBackDrags(t *testing.T) {
	a, tt, _ := bughuntMarqueeMain(t)
	p1, p2, p4 := bughuntMarqueeCardPoint(t, tt, 1), bughuntMarqueeCardPoint(t, tt, 2), bughuntMarqueeCardPoint(t, tt, 4)
	tt.Press(p1, 0)
	tt.MoveTo(p2)
	tt.MoveTo(p4)
	tt.Release(p4)
	tt.Frame()
	bughuntWantBatchSelected(t, a, 1, 2, 3, 4)

	// Immediately drag diagonally across the second and third rows, from card 7
	// to card 12: cards 7, 8, 11 and 12 join the selection.
	p7, p12 := bughuntMarqueeCardPoint(t, tt, 7), bughuntMarqueeCardPoint(t, tt, 12)
	tt.Press(p7, 0)
	tt.MoveTo(p12)
	tt.Release(p12)
	tt.Frame()
	bughuntWantBatchSelected(t, a, 1, 2, 3, 4, 7, 8, 11, 12)
}

// TestMainPagesBughuntMarqueeBackToBackDragFromCheckbox covers P0-1 repro 3: a
// second drag that starts on card 7's checkbox must be excluded from the
// marquee, so it neither starts a selection box nor adds card 7.
func TestMainPagesBughuntMarqueeBackToBackDragFromCheckbox(t *testing.T) {
	a, tt, _ := bughuntMarqueeMain(t)
	p1, p2, p4 := bughuntMarqueeCardPoint(t, tt, 1), bughuntMarqueeCardPoint(t, tt, 2), bughuntMarqueeCardPoint(t, tt, 4)
	tt.Press(p1, 0)
	tt.MoveTo(p2)
	tt.MoveTo(p4)
	tt.Release(p4)
	tt.Frame()
	bughuntWantBatchSelected(t, a, 1, 2, 3, 4)

	cb, ok := tt.Find("勾选 示例项目 7")
	if !ok {
		t.Fatalf("card 7's checkbox is not painted: %q", tt.Texts())
	}
	p12 := bughuntMarqueeCardPoint(t, tt, 12)
	tt.Press(cb.Center(), 0)
	tt.MoveTo(p12)
	tt.Release(p12)
	tt.Frame()
	bughuntWantBatchSelected(t, a, 1, 2, 3, 4)
}

// TestMainPagesBughuntMarqueeScrollSelectsOnlyMountedCards covers P0-1's
// scroll-off-screen safety: a drag after scrolling a long list must select only
// the cards still mounted and on screen, never a card unmounted above.
func TestMainPagesBughuntMarqueeScrollSelectsOnlyMountedCards(t *testing.T) {
	a, tt, _ := bughuntMarqueeMain(t)
	// Scroll far down: the first rows unmount.
	scrollAt := bughuntMarqueeCardPoint(t, tt, 5)
	tt.Scroll(scrollAt, 0, 900)
	tt.Frame()
	if _, ok := tt.Find("播放 示例项目 1"); ok {
		t.Fatal("card 1 is still mounted after scrolling past it")
	}

	// Drag across the cards fully inside the page's content area (clear of the
	// toolbar above and the window edge below), from the top of the list to its
	// bottom.
	var visible []ui.Rect
	for i := 1; i <= 48; i++ {
		r, ok := tt.Find(fmt.Sprintf("播放 示例项目 %d", i))
		if ok && r.Y >= 110 && r.Y+r.H <= fallbackWindowHeight-10 {
			visible = append(visible, r)
		}
	}
	if len(visible) < 2 {
		t.Fatalf("only %d cards are fully visible after scrolling", len(visible))
	}
	first, last := visible[0], visible[len(visible)-1]
	tt.Drag(
		ui.Point{X: first.X + 4, Y: first.Y + 4},
		ui.Point{X: last.X + last.W - 4, Y: last.Y + last.H - 4},
	)
	tt.Frame()
	if len(a.batchSelected) == 0 {
		t.Fatal("a drag over the scrolled grid selected nothing")
	}
	if a.batchSelected["demo-entry-1"] {
		t.Fatal("a drag after scrolling selected card 1, which is unmounted")
	}
	for id := range a.batchSelected {
		var n int
		if _, err := fmt.Sscanf(id, "demo-entry-%d", &n); err != nil {
			t.Fatalf("selected %q, which is not a demo channel ID: %v", id, err)
		}
		if _, ok := tt.Find(fmt.Sprintf("播放 示例项目 %d", n)); !ok {
			t.Fatalf("selected %q, whose card is not mounted", id)
		}
	}
}

// TestMainPagesBughuntMarqueeRegistriesFollowMountedCards covers P0-1's
// retained-UI invariant: card and exclusion registries hold exactly the mounted
// grid cells, so scrolling a long list cannot grow them and each page unmount
// drops its own prefix.
func TestMainPagesBughuntMarqueeRegistriesFollowMountedCards(t *testing.T) {
	a, tt, _ := bughuntMarqueeMain(t)
	extra := a.pagesExtra()

	mountedCards := func() int {
		n := 0
		for i := 1; i <= 48; i++ {
			if _, ok := tt.Find(fmt.Sprintf("播放 示例项目 %d", i)); ok {
				n++
			}
		}
		return n
	}
	cards, excluded := bughuntMarqueeRegistrySize(a)
	if cards == 0 || excluded == 0 {
		t.Fatalf("batch mode registered no marquee cards/exclusions: cards=%d excluded=%d", cards, excluded)
	}
	if want := mountedCards(); cards != want {
		t.Fatalf("marquee registry holds %d cards, %d are mounted", cards, want)
	}
	if excluded != cards {
		t.Fatalf("exclusion registry holds %d controls, want one checkbox per mounted card (%d)", excluded, cards)
	}

	view, ok := a.marqueeViewport("home")
	if !ok {
		t.Fatal("Home has no live marquee viewport")
	}
	// A drag ending at the viewport's bottom edge stops at the cards that show.
	top := bughuntMarqueeCardPoint(t, tt, 1)
	tt.Drag(top, ui.Point{X: view.X + 8, Y: view.Y + view.H - 1})
	tt.Frame()
	bughuntWantBatchSelected(t, a, 1, 5, 9, 13)
	a.clearBatchSelection()
	tt.Frame()

	// Hit-testing clips a card to the wrapper's viewport: the overscan row kept
	// mounted below it (card 17) never counts, and a card straddling the edge
	// (card 13) counts only the part that shows.
	el17, ok := extra.marqueeCards["home"]["demo-entry-17"]
	if !ok {
		t.Fatalf("card 17 should be mounted in the overscan row: %v", extra.marqueeCards["home"])
	}
	if box, shown := marqueeCardBox(view, el17); shown {
		t.Fatalf("overscan card 17 counted as visible in %+v (box %+v, bounds %+v)", view, box, el17.Bounds())
	}
	el13, ok := extra.marqueeCards["home"]["demo-entry-13"]
	if !ok {
		t.Fatal("card 13 should be mounted at the viewport's bottom edge")
	}
	if box, shown := marqueeCardBox(view, el13); !shown || box.H >= el13.Bounds().H {
		t.Fatalf("card 13 straddling the viewport edge was not clipped: box=%+v bounds=%+v", box, el13.Bounds())
	}

	// Scrolling back and forth keeps both registries at the mounted size: no
	// growth with painted frames or scrolled distance.
	for i := 0; i < 3; i++ {
		tt.Scroll(view.Center(), 0, 400)
		tt.Frame()
		tt.Scroll(view.Center(), 0, -400)
		tt.Frame()
	}
	cards, excluded = bughuntMarqueeRegistrySize(a)
	if want := mountedCards(); cards != want {
		t.Fatalf("after scrolling the registry holds %d cards, %d are mounted", cards, want)
	}
	if excluded != cards {
		t.Fatalf("after scrolling the exclusion registry holds %d controls, want %d", excluded, cards)
	}

	// Filtering to a single channel unmounts every other cell: the registry must
	// shrink with them, and a drag over the one card left selects only it.
	a.searchQuery = "示例项目 48"
	a.publishUI(changeCatalog)
	tt.Frame()
	a.clearBatchSelection()
	tt.Frame()
	if cards, excluded := bughuntMarqueeRegistrySize(a); cards != 1 || excluded != 1 {
		t.Fatalf("filtering left cards=%d excluded=%d, want 1 and 1", cards, excluded)
	}
	if _, ok := extra.marqueeCards["home"]["demo-entry-48"]; !ok {
		t.Fatalf("the filtered-in card is not registered: %v", extra.marqueeCards["home"])
	}
	card, ok := tt.Find("播放 示例项目 48")
	if !ok {
		t.Fatalf("the filtered-in card is not painted: %q", tt.Texts())
	}
	tt.Drag(ui.Point{X: card.X + 4, Y: card.Y + 4}, ui.Point{X: card.X + card.W - 4, Y: card.Y + card.H - 4})
	tt.Frame()
	bughuntWantBatchSelected(t, a, 48)

	// Home and Favorites keep their own registries, and each unmount drops them.
	a.activeTab = "favorites"
	a.publishUI(changeNavigation | changeCatalog)
	tt.Frame()
	if _, ok := extra.marqueeCards["home"]; ok {
		t.Fatal("Home marquee cards survived its page unmount")
	}
	if _, ok := extra.marqueeWraps["home"]; ok {
		t.Fatal("Home marquee wrapper survived its page unmount")
	}
	if _, ok := extra.marqueeWrapRTL["home"]; ok {
		t.Fatal("Home marquee RTL bit survived its page unmount")
	}
	if len(extra.marqueeCards["fav"]) == 0 {
		t.Fatalf("Favorites registered no marquee cards: %v", extra.marqueeCards)
	}
	a.activeTab = "home"
	a.publishUI(changeNavigation)
	tt.Frame()
	if _, ok := extra.marqueeCards["fav"]; ok {
		t.Fatal("Favorites marquee cards survived switching back to Home")
	}
	if len(extra.marqueeCards["home"]) == 0 {
		t.Fatal("Home registered no marquee cards after reopening")
	}
}

// TestMainPagesBughuntMarqueeSurvivesLanguageSwitch covers T11-R3: a live
// interface language change remounts Main, mounting the new collection branch
// before the old one disposes. The old branch's cleanup must not wipe the
// replacement branch's marquee registries, or a drag right after the switch
// selects nothing.
func TestMainPagesBughuntMarqueeSurvivesLanguageSwitch(t *testing.T) {
	a, tt, _ := bughuntMarqueeMain(t)

	// Home: switch to English while batch mode is active.
	a.settings.language = "English"
	a.publishUI(changeAppearance)
	tt.Frame()

	p1 := bughuntMarqueeCardPointLang(t, tt, i18n.LangEn, 1)
	p8 := bughuntMarqueeCardPointLang(t, tt, i18n.LangEn, 8)
	tt.Press(p1, 0)
	tt.MoveTo(p8)
	tt.Release(p8)
	tt.Frame()
	bughuntWantBatchSelected(t, a, 1, 2, 3, 4, 5, 6, 7, 8)

	// Favorites: its own collection must survive a live switch too. Clear
	// Home's selection, open Favorites with batch mode still on, then switch
	// back to Simplified Chinese.
	a.clearBatchSelection()
	a.activeTab = "favorites"
	a.publishUI(changeNavigation | changeCatalog)
	tt.Frame()
	if len(a.pagesExtra().marqueeCards["fav"]) == 0 {
		t.Fatal("Favorites registered no marquee cards after the language switch")
	}
	a.settings.language = "简体中文"
	a.publishUI(changeAppearance)
	tt.Frame()

	p1 = bughuntMarqueeCardPoint(t, tt, 1)
	p8 = bughuntMarqueeCardPoint(t, tt, 8)
	tt.Press(p1, 0)
	tt.MoveTo(p8)
	tt.Release(p8)
	tt.Frame()
	bughuntWantFavoritesBatchSelected(t, a, 1, 2, 3, 4, 5, 6, 7, 8)
}

// TestMainPagesBughuntMarqueeSurvivesConfigSwitch covers T11-R3: applying
// another config rebuilds the channels body, mounting the new collection branch
// before the old one disposes. The replacement branch's registries must survive
// the old branch's cleanup, and leaving batch mode or the page must not leave
// stale entries in any marquee map.
func TestMainPagesBughuntMarqueeSurvivesConfigSwitch(t *testing.T) {
	a, tt, _ := bughuntMarqueeMain(t)
	extra := a.pagesExtra()

	// Switching configs with keepPageSelection leaves batch mode on and
	// remounts the whole collection.
	if err := a.selectConfigWithPageSelection("cfg-1", true); err != nil {
		t.Fatalf("select config: %v", err)
	}
	tt.Frame()
	if !a.batchSelectMode {
		t.Fatal("the config switch left batch mode")
	}

	p1 := bughuntMarqueeCardPoint(t, tt, 1)
	p8 := bughuntMarqueeCardPoint(t, tt, 8)
	tt.Press(p1, 0)
	tt.MoveTo(p8)
	tt.Release(p8)
	tt.Frame()
	bughuntWantBatchSelected(t, a, 1, 2, 3, 4, 5, 6, 7, 8)

	// Leaving batch mode remounts the collection once more. The wrapper and
	// cards stay mounted in normal view, so every marquee registry must be empty
	// for the page: no disposed-branch leftover and no live normal-view box may
	// be hit-tested until batch mode returns.
	a.batchSelectMode = false
	a.clearBatchSelection()
	a.publishUI(changeCatalog)
	tt.Frame()
	bughuntWantMarqueeEmpty(t, a, "home", "after leaving batch mode")

	// Leaving the page must drop every Home marquee entry.
	a.activeTab = "configs"
	a.publishUI(changeNavigation | changeCatalog)
	tt.Frame()
	if len(extra.marqueeCards["home"]) != 0 || len(extra.marqueeExcluded["home"]) != 0 {
		t.Fatalf("Home marquee registries kept entries after the page left: cards=%d excluded=%d",
			len(extra.marqueeCards["home"]), len(extra.marqueeExcluded["home"]))
	}
	if _, ok := extra.marqueeWraps["home"]; ok {
		t.Fatal("Home marquee wrapper survived its page unmount")
	}
	if _, ok := extra.marqueeWrapRTL["home"]; ok {
		t.Fatal("Home marquee RTL bit survived its page unmount")
	}
}

// bughuntWantMarqueeEmpty asserts a page prefix has no entry in any of the four
// marquee registries: wrapper, RTL bit, cards or exclusions.
func bughuntWantMarqueeEmpty(t *testing.T, a *app, prefix, when string) {
	t.Helper()
	extra := a.pagesExtra()
	if _, ok := extra.marqueeWraps[prefix]; ok {
		t.Fatalf("%s: %s marquee wrapper survived leaving batch mode: %v", when, prefix, extra.marqueeWraps)
	}
	if _, ok := extra.marqueeWrapRTL[prefix]; ok {
		t.Fatalf("%s: %s marquee RTL bit survived leaving batch mode", when, prefix)
	}
	if cards, ok := extra.marqueeCards[prefix]; ok {
		t.Fatalf("%s: %s marquee cards survived leaving batch mode: %d entries", when, prefix, len(cards))
	}
	if controls, ok := extra.marqueeExcluded[prefix]; ok {
		t.Fatalf("%s: %s marquee exclusions survived leaving batch mode: %d entries", when, prefix, len(controls))
	}
}

// bughuntDragCards selects the rectangle spanning cards first..last with a
// marquee drag, as a user draws the box across the grid.
func bughuntDragCards(t *testing.T, tt *ui.Tester, first, last int) {
	t.Helper()
	p1 := bughuntMarqueeCardPoint(t, tt, first)
	p2 := bughuntMarqueeCardPoint(t, tt, last)
	tt.Press(p1, 0)
	tt.MoveTo(p2)
	tt.Release(p2)
	tt.Frame()
}

// TestMainPagesBughuntMarqueeRegistriesClearOutsideBatchMode covers T11-R4:
// leaving Batch Select Mode while staying on Home or Favorites must empty all
// four marquee registries for that page (the wrapper and cards stay mounted in
// normal view), and re-entering batch mode on the same page must register them
// again so a drag still selects cards 1-8.
func TestMainPagesBughuntMarqueeRegistriesClearOutsideBatchMode(t *testing.T) {
	a, tt, _ := bughuntMarqueeMain(t)

	// Home: Escape leaves batch mode while the page stays mounted.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.batchSelectMode {
		t.Fatal("Escape did not leave batch mode on Home")
	}
	bughuntWantMarqueeEmpty(t, a, "home", "after Escape on Home")

	// Re-entering batch mode on the same page registers the mounted wrapper
	// and cards again, so the drag spans cards 1-8.
	a.batchSelectMode = true
	a.publishUI(changeCatalog)
	tt.Frame()
	bughuntDragCards(t, tt, 1, 8)
	bughuntWantBatchSelected(t, a, 1, 2, 3, 4, 5, 6, 7, 8)

	// Favorites: switch pages with batch mode still on, then leave it there.
	a.clearBatchSelection()
	a.activeTab = "favorites"
	a.publishUI(changeNavigation | changeCatalog)
	tt.Frame()
	if _, ok := a.pagesExtra().marqueeWraps["fav"]; !ok {
		t.Fatal("Favorites has no live marquee wrapper in batch mode")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.batchSelectMode {
		t.Fatal("Escape did not leave batch mode on Favorites")
	}
	bughuntWantMarqueeEmpty(t, a, "fav", "after Escape on Favorites")

	a.batchSelectMode = true
	a.publishUI(changeCatalog)
	tt.Frame()
	bughuntDragCards(t, tt, 1, 8)
	bughuntWantFavoritesBatchSelected(t, a, 1, 2, 3, 4, 5, 6, 7, 8)
}

// TestMainPagesBughuntConfigsToolbarSelectionSync covers P1-3: the Configs
// toolbar's 全选/取消全选 must check and uncheck the mounted rows, and Escape
// must return the toolbar with the rows instead of leaving Edit Mode wedged.
func TestMainPagesBughuntConfigsToolbarSelectionSync(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.activeTab = "configs"
	tt, win := walkthroughCaptureMain(t, a, fallbackWindowWidth, fallbackWindowHeight)

	a.configsEditMode = true
	(*win).catalog.configsEditMode.Set(true)
	a.publishUI(changeCatalog | changeCatalogCards)
	tt.Frame()

	if err := tt.Click("全选"); err != nil {
		t.Fatalf("click select-all: %v", err)
	}
	tt.Frame()
	if !tt.Checked("勾选 示例配置 A") {
		t.Fatalf("select-all did not check the mounted rows: %q", tt.Texts())
	}
	if !tt.HasText("取消全选") {
		t.Fatalf("toolbar did not switch to 取消全选: %q", tt.Texts())
	}

	if err := tt.Click("取消全选"); err != nil {
		t.Fatalf("click clear-all: %v", err)
	}
	tt.Frame()
	if tt.Checked("勾选 示例配置 A") {
		t.Fatal("clear-all left the mounted row checked")
	}

	// Escape leaves Edit Mode: the rows and the toolbar must both return.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.configsEditMode {
		t.Fatal("Escape did not leave Configs Edit Mode")
	}
	if (*win).catalog.configsEditMode.Peek() {
		t.Fatal("Escape left the Main toolbar projecting Edit Mode")
	}
	if tt.HasText("取消全选") || tt.HasText("删除所选") {
		t.Fatalf("Edit Mode toolbar controls survived Escape: %q", tt.Texts())
	}
	if _, ok := tt.Find("勾选 示例配置 A"); ok {
		t.Fatal("row checkboxes survived Escape out of Edit Mode")
	}
}

// bughuntCatalogRevision returns the catalog revision the app has published.
func bughuntCatalogRevision(a *app) uint64 {
	a.signals.mu.Lock()
	revSig := a.signals.revisions
	a.signals.mu.Unlock()
	if revSig == nil {
		return 0
	}
	revs := revSig.Peek()
	return revs[bits.TrailingZeros32(uint32(changeCatalog))]
}

// TestMainPagesBughuntBatchModeToolbarSync covers P1-4: leaving batch mode
// from the page bar must publish the catalog revision the Main toolbar's batch
// projection reads, not only the navigation revision.
func TestMainPagesBughuntBatchModeToolbarSync(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.batchSelectMode = true
	tt, win := walkthroughCaptureMain(t, a, fallbackWindowWidth, fallbackWindowHeight)
	if !(*win).catalog.batchSelectMode.Peek() {
		t.Fatal("batch mode was not seeded into the Main toolbar projection")
	}

	before := bughuntCatalogRevision(a)
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("click the batch bar's 完成: %v", err)
	}
	tt.Frame()
	if a.batchSelectMode {
		t.Fatal("完成 did not leave batch mode")
	}
	if got := bughuntCatalogRevision(a); got == before {
		t.Fatal("leaving batch mode from the page bar published no catalog revision")
	}
	if (*win).catalog.batchSelectMode.Peek() {
		t.Fatal("leaving batch mode from the page bar left the Main toolbar projection on")
	}

	// Entering batch mode again and leaving with Escape follows the same
	// publication path.
	a.batchSelectMode = true
	a.publishUI(changeCatalog)
	tt.Frame()
	if !(*win).catalog.batchSelectMode.Peek() {
		t.Fatal("re-entering batch mode did not reach the toolbar projection")
	}
	before = bughuntCatalogRevision(a)
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.batchSelectMode || (*win).catalog.batchSelectMode.Peek() {
		t.Fatalf("Escape out of batch mode left state behind: model=%v toolbar=%v",
			a.batchSelectMode, (*win).catalog.batchSelectMode.Peek())
	}
	if got := bughuntCatalogRevision(a); got == before {
		t.Fatal("Escape out of batch mode published no catalog revision")
	}
}

// TestMainPagesBughuntCategoryModalReseedAndStaleAsync covers P1-5: switching
// the Category Manager to another config re-seeds its drafts, and an async add
// submitted for the first config cannot clear the second config's draft.
func TestMainPagesBughuntCategoryModalReseedAndStaleAsync(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	pending := make(chan func(), 64)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { pending <- fn }})
	defer a.setWindowHooks(windowHooks{})

	cfgA := &model.Config{
		ID:           "cfg-bughunt-a",
		Title:        "配置甲",
		Type:         model.ConfigTypeLocal,
		CategoryList: []string{"甲组", "乙组"},
		Channels: []model.Channel{
			{model.KeyName: "甲一", model.KeyURL: "https://example.test/a1.m3u8", model.KeyGroupTitle: "甲组"},
		},
	}
	cfgB := &model.Config{
		ID:           "cfg-bughunt-b",
		Title:        "配置乙",
		Type:         model.ConfigTypeLocal,
		CategoryList: []string{"丙组", "丁组"},
		Channels: []model.Channel{
			{model.KeyName: "乙一", model.KeyURL: "https://example.test/b1.m3u8", model.KeyGroupTitle: "丙组"},
		},
	}
	if err := a.saveAndActivateConfig(cfgA, true); err != nil {
		t.Fatalf("seed config A: %v", err)
	}
	if err := a.saveAndActivateConfig(cfgB, true); err != nil {
		t.Fatalf("seed config B: %v", err)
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
	a.openCategoryManageModal(cfgA)
	tt.Frame()
	if !tt.HasText("频道分类") {
		t.Fatalf("category manager did not open: %q", tt.Texts())
	}
	if err := tt.Focus("新增频道分类名称"); err != nil {
		t.Fatalf("focus the new-category field: %v", err)
	}
	tt.Type("甲草稿")
	tt.Frame()
	if a.catNewName != "甲草稿" {
		t.Fatalf("new-category draft = %q, want 甲草稿", a.catNewName)
	}
	if err := tt.Click("新增分类"); err != nil {
		t.Fatalf("submit the add: %v", err)
	}
	complete := takeUICompletion(t, pending)

	// Point the same modal at config B while A's add is still in flight.
	a.openCategoryManageModal(cfgB)
	tt.Frame()
	if got, ok := bughuntInputValue(t, tt, "新增频道分类名称"); !ok || got != "" {
		t.Fatalf("config A's new-category draft leaked into config B's modal: %q (found=%v)", got, ok)
	}
	if err := tt.Focus("新增频道分类名称"); err != nil {
		t.Fatalf("focus B's new-category field: %v", err)
	}
	tt.Type("乙草稿")
	tt.Frame()
	if a.catNewName != "乙草稿" {
		t.Fatalf("config B's draft = %q, want 乙草稿", a.catNewName)
	}

	// A's completion lands now. It may commit A's data, but must not touch the
	// modal that now shows B.
	complete()
	tt.Frame()
	if a.catNewName != "乙草稿" {
		t.Fatalf("stale config-A completion cleared config B's draft: %q", a.catNewName)
	}
	if got := a.catModalError; got != "" {
		t.Fatalf("stale completion wrote an error into config B's modal: %q", got)
	}
	liveA := a.findConfigByID("cfg-bughunt-a")
	if liveA == nil || !slices.Contains(liveA.CategoryList, "甲草稿") {
		t.Fatalf("the submitted category did not land in config A: %+v", liveA)
	}
}

// TestMainPagesBughuntShareLinkDismissKeepsDeepLinkConfirmation covers P1-7:
// closing (or late-dismissing) the Share Link sheet must not cancel an incoming
// play deep link's confirmation sheet.
func TestMainPagesBughuntShareLinkDismissKeepsDeepLinkConfirmation(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.shareLinkOpen = true
	a.shareLinkURL = "https://example.test/share"

	var win *windowSignals
	tt := newUITester(t, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			win = w
			a.mountShareLinkModal(w)
		})()
	}, 720, 620)
	tt.Frame()
	if !tt.HasText("分享链接") {
		t.Fatalf("share sheet did not mount: %q", tt.Texts())
	}

	ch := model.Channel{
		model.KeyName:       "VIP",
		model.KeyURL:        "https://stream.example.test/vip.m3u8",
		model.KeyHTTPHeader: "Authorization: Bearer bughunt-token",
	}
	link, err := model.FormatChannelPlayDeepLink(ch, true)
	if err != nil {
		t.Fatalf("FormatChannelPlayDeepLink: %v", err)
	}
	// Main is occluded when the link arrives: the share-sheet projection is
	// gated, so its close (and dialog dismiss) lands only after the window
	// shows again, by then with the play confirmation already armed.
	tt.SetWindowHidden(true)
	a.handleDeepLink(link)
	tt.SetWindowHidden(false)
	tt.Frame()

	// The share sheet closed (its open signal flipped false and its dialog ran
	// onDismiss) but the play confirmation armed by the deep link must survive.
	if a.shareLinkOpen {
		t.Fatal("the incoming deep link did not close the share sheet")
	}
	if !a.deepLinkPlayConfirmOpen || a.deepLinkPlayPending == nil {
		t.Fatalf("closing the share sheet canceled the play confirmation: open=%v pending=%v",
			a.deepLinkPlayConfirmOpen, a.deepLinkPlayPending != nil)
	}
	if !tt.HasText("确认打开外部播放链接") {
		t.Fatalf("the play confirmation sheet was not mounted: %q", tt.Texts())
	}

	// Keeping the confirmation armed while the share projection is already
	// false is what the guarded onDismiss protects.
	if win.modal.shareOpen.Peek() {
		t.Fatal("share projection stayed open after the deep link closed it")
	}
}

// TestMainPagesBughuntShareNoticesFollowResolvedLang covers P1-14: share
// notices must translate through the window's resolved language, not the raw
// language setting (which is "follow system" for most users).
func TestMainPagesBughuntShareNoticesFollowResolvedLang(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.shareLinkReport = model.ShareDeepLinkReport{UnsupportedHeaders: []string{"Host"}}

	var win *windowSignals
	tt := newUITester(t, func() {
		a.mountWindowUI(windowMain, func(w *windowSignals) {
			win = w
			a.mountShareLinkModal(w)
		})()
	}, 720, 620)
	tt.Frame()

	win.appearance.language.Set(string(i18n.LangZhHans))
	win.appearance.resolvedLang.Set(i18n.LangEn)
	sm := newShareModalSignals()
	a.projectShareModalSignals(win, sm)
	notices := strings.Join(sm.notices.Peek(), "\n")
	if !strings.Contains(notices, "Cannot be applied automatically via share link: Host") {
		t.Fatalf("share notices ignored the resolved language: %q", notices)
	}
	if strings.Contains(notices, "以下设置无法通过深链自动应用") {
		t.Fatalf("share notices used the raw language setting: %q", notices)
	}
}

// bughuntPlatformNativeSurface marks the fake surface as one embedded through
// ui.NativeView, like the macOS appleplayer view, regardless of its kind string.
type bughuntPlatformNativeSurface struct {
	*fakeNativePlayerSurface
}

func (s *bughuntPlatformNativeSurface) isPlatformNativeView() bool { return true }

// TestMainPagesBughuntReleasePlayerNativeSurfaceGate covers P1-16: a surface
// embedded through a platform native view is stopped synchronously on the UI
// thread even when its backend kind is not appleplayer, while libmpv teardown
// stays on the detached worker.
func TestMainPagesBughuntReleasePlayerNativeSurfaceGate(t *testing.T) {
	oldAsync := playerNativeSurfaceCloseAsync
	defer func() { playerNativeSurfaceCloseAsync = oldAsync }()
	var queued []func()
	playerNativeSurfaceCloseAsync = func(fn func()) { queued = append(queued, fn) }

	a := newApp()
	defer a.shutdown()

	// A plain libmpv surface must not block the UI thread.
	plain := newFakeNativePlayerSurface("libmpv")
	a.releasePlayerNativeSurface(plain)
	if len(queued) != 1 {
		t.Fatalf("libmpv release queued %d workers, want 1", len(queued))
	}
	if plain.stopped || plain.closed {
		t.Fatal("libmpv surface was stopped synchronously on the UI thread")
	}
	queued[0]()
	if !plain.stopped || !plain.closed {
		t.Fatal("detached libmpv worker did not stop and close the surface")
	}

	// A platform native view whose kind is not appleplayer still releases
	// synchronously: MyGo drops RunOnMain after the loop stops.
	nativeKind := newFakeNativePlayerSurface("bughunt-native")
	native := &bughuntPlatformNativeSurface{fakeNativePlayerSurface: nativeKind}
	queued = nil
	a.releasePlayerNativeSurface(native)
	if len(queued) != 0 {
		t.Fatalf("platform native view release queued %d workers, want synchronous release", len(queued))
	}
	if !nativeKind.stopped || !nativeKind.closed {
		t.Fatal("platform native view was not stopped and closed synchronously")
	}

	// appleplayer keeps its existing synchronous path.
	apple := newFakeNativePlayerSurface(backendKindAppleplayer)
	queued = nil
	a.releasePlayerNativeSurface(apple)
	if len(queued) != 0 || !apple.stopped || !apple.closed {
		t.Fatal("appleplayer surface was not released synchronously")
	}
}

// TestMainPagesBughuntPublishCustomLogoPublishesCards covers P2-5: a published
// custom logo must wake the card bindings (changeCatalogCards), not only the
// catalog projection.
func TestMainPagesBughuntPublishCustomLogoPublishesCards(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.logoResolver = preview.NewLogoResolver(t.TempDir())
	type logoDispatch struct {
		changes uiChange
		fn      func()
	}
	calls := make(chan logoDispatch, 4)
	a.setWindowHooks(windowHooks{
		dispatch: func(fn func()) { fn() },
		// collect the background completion; run it on the test goroutine, as
		// the UI thread would, so it never races publishCustomLogo's own cache
		// clear on this goroutine.
		dispatchUI: func(changes uiChange, fn func()) { calls <- logoDispatch{changes: changes, fn: fn} },
	})
	defer a.setWindowHooks(windowHooks{})

	dir := t.TempDir()
	staged := filepath.Join(dir, "staged.png")
	dest := filepath.Join(dir, "logo.png")
	if err := os.WriteFile(staged, []byte("png"), 0o644); err != nil {
		t.Fatalf("write staged logo: %v", err)
	}
	if err := a.publishCustomLogo(staged, dest); err != nil {
		t.Fatalf("publishCustomLogo: %v", err)
	}

	select {
	case call := <-calls:
		if call.fn != nil {
			call.fn()
		}
		if call.changes&changeCatalog == 0 {
			t.Fatalf("custom logo dispatch omitted changeCatalog: %b", call.changes)
		}
		if call.changes&changeCatalogCards == 0 {
			t.Fatalf("custom logo dispatch omitted changeCatalogCards: %b", call.changes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publishCustomLogo never dispatched its UI publication")
	}
}

// TestMainPagesBughuntBatchMoveClosesOnConfigSwitchAndDelete covers P2-7: the
// Batch Move sheet must close when its target config stops being applied or is
// deleted, and deleting a config must invalidate the Edit Channel modal
// generation.
func TestMainPagesBughuntBatchMoveClosesOnConfigSwitchAndDelete(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	extra := a.pagesExtra()
	openFor := func(cfgID string) {
		a.batchMoveModalOpen = true
		a.batchMoveGroup = "目标组"
		extra.batchMoveCfgID = cfgID
		extra.batchMoveIDs = map[string]bool{"demo-entry-1": true}
		extra.batchMoveError = ""
	}

	// The stale-config confirm branch closes instead of wedging.
	openFor("cfg-1")
	a.confirmBatchMoveDialog()
	if a.batchMoveModalOpen {
		t.Fatal("confirmBatchMoveDialog left the stale-config sheet open")
	}
	if extra.batchMoveCfgID != "" || extra.batchMoveIDs != nil {
		t.Fatal("confirmBatchMoveDialog kept the stale config's captured IDs")
	}

	// Applying another config with the page selection kept closes it too.
	openFor("cfg-3")
	if err := a.selectConfigWithPageSelection("cfg-1", true); err != nil {
		t.Fatalf("select config: %v", err)
	}
	if a.batchMoveModalOpen {
		t.Fatal("selectConfig left the Batch Move sheet open across a config switch")
	}

	// Deleting the captured config closes it and bumps the Edit Channel gen.
	openFor("cfg-1")
	a.editChModalOpen = true
	a.editChCfgID = "cfg-1"
	gen := a.editChannelModalGen()
	a.closeModalsForDeletedConfig("cfg-1")
	if a.batchMoveModalOpen {
		t.Fatal("closeModalsForDeletedConfig left the Batch Move sheet open")
	}
	if a.editChannelModalGen() == gen {
		t.Fatal("closeModalsForDeletedConfig did not bump the Edit Channel modal generation")
	}
}

// TestMainPagesBughuntWindowsForScopeConfigForm covers P2-11: the config form
// belongs to Main's scope, so a Settings-scope progress report never reaches it.
func TestMainPagesBughuntWindowsForScopeConfigForm(t *testing.T) {
	m := &windowManager{}
	mainWin := &mygo.Window{}
	configFormWin := &mygo.Window{}
	settingsWin := &mygo.Window{}
	m.mainWin = mainWin
	m.configFormWin = configFormWin
	m.settingsWin = settingsWin

	settingsWins := m.windowsForScope(winScopeSettings)
	if slices.Contains(settingsWins, configFormWin) {
		t.Fatalf("settings scope includes the Main-owned config form: %v", settingsWins)
	}
	if !slices.Contains(settingsWins, settingsWin) {
		t.Fatalf("settings scope lost the settings window: %v", settingsWins)
	}
	mainWins := m.windowsForScope(winScopeMain)
	if !slices.Contains(mainWins, configFormWin) {
		t.Fatalf("main scope lost the config form: %v", mainWins)
	}
}
