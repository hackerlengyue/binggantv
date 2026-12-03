package epg

// Codex Review #6 regression tests for internal/epg:
//   - a foreground freshness probe must report a miss immediately instead of
//     waiting for a legacy purge behind another reader's shared lock;
//   - a canceled disk warmup must release its parse slot even when it is
//     blocked on diskMu, on the legacy .url migration, or on the legacy .hops
//     purge;
//   - a warmed guide must record the opened file's mtime as LoadedAt, not the
//     preliminary Lstat mtime.

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

// codex6WaitParseSlot proves the only parse slot is available again.
func codex6WaitParseSlot(t *testing.T, m *Manager) {
	t.Helper()
	select {
	case m.warmSem <- struct{}{}:
		<-m.warmSem
	case <-time.After(3 * time.Second):
		t.Fatal("canceled warmup kept its shared parse slot")
	}
}

// TestCodex6FreshnessProbeDoesNotWaitForLegacyPurge proves HasFreshCache
// reports a miss without waiting for a legacy .hops purge that needs the
// directory lock exclusively while another Manager still holds it shared.
func TestCodex6FreshnessProbeDoesNotWaitForLegacyPurge(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	reader := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/codex6-legacy.xml"}
	key := guideCacheKey(spec)
	guidePath := codex5WriteGuide(t, dir, key)
	legacy := `{"https://guide.example.com/codex6-legacy.xml?token=legacy-secret":""}`
	if err := os.WriteFile(guidePath+hopsSuffix, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy hop sidecar: %v", err)
	}

	// A concurrent reader holds the directory shared, exactly as a second
	// Manager parsing a guide would. The legacy purge needs it exclusively.
	unlockReader, err := reader.rlockCacheDirectory()
	if err != nil {
		t.Fatalf("hold shared directory lock: %v", err)
	}
	var releaseOnce sync.Once
	releaseReader := func() { releaseOnce.Do(unlockReader) }
	defer releaseReader()

	result := make(chan bool, 1)
	go func() {
		result <- m.HasFreshCache([]SourceSpec{spec}, time.Now(), time.Hour)
	}()
	select {
	case fresh := <-result:
		if fresh {
			t.Fatal("HasFreshCache reported a legacy entry with an unreadable sidecar fresh")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HasFreshCache blocked waiting for the legacy purge behind another reader's shared lock")
	}

	// The deferred purge must not be dropped: once the reader is gone, the
	// next probe removes the legacy entry instead of reporting it fresh.
	releaseReader()
	if m.hasFreshDiskGuide(spec, key, time.Now(), time.Hour, time.Hour) {
		t.Fatal("legacy entry reported fresh after the shared directory lock was released")
	}
	if _, err := os.Lstat(guidePath + hopsSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy hop sidecar survived a probe with free locks: %v", err)
	}
}

// TestCodex6CanceledWarmupReleasesParseSlot proves a warmup whose waiters have
// all canceled unwinds from each blocking cleanup stage and hands its shared
// parse slot to the next warmup instead of parking behind a held lock.
func TestCodex6CanceledWarmupReleasesParseSlot(t *testing.T) {
	cases := []struct {
		name  string
		stage string
		files func(t *testing.T, dir string, spec SourceSpec)
		hold  func(m *Manager) func()
	}{
		{
			name:  "writer holding diskMu",
			stage: warmStageDiskLock,
			files: func(t *testing.T, dir string, spec SourceSpec) {
				codex5WriteGuide(t, dir, guideCacheKey(spec))
			},
			hold: func(m *Manager) func() {
				m.diskMu.Lock()
				return m.diskMu.Unlock
			},
		},
		{
			name:  "legacy .url migration waiting for the directory lock",
			stage: warmStageMigrate,
			files: func(t *testing.T, dir string, spec SourceSpec) {
				guidePath := codex5WriteGuide(t, dir, guideCacheKey(spec))
				if err := os.WriteFile(guidePath+urlSuffix, []byte(spec.URL+"?token=legacy-secret"), 0o600); err != nil {
					t.Fatalf("write legacy .url sidecar: %v", err)
				}
			},
			hold: func(*Manager) func() { return func() {} },
		},
		{
			name:  "legacy .hops purge waiting for the exclusive lock",
			stage: warmStagePurge,
			files: func(t *testing.T, dir string, spec SourceSpec) {
				guidePath := codex5WriteGuide(t, dir, guideCacheKey(spec))
				legacy := `{"` + spec.URL + `?token=legacy-secret":""}`
				if err := os.WriteFile(guidePath+hopsSuffix, []byte(legacy), 0o600); err != nil {
					t.Fatalf("write legacy hop sidecar: %v", err)
				}
			},
			hold: func(*Manager) func() { return func() {} },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			m := NewManager(dir, time.Hour)
			m.warmSem = make(chan struct{}, 1)
			spec := SourceSpec{URL: "https://guide.example.com/codex6-" + tc.stage + ".xml"}
			key := guideCacheKey(spec)
			tc.files(t, dir, spec)

			// A second Manager holds the directory shared, so the legacy stages
			// must wait for the exclusive directory lock while the warmup is
			// already blocked.
			reader := NewManager(dir, time.Hour)
			unlockReader, err := reader.rlockCacheDirectory()
			if err != nil {
				t.Fatalf("hold shared directory lock: %v", err)
			}
			defer unlockReader()

			// The hook cancels from inside the warmup goroutine at the exact
			// blocking stage under test, so the warmup is guaranteed to hold the
			// parse slot when cancellation arrives.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m.testWarmStage = func(stage string) {
				if stage == tc.stage {
					cancel()
				}
			}
			releaseLock := tc.hold(m)
			defer releaseLock()

			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = m.warmFromDisk(ctx, spec, key)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("warmFromDisk caller did not return after cancellation")
			}
			codex6WaitParseSlot(t, m)
		})
	}
}

// TestCodex6WarmedGuideUsesOpenedFileModTime proves LoadedAt is the mtime of
// the file whose opened identity and freshness passed validation, not the
// preliminary Lstat timestamp that a concurrent same-inode update superseded.
func TestCodex6WarmedGuideUsesOpenedFileModTime(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	spec := SourceSpec{URL: "https://guide.example.com/codex6-modtime.xml"}
	key := guideCacheKey(spec)
	guidePath := codex5WriteGuide(t, dir, key)

	initial := time.Now().Add(-20 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(guidePath, initial, initial); err != nil {
		t.Fatalf("set preliminary mtime: %v", err)
	}
	changed := initial.Add(5 * time.Minute)
	var openedModTime time.Time
	m.testBeforeGuideOpen = func(path string) {
		if err := os.Chtimes(path, changed, changed); err != nil {
			t.Errorf("update mtime before open: %v", err)
			return
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Errorf("stat updated guide: %v", err)
			return
		}
		openedModTime = info.ModTime()
	}

	guide, _, _ := m.readDisk(t.Context(), spec, key)
	if guide == nil {
		t.Fatal("guide was not loaded after its mtime changed between Lstat and open")
	}
	if !guide.LoadedAt.Equal(openedModTime) {
		t.Fatalf("LoadedAt = %v, want the opened file's mtime %v (stale Lstat was %v)",
			guide.LoadedAt, openedModTime, initial)
	}
}
