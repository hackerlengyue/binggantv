//go:build linux || windows

package mpvbackend

import (
	"cmp"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego"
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
	setWakeupCallback func(ctx, callback, userdata uintptr)

	renderContextCreate     func(res *uintptr, mpv uintptr, params unsafe.Pointer) int32
	renderContextRender     func(ctx uintptr, params unsafe.Pointer) int32
	renderContextUpdate     func(ctx uintptr) uint64
	renderContextFree       func(ctx uintptr)
	renderSetUpdateCallback func(ctx, callback, userdata uintptr)

	observeProperty func(ctx uintptr, userdata uint64, name *byte, format int32) int32
	waitEvent       func(ctx uintptr, timeout float64) unsafe.Pointer

	// Older libmpv releases do not return a playlist entry ID for loadfile.
	commandRet       func(handle uintptr, args **byte, result *mpvNode) int32
	freeNodeContents func(result *mpvNode)
	errorString      func(code int32) unsafe.Pointer
}

var (
	loadOnce sync.Once
	loaded   *mpvLib
	loadErr  error
)

const (
	mpvEventIDStartFile      = 6
	mpvFormatInt64           = 4
	mpvFormatNodeMap         = 8
	mpvEndFileReasonRedirect = 5
	maxActivePlaylistRanges  = 256
)

// mpvNodeList mirrors mpv_node_list from mpv/client.h.
type mpvNodeList struct {
	num    int32
	values *mpvNode
	keys   **byte
}

// Callback trampolines cannot be freed on Windows. Register one for the
// process, and give mpv an integer cookie, never a pointer into the Go heap.
var (
	mpvWakeCallback = sync.OnceValue(func() uintptr { return purego.NewCallback(dispatchMPVWakeup) })
	nextWakeID      atomic.Uintptr
	wakeChannels    sync.Map // uintptr -> chan struct{}
)

func dispatchMPVWakeup(id uintptr) uintptr {
	if target, ok := wakeChannels.Load(id); ok {
		signalMPV(target.(chan struct{}))
	}
	return 0
}

