//go:build unix

package winproc

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type supervisorHelperReport struct {
	PGID          int    `json:"pgid"`
	ChildPID      int    `json:"child_pid"`
	DescendantPID int    `json:"descendant_pid"`
	SupervisorPID int    `json:"supervisor_pid"`
	TempDir       string `json:"temp_dir"`
}

// TestSupervisedGroupHelperProcess acts as a disposable parent application for
// the SIGKILL regression tests below. It starts a managed child process (and
// optional background descendant) inside StartInSupervisedProcessGroup,
// detaches cleanup ownership, prints the PIDs as one JSON line, and blocks
// until the test process force-kills it with SIGKILL.
func TestSupervisedGroupHelperProcess(t *testing.T) {
	mode := os.Getenv("KANKAN_WINPROC_SUPERVISOR_HELPER")
	if mode == "" {
		return
	}
	tempDir := os.Getenv("KANKAN_WINPROC_SUPERVISOR_DIR")
	if tempDir == "" {
		t.Fatal("missing KANKAN_WINPROC_SUPERVISOR_DIR")
	}

	origStartSup := startGroupSupervisorFn
	origGrace := supervisorTermGrace
	supervisorTermGrace = 200 * time.Millisecond
	if rawGrace := os.Getenv("KANKAN_WINPROC_SUPERVISOR_GRACE_MS"); rawGrace != "" {
		if ms, err := strconv.Atoi(rawGrace); err == nil && ms > 0 {
			supervisorTermGrace = time.Duration(ms) * time.Millisecond
		}
	}
	var supPID int
	startGroupSupervisorFn = func(cleanupDir string, dirFile *os.File, grace time.Duration) (*groupSupervisor, error) {
		sup, err := origStartSup(cleanupDir, dirFile, grace)
		if err == nil && sup != nil && sup.cmd != nil && sup.cmd.Process != nil {
			supPID = sup.cmd.Process.Pid
		}
		return sup, err
	}
	defer func() {
		startGroupSupervisorFn = origStartSup
		supervisorTermGrace = origGrace
	}()

	var cmd *exec.Cmd
	descPIDFile := filepath.Join(tempDir, "descendant.pid")
	switch mode {
	case "sigterm":
		cmd = exec.Command("/bin/sh", "-c", `sleep 60 & echo $! > "$1"; sleep 60`, "sh", descPIDFile)
	case "ignore-sigterm":
		cmd = exec.Command("/bin/sh", "-c", `trap '' TERM; (trap '' TERM; sleep 60) & echo $! > "$1"; while true; do sleep 1; done`, "sh", descPIDFile)
	case "clean-exit-then-idle":
		cmd = exec.Command("/bin/sh", "-c", `exit 0`)
	case "single-sleep":
		cmd = exec.Command("/bin/sh", "-c", `exec sleep 60`)
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}

	pgid, waitFn, err := StartInSupervisedProcessGroup(cmd, tempDir, nil)
	if err != nil {
		t.Fatalf("StartInSupervisedProcessGroup: %v", err)
	}
	releaseCleanup := DetachProcessGroupCleanup(cmd)
	if releaseCleanup == nil {
		t.Fatal("DetachProcessGroupCleanup returned nil")
	}

	report := supervisorHelperReport{
		PGID:          pgid,
		ChildPID:      cmd.Process.Pid,
		SupervisorPID: supPID,
		TempDir:       tempDir,
	}

	switch mode {
	case "clean-exit-then-idle":
		if err := waitFn(nil); err != nil {
			t.Fatalf("waitFn: %v", err)
		}
	case "single-sleep":
		// No background descendant needed.
	default:
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(descPIDFile); err == nil {
				if parsed, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && parsed > 0 {
					report.DescendantPID = parsed
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		if report.DescendantPID <= 0 {
			t.Fatal("timed out waiting for descendant pid")
		}
	}

	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = os.Stdout.Write(append(raw, '\n'))
	_ = os.Stdout.Sync()

	// Stay alive holding the supervisor lifetime pipe open until SIGKILL.
	// Use time.Sleep (not select{}) so the Go runtime deadlock detector does
	// not terminate the helper process before the parent test sends SIGKILL.
	time.Sleep(time.Hour)
}

func runSupervisorHelper(t *testing.T, mode, tempDir string, extraEnv ...string) (*exec.Cmd, supervisorHelperReport) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(exe, "-test.run=^TestSupervisedGroupHelperProcess$")
	helper.Env = append(os.Environ(),
		"KANKAN_WINPROC_SUPERVISOR_HELPER="+mode,
		"KANKAN_WINPROC_SUPERVISOR_DIR="+tempDir,
	)
	helper.Env = append(helper.Env, extraEnv...)
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	t.Cleanup(func() {
		if helper.Process != nil && helper.ProcessState == nil {
			_ = syscall.Kill(helper.Process.Pid, syscall.SIGKILL)
			_ = helper.Wait()
		}
	})

	lineCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		line, readErr := bufio.NewReader(stdout).ReadString('\n')
		if readErr != nil {
			errCh <- readErr
			return
		}
		lineCh <- line
	}()

	var line string
	select {
	case line = <-lineCh:
	case readErr := <-errCh:
		_ = helper.Wait()
		t.Fatalf("helper exited before reporting PIDs: %v", readErr)
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(helper.Process.Pid, syscall.SIGKILL)
		_ = helper.Wait()
		t.Fatal("timed out waiting for helper report")
	}

	var report supervisorHelperReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &report); err != nil {
		t.Fatalf("decode helper report %q: %v", line, err)
	}
	return helper, report
}

