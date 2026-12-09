package feedback

import (
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type toastApp struct {
	queue []ToastProps
}

func toastTester(t *testing.T, a *toastApp) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			ui.ButtonBase().Label("Show").Style(s.Width(80), s.Height(32)).OnClick(func() {
				if len(a.queue) == 0 {
					return
				}
				o := a.queue[0]
				a.queue = a.queue[1:]
				ShowToast(o)
			})
			ToastHost(ToastHostProps{})
		})
	}, 800, 600)
}

func (a *toastApp) show(t *testing.T, tt *ui.Tester, o ToastProps) {
	t.Helper()
	a.queue = append(a.queue, o)
	if err := tt.Click("Show"); err != nil {
		t.Fatal(err)
	}
}

func TestToastShowsAtTheBottomRight(t *testing.T) {
	tk := theme.Light()
	a := &toastApp{}
	tt := toastTester(t, a)
	a.show(t, tt, ToastProps{Title: "Saved", Description: "Your draft is safe.", Type: ToastSuccess, Timeout: -1})
	tt.Advance(time.Second)
	root, ok := tt.Find("Saved")
	if !ok {
		t.Fatalf("no toast in %q", tt.Texts())
	}
	left := float32(800 - 16 - 360)
	if root.X != left || root.W != 360 {
		t.Errorf("toast at x %v width %v, want a 360 DIP toast at %v", root.X, root.W, left)
	}
	desc, ok := tt.Find("Your draft is safe.")
	if !ok || desc.X != left+16+18+12 {
		t.Errorf("description at x %v, want after the 18 DIP icon at %v", desc.X, left+16+18+12)
	}
	if bottom := desc.Y + desc.H; bottom < 600-16-12-2 || bottom > 600-16-12+1 {
		t.Errorf("description ends at %v, want the toast 16 DIPs above the bottom", bottom)
	}
	if got := testkit.PixelAt(tt, 800, left+8, desc.Y); !testkit.Near(got, tk.BgElevated) {
		t.Errorf("toast surface %+v, want BgElevated", got)
	}
}

func TestToastEntersFromBelow(t *testing.T) {
	a := &toastApp{}
	tt := toastTester(t, a)
	a.show(t, tt, ToastProps{Title: "Saved", Timeout: -1})
	tt.Advance(time.Second)
	rest, _ := tt.Find("Saved")
	a.show(t, tt, ToastProps{Title: "Copied", Timeout: -1})
	tt.Advance(40 * time.Millisecond)
	tt.Frame()
	if r, _ := tt.Find("Copied"); r.Y <= rest.Y+4 {
		t.Errorf("new toast at y %v 40 ms in, rest %v: want it rising from below", r.Y, rest.Y)
	}
}

func TestToastsStackInASeparateColumn(t *testing.T) {
	a := &toastApp{}
	tt := toastTester(t, a)
	a.show(t, tt, ToastProps{Title: "First", Timeout: -1})
	tt.Advance(time.Second)
	a.show(t, tt, ToastProps{Title: "Second", Timeout: -1})
	tt.Advance(time.Second)
	first, _ := tt.Find("First")
	second, _ := tt.Find("Second")
	if gap := second.Y - (first.Y + first.H); gap < 10 || gap > 14 {
		t.Errorf("gap between stacked toasts = %v, want 12", gap)
	}
	if second.Y <= first.Y {
		t.Errorf("newest toast at y %v, want below the older one at %v", second.Y, first.Y)
	}
}

func TestToastCloseButton(t *testing.T) {
	a := &toastApp{}
	tt := toastTester(t, a)
	a.show(t, tt, ToastProps{Title: "Saved", Timeout: -1})
	tt.Advance(time.Second)
	info, ok := tt.AccessByRole(ui.RoleButton, "Close")
	if !ok {
		t.Fatal("no Close button")
	}
	tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2})
	tt.Advance(time.Second)
	tt.Frame()
	if tt.HasText("Saved") {
		t.Error("toast still shows after Close")
	}
}

