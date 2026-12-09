package feedback

import (
	"math"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/overlay"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type floatApp struct {
	open    *ui.Signal[bool]
	p       FloatingPanelProps
	body    float32
	under   int
	w, h    int
	content func()
	// root is the window's root, kept to set the reading direction on as an
	// app does.
	root ui.Element
}

func newFloatApp(open bool) *floatApp {
	return &floatApp{open: ui.NewSignal(open), w: 1000, h: 700, body: 200}
}

func floatTester(t *testing.T, a *floatApp) *ui.Tester {
	t.Helper()
	if a.w == 0 {
		a.w, a.h = 1000, 700
	}
	if a.body == 0 {
		a.body = 200
	}
	if a.p.Title == "" {
		a.p.Title = "Run"
	}
	return testkit.NewTester(t, func() {
		theme.Apply()
		a.root = ui.Current().Root()
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			ui.ButtonBase().Label("Under").Style(
				s.Position(s.Absolute), s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
			).OnClick(func() { a.under++ })
			FloatingPanel(a.open, a.p, func() {
				if a.content != nil {
					a.content()
					return
				}
				ui.Box().Label("body").Style(s.Height(a.body))
			})
		})
	}, float32(a.w), float32(a.h))
}

func floatPanel(t *testing.T, tt *ui.Tester, title string) ui.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(ui.RoleDialog, title)
	if !ok {
		t.Fatalf("no %q panel", title)
	}
	return info.Bounds
}

func TestFloatingPanelAnchorsBottomRight(t *testing.T) {
	a := newFloatApp(true)
	tt := floatTester(t, a)
	settle(tt)
	r := floatPanel(t, tt, "Run")
	if r.W != 640 {
		t.Errorf("width %v, want 640", r.W)
	}
	if r.X+r.W != 992 || r.Y+r.H != 692 {
		t.Errorf("panel %+v, want its corner 8 DIPs in from the bottom right", r)
	}
	body, _ := tt.AccessNamed("body")
	if body.Bounds.Y < r.Y+48 || body.Bounds.X != r.X || body.Bounds.W != r.W {
		t.Errorf("body %+v in %+v: want under a 48 DIP header, edge to edge", body.Bounds, r)
	}
	if r.H != body.Bounds.Y-r.Y+200 {
		t.Errorf("panel %v tall, want fitting the body", r.H)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Close"); !ok {
		t.Error("no Close button")
	}
}

func TestFloatingPanelPlacementsAndOffset(t *testing.T) {
	cases := []struct {
		at   FloatingPanelPlacement
		x, y func(r ui.Rect) float32
		want [2]float32
	}{
		{FloatingTopLeft, func(r ui.Rect) float32 { return r.X }, func(r ui.Rect) float32 { return r.Y }, [2]float32{20, 20}},
		{FloatingTopRight, func(r ui.Rect) float32 { return r.X + r.W }, func(r ui.Rect) float32 { return r.Y }, [2]float32{980, 20}},
		{FloatingBottomLeft, func(r ui.Rect) float32 { return r.X }, func(r ui.Rect) float32 { return r.Y + r.H }, [2]float32{20, 680}},
	}
	for _, cs := range cases {
		a := newFloatApp(true)
		a.p = FloatingPanelProps{Placement: cs.at, Offset: 20}
		tt := floatTester(t, a)
		settle(tt)
		r := floatPanel(t, tt, "Run")
		if got := [2]float32{cs.x(r), cs.y(r)}; got != cs.want {
			t.Errorf("placement %v: corner %v, want %v", cs.at, got, cs.want)
		}
	}
}

func TestFloatingPanelSizes(t *testing.T) {
	a := newFloatApp(true)
	a.w, a.h, a.body = 500, 400, 1000
	tt := floatTester(t, a)
	settle(tt)
	r := floatPanel(t, tt, "Run")
	if r.W != 468 || r.H != 368 {
		t.Errorf("panel %+v in a 500 × 400 window, want 32 DIPs less each way", r)
	}

	a = newFloatApp(true)
	a.body = 20
	a.p = FloatingPanelProps{Width: 400}
	tt = floatTester(t, a)
	settle(tt)
	r = floatPanel(t, tt, "Run")
	if r.W != 400 || r.H != 180 {
		t.Errorf("panel %v × %v, want 400 wide and at least 180 tall", r.W, r.H)
	}

	a = newFloatApp(true)
	a.p = FloatingPanelProps{Height: 300}
	tt = floatTester(t, a)
	settle(tt)
	if r = floatPanel(t, tt, "Run"); r.H != 300 {
		t.Errorf("panel %v tall, want Height 300", r.H)
	}
}

