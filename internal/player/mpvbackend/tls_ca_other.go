//go:build !windows

package mpvbackend

func acquireTLSCAFile() (string, func()) { return "", nil }

// WarmRootCAs is a no-op on non-Windows platforms where libmpv uses the
// system CA store directly.
func WarmRootCAs() {}
