package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/browser"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// Tester places a NativeView in its headless hit map without dereferencing its handle.
type agyLaneBSurface struct{ *fakeNativePlayerSurface }

func (*agyLaneBSurface) NativeView() uintptr { return 1 }
func (f *agyLaneBSurface) Render(c *ui.Context, key string, _ int) {
	ui.NativeView(c.Key(key), f).Fill()
}

func TestAgyInteractionLaneBSplitNativeAndCompactMenu(t *testing.T) {
	a := splitNativeTestApp(t)
	a.disableVideoOpen = true
	a.enableAutoProbes = false
	s := a.splitState()
	ch := splitNativeTestChannel("Tile", 2)
	surf := &agyLaneBSurface{newFakeNativePlayerSurface("native")}
	s.slots[1] = splitSlot{channel: &ch, nativeSurf: surf, nativeSnap: player.BackendSnapshot{State: "playing"}}
	view := ui.NewTester(func(c *ui.Context) {
		a.bindSplitWindowShortcuts(c, s)
		ui.Column(c).Size(300, 170).Children(func() { a.renderSplitSlotTile(c, s, 1) })
	}, 480, 300)
	// Positive control: the tester routes an uncovered native video area to its view.
	control := ui.NewTester(func(c *ui.Context) { ui.NativeView(c, surf).Fill() }, 300, 170)
	if control.WebViewAt(30, 30) == nil {
		t.Fatal("native placement missing")
	}
	for _, pt := range [][2]float32{{12, 12}, {280, 12}, {150, 80}, {12, 120}} {
		if view.WebViewAt(pt[0], pt[1]) != nil {
			t.Fatalf("native surface consumed point %v", pt)
		}
	}
	view.ClickAt(150, 80)
	if s.activeSlot != 1 {
		t.Fatal("click did not activate tile")
	}
	view.RightClickAt(150, 80)
	if !slices.Contains(view.Menu(), "聚焦音频") {
		t.Fatalf("tile context menu: %v", view.Menu())
	}
	view.CloseMenu()
	const more = "画面 2 更多操作"
	for _, choose := range []bool{true, false} {
		view.Move(150, 80)
		if err := view.Click(more); err != nil {
			t.Fatal(err)
		}
		if len(view.Menu()) == 0 || view.Focused(more) {
			t.Fatalf("menu %v, button focused %v", view.Menu(), view.Focused(more))
		}
		view.Move(450, 260)
		if choose {
			if err := view.ChooseMenuItem("更换画面 2 的频道"); err != nil {
				t.Fatal(err)
			}
			if s.pickerSlot != 1 {
				t.Fatal("menu choice lost outside tile")
			}
			a.closeSplitPicker()
		} else {
			view.CloseMenu()
			view.Frame()
			if _, ok := view.Access(more); ok {
				t.Fatal("compact action bar stayed visible")
			}
			view.Key(0, ui.KeyEnter)
			if len(view.Menu()) != 0 || a.player.channel.URL() != ch.URL() {
				t.Fatal("Enter did not open the active tile in the player")
			}
		}
	}
}

func agyLaneBButton(t *testing.T, v *ui.Tester, label string, width float32) ui.Rect {
	t.Helper()
	n, ok := v.AccessByRole(ui.RoleButton, label)
	if !ok || n.Offscreen || n.Bounds.W < 20 || n.Bounds.X < 0 || n.Bounds.X+n.Bounds.W > width {
		t.Fatalf("button %q visible=%v offscreen=%v bounds=%+v in width %v", label, ok, n.Offscreen, n.Bounds, width)
	}
	return n.Bounds
}

func agyLaneBTextFits(t *testing.T, view *ui.Tester, text string, parent ui.Rect) {
	t.Helper()
	r, ok := view.Find(text)
	if !ok || r.W <= 0 || r.X < parent.X || r.X+r.W > parent.X+parent.W+1 {
		t.Fatalf("single-line text bounds %+v outside parent %+v (found %v)", r, parent, ok)
	}
}