func waitUntilProcessGone(t *testing.T, pid int, timeout time.Duration, label string) {
	t.Helper()
	if pid <= 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	for processRunning(t, pid) && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if processRunning(t, pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("%s (pid %d) survived beyond %v", label, pid, timeout)
	}
}

func waitUntilDirDrained(t *testing.T, dir string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(dir)
		if err == nil && len(entries) == 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	entries, err := os.ReadDir(dir)
	t.Fatalf("private temp dir %q not drained after %v: entries=%d err=%v", dir, timeout, len(entries), err)
}

func TestSupervisedProcessGroupForceKillCleansChildAndTempDir(t *testing.T) {
	for _, mode := range []string{"sigterm", "ignore-sigterm"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			privateDir, err := os.MkdirTemp(root, "kankan-hls-*")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(privateDir, "seg_00000.ts"), []byte("segment"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(privateDir, ".hidden.tmp"), []byte("hidden"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(privateDir, "nested"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(privateDir, "nested", "chunk.ts"), []byte("chunk"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Place an outside victim directory and a symlink inside privateDir
			// pointing to it: cleanup must remove the symlink without touching
			// the outside target.
			victimDir := filepath.Join(root, "outside-victim")
			if err := os.MkdirAll(victimDir, 0o700); err != nil {
				t.Fatal(err)
			}
			victimFile := filepath.Join(victimDir, "keep.txt")
			if err := os.WriteFile(victimFile, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victimDir, filepath.Join(privateDir, "escape-link")); err != nil {
				t.Fatal(err)
			}

			helper, report := runSupervisorHelper(t, mode, privateDir)
			if report.ChildPID <= 0 || report.DescendantPID <= 0 || report.SupervisorPID <= 0 {
				t.Fatalf("invalid helper report: %+v", report)
			}
			if !processRunning(t, helper.Process.Pid) {
				t.Fatalf("helper process %d exited before SIGKILL", helper.Process.Pid)
			}
			if !processRunning(t, report.ChildPID) || !processRunning(t, report.DescendantPID) || !processRunning(t, report.PGID) {
				t.Fatalf("managed child/descendant/owner not running before SIGKILL: %+v", report)
			}

			// Simulate a force-quit (SIGKILL) of Cookie TV with no graceful teardown.
			if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
				t.Fatalf("SIGKILL helper: %v", err)
			}
			_ = helper.Wait()

			waitUntilProcessGone(t, report.ChildPID, 3*time.Second, "managed child")
			waitUntilProcessGone(t, report.DescendantPID, 3*time.Second, "managed descendant")
			waitUntilProcessGone(t, report.PGID, 3*time.Second, "group owner")
			waitUntilDirDrained(t, privateDir, 3*time.Second)
			waitUntilProcessGone(t, report.SupervisorPID, 3*time.Second, "supervisor")

			got, err := os.ReadFile(victimFile)
			if err != nil || string(got) != "keep" {
				t.Fatalf("symlink target outside private dir was damaged: data=%q err=%v", got, err)
			}
		})
	}
}

func TestSupervisedProcessGroupForceKillAfterChildCleanExitCleansTempDir(t *testing.T) {
	privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privateDir, "index.m3u8"), []byte("#EXTM3U\n#EXT-X-ENDLIST\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	helper, report := runSupervisorHelper(t, "clean-exit-then-idle", privateDir)
	if report.SupervisorPID <= 0 {
		t.Fatalf("invalid helper report: %+v", report)
	}
	if !processRunning(t, helper.Process.Pid) {
		t.Fatalf("helper process %d exited before SIGKILL", helper.Process.Pid)
	}
	if _, err := os.Stat(privateDir); err != nil {
		t.Fatalf("private temp dir vanished before SIGKILL: %v", err)
	}

	if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL helper: %v", err)
	}
	_ = helper.Wait()

	waitUntilDirDrained(t, privateDir, 3*time.Second)
	waitUntilProcessGone(t, report.SupervisorPID, 3*time.Second, "supervisor")
}

