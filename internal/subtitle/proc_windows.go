//go:build windows

package subtitle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsTaskkillTimeout = 2 * time.Second

const (
	// createSuspended makes CreateProcess create the helper's primary thread
	// suspended, so not a single user-mode instruction runs before the process
	// is assigned to the kill-on-close Job Object.
	createSuspended = 0x00000004
	createNoWindow  = 0x08000000

	// suspendedThreadAttempts bounds how many snapshots are taken while waiting
	// for the freshly created primary thread to become visible and resumable.
	suspendedThreadAttempts = 50
	// suspendedThreadRetryWait spaces those snapshots out.
	suspendedThreadRetryWait = time.Millisecond
)

// threadSuspendResume and threadQueryLimitedInformation are the access rights
// openSuspendedThread asks for. Querying the owner is what defends against TID
// recycling between the snapshot and the open.
const (
	threadSuspendResume           = windows.THREAD_SUSPEND_RESUME
	threadQueryLimitedInformation = windows.THREAD_QUERY_LIMITED_INFORMATION
)

// getProcessIDOfThread is resolved from the system DLL rather than as a
// threadId-carrying raw call: the value it returns is the only proof that the
// thread a snapshot named still belongs to the helper.
var getProcessIDOfThread = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIdOfThread")

func asrCommandContext(ctx context.Context, bin string, args []string) (*exec.Cmd, error) {
	if !isBatchScriptPath(bin) {
		return exec.CommandContext(ctx, bin, args...), nil
	}
	if !isWhisperBatchFile(bin) {
		return nil, errors.New("only Whisper batch shims are supported")
	}
	shimArgs := append([]string{bin}, args...)
	for _, arg := range shimArgs {
		// The shim can reparse its arguments after the initial cmd.exe
		// expansion. Apply the same guard to every value, including paths.
		if strings.ContainsAny(arg, `"%^&|<>()!`) || strings.ContainsFunc(arg, unicode.IsControl) {
			return nil, errors.New("Whisper batch shim arguments must not contain shell metacharacters or control characters")
		}
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(systemDir, "cmd.exe"))
	// CmdLine bypasses Args, so the shim's own environment must start from a
	// complete environment. Callers set cmd.Env through this path and
	// configureSubprocess never touches Env, so the appended KANKAN_WHISPER_ARG_*
	// entries always survive to the child.
	cmd.Env = os.Environ()
	// cmd.exe has different quoting rules from regular Windows executables.
	// Expand the validated arguments inside quotes to retain paths with spaces.
	var line strings.Builder
	line.WriteString(`cmd.exe /d /v:off /s /c "`)
	for i, arg := range shimArgs {
		if i > 0 {
			line.WriteByte(' ')
		}
		key := "KANKAN_WHISPER_ARG_" + strconv.Itoa(i)
		cmd.Env = append(cmd.Env, key+"="+arg)
		line.WriteString(`"%` + key + `%"`)
	}
	line.WriteByte('"')
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line.String()}
	return cmd, nil
}

// createKillOnCloseJob creates a Job Object that terminates every process still
// assigned to it when the last handle closes. A zero return means the job could
// not be created and callers fall back to taskkill /T cancellation.
func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("create subprocess job: %w", err)
	}
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	// The x/sys wrapper takes the pointer as a uintptr across the call boundary,
	// which the garbage collector does not follow.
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

// assignProcessToJob puts the started helper into the job. The process handle
// os/exec already owns is reused through Process.WithHandle, so the PID can
// never be recycled between a fresh OpenProcess and this call, and an outer job
// that forbids the assignment reports an error the caller handles by falling
// back to taskkill /T.
func assignProcessToJob(job windows.Handle, cmd *exec.Cmd) error {
	if job == 0 || cmd == nil || cmd.Process == nil {
		return errors.New("assign subprocess to job: no job or process")
	}
	var assignErr error
	handleErr := cmd.Process.WithHandle(func(handle uintptr) {
		assignErr = windows.AssignProcessToJobObject(job, windows.Handle(handle))
	})
	if err := errors.Join(handleErr, assignErr); err != nil {
		return fmt.Errorf("assign subprocess to job: %w", err)
	}
	return nil
}

func closeJobHandle(job windows.Handle) {
	if job != 0 {
		_ = windows.CloseHandle(job)
	}
}

