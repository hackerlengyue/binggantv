package subtitle

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRound26ASRAudioCaptureStartsAtSeekOffset(t *testing.T) {
	for _, input := range []string{"demo-a.mp4", "https://media.test/demo-b.mp4"} {
		t.Run(input, func(t *testing.T) {
			session := NewLiveASRSession(LiveASRConfig{
				StreamURL: input, IsFinite: true, StartOffset: time.Minute + 250*time.Millisecond,
			}, nil)
			args, err := session.audioCaptureArgs()
			if err != nil {
				t.Fatal(err)
			}
			i := slices.Index(args, "-i")
			if i < 3 || !slices.Equal(args[i-3:i+2], []string{"-re", "-ss", "60.250", "-i", input}) {
				t.Fatalf("unexpected finite capture arguments: %q", args)
			}
		})
	}
}

func TestRound26ASRProxiedCaptureKeepsSeekOffsetAndCaptionTimes(t *testing.T) {
	dir := t.TempDir()
	modelFixture(t, dir, "mandarin", "tokens.txt", "model.int8.onnx")
	argFile := filepath.Join(dir, "capture-args")
	t.Setenv("KANKAN_TEST_CAPTURE_ARGS", argFile)
	ffmpeg := executableFixture(t, "ffmpeg", `
printf '%s\n' "$@" > "$KANKAN_TEST_CAPTURE_ARGS"
dd if=/dev/zero bs=32000 count=1 2>/dev/null
`)
	recognizer := executableFixture(t, asrSherpa, `printf '%s\n' '{"text":"demo-b"}' >&2`)
	var lines []LiveSubtitleLine
	session := NewLiveASRSession(LiveASRConfig{
		StreamURL:      "https://media.test/demo-b.mp4",
		IsFinite:       true,
		StartOffset:    time.Minute,
		Headers:        map[string]string{"Authorization": "Bearer demo-a"},
		ModelID:        "mandarin",
		ModelDir:       dir,
		FFmpegPath:     ffmpeg,
		WhisperBinPath: recognizer,
		ChunkSeconds:   1,
	}, func(line LiveSubtitleLine) { lines = append(lines, line) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := session.Run(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(argFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	i := slices.Index(args, "-i")
	if i < 3 || i+1 >= len(args) || !slices.Equal(args[i-3:i], []string{"-re", "-ss", "60.000"}) ||
		!strings.HasPrefix(args[i+1], "http://127.0.0.1:") {
		t.Fatalf("unexpected proxied capture arguments: %q", args)
	}
	if len(lines) != 1 || lines[0].Original != "demo-b" || lines[0].MediaStart != time.Minute ||
		lines[0].MediaEnd != time.Minute+time.Second {
		t.Fatalf("unexpected captions from 01:00 capture: %+v", lines)
	}
}
