//go:build !unix && !windows

package store

import (
	"errors"
	"os"
)

type cleanStampLock struct{}

func openCleanStampLock(string) (*cleanStampLock, error) {
	return nil, errCleanLockUnsupported
}

func (*cleanStampLock) tryLockExclusive() (bool, error)      { return false, errCleanLockUnsupported }
func (*cleanStampLock) lockShared() error                    { return errCleanLockUnsupported }
func (*cleanStampLock) downgradeToShared() error             { return errCleanLockUnsupported }
func (*cleanStampLock) tryUpgradeToExclusive() (bool, error) { return false, errCleanLockUnsupported }
func (*cleanStampLock) Close() error                         { return nil }
func fileHasSingleHardLink(*os.File) bool                    { return false }
func checkSingleHardLinkPath(string) error                   { return nil }

func openRegularNoFollow(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("path is not a regular file")
	}
	return f, nil
}
