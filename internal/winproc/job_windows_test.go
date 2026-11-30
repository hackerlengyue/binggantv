package winproc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestSystemToolPath(t *testing.T) {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := SystemToolPath("taskkill.exe"), filepath.Join(systemDir, "taskkill.exe"); got != want {
		t.Fatalf("SystemToolPath = %q, want %q", got, want)
	}
	if got := SystemToolPath(`..\taskkill.exe`); got != "" {
		t.Fatalf("SystemToolPath accepted a relative path: %q", got)
	}
}

func TestKillOnCloseJobKillsDescendantAfterParentExit(t *testing.T) {
	const role = "KANKAN_TEST_JOB_ROLE"
	const selector = "-test.run=^TestKillOnCloseJobKillsDescendantAfterParentExit$"
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	switch os.Getenv(role) {
	case "parent":
		child := exec.Command(exe, selector)
		child.Env = append(os.Environ(), role+"=child")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, child.Process.Pid)
		_ = child.Process.Release()
		os.Exit(0)
	case "child":
		time.Sleep(time.Minute)
		os.Exit(0)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, selector)
	cmd.Env = append(os.Environ(), role+"=parent")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	release, err := StartInKillOnCloseJob(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		release()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	}()

	var pid uint32
	if _, err := fmt.Fscan(stdout, &pid); err != nil {
		t.Fatalf("read descendant PID: %v", err)
	}
	descendant, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(descendant)
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if status, err := windows.WaitForSingleObject(descendant, 0); err != nil || status != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("descendant before job close: wait status %d, error %v", status, err)
	}
	release()
	if status, err := windows.WaitForSingleObject(descendant, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("descendant after job close: wait status %d, error %v", status, err)
	}
}
