//go:build windows

package store

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/windows"
)

// cleanStampLock implements an atomic EX<->SH two-byte LockFileEx protocol on
// Windows so EX->SH downgrade and SH->EX upgrade NEVER leave an unguarded
// window where another process could acquire EX or observe an unguarded handle:
//   - Byte 0 (offset=0, len=1): Exclusive gate (held EX during tryLockExclusive,
//     downgradeToShared, tryUpgradeToExclusive, and held SH transiently during lockShared).
//   - Byte 1 (offset=1, len=1): Presence lock (held EX for exclusive owners,
//     held SH for shared owners).
//
// Invariants (verified exhaustively in TestBFS_CleanShutdownLockProtocol):
//   - Exclusive ownership holds EX on BOTH byte 0 and byte 1.
//   - Shared ownership holds SH on byte 1.
//   - downgradeToShared releases byte 1 (EX) while STILL holding byte 0 (EX),
//     acquires byte 1 (SH), and only then releases byte 0 (EX).
//   - tryUpgradeToExclusive acquires byte 0 (EX|NB), releases byte 1 (SH), tries
//     byte 1 (EX|NB), and on contention re-acquires byte 1 (SH) before releasing byte 0 (EX).
//   - Acquisition order is strictly byte 0 -> byte 1 (never reversed while blocking),
//     making the protocol deadlock-free.
type cleanStampLock struct {
	handle windows.Handle
	byte0  bool
	byte1  bool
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

func (l *cleanStampLock) lockByte(offset uint32, flags uint32) error {
	ol := windows.Overlapped{Offset: offset}
	return windows.LockFileEx(l.handle, flags, 0, 1, 0, &ol)
}

func (l *cleanStampLock) unlockByte(offset uint32) error {
	ol := windows.Overlapped{Offset: offset}
	return windows.UnlockFileEx(l.handle, 0, 1, 0, &ol)
}

func (l *cleanStampLock) unlockAll() error {
	if l == nil || l.handle == 0 {
		return nil
	}
	var err0, err1 error
	if l.byte1 {
		err1 = l.unlockByte(1)
		l.byte1 = false
	}
	if l.byte0 {
		err0 = l.unlockByte(0)
		l.byte0 = false
	}
	return errors.Join(err0, err1)
}

func (l *cleanStampLock) tryLockExclusive() (bool, error) {
	if l == nil || l.handle == 0 {
		return false, errors.New("clean lock closed")
	}
	if err := l.lockByte(0, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false, nil
		}
		return false, err
	}
	l.byte0 = true
	if err := l.lockByte(1, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY); err != nil {
		_ = l.unlockByte(0)
		l.byte0 = false
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false, nil
		}
		return false, err
	}
	l.byte1 = true
	if !handleHasSingleHardLink(l.handle) {
		_ = l.unlockAll()
		return false, errors.New("clean lock path must not have multiple hard links")
	}
	return true, nil
}

func (l *cleanStampLock) lockShared() error {
	if l == nil || l.handle == 0 {
		return errors.New("clean lock closed")
	}
	// Acquire byte 0 (SH) first so we block behind any active exclusive owner
	// (including one in mid-downgrade or mid-upgrade), then acquire byte 1 (SH)
	// and release byte 0 (SH).
	if err := l.lockByte(0, 0); err != nil {
		return err
	}
	l.byte0 = true
	if err := l.lockByte(1, 0); err != nil {
		_ = l.unlockByte(0)
		l.byte0 = false
		return err
	}
	l.byte1 = true
	if err := l.unlockByte(0); err != nil {
		_ = l.unlockAll()
		return err
	}
	l.byte0 = false
	if !handleHasSingleHardLink(l.handle) {
		_ = l.unlockAll()
		return errors.New("clean lock path must not have multiple hard links")
	}
	return nil
}

func (l *cleanStampLock) downgradeToShared() error {
	if l == nil || l.handle == 0 {
		return errors.New("clean lock closed")
	}
	// Hold byte 0 (EX) continuously while switching byte 1 from EX to SH so no
	// peer can acquire EX or pass the shared gate during the transition.
	if l.byte1 {
		if err := l.unlockByte(1); err != nil {
			return err
		}
		l.byte1 = false
	}
	if err := l.lockByte(1, 0); err != nil {
		_ = l.unlockAll()
		return err
	}
	l.byte1 = true
	if l.byte0 {
		if err := l.unlockByte(0); err != nil {
			_ = l.unlockAll()
			return err
		}
		l.byte0 = false
	}
	return nil
}

func (l *cleanStampLock) tryUpgradeToExclusive() (bool, error) {
	if l == nil || l.handle == 0 {
		return false, errors.New("clean lock closed")
	}
	if err := l.lockByte(0, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false, nil
		}
		return false, err
	}
	l.byte0 = true
	if l.byte1 {
		if err := l.unlockByte(1); err != nil {
			_ = l.unlockByte(0)
			l.byte0 = false
			return false, err
		}
		l.byte1 = false
	}
	if err := l.lockByte(1, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY); err != nil {
		// Another handle still holds byte 1 (SH); re-acquire SH on byte 1 while
		// byte 0 (EX) still prevents any exclusive peer from taking byte 1, then
		// release byte 0 (EX).
		if shErr := l.lockByte(1, 0); shErr == nil {
			l.byte1 = true
		}
		_ = l.unlockByte(0)
		l.byte0 = false
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false, nil
		}
		return false, err
	}
	l.byte1 = true
	if !handleHasSingleHardLink(l.handle) {
		_ = l.unlockAll()
		return false, errors.New("clean lock path must not have multiple hard links")
	}
	return true, nil
}

func openRegularNoFollow(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, err
	}
	fileType, err := windows.GetFileType(h)
	if err != nil || fileType != windows.FILE_TYPE_DISK {
		_ = windows.CloseHandle(h)
		return nil, errors.New("path is not a regular disk file")
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = windows.CloseHandle(h)
		return nil, errors.New("path is not a regular file")
	}
	f := os.NewFile(uintptr(h), path)
	if f == nil {
		_ = windows.CloseHandle(h)
		return nil, errors.New("invalid file handle")
	}
	return f, nil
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
	l.byte0 = false
	l.byte1 = false
	return windows.CloseHandle(h)
}
