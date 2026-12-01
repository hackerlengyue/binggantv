package winproc

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// StartInKillOnCloseJob starts cmd suspended and assigns it to a non-inherited
// job before resuming it. The caller must Wait and release the job after use.
func StartInKillOnCloseJob(cmd *exec.Cmd) (func(), error) {
	return startInJob(cmd, true)
}

// StartInOptionalJob also supports hosts that prohibit a nested job. The
// caller's normal cancellation policy remains in effect in that case.
func StartInOptionalJob(cmd *exec.Cmd) (func(), error) {
	return startInJob(cmd, false)
}

// WaitInJob releases the job as soon as the root process exits, before Wait
// joins the os/exec pipe copiers. A descendant may still own the write end.
func WaitInJob(cmd *exec.Cmd, release func()) error {
	var exited bool
	_ = cmd.Process.WithHandle(func(h uintptr) {
		status, err := windows.WaitForSingleObject(windows.Handle(h), windows.INFINITE)
		exited = err == nil && status == windows.WAIT_OBJECT_0
	})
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
		return func() {}, nil
	}
	release := sync.OnceFunc(func() { _ = windows.CloseHandle(job) })

	var attrs syscall.SysProcAttr
	if cmd.SysProcAttr != nil {
		attrs = *cmd.SysProcAttr
	}
	attrs.CreationFlags |= windows.CREATE_SUSPENDED
	cmd.SysProcAttr = &attrs

	// Start enables os/exec's cancellation watcher before returning. It must
	// not race assignment, thread resumption or reaping a failed start.
	startDone := make(chan struct{})
	runCancel := false
	if cancel := cmd.Cancel; cancel != nil {
		cmd.Cancel = func() error {
			<-startDone
			if !runCancel {
				return os.ErrProcessDone
			}
			return cancel()
		}
	}
	if err := cmd.Start(); err != nil {
		release()
		close(startDone)
		return nil, err
	}
	var assignErr error
	handleErr := cmd.Process.WithHandle(func(handle uintptr) {
		assignErr = windows.AssignProcessToJobObject(job, windows.Handle(handle))
	})
	err = errors.Join(handleErr, assignErr)
	if err == nil || !required {
		if err != nil {
			release() // host policy may forbid nesting
		}
		err = resumeHelperThreads(uint32(cmd.Process.Pid))
	} else {
		err = fmt.Errorf("assign subprocess to job: %w", err)
	}
	if err != nil {
		release()
		killErr := cmd.Process.Kill()
		runCancel = killErr != nil && !errors.Is(killErr, os.ErrProcessDone)
		close(startDone)
		_ = cmd.Wait()
		return nil, err
	}
	runCancel = true
	close(startDone)
	return release, nil
}

// os/exec closes CreateProcess's primary thread handle, so locate the
// suspended thread by owner PID and a positive suspend count.
func resumeHelperThreads(pid uint32) error {
	openThread := func(id uint32) (threadHandle, error) { return openSuspendedThread(pid, id) }
	var resumeErr error
	for attempt := 0; attempt < 50; attempt++ {
		threadIDs, err := snapshotProcessThreads(pid)
		if err != nil {
			return fmt.Errorf("find suspended subprocess thread: %w", err)
		}
		if _, resumeErr = resumeSuspendedThreads(threadIDs, openThread); resumeErr == nil {
			return nil
		}
		time.Sleep(time.Millisecond)
	}
	return fmt.Errorf("resume subprocess %d: %w", pid, resumeErr)
}

// snapshotProcessThreads lists every thread Toolhelp32 reports for pid, in
// snapshot order.
func snapshotProcessThreads(pid uint32) ([]uint32, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snapshot)
	var threadIDs []uint32
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	const ownerFieldEnd = uint32(unsafe.Offsetof(entry.OwnerProcessID) + unsafe.Sizeof(entry.OwnerProcessID))
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.Size >= ownerFieldEnd && entry.OwnerProcessID == pid {
			threadIDs = append(threadIDs, entry.ThreadID)
		}
		entry.Size = uint32(unsafe.Sizeof(entry))
	}
	if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return threadIDs, nil
	}
	return nil, err
}

// winThread is a thread of the subprocess opened for resuming.
type winThread struct{ handle windows.Handle }

var getProcessIDOfThread = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIdOfThread")

func openSuspendedThread(pid, threadID uint32) (threadHandle, error) {
	thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME|windows.THREAD_QUERY_LIMITED_INFORMATION, false, threadID)
	if err != nil {
		return nil, err
	}
	// The thread could have exited and its ID been recycled since the snapshot.
	owner, _, ownerErr := getProcessIDOfThread.Call(uintptr(thread))
	if uint32(owner) != pid || owner == 0 {
		_ = windows.CloseHandle(thread)
		if owner == 0 {
			return nil, fmt.Errorf("query owner of thread %d: %w", threadID, ownerErr)
		}
		return nil, fmt.Errorf("thread %d belongs to process %d", threadID, owner)
	}
	return winThread{handle: thread}, nil
}

func (t winThread) Resume() (uint32, error) { return windows.ResumeThread(t.handle) }

func (t winThread) Close() { _ = windows.CloseHandle(t.handle) }
