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
	"time"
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
	getProperty       func(ctx uintptr, name *byte, format int32, data *mpvNode) int32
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
	mpvFormatString          = 1
	mpvFormatFlag            = 3
	mpvFormatInt64           = 4
	mpvFormatNode            = 6
	mpvFormatNodeArray       = 7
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
// the command returns. Older APIs may return no ID.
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
	return result.int64Field("playlist_entry_id"), rc
}

func (n *mpvNode) list() *mpvNodeList {
	return *(**mpvNodeList)(unsafe.Pointer(&n.u))
}

func (n *mpvNode) mapField(name string) mpvNode {
	if n.format != mpvFormatNodeMap {
		return mpvNode{}
	}
	list := n.list()
	if list == nil || list.num <= 0 {
		return mpvNode{}
	}
	keys := unsafe.Slice(list.keys, list.num)
	values := unsafe.Slice(list.values, list.num)
	for i, key := range keys {
		if goStringFromC(unsafe.Pointer(key)) == name {
			return values[i]
		}
	}
	return mpvNode{}
}

func (n *mpvNode) int64Field(name string) int64 {
	if value := n.mapField(name); value.format == mpvFormatInt64 {
		return int64(value.u)
	}
	return 0
}

func (b *Backend) visitPlaylistNode(visit func(playlistEntry)) bool {
	name := cString("playlist")
	ok := false
	b.withHandle(func(handle uintptr) {
		var result mpvNode
		rc := b.lib.getProperty(handle, &name[0], mpvFormatNode, &result)
		if rc < 0 {
			return
		}
		defer b.lib.freeNodeContents(&result)
		if result.format != mpvFormatNodeArray {
			return
		}
		ok = true
		list := result.list()
		if list == nil || list.num <= 0 {
			return
		}
		entries := unsafe.Slice(list.values, list.num)
		for i := range entries {
			playing := entries[i].mapField("playing")
			visit(playlistEntry{
				ID: entries[i].int64Field("id"), Playing: playing.format == mpvFormatFlag && int32(playing.u) != 0,
			})
		}
	})
	runtime.KeepAlive(name)
	return ok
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
	for _, property := range []string{"video-out-params", "video-params", "width", "height", "video-codec", "audio-codec", "audio-codec-name", "audio-params", "audio-channels", "hwdec-current", "track-list"} {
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
	if id > b.maxPlaylistEntryID {
		return false
	}
	return slices.ContainsFunc(b.activePlaylistEntries, func(entries playlistEntryRange) bool {
		return entries.contains(id)
	})
}

func (b *Backend) mergePlaylistEntryRangesLocked() {
	ranges := b.activePlaylistEntries
	if len(ranges) == 0 {
		return
	}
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
	last := merged[len(merged)-1]
	b.maxPlaylistEntryID = max(b.maxPlaylistEntryID, last.first+(last.count-1))
	b.activePlaylistEntries = merged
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
	first, count := end.playlistInsertID, int64(end.playlistInsertNumItems)
	if first > 0 && count > 0 && first <= math.MaxInt64-(count-1) {
		b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: first, count: count})
		b.mergePlaylistEntryRangesLocked()
	}

	b.retirePlaylistEntry(end.playlistEntryID)
	ranges := b.activePlaylistEntries
	if excess := len(ranges) - maxActivePlaylistRanges; excess > 0 {
		// mpv assigns new entries increasing IDs. Prefer newer ranges when
		// a highly fragmented playlist exceeds the tracking limit.
		b.activePlaylistEntries = slices.Delete(ranges, 0, excess)
	}
	return true
}

// retirePlaylistEntry removes an ID already verified to belong to this load.
func (b *Backend) retirePlaylistEntry(id int64) {
	ranges := b.activePlaylistEntries
	i := slices.IndexFunc(ranges, func(r playlistEntryRange) bool { return r.contains(id) })
	entry := &ranges[i]
	offset := id - entry.first
	switch {
	case entry.count == 1:
		ranges = slices.Delete(ranges, i, i+1)
	case offset == 0:
		entry.first++
		entry.count--
	case offset == entry.count-1:
		entry.count--
	default:
		right := playlistEntryRange{first: id + 1, count: entry.count - offset - 1}
		entry.count = offset
		ranges = slices.Insert(ranges, i+1, right)
	}
	b.activePlaylistEntries = ranges
}

// drainEvents consumes the mpv event queue without blocking. It runs on the
// pollLoop goroutine (serialized with Open via openMu), so event data pointers
// are copied immediately, before the next wait call invalidates them.
func (b *Backend) drainEvents() bool {
	_, more := b.drainEventsCount()
	return more
}

