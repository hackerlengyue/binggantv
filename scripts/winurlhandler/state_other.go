//go:build !windows

package winurlhandler

import "os"

// stateDirectory returns the directory that holds capture state. Only the
// Windows build runs the helper for real; elsewhere os.TempDir keeps the
// package buildable and testable.
func stateDirectory() (string, error) {
	return os.TempDir(), nil
}
