package preview

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func review9BWrite(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func review9BColor(img image.Image) color.RGBA {
	if img == nil {
		return color.RGBA{}
	}
	return color.RGBAModel.Convert(img.At(0, 0)).(color.RGBA)
}

func review9BManagedFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && isManagedThumbFileName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names
}

// Finding 1: a second manager must never serve or cache a frame while the
// publishing manager has not committed it (and may still roll it back).
func TestReview9BSecondManagerNeverServesRolledBackFrame(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	const key = "station"

	a := NewManager(dir, "", 1, time.Second)
	t.Cleanup(a.CancelAll)
	a.WaitDiskIndexReady()
	seedIndexedThumbnail(t, a, key)

	b := NewManager(dir, "", 1, time.Second)
	t.Cleanup(b.CancelAll)
	b.WaitDiskIndexReady()

	freshRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	stage := filepath.Join(dir, ".tmp-review9b-second.jpg")
	review9BWrite(t, stage, freshRaw)

	published, release := make(chan struct{}), make(chan struct{})
	var publishOnce, releaseOnce sync.Once
	releasePublication := func() { releaseOnce.Do(func() { close(release) }) }
	defer releasePublication()
	a.testAfterThumbPublish = func() {
		publishOnce.Do(func() { close(published) })
		<-release
	}
	defer func() { a.testAfterThumbPublish = nil }()

	a.mu.Lock()
	gen := a.gen
	a.mu.Unlock()
	committed := make(chan struct {
		path string
		ok   bool
	}, 1)
	go func() {
		path, ok := a.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 3, 3)), stage, 3, 3, gen)
		committed <- struct {
			path string
			ok   bool
		}{path, ok}
	}()

	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("publishing manager never reached the live rename")
	}
	if got, err := os.ReadFile(a.diskPath(key)); err != nil || !bytes.Equal(got, freshRaw) {
		t.Fatalf("paused publication is not live: %d bytes, %v", len(got), err)
	}

	readDone := make(chan struct {
		img image.Image
		ok  bool
	}, 1)
	go func() {
		img, ok := b.GetThumbnail(key)
		readDone <- struct {
			img image.Image
			ok  bool
		}{img, ok}
	}()
	select {
	case r := <-readDone:
		if c := review9BColor(r.img); r.ok && c.G > c.R {
			t.Fatal("second manager served the uncommitted frame while the publisher was paused")
		}
	case <-time.After(150 * time.Millisecond):
		// Expected: the read waits for the shared cache lock.
	}

	a.CancelAll()
	releasePublication()

	select {
	case r := <-committed:
		if r.ok {
			t.Fatalf("cancelled publication reported disk success: %q", r.path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publishing manager did not finish after cancellation")
	}
	select {
	case r := <-readDone:
		if !r.ok || r.img == nil {
			t.Fatalf("second manager could not read the restored frame: ok=%t img=%v", r.ok, r.img)
		}
		if c := review9BColor(r.img); c.R <= c.G {
			t.Fatalf("second manager returned a non-restored frame: color=%v", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second manager stayed blocked after the publisher released the cache lock")
	}
	if img, ok := b.GetMemoryThumbnail(key); ok {
		if c := review9BColor(img); c.R <= c.G {
			t.Fatalf("second manager retained the rolled-back frame in memory: color=%v", c)
		}
	}
}

// Finding 2: recovery on a volume without a directory sync barrier must retire
// a marker whose live file it verified absent instead of blocking the key.
func TestReview9BRecoveryRetiresMarkerWithoutBackupOnUnsupportedDirSync(t *testing.T) {
	setTestDirectorySyncSupport(t, false)
	dir := t.TempDir()
	const key = "station"
	live := filepath.Join(dir, thumbDiskName(key))
	pending := thumbPendingName(live)
	review9BWrite(t, live, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}))
	review9BWrite(t, pending, nil)

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	if _, err := os.Lstat(live); !os.IsNotExist(err) {
		t.Fatalf("unverified live frame survived recovery: %v", err)
	}
	if _, err := os.Lstat(pending); !os.IsNotExist(err) {
		t.Fatalf("recovery left the pending marker behind: %v", err)
	}
	stage := filepath.Join(dir, ".tmp-review9b-retry.jpg")
	review9BWrite(t, stage, makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255}))
	if path, ok := m.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 3, 3)), stage, 3, 3, m.gen); !ok || path != live {
		t.Fatalf("post-recovery commit = %q, %t; want the disk path", path, ok)
	}
}

