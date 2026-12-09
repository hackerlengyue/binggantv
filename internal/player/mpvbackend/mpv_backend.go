//go:build linux || windows

package mpvbackend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/player"
)

const (
	statsTickInterval = 250 * time.Millisecond
)

// Backend implements player.PlaybackBackend on Linux and Windows using an
// in-process libmpv instance (hardware decode copy-back via hwdec=auto-copy)
// and renders RGBA frames into a MyGo ui.Bitmap through mpv's software render
// API, so all Go-drawn HUD, subtitles and drawers float on top.
type Backend struct {
	lib                   *mpvLib
	releaseCA             func()
	loopbackProxyDisabled bool // protected by openMu
	handle                uintptr
	// renderCtx is owned exclusively by renderLoop: it creates the context,
	// renders with it, and frees it on stop. Keeping create/render/free on one
	// goroutine satisfies the render API's threading contract even for old
	// libmpv versions that require it.
	renderCtx uintptr

	// apiMu guards handle lifetime: every call into libmpv with the handle
	// holds RLock, and Close holds Lock while it destroys the handle. This is
	// what makes concurrent Set*/Seek/Open calls safe against Close (no
	// use-after-free).
	apiMu        sync.RWMutex
	closed       bool
	screenshotWG sync.WaitGroup // registration is guarded by apiMu

	// openMu serializes Open with controls and event handling. Events stay
	// queued until Open has looked up the new playlist entry ID. When nested,
	// acquire openMu before apiMu or mu, and apiMu before mu.
	openMu                        sync.Mutex
	activePlaylistEntries         []playlistEntryRange
	activePlaylistRangesTruncated bool  // the range limit dropped entries from this load
	playlistSiblingAfterID        int64 // outgoing entry at the latest sibling handoff
	maxPlaylistEntryID            int64 // upper bound for this load, including retired entries
	awaitingCurrentFileLoaded     bool  // START_FILE matched this load; guarded by openMu
	playlistEventsLost            bool  // queue overflow made entry retirement unreliable for this load
	loadFileWithEntryID           func(handle uintptr, url string) (id int64, rc int32)
	trackSelectionChanged         bool // a control changed aid or sid since the last stats poll

	mu                      sync.Mutex
	snapshot                player.BackendSnapshot
	listeners               map[uint64]func(player.BackendSnapshot)
	nextSubID               uint64
	lastReq                 player.BackendOpenRequest
	rotation                rotationState // guarded by mu; property writes serialized by openMu
	swTonemapUnsupported    bool             // sticky per Backend when libmpv lacks zscale/tonemap
	swTonemapMon            swTonemapMonitor // continuous raw-HDR output persistence tracker while swTonemap is active
	swTonemapResetGen       uint64           // incremented on every monitor reset to discard stale in-flight pollStats samples
	nowFunc                 func() time.Time // optional clock override for deterministic tests; defaults to time.Now
	videoTransformChanged   bool          // a control changed video transform since the last stats poll
	lastError               string
	pendingSiblingError     string
	awaitingPlaylistSibling bool
	loadSeq                 uint64
	loadStarted             time.Time
	loadSubmitted           bool
	sawBusy                 bool
	everStarted             bool
	endedEOF                bool
	endedPlaylistEntryID    int64
	stopped                 bool
	forceRender             bool
	bytes                   byteEstimator
	// lastStatsAt is the previous stats poll's timestamp, used to integrate
	// cache-speed over the interval between network demuxer readings.
	lastStatsAt time.Time
	metadata    metadataCache
	// propFailures records the property names whose set failure was already
	// logged, so a property mpv rejects on every tick logs once.
	propFailures map[string]bool
	// renderErrorLogged is set by the render goroutine after the first
	// mpv_render_context_render failure for the current render context; the
	// goroutine resets it when a new context is created.
	renderErrorLogged bool
	renderArgs        softwareRenderArgs // owned by the render goroutine

	// Frame handoff. The render goroutine owns renderBuf exclusively; readyBuf
	// is the newest completed frame; shownBuf is the buffer the ui.Bitmap
	// references (UI thread only). No buffer is ever written while another
	// goroutine may read it, which keeps the UI's pixel upload race-free.
	frameMu       sync.Mutex
	renderBuf     *image.RGBA
	readyBuf      *image.RGBA
	shownBuf      *image.RGBA
	freeBuf       *image.RGBA
	readySeq      uint64
	shownSeq      uint64
	bitmap        *ui.Bitmap
	frameListener func()
	frameNotifyCh chan struct{}

	renderWake   chan struct{}
	stopCh       chan struct{}
	renderDoneCh chan struct{}
	doneCh       chan struct{}
	notifyCh     chan struct{}
	// pollWake tells the stats loop that a command changed playback state
	// while its periodic timer was parked, so it samples immediately instead
	// of waiting for the next tick.
	pollWake chan struct{}
	stopOnce sync.Once

	// lastEmittedSnapshot is the latest settled snapshot queued for listeners.
	// hasLastEmitted is cleared when leaving that settled state or starting a load.
	lastEmittedSnapshot player.BackendSnapshot
	hasLastEmitted      bool
}

var (
	_ player.PlaybackBackend   = (*Backend)(nil)
	_ player.ScreenshotCapable = (*Backend)(nil)
)

type playlistEntryRange struct {
	first int64
	count int64
}

// Available reports whether libmpv is installed and loadable on this host.
func Available() bool {
	lib, err := loadMPV()
	return err == nil && lib != nil
}

// ensureCLocaleNumericHook is the locale guard the backend invokes before every
// libmpv context is created. It is a variable so tests can observe the call
// ordering without a real libc.
var ensureCLocaleNumericHook = ensureCLocaleNumeric

// createMPVContext creates a libmpv handle. libmpv refuses to create a context
// while LC_NUMERIC is a desktop locale, and loadMPV has already forced it to
// "C"; anything that ran in between - GTK startup, a lazily loaded dependency,
// another library's init - can set it again, so it is re-forced here immediately
// before mpv_create. On Windows the guard is a no-op.
func createMPVContext(lib *mpvLib) uintptr {
	ensureCLocaleNumericHook()
	return lib.create()
}

// New initializes a new in-process libmpv playback backend.
func New() (*Backend, error) {
	lib, err := loadMPV()
	if err != nil {
		return nil, err
	}
	return newBackend(lib)
}

func newBackend(lib *mpvLib) (*Backend, error) {
	handle := createMPVContext(lib)
	if handle == 0 {
		return nil, errors.New("mpv_create failed")
	}

	b := &Backend{
		lib:           lib,
		handle:        handle,
		listeners:     make(map[uint64]func(player.BackendSnapshot)),
		snapshot:      player.BackendSnapshot{State: "idle", ActiveEngine: player.EngineMPV, VolumeBoostSupported: true},
		renderWake:    make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		renderDoneCh:  make(chan struct{}),
		doneCh:        make(chan struct{}),
		notifyCh:      make(chan struct{}, 1),
		frameNotifyCh: make(chan struct{}, 1),
		pollWake:      make(chan struct{}, 1),
	}

	caFile, release := acquireTLSCAFile()
	b.releaseCA = release
	for _, opt := range baseOptions() {
		b.setOption(opt.Name, opt.Value)
	}
	if caFile != "" {
		b.setOption("tls-ca-file", caFile)
	}
	if rc := lib.initialize(handle); rc < 0 {
		lib.terminateDestroy(handle)
		if release != nil {
			release()
		}
		return nil, fmt.Errorf("mpv_initialize failed (%d)", rc)
	}

	// The render context is created, used and freed on the render goroutine,
	// which is the only thread that may run mpv_render_* calls. New waits for
	// the context so a failure is reported here rather than as a silent black
	// frame later.
	renderReady := make(chan error, 1)
	go b.renderLoop(renderReady)
	if err := <-renderReady; err != nil {
		<-b.renderDoneCh
		lib.terminateDestroy(handle)
		if release != nil {
			release()
		}
		return nil, err
	}
	pollReady := make(chan struct{})
	go b.pollLoop(pollReady)
	<-pollReady
	go b.notifyLoop()
	go b.notifyFrames()
	return b, nil
}

// initRenderContext must run on the render goroutine.
func (b *Backend) initRenderContext() error {
	apiType := cString("sw")
	params := []mpvRenderParam{
		{paramType: mpvRenderParamAPIType, data: unsafe.Pointer(&apiType[0])},
		{paramType: mpvRenderParamInvalid},
	}
	var renderCtx uintptr
	rc := b.lib.renderContextCreate(&renderCtx, b.handle, unsafe.Pointer(&params[0]))
	runtime.KeepAlive(apiType)
	runtime.KeepAlive(params)
	if rc < 0 {
		return fmt.Errorf("mpv_render_context_create(sw) failed (%d)", rc)
	}
	b.renderCtx = renderCtx
	// A fresh context gets a fresh one-shot error report.
	b.renderErrorLogged = false
	return nil
}

