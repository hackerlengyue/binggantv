package preview

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// seedIndexedThumbnail writes a decodable JPEG at key's live cache path and
// rebuilds the disk index, so a test starts from the state the findings care
// about: a good on-disk thumbnail with matching index and quota entries.
func seedIndexedThumbnail(t *testing.T, m *Manager, key string) []byte {
	t.Helper()
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	if err := os.WriteFile(m.diskPath(key), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	m.refreshDiskKeys()
	name := thumbDiskName(key)
	m.mu.Lock()
	_, indexed := m.diskKeys[name]
	m.mu.Unlock()
	if !indexed {
		t.Fatal("seeded thumbnail missing from diskKeys")
	}
	m.diskMu.RLock()
	entry := m.diskEntries[name]
	diskBytes := m.diskBytes
	m.diskMu.RUnlock()
	if entry == nil || entry.size != int64(len(raw)) || diskBytes != int64(len(raw)) {
		t.Fatalf("seeded index entry = %+v, diskBytes = %d, want %d bytes", entry, diskBytes, len(raw))
	}
	return raw
}

// assertIndexedThumbnail checks that key's live path holds want, is indexed,
// carries a matching quota entry, and is not tombstoned.
func assertIndexedThumbnail(t *testing.T, m *Manager, key string, want []byte) {
	t.Helper()
	dest := m.diskPath(key)
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("live thumbnail = %d bytes, %v; want the previous %d bytes", len(got), err, len(want))
	}
	name := thumbDiskName(key)
	m.mu.Lock()
	_, indexed := m.diskKeys[name]
	_, rejected := m.diskRejected[name]
	m.mu.Unlock()
	if !indexed || rejected {
		t.Fatalf("index state after restore: indexed=%t rejected=%t", indexed, rejected)
	}
	m.diskMu.RLock()
	entry := m.diskEntries[name]
	diskBytes := m.diskBytes
	m.diskMu.RUnlock()
	if entry == nil || entry.size != int64(len(want)) || diskBytes != int64(len(want)) {
		t.Fatalf("quota after restore: entry=%+v diskBytes=%d, want %d", entry, diskBytes, len(want))
	}
}

// assertNoSweepableTemps fails when a commit leaked a .tmp-* staging file.
func assertNoSweepableTemps(t *testing.T, dir string) {
	t.Helper()
	durable, err := syncDirectoryFn(dir)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, backup := thumbTxnLiveName(e.Name(), thumbBackupPrefix); backup && !durable {
			continue
		}
		if isStaleTempThumbFileName(e.Name()) {
			t.Fatalf("commit leaked staging file %q", e.Name())
		}
	}
}

// TestWave5SupersededCommitRestoresIndexedThumbnail is the regression for both
// preview findings: when a capture is superseded after its frame already
// replaced the live path, the pre-existing good thumbnail and its index/quota
// entries must survive byte-for-byte instead of being deleted.
func TestWave5SupersededCommitRestoresIndexedThumbnail(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	supersede := []struct {
		name string
		run  func(*Manager)
	}{
		{"generation bump", func(m *Manager) {
			m.mu.Lock()
			m.gen++
			m.mu.Unlock()
		}},
		{"CancelAll", (*Manager).CancelAll},
		{"HandleMemoryPressure", func(m *Manager) { m.HandleMemoryPressure() }},
	}
	for _, tc := range supersede {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			m := NewManager(dir, "", 1, time.Second)
			t.Cleanup(m.CancelAll)
			m.WaitDiskIndexReady()
			const key = "station"
			oldRaw := seedIndexedThumbnail(t, m, key)

			m.mu.Lock()
			gen := m.gen
			m.mu.Unlock()

			temp := filepath.Join(dir, ".tmp-capture.jpg")
			if err := os.WriteFile(temp, []byte("superseded-frame"), 0o600); err != nil {
				t.Fatal(err)
			}

			var once sync.Once
			done := make(chan struct{})
			m.testAfterThumbPublish = func() {
				once.Do(func() {
					go func() {
						tc.run(m)
						close(done)
					}()
				})
				// Land the supersession between the replace and the commit's
				// final generation check, exactly where the finding bites.
				<-done
			}

			path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 2, 2)), temp, 2, 2, gen)
			m.testAfterThumbPublish = nil
			if ok || path != "" {
				t.Fatalf("superseded commit = %q, %v; want rejection", path, ok)
			}

			assertIndexedThumbnail(t, m, key, oldRaw)
			assertNoSweepableTemps(t, dir)
			if _, err := os.Stat(temp); !os.IsNotExist(err) {
				t.Fatalf("staged file survived the superseded commit: %v", err)
			}
			img, ok := m.GetThumbnail(key)
			if !ok || img.Bounds().Dx() != 2 || img.Bounds().Dy() != 2 {
				t.Fatalf("thumbnail after supersession = %v, %v; want the restored 2x2 frame", img, ok)
			}
			if img, ok := m.GetMemoryThumbnail(key); !ok || img.Bounds().Dx() != 2 {
				t.Fatalf("superseded frame reached the memory cache: %v, %v", img, ok)
			}
		})
	}
}

