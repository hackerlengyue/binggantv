//go:build unix

package winproc

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"syscall"
	"time"
)

type groupPipe struct {
	child  *os.File
	parent *os.File
	copy   func() error
}

// startGroupCommand supplies files to os/exec so cmd.Wait can reap the direct
// child independently of the copiers. Descendants can inherit the pipes,
// so the caller kills the owned group before joining the copiers.
func startGroupCommand(cmd *exec.Cmd) (_ groupPipes, err error) {
	stdin, stdout, stderr := cmd.Stdin, cmd.Stdout, cmd.Stderr
	cancel := cmd.Cancel
	var ready chan struct{}
	var pipes groupPipes
	defer func() {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		for _, p := range pipes {
			_ = p.child.Close()
			if err != nil {
				_ = p.parent.Close()
			}
		}
		if ready != nil {
			if err != nil {
				cmd.Cancel = cancel
			}
			close(ready)
		}
	}()

	if _, file := stdin.(*os.File); stdin != nil && !file {
		r, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			return nil, pipeErr
		}
		pipes = append(pipes, groupPipe{child: r, parent: w, copy: func() error {
			_, err := io.Copy(w, stdin)
			if errors.Is(err, syscall.EPIPE) {
				return nil
			}
			return err
		}})
		cmd.Stdin = r
	}

	pipeOutput := func(writer io.Writer) (io.Writer, error) {
		if _, file := writer.(*os.File); writer == nil || file {
			return writer, nil
		}
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		pipes = append(pipes, groupPipe{child: w, parent: r, copy: func() error {
			_, err := io.Copy(writer, r)
			return err
		}})
		return w, nil
	}
	if cmd.Stdout, err = pipeOutput(stdout); err != nil {
		return nil, err
	}
	// Match os/exec's shared pipe for equal writers. Some writer values
	// cannot be compared, such as a writer implemented by a named slice.
	if stdout != nil && reflect.ValueOf(stdout).Comparable() && stdout == stderr {
		cmd.Stderr = cmd.Stdout
	} else if cmd.Stderr, err = pipeOutput(stderr); err != nil {
		return nil, err
	}
	if cancel != nil {
		ready = make(chan struct{})
		cmd.Cancel = func() error {
			// Start launches the context watcher before stdio is restored.
			<-ready
			return cancel()
		}
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	return pipes, nil
}

type groupPipes []groupPipe

func (pipes groupPipes) copy() <-chan error {
	if len(pipes) == 0 {
		return nil
	}
	done := make(chan error, len(pipes))
	for _, p := range pipes {
		go func() {
			err := p.copy()
			_ = p.parent.Close()
			done <- err
		}()
	}
	return done
}

func (pipes groupPipes) wait(done <-chan error, delay time.Duration) error {
	remaining := len(pipes)
	var err error
	record := func(copyErr error) {
		remaining--
		if err == nil {
			err = copyErr
		}
	}
	drain := func() {
		for remaining > 0 {
			select {
			case copyErr := <-done:
				record(copyErr)
			default:
				return
			}
		}
	}
	drain()
	if remaining == 0 {
		return err
	}
	var timeout <-chan time.Time
	if delay != 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		timeout = timer.C
	}
	for remaining > 0 {
		select {
		case copyErr := <-done:
			record(copyErr)
		case <-timeout:
			drain()
			if remaining == 0 {
				return err
			}
			for _, p := range pipes {
				_ = p.parent.Close()
			}
			for range remaining {
				<-done
			}
			return exec.ErrWaitDelay
		}
	}
	return err
}