func TestFloatingPanelCloses(t *testing.T) {
	for name, dismiss := range map[string]func(tt *ui.Tester){
		"escape":  func(tt *ui.Tester) { tt.Key(0, ui.KeyEscape) },
		"outside": func(tt *ui.Tester) { tt.ClickAt(ui.Point{X: 50, Y: 50}) },
		"close": func(tt *ui.Tester) {
			b, _ := tt.AccessByRole(ui.RoleButton, "Close")
			tt.ClickAt(ui.Point{X: b.Bounds.X + b.Bounds.W/2, Y: b.Bounds.Y + b.Bounds.H/2})
		},
	} {
		a := newFloatApp(true)
		tt := floatTester(t, a)
		settle(tt)
		dismiss(tt)
		settle(tt)
		if a.open.Peek() {
			t.Errorf("%s left it open", name)
		}
		if _, ok := tt.AccessByRole(ui.RoleDialog, "Run"); ok {
			t.Errorf("%s: the panel stays after closing", name)
		}
	}
}

func TestFloatingPanelLeavesThePageUsable(t *testing.T) {
	a := newFloatApp(true)
	a.p = FloatingPanelProps{NoOutsideClose: true}
	tt := floatTester(t, a)
	settle(tt)
	tt.ClickAt(ui.Point{X: 50, Y: 50})
	settle(tt)
	if !a.open.Peek() || a.under != 1 {
		t.Errorf("click outside: open %v, page clicked %d times: want open and the page clicked", a.open.Peek(), a.under)
	}
	a = newFloatApp(true)
	a.p = FloatingPanelProps{NoKeyboard: true}
	tt = floatTester(t, a)
	settle(tt)
	tt.Key(0, ui.KeyEscape)
	settle(tt)
	if !a.open.Peek() {
		t.Error("NoKeyboard: Escape closed it")
	}
	a = newFloatApp(true)
	a.p = FloatingPanelProps{NoClose: true}
	tt = floatTester(t, a)
	settle(tt)
	if _, ok := tt.AccessByRole(ui.RoleButton, "Close"); ok {
		t.Error("NoClose still has a Close button")
	}
	if body, _ := tt.AccessNamed("body"); body.Bounds.Y-floatPanel(t, tt, "Run").Y != 48 {
		t.Errorf("body %v under the top, want a 48 DIP header", body.Bounds.Y-floatPanel(t, tt, "Run").Y)
	}
}

func TestFloatingPanelMask(t *testing.T) {
	tk := theme.Light()
	a := newFloatApp(true)
	a.p = FloatingPanelProps{Mask: true}
	tt := floatTester(t, a)
	settle(tt)
	if !tt.Focused("Close") {
		t.Error("the focus did not move into the masked panel")
	}
	if got := testkit.PixelAt(tt, 1000, 50, 50); testkit.Near(got, tk.BgLayout) {
		t.Error("Mask does not dim the page")
	}
	tt.ClickAt(ui.Point{X: 50, Y: 50})
	settle(tt)
	if a.open.Peek() || a.under != 0 {
		t.Errorf("click on the mask: open %v, page clicked %d: want closed, the page untouched", a.open.Peek(), a.under)
	}
}

func TestFloatingPanelMaskClosesOnEscape(t *testing.T) {
	a := newFloatApp(true)
	a.p = FloatingPanelProps{Mask: true}
	tt := floatTester(t, a)
	settle(tt)
	tt.Key(0, ui.KeyEscape)
	settle(tt)
	if a.open.Peek() {
		t.Error("Escape left the masked panel open")
	}
}

