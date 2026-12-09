package feedback

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type modalApp struct {
	open      *ui.Signal[bool]
	oks       int
	dismissed int
}

func newModalApp(open bool) *modalApp {
	return &modalApp{open: ui.NewSignal(open)}
}

func modalTester(t *testing.T, a *modalApp, p ModalProps) *ui.Tester {
	t.Helper()
	p.OnOK = func() { a.oks++ }
	p.OnDismiss = func() { a.dismissed++ }
	return testkit.NewTester(t, testkit.Centered(func() {
		Modal(a.open, p, func() { ui.Text("Delete 3 files?") })
	}), 800, 600)
}

// settle builds a frame, lets animations finish and builds another, since a change made outside a
// view needs a frame before Advance has any due work.
func settle(tt *ui.Tester) {
	tt.Frame()
	tt.Advance(time.Second)
	tt.Frame()
}

func TestModalCentersItsPanelOverTheBackdrop(t *testing.T) {
	tk := theme.Light()
	a := newModalApp(true)
	tt := modalTester(t, a, ModalProps{Title: "Delete files", Width: 400})
	settle(tt)
	for _, text := range []string{"Delete files", "Delete 3 files?", "OK", "Cancel"} {
		if !tt.HasText(text) {
			t.Errorf("no %q in %v", text, tt.Texts())
		}
	}
	ok, _ := tt.Find("OK")
	if right := ok.X + ok.W; right < 600-16-15 || right > 600-16 {
		t.Errorf("OK ends at %v, want at the panel's end 584 less the button's padding", right)
	}
	panel, found := tt.AccessByRole(ui.RoleDialog, "Delete files")
	if !found {
		t.Fatal("no named dialog panel")
	}
	if panel.Bounds.X != 200 || panel.Bounds.W != 400 {
		t.Errorf("panel at %+v, want a 400 DIP panel centered in the 800 DIP window", panel.Bounds)
	}
	want := testkit.Over(tk.BgLayout, tk.BgContainer.Alpha(0.6))
	if got := testkit.PixelAt(tt, 800, 5, 5); !testkit.Near(got, want) {
		t.Errorf("backdrop = %+v, want BgContainer at 60%% %+v", got, want)
	}
	if got := testkit.PixelAt(tt, 800, 210, panel.Bounds.Y+panel.Bounds.H/2); !testkit.Near(got, tk.BgElevated) {
		t.Errorf("panel = %+v, want BgElevated", got)
	}
}

func TestModalOkReportsWithoutClosingAndCancelCloses(t *testing.T) {
	a := newModalApp(true)
	tt := modalTester(t, a, ModalProps{Title: "Delete files"})
	tt.Advance(time.Second)
	if err := tt.Click("OK"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if a.oks != 1 || !a.open.Peek() {
		t.Fatalf("after OK: oks %d open %v, want 1 and still open", a.oks, a.open.Peek())
	}
	if err := tt.Click("Cancel"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if a.open.Peek() || a.oks != 1 {
		t.Errorf("after Cancel: open %v oks %d, want closed and no OK", a.open.Peek(), a.oks)
	}
	if a.dismissed != 1 {
		t.Errorf("OnDismiss ran %d times, want 1", a.dismissed)
	}
}

func TestModalDismissesWithEscapeBackdropAndClose(t *testing.T) {
	for name, dismiss := range map[string]func(tt *ui.Tester){
		"escape":   func(tt *ui.Tester) { tt.Key(0, ui.KeyEscape) },
		"backdrop": func(tt *ui.Tester) { tt.ClickAt(ui.Point{X: 10, Y: 10}) },
		"close": func(tt *ui.Tester) {
			info, ok := tt.AccessByRole(ui.RoleButton, "Close")
			if !ok {
				t.Fatal("no Close button")
			}
			tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2})
		},
	} {
		a := newModalApp(true)
		tt := modalTester(t, a, ModalProps{Title: "Delete files"})
		tt.Advance(time.Second)
		dismiss(tt)
		tt.Advance(time.Second)
		if a.open.Peek() {
			t.Errorf("%s did not close the modal", name)
		}
		if a.dismissed != 1 {
			t.Errorf("%s: OnDismiss ran %d times, want 1", name, a.dismissed)
		}
	}
}