func TestAgyInteractionLaneBQuickPlayBounds(t *testing.T) {
	name := strings.Repeat("long title ", 70)
	path := "/" + strings.Repeat("long-directory/", 75) + "movie.mp4"
	url := "https://example.test" + path
	a := &app{quickPlayHistory: []quickPlayRecord{{Name: name, URL: url}}, localVideoHistory: []localVideoRecord{{Name: name, Path: path}}}
	a.settings.language = "简体中文"
	for tab, labels := range [][]string{{name, "填入", "播放", "删除记录"}, {name, "播放", "移除视频"}} {
		a.quickPlayTab = tab
		view := ui.NewTester(a.quickPlayWindowView, 480, 1000)
		var right float32
		for _, label := range labels {
			r := agyLaneBButton(t, view, label, 480)
			if r.X < right {
				t.Fatalf("overlap at %q: %+v, previous right %v", label, r, right)
			}
			right = r.X + r.W
		}
		text := url
		if tab == 1 {
			text = path
		}
		agyLaneBTextFits(t, view, text, agyLaneBButton(t, view, name, 480))
		if tab == 0 {
			if err := view.Click("填入"); err != nil || a.quickPlayURL != url {
				t.Fatalf("fill failed: %v", err)
			}
		}
	}
}

func TestAgyInteractionLaneBBookmarkBounds(t *testing.T) {
	long := strings.Repeat("long", 150)
	bm := model.BrowserBookmark{RecordID: "1", Title: long, URL: "https://" + long + ".test/path"}
	b2 := bm
	b2.RecordID, b2.Title = "2", "Short"
	st := &browserWindowState{bookmarks: []model.BrowserBookmark{bm, b2}}
	a := &app{}
	tr := func(s string) string { return s }
	view := ui.NewTester(func(c *ui.Context) { a.renderBrowserBookmarksDrawer(c, st, lobeTokens(c), tr) }, 340, 320)
	open := agyLaneBButton(t, view, long, 340)
	del := agyLaneBButton(t, view, "删除书签", 340)
	agyLaneBTextFits(t, view, bm.URL, open)
	if del.X < open.X+open.W || del.W < 24 {
		t.Fatalf("open=%+v delete=%+v", open, del)
	}
	view = ui.NewTester(func(c *ui.Context) { a.renderBrowserHome(c, st, newBrowserTab(), lobeTokens(c), tr) }, 480, 900)
	left, right := agyLaneBButton(t, view, long, 480), agyLaneBButton(t, view, "Short", 480)
	if left.X+left.W > right.X || left.W-right.W > 2 {
		t.Fatalf("unequal bookmark chips: %+v %+v", left, right)
	}
	view = ui.NewTester(func(c *ui.Context) {
		ui.Row(c).FillWidth().Children(func() {
			for _, title := range []string{long, "Short"} {
				a.renderBrowserPresetTile(c, st, nil, browser.PresetSite{ID: title, Name: title, URL: bm.URL}, lobeTokens(c))
			}
		})
	}, 340, 200)
	left, right = agyLaneBButton(t, view, long, 340), agyLaneBButton(t, view, "Short", 340)
	if left.X+left.W > right.X || left.W-right.W > 2 {
		t.Fatalf("unequal preset tiles: %+v %+v", left, right)
	}
}