func TestSupervisedProcessGroupGracefulShutdownLeavesNoOrphanSupervisor(t *testing.T) {
	t.Run("inline wait reaps supervisor", func(t *testing.T) {
		origStartSup := startGroupSupervisorFn
		t.Cleanup(func() { startGroupSupervisorFn = origStartSup })

		var captured *groupSupervisor
		startGroupSupervisorFn = func(cleanupDir string, dirFile *os.File, grace time.Duration) (*groupSupervisor, error) {
			sup, err := origStartSup(cleanupDir, dirFile, grace)
			captured = sup
			return sup, err
		}

		privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", "sleep 30")
		_, waitFn, err := StartInSupervisedProcessGroup(cmd, privateDir, nil)
		if err != nil {
			t.Fatalf("StartInSupervisedProcessGroup: %v", err)
		}
		if captured == nil || captured.cmd == nil || captured.cmd.Process == nil {
			t.Fatal("supervisor was not started")
		}
		supPID := captured.cmd.Process.Pid
		childPID := cmd.Process.Pid

		_ = cmd.Process.Kill()
		_ = waitFn(nil)

		waitUntilProcessGone(t, childPID, 2*time.Second, "child")
		waitUntilProcessGone(t, supPID, 2*time.Second, "supervisor")
		if captured.cmd.ProcessState == nil {
			t.Fatal("supervisor process was not reaped during graceful wait")
		}
		if _, err := os.Stat(privateDir); err != nil {
			t.Fatalf("disarmed supervisor removed privateDir on normal exit: %v", err)
		}
	})

	t.Run("detached cleanup disarms and reaps supervisor", func(t *testing.T) {
		origStartSup := startGroupSupervisorFn
		t.Cleanup(func() { startGroupSupervisorFn = origStartSup })

		var captured *groupSupervisor
		startGroupSupervisorFn = func(cleanupDir string, dirFile *os.File, grace time.Duration) (*groupSupervisor, error) {
			sup, err := origStartSup(cleanupDir, dirFile, grace)
			captured = sup
			return sup, err
		}

		privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", "exit 0")
		_, waitFn, err := StartInSupervisedProcessGroup(cmd, privateDir, nil)
		if err != nil {
			t.Fatalf("StartInSupervisedProcessGroup: %v", err)
		}
		release := DetachProcessGroupCleanup(cmd)
		if release == nil {
			t.Fatal("DetachProcessGroupCleanup returned nil")
		}
		supPID := captured.cmd.Process.Pid

		if err := waitFn(nil); err != nil {
			t.Fatalf("waitFn: %v", err)
		}
		if !processRunning(t, supPID) {
			t.Fatal("detached supervisor exited before caller released temp-dir guard")
		}
		if err := os.RemoveAll(privateDir); err != nil {
			t.Fatalf("remove privateDir: %v", err)
		}
		release()
		// Idempotent repeat call.
		release()

		waitUntilProcessGone(t, supPID, 2*time.Second, "detached supervisor")
		if captured.cmd.ProcessState == nil {
			t.Fatal("detached supervisor was not reaped on release")
		}
	})
}

func TestValidateSupervisedCleanupDirRejectsUnsafePaths(t *testing.T) {
	root := t.TempDir()
	validDir, err := os.MkdirTemp(root, "kankan-hls-*")
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := ValidateSupervisedCleanupDir(validDir); err != nil || resolved == "" {
		t.Fatalf("ValidateSupervisedCleanupDir(validDir) = %q, %v; want valid canonical path", resolved, err)
	}
	if resolved, err := ValidateSupervisedCleanupDir(""); err != nil || resolved != "" {
		t.Fatalf("ValidateSupervisedCleanupDir(\"\") = %q, %v; want empty, nil", resolved, err)
	}

	regularFile := filepath.Join(root, "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(root, "kankan-hls-symlink")
	if err := os.Symlink(validDir, symlinkDir); err != nil {
		t.Fatal(err)
	}

	outsideParent := filepath.Dir(os.TempDir())
	for _, tc := range []struct {
		name string
		path string
	}{
		{"filesystem root", "/"},
		{"os.TempDir itself", os.TempDir()},
		{"relative path", "kankan-hls-rel"},
		{"nonexistent", filepath.Join(root, "missing")},
		{"regular file", regularFile},
		{"symlink to dir", symlinkDir},
		{"outside temp dir", outsideParent},
		{"newline", validDir + "\n"},
		{"nul", validDir + "\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ValidateSupervisedCleanupDir(tc.path); err == nil {
				t.Fatalf("ValidateSupervisedCleanupDir(%q) = %q, nil; want error", tc.path, got)
			}
		})
	}
}

