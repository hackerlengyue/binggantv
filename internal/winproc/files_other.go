//go:build !windows

package winproc

// RetrySharingViolation runs the operation once on systems with Unix file sharing.
func RetrySharingViolation(change func() error) error { return change() }