func TestFloatingPanelMaskReleasesPageDuringExit(t *testing.T) {
	open := ui.NewSignal(true)
	underClicks := 0
	shortcuts := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Shortcut(0, ui.KeyK, func() { shortcuts++ })
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			ui.ButtonBase().Label("Under").Style(
				s.Position(s.Absolute), s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
			).OnClick(func() { underClicks++ })
			FloatingPanel(open, FloatingPanelProps{Title: "Run", Mask: true}, func() {
				ui.Box().Label("body").Style(s.Height(200))
			})
		})
	}, 1000, 700)
	settle(tt)

	// While open, mask blocks both page clicks and background shortcuts.
	tt.Key(0, ui.KeyK)
	if shortcuts != 0 {
		t.Fatalf("background shortcut ran %d times while masked panel open, want 0", shortcuts)
	}

	// Closing must immediately release modal capture so clicks and shortcuts
	// reach the page 20 ms into the 200 ms exit animation.
	open.Set(false)
	tt.Advance(20 * time.Millisecond)
	tt.ClickAt(ui.Point{X: 50, Y: 50})
	tt.Key(0, ui.KeyK)
	if underClicks != 1 {
		t.Errorf("page clicks 20ms into masked exit = %d, want 1", underClicks)
	}
	if shortcuts != 1 {
		t.Errorf("background shortcuts 20ms into masked exit = %d, want 1", shortcuts)
	}
}

func TestFloatingPanelMaskFadesPanelOnExitAndReopensWithoutDarkFlash(t *testing.T) {
	open := ui.NewSignal(true)
	accent := s.RGB(0x10, 0x70, 0xe0)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			FloatingPanel(open, FloatingPanelProps{Title: "Run", Mask: true}, func() {
				ui.Box().Label("body").Style(s.Height(200), s.Background(accent))
			})
		})
	}, 1000, 700)
	settle(tt)

	body, ok := tt.AccessNamed("body")
	if !ok {
		t.Fatal("missing panel body")
	}
	bodyCenter := body.Bounds.Center()
	settledMask := testkit.PixelAt(tt, 1000, 50, 50)
	settledBody := testkit.PixelAt(tt, 1000, bodyCenter.X, bodyCenter.Y)

	// One closed frame into exit: panel body must still be visibly fading (not gone on frame 1).
	open.Set(false)
	tt.Frame()
	exitBody := testkit.PixelAt(tt, 1000, bodyCenter.X, bodyCenter.Y)
	exitMask := testkit.PixelAt(tt, 1000, 50, 50)
	if testkit.Near(exitBody, exitMask) {
		t.Fatalf("panel body disappeared immediately on first closed frame: body=%+v mask=%+v (settled=%+v)", exitBody, exitMask, settledBody)
	}

	// Reopening during exit must not double-darken the mask below settled-open luminance.
	open.Set(true)
	for i := 0; i < 6; i++ {
		tt.Frame()
		px := testkit.PixelAt(tt, 1000, 50, 50)
		if int(px.R)+3 < int(settledMask.R) || int(px.G)+3 < int(settledMask.G) || int(px.B)+3 < int(settledMask.B) {
			t.Fatalf("reopen frame %d flashed darker than settled mask: got %+v, settled %+v", i, px, settledMask)
		}
	}
}

