//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package winproc

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIsEXEFileRequiresRegularFileUnix(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "ffmpeg.exe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if isEXEFile(fifo) {
		t.Fatalf("isEXEFile(%q) accepted a named pipe (FIFO)", fifo)
	}

	// Symlinks to regular executables (e.g., WinGet/Scoop shims) remain valid.
	target := filepath.Join(dir, "real-ffmpeg.exe")
	writeTestEXE(t, target)
	link := filepath.Join(dir, "link-ffmpeg.exe")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if !isEXEFile(link) {
		t.Fatalf("isEXEFile(%q) rejected symlink to regular file", link)
	}
}
