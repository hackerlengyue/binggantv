//go:build unix

package main

import (
	"os"
	"syscall"
)

// openBackupFileForRead opens path non-blocking so a Unix FIFO with no writer
// cannot hang inside open(2) before readBackupFile verifies Mode().IsRegular().
func openBackupFileForRead(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