func TestModalTextsAndNoFooter(t *testing.T) {
	a := newModalApp(true)
	tt := modalTester(t, a, ModalProps{OkText: "Delete", CancelText: "Keep"})
	tt.Advance(time.Second)
	if !tt.HasText("Delete") || !tt.HasText("Keep") || tt.HasText("OK") {
		t.Errorf("texts = %v, want Delete and Keep in place of OK and Cancel", tt.Texts())
	}
	a = newModalApp(true)
	tt = modalTester(t, a, ModalProps{NoFooter: true})
	tt.Advance(time.Second)
	if tt.HasText("OK") || tt.HasText("Cancel") {
		t.Errorf("NoFooter still shows buttons: %v", tt.Texts())
	}
}

func TestModalStaysBuiltWhileItAnimatesOut(t *testing.T) {
	a := newModalApp(true)
	tt := modalTester(t, a, ModalProps{Title: "Delete files"})
	settle(tt)
	panel, ok := tt.AccessByRole(ui.RoleDialog, "Delete files")
	if !ok {
		t.Fatal("no dialog panel")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.open.Peek() {
		t.Fatal("Escape did not report the modal closed")
	}
	tt.Advance(30 * time.Millisecond)
	if low := darkest(tt, 800, panel.Bounds); low > 3*160 {
		t.Errorf("title gone at once (darkest %d), want the dialog animating out", low)
	}
	tt.Advance(time.Second)
	tt.Frame()
	if low := darkest(tt, 800, panel.Bounds); low < 3*230 {
		t.Errorf("title still painted (darkest %d) after the exit", low)
	}
	if tt.HasText("Delete files") {
		t.Error("dialog still built after its exit")
	}
}

// darkest returns the lowest sum of the channels in r, to tell paint from what is behind it.
func darkest(tt *ui.Tester, width int, r ui.Rect) int {
	// Render the last frame once: PixelAt re-rasterizes the whole display list
	// on every call, which made this per-pixel loop time out under -race.
	img := tt.Image()
	scale := float32(img.Bounds().Dx()) / float32(width)
	low := 255 * 3
	for x := r.X; x < r.X+r.W; x++ {
		for y := r.Y; y < r.Y+r.H; y++ {
			px := img.RGBAAt(int(x*scale), int(y*scale))
			low = min(low, int(px.R)+int(px.G)+int(px.B))
		}
	}
	return low
}

func TestModalReopenedWhileClosingSettlesOpen(t *testing.T) {
	a := newModalApp(true)
	tt := modalTester(t, a, ModalProps{Title: "Delete files"})
	settle(tt)
	tt.Key(0, ui.KeyEscape)
	tt.Advance(50 * time.Millisecond)
	a.open.Set(true)
	settle(tt)
	if !tt.HasText("Delete files") {
		t.Error("reopened mid-exit: the dialog did not show again")
	}
}

func TestModalOnDismissFiresOncePerTransition(t *testing.T) {
	a := newModalApp(false)
	tt := modalTester(t, a, ModalProps{Title: "Delete files"})
	settle(tt)
	a.open.Set(true)
	settle(tt)
	a.open.Set(false)
	settle(tt)
	if a.dismissed != 1 {
		t.Fatalf("OnDismiss ran %d times after one close, want 1", a.dismissed)
	}
	a.open.Set(false)
	settle(tt)
	if a.dismissed != 1 {
		t.Errorf("OnDismiss ran again without an open, %d", a.dismissed)
	}
	a.open.Set(true)
	settle(tt)
	a.open.Set(false)
	settle(tt)
	if a.dismissed != 2 {
		t.Errorf("OnDismiss ran %d times over two closes, want 2", a.dismissed)
	}
}

func TestModalHostTakesNoRoom(t *testing.T) {
	open := ui.NewSignal(false)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Gap(20)).Children(func() {
			ui.Text("above")
			Modal(open, ModalProps{}, func() {})
			ui.Text("below")
		})
	}, 300, 200)
	a, _ := tt.Find("above")
	b, _ := tt.Find("below")
	if gap := b.Y - (a.Y + a.H); gap != 20 {
		t.Errorf("gap between siblings around a closed modal = %v, want 20", gap)
	}
}

