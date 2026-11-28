package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRound56CodexDBAndDirPermissionsTightened(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}
	base := t.TempDir()
	appDir := filepath.Join(base, "kankan-secure")
	dbPath := filepath.Join(appDir, "kankan.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.SetSetting("k", "v"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	dirInfo, err := os.Stat(appDir)
	if err != nil {
		t.Fatalf("Stat dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("db dir perm = %04o, want 0700 (no group/other access)", perm)
	}
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		info, statErr := os.Stat(p)
		if statErr != nil {
			continue
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("%s perm = %04o, want 0600 (no group/other access)", filepath.Base(p), perm)
		}
	}
	_ = st.Close()

	// Pre-existing permissive files (0644) must be tightened to 0600 on reopen.
	if err := os.Chmod(dbPath, 0o644); err != nil {
		t.Fatalf("Chmod 0644: %v", err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat reopened db: %v", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("reopened db perm = %04o, want 0600", perm)
	}
}