func cString(s string) []byte {
	buf := make([]byte, len(s)+1)
	copy(buf, s)
	return buf
}

// maxCString bounds goStringFromC so a corrupt pointer can never spin
// forever. Read large structured properties through mpv nodes.
const maxCString = 1 << 20

func goStringFromC(p unsafe.Pointer) string {
	if p == nil {
		return ""
	}
	for n := 0; n < maxCString; n++ {
		if *(*byte)(unsafe.Add(p, n)) == 0 {
			return string(unsafe.Slice((*byte)(p), n))
		}
	}
	return ""
}

func (b *Backend) setOption(name, value string) {
	n := cString(name)
	v := cString(value)
	b.lib.setOptionString(b.handle, &n[0], &v[0])
	runtime.KeepAlive(n)
	runtime.KeepAlive(v)
}

// withHandle runs fn while the handle is guaranteed to stay alive.
func (b *Backend) withHandle(fn func(handle uintptr)) {
	b.apiMu.RLock()
	defer b.apiMu.RUnlock()
	if b.closed || b.handle == 0 {
		return
	}
	fn(b.handle)
}

func (b *Backend) setProp(name, value string) {
	if rc, ran := b.trySetProp(name, value); ran && rc < 0 {
		b.notePropFailure(name, rc)
	}
}

func (b *Backend) trySetProp(name, value string) (int32, bool) {
	n := cString(name)
	v := cString(value)
	var rc int32
	var ran bool
	b.withHandle(func(handle uintptr) {
		ran = true
		rc = b.lib.setPropertyString(handle, &n[0], &v[0])
	})
	runtime.KeepAlive(n)
	runtime.KeepAlive(v)
	return rc, ran
}

// notePropFailure logs the first failure to set one property. mpv rejects some
// properties while the core is busy or the option is unavailable in the loaded
// build, and those repeats would otherwise fill the log on every poll.
func (b *Backend) notePropFailure(name string, rc int32) {
	b.mu.Lock()
	if b.propFailures == nil {
		b.propFailures = make(map[string]bool, 4)
	}
	alreadyLogged := b.propFailures[name]
	b.propFailures[name] = true
	b.mu.Unlock()
	if !alreadyLogged {
		log.Printf("kankan: mpv set property %q failed (%d)", name, rc)
	}
}

func (b *Backend) getProp(name string) (string, bool) {
	n := cString(name)
	var value string
	var ok bool
	b.withHandle(func(handle uintptr) {
		p := b.lib.getPropertyString(handle, &n[0])
		if p == nil {
			return
		}
		value = goStringFromC(p)
		b.lib.free(p)
		ok = true
	})
	runtime.KeepAlive(n)
	return value, ok
}

func (b *Backend) command(parts ...string) int32 {
	cBufs := make([][]byte, len(parts))
	ptrs := make([]*byte, len(parts)+1) // trailing nil terminator
	for i, s := range parts {
		cBufs[i] = cString(s)
		ptrs[i] = &cBufs[i][0]
	}
	rc := int32(-1)
	b.withHandle(func(handle uintptr) {
		rc = b.lib.command(handle, &ptrs[0])
	})
	runtime.KeepAlive(cBufs)
	runtime.KeepAlive(ptrs)
	return rc
}

func (b *Backend) Open(req player.BackendOpenRequest) error {
	if strings.TrimSpace(req.URL) == "" {
		return errors.New("mpv backend: empty stream URL")
	}

	filename, err := player.ResolveMediaInput(req.URL)
	if err != nil {
		return err
	}
	filename = canonicalizeRemoteScheme(filename)
	b.openMu.Lock()
	defer b.openMu.Unlock()

	b.apiMu.RLock()
	closed := b.closed || b.handle == 0
	b.apiMu.RUnlock()
	if closed {
		return errors.New("mpv backend closed")
	}

	// Use mpv's key/value-list operation so TLS options and any other lavf
	// settings survive a warm reopen. A missing http_proxy AVOption permits
	// FFmpeg to consult the environment; an explicitly empty one bypasses it.
	bypass := player.IsLoopbackHTTPURL(filename)
	if bypass != b.loopbackProxyDisabled {
		action, value := "remove", "http_proxy"
		if bypass {
			action, value = "append", "http_proxy="
		}
		if rc := b.command("change-list", "stream-lavf-o", action, value); rc < 0 {
			return fmt.Errorf("mpv could not configure the stream HTTP proxy (%d)", rc)
		}
		b.loopbackProxyDisabled = bypass
	}

	b.activePlaylistEntries = b.activePlaylistEntries[:0]
	b.activePlaylistRangesTruncated = false
	b.playlistSiblingAfterID = 0
	b.maxPlaylistEntryID = 0
	b.awaitingCurrentFileLoaded = false
	b.playlistEventsLost = false
	b.trackSelectionChanged = false
	b.mu.Lock()
	b.lastReq = req
	b.rotation.reset()
	b.resetSWTonemapMonitorLocked()
	b.videoTransformChanged = false
	b.lastError = ""
	b.pendingSiblingError = ""
	b.awaitingPlaylistSibling = false
	b.loadSeq++
	b.loadStarted = time.Now()
	b.loadSubmitted = false
	b.sawBusy = false
	b.lastStatsAt = time.Time{}
	b.everStarted = false
	b.endedEOF = false
	b.endedPlaylistEntryID = 0
	b.stopped = false
	b.forceRender = false
	b.bytes.reset()
	// A queued notification can expose this loading snapshot even when
	// loadfile is rejected before Open queues its own notification.
	b.hasLastEmitted = false
	b.snapshot = player.BackendSnapshot{
		State:          "loading",
		ActiveEngine:   player.EngineMPV,
		HardwareDecode: req.HardwareDecode,
		// libmpv amplifies through volume-max=200.
		VolumeBoostSupported: true,
	}
	b.clearBitmap()
	b.mu.Unlock()

	for _, opt := range mediaOptions(req) {
		b.setProp(opt.Name, opt.Value)
	}

	var entryID int64
	var rc int32
	if b.loadFileWithEntryID == nil {
		rc = b.command("loadfile", filename, "replace")
	} else {
		rc = -1
		b.withHandle(func(handle uintptr) {
			entryID, rc = b.loadFileWithEntryID(handle, filename)
		})
	}
	if rc < 0 {
		// Open returns submission errors directly. No playback event belongs
		// to this load, and pollStats will never advance its loading state.
		b.mu.Lock()
		b.snapshot.State = "failed"
		b.mu.Unlock()
		b.emitSnapshot()
		b.wakePoll()
		return fmt.Errorf("mpv loadfile failed (%d)", rc)
	}
	if entryID > 0 {
		b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: entryID, count: 1})
		b.maxPlaylistEntryID = max(b.maxPlaylistEntryID, entryID)
	} else if b.lib.waitEvent != nil {
		b.readReplacementPlaylistLocked()
	}
	b.mu.Lock()
	b.loadSubmitted = true
	b.mu.Unlock()
	b.emitSnapshot()
	b.wakePoll()
	return nil
}

type playlistEntry struct {
	ID      int64
	Playing bool
	Current bool
}

func (b *Backend) visitPlaylist(visit func(playlistEntry)) bool {
	if b.lib.getProperty != nil && b.lib.freeNodeContents != nil {
		return b.visitPlaylistNode(visit)
	}
	// Legacy test libraries may expose only string properties.
	var entries []struct {
		ID      json.RawMessage `json:"id"`
		Playing bool            `json:"playing"`
		Current bool            `json:"current"`
	}
	raw, ok := b.getProp("playlist")
	if !ok || json.Unmarshal([]byte(raw), &entries) != nil || entries == nil {
		return false
	}
	for _, entry := range entries {
		if id, err := strconv.ParseInt(string(entry.ID), 10, 64); err == nil {
			visit(playlistEntry{ID: id, Playing: entry.Playing, Current: entry.Current})
		}
	}
	return true
}

