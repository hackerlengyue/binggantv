package main

import (
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func wave20LaneBBrowser(t *testing.T) (*app, *browserWindowState, *browserTab) {
	t.Helper()
	a := &app{settings: defaultUISettings()}
	a.settings.language = "en"
	st := a.browserState()
	tab := a.browserEnsureTab(st)
	tab.url = "https://example.test/watch"
	tab.addressInput = tab.url
	t.Cleanup(a.closeBrowserRuntime)
	return a, st, tab
}

func TestWave20LaneBFindFocusOnMount(t *testing.T) {
	for _, tc := range []struct {
		name string
		mods ui.Modifiers
		key  ui.Key
	}{
		{name: "Cmd+F", mods: ui.Cmd, key: ui.KeyF},
		{name: "F3", key: ui.KeyF3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, st, tab := wave20LaneBBrowser(t)
			view := ui.NewTester(a.browserWindowView, 1080, 720)
			view.Key(ui.Cmd, ui.KeyL)
			if !view.Focused("Address bar") {
				t.Fatal("address bar did not take focus")
			}
			if _, mounted := view.Find("Find in page"); mounted {
				t.Fatal("Find input was mounted before opening the bar")
			}

			view.Key(tc.mods, tc.key)
			if !view.Focused("Find in page") {
				t.Fatal("Find input did not take focus when the bar opened")
			}
			view.Type("first")
			if st.findQuery != "first" || tab.addressInput != tab.url {
				t.Fatalf("first typing went to the wrong input: query=%q, address=%q", st.findQuery, tab.addressInput)
			}

			view.Key(ui.Cmd, ui.KeyL)
			view.Key(ui.Cmd, ui.KeyF)
			view.Type("replacement")
			if !view.Focused("Find in page") || st.findQuery != "replacement" {
				t.Fatalf("Cmd+F did not refocus and select the existing query: query=%q", st.findQuery)
			}

			view.Key(0, ui.KeyEscape)
			if _, mounted := view.Find("Find in page"); st.findOpen || mounted {
				t.Fatal("Escape did not close the Find bar")
			}
		})
	}

	t.Run("open before first render", func(t *testing.T) {
		a, st, _ := wave20LaneBBrowser(t)
		st.findQuery = "previous query"
		a.browserOpenFind(st)
		view := ui.NewTester(a.browserWindowView, 1080, 720)
		view.Type("first")
		if !view.Focused("Find in page") || st.findQuery != "first" {
			t.Fatalf("first render did not focus and select the Find query: query=%q", st.findQuery)
		}
		if st.findFocusPending {
			t.Fatal("mounting the Find input left a focus request pending")
		}
	})
}

func TestWave20LaneBClosingFindClearsPendingFocus(t *testing.T) {
	for _, closeRuntime := range []bool{false, true} {
		name := "Find bar"
		if closeRuntime {
			name = "browser runtime"
		}
		t.Run(name, func(t *testing.T) {
			a, st, _ := wave20LaneBBrowser(t)
			a.browserOpenFind(st)
			if !st.findFocusPending {
				t.Fatal("opening Find before mounting did not queue focus")
			}
			if closeRuntime {
				a.closeBrowserRuntime()
			} else {
				a.browserCloseFind(st)
			}
			if st.findOpen || st.findFocusPending {
				t.Fatal("closing Find left the bar open or focus pending")
			}
		})
	}
}

func TestWave20LaneBAltArrowHistory(t *testing.T) {
	a, st, tab := wave20LaneBBrowser(t)
	var directions []bool
	original := browserHistoryAction
	t.Cleanup(func() { browserHistoryAction = original })
	browserHistoryAction = func(_ *mygo.WebView, forward bool) {
		directions = append(directions, forward)
	}
	view := ui.NewTester(a.browserWindowView, 1080, 720)
	pressArrows := func() {
		view.Key(ui.Alt, ui.KeyLeft)
		view.Key(ui.Alt, ui.KeyRight)
	}

	view.Key(ui.Cmd, ui.KeyL)
	view.Type("address draft")
	if !view.Focused("Address bar") {
		t.Fatal("address bar did not take focus")
	}
	pressArrows()
	if len(directions) != 0 || tab.addressInput != "address draft" {
		t.Errorf("Alt+Arrow in the address bar triggered history or changed the draft: history=%v, address=%q", directions, tab.addressInput)
	}

	directions = nil
	view.Key(ui.Cmd, ui.KeyF)
	view.Type("find draft")
	if !view.Focused("Find in page") {
		t.Fatal("Find input did not take focus")
	}
	pressArrows()
	if len(directions) != 0 || st.findQuery != "find draft" {
		t.Errorf("Alt+Arrow in Find triggered history or changed the query: history=%v, query=%q", directions, st.findQuery)
	}

	directions = nil
	view.Key(0, ui.KeyEscape)
	pressArrows()
	if len(directions) != 2 || directions[0] || !directions[1] {
		t.Fatalf("Alt+Arrow with no text focus made history calls %v, want back then forward", directions)
	}
}
