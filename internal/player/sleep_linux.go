//go:build linux

package player

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"binggantv/internal/winproc"
)

var (
	linuxSleepStopGrace           = 500 * time.Millisecond
	linuxScreensaverResetInterval = 45 * time.Second
	linuxScreensaverReset         = func(ctx context.Context, bin string) error {
		return exec.CommandContext(ctx, bin, "reset").Run()
	}
	// linuxStartOwnedGroup is winproc.StartInOwnedProcessGroup, kept in a
	// variable so a Linux test can exercise a helper whose exit observation
	// fails (unreadable /proc, seccomp-blocked waitid).
	linuxStartOwnedGroup = winproc.StartInOwnedProcessGroup
)

func init() {
	sleepHolderStarter = startLinuxSleepHolder
}

// startLinuxStdinPipeHolder spawns a command-wrapping inhibitor (such as
// systemd-inhibit, gnome-session-inhibit, or kde-inhibit) whose child reads
// from a stdin pipe. Using cmd.StdinPipe lets exec.Cmd close the child-side
// descriptor on Start, and closeStdin closes the parent-side writer via
// sync.Once on both release and unexpected helper exit so no pipe FD leaks.
func startLinuxStdinPipeHolder(bin string, args ...string) (sleepHolder, error) {
	cmd := exec.Command(bin, args...)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	var closeOnce sync.Once
	closeStdin := func() {
		closeOnce.Do(func() {
			_ = stdinPipe.Close()
		})
	}
	// Own process group: a Ctrl-C aimed at a terminal running the app must not
	// take the helper down with it. The group is anchored by a separate owner
	// process whose PID is the PGID and stays unreaped until the helper has
	// exited and the group is torn down, so a timeout SIGKILL can never target
	// a recycled group — even when /proc is unreadable (seccomp, hidepid) and
	// the pre-reap exit observer cannot run. Its wait function publishes the
	// reap barrier only after cmd.Wait returned and the group is gone, never
	// while the helper is still alive.
	pgid, waitFn, err := linuxStartOwnedGroup(cmd, nil)
	if err != nil {
		closeStdin()
		// If a mocked start hook never attached cmd.Stdin, also close the
		// read end that cmd.StdinPipe attached to cmd.Stdin.
		if rc, ok := cmd.Stdin.(io.Closer); ok && cmd.Process == nil {
			_ = rc.Close()
		}
		return nil, err
	}
	guard := &sleepGroupGuard{pgid: pgid}
	killFn := func() {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return
		}
		// Kill the helper's entire process group on grace timeout so neither
		// the wrapper nor cat can remain orphaned. The guard refuses the signal
		// once the wait function has crossed the reap barrier, because -pgid
		// could then name a recycled group.
		err, armed := guard.beginKill(func(pgid int) error {
			return syscall.Kill(-pgid, syscall.SIGKILL)
		})
		if !armed {
			return
		}
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			_ = cmd.Process.Kill()
		}
	}
	// Closing our end reaches EOF in cat: the wrapper reaps cat and releases
	// the lock cleanly within linuxSleepStopGrace before any SIGKILL fallback.
	return newGracefulProcessSleepHolderWithWait(cmd, waitFn, closeStdin, closeStdin, linuxSleepStopGrace, killFn, guard.markReaping), nil
}

// startLinuxDesktopIdleHolder starts a best-effort desktop display-blanking
// inhibitor when a desktop helper is available in PATH. Failure or absence is
// non-fatal so headless and minimal Linux setups degrade gracefully.
func startLinuxDesktopIdleHolder(cat string) sleepHolder {
	if bin, err := externalLookPath("gnome-session-inhibit"); err == nil && bin != "" {
		if h, err := startLinuxStdinPipeHolder(bin,
			"--inhibit", "idle",
			"--app-id", "binggantv",
			"--reason", "Playing media",
			cat,
		); err == nil && h != nil {
			return h
		}
	}
	if bin, err := externalLookPath("kde-inhibit"); err == nil && bin != "" {
		if h, err := startLinuxStdinPipeHolder(bin,
			"--power",
			"--screenSaver",
			cat,
		); err == nil && h != nil {
			return h
		}
	}
	if bin, err := externalLookPath("xdg-screensaver"); err == nil && bin != "" {
		return newPeriodicSleepHolder(linuxScreensaverResetInterval, func(ctx context.Context) {
			_ = linuxScreensaverReset(ctx, bin)
		})
	}
	return nil
}

// startLinuxSleepHolder takes a logind inhibitor through "systemd-inhibit ... cat"
// and pairs it with a best-effort desktop idle inhibitor when present so display
// blanking is also suppressed on GNOME/KDE/X11 sessions. Without any inhibitor
// binary installed, acquiring is a no-op.
func startLinuxSleepHolder() (sleepHolder, error) {
	// cat is resolved to an absolute path, so the command token can never be
	// mistaken for an option of systemd-inhibit or a desktop inhibitor.
	cat := "cat"
	if p, err := externalLookPath("cat"); err == nil && p != "" {
		cat = p
	}

	var primary sleepHolder
	if bin, err := externalLookPath("systemd-inhibit"); err == nil && bin != "" {
		h, err := startLinuxStdinPipeHolder(bin,
			"--what=idle:sleep",
			"--mode=block",
			"--who=binggantv",
			"--why=Playing media",
			cat,
		)
		if err != nil {
			return nil, err
		}
		primary = h
	}

	desktop := startLinuxDesktopIdleHolder(cat)
	if primary != nil && desktop != nil {
		return newCompositeSleepHolder(primary, desktop), nil
	}
	if primary != nil {
		return primary, nil
	}
	if desktop != nil {
		return desktop, nil
	}
	return nil, nil
}
