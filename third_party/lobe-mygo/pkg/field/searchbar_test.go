package field

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func searchTester(t *testing.T, q *ui.Signal[string], p SearchBarProps) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			SearchBar(q, p).Label("search")
			ui.Button("Elsewhere")
		})
	}, 400, 200)
}

func TestSearchBarShortKeyTagAndFocus(t *testing.T) {
	q := ui.NewSignal("")
	tt := searchTester(t, q, SearchBarProps{ShortKey: "mod+k", Platform: display.HotkeyOther})
	if !tt.HasText("Ctrl") || !tt.HasText("K") {
		t.Fatalf("texts %q, want the Ctrl K tag", tt.Texts())
	}
	tt.Key(ui.Ctrl, ui.KeyK)
	tt.Frame()
	if !tt.Focused("search") {
		t.Fatal("Ctrl+K did not focus the search")
	}
	if tt.HasText("Ctrl") {
		t.Error("tag still shows while the search has the focus")
	}
	tt.Type("lobe")
	tt.Frame()
	if q.Get() != "lobe" {
		t.Errorf("query %q", q.Get())
	}
}

func TestSearchBarEnterSearchesAndClearEmpties(t *testing.T) {
	q := ui.NewSignal("")
	var searched []string
	tt := searchTester(t, q, SearchBarProps{OnSearch: func(s string) { searched = append(searched, s) }})
	if err := tt.Click("search"); err != nil {
		t.Fatal(err)
	}
	tt.Type("agents")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if len(searched) != 1 || searched[0] != "agents" {
		t.Fatalf("searched %q, want [agents]", searched)
	}
	info, ok := tt.AccessByRole(ui.RoleButton, "Clear")
	if !ok {
		t.Fatal("no clear button with a query")
	}
	tt.ClickAt(info.Bounds.Center())
	tt.Frame()
	if q.Get() != "" {
		t.Errorf("query %q after clearing", q.Get())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Clear"); ok {
		t.Error("clear button shows with an empty query")
	}
}

func TestSearchBarClearReportsAUserEdit(t *testing.T) {
	q := ui.NewSignal("")
	var in *ui.TextInputElement
	changes := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			in = SearchBar(q, SearchBarProps{})
			in.Label("search").OnChange(func() { changes++ })
		})
	}, 400, 200)
	tt.Click("search")
	tt.Type("abc")
	tt.Frame()
	if changes != 1 {
		t.Fatalf("typing ran OnChange %d times, want 1", changes)
	}
	q.Set("programmatic")
	tt.Advance(time.Second)
	if changes != 1 {
		t.Fatalf("programmatic update ran OnChange: %d", changes)
	}
	info, ok := tt.AccessByRole(ui.RoleButton, "Clear")
	if !ok {
		t.Fatal("no clear button")
	}
	tt.ClickAt(info.Bounds.Center())
	tt.Frame()
	if changes != 2 {
		t.Errorf("clear ran OnChange %d times in all, want 2", changes)
	}
	if q.Get() != "" {
		t.Errorf("query %q after clear", q.Get())
	}
}

func TestSearchBarPlaceholderTextFollowsItsSignal(t *testing.T) {
	q := ui.NewSignal("")
	text := ui.NewSignal("first")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			SearchBar(q, SearchBarProps{Placeholder: "static", PlaceholderText: text.Get}).Label("search")
		})
	}, 400, 200)
	info, ok := tt.AccessByRole(ui.RoleTextField, "search")
	if !ok {
		t.Fatal("no search field")
	}
	if got := info.Placeholder; got != "first" {
		t.Errorf("placeholder %q, want first", got)
	}
	text.Set("second")
	tt.Advance(time.Second)
	info, _ = tt.AccessByRole(ui.RoleTextField, "search")
	if got := info.Placeholder; got != "second" {
		t.Errorf("placeholder %q after the update, want second", got)
	}
}

