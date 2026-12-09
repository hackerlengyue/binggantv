package feedback

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestSpinTurns(t *testing.T) {
	for _, v := range []SpinVariant{SpinDefault, SpinNetwork} {
		tt := testkit.NewTester(t, testkit.Centered(func() {
			Spin(SpinProps{Variant: v, Size: theme.Large}, nil)
		}), 100, 100)
		tt.Frame()
		a := tt.Image()
		tt.Advance(300 * time.Millisecond)
		tt.Frame()
		if string(a.Pix) == string(tt.Image().Pix) {
			t.Errorf("variant %v did not move in 300 ms", v)
		}
	}
}

func TestSpinOverContent(t *testing.T) {
	spinning := ui.NewSignal(true)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(200)).Children(func() {
			Spin(SpinProps{Tip: "Loading", SpinningSource: spinning.Get}, func() {
				ui.Text("Report").Style(s.Padding(40))
			})
		})
	}, 240, 200)
	if !tt.HasText("Report") || !tt.HasText("Loading") {
		t.Fatalf("texts %q, want the content under the tip", tt.Texts())
	}
	spinning.Set(false)
	tt.Frame()
	if tt.HasText("Loading") || !tt.HasText("Report") {
		t.Errorf("not spinning: %q, want the content alone", tt.Texts())
	}
}

func TestSpinSizes(t *testing.T) {
	for _, c := range []struct {
		p    SpinProps
		want float32
	}{{SpinProps{Size: theme.Small}, 14}, {SpinProps{}, 20}, {SpinProps{Size: theme.Large}, 32}, {SpinProps{CustomSize: 48}, 48}} {
		m := c.p
		tt := testkit.NewTester(t, testkit.Centered(func() { Spin(m, nil).Label("spin") }), 100, 100)
		info, ok := tt.AccessByRole(ui.RoleStatus, "spin")
		if !ok || info.Bounds.W != c.want || info.Bounds.H != c.want {
			t.Errorf("%+v: %+v, want %v square", c.p, info.Bounds, c.want)
		}
	}
}

func TestSpinPercentRing(t *testing.T) {
	tk := theme.Light()
	pct := float32(30)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(10)).Children(func() {
			Spin(SpinProps{CustomSize: 48, Percent: &pct}, nil)
		})
	}, 100, 100)
	k := float32(48) / 24
	cx, cy := 10+12*k, 10+12*k
	if got := testkit.PixelAt(tt, 100, cx+9*k*0.7071, cy-9*k*0.7071); !testkit.Near(got, tk.Primary) {
		t.Errorf("ring at 12.5%% %+v, want the primary arc", got)
	}
	if got := testkit.PixelAt(tt, 100, cx-9*k, cy); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillTertiary)) {
		t.Errorf("ring at 75%% %+v, want the track", got)
	}
	a := tt.Image()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if string(a.Pix) != string(tt.Image().Pix) {
		t.Error("a determinate ring turns")
	}
}

func TestSpinStopsAnimatingWhenNotSpinning(t *testing.T) {
	spinning := ui.NewSignal(true)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		Spin(SpinProps{Size: theme.Large, SpinningSource: spinning.Get}, nil)
	}), 100, 100)
	tt.Advance(time.Second)
	spinning.Set(false)
	tt.Frame()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	a := tt.Image()
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	if string(a.Pix) != string(tt.Image().Pix) {
		t.Error("the indicator still asks for frames while hidden")
	}
}

// ringTop is a pixel on the ring of a 48 DIP percent ring at 100%: the ring
// sits 20 DIPs into the tester's padded column, its radius 18.
var ringTop = ui.Point{X: 44, Y: 26}

func TestSpinPercentRingFollowsScopedPrimary(t *testing.T) {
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
	pct := float32(100)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		theme.Scope(func() *ui.Theme {
			if picked.Get() {
				return brandB.Theme(false)
			}
			return brandA.Theme(false)
		}).Children(func() {
			ui.Column().Style(s.Padding(20)).Children(func() {
				Spin(SpinProps{CustomSize: 48, Percent: &pct}, nil)
			})
		})
	}, 100, 100)
	if got := testkit.PixelAt(tt, 100, ringTop.X, ringTop.Y); !testkit.Near(got, brandA.Tokens(false).Primary) {
		t.Fatalf("ring at 100%% = %+v, want brand A's primary %+v", got, brandA.Tokens(false).Primary)
	}
	picked.Set(true)
	tt.Frame()
	if got := testkit.PixelAt(tt, 100, ringTop.X, ringTop.Y); !testkit.Near(got, brandB.Tokens(false).Primary) {
		t.Fatalf("ring after the scope switch = %+v, want brand B's primary %+v", got, brandB.Tokens(false).Primary)
	}
}

func TestSpinPercentRingKeepsScopedColorWhenInactive(t *testing.T) {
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
	pct := float32(100)
	tt := testkit.NewTester(t, func() {
		winCfg.Apply()
		theme.Scope(derived).Children(func() {
			ui.Column().Style(s.Padding(20)).Children(func() {
				Spin(SpinProps{CustomSize: 48, Percent: &pct}, nil)
			})
		})
	}, 100, 100)
	tt.SetWindowActive(false)
	tt.Frame()
	if got := testkit.PixelAt(tt, 100, ringTop.X, ringTop.Y); !testkit.Near(got, scopedPrimary) {
		t.Fatalf("ring in an inactive window = %+v, want the scope's %+v", got, scopedPrimary)
	}
}
