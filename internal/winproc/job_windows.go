package winproc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// StartInKillOnCloseJob starts cmd suspended and assigns it to a non-inherited
// job before resuming it. The caller must Wait and release the job after use.
func StartInKillOnCloseJob(cmd *exec.Cmd) (func(), error) {
	return startInJob(cmd, true)
}

// StartInOptionalJob also supports hosts that prohibit a nested job. Its
// fallback, used only when a job cannot be created, can signal the process tree
// while the root is still alive; it cannot reap descendants after the root
// exits. Callers that may spawn descendants must use StartInKillOnCloseJob,
// because only a Job Object retains descendant ownership across root exit.
func StartInOptionalJob(cmd *exec.Cmd) (func(), error) {
	return startInJob(cmd, false)
}

// WaitInJob releases the process guard as soon as the root process exits,
// before Wait joins the os/exec pipe copiers (a descendant may still own the
// write end). For a kill-on-close job the release terminates every surviving
// descendant. An optional-job fallback release can only signal the tree while
// the root is alive; once the root has exited it is a documented no-op, so
// callers that need post-exit descendant cleanup must start the command with
// StartInKillOnCloseJob.
func WaitInJob(cmd *exec.Cmd, release func()) error {
	if release == nil {
		release = func() {}
	}
	if cmd == nil {
		release()
		return errors.New("nil subprocess")
	}
	var exited bool
	if cmd.Process != nil {
		_ = cmd.Process.WithHandle(func(h uintptr) {
			status, err := windows.WaitForSingleObject(windows.Handle(h), windows.INFINITE)
			exited = err == nil && status == windows.WAIT_OBJECT_0
		})
	}
	if exited {
		release()
	} else {
		defer release()
	}
	return cmd.Wait()
}

func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("create subprocess job: %w", err)
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	// Descendants must remain members until the job's final handle closes.
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	var pin runtime.Pinner
	pin.Pin(&limits)
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	pin.Unpin()
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("set subprocess job limits: %w", err)
	}
	return job, nil
}

func startInJob(cmd *exec.Cmd, required bool) (func(), error) {
	if cmd == nil {
		return nil, errors.New("nil subprocess")
	}
	job, err := createKillOnCloseJob()
	if err != nil {
		if required {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return optionalJobFallbackRelease(cmd), nil
	}
	var closeOnce sync.Once
	var closeErr error
	closeJob := func() error {
		closeOnce.Do(func() {
			closeErr = windows.CloseHandle(job)
		})
		return closeErr
	}
	release := func() { _ = closeJob() }

	origAttrs := cmd.SysProcAttr
	var attrs syscall.SysProcAttr
	if origAttrs != nil {
		attrs = *origAttrs
	}
	attrs.CreationFlags |= windows.CREATE_SUSPENDED
	cmd.SysProcAttr = &attrs

	// Start enables os/exec's cancellation watcher before returning. It must
	// not race assignment, thread resumption or reaping a failed start.
	startDone := make(chan struct{})
	runCancel := false
	jobAssigned := false
	origCancel := cmd.Cancel
	if origCancel != nil {
		cmd.Cancel = func() error {
			<-startDone
			if !runCancel {
				return os.ErrProcessDone
			}
			return cancelInJob(cmd.Process, jobAssigned, processHasExited, closeJob, origCancel)
		}
	}
	if err := cmd.Start(); err != nil {
		cmd.SysProcAttr = origAttrs
		cmd.Cancel = origCancel
		release()
		close(startDone)
		return nil, err
	}
	var setupErr error
	handleErr := cmd.Process.WithHandle(func(handle uintptr) {
		process := windows.Handle(handle)
		if err := windows.AssignProcessToJobObject(job, process); err != nil {
			if required {
				setupErr = fmt.Errorf("assign subprocess to job: %w", err)
				return
			}
			release() // host policy may forbid nesting
		} else {
			jobAssigned = true
		}
		setupErr = resumeHelperThread(process)
	})
	err = errors.Join(handleErr, setupErr)
	if err != nil {
		release()
		killErr := cmd.Process.Kill()
		runCancel = killErr != nil && !errors.Is(killErr, os.ErrProcessDone)
		jobAssigned = false
		close(startDone)
		_ = cmd.Wait()
		return nil, err
	}
	runCancel = true
	close(startDone)
	if !jobAssigned {
		return optionalJobFallbackRelease(cmd), nil
	}
	return release, nil
}

func cancelInJob(
	process *os.Process,
	jobAssigned bool,
	hasExited func(*os.Process) bool,
	closeJob func() error,
	origCancel func() error,
) error {
	if !jobAssigned {
		return origCancel()
	}
	if hasExited(process) {
		_ = closeJob()
		return os.ErrProcessDone
	}
	return closeJob()
}

func processHasExited(process *os.Process) bool {
	if process == nil {
		return true
	}
	exited := false
	if err := process.WithHandle(func(handle uintptr) {
		status, waitErr := windows.WaitForSingleObject(windows.Handle(handle), 0)
		exited = waitErr == nil && status == windows.WAIT_OBJECT_0
	}); err != nil {
		return errors.Is(err, os.ErrProcessDone)
	}
	return exited
}

// optionalJobFallbackRelease is the process-tree guard of last resort when the
// host forbids job objects. It only has a live process tree to walk: once the
// root has exited, killProcessTree reports os.ErrProcessDone and the release
// intentionally does nothing. It never pretends to reap orphans that outlived
// the root; callers requiring that guarantee must use StartInKillOnCloseJob.
func optionalJobFallbackRelease(cmd *exec.Cmd) func() {
	if cmd == nil {
		return func() {}
	}
	return sync.OnceFunc(func() { _ = killProcessTree(cmd.Process) })
}

var ntGetNextThread = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtGetNextThread")

// os/exec closes the initial thread handle returned by CreateProcess. Query
// the still-suspended child directly through its process handle. A running
// injected thread may also be present, so look for the startup suspend count.
func resumeHelperThread(process windows.Handle) error {
	if err := ntGetNextThread.Find(); err != nil {
		return fmt.Errorf("locate subprocess thread API: %w", err)
	}
	var thread windows.Handle
	for {
		var next windows.Handle
		var pin runtime.Pinner
		pin.Pin(&next)
		result, _, _ := ntGetNextThread.Call(uintptr(process), uintptr(thread),
			uintptr(windows.THREAD_SUSPEND_RESUME), 0, 0, uintptr(unsafe.Pointer(&next)))
		pin.Unpin()
		if thread != 0 {
			_ = windows.CloseHandle(thread)
		}
		status := windows.NTStatus(result)
		if status == windows.STATUS_NO_MORE_ENTRIES {
			return errors.New("subprocess startup suspension not found")
		}
		if status != 0 {
			return fmt.Errorf("find suspended subprocess thread: %w", status)
		}
		thread = next
		previous, err := windows.ResumeThread(thread)
		if err == nil && previous > 0 {
			_ = windows.CloseHandle(thread)
			return nil
		}
	}
}
