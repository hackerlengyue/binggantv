package layout

import (
	"fmt"
	"math"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// horizontalWheelTester shows a horizontal ScrollArea of twenty 100-DIP
// cells, 10 DIPs apart, in a 300-DIP box, and the options given it.
func horizontalWheelTester(t *testing.T, state *ui.ScrollState, opts ...ScrollAreaOption) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Children(func() {
			ScrollArea(ScrollAreaProps{Direction: Horizontal, State: state}, func() {
				ui.Row().Style(s.Gap(10)).Children(func() {
					for i := range 20 {
						ui.Box().Style(s.Width(100), s.Height(40), s.Background(rowColor)).
							Label(fmt.Sprintf("cell%d", i))
					}
				})
			}, opts...).Style(s.Width(300), s.Height(100))
		})
	}, 400, 200)
}

func TestHorizontalWheelScrollsSideways(t *testing.T) {
	state := ui.NewScrollState()
	tt := horizontalWheelTester(t, state, WithHorizontalWheel(true))
	tt.Frame()
	p := ui.Point{X: 150, Y: 50}
	if x := state.X(); x != 0 {
		t.Fatalf("at the start, X %v", x)
	}
	if maxX := state.MaxX(); maxX != 1890 {
		t.Fatalf("MaxX %v, want 1890", maxX)
	}

	// A wheel turned up and down, as a mouse without a horizontal wheel
	// turns it, scrolls the strip sideways by as much.
	tt.Wheel(p, 0, 120, false, 0)
	if x := state.X(); x < 119.5 || x > 120.5 {
		t.Errorf("wheel 120 down scrolled to %v, want 120", x)
	}

	// A wheel turned sideways goes to the container as it is.
	tt.Scroll(p, 120, 0)
	if x := state.X(); x < 239.5 || x > 240.5 {
		t.Errorf("wheel 120 across scrolled to %v, want 240", x)
	}

	// Shift turns the wheel sideways for the container, untouched.
	tt.Wheel(p, 0, 40, false, ui.Shift)
	tt.Advance(time.Second)
	if x := state.X(); x < 279.5 || x > 280.5 {
		t.Errorf("Shift+wheel 40 down scrolled to %v, want 280", x)
	}

	// A wheel with a shortcut modifier is left to the app.
	tt.Wheel(p, 0, 120, false, ui.Ctrl)
	tt.Advance(time.Second)
	if x := state.X(); x < 279.5 || x > 280.5 {
		t.Errorf("Ctrl+wheel scrolled to %v, want 280", x)
	}

	// The end and the start clamp.
	tt.Wheel(p, 0, 5000, false, 0)
	if x, maxX := state.X(), state.MaxX(); x != maxX {
		t.Errorf("wheel to the end scrolled to %v, want %v", x, maxX)
	}
	tt.Wheel(p, 0, -5000, false, 0)
	if x := state.X(); x != 0 {
		t.Errorf("wheel back to the start scrolled to %v, want 0", x)
	}
}

func TestHorizontalWheelRightToLeft(t *testing.T) {
	state := ui.NewScrollState()
	tt := horizontalWheelTester(t, state, WithHorizontalWheel(true))
	tt.SetDirection(ui.RightToLeft)
	tt.Advance(100 * time.Millisecond)
	tt.Frame()
	if x := state.X(); x != 0 {
		t.Fatalf("right to left at the start, X %v", x)
	}
	if maxX := state.MaxX(); maxX != 1890 {
		t.Fatalf("right to left MaxX %v, want 1890", maxX)
	}

	// The first cell lies at the right, and shows.
	if first, ok := tt.AccessNamed("cell0"); !ok || first.Bounds.W <= 0 {
		t.Fatalf("cell0 right to left at the start %+v, want it shown", first)
	}

	// The wheel scrolls toward the end: the content moves left, and the
	// first cell at the right goes out of view.
	tt.Wheel(ui.Point{X: 150, Y: 50}, 0, 120, false, 0)
	if x := state.X(); x < 119.5 || x > 120.5 {
		t.Errorf("right to left, wheel 120 down scrolled to %v, want 120", x)
	}
	if first, _ := tt.AccessNamed("cell0"); first.Bounds.W != 0 {
		t.Errorf("right to left after scrolling 120, cell0 shows %+v", first.Bounds)
	}

	tt.Wheel(ui.Point{X: 150, Y: 50}, 0, 5000, false, 0)
	if x, maxX := state.X(), state.MaxX(); x != maxX {
		t.Errorf("right to left at the end, X %v, want %v", x, maxX)
	}
	if last, _ := tt.AccessNamed("cell19"); last.Bounds.W <= 0 {
		t.Errorf("right to left at the end, cell19 shows %+v, want it shown", last.Bounds)
	}
}