func signalMPV(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func registerMPVWakeup(set func(uintptr, uintptr, uintptr), handle uintptr, ch chan struct{}) func() {
	id := nextWakeID.Add(1)
	wakeChannels.Store(id, ch)
	set(handle, mpvWakeCallback(), id)
	return func() {
		set(handle, 0, 0)
		wakeChannels.Delete(id)
	}
}

var libMPVOverrideEnv = []string{"BINGGANTV_LIBMPV", "KANKAN_LIBMPV", "MPV_LIBRARY"}

// The command result identifies the newly inserted entry even if the old
// file is still unloading or the new file has already failed by the time
// the command returns. Older APIs may return no ID and use stats polling.
func (lib *mpvLib) loadMPVPlaylistEntry(handle uintptr, url string) (int64, int32) {
	command, filename, mode := cString("loadfile"), cString(url), cString("replace")
	args := [...]*byte{&command[0], &filename[0], &mode[0], nil}
	var result mpvNode
	rc := lib.commandRet(handle, &args[0], &result)
	runtime.KeepAlive(args)
	if rc < 0 {
		return 0, rc
	}
	defer lib.freeNodeContents(&result)
	return playlistEntryID(&result), rc
}

func playlistEntryID(result *mpvNode) int64 {
	if result.format != mpvFormatNodeMap {
		return 0
	}
	list := *(**mpvNodeList)(unsafe.Pointer(&result.u))
	if list == nil || list.num <= 0 {
		return 0
	}
	keys := unsafe.Slice(list.keys, list.num)
	values := unsafe.Slice(list.values, list.num)
	for i, key := range keys {
		if values[i].format == mpvFormatInt64 && goStringFromC(unsafe.Pointer(key)) == "playlist_entry_id" {
			return int64(values[i].u)
		}
	}
	return 0
}

func (b *Backend) configureEvents() {
	if b.lib.waitEvent != nil && b.lib.commandRet != nil && b.lib.freeNodeContents != nil {
		b.loadFileWithEntryID = b.lib.loadMPVPlaylistEntry
	}
	b.metadata.unobserved = allMetadata
	if b.lib.waitEvent == nil || b.lib.observeProperty == nil {
		return
	}
	b.metadata.unobserved = 0
	for _, property := range []string{"video-params", "width", "height", "video-codec", "audio-codec", "audio-codec-name", "audio-params", "audio-channels", "hwdec-current", "track-list"} {
		group := uint64(staticMetadata)
		if property == "track-list" {
			group = trackMetadata
		}
		// MPV_FORMAT_NONE requests change notifications without copying a node tree.
		raw := cString(property)
		rc := b.lib.observeProperty(b.handle, group, &raw[0], 0)
		runtime.KeepAlive(raw)
		if rc < 0 {
			b.metadata.unobserved |= group
		}
	}

}

func (r playlistEntryRange) contains(id int64) bool {
	return id >= r.first && id-r.first < r.count
}

func (b *Backend) ownsPlaylistEntry(id int64) bool {
	return slices.ContainsFunc(b.activePlaylistEntries, func(entries playlistEntryRange) bool {
		return entries.contains(id)
	})
}

// redirectPlaylistEntry tracks the inserted entries and retires the redirected
// entry. Ranges stay sorted and disjoint so adjacent IDs take one slot. It
// reports whether the redirect matched an entry this backend owns: a stale
// event from an earlier Open must not disturb the current load's bookkeeping.
func (b *Backend) redirectPlaylistEntry(end *mpvEventEndFile) bool {
	// Check ownership before the insertion below widens the range set, so the
	// redirecting entry can only match an entry tracked before this event.
	if !b.ownsPlaylistEntry(end.playlistEntryID) {
		return false
	}
	ranges := b.activePlaylistEntries
	first, count := end.playlistInsertID, int64(end.playlistInsertNumItems)
	if first > 0 && count > 0 && first <= math.MaxInt64-(count-1) {
		ranges = append(ranges, playlistEntryRange{first: first, count: count})
		slices.SortFunc(ranges, func(a, b playlistEntryRange) int { return cmp.Compare(a.first, b.first) })

		merged := ranges[:1]
		for _, next := range ranges[1:] {
			prev := &merged[len(merged)-1]
			offset := next.first - prev.first
			if offset <= prev.count {
				prev.count = max(prev.count, offset+next.count)
			} else {
				merged = append(merged, next)
			}
		}
		ranges = merged
	}

	// Ownership was verified against the pre-insertion ranges above, so the
	// merged set still contains the redirected ID.
	i := slices.IndexFunc(ranges, func(r playlistEntryRange) bool { return r.contains(end.playlistEntryID) })
	entry := &ranges[i]
	offset := end.playlistEntryID - entry.first
	switch {
	case entry.count == 1:
		ranges = slices.Delete(ranges, i, i+1)
	case offset == 0:
		entry.first++
		entry.count--
	case offset == entry.count-1:
		entry.count--
	default:
		right := playlistEntryRange{first: end.playlistEntryID + 1, count: entry.count - offset - 1}
		entry.count = offset
		ranges = slices.Insert(ranges, i+1, right)
	}
	if excess := len(ranges) - maxActivePlaylistRanges; excess > 0 {
		// mpv assigns new entries increasing IDs. Prefer newer ranges when
		// a highly fragmented playlist exceeds the tracking limit.
		ranges = slices.Delete(ranges, 0, excess)
	}
	b.activePlaylistEntries = ranges
	return true
}

// drainEvents consumes the mpv event queue without blocking. It runs on the
// pollLoop goroutine (the only caller of mpv_wait_event), so event data
// pointers are copied immediately, before the next wait call invalidates
// them.
func (b *Backend) drainEvents() bool {
	if b.lib.waitEvent == nil {
		return false
	}
	b.openMu.Lock()
	defer b.openMu.Unlock()

	handle := b.handle
	if handle == 0 {
		return false
	}
	for n := 0; n < 64; n++ {
		eventPtr := b.lib.waitEvent(handle, 0)
		if eventPtr == nil {
			return false
		}
		event := (*mpvEvent)(eventPtr)
		switch event.eventID {
		case mpvEventIDNone:
			return false
		case mpvEventIDPropertyChange:
			b.metadata.dirty |= event.replyUserdata & allMetadata
		case mpvEventIDStartFile:
			// mpv_event_start_file contains one int64_t playlist_entry_id.
			b.awaitingCurrentFileLoaded = event.data != nil && b.ownsPlaylistEntry(*(*int64)(event.data))
		case mpvEventIDFileLoaded:
			b.metadata.dirty = allMetadata
			if b.awaitingCurrentFileLoaded {
				b.mu.Lock()
				b.lastError = ""
				b.endedEOF = false
				b.mu.Unlock()
			}
			b.awaitingCurrentFileLoaded = false
		case mpvEventIDQueueOverflow:
			b.awaitingCurrentFileLoaded = false
			b.metadata.dirty = allMetadata
		case mpvEventIDEndFile:
			b.awaitingCurrentFileLoaded = false
			if event.data == nil {
				continue
			}
			end := (*mpvEventEndFile)(event.data)
			if len(b.activePlaylistEntries) == 0 {
				// Older libmpv releases (e.g. 0.35.x) omit playlist_entry_id from
				// loadfile, leaving activePlaylistEntries empty. On an empty
				// playlist redirect, mark sawBusy so pollStats fails immediately
				// when mpv is idle without falsely failing surviving siblings
				// (where idle-active stays "no").
				if b.untrackedOpen && end.reason == mpvEndFileReasonRedirect &&
					(end.playlistInsertID <= 0 || end.playlistInsertNumItems <= 0) {
					b.untrackedOpen = false
					b.mu.Lock()
					b.sawBusy = true
					b.mu.Unlock()
				}
				continue
			}
			if !b.ownsPlaylistEntry(end.playlistEntryID) {
				continue
			}
			switch end.reason {
			case mpvEndFileReasonEOF:
				b.mu.Lock()
				b.endedEOF = true
				b.mu.Unlock()
			case mpvEndFileReasonRedirect:
				// A redirect that inserts no replacement retires our last
				// tracked entry, and libmpv goes idle before the stats poll
				// can confirm playback. Record the failure now instead of
				// leaving "loading" until the load timeout expires.
				if b.redirectPlaylistEntry(end) && len(b.activePlaylistEntries) == 0 {
					b.mu.Lock()
					if !b.endedEOF && b.lastError == "" {
						b.lastError = loadFailureMessage
					}
					b.mu.Unlock()
				}
			case mpvEndFileReasonError:
				// END_FILE carries an entry ID and error code. Log messages
				// carry no entry ID and are queued separately.
				message := ""
				if b.lib.errorString != nil {
					message = goStringFromC(b.lib.errorString(end.err))
				}
				if message == "" {
					message = fmt.Sprintf("mpv playback error (%d)", end.err)
				}
				b.notePlaybackError(message)
			}
		}
	}
	return true // There may be more events without another native wakeup.
}
