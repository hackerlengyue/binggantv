package display

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type tagHarness struct {
	t      *testing.T
	tt     *ui.Tester
	closed int
}

func newTagHarness(t *testing.T, p TagProps) *tagHarness {
	h := &tagHarness{t: t}
	if p.Closable {
		p.OnClose = func() { h.closed++ }
	}
	h.tt = testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(
			s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
		).Children(func() {
			Tag("Beta", p).Label("TagBox")
		})
	}, 200, 120)
	return h
}

func (h *tagHarness) bounds() ui.Rect {
	h.t.Helper()
	b, ok := h.tt.Find("TagBox")
	if !ok {
		h.t.Fatalf("tag not found; texts %q", h.tt.Texts())
	}
	return b
}

func (h *tagHarness) pixel(x, y float32) s.Color {
	img := h.tt.Image()
	scale := float32(img.Bounds().Dx()) / 200
	px := img.RGBAAt(int(x*scale), int(y*scale))
	return s.RGB(px.R, px.G, px.B)
}

func (h *tagHarness) surface() s.Color {
	b := h.bounds()
	return h.pixel(b.X+2.5, b.Y+b.H/2)
}

func TestTagHeights(t *testing.T) {
	for _, c := range []struct {
		size theme.Size
		want float32
	}{{theme.Small, 20}, {theme.Middle, 22}, {theme.Large, 28}} {
		if got := newTagHarness(t, TagProps{Size: c.size}).bounds().H; got != c.want {
			t.Errorf("size %v height = %v, want %v", c.size, got, c.want)
		}
	}
}

func TestTagSurfaces(t *testing.T) {
	tk := theme.Light()
	cases := []struct {
		name string
		p    TagProps
		want s.Color
	}{
		{"default filled", TagProps{}, testkit.Over(tk.BgLayout, tk.FillTertiary)},
		{"red filled", TagProps{Color: TagRed}, testkit.Over(tk.BgLayout, tk.RedFillTertiary)},
		{"red solid", TagProps{Color: TagRed, Variant: TagSolid}, tk.Red},
		{"error filled", TagProps{Color: TagError}, testkit.Over(tk.BgLayout, tk.ErrorFillTertiary)},
		{"processing is info", TagProps{Color: TagProcessing}, testkit.Over(tk.BgLayout, tk.InfoFillTertiary)},
		{"custom hex", TagProps{Color: TagColor("#7c3aed")}, s.Hex("#7c3aed")},
		{"borderless", TagProps{Color: TagRed, Variant: TagBorderless}, tk.BgLayout},
		{"outlined default", TagProps{Variant: TagOutlined}, tk.BgContainer},
	}
	for _, c := range cases {
		if got := newTagHarness(t, c.p).surface(); !testkit.Near(got, c.want) {
			t.Errorf("%s surface = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestTagOutlinedBorder(t *testing.T) {
	tk := theme.Light()
	h := newTagHarness(t, TagProps{Variant: TagOutlined})
	b := h.bounds()
	if got := h.pixel(b.X+b.W/2, b.Y+0.5); !testkit.Near(got, tk.BorderSecondary) {
		t.Errorf("outlined border = %+v, want BorderSecondary %+v", got, tk.BorderSecondary)
	}
}

func TestReadableOn(t *testing.T) {
	black, white := s.RGB(0, 0, 0), s.RGB(255, 255, 255)
	for _, c := range []struct {
		bg, want s.Color
	}{
		{s.Hex("#ffffff"), black},
		{s.Hex("#fadb14"), black},
		{s.Hex("#000000"), white},
		{s.Hex("#0958d9"), white},
	} {
		if got := readableOn(c.bg); got != c.want {
			t.Errorf("readableOn(%+v) = %+v, want %+v", c.bg, got, c.want)
		}
	}
}

func TestTagClosable(t *testing.T) {
	h := newTagHarness(t, TagProps{Closable: true})
	if err := h.tt.Click("Close"); err != nil {
		t.Fatal(err)
	}
	if h.closed != 1 {
		t.Errorf("OnClose called %d times, want 1", h.closed)
	}
	if h.tt.HasText("Beta") {
		t.Error("tag still shown after closing")
	}
}

func TestTagTruncatedTooltipAndReactiveLocale(t *testing.T) {
	longLabel := "Very Long Channel Group Name That Gets Truncated"
	builds := 0
	tt := testkit.NewTester(t, func() {
		builds++
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Tag(longLabel, TagProps{Closable: true}).Style(s.MaxWidth(80))
		})
	}, 300, 120)
	if builds != 1 {
		t.Fatalf("initial builds = %d, want 1", builds)
	}

	// Hover clipped text and wait for tooltip delay to reveal full text.
	r, ok := tt.Find(longLabel)
	if !ok {
		t.Fatalf("truncated tag text not found; texts %q", tt.Texts())
	}
	tt.MoveTo(r.Center())
	tt.Advance(time.Second)
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleTooltip, ""); !ok {
		t.Errorf("expected TooltipTruncated tooltip with %q; access=%+v", longLabel, tt.AccessAll())
	}

	// Switching locale updates the close button label reactively without remounting the view.
	tt.SetLocale("zh-Hans")
	tt.Frame()
	if builds != 1 {
		t.Errorf("SetLocale caused %d view builds, want 1 (reactive l10n.Bind)", builds)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "关闭"); !ok {
		t.Errorf("close button label did not update to Chinese; access=%+v", tt.AccessAll())
	}
}