func TestAgyInteractionLaneBFindKeys(t *testing.T) {
	prev := browserFindInPage
	t.Cleanup(func() { browserFindInPage = prev })
	type findCall struct {
		query string
		opts  mygo.FindOptions
	}
	var calls []findCall
	browserFindInPage = func(_ *mygo.WebView, query string, opts mygo.FindOptions) (mygo.FindResult, error) {
		calls = append(calls, findCall{query: query, opts: opts})
		return mygo.FindResult{}, nil
	}
	a := &app{dispatchFn: func(fn func()) { fn() }}
	tab := &browserTab{id: "a", url: "https://example.test/"}
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id, findOpen: true, findFocusPending: true, findQuery: "query"}
	view := ui.NewTester(func(c *ui.Context) {
		a.renderBrowserFindBar(c, st, tab, lobeTokens(c), func(s string) string { return s })
	}, 640, 160)
	view.Key(ui.Shift, ui.KeyEnter)
	view.Key(0, ui.KeyEnter)
	// Modified Enter (Cmd/Ctrl/Alt+Enter) must not trigger Find Next.
	view.Key(ui.Cmd, ui.KeyEnter)
	view.Key(ui.Ctrl, ui.KeyEnter)
	view.Key(ui.Alt, ui.KeyEnter)
	// Typing new text and pressing Shift+Enter must search the freshly synced text backward
	// and cancel any pending debounced forward search.
	view.Type("fresh")
	view.Key(ui.Shift, ui.KeyEnter)
	st.mu.Lock()
	pendingTimer := st.findTimer
	if pendingTimer != nil {
		pendingTimer.Stop()
		st.findTimer = nil
	}
	st.mu.Unlock()
	if pendingTimer != nil {
		t.Fatal("Enter/Shift+Enter left a conflicting debounced forward search timer armed")
	}
	want := []findCall{
		{query: "query", opts: mygo.FindOptions{FindNext: true, Backward: true}},
		{query: "query", opts: mygo.FindOptions{FindNext: true}},
		{query: "fresh", opts: mygo.FindOptions{}},
		{query: "fresh", opts: mygo.FindOptions{FindNext: true, Backward: true}},
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("searches %+v, want %+v", calls, want)
	}
}

func TestAgyInteractionLaneBStopAndSPANavigation(t *testing.T) {
	const old = "https://example.test/old"
	const next = "https://example.test/new"
	for _, mode := range []string{"manual route", "page-only poll", "same route newer epoch", "native URL"} {
		t.Run(mode, func(t *testing.T) {
			tab := &browserTab{id: "a", url: old, loading: true, snifferPage: browser.SnifferPage{Href: old, Epoch: 3, Document: "doc"}}
			st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
			a := &app{dispatchFn: func(f func()) { f() }}
			a.browserStopLoading(st, tab)
			req := browserDrainRequest{tab: tab, pageURL: old, navGen: tab.navGen}
			stream := browser.ParseSnifferDrain(`[{"url":"https://cdn.test/movie.m3u8","top":true,"epoch":4}]`)
			for _, page := range []browser.SnifferPage{{}, tab.snifferPage, {Href: next, Epoch: 2, Document: "doc"}, {Href: "https://other.test/new", Epoch: 4, Document: "doc"}} {
				stream.Page = page
				if n, _ := a.applyBrowserDrainResult(st, browserDrainResult{request: req, drain: stream, liveURL: old}); n != 0 || !tab.stopped || tab.url != old || tab.collector.Count() != 0 {
					t.Fatalf("stale page %+v accepted", page)
				}
			}
			want := next
			page := browser.SnifferPage{Href: next, Epoch: 4, Document: "doc"}
			switch mode {
			case "manual route":
				req.manual = true
				a.runBrowserDrainWith(st, req, func(*mygo.WebView, context.Context) (any, error) {
					return `[{"__kankanPage":{"href":"` + next + `","epoch":4,"document":"doc"}},{"url":"https://cdn.test/movie.m3u8","top":true,"epoch":4}]`, nil
				})
				if tab.stopped || tab.url != next || tab.addressInput != next || tab.collector.Count() != 1 {
					t.Fatalf("manual sniff after Stop: stopped=%v url=%q input=%q captures=%d", tab.stopped, tab.url, tab.addressInput, tab.collector.Count())
				}
				return
			case "same route newer epoch":
				page.Href, want = old, old
			case "native URL":
				prev := browserLivePageURL
				defer func() { browserLivePageURL = prev }()
				browserLivePageURL = func(*mygo.WebView) string { return next }
				a.browserSyncLivePageURL(st, tab, nil, 0)
				page = browser.SnifferPage{}
			case "page-only poll":
				a.runBrowserDrainWith(st, req, func(*mygo.WebView, context.Context) (any, error) {
					return `[{"__kankanPage":{"href":"` + next + `","epoch":4,"document":"doc"}}]`, nil
				})
				if tab.stopped || tab.url != next {
					t.Fatal("idle poll dropped new route")
				}
			}
			req.manual = true
			stream.Page = page
			if n, ok := a.applyBrowserDrainResult(st, browserDrainResult{request: req, drain: stream, liveURL: want}); n != 1 || !ok || tab.stopped || tab.url != want || tab.addressInput != want {
				t.Fatalf("resume added=%d applied=%v stopped=%v url=%q input=%q", n, ok, tab.stopped, tab.url, tab.addressInput)
			}
		})
	}
}

