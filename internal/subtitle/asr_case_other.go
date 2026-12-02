//go:build !darwin && !windows && !linux

package subtitle

func asrDirCaseSensitivityOf(_ string) asrDirCaseSensitivity {
	return asrCaseSensitive
}
