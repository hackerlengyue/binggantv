package preview

import (
	"errors"
	"image"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"

	"binggantv/internal/winproc"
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
	for _, errno := range []error{
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_DELETE_PENDING,
		windows.ERROR_ACCESS_DENIED,
	} {
		attempts := 0
		err := winproc.RetrySharingViolation(func() error {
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
	err := winproc.RetrySharingViolation(func() error {
		attempts++
		return os.ErrNotExist
	})
	if !errors.Is(err, os.ErrNotExist) || attempts != 1 {
		t.Errorf("nontransient error: attempts=%d, err=%v", attempts, err)
	}
}

func TestWindowsWriteLogoFileAtomicReplacesReadOnlyFile(t *testing.T) {
	dir := t.TempDir()
	const base = "channel.png"
	path, err := writeLogoFileAtomic(dir, base, []byte("old logo"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	if got, err := writeLogoFileAtomic(dir, base, []byte("new logo")); err != nil || got != path {
		t.Fatalf("replacing read-only logo: path = %q, want %q, err = %v", got, path, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "new logo" {
		t.Fatalf("replacement contents = %q, err = %v", data, err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm()&0o200 == 0 {
		t.Fatalf("replacement mode = %v, want writable", info.Mode())
	}
}

func TestWindowsThumbnailReplacesBrieflyLockedDestination(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	dest := m.diskPath("station")
	temp := filepath.Join(dir, ".tmp-station.jpg")
	for p, value := range map[string]string{dest: "old", temp: "new"} {
		if err := os.WriteFile(p, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reader, err := os.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	timer := time.AfterFunc(25*time.Millisecond, func() { _ = reader.Close() })
	defer timer.Stop()
	path, ok := m.commitDiskThumbIfGen("station", image.NewRGBA(image.Rect(0, 0, 2, 2)), temp, 2, 2, m.gen)
	if !ok || path != dest {
		t.Fatalf("published %q, %v", path, ok)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "new" {
		t.Fatalf("published data %q, %v", data, err)
	}
}

func TestWindowsStoreMemThumbRetriesSharingViolation(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()
		const key = "locked-thumbnail"
		dest := m.diskPath(key)
		staged := filepath.Join(dir, ".tmp-locked.jpg")
		for path, data := range map[string]string{dest: "old", staged: "new"} {
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		name, err := windows.UTF16PtrFromString(staged)
		if err != nil {
			t.Fatal(err)
		}
		// Hold a reader that refuses deletion of the staged file. This also
		// blocks rename on NTFS volumes supporting POSIX replacement of dest.
		handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if handle != windows.InvalidHandle {
				_ = windows.CloseHandle(handle)
			}
		}()
		if err := os.Rename(staged, dest); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("rename with held reader = %v, want a transient sharing error", err)
		}

		img := image.NewRGBA(image.Rect(0, 0, 2, 2))
		done := make(chan struct{})
		go func() {
			m.storeMemThumb(key, img, staged)
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("thumbnail publication gave up on the first sharing error")
		default:
		}
		if err := windows.CloseHandle(handle); err != nil {
			t.Fatal(err)
		}
		handle = windows.InvalidHandle
		<-done
		if data, err := os.ReadFile(dest); err != nil || string(data) != "new" {
			t.Fatalf("published disk thumbnail = %q, %v", data, err)
		}
		if got, ok := m.GetMemoryThumbnail(key); !ok || got != img {
			t.Fatal("replacement thumbnail missing from memory")
		}
	})
}
