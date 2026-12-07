package feedback

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestProgressCircleReactiveStatusAndDescription(t *testing.T) {
	status := ui.NewSignal(ProgressNormal)
	desc := ui.NewSignal("Downloading")
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(12)).Children(func() {
			Progress(50.0, ProgressProps{
				Type:            ProgressCircle,
				ShowInfo:        true,
				StatusSource:    status.Get,
				DescriptionText: desc.Get,
			})
		})
	}, 200, 160)
	if !tt.HasText("Downloading") {
		t.Fatalf("missing DescriptionText on ProgressCircle: %q", tt.Texts())
	}
	// Programmatic status update outside handler must not panic.
	status.Set(ProgressSuccess)
	desc.Set("Done")
	tt.Frame()
	if !tt.HasText("Done") {
		t.Fatalf("DescriptionText did not update: %q", tt.Texts())
	}
}

func TestModalAndDrawerCloseUnderReducedMotion(t *testing.T) {
	modalOpen := ui.NewSignal(true)
	dismissed := 0
	tt := testkit.NewTesterWith(t, func() {
		theme.Apply()
		ui.Button("Behind")
		Modal(modalOpen, ModalProps{
			Title:     "Confirm",
			OnDismiss: func() { dismissed++ },
		}, func() { ui.Text("Modal body") })
	}, 480, 320, ui.TesterOptions{ReduceMotion: true})
	if !tt.HasText("Modal body") {
		t.Fatal("modal not shown initially")
	}
	modalOpen.Set(false)
	tt.Frame()
	if tt.HasText("Modal body") {
		t.Fatal("modal stayed mounted under ReduceMotion")
	}
	if dismissed != 1 {
		t.Fatalf("OnDismiss = %d, want 1", dismissed)
	}

	drawerOpen := ui.NewSignal(true)
	tt2 := testkit.NewTesterWith(t, func() {
		theme.Apply()
		Drawer(drawerOpen, DrawerProps{Title: "Panel"}, func() { ui.Text("Drawer body") })
	}, 480, 320, ui.TesterOptions{ReduceMotion: true})
	if !tt2.HasText("Drawer body") {
		t.Fatal("drawer not shown initially")
	}
	drawerOpen.Set(false)
	tt2.Frame()
	if tt2.HasText("Drawer body") {
		t.Fatal("drawer stayed mounted under ReduceMotion")
	}
}

func TestFloatingSheetUnmountsClosedContentAndRespectsCloseDuringDrag(t *testing.T) {
	open := ui.NewSignal(false)
	cleaned := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			FloatingSheet(open, FloatingSheetProps{}, func() {
				ui.OnCleanup(func() { cleaned++ })
				Spin(SpinProps{}, nil)
				ui.Text("Sheet content")
			})
		})
	}, 400, 400)
	if tt.HasText("Sheet content") || tt.FrameRequested() {
		t.Fatalf("closed FloatingSheet mounted or animated content: hasText=%v frameReq=%v", tt.HasText("Sheet content"), tt.FrameRequested())
	}

	open.Set(true)
	tt.Advance(time.Second)
	if !tt.HasText("Sheet content") {
		t.Fatal("sheet content not shown when open")
	}

	// Drag header upward, close open=false mid-drag, then release: sheet must stay closed.
	tt.Press(ui.Point{X: 200, Y: 210}, 0)
	tt.MoveTo(ui.Point{X: 200, Y: 140})
	open.Set(false)
	tt.Release(ui.Point{X: 200, Y: 140})
	tt.Advance(time.Second)
	if open.Peek() || tt.HasText("Sheet content") {
		t.Fatalf("sheet stayed visible after close during drag: open=%v hasText=%v", open.Peek(), tt.HasText("Sheet content"))
	}
	if cleaned == 0 {
		t.Fatal("sheet body cleanup did not run on close")
	}
}

func TestFloatingPanelMaskRespectsNoOutsideClose(t *testing.T) {
	open := ui.NewSignal(true)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		FloatingPanel(open, FloatingPanelProps{Mask: true, NoOutsideClose: true, Width: 200, Height: 120}, func() {
			ui.Text("Sticky panel")
		})
	}, 500, 400)
	tt.Advance(time.Second)
	tt.ClickAt(ui.Point{X: 10, Y: 10})
	tt.Advance(time.Second)
	if !open.Peek() {
		t.Fatal("mask click closed FloatingPanel despite NoOutsideClose")
	}
}

func TestToastHostFitsNarrowWindowAndAddsNoLayoutGap(t *testing.T) {
	var show func()
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		c := ui.Current()
		show = func() {
			c.Post(func() { ShowToast(ToastProps{Title: "Saved changes"}) })
		}
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Gap(20)).Children(func() {
			ui.Text("First").Style(s.Height(20))
			ToastHost(ToastHostProps{Placement: ToastBottomRight})
			ui.Text("Second").Style(s.Height(20))
		})
	}, 280, 300)

	r1, ok1 := tt.Find("First")
	r2, ok2 := tt.Find("Second")
	if !ok1 || !ok2 {
		t.Fatal("First/Second labels not found")
	}
	if gap := r2.Y - (r1.Y + r1.H); gap > 21 {
		t.Fatalf("gap between First and Second = %v, want 20 (ToastHost added a layout gap)", gap)
	}

	show()
	tt.Advance(time.Second)
	rToast, ok := tt.Find("Saved changes")
	if !ok {
		t.Fatal("toast did not appear")
	}
	if rToast.X < 0 || rToast.X+rToast.W > 280 {
		t.Fatalf("narrow-window toast clipped outside [0, 280]: %+v", rToast)
	}
}
