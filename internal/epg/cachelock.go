package epg

import (
	"path/filepath"

	"binggantv/internal/store/fileops"
)

// cacheDirLockName is the advisory lock file that serializes disk-cache
// reads and mutations between processes sharing one cache directory. It
// deliberately matches none of the guide, sidecar or scratch-file naming rules,
// so cache inventory, pruning and clearing never treat it as cache content.
const cacheDirLockName = "kankan-epg-cache.lock"

func lockCacheDir(dir string) (func(), error) {
	return fileops.LockPath(filepath.Join(dir, cacheDirLockName), true)
}

func tryRLockCacheDir(dir string) (func(), bool, error) {
	return fileops.TryLockPath(filepath.Join(dir, cacheDirLockName), false)
}

func tryLockCacheDir(dir string) (func(), bool, error) {
	return fileops.TryLockPath(filepath.Join(dir, cacheDirLockName), true)
}
