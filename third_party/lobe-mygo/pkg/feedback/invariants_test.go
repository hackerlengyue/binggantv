package feedback

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
)

func colorDist(a, b s.Color) float64 {
	dr := float64(a.R) - float64(b.R)
	dg := float64(a.G) - float64(b.G)
	db := float64(a.B) - float64(b.B)
	return math.Sqrt(dr*dr + dg*dg + db*db)
}

// TestProperty_FloatingPanelFadeMonotonicity verifies fade monotonicity during
// open and close transitions plus 150-step randomized rapid open/close/Escape/
// outside-press stress for both unmasked and masked FloatingPanel variants.
func TestProperty_FloatingPanelFadeMonotonicity(t *testing.T) {
	for _, mask := range []bool{false, true} {
		name := "unmasked"
		if mask {
			name = "masked"
		}
		t.Run(name, func(t *testing.T) {
			a := newFloatApp(false)
			a.p = FloatingPanelProps{
				Title:  "Run",
				Width:  360,
				Height: 240,
				Mask:   mask,
			}
			a.w, a.h = 600, 400
			tt := floatTester(t, a)
			tt.Advance(300 * time.Millisecond)

			// Sample a point inside the settled panel interior (bottom-right anchored,
			// offset 8 -> panel covers [232..592] x [152..392]).
			sampleX, sampleY := float32(410), float32(280)
			bg := testkit.PixelAt(tt, 600, sampleX, sampleY)

			// 1. Sustained open fade: distance from background must be monotonically non-decreasing.
			a.open.Set(true)
			tt.Frame()
			prevDist := -1.0
			for step := range 14 {
				tt.Advance(20 * time.Millisecond)
				d := colorDist(testkit.PixelAt(tt, 600, sampleX, sampleY), bg)
				if prevDist >= 0 && d+2.0 < prevDist {
					t.Fatalf("open fade step %d regressed: dist %.2f < prev %.2f", step, d, prevDist)
				}
				prevDist = d
			}
			if _, ok := tt.AccessByRole(ui.RoleDialog, "Run"); !ok {
				t.Fatal("panel dialog missing after open settled")
			}

			// 2. Sustained close fade: distance from background must be monotonically non-increasing
			// and settle back to exact background.
			a.open.Set(false)
			tt.Frame()
			if mask {
				// Masked panel pops modal layer on the very first closed frame so background
				// interactions are never blocked during exit fade.
				if _, ok := tt.AccessByRole(ui.RoleDialog, "Run"); ok {
					t.Fatal("masked panel remained in modal dialog tree after open=false")
				}
			}
			prevDist = math.Inf(1)
			for step := range 16 {
				tt.Advance(20 * time.Millisecond)
				d := colorDist(testkit.PixelAt(tt, 600, sampleX, sampleY), bg)
				if d > prevDist+2.0 {
					t.Fatalf("close fade step %d increased: dist %.2f > prev %.2f", step, d, prevDist)
				}
				prevDist = d
			}
			if got := testkit.PixelAt(tt, 600, sampleX, sampleY); !testkit.Near(got, bg) {
				t.Fatalf("panel pixel after close settled = %+v, want background %+v", got, bg)
			}
			if _, ok := tt.AccessByRole(ui.RoleDialog, "Run"); ok {
				t.Fatal("panel dialog still mounted after close settled")
			}

			// 3. Randomized rapid open/close/Escape/outside-press/advance stress (150 steps).
			rng := rand.New(rand.NewPCG(20260503, uint64(len(name))))
			durations := []time.Duration{16 * time.Millisecond, 35 * time.Millisecond, 80 * time.Millisecond, 260 * time.Millisecond}
			for step := range 150 {
				switch rng.IntN(5) {
				case 0:
					a.open.Set(true)
					tt.Frame()
				case 1:
					a.open.Set(false)
					tt.Frame()
				case 2:
					tt.Key(0, ui.KeyEscape)
					tt.Frame()
				case 3:
					tt.ClickAt(ui.Point{X: 20, Y: 20})
					tt.Frame()
				case 4:
					tt.Advance(durations[rng.IntN(len(durations))])
				}

				// Periodically settle and verify exact open <-> mounted & visible invariant.
				if step%10 == 9 {
					tt.Advance(320 * time.Millisecond)
					_, hasDialog := tt.AccessByRole(ui.RoleDialog, "Run")
					if a.open.Get() && !hasDialog {
						t.Fatalf("step %d: open=true after settle, but dialog missing", step)
					}
					if !a.open.Get() && hasDialog {
						t.Fatalf("step %d: open=false after settle, but dialog still mounted", step)
					}
					if !a.open.Get() {
						if got := testkit.PixelAt(tt, 600, sampleX, sampleY); !testkit.Near(got, bg) {
							t.Fatalf("step %d: closed settled pixel = %+v, want bg %+v", step, got, bg)
						}
					}
				}
			}

			// Final closed settle: background button must be clickable again.
			a.open.Set(false)
			tt.Advance(320 * time.Millisecond)
			beforeUnder := a.under
			tt.ClickAt(ui.Point{X: 20, Y: 20})
			tt.Frame()
			if a.under != beforeUnder+1 {
				t.Fatalf("background button click after final close: under=%d, want %d", a.under, beforeUnder+1)
			}
		})
	}
}
