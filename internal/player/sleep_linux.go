//go:build linux

package player

import (
	"context"
	"io"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

var (
	linuxSleepStopGrace           = 500 * time.Millisecond
	linuxScreensaverResetInterval = 45 * time.Second
	linuxScreensaverReset         = func(ctx context.Context, bin string) error {
		return exec.CommandContext(ctx, bin, "reset").Run()
	}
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
	// Own process group: a Ctrl-C aimed at a terminal running the app must not
	// take the helper down with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
	if err := sleepSpawn(cmd); err != nil {
		closeStdin()
		// If sleepSpawn was mocked without calling cmd.Start, also close the
		// read end that cmd.StdinPipe attached to cmd.Stdin.
		if rc, ok := cmd.Stdin.(io.Closer); ok && cmd.Process == nil {
			_ = rc.Close()
		}
		return nil, err
	}
	killFn := func() {
		if cmd.Process != nil {
			// Because Setpgid is set, kill the helper's entire process group on
			// grace timeout so neither the wrapper nor cat can remain orphaned.
			if cmd.Process.Pid > 0 {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			_ = cmd.Process.Kill()
		}
	}
	// Closing our end reaches EOF in cat: the wrapper reaps cat and releases
	// the lock cleanly within linuxSleepStopGrace before any SIGKILL fallback.
	return newGracefulProcessSleepHolder(cmd, closeStdin, closeStdin, linuxSleepStopGrace, killFn), nil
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
