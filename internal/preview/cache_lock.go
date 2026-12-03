package preview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// This file stays in the cache directory so that every process locks the same
// file. Cache inventory and cleanup only recognize managed thumbnails and temps.
const thumbCacheLockName = ".preview-cache.lock"

// errCacheLockReadOnly reports that the cache directory does not permit
// creating or opening the shared lock file (for example a read-only cache
// mount). Read paths may fall back to a marker-checked unlocked read; write
// paths keep failing closed into memory-only mode.
var errCacheLockReadOnly = errors.New("preview cache lock unavailable on read-only cache")

// thumbCacheLockPollInterval bounds how long a cancelled publisher waits for
// another holder to release the OS file lock.
const thumbCacheLockPollInterval = 5 * time.Millisecond

func isCacheLockReadOnlyError(err error) bool {
	return errors.Is(err, errCacheLockReadOnly)
}

type localThumbCacheLock struct {
	sem   chan struct{}
	refs  int
	touch func()
}

var thumbCacheLocks = struct {
	sync.Mutex
	byDir map[string]*localThumbCacheLock
}{byDir: make(map[string]*localThumbCacheLock)}

// lockThumbCache serializes mutations by cache directory, both within this
// process and with other processes. Take it after diskMu at the operation's
// entry point. Nested recovery, indexing, and quota helpers reuse that lock.
func lockThumbCache(dir string) (func(), error) {
	return lockThumbCacheContext(context.Background(), dir)
}

// lockThumbCacheContext is lockThumbCache with cancellable acquisition at both
// layers: the in-process semaphore and the OS file lock. A capture waiting to
// publish releases the lock wait as soon as its context is cancelled, so
// CancelAll never strands a finished worker behind another publisher.
func lockThumbCacheContext(ctx context.Context, dir string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// A context cancelled before the lock is requested must never create the
	// lock file or take either lock layer.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dir == "" {
		return func() {}, nil
	}
	ref, err := thumbCacheDirRefOf(dir)
	if err != nil {
		return nil, err
	}
	key := ref.key
	thumbCacheLocks.Lock()
	local := thumbCacheLocks.byDir[key]
	if local == nil {
		local = &localThumbCacheLock{sem: make(chan struct{}, 1)}
		thumbCacheLocks.byDir[key] = local
	}
	local.refs++
	thumbCacheLocks.Unlock()

	dropRef := func() {
		thumbCacheLocks.Lock()
		local.refs--
		if local.refs == 0 && thumbCacheLocks.byDir[key] == local {
			delete(thumbCacheLocks.byDir, key)
		}
		thumbCacheLocks.Unlock()
	}
	select {
	case local.sem <- struct{}{}:
	case <-ctx.Done():
		dropRef()
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-local.sem
		dropRef()
		return nil, err
	}
	releaseLocal := func() {
		<-local.sem
		dropRef()
	}
	releaseFile, touch, err := lockThumbCacheFileContext(ctx, filepath.Join(ref.path, thumbCacheLockName))
	if err != nil {
		releaseLocal()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		// The context was cancelled while the OS lock was being acquired;
		// release it instead of handing it to a caller whose work is abandoned.
		releaseFile()
		releaseLocal()
		return nil, err
	}
	thumbCacheLocks.Lock()
	local.touch = touch
	thumbCacheLocks.Unlock()
	return func() {
		thumbCacheLocks.Lock()
		local.touch = nil
		thumbCacheLocks.Unlock()
		releaseFile()
		releaseLocal()
	}, nil
}

// thumbCacheDirRef is the pair the shared cache lock needs: key names the
// in-process mutex/state entry by directory identity, and path is the resolved
// directory used for OS file operations with its original case preserved.
type thumbCacheDirRef struct {
	key  string
	path string
}

// thumbCacheDirRefOf resolves dir for locking. Windows paths are
// case-insensitive for lookups but a lowercase spelling can address a
// different directory on a case-sensitive NTFS volume, so the OS path keeps the
// resolved case. The in-process key is the directory identity (textual path on
// a second attempt) so two spellings of the same directory share one mutex
// without ever lowercasing the path we open.
func thumbCacheDirRefOf(dir string) (thumbCacheDirRef, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return thumbCacheDirRef{}, err
	}
	resolved, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return thumbCacheDirRef{}, err
	}
	if cached, ok := thumbCacheDirRefs.Load(resolved); ok {
		return cached.(thumbCacheDirRef), nil
	}
	if id, ok := thumbDirectoryIdentity(resolved); ok {
		ref := thumbCacheDirRef{key: "id:" + id, path: resolved}
		thumbCacheDirRefs.Store(resolved, ref)
		return ref, nil
	}
	key := resolved
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	ref := thumbCacheDirRef{key: "path:" + key, path: resolved}
	thumbCacheDirRefs.Store(resolved, ref)
	return ref, nil
}