func TestSmallSearchBarHotkeyHasVerticalSpacing(t *testing.T) {
	tk := theme.Light()
	chipBg := testkit.Over(tk.BgContainer, tk.FillTertiary)

	for _, tc := range []struct {
		name     string
		platform display.HotkeyPlatform
		mods     ui.Modifiers
		wantText string
	}{
		{"apple", display.HotkeyApple, ui.Super, "K"},
		{"other", display.HotkeyOther, ui.Ctrl, "Ctrl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := ui.NewSignal("")
			tt := searchTester(t, q, SearchBarProps{ShortKey: "mod+k", Size: theme.Small, Platform: tc.platform})
			if !tt.HasText(tc.wantText) || !tt.HasText("K") {
				t.Fatalf("texts %q, want %q and K", tt.Texts(), tc.wantText)
			}
			k, ok := tt.Find("K")
			if !ok {
				t.Fatal("missing hotkey text K")
			}
			cy := k.Y + k.H/2
			// 10 DIPs above/below the vertical center is inside the 24 DIP bar (±12) but outside a 16 DIP chip (±8).
			for _, dy := range []float32{-10, 10} {
				got := testkit.PixelAt(tt, 400, k.X, cy+dy)
				if testkit.Near(got, chipBg) || !testkit.Near(got, tk.BgContainer) {
					t.Fatalf("at dy=%v: pixel=%+v, want BgContainer %+v (outside chipBg %+v)", dy, got, tk.BgContainer, chipBg)
				}
			}

			// Verify shortcut focus hides the badge and typing + Clear keeps working.
			tt.Key(tc.mods, ui.KeyK)
			tt.Frame()
			if !tt.Focused("search") {
				t.Fatalf("shortcut did not focus small search bar")
			}
			if tt.HasText("K") {
				t.Errorf("hotkey badge still visible while small search bar is focused: %q", tt.Texts())
			}
			tt.Type("aion")
			tt.Frame()
			if q.Get() != "aion" {
				t.Fatalf("query=%q, want aion", q.Get())
			}
			clear := role(t, tt, ui.RoleButton, "Clear")
			tt.ClickAt(clear.Center())
			tt.Frame()
			if q.Get() != "" {
				t.Fatalf("query=%q after Clear, want empty", q.Get())
			}
		})
	}
}

func TestSearchBarBareShortcutLeavesAFocusedFieldAlone(t *testing.T) {
	q, other := ui.NewSignal(""), ui.NewSignal("")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			SearchBar(q, SearchBarProps{ShortKey: "slash", Platform: display.HotkeyOther}).Label("search")
			ui.TextInputBase(other).Label("editor").Style(s.Width(s.Fill))
		})
	}, 400, 200)
	if err := tt.Click("editor"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.Focused("editor") {
		t.Fatal("the editor did not take the focus")
	}
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if tt.Focused("search") {
		t.Error("bare / pulled the focus out of a field that takes text")
	}
	if !tt.Focused("editor") {
		t.Error("bare / did not leave the editor focused")
	}

	// With no field taking text, the same shortcut still focuses the search.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if !tt.Focused("search") {
		t.Error("bare / did not focus the search while no field took text")
	}
}

// TestSearchBarFunctionKeyShortcutFocusesFromAField pins that a function key,
// which types no text into a field, still takes the search's shortcut while a
// field has the focus: F2 pulls no character out of the field, so it may pull
// the focus to the search, as it did before bare keys yielded to typing.
func TestSearchBarFunctionKeyShortcutFocusesFromAField(t *testing.T) {
	q, other := ui.NewSignal(""), ui.NewSignal("")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			SearchBar(q, SearchBarProps{ShortKey: "f2", Platform: display.HotkeyOther}).Label("search")
			ui.TextInputBase(other).Label("editor").Style(s.Width(s.Fill))
		})
	}, 400, 200)
	if err := tt.Click("editor"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.Focused("editor") {
		t.Fatal("the editor did not take the focus")
	}
	tt.Key(0, ui.KeyF2)
	tt.Frame()
	if !tt.Focused("search") {
		t.Error("F2 did not focus the search while a field took text")
	}
	if other.Get() != "" {
		t.Errorf("the editor holds %q after F2, want it to type nothing", other.Get())
	}
}