// threadHandle is one thread of the suspended helper. Windows opens
// THREAD_SUSPEND_RESUME and calls ResumeThread; the sweep logic itself is
// platform independent so it can be tested without a live process.
type threadHandle interface {
	// Resume decrements the suspend count and reports the count it had before
	// the call: zero means the thread was already running.
	Resume() (previous uint32, err error)
	Close()
}

// snapshotProcessThreads lists every thread Toolhelp32 reports for pid, in
// snapshot order. The list is not reduced to one entry: an antivirus or EDR shim
// can inject a running thread that appears ahead of the suspended primary one.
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
		// A driver-provided entry can be shorter than THREADENTRY32; only trust
		// the owner once the field is actually present.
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

// winThread is a helper thread opened for resuming.
type winThread struct{ handle windows.Handle }

func (t winThread) Resume() (uint32, error) { return windows.ResumeThread(t.handle) }

func (t winThread) Close() { _ = windows.CloseHandle(t.handle) }

// openSuspendedThread opens one thread of pid. The owner is re-checked through
// the thread handle itself because the thread could have exited and its ID been
// recycled by another process between the snapshot and this open.
func openSuspendedThread(pid, threadID uint32) (threadHandle, error) {
	thread, err := windows.OpenThread(threadSuspendResume|threadQueryLimitedInformation, false, threadID)
	if err != nil {
		return nil, err
	}
	owner, _, ownerErr := getProcessIDOfThread.Call(uintptr(thread))
	if owner == 0 {
		_ = windows.CloseHandle(thread)
		return nil, fmt.Errorf("query owner of thread %d: %w", threadID, ownerErr)
	}
	if uint32(owner) != pid {
		_ = windows.CloseHandle(thread)
		return nil, fmt.Errorf("thread %d belongs to process %d", threadID, owner)
	}
	return winThread{handle: thread}, nil
}

// threadSweep is what one pass over the helper's threads achieved.
type threadSweep struct {
	observed int // threads the snapshot listed
	resumed  int // startup suspend counts removed (zero or one)
	running  int // threads that were already running
	skipped  int // threads that could not be opened or resumed
}

// resumeSuspendedThreads looks for the startup suspension CREATE_SUSPENDED added
// to the primary thread.
//
// A suspend count of zero means the thread is already running. An injected
// thread may appear ahead of the primary thread, so the sweep keeps going until
// it releases one count. Any further counts belong to their respective owners.
//
// A pass that found only running or unreadable threads reports an error so the
// caller takes a fresh snapshot: the primary thread may simply not have been
// published yet.
func resumeSuspendedThreads(threadIDs []uint32, open func(threadID uint32) (threadHandle, error)) (threadSweep, error) {
	sweep := threadSweep{observed: len(threadIDs)}
	for _, id := range threadIDs {
		thread, err := open(id)
		if err != nil {
			sweep.skipped++
			continue
		}
		previous, err := func() (uint32, error) {
			defer thread.Close()
			return thread.Resume()
		}()
		switch {
		case err != nil:
			// Exited between the snapshot and the open, or refused the resume:
			// neither says anything about the startup suspension.
			sweep.skipped++
		case previous == 0:
			// Already running. This is an injected thread listed ahead of the
			// primary one, or the primary thread's suspension was already
			// released, so keep sweeping instead of reporting success.
			sweep.running++
		default:
			// Release exactly one count and stop. Any further count belongs to
			// a debugger or shim that owns it.
			sweep.resumed++
			return sweep, nil
		}
	}
	return sweep, fmt.Errorf("startup suspension not found: %d threads listed, %d already running, %d could not be opened or resumed",
		sweep.observed, sweep.running, sweep.skipped)
}

// resumeHelperThreads sweeps the helper's threads until the startup suspension is
// released. Running injected threads and recycled IDs are skipped by the sweep,
// and a snapshot that missed the primary thread is simply retried.
func resumeHelperThreads(pid uint32) error {
	open := func(id uint32) (threadHandle, error) { return openSuspendedThread(pid, id) }
	var lastErr error
	for attempt := 0; attempt < suspendedThreadAttempts; attempt++ {
		threadIDs, err := snapshotProcessThreads(pid)
		if err != nil {
			return fmt.Errorf("find suspended subprocess thread: %w", err)
		}
		if _, lastErr = resumeSuspendedThreads(threadIDs, open); lastErr == nil {
			return nil
		}
		time.Sleep(suspendedThreadRetryWait)
	}
	return fmt.Errorf("resume subprocess %d: %w", pid, lastErr)
}

