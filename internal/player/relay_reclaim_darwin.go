//go:build darwin

package player

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

const (
	// darwinACLTypeExtended is ACL_TYPE_EXTENDED from <sys/acl.h> on macOS.
	darwinACLTypeExtended = 0x00000100
)

type darwinReclaimACLFuncs struct {
	ready      bool
	getFDNPSym uintptr
	toText     func(acl unsafe.Pointer, lenp *int) *byte
	free       func(obj unsafe.Pointer) int32
}

var (
	darwinReclaimACLOnce sync.Once
	darwinReclaimACL     darwinReclaimACLFuncs
)

func loadDarwinReclaimACLFuncs() *darwinReclaimACLFuncs {
	darwinReclaimACLOnce.Do(func() {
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
		darwinReclaimACL.getFDNPSym = getFDNP
		purego.RegisterFunc(&darwinReclaimACL.toText, toText)
		purego.RegisterFunc(&darwinReclaimACL.free, freeSym)
		darwinReclaimACL.ready = true
	})
	return &darwinReclaimACL
}

// verifyPlatformDirSecurity verifies macOS-specific filesystem and extended ACL
// security on an open directory FD:
//  1. Must reside on a local ownership-enforcing mount (MNT_LOCAL set,
//     MNT_IGNORE_OWNERSHIP clear).
//  2. Must carry no extended ACL allow entry granting access to any group or
//     user other than ownerUID (or root).
func verifyPlatformDirSecurity(fd int, ownerUID uint32) error {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return err
	}
	if fs.Flags&unix.MNT_LOCAL == 0 {
		return errors.New("directory does not reside on a local filesystem")
	}
	if fs.Flags&unix.MNT_IGNORE_OWNERSHIP != 0 {
		return errors.New("directory resides on a volume with ownership disabled")
	}
	if !darwinFDACLIsPrivateForOwner(fd, ownerUID) {
		return errors.New("directory carries a non-owner extended ACL")
	}
	return nil
}

// platformDirIdentity returns a persistent generation-distinguishing directory
// identity on macOS. It requires either a non-zero inode generation (st.Gen) or
// an APFS volume (whose 64-bit object IDs st.Ino are monotonic and non-reused)
// with a valid birth time (st.Btim.Sec > 0). Non-APFS filesystems with st.Gen == 0
// return hasPersistentGen=false while exposing any prior birth-time-only ID in
// extraLegacyID so marked pre-upgrade sessions are still reclaimed cleanly.
func platformDirIdentity(fd int, st *unix.Stat_t) (dirID string, extraLegacyID string, hasPersistentGen bool) {
	if st == nil {
		return "", "", false
	}
	formatted := fmt.Sprintf("darwin:%d:%d:%d:%d:%d", uint64(st.Dev), uint64(st.Ino), uint64(st.Gen), st.Btim.Sec, st.Btim.Nsec)
	if st.Gen == 0 {
		if st.Btim.Sec <= 0 {
			return "", "", false
		}
		var fs unix.Statfs_t
		if err := unix.Fstatfs(fd, &fs); err != nil {
			return "", formatted, false
		}
		if unix.ByteSliceToString(fs.Fstypename[:]) != "apfs" {
			return "", formatted, false
		}
	}
	return formatted, "", true
}

func darwinFDACLIsPrivateForOwner(fd int, ownerUID uint32) bool {
	funcs := loadDarwinReclaimACLFuncs()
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
	return darwinACLTextIsPrivate(text, ownerUID)
}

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

// renameNoReplaceAt atomically renames oldName to newName within parentRoot
// using Darwin's RENAME_EXCL flag so an existing destination is never
// overwritten.
func renameNoReplaceAt(parentRoot *os.Root, oldName, newName string) error {
	if !isSafeSinglePathComponent(oldName) || !isSafeSinglePathComponent(newName) {
		return os.ErrInvalid
	}
	dirFile, err := parentRoot.Open(".")
	if err != nil {
		return err
	}
	defer dirFile.Close()
	fd := int(dirFile.Fd())
	for {
		err = unix.RenameatxNp(fd, oldName, fd, newName, unix.RENAME_EXCL)
		runtime.KeepAlive(dirFile)
		if !errors.Is(err, unix.EINTR) {
			if errors.Is(err, unix.ENOENT) {
				return os.ErrNotExist
			}
			if errors.Is(err, unix.EEXIST) {
				return os.ErrExist
			}
			return err
		}
	}
}

// renameNoReplaceIntoDir atomically moves srcName in srcRoot into the pinned
// directory dstDir as dstName using Darwin's RENAME_EXCL flag.
func renameNoReplaceIntoDir(srcRoot *os.Root, srcName string, dstDir *pinnedSessionDir, dstName string) error {
	if dstDir == nil || dstDir.file == nil || !isSafeSinglePathComponent(srcName) || !isSafeSinglePathComponent(dstName) {
		return os.ErrInvalid
	}
	srcDirFile, err := srcRoot.Open(".")
	if err != nil {
		return err
	}
	defer srcDirFile.Close()
	srcFD := int(srcDirFile.Fd())
	dstFD := int(dstDir.file.Fd())
	for {
		err = unix.RenameatxNp(srcFD, srcName, dstFD, dstName, unix.RENAME_EXCL)
		runtime.KeepAlive(srcDirFile)
		runtime.KeepAlive(dstDir.file)
		if !errors.Is(err, unix.EINTR) {
			if errors.Is(err, unix.ENOENT) {
				return os.ErrNotExist
			}
			if errors.Is(err, unix.EEXIST) {
				return os.ErrExist
			}
			return err
		}
	}
}
