//go:build linux || windows

package mpvbackend

import (
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/egoist/mygo/ui"

	"kankan/internal/player"
)

const (
	renderTickInterval = 16 * time.Millisecond
	statsTickInterval  = 250 * time.Millisecond
	eventTickInterval  = 100 * time.Millisecond
)

// Backend implements player.PlaybackBackend on Linux and Windows using an
// in-process libmpv instance (hardware decode copy-back via hwdec=auto-copy)
// and renders RGBA frames into a MyGo ui.Bitmap through mpv's software render
// API, so all Go-drawn HUD, subtitles and drawers float on top.
type Backend struct {
	lib    *mpvLib
	handle uintptr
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

	// openMu serializes option application + loadfile so two quick channel
	// switches cannot interleave their property plans.
	openMu sync.Mutex

	mu          sync.Mutex
	snapshot    player.BackendSnapshot
	listeners   map[uint64]func(player.BackendSnapshot)
	nextSubID   uint64
	lastReq     player.BackendOpenRequest
	lastError   string
	loadStarted time.Time
	everStarted bool
	stopped     bool
	bytes       byteEstimator
	// lastStatsAt is the previous stats poll's timestamp, used to integrate
	// cache-speed over the real interval on live streams.
	lastStatsAt time.Time
	// pendingLogError is the last error-level mpv log message. mpv may deliver
	// LOG_MESSAGE and END_FILE in different 100ms polls, so the text has to
	// survive the tick boundary until END_FILE can attach it. It is reset on
	// Open/Stop so one stream's error never labels the next one.
	pendingLogError string
	// propFailures records the property names whose set failure was already
	// logged, so a property mpv rejects on every tick logs once.
	propFailures map[string]bool
	// renderErrorLogged is set by the render goroutine after the first
	// mpv_render_context_render failure for the current render context; the
	// goroutine resets it when a new context is created.
	renderErrorLogged bool

	// Frame handoff. The render goroutine owns renderBuf exclusively; readyBuf
	// is the newest completed frame; shownBuf is the buffer the ui.Bitmap
	// references (UI thread only). No buffer is ever written while another
	// goroutine may read it, which keeps the UI's pixel upload race-free.
	frameMu   sync.Mutex
	renderBuf *image.RGBA
	readyBuf  *image.RGBA
	shownBuf  *image.RGBA
	freeBuf   *image.RGBA
	readySeq  uint64
	shownSeq  uint64
	bitmap    *ui.Bitmap

	stopCh       chan struct{}
	renderDoneCh chan struct{}
	doneCh       chan struct{}
	notifyCh     chan player.BackendSnapshot
	stopOnce     sync.Once
}

var _ player.PlaybackBackend = (*Backend)(nil)

// Available reports whether libmpv is installed and loadable on this host.
func Available() bool {
	lib, err := loadMPV()
	return err == nil && lib != nil
}

// New initializes a new in-process libmpv playback backend.
func New() (*Backend, error) {
	lib, err := loadMPV()
	if err != nil {
		return nil, err
	}
	handle := lib.create()
	if handle == 0 {
		return nil, errors.New("mpv_create failed")
	}

	b := &Backend{
		lib:          lib,
		handle:       handle,
		listeners:    make(map[uint64]func(player.BackendSnapshot)),
		snapshot:     player.BackendSnapshot{State: "idle", ActiveEngine: player.EngineMPV},
		stopCh:       make(chan struct{}),
		renderDoneCh: make(chan struct{}),
		doneCh:       make(chan struct{}),
		notifyCh:     make(chan player.BackendSnapshot, 1),
	}

	for _, opt := range baseOptions() {
		b.setOption(opt.Name, opt.Value)
	}
	if rc := lib.initialize(handle); rc < 0 {
		lib.terminateDestroy(handle)
		return nil, fmt.Errorf("mpv_initialize failed (%d)", rc)
	}

	b.configureEvents()

	// The render context is created, used and freed on the render goroutine,
	// which is the only thread that may run mpv_render_* calls. New waits for
	// the context so a failure is reported here rather than as a silent black
	// frame later.
	renderReady := make(chan error, 1)
	go b.renderLoop(renderReady)
	if err := <-renderReady; err != nil {
		<-b.renderDoneCh
		lib.terminateDestroy(handle)
		return nil, err
	}
	go b.pollLoop()
	go b.notifyLoop()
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
// forever. Real mpv property values are far below this.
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

	b.openMu.Lock()
	defer b.openMu.Unlock()

	b.apiMu.RLock()
	closed := b.closed || b.handle == 0
	b.apiMu.RUnlock()
	if closed {
		return errors.New("mpv backend closed")
	}

	b.mu.Lock()
	b.lastReq = req
	b.lastError = ""
	b.pendingLogError = ""
	b.loadStarted = time.Now()
	b.lastStatsAt = time.Time{}
	b.everStarted = false
	b.stopped = false
	b.bytes.reset()
	b.snapshot = player.BackendSnapshot{
		State:          "loading",
		ActiveEngine:   player.EngineMPV,
		HardwareDecode: req.HardwareDecode,
	}
	b.mu.Unlock()

	for _, opt := range mediaOptions(req) {
		b.setProp(opt.Name, opt.Value)
	}

	if rc := b.command("loadfile", req.URL, "replace"); rc < 0 {
		return fmt.Errorf("mpv loadfile failed (%d)", rc)
	}
	b.emitSnapshot()
	return nil
}