// dragPanTester shows a 300-DIP horizontal ScrollArea whose first cell
// counts its clicks and drags with pan; ten more cells follow.
func dragPanTester(t *testing.T, dp *DragPan, state *ui.ScrollState, clicks *int) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			ScrollArea(ScrollAreaProps{Direction: Horizontal, State: state}, func() {
				ui.Row().Style(s.Gap(10)).Children(func() {
					pan := ui.Box().
						Style(s.Width(100), s.Height(60), s.Background(rowColor)).
						Label("pan")
					pan.OnClick(dp.GuardClick(func() { *clicks++ }))
					dp.Attach(pan)
					for i := range 10 {
						ui.Box().Style(s.Width(100), s.Height(60), s.Background(rowColor)).
							Label(fmt.Sprintf("tail%d", i))
					}
				})
			}).Style(s.Width(300), s.Height(100))
		})
	}, 400, 200)
}

func TestDragPanShortMoveStaysAClick(t *testing.T) {
	state := ui.NewScrollState()
	clicks := 0
	dp := NewDragPan(DragPanOptions{Axis: PanAxisHorizontal})
	tt := dragPanTester(t, dp, state, &clicks)
	start := ui.Point{X: 70, Y: 50}
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X + 3, Y: start.Y})
	tt.ReleaseButton(ui.Point{X: start.X + 3, Y: start.Y}, 0)
	if clicks != 1 {
		t.Errorf("a 3-DIP move clicked %d times, want 1", clicks)
	}
	if x := state.X(); x != 0 {
		t.Errorf("a 3-DIP move scrolled to %v, want 0", x)
	}
	if dp.Dragging() {
		t.Error("a 3-DIP move drags")
	}
}

func TestDragPanDragBackToStartDoesNotClick(t *testing.T) {
	state := ui.NewScrollState()
	clicks := 0
	dp := NewDragPan(DragPanOptions{Axis: PanAxisHorizontal, ScrollState: state})
	tt := dragPanTester(t, dp, state, &clicks)
	start := ui.Point{X: 70, Y: 50}
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X - 40, Y: start.Y})
	if x := state.X(); x < 39.5 || x > 40.5 {
		t.Errorf("a 40-DIP drag left scrolled to %v, want 40", x)
	}
	if !dp.Dragging() {
		t.Error("a 40-DIP drag does not drag")
	}
	// Back over the cell it started on: the press is still no click.
	tt.MoveTo(start)
	if x := state.X(); x != 0 {
		t.Errorf("dragged back to the start, scrolled to %v, want 0", x)
	}
	tt.ReleaseButton(start, 0)
	if clicks != 0 {
		t.Errorf("a drag that came back clicked %d times, want 0", clicks)
	}
	if dp.Dragging() {
		t.Error("the drag goes on after the release")
	}
	// The next ordinary click is one again.
	tt.ClickAt(start)
	if clicks != 1 {
		t.Errorf("a click after the drag clicked %d times, want 1", clicks)
	}
}

