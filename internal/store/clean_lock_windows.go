//go:build windows

package store

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/windows"
)

type cleanStampLock struct {
	handle windows.Handle
	locked bool
}

func openCleanStampLock(lockPath string) (*cleanStampLock, error) {
	if !validWindowsDatabasePath(lockPath) {
		return nil, errors.New("invalid Windows clean lock path")
	}
	name, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(
		name,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, err
	}
	fileType, err := windows.GetFileType(h)
	if err != nil || fileType != windows.FILE_TYPE_DISK {
		_ = windows.CloseHandle(h)
		return nil, errors.New("clean lock path must be a disk file")
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = windows.CloseHandle(h)
		return nil, errors.New("clean lock path must be a regular file")
	}
	if info.NumberOfLinks != 1 {
		_ = windows.CloseHandle(h)
		return nil, errors.New("clean lock path must not have multiple hard links")
	}
	if err := privateDBFile(lockPath); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	return &cleanStampLock{handle: h}, nil
}

func (l *cleanStampLock) unlockLocked() error {
	if l == nil || l.handle == 0 || !l.locked {
		return nil
	}
	var ol windows.Overlapped
	err := windows.UnlockFileEx(l.handle, 0, 1, 0, &ol)
	l.locked = false
	return err
}

func (l *cleanStampLock) tryLockExclusive() (bool, error) {
	if l == nil || l.handle == 0 {
		return false, errors.New("clean lock closed")
	}
	var ol windows.Overlapped
	err := windows.LockFileEx(
		l.handle,
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ol,
	)
	if err == nil {
		l.locked = true
		if !handleHasSingleHardLink(l.handle) {
			_ = l.unlockLocked()
			return false, errors.New("clean lock path must not have multiple hard links")
		}
		return true, nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return false, err
}

func (l *cleanStampLock) lockShared() error {
	if l == nil || l.handle == 0 {
		return errors.New("clean lock closed")
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(l.handle, 0, 0, 1, 0, &ol); err != nil {
		return err
	}
	l.locked = true
	if !handleHasSingleHardLink(l.handle) {
		_ = l.unlockLocked()
		return errors.New("clean lock path must not have multiple hard links")
	}
	return nil
}

func (l *cleanStampLock) downgradeToShared() error {
	if err := l.unlockLocked(); err != nil {
		return err
	}
	return l.lockShared()
}

func (l *cleanStampLock) tryUpgradeToExclusive() (bool, error) {
	if err := l.unlockLocked(); err != nil {
		return false, err
	}
	return l.tryLockExclusive()
}

func handleHasSingleHardLink(h windows.Handle) bool {
	if h == 0 {
		return false
	}
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(h, &info)
	return err == nil && info.NumberOfLinks == 1
}

func fileHasSingleHardLink(f *os.File) bool {
	if f == nil {
		return false
	}
	ok := handleHasSingleHardLink(windows.Handle(f.Fd()))
	runtime.KeepAlive(f)
	return ok
}

func checkSingleHardLinkPath(_ string) error {
	// Windows privateDBFile -> restrictPathToCurrentUser already rejects NumberOfLinks > 1.
	return nil
}

func (l *cleanStampLock) Close() error {
	if l == nil || l.handle == 0 {
		return nil
	}
	h := l.handle
	l.handle = 0
	l.locked = false
	return windows.CloseHandle(h)
}
