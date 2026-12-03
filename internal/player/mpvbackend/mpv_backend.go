//go:build linux || windows

package mpvbackend

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"math"
	"runtime"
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
	apiMu  sync.RWMutex
	closed bool

	// openMu serializes Open with controls and event handling. Events stay
	// queued until Open has looked up the new playlist entry ID. When nested,
	// acquire openMu before apiMu or mu, and apiMu before mu.
	openMu                    sync.Mutex
	activePlaylistEntries     []playlistEntryRange
	maxPlaylistEntryID        int64 // upper bound for this load, including retired entries
	awaitingCurrentFileLoaded bool  // START_FILE matched this load; guarded by openMu
	playlistEventsLost        bool  // queue overflow made entry retirement unreliable for this load
	loadFileWithEntryID       func(handle uintptr, url string) (id int64, rc int32)

	mu                      sync.Mutex
	snapshot                player.BackendSnapshot
	listeners               map[uint64]func(player.BackendSnapshot)
	nextSubID               uint64
	lastReq                 player.BackendOpenRequest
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
	stopOnce     sync.Once
}

var _ player.PlaybackBackend = (*Backend)(nil)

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
	n := cString(name)
	v := cString(value)
	b.withHandle(func(handle uintptr) {
		if rc := b.lib.setPropertyString(handle, &n[0], &v[0]); rc < 0 {
			b.notePropFailure(name, rc)
		}
	})
	runtime.KeepAlive(n)
	runtime.KeepAlive(v)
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
	b.maxPlaylistEntryID = 0
	b.awaitingCurrentFileLoaded = false
	b.playlistEventsLost = false
	b.mu.Lock()
	b.lastReq = req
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
	return nil
}

type playlistEntry struct {
	ID      int64
	Playing bool
}

