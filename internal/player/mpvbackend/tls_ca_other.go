//go:build !windows

package mpvbackend

func acquireTLSCAFile() (string, func()) { return "", nil }
