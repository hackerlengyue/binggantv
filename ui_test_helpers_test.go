package main

import (
	"image"
	"io"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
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
