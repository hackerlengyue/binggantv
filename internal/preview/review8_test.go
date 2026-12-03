package preview

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func review8Write(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReview8ClearWithoutDirectorySync(t *testing.T) {
	setTestDirectorySyncSupport(t, false)
	for _, legacy := range []bool{false, true} {
		name := "ordinary_refresh"
		if legacy {
			name = "legacy_backup_and_marker"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			m := NewManager(dir, "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.WaitDiskIndexReady()
			live := m.diskPath("station")
			old := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
			fresh := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
			for i, raw := range [][]byte{old, fresh} {
				stage := filepath.Join(dir, ".tmp-refresh.jpg")
				review8Write(t, stage, raw)
				img := image.NewRGBA(image.Rect(0, 0, i+2, i+2))
				if path, ok := m.commitDiskThumbIfGen("station", img, stage, i+2, i+2, m.gen); !ok || path != live {
					t.Fatalf("refresh %d = %q, %t", i, path, ok)
				}
			}
			if legacy {
				review8Write(t, thumbBackupName(live), old)
				review8Write(t, thumbPendingName(live), nil)
			} else if _, err := os.Lstat(thumbBackupName(live)); !os.IsNotExist(err) {
				t.Errorf("ordinary refresh retained a backup: %v", err)
			}
			for i := 0; i < 2; i++ {
				if err := m.ClearCache(); err != nil {
					t.Errorf("ClearCache %d: %v", i+1, err)
				}
			}
			for _, path := range []string{live, thumbBackupName(live), thumbPendingName(live)} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Errorf("cache entry survived clear: %s: %v", filepath.Base(path), err)
				}
			}
		})
	}
}

func TestReview8RecoveryWaitsForActivePublication(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	const key = "station"
	seedIndexedThumbnail(t, m, key)
	live := m.diskPath(key)
	fresh := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	stage := filepath.Join(dir, ".tmp-active.jpg")
	review8Write(t, stage, fresh)
	published, release := make(chan struct{}), make(chan struct{})
	m.testAfterThumbPublish = func() {
		close(published)
		<-release
	}
	type result struct {
		path string
		ok   bool
	}
	committed := make(chan result, 1)
	go func() {
		path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 3, 3)), stage, 3, 3, m.gen)
		committed <- result{path, ok}
	}()
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("commit did not reach live rename")
	}
	started := make(chan struct{})
	other := newManagerWithHooks(dir+string(os.PathSeparator)+".", "", 1, time.Second, func() { close(started) }, nil)
	t.Cleanup(other.CancelAll)
	<-started
	select {
	case <-other.diskIndexDone:
		t.Error("second manager completed recovery during active publication")
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	select {
	case r := <-committed:
		if !r.ok || r.path != live {
			t.Errorf("commit = %q, %t", r.path, r.ok)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publication did not release cache lock")
	}
	other.WaitDiskIndexReady()
	if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, fresh) {
		t.Fatalf("second manager rolled back accepted frame: %d bytes, %v", len(got), err)
	}
}

func TestReview8InterruptedCheckpointRestoresDiskWritesWithoutDirectorySync(t *testing.T) {
	setTestDirectorySyncSupport(t, false)
	dir := t.TempDir()
	const key = "station"
	live := filepath.Join(dir, thumbDiskName(key))
	pending := thumbPendingName(live)
	old := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	review8Write(t, thumbBackupName(live), old)
	review8Write(t, pending, nil)

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, old) {
		t.Fatalf("startup did not restore prior frame: %d bytes, %v", len(got), err)
	}
	if _, err := os.Lstat(pending); !os.IsNotExist(err) {
		t.Errorf("restored checkpoint was not retired: %v", err)
	}
	stage := filepath.Join(dir, ".tmp-retry.jpg")
	fresh := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	review8Write(t, stage, fresh)
	if path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 3, 3)), stage, 3, 3, m.gen); !ok || path != live {
		t.Fatalf("post-recovery commit = %q, %t; want disk path", path, ok)
	}
}

func TestReview8EmptyLiveCannotDiscardAgedBackup(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	live := filepath.Join(dir, thumbDiskName("station"))
	backup := thumbBackupName(live)
	old := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	review8Write(t, live, nil)
	review8Write(t, backup, old)
	aged := time.Now().Add(-2 * staleTempFileAge)
	if err := os.Chtimes(backup, aged, aged); err != nil {
		t.Fatal(err)
	}
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	if got, err := os.ReadFile(live); err == nil && bytes.Equal(got, old) {
		return
	}
	if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, old) {
		t.Fatalf("zero-byte live file caused startup to discard the sole usable frame: %d bytes, %v", len(got), err)
	}
}

