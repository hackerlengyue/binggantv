package main

import (
	"image"
	"io"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/player"
)

type dummyTestVideoDecoder struct{ sent bool }

func (d *dummyTestVideoDecoder) Rewind() error { d.sent = false; return nil }
func (d *dummyTestVideoDecoder) Close() error  { return nil }

func (d *dummyTestVideoDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	return ui.VideoFrame{Image: image.NewRGBA(image.Rect(0, 0, 2, 2)), Duration: time.Minute}, nil
}

// newDummyVideoPlayer constructs an initialized MyGo 1.0 VideoPlayer backed by a
// single-frame in-memory decoder so status signals are non-nil in unit tests.
func newDummyVideoPlayer(t testing.TB) *ui.VideoPlayer {
	t.Helper()
	vp, err := ui.NewVideoPlayer(&dummyTestVideoDecoder{})
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	t.Cleanup(vp.Close)
	return vp
}

// newUITester creates a MyGo 1.0 ui.Tester and registers cleanup assertions
// that fail if any untracked signal reads, static effects, or owned writes were
// observed during the test.
func newUITester(t testing.TB, view func(), width, height float32) *ui.Tester {
	t.Helper()
	return newUITesterWith(t, view, width, height, ui.TesterOptions{})
}

// newUITesterWith creates a MyGo 1.0 ui.Tester with explicit options, resets
// any leftover Tester locale override from earlier tests, and verifies reactive
// cleanliness on cleanup.
func newUITesterWith(t testing.TB, view func(), width, height float32, opts ui.TesterOptions) *ui.Tester {
	t.Helper()
	var tt *ui.Tester
	if opts == (ui.TesterOptions{}) {
		tt = ui.NewTester(view, width, height)
	} else {
		ui.NewTester(func() {}, 1, 1)
		tt = ui.NewTesterWith(view, width, height, opts)
	}
	t.Cleanup(func() {
		if u := tt.Untracked(); len(u) > 0 {
			t.Errorf("untracked signal reads: %v", u)
		}
		if se := tt.StaticEffects(); len(se) > 0 {
			t.Errorf("static effects: %v", se)
		}
		if ow := tt.OwnedWrites(); len(ow) > 0 {
			t.Errorf("owned writes: %v", ow)
		}
		ui.NewTester(func() {}, 1, 1)
	})
	return tt
}

type fakeMiniModeWindow struct {
	bounds           mygo.Rectangle
	fullScreen       bool
	maximized        bool
	unmaximizeClears bool
	restoreClears    bool
	unmaximizeCalls  int
	restoreCalls     int
	setBoundsCalls   int
	setSizeCalls     int
	alwaysOnTop      bool
}

func (f *fakeMiniModeWindow) Bounds() mygo.Rectangle     { return f.bounds }
func (f *fakeMiniModeWindow) IsFullScreen() bool         { return f.fullScreen }
func (f *fakeMiniModeWindow) IsMaximized() bool          { return f.maximized }
func (f *fakeMiniModeWindow) SetMinimumSize(int, int)    {}
func (f *fakeMiniModeWindow) SetBounds(r mygo.Rectangle) { f.bounds = r; f.setBoundsCalls++ }
func (f *fakeMiniModeWindow) SetSize(w, h int) {
	f.bounds.Width, f.bounds.Height = w, h
	f.setSizeCalls++
}
func (f *fakeMiniModeWindow) SetAlwaysOnTop(v bool) { f.alwaysOnTop = v }
func (f *fakeMiniModeWindow) Invalidate()           {}
func (f *fakeMiniModeWindow) Maximize()             { f.maximized = true }
func (f *fakeMiniModeWindow) Unmaximize() {
	f.unmaximizeCalls++
	if f.unmaximizeClears {
		f.maximized = false
	}
}
func (f *fakeMiniModeWindow) Restore() {
	f.restoreCalls++
	if f.restoreClears {
		f.maximized = false
	}
}

func lastNoticeTitle(a *app) string {
	if len(a.pendingToasts) == 0 {
		return ""
	}
	return a.pendingToasts[len(a.pendingToasts)-1].Title
}

func waitForUpdateCheck(t *testing.T, a *app, jobs <-chan func()) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for a.updateCheckBusy {
		select {
		case fn := <-jobs:
			fn()
		case <-deadline:
			t.Fatal("update check did not finish")
		}
	}
}

func newTierTwoZapTestApp() *app {
	a := &app{settings: defaultUISettings(), disableVideoOpen: true}
	for _, name := range []string{"First", "Second", "Third"} {
		a.player.playlist = append(a.player.playlist, model.Channel{model.KeyName: name, model.KeyURL: "https://example.test/" + name + ".ts"})
	}
	a.player.channel = a.player.playlist[0]
	a.player.sessionActive = true
	return a
}

func round70TestApp(t *testing.T, surf player.BackendSnapshot) (*app, *fakeNativePlayerSurface, uint64) {
	t.Helper()
	a := &app{settings: uiSettings{language: "简体中文"}}
	fake := newFakeNativePlayerSurface("round70-fake")
	a.player.nativeSurf = fake
	a.player.nativeActive = true
	a.player.nativeSnap = surf
	a.player.loadReqID = 7
	a.player.sessionActive = true
	t.Cleanup(a.clearPlayerExtra)
	return a, fake, a.player.loadReqID
}

func wave20LaneBBrowser(t *testing.T) (*app, *browserWindowState, *browserTab) {
	t.Helper()
	a := &app{settings: defaultUISettings()}
	a.settings.language = "en"
	st := a.browserState()
	tab := a.browserEnsureTab(st)
	tab.url = "https://example.test/watch"
	tab.addressInput = tab.url
	t.Cleanup(a.closeBrowserRuntime)
	return a, st, tab
}
