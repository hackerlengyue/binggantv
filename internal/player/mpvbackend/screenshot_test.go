package mpvbackend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCaptureMPVScreenshotSubtitlesModeSuccess(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "nested", "shot.png")

	var calls [][]string
	err := captureMPVScreenshot(context.Background(), outPath, func(parts ...string) int32 {
		calls = append(calls, append([]string(nil), parts...))
		if err := os.WriteFile(outPath, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3}, 0o644); err != nil {
			t.Fatalf("write fake png: %v", err)
		}
		return 0
	})
	if err != nil {
		t.Fatalf("captureMPVScreenshot failed: %v", err)
	}
	wantCalls := [][]string{{"screenshot-to-file", outPath, "subtitles"}}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("mpv command calls = %#v, want %#v", calls, wantCalls)
	}
	info, statErr := os.Stat(outPath)
	if statErr != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty output file, stat=(%v, %v)", info, statErr)
	}
}

func TestCaptureMPVScreenshotFallsBackToVideoOnError(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "shot.png")

	var calls [][]string
	err := captureMPVScreenshot(context.Background(), outPath, func(parts ...string) int32 {
		calls = append(calls, append([]string(nil), parts...))
		if len(parts) == 3 && parts[2] == "subtitles" {
			return -12
		}
		if err := os.WriteFile(outPath, []byte("non-empty-png"), 0o644); err != nil {
			t.Fatalf("write fake png: %v", err)
		}
		return 0
	})
	if err != nil {
		t.Fatalf("expected fallback to video mode to succeed, got: %v", err)
	}
	wantCalls := [][]string{
		{"screenshot-to-file", outPath, "subtitles"},
		{"screenshot-to-file", outPath, "video"},
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("mpv command calls = %#v, want %#v", calls, wantCalls)
	}
}

func TestCaptureMPVScreenshotFallsBackToVideoOnEmptyOutput(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "shot.png")

	var calls [][]string
	err := captureMPVScreenshot(context.Background(), outPath, func(parts ...string) int32 {
		calls = append(calls, append([]string(nil), parts...))
		if len(parts) == 3 && parts[2] == "subtitles" {
			_ = os.WriteFile(outPath, nil, 0o644)
			return 0
		}
		_ = os.WriteFile(outPath, []byte("png-data"), 0o644)
		return 0
	})
	if err != nil {
		t.Fatalf("expected fallback after empty subtitles file, got: %v", err)
	}
	if len(calls) != 2 || calls[1][2] != "video" {
		t.Fatalf("unexpected calls: %#v", calls)
	}
}

func TestCaptureMPVScreenshotCleansUpEmptyFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "empty.png")

	err := captureMPVScreenshot(context.Background(), outPath, func(parts ...string) int32 {
		_ = os.WriteFile(outPath, nil, 0o644)
		return 0
	})
	if err == nil {
		t.Fatal("expected error for empty output")
	}
	if _, statErr := os.Stat(outPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected empty artifact to be removed, statErr=%v", statErr)
	}
}

func TestCaptureMPVScreenshotRespectsCanceledContextAndEmptyPath(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	called := false
	err := captureMPVScreenshot(ctx, filepath.Join(t.TempDir(), "shot.png"), func(parts ...string) int32 {
		called = true
		return 0
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("mpv command must not run after context cancellation")
	}

	if err := captureMPVScreenshot(context.Background(), "   ", func(parts ...string) int32 {
		called = true
		return 0
	}); err == nil {
		t.Fatal("expected error for empty output path")
	}
	if called {
		t.Fatal("mpv command must not run for empty output path")
	}
}
