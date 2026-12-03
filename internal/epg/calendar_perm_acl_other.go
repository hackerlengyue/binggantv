//go:build !windows && !darwin

package epg

// calendarFDACLIsPrivate reports whether an open directory FD carries no
// unexpected extended ACL grants. Extended Darwin ACLs are checked in
// calendar_perm_darwin.go.
func calendarFDACLIsPrivate(_ int) bool {
	return true
}
