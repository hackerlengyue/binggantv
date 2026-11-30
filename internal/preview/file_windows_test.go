package preview

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsPreviewSubprocessSuppressesConsole(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "ffmpeg.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
	configureSubprocess(cmd)
	const wantFlags = windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW
	if !cmd.SysProcAttr.HideWindow || cmd.SysProcAttr.CreationFlags != wantFlags {
		t.Fatalf("subprocess attributes = %+v, want hidden with flags %#x", cmd.SysProcAttr, wantFlags)
	}
}

func TestWindowsLogoReaderSharesDeleteOnLongPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 120), strings.Repeat("b", 120))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path, err := writeLogoFileAtomic(dir, customLogoStem(NormalizeLogoKey("Test Channel"))+".png", []byte("displayed logo"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := openPreviewFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := DeleteCustomChannelLogo("Test Channel", dir); err != nil {
		t.Fatalf("delete during read: %v", err)
	}
	if data, err := io.ReadAll(f); err != nil || string(data) != "displayed logo" {
		t.Fatalf("reading from the open handle after delete: %q, %v", data, err)
	}
}

func TestWindowsLogoFileChangeRetriesSharingErrors(t *testing.T) {
	for _, errno := range []error{windows.ERROR_SHARING_VIOLATION, windows.ERROR_ACCESS_DENIED} {
		attempts := 0
		err := retryLogoFileChange(func() error {
			attempts++
			if attempts == 1 {
				return &os.LinkError{Op: "rename", Err: errno}
			}
			return nil
		})
		if err != nil || attempts != 2 {
			t.Errorf("retry after %v: attempts=%d, err=%v", errno, attempts, err)
		}
	}
	attempts := 0
	err := retryLogoFileChange(func() error {
		attempts++
		return os.ErrNotExist
	})
	if !errors.Is(err, os.ErrNotExist) || attempts != 1 {
		t.Errorf("nontransient error: attempts=%d, err=%v", attempts, err)
	}
}
