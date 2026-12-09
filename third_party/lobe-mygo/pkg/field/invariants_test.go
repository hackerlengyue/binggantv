package field

import (
	"math"
	"math/rand/v2"
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// TestProperty_InputNumberInvariants exercises InputNumber across 250 randomized
// stateful interactions covering typing, out-of-range clamping, NaN/Inf/garbage
// drafts, IME composition, dynamic DisabledWhen/ReadOnlyWhen toggles, stepper
// clicks, keyboard stepping, blur commits, and programmatic updates.
func TestProperty_InputNumberInvariants(t *testing.T) {
	const (
		minVal    = -10.0
		maxVal    = 25.0
		stepVal   = 0.5
		precision = 2
	)
	rng := rand.New(rand.NewPCG(20260501, 1337))

	val := ui.NewSignal(5.0)
	disabled := ui.NewSignal(false)
	readOnly := ui.NewSignal(false)

	var (
		onChangeCount   int
		lastOnChangeVal float64
		enclosingSubmit int
	)

	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Shortcut(ui.Cmd, ui.KeyEnter, func() { enclosingSubmit++ })
		ui.Column().Style(s.Padding(20), s.Gap(8)).Children(func() {
			InputNumber(val, InputNumberProps{
				Min:          minVal,
				Max:          maxVal,
				Step:         stepVal,
				Precision:    precision,
				DisabledWhen: disabled.Get,
				ReadOnlyWhen: readOnly.Get,
				OnChange: func(next float64) {
					onChangeCount++
					lastOnChangeVal = next
				},
			}).Label("num")
			ui.Button("Elsewhere")
		})
	}, 420, 220)

	composing := false
	samples := []string{"12.345", "-999", "999.99", "0", "-3.25", "abc", "", "NaN", "Inf", "-Inf", "7.5", "1e20", " 14.126 "}

	assertValueValid := func(step int, allowUnboundedProgrammatic bool) {
		t.Helper()
		v := val.Get()
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("step %d: value became %v", step, v)
		}
		if !allowUnboundedProgrammatic {
			if v < minVal-1e-9 || v > maxVal+1e-9 {
				t.Fatalf("step %d: user-committed value %v outside [%v, %v]", step, v, minVal, maxVal)
			}
			rounded := math.Round(v*100) / 100
			if math.Abs(v-rounded) > 1e-9 {
				t.Fatalf("step %d: user-committed value %v violated Precision=%d", step, v, precision)
			}
		}
	}

	for step := range 250 {
		prevVal := val.Get()
		prevChanges := onChangeCount
		prevSubmits := enclosingSubmit
		locked := disabled.Get() || readOnly.Get()

		op := rng.IntN(12)
		switch op {
		case 0: // Focus input via click
			if info, ok := tt.AccessByRole(ui.RoleTextField, "num"); ok {
				tt.ClickAt(info.Bounds.Center())
				tt.Frame()
			}
			composing = false
			if locked && (val.Get() != prevVal || onChangeCount != prevChanges) {
				t.Fatalf("step %d: focus while locked mutated value %v->%v changes %d->%d", step, prevVal, val.Get(), prevChanges, onChangeCount)
			}

		case 1: // Blur via Elsewhere click
			if info, ok := tt.AccessByRole(ui.RoleButton, "Elsewhere"); ok {
				tt.ClickAt(info.Bounds.Center())
				tt.Frame()
			}
			composing = false
			if locked && (val.Get() != prevVal || onChangeCount != prevChanges) {
				t.Fatalf("step %d: blur while locked mutated value %v->%v changes %d->%d", step, prevVal, val.Get(), prevChanges, onChangeCount)
			}
			assertValueValid(step, false)

		case 2: // Select all and type a draft
			if tt.Focused("num") && !composing {
				tt.Key(ui.Cmd, ui.KeyA)
				tt.Type(samples[rng.IntN(len(samples))])
				tt.Frame()
				if locked && (val.Get() != prevVal || onChangeCount != prevChanges) {
					t.Fatalf("step %d: typing while locked mutated value %v->%v changes %d->%d", step, prevVal, val.Get(), prevChanges, onChangeCount)
				}
			}

		case 3: // Commit with Enter
			if tt.Focused("num") && !composing {
				tt.Key(0, ui.KeyEnter)
				tt.Frame()
				if locked && (val.Get() != prevVal || onChangeCount != prevChanges) {
					t.Fatalf("step %d: Enter while locked mutated value %v->%v changes %d->%d", step, prevVal, val.Get(), prevChanges, onChangeCount)
				}
				assertValueValid(step, false)
			}

		case 4: // Cmd+Enter (must not leak while composing; commits before shortcut when active)
			if tt.Focused("num") {
				tt.Key(ui.Cmd, ui.KeyEnter)
				tt.Frame()
				if composing {
					if enclosingSubmit != prevSubmits {
						t.Fatalf("step %d: Cmd+Enter leaked to enclosing shortcut during IME composition", step)
					}
					if val.Get() != prevVal || onChangeCount != prevChanges {
						t.Fatalf("step %d: Cmd+Enter during IME composition mutated value %v->%v", step, prevVal, val.Get())
					}
				} else if locked && (val.Get() != prevVal || onChangeCount != prevChanges) {
					t.Fatalf("step %d: Cmd+Enter while locked mutated value %v->%v", step, prevVal, val.Get())
				}
				assertValueValid(step, false)
			}

		case 5, 6: // KeyUp / KeyDown
			if tt.Focused("num") {
				k := ui.KeyUp
				if op == 6 {
					k = ui.KeyDown
				}
				tt.Key(0, k)
				tt.Frame()
				if (locked || composing) && (val.Get() != prevVal || onChangeCount != prevChanges) {
					t.Fatalf("step %d: arrow key while locked=%v composing=%v mutated value %v->%v", step, locked, composing, prevVal, val.Get())
				}
				assertValueValid(step, false)
			}

		case 7, 8: // Click Increase / Decrease stepper
			name := "Increase"
			if op == 8 {
				name = "Decrease"
			}
			if info, ok := tt.AccessByRole(ui.RoleButton, name); ok {
				tt.ClickAt(info.Bounds.Center())
				tt.Frame()
				composing = false
				if locked && (val.Get() != prevVal || onChangeCount != prevChanges) {
					t.Fatalf("step %d: %s click while locked mutated value %v->%v changes %d->%d", step, name, prevVal, val.Get(), prevChanges, onChangeCount)
				}
				assertValueValid(step, false)
			}

		case 9: // Toggle IME composition
			if tt.Focused("num") && !locked {
				if !composing {
					tt.Compose("1a", 2)
					composing = true
				} else {
					tt.Compose("", 0)
					composing = false
				}
				tt.Frame()
			}

		case 10: // Toggle DisabledWhen or ReadOnlyWhen dynamically
			if rng.IntN(2) == 0 {
				disabled.Set(!disabled.Get())
			} else {
				readOnly.Set(!readOnly.Get())
			}
			tt.Frame()
			if disabled.Get() {
				composing = false
			}
			// Toggling disabled/readOnly must never commit a pending draft or fire OnChange.
			if val.Get() != prevVal || onChangeCount != prevChanges {
				t.Fatalf("step %d: toggling disabled=%v readOnly=%v mutated value %v->%v changes %d->%d",
					step, disabled.Get(), readOnly.Get(), prevVal, val.Get(), prevChanges, onChangeCount)
			}

		case 11: // Programmatic value.Set must never fire OnChange
			next := float64(rng.IntN(36)-10) + 0.5*float64(rng.IntN(2))
			val.Set(next)
			tt.Frame()
			if onChangeCount != prevChanges {
				t.Fatalf("step %d: programmatic val.Set(%v) fired OnChange (%d -> %d)", step, next, prevChanges, onChangeCount)
			}
			assertValueValid(step, false)
		}

		if onChangeCount > prevChanges && lastOnChangeVal != val.Get() {
			t.Fatalf("step %d: OnChange reported %v but signal holds %v", step, lastOnChangeVal, val.Get())
		}
	}
}

