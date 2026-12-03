package subtitle

// asrWindowsPathHasDevicePrefix reports whether path already names a Windows
// device or NT namespace path: \\.\, \\?\, \??\ and their forward-slash
// spellings. windows.FullPath accepts the slash forms and canonicalizes
// "//./C:/models" to "\\\\.\\C:\\models", which then looks like a UNC share to
// a naive "\\\\" prefix test; recognizing both spellings keeps such a path in
// the device branch instead of rewriting it to "\\?\UNC\.\C:\models".
//
// This lives in a cross-platform file so the prefix rules can be tested on
// every OS; only asrWindowsLongPath itself needs Windows.
func asrWindowsPathHasDevicePrefix(path string) bool {
	if len(path) < 2 || !isASRWindowsPathSeparator(path[0]) || !isASRWindowsPathSeparator(path[1]) {
		if len(path) >= 4 && isASRWindowsPathSeparator(path[0]) &&
			path[1] == '?' && path[2] == '?' && isASRWindowsPathSeparator(path[3]) {
			// \??\ (and /??/) are the NT object-manager spelling.
			return true
		}
		return false
	}
	rest := path[2:]
	switch {
	case len(rest) >= 2 && rest[0] == '.' && isASRWindowsPathSeparator(rest[1]):
		return true
	case len(rest) >= 2 && rest[0] == '?' && isASRWindowsPathSeparator(rest[1]):
		return true
	case len(rest) >= 3 && rest[0] == '?' && rest[1] == '?' && isASRWindowsPathSeparator(rest[2]):
		return true
	}
	return false
}

func isASRWindowsPathSeparator(b byte) bool {
	return b == '\\' || b == '/'
}