// drainEventsBounded drains up to maxBatches batches of queued events and
// reports the total number of events consumed and whether more events may still
// remain in the queue.
func (b *Backend) drainEventsBounded(maxBatches int) (int, bool) {
	drained := 0
	for n := 0; n < maxBatches; n++ {
		count, more := b.drainEventsCount()
		drained += count
		if !more {
			return drained, false
		}
	}
	return drained, true
}

func (b *Backend) drainEventsCount() (int, bool) {
	if b.lib.waitEvent == nil {
		return 0, false
	}
	b.openMu.Lock()
	defer b.openMu.Unlock()

	handle := b.handle
	if handle == 0 {
		return 0, false
	}
	drained := 0
	for n := 0; n < 64; n++ {
		eventPtr := b.lib.waitEvent(handle, 0)
		if eventPtr == nil {
			return drained, false
		}
		event := (*mpvEvent)(eventPtr)
		if event.eventID == mpvEventIDNone {
			return drained, false
		}
		drained++
		switch event.eventID {
		case mpvEventIDPropertyChange:
			b.metadata.dirty |= event.replyUserdata & allMetadata
		case mpvEventIDStartFile:
			// mpv_event_start_file contains one int64_t playlist_entry_id.
			if event.data != nil {
				entryID := *(*int64)(event.data)
				owned := b.ownsPlaylistEntry(entryID)
				if !owned && b.playlistEventsLost {
					owned = b.reconcilePlaylistEntryLocked(entryID)
				}
				b.awaitingCurrentFileLoaded = owned
			} else {
				b.awaitingCurrentFileLoaded = false
			}
		case mpvEventIDFileLoaded:
			b.metadata.dirty = allMetadata
			if b.awaitingCurrentFileLoaded {
				b.mu.Lock()
				b.lastError = ""
				b.pendingSiblingError = ""
				b.awaitingPlaylistSibling = false
				b.mu.Unlock()
			}
			b.awaitingCurrentFileLoaded = false
		case mpvEventIDQueueOverflow:
			b.playlistEventsLost = true
			b.awaitingCurrentFileLoaded = false
			b.metadata.dirty = allMetadata
		case mpvEventIDEndFile:
			if event.data == nil {
				continue
			}
			end := (*mpvEventEndFile)(event.data)
			if !b.ownsPlaylistEntry(end.playlistEntryID) {
				if !b.playlistEventsLost || !b.reconcilePlaylistEntryLocked(end.playlistEntryID) {
					continue
				}
			}
			b.awaitingCurrentFileLoaded = false
			switch end.reason {
			case mpvEndFileReasonRedirect:
				// A redirect that inserts no replacement retires our last
				// tracked entry, and libmpv goes idle before the stats poll
				// can confirm playback. Record the failure now instead of
				// leaving "loading" until the load timeout expires.
				if b.redirectPlaylistEntry(end) {
					b.mu.Lock()
					b.awaitingPlaylistSibling = len(b.activePlaylistEntries) != 0
					if b.awaitingPlaylistSibling {
						b.restartPlaylistSiblingTimeoutLocked()
					} else {
						if !b.endedEOF && b.lastError == "" {
							b.lastError = b.pendingSiblingError
							if b.lastError == "" {
								b.lastError = loadFailureMessage
							}
						}
						b.pendingSiblingError = ""
					}
					b.mu.Unlock()
				}
			case mpvEndFileReasonEOF, mpvEndFileReasonError:
				message := ""
				if end.reason == mpvEndFileReasonError {
					// END_FILE associates the error code with an entry ID.
					if b.lib.errorString != nil {
						message = goStringFromC(b.lib.errorString(end.err))
					}
					if message == "" {
						message = fmt.Sprintf("mpv playback error (%d)", end.err)
					}
				}
				b.retirePlaylistEntry(end.playlistEntryID)
				b.mu.Lock()
				b.awaitingPlaylistSibling = len(b.activePlaylistEntries) != 0
				if b.awaitingPlaylistSibling {
					b.pendingSiblingError = message
					b.restartPlaylistSiblingTimeoutLocked()
				} else {
					b.pendingSiblingError = ""
					if end.reason == mpvEndFileReasonEOF {
						b.endedEOF = true
						b.endedPlaylistEntryID = end.playlistEntryID
					} else {
						b.lastError = message
					}
				}
				b.mu.Unlock()
			}
		}
	}
	return drained, true // There may be more events without another native wakeup.
}

func (b *Backend) restartPlaylistSiblingTimeoutLocked() {
	if b.lastError == loadFailureMessage {
		// A poll may have seen the idle gap before this event.
		b.lastError = ""
	}
	b.loadStarted = time.Now()
}