func TestFloatingPanelMaskBodyFadesMonotonicallyOnClose(t *testing.T) {
	white := s.RGB(0xff, 0xff, 0xff)
	red := s.RGB(0xff, 0x00, 0x00)

	for _, mode := range []string{"escape", "signal"} {
		t.Run(mode, func(t *testing.T) {
			// Verify immediate frame-1 modal release (0ms delay).
			{
				open := ui.NewSignal(true)
				underClicks := 0
				tt := testkit.NewTester(t, func() {
					theme.Apply()
					ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(white)).Children(func() {
						ui.ButtonBase().Label("Under").Style(
							s.Position(s.Absolute), s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
						).OnClick(func() { underClicks++ })
						FloatingPanel(open, FloatingPanelProps{
							Title:  "Run",
							Mask:   true,
							Width:  360,
							Height: 220,
						}, func() {
							ui.Box().Label("red-body").Style(s.Width(s.Fill), s.Height(160), s.Background(red))
						})
					})
				}, 720, 360)
				settle(tt)
				if mode == "escape" {
					tt.Key(0, ui.KeyEscape)
				} else {
					open.Set(false)
					tt.Frame()
				}
				tt.ClickAt(ui.Point{X: 20, Y: 20})
				if underClicks != 1 {
					t.Fatalf("%s frame 1 underClicks = %d, want 1 (immediate modal release)", mode, underClicks)
				}
			}

			// Verify frame-by-frame (16ms) monotonic fade of both mask and red panel body.
			open := ui.NewSignal(true)
			tt := testkit.NewTester(t, func() {
				theme.Apply()
				ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(white)).Children(func() {
					FloatingPanel(open, FloatingPanelProps{
						Title:  "Run",
						Mask:   true,
						Width:  360,
						Height: 220,
					}, func() {
						ui.Box().Label("red-body").Style(s.Width(s.Fill), s.Height(160), s.Background(red))
					})
				})
			}, 720, 360)
			settle(tt)

			body, ok := tt.AccessNamed("red-body")
			if !ok {
				t.Fatal("missing red-body")
			}
			bc := body.Bounds.Center()
			openMask := testkit.PixelAt(tt, 720, 20, 20)
			openBody := testkit.PixelAt(tt, 720, bc.X, bc.Y)
			if openBody.R < 250 || openBody.G > 5 || openBody.B > 5 {
				t.Fatalf("settled open red body = %+v, want near #FF0000", openBody)
			}
			if openMask.R >= 240 {
				t.Fatalf("settled open mask = %+v, want visibly dimmed over white", openMask)
			}

			if mode == "escape" {
				tt.Key(0, ui.KeyEscape)
			} else {
				open.Set(false)
			}

			prevMaskR := int(openMask.R)
			prevBodyG := int(openBody.G)
			var bodyGs []int
			var maskRs []int

			// Step exact 16ms frames via tt.Frame() from frame 1 (16ms) through frame 15 (240ms).
			// Note: tt.Key already advances and paints the first closed frame.
			for frame := 1; frame <= 15; frame++ {
				if mode != "escape" || frame > 1 {
					tt.Frame()
				}
				mpx := testkit.PixelAt(tt, 720, 20, 20)
				bpx := testkit.PixelAt(tt, 720, bc.X, bc.Y)
				maskRs = append(maskRs, int(mpx.R))
				bodyGs = append(bodyGs, int(bpx.G))

				if int(mpx.R) < prevMaskR-1 {
					t.Fatalf("%s frame %d mask R regressed: %d < %d (series=%v)", mode, frame, mpx.R, prevMaskR, maskRs)
				}
				if int(bpx.G) < prevBodyG-1 {
					t.Fatalf("%s frame %d body G regressed: %d < %d (series=%v)", mode, frame, bpx.G, prevBodyG, bodyGs)
				}
				prevMaskR = int(mpx.R)
				prevBodyG = int(bpx.G)

				// Frame 1 must not have vanished completely.
				if frame == 1 && bpx.G >= 245 {
					t.Fatalf("%s frame 1 body vanished immediately: %+v", mode, bpx)
				}
				// Early/mid-exit frames (1..7) must be strictly intermediate between solid red (G=0) and white (G=255).
				if frame >= 1 && frame <= 7 {
					if bpx.G <= 5 || bpx.G >= 250 {
						t.Fatalf("%s frame %d body not visibly fading (stuck or vanished): body=%+v mask=%+v (bodyGs=%v)", mode, frame, bpx, mpx, bodyGs)
					}
				}
			}

			// After exit completes (frame 15 = 240ms > 200ms), both mask and body return to pure white.
			finalMask := testkit.PixelAt(tt, 720, 20, 20)
			finalBody := testkit.PixelAt(tt, 720, bc.X, bc.Y)
			if finalMask.R < 254 || finalMask.G < 254 || finalMask.B < 254 {
				t.Errorf("%s final mask = %+v, want pure white", mode, finalMask)
			}
			if finalBody.R < 254 || finalBody.G < 254 || finalBody.B < 254 {
				t.Errorf("%s final body = %+v, want pure white", mode, finalBody)
			}
			t.Logf("%s openMask.R=%d maskRs=%v bodyGs=%v", mode, openMask.R, maskRs, bodyGs)
		})
	}
}