func TestDragPanCancelPressResets(t *testing.T) {
	state := ui.NewScrollState()
	clicks := 0
	dp := NewDragPan(DragPanOptions{Axis: PanAxisHorizontal, ScrollState: state})
	tt := dragPanTester(t, dp, state, &clicks)
	start := ui.Point{X: 70, Y: 50}
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X - 40, Y: start.Y})
	if x := state.X(); x < 39.5 || x > 40.5 {
		t.Errorf("the drag scrolled to %v, want 40", x)
	}
	tt.CancelPress()
	if dp.Dragging() {
		t.Error("the drag goes on after the press was canceled")
	}
	// The cancel clicks nothing, and the drag state is gone: the next
	// click is one.
	tt.ClickAt(start)
	if clicks != 1 {
		t.Errorf("a click after the canceled drag clicked %d times, want 1", clicks)
	}
}

func TestDragPanVerticalOnScrollList(t *testing.T) {
	state := ui.NewScrollState()
	var list *ui.ListElement[int, int]
	dp := NewDragPan(DragPanOptions{
		Axis: PanAxisVertical,
		OnScroll: func(dx, dy float32) {
			if dx != 0 {
				t.Errorf("a vertical drag scrolled across by %v", dx)
			}
			list.ScrollBy(dy)
		},
	})
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Width(300), s.Height(220)).Children(func() {
			items := make([]int, 100)
			for i := range items {
				items[i] = i
			}
			list = ui.List(items, func(i int) int { return i }, func(i int, _ ui.ListRow) {
				ui.Text(fmt.Sprintf("row%d", i))
			}).RowHeight(30).Style(s.Grow(1), s.Width(s.Fill))
			list.TrackScroll(state)
			dp.Attach(list.Element)
		})
	}, 400, 300)
	tt.Frame()
	start := ui.Point{X: 150, Y: 180}
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X, Y: start.Y - 3})
	if y := state.Y(); y != 0 {
		t.Errorf("a 3-DIP move scrolled to %v, want 0", y)
	}
	// The pointer up scrolls the list down: the rows follow the pointer.
	tt.MoveTo(ui.Point{X: start.X, Y: start.Y - 90})
	if y := state.Y(); y < 89.5 || y > 90.5 {
		t.Errorf("a 90-DIP drag up scrolled to %v, want 90", y)
	}
	tt.ReleaseButton(ui.Point{X: start.X, Y: start.Y - 90}, 0)
	if y := state.Y(); y < 89.5 || y > 90.5 {
		t.Errorf("after the release the list is at %v, want 90", y)
	}
}

func TestScrollAreaWithoutHorizontalWheelKeepsVerticalWheel(t *testing.T) {
	state := ui.NewScrollState()
	tt := horizontalWheelTester(t, state)
	tt.Frame()
	tt.Wheel(ui.Point{X: 150, Y: 50}, 0, 120, false, 0)
	if x := state.X(); x != 0 {
		t.Errorf("without the option, the wheel scrolled sideways to %v", x)
	}
}

