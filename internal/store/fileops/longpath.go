package fileops

import "strings"

// WindowsPathHasDevicePrefix reports whether path already names a Windows
// device or NT namespace path (`\\.\`, `\\?\`, `\??\` and their forward-slash
// spellings).
func WindowsPathHasDevicePrefix(path string) bool {
	isSep := func(b byte) bool { return b == '\\' || b == '/' }
	if len(path) < 2 || !isSep(path[0]) || !isSep(path[1]) {
		if len(path) >= 4 && isSep(path[0]) && path[1] == '?' && path[2] == '?' && isSep(path[3]) {
			return true
		}
		return false
	}
	rest := path[2:]
	switch {
	case len(rest) >= 2 && (rest[0] == '.' || rest[0] == '?') && isSep(rest[1]):
		return true
	case len(rest) >= 3 && rest[0] == '?' && rest[1] == '?' && isSep(rest[2]):
		return true
	}
	return false
}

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
