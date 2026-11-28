package testmedia

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// MultiTrackM4A generates distinguishable German and French audio tracks.
func MultiTrackM4A(t *testing.T, ffmpeg, dir string) string {
	t.Helper()
	if ffmpeg == "" {
		t.Skip("FFmpeg is required")
	}
	path := filepath.Join(dir, "demo-b.m4a")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=32000:duration=3",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=3",
		"-map", "0:a:0", "-map", "1:a:0", "-c:a", "aac", "-ac:a:1", "2",
		"-metadata:s:a:0", "language=deu", "-metadata:s:a:1", "language=fra",
		"-movflags", "+faststart", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate multi-track audio: %v\n%s", err, out)
	}
	return path
}
