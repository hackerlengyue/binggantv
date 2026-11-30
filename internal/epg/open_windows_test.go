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
