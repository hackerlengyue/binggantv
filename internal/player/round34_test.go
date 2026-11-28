//go:build unix

package player

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRound34ExternalCommandRunnerReapsChild(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "demo-a")
	pidFile := filepath.Join(dir, "demo-b")
	script := "#!/bin/sh\nprintf '%s\\n' \"$$\" > \"$1.tmp\"\nexec /bin/mv \"$1.tmp\" \"$1\"\n"
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := externalCommandRunner(executable, pidFile); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var pid int
	for {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid < 1 {
				t.Fatalf("invalid child PID %q: %v", data, err)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			t.Fatalf("read child PID: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Wait for the runner to reap the child before checking with Wait4, which
	// would itself reap a zombie and could otherwise race with cmd.Wait.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var status syscall.WaitStatus
	if waited, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil); !errors.Is(err, syscall.ECHILD) {
		t.Fatalf("Wait4(%d) = %d, %v, want ECHILD", pid, waited, err)
	}
}
