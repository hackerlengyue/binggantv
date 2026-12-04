//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package player

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestUnixNamespaceMutationLockRespectsCancelAndTimeout(t *testing.T) {
	tempBase := t.TempDir()
	orphanDir, orphanLock := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})
	nsPath := filepath.Dir(orphanDir)

	prevTimeout := unixNamespaceLockTimeout
	prevPoll := unixNamespaceLockPoll
	unixNamespaceLockTimeout = 80 * time.Millisecond
	unixNamespaceLockPoll = 5 * time.Millisecond
	t.Cleanup(func() {
		unixNamespaceLockTimeout = prevTimeout
		unixNamespaceLockPoll = prevPoll
	})

	// Hold an external OS flock on the namespace directory inode.
	nsFD, err := os.Open(nsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(nsFD.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = nsFD.Close()
		t.Fatalf("flock namespace dir: %v", err)
	}
	unlocked := false
	unlockNS := func() {
		if !unlocked {
			unlocked = true
			_ = syscall.Flock(int(nsFD.Fd()), syscall.LOCK_UN)
			_ = nsFD.Close()
		}
	}
	t.Cleanup(unlockNS)

	// 1. Cancelled context returns promptly during reclaim.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	res := reclaimStaleFFmpegHLSDirsOnce(ctx, tempBase, ffmpegHLSReclaimOptions{})
	if !res.cancelled {
		t.Fatalf("expected cancelled=true while namespace flock is held, got %+v", res)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancelled reclaim took %v, expected prompt return", elapsed)
	}

	// 2. Bounded timeout returns transient error during reclaim instead of hanging.
	start = time.Now()
	res = reclaimStaleFFmpegHLSDirsOnce(context.Background(), tempBase, ffmpegHLSReclaimOptions{})
	if !res.hadIOErr || res.reclaimed != 0 {
		t.Fatalf("expected hadIOErr=true and reclaimed=0 on namespace lock timeout, got %+v", res)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("timed-out reclaim took %v, expected bounded wait", elapsed)
	}

	// 3. createLockedFFmpegHLSSessionDirContext respects cancel and bounded timeout.
	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel2()
	}()
	if h, err := createLockedFFmpegHLSSessionDirContext(ctx2, tempBase); !errors.Is(err, context.Canceled) {
		if h != nil {
			h.CleanupAndClose()
		}
		t.Fatalf("createLockedFFmpegHLSSessionDirContext(cancel) err = %v, want context.Canceled", err)
	}

	if h, err := createLockedFFmpegHLSSessionDirContext(context.Background(), tempBase); !errors.Is(err, errNamespaceLockBusy) {
		if h != nil {
			h.CleanupAndClose()
		}
		t.Fatalf("createLockedFFmpegHLSSessionDirContext(timeout) err = %v, want errNamespaceLockBusy", err)
	}

	// 4. Releasing the OS flock allows both creation and reclamation to succeed immediately!
	unlockNS()
	h, err := createLockedFFmpegHLSSessionDir(tempBase)
	if err != nil {
		t.Fatalf("createLockedFFmpegHLSSessionDir after unlock: %v", err)
	}
	h.CleanupAndClose()

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs after unlock = %d, want 1", reclaimed)
	}
	for _, p := range []string{orphanDir, orphanLock} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s gone after unlock+reclaim, err=%v", p, err)
		}
	}
}

func TestUnixSessionDirFlockSerializesAgainstCrashDrain(t *testing.T) {
	tempBase := t.TempDir()
	orphanDir, orphanLock := createOrphanSessionInNamespace(t, tempBase, map[string][]byte{
		"seg_00000.ts": []byte("stale"),
	})

	// Simulate winproc's crash supervisor holding LOCK_EX on the session dir FD
	// while draining media files.
	dirFD, err := os.Open(orphanDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(dirFD.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = dirFD.Close()
		t.Fatalf("flock session dir: %v", err)
	}

	res := reclaimStaleFFmpegHLSDirsOnce(context.Background(), tempBase, ffmpegHLSReclaimOptions{})
	if !res.hadIOErr || res.reclaimed != 0 {
		_ = syscall.Flock(int(dirFD.Fd()), syscall.LOCK_UN)
		_ = dirFD.Close()
		t.Fatalf("expected retryable hadIOErr=true while crash supervisor holds dir flock, got %+v", res)
	}
	if _, err := os.Stat(orphanDir); err != nil {
		_ = syscall.Flock(int(dirFD.Fd()), syscall.LOCK_UN)
		_ = dirFD.Close()
		t.Fatalf("orphanDir should remain untouched while crash supervisor holds flock: %v", err)
	}

	// Release flock: next reclaim succeeds cleanly!
	_ = syscall.Flock(int(dirFD.Fd()), syscall.LOCK_UN)
	_ = dirFD.Close()

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs after supervisor releases flock = %d, want 1", reclaimed)
	}
	for _, p := range []string{orphanDir, orphanLock} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s gone after flock release, err=%v", p, err)
		}
	}
}
