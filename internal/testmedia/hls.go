// Package testmedia provides generated media fixtures for integration tests.
package testmedia

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const Width, Height = 160, 90

// MakeSegment generates a short MPEG-TS or MP4 clip with video and audio.
func MakeSegment(t *testing.T, ffmpeg, format string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	segment := filepath.Join(dir, "demo-b."+format)
	args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", fmt.Sprintf("color=c=blue:s=%dx%d:r=10:d=3", Width, Height),
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=3"}
	if format == "mp4" {
		captions := filepath.Join(dir, "demo-a.srt")
		if err := os.WriteFile(captions, []byte("1\n00:00:00,100 --> 00:00:01,500\ndemo-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-i", captions, "-map", "2:s:0", "-c:s", "mov_text", "-movflags", "+faststart")
	} else {
		args = append(args, "-muxdelay", "0", "-muxpreload", "0")
	}
	args = append(args, "-map", "0:v:0", "-map", "1:a:0", "-c:v", "mpeg2video", "-g", "10", "-bf", "0", "-c:a", "aac", "-f", format, segment)
	if out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("generate %s segment: %v\n%s", format, err, out)
	}
	data, err := os.ReadFile(segment)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
