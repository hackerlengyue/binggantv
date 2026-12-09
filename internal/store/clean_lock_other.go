//go:build !unix && !windows

package store

import "os"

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