func TestReview8RecheckpointPreservesRestoreOwner(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	live := filepath.Join(dir, thumbDiskName("station"))
	pending := thumbPendingName(live)
	old := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	winner := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	payload := []byte("restore-owner:0:0\n")
	review8Write(t, live, winner)
	review8Write(t, thumbBackupName(live), old)
	review8Write(t, pending, payload)
	m := NewManager("", "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.cacheDir = dir
	injected := false
	m.testDiskPublishOp = func(op, _, _ string) error {
		if op == "sync-unmark" {
			injected = true
			return syscall.EIO
		}
		return nil
	}
	m.diskMu.Lock()
	ok := m.recoverThumbTransactions()
	m.diskMu.Unlock()
	if !ok || !injected {
		t.Fatalf("recovery = %t, injected = %t", ok, injected)
	}
	if got, err := os.ReadFile(pending); err != nil || !bytes.Equal(got, payload) {
		t.Errorf("recreated checkpoint lost ownership: %q, %v", got, err)
	}
	restarted := NewManager(dir, "", 1, time.Second)
	t.Cleanup(restarted.CancelAll)
	restarted.WaitDiskIndexReady()
	if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, winner) {
		t.Fatalf("restart overwrote the other writer's frame: %d bytes, %v", len(got), err)
	}
}

func TestReview8RecoveryWaitsForOtherProcess(t *testing.T) {
	const env = "KANKAN_PREVIEW_LOCK_TEST_DIR"
	if dir := os.Getenv(env); dir != "" {
		m := newManagerWithHooks(dir, "", 1, time.Second, func() { fmt.Println("starting recovery") }, nil)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()
		if !m.recoveryOK.Load() {
			t.Fatal("child could not recover cache")
		}
		return
	}

	dir := t.TempDir()
	live := filepath.Join(dir, thumbDiskName("station"))
	pending := thumbPendingName(live)
	fresh := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	old := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	unlock, err := lockThumbCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	review8Write(t, live, fresh)
	review8Write(t, thumbBackupName(live), old)
	review8Write(t, pending, nil)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReview8RecoveryWaitsForOtherProcess$")
	cmd.Env = append(os.Environ(), env+"="+dir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited, ready := make(chan struct{}), make(chan bool, 1)
	var childErr error
	go func() {
		scanner := bufio.NewScanner(stdout)
		ready <- scanner.Scan() && scanner.Text() == "starting recovery"
		for scanner.Scan() {
			t.Log(scanner.Text())
		}
		childErr = cmd.Wait()
		close(exited)
	}()
	defer func() {
		cancel()
		<-exited
	}()
	select {
	case started := <-ready:
		if !started {
			t.Fatal("child did not reach startup recovery")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-exited:
		t.Fatalf("child finished startup while parent held the lock: %v", childErr)
	case <-time.After(150 * time.Millisecond):
	}
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	unlock()
	locked = false
	select {
	case <-exited:
		if childErr != nil {
			t.Fatal(childErr)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, fresh) {
		t.Fatalf("child rolled back the parent's accepted frame: %d bytes, %v", len(got), err)
	}
}

func TestReview8CopyIntentRecoversBeforeOwnershipCheckpoint(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	for _, tc := range []struct {
		name  string
		empty bool
	}{
		{name: "interrupted_empty_copy", empty: true},
		{name: "other_writer_won"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			live := filepath.Join(dir, thumbDiskName("station"))
			pending := thumbPendingName(live)
			old := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
			winner := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
			review8Write(t, thumbBackupName(live), old)
			m := NewManager("", "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.cacheDir = dir
			m.testRestoreNoClobber = func(_, dst string, prepare func() error, _ func(os.FileInfo) error) error {
				if err := prepare(); err != nil {
					t.Fatal(err)
				}
				if raw, err := os.ReadFile(pending); err != nil || string(raw) != thumbRestoreCopyIntent {
					t.Fatalf("copy intent = %q, %v", raw, err)
				}
				if _, err := os.Lstat(dst); !os.IsNotExist(err) {
					t.Fatalf("live path appeared before copy intent: %v", err)
				}
				if tc.empty {
					review8Write(t, dst, nil)
				} else {
					review8Write(t, dst, winner)
				}
				return syscall.EIO // Process exits before the identity checkpoint.
			}
			m.diskMu.Lock()
			ok := m.recoverThumbTransactions()
			m.diskMu.Unlock()
			if !ok {
				t.Fatal("recovery could not inspect cache")
			}

			restarted := NewManager(dir, "", 1, time.Second)
			t.Cleanup(restarted.CancelAll)
			restarted.WaitDiskIndexReady()
			want := winner
			if tc.empty {
				want = old
			}
			if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, want) {
				t.Fatalf("restart did not preserve the usable frame: %d bytes, %v", len(got), err)
			}
			if _, err := os.Lstat(pending); !os.IsNotExist(err) {
				t.Fatal("startup did not retire the copy intent")
			}
		})
	}
}
