package mpvbackend

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// captureMPVScreenshot executes mpv's screenshot-to-file command in
// "subtitles" mode first and falls back to "video" mode when subtitle
// compositing fails or writes an empty file. Keeping the command runner
// injectable lets unit tests verify every branch on every OS, including macOS.
func captureMPVScreenshot(ctx context.Context, outputPath string, runCmd func(parts ...string) int32) error {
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
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("mpv screenshot: create directory: %w", err)
	}

	_, statBeforeErr := os.Lstat(outPath)
	existedBefore := statBeforeErr == nil

	tryMode := func(mode string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rc := runCmd("screenshot-to-file", outPath, mode)
		if rc < 0 {
			cleanupEmptyScreenshotArtifact(outPath, existedBefore)
			return fmt.Errorf("mpv screenshot-to-file (%s) failed (%d)", mode, rc)
		}
		info, err := os.Lstat(outPath)
		if err != nil {
			return fmt.Errorf("mpv screenshot-to-file (%s): output missing", mode)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			cleanupEmptyScreenshotArtifact(outPath, existedBefore)
			return fmt.Errorf("mpv screenshot-to-file (%s): output empty", mode)
		}
		return nil
	}

	err := tryMode("subtitles")
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if fallbackErr := tryMode("video"); fallbackErr == nil {
		return nil
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else {
		return fallbackErr
	}
}

func cleanupEmptyScreenshotArtifact(path string, existedBefore bool) {
	if existedBefore {
		return
	}
	info, err := os.Lstat(path)
	if err == nil && info.Mode().IsRegular() && info.Size() == 0 {
		_ = os.Remove(path)
	}
}