func (b *Backend) readReplacementPlaylistLocked() {
	// loadfile replace removes old entries before returning. If mpv already
	// expanded the replacement, one playlist snapshot captures every sibling.
	if b.visitPlaylist(func(entry playlistEntry) {
		if entry.ID > 0 {
			b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: entry.ID, count: 1})
		}
	}) {
		b.mergePlaylistEntryRangesLocked()
		b.trimPlaylistEntryRangesLocked()
		return
	}

	// If even the indexed property is unavailable, leave playback state to
	// stats polling. START_FILE alone proves no ownership.
	if b.lib.getProperty == nil {
		if id, err := strconv.ParseInt(b.getStringProp("playlist/0/id"), 10, 64); err == nil && id > 0 {
			b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: id, count: 1})
			b.maxPlaylistEntryID = max(b.maxPlaylistEntryID, id)
		}
	}
}

func (b *Backend) playlistTrackingIncomplete() bool {
	return b.playlistEventsLost || b.activePlaylistRangesTruncated
}

func (b *Backend) playlistSnapshot() ([]playlistEntry, bool) {
	var snapshot []playlistEntry
	ok := b.visitPlaylist(func(entry playlistEntry) {
		if entry.ID > 0 {
			snapshot = append(snapshot, entry)
		}
	})
	return snapshot, ok
}

func (b *Backend) playingPlaylistEntryID() int64 {
	var id int64
	b.visitPlaylist(func(entry playlistEntry) {
		if entry.Playing {
			id = entry.ID
		}
	})
	return id
}

func (b *Backend) trackPlaylistSuffixLocked(entries []playlistEntry) {
	b.activePlaylistEntries = b.activePlaylistEntries[:0]
	b.activePlaylistRangesTruncated = false
	for _, entry := range entries {
		b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: entry.ID, count: 1})
	}
	b.mergePlaylistEntryRangesLocked()
	b.trimPlaylistEntryRangesLocked()
}

// hasRemainingPlaylistEntriesLocked checks native playback order when retiring
// the last tracked range could hide a later entry dropped by the range cap.
func (b *Backend) hasRemainingPlaylistEntriesLocked(endedID int64) bool {
	if len(b.activePlaylistEntries) > 0 {
		return true
	}
	if !b.activePlaylistRangesTruncated {
		return false
	}
	snapshot, ok := b.playlistSnapshot()
	if !ok {
		return true // Keep the bounded sibling wait when ownership is uncertain.
	}
	i := slices.IndexFunc(snapshot, func(entry playlistEntry) bool { return entry.ID == endedID })
	if i >= 0 || len(snapshot) == 0 {
		b.trackPlaylistSuffixLocked(snapshot[i+1:])
		return len(b.activePlaylistEntries) > 0
	}
	// A redirect can remove its anchor. The surviving entries may include a
	// later sibling, so let START_FILE or the stats poll confirm playback.
	return true
}

// hasUntrackedPlaylistSiblingLocked checks for a successor when a terminal
// poll sees incomplete range tracking. The snapshot may retain earlier
// entries, so look past the handoff entry or mpv's current position.
func (b *Backend) hasUntrackedPlaylistSiblingLocked() bool {
	if !b.activePlaylistRangesTruncated {
		return false
	}
	snapshot, _ := b.playlistSnapshot()
	if i := slices.IndexFunc(snapshot, func(entry playlistEntry) bool {
		return entry.ID == b.playlistSiblingAfterID
	}); i >= 0 {
		return i+1 < len(snapshot)
	}
	i := slices.IndexFunc(snapshot, func(entry playlistEntry) bool { return entry.Playing || entry.Current })
	return i >= 0 && i+1 < len(snapshot)
}

// reconcilePlaylistEOFLocked reads the native playback order before treating
// keep-open EOF as terminal. A queue overflow or the range limit may have
// hidden successors of the playing entry.
func (b *Backend) reconcilePlaylistEOFLocked() bool {
	snapshot, ok := b.playlistSnapshot()
	if !b.getBool("eof-reached") {
		return false
	}
	if i := slices.IndexFunc(snapshot, func(entry playlistEntry) bool { return entry.Playing }); ok && i >= 0 {
		b.trackPlaylistSuffixLocked(snapshot[i:])
		b.playlistEventsLost = hasPlaylistSiblingEntries(b.activePlaylistEntries)
		return true
	}
	return !b.activePlaylistRangesTruncated
}

// ownsOrReconcilePlaylistEntryLocked verifies events and poll samples against
// the current load. Native playlist IDs can fill gaps when tracking is
// incomplete because loadfile replace removed the previous load's entries.
func (b *Backend) ownsOrReconcilePlaylistEntryLocked(entryID int64) bool {
	if entryID <= 0 {
		return false
	}
	if b.ownsPlaylistEntry(entryID) {
		return true
	}
	if !b.playlistTrackingIncomplete() || entryID == b.playlistSiblingAfterID {
		return false
	}
	snapshot, ok := b.playlistSnapshot()
	if i := slices.IndexFunc(snapshot, func(entry playlistEntry) bool { return entry.ID == entryID }); ok && i >= 0 {
		b.trackPlaylistSuffixLocked(snapshot[i:])
		return true
	}
	return false
}

func (b *Backend) resetSWTonemapMonitorLocked() {
	b.swTonemapMon.reset()
	b.swTonemapResetGen++
}

func (b *Backend) Play() {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	b.resetSWTonemapMonitorLocked()
	b.mu.Unlock()
	b.setProp("pause", "no")
	b.wakePoll()
}

func (b *Backend) Pause() {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	b.resetSWTonemapMonitorLocked()
	b.mu.Unlock()
	b.setProp("pause", "yes")
	b.wakePoll()
}

func (b *Backend) Stop() {
	b.openMu.Lock()
	defer b.openMu.Unlock()

	b.activePlaylistEntries = b.activePlaylistEntries[:0]
	b.activePlaylistRangesTruncated = false
	b.playlistSiblingAfterID = 0
	b.maxPlaylistEntryID = 0
	b.awaitingCurrentFileLoaded = false
	b.playlistEventsLost = false
	b.mu.Lock()
	b.stopped = true
	b.rotation.reset()
	b.resetSWTonemapMonitorLocked()
	b.videoTransformChanged = false
	b.loadSubmitted = false
	b.sawBusy = false
	b.everStarted = false
	b.endedEOF = false
	b.endedPlaylistEntryID = 0
	b.lastError = ""
	b.pendingSiblingError = ""
	b.awaitingPlaylistSibling = false
	b.lastStatsAt = time.Time{}
	b.bytes.reset()
	b.mu.Unlock()

	b.command("stop")

	b.mu.Lock()
	b.clearBitmap()
	b.snapshot = player.BackendSnapshot{State: "idle", ActiveEngine: player.EngineMPV, VolumeBoostSupported: true}
	b.mu.Unlock()
	b.emitSnapshot()
	b.wakePoll()
}

func (b *Backend) Seek(posSec float64) {
	seconds, ok := seekSeconds(posSec)
	if !ok {
		return
	}
	b.openMu.Lock()
	defer b.openMu.Unlock()
	// Only a seek libmpv accepts revives an ended backend. Clearing endedEOF
	// after a rejected seek (mpv is idle after END_FILE(EOF)) would let the
	// next stats poll turn "ended" into a spurious load failure.
	if rc := b.command("seek", strconv.FormatFloat(seconds, 'f', 3, 64), "absolute"); rc < 0 {
		return
	}
	b.mu.Lock()
	if b.endedEOF {
		// An accepted seek revives the entry retired at terminal EOF.
		if b.endedPlaylistEntryID > 0 {
			b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: b.endedPlaylistEntryID, count: 1})
			b.mergePlaylistEntryRangesLocked()
			b.trimPlaylistEntryRangesLocked()
		}
		b.endedPlaylistEntryID = 0
	}
	b.endedEOF = false
	b.resetSWTonemapMonitorLocked()
	b.mu.Unlock()
	b.wakePoll()
}

func (b *Backend) SetVolume(v float64) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.setProp("volume", strconv.FormatFloat(volumePercent(v), 'f', 1, 64))
}

func (b *Backend) SetMuted(m bool) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.setProp("mute", yesNo(m))
}

func (b *Backend) SetRate(r float64) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.setProp("speed", strconv.FormatFloat(rateValue(r), 'f', 3, 64))
}

func (b *Backend) SetAspectMode(mode int) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.AspectMode = mode
	b.lastReq = req
	b.mu.Unlock()

	plan := planAspect(mode)
	b.setProp("video-aspect-override", plan.Override)
	b.setProp("panscan", secondsValue(plan.Panscan))
	b.mu.Lock()
	b.forceRender = true
	b.mu.Unlock()
	signalMPV(b.renderWake)
}

