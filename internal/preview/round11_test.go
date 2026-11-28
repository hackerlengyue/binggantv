package preview

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound11ClearCacheCancelsQueuedThumbnailJobs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	job1Started := filepath.Join(dir, "job1-started")
	marker := filepath.Join(dir, "job2-ran")

	// Fake ffmpeg: when invoked with url1, announce itself and then sleep 10s
	// (holding the concurrency=1 slot); when invoked with url2, create the
	// marker file and exit 1 so the test can detect that it ran.
	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *url1*) printf 'started' > " + posixShellQuote(job1Started) + "; exec sleep 10 ;;\n" +
		"  *url2*) printf 'ran' > " + posixShellQuote(marker) + "; exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, fakeFF, 1, 5*time.Second)
	var job2Done atomic.Bool

	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key:       "k1",
		StreamURL: "http://example.test/url1.ts",
	}, nil)

	// Deterministic handshake: job1's goroutine acquires the semaphore slot
	// BEFORE starting FFmpeg and releases it only after the process exits, so
	// once the started marker exists, job1 provably holds the only slot and
	// every later request is guaranteed to queue behind it.
	waitForFile := func(path string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(path); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", filepath.Base(path))
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitForFile(job1Started)

	// Queue job2 strictly while job1 holds the slot (no wall-clock sleep).
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key:       "k2",
		StreamURL: "http://example.test/url2.ts",
	}, func(ThumbnailResult) {
		job2Done.Store(true)
	})

	// ClearCache must cancel BOTH active job1 AND queued job2.
	if err := mgr.ClearCache(); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}

	// Deterministic completion: each request deletes its inFlight entry only
	// after its goroutine fully exits (job1 via SIGKILL of the sleep, job2 via
	// the cancelled run context), so once both keys drain, neither job can
	// touch FFmpeg or fire its callback afterwards.
	waitInFlightDrained := func(keys ...string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			mgr.mu.Lock()
			busy := false
			for _, k := range keys {
				if _, ok := mgr.inFlight[k]; ok {
					busy = true
				}
			}
			mgr.mu.Unlock()
			if !busy {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for jobs to drain: %v", keys)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitInFlightDrained("k1", "k2")

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("queued thumbnail job2 executed after ClearCache")
	}
	if job2Done.Load() {
		t.Fatal("queued thumbnail job2 invoked callback after ClearCache")
	}
}