// TestSearchBarBareShortcutYieldsTheKeyToTyping pins that a bare key, "/", is
// not claimed by any window Shortcut while a field takes text: MyGo reports a
// key a shortcut matched as handled even when the shortcut's function declines
// it, so the character would never reach the field. The search's shortcut is
// expected to exist only with nothing focused; the spy registered before it
// fires exactly when the search's own is out of the way, showing it is gone
// rather than silently matching.
func TestSearchBarBareShortcutYieldsTheKeyToTyping(t *testing.T) {
	q, other := ui.NewSignal(""), ui.NewSignal("")
	spy := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Shortcut(0, ui.KeySlash, func() { spy++ })
			SearchBar(q, SearchBarProps{ShortKey: "slash", Platform: display.HotkeyOther}).Label("search")
			ui.TextInputBase(other).Label("editor").Style(s.Width(s.Fill))
		})
	}, 400, 200)

	// With nothing focused, the search's shortcut, registered after the spy,
	// hears / and takes the focus.
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if !tt.Focused("search") {
		t.Fatal("bare / did not focus the search with nothing focused")
	}
	if spy != 0 {
		t.Fatalf("the spy ran %d times while the search's shortcut was registered", spy)
	}

	// A field taking text: the search's shortcut is unregistered, and / is left
	// to the field rather than swallowed.
	if err := tt.Click("editor"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	spy = 0
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if spy != 1 {
		t.Fatalf("a bare-key shortcut still claimed / while a field takes text (spy ran %d times)", spy)
	}
	if !tt.Focused("editor") {
		t.Error("bare / did not leave the field that takes text focused")
	}
	tt.Type("/")
	tt.Frame()
	if other.Get() != "/" {
		t.Errorf("the field holds %q, want / typed", other.Get())
	}
}

// TestSearchBarUnmountLeavesTheSlashToTheRemainingOne pins that a SearchBar
// takes its bare-key handler away as it unmounts: a handler the window's root
// kept per SearchBar would stay behind, take "/" ahead of the ones still
// mounted, and focus a field that is gone. The spy registered first shows when
// none of the SearchBars' handlers is left in the way.
func TestSearchBarUnmountLeavesTheSlashToTheRemainingOne(t *testing.T) {
	q1, q2 := ui.NewSignal(""), ui.NewSignal("")
	first, second := ui.NewSignal(true), ui.NewSignal(true)
	spy := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Shortcut(0, ui.KeySlash, func() { spy++ })
			ui.Show(first.Get, func() {
				SearchBar(q1, SearchBarProps{ShortKey: "slash", Platform: display.HotkeyOther}).Label("first")
			})
			ui.Show(second.Get, func() {
				SearchBar(q2, SearchBarProps{ShortKey: "slash", Platform: display.HotkeyOther}).Label("second")
			})
			ui.Button("Elsewhere")
		})
	}, 480, 240)

	// Both mounted: the one made last hears the key first.
	if err := tt.Click("Elsewhere"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if !tt.Focused("second") {
		t.Fatal("with both bars mounted, / did not focus the one made last")
	}

	// The last made goes: the one left takes the key.
	second.Set(false)
	tt.Frame()
	if err := tt.Click("Elsewhere"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if !tt.Focused("first") {
		t.Error("after the last bar unmounted, / did not reach the remaining bar")
	}
	if spy != 0 {
		t.Errorf("the spy ran %d times while a bar was mounted", spy)
	}

	// All gone: nothing of the bars hears / any more, and the spy after them
	// runs where their handlers would have taken it.
	first.Set(false)
	tt.Frame()
	if err := tt.Click("Elsewhere"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	spy = 0
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if spy != 1 {
		t.Errorf("a SearchBar's handler still took / after every bar unmounted (spy ran %d times)", spy)
	}
	if !tt.Focused("Elsewhere") {
		t.Error("/ moved the focus after every bar unmounted")
	}
}

// TestSearchBarLeavesTheSlashToAnOverlayField pins that the fallback window
// Shortcut for a bare key is out of the way while a field in a non-modal
// overlay takes text: MyGo tells no binding of a focus moving into an overlay,
// and a window Shortcut takes a key it matches even when its function declines
// it, so the shortcut has to be gone before the key is routed. The spy
// registered before the search shows it is gone.
func TestSearchBarLeavesTheSlashToAnOverlayField(t *testing.T) {
	q, overlayText := ui.NewSignal(""), ui.NewSignal("")
	show := ui.NewSignal(false)
	spy := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Shortcut(0, ui.KeySlash, func() { spy++ })
			SearchBar(q, SearchBarProps{ShortKey: "slash", Platform: display.HotkeyOther}).Label("search")
			ui.Show(show.Get, func() {
				ui.Overlay(func() {
					ui.TextInputBase(overlayText).Label("overlay field").
						Style(s.Position(s.Absolute), s.Left(20), s.Top(90), s.Width(160))
				})
			})
		})
	}, 400, 240)

	show.Set(true)
	tt.Frame()
	if err := tt.Click("overlay field"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.Focused("overlay field") {
		t.Fatal("the overlay field did not take the focus")
	}

	// / must type into the overlay's field, not pull the focus to the search:
	// the search's shortcut is unregistered, and only the spy hears it.
	spy = 0
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if spy != 1 {
		t.Errorf("the search's shortcut still matched / while the overlay's field took text (spy ran %d times)", spy)
	}
	if tt.Focused("search") {
		t.Error("bare / pulled the focus out of the overlay's field")
	}
	if !tt.Focused("overlay field") {
		t.Error("bare / did not leave the overlay's field focused")
	}
	tt.Type("/")
	tt.Frame()
	if overlayText.Get() != "/" {
		t.Errorf("the overlay's field holds %q, want / typed", overlayText.Get())
	}

	// With nothing focused again, the same key focuses the search.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	tt.Key(0, ui.KeySlash)
	tt.Frame()
	if !tt.Focused("search") {
		t.Error("bare / did not focus the search once no field took text")
	}
}

