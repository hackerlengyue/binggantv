//go:build !unix

package main

import "os"

func openBackupFileForRead(path string) (*os.File, error) {
	return os.Open(path)
}
