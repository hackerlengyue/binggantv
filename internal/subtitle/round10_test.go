package subtitle

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRound10ASRExitsPromptlyWhenRecognizerFailsWhileCaptureStalls(t *testing.T) {
	dir := t.TempDir()
	modelFixture(t, dir, "english", "model.bin")
	// Fake FFmpeg writes 1 second of 16kHz mono s16le PCM (32000 bytes), then stalls without closing stdout.
	ffmpeg := executableFixture(t, "ffmpeg", `
dd if=/dev/zero bs=32000 count=1 2>/dev/null
exec sleep 120
`)
	// Fake whisper-cli immediately exits with status 1.
	whisper := executableFixture(t, "whisper-cli", "exit 1\n")

	session := NewLiveASRSession(LiveASRConfig{
		ModelDir:       dir,
		ModelID:        "english",
		StreamURL:      "http://example.test/live",
		ChunkSeconds:   1,
		FFmpegPath:     ffmpeg,
		WhisperBinPath: whisper,
	}, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	start := time.Now()
	err := session.Run(ctx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected recognizer error, got nil")
	}
	if !strings.Contains(err.Error(), "whisper-cli failed") {
		t.Fatalf("expected recognizer error, got: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("ASR hung for %v after recognizer exit (want prompt abort)", elapsed)
	}
	if filepath.Base(ffmpeg) != "ffmpeg" {
		t.Fatalf("unexpected fixture name: %s", ffmpeg)
	}
}
