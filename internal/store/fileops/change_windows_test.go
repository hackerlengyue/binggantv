package fileops

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReplaceRequiresSameDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "Exports")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, "stage")
	if err := os.WriteFile(staged, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	// A file of the same name in the destination directory must never be
	// mistaken for the requested staging file.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "stage"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Replace(staged, filepath.Join(other, "backup")); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("publish across directories: %v", err)
	}
	alternate := filepath.Join(parent, "exports")
	if _, err := os.Stat(alternate); errors.Is(err, os.ErrNotExist) {
		// Case-sensitive NTFS can hold both spellings independently.
		if err := os.Mkdir(alternate, 0700); err != nil {
			t.Fatal(err)
		}
		if err := Replace(staged, filepath.Join(alternate, "backup")); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("published across case-sensitive directories: %v", err)
		}
		return
	} else if err != nil {
		t.Fatal(err)
	}
	if err := Replace(staged, filepath.Join(alternate, "backup")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "backup")); err != nil || string(b) != "new" {
		t.Fatalf("published file = %q, %v", b, err)
	}
}
