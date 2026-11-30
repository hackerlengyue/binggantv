package main

import (
	"image"
	"image/color"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/store"
)

func newTestAppWithStore(t *testing.T) *app {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "binggantv.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })
	return a
}

type round58SplitDecoder struct{ sent bool }

func (d *round58SplitDecoder) Next() (ui.VideoFrame, error) {
	if d.sent {
		return ui.VideoFrame{}, io.EOF
	}
	d.sent = true
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 0, G: 200, B: 255, A: 255})
	return ui.VideoFrame{Image: img, Duration: time.Hour}, nil
}

func (d *round58SplitDecoder) Rewind() error {
	d.sent = false
	return nil
}

func (d *round58SplitDecoder) Duration() time.Duration { return time.Hour }