func TestAgyInteractionLaneBAddressFocus(t *testing.T) {
	a := &app{}
	first, second := newBrowserTab(), newBrowserTab()
	st := &browserWindowState{tabs: []*browserTab{first, second}, activeTabID: first.id}
	view := ui.NewTester(func(c *ui.Context) {
		a.bindBrowserWindowShortcuts(c, st)
		a.renderBrowserToolbar(c, st, st.activeTab(), lobeTokens(c), func(s string) string { return s })
	}, 980, 180)
	for _, tab := range []*browserTab{first, second} {
		view.Key(ui.Cmd, ui.KeyL)
		view.Type("draft")
		st.updateBrowserPageURLLocked(tab, "https://example.test/")
		if st.addressFocus != tab.id || tab.addressInput != "draft" {
			t.Fatalf("draft overwritten: %q focus=%q", tab.addressInput, st.addressFocus)
		}
		if tab == first {
			a.browserActivateTab(st, second.id)
		} else {
			a.browserCloseTab(st, second.id)
		}
		view.Frame()
		if st.addressFocus != "" || view.Focused("地址栏") {
			t.Fatal("switch/close retained address focus")
		}
	}
}

func TestAgyInteractionLaneBPickerReveal(t *testing.T) {
	cfg := &model.Config{ID: "source"}
	for i := range 60 {
		cfg.Channels = append(cfg.Channels, splitNativeTestChannel(fmt.Sprint("Channel ", i), i))
	}
	a := &app{configs: []*model.Config{cfg}, activeConfigID: cfg.ID}
	t.Cleanup(a.closeSplitRuntime)
	a.openSplitPicker(0)
	s := a.splitState()
	var list *ui.ListState
	view := ui.NewTester(func(c *ui.Context) {
		list = ui.Local(c.Root(), "sp-picker-list-state", func() ui.ListState { return ui.ListState{} })
		a.renderSplitPicker(c, s)
	}, 900, 600)
	view.Key(0, ui.KeyUp)
	first, last := list.Visible()
	if s.pickerSelected != 59 || first == 0 || last != 59 {
		t.Fatalf("selected %d visible %d..%d", s.pickerSelected, first, last)
	}
}

func TestAgyInteractionLaneBForceAVSync(t *testing.T) {
	a := splitNativeTestApp(t)
	installSplitNativeConstructor(t, func() (nativePlayerSurface, error) { return newFakeNativePlayerSurface("native"), nil })
	a.assignSplitSlotChannel(0, "", splitNativeTestChannel("Playing", 1))
	slot := &a.splitState().slots[0]
	before := slot.startID
	prev := a.settings
	a.settings.forceAVSync = !prev.forceAVSync
	a.splitApplySettings(prev, a.settings)
	if slot.startID == before {
		t.Fatal("forceAVSync toggle did not reload active decoder")
	}
}