// TestWave5SupersededCommitReconcilesWhenRestoreFails covers a restore that the
// file system refuses: the superseded frame must leave the live path and the
// index/quota must stop advertising it, while the previous file's bytes remain
// in the sweepable backup.
func TestWave5SupersededCommitReconcilesWhenRestoreFails(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	const key = "station"
	oldRaw := seedIndexedThumbnail(t, m, key)
	dest := m.diskPath(key)

	m.mu.Lock()
	gen := m.gen
	verBefore := m.thumbVer[thumbDiskName(key)]
	m.mu.Unlock()

	temp := filepath.Join(dir, ".tmp-capture.jpg")
	if err := os.WriteFile(temp, []byte("superseded-frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	done := make(chan struct{})
	m.testAfterThumbPublish = func() {
		once.Do(func() {
			go func() {
				m.mu.Lock()
				m.gen++
				m.mu.Unlock()
				close(done)
			}()
		})
		<-done
	}
	m.testDiskPublishOp = func(op, src, dst string) error {
		if op == "restore" {
			return errors.New("injected restore failure")
		}
		return nil
	}

	path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 2, 2)), temp, 2, 2, gen)
	m.testAfterThumbPublish = nil
	m.testDiskPublishOp = nil
	if ok || path != "" {
		t.Fatalf("superseded commit = %q, %v; want rejection", path, ok)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("superseded frame survived at the live path: %v", err)
	}
	name := thumbDiskName(key)
	m.mu.Lock()
	_, indexed := m.diskKeys[name]
	_, rejected := m.diskRejected[name]
	verAfter := m.thumbVer[name]
	m.mu.Unlock()
	if indexed || rejected {
		t.Fatalf("index after failed restore: indexed=%t rejected=%t", indexed, rejected)
	}
	if verAfter == verBefore {
		t.Fatal("removing the superseded live path did not advance the key version")
	}
	m.diskMu.RLock()
	entry := m.diskEntries[name]
	diskBytes := m.diskBytes
	m.diskMu.RUnlock()
	if entry != nil || diskBytes != 0 {
		t.Fatalf("quota after failed restore: entry=%+v diskBytes=%d", entry, diskBytes)
	}
	if img, ok := m.GetThumbnail(key); ok || img != nil {
		t.Fatalf("removed thumbnail still served: %v, %v", img, ok)
	}
	if got, err := os.ReadFile(thumbBackupName(dest)); err != nil || !bytes.Equal(got, oldRaw) {
		t.Fatalf("previous thumbnail not preserved in the backup: %d bytes, %v", len(got), err)
	}
}

