//go:build darwin

package fileops

import "golang.org/x/sys/unix"

// QueryDirCaseSensitivity asks macOS pathconf(_PC_CASE_SENSITIVE) whether dir
// is case-sensitive. Returns DirCaseUnknown when pathconf returns -1 or an error.
func QueryDirCaseSensitivity(dir string) (DirCaseSensitivity, error) {
	const darwinPCCaseSensitive = 11 // _PC_CASE_SENSITIVE in Darwin <sys/unistd.h>
	val, err := unix.Pathconf(dir, darwinPCCaseSensitive)
	if err != nil {
		return DirCaseUnknown, err
	}
	switch val {
	case 1:
		return DirCaseSensitive, nil
	case 0:
		return DirCaseInsensitive, nil
	default:
		return DirCaseUnknown, nil
	}
}
