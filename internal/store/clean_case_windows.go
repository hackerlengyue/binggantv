//go:build windows

package store

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func dirIsCaseInsensitive(_ string) bool {
	return true
}

func dirIsNFDInsensitive(_ string) bool {
	return false
}

// canonicalOnDiskBase returns the canonical on-disk basename for an existing
// non-reparse-point dbPath via GetFinalPathNameByHandle. If dbPath does not exist
// yet or is a reparse point/directory, it falls back to filepath.Base(dbPath).
func canonicalOnDiskBase(dbPath string) string {
	base := filepath.Base(dbPath)
	name, err := windows.UTF16PtrFromString(dbPath)
	if err != nil {
		return base
	}
	h, err := windows.CreateFile(
		name,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return base
	}
	defer windows.CloseHandle(h)

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return base
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return base
	}

	buf := make([]uint16, 512)
	for {
		// flags = 0 selects FILE_NAME_NORMALIZED | VOLUME_NAME_DOS.
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil || n == 0 {
			return base
		}
		if int(n) < len(buf) {
			realPath := windows.UTF16ToString(buf[:n])
			realPath = strings.TrimPrefix(realPath, `\\?\`)
			realBase := filepath.Base(realPath)
			if realBase == "" || realBase == "." || realBase == `\` {
				return base
			}
			return realBase
		}
		buf = make([]uint16, n+1)
	}
}