// SetDisplaySize updates the tile dimensions that bound the software render
// target for every aspect mode. Zero or negative dimensions restore the
// source-size fallback. A changed size forces one re-render so zooming a tile
// to the full surface restores full resolution even while the stream is paused.
func (b *Backend) SetDisplaySize(width, height int) {
	b.mu.Lock()
	if b.lastReq.DisplayWidth == width && b.lastReq.DisplayHeight == height {
		b.mu.Unlock()
		return
	}
	b.lastReq.DisplayWidth, b.lastReq.DisplayHeight = width, height
	b.forceRender = true
	b.mu.Unlock()
	signalMPV(b.renderWake)
}

func (b *Backend) SetAudioDelayMs(ms int) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.AudioDelayMs = ms
	b.lastReq = req
	b.mu.Unlock()

	b.setProp("audio-delay", secondsValue(audioDelaySeconds(ms)))
	b.wakePoll()
}

func (b *Backend) SelectAudioTrack(trackID int) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.setProp("aid", trackSelectorValue(trackID))
	b.trackSelectionChanged = true
	b.wakePoll()
}

// SetSubtitleDelayMs applies the signed delay to mpv-rendered subtitles.
func (b *Backend) SetSubtitleDelayMs(ms int) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.setProp("sub-delay", secondsValue(float64(ms)/1000))
	b.wakePoll()
}

// SelectSubtitleTrack selects an embedded subtitle track and, with it, turns
// mpv's own caption renderer on (or off). Both halves are needed: the backend
// parks sub-visibility at "no" on every Open so the Go overlay can own sidecar
// and AI-translated captions, while on Linux/Windows the embedded track is
// rendered by mpv itself. Setting sid alone left the picture caption-free.
func (b *Backend) SelectSubtitleTrack(trackID int) {
	// Open also resets both properties. Keep the pair together across loads and selections.
	b.openMu.Lock()
	defer b.openMu.Unlock()
	for _, opt := range subtitleTrackOptions(trackID) {
		b.setProp(opt.Name, opt.Value)
	}
	b.trackSelectionChanged = true
	b.wakePoll()
}

func (b *Backend) SetQualityEnhance(enabled bool) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	if req.LowMemoryProfile {
		enabled = false
	}
	req.QualityEnhance = enabled
	b.lastReq = req
	b.resetSWTonemapMonitorLocked()
	vf := b.rotation.applyFilterControl(req)
	b.mu.Unlock()

	// Rebuild the whole chain: the double-rate deinterlace filter and any
	// composed container rotation must survive a runtime quality toggle.
	b.applyVideoFilterPropsLocked(false, false, "", vf)
	b.wakePoll()
}

// applyVideoFilterPropsLocked writes rotation/zoom/vf properties to libmpv in a
// fixed order. Callers must hold b.openMu (and must not hold b.mu).
func (b *Backend) applyVideoFilterPropsLocked(setRotateNo, setZoom bool, zoomValue, vf string) {
	if setRotateNo {
		b.setProp("video-rotate", "no")
	}
	if setZoom {
		b.setProp("video-zoom", zoomValue)
	}
	b.setProp("vf", vf)
}

// applyVideoFilterPropsProbeTonemapLocked probes a vf chain containing the SW
// HDR-to-SDR tone-map filters without logging on rejection. Returns false only
// when libmpv actively rejected vf (rc < 0), signaling the caller to mark
// swTonemapUnsupported and revert to the non-tonemapped chain.
func (b *Backend) applyVideoFilterPropsProbeTonemapLocked(setRotateNo bool, vf string) bool {
	if setRotateNo {
		b.setProp("video-rotate", "no")
	}
	rc, ran := b.trySetProp("vf", vf)
	return !ran || rc >= 0
}

func (b *Backend) SetFrameInterp(enabled bool) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	if req.LowMemoryProfile {
		enabled = false
	}
	req.FrameInterp = enabled
	b.lastReq = req
	b.mu.Unlock()

	b.setProp("interpolation", yesNo(enabled))
	if enabled {
		b.setProp("tscale", "oversample")
	}
	b.wakePoll()
}

// SetVideoTransform applies rotation, flips and zoom to the running picture.
// The whole vf chain is rebuilt because the flips live there, and the render
// loop is woken so the software renderer repaints even when the frame clock
// would otherwise wait for the next decoded frame.
func (b *Backend) SetVideoTransform(t player.VideoTransform) {
	t = player.NormalizeVideoTransform(t)
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.VideoTransform = t
	b.lastReq = req
	b.videoTransformChanged = true
	b.resetSWTonemapMonitorLocked()
	needVideoRotateNo, vf := b.rotation.applyManualTransform(req)
	b.mu.Unlock()

	b.applyVideoFilterPropsLocked(needVideoRotateNo, true, videoZoomValue(t), vf)
	b.wakeRender()
	b.wakePoll()
}

// SetVideoColor applies the equalizer to the software renderer's input.
func (b *Backend) SetVideoColor(c player.VideoColor) {
	c = player.ClampVideoColor(c)
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.VideoColor = c
	b.lastReq = req
	b.resetSWTonemapMonitorLocked()
	vf := b.rotation.applyFilterControl(req)
	b.mu.Unlock()

	b.applyVideoFilterPropsLocked(false, false, "", vf)
	b.wakeRender()
	b.wakePoll()
}

func (b *Backend) wakeRender() {
	b.mu.Lock()
	b.forceRender = true
	b.mu.Unlock()
	signalMPV(b.renderWake)
}

// SetLoopFile toggles single-item looping without reloading the stream.
func (b *Backend) SetLoopFile(enabled bool) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.LoopFile = enabled
	b.lastReq = req
	b.mu.Unlock()
	b.setProp("loop-file", loopFileValue(enabled))
	b.wakePoll()
}

// SetABLoop arms or clears the native A-B loop. A negative A or B <= A clears
// both endpoints, matching the session-state contract.
func (b *Backend) SetABLoop(aSec, bSec float64) {
	if !validABLoop(aSec, bSec) {
		aSec, bSec = -1, -1
	}
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.ABLoopA, req.ABLoopB = aSec, bSec
	b.lastReq = req
	b.mu.Unlock()
	b.setProp("ab-loop-a", abLoopPropertyValue(aSec))
	b.setProp("ab-loop-b", abLoopPropertyValue(bSec))
	b.wakePoll()
}

func (b *Backend) Snapshot() player.BackendSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.snapshot
}

type subCloser struct {
	b  *Backend
	id uint64
}

func (s subCloser) Close() error {
	s.b.mu.Lock()
	delete(s.b.listeners, s.id)
	s.b.mu.Unlock()
	return nil
}

func (b *Backend) OnUpdate(fn func(player.BackendSnapshot)) io.Closer {
	b.mu.Lock()
	b.nextSubID++
	id := b.nextSubID
	// After Close the map is nil; registering is a no-op rather than a panic.
	if fn != nil && b.listeners != nil {
		if len(b.listeners) == 0 {
			// A fresh listener must receive the first announcement even when a
			// settled snapshot was deduplicated for earlier listeners.
			b.hasLastEmitted = false
		}
		b.listeners[id] = fn
	}
	b.mu.Unlock()
	return subCloser{b: b, id: id}
}

// SetFrameListener installs a redraw callback. A pending frame also signals a
// newly installed listener. Callbacks may call Close without blocking the renderer.
func (b *Backend) SetFrameListener(fn func()) {
	b.frameMu.Lock()
	defer b.frameMu.Unlock()
	select {
	case <-b.stopCh:
		return
	default:
	}
	b.frameListener = fn
	if b.readyBuf != nil {
		b.signalFrameLocked()
	}
}

// signalFrameLocked coalesces redraws while a frame is waiting for the UI.
func (b *Backend) signalFrameLocked() {
	if b.frameListener != nil {
		select {
		case b.frameNotifyCh <- struct{}{}:
		default:
		}
	}
}

// The render loop must be able to release its context even while UI code
// waits for Close. Deliver redraws independently of rendering and stats.
func (b *Backend) notifyFrames() {
	for {
		select {
		case <-b.stopCh:
			return
		case <-b.frameNotifyCh:
			b.frameMu.Lock()
			fn, pending := b.frameListener, b.readyBuf != nil
			b.frameMu.Unlock()
			if fn != nil && pending {
				fn()
			}
		}
	}
}

func (b *Backend) clearBitmap() {
	b.frameMu.Lock()
	b.bitmap = nil
	b.readyBuf = nil
	b.shownBuf = nil
	b.frameMu.Unlock()
}

