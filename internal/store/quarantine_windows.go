//go:build windows

package store

import (
	"os"

	"binggantv/internal/store/fileops"
	"golang.org/x/sys/windows"
)

func renameQuarantinedFile(from, to string) error {
	src, err := securityPath(from)
	if err != nil {
		return err
	}
	dst, err := securityPath(to)
	if err != nil {
		return err
	}
	// Recovery and rollback must never overwrite a file that reappeared at
	// the destination while another reader or scanner delayed the move.
	if err := fileops.Retry(func() error { return windows.MoveFileEx(src, dst, 0) }); err != nil {
		return &os.LinkError{Op: "quarantine", Old: from, New: to, Err: err}
	}
	return nil
}