func (b *Backend) visitPlaylist(visit func(playlistEntry)) bool {
	if b.lib.getProperty != nil {
		return b.visitPlaylistNode(visit)
	}
	// Legacy test libraries may expose only string properties.
	var entries []struct {
		ID      json.RawMessage `json:"id"`
		Playing bool            `json:"playing"`
	}
	raw, ok := b.getProp("playlist")
	if !ok || json.Unmarshal([]byte(raw), &entries) != nil || entries == nil {
		return false
	}
	for _, entry := range entries {
		if id, err := strconv.ParseInt(string(entry.ID), 10, 64); err == nil {
			visit(playlistEntry{ID: id, Playing: entry.Playing})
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

// reconcilePlaylistEOFLocked uses one ordered snapshot of the native playlist
// after an overflow. mpv keeps previous entries in that list. At keep-open
// EOF only the playing entry and entries after it can still affect this load.
// The overflow may also have dropped a redirect/insert event, so the tracked
// IDs can lag behind the playlist. loadfile replace removed every earlier
// entry before Open returned, so the playing entry and its successors belong
// to this load even when their IDs were never tracked; adopt them before
// gating final EOF on the remaining siblings.
// openMu must be held so a concurrent Open cannot replace the playlist.
func (b *Backend) reconcilePlaylistEOFLocked() bool {
	var snapshot []playlistEntry
	ok := b.visitPlaylist(func(entry playlistEntry) {
		snapshot = append(snapshot, entry)
	})
	eof := b.getBool("eof-reached")
	if !ok || !eof {
		return eof
	}
	playing := -1
	for i, entry := range snapshot {
		if entry.Playing {
			playing = i
			break
		}
	}
	if playing < 0 {
		return eof
	}
	remaining := make([]playlistEntryRange, 0, len(snapshot)-playing)
	for _, entry := range snapshot[playing:] {
		if entry.ID > 0 {
			remaining = append(remaining, playlistEntryRange{first: entry.ID, count: 1})
		}
	}
	if len(remaining) == 0 {
		return eof
	}
	b.activePlaylistEntries = remaining
	b.mergePlaylistEntryRangesLocked()
	b.playlistEventsLost = hasPlaylistSiblingEntries(b.activePlaylistEntries)
	b.mu.Lock()
	b.awaitingPlaylistSibling = false
	b.pendingSiblingError = ""
	b.mu.Unlock()
	return true
}

// reconcilePlaylistEntryLocked checks an untracked START_FILE or END_FILE
// entry ID against the current load's native playlist after an event-queue
// overflow. Because loadfile replace removes prior entries before Open returns,
// a redirected entry from this load appears in the native playlist while a
// stale event from an earlier load does not. Adopting entryID and its
// successors lets matching FILE_LOADED or END_FILE events update load state
// while still rejecting stale events. openMu must be held.
func (b *Backend) reconcilePlaylistEntryLocked(entryID int64) bool {
	if entryID <= 0 {
		return false
	}
	var snapshot []playlistEntry
	if !b.visitPlaylist(func(entry playlistEntry) {
		snapshot = append(snapshot, entry)
	}) {
		return false
	}
	found := -1
	for i, entry := range snapshot {
		if entry.ID == entryID {
			found = i
			break
		}
	}
	if found < 0 {
		return false
	}
	remaining := make([]playlistEntryRange, 0, len(snapshot)-found)
	for _, entry := range snapshot[found:] {
		if entry.ID > 0 {
			remaining = append(remaining, playlistEntryRange{first: entry.ID, count: 1})
		}
	}
	if len(remaining) == 0 {
		return false
	}
	b.activePlaylistEntries = remaining
	b.mergePlaylistEntryRangesLocked()
	return true
}

func (b *Backend) Play() {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.setProp("pause", "no")
}

func (b *Backend) Pause() {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.setProp("pause", "yes")
}

func (b *Backend) Stop() {
	b.openMu.Lock()
	defer b.openMu.Unlock()

	b.activePlaylistEntries = b.activePlaylistEntries[:0]
	b.maxPlaylistEntryID = 0
	b.awaitingCurrentFileLoaded = false
	b.playlistEventsLost = false
	b.mu.Lock()
	b.stopped = true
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
		b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{first: b.endedPlaylistEntryID, count: 1})
		b.endedPlaylistEntryID = 0
	}
	b.endedEOF = false
	b.mu.Unlock()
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

// SetDisplaySize updates the tile dimensions used for Fill mode. Zero or
// negative dimensions restore the source-aspect fallback.
func (b *Backend) SetDisplaySize(width, height int) {
	b.mu.Lock()
	if b.lastReq.DisplayWidth == width && b.lastReq.DisplayHeight == height {
		b.mu.Unlock()
		return
	}
	b.lastReq.DisplayWidth, b.lastReq.DisplayHeight = width, height
	fill := b.lastReq.AspectMode == 2
	if fill {
		b.forceRender = true
	}
	b.mu.Unlock()
	if fill {
		signalMPV(b.renderWake)
	}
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
}

func (b *Backend) SelectAudioTrack(trackID int) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.setProp("aid", trackSelectorValue(trackID))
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
}

func (b *Backend) SetQualityEnhance(enabled bool) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.QualityEnhance = enabled
	b.lastReq = req
	b.mu.Unlock()

	// Rebuild the whole chain: the double-rate deinterlace filter, when
	// active, must survive a runtime quality toggle.
	b.setProp("vf", videoFilterChain(req))
}

func (b *Backend) SetFrameInterp(enabled bool) {
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.FrameInterp = enabled
	b.lastReq = req
	b.mu.Unlock()

	b.setProp("interpolation", yesNo(enabled))
	if enabled {
		b.setProp("tscale", "oversample")
	}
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
	b.forceRender = true
	b.mu.Unlock()

	b.setProp("video-rotate", videoRotateValue(t))
	b.setProp("video-zoom", videoZoomValue(t))
	b.setProp("vf", videoFilterChain(req))
	signalMPV(b.renderWake)
}

