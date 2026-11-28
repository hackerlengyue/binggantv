package subtitle

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRound25ASRAudioCapturePacesFiniteInputs(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		finite      bool
		wantPacing  bool
	}{
		{name: "local path", input: "demo-a.wav", wantPacing: true},
		{name: "file URL", input: "file:///demo-a.wav", wantPacing: true},
		{name: "finite HTTP", input: "http://media.test/demo-a.ts", finite: true, wantPacing: true},
		{name: "live HTTP", input: "http://media.test/demo-b.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := NewLiveASRSession(LiveASRConfig{StreamURL: tc.input, IsFinite: tc.finite}, nil)
			args, err := session.audioCaptureArgs()
			if err != nil {
				t.Fatal(err)
			}
			i := slices.Index(args, "-i")
			pacing := slices.Index(args, "-re")
			if i < 1 || (tc.wantPacing && pacing != i-1) || (!tc.wantPacing && pacing != -1) {
				t.Fatalf("input pacing = %v, want -re immediately before -i: %t", args, tc.wantPacing)
			}
		})
	}
}

func TestRound25ASRFiniteCaptureThroughCredentialProxy(t *testing.T) {
	dir := t.TempDir()
	modelFixture(t, dir, "mandarin", "tokens.txt", "model.int8.onnx")
	argFile := filepath.Join(dir, "capture-args")
	t.Setenv("KANKAN_TEST_CAPTURE_ARGS", argFile)
	ffmpeg := executableFixture(t, "ffmpeg", `
printf '%s\n' "$@" > "$KANKAN_TEST_CAPTURE_ARGS"
dd if=/dev/zero bs=32000 count=1 2>/dev/null
`)
	recognizer := executableFixture(t, asrSherpa, `printf '%s\n' '{"text":"demo-a"}' >&2`)
	var lines []LiveSubtitleLine
	session := NewLiveASRSession(LiveASRConfig{
		StreamURL:      "http://media.test/demo-a.ts",
		IsFinite:       true,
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
	if i < 1 || i+1 >= len(args) || args[i-1] != "-re" || !strings.HasPrefix(args[i+1], "http://127.0.0.1:") {
		t.Fatalf("want -re immediately before the loopback input, got %v", args)
	}
	if len(lines) != 1 || lines[0].Original != "demo-a" || !lines[0].Final {
		t.Fatalf("transcripts = %+v, want one final demo-a line", lines)
	}
}

func TestRound25ASRFiniteCaptureKeepsEveryChunk(t *testing.T) {
	const n = 10
	const chunkBytes = asrSampleRate * asrBytesPerSample
	pcm := make([]byte, n*chunkBytes)
	for i := range n {
		pcm[i*chunkBytes] = byte(i + 1)
	}
	recognizer := executableFixture(t, "recognizer", `
sleep 0.05
n=$(od -An -j 44 -N 1 -tu1 "$1")
printf '{"text":"demo-a %d"}\n' $n
`)
	var lines []LiveSubtitleLine
	session := NewLiveASRSession(LiveASRConfig{StreamURL: "demo-a.wav", ChunkSeconds: 1}, func(line LiveSubtitleLine) {
		lines = append(lines, line)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := session.decodeAudio(ctx, cancel, bytes.NewReader(pcm), t.TempDir(), localASR{kind: asrSherpaOffline, bin: recognizer}); err != nil {
		t.Fatal(err)
	}
	if len(lines) != n {
		t.Fatalf("transcribed %d/%d PCM chunks", len(lines), n)
	}
	for i, line := range lines {
		if want := fmt.Sprintf("demo-a %d", i+1); line.Original != want || !line.Final {
			t.Errorf("chunk %d = %+v, want final %q", i+1, line, want)
		}
	}
}

func TestRound25ASRFFmpegReadsFiniteMediaInRealTime(t *testing.T) {
	bin := ffmpegForTest(t)
	file := filepath.Join(t.TempDir(), "demo-a.wav")
	const duration = 2 * time.Second
	const pcmBytes = int(duration/time.Second) * asrSampleRate * asrBytesPerSample
	if err := writeASRWAV(file, make([]byte, pcmBytes)); err != nil {
		t.Fatal(err)
	}
	session := NewLiveASRSession(LiveASRConfig{StreamURL: file}, nil)
	args, err := session.audioCaptureArgs()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	start := time.Now()
	pcm, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); len(pcm) != pcmBytes || elapsed < duration*3/4 {
		t.Fatalf("FFmpeg produced %d/%d bytes in %v for %v of audio", len(pcm), pcmBytes, elapsed, duration)
	}
}