// abortSuspendedSubprocess terminates a helper that can never be resumed and
// reaps it so no handle or zombie leaks.
//
// Wait needs the cancellation watcher to finish. Release it after Kill,
// allowing the original Cancel as a fallback only if Kill failed.
func abortSuspendedSubprocess(cmd *exec.Cmd, finishStartup func(runCancel bool)) {
	err := cmd.Process.Kill()
	finishStartup(err != nil && !errors.Is(err, os.ErrProcessDone))
	_ = cmd.Wait()
}

// gateCancelUntilStarted keeps context cancellation from running while the helper
// is still suspended. os/exec enables its cancellation watcher inside Start, so a
// context cancelled right after cmd.Start() would otherwise race
// assignProcessToJob, the resume sweep, and abortSuspendedSubprocess's own
// cmd.Wait. The returned function publishes whether the watcher still needs to
// call the original Cancel, then opens the gate.
//
// A Cancel function can only exist when the command was built with
// exec.CommandContext; Start rejects the combination otherwise, so a nil Cancel
// means there is nothing to gate.
func gateCancelUntilStarted(cmd *exec.Cmd) (finish func(runCancel bool)) {
	if cmd == nil || cmd.Cancel == nil {
		return func(bool) {}
	}
	startDone := make(chan struct{})
	var once sync.Once
	var runCancel bool
	cancel := cmd.Cancel
	cmd.Cancel = func() error {
		<-startDone
		if !runCancel {
			return os.ErrProcessDone
		}
		return cancel()
	}
	return func(allowCancel bool) {
		once.Do(func() {
			runCancel = allowCancel
			close(startDone)
		})
	}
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
// Object through the handle os/exec already owns, and only then is the thread
// resumed. No child the helper spawns on startup can therefore escape the job.
// When the job cannot be created the helper starts unsuspended and relies on
// taskkill /T exactly as before.
func startSubprocess(cmd *exec.Cmd) (func(), error) {
	if cmd == nil {
		return nil, errors.New("nil subprocess")
	}
	job, jobErr := createKillOnCloseJob()
	if jobErr != nil {
		// No job: start normally and rely on taskkill /T for the process tree.
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createSuspended

	// The gate must be armed before Start: that is where os/exec launches its
	// cancellation watcher.
	finishStartup := gateCancelUntilStarted(cmd)
	if err := cmd.Start(); err != nil {
		finishStartup(false)
		closeJobHandle(job)
		return nil, err
	}

	// The helper is stalled on CreateProcess's initial suspend count. Assignment
	// can be refused by host policy (an outer job without breakaway); that does
	// not block the resume, it only costs the job teardown, and the helper keeps
	// relying on the taskkill /T cancellation installed by configureSubprocess.
	assigned := assignProcessToJob(job, cmd) == nil
	if resumeErr := resumeHelperThreads(uint32(cmd.Process.Pid)); resumeErr != nil {
		// The helper never ran, so nothing it could have spawned needs the job.
		// Kill and reap it before the job handle goes away.
		abortSuspendedSubprocess(cmd, finishStartup)
		closeJobHandle(job)
		return nil, fmt.Errorf("start subprocess: %w", resumeErr)
	}
	finishStartup(true)
	if !assigned {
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
	cmd.SysProcAttr.CreationFlags |= createNoWindow
	// Windows has no signalable process groups, so the default Cancel only
	// terminates the direct child and can leak the process tree it spawned.
	// Tear the whole tree down with taskkill /T under a bounded timeout so a
	// hung taskkill cannot stall cancellation, falling back to terminating the
	// direct child (os/exec treats an error wrapping os.ErrProcessDone as an
	// already-exited process, so a racing exit stays clean).
	cmd.Cancel = func() error {
		process := cmd.Process
		if process == nil || process.Pid <= 0 {
			return nil
		}
		systemDir, err := windows.GetSystemDirectory()
		if err != nil {
			return process.Kill()
		}
		// Hold the process handle throughout taskkill's PID lookup. Wait can
		// otherwise close the handle and let Windows recycle the PID.
		var killErr error
		if err := process.WithHandle(func(uintptr) {
			ctx, cancel := context.WithTimeout(context.Background(), windowsTaskkillTimeout)
			defer cancel()
			kill := exec.CommandContext(ctx, filepath.Join(systemDir, "taskkill.exe"), "/PID", strconv.Itoa(process.Pid), "/T", "/F")
			kill.WaitDelay = 500 * time.Millisecond
			kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
			killErr = kill.Run()
		}); err != nil {
			return err
		}
		if killErr == nil {
			return nil
		}
		return process.Kill()
	}
}
