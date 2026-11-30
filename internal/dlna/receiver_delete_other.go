//go:build !windows

package dlna

import "os"

// openMediaReadShareDelete opens path for reading. Non-Windows platforms
// already permit unlinking an open file, so this delegates to os.Open.
func openMediaReadShareDelete(path string) (*os.File, error) {
	return os.Open(path)
}