// TestHorizontalWheelLeavesTrackpadAndMomentum pins the wheel mapping to a
// mouse's notched wheel alone: a touchpad's precise scrolls, and the
// momentum they keep on with, leave the strip at its start and reach the
// ancestor that scrolls up and down, which hears every one.
func TestHorizontalWheelLeavesTrackpadAndMomentum(t *testing.T) {
	state := ui.NewScrollState()
	heard := 0
	var lastDY float32
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().OnScroll(func(ev ui.ScrollEvent) bool {
			heard++
			lastDY = ev.DY
			return true
		}).Children(func() {
			ScrollArea(ScrollAreaProps{Direction: Horizontal, State: state}, func() {
				ui.Row().Style(s.Gap(10)).Children(func() {
					for i := range 20 {
						ui.Box().Style(s.Width(100), s.Height(40), s.Background(rowColor)).
							Label(fmt.Sprintf("cell%d", i))
					}
				})
			}, WithHorizontalWheel(true)).Style(s.Width(300), s.Height(100))
		})
	}, 400, 200)
	tt.Frame()
	if x := state.X(); x != 0 {
		t.Fatalf("at the start, X %v", x)
	}

	// A touchpad's scroll goes on to the ancestor, not across the strip.
	tt.Wheel(ui.Point{X: 150, Y: 50}, 0, 40, true, 0)
	if x := state.X(); x != 0 {
		t.Errorf("a trackpad's scroll turned the strip to %v, want 0", x)
	}
	if heard != 1 || lastDY != 40 {
		t.Errorf("the ancestor heard %d scrolls (last %v), want the trackpad's 1 (40)", heard, lastDY)
	}

	// The momentum a touchpad keeps on with is not the wheel's either.
	if horizontalWheelTakes(ui.ScrollEvent{DY: 40, Momentum: true}) {
		t.Error("the wheel took a trackpad's momentum")
	}
	// What it takes is the mouse's notched wheel, up and down alone.
	if !horizontalWheelTakes(ui.ScrollEvent{DY: 40}) {
		t.Error("the wheel left a mouse's notched turn")
	}
	if horizontalWheelTakes(ui.ScrollEvent{DY: 40, Precise: true}) {
		t.Error("the wheel took a trackpad's precise scroll")
	}
	if horizontalWheelTakes(ui.ScrollEvent{DX: 10, DY: 40}) {
		t.Error("the wheel took a turn with its own DX")
	}
	if horizontalWheelTakes(ui.ScrollEvent{DY: 40, Mods: ui.Shift}) {
		t.Error("the wheel took a turn with Shift held")
	}
}

// TestHorizontalWheelTurnsInOneFrameAddUp sends two turns before a frame
// presents either: each reads the last frame's X, and ScrollTo alone would
// have the second overwrite the first.
func TestHorizontalWheelTurnsInOneFrameAddUp(t *testing.T) {
	state := ui.NewScrollState()
	tt := horizontalWheelTester(t, state, WithHorizontalWheel(true))
	tt.Frame()
	wheel := &horizontalWheel{state: state}
	wheel.take(ui.ScrollEvent{DY: 30})
	wheel.take(ui.ScrollEvent{DY: 60})
	tt.Frame()
	if x := state.X(); x < 89.5 || x > 90.5 {
		t.Errorf("two turns of one frame scrolled to %v, want 90", x)
	}
	// The end clamps within the frame, and the next frame starts there.
	wheel.take(ui.ScrollEvent{DY: 5000})
	wheel.take(ui.ScrollEvent{DY: -100})
	tt.Frame()
	if x, maxX := state.X(), state.MaxX(); x < maxX-100.5 || x > maxX-99.5 {
		t.Errorf("turns at the end left X %v, want %v", x, maxX-100)
	}
}

// TestHorizontalWheelRestartsAfterProgrammaticScrollTo turns the wheel,
// then scrolls the state by program in the same frame, then turns the
// wheel again: the second turn starts where the program put the strip,
// not from the place the wheel's first turn asked for, which the program
// replaced.
func TestHorizontalWheelRestartsAfterProgrammaticScrollTo(t *testing.T) {
	state := ui.NewScrollState()
	tt := horizontalWheelTester(t, state, WithHorizontalWheel(true))
	tt.Frame()
	wheel := &horizontalWheel{state: state}
	wheel.take(ui.ScrollEvent{DY: 30})
	state.ScrollTo(0, 0)
	wheel.take(ui.ScrollEvent{DY: 60})
	tt.Frame()
	if x := state.X(); x < 59.5 || x > 60.5 {
		t.Errorf("a ScrollTo between two turns of one frame left X %v, want 60", x)
	}
}

