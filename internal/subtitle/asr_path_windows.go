//go:build windows

package subtitle

import "binggantv/internal/store/fileops"

func asrWindowsLongPath(path string) (string, error) {
	return fileops.NormalizeWindowsLongPath(path, true)
}
