package store

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"

	"binggantv/internal/model"
)

func TestOpenOrRecoverCleanShutdownSkipsFullQuickCheck(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clean-reopen.db")

	// Initial open on a new database has no stamp, so it runs full quick_check.
	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	st, backup, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("initial OpenOrRecover: %v", err)
	}
	if backup != "" {
		t.Fatalf("unexpected quarantine backup on fresh db: %q", backup)
	}
	if fullQuickCheckRuns.Load() != beforeFull+1 {
		t.Fatalf("initial open fullQuickCheckRuns delta = %d, want 1", fullQuickCheckRuns.Load()-beforeFull)
	}
	if fastVerifyRuns.Load() != beforeFast {
		t.Fatalf("initial open fastVerifyRuns delta = %d, want 0", fastVerifyRuns.Load()-beforeFast)
	}

	if err := st.SetSetting("clean_key", "clean_value"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	stampPath := cleanShutdownStampPath(dbPath)
	if _, err := os.Lstat(stampPath); err != nil {
		t.Fatalf("expected clean-shutdown stamp after Close: %v", err)
	}

	// Clean reopen via OpenOrRecover must take the O(1) fast path and consume the stamp.
	beforeFull = fullQuickCheckRuns.Load()
	beforeFast = fastVerifyRuns.Load()
	reopened, backup, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("clean reopen OpenOrRecover: %v", err)
	}
	defer reopened.Close()
	if backup != "" {
		t.Fatalf("unexpected quarantine backup on clean reopen: %q", backup)
	}
	if fullQuickCheckRuns.Load() != beforeFull {
		t.Fatalf("clean reopen ran full PRAGMA quick_check(1): delta = %d, want 0", fullQuickCheckRuns.Load()-beforeFull)
	}
	if fastVerifyRuns.Load() != beforeFast+1 {
		t.Fatalf("clean reopen fastVerifyRuns delta = %d, want 1", fastVerifyRuns.Load()-beforeFast)
	}
	if _, err := os.Lstat(stampPath); !os.IsNotExist(err) {
		t.Fatalf("clean-shutdown stamp must be consumed while DB is open, got err=%v", err)
	}

	val, found, err := reopened.GetSetting("clean_key")
	if err != nil || !found || val != "clean_value" {
		t.Fatalf("GetSetting after clean reopen = (%q, %v, %v), want (clean_value, true, nil)", val, found, err)
	}
}

func TestDirectOpenAlwaysRunsFullQuickCheckAndClearsStamp(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "direct-open.db")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.SetSetting("k", "v"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	stampPath := cleanShutdownStampPath(dbPath)
	if _, err := os.Lstat(stampPath); err != nil {
		t.Fatalf("expected stamp after Close: %v", err)
	}

	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer reopened.Close()
	if fullQuickCheckRuns.Load() != beforeFull+1 {
		t.Fatalf("Open must always run full quick_check: delta = %d, want 1", fullQuickCheckRuns.Load()-beforeFull)
	}
	if fastVerifyRuns.Load() != beforeFast {
		t.Fatalf("Open must not take fast verify path: delta = %d, want 0", fastVerifyRuns.Load()-beforeFast)
	}
	if _, err := os.Lstat(stampPath); !os.IsNotExist(err) {
		t.Fatalf("Open must remove stale clean stamp while DB is open, got err=%v", err)
	}
}

func TestOpenOrRecoverCrashOrPendingWALForcesFullQuickCheck(t *testing.T) {
	t.Run("simulated crash without Close", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "crash.db")
		st, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover: %v", err)
		}
		if err := st.SetSetting("before_crash", "1"); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		// Simulate process crash: close underlying sql.DB without Store.Close()
		// so WAL is not checkpointed cleanly and no .clean stamp is written.
		if err := st.db.Close(); err != nil {
			t.Fatalf("raw db.Close: %v", err)
		}
		st.releaseSettingsVersionRef()
		releaseCleanStampOpenWithoutStamp(st.cleanLock, st.path)
		st.cleanLock = nil

		beforeFull := fullQuickCheckRuns.Load()
		beforeFast := fastVerifyRuns.Load()
		reopened, backup, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover after crash: %v", err)
		}
		defer reopened.Close()
		if backup != "" {
			t.Fatalf("unexpected quarantine on valid DB after crash: %q", backup)
		}
		if fullQuickCheckRuns.Load() != beforeFull+1 {
			t.Fatalf("crash recovery fullQuickCheckRuns delta = %d, want 1", fullQuickCheckRuns.Load()-beforeFull)
		}
		if fastVerifyRuns.Load() != beforeFast {
			t.Fatalf("crash recovery fastVerifyRuns delta = %d, want 0", fastVerifyRuns.Load()-beforeFast)
		}
	})

	t.Run("non-empty WAL invalidates clean stamp", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "pending-wal.db")
		st, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover: %v", err)
		}
		if err := st.SetSetting("k", "v"); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Plant a non-empty WAL sidecar (zeros are ignored by SQLite recovery, but non-zero size
		// must fail-closed and force a full quick_check).
		if err := os.WriteFile(dbPath+"-wal", make([]byte, 32), 0o600); err != nil {
			t.Fatalf("WriteFile -wal: %v", err)
		}

		beforeFull := fullQuickCheckRuns.Load()
		beforeFast := fastVerifyRuns.Load()
		reopened, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover with non-empty WAL: %v", err)
		}
		defer reopened.Close()
		if fullQuickCheckRuns.Load() != beforeFull+1 {
			t.Fatalf("non-empty WAL fullQuickCheckRuns delta = %d, want 1", fullQuickCheckRuns.Load()-beforeFull)
		}
		if fastVerifyRuns.Load() != beforeFast {
			t.Fatalf("non-empty WAL fastVerifyRuns delta = %d, want 0", fastVerifyRuns.Load()-beforeFast)
		}
	})

	t.Run("malformed clean stamp falls back to full quick_check", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "bad-stamp.db")
		st, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := os.WriteFile(cleanShutdownStampPath(dbPath), []byte("corrupt stamp\n"), 0o600); err != nil {
			t.Fatalf("WriteFile stamp: %v", err)
		}

		beforeFull := fullQuickCheckRuns.Load()
		beforeFast := fastVerifyRuns.Load()
		reopened, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover with bad stamp: %v", err)
		}
		defer reopened.Close()
		if fullQuickCheckRuns.Load() != beforeFull+1 {
			t.Fatalf("malformed stamp fullQuickCheckRuns delta = %d, want 1", fullQuickCheckRuns.Load()-beforeFull)
		}
		if fastVerifyRuns.Load() != beforeFast {
			t.Fatalf("malformed stamp fastVerifyRuns delta = %d, want 0", fastVerifyRuns.Load()-beforeFast)
		}
	})

	t.Run("legacy v1 stamp fails closed and runs full quick_check", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy-v1-stamp.db")
		st, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		info, err := os.Stat(dbPath)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		v1Stamp := fmt.Sprintf("v1 %d %d\n", info.Size(), info.ModTime().UnixNano())
		if err := os.WriteFile(cleanShutdownStampPath(dbPath), []byte(v1Stamp), 0o600); err != nil {
			t.Fatalf("WriteFile v1 stamp: %v", err)
		}

		beforeFull := fullQuickCheckRuns.Load()
		beforeFast := fastVerifyRuns.Load()
		reopened, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover with v1 stamp: %v", err)
		}
		defer reopened.Close()
		if fullQuickCheckRuns.Load() != beforeFull+1 {
			t.Fatalf("legacy v1 stamp fullQuickCheckRuns delta = %d, want 1", fullQuickCheckRuns.Load()-beforeFull)
		}
		if fastVerifyRuns.Load() != beforeFast {
			t.Fatalf("legacy v1 stamp fastVerifyRuns delta = %d, want 0", fastVerifyRuns.Load()-beforeFast)
		}
	})
}

func TestOpenOrRecoverDetectsExternalCorruptionAfterCleanClose(t *testing.T) {
	t.Run("same-size data page corruption with changed mtime", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "corrupt-mtime.db")
		st, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover: %v", err)
		}
		// Write enough rows to guarantee multiple B-tree pages.
		payload := string(bytes.Repeat([]byte("A"), 2048))
		for i := range 20 {
			if err := st.SetSetting("pad_"+string(rune('a'+i)), payload); err != nil {
				t.Fatalf("SetSetting: %v", err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		info, err := os.Stat(dbPath)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		raw, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		// Corrupt the last 4KB page in-place (preserving exact file size) and bump mtime.
		if len(raw) < 8192 {
			t.Fatalf("expected multi-page DB, got %d bytes", len(raw))
		}
		for i := len(raw) - 4096; i < len(raw); i++ {
			raw[i] = 0xFF
		}
		if err := os.WriteFile(dbPath, raw, 0o600); err != nil {
			t.Fatalf("WriteFile corrupt: %v", err)
		}
		newTime := info.ModTime().Add(2 * time.Second)
		if err := os.Chtimes(dbPath, newTime, newTime); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}

		beforeFull := fullQuickCheckRuns.Load()
		recovered, backup, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover on corrupt DB: %v", err)
		}
		defer recovered.Close()
		if backup == "" {
			t.Fatal("expected corrupt DB to be quarantined and recovered")
		}
		if fullQuickCheckRuns.Load() <= beforeFull {
			t.Fatal("expected full PRAGMA quick_check(1) to run on mtime-mismatched DB")
		}
		if _, err := os.Lstat(cleanShutdownStampPath(dbPath)); !os.IsNotExist(err) {
			t.Fatalf("expected no stale clean stamp after recovery, err=%v", err)
		}
	})

	t.Run("header corruption with identical size and mtime via Chtimes", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "corrupt-header-same-stat.db")
		st, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover: %v", err)
		}
		if err := st.SetSetting("k", "v"); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		info, err := os.Stat(dbPath)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		raw, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		// Overwrite SQLite 100-byte header with garbage while preserving exact size & mtime.
		copy(raw[:100], bytes.Repeat([]byte{0xDE, 0xAD}, 50))
		if err := os.WriteFile(dbPath, raw, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chtimes(dbPath, info.ModTime(), info.ModTime()); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}

		recovered, backup, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover on header-corrupt DB: %v", err)
		}
		defer recovered.Close()
		if backup == "" {
			t.Fatal("expected header-corrupt DB (with preserved size+mtime) to be quarantined and recovered")
		}
	})

	t.Run("page 1 schema corruption with intact header and identical size+mtime", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "corrupt-page1-same-stat.db")
		st, _, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover: %v", err)
		}
		if err := st.SetSetting("k", "v"); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		info, err := os.Stat(dbPath)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		raw, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		// Keep the 100-byte SQLite header intact, but corrupt page 1's B-tree header & cells
		// (bytes 100..512) and restore exact mtime via Chtimes.
		for i := 100; i < 512 && i < len(raw); i++ {
			raw[i] = 0xFF
		}
		if err := os.WriteFile(dbPath, raw, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chtimes(dbPath, info.ModTime(), info.ModTime()); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}

		recovered, backup, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover on page-1-corrupt DB: %v", err)
		}
		defer recovered.Close()
		if backup == "" {
			t.Fatal("expected page-1-corrupt DB (with preserved size+mtime) to be quarantined and recovered")
		}
	})
}

