//go:build !darwin && !linux && !windows

package fileops

// QueryDirCaseSensitivity defaults to DirCaseSensitive on platforms without a
// per-directory case-sensitivity query API.
func QueryDirCaseSensitivity(_ string) (DirCaseSensitivity, error) {
	return DirCaseSensitive, nil
}
