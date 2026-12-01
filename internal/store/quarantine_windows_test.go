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
	assertOwnerOnly(t, filepath.Dir(backup), true)
	assertOwnerOnly(t, backup, false)
	assertOwnerOnly(t, backup+"-wal", false)
	if data, err := os.ReadFile(backup + "-wal"); err != nil || string(data) != "data" {
		t.Fatalf("quarantined WAL = %q, %v", data, err)
	}
}

func TestQuarantineNeverReplacesConcurrentDestination(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "quarantined"), filepath.Join(dir, "active")
	for name, data := range map[string]string{src: "saved", dst: "active"} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := renameQuarantinedFile(src, dst); err == nil {
		t.Fatal("overwrote concurrent destination")
	}
	for name, want := range map[string]string{src: "saved", dst: "active"} {
		if b, err := os.ReadFile(name); err != nil || string(b) != want {
			t.Fatalf("%s = %s, %v", name, b, err)
		}
	}
}

func TestWindowsExportRetriesScannerAndReplacesReadOnly(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "stage"), filepath.Join(dir, "export")
	for name, s := range map[string]string{src: "new", dst: "old"} {
		if err := os.WriteFile(name, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dst, 0444); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() { closed <- reader.Close() })
	err = PublishExportFile(src, dst)
	if closeErr := <-closed; closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dst); err != nil || string(b) != "new" {
		t.Fatalf("published = %s, %v", b, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("stage left behind: %v", err)
	}
}

func TestFailedWindowsExportPreservesExistingBackup(t *testing.T) {
	dir := t.TempDir()
	staged, backup := filepath.Join(dir, "stage"), filepath.Join(dir, "backup")
	if err := os.WriteFile(staged, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	handle, err := os.Open(staged) // no FILE_SHARE_DELETE
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	if err := PublishExportFile(staged, backup); err == nil {
		t.Fatal("published a locked staging file")
	}
	if b, err := os.ReadFile(backup); err != nil || string(b) != "old" {
		t.Fatalf("previous backup = %q, %v", b, err)
	}
}
