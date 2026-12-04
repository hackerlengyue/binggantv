//go:build unix

package player

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"binggantv/internal/winproc"
)

// ffmpegGroupGuard coordinates cmd.Cancel with the reaper. os/exec invokes
// Cancel after Wait has observed the command, and a raw SIGKILL to -pid at that
// point could reach a process group whose leader PID was already recycled by
// the OS. Cancel therefore signals the group only while the owned group owner
// is unreaped; waitFFmpegHLSProcess closes that window after group teardown and
// immediately before the owner is reaped. The group itself is anchored by
// winproc's separate unreaped owner process, so -pgid never names the direct
// helper's recyclable PID.
type ffmpegGroupGuard struct {
	mu      sync.Mutex
	pgid    int
	reaping bool
	waitFn  func(beforeReap func()) error
}

// ffmpegGroupGuards maps a started *exec.Cmd to its guard for the lifetime of
// the process. Commands started elsewhere in the package (for example through
// winproc.RunInProcessGroup) are absent; their Cancel path must not signal a
// process group at all.
var ffmpegGroupGuards sync.Map // *exec.Cmd -> *ffmpegGroupGuard

// ffmpegSignalProcessGroup sends a signal to an owned FFmpeg process group. It
// is a variable so tests can observe exactly which PGID cancellation targets
// relative to reaping.
var ffmpegSignalProcessGroup = func(pgid int, sig syscall.Signal) error {
	return syscall.Kill(-pgid, sig)
}

// ffmpegHLSPrivateCleanupDir returns cmd.Dir only when it names one of this
// relay's private kankan-hls-* temp directories, so a supervisor can never be
// asked to remove an arbitrary user directory. A relative path (for example
// from a relative TMPDIR) is resolved to an absolute path so supervisor
// validation accepts it.
func ffmpegHLSPrivateCleanupDir(cmd *exec.Cmd) string {
	if cmd == nil || cmd.Dir == "" {
		return ""
	}
	clean := filepath.Clean(cmd.Dir)
	if !strings.HasPrefix(filepath.Base(clean), "kankan-hls-") {
		return ""
	}
	if !filepath.IsAbs(clean) {
		if abs, err := filepath.Abs(clean); err == nil {
			clean = abs
		}
	}
	return clean
}

// startFFmpegHLSProcess starts a long-lived FFmpeg transmuxer inside a private
// process group anchored by winproc's unreaped owner process and watched by a
// lightweight lifetime-pipe supervisor so forced app exit (SIGKILL) terminates
// the process group and cleans up the session's private temp output directory.
// The returned release function preserves the StartInKillOnCloseJob contract
// used by the session lifecycle.
func startFFmpegHLSProcess(cmd *exec.Cmd) (func(), error) {
	if cmd == nil {
		return nil, errors.New("nil subprocess")
	}
	guard := &ffmpegGroupGuard{}
	ffmpegGroupGuards.Store(cmd, guard)
	pgid, waitFn, err := winproc.StartInSupervisedProcessGroup(cmd, ffmpegHLSPrivateCleanupDir(cmd), func(ownerPGID int) {
		guard.mu.Lock()
		guard.pgid = ownerPGID
		guard.mu.Unlock()
	})
	if err != nil {
		ffmpegGroupGuards.Delete(cmd)
		return nil, err
	}
	guard.mu.Lock()
	if guard.pgid == 0 {
		guard.pgid = pgid
	}
	guard.waitFn = waitFn
	guard.mu.Unlock()
	return func() {}, nil
}

// waitFFmpegHLSProcess tears down the owned process group after the direct
// helper exits, then reaps the owner. The reaping flag is published after the
// group is gone and before owner.Wait, so a late cmd.Cancel can no longer
// target the group ID.
func waitFFmpegHLSProcess(cmd *exec.Cmd, release func()) error {
	if release != nil {
		defer release()
	}
	if cmd == nil {
		return winproc.WaitInProcessGroup(cmd)
	}
	var waitFn func(beforeReap func()) error
	if entry, ok := ffmpegGroupGuards.Load(cmd); ok {
		guard := entry.(*ffmpegGroupGuard)
		guard.mu.Lock()
		waitFn = guard.waitFn
		guard.mu.Unlock()
	}
	var err error
	if waitFn != nil {
		err = waitFn(func() {
			if entry, ok := ffmpegGroupGuards.Load(cmd); ok {
				guard := entry.(*ffmpegGroupGuard)
				guard.mu.Lock()
				guard.reaping = true
				guard.mu.Unlock()
			}
		})
	} else {
		err = winproc.WaitInProcessGroup(cmd)
	}
	ffmpegGroupGuards.Delete(cmd)
	return err
}

func configureFFmpegProcess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.WaitDelay <= 0 {
		cmd.WaitDelay = ffmpegWaitDelay
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		entry, ok := ffmpegGroupGuards.Load(cmd)
		if !ok {
			// The command was never started through startFFmpegHLSProcess, or
			// its group has already been reaped. Only the direct helper can be
			// signaled safely; os.Process.Kill reports os.ErrProcessDone once
			// cmd.Wait has reaped it.
			return cmd.Process.Kill()
		}
		guard := entry.(*ffmpegGroupGuard)
		guard.mu.Lock()
		if guard.reaping {
			guard.mu.Unlock()
			return cmd.Process.Kill()
		}
		pgid := guard.pgid
		if pgid <= 0 {
			pgid = cmd.Process.Pid
		}
		err := ffmpegSignalProcessGroup(pgid, syscall.SIGKILL)
		guard.mu.Unlock()
		if err == nil {
			return nil
		}
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return cmd.Process.Kill()
	}
}