func TestCleanShutdownStampOnlyWrittenWhenLastHandleCloses(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "two-handles.db")
	s1, _, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("open s1: %v", err)
	}
	s2, _, err := OpenOrRecover(dbPath)
	if err != nil {
		_ = s1.Close()
		t.Fatalf("open s2: %v", err)
	}
	if err := s1.Close(); err != nil {
		_ = s2.Close()
		t.Fatalf("close s1: %v", err)
	}
	if _, err := os.Lstat(cleanShutdownStampPath(dbPath)); !os.IsNotExist(err) {
		_ = s2.Close()
		t.Fatalf("stamp must not be written while another handle is open, got err=%v", err)
	}
	if err := s2.Close(); err != nil {
		t.Fatalf("close s2: %v", err)
	}
	if _, err := os.Lstat(cleanShutdownStampPath(dbPath)); err != nil {
		t.Fatalf("expected stamp after last handle closed: %v", err)
	}

	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	s3, _, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("reopen s3: %v", err)
	}
	defer s3.Close()
	if fullQuickCheckRuns.Load() != beforeFull || fastVerifyRuns.Load() != beforeFast+1 {
		t.Fatalf("expected fast reopen after last handle closed (full delta=%d, fast delta=%d)",
			fullQuickCheckRuns.Load()-beforeFull, fastVerifyRuns.Load()-beforeFast)
	}
}

func TestCleanShutdownStampIgnoresSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks")
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "symlink-stamp.db")
	st, _, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	stampPath := cleanShutdownStampPath(dbPath)
	if err := os.Remove(stampPath); err != nil {
		t.Fatalf("Remove stamp: %v", err)
	}
	target := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(target, []byte("untouched"), 0o644); err != nil {
		t.Fatalf("WriteFile target: %v", err)
	}
	if err := os.Symlink(target, stampPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	beforeFull := fullQuickCheckRuns.Load()
	reopened, _, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover with symlink stamp: %v", err)
	}
	if fullQuickCheckRuns.Load() != beforeFull+1 {
		_ = reopened.Close()
		t.Fatalf("symlink stamp must fall back to full quick_check: delta = %d, want 1", fullQuickCheckRuns.Load()-beforeFull)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "untouched" {
		t.Fatalf("symlink target was modified: %q, %v", got, err)
	}
}

func TestOpenOrRecoverDetectsFavoritesBTreeCorruptionWithIdenticalStat(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "corrupt-favorites-same-stat.db")
	st, _, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover: %v", err)
	}
	// Insert enough favorites with recognizable markers so the favorites table occupies
	// dedicated B-tree pages outside page 1.
	const marker = "FAV_BTREE_CORRUPT_MARKER_"
	pad := string(bytes.Repeat([]byte("F"), 1024))
	for i := range 24 {
		ch := model.Channel{
			model.KeyName: fmt.Sprintf("%s%02d", marker, i),
			model.KeyURL:  fmt.Sprintf("http://example.invalid/live/%s%02d/%s", marker, i, pad),
		}
		key := ch.RecomputeKey()
		if err := st.UpsertFavorite(model.Favorite{
			Key:       key,
			Channel:   ch,
			Seq:       i,
			CreatedAt: time.Unix(1700000000+int64(i), 0),
		}); err != nil {
			_ = st.Close()
			t.Fatalf("UpsertFavorite(%d): %v", i, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	stampPath := cleanShutdownStampPath(dbPath)
	if _, err := os.Lstat(stampPath); err != nil {
		t.Fatalf("expected v2 clean-shutdown stamp after Close: %v", err)
	}

	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	const pageSize = 4096
	markerIdx := bytes.Index(raw[pageSize:], []byte(marker))
	if markerIdx < 0 {
		t.Fatalf("could not locate favorites marker beyond page 1 (db size=%d)", len(raw))
	}
	pageStart := ((pageSize + markerIdx) / pageSize) * pageSize
	if pageStart < pageSize || pageStart+pageSize > len(raw) {
		t.Fatalf("unexpected favorites page offset %d (db size=%d)", pageStart, len(raw))
	}
	// Corrupt the favorites B-tree page header and cell pointers in-place, keeping
	// page 1 (SQLite header + sqlite_master), total file size, and mtime identical.
	for i := pageStart; i < pageStart+256; i++ {
		raw[i] = 0xFF
	}
	if err := os.WriteFile(dbPath, raw, 0o600); err != nil {
		t.Fatalf("WriteFile corrupt favorites page: %v", err)
	}
	if err := os.Chtimes(dbPath, info.ModTime(), info.ModTime()); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	afterInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat after corrupt: %v", err)
	}
	if afterInfo.Size() != info.Size() || afterInfo.ModTime().UnixNano() != info.ModTime().UnixNano() {
		t.Fatalf("expected identical size+mtime after in-place corruption: before=(%d,%d) after=(%d,%d)",
			info.Size(), info.ModTime().UnixNano(), afterInfo.Size(), afterInfo.ModTime().UnixNano())
	}

	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	recovered, backup, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover on favorites-corrupt DB: %v", err)
	}
	defer recovered.Close()
	if backup == "" {
		t.Fatal("expected favorites-corrupt DB (with preserved size+mtime) to be quarantined and recovered")
	}
	if fullQuickCheckRuns.Load() <= beforeFull {
		t.Fatalf("expected full PRAGMA quick_check(1) to run on SHA-256 mismatch (delta=%d)", fullQuickCheckRuns.Load()-beforeFull)
	}
	if fastVerifyRuns.Load() != beforeFast {
		t.Fatalf("fast verify must not run when SHA-256 mismatches (delta=%d)", fastVerifyRuns.Load()-beforeFast)
	}
	favs, err := recovered.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites on recovered DB: %v", err)
	}
	if len(favs) != 0 {
		t.Fatalf("expected clean recovered favorites table with 0 rows, got %d", len(favs))
	}
}

func TestOpenOrRecoverConcurrentOpenCloseNeverLeavesStampWhileOpen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "concurrent-open-close.db")
	// Seed the database so every goroutine races on an existing file.
	initStore, _, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("initial OpenOrRecover: %v", err)
	}
	if err := initStore.SetSetting("seed", "1"); err != nil {
		_ = initStore.Close()
		t.Fatalf("SetSetting: %v", err)
	}
	if err := initStore.Close(); err != nil {
		t.Fatalf("initial Close: %v", err)
	}

	stampPath := cleanShutdownStampPath(dbPath)
	const (
		workers    = 6
		iterations = 15
	)
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iterations)
	start := make(chan struct{})

	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			<-start
			for i := range iterations {
				st, backup, err := OpenOrRecover(dbPath)
				if err != nil {
					errCh <- fmt.Errorf("worker %d iter %d OpenOrRecover: %w", workerID, i, err)
					return
				}
				if backup != "" {
					_ = st.Close()
					errCh <- fmt.Errorf("worker %d iter %d unexpected quarantine: %q", workerID, i, backup)
					return
				}
				// Invariant: while this handle is open, .clean MUST NOT exist on disk.
				if _, statErr := os.Lstat(stampPath); !os.IsNotExist(statErr) {
					_ = st.Close()
					errCh <- fmt.Errorf("worker %d iter %d: .clean stamp exists while handle is open (statErr=%v)", workerID, i, statErr)
					return
				}
				if err := st.Close(); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d Close: %w", workerID, i, err)
					return
				}
			}
		}(w)
	}

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// After all concurrent handles closed cleanly, .clean must be present.
	if _, err := os.Lstat(stampPath); err != nil {
		t.Fatalf("expected .clean stamp after all concurrent handles closed: %v", err)
	}

	// Now open a handle, assert .clean is absent, simulate an abrupt unclosed process exit,
	// and verify the next OpenOrRecover runs full PRAGMA quick_check(1).
	abrupt, _, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover before abrupt exit: %v", err)
	}
	if _, statErr := os.Lstat(stampPath); !os.IsNotExist(statErr) {
		_ = abrupt.Close()
		t.Fatalf("expected .clean stamp to be absent while handle is open, statErr=%v", statErr)
	}
	if err := abrupt.db.Close(); err != nil {
		t.Fatalf("raw db.Close for abrupt exit: %v", err)
	}
	abrupt.releaseSettingsVersionRef()
	releaseCleanStampOpenWithoutStamp(abrupt.cleanLock, abrupt.path)
	abrupt.cleanLock = nil

	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	reopened, backup, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover after abrupt exit: %v", err)
	}
	defer reopened.Close()
	if backup != "" {
		t.Fatalf("unexpected quarantine after abrupt exit: %q", backup)
	}
	if fullQuickCheckRuns.Load() != beforeFull+1 {
		t.Fatalf("after abrupt exit fullQuickCheckRuns delta = %d, want 1", fullQuickCheckRuns.Load()-beforeFull)
	}
	if fastVerifyRuns.Load() != beforeFast {
		t.Fatalf("after abrupt exit fastVerifyRuns delta = %d, want 0", fastVerifyRuns.Load()-beforeFast)
	}
}

func TestCleanStampHelperProcess(t *testing.T) {
	if os.Getenv("KANKAN_CLEAN_STAMP_HELPER") != "1" {
		return
	}
	dbPath := os.Getenv("KANKAN_CLEAN_STAMP_DB")
	mode := os.Getenv("KANKAN_CLEAN_STAMP_MODE")
	st, backup, err := OpenOrRecover(dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper OpenOrRecover failed: %v\n", err)
		os.Exit(2)
	}
	if backup != "" {
		fmt.Fprintf(os.Stderr, "helper unexpected quarantine: %q\n", backup)
		os.Exit(3)
	}
	if _, err := fmt.Fprintln(os.Stdout, "READY"); err != nil {
		os.Exit(4)
	}
	reader := bufio.NewReader(os.Stdin)
	if _, err := reader.ReadString('\n'); err != nil {
		fmt.Fprintf(os.Stderr, "helper stdin read failed: %v\n", err)
		os.Exit(5)
	}
	switch mode {
	case "clean_close":
		if err := st.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "helper Close failed: %v\n", err)
			os.Exit(6)
		}
		os.Exit(0)
	case "crash":
		// Exit abruptly without calling st.Close() so OS releases flock without writing .clean.
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode: %q\n", mode)
		os.Exit(7)
	}
}

