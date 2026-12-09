//go:build unix

package player

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"binggantv/internal/winproc"
)

var (
	ffmpegProcessGroups winproc.ProcessGroupRegistry

	// ffmpegSignalProcessGroup sends a signal to an owned FFmpeg process group. It
	// is a variable so tests can observe exactly which PGID cancellation targets
	// relative to reaping.
	ffmpegSignalProcessGroup = func(pgid int, sig syscall.Signal) error {
		return syscall.Kill(-pgid, sig)
	}
)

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

func startFFmpegHLSProcess(cmd *exec.Cmd) (func(), error) {
	return ffmpegProcessGroups.Start(cmd, func(c *exec.Cmd, onPGID func(int)) (int, func(func()) error, error) {
		return winproc.StartInSupervisedProcessGroup(c, ffmpegHLSPrivateCleanupDir(c), onPGID)
	})
}

func waitFFmpegHLSProcess(cmd *exec.Cmd, release func()) error {
	return ffmpegProcessGroups.Wait(cmd, release, nil)
}

func configureFFmpegProcess(cmd *exec.Cmd) {
	ffmpegProcessGroups.Configure(cmd, ffmpegWaitDelay, true, func(pgid int, sig syscall.Signal) error {
		return ffmpegSignalProcessGroup(pgid, sig)
	})
}
