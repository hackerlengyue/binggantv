//go:build windows

package subtitle

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const windowsTaskkillTimeout = 2 * time.Second

const (
	jobObjectExtendedLimitInformationClass = 9
	jobObjectLimitKillOnJobClose           = 0x00002000
	processTerminate                       = 0x0001
	processSetQuota                        = 0x0100

	// createSuspended makes CreateProcess create the helper's primary thread
	// suspended, so not a single user-mode instruction runs before the process
	// is assigned to the kill-on-close Job Object.
	createSuspended = 0x00000004

	// Toolhelp snapshot and thread constants used to resume the suspended
	// primary thread. os/exec does not expose the thread handle CreateProcess
	// returns, so the thread is found by PID and resumed explicitly.
	th32csSnapThread      = 0x00000004
	threadSuspendResume   = 0x0002
	resumeThreadFailure   = 0xFFFFFFFF
	threadLookupAttempts  = 50
	threadLookupRetryWait = time.Millisecond
)

// jobObjectBasicLimitInformation, jobObjectIOCounters, and
// jobObjectExtendedLimitInformation mirror the Win32 structures for 64-bit
// Windows (the only Windows targets this project builds for). Go's automatic
// alignment reproduces the C layout exactly.
type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobObjectIOCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                jobObjectIOCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// threadEntry32 mirrors THREADENTRY32 for 64-bit Windows. Go's automatic
// alignment reproduces the C layout exactly (28 bytes).
type threadEntry32 struct {
	Size           uint32
	Usage          uint32
	ThreadID       uint32
	OwnerProcessID uint32
	BasePriority   int32
	DeltaPriority  int32
	Flags          uint32
}

var (
	kernel32DLL                  = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32DLL.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32DLL.NewProc("AssignProcessToJobObject")
	procOpenProcess              = kernel32DLL.NewProc("OpenProcess")
	procCloseHandle              = kernel32DLL.NewProc("CloseHandle")
	procCreateToolhelp32Snapshot = kernel32DLL.NewProc("CreateToolhelp32Snapshot")
	procThread32First            = kernel32DLL.NewProc("Thread32First")
	procThread32Next             = kernel32DLL.NewProc("Thread32Next")
	procOpenThread               = kernel32DLL.NewProc("OpenThread")
	procResumeThread             = kernel32DLL.NewProc("ResumeThread")
)

// createKillOnCloseJob creates a Job Object that terminates every process still
// assigned to it when the last handle closes. A zero return means the job could
// not be created and callers fall back to taskkill /T cancellation.
func createKillOnCloseJob() uintptr {
	handle, _, _ := procCreateJobObjectW.Call(0, 0)
	if handle == 0 {
		return 0
	}
	var info jobObjectExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	ok, _, _ := procSetInformationJobObject.Call(
		handle,
		jobObjectExtendedLimitInformationClass,
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		procCloseHandle.Call(handle)
		return 0
	}
	return handle
}

// assignProcessToJob puts pid into the job. Hosts that forbid the assignment
// (for example an outer job without breakaway) report false and keep relying on
// the taskkill /T cancellation installed by configureSubprocess.
func assignProcessToJob(job uintptr, pid int) bool {
	if job == 0 || pid <= 0 {
		return false
	}
	process, _, _ := procOpenProcess.Call(processSetQuota|processTerminate, 0, uintptr(uint32(pid)))
	if process == 0 {
		return false
	}
	defer procCloseHandle.Call(process)
	ok, _, _ := procAssignProcessToJobObject.Call(job, process)
	return ok != 0
}

func closeJobHandle(job uintptr) {
	if job != 0 {
		procCloseHandle.Call(job)
	}
}

// findProcessThread returns the thread ID of the helper's primary thread. While
// the process is suspended it owns exactly one thread, so any snapshot hit for
// this PID is the thread whose execution ResumeThread re-enables. The lookup is
// retried briefly in case the kernel has not published the freshly created
// thread to a snapshot yet.
func findProcessThread(pid int) uint32 {
	if pid <= 0 {
		return 0
	}
	for attempt := 0; attempt < threadLookupAttempts; attempt++ {
		if threadID := snapshotProcessThread(uint32(pid)); threadID != 0 {
			return threadID
		}
		time.Sleep(threadLookupRetryWait)
	}
	return 0
}

