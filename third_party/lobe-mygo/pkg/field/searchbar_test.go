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
