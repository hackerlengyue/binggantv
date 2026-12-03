//go:build !windows

// Package fileops publishes staged files and handles transient Windows locks.
package fileops

import (
	"errors"
	"io"
	"os"
	"syscall"
)

var (
	renameNoReplaceFn = renameNoReplaceNative
	linkFileFn        = os.Link
	removeFileFn      = os.Remove
)

func Retry(change func() error) error { return change() }

func Replace(src, dst string) error { return os.Rename(src, dst) }

func ReplaceIn(root *os.Root, src, dst string) error { return root.Rename(src, dst) }

func Remove(path string) error { return os.Remove(path) }

// RestoreNoClobber renames src to dst only when dst does not exist. It prefers
// a native atomic no-replace rename (RENAME_EXCL on Darwin, RENAME_NOREPLACE on
// Linux) so volumes without hard-link support such as exFAT can still recover
// backups safely. When the filesystem or OS does not implement no-replace
// rename, it falls back to hard-link + unlink, and finally to an O_EXCL copy +
// unlink when hard links are also unsupported.
func RestoreNoClobber(src, dst string) error {
	return RestoreNoClobberWithCopyCheckpoint(src, dst, nil)
}

// RestoreNoClobberWithCopyCheckpoint publishes an already synced staging file.
// When falling back to an exclusive copy, it opens dst with O_EXCL first so an
// EEXIST collision with another writer never leaves a stale recovery marker,
// then invokes checkpoint with the newly created (0-byte) destination's file
// identity before writing any bytes.
func RestoreNoClobberWithCopyCheckpoint(src, dst string, checkpoint func(os.FileInfo) error) error {
	return RestoreNoClobberWithCopyRecovery(src, dst, nil, checkpoint)
}

// RestoreNoClobberWithCopyRecovery lets a caller record copy intent before
// O_EXCL can expose an empty destination. A checkpoint records the new file
// identity before copying any bytes. Neither callback runs on an atomic move.
func RestoreNoClobberWithCopyRecovery(src, dst string, prepare func() error, checkpoint func(os.FileInfo) error) error {
	err := renameNoReplaceFn(src, dst)
	if err == nil {
		return nil
	}
	if !isNoReplaceUnsupported(err) {
		return &os.LinkError{Op: "restore", Old: src, New: dst, Err: err}
	}

	if linkErr := linkFileFn(src, dst); linkErr == nil {
		// Unlink the source only while it is still the file that was linked.
		// A concurrent writer may have moved it aside and created a replacement
		// at src; removing that replacement would destroy data this restore
		// never consumed.
		if linked, err := os.Lstat(dst); err == nil {
			if cur, err := os.Lstat(src); err == nil && os.SameFile(linked, cur) {
				// A cleaner may unlink src between the Lstat above and the
				// removal; dst is already published, so a vanished source is
				// success, not a failed restore.
				if err := removeFileFn(src); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
		return nil
	} else if !isHardLinkUnsupported(linkErr) {
		return linkErr
	}

	return restoreCopyExclusive(src, dst, prepare, checkpoint)
}

func isNoReplaceUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EINVAL)
}

func isHardLinkUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.EMLINK)
}

func restoreCopyExclusive(src, dst string, prepare func() error, checkpoint func(os.FileInfo) error) error {
	sf, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer sf.Close()
	info, err := sf.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return &os.PathError{Op: "restore", Path: src, Err: os.ErrInvalid}
	}
	if prepare != nil {
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			if err != nil {
				return err
			}
			return &os.PathError{Op: "restore", Path: dst, Err: os.ErrExist}
		}
		if err := prepare(); err != nil {
			return err
		}
	}
	df, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	dfInfo, statErr := df.Stat()
	ok := false
	defer func() {
		if !ok {
			if statErr == nil {
				if cur, err := os.Lstat(dst); err == nil && os.SameFile(dfInfo, cur) {
					_ = os.Remove(dst)
				}
			}
			_ = df.Close()
		}
	}()
	if statErr != nil {
		return statErr
	}
	if checkpoint != nil {
		if err := checkpoint(dfInfo); err != nil {
			return err
		}
	}
	if _, err := io.Copy(df, sf); err != nil {
		return err
	}
	if err := setFileModTimeByDescriptor(df, info.ModTime()); err != nil {
		return &os.PathError{Op: "restore timestamps", Path: dst, Err: err}
	}
	if err := df.Sync(); err != nil {
		return err
	}
	cur, err := os.Lstat(dst)
	if err != nil {
		return err
	}
	if !os.SameFile(dfInfo, cur) {
		return &os.PathError{Op: "restore", Path: dst, Err: os.ErrExist}
	}
	if err := df.Close(); err != nil {
		return err
	}
	ok = true
	// The copy consumed sf, but a concurrent writer may have moved that file
	// aside and created a replacement at src. Only unlink the path when it
	// still names the file this restore copied. A source unlinked in the window
	// between the lookup and the removal is not a restore failure: dst is
	// already fully published.
	if cur, err := os.Lstat(src); err == nil && os.SameFile(info, cur) {
		if err := removeFileFn(src); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