func TestCleanShutdownStampCrossProcessCloseAndCrash(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cross-process.db")
	// Seed the database cleanly first.
	seed, _, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("seed OpenOrRecover: %v", err)
	}
	if err := seed.SetSetting("seed", "ok"); err != nil {
		_ = seed.Close()
		t.Fatalf("SetSetting: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	startHelper := func(mode string) (*exec.Cmd, *bufio.Reader, io.WriteCloser, *bytes.Buffer) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCleanStampHelperProcess$")
		cmd.Env = append(os.Environ(),
			"KANKAN_CLEAN_STAMP_HELPER=1",
			"KANKAN_CLEAN_STAMP_DB="+dbPath,
			"KANKAN_CLEAN_STAMP_MODE="+mode,
		)
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe(%s): %v", mode, err)
		}
		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe(%s): %v", mode, err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start(%s): %v", mode, err)
		}
		stdoutReader := bufio.NewReader(stdoutPipe)
		line, err := stdoutReader.ReadString('\n')
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("helper(%s) did not become ready: %v (stderr=%s)", mode, err, stderr.String())
		}
		if strings.TrimSpace(line) != "READY" {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("helper(%s) unexpected ready line %q (stderr=%s)", mode, line, stderr.String())
		}
		return cmd, stdoutReader, stdinPipe, &stderr
	}

	p1Cmd, _, p1In, p1Err := startHelper("clean_close")
	defer func() {
		if p1Cmd.ProcessState == nil {
			_ = p1Cmd.Process.Kill()
			_ = p1Cmd.Wait()
		}
	}()
	p2Cmd, _, p2In, p2Err := startHelper("crash")
	defer func() {
		if p2Cmd.ProcessState == nil {
			_ = p2Cmd.Process.Kill()
			_ = p2Cmd.Wait()
		}
	}()

	// Subprocess 1 closes cleanly while Subprocess 2 is still open.
	if _, err := fmt.Fprintln(p1In, "GO"); err != nil {
		t.Fatalf("signal p1: %v", err)
	}
	_ = p1In.Close()
	if err := p1Cmd.Wait(); err != nil {
		t.Fatalf("p1 clean_close failed: %v (stderr=%s)", err, p1Err.String())
	}

	stampPath := cleanShutdownStampPath(dbPath)
	if _, err := os.Lstat(stampPath); !os.IsNotExist(err) {
		t.Fatalf("expected .clean stamp to NOT exist after p1 closed while p2 is still open, err=%v", err)
	}

	// Subprocess 2 exits abruptly without calling Close().
	if _, err := fmt.Fprintln(p2In, "GO"); err != nil {
		t.Fatalf("signal p2: %v", err)
	}
	_ = p2In.Close()
	if err := p2Cmd.Wait(); err != nil {
		t.Fatalf("p2 crash exit failed: %v (stderr=%s)", err, p2Err.String())
	}

	if _, err := os.Lstat(stampPath); !os.IsNotExist(err) {
		t.Fatalf("expected .clean stamp to remain absent after p2 crashed, err=%v", err)
	}

	// Next startup MUST run full PRAGMA quick_check(1) and NOT take the fast path.
	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	reopened, backup, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover after cross-process crash: %v", err)
	}
	defer reopened.Close()
	if backup != "" {
		t.Fatalf("unexpected quarantine after cross-process crash: %q", backup)
	}
	if fullQuickCheckRuns.Load() <= beforeFull {
		t.Fatalf("expected full PRAGMA quick_check(1) after cross-process crash, delta=%d", fullQuickCheckRuns.Load()-beforeFull)
	}
	if fastVerifyRuns.Load() != beforeFast {
		t.Fatalf("expected fastVerifyRuns delta = 0 after cross-process crash, got %d", fastVerifyRuns.Load()-beforeFast)
	}
}

func TestCleanShutdownStampCaseAliasSameFile(t *testing.T) {
	dir := t.TempDir()
	lowerPath := filepath.Join(dir, "example.db")
	upperPath := filepath.Join(dir, "EXAMPLE.db")

	s1, _, err := OpenOrRecover(lowerPath)
	if err != nil {
		t.Fatalf("open lowerPath: %v", err)
	}
	infoLower, err1 := os.Stat(lowerPath)
	infoUpper, err2 := os.Stat(upperPath)
	if err1 != nil || err2 != nil || !os.SameFile(infoLower, infoUpper) {
		_ = s1.Close()
		t.Skip("filesystem is case-sensitive")
	}

	s2, _, err := OpenOrRecover(upperPath)
	if err != nil {
		_ = s1.Close()
		t.Fatalf("open upperPath: %v", err)
	}

	// Closing example.db while EXAMPLE.db is still open must NOT write .clean.
	if err := s1.Close(); err != nil {
		_ = s2.Close()
		t.Fatalf("close s1: %v", err)
	}
	if _, err := os.Lstat(cleanShutdownStampPath(lowerPath)); !os.IsNotExist(err) {
		_ = s2.Close()
		t.Fatalf("stamp must not exist while case-alias handle is open, err=%v", err)
	}
	if _, err := os.Lstat(cleanShutdownStampPath(upperPath)); !os.IsNotExist(err) {
		_ = s2.Close()
		t.Fatalf("upper-case stamp must not exist while case-alias handle is open, err=%v", err)
	}

	// Closing EXAMPLE.db (the last open handle) MUST write .clean.
	if err := s2.Close(); err != nil {
		t.Fatalf("close s2: %v", err)
	}
	if _, err := os.Lstat(cleanShutdownStampPath(lowerPath)); err != nil {
		t.Fatalf("expected .clean stamp after last case-alias handle closed: %v", err)
	}

	// Next OpenOrRecover must hit the fast path.
	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	s3, backup, err := OpenOrRecover(lowerPath)
	if err != nil {
		t.Fatalf("reopen lowerPath: %v", err)
	}
	defer s3.Close()
	if backup != "" {
		t.Fatalf("unexpected quarantine on case-alias reopen: %q", backup)
	}
	if fullQuickCheckRuns.Load() != beforeFull || fastVerifyRuns.Load() != beforeFast+1 {
		t.Fatalf("expected fast reopen after case-alias close (full delta=%d, fast delta=%d)",
			fullQuickCheckRuns.Load()-beforeFull, fastVerifyRuns.Load()-beforeFast)
	}
}

func TestOpenOrRecoverEmptySchemaFallbackSucceeds(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "empty-schema.db")
	// Create a valid empty SQLite database (0 tables in sqlite_master) that passes PRAGMA quick_check(1).
	rawDB, err := driver.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("driver.Open empty db: %v", err)
	}
	if _, err := rawDB.Exec(`PRAGMA journal_mode=WAL; PRAGMA user_version=1;`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("init empty sqlite header: %v", err)
	}
	if _, err := rawDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("wal_checkpoint: %v", err)
	}
	var masterCount int64
	if err := rawDB.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&masterCount); err != nil {
		_ = rawDB.Close()
		t.Fatalf("count sqlite_master: %v", err)
	}
	if masterCount != 0 {
		_ = rawDB.Close()
		t.Fatalf("expected 0 rows in sqlite_master, got %d", masterCount)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close empty raw db: %v", err)
	}

	// Write a matching v2 .clean stamp for this valid empty SQLite DB.
	cleanStampMu.Lock()
	writeCleanShutdownStampLocked(dbPath)
	cleanStampMu.Unlock()
	if _, err := os.Lstat(cleanShutdownStampPath(dbPath)); err != nil {
		t.Fatalf("expected matching v2 .clean stamp on empty DB: %v", err)
	}

	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	st, backup, err := OpenOrRecover(dbPath)
	if err != nil {
		t.Fatalf("OpenOrRecover on valid empty-schema DB must succeed via full fallback, got: %v", err)
	}
	defer st.Close()
	if backup != "" {
		t.Fatalf("valid empty-schema DB must not be quarantined, got backup=%q", backup)
	}
	if fastVerifyRuns.Load() != beforeFast+1 {
		t.Fatalf("expected fast probe to run first (delta=%d, want 1)", fastVerifyRuns.Load()-beforeFast)
	}
	if fullQuickCheckRuns.Load() <= beforeFull {
		t.Fatalf("expected full PRAGMA quick_check(1) fallback after empty-schema fast probe (delta=%d)", fullQuickCheckRuns.Load()-beforeFull)
	}
	if err := st.SetSetting("after_empty", "ok"); err != nil {
		t.Fatalf("SetSetting after schema init: %v", err)
	}
	val, found, err := st.GetSetting("after_empty")
	if err != nil || !found || val != "ok" {
		t.Fatalf("GetSetting = (%q, %v, %v), want (ok, true, nil)", val, found, err)
	}
}