// TestWave5SupersededCommitTombstonesWhenCleanupFails covers the worst case:
// the superseded frame cannot be restored, moved aside, or deleted. The frame
// physically remains at the live path, so it must be tombstoned and never
// served, with the index/quota reconciled to the file that is actually there.
func TestWave5SupersededCommitTombstonesWhenCleanupFails(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	const key = "station"
	seedIndexedThumbnail(t, m, key)
	dest := m.diskPath(key)

	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()

	newRaw := []byte("superseded-frame")
	temp := filepath.Join(dir, ".tmp-capture.jpg")
	if err := os.WriteFile(temp, newRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	done := make(chan struct{})
	m.testAfterThumbPublish = func() {
		once.Do(func() {
			go func() {
				m.mu.Lock()
				m.gen++
				m.mu.Unlock()
				close(done)
			}()
		})
		<-done
	}
	m.testDiskPublishOp = func(op, src, dst string) error {
		switch op {
		case "restore", "quarantine", "remove":
			return errors.New("injected cleanup failure")
		}
		return nil
	}

	path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 2, 2)), temp, 2, 2, gen)
	m.testAfterThumbPublish = nil
	m.testDiskPublishOp = nil
	if ok || path != "" {
		t.Fatalf("superseded commit = %q, %v; want rejection", path, ok)
	}

	// The superseded frame is physically stuck at the live path.
	if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, newRaw) {
		t.Fatalf("live path = %q, %v; want the stuck superseded frame", got, err)
	}
	name := thumbDiskName(key)
	m.mu.Lock()
	_, rejected := m.diskRejected[name]
	m.mu.Unlock()
	if !rejected {
		t.Fatal("stuck superseded frame was not tombstoned")
	}
	if img, ok := m.GetThumbnail(key); ok || img != nil {
		t.Fatalf("tombstoned superseded frame was served: %v, %v", img, ok)
	}
	m.diskMu.RLock()
	entry := m.diskEntries[name]
	diskBytes := m.diskBytes
	m.diskMu.RUnlock()
	if entry == nil || entry.size != int64(len(newRaw)) || diskBytes != int64(len(newRaw)) {
		t.Fatalf("quota did not follow the stuck file: entry=%+v diskBytes=%d want %d", entry, diskBytes, len(newRaw))
	}

	// A later successful capture replaces the orphan and clears the tombstone.
	m.mu.Lock()
	gen = m.gen
	m.mu.Unlock()
	goodRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	goodTemp := filepath.Join(dir, ".tmp-good.jpg")
	if err := os.WriteFile(goodTemp, goodRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 3, 3))
	path, ok = m.commitDiskThumbIfGen(key, img, goodTemp, 3, 3, gen)
	if !ok || path != dest {
		t.Fatalf("recovery commit = %q, %v; want the live path", path, ok)
	}
	if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, goodRaw) {
		t.Fatalf("recovery thumbnail = %d bytes, %v; want the replacement", len(got), err)
	}
	m.mu.Lock()
	_, rejected = m.diskRejected[name]
	_, indexed := m.diskKeys[name]
	m.mu.Unlock()
	if rejected || !indexed {
		t.Fatalf("recovery did not clear the tombstone: indexed=%t rejected=%t", indexed, rejected)
	}
	if got, ok := m.GetMemoryThumbnail(key); !ok || got != img {
		t.Fatalf("recovery frame missing from memory: %v, %v", got, ok)
	}
}

