package preview

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReview4StartupRejectsLiveSymlinks(t *testing.T) {
	for _, marked := range []bool{true, false} {
		name := "unmarked"
		if marked {
			name = "marked"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			key := "station"
			live := filepath.Join(dir, thumbDiskName(key))
			raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
			target := filepath.Join(t.TempDir(), "outside.jpg")
			if err := os.WriteFile(target, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, live); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if f, err := openPreviewFileNoFollow(live); err == nil {
				_ = f.Close()
				t.Error("no-follow open opened the live symlink")
			}
			if marked {
				if err := os.WriteFile(thumbRejectedName(live), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m := NewManager(dir, "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.WaitDiskIndexReady()
			if img, ok := m.GetThumbnail(key); ok || img != nil {
				t.Error("GetThumbnail decoded the symlink target")
			}
			m.mu.Lock()
			_, indexed := m.diskKeys[filepath.Base(live)]
			_, rejected := m.diskRejected[filepath.Base(live)]
			// Make the index inconclusive to exercise the direct disk read.
			m.diskKeysReady.Store(false)
			m.mu.Unlock()
			if indexed || rejected != marked {
				t.Errorf("symlink indexed=%t, tombstoned=%t, marker=%t", indexed, rejected, marked)
			}
			if img, ok := m.GetThumbnail(key); ok || img != nil {
				t.Error("lookup with an inconclusive index decoded the symlink target")
			}
			if img, _ := m.loadDiskThumbIfGen(key, m.gen); img != nil {
				t.Error("warmup decoded the symlink target")
			}
		})
	}
}

func TestReview4QuotaPreservesBackupWhenLiveWasRemoved(t *testing.T) {
	m := NewManager(t.TempDir(), "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	old := seedIndexedThumbnail(t, m, "old")
	live := m.diskPath("old")
	backup := thumbBackupName(live)
	if err := os.WriteFile(backup, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	m.maxDiskFiles = 1
	temp := filepath.Join(m.cacheDir, ".tmp-new.jpg")
	if err := os.WriteFile(temp, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if path, ok := m.commitDiskThumbIfGen("new", image.NewRGBA(image.Rect(0, 0, 2, 2)), temp, 2, 2, m.gen); !ok || path == "" {
		t.Fatalf("new commit = %q, %t", path, ok)
	}
	if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, old) {
		t.Fatalf("quota eviction lost backup: %d bytes, %v", len(got), err)
	}
}

func TestReview4WarmupMissAfterStartupProceedsToCapture(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	const key = "station"
	live := filepath.Join(dir, thumbDiskName(key))
	if err := os.WriteFile(live, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(thumbPendingName(live), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	m := newManagerWithHooks(dir, review4CaptureShim(t), 1, 5*time.Second, func() { <-release }, nil)
	t.Cleanup(m.CancelAll)
	results := make(chan ThumbnailResult, 1)
	m.RequestThumbnail(t.Context(), ThumbnailRequest{Key: key, StreamURL: "https://example.test/stream"}, func(r ThumbnailResult) {
		results <- r
	})
	close(release)
	waitReview4(t, m)
	select {
	case r := <-results:
		if r.Err != nil || r.Image == nil || r.Path != live {
			t.Fatalf("capture after recovery = %+v", r)
		}
	default:
		t.Fatal("request drained without capturing or delivering a result")
	}
}

func TestReview4ForcedCaptureFallsBackWhileRecoveryPending(t *testing.T) {
	dir := t.TempDir()
	notDir := filepath.Join(dir, "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	m := newManagerWithHooks(notDir, review4CaptureShim(t), 1, 5*time.Second, func() { <-release }, nil)
	t.Cleanup(m.CancelAll)
	results := make(chan ThumbnailResult, 1)
	m.RequestThumbnail(t.Context(), ThumbnailRequest{Key: "station", StreamURL: "https://example.test/stream", Force: true}, func(r ThumbnailResult) {
		results <- r
	})
	// Give the capture a chance to reach staging while startup is still blocked.
	m.mu.Lock()
	active := m.activeCount
	m.mu.Unlock()
	if active != 1 {
		close(release)
		t.Fatalf("active captures = %d, want one", active)
	}
	select {
	case r := <-results:
		close(release)
		waitReview4(t, m)
		t.Fatalf("capture returned before recovery resolved: %+v", r)
	case <-time.After(100 * time.Millisecond):
		close(release)
	}
	waitReview4(t, m)
	select {
	case r := <-results:
		if r.Err != nil || r.Image == nil || r.Path != "" {
			t.Fatalf("forced memory-only capture = %+v", r)
		}
	default:
		t.Fatal("forced capture did not deliver a result")
	}
}

func waitReview4(t *testing.T, m *Manager) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := m.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func review4CaptureShim(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.jpg"), makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KANKAN_PREVIEW_TEST_DIR", dir)
	return fakePreviewFFmpeg(t, "capture")
}

func TestReview4PublicationRequiresDurabilityBarriers(t *testing.T) {
	for _, step := range []string{"sync-staged", "sync-checkpoint", "sync-publish", "sync-unmark"} {
		t.Run(step, func(t *testing.T) {
			setTestDirectorySyncSupport(t, true)
			dir := t.TempDir()
			m := NewManager(dir, "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.WaitDiskIndexReady()

			const key = "station"
			old := seedIndexedThumbnail(t, m, key)
			live := m.diskPath(key)
			backup := thumbBackupName(live)
			// Keep a backup at the staged-file failure point, which occurs
			// before the current live file is moved out of the way.
			if step == "sync-staged" {
				if err := os.WriteFile(backup, old, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stage := filepath.Join(dir, ".tmp-capture.jpg")
			fresh := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
			if err := os.WriteFile(stage, fresh, 0o600); err != nil {
				t.Fatal(err)
			}

			injected := false
			m.testDiskPublishOp = func(op, _, _ string) error {
				if op == step {
					injected = true
					return syscall.EIO
				}
				return nil
			}
			img := image.NewRGBA(image.Rect(0, 0, 3, 3))
			path, ok := m.commitDiskThumbIfGen(key, img, stage, 3, 3, m.gen)
			m.testDiskPublishOp = nil
			if !injected || !ok || path != "" {
				t.Fatalf("injected=%t, commit=%q, %t; want memory-only success", injected, path, ok)
			}
			if got, ok := m.GetMemoryThumbnail(key); !ok || got != img {
				t.Fatal("successful capture did not publish to memory")
			}
			if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, old) {
				t.Fatalf("durability error lost the previous backup: %d bytes, %v", len(got), err)
			}

			restarted := NewManager(dir, "", 1, time.Second)
			t.Cleanup(restarted.CancelAll)
			restarted.WaitDiskIndexReady()
			if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, old) {
				t.Fatalf("restart left the wrong live frame: %d bytes, %v", len(got), err)
			}
		})
	}
}

func TestReview4CheckpointFailurePreservesBackupWhenMarkerCleanupFails(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	const key = "station"
	old := seedIndexedThumbnail(t, m, key)
	live := m.diskPath(key)
	pending, backup := thumbPendingName(live), thumbBackupName(live)
	stage := filepath.Join(dir, ".tmp-capture.jpg")
	if err := os.WriteFile(stage, old, 0o600); err != nil {
		t.Fatal(err)
	}
	m.testDiskPublishOp = func(op, _, _ string) error {
		switch op {
		case "sync-marker":
			return syscall.EIO
		case "checkpoint-cleanup":
			return os.ErrPermission
		}
		return nil
	}
	if path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 2, 2)), stage, 2, 2, m.gen); !ok || path != "" {
		t.Fatalf("failed checkpoint commit = %q, %t; want memory-only success", path, ok)
	}
	if _, err := os.Lstat(pending); err != nil {
		t.Fatalf("test did not leave a marker behind: %v", err)
	}
	for _, p := range []string{live, backup} {
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, old) {
			t.Fatalf("%s lost previous frame: %d bytes, %v", filepath.Base(p), len(got), err)
		}
	}

	restarted := NewManager(dir, "", 1, time.Second)
	t.Cleanup(restarted.CancelAll)
	restarted.WaitDiskIndexReady()
	if got, ok := restarted.GetThumbnail(key); !ok || got.Bounds().Dx() != 2 {
		t.Fatalf("restart lost the restored frame: %v, %t", got, ok)
	}
}

func TestReview4InterruptedExclusiveRestoreKeepsBackupForRestart(t *testing.T) {
	dir := t.TempDir()
	if supported, err := syncDirectory(dir); err != nil {
		t.Fatal(err)
	} else if !supported {
		t.Skip("exclusive-copy restore requires a directory flush for its checkpoint")
	}
	const key = "station"
	live := filepath.Join(dir, thumbDiskName(key))
	backup, pending := thumbBackupName(live), thumbPendingName(live)
	old := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	if err := os.WriteFile(backup, old, 0o600); err != nil {
		t.Fatal(err)
	}
	aged := time.Now().Add(-2 * staleTempFileAge)
	if err := os.Chtimes(backup, aged, aged); err != nil {
		t.Fatal(err)
	}
	m := NewManager("", "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.cacheDir = dir
	m.testRestoreNoClobber = func(stage, dst string, prepare func() error, checkpoint func(os.FileInfo) error) error {
		if got, err := os.ReadFile(stage); err != nil || stage == backup || !bytes.Equal(got, old) {
			t.Fatalf("restore did not stage a separate copy: %d bytes, %v", len(got), err)
		}
		if err := prepare(); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := checkpoint(info); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_, err = f.Write(old[:len(old)/2])
		if err := errors.Join(err, f.Close()); err != nil {
			t.Fatal(err)
		}
		return syscall.EIO // Simulate termination before exclusive copy completed.
	}
	m.diskMu.Lock()
	ok := m.recoverThumbTransactions()
	m.diskMu.Unlock()
	if !ok {
		t.Fatal("recovery could not inspect the cache")
	}
	if _, err := os.Lstat(pending); err != nil {
		t.Fatalf("partial copy was not marked: %v", err)
	}
	sweepStaleTempFilesOlderThan(dir, staleTempFileAge)
	if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, old) {
		t.Fatalf("sweep removed intact backup: %d bytes, %v", len(got), err)
	}
	if got, ok := m.GetThumbnail(key); ok || got != nil {
		t.Fatal("partial restore was readable")
	}

	restarted := NewManager(dir, "", 1, time.Second)
	t.Cleanup(restarted.CancelAll)
	restarted.WaitDiskIndexReady()
	if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, old) {
		t.Fatalf("restart did not retry the interrupted restore: %d bytes, %v", len(got), err)
	}
}

func assertReview4RestoredBackup(t *testing.T, path string, want []byte) {
	t.Helper()
	supported, err := syncDirectoryFn(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if supported && !os.IsNotExist(err) {
		t.Fatalf("backup survived a durable restore: %v", err)
	}
	if !supported && (err != nil || !bytes.Equal(got, want)) {
		t.Fatalf("restore without directory sync lost the backup: %d bytes, %v", len(got), err)
	}
}
