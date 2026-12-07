package display

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

var (
	green = s.RGB(30, 200, 60)
	blue  = s.RGB(40, 60, 220)
)

func galleryTester(t *testing.T) *ui.Tester {
	t.Helper()
	srcs := []ui.ImageSource{solidOf(400, 200, red), solidOf(400, 200, green), solidOf(400, 200, blue)}
	names := []string{"one", "two", "three"}
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(40)).Children(func() {
			ImageGroup(func(g *ImageGallery) {
				for i, src := range srcs {
					Image(src, ImageProps{Size: 80, Gallery: g}).Label(names[i])
				}
			}).Style(s.Direction(s.Horizontal), s.Gap(8))
		})
	}, winW, winH)
}

func previewColor(tt *ui.Tester) s.Color { return testkit.PixelAt(tt, winW, 400, 300) }

func TestImageGroupSwitchesBetweenImages(t *testing.T) {
	tt := galleryTester(t)
	two, _ := tt.Find("two")
	tt.ClickAt(ui.Point{X: two.X + 40, Y: two.Y + 40})
	tt.Advance(time.Second)
	tt.Frame()
	if !tt.HasText("2 / 3") || !testkit.Near(previewColor(tt), green) {
		t.Fatalf("opened the second: texts %q, color %+v", tt.Texts(), previewColor(tt))
	}
	clickTitle(t, tt, "Next image")
	tt.Advance(time.Second)
	tt.Frame()
	if !tt.HasText("3 / 3") || !testkit.Near(previewColor(tt), blue) {
		t.Errorf("next: texts %q, color %+v", tt.Texts(), previewColor(tt))
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Next image"); ok {
		t.Error("Next shows on the last image")
	}
	tt.Key(0, ui.KeyLeft)
	tt.Key(0, ui.KeyLeft)
	tt.Advance(time.Second)
	tt.Frame()
	if !tt.HasText("1 / 3") || !testkit.Near(previewColor(tt), red) {
		t.Errorf("left twice: texts %q, color %+v", tt.Texts(), previewColor(tt))
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Previous image"); ok {
		t.Error("Previous shows on the first image")
	}
	one, _ := tt.Find("one")
	if got := testkit.PixelAt(tt, winW, one.X+40, one.Y+40); testkit.Near(got, testkit.Over(red, tk().BgLayout.Alpha(0.9))) {
		t.Errorf("the shown image's thumbnail stays visible under the backdrop: %+v", got)
	}
	tt.Key(0, ui.KeyEscape)
	tt.Advance(150 * time.Millisecond)
	tt.Frame()
	r, ok := previewBox(t, tt)
	cx := r.X + r.W/2
	if d1, d2 := abs(cx-(one.X+40)), abs(cx-(two.X+40)); !ok || d1 >= d2 {
		t.Errorf("closing from the first image: center %v is %v from its thumbnail and %v from the one opened, want it flying to the first", cx, d1, d2)
	}
}

func TestImagePreviewRotates(t *testing.T) {
	tt := imageTester(t, solid(400, 200), ImageProps{Width: 120, Height: 80})
	openPreview(t, tt)
	clickTitle(t, tt, "Rotate right")
	tt.Advance(time.Second)
	tt.Frame()
	r, _ := previewBox(t, tt)
	if abs(r.W-200) > 1 || abs(r.H-400) > 1 || abs(r.X-300) > 1 || abs(r.Y-100) > 1 {
		t.Errorf("rotated right: %v, want 200×400 centered", r)
	}
	clickTitle(t, tt, "Rotate left")
	tt.Advance(time.Second)
	tt.Frame()
	if r, _ := previewBox(t, tt); abs(r.W-400) > 1 || abs(r.H-200) > 1 {
		t.Errorf("rotated back: %v, want 400×200", r)
	}
}

func TestImagePreviewDownload(t *testing.T) {
	var got []ui.ImageSource
	src := solid(400, 200)
	tt := imageTester(t, src, ImageProps{Width: 120, Height: 80, OnDownload: func(s ui.ImageSource) { got = append(got, s) }})
	openPreview(t, tt)
	clickTitle(t, tt, "Download")
	if len(got) != 1 || got[0] != ui.ImageSource(src) {
		t.Errorf("downloads %v, want the image once", got)
	}
	plain := imageTester(t, src, ImageProps{Width: 120, Height: 80})
	openPreview(t, plain)
	if _, ok := plain.AccessByRole(ui.RoleButton, "Download"); ok {
		t.Error("Download shows without OnDownload")
	}
}

func tk() *theme.Tokens { return theme.Light() }