func TestSearchBarModifiedShortcutFocusesFromAField(t *testing.T) {
	q, other := ui.NewSignal(""), ui.NewSignal("")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			SearchBar(q, SearchBarProps{ShortKey: "mod+k", Platform: display.HotkeyApple}).Label("search")
			ui.TextInputBase(other).Label("editor").Style(s.Width(s.Fill))
		})
	}, 400, 200)
	if err := tt.Click("editor"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Key(ui.Super, ui.KeyK)
	tt.Frame()
	if !tt.Focused("search") {
		t.Error("Cmd+K did not focus the search while a field took text")
	}
}

// TestSearchBarEnterShortcutLeavesAFocusedButtonItsActivation pins that an
// Enter shortcut of a SearchBar does not take the key from a focused button:
// MyGo lets a focused button take Enter before the window's shortcuts, and the
// search must stay behind that, firing the button's OnClick once and leaving it
// focused, as it did before bare keys yielded to typing.
func TestSearchBarEnterShortcutLeavesAFocusedButtonItsActivation(t *testing.T) {
	q := ui.NewSignal("")
	clicks := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			SearchBar(q, SearchBarProps{ShortKey: "enter", Platform: display.HotkeyOther}).Label("search")
			ui.Button("Activate").OnClick(func() { clicks++ })
		})
	}, 400, 200)
	if err := tt.Focus("Activate"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.Focused("Activate") {
		t.Fatal("the button did not take the focus")
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if clicks != 1 {
		t.Errorf("Enter ran the button's OnClick %d times, want 1", clicks)
	}
	if !tt.Focused("Activate") {
		t.Error("Enter pulled the focus out of the button to the search")
	}
}

// TestSearchBarSpaceShortcutLeavesAFocusedButtonItsActivation pins the same for
// Space: the focused button takes it before the window's shortcuts, its OnClick
// runs once and it stays focused. With nothing focused, the same key focuses
// the search instead. Space also stays out of a field that takes text, which
// types it.
func TestSearchBarSpaceShortcutLeavesAFocusedButtonItsActivation(t *testing.T) {
	q, other := ui.NewSignal(""), ui.NewSignal("")
	clicks := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			SearchBar(q, SearchBarProps{ShortKey: "space", Platform: display.HotkeyOther}).Label("search")
			ui.Button("Activate").OnClick(func() { clicks++ })
			ui.TextInputBase(other).Label("editor").Style(s.Width(s.Fill))
		})
	}, 400, 200)

	// A focused button keeps its activation and its focus.
	if err := tt.Focus("Activate"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Key(0, ui.KeySpace)
	tt.Frame()
	if clicks != 1 {
		t.Errorf("Space ran the button's OnClick %d times, want 1", clicks)
	}
	if !tt.Focused("Activate") {
		t.Error("Space pulled the focus out of the button to the search")
	}

	// A field that takes text types the space, keeping the focus.
	if err := tt.Click("editor"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Key(0, ui.KeySpace)
	tt.Type(" ")
	tt.Frame()
	if other.Get() != " " {
		t.Errorf("the editor holds %q, want the space typed", other.Get())
	}
	if !tt.Focused("editor") {
		t.Error("Space pulled the focus out of the field that takes text")
	}

	// With nothing focused, the shortcut focuses the search.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	tt.Key(0, ui.KeySpace)
	tt.Frame()
	if !tt.Focused("search") {
		t.Error("Space did not focus the search with nothing focused")
	}
	if clicks != 1 {
		t.Errorf("the button's OnClick ran %d times in all, want 1", clicks)
	}
}

func TestSearchBarShortcutYieldsToText(t *testing.T) {
	for _, tc := range []struct {
		name string
		mods ui.Modifiers
		key  ui.Key
		want bool
	}{
		{"slash", 0, ui.KeySlash, true},
		{"letter", 0, ui.KeyK, true},
		{"space", 0, ui.KeySpace, true},
		{"shifted slash", ui.Shift, ui.KeySlash, true},
		{"function key", 0, ui.KeyF2, false},
		{"escape", 0, ui.KeyEscape, false},
		{"enter", 0, ui.KeyEnter, false},
		{"alt letter", ui.Alt, ui.KeyK, false},
		{"cmd letter", ui.Cmd, ui.KeyK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := searchBarShortcutYieldsToText(tc.mods, tc.key); got != tc.want {
				t.Errorf("searchBarShortcutYieldsToText(%v, %v) = %v, want %v", tc.mods, tc.key, got, tc.want)
			}
		})
	}
}

