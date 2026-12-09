package subtitle

import (
	"os"

	"binggantv/internal/store/fileops"
)

func lockASRFlatFile(f *os.File) error { return fileops.TryLockFileExclusive(f) }

func unlockASRFlatFile(f *os.File) error { return fileops.UnlockFile(f) }

func asrFlatLockBusy(err error) bool { return fileops.IsLockBusy(err) }

func renameNoReplace(src, dst string) error { return fileops.RenameNoReplace(src, dst) }

func asrDirCaseSensitivityOf(dir string) asrDirCaseSensitivity {
	cs, _ := fileops.QueryDirCaseSensitivity(dir)
	switch cs {
	case fileops.DirCaseInsensitive:
		return asrCaseInsensitive
	case fileops.DirCaseSensitive:
		return asrCaseSensitive
	default:
		return asrCaseUnknown
	}
}

func asrWindowsPathHasDevicePrefix(path string) bool {
	return fileops.WindowsPathHasDevicePrefix(path)
}
