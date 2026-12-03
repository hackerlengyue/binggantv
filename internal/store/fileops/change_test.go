package fileops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreNoClobberRestoresWhenDestinationFree(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup.jpg")
	dst := filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(src, []byte("backup-frame"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RestoreNoClobber(src, dst); err != nil {
		t.Fatalf("RestoreNoClobber = %v", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "backup-frame" {
		t.Fatalf("restored dst = %q, %v; want %q", got, err, "backup-frame")
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("src survived RestoreNoClobber: %v", err)
	}
}

func TestRestoreNoClobberDoesNotOverwriteExistingDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "backup.jpg")
	dst := filepath.Join(dir, "live.jpg")
	if err := os.WriteFile(src, []byte("backup-frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("newer-live-frame"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := RestoreNoClobber(src, dst)
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("RestoreNoClobber(collision) = %v, want os.ErrExist", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "newer-live-frame" {
		t.Fatalf("existing dst was modified: %q, %v", got, err)
	}
	if got, err := os.ReadFile(src); err != nil || string(got) != "backup-frame" {
		t.Fatalf("src was disturbed on collision: %q, %v", got, err)
	}
}

func TestAddWindowsLongPathPrefix(t *testing.T) {
	longSeg := strings.Repeat("a", 260)
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "short_drive_path_unchanged",
			in:   `C:\cache\thumb.jpg`,
			want: `C:\cache\thumb.jpg`,
		},
		{
			name: "long_drive_path_gets_extended_prefix",
			in:   `C:\` + longSeg + `\thumb.jpg`,
			want: `\\?\C:\` + longSeg + `\thumb.jpg`,
		},
		{
			name: "long_unc_path_gets_unc_extended_prefix",
			in:   `\\server\share\` + longSeg + `\thumb.jpg`,
			want: `\\?\UNC\server\share\` + longSeg + `\thumb.jpg`,
		},
		{
			name: "already_extended_path_preserved",
			in:   `\\?\C:\` + longSeg + `\thumb.jpg`,
			want: `\\?\C:\` + longSeg + `\thumb.jpg`,
		},
		{
			name: "device_namespace_path_preserved",
			in:   `\\.\` + longSeg,
			want: `\\.\` + longSeg,
		},
		{
			name: "nt_object_path_preserved",
			in:   `\??\C:\` + longSeg,
			want: `\??\C:\` + longSeg,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := addWindowsLongPathPrefix(tc.in); got != tc.want {
				t.Fatalf("addWindowsLongPathPrefix(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
