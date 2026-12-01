package subtitle

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"binggantv/internal/winproc"
)

// subprocessDrainTimeout bounds a blocked read after the helper exits, when
// a descendant that escaped the process-tree guard can still hold stdout open.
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
	read   *os.File
	waitCh chan error

	mu           sync.Mutex
	helperExited bool
	reading      bool
	drainTimer   *time.Timer
	drainClosed  bool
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

// collect reaps the direct helper and bounds a read already in progress when
// the helper exits. An idle consumer starts its own deadline on its next read.
func (c *capturedStdout) collect(cmd *exec.Cmd, release func()) {
	waitErr := winproc.WaitInJob(cmd, release)
	// Wait has reaped the direct child; releasing the guard and killing the
	// leftover process group now terminates descendants that inherited stdout
	// and would otherwise keep the reader blocked until the context expires.
	killSubprocessDescendants(cmd)

	c.mu.Lock()
	c.helperExited = true
	if c.reading {
		c.armDrainDeadline()
	}
	c.mu.Unlock()
	c.waitCh <- waitErr
}

// armDrainDeadline requires c.mu. Pipes without deadline support are closed
// only if this same read is still pending when its timer fires.
func (c *capturedStdout) armDrainDeadline() {
	err := c.read.SetReadDeadline(time.Now().Add(subprocessDrainTimeout))
	if !errors.Is(err, os.ErrNoDeadline) {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(subprocessDrainTimeout, func() {
		c.mu.Lock()
		current := c.drainTimer == timer
		if current {
			c.drainClosed = true
		}
		c.mu.Unlock()
		if current {
			_ = c.Close()
		}
	})
	c.drainTimer = timer
}

// Read is used by a single consumer. Every post-exit read gets a fresh
// deadline, so time spent processing earlier output cannot consume its budget.
func (c *capturedStdout) Read(p []byte) (int, error) {
	c.mu.Lock()
	if c.drainClosed {
		c.mu.Unlock()
		return 0, io.EOF
	}
	c.reading = true
	if c.helperExited {
		c.armDrainDeadline()
	}
	c.mu.Unlock()

	n, err := c.read.Read(p)

	c.mu.Lock()
	c.reading = false
	if c.drainTimer != nil {
		c.drainTimer.Stop()
		c.drainTimer = nil
	}
	drainClosed := c.drainClosed
	c.mu.Unlock()
	if errors.Is(err, os.ErrDeadlineExceeded) || (drainClosed && errors.Is(err, os.ErrClosed)) {
		return n, io.EOF
	}
	return n, err
}

func (c *capturedStdout) Close() error {
	return c.read.Close()
}

// finish closes the read end and returns the helper's wait error. It must be
// called exactly once after the consumer stops reading.
func (c *capturedStdout) finish() error {
	_ = c.Close()
	return <-c.waitCh
}
