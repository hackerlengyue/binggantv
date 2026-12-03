package mpvbackend

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestCaptureMPVScreenshotSubtitlesModeSuccess(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, ".kankan-shot-publish", "shot.png")

	pixels := mpvScreenshotTestPNG(t)
	var calls [][]string
	err := captureMPVScreenshot(context.Background(), outPath, func(parts ...string) int32 {
		calls = append(calls, append([]string(nil), parts...))
		if err := os.WriteFile(parts[1], pixels, 0o600); err != nil {
			t.Errorf("write fake png: %v", err)
			return -1
		}
		return 0
	}, nil)
	if err != nil {
		t.Fatalf("captureMPVScreenshot failed: %v", err)
	}
	if len(calls) != 1 || calls[0][0] != "screenshot-to-file" || calls[0][2] != "subtitles" ||
		filepath.Dir(filepath.Dir(calls[0][1])) != dir {
		t.Fatalf("mpv screenshot was not staged in subtitles mode: %#v", calls)
	}
	info, statErr := os.Stat(outPath)
	if statErr != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty output file, stat=(%v, %v)", info, statErr)
	}
}

func TestCaptureMPVScreenshotFallsBackToVideoOnError(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "shot.png")

	pixels := mpvScreenshotTestPNG(t)
	var calls [][]string
	err := captureMPVScreenshot(context.Background(), outPath, func(parts ...string) int32 {
		calls = append(calls, append([]string(nil), parts...))
		if len(parts) == 3 && parts[2] == "subtitles" {
			return -12
		}
		if err := os.WriteFile(parts[1], pixels, 0o600); err != nil {
			t.Errorf("write fake png: %v", err)
			return -1
		}
		return 0
	}, nil)
	if err != nil {
		t.Fatalf("expected fallback to video mode to succeed, got: %v", err)
	}
	var modes []string
	for _, call := range calls {
		modes = append(modes, call[2])
	}
	if want := []string{"subtitles", "video"}; !reflect.DeepEqual(modes, want) {
		t.Fatalf("mpv screenshot modes = %v, want %v", modes, want)
	}
}

func TestCaptureMPVScreenshotFallsBackToVideoOnEmptyOutput(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "shot.png")

	pixels := mpvScreenshotTestPNG(t)
	var calls [][]string
	err := captureMPVScreenshot(context.Background(), outPath, func(parts ...string) int32 {
		calls = append(calls, append([]string(nil), parts...))
		if len(parts) == 3 && parts[2] == "subtitles" {
			_ = os.WriteFile(parts[1], nil, 0o600)
			return 0
		}
		_ = os.WriteFile(parts[1], pixels, 0o600)
		return 0
	}, nil)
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
		_ = os.WriteFile(parts[1], nil, 0o600)
		return 0
	}, nil)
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
	}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("mpv command must not run after context cancellation")
	}

	if err := captureMPVScreenshot(context.Background(), "   ", func(parts ...string) int32 {
		called = true
		return 0
	}, nil); err == nil {
		t.Fatal("expected error for empty output path")
	}
	if called {
		t.Fatal("mpv command must not run for empty output path")
	}
}

func mpvScreenshotTestPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCaptureMPVScreenshotTracksCleanupAfterCallerCancellation(t *testing.T) {
	root := t.TempDir()
	appStage := filepath.Join(root, ".kankan-shot-cancel")
	output := filepath.Join(appStage, "shot.png")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan string, 1)
	release := make(chan struct{})
	cleaned := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	done := make(chan error, 1)
	go func() {
		done <- captureMPVScreenshot(ctx, output, func(parts ...string) int32 {
			started <- parts[1]
			<-release
			return -1
		}, func() { close(cleaned) })
	}()

	var stageFile string
	select {
	case stageFile = <-started:
		if stageFile == output || filepath.Dir(filepath.Dir(stageFile)) != root {
			t.Errorf("native command was not staged alongside the app stage: %q", stageFile)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mpv command never started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("capture error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("capture waited for the native command after cancellation")
	}
	if err := os.RemoveAll(appStage); err != nil {
		t.Fatalf("removing the app stage while mpv is blocked: %v", err)
	}
	select {
	case <-cleaned:
		t.Fatal("screenshot worker was released while native command still owned the stage")
	default:
	}
	unblock()
	select {
	case <-cleaned:
		if _, err := os.Stat(filepath.Dir(stageFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("worker completed before deleting its stage: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("screenshot worker did not finish cleanup")
	}
}

func TestCaptureMPVScreenshotNeverPublishesFrameWrittenAfterCancellation(t *testing.T) {
	output := filepath.Join(t.TempDir(), "shot.png")
	stage := t.TempDir()
	pixels := mpvScreenshotTestPNG(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := runMPVScreenshot(ctx, stage, output, func(parts ...string) int32 {
		cancel()
		if err := os.WriteFile(parts[1], pixels, 0o600); err != nil {
			t.Error(err)
			return -1
		}
		return 0
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("capture error = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled capture published a late frame: %v", err)
	}
}