func TestSearchBarOuterChromeFocusesInputAndMarksSearch(t *testing.T) {
	q := ui.NewSignal("")
	tt := searchTester(t, q, SearchBarProps{})

	info, ok := tt.AccessByRole(ui.RoleTextField, "search")
	if !ok {
		t.Fatal("no search field")
	}
	if !info.Search {
		t.Error("SearchBar text input does not expose AccessSearch (in.Search())")
	}
	cy := info.Bounds.Y + info.Bounds.H/2

	// Clicking the search icon / left padding focuses the search input.
	tt.ClickAt(ui.Point{X: info.Bounds.X - 12, Y: cy})
	tt.Frame()
	if !tt.Focused("search") {
		t.Fatal("clicking SearchBar prefix icon did not focus the text input")
	}

	// Move focus away, then click the right padding area.
	if err := tt.Click("Elsewhere"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W + 6, Y: cy})
	tt.Frame()
	if !tt.Focused("search") {
		t.Fatal("clicking SearchBar right padding did not focus the text input")
	}
}

func TestSearchBarClearKeepsFocusNotTabStopAndUndoable(t *testing.T) {
	q := ui.NewSignal("")
	blurs := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Gap(8)).Children(func() {
			in := SearchBar(q, SearchBarProps{})
			in.Label("search").OnFocus(func(focused bool) {
				if !focused {
					blurs++
				}
			})
			ui.Button("Elsewhere")
		})
	}, 400, 200)

	if err := tt.Click("search"); err != nil {
		t.Fatal(err)
	}
	tt.Type("agents")
	tt.Frame()
	if q.Get() != "agents" {
		t.Fatalf("query = %q, want agents", q.Get())
	}

	// Tab from the search input skips the Clear button and lands on Elsewhere.
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if !tt.Focused("Elsewhere") {
		t.Fatal("Tab did not skip Clear button to focus Elsewhere")
	}

	// Refocus search, reset blur counter, click Clear: keeps focus without blurring and is undoable.
	if err := tt.Click("search"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	blurs = 0

	clearInfo, ok := tt.AccessByRole(ui.RoleButton, "Clear")
	if !ok {
		t.Fatal("no clear button")
	}
	tt.ClickAt(clearInfo.Bounds.Center())
	tt.Frame()
	if q.Get() != "" {
		t.Fatalf("query = %q after clear, want empty", q.Get())
	}
	if !tt.Focused("search") {
		t.Fatal("search input lost focus after clicking Clear")
	}
	if blurs != 0 {
		t.Errorf("search input blurred %d times when clicking Clear, want 0 (KeepFocus)", blurs)
	}

	// Undo restores the cleared text.
	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if q.Get() != "agents" {
		t.Errorf("query = %q after Undo, want agents", q.Get())
	}
}

