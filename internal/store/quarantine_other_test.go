//go:build !windows

package store

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func withQuarantineNativeRename(t *testing.T, fn func(string, string) error) {
	t.Helper()
	orig := quarantineNativeRenameFn
	quarantineNativeRenameFn = fn
	t.Cleanup(func() { quarantineNativeRenameFn = orig })
}

// TestQuarantineNeverReplacesConcurrentDestinationUnix is the Unix half of the Windows
// regression test with the same name: recovery and rollback must fail with os.ErrExist
// instead of renaming over a file that reappeared at the destination.
func TestQuarantineNeverReplacesConcurrentDestinationUnix(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "quarantined"), filepath.Join(dir, "active")
	for name, data := range map[string]string{src: "saved", dst: "active"} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := renameQuarantinedFile(src, dst); !errors.Is(err, os.ErrExist) {
		t.Fatalf("rename over an existing destination = %v, want os.ErrExist", err)
	}
	for name, want := range map[string]string{src: "saved", dst: "active"} {
		if b, err := os.ReadFile(name); err != nil || string(b) != want {
			t.Fatalf("%s = %s, %v; want %s", name, b, err, want)
		}
	}
}

// TestQuarantineMovesWithoutLeavingSourceUnix checks the no-replace move still moves: the
// destination receives the content and the source name disappears.
func TestQuarantineMovesWithoutLeavingSourceUnix(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "kept.db")
	if err := os.WriteFile(src, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := renameQuarantinedFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dst); err != nil || string(b) != "payload" {
		t.Fatalf("destination = %q, %v", b, err)
	}
	if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still exists: %v", err)
	}
}

// TestQuarantineUnsupportedRefusesMove verifies that when the kernel/filesystem lacks atomic
// no-replace rename, the move is refused with errors.ErrUnsupported and neither path is
// touched. The removed Lstat+Rename and Link+Remove fallbacks were racy: they could overwrite
// a destination or unlink a source that a concurrent opener had just replaced.
func TestQuarantineUnsupportedRefusesMove(t *testing.T) {
	for _, unsupported := range []error{
		syscall.ENOSYS, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.EINVAL,
	} {
		t.Run(unsupported.Error(), func(t *testing.T) {
			t.Run("existing destination", func(t *testing.T) {
				dir := t.TempDir()
				src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "kept.db")
				if err := os.WriteFile(src, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte("live"), 0600); err != nil {
					t.Fatal(err)
				}
				withQuarantineNativeRename(t, func(string, string) error { return unsupported })
				err := renameQuarantinedFile(src, dst)
				if !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("unsupported rename = %v, want errors.ErrUnsupported", err)
				}
				for name, want := range map[string]string{src: "corrupt", dst: "live"} {
					if b, err := os.ReadFile(name); err != nil || string(b) != want {
						t.Fatalf("%s = %q, %v; want %q (file must be untouched)", name, b, err, want)
					}
				}
			})

			t.Run("free destination", func(t *testing.T) {
				dir := t.TempDir()
				src, dst := filepath.Join(dir, "state.db"), filepath.Join(dir, "kept.db")
				if err := os.WriteFile(src, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
				withQuarantineNativeRename(t, func(string, string) error { return unsupported })
				err := renameQuarantinedFile(src, dst)
				if !errors.Is(err, errors.ErrUnsupported) {
					t.Fatalf("unsupported rename = %v, want errors.ErrUnsupported", err)
				}
				if b, err := os.ReadFile(src); err != nil || string(b) != "corrupt" {
					t.Fatalf("source = %q, %v; want it untouched", b, err)
				}
				if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("destination appeared despite refused move: %v", err)
				}
			})
		})
	}
}
