package overlay

import (
	"math/rand/v2"
	"runtime"
	"testing"
	"time"
	"weak"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func countVisibleTooltips(tt *ui.Tester) int {
	n := 0
	for _, info := range tt.AccessAll() {
		if info.Role == ui.RoleTooltip {
			n++
		}
	}
	return n
}

// TestProperty_TooltipSingleVisibleInvariant verifies that at most one tooltip
// is ever visible per window across 200 randomized hover, focus, dismiss,
// dynamic theme.Scope TooltipDelay switches, and multi-window close transitions.
func TestProperty_TooltipSingleVisibleInvariant(t *testing.T) {
	rng := rand.New(rand.NewPCG(20260504, 7777))

	// Three scope themes with distinct TooltipDelays (600ms, 120ms, immediate -1ms).
	slowTh := theme.DeriveTheme(theme.Default().Theme(false), func(th *ui.Theme, _ *theme.Tokens) {
		th.TooltipDelay = 600 * time.Millisecond
	})
	medTh := theme.DeriveTheme(theme.Default().Theme(false), func(th *ui.Theme, _ *theme.Tokens) {
		th.TooltipDelay = 120 * time.Millisecond
	})
	instantTh := theme.DeriveTheme(theme.Default().Theme(false), func(th *ui.Theme, _ *theme.Tokens) {
		th.TooltipDelay = -1 * time.Millisecond
	})
	scopeThemes := []*ui.Theme{slowTh, medTh, instantTh}
	scopeSig := ui.NewSignal(slowTh)

	tt1 := testkit.NewTester(t, func() {
		theme.Apply()
		theme.Scope(scopeSig).Style(s.Width(s.Fill), s.Height(s.Fill), s.Padding(40)).Children(func() {
			ui.Row().Style(s.Gap(24)).Children(func() {
				for _, spec := range []struct{ btn, tip string }{
					{"Alpha", "Tip Alpha"},
					{"Beta", "Tip Beta"},
					{"Gamma", "Tip Gamma"},
				} {
					b := ui.ButtonBase().Label(spec.btn).Style(s.Width(80), s.Height(32))
					b.Children(func() { ui.Text(spec.btn) })
					Tooltip(b, spec.tip, TooltipProps{Placement: Bottom})
				}
			})
		})
	}, 480, 240)

	// Open a second window with its own tooltip (plain ui.NewTester so no
	// t.Cleanup retains it), activate it, then drop it and verify GC.
	var win2Ctx weak.Pointer[ui.Context]
	func() {
		tt2 := ui.NewTester(func() {
			theme.Apply()
			win2Ctx = weak.Make(ui.Current())
			ui.Row().Style(s.Padding(40)).Children(func() {
				b := ui.ButtonBase().Label("OtherWin").Style(s.Width(80), s.Height(32))
				b.Children(func() { ui.Text("OtherWin") })
				Tooltip(b, "Other Window Tip", TooltipProps{})
			})
		}, 320, 200)
		if info, ok := tt2.AccessByRole(ui.RoleButton, "OtherWin"); ok {
			tt2.MoveTo(info.Bounds.Center())
			tt2.Advance(700 * time.Millisecond)
			if got := countVisibleTooltips(tt2); got != 1 {
				t.Fatalf("window 2 visible tooltips = %d, want 1", got)
			}
		}
	}()
	runtime.GC()
	runtime.GC()
	if win2Ctx.Value() != nil {
		t.Fatal("window 2 *ui.Context leaked in tooltip registry after window drop")
	}

	anchors := []string{"Alpha", "Beta", "Gamma"}
	delays := []time.Duration{20 * time.Millisecond, 90 * time.Millisecond, 200 * time.Millisecond, 650 * time.Millisecond}
	seenVisible := 0

	for step := range 200 {
		switch rng.IntN(7) {
		case 0, 1: // Hover one of the 3 anchors
			name := anchors[rng.IntN(len(anchors))]
			if info, ok := tt1.AccessByRole(ui.RoleButton, name); ok {
				tt1.MoveTo(info.Bounds.Center())
				tt1.Frame()
			}
		case 2: // Leave all anchors
			tt1.MoveTo(ui.Point{X: 5, Y: 5})
			tt1.Frame()
		case 3: // Keyboard focus cycle via Tab
			tt1.Key(0, ui.KeyTab)
			tt1.Frame()
		case 4: // Dismiss with Escape
			tt1.Key(0, ui.KeyEscape)
			tt1.Frame()
		case 5: // Click a random anchor (dismisses active tip)
			name := anchors[rng.IntN(len(anchors))]
			if info, ok := tt1.AccessByRole(ui.RoleButton, name); ok {
				tt1.ClickAt(info.Bounds.Center())
				tt1.Frame()
			}
		case 6: // Dynamically switch theme.Scope TooltipDelay mid-hover!
			scopeSig.Set(scopeThemes[rng.IntN(len(scopeThemes))])
			tt1.Frame()
		}

		// Randomly advance clock after action.
		if rng.IntN(2) == 0 {
			tt1.Advance(delays[rng.IntN(len(delays))])
		}

		n := countVisibleTooltips(tt1)
		if n > 1 {
			t.Fatalf("step %d: %d tooltips visible simultaneously, want <= 1", step, n)
		}
		if n == 1 {
			seenVisible++
		}
	}

	// Verify leaving and pressing Escape clears any remaining tooltip cleanly.
	tt1.MoveTo(ui.Point{X: 5, Y: 5})
	tt1.Key(0, ui.KeyEscape)
	tt1.Advance(time.Second)
	if got := countVisibleTooltips(tt1); got != 0 {
		t.Fatalf("tooltips still visible after leave+Escape+settle: %d", got)
	}
	if seenVisible == 0 {
		t.Fatal("randomized tooltip run never observed a visible tooltip")
	}
	t.Logf("Tooltip <=1 invariant verified across 200 randomized steps (%d visible observations, window-2 GC clean)", seenVisible)
}
