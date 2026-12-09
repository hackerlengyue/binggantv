//go:build unix

package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestCE63_OpenRegularNoFollowRejectsSymlinkToFIFOAndDirectFIFO proves that
// hashRegularDBFile and readOwnedCleanShutdownStamp never block on a FIFO or
// a symlink pointing to a FIFO (CE-6.3).
func TestCE63_OpenRegularNoFollowRejectsSymlinkToFIFOAndDirectFIFO(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "hang.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	linkPath := filepath.Join(dir, "db-link.sqlite")
	if err := os.Symlink(fifoPath, linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	// Create a real regular file to capture a plausible lstatInfo for the TOCTOU test.
	regPath := filepath.Join(dir, "real.sqlite")
	if err := os.WriteFile(regPath, []byte("placeholder"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	regInfo, err := os.Lstat(regPath)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}

	assertNoHang := func(name string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s hung on FIFO/symlink-to-FIFO (CE-6.3 regression)", name)
		}
	}

	assertNoHang("openRegularNoFollow(symlink->FIFO)", func() {
		f, err := openRegularNoFollow(linkPath)
		if err == nil {
			_ = f.Close()
			t.Errorf("openRegularNoFollow(%q) succeeded, want ELOOP/error", linkPath)
		}
	})
	assertNoHang("openRegularNoFollow(direct FIFO)", func() {
		f, err := openRegularNoFollow(fifoPath)
		if err == nil {
			_ = f.Close()
			t.Errorf("openRegularNoFollow(%q) succeeded on FIFO, want error", fifoPath)
		}
	})
	assertNoHang("hashRegularDBFile(symlink->FIFO)", func() {
		if _, _, _, err := hashRegularDBFile(linkPath, regInfo); err == nil {
			t.Error("hashRegularDBFile unexpectedly succeeded on symlink->FIFO")
		}
	})
	assertNoHang("hashRegularDBFile(direct FIFO)", func() {
		if _, _, _, err := hashRegularDBFile(fifoPath, regInfo); err == nil {
			t.Error("hashRegularDBFile unexpectedly succeeded on direct FIFO")
		}
	})
	assertNoHang("readOwnedCleanShutdownStamp(symlink->FIFO)", func() {
		if _, ok := readOwnedCleanShutdownStamp(linkPath); ok {
			t.Error("readOwnedCleanShutdownStamp unexpectedly accepted symlink->FIFO")
		}
	})
}