// TestProperty_SearchBarEscapeBeforePopover runs 120 randomized stateful steps
// with SearchBar mounted inside a ui.PopoverBase and verifies that Escape clears
// a non-empty query BEFORE allowing a second Escape to dismiss the popover.
func TestProperty_SearchBarEscapeBeforePopover(t *testing.T) {
	rng := rand.New(rand.NewPCG(20260502, 9001))
	open := ui.NewSignal(true)
	query := ui.NewSignal("")
	realComposing := false

	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Gap(8)).Children(func() {
			anchor := ui.Button("Trigger")
			ui.PopoverBase(anchor, open, func(panel ui.Element) {
				panel.Style(s.Padding(12), s.Width(240)).Children(func() {
					in := SearchBar(query, SearchBarProps{})
					in.Label("pop-search")
					ui.Watch(in.Composing, func(v, _ bool) { realComposing = v })
				})
			}, ui.Placement{Side: ui.SideBottom, Align: s.Center, Offset: 6})
			ui.Button("Outside")
		})
	}, 420, 260)

	words := []string{"alpha", "beta", "tv", "4k", "x"}
	escapeClearedCount := 0
	escapeClosedCount := 0

	for step := range 120 {
		if !open.Get() {
			open.Set(true)
			tt.Frame()
		}

		switch rng.IntN(6) {
		case 0: // Focus search bar inside popover
			if err := tt.Click("pop-search"); err == nil {
				tt.Frame()
			}

		case 1: // Type into search bar
			if !tt.Focused("pop-search") {
				_ = tt.Click("pop-search")
				tt.Frame()
			}
			if !realComposing {
				tt.Type(words[rng.IntN(len(words))])
				tt.Frame()
			}

		case 2: // Press Escape: core Escape-before-popover invariant!
			wasFocused := tt.Focused("pop-search")
			beforeQuery := query.Get()
			wasComposing := realComposing
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			if wasFocused && !wasComposing {
				if beforeQuery != "" {
					if query.Get() != "" {
						t.Fatalf("step %d: Escape on non-empty SearchBar left query=%q, want empty", step, query.Get())
					}
					if !open.Get() {
						t.Fatalf("step %d: Escape on non-empty SearchBar closed popover instead of clearing query first", step)
					}
					escapeClearedCount++
				} else {
					if open.Get() {
						t.Fatalf("step %d: Escape on empty SearchBar did not close popover", step)
					}
					escapeClosedCount++
				}
			} else if wasComposing {
				// While IME is composing, Escape must NOT clear the committed query or close the popover.
				if !open.Get() {
					t.Fatalf("step %d: Escape during IME composition closed popover", step)
				}
				if query.Get() != beforeQuery {
					t.Fatalf("step %d: Escape during IME composition mutated query %q -> %q", step, beforeQuery, query.Get())
				}
				// Simulate the IME ending preedit afterward.
				tt.Compose("", 0)
				tt.Frame()
			}

		case 3: // Click Clear button if visible
			if !realComposing {
				if info, ok := tt.AccessByRole(ui.RoleButton, "Clear"); ok {
					tt.ClickAt(info.Bounds.Center())
					tt.Frame()
					if query.Get() != "" {
						t.Fatalf("step %d: Clear button left query=%q", step, query.Get())
					}
					if !open.Get() {
						t.Fatalf("step %d: Clear button closed popover", step)
					}
				}
			}

		case 4: // Toggle IME composition inside focused SearchBar
			if tt.Focused("pop-search") {
				if !realComposing {
					tt.Compose("ni", 2)
				} else {
					tt.Compose("", 0)
				}
				tt.Frame()
			}

		case 5: // Programmatic query update while open
			query.Set(words[rng.IntN(len(words))])
			tt.Frame()
		}
	}

	if escapeClearedCount == 0 || escapeClosedCount == 0 {
		t.Fatalf("insufficient Escape coverage: cleared=%d closed=%d", escapeClearedCount, escapeClosedCount)
	}
	t.Logf("SearchBar Escape-before-popover verified: %d clear-first escapes, %d close-popover escapes", escapeClearedCount, escapeClosedCount)
}