func TestFloatingPanelMaskReopenNoDarkFlashAcrossDelays(t *testing.T) {
	white := s.RGB(0xff, 0xff, 0xff)
	delays := []int{16, 32, 48, 96, 160, 192}

	for _, delayMs := range delays {
		open := ui.NewSignal(true)
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(white)).Children(func() {
				FloatingPanel(open, FloatingPanelProps{
					Title:  "Run",
					Mask:   true,
					Width:  360,
					Height: 220,
				}, func() {
					ui.Box().Label("body").Style(s.Height(160))
				})
			})
		}, 720, 360)
		settle(tt)

		openMask := testkit.PixelAt(tt, 720, 20, 20)
		open.Set(false)
		steps := delayMs / 16
		for i := 0; i < steps; i++ {
			tt.Frame()
		}

		open.Set(true)
		minR := 255
		for i := 0; i < 16; i++ {
			tt.Frame()
			px := testkit.PixelAt(tt, 720, 20, 20)
			if int(px.R) < minR {
				minR = int(px.R)
			}
			if int(px.R) < int(openMask.R)-1 || int(px.G) < int(openMask.G)-1 || int(px.B) < int(openMask.B)-1 {
				t.Fatalf("delay %dms frame %d darkened below settled open mask: got %+v, open %+v", delayMs, i+1, px, openMask)
			}
		}
		t.Logf("delay=%dms openMask.R=%d minReopenR=%d", delayMs, openMask.R, minR)
	}
}

func TestFloatingPanelMaskRapidCyclesThemeSwitchAndUnmaskedFade(t *testing.T) {
	// 1. 30 rapid open/close cycles on a masked panel settle cleanly.
	open := ui.NewSignal(false)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			FloatingPanel(open, FloatingPanelProps{
				Title:  "Run",
				Mask:   true,
				Width:  360,
				Height: 220,
			}, func() {
				ui.Box().Label("body").Style(s.Height(160))
			})
		})
	}, 720, 360)
	settle(tt)

	for i := 0; i < 30; i++ {
		open.Set(true)
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
		open.Set(false)
		tt.Advance(16 * time.Millisecond)
		tt.Frame()
	}
	settle(tt)
	if _, ok := tt.AccessByRole(ui.RoleDialog, "Run"); ok {
		t.Fatal("dialog still present after 30 rapid open/close cycles")
	}

	// 2. Light -> dark -> light theme switch while open.
	open.Set(true)
	settle(tt)
	lightMask := testkit.PixelAt(tt, 720, 20, 20)
	tt.SetDark(true)
	settle(tt)
	darkMask := testkit.PixelAt(tt, 720, 20, 20)
	if testkit.Near(lightMask, darkMask) {
		t.Fatalf("theme switch light->dark did not update masked backdrop: light=%+v dark=%+v", lightMask, darkMask)
	}
	tt.SetDark(false)
	settle(tt)
	backLightMask := testkit.PixelAt(tt, 720, 20, 20)
	if !testkit.Near(lightMask, backLightMask) {
		t.Fatalf("theme switch dark->light did not restore light backdrop: initial=%+v restored=%+v", lightMask, backLightMask)
	}

	// 3. Unmasked FloatingPanel still fades smoothly on exit.
	white := s.RGB(0xff, 0xff, 0xff)
	red := s.RGB(0xff, 0x00, 0x00)
	unmaskedOpen := ui.NewSignal(true)
	ut := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(white)).Children(func() {
			FloatingPanel(unmaskedOpen, FloatingPanelProps{
				Title:  "Run",
				Mask:   false,
				Width:  360,
				Height: 220,
			}, func() {
				ui.Box().Label("unmasked-body").Style(s.Width(s.Fill), s.Height(160), s.Background(red))
			})
		})
	}, 720, 360)
	settle(ut)
	ub, ok := ut.AccessNamed("unmasked-body")
	if !ok {
		t.Fatal("missing unmasked-body")
	}
	uc := ub.Bounds.Center()
	unmaskedOpen.Set(false)
	ut.Advance(80 * time.Millisecond)
	ut.Frame()
	mid := testkit.PixelAt(ut, 720, uc.X, uc.Y)
	if mid.G <= 5 || mid.G >= 250 {
		t.Fatalf("unmasked panel body at 80ms not fading smoothly: %+v", mid)
	}
	settle(ut)
	end := testkit.PixelAt(ut, 720, uc.X, uc.Y)
	if end.R < 254 || end.G < 254 || end.B < 254 {
		t.Fatalf("unmasked panel body after settle = %+v, want pure white", end)
	}
}

func TestFloatingPanelNamesItsDialog(t *testing.T) {
	a := newFloatApp(true)
	tt := floatTester(t, a)
	settle(tt)
	if _, ok := tt.AccessByRole(ui.RoleDialog, "Run"); !ok {
		t.Error("the panel has no name")
	}
}

