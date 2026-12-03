package subtitle

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// asrDirCaseSensitivityOf asks Windows whether dir honors case-sensitive
// filenames. Opening the directory with FILE_READ_ATTRIBUTES is required for
// GetFileInformationByHandleEx(FileCaseSensitiveInfo); a handle opened with no
// access rights fails the query on some filesystems, so every failure is
// reported as asrCaseUnknown instead of being mistaken for a confirmed
// case-insensitive directory. Unknown keeps the safe identity fallback in
// sameASRSlotBase authoritative.
func asrDirCaseSensitivityOf(dir string) asrDirCaseSensitivity {
	type fileCaseSensitiveInfo struct{ Flags uint32 }

	longDir, err := asrWindowsLongPath(dir)
	if err != nil {
		return asrCaseUnknown
	}
	path, err := windows.UTF16PtrFromString(longDir)
	if err != nil {
		return asrCaseUnknown
	}
	h, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return asrCaseUnknown
	}
	defer windows.CloseHandle(h)

	var info fileCaseSensitiveInfo
	err = windows.GetFileInformationByHandleEx(h, windows.FileCaseSensitiveInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return asrCaseSensitivityFromDirFlags(info.Flags, err == nil)
}
