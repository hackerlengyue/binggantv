//go:build linux || windows

package mpvbackend

import (
	"sync"
	"unsafe"
)

// mpvLib is the set of libmpv entry points the backend binds. Function
// signatures must match the C ABI exactly; the render functions take
// unsafe.Pointer (not uintptr) so the params/format pointers stay typed and
// alive across the dynamic call.
type mpvLib struct {
	create            func() uintptr
	initialize        func(ctx uintptr) int32
	terminateDestroy  func(ctx uintptr)
	setOptionString   func(ctx uintptr, name, data *byte) int32
	setPropertyString func(ctx uintptr, name, data *byte) int32
	getPropertyString func(ctx uintptr, name *byte) unsafe.Pointer // char* owned by caller, free with mpv_free
	free              func(data unsafe.Pointer)
	command           func(ctx uintptr, args **byte) int32 // NULL-terminated argv
	wakeup            func(ctx uintptr)

	renderContextCreate func(res *uintptr, mpv uintptr, params unsafe.Pointer) int32
	renderContextRender func(ctx uintptr, params unsafe.Pointer) int32
	renderContextUpdate func(ctx uintptr) uint64
	renderContextFree   func(ctx uintptr)

	// Optional, only bound where they can be called correctly.
	//
	// mpv_wait_event takes a C double. The Windows amd64 Go syscall path
	// (syscall.SyscallN and therefore purego's Windows backend) can only
	// pass integer registers, so the timeout would land in RDX instead of
	// XMM1. waitEvent therefore stays nil on Windows and the backend learns
	// about playback failures from property polling instead.
	waitEvent          func(ctx uintptr, timeout float64) unsafe.Pointer
	requestLogMessages func(ctx uintptr, level *byte) int32
}

var (
	loadOnce sync.Once
	loaded   *mpvLib
	loadErr  error
)
