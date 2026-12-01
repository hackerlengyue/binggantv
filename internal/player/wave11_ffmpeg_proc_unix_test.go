//go:build unix

package player

import (
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"binggantv/internal/winproc"
)

func TestWave11FFmpegProcessConfigurationBeforeStart(t *testing.T) {
	configureFFmpegProcess(nil)
	cmd := exec.CommandContext(t.Context(), "/bin/sh")
	configureFFmpegProcess(cmd)
	if cmd.WaitDelay != ffmpegWaitDelay || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("configured wait delay=%v and process group=%+v", cmd.WaitDelay, cmd.SysProcAttr)
	}
	if err := cmd.Cancel(); err != nil {
		t.Errorf("cancel before start: %v", err)
	}
	cmd.Process = &os.Process{Pid: -1}
	if err := cmd.Cancel(); err != nil {
		t.Errorf("cancel with invalid PID: %v", err)
	}
}

func TestWave11FFmpegWaitKillsUnixDescendants(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	// The descendant inherits the write end, while os/exec has no pipe
	// copier for it. A root-only wait leaves the read end blocked.
	cmd := newFFmpegCommand(t.Context(), "/bin/sh", "-c", "sleep 30 >&3 &")
	cmd.ExtraFiles = []*os.File{writer}
	release, err := winproc.StartInKillOnCloseJob(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Cancel() }()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := waitFFmpegHLSProcess(cmd, release); err != nil {
		t.Fatal(err)
	}
	if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("descendant still owns the write end: %v", err)
	}
}