func TestQuarantineFailurePreservesCleanLockInodeAcrossHandles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "writable-quarantine")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "app.db")
	st1, backup, err := OpenOrRecover(dbPath)
	if err != nil || backup != "" {
		t.Fatalf("initial OpenOrRecover: st=%v backup=%q err=%v", st1, backup, err)
	}
	lockPath := cleanShutdownStampLockPath(dbPath)
	beforeInfo, err := os.Lstat(lockPath)
	if err != nil {
		_ = st1.Close()
		t.Fatalf("expected .clean.lock to exist while open: %v", err)
	}

	// Keep dir WRITABLE (0o700) so an unlinking quarantine would have succeeded
	// in removing .clean.lock, and verify quarantineDatabase preserves the exact
	// .clean.lock inode while st1 remains open (testing both a failing quarantine
	// path via an un-renameable directory sidecar AND a normal quarantine call).
	journalDir := dbPath + "-journal"
	if err := os.Mkdir(journalDir, 0o700); err != nil {
		_ = st1.Close()
		t.Fatalf("mkdir fake journal dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(journalDir) })

	// Calling quarantineDatabase in the writable dir leaves .clean.lock intact.
	backupDir, _ := quarantineDatabase(dbPath)
	_ = os.RemoveAll(journalDir)
	if backupDir != "" {
		// Restore dbPath if it moved so st2 opens the same path cleanly.
		_ = os.Rename(backupDir, dbPath)
	}

	afterInfo, err := os.Lstat(lockPath)
	if err != nil {
		_ = st1.Close()
		t.Fatalf(".clean.lock disappeared after quarantineDatabase in writable dir: %v", err)
	}
	if !os.SameFile(beforeInfo, afterInfo) {
		_ = st1.Close()
		t.Fatalf(".clean.lock inode changed after quarantineDatabase in writable dir")
	}

	// Second opener + clean close while st1 is still open MUST NOT write .clean.
	st2, _, err := OpenOrRecover(dbPath)
	if err != nil {
		_ = st1.Close()
		t.Fatalf("second OpenOrRecover: %v", err)
	}
	if err := st2.Close(); err != nil {
		_ = st1.Close()
		t.Fatalf("st2.Close: %v", err)
	}
	if _, err := os.Lstat(cleanShutdownStampPath(dbPath)); !errors.Is(err, os.ErrNotExist) {
		_ = st1.Close()
		t.Fatalf("expected no .clean stamp while st1 remains open after quarantine, stat err=%v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("st1.Close: %v", err)
	}
}

func TestOpenOrRecoverFailsClosedWhenCleanLockUnwritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 0400 lock-file open failure check is unix-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0400 read-only permission checks")
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "lock-fail-closed.db")
	st, backup, err := OpenOrRecover(dbPath)
	if err != nil || backup != "" {
		t.Fatalf("initial OpenOrRecover: st=%v backup=%q err=%v", st, backup, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("initial Close: %v", err)
	}

	lockPath := cleanShutdownStampLockPath(dbPath)
	heldLock, err := openCleanStampLock(lockPath)
	if err != nil {
		t.Fatalf("openCleanStampLock: %v", err)
	}
	defer func() { _ = heldLock.Close() }()
	acquired, err := heldLock.tryLockExclusive()
	if err != nil || !acquired {
		t.Fatalf("tryLockExclusive: acquired=%v err=%v", acquired, err)
	}

	if err := os.Chmod(lockPath, 0o400); err != nil {
		t.Fatalf("chmod 0400 .clean.lock: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockPath, 0o600) })

	if bad, qBackup, err := OpenOrRecover(dbPath); err == nil {
		_ = bad.Close()
		t.Fatalf("OpenOrRecover succeeded when .clean.lock was 0400 under active LOCK_EX")
	} else if qBackup != "" {
		t.Fatalf("OpenOrRecover quarantined healthy db on lock open error: %q (err=%v)", qBackup, err)
	}
	if bad, err := Open(dbPath); err == nil {
		_ = bad.Close()
		t.Fatalf("Open succeeded when .clean.lock was 0400 under active LOCK_EX")
	}

	// Restore permissions and release the exclusive lock: normal reopen must recover
	// cleanly with full verification (since the failed attempt cleared .clean).
	if err := os.Chmod(lockPath, 0o600); err != nil {
		t.Fatalf("restore chmod 0600 .clean.lock: %v", err)
	}
	if err := heldLock.Close(); err != nil {
		t.Fatalf("release heldLock: %v", err)
	}

	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	st2, backup2, err := OpenOrRecover(dbPath)
	if err != nil || backup2 != "" {
		t.Fatalf("reopen after lock restored: st=%v backup=%q err=%v", st2, backup2, err)
	}
	defer func() { _ = st2.Close() }()
	if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull < 1 {
		t.Fatalf("expected full quick_check after failed lock open cleared .clean, got %d", gotFull)
	}
	if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
		t.Fatalf("expected 0 fast checks after failed lock open cleared .clean, got %d", gotFast)
	}
}

func TestOpenOrRecoverHardLinkAliasDoesNotBypassLockOrFastCheck(t *testing.T) {
	dir := t.TempDir()
	origPath := filepath.Join(dir, "orig.db")
	aliasPath := filepath.Join(dir, "alias.db")

	st, backup, err := OpenOrRecover(origPath)
	if err != nil || backup != "" {
		t.Fatalf("initial OpenOrRecover: st=%v backup=%q err=%v", st, backup, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("initial Close: %v", err)
	}
	// .clean stamp exists now for origPath.
	if err := os.Link(origPath, aliasPath); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(aliasPath) })

	// 1. Opening via hard-link alias (or original path while hard-linked) MUST
	//    fail closed before opening SQLite and MUST NOT quarantine the healthy DB.
	if aliasSt, err := Open(aliasPath); err == nil {
		_ = aliasSt.Close()
		t.Fatalf("Open(aliasPath) succeeded on multiply hard-linked database")
	}
	if origSt, qBackup, err := OpenOrRecover(origPath); err == nil {
		_ = origSt.Close()
		t.Fatalf("OpenOrRecover(origPath) succeeded on multiply hard-linked database")
	} else if qBackup != "" {
		t.Fatalf("OpenOrRecover quarantined healthy hard-linked database: %q (err=%v)", qBackup, err)
	}

	// 2. Hard-linking .clean.lock itself must also fail closed.
	if err := os.Remove(aliasPath); err != nil {
		t.Fatalf("remove aliasPath: %v", err)
	}
	lockAlias := filepath.Join(dir, "lock-alias")
	if err := os.Link(cleanShutdownStampLockPath(origPath), lockAlias); err != nil {
		t.Fatalf("link .clean.lock: %v", err)
	}
	if origSt, qBackup, err := OpenOrRecover(origPath); err == nil {
		_ = origSt.Close()
		_ = os.Remove(lockAlias)
		t.Fatalf("OpenOrRecover succeeded with multiply hard-linked .clean.lock")
	} else if qBackup != "" {
		_ = os.Remove(lockAlias)
		t.Fatalf("OpenOrRecover quarantined healthy db on hard-linked .clean.lock: %q", qBackup)
	}
	if err := os.Remove(lockAlias); err != nil {
		t.Fatalf("remove lockAlias: %v", err)
	}

	// 3. Once all hard links are removed (Nlink == 1), reopening succeeds cleanly
	//    and runs full quick_check because the failed lock check cleared .clean.
	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	st2, backup2, err := OpenOrRecover(origPath)
	if err != nil || backup2 != "" {
		t.Fatalf("OpenOrRecover after unlinking aliases: st=%v backup=%q err=%v", st2, backup2, err)
	}
	defer func() { _ = st2.Close() }()
	if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
		t.Fatalf("expected 0 fast checks after failed lock open cleared .clean, got %d", gotFast)
	}
	if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull < 1 {
		t.Fatalf("expected >=1 full quick_check after failed lock open cleared .clean, got %d", gotFull)
	}
}

func TestOpenRejectsHardLinkCreatedWhileWaitingOnCleanLock(t *testing.T) {
	cases := []struct {
		name       string
		linkTarget func(dbPath string) string
		openFn     func(dbPath string) (*Store, string, error)
	}{
		{
			name:       "Open rejects db hard link added while waiting on clean lock",
			linkTarget: func(dbPath string) string { return dbPath },
			openFn: func(dbPath string) (*Store, string, error) {
				st, err := Open(dbPath)
				return st, "", err
			},
		},
		{
			name:       "OpenOrRecover rejects db hard link added while waiting on clean lock",
			linkTarget: func(dbPath string) string { return dbPath },
			openFn: func(dbPath string) (*Store, string, error) {
				return OpenOrRecover(dbPath)
			},
		},
		{
			name:       "Open rejects clean lock hard link added while waiting on clean lock",
			linkTarget: func(dbPath string) string { return cleanShutdownStampLockPath(dbPath) },
			openFn: func(dbPath string) (*Store, string, error) {
				st, err := Open(dbPath)
				return st, "", err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "toctou.db")
			aliasPath := filepath.Join(dir, "toctou-alias")

			seed, backup, err := OpenOrRecover(dbPath)
			if err != nil || backup != "" {
				t.Fatalf("seed OpenOrRecover: st=%v backup=%q err=%v", seed, backup, err)
			}
			if err := seed.SetSetting("k", "v"); err != nil {
				_ = seed.Close()
				t.Fatalf("seed SetSetting: %v", err)
			}
			if err := seed.Close(); err != nil {
				t.Fatalf("seed Close: %v", err)
			}
			beforeBytes, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatalf("ReadFile dbPath before: %v", err)
			}

			// Hold LOCK_EX on .clean.lock to simulate an active closer/opener.
			heldLock, err := openCleanStampLock(cleanShutdownStampLockPath(dbPath))
			if err != nil {
				t.Fatalf("openCleanStampLock: %v", err)
			}
			defer func() { _ = heldLock.Close() }()
			acquired, err := heldLock.tryLockExclusive()
			if err != nil || !acquired {
				t.Fatalf("tryLockExclusive: acquired=%v err=%v", acquired, err)
			}

			enteredWait := make(chan struct{})
			var signalOnce sync.Once
			hook := func(path string) {
				if path == dbPath {
					signalOnce.Do(func() { close(enteredWait) })
				}
			}
			beforeLockSharedFn.Store(&hook)
			t.Cleanup(func() { beforeLockSharedFn.Store(nil) })

			beforeFull := fullQuickCheckRuns.Load()
			beforeFast := fastVerifyRuns.Load()

			type openResult struct {
				st     *Store
				backup string
				err    error
			}
			resCh := make(chan openResult, 1)
			go func() {
				st, b, openErr := tc.openFn(dbPath)
				resCh <- openResult{st: st, backup: b, err: openErr}
			}()

			select {
			case <-enteredWait:
			case <-time.After(5 * time.Second):
				_ = heldLock.Close()
				t.Fatal("timed out waiting for opener to reach .clean.lock wait")
			}

			// The opener has passed preflight tightenDBPermissions and openCleanStampLock
			// and is now blocked on .clean.lock. Create the hard link before releasing the lock.
			if err := os.Link(tc.linkTarget(dbPath), aliasPath); err != nil {
				_ = heldLock.Close()
				t.Skipf("hard links unavailable: %v", err)
			}
			t.Cleanup(func() { _ = os.Remove(aliasPath) })

			if err := heldLock.Close(); err != nil {
				t.Fatalf("release heldLock: %v", err)
			}

			var res openResult
			select {
			case res = <-resCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for opener to finish after lock release")
			}

			if res.st != nil {
				_ = res.st.Close()
			}
			if res.err == nil {
				t.Fatalf("expected open to fail when hard link was created while waiting on .clean.lock")
			}
			if res.backup != "" {
				t.Fatalf("unexpected quarantine backup on hard-linked db: %q (err=%v)", res.backup, res.err)
			}
			if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 0 {
				t.Fatalf("SQLite verification must not run after post-lock rejection (fullQuickCheckRuns delta=%d)", gotFull)
			}
			if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
				t.Fatalf("SQLite fast verification must not run after post-lock rejection (fastVerifyRuns delta=%d)", gotFast)
			}
			if _, statErr := os.Lstat(cleanShutdownStampPath(dbPath)); !os.IsNotExist(statErr) {
				t.Fatalf("expected .clean stamp to be absent after rejected open, statErr=%v", statErr)
			}
			afterBytes, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatalf("ReadFile dbPath after: %v", err)
			}
			if !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatalf("dbPath contents were mutated despite post-lock rejection")
			}

			// Removing the extra hard link allows a subsequent normal Open to succeed.
			if err := os.Remove(aliasPath); err != nil {
				t.Fatalf("remove aliasPath: %v", err)
			}
			recovered, err := Open(dbPath)
			if err != nil {
				t.Fatalf("Open after removing hard link: %v", err)
			}
			if err := recovered.Close(); err != nil {
				t.Fatalf("Close after recovery: %v", err)
			}
		})
	}
}

