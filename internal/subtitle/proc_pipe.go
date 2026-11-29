package subtitle

import (
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

// subprocessDrainTimeout bounds how long a reader keeps waiting for EOF after
// the direct helper process exited. Reaping the helper normally terminates the
// descendants that inherited its stdout handle, so EOF arrives immediately;
// this deadline only matters when a descendant escaped the platform
// process-tree guard (for example because the host forbade the Windows Job
// Object assignment) and still holds the inherited write end. Output the
// helper already wrote sits in the kernel pipe buffer and drains in
// microseconds, so one second is far longer than any buffered tail needs while
// still guaranteeing that a stray handle holder cannot stall a capture until
// the context expires.
const subprocessDrainTimeout = time.Second

// capturedStdout owns the stdout pipe of a helper process and observes the
// helper's exit while the caller reads the pipe.
//
// Reading a StdoutPipe to EOF before calling Wait hangs whenever a descendant
// of the helper inherits stdout and outlives it: the reader waits for a write
// end that only the context timeout can take away, and Wait itself does not run
// until the read completes. On Windows the cycle is worse because the
// kill-on-close Job Object is released after Wait. Capturing through an owned
// pipe and reaping the helper in a goroutine breaks the cycle: as soon as the
// helper exits, its remaining process tree is torn down and the write ends
// close, so the reader reaches EOF with the output the helper produced.
type capturedStdout struct {
	read    *os.File
	waitCh  chan error
	expired atomic.Bool

	mu     sync.Mutex
	closed bool
	drain  *time.Timer
}

// startCapturedStdout wires an owned pipe to cmd.Stdout, starts cmd through the
// platform process-tree guard, and closes the parent's copy of the write end.
// Closing that copy is what lets the reader see EOF once every writer is gone;
// cmd.Wait does not close files supplied by the caller.
func startCapturedStdout(cmd *exec.Cmd) (*capturedStdout, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = pw
	release, err := startSubprocess(cmd)
	if err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return nil, err
	}
	// The helper owns its own duplicate of pw. Keeping the parent's copy open
	// would prevent EOF even after the helper and every descendant exited.
	_ = pw.Close()
	c := &capturedStdout{read: pr, waitCh: make(chan error, 1)}
	go c.collect(cmd, release)
	return c, nil
}

// collect reaps the direct helper, tears down the descendants it left behind,
// and bounds how long the reader may keep waiting for a write end that escaped
// the process-tree guard.
func (c *capturedStdout) collect(cmd *exec.Cmd, release func()) {
	waitErr := cmd.Wait()
	// Wait has reaped the direct child; releasing the guard and killing the
	// leftover process group now terminates descendants that inherited stdout
	// and would otherwise keep the reader blocked until the context expires.
	release()
	killSubprocessDescendants(cmd)

	c.mu.Lock()
	if !c.closed {
		c.drain = time.AfterFunc(subprocessDrainTimeout, func() {
			c.expired.Store(true)
			_ = c.read.Close()
		})
	}
	c.mu.Unlock()
	c.waitCh <- waitErr
}

// drainExpired reports whether the bounded drain closed the read end because a
// writer escaped the process-tree guard. A read error observed afterwards is
// the tail of an otherwise successful capture, not a helper failure.
func (c *capturedStdout) drainExpired() bool {
	return c.expired.Load()
}

// finish closes the read end, stops the drain deadline, and returns the direct
// helper's wait error once it has been reaped. It must be called exactly once,
// after reading from the pipe has ended (normally at EOF, after a size-limit
// abort, or after context cancellation unwound the reader).
func (c *capturedStdout) finish() error {
	c.mu.Lock()
	c.closed = true
	if c.drain != nil {
		c.drain.Stop()
	}
	c.mu.Unlock()
	_ = c.read.Close()
	return <-c.waitCh
}
