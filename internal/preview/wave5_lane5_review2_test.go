package preview

import (
	"bytes"
	"context"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Wave-5 Lane 5 review #2 regressions: durable publication transactions,
// ClearCache staging removal, refresh header duplicate precedence, proxy
// routing for suppressed hop fields, tombstone/quota ordering, and startup
// recovery of backups.

// TestWave5StartupUndoesInterruptedPublication covers the crash window between
// the live rename and the commit's final verification: the durable pending
// marker must make a fresh manager restore the previous thumbnail instead of
// serving a frame the dead commit never accepted.
func TestWave5StartupUndoesInterruptedPublication(t *testing.T) {
	dir := t.TempDir()
	const key = "station"
	name := thumbDiskName(key)
	oldRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	newRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
	live := filepath.Join(dir, name)
	if err := os.WriteFile(live, newRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, thumbBackupPrefix+name), oldRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(dir, thumbPendingPrefix+name)
	if err := os.WriteFile(pending, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, oldRaw) {
		t.Fatalf("live thumbnail after recovery = %d bytes, %v; want the previous frame", len(got), err)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("pending marker survived recovery: %v", err)
	}
	assertReview4RestoredBackup(t, thumbBackupName(live), oldRaw)
	img, ok := m.GetThumbnail(key)
	if !ok || img.Bounds().Dx() != 2 {
		t.Fatalf("recovered thumbnail = %v, %v; want the previous 2x2 frame", img, ok)
	}
}

// TestWave5StartupNeverServesPersistedRejectedThumbnail starts a fresh manager
// over a rejected marker with the rejected frame still at the live path and no
// backup. The frame must be moved off (or deleted) and never served.
func TestWave5StartupNeverServesPersistedRejectedThumbnail(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	const key = "station"
	name := thumbDiskName(key)
	newRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
	live := filepath.Join(dir, name)
	if err := os.WriteFile(live, newRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	rejected := filepath.Join(dir, thumbRejectedPrefix+name)
	if err := os.WriteFile(rejected, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	if _, err := os.Stat(live); !os.IsNotExist(err) {
		t.Fatalf("rejected frame survived recovery at the live path: %v", err)
	}
	if _, err := os.Stat(rejected); !os.IsNotExist(err) {
		t.Fatalf("rejected marker survived its resolved cleanup: %v", err)
	}
	if img, ok := m.GetThumbnail(key); ok || img != nil {
		t.Fatalf("rejected frame was served after restart: %v, %v", img, ok)
	}
}

// TestWave5StartupKeepsUnresolvedBackupThroughSweep covers a backup whose live
// path cannot be restored to (a directory occupies the name). Age-based
// sweeping must not delete the only copy of the thumbnail; recovery retries it
// on the next start.
func TestWave5StartupKeepsUnresolvedBackupThroughSweep(t *testing.T) {
	dir := t.TempDir()
	name := thumbDiskName("station")
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	backup := filepath.Join(dir, thumbBackupPrefix+name)
	if err := os.WriteFile(backup, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * staleTempFileAge)
	if err := os.Chtimes(backup, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
		t.Fatal(err)
	}

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	if got, err := os.ReadFile(backup); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("unresolved backup was reclaimed: %d bytes, %v", len(got), err)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
		t.Fatalf("occupied live name was disturbed: %v", err)
	}
}

// TestWave5SweepKeepsDurableTransactionState pins the sweep rule directly:
// pending/rejected markers and backups whose live path is missing or not a
// regular file survive any age, while a completed replacement's backup and a
// quarantined frame are reclaimed.
func TestWave5SweepKeepsDurableTransactionState(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * staleTempFileAge)
	writeOld := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("staging"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	doneName := thumbDiskName("done")
	if err := os.WriteFile(filepath.Join(dir, doneName), []byte("thumb"), 0o600); err != nil {
		t.Fatal(err)
	}
	obsolete := filepath.Join(dir, thumbBackupPrefix+doneName)
	writeOld(obsolete)
	unresolved := filepath.Join(dir, thumbBackupPrefix+thumbDiskName("pending-restore"))
	writeOld(unresolved)
	pending := filepath.Join(dir, thumbPendingPrefix+thumbDiskName("p"))
	writeOld(pending)
	rejected := filepath.Join(dir, thumbRejectedPrefix+thumbDiskName("r"))
	writeOld(rejected)
	quarantine := filepath.Join(dir, thumbQuarantinePrefix+thumbDiskName("q"))
	writeOld(quarantine)
	plain := filepath.Join(dir, ".tmp-capture.jpg")
	writeOld(plain)

	sweepStaleTempFilesOlderThan(dir, staleTempFileAge)

	durable, err := syncDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{quarantine, plain} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("stale staging %s survived the sweep: %v", filepath.Base(path), err)
		}
	}
	if durable {
		if _, err := os.Stat(obsolete); !os.IsNotExist(err) {
			t.Errorf("stale staging %s survived the sweep: %v", filepath.Base(obsolete), err)
		}
	} else if _, err := os.Stat(obsolete); err != nil {
		t.Errorf("backup %s was swept without directory sync support: %v", filepath.Base(obsolete), err)
	}
	for _, path := range []string{unresolved, pending, rejected} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("unresolved staging %s was swept: %v", filepath.Base(path), err)
		}
	}
}