// Bitmap materializes the newest completed video frame into a ui.Bitmap and
// returns it for ui.Image. It must be called on the UI goroutine, as
// ui.Bitmap.Update requires; rendering happens on the backend goroutine and
// only hands over finished buffers, so no pixel is written while the UI may
// be uploading it.
func (b *Backend) Bitmap() *ui.Bitmap {
	b.frameMu.Lock()
	defer b.frameMu.Unlock()
	if b.readySeq != b.shownSeq && b.readyBuf != nil {
		frame := b.readyBuf
		b.readyBuf = nil
		if b.bitmap == nil {
			b.bitmap = ui.NewBitmap(frame)
		} else {
			b.bitmap.Update(frame)
		}
		// Update releases the previous displayed pixels. Prefer a freed buffer
		// compatible with the new frame over any leftover from the old size.
		if b.shownBuf != nil && (b.freeBuf == nil || b.freeBuf.Rect != frame.Rect) {
			b.freeBuf = b.shownBuf
		}
		b.shownBuf = frame
		b.shownSeq = b.readySeq
	}
	return b.bitmap
}

// Frame is an alias for Bitmap, matching the frame-oriented call sites.
func (b *Backend) Frame() *ui.Bitmap { return b.Bitmap() }

func (b *Backend) Close() error {
	b.stopOnce.Do(func() {
		close(b.stopCh)
		b.frameMu.Lock()
		b.frameListener = nil
		b.frameMu.Unlock()

		b.openMu.Lock()
		b.apiMu.Lock()
		b.closed = true
		b.mu.Lock()
		b.listeners = nil
		b.resetSWTonemapMonitorLocked()
		b.mu.Unlock()
		b.apiMu.Unlock()
		b.openMu.Unlock()
		b.screenshotWG.Wait()
		// Both goroutines may be inside libmpv right now; they exit on stopCh.
		// The render goroutine frees its render context on the way out, so the
		// handle is only destroyed once no mpv_render_* call can be in flight.
		<-b.renderDoneCh
		<-b.doneCh

		b.apiMu.Lock()
		if b.handle != 0 {
			b.lib.terminateDestroy(b.handle)
			b.handle = 0
		}
		if b.releaseCA != nil {
			b.releaseCA()
		}
		b.apiMu.Unlock()

		b.frameMu.Lock()
		b.bitmap, b.readyBuf, b.shownBuf, b.renderBuf, b.freeBuf = nil, nil, nil, nil, nil
		b.frameMu.Unlock()
	})
	return nil
}

// settledState reports whether a snapshot state has no telemetry that changes
// on its own. While settled, the stats ticker is parked and polling resumes
// only for a command or an mpv event (resume, seek, new file, property or
// track change).
func settledState(state string) bool {
	switch state {
	case "paused", "idle", "ended", "failed":
		return true
	default:
		return false
	}
}

// sameSnapshot compares every reported field, including the track slices, so
// a republished settled snapshot only stays quiet when nothing changed.
func sameSnapshot(a, b player.BackendSnapshot) bool {
	return a.State == b.State &&
		a.ActiveEngine == b.ActiveEngine &&
		a.Error == b.Error &&
		a.PositionSec == b.PositionSec &&
		a.DurationSec == b.DurationSec &&
		a.BufferingProgress == b.BufferingProgress &&
		a.Width == b.Width &&
		a.Height == b.Height &&
		a.FPS == b.FPS &&
		a.BitrateBps == b.BitrateBps &&
		a.BytesRead == b.BytesRead &&
		a.DroppedFrames == b.DroppedFrames &&
		a.VideoCodec == b.VideoCodec &&
		a.AudioCodec == b.AudioCodec &&
		a.AudioChannels == b.AudioChannels &&
		a.AudioSampleRate == b.AudioSampleRate &&
		a.AudioLayout == b.AudioLayout &&
		a.DynamicRange == b.DynamicRange &&
		a.HTTPStatus == b.HTTPStatus &&
		a.HardwareDecode == b.HardwareDecode &&
		a.PiPActive == b.PiPActive &&
		a.PiPSupported == b.PiPSupported &&
		a.VolumeBoostSupported == b.VolumeBoostSupported &&
		slices.Equal(a.AudioTracks, b.AudioTracks) &&
		slices.Equal(a.SubtitleTracks, b.SubtitleTracks)
}

func (b *Backend) emitSnapshot() {
	b.mu.Lock()
	if len(b.listeners) == 0 {
		// Nothing is listening, so remember nothing: the next listener must see
		// the first announcement.
		b.hasLastEmitted = false
		b.mu.Unlock()
		return
	}
	snap := b.snapshot
	settled := settledState(snap.State)
	if settled && b.hasLastEmitted && sameSnapshot(snap, b.lastEmittedSnapshot) {
		b.mu.Unlock()
		return
	}
	if settled {
		b.lastEmittedSnapshot = snap
	}
	b.hasLastEmitted = settled
	b.mu.Unlock()
	// The notification goroutine reads the latest snapshot once it wakes.
	select {
	case b.notifyCh <- struct{}{}:
	default:
	}
}

// wakePoll asks the stats loop to sample immediately, waking it from a parked
// ticker after a command changes playback state.
func (b *Backend) wakePoll() {
	signalMPV(b.pollWake)
}

// needsWakeRefresh reports whether an mpv wakeup must refresh a snapshot whose
// startup, error or terminal transition the periodic tick would publish.
func (b *Backend) needsWakeRefresh() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.loadSubmitted && (!b.everStarted || b.lastError != b.snapshot.Error ||
		(b.endedEOF && b.snapshot.State != "ended"))
}

func (b *Backend) settledForPolling() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return settledState(b.snapshot.State)
}

// updateStatsTimer parks the stats timer while the backend is settled and
// re-arms it as soon as playback can advance again. Every wake samples first,
// so a parked timer never costs a full property read.
func (b *Backend) updateStatsTimer(timer *time.Timer, armed *bool) {
	settled := b.settledForPolling()
	switch {
	case settled && *armed:
		stopTimer(timer)
		*armed = false
	case !settled && !*armed:
		timer.Reset(statsTickInterval)
		*armed = true
	}
}

func stopTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func (b *Backend) notifyLoop() {
	for {
		select {
		case <-b.stopCh:
			return
		case <-b.notifyCh:
			b.mu.Lock()
			snap := b.snapshot
			fns := make([]func(player.BackendSnapshot), 0, len(b.listeners))
			for _, fn := range b.listeners {
				fns = append(fns, fn)
			}
			b.mu.Unlock()
			for _, fn := range fns {
				b.safeNotify(fn, snap)
			}
		}
	}
}

func (b *Backend) safeNotify(fn func(player.BackendSnapshot), snap player.BackendSnapshot) {
	defer func() { _ = recover() }()
	fn(snap)
}

// renderLoop is the render thread required by mpv's render API: it only ever
// calls mpv_render_* functions. Mixing property reads into this goroutine
// would let the render thread block on the core while the core waits for a
// frame to be consumed (the deadlock the render API documentation warns
// about), so telemetry lives in pollLoop instead.
func (b *Backend) renderLoop(ready chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(b.renderDoneCh)
	if err := b.initRenderContext(); err != nil {
		ready <- err
		return
	}
	defer b.freeRenderContext()
	unregister := registerMPVWakeup(b.lib.renderSetUpdateCallback, b.renderCtx, b.renderWake)
	defer unregister()
	ready <- nil

	for {
		select {
		case <-b.stopCh:
			return
		case <-b.renderWake:
			b.mu.Lock()
			w, h := b.snapshot.Width, b.snapshot.Height
			req := b.lastReq
			loadSeq, force := b.loadSeq, b.forceRender
			canRender := b.sawBusy && !b.stopped && w > 0 && h > 0
			if canRender {
				b.forceRender = false
			}
			b.mu.Unlock()
			if canRender {
				w, h = renderTargetForDisplay(w, h, req.AspectMode, req.DisplayWidth, req.DisplayHeight)
				b.renderOneFrame(w, h, loadSeq, force)
			}
		}
	}
}

// freeRenderContext runs on the render goroutine, after the last render.
func (b *Backend) freeRenderContext() {
	if b.renderCtx == 0 {
		return
	}
	b.lib.renderContextFree(b.renderCtx)
	b.renderCtx = 0
}

