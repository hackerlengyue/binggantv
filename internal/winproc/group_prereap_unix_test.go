//go:build darwin || linux

package winproc

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunInProcessGroupKillsBeforeWaitReapsLeader(t *testing.T) {
	origWait := waitForGroupLeaderExitFn
	origKill := killProcessGroupFn
	origStart := startGroupOwnerFn
	t.Cleanup(func() {
		waitForGroupLeaderExitFn = origWait
		killProcessGroupFn = origKill
		startGroupOwnerFn = origStart
	})

	var killedPID int
	var processStateAtKill *os.ProcessState
	var cmd *exec.Cmd
	var ownerPID int
	startGroupOwnerFn = func() (*exec.Cmd, *os.File, error) {
		owner, pw, err := origStart()
		if err == nil {
			ownerPID = owner.Process.Pid
		}
		return owner, pw, err
	}
	waitForGroupLeaderExitFn = origWait
	killProcessGroupFn = func(pid int) error {
		killedPID = pid
		processStateAtKill = cmd.ProcessState
		return origKill(pid)
	}

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd = exec.Command("/bin/sh", "-c", `sleep 30 & echo $! > "$1"; echo "done"; exit 0`, "sh", pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out

	start := time.Now()
	if err := RunInProcessGroup(cmd); err != nil {
		t.Fatalf("RunInProcessGroup = %v (output=%q)", err, out.String())
	}
	if strings.TrimSpace(out.String()) != "done" {
		t.Fatalf("stdout = %q, want %q", out.String(), "done")
	}
	// The group is anchored by the unreaped owner, not by the helper itself.
	if ownerPID <= 0 || killedPID != ownerPID {
		t.Fatalf("killedPID = %d, want owner pgid %d", killedPID, ownerPID)
	}
	if killedPID == cmd.Process.Pid {
		t.Fatalf("killedPID = helper pid %d; the group must be anchored by the unreaped owner", cmd.Process.Pid)
	}
	if processStateAtKill != nil {
		t.Fatalf("killProcessGroup ran after cmd.Wait() reaped the process: %v", processStateAtKill)
	}
	if elapsed := time.Since(start); elapsed >= cmd.WaitDelay {
		t.Fatalf("RunInProcessGroup took %v, expected immediate teardown before WaitDelay", elapsed)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read descendant pid: %v", err)
	}
	descPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || descPID <= 0 {
		t.Fatalf("invalid descendant pid %q: %v", rawPID, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for processRunning(t, descPID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processRunning(t, descPID) {
		t.Fatalf("descendant pid %d survived RunInProcessGroup", descPID)
	}
}
