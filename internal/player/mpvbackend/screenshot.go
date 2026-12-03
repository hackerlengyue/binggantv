package mpvbackend

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"binggantv/internal/player"
)

// captureMPVScreenshot races the synchronous libmpv command against context
// cancellation. The command worker retains its private staging directory
// until libmpv returns, including when the caller has already moved on.
func captureMPVScreenshot(ctx context.Context, outputPath string, runCmd func(parts ...string) int32, done func()) error {
	defer func() {
		if done != nil {
			done()
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	outPath := strings.TrimSpace(outputPath)
	if outPath == "" {
		return errors.New("mpv screenshot: empty output path")
	}
	if runCmd == nil {
		return errors.ErrUnsupported
	}

	dir := filepath.Dir(outPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}
	// The caller can remove its stage while a canceled libmpv command is still writing.
	if strings.HasPrefix(filepath.Base(dir), ".kankan-shot-") {
		dir = filepath.Dir(dir)
	}
	stage, err := os.MkdirTemp(dir, ".kankan-mpv-shot-")
	if err != nil {
		return fmt.Errorf("%w: %w", player.ErrScreenshotDirectory, err)
	}

	result := make(chan error, 1)
	workerDone := done
	done = nil // The stage now belongs to the worker, even if the caller cancels.
	go func() {
		if workerDone != nil {
			defer workerDone()
		}
		err := runMPVScreenshot(ctx, stage, outPath, runCmd)
		_ = os.RemoveAll(stage)
		result <- err
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func runMPVScreenshot(ctx context.Context, stage, outPath string, runCmd func(parts ...string) int32) error {
	for _, mode := range []string{"subtitles", "video"} {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(stage, mode+".png")
		if rc := runCmd("screenshot-to-file", path, mode); rc < 0 {
			continue
		}
		if player.ValidateScreenshotPNGFile(path) == nil {
			return player.PublishScreenshotPNG(ctx, path, outPath)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return player.ErrScreenshotNoFrame
}
