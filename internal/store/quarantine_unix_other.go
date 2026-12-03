//go:build !windows && !darwin && !linux

package store

import "syscall"

func renameNoReplaceNative(from, to string) error {
	return syscall.ENOSYS
}
