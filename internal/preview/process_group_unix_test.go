//go:build darwin || linux

package preview

import (
	"context"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPreviewReapsChildHoldingStderrAfterSuccessfulCapture(t *testing.T) {
	dir := t.TempDir()
	fixture := filepath.Join(dir, "frame.jpg")
	f, err := os.Create(fixture)
	if err != nil {
		t.Fatal(err)
	}
	encodeErr := jpeg.Encode(f, image.NewRGBA(image.Rect(0, 0, 16, 12)), nil)
	if closeErr := f.Close(); encodeErr != nil || closeErr != nil {
		t.Fatalf("create JPEG: %v, %v", encodeErr, closeErr)
	}
	shim := filepath.Join(dir, "ffmpeg")
	script := `#!/bin/sh
while [ "$#" -gt 1 ]; do
	if [ "$1" = "-i" ]; then input="$2"; fi
	shift
done
cp "$input" "$1" || exit $?
sleep 8 &
`
	if err := os.WriteFile(shim, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(dir, "", 1, time.Second)
	t.Cleanup(manager.CancelAll)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	img, out, err := manager.grabFrameSync(ctx, shim, ThumbnailRequest{StreamURL: fixture})
	if err != nil || img == nil || img.Bounds().Size() != image.Pt(16, 12) {
		t.Fatalf("capture result = %v, %v", img, err)
	}
	_ = os.Remove(out)
}