// TestHorizontalWheelClampsProgrammaticScrollToPastTheEnds program-scrolls
// the state past either end of the strip in one frame, then turns the
// wheel back from it: the turn starts at the end the ask clamps to, not at
// the ask's overflow, which a turn of 60 could not budge.
func TestHorizontalWheelClampsProgrammaticScrollToPastTheEnds(t *testing.T) {
	state := ui.NewScrollState()
	tt := horizontalWheelTester(t, state, WithHorizontalWheel(true))
	tt.Frame()
	wheel := &horizontalWheel{state: state}
	wheel.take(ui.ScrollEvent{DY: 30})
	// math.MaxFloat32 is the end: a turn back of 60 from it lands 60 short.
	state.ScrollTo(math.MaxFloat32, 0)
	wheel.take(ui.ScrollEvent{DY: -60})
	tt.Frame()
	if x := state.X(); x < 1829.5 || x > 1830.5 {
		t.Errorf("a turn back after ScrollTo(MaxFloat32) left X %v, want 1830", x)
	}
	// Past the start is 0: a turn on from it lands 60 into the strip.
	state.ScrollTo(-100, 0)
	wheel.take(ui.ScrollEvent{DY: 60})
	tt.Frame()
	if x := state.X(); x < 59.5 || x > 60.5 {
		t.Errorf("a turn on after ScrollTo(-100) left X %v, want 60", x)
	}
}

// TestDragPanReleaseOverOverflowingChildSwallowsClick drags a target and
// lets go over a child it shows out of its box: MyGo clicks the target
// for that release, as over what it holds out of its box, and the drag
// must swallow that click.
func TestDragPanReleaseOverOverflowingChildSwallowsClick(t *testing.T) {
	clicks := 0
	dp := NewDragPan(DragPanOptions{Axis: PanAxisHorizontal})
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			parent := ui.Box().Style(s.Width(100), s.Height(60), s.Background(rowColor)).Label("parent")
			parent.OnClick(dp.GuardClick(func() { clicks++ }))
			dp.Attach(parent)
			parent.Children(func() {
				ui.Box().Style(
					s.Position(s.Absolute), s.Left(140), s.Top(0),
					s.Width(80), s.Height(60), s.Background(rowColor),
				).Label("escapee")
			})
		})
	}, 400, 200)
	tt.Frame()
	parent, ok := tt.AccessNamed("parent")
	if !ok {
		t.Fatal("no parent")
	}
	child, ok := tt.AccessNamed("escapee")
	if !ok || child.Bounds.W <= 0 {
		t.Fatalf("no child out of its parent's box: %+v %v", child.Bounds, ok)
	}
	start := parent.Bounds.Center()
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X - 40, Y: start.Y})
	if !dp.Dragging() {
		t.Fatal("the drag did not start")
	}
	tt.ReleaseButton(child.Bounds.Center(), 0)
	if clicks != 0 {
		t.Errorf("a drag let go over the target's overflowing child clicked it %d times, want 0", clicks)
	}
}

// TestDragPanRightToLeftScrollsTowardTheEnd drags the content right at the
// start of a right-to-left strip: it reveals what lies further left, so
// the strip scrolls on, and the state and OnScroll agree.
func TestDragPanRightToLeftScrollsTowardTheEnd(t *testing.T) {
	state := ui.NewScrollState()
	clicks := 0
	var across float32
	dp := NewDragPan(DragPanOptions{
		Axis:        PanAxisHorizontal,
		ScrollState: state,
		OnScroll:    func(dx, dy float32) { across += dx },
	})
	tt := dragPanTester(t, dp, state, &clicks)
	tt.SetDirection(ui.RightToLeft)
	info, ok := tt.AccessNamed("pan")
	if !ok {
		t.Fatal("no pan cell right to left")
	}
	start := info.Bounds.Center()
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X + 40, Y: start.Y})
	if x := state.X(); x < 39.5 || x > 40.5 {
		t.Errorf("a 40-DIP drag right right to left scrolled to %v, want 40", x)
	}
	if across < 39.5 || across > 40.5 {
		t.Errorf("the drag told OnScroll %v across, want 40 toward the end", across)
	}
	if !dp.Dragging() {
		t.Error("the drag does not drag right to left")
	}
	tt.ReleaseButton(ui.Point{X: start.X + 40, Y: start.Y}, 0)
	if clicks != 0 {
		t.Errorf("the drag clicked %d times, want 0", clicks)
	}

	// Dragging the content the other way returns the strip to its start.
	info, ok = tt.AccessNamed("pan")
	if !ok {
		t.Fatal("no pan cell after the drag")
	}
	back := info.Bounds.Center()
	tt.PressButton(back, 0, 1)
	tt.MoveTo(ui.Point{X: back.X - 40, Y: back.Y})
	if x := state.X(); x != 0 {
		t.Errorf("dragged back left, the strip is at %v, want 0", x)
	}
	tt.ReleaseButton(ui.Point{X: back.X - 40, Y: back.Y}, 0)
}