// SetVideoColor applies the equalizer live through mpv's own properties.
func (b *Backend) SetVideoColor(c player.VideoColor) {
	c = player.ClampVideoColor(c)
	b.openMu.Lock()
	defer b.openMu.Unlock()
	b.mu.Lock()
	req := b.lastReq
	req.VideoColor = c
	b.lastReq = req
	b.forceRender = true
	b.mu.Unlock()

	b.setProp("brightness", strconv.Itoa(c.Brightness))
	b.setProp("contrast", strconv.Itoa(c.Contrast))
	b.setProp("saturation", strconv.Itoa(c.Saturation))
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
}

// validABLoop reports whether a pair really arms a loop.
func validABLoop(aSec, bSec float64) bool {
	return aSec >= 0 && bSec > aSec && !math.IsNaN(aSec) && !math.IsNaN(bSec) &&
		!math.IsInf(aSec, 0) && !math.IsInf(bSec, 0)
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
		b.mu.Unlock()
		b.apiMu.Unlock()
		b.openMu.Unlock()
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

func (b *Backend) emitSnapshot() {
	b.mu.Lock()
	hasListeners := len(b.listeners) > 0
	b.mu.Unlock()
	if !hasListeners {
		return
	}
	// The notification goroutine reads the latest snapshot once it wakes.
	select {
	case b.notifyCh <- struct{}{}:
	default:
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
	statsTick := time.NewTicker(statsTickInterval)
	defer statsTick.Stop()
	var eventWake chan struct{}
	if b.lib.waitEvent != nil {
		eventWake = make(chan struct{}, 1)
		unregister := registerMPVWakeup(b.lib.setWakeupCallback, b.handle, eventWake)
		defer unregister()
		// Registration does not replay wakeups for already queued events.
		signalMPV(eventWake)
	}
	close(ready)

	for {
		select {
		case <-b.stopCh:
			return
		case <-eventWake:
			if b.drainEvents() {
				signalMPV(eventWake)
			}
			// Publish startup and terminal states between periodic stats updates.
			b.mu.Lock()
			refresh := b.loadSubmitted && (!b.everStarted || b.lastError != b.snapshot.Error ||
				(b.endedEOF && b.snapshot.State != "ended"))
			b.mu.Unlock()
			if refresh {
				b.pollStats()
			}
		case <-statsTick.C:
			if b.drainEvents() {
				signalMPV(eventWake)
			}
			b.pollStats()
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

func (b *Backend) getFloat(names ...string) float64 {
	for _, name := range names {
		if raw, ok := b.getProp(name); ok {
			if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && finiteFloat(v) {
				return v
			}
		}
	}
	return 0
}

func (b *Backend) getInt(names ...string) int {
	const intLimit = 1 << (strconv.IntSize - 1)
	for _, name := range names {
		if raw, ok := b.getProp(name); ok {
			trimmed := strings.TrimSpace(raw)
			if v, err := strconv.Atoi(trimmed); err == nil {
				return v
			}
			if v, err := strconv.ParseFloat(trimmed, 64); err == nil && finiteFloat(v) {
				v = math.Trunc(v)
				if v >= -intLimit && v < intLimit {
					return int(v)
				}
			}
		}
	}
	return 0
}

// finiteFloat rejects the readings strconv.ParseFloat happily accepts but mpv
// numbers cannot mean: NaN and the infinities. A NaN position latched into a
// stall tracker poisons every later comparison (all of them are false), which
// turns the >12 s live-stall watchdog into an endless reconnect loop, and NaN
// frame dimensions or bitrates would show up in the HUD.
func finiteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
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
	raw, ok := b.getProp(name)
	if !ok {
		return false
	}
	switch strings.TrimSpace(raw) {
	case "yes", "true", "1":
		return true
	default:
		return false
	}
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
		loadSeq := b.loadSeq
		everStarted := b.everStarted
		sawBusy := b.sawBusy
		lastErr := b.lastError
		req := b.lastReq
		mayReadEOF := b.playlistEventsLost || !hasPlaylistSiblingEntries(b.activePlaylistEntries)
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
			LoadTimeout: time.Duration(req.TimeoutSec) * time.Second,
		}
		snap := player.BackendSnapshot{ActiveEngine: player.EngineMPV, HardwareDecode: req.HardwareDecode, VolumeBoostSupported: true}
		var cacheSpeed float64
		if sawBusy && !flags.IdleActive && lastErr == "" {
			snap = b.metadata.read(loadSeq, time.Now(), func() player.BackendSnapshot { return b.readStaticMetadata(req.HardwareDecode) }, func() (string, bool) { return b.getProp("track-list") })
			snap.PositionSec = b.getFloat("time-pos", "playback-time")
			snap.DurationSec = b.getFloat("duration")
			snap.BufferingProgress = b.getFloat("cache-buffering-state")
			snap.FPS = b.getFloat("estimated-vf-fps", "container-fps")
			snap.BitrateBps = totalBitrateBps(b.getFloat("video-bitrate"), b.getFloat("audio-bitrate"))
			snap.DroppedFrames = b.getInt("frame-drop-count", "decoder-frame-drop-count")
			if b.getBool("demuxer-via-network") {
				cacheSpeed = b.getFloat("cache-speed")
			}
			flags.CoreIdle = b.getBool("core-idle")
			flags.PausedForCache = b.getBool("paused-for-cache")
			flags.Pause = b.getBool("pause")
			flags.EOF = mayReadEOF && b.getBool("eof-reached")
			flags.Width = snap.Width
			flags.EverStarted = everStarted || snap.Width > 0 || snap.PositionSec > 0 ||
				snap.AudioCodec != "" || snap.AudioSampleRate > 0
		}
		b.openMu.Lock()
		if b.loadSeq == loadSeq && b.playlistEventsLost && flags.EOF {
			flags.EOF = b.reconcilePlaylistEOFLocked()
		}
		b.mu.Lock()
		if b.loadSeq != loadSeq || b.stopped || !b.loadSubmitted {
			b.mu.Unlock()
			b.openMu.Unlock()
			return
		}
		hasSibling := hasPlaylistSiblingEntries(b.activePlaylistEntries)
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
			b.mu.Lock()
			if b.loadSeq != loadSeq || b.stopped || !b.loadSubmitted {
				b.mu.Unlock()
				b.openMu.Unlock()
				return
			}
			remainingSibling := b.ownedPlaylistSiblingsLocked()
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
		now := time.Now()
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
		renderReady := flags.SawBusy && snap.Width > 0 && snap.Height > 0 &&
			(!sawBusyBeforePoll || b.snapshot.Width != snap.Width || b.snapshot.Height != snap.Height)
		if renderReady {
			b.forceRender = true
		}
		b.snapshot = snap
		b.mu.Unlock()
		b.openMu.Unlock()
		// The initial frame callback may have arrived before its size was known.
		if renderReady {
			signalMPV(b.renderWake)
		}

		b.emitSnapshot()
		return
	}
}

func (b *Backend) readStaticMetadata(hardwareDecode bool) player.BackendSnapshot {
	// The display size (dw/dh) already includes the pixel aspect ratio, so an
	// anamorphic 720x576 PAR 64:45 SD stream reports 1024x576; a quarter-turn
	// rotation is applied as an axis swap so the rendered bitmap is upright.
	videoW, videoH := frameDisplaySize(
		b.getInt("video-params/dw"), b.getInt("video-params/dh"),
		b.getInt("video-params/w"), b.getInt("video-params/h"),
		b.getInt("width"), b.getInt("height"),
		b.getInt("video-params/rotate"),
	)
	snap := player.BackendSnapshot{
		ActiveEngine:    player.EngineMPV,
		Width:           videoW,
		Height:          videoH,
		VideoCodec:      b.getStringProp("video-codec"),
		AudioCodec:      b.getStringProp("audio-codec-name", "audio-codec"),
		AudioChannels:   b.getInt("audio-params/channel-count"),
		AudioSampleRate: b.getInt("audio-params/samplerate"),
		AudioLayout:     b.getStringProp("audio-params/hr-channels", "audio-channels"),
		HardwareDecode:  hardwareDecode,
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

	return snap
}
