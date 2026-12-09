//go:build unix

package winproc

import (
	"errors"
	"os"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSupervisorExecutablePathPrefersProcSelfExeOnLinux(t *testing.T) {
	t.Run("linux uses /proc/self/exe when executable", func(t *testing.T) {
		var probedPath string
		var probedMode uint32
		fallbackCalled := false
		got, err := supervisorExecutablePathWith(
			"linux",
			func(path string, mode uint32) error {
				probedPath = path
				probedMode = mode
				return nil
			},
			func() (string, error) {
				fallbackCalled = true
				return "/usr/bin/kankan (deleted)", nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != linuxProcSelfExe {
			t.Fatalf("path = %q, want %q", got, linuxProcSelfExe)
		}
		if probedPath != linuxProcSelfExe || probedMode != unix.X_OK {
			t.Fatalf("access probed (%q, %#x), want (%q, %#x)", probedPath, probedMode, linuxProcSelfExe, unix.X_OK)
		}
		if fallbackCalled {
			t.Fatal("os.Executable fallback should not run when /proc/self/exe is accessible")
		}
	})

	t.Run("linux falls back to os.Executable when /proc is unavailable", func(t *testing.T) {
		got, err := supervisorExecutablePathWith(
			"linux",
			func(string, uint32) error { return unix.ENOENT },
			func() (string, error) { return "/opt/kankan/kankan", nil },
		)
		if err != nil || got != "/opt/kankan/kankan" {
			t.Fatalf("fallback = (%q, %v), want (/opt/kankan/kankan, nil)", got, err)
		}
	})

	t.Run("non-linux skips /proc/self/exe and uses os.Executable", func(t *testing.T) {
		accessCalled := false
		got, err := supervisorExecutablePathWith(
			"darwin",
			func(string, uint32) error {
				accessCalled = true
				return nil
			},
			func() (string, error) { return "/Applications/Kankan.app/Contents/MacOS/kankan", nil },
		)
		if err != nil || got != "/Applications/Kankan.app/Contents/MacOS/kankan" {
			t.Fatalf("darwin = (%q, %v)", got, err)
		}
		if accessCalled {
			t.Fatal("non-linux should not probe /proc/self/exe")
		}
	})

	t.Run("fallback error propagates", func(t *testing.T) {
		wantErr := errors.New("executable unavailable")
		if _, err := supervisorExecutablePathWith(
			"linux",
			func(string, uint32) error { return unix.EACCES },
			func() (string, error) { return "", wantErr },
		); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("host supervisorExecutablePath returns valid executable", func(t *testing.T) {
		got, err := supervisorExecutablePath()
		if err != nil {
			t.Fatalf("supervisorExecutablePath() error: %v", err)
		}
		if runtime.GOOS == "linux" && unix.Access(linuxProcSelfExe, unix.X_OK) == nil && got != linuxProcSelfExe {
			t.Fatalf("linux supervisorExecutablePath() = %q, want %q", got, linuxProcSelfExe)
		}
		if info, statErr := os.Stat(got); statErr != nil || info.IsDir() {
			t.Fatalf("stat(%q) = (%v, %v), want executable file", got, info, statErr)
		}
	})
}
