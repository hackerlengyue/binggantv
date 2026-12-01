//go:build windows

package player

import (
	"errors"
	"runtime"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

// SetThreadExecutionState flags.
const (
	esSystemRequired  = 0x00000001
	esDisplayRequired = 0x00000002
	esContinuous      = 0x80000000
)

var (
	kernel32                    = windows.NewLazySystemDLL("kernel32.dll")
	procSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")

	// setThreadExecutionState is the kernel call, kept in a variable so tests
	// can observe it without a power request. It checks Find() first so a
	// missing procedure returns an error rather than panicking.
	setThreadExecutionState = func(flags uint32) (uint32, error) {
		if err := procSetThreadExecutionState.Find(); err != nil {
			return 0, err
		}
		prev, _, callErr := procSetThreadExecutionState.Call(uintptr(flags))
		if prev == 0 {
			if callErr != nil && callErr != syscall.Errno(0) {
				return 0, callErr
			}
			return 0, errors.New("SetThreadExecutionState failed")
		}
		return uint32(prev), nil
	}
)

func init() {
	sleepHolderStarter = startWindowsSleepHolder
}

// windowsSleepHolder holds an execution-state request on one dedicated thread.
type windowsSleepHolder struct {
	quit     chan struct{}
	exited   chan struct{}
	stopOnce sync.Once
}

// startWindowsSleepHolder requests ES_DISPLAY_REQUIRED | ES_SYSTEM_REQUIRED.
// SetThreadExecutionState is per thread: the Go scheduler moves a goroutine
// between OS threads and retires idle ones, and the request would be lost with
// its thread. So it is made, held, and cleared on a single locked thread, and
// startup waits until the initial native assertion succeeds.
func startWindowsSleepHolder() (sleepHolder, error) {
	h := &windowsSleepHolder{quit: make(chan struct{}), exited: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		unlockOnExit := true
		defer func() {
			if unlockOnExit {
				runtime.UnlockOSThread()
			}
			close(h.exited)
		}()

		prev, err := setThreadExecutionState(esContinuous | esSystemRequired | esDisplayRequired)
		if err != nil || prev == 0 {
			if err == nil {
				err = errors.New("SetThreadExecutionState returned 0")
			}
			ready <- err
			return
		}
		ready <- nil

		<-h.quit
		// Restore the execution state the thread had before playback. If the
		// reset call fails, exit without UnlockOSThread so Go's runtime retires
		// this dirty OS thread instead of returning it to the thread pool.
		resetPrev, resetErr := setThreadExecutionState(prev | esContinuous)
		if resetErr != nil || resetPrev == 0 {
			unlockOnExit = false
		}
	}()

	if err := <-ready; err != nil {
		<-h.exited
		return nil, err
	}
	return h, nil
}

func (h *windowsSleepHolder) done() <-chan struct{} { return h.exited }

func (h *windowsSleepHolder) stop() {
	h.stopOnce.Do(func() {
		close(h.quit)
		<-h.exited
	})
}