func TestImageGroupLateMountedThumbnailAndUnmountTimerCancel(t *testing.T) {
	showGroup := ui.NewSignal(true)
	showThumb := ui.NewSignal(false)
	src := solid(400, 200)
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Show(showGroup, func() {
			ImageGroup(func(g *ImageGallery) {
				ui.Show(showThumb, func() {
					Image(src, ImageProps{Width: 80, Height: 80, Alt: "late image", Gallery: g})
				})
			})
		})
	}, winW, winH)

	// Reveal thumbnail after ImageGroup already mounted, then click to open preview.
	showThumb.Set(true)
	tt.Frame()
	thumb, ok := tt.Find("late image")
	if !ok {
		t.Fatal("late thumbnail did not mount")
	}
	tt.ClickAt(ui.Point{X: thumb.X + thumb.W/2, Y: thumb.Y + thumb.H/2})
	tt.Advance(time.Second)
	tt.Frame()
	box, ok := previewBox(t, tt)
	if !ok {
		t.Fatal("late-mounted thumbnail did not open preview")
	}

	// Click once inside the fitted preview to arm the 250ms close timer, then
	// unmount the group before the timer fires.
	tt.ClickAt(ui.Point{X: box.X + box.W/2, Y: box.Y + box.H/2})
	showGroup.Set(false)
	tt.Frame()
	if got := tt.Timers(); got != 0 {
		t.Fatalf("pending timers after group unmount = %d, want 0", got)
	}
	tt.Advance(time.Second)
	tt.Frame()
}

