//go:build linux || windows

package main

import (
	"errors"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
)

type aspectTestMPVBackend struct {
	player.PlaybackBackend
	openErr    error
	aspect     int
	setAspects []int
}

func (b *aspectTestMPVBackend) Open(req player.BackendOpenRequest) error {
	if b.openErr != nil {
		return b.openErr
	}
	b.aspect = req.AspectMode
	return nil
}

func (b *aspectTestMPVBackend) SetAspectMode(mode int) {
	b.aspect = mode
	b.setAspects = append(b.setAspects, mode)
}

func (*aspectTestMPVBackend) SetFrameListener(func()) {}
func (*aspectTestMPVBackend) Bitmap() *ui.Bitmap      { return nil }

func TestMPVNativeSurfaceOpenSynchronizesRenderAspect(t *testing.T) {
	b := &aspectTestMPVBackend{}
	s := &mpvNativeSurface{backend: b}
	aspect := 1
	req := player.BackendOpenRequest{URL: "https://example.test/stream", AspectMode: aspect}
	if err := s.Open(req); err != nil {
		t.Fatal(err)
	}
	view := ui.NewTester(func(c *ui.Context) { s.Render(c, "mpv", aspect) }, 320, 240)
	view.Frame()
	if len(b.setAspects) != 0 {
		t.Errorf("first render reapplied the open request's aspect: %v", b.setAspects)
	}
	b.setAspects = nil

	// The previous Render used 16:9. A reload sets 4:3, then Render needs to
	// restore 16:9 even though the UI request stayed the same.
	req.AspectMode = 3
	if err := s.Open(req); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if b.aspect != 1 || !slices.Equal(b.setAspects, []int{1}) {
		t.Errorf("render after reopen left aspect %d, setter calls %v, want aspect 1 from one setter call", b.aspect, b.setAspects)
	}

	b.setAspects = nil
	b.openErr = errors.New("load rejected")
	if err := s.Open(req); !errors.Is(err, b.openErr) {
		t.Fatalf("Open error = %v, want %v", err, b.openErr)
	}
	view.Frame()
	if b.aspect != 1 || len(b.setAspects) != 0 {
		t.Errorf("failed Open changed render aspect: aspect=%d setter calls=%v", b.aspect, b.setAspects)
	}
}