func TestSearchBarEscapeClearsBeforeDismissingPopover(t *testing.T) {
	q := ui.NewSignal("")
	open := ui.NewSignal(true)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			anchor := ui.Button("Open")
			ui.Popover(anchor, open, func(panel ui.Element) {
				panel.Style(s.Width(260), s.Padding(8))
				SearchBar(q, SearchBarProps{}).Label("search")
			})
		})
	}, 400, 240)

	if err := tt.Click("search"); err != nil {
		t.Fatal(err)
	}
	tt.Type("filter")
	tt.Frame()
	if q.Get() != "filter" {
		t.Fatalf("query = %q, want filter", q.Get())
	}

	// First Escape clears text and keeps the popover open.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if q.Get() != "" {
		t.Fatalf("query = %q after first Escape, want empty", q.Get())
	}
	if !open.Get() {
		t.Fatal("first Escape closed the popover instead of only clearing the non-empty SearchBar")
	}

	// Undo after Escape-clear restores the text.
	tt.Key(ui.Cmd, ui.KeyZ)
	tt.Frame()
	if q.Get() != "filter" {
		t.Fatalf("query = %q after Undo following Escape-clear, want filter", q.Get())
	}

	// Clear again with Escape, then a second Escape while empty dismisses the popover.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if q.Get() != "" || !open.Get() {
		t.Fatalf("after Escape-clear: query=%q open=%v, want empty & true", q.Get(), open.Get())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if open.Get() {
		t.Fatal("second Escape on empty SearchBar did not dismiss the popover")
	}
}

func TestSearchBarReadOnlyAndDisabledBlockEscapeAndClear(t *testing.T) {
	t.Run("readonly", func(t *testing.T) {
		q := ui.NewSignal("locked")
		open := ui.NewSignal(true)
		changes := 0
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Padding(20)).Children(func() {
				anchor := ui.Button("open")
				ui.Popover(anchor, open, func(panel ui.Element) {
					panel.Style(s.Width(260), s.Padding(8))
					SearchBar(q, SearchBarProps{}).ReadOnly(true).OnChange(func() { changes++ }).Label("ro-search")
				})
			})
		}, 400, 240)

		if err := tt.Click("ro-search"); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		// Clicking Clear on a read-only SearchBar must not clear or fire OnChange.
		if err := tt.Click("Clear"); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		if q.Get() != "locked" || changes != 0 {
			t.Fatalf("read-only Clear mutated query=%q changes=%d, want locked / 0", q.Get(), changes)
		}
		// Escape on a focused read-only SearchBar must not clear, must not fire OnChange,
		// and must propagate to dismiss the enclosing popover.
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if q.Get() != "locked" || changes != 0 {
			t.Fatalf("read-only Escape mutated query=%q changes=%d, want locked / 0", q.Get(), changes)
		}
		if open.Get() {
			t.Fatal("Escape on read-only SearchBar did not propagate to dismiss popover")
		}
	})

	t.Run("disabled", func(t *testing.T) {
		q := ui.NewSignal("frozen")
		changes := 0
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Padding(20)).Children(func() {
				SearchBar(q, SearchBarProps{}).Label("dis-search").Disabled(true).OnChange(func() { changes++ })
			})
		}, 400, 200)

		if err := tt.Click("Clear"); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
		if q.Get() != "frozen" || changes != 0 {
			t.Fatalf("disabled Clear mutated query=%q changes=%d, want frozen / 0", q.Get(), changes)
		}
	})
}
