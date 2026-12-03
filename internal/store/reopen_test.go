package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ncruces/go-sqlite3"
)

func TestStoreReopensWithConfiguredPragmas(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state #100%.db")
	st, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSetting("name", "saved"); err != nil {
		t.Fatal(err)
	}
	st.db.SetMaxIdleConns(0) // force new physical connections
	for pragma, want := range map[string]string{"journal_mode": "wal", "busy_timeout": "5000", "synchronous": "1", "temp_store": "2"} {
		var got string
		if err := st.db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
			t.Fatalf("reopened %s = %s, %v; want %s", pragma, got, err, want)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if value, found, err := reopened.GetSetting("name"); err != nil || !found || value != "saved" {
		t.Fatalf("reopened setting = %q, %v, %v", value, found, err)
	}
}

func TestQuarantineRequiresSQLiteCorruptionCode(t *testing.T) {
	if isSQLiteCorruptError(&os.PathError{Op: "open", Path: "not a database", Err: os.ErrPermission}) || isSQLiteCorruptError(errors.New("sqlite_corrupt in a path")) {
		t.Fatal("filesystem error classified as corruption")
	}
	for _, err := range []error{sqlite3.CORRUPT, sqlite3.NOTADB} {
		if !isSQLiteCorruptError(fmt.Errorf("open: %w", err)) {
			t.Fatalf("missed %v", err)
		}
	}
}

func TestBackupFromWindowsTextEditor(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	data, err := s.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportBackup(append([]byte("\ufeff\r\n"), data...), BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`C:\foo\AUX.ts`, "file:///C:/list.txt%3Adata", "file://nas/pipe/file", "file:///C:/folder/%2E%2E/file"} {
		if isBackupLocalMediaURL(raw) {
			t.Errorf("restore accepted %q", raw)
		}
	}
}

func TestRepeatedCloseLeavesFormerDatabaseDirectoryAlone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("repeated Close recreated previous path: %v", err)
	}
}

func TestConcurrentOpenRecoversOnlyOnce(t *testing.T) {
	p := filepath.Join(t.TempDir(), "db")
	if err := os.WriteFile(p, []byte("damaged database data"), 0600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		store  *Store
		backup string
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 4)
	for range cap(results) {
		go func() { <-start; s, b, err := OpenOrRecover(p); results <- result{s, b, err} }()
	}
	close(start)
	count := 0
	for range cap(results) {
		r := <-results
		if r.err != nil {
			t.Errorf("open: %v", r.err)
			continue
		}
		t.Cleanup(func() { r.store.Close() })
		if r.backup != "" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("quarantines = %d", count)
	}
}

func TestUpgradedSchemaRecreatesBrowserBookmarkIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgraded-index.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a database last opened by a build that created user_version 4
	// before the bookmark index was added.
	if _, err := st.db.Exec(`DROP INDEX idx_browser_bookmarks_active`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if _, err := st.db.Exec(`PRAGMA user_version = 4`); err != nil {
		t.Fatalf("mark schema: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	var name string
	if err := reopened.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_browser_bookmarks_active'`).Scan(&name); err != nil {
		t.Fatalf("bookmark index missing after reopening an upgraded schema: %v", err)
	}
}
