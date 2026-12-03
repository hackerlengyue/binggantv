//go:build linux || windows

package mpvbackend

import "unsafe"

// C ABI mirrors for the libmpv structures this backend touches directly.
// libmpv is only ever loaded dynamically, so there is no cgo header to lean
// on: every layout below is asserted at compile time against the 64-bit
// Linux/Windows ABI. A mismatch fails the build instead of corrupting memory
// at runtime.

// mpv_render_param mirrors mpv_render_param from mpv/render.h:
//
//	typedef struct mpv_render_param {
//	    enum mpv_render_param_type type; // C int, 4 bytes
//	    void *data;                      // 8-byte aligned on 64-bit
//	} mpv_render_param;
//
// The explicit padding field keeps data at offset 8 even if the compiler
// would otherwise pack differently; Go inserts the same padding on 64-bit
// but being explicit documents the ABI and makes a 32-bit build fail loudly.
type mpvRenderParam struct {
	paramType int32
	_         uint32
	data      unsafe.Pointer
}

// mpv_event mirrors mpv_event from mpv/client.h.
type mpvEvent struct {
	eventID       int32 // mpv_event_id (C enum = int)
	err           int32 // mpv_error
	replyUserdata uint64
	data          unsafe.Pointer
}

// mpvEventEndFile mirrors mpv_event_end_file from mpv/client.h.
type mpvEventEndFile struct {
	reason int32 // mpv_end_file_reason (C enum = int)
	err    int32
	// int64 fields are 8-byte aligned on 64-bit, so offset 8 follows the
	// two int32 values without padding.
	playlistEntryID        int64
	playlistInsertID       int64
	playlistInsertNumItems int32
	_                      uint32 // tail padding to 32 bytes
}

// mpvEventLogMessage mirrors mpv_event_log_message from mpv/client.h.
type mpvEventLogMessage struct {
	prefix   *byte
	level    *byte
	text     *byte
	logLevel int32 // mpv_log_level (C enum = int)
	_        uint32
}

// mpvNode mirrors mpv_node from mpv/client.h: an 8-byte union followed by the
// 4-byte mpv_format discriminator and tail padding.
type mpvNode struct {
	u      uint64 // union: char*/int/int64_t/double/mpv_node_list*/mpv_byte_array*
	format int32  // mpv_format
	_      uint32
}

// mpvNodeList mirrors mpv_node_list from mpv/client.h: a 4-byte count with
// 4-byte alignment padding before the values and keys pointers.
type mpvNodeList struct {
	num    int32
	_      uint32
	values *mpvNode
	keys   **byte
}

// mpv_render_param_type values (mpv/render.h).
const (
	mpvRenderParamInvalid  = 0
	mpvRenderParamAPIType  = 1
	mpvRenderParamSWSize   = 17
	mpvRenderParamSWFormat = 18
	mpvRenderParamSWStride = 19
	mpvRenderParamSWPtr    = 20
)

// mpv_render_context_update() flags (mpv/render.h).
const mpvRenderUpdateFrame = 1

// mpv_event_id values (mpv/client.h).
const (
	mpvEventIDNone           = 0
	mpvEventIDLogMessage     = 2
	mpvEventIDEndFile        = 7
	mpvEventIDFileLoaded     = 8
	mpvEventIDPropertyChange = 22
	mpvEventIDQueueOverflow  = 24
)

// mpv_end_file_reason values (mpv/client.h).
const (
	mpvEndFileReasonEOF   = 0
	mpvEndFileReasonError = 4
)

// Compile-time layout assertions: both expressions are array lengths, so a
// struct that is too small for the documented size fails the first one and a
// struct that is too large fails the second.
const (
	sizeOfRenderParam  = int(unsafe.Sizeof(mpvRenderParam{}))
	sizeOfEvent        = int(unsafe.Sizeof(mpvEvent{}))
	sizeOfEventEndFile = int(unsafe.Sizeof(mpvEventEndFile{}))
	sizeOfLogMessage   = int(unsafe.Sizeof(mpvEventLogMessage{}))
	sizeOfNode         = int(unsafe.Sizeof(mpvNode{}))
	sizeOfNodeList     = int(unsafe.Sizeof(mpvNodeList{}))
)

var (
	_ [sizeOfRenderParam - 16]byte
	_ [16 - sizeOfRenderParam]byte
	_ [sizeOfEvent - 24]byte
	_ [24 - sizeOfEvent]byte
	_ [sizeOfEventEndFile - 32]byte
	_ [32 - sizeOfEventEndFile]byte
	_ [sizeOfLogMessage - 32]byte
	_ [32 - sizeOfLogMessage]byte
	_ [sizeOfNode - 16]byte
	_ [16 - sizeOfNode]byte
	_ [sizeOfNodeList - 24]byte
	_ [24 - sizeOfNodeList]byte
)
