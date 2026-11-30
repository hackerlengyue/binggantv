//go:build windows

package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestQuarantineRetriesWindowsSharingViolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	for _, suffix := range []string{"", "-wal"} {
		if err := os.WriteFile(path+suffix, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	walPath, err := windows.UTF16PtrFromString(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(walPath, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	time.AfterFunc(40*time.Millisecond, func() { closed <- windows.CloseHandle(handle) })
	backup, err := quarantineDatabase(path)
	if closeErr := <-closed; closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(backup + "-wal"); err != nil || string(data) != "data" {
		t.Fatalf("quarantined WAL = %q, %v", data, err)
	}
}