// thumbCacheDirRefs caches resolved directory refs so render-path shared-state
// checks do not open a directory handle for every lookup. A directory deleted
// and recreated at the same resolved path keeps its old in-process lock entry,
// which only over-serializes calls in this process; the OS lock is always
// opened through the current path.
var thumbCacheDirRefs sync.Map // resolved path -> thumbCacheDirRef

// thumbCacheDirStamp is the observable state used to detect changes made by
// another process, which cannot share this process's generation.
type thumbCacheDirStamp struct {
	modTime time.Time
	size    int64
}

func thumbCacheDirStampOf(info os.FileInfo) thumbCacheDirStamp {
	return thumbCacheDirStamp{modTime: info.ModTime(), size: info.Size()}
}

func (s thumbCacheDirStamp) equal(other thumbCacheDirStamp) bool {
	return s.modTime.Equal(other.modTime) && s.size == other.size
}

// thumbCacheChangeStamp reads the state every cooperating writer updates while
// holding the shared lock. Writers extend the lock file after each mutation, so
// a manager's own staging files, which also change the cache directory mtime,
// never look like an external change. The directory itself is only the fallback
// when the lock file cannot be inspected (read-only mounts).
func thumbCacheChangeStamp(dir string) thumbCacheDirStamp {
	if info, err := os.Stat(filepath.Join(dir, thumbCacheLockName)); err == nil {
		return thumbCacheDirStampOf(info)
	}
	if info, err := os.Stat(dir); err == nil {
		return thumbCacheDirStampOf(info)
	}
	return thumbCacheDirStamp{}
}

type thumbCacheSharedDir struct {
	gen   uint64
	stamp thumbCacheDirStamp
	known bool
}

// thumbCacheShared tracks, per cache directory, a generation bumped by every
// in-process mutation and the directory stamp observed after it. Managers keep
// their own last-seen generation/stamp; a mismatch means another manager (or,
// through the stamp, another process) changed the directory and the local disk
// index must be reconciled before quota admission or a negative lookup trusts
// it.
var thumbCacheShared = struct {
	sync.Mutex
	byDir map[string]*thumbCacheSharedDir
}{byDir: make(map[string]*thumbCacheSharedDir)}

func sharedThumbCacheState(dir string) (gen uint64, stamp thumbCacheDirStamp, known bool) {
	ref, err := thumbCacheDirRefOf(dir)
	if err != nil {
		return 0, thumbCacheDirStamp{}, false
	}
	thumbCacheShared.Lock()
	defer thumbCacheShared.Unlock()
	st := thumbCacheShared.byDir[ref.key]
	if st == nil || !st.known {
		return 0, thumbCacheDirStamp{}, false
	}
	return st.gen, st.stamp, true
}

// noteSharedThumbCacheMutation records that the caller changed dir (while
// holding the shared lock) and returns the new generation plus the stamp the
// directory carries afterwards.
func noteSharedThumbCacheMutation(dir string) (uint64, thumbCacheDirStamp) {
	ref, err := thumbCacheDirRefOf(dir)
	if err != nil {
		return 0, thumbCacheDirStamp{}
	}
	touchSharedThumbCacheLock(ref.key)
	stamp := thumbCacheChangeStamp(ref.path)
	thumbCacheShared.Lock()
	st := thumbCacheShared.byDir[ref.key]
	if st == nil {
		st = &thumbCacheSharedDir{}
		thumbCacheShared.byDir[ref.key] = st
	}
	st.gen++
	st.stamp, st.known = stamp, true
	gen := st.gen
	thumbCacheShared.Unlock()
	return gen, stamp
}

// touchSharedThumbCacheLock extends the lock file through the descriptor that
// currently holds it. The growth is the cross-process signal that a mutation
// happened; the in-process generation map already covers managers in this
// process. Best effort: a read-only or exotic filesystem just leaves the stamp
// unchanged.
func touchSharedThumbCacheLock(key string) {
	thumbCacheLocks.Lock()
	local := thumbCacheLocks.byDir[key]
	var touch func()
	if local != nil {
		touch = local.touch
	}
	thumbCacheLocks.Unlock()
	if touch != nil {
		touch()
	}
}

// lockThumbCacheForRead acquires the shared cache lock for a disk read. A
// read-only cache directory yields locked=false with a nil error so the caller
// can fall back to a marker-checked unlocked read; every other failure aborts
// the read.
func lockThumbCacheForRead(ctx context.Context, dir string) (unlock func(), locked bool, err error) {
	unlock, err = lockThumbCacheContext(ctx, dir)
	if err == nil {
		return unlock, true, nil
	}
	if isCacheLockReadOnlyError(err) {
		return nil, false, nil
	}
	return nil, false, err
}

// formatLockError wraps a read-only lock failure so callers can recognise it.
func formatLockError(err error) error {
	return fmt.Errorf("%w: %v", errCacheLockReadOnly, err)
}
