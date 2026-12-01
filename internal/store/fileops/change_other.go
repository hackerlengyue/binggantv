//go:build !windows

// Package fileops publishes staged files and handles transient Windows locks.
package fileops

import "os"

func Retry(change func() error) error { return change() }

func Replace(src, dst string) error { return os.Rename(src, dst) }

func ReplaceIn(root *os.Root, src, dst string) error { return root.Rename(src, dst) }
