//go:build unix

package player

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"binggantv/internal/winproc"
)

// groupSignal records one cancellation-time signal to an FFmpeg process group.
type groupSignal struct {
	pgid int
	sig  syscall.Signal
}

// reapFFmpegOnFailure returns an idempotent early-failure cleanup. Cancellation
// goes through the same guarded cmd.Cancel callback os/exec uses, and the single
// wait tears the owned group down and reaps the owner, so cleanup never sends a
// raw signal to a PID that may already have been recycled. Once the command has
// been waited for, later cleanup calls do nothing.
func reapFFmpegOnFailure(t *testing.T, cmd *exec.Cmd, release func()) func() {
	t.Helper()
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			if cmd.ProcessState != nil {
				return
			}
			if err := cmd.Cancel(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Logf("cleanup cancel: %v", err)
			}
			_ = waitFFmpegHLSProcess(cmd, release)
		})
	}
	t.Cleanup(cleanup)
	return cleanup
}

// TestFFmpegCancelSignalsOwnedGroupOnlyWhileUnreaped pins the cancellation
// contract: while the helper is running, cmd.Cancel must SIGKILL the owned
// process group (whose leader is the winproc owner, not the direct helper), and
// once the group has been torn down and reaped, a late Cancel must not signal
// any process-group ID — that PID could already belong to a different process.
func TestFFmpegCancelSignalsOwnedGroupOnlyWhileUnreaped(t *testing.T) {
	original := ffmpegSignalProcessGroup
	t.Cleanup(func() { ffmpegSignalProcessGroup = original })

	var mu sync.Mutex
	var signals []groupSignal
	ffmpegSignalProcessGroup = func(pgid int, sig syscall.Signal) error {
		mu.Lock()
		signals = append(signals, groupSignal{pgid: pgid, sig: sig})
		mu.Unlock()
		return syscall.Kill(-pgid, sig)
	}
	recorded := func() []groupSignal {
		mu.Lock()
		defer mu.Unlock()
		return append([]groupSignal(nil), signals...)
	}

	// configureFFmpegProcess installs a Cancel callback, which os/exec only
	// accepts on a command built by exec.CommandContext, exactly like
	// newFFmpegCommand does for the real transmuxer.
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 30")
	configureFFmpegProcess(cmd)
	release, err := startFFmpegHLSProcess(cmd)
	if err != nil {
		t.Fatalf("start FFmpeg group: %v", err)
	}
	helperPID := cmd.Process.Pid
	// Early failures must never leave the helper behind, but cleanup has to use
	// the guarded cancellation path: a raw signal to the helper PID could target
	// a recycled process once the group has been reaped.
	reapFFmpegOnFailure(t, cmd, release)

	entry, ok := ffmpegGroupGuards.Load(cmd)
	if !ok {
		t.Fatal("started command has no process-group guard")
	}
	guard := entry.(*ffmpegGroupGuard)
	guard.mu.Lock()
	ownedPGID := guard.pgid
	guard.mu.Unlock()
	if ownedPGID <= 0 {
		t.Fatal("guard has no owned process-group ID")
	}
	if ownedPGID == helperPID {
		t.Fatalf("group cancellation targets the recyclable helper PID %d instead of the owner-anchored PGID", helperPID)
	}

	if err := cmd.Cancel(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("cancel live helper: %v", err)
	}
	signals = recorded()
	if len(signals) != 1 {
		t.Fatalf("live cancel sent %d group signals, want exactly 1: %+v", len(signals), signals)
	}
	if signals[0].pgid != ownedPGID {
		t.Fatalf("live cancel signaled PGID %d, want owned %d", signals[0].pgid, ownedPGID)
	}
	if signals[0].sig != syscall.SIGKILL {
		t.Fatalf("live cancel sent %v, want SIGKILL", signals[0].sig)
	}

	if err := waitFFmpegHLSProcess(cmd, release); err == nil {
		t.Fatal("killed helper exited without an error")
	}
	if _, stillGuarded := ffmpegGroupGuards.Load(cmd); stillGuarded {
		t.Fatal("guard survived the completed wait")
	}

	// os/exec may call Cancel once more after Wait reaps the command. That must
	// not reach syscall.Kill(-pgid) any more.
	before := len(recorded())
	err = cmd.Cancel()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("post-reap cancel: %v", err)
	}
	if after := recorded(); len(after) != before {
		t.Fatalf("post-reap cancel signaled the process group: %+v", after[before:])
	}
}