func (b *Backend) Play()  { b.setProp("pause", "no") }
func (b *Backend) Pause() { b.setProp("pause", "yes") }

func (b *Backend) Stop() {
	b.openMu.Lock()
	defer b.openMu.Unlock()

	b.mu.Lock()
	b.stopped = true
	b.everStarted = false
	b.lastError = ""
	b.pendingLogError = ""
	b.lastStatsAt = time.Time{}
	b.bytes.reset()
	b.mu.Unlock()

	b.command("stop")

	b.mu.Lock()
	b.snapshot = player.BackendSnapshot{State: "idle", ActiveEngine: player.EngineMPV}
	b.mu.Unlock()
	b.emitSnapshot()
}

func (b *Backend) Seek(posSec float64) {
	seconds, ok := seekSeconds(posSec)
	if !ok {
		return
	}
	b.command("seek", strconv.FormatFloat(seconds, 'f', 3, 64), "absolute")
}

func (b *Backend) SetVolume(v float64) {
	b.setProp("volume", strconv.FormatFloat(volumePercent(v), 'f', 1, 64))
}

func (b *Backend) SetMuted(m bool) {
	b.setProp("mute", yesNo(m))
}

func (b *Backend) SetRate(r float64) {
	b.setProp("speed", strconv.FormatFloat(rateValue(r), 'f', 3, 64))
}

func (b *Backend) SetAspectMode(mode int) {
	b.mu.Lock()
	req := b.lastReq
	req.AspectMode = mode
	b.lastReq = req
	b.mu.Unlock()

	plan := planAspect(mode)
	b.setProp("video-aspect-override", plan.Override)
	b.setProp("panscan", secondsValue(plan.Panscan))
}

func (b *Backend) SetAudioDelayMs(ms int) {
	b.mu.Lock()
	req := b.lastReq
	req.AudioDelayMs = ms
	b.lastReq = req
	b.mu.Unlock()

	b.setProp("audio-delay", secondsValue(audioDelaySeconds(ms)))
}

func (b *Backend) SelectAudioTrack(trackID int) {
	b.setProp("aid", trackSelectorValue(trackID))
}

func (b *Backend) SelectSubtitleTrack(trackID int) {
	b.setProp("sid", trackSelectorValue(trackID))
}

func (b *Backend) SetQualityEnhance(enabled bool) {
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
		// Update no longer references the buffer that was shown before.
		if b.shownBuf != nil && b.freeBuf == nil {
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

		b.apiMu.Lock()
		b.closed = true
		handle := b.handle
		b.mu.Lock()
		b.listeners = nil
		b.mu.Unlock()
		b.apiMu.Unlock()

		if handle != 0 {
			b.lib.wakeup(handle)
		}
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
		b.apiMu.Unlock()
	})
	return nil
}

func (b *Backend) emitSnapshot() {
	b.mu.Lock()
	snap := b.snapshot
	hasListeners := len(b.listeners) > 0
	b.mu.Unlock()
	if !hasListeners {
		return
	}
	// Coalesce: a slow listener sees the newest state, never a backlog.
	select {
	case b.notifyCh <- snap:
	default:
		select {
		case <-b.notifyCh:
		default:
		}
		select {
		case b.notifyCh <- snap:
		default:
		}
	}
}