// Finding 3: a tombstone recorded for one rejected file must not delete a
// different writer's valid replacement.
func TestReview9BStaleTombstoneKeepsReplacementFrame(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	const key, keep = "station", "keep"

	a := NewManager(dir, "", 1, time.Second)
	t.Cleanup(a.CancelAll)
	a.WaitDiskIndexReady()

	keepPath := a.diskPath(keep)
	keepRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	review9BWrite(t, keepPath, keepRaw)
	keepTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(keepPath, keepTime, keepTime); err != nil {
		t.Fatal(err)
	}
	a.refreshDiskKeys()

	first := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	firstStage := filepath.Join(dir, ".tmp-review9b-first.jpg")
	review9BWrite(t, firstStage, first)
	if path, ok := a.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 2, 2)), firstStage, 2, 2, a.gen); !ok || path == "" {
		t.Fatalf("setup commit = %q, %t", path, ok)
	}

	a.testDiskPublishOp = func(op, _, _ string) error {
		if op == "sync-publish" {
			return syscall.EIO
		}
		return nil
	}
	second := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	secondStage := filepath.Join(dir, ".tmp-review9b-second-fail.jpg")
	review9BWrite(t, secondStage, second)
	a.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 3, 3)), secondStage, 3, 3, a.gen)
	a.testDiskPublishOp = nil
	a.mu.Lock()
	_, rejected := a.diskRejected[thumbDiskName(key)]
	a.mu.Unlock()
	if !rejected {
		t.Fatal("setup did not tombstone the rejected frame")
	}
	// Make the rejected frame the oldest quota entry, so only an identity check
	// (not timestamp ordering) can protect the replacement later.
	aged := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(a.diskPath(key), aged, aged); err != nil {
		t.Fatal(err)
	}
	a.diskMu.Lock()
	a.recordDiskThumbEntryLocked(a.diskPath(key))
	a.diskMu.Unlock()

	b := NewManager(dir, "", 1, time.Second)
	t.Cleanup(b.CancelAll)
	b.WaitDiskIndexReady()
	fresh := makeRound54JPEGBytes(t, 4, 4, color.RGBA{B: 255, A: 255})
	freshStage := filepath.Join(dir, ".tmp-review9b-fresh.jpg")
	review9BWrite(t, freshStage, fresh)
	if path, ok := b.commitDiskThumbIfGen(key, image.NewRGBA(image.Rect(0, 0, 4, 4)), freshStage, 4, 4, b.gen); !ok || path == "" {
		t.Fatalf("replacement commit = %q, %t", path, ok)
	}

	a.diskMu.Lock()
	a.evictDiskCacheLocked("", 1, maxDiskCacheBytes)
	a.diskMu.Unlock()

	if got, err := os.ReadFile(a.diskPath(key)); err != nil || !bytes.Equal(got, fresh) {
		t.Fatalf("stale tombstone deleted another manager's valid frame: %d bytes, %v", len(got), err)
	}
	if _, err := os.Lstat(keepPath); !os.IsNotExist(err) {
		t.Fatalf("eviction kept the older valid entry while replacing the newest: %v", err)
	}
}

