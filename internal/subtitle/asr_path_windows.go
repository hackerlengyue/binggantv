//go:build windows

package subtitle

import (
	"strings"

	"golang.org/x/sys/windows"
)

// asrWindowsLongPath expands path to an absolute path and adds the \\?\
// (or \\?\UNC\) prefix when it is at least MAX_PATH-8 characters. Go's os.*
// helpers do this themselves, but the raw CreateFile/MoveFileEx calls used for
// ASR model staging and pinning do not: without it a deep user profile or temp
// directory makes os.MkdirTemp/os.OpenFile succeed while the raw call fails
// with ERROR_PATH_NOT_FOUND.
func asrWindowsLongPath(path string) (string, error) {
	if asrWindowsPathHasDevicePrefix(path) {
		// Already a device or extended-length path. Expanding it would turn a
		// slash-spelled device path into "\\\\.\\..." and then misread it as a
		// UNC share below.
		return path, nil
	}
	full, err := windows.FullPath(path)
	if err != nil {
		return "", err
	}
	if asrWindowsPathHasDevicePrefix(full) {
		// windows.FullPath canonicalized a device prefix it recognized; keep
		// the canonical device path instead of the UNC rewrite.
		return full, nil
	}
	if strings.HasPrefix(full, `\\`) {
		return `\\?\UNC\` + full[2:], nil
	}
	if len(full) >= 248 {
		return `\\?\` + full, nil
	}
	return full, nil
}