// TestWave5StartupDoesNotPromoteNonRegularBackup covers a backup entry that is
// a symlink or a directory: recovery must refuse it (never following a symlink
// out of the cache) and must never overwrite a live file created concurrently.
func TestWave5StartupDoesNotPromoteNonRegularBackup(t *testing.T) {
	t.Run("symlink backup", func(t *testing.T) {
		dir := t.TempDir()
		name := thumbDiskName("station")
		outside := filepath.Join(t.TempDir(), "outside.jpg")
		raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		if err := os.WriteFile(outside, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		backup := filepath.Join(dir, thumbBackupPrefix+name)
		if err := os.Symlink(outside, backup); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("symlink backup was promoted to the live path: %v", err)
		}
		if info, err := os.Lstat(backup); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink backup was disturbed: %v, %v", info, err)
		}
		if img, ok := m.GetThumbnail("station"); ok || img != nil {
			t.Fatalf("symlink target was served: %v, %v", img, ok)
		}
	})

	t.Run("directory backup", func(t *testing.T) {
		dir := t.TempDir()
		name := thumbDiskName("station")
		if err := os.Mkdir(filepath.Join(dir, thumbBackupPrefix+name), 0o700); err != nil {
			t.Fatal(err)
		}
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()
		if info, err := os.Lstat(filepath.Join(dir, thumbBackupPrefix+name)); err != nil || !info.IsDir() {
			t.Fatalf("directory backup was disturbed: %v, %v", info, err)
		}
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("directory backup was promoted to the live path: %v", err)
		}
	})

	t.Run("existing live file", func(t *testing.T) {
		dir := t.TempDir()
		name := thumbDiskName("station")
		liveRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
		backupRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
		live := filepath.Join(dir, name)
		if err := os.WriteFile(live, liveRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		backup := filepath.Join(dir, thumbBackupPrefix+name)
		if err := os.WriteFile(backup, backupRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		m := NewManager(dir, "", 1, time.Second)
		t.Cleanup(m.CancelAll)
		m.WaitDiskIndexReady()
		if got, err := os.ReadFile(live); err != nil || !bytes.Equal(got, liveRaw) {
			t.Fatalf("live thumbnail was overwritten by the backup: %d bytes, %v", len(got), err)
		}
		if _, err := os.Stat(backup); err != nil {
			t.Fatalf("completed replacement's backup was reclaimed early: %v", err)
		}
		if img, ok := m.GetThumbnail("station"); !ok || img.Bounds().Dx() != 3 {
			t.Fatalf("live thumbnail not served: %v, %v", img, ok)
		}
	})
}

// TestWave5TombstonesSurviveRollover fills the tombstone map past its old
// arbitrary 512-entry cap while every rejected file still exists. Not one mark
// may be evicted, and the first rejected file must never be served.
func TestWave5TombstonesSurviveRollover(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	const count = maxThumbVersionEntries + 1
	firstLive := ""
	m.diskMu.Lock()
	for i := 0; i < count; i++ {
		key := fmt.Sprintf("station-%d", i)
		dest := m.diskPath(key)
		if err := os.WriteFile(dest, []byte("rejected-frame"), 0o600); err != nil {
			m.diskMu.Unlock()
			t.Fatal(err)
		}
		if i == 0 {
			firstLive = dest
		}
		m.tombstoneDiskThumb(dest)
	}
	m.diskMu.Unlock()

	if _, err := os.Stat(firstLive); err != nil {
		t.Fatalf("first rejected file unexpectedly missing: %v", err)
	}
	m.mu.Lock()
	_, rejected := m.diskRejected[filepath.Base(firstLive)]
	markCount := len(m.diskRejected)
	m.mu.Unlock()
	if !rejected {
		t.Fatalf("first tombstone was evicted at the %d-entry rollover while its file still exists", maxThumbVersionEntries)
	}
	if markCount != count {
		t.Fatalf("tombstone map holds %d marks, want all %d", markCount, count)
	}
	if img, ok := m.GetThumbnail("station-0"); ok || img != nil {
		t.Fatalf("first rejected frame was served after the rollover: %v, %v", img, ok)
	}
}

// TestWave5RejectedThumbEvictedBeforeValidUnderQuota covers a one-file quota:
// accounting for a rejected file must not evict a valid thumbnail, and the
// eviction retry removes the rejected file and retires its tombstone.
func TestWave5RejectedThumbEvictedBeforeValidUnderQuota(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	otherRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	rejectedRaw := []byte("superseded-frame")
	if err := os.WriteFile(m.diskPath("other"), otherRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.diskPath("station"), rejectedRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	m.refreshDiskKeys()
	m.mu.Lock()
	m.maxDiskFiles = 1
	m.mu.Unlock()

	m.diskMu.Lock()
	m.tombstoneDiskThumb(m.diskPath("station"))
	m.diskMu.Unlock()

	if _, err := os.Stat(m.diskPath("station")); !os.IsNotExist(err) {
		t.Fatalf("rejected thumbnail survived quota eviction: %v", err)
	}
	if got, err := os.ReadFile(m.diskPath("other")); err != nil || !bytes.Equal(got, otherRaw) {
		t.Fatalf("valid thumbnail was evicted instead of the rejected file: %d bytes, %v", len(got), err)
	}
	m.mu.Lock()
	_, rejected := m.diskRejected[thumbDiskName("station")]
	_, indexed := m.diskKeys[thumbDiskName("other")]
	m.mu.Unlock()
	if rejected {
		t.Fatal("tombstone survived the verified removal of its rejected file")
	}
	if !indexed {
		t.Fatal("valid thumbnail fell out of the disk index")
	}
	m.diskMu.RLock()
	entry := m.diskEntries[thumbDiskName("other")]
	diskBytes := m.diskBytes
	m.diskMu.RUnlock()
	if entry == nil || diskBytes != int64(len(otherRaw)) {
		t.Fatalf("quota after rejected eviction: entry=%+v diskBytes=%d, want %d", entry, diskBytes, len(otherRaw))
	}
}

// TestWave5RefreshClearedCredentialNotResurrected covers the duplicate-key
// precedence bug: trimming names before selection turned "\tauthorization" and
// "Authorization" into two distinct map keys, and the downstream sorted
// canonicalization then picked the earlier secret spelling. The later empty
// spelling must win and no credential may reach the wire.
func TestWave5RefreshClearedCredentialNotResurrected(t *testing.T) {
	headers := map[string]string{
		"\tauthorization": "super-secret",
		"Authorization":   "",
	}
	for range 50 {
		_, out, _, _ := splitPreviewRefererHeaders(headers)
		if len(out) != 1 {
			t.Fatalf("duplicate spellings produced %d output keys: %v", len(out), out)
		}
		sanitized := previewSanitizedProxyHeaders(out)
		for name, value := range sanitized {
			if strings.EqualFold(name, "Authorization") && value != "" {
				t.Fatalf("cleared credential was resurrected as %q: %v", value, sanitized)
			}
		}
		var block strings.Builder
		writePreviewHeaderBlock(&block, out)
		if strings.Contains(strings.ToLower(block.String()), "authorization") {
			t.Fatalf("direct header block resurrected the cleared credential: %q", block.String())
		}
	}

	// The opposite spelling order must still resolve to the later usable value,
	// so the fix does not hide a legitimately set credential.
	_, out, _, _ := splitPreviewRefererHeaders(map[string]string{
		"Authorization": "",
		"authorization": "kept-secret",
	})
	sanitized := previewSanitizedProxyHeaders(out)
	if got := sanitized["authorization"]; got != "kept-secret" {
		t.Fatalf("later usable spelling = %q, want \"kept-secret\"; out=%v", got, out)
	}
}

// TestWave5SuppressedHopFieldsRouteThroughProxy pins the routing rule: a
// suppressed User-Agent or Referer forces the loopback proxy, because direct
// FFmpeg always sends its built-in Lavf/... agent.
func TestWave5SuppressedHopFieldsRouteThroughProxy(t *testing.T) {
	base := ThumbnailRequest{StreamURL: "http://192.168.1.10/live.m3u8", DisableSystemProxy: true}
	if thumbnailHTTPInputNeedsProxy(base) {
		t.Fatal("a LAN request without suppressed fields unexpectedly needs the proxy")
	}
	for _, tc := range []struct {
		name string
		req  ThumbnailRequest
	}{
		{"suppressed user-agent", ThumbnailRequest{StreamURL: base.StreamURL, SuppressUserAgent: true}},
		{"suppressed referer", ThumbnailRequest{StreamURL: base.StreamURL, SuppressReferer: true}},
	} {
		if !thumbnailHTTPInputNeedsProxy(tc.req) {
			t.Errorf("%s did not force the loopback proxy", tc.name)
		}
	}
}

// TestWave5SuppressedUserAgentNeverReachesOrigin is the end-to-end check: a
// suppression request is proxied, and the receiving HTTP server sees no
// User-Agent header on the wire at all.
func TestWave5SuppressedUserAgentNeverReachesOrigin(t *testing.T) {
	sample := makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 12, G: 90, B: 180, A: 255})
	var mu sync.Mutex
	var seenUA []string
	requests := 0
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		seenUA = append(seenUA, r.Header.Values("User-Agent")...)
		mu.Unlock()
		w.Header().Set("Content-Type", "video/mp2t")
		_, _ = w.Write(sample)
	}))
	defer origin.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.jpg"), sample, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KANKAN_PREVIEW_TEST_DIR", dir)
	shim := fakePreviewFFmpeg(t, "fetch")
	mgr := NewManager(filepath.Join(dir, "thumbs"), shim, 1, 5*time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()

	img, _, err := mgr.grabFrameSync(context.Background(), shim, ThumbnailRequest{
		Key:                "station",
		StreamURL:          origin.URL + "/live.ts",
		SuppressUserAgent:  true,
		SuppressReferer:    true,
		DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatalf("suppressed grab failed: %v", err)
	}
	if img == nil {
		t.Fatal("suppressed grab produced no frame")
	}
	mu.Lock()
	gotRequests := requests
	gotUA := append([]string(nil), seenUA...)
	mu.Unlock()
	if gotRequests == 0 {
		t.Fatal("origin never received the proxied request")
	}
	if len(gotUA) != 0 {
		t.Fatalf("origin saw User-Agent %q; a suppressed hop must carry none", gotUA)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "argv"))
	if err != nil {
		t.Fatalf("grabbed argv was not recorded: %v", err)
	}
	argv := strings.Split(string(raw), "\x00")
	target, ok := previewArgValue(argv, "-i")
	if !ok || !strings.Contains(target, "127.0.0.1") {
		t.Fatalf("grab input = %q, want the loopback proxy target", target)
	}
	if ua, ok := previewArgValue(argv, "-user_agent"); ok {
		t.Fatalf("direct FFmpeg agent argument survived suppression: %q", ua)
	}
}