// pollLoop owns the event queue and metadata cache and polls playback stats
// outside the render thread.
func (b *Backend) pollLoop(ready chan<- struct{}) {
	defer close(b.doneCh)
	b.configureEvents()
	statsTimer := time.NewTimer(statsTickInterval)
	defer statsTimer.Stop()
	var eventWake chan struct{}
	if b.lib.waitEvent != nil {
		eventWake = make(chan struct{}, 1)
		unregister := registerMPVWakeup(b.lib.setWakeupCallback, b.handle, eventWake)
		defer unregister()
		// Registration does not replay wakeups for already queued events.
		signalMPV(eventWake)
	}
	close(ready)
	// An idle backend has no telemetry to report, so park the timer until a
	// command or event asks for a sample; a quiet paused player costs nothing.
	statsArmed := true
	b.updateStatsTimer(statsTimer, &statsArmed)

	for {
		select {
		case <-b.stopCh:
			return
		case <-eventWake:
			drained, more := b.drainEventsCount()
			if more {
				signalMPV(eventWake)
			}
			// Publish startup and terminal states between periodic stats
			// updates. A spurious wakeup with no event leaves a parked timer
			// parked instead of paying for a full property read.
			if drained > 0 || b.needsWakeRefresh() {
				b.pollStats()
			}
			b.updateStatsTimer(statsTimer, &statsArmed)
		case <-b.pollWake:
			b.pollStats()
			b.updateStatsTimer(statsTimer, &statsArmed)
		case <-statsTimer.C:
			statsArmed = false
			if b.drainEvents() {
				signalMPV(eventWake)
			}
			b.pollStats()
			b.updateStatsTimer(statsTimer, &statsArmed)
		}
	}
}

// nextRenderBuffer returns the buffer the render goroutine may write into.
// It never returns a buffer the UI bitmap still references.
func (b *Backend) nextRenderBuffer(w, h int) *image.RGBA {
	b.frameMu.Lock()
	defer b.frameMu.Unlock()

	if b.renderBuf != nil && b.renderBuf.Rect.Dx() == w && b.renderBuf.Rect.Dy() == h {
		return b.renderBuf
	}
	if b.freeBuf != nil {
		free := b.freeBuf
		b.freeBuf = nil
		if free.Rect.Dx() == w && free.Rect.Dy() == h {
			b.renderBuf = free
			return free
		}
	}
	b.renderBuf = image.NewRGBA(image.Rect(0, 0, w, h))
	return b.renderBuf
}

// publishFrame drops frames rendered during a load change and recycles the
// previous unread frame. Notify the window only when it needs a redraw.
func (b *Backend) publishFrame(frame *image.RGBA, loadSeq uint64) {
	b.mu.Lock()
	if b.stopped || !b.sawBusy || b.loadSeq != loadSeq {
		b.mu.Unlock()
		return
	}
	b.frameMu.Lock()
	previous := b.readyBuf
	b.readyBuf = frame
	b.readySeq++
	b.renderBuf = previous
	if previous == nil {
		b.signalFrameLocked()
	}
	b.frameMu.Unlock()
	b.mu.Unlock()
}

// rgbaPixelFormat is the sw renderer's target format. mpv only accepts a
// NUL-terminated C string; the backing array lives for the whole process, so
// no per-frame allocation or dangling pointer is involved.
var rgbaPixelFormat = []byte("rgba\x00")

type softwareRenderArgs struct {
	size   [2]int32
	stride uintptr
	params [5]mpvRenderParam
}

func (b *Backend) renderOneFrame(w, h int, loadSeq uint64, force bool) {
	renderCtx := b.renderCtx
	if renderCtx == 0 {
		return
	}
	if b.lib.renderContextUpdate(renderCtx)&mpvRenderUpdateFrame == 0 && !force {
		return
	}
	if w <= 0 || h <= 0 {
		return
	}
	frame := b.nextRenderBuffer(w, h)
	if frame == nil {
		return
	}

	// libmpv consumes these pointers during renderContextRender. Reuse the
	// argument storage and release its reference to the frame afterwards.
	args := &b.renderArgs
	args.size = [2]int32{int32(w), int32(h)}
	args.stride = uintptr(frame.Stride)
	args.params = [5]mpvRenderParam{
		{paramType: mpvRenderParamSWSize, data: unsafe.Pointer(&args.size[0])},
		{paramType: mpvRenderParamSWFormat, data: unsafe.Pointer(&rgbaPixelFormat[0])},
		{paramType: mpvRenderParamSWStride, data: unsafe.Pointer(&args.stride)},
		{paramType: mpvRenderParamSWPtr, data: unsafe.Pointer(&frame.Pix[0])},
		{paramType: mpvRenderParamInvalid},
	}
	rc := b.lib.renderContextRender(renderCtx, unsafe.Pointer(&args.params[0]))
	runtime.KeepAlive(frame)
	args.params[3].data = nil

	if rc >= 0 {
		b.publishFrame(frame, loadSeq)
		return
	}
	// On error the buffer stays b.renderBuf and is simply reused next tick.
	// Report the first failure per render context only: a persistent failure
	// would otherwise log at the 60Hz render tick.
	if !b.renderErrorLogged {
		b.renderErrorLogged = true
		log.Printf("kankan: mpv render failed (%d)", rc)
	}
}

func (b *Backend) now() time.Time {
	if b.nowFunc != nil {
		return b.nowFunc()
	}
	return time.Now()
}

func (b *Backend) getOptionalFloat(names ...string) (float64, bool) {
	for _, name := range names {
		if raw, ok := b.getProp(name); ok {
			if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && finiteFloat(v) {
				return v, true
			}
		}
	}
	return 0, false
}

func (b *Backend) getFloat(names ...string) float64 {
	v, _ := b.getOptionalFloat(names...)
	return v
}

func (b *Backend) getOptionalInt(name string) (int, bool) {
	const intLimit = 1 << (strconv.IntSize - 1)
	raw, ok := b.getProp(name)
	if !ok {
		return 0, false
	}
	trimmed := strings.TrimSpace(raw)
	if v, err := strconv.Atoi(trimmed); err == nil {
		return v, true
	}
	if v, err := strconv.ParseFloat(trimmed, 64); err == nil && finiteFloat(v) {
		v = math.Trunc(v)
		if v >= -intLimit && v < intLimit {
			return int(v), true
		}
	}
	return 0, false
}

func (b *Backend) getInt(names ...string) int {
	for _, name := range names {
		if v, ok := b.getOptionalInt(name); ok {
			return v
		}
	}
	return 0
}

func (b *Backend) getStringProp(names ...string) string {
	for _, name := range names {
		if raw, ok := b.getProp(name); ok && raw != "" {
			return raw
		}
	}
	return ""
}

func (b *Backend) getBool(name string) bool {
	value, _ := b.getOptionalBool(name)
	return value
}

func (b *Backend) getOptionalBool(name string) (value, known bool) {
	if raw, ok := b.getProp(name); ok {
		switch strings.TrimSpace(raw) {
		case "yes", "true", "1":
			return true, true
		case "no", "false", "0":
			return false, true
		}
	}
	return false, false
}

func hasPlaylistSiblingEntries(entries []playlistEntryRange) bool {
	return len(entries) > 1 || (len(entries) == 1 && entries[0].count > 1)
}

// ownedPlaylistSiblingsLocked reports whether this load may still reach more
// than one playlist entry. A sole tracked entry whose END_FILE already arrived
// is still owned: the awaited sibling may have been loaded or replaced, and a
// busy event queue can hide its outcome. Callers must hold b.mu.
func (b *Backend) ownedPlaylistSiblingsLocked() bool {
	return hasPlaylistSiblingEntries(b.activePlaylistEntries) ||
		(b.awaitingPlaylistSibling && len(b.activePlaylistEntries) > 0)
}

