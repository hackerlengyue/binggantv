//go:build windows

package epg

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestOpenReadShareDeleteOnWindowsLongPath(t *testing.T) {
	dir := t.TempDir()
	for len(dir) < 300 {
		dir = filepath.Join(dir, strings.Repeat("d", 60))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "guide.xmltv")
	if err := os.WriteFile(path, []byte("<tv/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := openReadShareDelete(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatalf("rename with active reader: %v", err)
	}
	if raw, err := io.ReadAll(file); err != nil || string(raw) != "<tv/>" {
		t.Fatalf("read after rename: %q, %v", raw, err)
	}
}

func TestICSReplaceWhileEarlierExportOpen(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const name = "kankan-epg-test.ics"
	dst, err := writeICSFileAtomic(root, name, "earlier")
	if err != nil {
		t.Fatal(err)
	}
	old, err := openReadShareDelete(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := writeICSFileAtomic(root, name, "new"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dst); err != nil || string(b) != "new" {
		t.Fatalf("new calendar = %s, %v", b, err)
	}
	if b, err := io.ReadAll(old); err != nil || string(b) != "earlier" {
		t.Fatalf("earlier calendar = %s, %v", b, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("calendar staging leftovers: %v %v", entries, err)
	}
}

func TestRequireRegularDiskHandleRejectsDirectoriesAndLinks(t *testing.T) {
	dir := t.TempDir()
	dirPath, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	dirHandle, err := windows.CreateFile(
		dirPath,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(dirHandle)
	if err := requireRegularDiskHandle(dirHandle); !errors.Is(err, errEPGNotRegularDisk) {
		t.Fatalf("directory handle error = %v, want errEPGNotRegularDisk", err)
	}

	path := filepath.Join(dir, "guide.xmltv")
	if err := os.WriteFile(path, []byte("<tv/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := openReadShareDelete(path)
	if err != nil {
		t.Fatalf("regular guide rejected: %v", err)
	}
	defer file.Close()
	if raw, err := io.ReadAll(file); err != nil || string(raw) != "<tv/>" {
		t.Fatalf("guide read = %q, %v", raw, err)
	}

	// A final-component symlink must be opened as the link itself and then
	// rejected, never followed to the target whose identity was validated.
	link := filepath.Join(dir, "guide-link.xmltv")
	if err := os.Symlink(path, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if linkFile, err := openReadShareDelete(link); err == nil {
		linkFile.Close()
		t.Fatal("reparse-point guide path was accepted")
	}
}