func snapshotProcessThread(pid uint32) uint32 {
	snapshot, _, _ := procCreateToolhelp32Snapshot.Call(th32csSnapThread, 0)
	if snapshot == 0 || syscall.Handle(snapshot) == syscall.InvalidHandle {
		return 0
	}
	defer procCloseHandle.Call(snapshot)
	entry := threadEntry32{Size: uint32(unsafe.Sizeof(threadEntry32{}))}
	ok, _, _ := procThread32First.Call(snapshot, uintptr(unsafe.Pointer(&entry)))
	for ok != 0 {
		if entry.OwnerProcessID == pid {
			return entry.ThreadID
		}
		entry.Size = uint32(unsafe.Sizeof(entry))
		ok, _, _ = procThread32Next.Call(snapshot, uintptr(unsafe.Pointer(&entry)))
	}
	return 0
}

// resumeProcessThread resumes the suspended primary thread. A zero previous
// suspend count or the 0xFFFFFFFF failure value means the thread could not be
// resumed; the caller must then terminate the suspended helper.
func resumeProcessThread(threadID uint32) bool {
	if threadID == 0 {
		return false
	}
	thread, _, _ := procOpenThread.Call(threadSuspendResume, 0, uintptr(threadID))
	if thread == 0 {
		return false
	}
	defer procCloseHandle.Call(thread)
	previous, _, _ := procResumeThread.Call(thread)
	return uint32(previous) != resumeThreadFailure
}

// abortSuspendedSubprocess terminates a helper that can never be resumed and
// reaps its os.Process handle so no resources leak.
func abortSuspendedSubprocess(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

// startSubprocess starts cmd inside a kill-on-close Job Object. Closing the job
// handle after Wait terminates any descendants the helper left behind even when
// the helper exited successfully before cancellation had a chance to run, which
// is precisely the case Cancel alone cannot cover. Cancellation still uses
// taskkill /T as the primary teardown and as the fallback when the job cannot be
// created or assigned.
//
// The helper is created suspended: CreateProcess returns before its primary
// thread executes a single instruction, the process is assigned to the Job
// Object, and only then is the thread resumed. No child the helper spawns on
// startup can therefore escape the job. When the job cannot be created the
// helper starts unsuspended and relies on taskkill /T exactly as before.
func startSubprocess(cmd *exec.Cmd) (func(), error) {
	if cmd == nil {
		return nil, errors.New("nil subprocess")
	}
	job := createKillOnCloseJob()
	if job == 0 {
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createSuspended
	if err := cmd.Start(); err != nil {
		closeJobHandle(job)
		return nil, err
	}
	assigned := assignProcessToJob(job, cmd.Process.Pid)
	threadID := findProcessThread(cmd.Process.Pid)
	if threadID == 0 {
		abortSuspendedSubprocess(cmd)
		closeJobHandle(job)
		return nil, errors.New("start subprocess: cannot locate the suspended primary thread")
	}
	if !resumeProcessThread(threadID) {
		abortSuspendedSubprocess(cmd)
		closeJobHandle(job)
		return nil, fmt.Errorf("start subprocess: cannot resume suspended thread %d", threadID)
	}
	if !assigned {
		// The host forbids the assignment (for example an outer job without
		// breakaway). The resumed helper keeps relying on the taskkill /T
		// cancellation installed by configureSubprocess.
		closeJobHandle(job)
		return func() {}, nil
	}
	var once sync.Once
	return func() {
		once.Do(func() { closeJobHandle(job) })
	}, nil
}

// killSubprocessDescendants is a no-op on Windows: descendants that inherited
// the helper's handles are terminated by closing the kill-on-close Job Object
// in startSubprocess's release function, which capturedStdout calls as soon as
// Wait returns. When the host forbade the job assignment the OS offers no way
// to enumerate a reaped process's descendants, so the bounded drain in
// capturedStdout closes the read end instead of waiting forever.
func killSubprocessDescendants(cmd *exec.Cmd) {}

func configureSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.WaitDelay = commandWaitDelay
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	// Windows has no signalable process groups, so the default Cancel only
	// terminates the direct child and can leak the process tree it spawned.
	// Tear the whole tree down with taskkill /T under a bounded timeout so a
	// hung taskkill cannot stall cancellation, falling back to terminating the
	// direct child (os/exec treats an error wrapping os.ErrProcessDone as an
	// already-exited process, so a racing exit stays clean).
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), windowsTaskkillTimeout)
		defer cancel()
		kill := exec.CommandContext(ctx, "taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
		kill.WaitDelay = 500 * time.Millisecond
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := kill.Run(); err == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
}
