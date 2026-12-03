//go:build windows

package epg

// Codex Review #5 regression tests: Windows file identity must use the 128-bit
// FILE_ID_INFO form and must never accept a legacy identity that cannot
// distinguish two objects, and calendar creation must capture identity from
// the creation handle itself.

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestCodex5LegacyFileIDRejectsUnreliableIdentities(t *testing.T) {
	cases := []struct {
		name  string
		info  windows.ByHandleFileInformation
		valid bool
	}{
		{
			name:  "refs sentinel",
			info:  windows.ByHandleFileInformation{VolumeSerialNumber: 7, FileIndexHigh: 0xFFFFFFFF, FileIndexLow: 0xFFFFFFFF},
			valid: false,
		},
		{
			name:  "all zero",
			info:  windows.ByHandleFileInformation{},
			valid: false,
		},
		{
			// A present volume serial number must not make an all-zero file
			// index trustworthy: every object on that volume would compare equal.
			name:  "zero file index despite volume serial",
			info:  windows.ByHandleFileInformation{VolumeSerialNumber: 7, FileIndexHigh: 0, FileIndexLow: 0},
			valid: false,
		},
		{
			name:  "legacy index",
			info:  windows.ByHandleFileInformation{VolumeSerialNumber: 7, FileIndexHigh: 1, FileIndexLow: 2},
			valid: true,
		},
	}
	for _, tc := range cases {
		if got := legacyFileIDReliable(tc.info); got != tc.valid {
			t.Fatalf("%s: legacyFileIDReliable(%+v) = %v, want %v", tc.name, tc.info, got, tc.valid)
		}
	}
}

func TestCodex5WindowsFileIdentityMatchesOpenHandle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "guide-identity")
	if err := os.WriteFile(path, []byte("guide"), 0o600); err != nil {
		t.Fatal(err)
	}
	captured, present, err := captureFileIdentity(path)
	if err != nil || !present {
		t.Fatalf("captureFileIdentity = (%+v, %v, %v)", captured, present, err)
	}
	file, err := openReadShareDelete(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	opened, err := fileIdentityFromFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !sameWindowsFileID(captured, opened) {
		t.Fatalf("identity from path %+v differs from the open handle %+v", captured, opened)
	}
}

func TestCodex5CalendarCreationIdentityComesFromCreationHandle(t *testing.T) {
	parent := t.TempDir()
	root, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	createdID, err := createCalendarDirIn(root, "codex5-child")
	if err != nil {
		t.Fatalf("createCalendarDirIn: %v", err)
	}
	handle, openedID, err := calendarOpenChildHandle(root, "codex5-child", windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL)
	if err != nil {
		t.Fatalf("open created child: %v", err)
	}
	defer windows.CloseHandle(handle)
	if !sameWindowsFileID(createdID, openedID) {
		t.Fatalf("creation-handle identity %+v differs from the reopened child %+v", createdID, openedID)
	}
}