func TestStartInSupervisedProcessGroupFailsClosedWithoutSupervisor(t *testing.T) {
	origStartSup := startGroupSupervisorFn
	t.Cleanup(func() { startGroupSupervisorFn = origStartSup })
	startGroupSupervisorFn = func(string, *os.File, time.Duration) (*groupSupervisor, error) {
		return nil, errGroupSupervisorUnavailable
	}

	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if _, _, err := StartInSupervisedProcessGroup(cmd, "", nil); err == nil {
		t.Fatal("StartInSupervisedProcessGroup = nil error without supervisor")
	}
	if cmd.Process != nil {
		t.Fatal("StartInSupervisedProcessGroup started child without supervisor")
	}
}

func TestSupervisedProcessGroupOwnerPinsPGIDAcrossParentForceKill(t *testing.T) {
	t.Run("owner stays live during SIGTERM grace window after parent SIGKILL", func(t *testing.T) {
		privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		helper, report := runSupervisorHelper(t, "ignore-sigterm", privateDir, "KANKAN_WINPROC_SUPERVISOR_GRACE_MS=400")
		if report.PGID <= 0 || report.ChildPID <= 0 || report.DescendantPID <= 0 || report.SupervisorPID <= 0 {
			t.Fatalf("invalid helper report: %+v", report)
		}
		if !processRunning(t, report.PGID) {
			t.Fatalf("group owner pid %d is not running before parent SIGKILL", report.PGID)
		}

		if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
			t.Fatalf("SIGKILL helper: %v", err)
		}
		_ = helper.Wait()

		// Immediately after parent SIGKILL + reap, the supervisor is inside its
		// 400ms SIGTERM grace window and directly parents the owner child,
		// keeping report.PGID kernel-pinned until after SIGKILL.
		time.Sleep(100 * time.Millisecond)
		if !processRunning(t, report.PGID) {
			t.Fatalf("group owner pid %d exited/reaped during SIGTERM grace window after parent SIGKILL", report.PGID)
		}

		waitUntilProcessGone(t, report.ChildPID, 3*time.Second, "managed child")
		waitUntilProcessGone(t, report.DescendantPID, 3*time.Second, "managed descendant")
		waitUntilProcessGone(t, report.PGID, 3*time.Second, "group owner")
		waitUntilDirDrained(t, privateDir, 3*time.Second)
		waitUntilProcessGone(t, report.SupervisorPID, 3*time.Second, "supervisor")
	})

	t.Run("external SIGKILL of owner mid-grace still pins PGID and terminates workers", func(t *testing.T) {
		privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(privateDir, "seg_00000.ts"), []byte("seg"), 0o600); err != nil {
			t.Fatal(err)
		}
		helper, report := runSupervisorHelper(t, "ignore-sigterm", privateDir, "KANKAN_WINPROC_SUPERVISOR_GRACE_MS=400")
		if report.PGID <= 0 || report.ChildPID <= 0 || report.DescendantPID <= 0 || report.SupervisorPID <= 0 {
			t.Fatalf("invalid helper report: %+v", report)
		}
		t.Cleanup(func() {
			if report.ChildPID > 0 {
				_ = syscall.Kill(report.ChildPID, syscall.SIGKILL)
			}
			if report.DescendantPID > 0 {
				_ = syscall.Kill(report.DescendantPID, syscall.SIGKILL)
			}
		})

		if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
			t.Fatalf("SIGKILL helper: %v", err)
		}
		_ = helper.Wait()

		// Kill ONLY the owner mid-grace. Because the supervisor is the owner's
		// direct parent and does not call Wait() until after SIGKILL, ownerPID
		// remains kernel-pinned as an unreaped zombie owned by the supervisor,
		// so the supervisor safely kills all workers and drains privateDir.
		time.Sleep(100 * time.Millisecond)
		if !processRunning(t, report.PGID) {
			t.Fatalf("owner pid %d exited before mid-grace kill", report.PGID)
		}
		if err := syscall.Kill(report.PGID, syscall.SIGKILL); err != nil {
			t.Fatalf("SIGKILL owner pid %d mid-grace: %v", report.PGID, err)
		}
		// While the supervisor is still in its grace window, the externally
		// killed owner must remain an unreaped zombie (still pinning PGID).
		if !ProcessIsAlive(report.PGID) {
			t.Fatalf("owner pid %d was reaped before supervisor finished grace window", report.PGID)
		}

		waitUntilProcessGone(t, report.ChildPID, 3*time.Second, "managed child")
		waitUntilProcessGone(t, report.DescendantPID, 3*time.Second, "managed descendant")
		waitUntilProcessGone(t, report.PGID, 3*time.Second, "group owner")
		waitUntilDirDrained(t, privateDir, 3*time.Second)
		waitUntilProcessGone(t, report.SupervisorPID, 3*time.Second, "supervisor")
	})

	t.Run("SIGSTOPped owner still terminates workers and drains temp dir without hanging", func(t *testing.T) {
		privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(privateDir, "seg_00000.ts"), []byte("seg"), 0o600); err != nil {
			t.Fatal(err)
		}
		helper, report := runSupervisorHelper(t, "ignore-sigterm", privateDir, "KANKAN_WINPROC_SUPERVISOR_GRACE_MS=200")
		if report.PGID <= 0 || report.ChildPID <= 0 || report.DescendantPID <= 0 || report.SupervisorPID <= 0 {
			t.Fatalf("invalid helper report: %+v", report)
		}
		t.Cleanup(func() {
			if report.PGID > 0 {
				_ = syscall.Kill(report.PGID, syscall.SIGCONT)
				_ = syscall.Kill(report.PGID, syscall.SIGKILL)
			}
			if report.ChildPID > 0 {
				_ = syscall.Kill(report.ChildPID, syscall.SIGKILL)
			}
			if report.DescendantPID > 0 {
				_ = syscall.Kill(report.DescendantPID, syscall.SIGKILL)
			}
		})

		// SIGSTOP the owner BEFORE parent SIGKILL. Because the supervisor (not
		// the helper) is the owner's parent, killing the helper does NOT orphan
		// the owner's process group, so the owner stays genuinely stopped (T).
		if err := syscall.Kill(report.PGID, syscall.SIGSTOP); err != nil {
			t.Fatalf("SIGSTOP owner pid %d: %v", report.PGID, err)
		}
		out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(report.PGID)).Output()
		if err != nil {
			t.Fatalf("inspect stopped owner pid %d: %v", report.PGID, err)
		}
		if state := strings.TrimSpace(string(out)); !strings.HasPrefix(state, "T") {
			t.Fatalf("expected owner pid %d to be stopped (T) before parent SIGKILL, got stat=%q", report.PGID, state)
		}

		if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
			t.Fatalf("SIGKILL helper: %v", err)
		}
		_ = helper.Wait()

		// The pure-Go supervisor directly signals -ownerPID (SIGTERM -> grace
		// -> SIGKILL), killing EVERY surviving worker AND the SIGSTOPped owner,
		// reaping the owner, draining privateDir, and exiting cleanly.
		waitUntilProcessGone(t, report.ChildPID, 3*time.Second, "managed child")
		waitUntilProcessGone(t, report.DescendantPID, 3*time.Second, "managed descendant")
		waitUntilProcessGone(t, report.PGID, 3*time.Second, "SIGSTOPped group owner")
		waitUntilDirDrained(t, privateDir, 3*time.Second)
		waitUntilProcessGone(t, report.SupervisorPID, 3*time.Second, "supervisor")
	})
}