func TestOpenAndOpenOrRecoverPreserveUnrelatedCleanSuffixedDatabase(t *testing.T) {
	t.Run("unrelated SQLite database named library.db.clean", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "library.db")
		cleanDBPath := filepath.Join(dir, "library.db.clean")

		cleanDB, err := Open(cleanDBPath)
		if err != nil {
			t.Fatalf("Open(%q): %v", cleanDBPath, err)
		}
		if err := cleanDB.SetSetting("clean_db_key", "clean_db_val"); err != nil {
			_ = cleanDB.Close()
			t.Fatalf("cleanDB SetSetting: %v", err)
		}
		if err := cleanDB.Close(); err != nil {
			t.Fatalf("cleanDB Close: %v", err)
		}

		// Opening and closing library.db via Open must not delete or clobber library.db.clean.
		mainDB, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open(%q): %v", dbPath, err)
		}
		if err := mainDB.SetSetting("main_key", "main_val"); err != nil {
			_ = mainDB.Close()
			t.Fatalf("mainDB SetSetting: %v", err)
		}
		if err := mainDB.Close(); err != nil {
			t.Fatalf("mainDB Close: %v", err)
		}

		assertCleanDBIntact := func(stage string) {
			t.Helper()
			if _, err := os.Lstat(cleanDBPath); err != nil {
				t.Fatalf("%s: library.db.clean missing: %v", stage, err)
			}
			checkDB, err := Open(cleanDBPath)
			if err != nil {
				t.Fatalf("%s: reopen library.db.clean: %v", stage, err)
			}
			defer checkDB.Close()
			val, found, err := checkDB.GetSetting("clean_db_key")
			if err != nil || !found || val != "clean_db_val" {
				t.Fatalf("%s: library.db.clean GetSetting = (%q, %v, %v), want (clean_db_val, true, nil)", stage, val, found, err)
			}
		}

		assertCleanDBIntact("after Open+Close(library.db)")

		// Opening and closing library.db via OpenOrRecover must fail closed to full quick_check
		// and preserve library.db.clean untouched on both open and close.
		beforeFull := fullQuickCheckRuns.Load()
		beforeFast := fastVerifyRuns.Load()
		reopened, backup, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover(%q): %v", dbPath, err)
		}
		if backup != "" {
			_ = reopened.Close()
			t.Fatalf("unexpected quarantine backup: %q", backup)
		}
		if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 1 {
			_ = reopened.Close()
			t.Fatalf("fullQuickCheckRuns delta = %d, want 1", gotFull)
		}
		if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
			_ = reopened.Close()
			t.Fatalf("fastVerifyRuns delta = %d, want 0", gotFast)
		}
		val, found, err := reopened.GetSetting("main_key")
		if err != nil || !found || val != "main_val" {
			_ = reopened.Close()
			t.Fatalf("library.db GetSetting = (%q, %v, %v), want (main_val, true, nil)", val, found, err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("reopened Close: %v", err)
		}

		assertCleanDBIntact("after OpenOrRecover+Close(library.db)")
	})

	t.Run("arbitrary user text file at library.db.clean", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "library.db")
		textPath := filepath.Join(dir, "library.db.clean")
		const wantText = "user notes\n"
		if err := os.WriteFile(textPath, []byte(wantText), 0o600); err != nil {
			t.Fatalf("WriteFile textPath: %v", err)
		}

		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open(%q): %v", dbPath, err)
		}
		if err := st.SetSetting("k", "v"); err != nil {
			_ = st.Close()
			t.Fatalf("SetSetting: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		got, err := os.ReadFile(textPath)
		if err != nil || string(got) != wantText {
			t.Fatalf("after Open+Close: textPath = (%q, %v), want (%q, nil)", got, err, wantText)
		}

		beforeFull := fullQuickCheckRuns.Load()
		beforeFast := fastVerifyRuns.Load()
		reopened, backup, err := OpenOrRecover(dbPath)
		if err != nil {
			t.Fatalf("OpenOrRecover(%q): %v", dbPath, err)
		}
		if backup != "" {
			_ = reopened.Close()
			t.Fatalf("unexpected quarantine backup: %q", backup)
		}
		if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 1 {
			_ = reopened.Close()
			t.Fatalf("fullQuickCheckRuns delta = %d, want 1", gotFull)
		}
		if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
			_ = reopened.Close()
			t.Fatalf("fastVerifyRuns delta = %d, want 0", gotFast)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("reopened Close: %v", err)
		}
		got, err = os.ReadFile(textPath)
		if err != nil || string(got) != wantText {
			t.Fatalf("after OpenOrRecover+Close: textPath = (%q, %v), want (%q, nil)", got, err, wantText)
		}
	})
}

func TestOpenOrRecoverSupportsLong245ByteDatabaseFilename(t *testing.T) {
	cases := []struct {
		name     string
		baseName string
	}{
		{name: "245-byte basename", baseName: strings.Repeat("a", 242) + ".db"},
		{name: "247-byte basename", baseName: strings.Repeat("b", 244) + ".db"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, tc.baseName)
			if runtime.GOOS == "windows" && len(dbPath) >= 240 {
				t.Skip("Windows MAX_PATH limit prevents creating >240-char test path under TempDir")
			}

			stampPath := cleanShutdownStampPath(dbPath)
			lockPath := cleanShutdownStampLockPath(dbPath)
			if filepath.Dir(stampPath) != dir || filepath.Dir(lockPath) != dir {
				t.Fatalf("sidecars must live in DB dir %q, got stamp=%q lock=%q", dir, stampPath, lockPath)
			}
			if len(filepath.Base(stampPath)) > maxCleanShutdownSidecarNameBytes {
				t.Fatalf("stamp basename too long: %d bytes", len(filepath.Base(stampPath)))
			}
			if len(filepath.Base(lockPath)) > maxCleanShutdownSidecarNameBytes {
				t.Fatalf("lock basename too long: %d bytes", len(filepath.Base(lockPath)))
			}

			st, backup, err := OpenOrRecover(dbPath)
			if err != nil {
				t.Fatalf("initial OpenOrRecover: %v", err)
			}
			if backup != "" {
				_ = st.Close()
				t.Fatalf("unexpected quarantine backup: %q", backup)
			}
			if err := st.SetSetting("long_key", "long_val"); err != nil {
				_ = st.Close()
				t.Fatalf("SetSetting: %v", err)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := os.Lstat(stampPath); err != nil {
				t.Fatalf("expected hashed clean-shutdown stamp at %q: %v", stampPath, err)
			}

			beforeFull := fullQuickCheckRuns.Load()
			beforeFast := fastVerifyRuns.Load()
			reopened, backup, err := OpenOrRecover(dbPath)
			if err != nil {
				t.Fatalf("clean reopen OpenOrRecover: %v", err)
			}
			if backup != "" {
				_ = reopened.Close()
				t.Fatalf("unexpected quarantine backup on clean reopen: %q", backup)
			}
			if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 0 {
				_ = reopened.Close()
				t.Fatalf("clean reopen fullQuickCheckRuns delta = %d, want 0", gotFull)
			}
			if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 1 {
				_ = reopened.Close()
				t.Fatalf("clean reopen fastVerifyRuns delta = %d, want 1", gotFast)
			}
			val, found, err := reopened.GetSetting("long_key")
			if err != nil || !found || val != "long_val" {
				_ = reopened.Close()
				t.Fatalf("GetSetting after clean reopen = (%q, %v, %v), want (long_val, true, nil)", val, found, err)
			}
			if err := reopened.Close(); err != nil {
				t.Fatalf("reopened Close: %v", err)
			}

			direct, err := Open(dbPath)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			val, found, err = direct.GetSetting("long_key")
			if err != nil || !found || val != "long_val" {
				_ = direct.Close()
				t.Fatalf("GetSetting after Open = (%q, %v, %v), want (long_val, true, nil)", val, found, err)
			}
			if err := direct.Close(); err != nil {
				t.Fatalf("direct Close: %v", err)
			}
		})
	}
}