func TestModalOpenedByAClickShows(t *testing.T) {
	open := ui.NewSignal(false)
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.ButtonBase().Label("Open").Style(s.Width(120), s.Height(32)).OnClick(func() { open.Set(true) })
		Modal(open, ModalProps{Title: "Delete files"}, func() { ui.Text("Delete 3 files?") })
	}), 800, 600)
	if err := tt.Click("Open"); err != nil {
		t.Fatal(err)
	}
	settle(tt)
	if !tt.HasText("Delete files") || !tt.HasText("Delete 3 files?") {
		t.Errorf("texts %q, want the modal open", tt.Texts())
	}
}

func TestModalRightToLeftMirrorsItsHeader(t *testing.T) {
	a := newModalApp(true)
	tt := modalTester(t, a, ModalProps{Title: "Delete files", Width: 400})
	tt.SetDirection(ui.RightToLeft)
	settle(tt)
	panel, ok := tt.AccessByRole(ui.RoleDialog, "Delete files")
	if !ok {
		t.Fatal("no dialog panel")
	}
	if !tt.HasText("Delete files") {
		t.Errorf("no title in %q", tt.Texts())
	}
	closeInfo, ok := tt.AccessByRole(ui.RoleButton, "Close")
	if !ok {
		t.Fatal("no Close button")
	}
	if x := closeInfo.Bounds.X + closeInfo.Bounds.W/2; x > panel.Bounds.X+panel.Bounds.W/2 {
		t.Errorf("Close at x %v is not at the panel's end right to left", x)
	}
	okInfo, ok := tt.Find("OK")
	if !ok {
		t.Fatalf("no OK in %q", tt.Texts())
	}
	if x := okInfo.X + okInfo.W/2; x > panel.Bounds.X+panel.Bounds.W/2 {
		t.Errorf("OK at x %v is not at the panel's end right to left", x)
	}
}

func TestModalNamesItsDialog(t *testing.T) {
	a := newModalApp(true)
	tt := modalTester(t, a, ModalProps{Title: "Delete files"})
	settle(tt)
	if _, ok := tt.AccessByRole(ui.RoleDialog, "Delete files"); !ok {
		t.Error("the dialog has no name")
	}
}

func TestModalOnDismissKeepsTheFocusItSets(t *testing.T) {
	open := ui.NewSignal(false)
	var after ui.Element
	tt := testkit.NewTester(t, testkit.Centered(func() {
		ui.ButtonBase().Label("Open").Style(s.Width(120), s.Height(32)).OnClick(func() { open.Set(true) })
		after = ui.ButtonBase().Label("After").Style(s.Width(120), s.Height(32))
		Modal(open, ModalProps{
			Title:     "Delete files",
			OnDismiss: func() { after.Focus() },
		}, func() { ui.Text("Delete 3 files?") })
	}), 800, 600)
	if err := tt.Click("Open"); err != nil {
		t.Fatal(err)
	}
	settle(tt)
	tt.Key(0, ui.KeyEscape)
	settle(tt)
	if !after.Focused() {
		t.Error("the closing dialog restored the focus over what OnDismiss set")
	}
}

func TestModalLeavesThePageUsableWhileItAnimatesOut(t *testing.T) {
	a := newModalApp(true)
	clicks := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			ui.ButtonBase().Label("Under").Style(
				s.Position(s.Absolute), s.Left(0), s.Top(0), s.Width(120), s.Height(32),
			).OnClick(func() { clicks++ })
			Modal(a.open, ModalProps{Title: "Delete files"}, func() { ui.Text("Delete 3 files?") })
		})
	}, 800, 600)
	settle(tt)
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	tt.Advance(20 * time.Millisecond)
	tt.ClickAt(ui.Point{X: 60, Y: 16})
	settle(tt)
	if clicks != 1 {
		t.Errorf("a click 20 ms into the exit reached the page %d times, want 1", clicks)
	}
}