// TestDragPanHorizontalIgnoresTheOtherAxis pins the axis a press moves
// along to the one it crossed the threshold on first: a mostly vertical
// move never starts a horizontal drag, and neither does the horizontal
// move that follows in the same press.
func TestDragPanHorizontalIgnoresTheOtherAxis(t *testing.T) {
	state := ui.NewScrollState()
	clicks := 0
	var dx, dy float32
	dp := NewDragPan(DragPanOptions{
		Axis:        PanAxisHorizontal,
		ScrollState: state,
		OnScroll:    func(x, y float32) { dx, dy = dx+x, dy+y },
	})
	tt := dragPanTester(t, dp, state, &clicks)
	start := ui.Point{X: 70, Y: 50}
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X - 7, Y: start.Y + 40})
	if dp.Dragging() {
		t.Error("a mostly vertical move started a horizontal drag")
	}
	if x := state.X(); x != 0 {
		t.Errorf("a mostly vertical move scrolled across to %v, want 0", x)
	}
	if dx != 0 || dy != 0 {
		t.Errorf("a mostly vertical move scrolled by (%v, %v), want nothing", dx, dy)
	}
	// Turning horizontal later in the same press does not start it either.
	tt.MoveTo(ui.Point{X: start.X - 80, Y: start.Y + 40})
	if dp.Dragging() || state.X() != 0 || dx != 0 {
		t.Errorf("a late horizontal move panned: dragging %v, X %v, dx %v", dp.Dragging(), state.X(), dx)
	}
	tt.ReleaseButton(ui.Point{X: start.X - 80, Y: start.Y + 40}, 0)
}

// TestDragPanVerticalIgnoresTheOtherAxis is the same the other way: a
// mostly horizontal move never starts a vertical drag, nor does the turn
// down that follows.
func TestDragPanVerticalIgnoresTheOtherAxis(t *testing.T) {
	clicks := 0
	var dx, dy float32
	dp := NewDragPan(DragPanOptions{
		Axis:     PanAxisVertical,
		OnScroll: func(x, y float32) { dx, dy = dx+x, dy+y },
	})
	tt := dragPanTester(t, dp, nil, &clicks)
	start := ui.Point{X: 70, Y: 50}
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X + 40, Y: start.Y + 7})
	if dp.Dragging() || dy != 0 {
		t.Errorf("a mostly horizontal move started a vertical drag: dragging %v, dy %v", dp.Dragging(), dy)
	}
	tt.MoveTo(ui.Point{X: start.X + 40, Y: start.Y + 80})
	if dp.Dragging() || dy != 0 {
		t.Errorf("a late vertical move panned: dragging %v, dy %v", dp.Dragging(), dy)
	}
	tt.ReleaseButton(ui.Point{X: start.X + 40, Y: start.Y + 80}, 0)
}