func TestFloatingPanelEscapeClosesItsMenuFirst(t *testing.T) {
	a := newFloatApp(true)
	menu := ui.NewSignal(false)
	a.content = func() {
		overlay.DropdownMenu(menu, overlay.DropdownMenuProps{
			Items: []overlay.MenuItem{{Key: "copy", Label: "Copy"}},
		}, func(trigger ui.Element) {
			trigger.Label("More").Style(s.Width(80), s.Height(32))
		})
	}
	tt := floatTester(t, a)
	settle(tt)
	if err := tt.Click("More"); err != nil {
		t.Fatal(err)
	}
	settle(tt)
	if !menu.Peek() {
		t.Fatal("the menu did not open")
	}
	tt.Key(0, ui.KeyEscape)
	settle(tt)
	if menu.Peek() {
		t.Error("Escape did not close the menu")
	}
	if !a.open.Peek() {
		t.Error("Escape closed the panel under its menu")
	}
	tt.Key(0, ui.KeyEscape)
	settle(tt)
	if a.open.Peek() {
		t.Error("a second Escape did not close the panel")
	}
}

func TestFloatingPanelHeaderActionsAndFooter(t *testing.T) {
	a := newFloatApp(true)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		FloatingPanel(a.open, FloatingPanelProps{
			Title:   "Run",
			Actions: func() { ui.Box().Label("act").Style(s.Width(32), s.Height(32)) },
			Footer:  func() { ui.Box().Label("foot").Style(s.Width(80), s.Height(32)) },
		}, func() { ui.Box().Label("body").Style(s.Height(200)) })
	}, 1000, 700)
	settle(tt)
	r := floatPanel(t, tt, "Run")
	act, _ := tt.AccessNamed("act")
	cl, _ := tt.AccessByRole(ui.RoleButton, "Close")
	if gap := cl.Bounds.X - (act.Bounds.X + act.Bounds.W); gap != 4 {
		t.Errorf("actions %v before Close, want 4", gap)
	}
	foot, _ := tt.AccessNamed("foot")
	if end := foot.Bounds.X + foot.Bounds.W; end != r.X+r.W-16 {
		t.Errorf("footer ends at %v, want 16 in from %v", end, r.X+r.W)
	}
	if bottom := foot.Bounds.Y + foot.Bounds.H; bottom != r.Y+r.H-12 {
		t.Errorf("footer bottom %v, want 12 above %v", bottom, r.Y+r.H)
	}
}

func floatDrag(tt *ui.Tester, x0, y0, x1, y1 float32) {
	tt.Press(ui.Point{X: x0, Y: y0}, 0)
	for i := 1; i <= 10; i++ {
		tt.MoveTo(ui.Point{X: x0 + (x1-x0)*float32(i)/10, Y: y0 + (y1-y0)*float32(i)/10})
		tt.Advance(16 * time.Millisecond)
	}
	tt.Release(ui.Point{X: x1, Y: y1})
	settle(tt)
}

func TestFloatingPanelResizesFromItsFreeEdges(t *testing.T) {
	a := newFloatApp(true)
	tt := floatTester(t, a)
	settle(tt)
	r := floatPanel(t, tt, "Run")
	floatDrag(tt, r.X, r.Y+r.H/2, r.X-100, r.Y+r.H/2)
	if got := floatPanel(t, tt, "Run"); got.W != 740 || got.X+got.W != 992 {
		t.Errorf("dragging the left edge 100 left: %+v, want 740 wide, still at the right", got)
	}
	r = floatPanel(t, tt, "Run")
	floatDrag(tt, r.X+r.W/2, r.Y, r.X+r.W/2, r.Y-50)
	if got := floatPanel(t, tt, "Run"); got.H != r.H+50 || got.Y+got.H != 692 {
		t.Errorf("dragging the top edge 50 up: %+v, want %v tall", got, r.H+50)
	}
	r = floatPanel(t, tt, "Run")
	floatDrag(tt, r.X, r.Y, r.X+900, r.Y+900)
	if got := floatPanel(t, tt, "Run"); got.W != 320 || got.H != 180 {
		t.Errorf("dragging the corner past the minimum: %v × %v, want 320 × 180", got.W, got.H)
	}
	r = floatPanel(t, tt, "Run")
	floatDrag(tt, r.X+r.W-2, r.Y+r.H/2, r.X+r.W+98, r.Y+r.H/2)
	if got := floatPanel(t, tt, "Run"); got.W != r.W {
		t.Errorf("the anchored right edge resized it to %v", got.W)
	}
}

