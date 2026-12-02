package subtitle

import "golang.org/x/sys/unix"

func asrDirCaseSensitivityOf(dir string) asrDirCaseSensitivity {
	const pathconfCaseSensitive = 11 // _PC_CASE_SENSITIVE in Darwin's <sys/unistd.h>.
	sensitive, err := unix.Pathconf(dir, pathconfCaseSensitive)
	if err == nil && sensitive == 0 {
		return asrCaseInsensitive
	}
	return asrCaseSensitive
}