// Finding 4: quota admission and negative lookups must notice another manager's
// commits instead of trusting a stale local disk index.
func TestReview9BSharedCommitInvalidatesStaleDiskIndex(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()

	a := NewManager(dir, "", 1, time.Second)
	t.Cleanup(a.CancelAll)
	a.WaitDiskIndexReady()
	b := NewManager(dir, "", 1, time.Second)
	t.Cleanup(b.CancelAll)
	b.WaitDiskIndexReady()
	a.mu.Lock()
	a.maxDiskFiles = 1
	a.mu.Unlock()
	b.mu.Lock()
	b.maxDiskFiles = 1
	b.mu.Unlock()

	const one, two = "one", "two"
	oneRaw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	oneStage := filepath.Join(dir, ".tmp-review9b-one.jpg")
	review9BWrite(t, oneStage, oneRaw)
	if path, ok := a.commitDiskThumbIfGen(one, image.NewRGBA(image.Rect(0, 0, 2, 2)), oneStage, 2, 2, a.gen); !ok || path == "" {
		t.Fatalf("first manager commit = %q, %t", path, ok)
	}

	if img, ok := b.GetThumbnail(one); !ok || img == nil {
		t.Fatal("second manager's stale negative lookup missed a frame committed by the first")
	}

	twoRaw := makeRound54JPEGBytes(t, 3, 3, color.RGBA{G: 255, A: 255})
	twoStage := filepath.Join(dir, ".tmp-review9b-two.jpg")
	review9BWrite(t, twoStage, twoRaw)
	if path, ok := b.commitDiskThumbIfGen(two, image.NewRGBA(image.Rect(0, 0, 3, 3)), twoStage, 3, 3, b.gen); !ok || path == "" {
		t.Fatalf("second manager commit = %q, %t", path, ok)
	}

	files := review9BManagedFiles(t, dir)
	if len(files) != 1 {
		t.Fatalf("quota limit 1 left %d files on disk: %v", len(files), files)
	}
	if files[0] != thumbDiskName(two) {
		t.Fatalf("quota evicted the new frame instead of the stale entry: %v", files)
	}
}

// Finding 4 (cross-process path): a commit by another process is signalled by
// its extension of the shared lock file. A manager whose index proves the key
// absent must not keep answering from that stale negative lookup.
func TestReview9BExternalCommitVisibleDespiteStaleIndex(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	const key = "station"

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	// Establish the negative lookup the stale index would keep answering from.
	if img, ok := m.GetThumbnail(key); ok || img != nil {
		t.Fatalf("empty cache served a thumbnail: %v, %t", img, ok)
	}

	// Simulate another process: it writes the thumbnail and extends the shared
	// lock file it holds, without touching this process's generation map.
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	review9BWrite(t, m.diskPath(key), raw)
	lockFile, err := os.OpenFile(filepath.Join(dir, thumbCacheLockName), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockFile.Write([]byte{0}); err != nil {
		_ = lockFile.Close()
		t.Fatal(err)
	}
	if err := lockFile.Close(); err != nil {
		t.Fatal(err)
	}

	if img, ok := m.GetThumbnail(key); !ok || img == nil {
		t.Fatal("external commit stayed hidden behind this manager's stale index")
	}
}

// Finding 6: CancelAll must release a capture whose FFmpeg finished while the
// shared cache lock is held, and clean up its staging file.
func TestReview9BCancelledCommitLeavesCacheLock(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	unlock, err := lockThumbCache(dir)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()

	stage := filepath.Join(dir, ".tmp-review9b-blocked.jpg")
	review9BWrite(t, stage, makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255}))
	m.mu.Lock()
	gen := m.gen
	job := &thumbJob{
		key:       "station",
		parentCtx: context.Background(),
		mgrCtx:    m.runCtx,
		timeout:   time.Second,
		gen:       gen,
	}
	m.mu.Unlock()

	done := make(chan struct {
		path string
		ok   bool
	}, 1)
	go func() {
		path, ok := m.commitDiskThumbMetaIfGen("station", image.NewRGBA(image.Rect(0, 0, 2, 2)), stage, StreamMeta{Width: 2, Height: 2}, gen, job)
		done <- struct {
			path string
			ok   bool
		}{path, ok}
	}()
	time.Sleep(200 * time.Millisecond) // let the publication block on the cache lock
	m.CancelAll()
	select {
	case r := <-done:
		if r.ok {
			t.Fatalf("cancelled publication reported disk success: %q", r.path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled capture stayed blocked on the cache lock")
	}
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("staging file survived cancellation: %v", err)
	}
	unlock()
	released = true
}

// Finding 7: a clean read-only cache directory (no lock file can be created)
// must still serve its existing thumbnails.
func TestReview9BReadOnlyCacheRemainsReadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can create the lock file in a read-only directory")
	}
	dir := t.TempDir()
	const key = "station"
	raw := makeRound54JPEGBytes(t, 2, 2, color.RGBA{R: 255, A: 255})
	review9BWrite(t, filepath.Join(dir, thumbDiskName(key)), raw)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()
	if img, ok := m.GetThumbnail(key); !ok || img == nil {
		t.Fatal("read-only cache thumbnail was unreadable")
	}
}