func TestFloatingPanelResizeBoundsAndNoResize(t *testing.T) {
	a := newFloatApp(true)
	a.p = FloatingPanelProps{Placement: FloatingTopLeft, MaxWidth: 700, MinWidth: 400}
	tt := floatTester(t, a)
	settle(tt)
	r := floatPanel(t, tt, "Run")
	floatDrag(tt, r.X+r.W, r.Y+r.H/2, r.X+r.W+200, r.Y+r.H/2)
	if got := floatPanel(t, tt, "Run"); got.W != 700 || got.X != 8 {
		t.Errorf("top left panel's right edge past MaxWidth: %+v, want 700 wide at x 8", got)
	}
	floatDrag(tt, 708, r.Y+r.H/2, 100, r.Y+r.H/2)
	if got := floatPanel(t, tt, "Run"); got.W != 400 {
		t.Errorf("past MinWidth: %v, want 400", got.W)
	}

	a = newFloatApp(true)
	a.p = FloatingPanelProps{NoResize: true}
	tt = floatTester(t, a)
	settle(tt)
	r = floatPanel(t, tt, "Run")
	floatDrag(tt, r.X, r.Y+r.H/2, r.X-100, r.Y+r.H/2)
	if got := floatPanel(t, tt, "Run"); got.W != 640 {
		t.Errorf("NoResize: width %v after a drag", got.W)
	}
}

func TestFloatingPanelEntersFromBelow(t *testing.T) {
	a := newFloatApp(false)
	tt := floatTester(t, a)
	tt.Frame()
	a.open.Set(true)
	tt.Frame()
	tt.Advance(40 * time.Millisecond)
	tt.Frame()
	early, _ := tt.AccessByRole(ui.RoleDialog, "Run")
	tt.Advance(time.Second)
	tt.Frame()
	late := floatPanel(t, tt, "Run")
	if eb, lb := early.Bounds.Y+early.Bounds.H, late.Y+late.H; eb <= lb {
		t.Errorf("opening with its bottom at %v, settled at %v: want it rising into place", eb, lb)
	}
}

func TestFloatingPanelLinesUnderTheHeaderAndOverTheFooter(t *testing.T) {
	for _, dark := range []bool{false, true} {
		a := newFloatApp(true)
		tt := testkit.NewTester(t, func() {
			theme.Apply()
			FloatingPanel(a.open, FloatingPanelProps{
				Title:  "Run",
				Footer: func() { ui.Box().Style(s.Width(80), s.Height(32)) },
			}, func() { ui.Box().Label("body").Style(s.Height(200)) })
		}, 1000, 700)
		tt.SetDark(dark)
		settle(tt)
		tk := theme.Light()
		if dark {
			tk = theme.Dark()
		}
		r := floatPanel(t, tt, "Run")
		body, _ := tt.AccessNamed("body")
		line := testkit.Over(tk.BgElevated, tk.BorderSecondary)
		if got := testkit.PixelAt(tt, 1000, r.X+r.W/2, body.Bounds.Y-0.5); !testkit.Near(got, line) {
			t.Errorf("dark %v: under the header %+v, want the line %+v", dark, got, line)
		}
		if got := testkit.PixelAt(tt, 1000, r.X+r.W/2, body.Bounds.Y+body.Bounds.H+0.5); !testkit.Near(got, line) {
			t.Errorf("dark %v: over the footer %+v, want the line %+v", dark, got, line)
		}
	}
}

func TestFloatingPanelRightToLeftMirrorsPlacementAndResize(t *testing.T) {
	a := newFloatApp(true)
	tt := floatTester(t, a)
	tt.SetDirection(ui.RightToLeft)
	settle(tt)
	r := floatPanel(t, tt, "Run")
	// The bottom-right placement is the bottom of the line's start: the bottom left right to
	// left.
	if r.X != 8 || r.Y+r.H != 692 {
		t.Errorf("panel %+v, want its corner 8 DIPs in from the bottom left right to left", r)
	}
	// Its free edge is the right: dragging it out widens the panel, anchored at the left.
	floatDrag(tt, r.X+r.W-2, r.Y+r.H/2, r.X+r.W+98, r.Y+r.H/2)
	if got := floatPanel(t, tt, "Run"); got.W != 740 || got.X != 8 {
		t.Errorf("dragging the right edge 100 right: %+v, want 740 wide, still at the left", got)
	}
	r = floatPanel(t, tt, "Run")
	floatDrag(tt, r.X, r.Y+r.H/2, r.X-100, r.Y+r.H/2)
	if got := floatPanel(t, tt, "Run"); got.W != r.W {
		t.Errorf("the anchored left edge resized it to %v", got.W)
	}
}