func TestToastActionRunsAndCloses(t *testing.T) {
	acted := 0
	a := &toastApp{}
	tt := toastTester(t, a)
	a.show(t, tt, ToastProps{Title: "Deleted", Action: "Undo", OnAction: func() { acted++ }, Timeout: -1})
	tt.Advance(time.Second)
	if err := tt.Click("Undo"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	tt.Frame()
	if acted != 1 {
		t.Errorf("OnAction ran %d times, want 1", acted)
	}
	if tt.HasText("Deleted") {
		t.Error("toast still shows after its action")
	}
}

func TestToastTimesOut(t *testing.T) {
	a := &toastApp{}
	tt := toastTester(t, a)
	a.show(t, tt, ToastProps{Title: "Saved", Timeout: 100 * time.Millisecond})
	tt.Advance(50 * time.Millisecond)
	if !tt.HasText("Saved") {
		t.Fatal("toast gone before its time")
	}
	tt.Advance(200 * time.Millisecond)
	tt.Frame()
	if tt.HasText("Saved") {
		t.Error("toast still shows after its time")
	}
}

func TestToastPlacementLeft(t *testing.T) {
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			ui.ButtonBase().Label("Show").Style(s.Width(80), s.Height(32)).OnClick(func() {
				ShowToast(ToastProps{Title: "Saved", Timeout: -1})
			})
			ToastHost(ToastHostProps{Placement: ToastBottomLeft})
		})
	}, 800, 600)
	if err := tt.Click("Show"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	root, ok := tt.Find("Saved")
	if !ok {
		t.Fatal("no toast")
	}
	if root.X != 16 {
		t.Errorf("left toast at x %v, want 16", root.X)
	}
}

func TestToastLoadingTurns(t *testing.T) {
	a := &toastApp{}
	tt := toastTester(t, a)
	a.show(t, tt, ToastProps{Title: "Loading", Type: ToastLoading, Timeout: -1})
	tt.Advance(time.Second)
	before := tt.Image()
	tt.Advance(250 * time.Millisecond)
	tt.Frame()
	if string(before.Pix) == string(tt.Image().Pix) {
		t.Error("the loading icon did not turn in 250 ms")
	}
}

func TestToastLongTextKeepsCloseInBounds(t *testing.T) {
	for name, o := range map[string]ToastProps{
		"title":       {Title: "https://example.com/" + strings.Repeat("a", 120), Timeout: -1},
		"description": {Description: "/Users/someone/" + strings.Repeat("a", 160), Timeout: -1},
	} {
		a := &toastApp{}
		tt := toastTester(t, a)
		a.show(t, tt, o)
		tt.Advance(time.Second)
		root, ok := tt.AccessByRole(ui.RoleStatus, "")
		if !ok {
			t.Fatalf("%s: no toast", name)
		}
		closeInfo, ok := tt.AccessByRole(ui.RoleButton, "Close")
		if !ok {
			t.Fatalf("%s: no Close button", name)
		}
		if end, edge := closeInfo.Bounds.X+closeInfo.Bounds.W, root.Bounds.X+root.Bounds.W; end > edge {
			t.Errorf("%s: Close ends at %v, past the toast's end %v", name, end, edge)
		}
		tt.ClickAt(ui.Point{X: closeInfo.Bounds.X + closeInfo.Bounds.W/2, Y: closeInfo.Bounds.Y + closeInfo.Bounds.H/2})
		tt.Advance(time.Second)
		tt.Frame()
		if _, ok := tt.AccessByRole(ui.RoleStatus, ""); ok {
			t.Errorf("%s: Close did not close the toast", name)
		}
	}
}

func TestToastDescriptionOnlyNamesItsStatus(t *testing.T) {
	a := &toastApp{}
	tt := toastTester(t, a)
	a.show(t, tt, ToastProps{Description: "Your draft is safe.", Timeout: -1})
	tt.Advance(time.Second)
	if _, ok := tt.AccessByRole(ui.RoleStatus, "Your draft is safe."); !ok {
		t.Error("a description-only toast leaves its status unnamed")
	}
}

func TestShowToastTypeOutOfRange(t *testing.T) {
	for _, typ := range []ToastType{ToastType(99), ToastType(-1)} {
		a := &toastApp{}
		tt := toastTester(t, a)
		a.show(t, tt, ToastProps{Title: "Fine", Type: typ, Timeout: -1})
		tt.Advance(time.Second)
		if !tt.HasText("Fine") {
			t.Errorf("type %d: the toast did not show", typ)
		}
	}
}
