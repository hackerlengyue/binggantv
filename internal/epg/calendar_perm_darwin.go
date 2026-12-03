//go:build darwin

package epg

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	// darwinACLTypeExtended is ACL_TYPE_EXTENDED from <sys/acl.h> on macOS.
	darwinACLTypeExtended = 0x00000100
)

type darwinACLFuncs struct {
	ready     bool
	getFDNP   func(fd int32, aclType int32) unsafe.Pointer
	toText    func(acl unsafe.Pointer, lenp *int) *byte
	free      func(obj unsafe.Pointer) int32
	errnoAddr func() *int32
}

var (
	darwinACLOnce sync.Once
	darwinACL     darwinACLFuncs
)

func loadDarwinACLFuncs() *darwinACLFuncs {
	darwinACLOnce.Do(func() {
		handle, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
		if err != nil {
			return
		}
		getFDNP, err := purego.Dlsym(handle, "acl_get_fd_np")
		if err != nil {
			return
		}
		toText, err := purego.Dlsym(handle, "acl_to_text")
		if err != nil {
			return
		}
		freeSym, err := purego.Dlsym(handle, "acl_free")
		if err != nil {
			return
		}
		errSym, err := purego.Dlsym(handle, "__error")
		if err != nil {
			return
		}
		purego.RegisterFunc(&darwinACL.getFDNP, getFDNP)
		purego.RegisterFunc(&darwinACL.toText, toText)
		purego.RegisterFunc(&darwinACL.free, freeSym)
		purego.RegisterFunc(&darwinACL.errnoAddr, errSym)
		darwinACL.ready = true
	})
	return &darwinACL
}

// calendarFDACLIsPrivate inspects the extended ACL attached to an open
// directory file descriptor on macOS. A directory created with 0700 inside a
// parent that carries an inheritable allow ACL still inherits that ACL, so
// mode bits alone cannot prove other users lack access. Any allow entry
// granting access to a group or another user (besides the directory owner or
// root) is rejected; missing ACLs (ENOENT) and ACL-unsupported filesystems
// (ENOTSUP) pass, while unexpected errors fail closed.
func calendarFDACLIsPrivate(fd int) bool {
	return darwinFDACLIsPrivateForOwner(fd, uint32(os.Geteuid()))
}

func darwinFDACLIsPrivateForOwner(fd int, ownerUID uint32) bool {
	funcs := loadDarwinACLFuncs()
	if !funcs.ready {
		return false
	}
	// Pin the goroutine to one OS thread across the libSystem call and its
	// thread-local __error() lookup so errno cannot drift across threads.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	errPtr := funcs.errnoAddr()
	if errPtr == nil {
		return false
	}
	*errPtr = 0
	acl := funcs.getFDNP(int32(fd), darwinACLTypeExtended)
	if acl == nil {
		errno := syscall.Errno(*errPtr)
		return errno == syscall.ENOENT || errno == syscall.ENOTSUP || errno == syscall.EOPNOTSUPP
	}
	defer funcs.free(acl)

	var textLen int
	textPtr := funcs.toText(acl, &textLen)
	if textPtr == nil || textLen <= 0 {
		return false
	}
	defer funcs.free(unsafe.Pointer(textPtr))

	text := string(unsafe.Slice(textPtr, textLen))
	return darwinACLTextIsPrivate(text, ownerUID)
}

// darwinACLTextIsPrivate parses macOS acl_to_text output and verifies that no
// allow entry grants access to any principal other than ownerUID (or root).
// Pure deny entries only restrict access and are allowed. Unknown or malformed
// entries fail closed.
func darwinACLTextIsPrivate(text string, ownerUID uint32) bool {
	lines := strings.Split(text, "\n")
	headerSeen := false
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if !headerSeen {
			if line != "!#acl 1" {
				return false
			}
			headerSeen = true
			continue
		}
		fields := strings.SplitN(line, ":", 6)
		if len(fields) != 6 {
			return false
		}
		kind, idStr, tagFlags := fields[0], fields[3], fields[4]
		hasAllow := false
		hasDeny := false
		for _, part := range strings.Split(tagFlags, ",") {
			switch strings.TrimSpace(part) {
			case "allow":
				hasAllow = true
			case "deny":
				hasDeny = true
			}
		}
		if hasDeny && !hasAllow {
			continue
		}
		if !hasAllow {
			return false
		}
		if kind != "user" || idStr == "" {
			return false
		}
		uid, err := strconv.ParseUint(idStr, 10, 32)
		if err != nil {
			return false
		}
		if uint32(uid) != ownerUID && uid != 0 {
			return false
		}
	}
	return headerSeen
}