func TestOpenOrRecoverLongFilenameCaseAliasSharesCleanLock(t *testing.T) {
	dir := t.TempDir()
	lowerPath := filepath.Join(dir, strings.Repeat("a", 242)+".db")
	upperPath := filepath.Join(dir, strings.Repeat("A", 242)+".DB")
	if runtime.GOOS == "windows" && len(lowerPath) >= 240 {
		t.Skip("Windows MAX_PATH limit prevents creating >240-char test path under TempDir")
	}

	seed, backup, err := OpenOrRecover(lowerPath)
	if err != nil || backup != "" {
		t.Fatalf("seed OpenOrRecover: st=%v backup=%q err=%v", seed, backup, err)
	}
	if err := seed.SetSetting("k", "v"); err != nil {
		_ = seed.Close()
		t.Fatalf("seed SetSetting: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	infoLower, err1 := os.Stat(lowerPath)
	infoUpper, err2 := os.Stat(upperPath)
	if err1 != nil || err2 != nil || !os.SameFile(infoLower, infoUpper) {
		t.Skip("filesystem is case-sensitive")
	}

	if gotLower, gotUpper := cleanShutdownStampLockPath(lowerPath), cleanShutdownStampLockPath(upperPath); gotLower != gotUpper {
		t.Fatalf("long filename case aliases must share the same lock path: lower=%q upper=%q", gotLower, gotUpper)
	}
	if gotLower, gotUpper := cleanShutdownStampPath(lowerPath), cleanShutdownStampPath(upperPath); gotLower != gotUpper {
		t.Fatalf("long filename case aliases must share the same stamp path: lower=%q upper=%q", gotLower, gotUpper)
	}

	// Open the uppercase alias in a second OS process and keep it open.
	cmd := exec.Command(os.Args[0], "-test.run=^TestCleanStampHelperProcess$")
	cmd.Env = append(os.Environ(),
		"KANKAN_CLEAN_STAMP_HELPER=1",
		"KANKAN_CLEAN_STAMP_DB="+upperPath,
		"KANKAN_CLEAN_STAMP_MODE=clean_close",
	)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start helper: %v", err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	stdoutReader := bufio.NewReader(stdoutPipe)
	line, err := stdoutReader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "READY" {
		t.Fatalf("helper did not become ready: line=%q err=%v stderr=%s", line, err, stderr.String())
	}

	// While the uppercase alias is open in the helper process, opening and closing
	// the lowercase spelling MUST NOT take the fast path and MUST NOT write .clean.
	beforeFull := fullQuickCheckRuns.Load()
	beforeFast := fastVerifyRuns.Load()
	st, backup, err := OpenOrRecover(lowerPath)
	if err != nil || backup != "" {
		t.Fatalf("OpenOrRecover(lowerPath) while upper alias open: st=%v backup=%q err=%v", st, backup, err)
	}
	if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 1 {
		_ = st.Close()
		t.Fatalf("expected full quick_check while upper alias is open, got full delta=%d", gotFull)
	}
	if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
		_ = st.Close()
		t.Fatalf("expected 0 fast checks while upper alias is open, got fast delta=%d", gotFast)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close(lowerPath): %v", err)
	}
	stampPath := cleanShutdownStampPath(lowerPath)
	if _, err := os.Lstat(stampPath); !os.IsNotExist(err) {
		t.Fatalf("expected no .clean stamp while uppercase alias remains open in helper process, stat err=%v", err)
	}

	// Close the uppercase alias cleanly in the helper process; now .clean must be written.
	if _, err := fmt.Fprintln(stdinPipe, "GO"); err != nil {
		t.Fatalf("signal helper: %v", err)
	}
	_ = stdinPipe.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper clean_close failed: %v (stderr=%s)", err, stderr.String())
	}
	if _, err := os.Lstat(stampPath); err != nil {
		t.Fatalf("expected .clean stamp after last long-filename alias closed: %v", err)
	}

	// Subsequent reopen via lowercase spelling should now hit the fast path.
	beforeFull = fullQuickCheckRuns.Load()
	beforeFast = fastVerifyRuns.Load()
	reopened, backup, err := OpenOrRecover(lowerPath)
	if err != nil || backup != "" {
		t.Fatalf("final OpenOrRecover(lowerPath): st=%v backup=%q err=%v", reopened, backup, err)
	}
	defer reopened.Close()
	if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 0 {
		t.Fatalf("final reopen fullQuickCheckRuns delta = %d, want 0", gotFull)
	}
	if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 1 {
		t.Fatalf("final reopen fastVerifyRuns delta = %d, want 1", gotFast)
	}
}

func TestCanonicalCaseFoldBaseUnicodeEquivalences(t *testing.T) {
	groups := [][]string{
		{"Σ", "σ", "ς"},
		{"k", "K", "\u212A"},
		{"s", "S", "\u017F"},
		{strings.Repeat("a", 240) + "Σ.db", strings.Repeat("A", 240) + "ς.DB", strings.Repeat("a", 240) + "σ.Db"},
	}
	for _, group := range groups {
		want := canonicalCaseFoldBase(group[0])
		for _, variant := range group[1:] {
			if got := canonicalCaseFoldBase(variant); got != want {
				t.Fatalf("canonicalCaseFoldBase(%q) = %q, want %q (same as %q)", variant, got, want, group[0])
			}
		}
	}
}

func TestOpenOrRecoverLongFilenameUnicodeAliasSharesCleanLock(t *testing.T) {
	cases := []struct {
		name      string
		baseNameA string
		baseNameB string
	}{
		{
			name:      "Greek Sigma variants",
			baseNameA: strings.Repeat("a", 240) + "Σ.db",
			baseNameB: strings.Repeat("A", 240) + "ς.DB",
		},
		{
			name:      "NFC vs NFD normalization",
			baseNameA: strings.Repeat("a", 240) + "\u00e9.db",
			baseNameB: strings.Repeat("a", 240) + "e\u0301.db",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pathA := filepath.Join(dir, tc.baseNameA)
			pathB := filepath.Join(dir, tc.baseNameB)
			if runtime.GOOS == "windows" && (len(pathA) >= 240 || len(pathB) >= 240) {
				t.Skip("Windows MAX_PATH limit prevents creating >240-char test path under TempDir")
			}

			seed, backup, err := OpenOrRecover(pathA)
			if err != nil || backup != "" {
				t.Fatalf("seed OpenOrRecover: st=%v backup=%q err=%v", seed, backup, err)
			}
			if err := seed.SetSetting("k", "v"); err != nil {
				_ = seed.Close()
				t.Fatalf("seed SetSetting: %v", err)
			}
			if err := seed.Close(); err != nil {
				t.Fatalf("seed Close: %v", err)
			}

			infoA, errA := os.Stat(pathA)
			infoB, errB := os.Stat(pathB)
			if errA != nil || errB != nil || !os.SameFile(infoA, infoB) {
				t.Skipf("filesystem does not treat %q and %q as the same file", tc.name, tc.baseNameB)
			}

			lockPathA := cleanShutdownStampLockPath(pathA)
			lockPathB := cleanShutdownStampLockPath(pathB)
			if lockPathA != lockPathB {
				t.Fatalf("Unicode long-filename aliases must share the same lock path: A=%q B=%q", lockPathA, lockPathB)
			}
			lockInfoA, err := os.Stat(lockPathA)
			if err != nil {
				t.Fatalf("Stat(lockPathA): %v", err)
			}
			lockInfoB, err := os.Stat(lockPathB)
			if err != nil {
				t.Fatalf("Stat(lockPathB): %v", err)
			}
			if !os.SameFile(lockInfoA, lockInfoB) {
				t.Fatalf("Unicode long-filename aliases must share the same lock inode: A=%q B=%q", lockPathA, lockPathB)
			}
			if stampA, stampB := cleanShutdownStampPath(pathA), cleanShutdownStampPath(pathB); stampA != stampB {
				t.Fatalf("Unicode long-filename aliases must share the same stamp path: A=%q B=%q", stampA, stampB)
			}

			// Hold the alternate Unicode spelling open in a second OS process.
			cmd := exec.Command(os.Args[0], "-test.run=^TestCleanStampHelperProcess$")
			cmd.Env = append(os.Environ(),
				"KANKAN_CLEAN_STAMP_HELPER=1",
				"KANKAN_CLEAN_STAMP_DB="+pathB,
				"KANKAN_CLEAN_STAMP_MODE=clean_close",
			)
			stdinPipe, err := cmd.StdinPipe()
			if err != nil {
				t.Fatalf("StdinPipe: %v", err)
			}
			stdoutPipe, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("StdoutPipe: %v", err)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start helper: %v", err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			stdoutReader := bufio.NewReader(stdoutPipe)
			line, err := stdoutReader.ReadString('\n')
			if err != nil || strings.TrimSpace(line) != "READY" {
				t.Fatalf("helper did not become ready: line=%q err=%v stderr=%s", line, err, stderr.String())
			}

			// While pathB is open in the helper process, OpenOrRecover + Close on pathA
			// MUST run full check (NOT fast check) and MUST NOT write .clean.
			beforeFull := fullQuickCheckRuns.Load()
			beforeFast := fastVerifyRuns.Load()
			st, backup, err := OpenOrRecover(pathA)
			if err != nil || backup != "" {
				t.Fatalf("OpenOrRecover(pathA) while pathB open: st=%v backup=%q err=%v", st, backup, err)
			}
			if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 1 {
				_ = st.Close()
				t.Fatalf("expected full quick_check while Unicode alias is open, got full delta=%d", gotFull)
			}
			if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
				_ = st.Close()
				t.Fatalf("expected 0 fast checks while Unicode alias is open, got fast delta=%d", gotFast)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close(pathA): %v", err)
			}
			stampPath := cleanShutdownStampPath(pathA)
			if _, err := os.Lstat(stampPath); !os.IsNotExist(err) {
				t.Fatalf("expected no .clean stamp while Unicode alias remains open in helper process, stat err=%v", err)
			}

			// Close pathB cleanly in the helper process; now .clean must be written.
			if _, err := fmt.Fprintln(stdinPipe, "GO"); err != nil {
				t.Fatalf("signal helper: %v", err)
			}
			_ = stdinPipe.Close()
			if err := cmd.Wait(); err != nil {
				t.Fatalf("helper clean_close failed: %v (stderr=%s)", err, stderr.String())
			}
			if _, err := os.Lstat(stampPath); err != nil {
				t.Fatalf("expected .clean stamp after last Unicode alias closed: %v", err)
			}

			// Subsequent reopen via pathA should now hit the fast path.
			beforeFull = fullQuickCheckRuns.Load()
			beforeFast = fastVerifyRuns.Load()
			reopened, backup, err := OpenOrRecover(pathA)
			if err != nil || backup != "" {
				t.Fatalf("final OpenOrRecover(pathA): st=%v backup=%q err=%v", reopened, backup, err)
			}
			defer reopened.Close()
			if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 0 {
				t.Fatalf("final reopen fullQuickCheckRuns delta = %d, want 0", gotFull)
			}
			if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 1 {
				t.Fatalf("final reopen fastVerifyRuns delta = %d, want 1", gotFast)
			}
		})
	}
}

