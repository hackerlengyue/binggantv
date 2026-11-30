package winproc

import "fmt"

// threadHandle is one thread of the child being resumed. Its Windows
// implementation opens THREAD_SUSPEND_RESUME and calls ResumeThread; the tests
// use a fake.
type threadHandle interface {
	// Resume decrements the thread's suspend count and reports the count it
	// had before the call.
	Resume() (previous uint32, err error)
	// Close releases the thread handle.
	Close()
}

// threadOpener opens one thread of the child by ID.
type threadOpener func(threadID uint32) (threadHandle, error)

// threadSweep is what one pass over a process's threads achieved.
type threadSweep struct {
	observed int // threads the snapshot listed
	resumed  int // startup suspend counts removed (zero or one)
	running  int // threads that were already running
	skipped  int // threads that could not be opened or resumed
}

// resumeSuspendedThreads looks for the startup suspension. CREATE_SUSPENDED
// adds one suspend count to the primary thread. A count of zero may come from
// an injected thread while the primary is missing or inaccessible, so finding
// only running or unreadable threads calls for a fresh snapshot.
func resumeSuspendedThreads(threadIDs []uint32, open threadOpener) (threadSweep, error) {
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
			sweep.skipped++
		case previous == 0:
			sweep.running++
		default:
			// Release exactly one count. A debugger or shim that owns any
			// remaining counts is responsible for releasing them.
			sweep.resumed++
			return sweep, nil
		}
	}
	return sweep, fmt.Errorf("startup suspension not found: %d threads listed, %d already running, %d could not be opened or resumed",
		sweep.observed, sweep.running, sweep.skipped)
}
