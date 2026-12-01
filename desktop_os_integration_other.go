//go:build !windows

package main

// Automatic scheme registration is Windows-only.
func windowsURLSchemeClaimed(string) bool { return false }
