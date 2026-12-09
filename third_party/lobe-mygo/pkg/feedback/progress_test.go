package feedback

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func progressTester[V ui.FloatValue](t *testing.T, percent V, p ProgressProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(240)).Children(func() {
			Progress(percent, p)
		})
	}, 240, 140)
}

func TestProgressLineFillsAndAnimates(t *testing.T) {
	tk := theme.Light()
	pct := ui.NewSignal(0.0)
	tt := progressTester(t, pct.Get, ProgressProps{ShowInfo: true, Label: "Uploading"})
	pct.Set(40)
	tt.Advance(30 * time.Millisecond)
	label, _ := tt.Find("Uploading")
	y := label.Y + label.H + 6 + 2
	mid := testkit.PixelAt(tt, 240, 20+200*0.3, y)
	tt.Advance(time.Second)
	tt.Frame()
	if !tt.HasText("40%") {
		t.Errorf("texts %q, want 40%%", tt.Texts())
	}
	if got := testkit.PixelAt(tt, 240, 20+200*0.3, y); !testkit.Near(got, tk.Primary) {
		t.Errorf("track at 30%% %+v, want filled", got)
	}
	if got := testkit.PixelAt(tt, 240, 20+200*0.6, y); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillTertiary)) {
		t.Errorf("track at 60%% %+v, want the empty track", got)
	}
	if testkit.Near(mid, tk.Primary) {
		t.Error("the bar reached 30% within ~50 ms: want it growing over 300 ms")
	}
}

func TestProgressStatusAndCircle(t *testing.T) {
	tt := progressTester(t, 100.0, ProgressProps{ShowInfo: true, Status: ProgressSuccess})
	if tt.HasText("100%") {
		t.Error("success shows the percent instead of a check")
	}
	tt = progressTester(t, 75.0, ProgressProps{Type: ProgressCircle, ShowInfo: true})
	r, ok := tt.Find("75%")
	if !ok {
		t.Fatalf("circle: %q", tt.Texts())
	}
	if cx := r.X + r.W/2; cx < 39 || cx > 41 {
		t.Errorf("circle info at x %v, want centered in the 40 DIP circle", cx)
	}
}

func TestProgressStatusSource(t *testing.T) {
	pct := ui.NewSignal(50.0)
	status := ui.NewSignal(ProgressActive)
	tt := progressTester(t, pct.Get, ProgressProps{ShowInfo: true, StatusSource: status.Get})
	if !tt.HasText("50%") {
		t.Fatalf("texts %q, want 50%%", tt.Texts())
	}
	status.Set(ProgressSuccess)
	tt.Advance(time.Second)
	tt.Frame()
	if tt.HasText("50%") {
		t.Error("success still shows the percent")
	}
}

func TestProgressSegments(t *testing.T) {
	tk := theme.Light()
	tt := progressTester(t, 50.0, ProgressProps{Variant: ProgressSegments, Segments: 10})
	tt.Advance(time.Second)
	tt.Frame()
	step := float32(200+2) / 10
	if got := testkit.PixelAt(tt, 240, 20+step*4+step/2-1, 24); !testkit.Near(got, tk.Primary) {
		t.Errorf("5th segment %+v, want filled", got)
	}
	if got := testkit.PixelAt(tt, 240, 20+step*5+step/2-1, 24); testkit.Near(got, tk.Primary) {
		t.Error("6th segment filled at 50%")
	}
}

func TestProgressInsetFillsToThePercent(t *testing.T) {
	tk := theme.Light()
	tt := progressTester(t, 65.0, ProgressProps{Variant: ProgressInset})
	if got := testkit.PixelAt(tt, 240, 20+200*0.5, 24); !testkit.Near(got, tk.Primary) {
		t.Errorf("inset at 50%% of 65%% %+v, want filled on the first frame", got)
	}
	if got := testkit.PixelAt(tt, 240, 20+200*0.8, 24); testkit.Near(got, tk.Primary) {
		t.Error("inset filled at 80%")
	}
}

func TestProgressDescriptionText(t *testing.T) {
	desc := ui.NewSignal("")
	tt := progressTester(t, 30.0, ProgressProps{DescriptionText: desc.Get})
	desc.Set("3 of 10 files")
	tt.Frame()
	if !tt.HasText("3 of 10 files") {
		t.Errorf("description did not follow its source: %q", tt.Texts())
	}
}

// circleTop is a pixel on the ring of a Middle-size circle at 100%: the
// circle sits 20 DIPs into the tester's column, 40 DIPs wide, its stroke 3
// DIPs wide around a radius of 17.
var circleTop = ui.Point{X: 40, Y: 23}

func TestProgressCircleFollowsScopedPrimary(t *testing.T) {
	a := *theme.Light()
	a.Primary = s.RGB(200, 30, 40)
	aDark := *theme.Dark()
	aDark.Primary = a.Primary
	brandA := theme.NewConfig(a, aDark)
	b := *theme.Light()
	b.Primary = s.RGB(30, 200, 40)
	bDark := *theme.Dark()
	bDark.Primary = b.Primary
	brandB := theme.NewConfig(b, bDark)

	picked := ui.NewSignal(false)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		theme.Scope(func() *ui.Theme {
			if picked.Get() {
				return brandB.Theme(false)
			}
			return brandA.Theme(false)
		}).Children(func() {
			ui.Column().Style(s.Padding(20), s.Width(240)).Children(func() {
				Progress(100.0, ProgressProps{Type: ProgressCircle})
			})
		})
	}, 240, 140)
	if got := testkit.PixelAt(tt, 240, circleTop.X, circleTop.Y); !testkit.Near(got, brandA.Tokens(false).Primary) {
		t.Fatalf("ring at 100%% = %+v, want brand A's primary %+v", got, brandA.Tokens(false).Primary)
	}
	picked.Set(true)
	tt.Frame()
	if got := testkit.PixelAt(tt, 240, circleTop.X, circleTop.Y); !testkit.Near(got, brandB.Tokens(false).Primary) {
		t.Fatalf("ring after the scope switch = %+v, want brand B's primary %+v", got, brandB.Tokens(false).Primary)
	}
}

func TestProgressCircleKeepsScopedStatusColorWhenInactive(t *testing.T) {
	winCfg := theme.NewConfig(*theme.Light(), *theme.Dark())
	scopedPrimary := s.RGB(5, 90, 95)
	// The scope differs from the window only in Primary and Accent, which
	// MyGo fades when a window is not drawn active: TokensFor cannot tell the
	// scope's dimmed copy from the window's, so only the reader keeps the
	// scope's color.
	derived := theme.DeriveTheme(winCfg.Theme(false), func(th *ui.Theme, tk *theme.Tokens) {
		tk.Primary = scopedPrimary
		th.Accent = scopedPrimary
	})
	tt := testkit.NewTester(t, func() {
		winCfg.Apply()
		theme.Scope(derived).Children(func() {
			ui.Column().Style(s.Padding(20), s.Width(240)).Children(func() {
				Progress(100.0, ProgressProps{Type: ProgressCircle})
			})
		})
	}, 240, 140)
	tt.SetWindowActive(false)
	tt.Frame()
	if got := testkit.PixelAt(tt, 240, circleTop.X, circleTop.Y); !testkit.Near(got, scopedPrimary) {
		t.Fatalf("ring in an inactive window = %+v, want the scope's %+v", got, scopedPrimary)
	}
}