// TestDragPanOffTargetReleaseKeepsKeyboardClick lets go of a drag over
// another target, which clicks neither: the drag's latch for that click
// must not stay armed, or the Enter that activates the pressed target
// after it is swallowed.
func TestDragPanOffTargetReleaseKeepsKeyboardClick(t *testing.T) {
	clicksA, clicksB := 0, 0
	dp := NewDragPan(DragPanOptions{Axis: PanAxisHorizontal})
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Padding(20), s.Gap(20)).Children(func() {
			a := ui.Box().Style(s.Width(100), s.Height(60), s.Background(rowColor)).
				Label("a").Focusable()
			a.OnClick(dp.GuardClick(func() { clicksA++ }))
			dp.Attach(a)
			b := ui.Box().Style(s.Width(100), s.Height(60), s.Background(rowColor)).
				Label("b").Focusable()
			b.OnClick(dp.GuardClick(func() { clicksB++ }))
			dp.Attach(b)
		})
	}, 400, 200)
	tt.Frame()
	aBox, ok := tt.AccessNamed("a")
	if !ok {
		t.Fatal("no a")
	}
	bBox, ok := tt.AccessNamed("b")
	if !ok {
		t.Fatal("no b")
	}
	start := aBox.Bounds.Center()
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X - 40, Y: start.Y})
	if !dp.Dragging() {
		t.Fatal("the drag did not start")
	}
	// Let go over B: a clicks nothing, b clicks nothing.
	tt.ReleaseButton(bBox.Bounds.Center(), 0)
	if clicksA != 0 || clicksB != 0 {
		t.Fatalf("a release over b clicked a %d, b %d, want none", clicksA, clicksB)
	}
	// The press left a with the focus, and Enter clicks it once.
	tt.Key(0, ui.KeyEnter)
	if clicksA != 1 {
		t.Errorf("Enter after the drag clicked a %d times, want 1", clicksA)
	}
	if clicksB != 0 {
		t.Errorf("Enter clicked b %d times, want 0", clicksB)
	}
}

// TestDragPanSiblingUnmountKeepsTheDrag unmounts another target sharing
// the drag while one is dragged: only the dragged target's own cleanup may
// drop the drag, and the release over it stays the drag's, clicking
// nothing.
func TestDragPanSiblingUnmountKeepsTheDrag(t *testing.T) {
	clicksA, clicksB := 0, 0
	showB := ui.NewSignal(true)
	dp := NewDragPan(DragPanOptions{Axis: PanAxisHorizontal})
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Row().Style(s.Padding(20), s.Gap(20)).Children(func() {
			a := ui.Box().Style(s.Width(100), s.Height(60), s.Background(rowColor)).
				Label("a")
			a.OnClick(dp.GuardClick(func() { clicksA++ }))
			dp.Attach(a)
			ui.Show(showB.Get, func() {
				b := ui.Box().Style(s.Width(100), s.Height(60), s.Background(rowColor)).
					Label("b")
				b.OnClick(dp.GuardClick(func() { clicksB++ }))
				dp.Attach(b)
			})
		})
	}, 400, 200)
	tt.Frame()
	aBox, ok := tt.AccessNamed("a")
	if !ok {
		t.Fatal("no a")
	}
	start := aBox.Bounds.Center()
	tt.PressButton(start, 0, 1)
	tt.MoveTo(ui.Point{X: start.X - 40, Y: start.Y})
	if !dp.Dragging() {
		t.Fatal("the drag did not start")
	}
	// B goes while A is dragged: A's drag stays.
	showB.Set(false)
	tt.Frame()
	if !dp.Dragging() {
		t.Fatal("a sibling unmounting dropped the drag")
	}
	// Back over A and let go: the drag's release clicks nothing.
	tt.MoveTo(start)
	tt.ReleaseButton(start, 0)
	if clicksA != 0 {
		t.Errorf("the drag let go over a clicked it %d times, want 0", clicksA)
	}
	if clicksB != 0 {
		t.Errorf("a click reached the unmounted b %d times, want 0", clicksB)
	}
}