func TestTruncatedLegacyV1CleanStampNotOverwritten(t *testing.T) {
	t.Run("truncated legacy v1 stamp without trailing newline", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "library.db")
		stampPath := filepath.Join(dir, "library.db.clean")
		const wantBytes = "v1 4096 123"
		if err := os.WriteFile(stampPath, []byte(wantBytes), 0o600); err != nil {
			t.Fatalf("WriteFile truncated v1 stamp: %v", err)
		}

		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := st.SetSetting("k", "v"); err != nil {
			_ = st.Close()
			t.Fatalf("SetSetting: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close after Open: %v", err)
		}
		got, err := os.ReadFile(stampPath)
		if err != nil || string(got) != wantBytes {
			t.Fatalf("after Open+Close: stamp = (%q, %v), want (%q, nil)", got, err, wantBytes)
		}

		beforeFull := fullQuickCheckRuns.Load()
		beforeFast := fastVerifyRuns.Load()
		reopened, backup, err := OpenOrRecover(dbPath)
		if err != nil || backup != "" {
			t.Fatalf("OpenOrRecover: st=%v backup=%q err=%v", reopened, backup, err)
		}
		if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 1 {
			_ = reopened.Close()
			t.Fatalf("fullQuickCheckRuns delta = %d, want 1", gotFull)
		}
		if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
			_ = reopened.Close()
			t.Fatalf("fastVerifyRuns delta = %d, want 0", gotFast)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("Close after OpenOrRecover: %v", err)
		}
		got, err = os.ReadFile(stampPath)
		if err != nil || string(got) != wantBytes {
			t.Fatalf("after OpenOrRecover+Close: stamp = (%q, %v), want (%q, nil)", got, err, wantBytes)
		}
	})

	t.Run("truncated v2 stamp without trailing newline", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "library.db")
		stampPath := filepath.Join(dir, "library.db.clean")

		seed, backup, err := OpenOrRecover(dbPath)
		if err != nil || backup != "" {
			t.Fatalf("seed OpenOrRecover: st=%v backup=%q err=%v", seed, backup, err)
		}
		if err := seed.SetSetting("k", "v"); err != nil {
			_ = seed.Close()
			t.Fatalf("seed SetSetting: %v", err)
		}
		if err := seed.Close(); err != nil {
			t.Fatalf("seed Close: %v", err)
		}

		validStamp, err := os.ReadFile(stampPath)
		if err != nil {
			t.Fatalf("ReadFile valid v2 stamp: %v", err)
		}
		if !bytes.HasSuffix(validStamp, []byte("\n")) {
			t.Fatalf("expected valid v2 stamp to end with newline, got %q", validStamp)
		}
		truncated := bytes.TrimSuffix(validStamp, []byte("\n"))
		if err := os.WriteFile(stampPath, truncated, 0o600); err != nil {
			t.Fatalf("WriteFile truncated v2 stamp: %v", err)
		}

		st, err := Open(dbPath)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close after Open: %v", err)
		}
		got, err := os.ReadFile(stampPath)
		if err != nil || !bytes.Equal(got, truncated) {
			t.Fatalf("after Open+Close: stamp = (%q, %v), want (%q, nil)", got, err, truncated)
		}

		beforeFull := fullQuickCheckRuns.Load()
		beforeFast := fastVerifyRuns.Load()
		reopened, backup, err := OpenOrRecover(dbPath)
		if err != nil || backup != "" {
			t.Fatalf("OpenOrRecover: st=%v backup=%q err=%v", reopened, backup, err)
		}
		if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 1 {
			_ = reopened.Close()
			t.Fatalf("fullQuickCheckRuns delta = %d, want 1", gotFull)
		}
		if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
			_ = reopened.Close()
			t.Fatalf("fastVerifyRuns delta = %d, want 0", gotFast)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("Close after OpenOrRecover: %v", err)
		}
		got, err = os.ReadFile(stampPath)
		if err != nil || !bytes.Equal(got, truncated) {
			t.Fatalf("after OpenOrRecover+Close: stamp = (%q, %v), want (%q, nil)", got, err, truncated)
		}
	})
}

func TestCleanShutdownSidecarBaseCanonicalCutoff(t *testing.T) {
	// Pure key + maxAliasUTF8Len checks across all platform combinations.
	t.Run("canonicalSidecarKey and maxAliasUTF8Len", func(t *testing.T) {
		// Kelvin 244 vs 246 bytes on case-insensitive volumes (macOS/Windows) and NFD-insensitive volumes (macOS).
		kelvinASCII := strings.Repeat("a", 240) + "K.db"
		kelvinSign := strings.Repeat("a", 240) + "\u212A.db"
		if len(kelvinASCII) != 244 || len(kelvinSign) != 246 {
			t.Fatalf("unexpected Kelvin lengths: %d, %d", len(kelvinASCII), len(kelvinSign))
		}
		for _, tc := range []struct {
			name            string
			caseInsensitive bool
			nfdInsensitive  bool
		}{
			{name: "case+nfd", caseInsensitive: true, nfdInsensitive: true},
			{name: "case-only", caseInsensitive: true, nfdInsensitive: false},
			{name: "nfd-only", caseInsensitive: false, nfdInsensitive: true},
		} {
			keyA := canonicalSidecarKey(kelvinASCII, tc.caseInsensitive, tc.nfdInsensitive)
			keyB := canonicalSidecarKey(kelvinSign, tc.caseInsensitive, tc.nfdInsensitive)
			if keyA != keyB {
				t.Fatalf("%s: Kelvin keys differ: %q vs %q", tc.name, keyA, keyB)
			}
			maxLen := maxAliasUTF8Len(keyA, tc.caseInsensitive, tc.nfdInsensitive)
			if maxLen != 246 {
				t.Fatalf("%s: Kelvin maxAliasUTF8Len = %d, want 246", tc.name, maxLen)
			}
			if maxLen+len(cleanShutdownStampLockSuffix) <= maxCleanShutdownSidecarNameBytes {
				t.Fatalf("%s: Kelvin 244/246 pair must exceed 255-byte cutoff (maxLen=%d)", tc.name, maxLen)
			}
		}

		// NFC/NFD 244 vs 245 bytes on NFD-insensitive volumes.
		nfc244 := strings.Repeat("a", 239) + "\u00e9.db"
		nfd245 := strings.Repeat("a", 239) + "e\u0301.db"
		if len(nfc244) != 244 || len(nfd245) != 245 {
			t.Fatalf("unexpected NFC/NFD 244/245 lengths: %d, %d", len(nfc244), len(nfd245))
		}
		for _, caseIns := range []bool{true, false} {
			keyA := canonicalSidecarKey(nfc244, caseIns, true)
			keyB := canonicalSidecarKey(nfd245, caseIns, true)
			if keyA != keyB {
				t.Fatalf("caseIns=%v: NFC/NFD 244/245 keys differ: %q vs %q", caseIns, keyA, keyB)
			}
			maxLen := maxAliasUTF8Len(keyA, caseIns, true)
			if maxLen != 245 {
				t.Fatalf("caseIns=%v: NFC/NFD 244/245 maxAliasUTF8Len = %d, want 245", caseIns, maxLen)
			}
			if maxLen+len(cleanShutdownStampLockSuffix) <= maxCleanShutdownSidecarNameBytes {
				t.Fatalf("caseIns=%v: NFC/NFD 244/245 pair must exceed 255-byte cutoff (maxLen=%d)", caseIns, maxLen)
			}
		}

		// NFC/NFD 243 vs 244 bytes: both fit within 255 bytes (244 + 11 == 255), so both stay direct.
		nfc243 := strings.Repeat("a", 238) + "\u00e9.db"
		nfd244 := strings.Repeat("a", 238) + "e\u0301.db"
		key243 := canonicalSidecarKey(nfc243, true, true)
		key244 := canonicalSidecarKey(nfd244, true, true)
		if key243 != key244 {
			t.Fatalf("NFC/NFD 243/244 keys differ: %q vs %q", key243, key244)
		}
		if got := maxAliasUTF8Len(key243, true, true); got != 244 {
			t.Fatalf("NFC/NFD 243/244 maxAliasUTF8Len = %d, want 244", got)
		}

		// Greek Sigma variants share one key.
		sigma1 := canonicalSidecarKey(strings.Repeat("a", 240)+"Σ.db", true, true)
		sigma2 := canonicalSidecarKey(strings.Repeat("A", 240)+"σ.DB", true, true)
		sigma3 := canonicalSidecarKey(strings.Repeat("a", 240)+"ς.Db", true, true)
		if sigma1 != sigma2 || sigma1 != sigma3 {
			t.Fatalf("Sigma keys must match: %q, %q, %q", sigma1, sigma2, sigma3)
		}

		// Dotless ı (U+0131) must remain distinct from ASCII i/I.
		dotlessKey := canonicalSidecarKey(strings.Repeat("a", 240)+"\u0131.db", true, true)
		asciiIKey := canonicalSidecarKey(strings.Repeat("a", 240)+"i.db", true, true)
		asciiUpperIKey := canonicalSidecarKey(strings.Repeat("a", 240)+"I.db", true, true)
		if asciiIKey != asciiUpperIKey {
			t.Fatalf("ASCII i/I keys must match: %q vs %q", asciiIKey, asciiUpperIKey)
		}
		if dotlessKey == asciiIKey {
			t.Fatalf("dotless ı must not collapse to ASCII i/I: both mapped to %q", dotlessKey)
		}
	})

	// Live cleanShutdownSidecarBase checks in t.TempDir() (before any DB files exist).
	t.Run("cleanShutdownSidecarBase live dir", func(t *testing.T) {
		dir := t.TempDir()

		// Short DB path takes direct path unchanged.
		shortPath := filepath.Join(dir, "library.db")
		if got := cleanShutdownSidecarBase(shortPath); got != shortPath {
			t.Fatalf("short path must stay direct: got %q, want %q", got, shortPath)
		}

		// Dotless ı vs ASCII i stays distinct.
		dotlessPath := filepath.Join(dir, strings.Repeat("a", 240)+"\u0131.db")
		asciiIPath := filepath.Join(dir, strings.Repeat("a", 240)+"i.db")
		if cleanShutdownSidecarBase(dotlessPath) == cleanShutdownSidecarBase(asciiIPath) {
			t.Fatalf("dotless ı and ASCII i must not share sidecar base: %q", cleanShutdownSidecarBase(dotlessPath))
		}

		if dirIsCaseInsensitive(dir) {
			kelvinA := filepath.Join(dir, strings.Repeat("a", 240)+"K.db")
			kelvinB := filepath.Join(dir, strings.Repeat("a", 240)+"\u212A.db")
			baseA := cleanShutdownSidecarBase(kelvinA)
			baseB := cleanShutdownSidecarBase(kelvinB)
			if baseA != baseB {
				t.Fatalf("Kelvin 244/246 cutoff aliases must share sidecar base before creation: %q vs %q", baseA, baseB)
			}
			if baseA == kelvinA || baseB == kelvinB {
				t.Fatalf("Kelvin 244/246 cutoff aliases must both use hashed sidecar base, got %q", baseA)
			}

			sigmaA := filepath.Join(dir, strings.Repeat("a", 240)+"Σ.db")
			sigmaB := filepath.Join(dir, strings.Repeat("A", 240)+"ς.DB")
			if cleanShutdownSidecarBase(sigmaA) != cleanShutdownSidecarBase(sigmaB) {
				t.Fatalf("Sigma aliases must share sidecar base before creation: %q vs %q",
					cleanShutdownSidecarBase(sigmaA), cleanShutdownSidecarBase(sigmaB))
			}
		}

		if dirIsNFDInsensitive(dir) {
			nfc244 := filepath.Join(dir, strings.Repeat("a", 239)+"\u00e9.db")
			nfd245 := filepath.Join(dir, strings.Repeat("a", 239)+"e\u0301.db")
			baseA := cleanShutdownSidecarBase(nfc244)
			baseB := cleanShutdownSidecarBase(nfd245)
			if baseA != baseB {
				t.Fatalf("NFC/NFD 244/245 cutoff aliases must share sidecar base before creation: %q vs %q", baseA, baseB)
			}
			if baseA == nfc244 || baseB == nfd245 {
				t.Fatalf("NFC/NFD 244/245 cutoff aliases must both use hashed sidecar base, got %q", baseA)
			}

			nfc243 := filepath.Join(dir, strings.Repeat("a", 238)+"\u00e9.db")
			nfd244 := filepath.Join(dir, strings.Repeat("a", 238)+"e\u0301.db")
			if got := cleanShutdownSidecarBase(nfc243); got != nfc243 {
				t.Fatalf("NFC 243-byte path should stay direct, got %q", got)
			}
			if got := cleanShutdownSidecarBase(nfd244); got != nfd244 {
				t.Fatalf("NFD 244-byte path should stay direct, got %q", got)
			}
		}
	})
}