// TestWave5CommitSkipsPublishWhenLiveThumbnailCannotBeProtected covers a live
// thumbnail that cannot be moved aside: the commit must leave it untouched and
// keep the frame in memory only instead of overwriting it irrecoverably.
func TestWave5CommitSkipsPublishWhenLiveThumbnailCannotBeProtected(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	const key = "station"
	oldRaw := seedIndexedThumbnail(t, m, key)
	dest := m.diskPath(key)

	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()

	temp := filepath.Join(dir, ".tmp-capture.jpg")
	if err := os.WriteFile(temp, []byte("new-frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.testDiskPublishOp = func(op, src, dst string) error {
		if op == "backup" {
			return errors.New("injected backup failure")
		}
		return nil
	}
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	path, ok := m.commitDiskThumbIfGen(key, img, temp, 2, 2, gen)
	m.testDiskPublishOp = nil
	if !ok || path != "" {
		t.Fatalf("unprotectable publish = %q, %v; want a memory-only commit", path, ok)
	}
	if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, oldRaw) {
		t.Fatalf("live thumbnail changed by an unprotected commit: %d bytes, %v", len(got), err)
	}
	assertIndexedThumbnail(t, m, key, oldRaw)
	if got, ok := m.GetMemoryThumbnail(key); !ok || got != img {
		t.Fatalf("memory-only frame missing from the cache: %v, %v", got, ok)
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatalf("staged file survived the memory-only commit: %v", err)
	}

	// The next commit can protect and replace the live thumbnail normally.
	m.mu.Lock()
	gen = m.gen
	m.mu.Unlock()
	if err := os.WriteFile(temp, []byte("next-frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, ok = m.commitDiskThumbIfGen(key, img, temp, 2, 2, gen)
	if !ok || path != dest {
		t.Fatalf("retry commit = %q, %v; want the live path", path, ok)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "next-frame" {
		t.Fatalf("retry thumbnail = %q, %v", got, err)
	}
}

// TestWave5CommitCleanupFailureDoesNotCorruptQuota covers a backup that cannot
// be deleted after a successful commit: the live file must stay indexed and
// counted, and the orphan must stay outside the index and quota.
func TestWave5CommitCleanupFailureDoesNotCorruptQuota(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	const key = "station"
	oldRaw := seedIndexedThumbnail(t, m, key)
	dest := m.diskPath(key)

	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()

	newRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{B: 255, A: 255})
	temp := filepath.Join(dir, ".tmp-capture.jpg")
	if err := os.WriteFile(temp, newRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	m.testDiskPublishOp = func(op, src, dst string) error {
		if op == "cleanup" {
			return errors.New("injected cleanup failure")
		}
		return nil
	}
	img := image.NewRGBA(image.Rect(0, 0, 3, 3))
	path, ok := m.commitDiskThumbIfGen(key, img, temp, 3, 3, gen)
	m.testDiskPublishOp = nil
	if !ok || path != dest {
		t.Fatalf("commit with failed cleanup = %q, %v; want the live path", path, ok)
	}
	if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, newRaw) {
		t.Fatalf("published thumbnail = %d bytes, %v", len(got), err)
	}
	if got, err := os.ReadFile(thumbBackupName(dest)); err != nil || !bytes.Equal(got, oldRaw) {
		t.Fatalf("orphaned backup = %d bytes, %v; want the previous file left for the sweep", len(got), err)
	}
	name := thumbDiskName(key)
	m.mu.Lock()
	_, indexed := m.diskKeys[name]
	_, rejected := m.diskRejected[name]
	m.mu.Unlock()
	m.diskMu.RLock()
	fileCount := len(m.diskEntries)
	entry := m.diskEntries[name]
	diskBytes := m.diskBytes
	m.diskMu.RUnlock()
	if !indexed || rejected || fileCount != 1 || entry == nil || entry.size != int64(len(newRaw)) || diskBytes != int64(len(newRaw)) {
		t.Fatalf("quota after failed cleanup: indexed=%t rejected=%t files=%d entry=%+v diskBytes=%d want %d",
			indexed, rejected, fileCount, entry, diskBytes, len(newRaw))
	}
	if got, ok := m.GetMemoryThumbnail(key); !ok || got != img {
		t.Fatalf("committed frame missing from memory: %v, %v", got, ok)
	}
}

// TestWave5CommitRecoversCrashedBackupAtStartup covers the crash window the
// backup rename introduces: a commit moved the previous live thumbnail aside
// but never published the replacement, so startup must put the previous file
// back instead of letting the stale-temp sweep delete it. Quarantine files and
// backups belonging to completed replacements must stay untouched.
func TestWave5CommitRecoversCrashedBackupAtStartup(t *testing.T) {
	dir := t.TempDir()
	const key = "station"
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	name := thumbDiskName(key)
	backup := filepath.Join(dir, thumbBackupPrefix+name)
	if err := os.WriteFile(backup, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, ".tmp-bad-"+thumbDiskName("other"))
	if err := os.WriteFile(bad, []byte("superseded"), 0o600); err != nil {
		t.Fatal(err)
	}
	const doneKey = "completed"
	doneRaw := makeRound54JPEGBytes(t, 1, 1, color.RGBA{B: 255, A: 255})
	doneName := thumbDiskName(doneKey)
	if err := os.WriteFile(filepath.Join(dir, doneName), doneRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	staleBackup := filepath.Join(dir, thumbBackupPrefix+doneName)
	if err := os.WriteFile(staleBackup, []byte("stale-backup"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	if got, err := os.ReadFile(m.diskPath(key)); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("recovered live thumbnail = %d bytes, %v", len(got), err)
	}
	assertReview4RestoredBackup(t, backup, raw)
	if img, ok := m.GetThumbnail(key); !ok || img.Bounds().Dx() != 2 {
		t.Fatalf("recovered thumbnail not readable: %v, %v", img, ok)
	}
	if got, err := os.ReadFile(filepath.Join(dir, doneName)); err != nil || !bytes.Equal(got, doneRaw) {
		t.Fatalf("completed replacement was disturbed: %d bytes, %v", len(got), err)
	}
	if _, err := os.Stat(staleBackup); err != nil {
		t.Fatalf("completed replacement's backup was reclaimed early: %v", err)
	}
	if _, err := os.Stat(bad); err != nil {
		t.Fatalf("quarantined superseded frame was restored: %v", err)
	}
}

// TestWave5SupersedeStagingNamesAreSweepable keeps the staging names derived
// from the live basename and inside the sweepable temp namespace.
func TestWave5SupersedeStagingNamesAreSweepable(t *testing.T) {
	dest := filepath.Join(t.TempDir(), thumbDiskName("station"))
	for _, name := range []string{thumbBackupName(dest), thumbQuarantineName(dest)} {
		if filepath.Dir(name) != filepath.Dir(dest) {
			t.Fatalf("staging file %q left the cache directory", name)
		}
		if !isStaleTempThumbFileName(filepath.Base(name)) {
			t.Fatalf("staging file %q is not reclaimable by the stale-temp sweep", name)
		}
		if isManagedThumbFileName(filepath.Base(name)) {
			t.Fatalf("staging file %q would be indexed as a thumbnail", name)
		}
		if !strings.HasPrefix(filepath.Base(name), ".tmp-") {
			t.Fatalf("staging file %q is not in the .tmp namespace", name)
		}
	}
}
