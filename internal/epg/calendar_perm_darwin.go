//go:build darwin

package epg

import (
	"os"

	"binggantv/internal/store/fileops"
)

// calendarFDACLIsPrivate inspects the extended ACL attached to an open
// directory file descriptor on macOS. A directory created with 0700 inside a
// parent that carries an inheritable allow ACL still inherits that ACL, so
// mode bits alone cannot prove other users lack access. Any allow entry
// granting access to a group or another user (besides the directory owner or
// root) is rejected; missing ACLs (ENOENT) and ACL-unsupported filesystems
// (ENOTSUP) pass, while unexpected errors fail closed.
func calendarFDACLIsPrivate(fd int) bool {
	return fileops.DarwinFDACLIsPrivateForOwner(fd, uint32(os.Geteuid()))
}
