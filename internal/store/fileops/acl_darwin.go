//go:build darwin

package fileops

import (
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
	ready      bool
	getFDNPSym uintptr
	toText     func(acl unsafe.Pointer, lenp *int) *byte
	free       func(obj unsafe.Pointer) int32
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
		darwinACL.getFDNPSym = getFDNP
		purego.RegisterFunc(&darwinACL.toText, toText)
		purego.RegisterFunc(&darwinACL.free, freeSym)
		darwinACL.ready = true
	})
	return &darwinACL
}

// DarwinFDACLIsPrivateForOwner inspects the extended ACL attached to an open
// file descriptor on macOS and verifies that no allow entry grants access to
// any principal other than ownerUID (or root). Missing ACLs (ENOENT) and
// ACL-unsupported filesystems (ENOTSUP/EOPNOTSUPP) pass; unexpected errors fail
// closed.
func DarwinFDACLIsPrivateForOwner(fd int, ownerUID uint32) bool {
	funcs := loadDarwinACLFuncs()
	if !funcs.ready {
		return false
	}
	// Use purego.SyscallN so darwin's libc errno is captured atomically on the
	// g0 C stack before transitioning back to Go (avoiding Go runtime/signal
	// errno clobbering). Mask to uint32 because purego's darwin/arm64 assembly
	// loads 64 bits from int32 *__error().
	aclPtr, _, errnoVal := purego.SyscallN(funcs.getFDNPSym, uintptr(fd), darwinACLTypeExtended)
	if aclPtr == 0 {
		errno := syscall.Errno(uint32(errnoVal))
		return errno == syscall.ENOENT || errno == syscall.ENOTSUP || errno == syscall.EOPNOTSUPP
	}
	//nolint:govet // aclPtr is a C-allocated libSystem acl_t pointer freed below.
	acl := *(*unsafe.Pointer)(unsafe.Pointer(&aclPtr))
	defer funcs.free(acl)

	var textLen int
	textPtr := funcs.toText(acl, &textLen)
	if textPtr == nil || textLen <= 0 {
		return false
	}
	defer funcs.free(unsafe.Pointer(textPtr))

	text := string(unsafe.Slice(textPtr, textLen))
	return DarwinACLTextIsPrivate(text, ownerUID)
}

// DarwinACLTextIsPrivate parses macOS acl_to_text output and verifies that no
// allow entry grants access to any principal other than ownerUID (or root).
// Pure deny entries only restrict access and are allowed. Unknown or malformed
// entries fail closed.
func DarwinACLTextIsPrivate(text string, ownerUID uint32) bool {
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
