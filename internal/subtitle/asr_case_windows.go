package subtitle

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func asrDirCaseSensitivityOf(dir string) asrDirCaseSensitivity {
	const fileCSFlagCaseSensitiveDir = 0x00000001
	type fileCaseSensitiveInfo struct{ Flags uint32 }

	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return asrCaseInsensitive
	}
	h, err := windows.CreateFile(path, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return asrCaseInsensitive
	}
	defer windows.CloseHandle(h)

	var info fileCaseSensitiveInfo
	err = windows.GetFileInformationByHandleEx(h, windows.FileCaseSensitiveInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	if err == nil && info.Flags&fileCSFlagCaseSensitiveDir != 0 {
		return asrCaseSensitive
	}
	return asrCaseInsensitive
}
