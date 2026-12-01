//go:build windows

package epg

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
