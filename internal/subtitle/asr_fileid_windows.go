//go:build windows

package subtitle

import (
	"os"

	"golang.org/x/sys/windows"
)

// asrFileIdentity is the identity the kernel assigns to one filesystem object,
// independent of its path. A replacement file created with identical bytes,
// permissions and modification time still has a different file index, so
// comparing this identity is the only reliable way to tell a fresh install
// apart from the occupant a deletion marker or publication journal was written
// for.
type asrFileIdentity struct {
	volume uint64
	index  uint64
	valid  bool
}

// asrFileIdentityOf queries the volume serial number and file index of path.
// Win32FileAttributeData carries neither, so the file has to be opened. The
// caller's info decides whether the final reparse point itself or its target is
// identified: an Lstat-derived symlink info opens the link with
// FILE_FLAG_OPEN_REPARSE_POINT, while Stat-derived info opens the resolved
// target. Without that flag a symlink pin would record the target's identity,
// and replacing only the target would invalidate a marker for the unchanged
// link and prevent its deferred unlink. A failed query reports an invalid
// identity and callers fail closed instead of assuming the occupant is
// unchanged.
func asrFileIdentityOf(path string, info os.FileInfo) asrFileIdentity {
	longPath, err := asrWindowsLongPath(path)
	if err != nil {
		return asrFileIdentity{}
	}
	p, err := windows.UTF16PtrFromString(longPath)
	if err != nil {
		return asrFileIdentity{}
	}
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if info != nil && info.Mode()&os.ModeSymlink != 0 {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return asrFileIdentity{}
	}
	defer windows.CloseHandle(h)
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &data); err != nil {
		return asrFileIdentity{}
	}
	return asrFileIdentity{
		volume: uint64(data.VolumeSerialNumber),
		index:  uint64(data.FileIndexHigh)<<32 | uint64(data.FileIndexLow),
		valid:  true,
	}
}