func (b *Backend) notifyLoop() {
	for {
		select {
		case <-b.stopCh:
			return
		case snap := <-b.notifyCh:
			b.mu.Lock()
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
	defer close(b.renderDoneCh)
	if err := b.initRenderContext(); err != nil {
		ready <- err
		return
	}
	ready <- nil

	ticker := time.NewTicker(renderTickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-b.stopCh:
			b.freeRenderContext()
			return
		case <-ticker.C:
			b.mu.Lock()
			w, h := b.snapshot.Width, b.snapshot.Height
			aspectMode := b.lastReq.AspectMode
			b.mu.Unlock()
			if w > 0 && h > 0 {
				b.renderOneFrame(w, h, aspectMode)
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

// pollLoop owns every client API call that can block (property reads and the
// event queue) on its own goroutine, never the render thread.
func (b *Backend) pollLoop() {
	defer close(b.doneCh)
	statsTick := time.NewTicker(statsTickInterval)
	defer statsTick.Stop()
	eventTick := time.NewTicker(eventTickInterval)
	defer eventTick.Stop()

	for {
		select {
		case <-b.stopCh:
			return
		case <-eventTick.C:
			b.drainEvents()
		case <-statsTick.C:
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
	if b.renderBuf != nil {
		if b.freeBuf == nil {
			b.freeBuf = b.renderBuf
		}
		b.renderBuf = nil
	}
	if b.freeBuf != nil && b.freeBuf.Rect.Dx() == w && b.freeBuf.Rect.Dy() == h {
		b.renderBuf = b.freeBuf
		b.freeBuf = nil
	} else {
		b.renderBuf = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	return b.renderBuf
}

// publishFrame swaps a finished frame into readyBuf and recycles the previous
// (not yet shown) ready frame as the next render target.
func (b *Backend) publishFrame(frame *image.RGBA) {
	b.frameMu.Lock()
	previous := b.readyBuf
	b.readyBuf = frame
	b.readySeq++
	b.renderBuf = previous
	b.frameMu.Unlock()
}

// rgbaPixelFormat is the sw renderer's target format. mpv only accepts a
// NUL-terminated C string; the backing array lives for the whole process, so
// no per-frame allocation or dangling pointer is involved.
var rgbaPixelFormat = []byte("rgba\x00")

func (b *Backend) renderOneFrame(videoW, videoH, aspectMode int) {
	renderCtx := b.renderCtx
	if renderCtx == 0 {
		return
	}
	if b.lib.renderContextUpdate(renderCtx)&mpvRenderUpdateFrame == 0 {
		return
	}
	w, h := renderTargetForAspect(videoW, videoH, aspectMode)
	if w <= 0 || h <= 0 {
		return
	}
	frame := b.nextRenderBuffer(w, h)
	if frame == nil {
		return
	}

	size := [2]int32{int32(w), int32(h)}
	stride := uintptr(frame.Stride)
	params := []mpvRenderParam{
		{paramType: mpvRenderParamSWSize, data: unsafe.Pointer(&size[0])},
		{paramType: mpvRenderParamSWFormat, data: unsafe.Pointer(&rgbaPixelFormat[0])},
		{paramType: mpvRenderParamSWStride, data: unsafe.Pointer(&stride)},
		{paramType: mpvRenderParamSWPtr, data: unsafe.Pointer(&frame.Pix[0])},
		{paramType: mpvRenderParamInvalid},
	}
	rc := b.lib.renderContextRender(renderCtx, unsafe.Pointer(&params[0]))
	runtime.KeepAlive(frame)
	runtime.KeepAlive(params)

	if rc >= 0 {
		b.publishFrame(frame)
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
			if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
				return v
			}
		}
	}
	return 0
}

func (b *Backend) getInt(names ...string) int {
	for _, name := range names {
		if raw, ok := b.getProp(name); ok {
			if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
				return v
			}
			if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
				return int(v)
			}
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

func (b *Backend) pollStats() {
	b.apiMu.RLock()
	closed := b.closed
	b.apiMu.RUnlock()
	if closed {
		return
	}

	b.mu.Lock()
	loadStarted := b.loadStarted
	everStarted := b.everStarted
	stopped := b.stopped
	lastErr := b.lastError
	req := b.lastReq
	b.mu.Unlock()

	// The display size (dw/dh) already includes the pixel aspect ratio, so an
	// anamorphic 720x576 PAR 64:45 SD stream reports 1024x576; a quarter-turn
	// rotation is applied as an axis swap so the rendered bitmap is upright.
	videoW, videoH := frameDisplaySize(
		b.getInt("video-params/dw"), b.getInt("video-params/dh"),
		b.getInt("video-params/w"), b.getInt("video-params/h"),
		b.getInt("width"), b.getInt("height"),
		b.getInt("video-params/rotate"),
	)
	position := b.getFloat("time-pos", "playback-time")
	duration := b.getFloat("duration")
	videoBitrate := b.getFloat("video-bitrate")
	audioBitrate := b.getFloat("audio-bitrate")
	fwBytes := b.getFloat("demuxer-cache-state/fw-bytes")
	fileSize := b.getFloat("file-size")
	cacheSpeed := b.getFloat("cache-speed")
	pause := b.getBool("pause")
	idleActive := b.getBool("idle-active")
	coreIdle := b.getBool("core-idle")

	snap := player.BackendSnapshot{
		ActiveEngine:      player.EngineMPV,
		PositionSec:       position,
		DurationSec:       duration,
		BufferingProgress: b.getFloat("cache-buffering-state"),
		Width:             videoW,
		Height:            videoH,
		FPS:               b.getFloat("estimated-vf-fps", "container-fps"),
		BitrateBps:        totalBitrateBps(videoBitrate, audioBitrate),
		DroppedFrames:     b.getInt("frame-drop-count", "decoder-frame-drop-count"),
		VideoCodec:        b.getStringProp("video-codec"),
		AudioCodec:        b.getStringProp("audio-codec-name", "audio-codec"),
		AudioChannels:     b.getInt("audio-params/channel-count"),
		AudioSampleRate:   b.getInt("audio-params/samplerate"),
		AudioLayout:       b.getStringProp("audio-params/hr-channels", "audio-channels"),
		HardwareDecode:    req.HardwareDecode,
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
	if raw, ok := b.getProp("track-list"); ok && raw != "" {
		snap.AudioTracks, snap.SubtitleTracks = parseTrackList(raw)
	}

	flags := playbackFlags{
		EOF:            b.getBool("eof-reached"),
		IdleActive:     idleActive,
		Stopped:        stopped,
		PausedForCache: b.getBool("paused-for-cache"),
		CoreIdle:       coreIdle,
		Pause:          pause,
		Width:          videoW,
		EverStarted:    everStarted || videoW > 0 || position > 0,
		LoadElapsed:    time.Since(loadStarted),
	}
	state, failure := playbackState(flags)
	if lastErr != "" {
		state = "failed"
	}

	b.mu.Lock()
	b.everStarted = flags.EverStarted
	now := time.Now()
	dtSec := 0.0
	if !b.lastStatsAt.IsZero() {
		dtSec = now.Sub(b.lastStatsAt).Seconds()
	}
	b.lastStatsAt = now
	snap.BytesRead = b.bytes.observe(position, duration, float64(snap.BitrateBps), fwBytes, fileSize, cacheSpeed, dtSec)
	if failure != "" && b.lastError == "" {
		b.lastError = failure
	}
	if state == "failed" && b.lastError == "" {
		b.lastError = loadFailureMessage
	}
	snap.State = state
	snap.Error = b.lastError
	b.snapshot = snap
	b.mu.Unlock()

	b.emitSnapshot()
}

// notePlaybackError records a fatal load/playback error reported by the mpv
// event queue (Linux). The next stats poll surfaces it in the snapshot.
func (b *Backend) notePlaybackError(message string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	b.mu.Lock()
	b.lastError = message
	b.mu.Unlock()
}

// notePendingLogError stores an error-level mpv log message until END_FILE can
// attach it. mpv does not guarantee both events arrive in the same drain tick,
// so the text must live on the backend rather than in drainEvents' locals.
func (b *Backend) notePendingLogError(message string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	b.mu.Lock()
	b.pendingLogError = message
	b.mu.Unlock()
}

// takePendingLogError returns and clears the stored log message. It is called
// when END_FILE reports a failure, so the error is consumed exactly once and a
// later, unrelated END_FILE cannot repeat stale text.
func (b *Backend) takePendingLogError() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	message := b.pendingLogError
	b.pendingLogError = ""
	return message
}
