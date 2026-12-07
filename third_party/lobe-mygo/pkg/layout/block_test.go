package layout

import (
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func blockTester(t *testing.T, p BlockProps, clicks *int) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			b := Block(p).Style(s.Width(200), s.Height(100))
			b.Label("block")
			b.Children(func() { ui.Text("Card") })
			if p.Clickable {
				b.OnClick(func() { *clicks++ })
			}
		})
	}, 300, 160)
}

func TestBlockVariants(t *testing.T) {
	tk := theme.Light()
	clicks := 0
	at := func(tt *ui.Tester, x, y float32) s.Color { return testkit.PixelAt(tt, 300, x, y) }
	filled := blockTester(t, BlockProps{}, &clicks)
	if got := at(filled, 120, 100); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillTertiary)) {
		t.Errorf("filled %+v, want FillTertiary", got)
	}
	outlined := blockTester(t, BlockProps{Variant: BlockOutlined}, &clicks)
	if got := at(outlined, 120, 100); !testkit.Near(got, tk.BgContainer) {
		t.Errorf("outlined inside %+v, want BgContainer", got)
	}
	if got := at(outlined, 20.5, 70); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.BorderSecondary)) && !testkit.Near(got, tk.BorderSecondary) {
		t.Errorf("outlined edge %+v, want BorderSecondary", got)
	}
	borderless := blockTester(t, BlockProps{Variant: BlockBorderless}, &clicks)
	if got := at(borderless, 120, 100); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("borderless %+v, want no surface", got)
	}
}

func TestBlockClickableHovers(t *testing.T) {
	tk := theme.Light()
	clicks := 0
	tt := blockTester(t, BlockProps{Clickable: true}, &clicks)
	tt.MoveTo(ui.Point{X: 120, Y: 100})
	tt.Advance(1e9)
	tt.Frame()
	if got := testkit.PixelAt(tt, 300, 120, 100); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillSecondary)) {
		t.Errorf("hovered clickable %+v, want FillSecondary", got)
	}
	tt.ClickAt(ui.Point{X: 120, Y: 100})
	tt.Frame()
	if clicks != 1 {
		t.Errorf("clicks %d", clicks)
	}
	plain := blockTester(t, BlockProps{}, &clicks)
	plain.MoveTo(ui.Point{X: 120, Y: 100})
	plain.Advance(1e9)
	plain.Frame()
	if got := testkit.PixelAt(plain, 300, 120, 100); !testkit.Near(got, testkit.Over(tk.BgLayout, tk.FillTertiary)) {
		t.Errorf("hovered plain block %+v, want it to stay FillTertiary", got)
	}
}

func TestClickableBlockLeavesNoStrayElement(t *testing.T) {
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Gap(16)).Children(func() {
			Block(BlockProps{Clickable: true}).Style(s.Width(100), s.Height(50)).Label("A")
			Block(BlockProps{}).Style(s.Width(100), s.Height(50)).Label("B")
		})
	}, 400, 100)
	a, _ := tt.Find("A")
	b, _ := tt.Find("B")
	if a.X != 0 || b.X != 116 {
		t.Errorf("A at %v, B at %v: want 0 and 116, one gap apart", a.X, b.X)
	}
}