// TestWave5ClearCacheRemovesAllStagingRegardlessOfAge covers a clear with fresh
// staging files: every managed backup and transaction marker must go, so a
// restart cannot restore a cleared thumbnail from a leftover backup.
func TestWave5ClearCacheRemovesAllStagingRegardlessOfAge(t *testing.T) {
	origSyncDir := syncDirectoryFn
	t.Cleanup(func() { syncDirectoryFn = origSyncDir })
	syncDirectoryFn = func(string) (bool, error) { return true, nil }

	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	const key = "station"
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	live := m.diskPath(key)
	backup := filepath.Join(dir, thumbBackupPrefix+thumbDiskName(key))
	pending := filepath.Join(dir, thumbPendingPrefix+thumbDiskName("other"))
	rejected := filepath.Join(dir, thumbRejectedPrefix+thumbDiskName("third"))
	quarantine := filepath.Join(dir, thumbQuarantinePrefix+thumbDiskName("fourth"))
	for _, path := range []string{live, backup, pending, rejected, quarantine} {
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := m.ClearCache(); err != nil {
		t.Fatalf("ClearCache = %v", err)
	}
	for _, path := range []string{live, backup, pending, rejected, quarantine} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("cache file %s survived ClearCache: %v", filepath.Base(path), err)
		}
	}

	m.CancelAll()
	m2 := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m2.CancelAll)
	m2.WaitDiskIndexReady()
	if img, ok := m2.GetThumbnail(key); ok || img != nil {
		t.Fatalf("cleared thumbnail was resurrected at restart: %v, %v", img, ok)
	}
}

// TestWave5ClearCacheReportsUnremovableBackup covers the failure path: when a
// backup cannot be removed, the live thumbnail it could restore is kept and the
// error is returned, so a later restart can never resurrect a cleared frame.
func TestWave5ClearCacheReportsUnremovableBackup(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	const key = "station"
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	live := m.diskPath(key)
	if err := os.WriteFile(live, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(dir, thumbBackupPrefix+thumbDiskName(key))
	if err := os.Mkdir(backup, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "occupied"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := m.ClearCache(); err == nil {
		t.Fatal("ClearCache succeeded although the backup could not be removed")
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live thumbnail was removed while its backup survived: %v", err)
	}

	m.CancelAll()
	m2 := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m2.CancelAll)
	m2.WaitDiskIndexReady()
	img, ok := m2.GetThumbnail(key)
	if !ok || img.Bounds().Dx() != 2 {
		t.Fatalf("restart did not serve the retained thumbnail: %v, %v", img, ok)
	}
}
