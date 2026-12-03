//go:build unix

package winproc

import (
	"bytes"
	"errors"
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

func TestOwnedWaitDrainsPipesWithoutExitObservation(t *testing.T) {
	originalObserver := waitForGroupLeaderExitFn
	t.Cleanup(func() { waitForGroupLeaderExitFn = originalObserver })
	waitForGroupLeaderExitFn = func(int) bool { return false }

	for _, tc := range []struct {
		name   string
		delay  time.Duration
		shared bool
	}{
		{"100ms", 100 * time.Millisecond, false},
		{"no WaitDelay", 0, false},
		{"shared output and inherited stdin", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "descendant.pid")
			script := `sleep 4 & echo $! > "$1"; echo done`
			want := "done\n"
			if tc.shared {
				script = `exec 3<&0; sleep 4 <&3 & echo $! > "$1"; echo done; echo stderr >&2`
				want += "stderr\n"
			}
			cmd := exec.Command("/bin/sh", "-c", script, "sh", pidFile)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.WaitDelay = tc.delay
			var output bytes.Buffer
			cmd.Stdout = &output
			if tc.shared {
				cmd.Stdin = strings.NewReader(strings.Repeat("input\n", 64*1024))
				cmd.Stderr = &output
			}

			_, wait, err := StartInOwnedProcessGroup(cmd, nil)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- wait(nil) }()
			select {
			case err = <-done:
			case <-time.After(2 * time.Second):
				// Let the bounded sleep exit so cleanup cannot race with reaping.
				<-done
				t.Error("wait blocked on a pipe inherited by the descendant")
			}
			if err != nil {
				t.Errorf("wait = %v, want a clean exit (ErrWaitDelay=%v)", err, errors.Is(err, exec.ErrWaitDelay))
			}
			if got := output.String(); got != want {
				t.Errorf("output = %q, want %q", got, want)
			}
			rawPID, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			descendant, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for processRunning(t, descendant) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if processRunning(t, descendant) {
				_ = syscall.Kill(descendant, syscall.SIGKILL)
				t.Errorf("descendant %d survived wait", descendant)
			}
		})
	}
}

func TestOwnedWaitDoesNotSignalAfterOwnerReap(t *testing.T) {
	originalKill := killProcessGroupFn
	originalObserver := waitForGroupLeaderExitFn
	originalStart := startGroupOwnerFn
	t.Cleanup(func() {
		killProcessGroupFn = originalKill
		waitForGroupLeaderExitFn = originalObserver
		startGroupOwnerFn = originalStart
	})
	var owner *exec.Cmd
	startGroupOwnerFn = func() (*exec.Cmd, *os.File, error) {
		var pipe *os.File
		var err error
		owner, pipe, err = originalStart()
		return owner, pipe, err
	}
	waitForGroupLeaderExitFn = func(int) bool { return false }
	var signals, reapedSignals, callbacks int
	killProcessGroupFn = func(pgid int) error {
		signals++
		if owner.ProcessState != nil {
			reapedSignals++
			return nil
		}
		return originalKill(pgid)
	}

	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	_, wait, err := StartInOwnedProcessGroup(cmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	beforeReap := func() { callbacks++ }
	if err := wait(beforeReap); err != nil {
		t.Fatal(err)
	}
	if signals != 1 || callbacks != 1 || owner.ProcessState == nil {
		t.Fatalf("first wait: signals=%d callbacks=%d owner state=%v", signals, callbacks, owner.ProcessState)
	}
	_ = wait(beforeReap)
	if reapedSignals != 0 || callbacks != 1 {
		t.Fatalf("duplicate wait: post-reap signals=%d callbacks=%d, want 0 and 1", reapedSignals, callbacks)
	}
}

func TestStartInProcessGroupOwnsDefaultAttributes(t *testing.T) {
	for _, tc := range []struct {
		name string
		attr *syscall.SysProcAttr
	}{
		{"nil", nil},
		{"zero value", &syscall.SysProcAttr{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("/bin/sh", "-c", "exec sleep 30")
			cmd.SysProcAttr = tc.attr
			var beforeStartPGID int
			pgid, wait, err := StartInProcessGroup(cmd, func(pgid int) {
				beforeStartPGID = pgid
				if cmd.Process != nil {
					t.Error("beforeStart ran after the helper started")
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = cmd.Process.Kill()
				if wait != nil {
					_ = wait(nil)
				} else {
					_ = cmd.Wait()
				}
			}()
			actual, err := unix.Getpgid(cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			if wait == nil || pgid <= 0 || pgid == cmd.Process.Pid || pgid != beforeStartPGID || pgid != actual {
				t.Errorf("PGID=%d actual=%d helper=%d callback=%d wait available=%v", pgid, actual, cmd.Process.Pid, beforeStartPGID, wait != nil)
			}
		})
	}
}

func TestStartInProcessGroupRejectsIncompatibleAttributes(t *testing.T) {
	for _, tc := range []struct {
		name string
		attr syscall.SysProcAttr
	}{
		{"Pgid", syscall.SysProcAttr{Pgid: syscall.Getpgrp()}},
		{"Setsid", syscall.SysProcAttr{Setsid: true}},
		{"Foreground", syscall.SysProcAttr{Foreground: true, Setpgid: true}},
		{"Setctty", syscall.SysProcAttr{Setctty: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("/bin/sh", "-c", "exit 0")
			cmd.SysProcAttr = &tc.attr
			pgid, wait, err := StartInProcessGroup(cmd, func(int) { t.Error("beforeStart ran for incompatible attributes") })
			if cmd.Process != nil {
				if wait != nil {
					_ = wait(nil)
				} else {
					_ = cmd.Wait()
				}
				t.Error("started helper with incompatible attributes")
			}
			if err == nil || !strings.Contains(err.Error(), tc.name) || pgid != 0 || wait != nil {
				t.Errorf("PGID=%d wait available=%v error=%v, want an error naming %s before start", pgid, wait != nil, err, tc.name)
			}
		})
	}
}
