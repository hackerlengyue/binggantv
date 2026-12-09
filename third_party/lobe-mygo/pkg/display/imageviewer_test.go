package display

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestImageViewerModalFocusTrapAndShortcutBlocking(t *testing.T) {
	bgShortcutFired := 0
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Shortcut(0, ui.KeyK, func() { bgShortcutFired++ })
		ui.Column().Style(s.Padding(40), s.Gap(12)).Children(func() {
			ui.ButtonBase().Label("Background").Style(s.Width(100), s.Height(32))
			Image(solid(400, 200), ImageProps{Width: 120, Height: 80}).Label("thumb")
		})
	}, winW, winH)

	openPreview(t, tt)

	// Modal dialog role should be present and background button hidden from AT.
	if _, ok := tt.AccessByRole(ui.RoleDialog, ""); !ok {
		t.Fatalf("expected RoleDialog on open image viewer; access=%+v", tt.AccessAll())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Background"); ok {
		t.Error("background button should not be accessible while modal image viewer is open")
	}

	// Background window shortcut must not fire while modal viewer is open.
	tt.Key(0, ui.KeyK)
	tt.Frame()
	if bgShortcutFired != 0 {
		t.Errorf("background shortcut fired %d times while modal viewer was open", bgShortcutFired)
	}

	// Tabbing must keep focus inside the viewer (never reaching Background).
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if info, ok := tt.AccessByRole(ui.RoleButton, "Background"); ok && info.Focused {
		t.Error("Tab escaped modal image viewer to background button")
	}

	// Escape closes the viewer and restores access to background controls.
	tt.Key(0, ui.KeyEscape)
	tt.Advance(time.Second)
	tt.Frame()
	if _, ok := tt.AccessByRole(ui.RoleButton, "Background"); !ok {
		t.Error("background button not accessible after closing viewer")
	}
}

func TestImageViewerPanDoesNotTriggerDoubleClickReset(t *testing.T) {
	// Use a 500x250 image so 2x zoom is 1000x500 (> 800x600 viewport) and even
	// a short 3-DIP horizontal drag visibly pans the zoomed image.
	tt := imageTester(t, solid(500, 250), ImageProps{Width: 120, Height: 80})
	openPreview(t, tt)

	// Zoom in to 2x via double-click.
	center := ui.Point{X: winW / 2, Y: winH / 2}
	tt.ClickAt(center)
	tt.Advance(50 * time.Millisecond)
	tt.ClickAt(center)
	tt.Advance(time.Second)
	tt.Frame()

	zoomed, ok := previewBox(t, tt)
	if !ok || zoomed.W < 900 {
		t.Fatalf("expected ~2x zoomed preview, got %+v (ok=%v)", zoomed, ok)
	}

	// Pan-drag 40px, release, then quickly click within 100ms: must NOT reset zoom to 100%!
	tt.Drag(center, ui.Point{X: center.X + 40, Y: center.Y})
	tt.Advance(50 * time.Millisecond)
	tt.ClickAt(ui.Point{X: center.X + 40, Y: center.Y})
	tt.Advance(time.Second)
	tt.Frame()

	after, ok := previewBox(t, tt)
	if !ok || after.W < 900 {
		t.Errorf("pan + quick click falsely reset zoom: got %+v (ok=%v), want width >= 900", after, ok)
	}

	// Short 3-DIP drag that visibly pans the zoomed image must ALSO not count as a click!
	beforeShort, ok := previewBox(t, tt)
	if !ok {
		t.Fatal("missing preview box before short pan")
	}
	tt.Drag(center, ui.Point{X: center.X + 3, Y: center.Y})
	pannedShort, ok := previewBox(t, tt)
	if !ok || pannedShort.X == beforeShort.X {
		t.Fatalf("expected 3-DIP drag to visibly pan image: before=%+v after=%+v", beforeShort, pannedShort)
	}
	tt.Advance(50 * time.Millisecond)
	tt.ClickAt(ui.Point{X: center.X + 3, Y: center.Y})
	tt.Advance(time.Second)
	tt.Frame()

	afterShort, ok := previewBox(t, tt)
	if !ok || afterShort.W < 900 {
		t.Errorf("short 3-DIP pan + quick click falsely reset zoom: got %+v (ok=%v), want width >= 900", afterShort, ok)
	}
}

func TestImageViewerReactiveLocaleUpdate(t *testing.T) {
	builds := 0
	tt := testkit.NewTester(t, func() {
		builds++
		theme.Apply()
		ui.Column().Style(s.Padding(40)).Children(func() {
			Image(solid(400, 200), ImageProps{Width: 120, Height: 80}).Label("thumb")
		})
	}, winW, winH)
	openPreview(t, tt)
	if builds != 1 {
		t.Fatalf("builds = %d, want 1", builds)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Close"); !ok {
		t.Fatalf("expected English Close button; access=%+v", tt.AccessAll())
	}

	tt.SetLocale("zh-Hans")
	tt.Frame()
	if builds != 1 {
		t.Errorf("SetLocale triggered %d view builds, want 1 (reactive l10n.Bind)", builds)
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "关闭"); !ok {
		t.Errorf("Close button did not update to Chinese; access=%+v", tt.AccessAll())
	}
}
