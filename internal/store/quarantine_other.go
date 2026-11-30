//go:build !windows

package store

import "os"

func renameQuarantinedFile(from, to string) error {
	return os.Rename(from, to)
}
