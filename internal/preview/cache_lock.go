package preview

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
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

// thumbCacheLockTokenSize is the fixed width of the change-detection token
// every holder overwrites at offset 0 of the lock file. A fixed-width
// monotonic generation plus a random nonce keeps the observable state moving
// on every mutation without ever growing the file, so the stamp cannot wrap
// into an earlier value the way an appended-byte counter did.
const thumbCacheLockTokenSize = 16

// thumbCacheLockToken is the cross-process mutation token: an 8-byte
// big-endian generation followed by an 8-byte nonce that is regenerated when
// the file is created or holds a stale legacy payload. The generation is
// incremented under the exclusive file lock, so every cooperating process
// observes a strict progression, and the nonce keeps a recreated file from
// repeating an earlier token.
type thumbCacheLockToken [thumbCacheLockTokenSize]byte

// nextThumbCacheLockToken returns the token a holder must publish after a
// mutation. cur is the token currently stored in the lock file (have is false
// for an empty, legacy or unreadable file); a missing nonce makes the next
// token start a fresh random epoch instead of counting from a zero payload.
func nextThumbCacheLockToken(cur thumbCacheLockToken, have bool) thumbCacheLockToken {
	next := cur
	nonceEmpty := true
	for _, b := range cur[8:] {
		if b != 0 {
			nonceEmpty = false
			break
		}
	}
	if !have || nonceEmpty {
		next = thumbCacheLockToken{}
		if _, err := rand.Read(next[8:]); err != nil {
			// crypto/rand does not fail in practice; keep the token moving with
			// a time-derived nonce rather than repeating the previous value.
			binary.BigEndian.PutUint64(next[8:], uint64(time.Now().UnixNano()))
		}
	}
	gen := binary.BigEndian.Uint64(next[:8]) + 1
	if gen == 0 {
		gen = 1
	}
	binary.BigEndian.PutUint64(next[:8], gen)
	return next
}

func isCacheLockReadOnlyError(err error) bool {
	return errors.Is(err, errCacheLockReadOnly)
}

type localThumbCacheLock struct {
	sem  chan struct{}
	refs int
	// touch rewrites the fixed-width mutation token through the descriptor that
	// currently holds the lock and returns the stamp the file carries after the
	// write. Reading the stamp through the held descriptor matters on Windows,
	// where the directory entry os.Stat consults can lag a write made through
	// an open handle.
	touch func() (thumbCacheDirStamp, bool)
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
// another process, which cannot share this process's generation. token is the
// fixed-width mutation token stored in the shared lock file; modTime and size
// remain part of the stamp so a legacy writer that still appends bytes, or a
// lock file that cannot be read token-wise, is still detected.
type thumbCacheDirStamp struct {
	modTime time.Time
	size    int64
	token   thumbCacheLockToken
}

func thumbCacheDirStampOf(info os.FileInfo) thumbCacheDirStamp {
	return thumbCacheDirStamp{modTime: info.ModTime(), size: info.Size()}
}

func (s thumbCacheDirStamp) equal(other thumbCacheDirStamp) bool {
	return s.modTime.Equal(other.modTime) && s.size == other.size && s.token == other.token
}

// thumbCacheChangeStamp reads the state every cooperating writer updates while
// holding the shared lock. Writers overwrite a fixed-width token at offset 0 of
// the lock file after each mutation, so a manager's own staging files, which
// also change the cache directory mtime, never look like an external change.
// The directory itself is only the fallback when the lock file cannot be
// inspected (read-only mounts, or a non-regular entry squatting on the name).
func thumbCacheChangeStamp(dir string) thumbCacheDirStamp {
	if stamp, ok := thumbCacheLockStamp(filepath.Join(dir, thumbCacheLockName)); ok {
		return stamp
	}
	if info, err := os.Stat(dir); err == nil {
		return thumbCacheDirStampOf(info)
	}
	return thumbCacheDirStamp{}
}

// thumbCacheLockStamp reads the lock file's metadata and mutation token without
// following a symlink. A lock file that is absent, non-regular or unreadable
// reports false so the caller can fall back to the directory stamp.
func thumbCacheLockStamp(path string) (thumbCacheDirStamp, bool) {
	f, err := openPreviewFileNoFollow(path)
	if err != nil {
		return thumbCacheDirStamp{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return thumbCacheDirStamp{}, false
	}
	var token thumbCacheLockToken
	if _, err := f.ReadAt(token[:], 0); err != nil && err != io.EOF {
		return thumbCacheDirStamp{}, false
	}
	return thumbCacheDirStamp{modTime: info.ModTime(), size: info.Size(), token: token}, true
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
	stamp, haveStamp := touchSharedThumbCacheLock(ref.key)
	if !haveStamp {
		// No descriptor of ours holds the lock (or the write failed): fall back
		// to the observable file state so the generation still advances.
		stamp = thumbCacheChangeStamp(ref.path)
	}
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

// touchSharedThumbCacheLock publishes a mutation through the descriptor that
// currently holds the lock. The fixed-width token overwrite is the
// cross-process signal that a mutation happened; the in-process generation map
// already covers managers in this process. Best effort: a read-only or exotic
// filesystem just leaves the stamp unchanged. The descriptor is only valid
// while its holder owns the per-directory semaphore, so callers must hold the
// shared cache lock; the release path clears touch before closing the
// descriptor.
func touchSharedThumbCacheLock(key string) (thumbCacheDirStamp, bool) {
	thumbCacheLocks.Lock()
	local := thumbCacheLocks.byDir[key]
	var touch func() (thumbCacheDirStamp, bool)
	if local != nil {
		touch = local.touch
	}
	thumbCacheLocks.Unlock()
	if touch != nil {
		return touch()
	}
	return thumbCacheDirStamp{}, false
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