func TestSupervisedProcessGroupAncestorSymlinkSwapProtectsReplacementDir(t *testing.T) {
	for _, tc := range []struct {
		name              string
		replaceParentLink bool
		victimSentinel    bool
	}{
		{name: "ancestor symlink to non-empty replacement dir", replaceParentLink: true, victimSentinel: true},
		{name: "ancestor symlink to empty replacement dir", replaceParentLink: true, victimSentinel: false},
		{name: "direct replacement directory at same path", replaceParentLink: false, victimSentinel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mutableParent := filepath.Join(root, "mutable-parent")
			privateDir := filepath.Join(mutableParent, "kankan-hls-orig")
			if err := os.MkdirAll(privateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			origSeg := filepath.Join(privateDir, "seg_00000.ts")
			if err := os.WriteFile(origSeg, []byte("segment"), 0o600); err != nil {
				t.Fatal(err)
			}

			helper, report := runSupervisorHelper(t, "single-sleep", privateDir)
			if report.ChildPID <= 0 || report.SupervisorPID <= 0 {
				t.Fatalf("invalid helper report: %+v", report)
			}

			var movedOrigDir string
			var victimDir string
			var victimFile string
			if tc.replaceParentLink {
				victimRoot := filepath.Join(root, "victim-root")
				victimDir = filepath.Join(victimRoot, "kankan-hls-orig")
				if err := os.MkdirAll(victimDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if tc.victimSentinel {
					victimFile = filepath.Join(victimDir, "keep.txt")
					if err := os.WriteFile(victimFile, []byte("keep"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				movedParent := filepath.Join(root, "mutable-parent-moved")
				if err := os.Rename(mutableParent, movedParent); err != nil {
					t.Fatalf("rename mutableParent: %v", err)
				}
				if err := os.Symlink(victimRoot, mutableParent); err != nil {
					t.Fatalf("symlink mutableParent -> victimRoot: %v", err)
				}
				movedOrigDir = filepath.Join(movedParent, "kankan-hls-orig")
			} else {
				movedDir := filepath.Join(mutableParent, "kankan-hls-moved")
				if err := os.Rename(privateDir, movedDir); err != nil {
					t.Fatalf("rename privateDir: %v", err)
				}
				victimDir = privateDir
				if err := os.MkdirAll(victimDir, 0o700); err != nil {
					t.Fatalf("mkdir replacement dir: %v", err)
				}
				victimFile = filepath.Join(victimDir, "keep.txt")
				if err := os.WriteFile(victimFile, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
				movedOrigDir = movedDir
			}

			if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
				t.Fatalf("SIGKILL helper: %v", err)
			}
			_ = helper.Wait()

			waitUntilProcessGone(t, report.ChildPID, 3*time.Second, "managed child")
			waitUntilProcessGone(t, report.PGID, 3*time.Second, "group owner")
			waitUntilProcessGone(t, report.SupervisorPID, 3*time.Second, "supervisor")

			// Original pinned directory must be completely drained while leaving
			// the empty directory shell without pathname re-resolution.
			entries, err := os.ReadDir(movedOrigDir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("original pinned dir %q was not drained: entries=%d err=%v", movedOrigDir, len(entries), err)
			}
			// Replacement / victim directory must remain 100% untouched.
			info, err := os.Lstat(victimDir)
			if err != nil || !info.IsDir() {
				t.Fatalf("innocent target directory %q was damaged/deleted: info=%v err=%v", victimDir, info, err)
			}
			if victimFile != "" {
				got, err := os.ReadFile(victimFile)
				if err != nil || string(got) != "keep" {
					t.Fatalf("innocent target file %q was damaged: data=%q err=%v", victimFile, got, err)
				}
			}
		})
	}
}

func TestValidateSupervisedCleanupDirSupportsRelativeTMPDIR(t *testing.T) {
	base := t.TempDir()
	relTmp := filepath.Join(base, "rel-tmp")
	if err := os.MkdirAll(relTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(base)
	t.Setenv("TMPDIR", "./rel-tmp")

	absDir, err := os.MkdirTemp(relTmp, "kankan-hls-*")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := ValidateSupervisedCleanupDir(absDir)
	if err != nil || resolved == "" {
		t.Fatalf("ValidateSupervisedCleanupDir(%q) with relative TMPDIR = %q, %v; want valid path", absDir, resolved, err)
	}
	if !filepath.IsAbs(resolved) {
		t.Fatalf("ValidateSupervisedCleanupDir returned non-absolute path %q", resolved)
	}
	// A relative dir argument itself must still be rejected.
	if got, err := ValidateSupervisedCleanupDir(filepath.Join("./rel-tmp", filepath.Base(absDir))); err == nil {
		t.Fatalf("ValidateSupervisedCleanupDir(relative dir) = %q, nil; want error", got)
	}
}

func TestSupervisedProcessGroupDeletedAndRecreatedDirUntouched(t *testing.T) {
	root := t.TempDir()
	privateDir := filepath.Join(root, "kankan-hls-recreated")
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	origSeg := filepath.Join(privateDir, "seg_00000.ts")
	if err := os.WriteFile(origSeg, []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}

	helper, report := runSupervisorHelper(t, "single-sleep", privateDir)
	if report.ChildPID <= 0 || report.SupervisorPID <= 0 {
		t.Fatalf("invalid helper report: %+v", report)
	}

	// Delete the original directory completely and recreate a new directory at
	// the exact same pathname (potentially reusing the inode slot) with a
	// sentinel file. Because the supervisor received the original open FD
	// directly and never re-opens by path, the replacement must stay untouched.
	if err := os.Remove(origSeg); err != nil {
		t.Fatalf("remove origSeg: %v", err)
	}
	if err := os.Remove(privateDir); err != nil {
		t.Fatalf("rmdir original privateDir: %v", err)
	}
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		t.Fatalf("recreate privateDir: %v", err)
	}
	sentinel := filepath.Join(privateDir, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Kill(helper.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL helper: %v", err)
	}
	_ = helper.Wait()

	waitUntilProcessGone(t, report.ChildPID, 3*time.Second, "managed child")
	waitUntilProcessGone(t, report.PGID, 3*time.Second, "group owner")
	waitUntilProcessGone(t, report.SupervisorPID, 3*time.Second, "supervisor")

	got, err := os.ReadFile(sentinel)
	if err != nil || string(got) != "keep" {
		t.Fatalf("recreated directory sentinel was damaged: data=%q err=%v", got, err)
	}
}

func TestSupervisorReadyEPIPEStillDrainsDirFD(t *testing.T) {
	privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privateDir, "seg_00000.ts"), []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(privateDir, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privateDir, "nested", "chunk.ts"), []byte("chunk"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, dirFile, err := validateSupervisedCleanupDirFile(privateDir)
	if err != nil {
		t.Fatalf("validateSupervisedCleanupDirFile: %v", err)
	}
	defer dirFile.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmdR, cmdW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		_ = cmdR.Close()
		_ = cmdW.Close()
		t.Fatal(err)
	}
	// Close readyR BEFORE starting the supervisor so its "ready <ownerPID>\n"
	// write hits EPIPE immediately, simulating a parent crash right after
	// spawning the supervisor and before receiving the readiness line.
	_ = readyR.Close()

	supCmd := exec.Command(exe)
	supCmd.Stdin = cmdR
	supCmd.Stdout = readyW
	supCmd.Dir = "/"
	supCmd.ExtraFiles = []*os.File{dirFile}
	supCmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"LC_ALL=C",
		supervisorHelperEnv + "=supervisor",
		supervisorGraceMsEnv + "=100",
		supervisorHasDirFDEnv + "=1",
	}
	supCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := supCmd.Start(); err != nil {
		_ = cmdR.Close()
		_ = cmdW.Close()
		_ = readyW.Close()
		t.Fatalf("start supervisor: %v", err)
	}
	_ = cmdR.Close()
	_ = readyW.Close()
	_ = dirFile.Close()
	// Keep cmdW open until Wait returns so the supervisor specifically hits the
	// ready-write EPIPE branch rather than stdin EOF.
	defer cmdW.Close()

	done := make(chan error, 1)
	go func() { done <- supCmd.Wait() }()
	select {
	case waitErr := <-done:
		if waitErr == nil {
			t.Fatal("expected non-zero exit when ready pipe returned EPIPE")
		}
	case <-time.After(4 * time.Second):
		_ = syscall.Kill(supCmd.Process.Pid, syscall.SIGKILL)
		<-done
		t.Fatal("supervisor hung on ready EPIPE")
	}

	entries, err := os.ReadDir(privateDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("privateDir not drained on ready EPIPE: entries=%d err=%v", len(entries), err)
	}
}

func TestSupervisorOwnerStartFailureDisarmVsCrash(t *testing.T) {
	t.Run("live parent disarm preserves directory", func(t *testing.T) {
		privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(privateDir, "seg_00000.ts")
		if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, dirFile, err := validateSupervisedCleanupDirFile(privateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer dirFile.Close()

		readyR, readyW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer readyR.Close()

		cmdCh := make(chan supervisorCommand, 1)
		// Simulate the live parent observing EOF on readyR and then sending
		// "disarm\n" before waiting.
		go func() {
			_, _ = readSupervisorReadyPID(readyR)
			cmdCh <- supCmdDisarm
			close(cmdCh)
		}()

		code := finishSupervisorAfterOwnerStartError(int(dirFile.Fd()), readyW, cmdCh)
		if code != 1 {
			t.Fatalf("finishSupervisorAfterOwnerStartError = %d, want 1", code)
		}
		got, err := os.ReadFile(sentinel)
		if err != nil || string(got) != "keep" {
			t.Fatalf("live parent disarm should preserve privateDir: data=%q err=%v", got, err)
		}
	})

	t.Run("parent EOF without disarm drains directory even if delayed", func(t *testing.T) {
		privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(privateDir, "seg_00000.ts"), []byte("segment"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(privateDir, "nested"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(privateDir, "nested", "chunk.ts"), []byte("chunk"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, dirFile, err := validateSupervisedCleanupDirFile(privateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer dirFile.Close()

		readyR, readyW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer readyR.Close()

		cmdCh := make(chan supervisorCommand)
		// Close cmdCh after a brief delay (simulating stdin watcher publishing
		// parent crash EOF AFTER ownerRes.err != nil was received).
		go func() {
			time.Sleep(30 * time.Millisecond)
			close(cmdCh)
		}()

		code := finishSupervisorAfterOwnerStartError(int(dirFile.Fd()), readyW, cmdCh)
		if code != 1 {
			t.Fatalf("finishSupervisorAfterOwnerStartError = %d, want 1", code)
		}
		entries, err := os.ReadDir(privateDir)
		if err != nil || len(entries) != 0 {
			t.Fatalf("parent crash EOF without disarm should drain privateDir: entries=%d err=%v", len(entries), err)
		}
	})
}

func TestDrainDirFDPreservesTopLevelRegularHLSMarkerOnly(t *testing.T) {
	t.Run("preserves small regular top-level .kankan-hls.id while draining media and nested markers", func(t *testing.T) {
		privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		markerContent := "kankan-hls-id-v1:0123456789abcdef0123456789abcdef\n"
		if err := os.WriteFile(filepath.Join(privateDir, hlsSessionIDMarkerName), []byte(markerContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(privateDir, "index.m3u8"), []byte("#EXTM3U\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(privateDir, "seg_00000.ts"), []byte("segment"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(privateDir, "nested"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(privateDir, "nested", hlsSessionIDMarkerName), []byte(markerContent), 0o600); err != nil {
			t.Fatal(err)
		}
		_, dirFile, err := validateSupervisedCleanupDirFile(privateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer dirFile.Close()

		drainDirFD(int(dirFile.Fd()))

		entries, err := os.ReadDir(privateDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != hlsSessionIDMarkerName {
			t.Fatalf("expected only %s to remain, got %v", hlsSessionIDMarkerName, entries)
		}
		got, err := os.ReadFile(filepath.Join(privateDir, hlsSessionIDMarkerName))
		if err != nil || string(got) != markerContent {
			t.Fatalf("marker content = %q err=%v, want %q", got, err, markerContent)
		}
	})

	t.Run("unlinks symlink or oversized .kankan-hls.id at top level", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "keep.txt")
		if err := os.WriteFile(outsideFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Case 1: symlink named .kankan-hls.id -> unlinked without touching target.
		dir1, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(dir1, hlsSessionIDMarkerName)); err != nil {
			t.Fatal(err)
		}
		_, f1, err := validateSupervisedCleanupDirFile(dir1)
		if err != nil {
			t.Fatal(err)
		}
		defer f1.Close()
		drainDirFD(int(f1.Fd()))
		if entries, err := os.ReadDir(dir1); err != nil || len(entries) != 0 {
			t.Fatalf("symlink marker should be drained: entries=%v err=%v", entries, err)
		}
		if got, err := os.ReadFile(outsideFile); err != nil || string(got) != "keep" {
			t.Fatalf("symlink target was touched: data=%q err=%v", got, err)
		}

		// Case 2: oversized regular .kankan-hls.id (>256 bytes) -> drained.
		dir2, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir2, hlsSessionIDMarkerName), make([]byte, 1024), 0o600); err != nil {
			t.Fatal(err)
		}
		_, f2, err := validateSupervisedCleanupDirFile(dir2)
		if err != nil {
			t.Fatal(err)
		}
		defer f2.Close()
		drainDirFD(int(f2.Fd()))
		if entries, err := os.ReadDir(dir2); err != nil || len(entries) != 0 {
			t.Fatalf("oversized marker should be drained: entries=%v err=%v", entries, err)
		}
	})
}

func TestDrainDirFDSkipsWithoutHangingWhenFlocked(t *testing.T) {
	privateDir, err := os.MkdirTemp(t.TempDir(), "kankan-hls-*")
	if err != nil {
		t.Fatal(err)
	}
	segPath := filepath.Join(privateDir, "seg_00000.ts")
	if err := os.WriteFile(segPath, []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, dirFile, err := validateSupervisedCleanupDirFile(privateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dirFile.Close()

	// Hold an exclusive OS flock on a separate FD to privateDir.
	lockFile, err := os.Open(privateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lockFile.Close()
		t.Fatalf("flock privateDir: %v", err)
	}
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			_ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN)
			_ = lockFile.Close()
		}
	}
	t.Cleanup(unlock)

	prevTimeout := drainDirFDLockTimeout
	prevPoll := drainDirFDLockPoll
	drainDirFDLockTimeout = 80 * time.Millisecond
	drainDirFDLockPoll = 5 * time.Millisecond
	t.Cleanup(func() {
		drainDirFDLockTimeout = prevTimeout
		drainDirFDLockPoll = prevPoll
	})

	start := time.Now()
	drainDirFD(int(dirFile.Fd()))
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("drainDirFD hung for %v while dir was flocked", elapsed)
	}
	// Must fail closed and leave seg_00000.ts untouched when flock cannot be acquired.
	if got, err := os.ReadFile(segPath); err != nil || string(got) != "segment" {
		t.Fatalf("drainDirFD modified locked directory without holding flock: data=%q err=%v", got, err)
	}

	// Releasing the flock allows drainDirFD to acquire it and drain cleanly.
	unlock()
	drainDirFD(int(dirFile.Fd()))
	if entries, err := os.ReadDir(privateDir); err != nil || len(entries) != 0 {
		t.Fatalf("drainDirFD did not drain after flock release: entries=%v err=%v", entries, err)
	}
}