func (b *Backend) pollStats() {
	const (
		maxFailureReconcilePasses = 8
		maxFailureDrainBatches    = 16
	)
	reconcilePass := 0
	for {
		b.apiMu.RLock()
		closed := b.closed
		b.apiMu.RUnlock()
		if closed {
			return
		}

		b.openMu.Lock()
		b.mu.Lock()
		if !b.loadSubmitted || b.stopped {
			b.mu.Unlock()
			b.openMu.Unlock()
			return
		}
		if b.trackSelectionChanged {
			// Without observation, a selection must bypass the fallback
			// deadline because the stats timer can stay parked while paused.
			b.metadata.dirty |= b.metadata.unobserved & trackMetadata
			b.trackSelectionChanged = false
		}
		if b.videoTransformChanged {
			b.metadata.dirty |= staticMetadata
			b.videoTransformChanged = false
		}
		loadSeq := b.loadSeq
		everStarted := b.everStarted
		sawBusy := b.sawBusy
		lastErr := b.lastError
		awaitingBeforePoll := b.awaitingPlaylistSibling
		req := b.lastReq
		rotState := b.rotation
		swTonemapUnsupported := b.swTonemapUnsupported
		tonemapGen := b.swTonemapResetGen
		mayReadEOF := b.playlistTrackingIncomplete() || !hasPlaylistSiblingEntries(b.activePlaylistEntries)
		b.mu.Unlock()
		b.openMu.Unlock()

		// loadfile replace removes the previous entry immediately, even while its
		// properties still describe the old file. A playing entry in the new
		// playlist confirms the new file has reached mpv's load path.
		if !sawBusy && lastErr == "" {
			pos, err := strconv.Atoi(b.getStringProp("playlist-playing-pos"))
			sawBusy = err == nil && pos >= 0
		}
		flags := playbackFlags{
			IdleActive:  b.getBool("idle-active"),
			CoreIdle:    true,
			SawBusy:     sawBusy,
			EverStarted: everStarted,
			LoadTimeout: loadTimeoutDuration(req.TimeoutSec),
		}
		snap := player.BackendSnapshot{ActiveEngine: player.EngineMPV, HardwareDecode: req.HardwareDecode, VolumeBoostSupported: true}
		var cacheSpeed float64
		var playingID int64
		var siblingLoaded bool
		var sampledRotation bool
		var rotSample rotationSample
		var outGamma string
		var sampledOutGamma bool
		var seeking bool
		var rawPos float64
		var hasPos bool
		if sawBusy && !flags.IdleActive && lastErr == "" {
			if awaitingBeforePoll {
				playingID = b.playingPlaylistEntryID()
			}
			flags.Pause = b.getBool("pause")
			if playingID > 0 && flags.Pause {
				// FILE_LOADED may have been lost. Use fresh static metadata
				// rather than the outgoing entry's cached values.
				b.metadata.dirty |= staticMetadata
			}
			snap = b.metadata.read(loadSeq, b.now(), func() player.BackendSnapshot {
				s, sample := b.readStaticMetadataWithRotation(req, rotState.sourceRotate, rotState.filterOwnsSourceRotate)
				sampledRotation = true
				rotSample = sample
				return s
			}, func() (string, bool) { return b.getProp("track-list") })
			rawPos, hasPos = b.getOptionalFloat("time-pos", "playback-time")
			snap.PositionSec = max(0.0, rawPos)
			snap.DurationSec = max(0.0, b.getFloat("duration"))
			snap.BufferingProgress = min(100.0, max(0.0, b.getFloat("cache-buffering-state")))
			snap.FPS = max(0.0, b.getFloat("estimated-vf-fps", "container-fps"))
			snap.BitrateBps = totalBitrateBps(b.getFloat("video-bitrate"), b.getFloat("audio-bitrate"))
			snap.DroppedFrames = max(0, b.getInt("frame-drop-count", "decoder-frame-drop-count"))
			if b.getBool("demuxer-via-network") {
				cacheSpeed = b.getFloat("cache-speed")
			}
			coreIdle, coreIdleKnown := b.getOptionalBool("core-idle")
			loadedMedia := snap.Width > 0 || snap.PositionSec > 0 || snap.AudioCodec != "" || snap.AudioSampleRate > 0
			flags.CoreIdle = coreIdle || (!coreIdleKnown && !loadedMedia)
			siblingLoaded = (coreIdleKnown && !coreIdle) || (flags.Pause && loadedMedia)
			flags.PausedForCache = b.getBool("paused-for-cache")
			flags.EOF = mayReadEOF && b.getBool("eof-reached")
			flags.Width = snap.Width
			flags.EverStarted = everStarted || loadedMedia
			if rotState.swTonemap && !swTonemapUnsupported {
				seeking = b.getBool("seeking")
				outGamma, sampledOutGamma = b.getProp("video-out-params/gamma")
			}
		}
		b.openMu.Lock()
		confirmedSibling := false
		nativeSibling := false
		if b.loadSeq == loadSeq {
			// Match the playing ID on both sides of the property sample so
			// outgoing properties cannot confirm an incoming sibling.
			confirmedSibling = siblingLoaded && playingID > 0 && playingID != b.playlistSiblingAfterID &&
				playingID == b.playingPlaylistEntryID() &&
				b.ownsOrReconcilePlaylistEntryLocked(playingID)
			if flags.EOF && b.playlistTrackingIncomplete() && (!awaitingBeforePoll || confirmedSibling) {
				flags.EOF = b.reconcilePlaylistEOFLocked()
			}
			nativeSibling = flags.IdleActive && b.hasUntrackedPlaylistSiblingLocked()
		}
		b.mu.Lock()
		if b.loadSeq != loadSeq || b.stopped || !b.loadSubmitted {
			b.mu.Unlock()
			b.openMu.Unlock()
			return
		}
		if confirmedSibling && b.awaitingPlaylistSibling && b.lastError == "" {
			b.awaitingPlaylistSibling = false
			b.pendingSiblingError = ""
		}
		hasSibling := hasPlaylistSiblingEntries(b.activePlaylistEntries) || nativeSibling
		flags.AwaitingSibling = b.awaitingPlaylistSibling
		flags.HasPlaylistSibling = hasSibling
		flags.LoadElapsed = time.Since(b.loadStarted)
		// mpv can report EOF before END_FILE is drained and keep reporting it
		// during the handoff to a queued entry. Only the final file can end here
		// without END_FILE (for example, with keep-open).
		flags.EOF = flags.EOF && !flags.AwaitingSibling && !flags.HasPlaylistSibling
		if b.endedEOF && flags.IdleActive {
			if flags.EverStarted {
				flags.EOF = true
				// A stats poll can see idle before the EOF event is drained.
				if b.lastError == loadFailureMessage {
					b.lastError = ""
				}
			} else {
				flags.SawBusy = true
			}
		}
		state, failure := playbackState(flags)
		if b.lastError == "" && failure != "" && b.lib.waitEvent != nil {
			// An END_FILE (empty redirect, sibling handoff, error, or EOF) may
			// have been queued after an earlier drain and during idle-active
			// polling. Reconcile pending events after any sample that would
			// publish a poll-derived terminal failure before committing it.
			b.mu.Unlock()
			b.openMu.Unlock()
			drained, more := b.drainEventsBounded(maxFailureDrainBatches)
			b.openMu.Lock()
			nativeSibling = b.loadSeq == loadSeq && b.hasUntrackedPlaylistSiblingLocked()
			b.mu.Lock()
			if b.loadSeq != loadSeq || b.stopped || !b.loadSubmitted {
				b.mu.Unlock()
				b.openMu.Unlock()
				return
			}
			remainingSibling := b.ownedPlaylistSiblingsLocked() || nativeSibling
			if more {
				if b.lastError == "" && remainingSibling {
					// Event-drain budget exhausted without confirming all owned
					// siblings are gone; defer failure publication to the next
					// poll tick rather than publishing a false failed snapshot.
					b.mu.Unlock()
					b.openMu.Unlock()
					return
				}
				if reconcilePass < maxFailureReconcilePasses {
					b.mu.Unlock()
					b.openMu.Unlock()
					reconcilePass++
					continue
				}
			} else if drained > 0 || reconcilePass == 0 {
				if reconcilePass < maxFailureReconcilePasses {
					b.mu.Unlock()
					b.openMu.Unlock()
					reconcilePass++
					continue
				}
				if b.lastError == "" && remainingSibling {
					// Reconcile pass budget exhausted while events kept
					// arriving and an owned sibling remains; defer failure
					// publication to the next poll tick.
					b.mu.Unlock()
					b.openMu.Unlock()
					return
				}
			}
			// Queue is quiescent (or non-sibling budget exhausted): re-evaluate
			// flags against the post-drain state before committing failure.
			hasSibling = remainingSibling
			flags.AwaitingSibling = b.awaitingPlaylistSibling
			flags.HasPlaylistSibling = hasSibling
			flags.LoadElapsed = time.Since(b.loadStarted)
			flags.EOF = flags.EOF && !flags.AwaitingSibling && !flags.HasPlaylistSibling
			if b.endedEOF && flags.IdleActive {
				if flags.EverStarted {
					flags.EOF = true
					if b.lastError == loadFailureMessage {
						b.lastError = ""
					}
				} else {
					flags.SawBusy = true
				}
			}
			state, failure = playbackState(flags)
		}
		if b.lastError == "" && failure != "" && flags.IdleActive && hasSibling && !b.awaitingPlaylistSibling && flags.EverStarted {
			// An already-started entry went idle while another owned sibling
			// remains and before END_FILE reached the queue. Start a bounded
			// sibling-startup window instead of publishing a false failure.
			b.awaitingPlaylistSibling = true
			b.loadStarted = time.Now()
			flags.AwaitingSibling = true
			flags.LoadElapsed = 0
			state, failure = playbackState(flags)
		}
		sawBusyBeforePoll := b.sawBusy
		b.sawBusy = flags.SawBusy
		b.everStarted = flags.EverStarted
		now := b.now()
		dtSec := 0.0
		if !b.lastStatsAt.IsZero() {
			dtSec = now.Sub(b.lastStatsAt).Seconds()
		}
		b.lastStatsAt = now
		snap.BytesRead = b.bytes.observe(cacheSpeed, dtSec)
		if b.lastError != "" {
			state = "failed"
		} else if failure != "" {
			b.lastError = failure
		}
		snap.State = state
		snap.Error = b.lastError
		var applyRotateNo bool
		var applyVF bool
		var probeTonemap bool
		var staleRotationSample bool
		var nextVF string
		if sampledRotation {
			applyRotateNo, applyVF, staleRotationSample, nextVF = b.rotation.reconcilePoll(b.lastReq, rotState.vfGen, rotSample)
			snap.Width, snap.Height = preserveStaleDisplaySize(b.snapshot.Width, b.snapshot.Height, snap.Width, snap.Height, staleRotationSample)
			if applyVF || staleRotationSample {
				b.metadata.dirty |= staticMetadata
			}
			if applyVF {
				b.forceRender = true
			}
		}
		if state != "failed" && !b.swTonemapUnsupported && !b.rotation.swTonemap && needsSWHDRTonemap(snap.DynamicRange, b.lastReq.LowMemoryProfile) {
			b.rotation.swTonemap = true
			b.resetSWTonemapMonitorLocked()
			b.rotation.vfGen++
			nextVF = b.rotation.effectiveFilterChain(b.lastReq)
			applyVF = true
			probeTonemap = true
			b.metadata.dirty |= staticMetadata
			b.forceRender = true
		} else if b.rotation.swTonemap && snap.DynamicRange == string(player.DynamicRangeSDR) {
			// Mid-stream HDR -> SDR transition: remove SW tone-mapping so SDR
			// frames are not crushed through linear/PQ conversion.
			b.rotation.swTonemap = false
			b.resetSWTonemapMonitorLocked()
			b.rotation.vfGen++
			nextVF = b.rotation.effectiveFilterChain(b.lastReq)
			applyVF = true
			b.metadata.dirty |= staticMetadata
			b.forceRender = true
		} else if b.rotation.swTonemap && !b.swTonemapUnsupported {
			activelyPresenting := state == "playing" && !flags.Pause && !flags.CoreIdle && !flags.PausedForCache && !flags.EOF && !seeking
			if !activelyPresenting {
				b.swTonemapMon.reset()
			} else if sampledOutGamma && b.swTonemapResetGen == tonemapGen && b.swTonemapMon.observe(now, true, outGamma, rawPos, hasPos) {
				// libmpv accepted vf synchronously (rc >= 0) but dropped or
				// bypassed the lavfi graph asynchronously (e.g. FFmpeg lacks
				// zscale), leaving raw PQ/HLG on the video output past the
				// filter startup/flush grace window.
				b.swTonemapUnsupported = true
				b.resetSWTonemapMonitorLocked()
				b.rotation.swTonemap = false
				b.rotation.vfGen++
				nextVF = b.rotation.effectiveFilterChain(b.lastReq)
				applyVF = true
				b.metadata.dirty |= staticMetadata
				b.forceRender = true
			}
		}
		renderReady := flags.SawBusy && snap.Width > 0 && snap.Height > 0 &&
			(!sawBusyBeforePoll || b.snapshot.Width != snap.Width || b.snapshot.Height != snap.Height)
		if renderReady {
			b.forceRender = true
		}
		b.snapshot = snap
		b.mu.Unlock()
		if applyVF {
			if probeTonemap {
				if !b.applyVideoFilterPropsProbeTonemapLocked(applyRotateNo, nextVF) {
					b.mu.Lock()
					b.swTonemapUnsupported = true
					b.resetSWTonemapMonitorLocked()
					b.rotation.swTonemap = false
					b.rotation.vfGen++
					fallbackVF := b.rotation.effectiveFilterChain(b.lastReq)
					b.mu.Unlock()
					b.setProp("vf", fallbackVF)
				}
			} else {
				b.applyVideoFilterPropsLocked(applyRotateNo, false, "", nextVF)
			}
		}
		b.openMu.Unlock()
		// The initial frame callback may have arrived before its size was known.
		if renderReady || applyVF {
			signalMPV(b.renderWake)
		}
		if applyVF || staleRotationSample {
			b.wakePoll()
		}

		b.emitSnapshot()
		return
	}
}

