//go:build windows

package fileops

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

const fileCSFlagCaseSensitiveDir = 0x1 // FILE_CS_FLAG_CASE_SENSITIVE_DIR

// QueryDirCaseSensitivity queries Windows FileCaseSensitiveInfo on dir using
// FILE_READ_ATTRIBUTES | FILE_FLAG_BACKUP_SEMANTICS. Returns DirCaseUnknown and
// the underlying Win32 error when the directory cannot be opened or the
// filesystem does not support FileCaseSensitiveInfo.
func QueryDirCaseSensitivity(dir string) (DirCaseSensitivity, error) {
	type fileCaseSensitiveInfo struct{ Flags uint32 }

	longDir, err := NormalizeWindowsLongPath(dir, true)
	if err != nil {
		return DirCaseUnknown, err
	}
	path, err := windows.UTF16PtrFromString(longDir)
	if err != nil {
		return DirCaseUnknown, err
	}
	h, err := windows.CreateFile(
		path,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return DirCaseUnknown, err
	}
	defer windows.CloseHandle(h)

	var info fileCaseSensitiveInfo
	if err := windows.GetFileInformationByHandleEx(
		h,
		windows.FileCaseSensitiveInfo,
		(*byte)(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		return DirCaseUnknown, err
	}
	if info.Flags&fileCSFlagCaseSensitiveDir != 0 {
		return DirCaseSensitive, nil
	}
	return DirCaseInsensitive, nil
}
