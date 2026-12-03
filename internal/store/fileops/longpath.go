package fileops

import "strings"

// addWindowsLongPathPrefix converts an already-resolved Windows full path into
// its extended-length \\?\ or \\?\UNC\ form when its length reaches Win32's
// 248-character threshold, preserving paths that already carry a device or
// extended prefix.
func addWindowsLongPathPrefix(path string) string {
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\??\`) {
		return path
	}
	if len(path) < 248 {
		return path
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:]
	}
	return `\\?\` + path
}