func TestClampFloatKeepsNaNOut(t *testing.T) {
	if got := clampFloat(float32(math.NaN()), 320, 700); got != 320 {
		t.Errorf("clampFloat(NaN) = %v, want the minimum 320", got)
	}
}

// TestFloatingPanelFollowsRootDirectionOverride keeps the window left to right
// and sets the direction on the root alone, as applyAPTVTheme does: an overlay
// layer resolves its logical sides from the window, so the panel would stay on
// the right, and its resize handles keep their physical edges.
func TestFloatingPanelFollowsRootDirectionOverride(t *testing.T) {
	a := newFloatApp(true)
	tt := floatTester(t, a)
	settle(tt)
	r := floatPanel(t, tt, "Run")
	if r.W != 640 || r.X+r.W != 992 {
		t.Fatalf("left to right: panel %+v, want 640 wide at the right", r)
	}
	a.root.Direction(ui.RightToLeft)
	tt.Frame()
	r = floatPanel(t, tt, "Run")
	// The bottom-right placement is the line's end: the bottom left right to left.
	if r.W != 640 || r.X != 8 || r.Y+r.H != 692 {
		t.Errorf("root right to left: panel %+v, want 640 wide at the bottom left", r)
	}
	// Its free edge is the physical right now: dragging it out widens the panel,
	// anchored at the left.
	floatDrag(tt, r.X+r.W-2, r.Y+r.H/2, r.X+r.W+98, r.Y+r.H/2)
	if got := floatPanel(t, tt, "Run"); got.W != 740 || got.X != 8 {
		t.Errorf("dragging the right edge 100 right: %+v, want 740 wide, still at the left", got)
	}
}

// TestFloatingPanelResizeDragAcrossDirectionFlipKeepsWidth drags a free edge
// out, flips the direction under the pointer and moves on: the width must not
// jump, as the pointer's x turns the other way for the edge that swapped sides.
func TestFloatingPanelResizeDragAcrossDirectionFlipKeepsWidth(t *testing.T) {
	a := newFloatApp(true)
	a.p = FloatingPanelProps{Placement: FloatingTopLeft}
	tt := floatTester(t, a)
	settle(tt)
	r := floatPanel(t, tt, "Run")
	if r.W != 640 || r.X != 8 {
		t.Fatalf("panel %+v, want 640 wide at the left", r)
	}
	// Drag the right, free edge outward by 20 DIPs.
	edge := ui.Point{X: r.X + r.W, Y: r.Y + r.H/2}
	tt.PressButton(edge, 0, 1)
	tt.MoveTo(ui.Point{X: edge.X + 20, Y: edge.Y})
	if got := floatPanel(t, tt, "Run"); got.W != 660 {
		t.Fatalf("dragging out 20: width %v, want 660", got.W)
	}
	// Flip the direction while the button is still down, then move on. Before
	// the drag began the free edge was the right one; now it is the left, and
	// the pointer travelling right must not turn into a leap inward.
	tt.SetDirection(ui.RightToLeft)
	tt.MoveTo(ui.Point{X: edge.X + 21, Y: edge.Y})
	if got := floatPanel(t, tt, "Run"); got.W != 660 {
		t.Errorf("one DIP after the flip: width %v, want it held at 660", got.W)
	}
	tt.MoveTo(ui.Point{X: edge.X + 80, Y: edge.Y})
	if got := floatPanel(t, tt, "Run"); got.W != 660 {
		t.Errorf("further on with the button down: width %v, want the drag ended at 660", got.W)
	}
	tt.ReleaseButton(ui.Point{X: edge.X + 80, Y: edge.Y}, 0)
	if got := floatPanel(t, tt, "Run"); got.W != 660 {
		t.Errorf("after the release: width %v, want 660", got.W)
	}
}
