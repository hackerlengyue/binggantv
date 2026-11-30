package winproc

import (
	"errors"
	"fmt"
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
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create subprocess job: %w", err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() { _ = windows.CloseHandle(job) })
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	// The x/sys wrapper takes the pointer as a uintptr across the call boundary.
	var pin runtime.Pinner
	pin.Pin(&limits)
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	pin.Unpin()
	if err != nil {
		release()
		return nil, fmt.Errorf("set subprocess job limits: %w", err)
	}

	var attrs syscall.SysProcAttr
	if cmd.SysProcAttr != nil {
		attrs = *cmd.SysProcAttr
	}
	attrs.CreationFlags |= windows.CREATE_SUSPENDED
	cmd.SysProcAttr = &attrs
	// Start enables context cancellation before returning. Keep cancellation
	// from terminating the primary thread while we are finding it by ID.
	startDone := make(chan struct{})
	if cancel := cmd.Cancel; cancel != nil {
		cmd.Cancel = func() error {
			<-startDone
			return cancel()
		}
	}
	if err := cmd.Start(); err != nil {
		close(startDone)
		release()
		return nil, err
	}
	err = assignAndResume(job, cmd)
	close(startDone)
	if err != nil {
		release()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return release, nil
}

func assignAndResume(job windows.Handle, cmd *exec.Cmd) error {
	var assignErr error
	handleErr := cmd.Process.WithHandle(func(handle uintptr) {
		assignErr = windows.AssignProcessToJobObject(job, windows.Handle(handle))
	})
	if err := errors.Join(handleErr, assignErr); err != nil {
		return fmt.Errorf("assign subprocess to job: %w", err)
	}
	// os/exec closes CreateProcess's primary thread handle, so the suspended
	// thread is located by owner PID and a positive suspend count. Running
	// injected threads can appear ahead of it or in a snapshot that missed it.
	pid := uint32(cmd.Process.Pid)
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
