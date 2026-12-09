package display

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func textTester(t *testing.T, text string, p TextProps, width float32) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Column().Style(s.Width(width)).Children(func() { Text(text, p) })
		})
	}, 400, 200)
}

func TestTextTypesColorTheInk(t *testing.T) {
	tk := theme.Light()
	for _, tc := range []struct {
		typ  TextType
		want s.Color
	}{{TextDefault, tk.Text}, {TextSecondary, tk.TextDescription}, {TextDanger, tk.Error}, {TextSuccess, tk.Success}} {
		tt := textTester(t, "MMMM", TextProps{Type: tc.typ, FontSize: 32, Strong: true}, 300)
		r, _ := tt.Find("MMMM")
		if got := testkit.Ink(tt, 400, r, tk.BgLayout); !testkit.Near(got, tc.want) {
			t.Errorf("type %d ink %+v, want %+v", tc.typ, got, tc.want)
		}
	}
	tt := textTester(t, "MMMM", TextProps{Type: TextDanger, Disabled: true, FontSize: 32}, 300)
	r, _ := tt.Find("MMMM")
	if got := testkit.Ink(tt, 400, r, tk.BgLayout); !testkit.Near(got, tk.TextDisabled) {
		t.Errorf("disabled ink %+v, want TextDisabled", got)
	}
}

func TestTextHeadingsScaleTheFont(t *testing.T) {
	sizes := map[int]float32{}
	for _, h := range []int{0, 1, 2, 3, 4, 5} {
		tt := textTester(t, "Title", TextProps{Heading: h}, 300)
		r, _ := tt.Find("Title")
		sizes[h] = r.H
	}
	if !(sizes[1] > sizes[2] && sizes[2] > sizes[3] && sizes[3] > sizes[4] && sizes[4] > sizes[5] && sizes[5] >= sizes[0]-0.5) {
		t.Errorf("line boxes by heading %v: want h1 > h2 > h3 > h4 > h5 ≈ body", sizes)
	}
	// Compare h1 against a direct 2.5× bold 1.25-line-height text element so both
	// CoreText (macOS) and DirectWrite (Windows Segoe UI natural line box) match.
	refTT := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ui.Column().Style(s.Width(300)).Children(func() {
				ui.Text("Title").Style(s.FontSize(14*2.5), s.FontWeight(s.Bold), s.LineHeight(1.25))
			})
		})
	}, 400, 200)
	refR, _ := refTT.Find("Title")
	if h1 := sizes[1]; h1 < 14*2.5*1.25-1 || h1 < refR.H-0.5 || h1 > refR.H+0.5 {
		t.Errorf("h1 line box %v, want match for 2.5× bold line-height 1.25 (%v)", h1, refR.H)
	}
}

func TestTextEllipsisRows(t *testing.T) {
	long := "Talk to your agents and keep every conversation in one place, searchable and shared."
	one := textTester(t, long, TextProps{Rows: 1}, 120)
	two := textTester(t, long, TextProps{Rows: 2}, 120)
	free := textTester(t, long, TextProps{}, 120)
	r1, _ := one.Find(long)
	r2, _ := two.Find(long)
	rf, _ := free.Find(long)
	if !(r1.H < r2.H && r2.H < rf.H) || r2.H > 2*r1.H+1 {
		t.Errorf("heights one %v two %v free %v: want one line, two lines, more", r1.H, r2.H, rf.H)
	}
}

func TestTextMarkHighlights(t *testing.T) {
	tk := theme.Light()
	tt := textTester(t, "Note", TextProps{Mark: true}, 300)
	r, _ := tt.Find("Note")
	if got := testkit.PixelAt(tt, 400, r.X+r.W/2, r.Y+1); !testkit.Near(got, tk.Yellow) {
		t.Errorf("mark background %+v, want Yellow", got)
	}
}

func TestTextShinySweeps(t *testing.T) {
	tk := theme.Light()
	tt := textTester(t, "MMMMMMMMMMMM", TextProps{Shiny: true, FontSize: 32, Strong: true}, 380)
	r, _ := tt.Find("MMMMMMMMMMMM")
	left := ui.Rect{X: r.X, Y: r.Y, W: r.W / 4, H: r.H}
	right := ui.Rect{X: r.X + r.W*3/4, Y: r.Y, W: r.W / 4, H: r.H}
	ink := func(rect ui.Rect) int {
		c := testkit.Ink(tt, 400, rect, tk.BgLayout)
		return int(tk.BgLayout.R) - int(c.R)
	}
	tt.Advance(225 * time.Millisecond)
	tt.Frame()
	l1, r1 := ink(left), ink(right)
	tt.Advance(300 * time.Millisecond)
	tt.Frame()
	l2, r2 := ink(left), ink(right)
	if !(l1 > r1 && r2 > l2) {
		t.Errorf("sweep: at 225 ms left %d right %d, at 525 ms left %d right %d; want the bright band moving left to right, as CSS's background-position 100%% to -100%% does", l1, r1, l2, r2)
	}
}