func fsAliasesSameFile(t *testing.T, probeA, probeB string) bool {
	t.Helper()
	dir := t.TempDir()
	pA := filepath.Join(dir, probeA)
	pB := filepath.Join(dir, probeB)
	if err := os.WriteFile(pA, []byte("x"), 0o600); err != nil {
		return false
	}
	infoA, errA := os.Stat(pA)
	infoB, errB := os.Stat(pB)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

func TestOpenOrRecoverConcurrentFirstCreationAndCutoffAliasesShareCleanLock(t *testing.T) {
	cases := []struct {
		name      string
		probeA    string
		probeB    string
		baseNameA string
		baseNameB string
		seedFirst bool
	}{
		{
			name:      "concurrent first creation NFC vs NFD long filename",
			probeA:    "\u00e9.probe",
			probeB:    "e\u0301.probe",
			baseNameA: strings.Repeat("a", 240) + "\u00e9.db",
			baseNameB: strings.Repeat("a", 240) + "e\u0301.db",
			seedFirst: false,
		},
		{
			name:      "concurrent first creation Kelvin 244 vs 246 cutoff",
			probeA:    "K.probe",
			probeB:    "\u212A.probe",
			baseNameA: strings.Repeat("a", 240) + "K.db",
			baseNameB: strings.Repeat("a", 240) + "\u212A.db",
			seedFirst: false,
		},
		{
			name:      "existing DB Kelvin 244 vs 246 cutoff",
			probeA:    "K.probe",
			probeB:    "\u212A.probe",
			baseNameA: strings.Repeat("a", 240) + "K.db",
			baseNameB: strings.Repeat("a", 240) + "\u212A.db",
			seedFirst: true,
		},
		{
			name:      "concurrent first creation NFC/NFD 244 vs 245 cutoff",
			probeA:    "\u00e9.probe",
			probeB:    "e\u0301.probe",
			baseNameA: strings.Repeat("a", 239) + "\u00e9.db",
			baseNameB: strings.Repeat("a", 239) + "e\u0301.db",
			seedFirst: false,
		},
		{
			name:      "existing DB NFC/NFD 244 vs 245 cutoff",
			probeA:    "\u00e9.probe",
			probeB:    "e\u0301.probe",
			baseNameA: strings.Repeat("a", 239) + "\u00e9.db",
			baseNameB: strings.Repeat("a", 239) + "e\u0301.db",
			seedFirst: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !fsAliasesSameFile(t, tc.probeA, tc.probeB) {
				t.Skipf("filesystem does not treat %q and %q as the same file", tc.probeA, tc.probeB)
			}

			dir := t.TempDir()
			pathA := filepath.Join(dir, tc.baseNameA)
			pathB := filepath.Join(dir, tc.baseNameB)
			if runtime.GOOS == "windows" && (len(pathA) >= 240 || len(pathB) >= 240) {
				t.Skip("Windows MAX_PATH limit prevents creating >240-char test path under TempDir")
			}

			// Verify identical sidecar base BEFORE the DB exists on disk.
			if baseA, baseB := cleanShutdownSidecarBase(pathA), cleanShutdownSidecarBase(pathB); baseA != baseB {
				t.Fatalf("sidecar bases differ before DB creation: A=%q B=%q", baseA, baseB)
			}

			if tc.seedFirst {
				seed, backup, err := OpenOrRecover(pathA)
				if err != nil || backup != "" {
					t.Fatalf("seed OpenOrRecover: st=%v backup=%q err=%v", seed, backup, err)
				}
				if err := seed.SetSetting("k", "v"); err != nil {
					_ = seed.Close()
					t.Fatalf("seed SetSetting: %v", err)
				}
				if err := seed.Close(); err != nil {
					t.Fatalf("seed Close: %v", err)
				}
			}

			// Start helper process on pathB and (when !seedFirst) concurrently open pathA
			// while neither DB exists yet.
			cmd := exec.Command(os.Args[0], "-test.run=^TestCleanStampHelperProcess$")
			cmd.Env = append(os.Environ(),
				"KANKAN_CLEAN_STAMP_HELPER=1",
				"KANKAN_CLEAN_STAMP_DB="+pathB,
				"KANKAN_CLEAN_STAMP_MODE=clean_close",
			)
			stdinPipe, err := cmd.StdinPipe()
			if err != nil {
				t.Fatalf("StdinPipe: %v", err)
			}
			stdoutPipe, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("StdoutPipe: %v", err)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start helper: %v", err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()

			type openRes struct {
				st     *Store
				backup string
				err    error
			}
			var stA *Store
			if !tc.seedFirst {
				resCh := make(chan openRes, 1)
				go func() {
					st, backup, openErr := OpenOrRecover(pathA)
					resCh <- openRes{st: st, backup: backup, err: openErr}
				}()

				stdoutReader := bufio.NewReader(stdoutPipe)
				line, err := stdoutReader.ReadString('\n')
				if err != nil || strings.TrimSpace(line) != "READY" {
					t.Fatalf("helper did not become ready: line=%q err=%v stderr=%s", line, err, stderr.String())
				}

				res := <-resCh
				if res.err != nil || res.backup != "" {
					if res.st != nil {
						_ = res.st.Close()
					}
					t.Fatalf("concurrent OpenOrRecover(pathA): st=%v backup=%q err=%v", res.st, res.backup, res.err)
				}
				stA = res.st
			} else {
				stdoutReader := bufio.NewReader(stdoutPipe)
				line, err := stdoutReader.ReadString('\n')
				if err != nil || strings.TrimSpace(line) != "READY" {
					t.Fatalf("helper did not become ready: line=%q err=%v stderr=%s", line, err, stderr.String())
				}
			}

			// Verify both spellings resolve to the exact same lock path and inode.
			lockPathA := cleanShutdownStampLockPath(pathA)
			lockPathB := cleanShutdownStampLockPath(pathB)
			if lockPathA != lockPathB {
				if stA != nil {
					_ = stA.Close()
				}
				t.Fatalf("aliases must share the same lock path: A=%q B=%q", lockPathA, lockPathB)
			}
			lockInfoA, err := os.Stat(lockPathA)
			if err != nil {
				if stA != nil {
					_ = stA.Close()
				}
				t.Fatalf("Stat(lockPathA): %v", err)
			}
			lockInfoB, err := os.Stat(lockPathB)
			if err != nil {
				if stA != nil {
					_ = stA.Close()
				}
				t.Fatalf("Stat(lockPathB): %v", err)
			}
			if !os.SameFile(lockInfoA, lockInfoB) {
				if stA != nil {
					_ = stA.Close()
				}
				t.Fatalf("aliases must share the same lock inode: A=%q B=%q", lockPathA, lockPathB)
			}

			stampPath := cleanShutdownStampPath(pathA)
			if stA != nil {
				if err := stA.Close(); err != nil {
					t.Fatalf("Close(stA): %v", err)
				}
				if _, err := os.Lstat(stampPath); !os.IsNotExist(err) {
					t.Fatalf("expected no .clean stamp after stA closed while helper holds pathB open, stat err=%v", err)
				}
			}

			// While pathB is open in the helper process, OpenOrRecover(pathA) MUST run full
			// check (not fast path) and closing it MUST NOT write .clean.
			beforeFull := fullQuickCheckRuns.Load()
			beforeFast := fastVerifyRuns.Load()
			st2, backup, err := OpenOrRecover(pathA)
			if err != nil || backup != "" {
				t.Fatalf("OpenOrRecover(pathA) while helper open: st=%v backup=%q err=%v", st2, backup, err)
			}
			if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 1 {
				_ = st2.Close()
				t.Fatalf("expected full quick_check while alias is open in helper, got full delta=%d", gotFull)
			}
			if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 0 {
				_ = st2.Close()
				t.Fatalf("expected 0 fast checks while alias is open in helper, got fast delta=%d", gotFast)
			}
			if err := st2.Close(); err != nil {
				t.Fatalf("Close(st2): %v", err)
			}
			if _, err := os.Lstat(stampPath); !os.IsNotExist(err) {
				t.Fatalf("expected no .clean stamp while helper still holds alias open, stat err=%v", err)
			}

			// Close pathB cleanly in helper; now .clean MUST be written.
			if _, err := fmt.Fprintln(stdinPipe, "GO"); err != nil {
				t.Fatalf("signal helper: %v", err)
			}
			_ = stdinPipe.Close()
			if err := cmd.Wait(); err != nil {
				t.Fatalf("helper clean_close failed: %v (stderr=%s)", err, stderr.String())
			}
			if _, err := os.Lstat(stampPath); err != nil {
				t.Fatalf("expected .clean stamp after last alias closed: %v", err)
			}

			// Subsequent reopen via pathA should now hit the fast path.
			beforeFull = fullQuickCheckRuns.Load()
			beforeFast = fastVerifyRuns.Load()
			reopened, backup, err := OpenOrRecover(pathA)
			if err != nil || backup != "" {
				t.Fatalf("final OpenOrRecover(pathA): st=%v backup=%q err=%v", reopened, backup, err)
			}
			defer reopened.Close()
			if gotFull := fullQuickCheckRuns.Load() - beforeFull; gotFull != 0 {
				t.Fatalf("final reopen fullQuickCheckRuns delta = %d, want 0", gotFull)
			}
			if gotFast := fastVerifyRuns.Load() - beforeFast; gotFast != 1 {
				t.Fatalf("final reopen fastVerifyRuns delta = %d, want 1", gotFast)
			}
		})
	}
}