func TestImageGroupDynamicMutationsWhilePreviewOpen(t *testing.T) {
	redImg := solidOf(400, 200, red)
	greenImg := solidOf(400, 200, green)
	blueImg := solidOf(400, 200, blue)

	// 1. Open green in red-green-blue gallery, unmount red -> Download still gets green.
	showRed := ui.NewSignal(true)
	var downloaded ui.ImageSource
	onDL := func(src ui.ImageSource) { downloaded = src }
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.Show(showRed, func() {
					Image(redImg, ImageProps{Width: 60, Height: 60, Alt: "red", Gallery: g, OnDownload: onDL})
				})
				Image(greenImg, ImageProps{Width: 60, Height: 60, Alt: "green", Gallery: g, OnDownload: onDL})
				Image(blueImg, ImageProps{Width: 60, Height: 60, Alt: "blue", Gallery: g, OnDownload: onDL})
			})
		})
	}, winW, winH)
	gRect, _ := tt.Find("green")
	tt.ClickAt(ui.Point{X: gRect.X + gRect.W/2, Y: gRect.Y + gRect.H/2})
	tt.Advance(time.Second)
	tt.Frame()
	showRed.Set(false)
	tt.Frame()
	clickTitle(t, tt, "Download")
	if downloaded != ui.ImageSource(greenImg) {
		t.Fatalf("Download after unmounting preceding thumbnail got %v, want green", downloaded)
	}

	// 1b. Open third image (blue), unmount blue -> preview, counter (2 / 2),
	// and Download all switch cleanly to green.
	showBlue := ui.NewSignal(true)
	downloaded = nil
	ttActive := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8)).Children(func() {
				Image(redImg, ImageProps{Width: 60, Height: 60, Alt: "red", Gallery: g, OnDownload: onDL})
				Image(greenImg, ImageProps{Width: 60, Height: 60, Alt: "green", Gallery: g, OnDownload: onDL})
				ui.Show(showBlue, func() {
					Image(blueImg, ImageProps{Width: 60, Height: 60, Alt: "blue", Gallery: g, OnDownload: onDL})
				})
			})
		})
	}, winW, winH)
	bRect, _ := ttActive.Find("blue")
	ttActive.ClickAt(ui.Point{X: bRect.X + bRect.W/2, Y: bRect.Y + bRect.H/2})
	ttActive.Advance(time.Second)
	ttActive.Frame()
	showBlue.Set(false)
	ttActive.Frame()
	if !ttActive.HasText("2 / 2") {
		t.Fatalf("counter after unmounting open third item = %q, want 2 / 2", ttActive.Texts())
	}
	if got := previewColor(ttActive); !testkit.Near(got, green) {
		t.Fatalf("preview color after unmounting open blue = %+v, want green", got)
	}
	clickTitle(t, ttActive, "Download")
	if downloaded != ui.ImageSource(greenImg) {
		t.Fatalf("Download after unmounting open blue got %v, want green", downloaded)
	}

	// 1c. Open middle image (400x200 green), unmount it -> replacement 150x350
	// blue image updates preview bounds to its own natural fit (150x350).
	showMid := ui.NewSignal(true)
	tallBlue := solidOf(150, 350, blue)
	ttMid := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8)).Children(func() {
				Image(redImg, ImageProps{Width: 60, Height: 60, Alt: "red", Gallery: g})
				ui.Show(showMid, func() {
					Image(greenImg, ImageProps{Width: 60, Height: 60, Alt: "mid", Gallery: g})
				})
				Image(tallBlue, ImageProps{Width: 60, Height: 60, Alt: "tall", Gallery: g})
			})
		})
	}, winW, winH)
	mRect, _ := ttMid.Find("mid")
	ttMid.ClickAt(ui.Point{X: mRect.X + mRect.W/2, Y: mRect.Y + mRect.H/2})
	ttMid.Advance(time.Second)
	ttMid.Frame()
	showMid.Set(false)
	ttMid.Advance(time.Second)
	ttMid.Frame()
	if got, ok := previewBox(t, ttMid); !ok || abs(got.W-150) > 2 || abs(got.H-350) > 2 {
		t.Fatalf("preview bounds after unmounting middle item = %+v (ok=%v), want 150x350", got, ok)
	}

	// 1d. Revealing a middle thumbnail later orders it in visual position
	// (2 / 3 with Next enabled) rather than mount order (3 / 3).
	showLateMid := ui.NewSignal(false)
	ttOrder := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8)).Children(func() {
				Image(redImg, ImageProps{Width: 60, Height: 60, Alt: "red", Gallery: g})
				ui.Show(showLateMid, func() {
					Image(greenImg, ImageProps{Width: 60, Height: 60, Alt: "green", Gallery: g})
				})
				Image(blueImg, ImageProps{Width: 60, Height: 60, Alt: "blue", Gallery: g})
			})
		})
	}, winW, winH)
	showLateMid.Set(true)
	ttOrder.Frame()
	gLate, _ := ttOrder.Find("green")
	ttOrder.ClickAt(ui.Point{X: gLate.X + gLate.W/2, Y: gLate.Y + gLate.H/2})
	ttOrder.Advance(time.Second)
	ttOrder.Frame()
	if !ttOrder.HasText("2 / 3") {
		t.Fatalf("late-mounted middle thumbnail counter = %q, want 2 / 3", ttOrder.Texts())
	}
	if _, ok := ttOrder.AccessByRole(ui.RoleButton, "Next image"); !ok {
		t.Fatal("Next image missing on late-mounted middle thumbnail")
	}

	// 1e. Unmounting a zoomed/panned active image resets zoom/pan so the
	// replacement stays centered and onscreen.
	showZoomed := ui.NewSignal(true)
	wideGreen := solidOf(1200, 500, green)
	ttZoom := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8)).Children(func() {
				Image(redImg, ImageProps{Width: 60, Height: 60, Alt: "red", Gallery: g})
				ui.Show(showZoomed, func() {
					Image(wideGreen, ImageProps{Width: 60, Height: 60, Alt: "wide", Gallery: g})
				})
				Image(tallBlue, ImageProps{Width: 60, Height: 60, Alt: "tall", Gallery: g})
			})
		})
	}, winW, winH)
	wRect, _ := ttZoom.Find("wide")
	ttZoom.ClickAt(ui.Point{X: wRect.X + wRect.W/2, Y: wRect.Y + wRect.H/2})
	ttZoom.Advance(time.Second)
	ttZoom.Frame()
	for range 10 {
		ttZoom.Wheel(ui.Point{X: 40, Y: 300}, 0, -500, false, 0)
	}
	showZoomed.Set(false)
	ttZoom.Advance(time.Second)
	ttZoom.Frame()
	if got, ok := previewBox(t, ttZoom); !ok || abs(got.W-150) > 2 || abs(got.H-350) > 2 || got.X < 0 || got.Y < 0 {
		t.Fatalf("replacement bounds after unmounting zoomed image = %+v (ok=%v), want centered 150x350", got, ok)
	}

	// 1f. A taller center-aligned middle thumbnail stays at 2 / 3 (not 1 / 3).
	ttTall := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8), s.Align(s.Center)).Children(func() {
				Image(redImg, ImageProps{Width: 60, Height: 60, Alt: "red", Gallery: g})
				Image(greenImg, ImageProps{Width: 60, Height: 100, Alt: "tallmid", Gallery: g})
				Image(blueImg, ImageProps{Width: 60, Height: 60, Alt: "blue", Gallery: g})
			})
		})
	}, winW, winH)
	tmRect, _ := ttTall.Find("tallmid")
	ttTall.ClickAt(ui.Point{X: tmRect.X + tmRect.W/2, Y: tmRect.Y + tmRect.H/2})
	ttTall.Advance(time.Second)
	ttTall.Frame()
	if !ttTall.HasText("2 / 3") {
		t.Fatalf("taller middle thumbnail counter = %q, want 2 / 3", ttTall.Texts())
	}

	// 1g. Mounting a middle thumbnail while rightmost image is open updates
	// counter to 3 / 3 and Left reaches the newly mounted middle image.
	showInsert := ui.NewSignal(false)
	ttInsert := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8)).Children(func() {
				Image(redImg, ImageProps{Width: 60, Height: 60, Alt: "red", Gallery: g})
				ui.Show(showInsert, func() {
					Image(greenImg, ImageProps{Width: 60, Height: 60, Alt: "inserted", Gallery: g})
				})
				Image(blueImg, ImageProps{Width: 60, Height: 60, Alt: "blue", Gallery: g})
			})
		})
	}, winW, winH)
	rightRect, _ := ttInsert.Find("blue")
	ttInsert.ClickAt(ui.Point{X: rightRect.X + rightRect.W/2, Y: rightRect.Y + rightRect.H/2})
	ttInsert.Advance(time.Second)
	ttInsert.Frame()
	showInsert.Set(true)
	ttInsert.Frame()
	ttInsert.Frame()
	if !ttInsert.HasText("3 / 3") {
		t.Fatalf("counter after inserting middle thumbnail while preview open = %q, want 3 / 3", ttInsert.Texts())
	}
	ttInsert.Key(0, ui.KeyLeft)
	ttInsert.Advance(time.Second)
	ttInsert.Frame()
	if got := previewColor(ttInsert); !testkit.Near(got, green) {
		t.Fatalf("Left after inserting middle thumbnail showed %+v, want green", got)
	}

	// 1h. A pending click timer on a zoomed image is canceled when that image
	// unmounts and is replaced, so the replacement stays open.
	showZoomClick := ui.NewSignal(true)
	ttZoomClick := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8)).Children(func() {
				Image(redImg, ImageProps{Width: 60, Height: 60, Alt: "red", Gallery: g})
				ui.Show(showZoomClick, func() {
					Image(wideGreen, ImageProps{Width: 60, Height: 60, Alt: "wide", Gallery: g})
				})
				Image(tallBlue, ImageProps{Width: 60, Height: 60, Alt: "tall", Gallery: g})
			})
		})
	}, winW, winH)
	zcRect, _ := ttZoomClick.Find("wide")
	ttZoomClick.ClickAt(ui.Point{X: zcRect.X + zcRect.W/2, Y: zcRect.Y + zcRect.H/2})
	ttZoomClick.Advance(time.Second)
	ttZoomClick.Frame()
	ttZoomClick.Wheel(ui.Point{X: 400, Y: 300}, 0, -500, false, 0)
	ttZoomClick.ClickAt(ui.Point{X: 400, Y: 300})
	showZoomClick.Set(false)
	ttZoomClick.Advance(time.Second)
	ttZoomClick.Frame()
	if _, ok := previewBox(t, ttZoomClick); !ok {
		t.Fatal("stale pending click timer closed replacement preview")
	}

	// 2. Open only thumbnail, mount second while open -> pager & counter update.
	showSecond := ui.NewSignal(false)
	showFirst := ui.NewSignal(true)
	tt2 := testkit.NewTester(t, func() {
		theme.Apply()
		ImageGroup(func(g *ImageGallery) {
			ui.Row().Style(s.Gap(8)).Children(func() {
				ui.Show(showFirst, func() {
					Image(greenImg, ImageProps{Width: 60, Height: 60, Alt: "first", Gallery: g})
				})
				ui.Show(showSecond, func() {
					Image(blueImg, ImageProps{Width: 60, Height: 60, Alt: "second", Gallery: g})
				})
			})
		})
	}, winW, winH)
	fRect, _ := tt2.Find("first")
	tt2.ClickAt(ui.Point{X: fRect.X + fRect.W/2, Y: fRect.Y + fRect.H/2})
	tt2.Advance(time.Second)
	tt2.Frame()
	showSecond.Set(true)
	tt2.Frame()
	if _, ok := tt2.AccessByRole(ui.RoleButton, "Next image"); !ok {
		t.Fatal("Next image button did not appear after mounting second thumbnail")
	}
	if _, ok := tt2.Find("1 / 2"); !ok {
		t.Fatal("counter 1 / 2 did not appear after mounting second thumbnail")
	}

	// 3. Unmount both thumbnails while armed 250ms close timer runs (group stays mounted)
	// -> timer still fires and closes the preview.
	showSecond.Set(false)
	tt2.Frame()
	box, ok := previewBox(t, tt2)
	if !ok {
		t.Fatal("preview box missing before close test")
	}
	tt2.ClickAt(ui.Point{X: box.X + box.W/2, Y: box.Y + box.H/2})
	showFirst.Set(false)
	tt2.Frame()
	tt2.Advance(time.Second)
	tt2.Frame()
	if _, stillOpen := previewBox(t, tt2); stillOpen {
		t.Fatal("armed close timer failed to close preview after last thumbnail unmounted")
	}
}