// TestFFmpegFailureCleanupUsesGuardedCancel pins the early-failure cleanup: it
// cancels through the guarded callback (the owned group, never the recyclable
// helper PID), performs the single wait, and never signals again afterwards.
func TestFFmpegFailureCleanupUsesGuardedCancel(t *testing.T) {
	original := ffmpegSignalProcessGroup
	t.Cleanup(func() { ffmpegSignalProcessGroup = original })

	var mu sync.Mutex
	var signals []groupSignal
	ffmpegSignalProcessGroup = func(pgid int, sig syscall.Signal) error {
		mu.Lock()
		signals = append(signals, groupSignal{pgid: pgid, sig: sig})
		mu.Unlock()
		return syscall.Kill(-pgid, sig)
	}
	recorded := func() []groupSignal {
		mu.Lock()
		defer mu.Unlock()
		return append([]groupSignal(nil), signals...)
	}

	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 30")
	configureFFmpegProcess(cmd)
	release, err := startFFmpegHLSProcess(cmd)
	if err != nil {
		t.Fatalf("start FFmpeg group: %v", err)
	}
	cleanup := reapFFmpegOnFailure(t, cmd, release)
	helperPID := cmd.Process.Pid
	entry, ok := ffmpegGroupGuards.Load(cmd)
	if !ok {
		t.Fatal("started command has no process-group guard")
	}
	guard := entry.(*ffmpegGroupGuard)
	guard.mu.Lock()
	ownedPGID := guard.pgid
	guard.mu.Unlock()
	if ownedPGID <= 0 || ownedPGID == helperPID {
		t.Fatalf("guard PGID = %d, helper PID = %d; want an owner-anchored group", ownedPGID, helperPID)
	}

	cleanup()
	if cmd.ProcessState == nil {
		t.Fatal("early-failure cleanup did not wait for the helper")
	}
	for _, signal := range recorded() {
		if signal.pgid != ownedPGID {
			t.Fatalf("cleanup signaled PGID %d, want owned %d (helper PID %d)", signal.pgid, ownedPGID, helperPID)
		}
	}
	before := len(recorded())
	cleanup()
	if after := recorded(); len(after) != before {
		t.Fatalf("repeated cleanup signaled again: %+v", after[before:])
	}
}