func (b *Backend) readStaticMetadataWithRotation(req player.BackendOpenRequest, knownSourceRotate int, filterOwnsRotate bool) (snap player.BackendSnapshot, sample rotationSample) {
	outDW, outDH := b.getInt("video-out-params/dw"), b.getInt("video-out-params/dh")
	outW, outH := b.getInt("video-out-params/w"), b.getInt("video-out-params/h")
	rawOutRotate := b.getInt("video-out-params/rotate")
	paramsDW, paramsDH := b.getInt("video-params/dw"), b.getInt("video-params/dh")
	paramsW, paramsH := b.getInt("video-params/w"), b.getInt("video-params/h")
	rawParamsRotate, hasParamsRotate := b.getOptionalInt("video-params/rotate")
	rawDecRotate, hasDecRotate := b.getOptionalInt("video-dec-params/rotate")

	sample = rotationSample{
		decRotate:          normalizeRotationDeg(rawDecRotate),
		hasDecRotate:       hasDecRotate,
		paramsRotate:       normalizeRotationDeg(rawParamsRotate),
		hasParamsRotate:    hasParamsRotate,
		unappliedOutRotate: normalizeRotationDeg(rawOutRotate),
	}

	fallbackContainerRotate := rawDecRotate
	if !hasDecRotate && filterOwnsRotate {
		fallbackContainerRotate = knownSourceRotate
	}

	// Pair post-filter or pre-filter dimensions with the matching residual
	// rotation so container-rotated streams always size their bitmap upright
	// without double-swapping when mpv already rotated in its filter graph.
	videoW, videoH := resolveFrameDisplaySize(
		outDW, outDH, outW, outH, rawOutRotate,
		paramsDW, paramsDH, paramsW, paramsH, rawParamsRotate,
		b.getInt("width"), b.getInt("height"), fallbackContainerRotate,
		req.VideoTransform,
	)
	snap = player.BackendSnapshot{
		ActiveEngine:    player.EngineMPV,
		Width:           videoW,
		Height:          videoH,
		VideoCodec:      b.getStringProp("video-codec"),
		AudioCodec:      b.getStringProp("audio-codec-name", "audio-codec"),
		AudioChannels:   max(0, b.getInt("audio-params/channel-count")),
		AudioSampleRate: max(0, b.getInt("audio-params/samplerate")),
		AudioLayout:     b.getStringProp("audio-params/hr-channels", "audio-channels"),
		HardwareDecode:  req.HardwareDecode,
		// metadata.read reuses this snapshot as the poll's base; keep the
		// engine capability on it so the UI's 200% volume slider stays enabled.
		VolumeBoostSupported: true,
	}
	if hwdec := b.getStringProp("hwdec-current"); hwdec != "" {
		snap.HardwareDecode = hwdec != "no"
	}
	if videoW > 0 && videoH > 0 {
		snap.DynamicRange = string(dynamicRangeKind(
			b.getStringProp("video-params/gamma"),
			b.getStringProp("video-params/primaries"),
			snap.VideoCodec,
			b.getStringProp("video-params/pixelformat"),
		))
	}

	return snap, sample
}

// CaptureScreenshot implements player.ScreenshotCapable using libmpv's
// screenshot-to-file command ("subtitles" mode with fallback to "video").
func (b *Backend) CaptureScreenshot(ctx context.Context, outputPath string) error {
	if b == nil {
		return errors.ErrUnsupported
	}
	b.apiMu.RLock()
	closed := b.closed || b.handle == 0
	if closed {
		b.apiMu.RUnlock()
		return errors.New("mpv backend closed")
	}
	b.mu.Lock()
	stopped := b.stopped
	b.mu.Unlock()
	if stopped {
		b.apiMu.RUnlock()
		return errors.New("mpv backend stopped")
	}
	b.screenshotWG.Add(1)
	b.apiMu.RUnlock()
	return captureMPVScreenshot(ctx, outputPath, b.command, b.screenshotWG.Done)
}
