package winproc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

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
	for _, invalid := range []string{`..\taskkill.exe`, "NUL.exe", "bad?.exe", "bad\x00.exe"} {
		if got := SystemToolPath(invalid); got != "" {
			t.Errorf("SystemToolPath(%q) = %q", invalid, got)
		}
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

func TestConfigureMediaCommandWithoutContext(t *testing.T) {
	cmd := exec.Command(SystemToolPath("cmd.exe"), "/d", "/c", "exit 0")
	shared := &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	cmd.SysProcAttr = shared
	ConfigureMediaProcess(cmd, time.Second)
	if cmd.Cancel != nil || shared.HideWindow || shared.CreationFlags != windows.CREATE_NEW_PROCESS_GROUP {
		t.Fatalf("plain command cancellation or shared flags changed: %+v", shared)
	}
	if !cmd.SysProcAttr.HideWindow || cmd.SysProcAttr.CreationFlags != windows.CREATE_NEW_PROCESS_GROUP|windows.CREATE_NO_WINDOW {
		t.Fatalf("unexpected configured process attributes: %+v", cmd.SysProcAttr)
	}
	if err := RunInKillOnCloseJob(cmd); err != nil {
		t.Fatal(err)
	}
}

func TestJobLimitFlagsRetainDescendants(t *testing.T) {
	job, err := createKillOnCloseJob()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(job)
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	var pin runtime.Pinner
	pin.Pin(&info)
	defer pin.Unpin()
	err = windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.BasicLimitInformation.LimitFlags; got&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE == 0 ||
		got&(windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK|windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK) != 0 {
		t.Fatalf("job does not retain descendants: limits %#x", got)
	}
}

func TestRunInJobDrainsInheritedOutput(t *testing.T) {
	const role = "KANKAN_TEST_PIPE_JOB_ROLE"
	const selector = "-test.run=^TestRunInJobDrainsInheritedOutput$"
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	switch os.Getenv(role) {
	case "parent":
		child := exec.Command(exe, selector)
		child.Env = append(os.Environ(), role+"=child")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "root output")
		_ = child.Process.Release()
		os.Exit(0)
	case "child":
		time.Sleep(8 * time.Second)
		os.Exit(0)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, selector)
	cmd.Env = append(os.Environ(), role+"=parent")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	ConfigureMediaProcess(cmd, 500*time.Millisecond)
	if err := RunInKillOnCloseJob(cmd); err != nil || !strings.Contains(output.String(), "root output") {
		t.Fatalf("root output %q, wait error %v", output.String(), err)
	}
}

func TestResumeHelperThreadUsesSuspendedChildHandle(t *testing.T) {
	path := SystemToolPath("cmd.exe")
	application, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	args, err := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{path, "/d", "/c", "exit 37"}))
	if err != nil {
		t.Fatal(err)
	}
	var info windows.ProcessInformation
	startup := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{}))}
	err = windows.CreateProcess(application, args, nil, nil, false, windows.CREATE_SUSPENDED|windows.CREATE_NO_WINDOW, nil, nil, &startup, &info)
	if err != nil {
		t.Fatal(err)
	}
	// Mirror os/exec by closing the primary-thread handle before resuming.
	_ = windows.CloseHandle(info.Thread)
	defer windows.CloseHandle(info.Process)
	defer windows.TerminateProcess(info.Process, 1)
	if err := resumeHelperThread(info.Process); err != nil {
		t.Fatal(err)
	}
	if status, err := windows.WaitForSingleObject(info.Process, 5000); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("resumed child did not exit: wait status %d, error %v", status, err)
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(info.Process, &exitCode); err != nil || exitCode != 37 {
		t.Fatalf("resumed child exit code %d, error %v", exitCode, err)
	}
}

func TestWaitInJobHandlesNilGuards(t *testing.T) {
	released := false
	if err := WaitInJob(nil, func() { released = true }); err == nil || !released {
		t.Fatalf("WaitInJob(nil) = %v, released=%t, want error and release", err, released)
	}
}
