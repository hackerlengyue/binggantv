//go:build !windows

package player

import "os"

// openRelayFile opens a relay-served file. Unix permits unlinking an open file,
// so the plain open is enough for temp-dir cleanup to proceed concurrently.
func openRelayFile(name string) (*os.File, error) {
	return os.Open(name)
}