// TestOwnedProcessGroupPublishesReapBarrierAfterWait pins the wait contract the
// Linux sleep holder relies on for Wave-7 R2-C5: the owned group's wait
// function publishes the caller's reap barrier only after cmd.Wait returned and
// the group was torn down, so a failed exit observation (unreadable /proc,
// seccomp-blocked waitid) can never suppress a timeout kill while the helper
// is still alive.
func TestOwnedProcessGroupPublishesReapBarrierAfterWait(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 0")
	pgid, waitFn, err := winproc.StartInOwnedProcessGroup(cmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pgid <= 0 {
		t.Fatalf("owned group PGID = %d, want a positive owner PID", pgid)
	}
	barriers := 0
	if err := waitFn(func() {
		barriers++
		if cmd.ProcessState == nil {
			t.Error("reap barrier published before cmd.Wait reaped the helper")
		}
	}); err != nil {
		t.Fatalf("owned group wait: %v", err)
	}
	if barriers != 1 {
		t.Fatalf("reap barrier ran %d times, want once", barriers)
	}
}

type ffmpegForceKillReport struct {
	ChildPID int    `json:"child_pid"`
	TempDir  string `json:"temp_dir"`
}

// TestFFmpegHLSForceKillHelper runs as a disposable parent process that starts
// a long-lived FFmpeg-shaped child via startFFmpegHLSProcess with a private
// kankan-hls-* working directory, then blocks until SIGKILL.
func TestFFmpegHLSForceKillHelper(t *testing.T) {
	if os.Getenv("KANKAN_PLAYER_FFMPEG_FORCEKILL_HELPER") != "1" {
		return
	}
	tempDir := os.Getenv("KANKAN_PLAYER_FFMPEG_FORCEKILL_DIR")
	if tempDir == "" {
		t.Fatal("missing KANKAN_PLAYER_FFMPEG_FORCEKILL_DIR")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := newFFmpegCommand(ctx, "/bin/sh", "-c", "sleep 60")
	cmd.Dir = tempDir
	if _, err := startFFmpegHLSProcess(cmd); err != nil {
		t.Fatalf("startFFmpegHLSProcess: %v", err)
	}
	if release := winproc.DetachProcessGroupCleanup(cmd); release == nil {
		t.Fatal("DetachProcessGroupCleanup returned nil for private kankan-hls-* dir")
	}
	raw, err := json.Marshal(ffmpegForceKillReport{
		ChildPID: cmd.Process.Pid,
		TempDir:  tempDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = os.Stdout.Write(append(raw, '\n'))
	_ = os.Stdout.Sync()
	time.Sleep(time.Hour)
}

func playerProcessRunning(t *testing.T, pid int) bool {
	t.Helper()
	if pid <= 0 || !winproc.ProcessIsAlive(pid) {
		return false
	}
	if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		if end := strings.LastIndexByte(string(raw), ')'); end >= 0 && end+2 < len(raw) {
			state := raw[end+2]
			return state != 'Z' && state != 'X'
		}
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		if killErr := syscall.Kill(pid, 0); killErr == nil || errors.Is(killErr, syscall.EPERM) {
			t.Fatalf("ps failed for live pid %d: %v", pid, err)
		}
		return false
	}
	state := strings.TrimSpace(string(out))
	return state != "" && !strings.HasPrefix(state, "Z")
}

// TestFFmpegHLSProcessForceKillCleansChildAndTempDir verifies the end-to-end
// Unix FFmpeg relay contract: if the parent app is SIGKILLed during live
// playback, the lifetime-pipe supervisor kills the FFmpeg process group and
// drains all media files inside the private kankan-hls-* temp directory without
// re-resolving pathnames.
func TestFFmpegHLSProcessForceKillCleansChildAndTempDir(t *testing.T) {
	tempDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tempDir, "index.m3u8"), []byte("#EXTM3U\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tempDir, "seg_00000.ts"), []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(exe, "-test.run=^TestFFmpegHLSForceKillHelper$")
	helper.Env = append(os.Environ(),
		"KANKAN_PLAYER_FFMPEG_FORCEKILL_HELPER=1",
		"KANKAN_PLAYER_FFMPEG_FORCEKILL_DIR="+tempDir,
	)
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	t.Cleanup(func() {
		if helper.Process != nil && helper.ProcessState == nil {
			_ = syscall.Kill(helper.Process.Pid, syscall.SIGKILL)
			_ = helper.Wait()
		}
	})

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = helper.Wait()
		t.Fatalf("read helper report: %v", err)
	}
	var report ffmpegForceKillReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &report); err != nil {
		t.Fatalf("decode helper report %q: %v", line, err)
	}
	if !playerProcessRunning(t, helper.Process.Pid) {
		t.Fatalf("helper process %d exited before SIGKILL", helper.Process.Pid)
	}
	if report.ChildPID <= 0 || !playerProcessRunning(t, report.ChildPID) {
		t.Fatalf("FFmpeg helper child not running before SIGKILL: %+v", report)
	}

	if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL helper: %v", err)
	}
	_ = helper.Wait()

	deadline := time.Now().Add(4 * time.Second)
	for playerProcessRunning(t, report.ChildPID) && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if playerProcessRunning(t, report.ChildPID) {
		_ = syscall.Kill(report.ChildPID, syscall.SIGKILL)
		t.Fatalf("FFmpeg child pid %d survived parent SIGKILL", report.ChildPID)
	}

	for time.Now().Before(deadline) {
		entries, readErr := os.ReadDir(tempDir)
		if readErr == nil && len(entries) == 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	entries, readErr := os.ReadDir(tempDir)
	t.Fatalf("private HLS temp dir %q not drained after parent SIGKILL: entries=%d err=%v", tempDir, len(entries), readErr)
}

// TestFFmpegHLSProcessForceKillPreservesMarkerAndReclaimsDir verifies the
// end-to-end Unix crash-recovery contract: after parent SIGKILL, the winproc
// supervisor drains media files while preserving the regular top-level
// .kankan-hls.id marker, and subsequent startup reclamation verifies the marker
// and cleanly removes both the session directory and its sibling lock file.
func TestFFmpegHLSProcessForceKillPreservesMarkerAndReclaimsDir(t *testing.T) {
	tempBase := t.TempDir()
	sessionDir, err := createLockedFFmpegHLSSessionDir(tempBase)
	if err != nil {
		t.Fatalf("createLockedFFmpegHLSSessionDir: %v", err)
	}
	dirPath := sessionDir.Dir()
	lockPath := sessionDir.LockPath()
	// Simulate sudden process crash releasing the OS lock before next startup.
	sessionDir.CloseLockOnly()

	if err := os.WriteFile(filepath.Join(dirPath, "index.m3u8"), []byte("#EXTM3U\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirPath, "seg_00000.ts"), []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(exe, "-test.run=^TestFFmpegHLSForceKillHelper$")
	helper.Env = append(os.Environ(),
		"KANKAN_PLAYER_FFMPEG_FORCEKILL_HELPER=1",
		"KANKAN_PLAYER_FFMPEG_FORCEKILL_DIR="+dirPath,
	)
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	t.Cleanup(func() {
		if helper.Process != nil && helper.ProcessState == nil {
			_ = syscall.Kill(helper.Process.Pid, syscall.SIGKILL)
			_ = helper.Wait()
		}
	})

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = helper.Wait()
		t.Fatalf("read helper report: %v", err)
	}
	var report ffmpegForceKillReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &report); err != nil {
		t.Fatalf("decode helper report %q: %v", line, err)
	}
	if report.ChildPID <= 0 || !playerProcessRunning(t, report.ChildPID) {
		t.Fatalf("FFmpeg helper child not running before SIGKILL: %+v", report)
	}

	if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL helper: %v", err)
	}
	_ = helper.Wait()

	deadline := time.Now().Add(4 * time.Second)
	for playerProcessRunning(t, report.ChildPID) && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if playerProcessRunning(t, report.ChildPID) {
		_ = syscall.Kill(report.ChildPID, syscall.SIGKILL)
		t.Fatalf("FFmpeg child pid %d survived parent SIGKILL", report.ChildPID)
	}

	drained := false
	for time.Now().Before(deadline) {
		entries, readErr := os.ReadDir(dirPath)
		if readErr == nil && len(entries) == 1 && entries[0].Name() == ffmpegHLSIDFileName {
			drained = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !drained {
		entries, readErr := os.ReadDir(dirPath)
		t.Fatalf("expected only %s to remain after supervisor drain; entries=%v err=%v", ffmpegHLSIDFileName, entries, readErr)
	}

	if reclaimed := ReclaimStaleFFmpegHLSDirs(tempBase); reclaimed != 1 {
		t.Fatalf("ReclaimStaleFFmpegHLSDirs = %d, want 1 for supervisor-drained locked session", reclaimed)
	}
	if _, err := os.Stat(dirPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session dir %s still exists after startup reclaim: %v", dirPath, err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file %s still exists after startup reclaim: %v", lockPath, err)
	}
}

func TestFFmpegHLSPrivateCleanupDirRejectsNonHLSDirs(t *testing.T) {
	if got := ffmpegHLSPrivateCleanupDir(nil); got != "" {
		t.Fatalf("ffmpegHLSPrivateCleanupDir(nil) = %q, want empty", got)
	}
	if got := ffmpegHLSPrivateCleanupDir(&exec.Cmd{Dir: "/tmp/some-user-dir"}); got != "" {
		t.Fatalf("ffmpegHLSPrivateCleanupDir(user dir) = %q, want empty", got)
	}
	hlsDir := filepath.Join(t.TempDir(), "kankan-hls-test123")
	if got := ffmpegHLSPrivateCleanupDir(&exec.Cmd{Dir: hlsDir}); got != filepath.Clean(hlsDir) {
		t.Fatalf("ffmpegHLSPrivateCleanupDir(hls dir) = %q, want %q", got, filepath.Clean(hlsDir))
	}
}

func TestStartFFmpegHLSWithRelativeTMPDIR(t *testing.T) {
	base := t.TempDir()
	relTmp := filepath.Join(base, "rel-tmp")
	if err := os.MkdirAll(relTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	t.Setenv("TMPDIR", "./rel-tmp")

	t.Run("startFFmpegHLSProcess resolves relative kankan-hls dir", func(t *testing.T) {
		dir, err := os.MkdirTemp("", "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		if filepath.IsAbs(dir) {
			t.Fatalf("expected os.MkdirTemp with relative TMPDIR to return a relative path, got %q", dir)
		}
		cmd := newFFmpegCommand(t.Context(), "/bin/sh", "-c", "exit 0")
		cmd.Dir = dir
		release, err := startFFmpegHLSProcess(cmd)
		if err != nil {
			t.Fatalf("startFFmpegHLSProcess with relative TMPDIR failed: %v", err)
		}
		releaseSup := winproc.DetachProcessGroupCleanup(cmd)
		if releaseSup == nil {
			t.Fatal("DetachProcessGroupCleanup returned nil for relative TMPDIR")
		}
		defer releaseSup()
		if err := waitFFmpegHLSProcess(cmd, release); err != nil {
			t.Fatalf("waitFFmpegHLSProcess: %v", err)
		}
	})

	t.Run("startFFmpegHLSAttempt starts FFmpeg with relative TMPDIR", func(t *testing.T) {
		tool, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(base, "ffmpeg-rel-tmpdir-argv.txt")
		t.Setenv("KANKAN_PLAYER_TEST_TOOL_MARKER", marker)

		sess, err := startFFmpegHLSAttempt(
			t.Context(),
			"127.0.0.1:0",
			tool,
			StreamOptions{
				URL:                "srt://stream.example:9000/live",
				FFmpegPath:         tool,
				DisableSystemProxy: true,
				Timeout:            2 * time.Second,
			},
			"srt://stream.example:9000/live",
			false,
			false,
			false,
			false,
		)
		if sess != nil {
			sess.Stop()
		}
		if err == nil {
			t.Fatal("expected fake FFmpeg tool to exit without writing segments")
		}
		if strings.Contains(err.Error(), "cleanup directory") || strings.Contains(err.Error(), "absolute path") {
			t.Fatalf("startFFmpegHLSAttempt rejected relative TMPDIR at supervisor validation: %v", err)
		}
		if _, statErr := os.Stat(marker); statErr != nil {
			t.Fatalf("startFFmpegHLSAttempt did not launch FFmpeg with relative TMPDIR (err=%v, statErr=%v)", err, statErr)
		}
	})
}
