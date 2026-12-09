package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/video"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

// maxSplitSlots bounds the independent live views the split window may hold. It is the array
// capacity only: the active layout's slot count (splitLayoutSlotCount) bounds what the window
// shows, accepts, and plays.
const maxSplitSlots = 9

const (
	splitLiveReconnectLimit = 3
	splitLiveHealthWindow   = 45 * time.Second
	splitLivePollInterval   = time.Second
)

// SplitLayoutMode values. "grid" (2x2) and "mainSub" (1+3) are the original APTV Ch. 14.1
// spellings and stay unchanged so older settings and v2 backups keep their meaning; "grid2",
// "grid6" and "grid9" extend the same scale to 2, 6 and 9 tiles.
const (
	splitLayout2x1     = "grid2"
	splitLayoutMainSub = "mainSub"
	splitLayoutGrid    = "grid"
	splitLayout3x2     = "grid6"
	splitLayout3x3     = "grid9"
)

// splitMainSubCompactWidth, splitGridCompactWidth, splitGrid2CompactWidth and
// splitGridDenseCompactWidth are the window widths below which tiles collapse swap, single and
// change into one overflow menu, derived from actual tile widths so narrow channel titles keep
// generous room instead of being crushed. Dense grids (3 columns) compact much earlier.
const (
	splitMainSubCompactWidth   = 1280
	splitGridCompactWidth      = 960
	splitGrid2CompactWidth     = 760
	splitGridDenseCompactWidth = 1380
	splitNarrowToolbarWidth    = 860
	// splitLayoutMenuWidth is the width below which the five-option layout switcher collapses
	// into a compact dropdown so the audio readout, presets, mute and clear controls fit.
	splitLayoutMenuWidth = 1040
)

// FocusBind tokens for split toolbar controls so clicking or activating them clears focus
// instead of leaving Enter hijacked by the last toolbar button.
const (
	splitFocusNone = iota
	splitFocusReadout
	splitFocusMute
	splitFocusClear
)

// The split window always uses the Lobe Dark cinema palette so tiles and
// overlays maintain crisp light-on-dark contrast with calm blue focus cues.
var (
	splitGlassInk        = s.RGBA(255, 255, 255, 0.94)
	splitGlassDangerInk  = s.RGBA(255, 186, 186, 0.95)
	splitGlassActiveInk  = s.Hex("#60A5FA")
	splitGlassHoverFill  = s.RGBA(255, 255, 255, 0.16)
	splitGlassActiveFill = s.RGBA(59, 130, 246, 0.22)
	splitGlassBarFill    = s.RGBA(10, 12, 16, 0.80)
	splitBadgePillFill   = s.RGBA(10, 12, 16, 0.72)

	// The tile call-to-action pills use the same fixed dark-glass palette as the
	// overlays so controls remain crisp over video frames.
	splitGlassFill           = s.RGBA(255, 255, 255, 0.14)
	splitGlassFillHover      = s.RGBA(255, 255, 255, 0.22)
	splitGlassBorder         = s.RGBA(255, 255, 255, 0.16)
	splitGlassPrimaryFill    = s.Hex("#2563EB")
	splitGlassPrimaryHover   = s.Hex("#3B82F6")
	splitGlassPrimaryPressed = s.Hex("#1D4ED8")
	splitGlassLoadingInk     = s.RGBA(255, 255, 255, 0.85)
	// splitTileActiveBorder and splitTileIdleBorder frame the audio-focus and
	// idle tiles. Both focus states keep a 2px frame: the width never changes,
	// so moving focus cannot shrink the picture or resize the macOS NSView hosting it.
	splitTileActiveBorder      = s.Hex("#3B82F6")
	splitTileMutedActiveBorder = s.RGBA(59, 130, 246, 0.35)
	splitTileIdleBorder        = s.RGBA(255, 255, 255, 0.09)
	splitTileEmptyHoverBorder  = s.RGBA(255, 255, 255, 0.22)
	// splitTileDropBorder and splitTileDropFill highlight a tile a dragged channel would land on.
	splitTileDropBorder = s.Hex("#60A5FA")
	splitTileDropFill   = s.RGBA(96, 165, 250, 0.16)

	// Calm opaque dark-cinema highlights for picker rows and toolbar pills, avoiding
	// blinding white Accent/Primary fills in dark cinema mode.
	splitPickerSelectedFill   = s.Hex("#1D3557")
	splitPickerSelectedBorder = s.Hex("#3B82F6")
	splitPickerHoverFill      = s.Hex("#172235")
	splitPickerHoverBorder    = s.RGBA(59, 130, 246, 0.45)
	splitMuteActiveFill       = s.Hex("#4A3214")
	splitMuteActiveHover      = s.Hex("#5C3F19")
	splitMuteActiveBorder     = s.RGBA(245, 158, 11, 0.55)
	splitMuteActiveIcon       = s.Hex("#FCD34D")
	splitReadoutLiveFill      = s.Hex("#172B4D")
	splitReadoutLiveHover     = s.Hex("#1D3557")
	splitReadoutLiveBorder    = s.RGBA(59, 130, 246, 0.55)
	splitDangerPillFill       = s.Hex("#5B1D24")
	splitDangerPillHover      = s.Hex("#73232D")
	splitDangerPillBorder     = s.RGBA(248, 113, 113, 0.55)
)

// nativeAspectMatchesTile reports whether one decoded frame's aspect ratio matches the tile it
// is drawn into, so the renderer may crop encoder macroblock padding instead of leaving hairline
// bars around it (see player.NativeFrameAspectPaddingTolerance).
//
// The tile is the box the surface was asked to paint, never the window: a 16:9 split-screen
// window holds ~4:3 tiles, so comparing a 16:9 frame against the window made every tile look
// like a padded frame and Cover cropped 20-25% of the picture away.
//
// It lives here rather than beside the libmpv surface (player_backend_mpv.go, linux/windows
// only) so the fit decision is unit-testable on every platform.
func nativeAspectMatchesTile(tileW, tileH float32, frameW, frameH int) bool {
	return player.NativeFrameAspectMatchesCanvas(float64(tileW), float64(tileH), float64(frameW), float64(frameH))
}

// splitOverlayIconInk reports the glyph color an overlay control draws in its state: white by
// default, cinema blue for the audio-focus control, and a soft red for the close control.
func splitOverlayIconInk(active, danger bool) s.Color {
	switch {
	case danger:
		return splitGlassDangerInk
	case active:
		return splitGlassActiveInk
	}
	return splitGlassInk
}

// splitVideoFit selects contain or cover for relay tiles without a fixed aspect.
func splitVideoFit(aspect string) ui.Fit {
	if strings.TrimSpace(aspect) == "铺满" {
		return ui.Cover
	}
	return ui.Contain
}

// splitGlassIcon draws one borderless overlay control with the light-on-dark treatment of
// player_window.go's aptvGlassIcon, so every icon stays crisp over the video in both themes.
// active is read in the control's bindings, so moving the audio focus repaints only this glyph.
func splitGlassIcon[V ui.StringValue, I ui.SVGValue](svg I, label, tooltip V, active func() bool, danger bool, onClick func()) ui.Element {
	b := ui.ButtonBase().
		Style(
			s.Width(24), s.Height(24), s.Radius(6),
			s.Align(s.Center), s.Justify(s.Center),
			s.Cursor(s.CursorPointer),
			s.Dynamic(func() s.Attr {
				if active() {
					return s.Background(splitGlassActiveFill)
				}
				return s.Of(
					s.Background(s.Transparent),
					s.Hover(s.Background(splitGlassHoverFill)),
					s.Pressed(s.Background(splitGlassHoverFill)),
				)
			}),
		).
		Label(label)
	b.Tooltip(tooltip)
	b.Children(func() {
		ui.Icon(svg).Style(
			s.FontSize(14),
			s.Dynamic(func() s.Attr { return s.TextColor(splitOverlayIconInk(active(), danger)) }),
		)
	})
	if onClick != nil {
		b.OnClick(onClick)
	}
	return b
}

// splitGlassButton draws one tile call to action as a dark-glass pill in the
// tiles' fixed light-on-dark palette. primary paints the cinema-blue call to
// action with white text.
func splitGlassButton[L ui.StringValue](label L, primary bool, onClick func()) ui.Element {
	ink := splitGlassInk
	if primary {
		ink = s.Hex("#FFFFFF")
	}
	b := ui.ButtonBase().
		Style(
			s.Padding(4, 12), s.Radius(999),
			s.Cursor(s.CursorPointer),
			s.Dynamic(func() s.Attr {
				if primary {
					return s.Of(
						s.Background(splitGlassPrimaryFill),
						s.BorderWidth(1), s.BorderColor(splitGlassPrimaryFill),
						s.Hover(s.Background(splitGlassPrimaryHover), s.BorderColor(splitGlassPrimaryHover)),
						s.Pressed(s.Background(splitGlassPrimaryPressed), s.BorderColor(splitGlassPrimaryPressed)),
					)
				}
				return s.Of(
					s.Background(splitGlassFill),
					s.BorderWidth(1), s.BorderColor(splitGlassBorder),
					s.Hover(s.Background(splitGlassFillHover), s.BorderColor(splitGlassBorder)),
					s.Pressed(s.Background(splitGlassFillHover), s.BorderColor(splitGlassBorder)),
				)
			}),
		).
		Label(label)
	b.Children(func() {
		ui.Text(label).Style(s.FontSize(12), s.FontWeight(500), s.TextColor(ink), s.SingleLine(true))
	})
	if onClick != nil {
		b.OnClick(onClick)
	}
	return b
}

// splitTileSpinner draws a tile's loading indicator in the fixed bright
// light-on-dark ink; the theme's secondary text is dark in Light mode and
// would vanish over the black tile.
func splitTileSpinner() {
	feedback.Spin(feedback.SpinProps{Size: theme.Middle}, nil).
		Style(s.AlignSelf(s.Center), s.TextColor(splitGlassLoadingInk))
}

// splitSlotPlaybackFn replaces the real relay + native player startup in headless tests, so
// slot assignment, audio focus, swap, and teardown are verifiable without FFmpeg.
var splitSlotPlaybackFn func(a *app, idx int, ch model.Channel)

// splitSlotDragPayload is the in-window drag value that moves one populated tile onto another,
// swapping the two live views without restarting either stream.
type splitSlotDragPayload struct {
	fromIdx int
}

// splitSlot is one live view of the split window. channel is nil while the slot is empty.
type splitSlot struct {
	channel           *model.Channel
	configID          string
	trustedLocalFile  bool
	browserCookies    *browserPlaybackCookieJar
	browserCookieKey  string
	dlnaReplayGuard   *dlnaGuardProxy
	title             string
	streamURL         string
	activeRoute       int
	routeFailoverHops int
	routes            []model.Channel
	claimAudioOnStart bool
	// claimAudioRev records the window's audio/focus revision when the claim
	// began. A newer mute toggle or tile selection bumps that revision, and the
	// claim then must not take the focus: a delayed route verdict may open the
	// tile, but only with the user's latest mute state and audio owner.
	claimAudioRev uint64
	vp            *ui.VideoPlayer
	relaySess     *player.Session
	relayEnded    bool
	// nativeSurf is the in-process playback engine (appleplayer on macOS, libmpv on
	// Linux/Windows) rendering this tile directly, instead of the relay-backed vp.
	// Exactly one of vp and nativeSurf is set while the tile plays.
	nativeSurf nativePlayerSurface
	// nativeUnsub releases nativeSurf's OnUpdate subscription. Closing it before the
	// surface keeps a late snapshot from reaching a tile that no longer owns it.
	nativeUnsub io.Closer
	// nativeSnap is the latest telemetry the native engine pushed. It is written on
	// the UI thread only, through the coalesced dispatch of subscribeSplitNativeSlot.
	nativeSnap     player.BackendSnapshot
	nativeHLSProbe *nativeHLSProbe
	nativeHLS      nativeHLSState
	// aspectIdx is the framing currently applied to nativeSurf. The per-frame
	// render only calls SetAspectMode when the preference actually changed, so a
	// 60 FPS tile never re-applies the same framing sixty times a second.
	aspectIdx int
	// nativeFallbackToRelay records that this tile already left the native engine
	// for the RelayServer + ui/video path after an asynchronous decode failure.
	// Once set, the tile is never reopened natively (splitSlotNativeEligible
	// refuses it), so a broken engine cannot restart playback in a loop. It
	// resets when a new channel loads or the user retries manually.
	nativeFallbackToRelay bool
	cancel                context.CancelFunc
	loading               bool
	errMsg                string
	// startID is the process-unique token of the startup that currently owns this slot. It
	// travels with the slot on swap, so an async completion attaches wherever the slot now
	// lives and can never be mistaken for the slot index it started at.
	startID uint64
	// Progress belongs to startID. The budget follows the channel across automatic
	// restarts and is renewed by sustained playback or a new user-initiated load.
	liveProgress   splitLiveProgress
	liveReconnects int
	// triedAltEngine records that this slot already retried its APTV Ch. 7.1 second engine
	// ("自动 1" Enhanced→System or "自动 2" System→Enhanced). It resets on channel assign or a
	// manual retry, and keeps an automatic fallback from looping.
	triedAltEngine bool
	// lastRelayMode is the engine the latest attempt actually reached: the session's
	// RelayMode on success, or the mode carried by a failed startup (StartSession can
	// probe a non-forced input and escalate to FFmpeg by itself). The "自动 2" fallback
	// consults it so a probe-escalated FFmpeg attempt is never retried as the
	// "alternate" Enhanced engine. Empty means no engine evidence yet.
	lastRelayMode string
	// powerPaused marks a tile the system-sleep handler paused; wake reconnects
	// it (a live tile resumed after sleep is minutes behind or dead).
	powerPaused bool
	// zoomPaused marks a tile the zoom-to-single background-pause toggle paused.
	// It is deliberately separate from powerPaused so system wake reconnects only
	// tiles the sleep handler actually paused.
	zoomPaused bool
	// A finite tile retains its seek target until its new decoder is ready.
	wakePosition time.Duration
}

type splitLiveProgress struct {
	positionSec    float64
	lastProgressAt time.Time
	healthySince   time.Time
}

// splitStartIDSeq and splitWinGenSeq are process-wide monotonic counters. They deliberately
// outlive any single splitWindowState: closeSplitRuntime drops the state, and a reopened window
// must never reuse a startup token or window generation still referenced by an in-flight
// callback from the previous window.
var (
	splitStartIDSeq uint64
	splitWinGenSeq  uint64
)

// nextSplitStartID returns a fresh token identifying one asynchronous slot startup.
func nextSplitStartID() uint64 { return atomic.AddUint64(&splitStartIDSeq, 1) }

// nextSplitWindowGen returns a fresh token identifying one split-window lifetime.
func nextSplitWindowGen() uint64 { return atomic.AddUint64(&splitWinGenSeq, 1) }

// splitStopSessionFn releases a relay session. Tests swap it to observe that abandoned or
// replaced sessions are stopped instead of leaking.
var splitStopSessionFn = func(sess *player.Session) { sess.StopAsync() }

// splitTeardownSurfacesAsync runs the blocking Stop+Close of the native
// surfaces a closing split window released. Engine teardown can take tens of
// milliseconds per tile; four tiles torn down inline stalled the UI thread on
// window close. Tests swap it to observe or serialize the teardown.
var splitTeardownSurfacesAsync = func(fn func()) { go fn() }

// nativeTeardownTracker tracks in-flight asynchronous native-engine teardowns
// and supports bounded context-aware waits without leaking waiter goroutines or
// hitting sync.WaitGroup's Add/Wait reuse race after a timed-out wait.
type nativeTeardownTracker struct {
	mu     sync.Mutex
	active int
	idleCh chan struct{}
}

func (t *nativeTeardownTracker) Add(delta int) {
	t.mu.Lock()
	if t.active == 0 && delta > 0 {
		t.idleCh = make(chan struct{})
	}
	t.active += delta
	if t.active < 0 {
		t.active = 0
	}
	if t.active == 0 && t.idleCh != nil {
		close(t.idleCh)
		t.idleCh = nil
	}
	t.mu.Unlock()
}

func (t *nativeTeardownTracker) Done() {
	t.Add(-1)
}

func (t *nativeTeardownTracker) WaitContext(ctx context.Context) bool {
	for {
		t.mu.Lock()
		ch := t.idleCh
		t.mu.Unlock()
		if ch == nil {
			return true
		}
		select {
		case <-ch:
			return true
		case <-ctx.Done():
			return false
		}
	}
}

// splitNativeTeardownWait tracks every native-engine teardown handed to
// splitTeardownSurfacesAsync. App shutdown closes the split runtime after the
// player and store have been sealed, so it must be able to wait for those
// goroutines instead of exiting the process underneath a closing engine.
var splitNativeTeardownWait nativeTeardownTracker

// splitNativeTeardownWaitLimit bounds the shutdown wait: a wedged engine must
// not keep the app from quitting.
const splitNativeTeardownWaitLimit = 5 * time.Second

// waitSplitNativeTeardown blocks until every tracked split teardown goroutine
// finishes or ctx expires. It reports whether the teardown drained.
func waitSplitNativeTeardown(ctx context.Context) bool {
	return splitNativeTeardownWait.WaitContext(ctx)
}

// splitPickerEntry is one selectable channel in the picker modal.
type splitPickerEntry struct {
	configID    string
	configTitle string
	showConfig  bool
	channel     model.Channel
	ordinal     int
	listID      string
}

func (e *splitPickerEntry) listKey() string {
	if e.listID == "" {
		key := strings.TrimSpace(e.channel.EntryID())
		if key == "" {
			key = strings.TrimSpace(e.channel.Key())
		}
		if key == "" {
			key = e.channel.Name()
		}
		e.listID = e.configID + "|" + key + "|" + strconv.Itoa(e.ordinal)
	}
	return e.listID
}

type splitPickerSourceKey struct {
	source      int
	activeID    string
	configSig   string
	configCount int
	favRev      uint64
	count       int
}

type splitPickerSearchText struct {
	pagesLoweredChannel
	tvg string
}

// splitWindowState is the per-app runtime of the multi-view split window. Slots are touched on
// the UI thread only; the state itself is reached through splitStates so window close/open races
// across goroutines never see a torn map.
type splitWindowState struct {
	layoutMode string // one of splitLayout2x1 .. splitLayout3x3
	activeSlot int    // the only slot whose audio is unmuted (unless globalMuted)
	// zoomedSlot is -1 while the grid shows, or the one tile filling the surface.
	zoomedSlot int
	// pauseOthersOnZoom is the session toggle of the zoom bar: when true, entering
	// zoom pauses every playing sibling and leaving zoom resumes it.
	pauseOthersOnZoom      bool
	globalMuted            bool
	mutedMainPlayerBySplit bool // true when split muted the single player so close/handoff restores it
	// deferredAudioHandoff records the tile whose finite EOF arrived while the
	// window was globally muted. Unmuting moves audio focus to a live sibling
	// then; an explicit focus choice clears it first, so the user's pick wins.
	deferredAudioHandoff    bool
	deferredAudioHandoffIdx int
	// audioRev increments on every explicit audio choice: muting or unmuting the
	// window, selecting a tile, starting a tile from its Play card, swapping with
	// the primary view, or handing a tile to the single player. A startup's audio
	// claim is honored only while it still matches this revision, so a delayed
	// open request cannot resurrect an older mute/focus decision.
	audioRev uint64
	slots    [maxSplitSlots]splitSlot
	// windowGen identifies this window lifetime. It is allocated from a process-wide counter
	// so a runtime recreated after closeSplitRuntime can never match an older window's
	// generation, even though a fresh state starts with no slots.
	windowGen       uint64
	nextHealthCheck time.Time
	pollHealth      bool

	pickerSlot       int // -1 while the picker is closed
	pickerQuery      string
	pickerSelected   int  // selected row in the picker list, -1 for none
	pickerSource     int  // 0 = non-archived configs, 1 = favorites
	clearConfirmOpen bool // two-step confirmation popover for 清空全部
	seeded           bool

	// Cached picker source & filter so a 10,000-channel config is not rescanned every frame.
	// pickerFilterValid is cleared whenever pickerAll is refreshed: the filter key alone cannot
	// detect a source change when the query is still "", so the filtered slice must rebuild.
	pickerAll           []splitPickerEntry
	pickerFiltered      []splitPickerEntry
	pickerFilterValid   bool
	pickerSourceKey     splitPickerSourceKey
	pickerSearchText    []splitPickerSearchText
	pickerFilterKey     string
	pickerGen           uint64
	pickerSearchCancel  context.CancelFunc
	pickerHydrateCancel context.CancelFunc
	pickerHydrateActive bool
	pickerHydrateGen    uint64
	pickerHydrateEpoch  uint64
	pickerHydrateSource int
	pickerResultsRev    uint64
	pickerAutoSwitchFav bool

	// Saved split presets are device-local (kv_settings "split_presets_v1", never
	// part of the v2 backup). presetsEpoch is the store epoch the cache was loaded
	// from, so a restore/reset refreshes the list instead of resurrecting old rows.
	presets       []splitPreset
	presetsLoaded bool
	presetsEpoch  uint64
	// presetApplyGen and presetMutateGen cancel/discard stale off-thread preset
	// hydrations when the user switches presets rapidly or closes the split window.
	presetApplyGen     uint64
	presetApplyCancel  context.CancelFunc
	presetMutateGen    uint64
	presetMutateCancel context.CancelFunc
	// presetMenuOpen owns the toolbar presets popover; presetModalOpen owns the
	// compact Save/Rename modal. presetModalMode, name and id describe its edit.
	presetMenuOpen  bool
	presetModalOpen bool
	presetModalMode splitPresetModalMode
	presetModalName string
	presetModalID   string
	presetModalErr  string
	// lowMemoryNoticeShown keeps the automatic low-memory notice to once per window.
	lowMemoryNoticeShown bool
}

func (s *splitWindowState) cancelPickerSearchJob() {
	if s == nil {
		return
	}
	s.pickerGen++
	if s.pickerSearchCancel != nil {
		s.pickerSearchCancel()
		s.pickerSearchCancel = nil
	}
}

func (s *splitWindowState) cancelPickerAllJobs() {
	if s == nil {
		return
	}
	s.cancelPickerSearchJob()
	s.pickerHydrateGen++
	s.pickerHydrateActive = false
	if s.pickerHydrateCancel != nil {
		s.pickerHydrateCancel()
		s.pickerHydrateCancel = nil
	}
}

func (s *splitWindowState) cancelPresetApplyJob() {
	if s == nil {
		return
	}
	s.presetApplyGen++
	if s.presetApplyCancel != nil {
		s.presetApplyCancel()
		s.presetApplyCancel = nil
	}
}

func (s *splitWindowState) cancelPresetMutateJob() {
	if s == nil {
		return
	}
	s.presetMutateGen++
	if s.presetMutateCancel != nil {
		s.presetMutateCancel()
		s.presetMutateCancel = nil
	}
}

// splitStates keys split-window runtime by app, avoiding an app struct field owned by main.go.
var splitStates sync.Map

// splitState returns this app's split-window state, creating it on first use.
func (a *app) splitState() *splitWindowState {
	if v, ok := splitStates.Load(a); ok {
		return v.(*splitWindowState)
	}
	mode := a.settings.splitLayoutMode
	if splitLayoutSlotCount(mode) == 0 {
		mode = splitLayoutMainSub
	}
	s := &splitWindowState{
		layoutMode:     mode,
		activeSlot:     0,
		zoomedSlot:     -1,
		pickerSlot:     -1,
		pickerSelected: -1,
		windowGen:      nextSplitWindowGen(),
	}
	actual, _ := splitStates.LoadOrStore(a, s)
	return actual.(*splitWindowState)
}

// lookupSplitState reports the existing split-window state without creating one.
func (a *app) lookupSplitState() (*splitWindowState, bool) {
	v, ok := splitStates.Load(a)
	if !ok {
		return nil, false
	}
	return v.(*splitWindowState), true
}

// splitWindowView mounts the independent multi-view live window. window.go opens it through
// windowManager.openSplit, which points its content at this method.
func (a *app) splitWindowView() {
	a.mountWindowUI(windowSplit, a.mountSplit)()
}

// splitTileMode names what one tile shows right now. It is the only key the
// tile's content subtree remounts on, so a health tick on one slot never
// rebuilds another slot's picture.
type splitTileMode int

const (
	splitTileModeEmpty splitTileMode = iota
	splitTileModeIdle
	splitTileModeLoading
	splitTileModeError
	splitTileModeRelay
	splitTileModeNative
)

// splitSlotUI holds one physical slot's fine-grained signals. Values are
// copied from the canonical splitSlot by the window's watches; the tile binds
// them directly, and its native surface is keyed by the slot's load generation.
type splitSlotUI struct {
	present      *ui.Signal[bool]
	title        *ui.Signal[string]
	errMsg       *ui.Signal[string]
	startID      *ui.Signal[uint64]
	mode         *ui.Signal[splitTileMode]
	aspect       *ui.Signal[int]
	loading      *ui.Signal[bool]
	ended        *ui.Signal[bool]
	buffering    *ui.Signal[bool]
	audible      *ui.Signal[bool]
	playing      *ui.Signal[bool]
	hovered      *ui.Signal[bool]
	draggingOver *ui.Signal[bool]
	vp           *ui.Signal[*ui.VideoPlayer]
	surf         *ui.Signal[nativePlayerSurface]
}

func splitTileModeOf(slot *splitSlot) splitTileMode {
	switch {
	case splitSlotEnded(slot):
		return splitTileModeIdle
	case slot.vp != nil:
		return splitTileModeRelay
	case slot.nativeSurf != nil && slot.errMsg == "":
		return splitTileModeNative
	case slot.loading:
		return splitTileModeLoading
	case slot.errMsg != "":
		return splitTileModeError
	case slot.channel == nil:
		return splitTileModeEmpty
	default:
		return splitTileModeIdle
	}
}

// splitSlotDisplayTitle is the tile's channel label, or "" for an empty slot.
func splitSlotDisplayTitle(slot *splitSlot) string {
	if slot == nil || slot.channel == nil {
		return ""
	}
	if title := strings.TrimSpace(slot.title); title != "" {
		return title
	}
	return slot.channel.Name()
}

func newSplitSlotUI(slot *splitSlot, aspect int) *splitSlotUI {
	// The first values are a one-time snapshot of a live player, which has
	// signals of its own: read it untracked, as the window's watches project
	// later changes, so the tile's body reads no signal outside a binding.
	mode := ui.Untrack(func() splitTileMode { return splitTileModeOf(slot) })
	ended := ui.Untrack(func() bool { return splitSlotEnded(slot) })
	return &splitSlotUI{
		present:      ui.NewSignal(slot.channel != nil),
		title:        ui.NewSignal(splitSlotDisplayTitle(slot)),
		errMsg:       ui.NewSignal(slot.errMsg),
		startID:      ui.NewSignal(slot.startID),
		mode:         ui.NewSignal(mode),
		aspect:       ui.NewSignal(aspect),
		loading:      ui.NewSignal(slot.loading),
		ended:        ui.NewSignal(ended),
		buffering:    ui.NewSignal(splitNativeBuffering(slot)),
		audible:      ui.NewSignal(false),
		playing:      ui.NewSignal(false),
		hovered:      ui.NewSignal(false),
		draggingOver: ui.NewSignal(false),
		vp:           ui.NewSignal(slot.vp),
		surf:         ui.NewSignal(slot.nativeSurf),
	}
}

// splitWindowUI is one mount's local signals beside the shared w.split
// projection: overlay visibility, the picker's live query and selection, and
// each physical slot's readers.
type splitWindowUI struct {
	w  *windowSignals
	st *splitWindowState

	slots     [maxSplitSlots]*splitSlotUI
	layoutIdx *ui.Signal[int]

	pickerOpen *ui.Signal[bool]

	presetMenuOpen      *ui.Signal[bool]
	presetModalOpen     *ui.Signal[bool]
	clearConfirm        *ui.Signal[bool]
	presetName          *ui.Signal[string]
	presetErr           *ui.Signal[string]
	presetConfirm       *ui.Signal[splitPresetConfirmState]
	presetConfirmCancel func()

	pickerList       *ui.ListElement[splitPickerEntry, string]
	pickerResultsRev uint64

	populated     *ui.Signal[int]
	relaySessions *ui.Signal[int]
	liveAudio     *ui.Signal[bool]

	ensurePoll func()

	// dragActive tracks a tile drag in flight, and dragSuppressDrop says a
	// non-primary button was pressed during it. MyGo ends a value drag on any
	// button's release, so the drop that follows such a press must not swap
	// tiles: only the primary button's release completes a drag.
	dragActive       bool
	dragSuppressDrop bool
}

// newSplitWindowUI allocates the window projection from the canonical state.
func (a *app) newSplitWindowUI(w *windowSignals, st *splitWindowState) *splitWindowUI {
	sw := &splitWindowUI{
		w:               w,
		st:              st,
		layoutIdx:       ui.NewSignal(splitLayoutModeIndex(st.layoutMode)),
		pickerOpen:      ui.NewSignal(st.pickerSlot >= 0),
		presetMenuOpen:  ui.NewSignal(st.presetMenuOpen),
		presetModalOpen: ui.NewSignal(st.presetModalOpen),
		clearConfirm:    ui.NewSignal(st.clearConfirmOpen),
		presetName:      ui.NewSignal(st.presetModalName),
		presetErr:       ui.NewSignal(st.presetModalErr),
		presetConfirm:   ui.NewSignal(splitPresetConfirmState{}),
		populated:       ui.NewSignal(splitPopulatedCount(st)),
		relaySessions:   ui.NewSignal(splitRelaySessionCount(st)),
		liveAudio:       ui.NewSignal(false),
		ensurePoll:      func() {},
	}
	w.split.layoutMode = ui.NewSignal(st.layoutMode)
	w.split.pickerQuery = ui.NewSignal(st.pickerQuery)
	w.split.pickerSelectedKey = ui.NewSignal("")
	w.split.activeSlot = ui.NewSignal(st.activeSlot)
	w.split.zoomedSlot = ui.NewSignal(st.zoomedSlot)
	w.split.pickerSlot = ui.NewSignal(st.pickerSlot)
	w.split.pickerSource = ui.NewSignal(st.pickerSource)
	w.split.globalMuted = ui.NewSignal(st.globalMuted)
	w.split.pauseOthersOnZoom = ui.NewSignal(st.pauseOthersOnZoom)
	w.split.tilesRev = ui.NewSignal[uint64](0)
	w.split.presetsRev = ui.NewSignal[uint64](0)
	w.split.pickerEntries = ui.NewSignalFunc([]splitPickerEntry(nil), nil)
	w.split.presets = ui.NewSignalFunc([]splitPreset(nil), splitPresetsEqual)
	aspect := splitAspectIndex(a.settings.defaultAspect)
	for i := 0; i < maxSplitSlots; i++ {
		sw.slots[i] = newSplitSlotUI(&st.slots[i], aspect)
	}
	return sw
}

// syncSplitLayoutUI projects the canonical layout, focus, zoom and overlay
// state onto the window signals.
func (a *app) syncSplitLayoutUI(sw *splitWindowUI) {
	st, w := sw.st, sw.w
	if st.zoomedSlot >= 0 &&
		(st.zoomedSlot >= splitLayoutSlotCount(st.layoutMode) || st.slots[st.zoomedSlot].channel == nil) {
		// The zoomed tile was cleared or the layout shrank under it.
		a.exitSplitZoom(st)
	}
	w.split.layoutMode.Set(st.layoutMode)
	w.split.activeSlot.Set(st.activeSlot)
	w.split.zoomedSlot.Set(st.zoomedSlot)
	w.split.globalMuted.Set(st.globalMuted)
	w.split.pauseOthersOnZoom.Set(st.pauseOthersOnZoom)
	w.split.pickerSlot.Set(st.pickerSlot)
	w.split.pickerSource.Set(st.pickerSource)
	sw.layoutIdx.Set(splitLayoutModeIndex(st.layoutMode))
	sw.pickerOpen.Set(st.pickerSlot >= 0)
	sw.presetMenuOpen.Set(st.presetMenuOpen)
	sw.presetModalOpen.Set(st.presetModalOpen)
	if st.presetModalOpen {
		sw.presetErr.Set(st.presetModalErr)
	}
	sw.clearConfirm.Set(st.clearConfirmOpen)
	if sw.pickerResultsRev != st.pickerResultsRev {
		sw.pickerResultsRev = st.pickerResultsRev
		if st.pickerSlot >= 0 {
			a.publishSplitPickerEntriesUI(sw, st.pickerFiltered)
		}
	}
	a.syncSplitPresetsUI(sw)
}

// syncSplitPresetsUI copies the device-local preset cache onto the popover's list.
func (a *app) syncSplitPresetsUI(sw *splitWindowUI) {
	st := sw.st
	sw.w.split.presets.Set(st.presets)
	sw.w.split.presetsRev.Set(sw.w.split.presetsRev.Peek() + 1)
}

// splitPresetsEqual compares preset caches by value, so a health tick that
// publishes the layout again never repaints the presets popover for an
// unchanged cache.
func splitPresetsEqual(a, b []splitPreset) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Name != b[i].Name || a[i].LayoutMode != b[i].LayoutMode ||
			a[i].ActiveSlot != b[i].ActiveSlot || a[i].UpdatedAt != b[i].UpdatedAt ||
			!slices.Equal(a[i].Slots, b[i].Slots) {
			return false
		}
	}
	return true
}

// syncSplitTilesUI copies every physical slot's visible state, and the
// window-wide counts, onto their signals. Signal equality keeps an unchanged
// slot from notifying its tile, so unrelated health ticks never repaint it.
func (a *app) syncSplitTilesUI(sw *splitWindowUI) {
	st, w := sw.st, sw.w
	aspect := splitAspectIndex(a.settings.defaultAspect)
	for i := 0; i < maxSplitSlots; i++ {
		su := sw.slots[i]
		slot := &st.slots[i]
		su.present.Set(slot.channel != nil)
		su.title.Set(splitSlotDisplayTitle(slot))
		su.errMsg.Set(slot.errMsg)
		su.startID.Set(slot.startID)
		su.mode.Set(splitTileModeOf(slot))
		su.aspect.Set(aspect)
		su.loading.Set(slot.loading)
		su.ended.Set(splitSlotEnded(slot))
		su.buffering.Set(splitNativeBuffering(slot))
		su.audible.Set(splitSlotAudible(st, i))
		su.playing.Set(splitSlotActivelyPlaying(slot) && !slot.loading)
		su.vp.Set(slot.vp)
		su.surf.Set(slot.nativeSurf)
	}
	sw.populated.Set(splitPopulatedCount(st))
	sw.relaySessions.Set(splitRelaySessionCount(st))
	sw.liveAudio.Set(splitSlotAudible(st, st.activeSlot))
	w.split.tilesRev.Set(w.split.tilesRev.Peek() + 1)
}

// syncSplitChromeUI refreshes the audio-focus presentation when the player
// chrome publishes, so the toolbar readout and tile badges stay truthful.
func (a *app) syncSplitChromeUI(sw *splitWindowUI) {
	st := sw.st
	for i := 0; i < maxSplitSlots; i++ {
		sw.slots[i].audible.Set(splitSlotAudible(st, i))
		sw.slots[i].playing.Set(splitSlotActivelyPlaying(&st.slots[i]) && !st.slots[i].loading)
	}
	sw.liveAudio.Set(splitSlotAudible(st, st.activeSlot))
}

// syncSplitSettingsUI applies the aspect preference to the retained tiles and
// to every warm native surface, without touching a slot's playback.
func (a *app) syncSplitSettingsUI(sw *splitWindowUI) {
	st := sw.st
	want := splitAspectIndex(a.settings.defaultAspect)
	for i := 0; i < maxSplitSlots; i++ {
		slot := &st.slots[i]
		if slot.nativeSurf != nil && slot.aspectIdx != want {
			slot.nativeSurf.SetAspectMode(want)
			slot.aspectIdx = want
		}
		sw.slots[i].aspect.Set(want)
	}
}

// publishSplitPickerEntriesUI pushes an already-filtered slice onto the picker
// list signal and reconciles scroll position and row selection.
func (a *app) publishSplitPickerEntriesUI(sw *splitWindowUI, entries []splitPickerEntry) {
	st := sw.st
	sw.w.split.pickerEntries.Set(entries)
	if sw.pickerList != nil && sw.pickerList.Valid() && len(entries) > 0 {
		sw.pickerList.ScrollTo(0, s.Start)
	}
	if key := sw.w.split.pickerSelectedKey.Peek(); key != "" {
		idx := -1
		for i := range entries {
			if entries[i].listKey() == key {
				idx = i
				break
			}
		}
		if idx < 0 {
			sw.w.split.pickerSelectedKey.Set("")
			st.pickerSelected = -1
		} else {
			st.pickerSelected = idx
		}
	}
}

// refreshSplitPickerEntries rebuilds the cached, filtered picker list and
// publishes it to the list element when the picker is open. While closed it
// performs zero SQLite hydration or catalog scanning; when a UI dispatcher is
// active, SQLite hydration and search filtering run off the UI thread.
func (a *app) refreshSplitPickerEntries(sw *splitWindowUI) {
	st := sw.st
	if st == nil || st.pickerSlot < 0 {
		if st != nil {
			st.pickerFilterValid = false
		}
		return
	}
	if !a.hasDispatcher() {
		st.cancelPickerAllJobs()
		entries := a.filteredSplitPickerEntries(st)
		a.publishSplitPickerEntriesUI(sw, entries)
		return
	}
	readyKey, hasUnhydrated := a.splitPickerReadySourceKey(st.pickerSource)
	if !hasUnhydrated && st.pickerFilterValid && st.pickerAll != nil &&
		st.pickerSourceKey == readyKey && st.pickerFilterKey == st.pickerQuery {
		a.publishSplitPickerEntriesUI(sw, st.pickerFiltered)
		return
	}
	a.startSplitPickerAsyncJob(st)
}

// splitPollNeeded reports whether a tile still needs the health timer: it is
// loading, waiting for a wake reconnect, or presenting live video.
func splitPollNeeded(st *splitWindowState) bool {
	if st == nil {
		return false
	}
	if st.pollHealth {
		return true
	}
	for i := range st.slots {
		slot := &st.slots[i]
		if slot.channel == nil || slot.powerPaused {
			continue
		}
		if slot.loading || slot.wakePosition > 0 || splitSlotActivelyPlaying(slot) {
			return true
		}
	}
	return false
}

// applySplitPendingWakeSeeks resumes a finite relay tile at the playhead sleep
// recorded, once its decoder is ready. The old view body did this on the frame
// that observed readiness; the visibility-gated poll does it instead.
func (a *app) applySplitPendingWakeSeeks(st *splitWindowState) {
	for i := range st.slots {
		slot := &st.slots[i]
		if slot.startID == 0 || slot.loading || slot.errMsg != "" || slot.powerPaused || slot.zoomPaused {
			continue
		}
		if slot.vp == nil || slot.relaySess == nil || slot.wakePosition <= 0 || !slot.vp.Ready() {
			continue
		}
		position := slot.wakePosition
		slot.wakePosition = 0
		slot.vp.Seek(position)
		a.publishUI(changeSplitTiles | changeSplitLayout)
	}
}

// splitLayoutTickKey is the layout-relevant slice of splitWindowState, the
// values syncSplitLayoutUI projects. Comparing it across a health tick tells
// whether the tick still needs a layout publish.
type splitLayoutTickKey struct {
	mode                                             string
	activeSlot, zoomedSlot, pickerSlot, pickerSource int
	globalMuted, pauseOthersOnZoom                   bool
	presetMenuOpen, presetModalOpen                  bool
	clearConfirmOpen                                 bool
}

func splitLayoutTickKeyOf(st *splitWindowState) splitLayoutTickKey {
	return splitLayoutTickKey{
		mode:              st.layoutMode,
		activeSlot:        st.activeSlot,
		zoomedSlot:        st.zoomedSlot,
		pickerSlot:        st.pickerSlot,
		pickerSource:      st.pickerSource,
		globalMuted:       st.globalMuted,
		pauseOthersOnZoom: st.pauseOthersOnZoom,
		presetMenuOpen:    st.presetMenuOpen,
		presetModalOpen:   st.presetModalOpen,
		clearConfirmOpen:  st.clearConfirmOpen,
	}
}

// mountSplitPolling runs the split window's seeding, preset reload and health
// polling in a visibility-gated component: hidden windows drop their timer and
// revision subscriptions, and restoring the window catches up and resumes.
func (a *app) mountSplitPolling(w *windowSignals, sw *splitWindowUI) {
	st := sw.st
	c := ui.Current()
	var cancel func()
	var ticking bool
	stop := func() {
		if cancel != nil {
			cancel()
			cancel = nil
		}
	}
	var tick func()
	tick = func() {
		if ticking {
			return
		}
		ticking = true
		defer func() { ticking = false }()
		cancel = nil
		if !w.alive || w.hidden.Get() {
			return
		}
		a.applySplitPendingWakeSeeks(st)
		now := c.Now()
		if !now.Before(st.nextHealthCheck) {
			layoutBefore := splitLayoutTickKeyOf(st)
			st.pollHealth = a.reapSplitSlotRuntimeFailures(st, now, c.Preferences().ReduceMotion)
			if st.pollHealth {
				st.nextHealthCheck = now.Add(splitLivePollInterval)
			} else {
				st.nextHealthCheck = time.Time{}
			}
			// A health tick that left the layout alone republishes only the
			// tiles: the 1s poll must not re-project every layout signal and
			// repaint the presets popover on each pass.
			changes := changeSplitTiles
			if splitLayoutTickKeyOf(st) != layoutBefore {
				changes |= changeSplitLayout
			}
			a.publishUI(changes)
		}
		if st.pollHealth || splitPollNeeded(st) {
			cancel = c.After(splitLivePollInterval, tick)
		}
	}
	ensure := func() {
		if !w.alive || w.hidden.Get() || cancel != nil {
			return
		}
		if splitPollNeeded(st) {
			tick()
		}
	}
	sw.ensurePoll = ensure
	ui.Watch(func() bool { return !w.hidden.Get() }, func(visible, _ bool) {
		if !visible {
			stop()
			return
		}
		a.reloadSplitPresetsIfNeeded(st)
		if !st.seeded {
			a.seedSplitSlotFromCurrentPlayer()
		}
		if splitLowMemoryProfile(st) {
			a.announceSplitLowMemory(st)
		}
		ensure()
	})
	ui.OnCleanup(stop)
}

// watchSplitWindowUI wires the window's revision watches and the widget-owned
// state that flows back into the canonical model.
func (a *app) watchSplitWindowUI(w *windowSignals, sw *splitWindowUI) {
	st := sw.st
	a.watchWindowUI(w, changeSplitLayout, func() {
		a.syncSplitLayoutUI(sw)
		sw.ensurePoll()
	})
	a.watchWindowUI(w, changeSplitTiles, func() {
		a.syncSplitTilesUI(sw)
		sw.ensurePoll()
	})
	a.watchWindowUI(w, changeCatalog, func() {
		a.reloadSplitPresetsIfNeeded(st)
		a.syncSplitPresetsUI(sw)
		if st.pickerSlot >= 0 {
			a.refreshSplitPickerEntries(sw)
		} else {
			st.pickerFilterValid = false
		}
	})
	a.watchWindowUI(w, changeSettings, func() {
		// A backup restore or settings reset replaces the store snapshot; the
		// device-local preset cache must follow the epoch instead of keeping rows
		// from before the restore.
		a.reloadSplitPresetsIfNeeded(st)
		a.syncSplitPresetsUI(sw)
		a.syncSplitSettingsUI(sw)
	})
	a.watchWindowUI(w, changePlayerChrome, func() { a.syncSplitChromeUI(sw) })

	// Widget-owned state: the search field, the list's selection, the layout
	// segment, and the popovers all write signals first, and these applies
	// move the choice into the canonical model.
	ui.Watch(w.split.pickerSlot.Get, func(slot, prev int) {
		if slot == prev {
			if slot >= 0 {
				a.refreshSplitPickerEntries(sw)
			}
			return
		}
		st.cancelPickerAllJobs()
		st.pickerQuery = ""
		st.pickerSelected = -1
		st.pickerFilterValid = false
		w.split.pickerQuery.Set("")
		w.split.pickerSelectedKey.Set("")
		if slot >= 0 {
			a.refreshSplitPickerEntries(sw)
		} else {
			st.pickerAutoSwitchFav = false
			w.split.pickerEntries.Set(nil)
		}
	})
	ui.Watch(w.split.pickerQuery.Get, func(query, _ string) {
		if st.pickerQuery != query {
			st.pickerQuery = query
			st.pickerAutoSwitchFav = false
			st.pickerSelected = -1
			w.split.pickerSelectedKey.Set("")
		}
		if st.pickerSlot >= 0 {
			a.refreshSplitPickerEntries(sw)
		}
	})
	ui.Watch(w.split.pickerSource.Get, func(source, prev int) {
		if st.pickerSource != source {
			st.pickerSource = source
			st.pickerAutoSwitchFav = false
			st.pickerFilterValid = false
			st.pickerSelected = -1
			w.split.pickerSelectedKey.Set("")
		}
		if source != prev && st.pickerSlot >= 0 {
			a.refreshSplitPickerEntries(sw)
		}
	})
	ui.Watch(w.split.pickerSelectedKey.Get, func(key, _ string) {
		if st.pickerSlot < 0 || key == "" {
			st.pickerSelected = -1
			return
		}
		entries := w.split.pickerEntries.Peek()
		if len(entries) == 0 && !a.hasDispatcher() {
			entries = a.filteredSplitPickerEntries(st)
		}
		idx := -1
		for i := range entries {
			if entries[i].listKey() == key {
				idx = i
				break
			}
		}
		st.pickerSelected = idx
	})
	ui.Watch(sw.layoutIdx.Get, func(v, _ int) {
		if v < 0 || v >= len(splitLayoutModes) {
			return
		}
		if mode := splitLayoutModes[v]; mode != st.layoutMode {
			a.setSplitLayoutMode(mode)
		}
	})
	ui.Watch(sw.presetMenuOpen.Get, func(open, _ bool) {
		if !open {
			sw.disarmPresetConfirm()
		}
		if !open && st.presetMenuOpen {
			st.presetMenuOpen = false
			a.publishUI(changeSplitLayout)
		}
	})
	ui.Watch(sw.clearConfirm.Get, func(open, _ bool) {
		if !open && st.clearConfirmOpen {
			st.clearConfirmOpen = false
			a.publishUI(changeSplitLayout)
		}
	})
	ui.Watch(sw.presetModalOpen.Get, func(open, _ bool) {
		if open {
			sw.presetName.Set(st.presetModalName)
			sw.presetErr.Set(st.presetModalErr)
			return
		}
		if st.presetModalOpen {
			st.presetModalOpen = false
			a.publishUI(changeSplitLayout)
		}
	})
	ui.Watch(sw.presetName.Get, func(name, _ string) {
		st.presetModalName = name
		if st.presetModalErr != "" {
			st.presetModalErr = ""
			sw.presetErr.Set("")
		}
	})
}

// mountSplit mounts the retained split window: it applies the dark cinema
// theme, installs the toast host and the window's signals, then builds the
// toolbar, surface, picker and preset modal once.
func (a *app) mountSplit(w *windowSignals) {
	applyAPTVTheme(w, true)
	a.mountToastFor(w)
	ui.Current().Root().Style(s.Background(s.Hex("#0B0C0E")))
	st := a.splitState()
	sw := a.newSplitWindowUI(w, st)
	a.mountSplitPolling(w, sw)
	a.watchSplitWindowUI(w, sw)
	a.bindSplitWindowShortcuts(w, sw, st)
	ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
		a.mountSplitToolbar(w, sw, st)
		a.mountSplitSurface(w, sw, st)
	})
	a.mountSplitPicker(w, sw, st)
	a.mountSplitPresetModal(w, sw, st)
	ui.OnCleanup(func() {
		sw.disarmPresetConfirm()
		// Release embedded platform native.View surfaces while e.nodes is still
		// alive (before MyGo's engine.close clears it and fires win.OnClosed).
		v, ok := splitStates.Load(a)
		if !ok {
			return
		}
		cur := v.(*splitWindowState)
		for i := range cur.slots {
			slot := &cur.slots[i]
			if !isPlatformNativeViewSurface(slot.nativeSurf) {
				continue
			}
			if surf := detachSplitSlotNativeSurface(slot); surf != nil {
				surf.Stop()
				_ = surf.Close()
			}
		}
	})
}

// bindSplitWindowShortcuts wires Escape (with its exact overlay precedence), 1-9 audio focus,
// M global mute, L layout cycle, P presets, Space/F zoom, and Enter single-player in the window
// scope. Escape is a window shortcut rather than a focused-element poll so a focused tile button,
// the picker's search field, or a just-closed overlay never swallows it. Every shortcut stands
// down while a text field or the picker owns the keyboard.
func (a *app) bindSplitWindowShortcuts(w *windowSignals, sw *splitWindowUI, st *splitWindowState) {
	c := ui.Current()
	ui.Shortcut(0, ui.KeyEscape, func() {
		if c.ShortcutRepeated() {
			return
		}
		// Exact precedence: picker -> preset modal/popover -> clear confirm ->
		// zoom -> native fullscreen -> close window.
		if st.pickerSlot >= 0 {
			if a.clearSplitPickerQueryIfNonEmpty(w, sw, st) {
				return
			}
			a.closeSplitPicker()
			return
		}
		if st.presetModalOpen {
			a.closeSplitPresetModal(st)
			return
		}
		if st.presetMenuOpen {
			if sw.presetConfirmArmed() {
				sw.disarmPresetConfirm()
				return
			}
			st.presetMenuOpen = false
			a.publishUI(changeSplitLayout)
			return
		}
		if st.clearConfirmOpen {
			st.clearConfirmOpen = false
			a.publishUI(changeSplitLayout)
			return
		}
		if a.exitSplitZoom(st) {
			return
		}
		// Fullscreen is a layer above the tile layout: Escape leaves it before
		// it can close the whole multi-view window, matching the player.
		if splitWindowFullScreenExit(a) {
			return
		}
		a.closeSplitWindow()
	})
	for i := 0; i < maxSplitSlots; i++ {
		slot := i
		ui.Shortcut(0, splitDigitKeys[slot], func() {
			if c.ShortcutRepeated() {
				return
			}
			// The open picker owns the keyboard: number keys type into its
			// search field instead of moving the background audio focus.
			if c.FocusTakesText() || st.pickerSlot >= 0 || st.presetModalOpen {
				return
			}
			if slot >= splitLayoutSlotCount(st.layoutMode) || st.slots[slot].channel == nil {
				return
			}
			st.clearConfirmOpen = false
			st.presetMenuOpen = false
			if st.zoomedSlot >= 0 {
				// While zoomed, a number key switches the zoomed picture so
				// the sound never comes from a hidden tile.
				a.enterSplitZoom(st, slot)
			} else {
				a.focusSplitSlot(slot)
			}
		})
	}
	ui.Shortcut(0, ui.KeyM, func() {
		if c.ShortcutRepeated() {
			return
		}
		if c.FocusTakesText() || st.pickerSlot >= 0 || st.presetModalOpen {
			return
		}
		st.clearConfirmOpen = false
		st.presetMenuOpen = false
		a.toggleSplitGlobalMute()
	})
	ui.Shortcut(0, ui.KeyL, func() {
		if c.ShortcutRepeated() {
			return
		}
		if c.FocusTakesText() || st.pickerSlot >= 0 || st.presetModalOpen {
			return
		}
		st.clearConfirmOpen = false
		st.presetMenuOpen = false
		a.toggleSplitLayoutMode()
	})
	ui.Shortcut(0, ui.KeyP, func() {
		if c.ShortcutRepeated() {
			return
		}
		if c.FocusTakesText() || st.pickerSlot >= 0 || st.presetModalOpen {
			return
		}
		st.clearConfirmOpen = false
		st.presetMenuOpen = !st.presetMenuOpen
		a.publishUI(changeSplitLayout)
	})
	zoomActive := func() bool {
		return !c.FocusTakesText() && st.pickerSlot < 0 && !st.presetModalOpen &&
			!st.presetMenuOpen && !st.clearConfirmOpen
	}
	for _, key := range []ui.Key{ui.KeySpace, ui.KeyF} {
		ui.Shortcut(0, key, func() {
			if c.ShortcutRepeated() || !zoomActive() {
				return
			}
			active := st.activeSlot
			if active >= 0 && active < splitLayoutSlotCount(st.layoutMode) && st.slots[active].channel != nil {
				a.toggleSplitZoom(active)
			}
		})
	}
	ui.Shortcut(0, ui.KeyEnter, func() {
		if c.ShortcutRepeated() {
			return
		}
		if c.FocusTakesText() || st.pickerSlot >= 0 || st.clearConfirmOpen || st.presetModalOpen || st.presetMenuOpen {
			return
		}
		a.openSplitSlotInPlayer(st.activeSlot)
	})
	moveTileFocus2D := func(dRow, dCol int) {
		if c.ShortcutRepeated() || !zoomActive() {
			return
		}
		if dCol != 0 && i18n.IsRTL(w.appearance.resolvedLang.Peek()) {
			dCol = -dCol
		}
		target := splitNavigate2DSlot(st, dRow, dCol)
		if target < 0 {
			return
		}
		if st.zoomedSlot >= 0 {
			a.enterSplitZoom(st, target)
		} else {
			a.focusSplitSlot(target)
		}
	}
	ui.Shortcut(0, ui.KeyUp, func() { moveTileFocus2D(-1, 0) })
	ui.Shortcut(0, ui.KeyDown, func() { moveTileFocus2D(1, 0) })
	ui.Shortcut(0, ui.KeyLeft, func() { moveTileFocus2D(0, -1) })
	ui.Shortcut(0, ui.KeyRight, func() { moveTileFocus2D(0, 1) })
	ui.Shortcut(0, ui.KeyF11, func() {
		goos := splitWindowGOOS()
		if goos == "darwin" || c.ShortcutRepeated() || !zoomActive() {
			return
		}
		if splitWindowMenuOwnsF11(a, goos) {
			return
		}
		splitWindowFullScreenToggle(a)
	})
}

func splitGridDimensions(mode string) (cols, rows int) {
	switch mode {
	case splitLayout2x1:
		return 2, 1
	case splitLayout3x2:
		return 3, 2
	case splitLayout3x3:
		return 3, 3
	case splitLayoutGrid:
		return 2, 2
	default:
		return 0, 0
	}
}

// splitNavigate2DSlot computes the next populated visible slot in 2D direction
// (dRow, dCol) across all five split layouts (2x1, 1+3 mainSub, 2x2, 3x2, 3x3).
func splitNavigate2DSlot(s *splitWindowState, dRow, dCol int) int {
	if s == nil || (dRow == 0 && dCol == 0) {
		return -1
	}
	visible := splitLayoutSlotCount(s.layoutMode)
	if visible <= 0 {
		return -1
	}
	cur := s.activeSlot
	if s.zoomedSlot >= 0 && s.zoomedSlot < visible && s.slots[s.zoomedSlot].channel != nil {
		cur = s.zoomedSlot
	}
	if cur < 0 || cur >= visible || s.slots[cur].channel == nil {
		for i := 0; i < visible; i++ {
			if s.slots[i].channel != nil {
				return i
			}
		}
		return -1
	}
	if s.layoutMode == splitLayoutMainSub {
		if cur == 0 {
			if dCol > 0 {
				for i := 1; i < visible; i++ {
					if s.slots[i].channel != nil {
						return i
					}
				}
			}
			return -1
		}
		if dCol < 0 {
			if s.slots[0].channel != nil {
				return 0
			}
			return -1
		}
		if dCol > 0 {
			return -1
		}
		subRow := cur - 1
		for r := subRow + dRow; r >= 0 && r < 3; r += dRow {
			if s.slots[1+r].channel != nil {
				return 1 + r
			}
		}
		return -1
	}
	cols, rows := splitGridDimensions(s.layoutMode)
	if cols <= 0 || rows <= 0 {
		return -1
	}
	curRow, curCol := cur/cols, cur%cols
	for r, c := curRow+dRow, curCol+dCol; r >= 0 && r < rows && c >= 0 && c < cols; r, c = r+dRow, c+dCol {
		cand := r*cols + c
		if cand < visible && s.slots[cand].channel != nil {
			return cand
		}
	}
	bestSlot, bestDist := -1, cols+rows+1
	if dRow != 0 {
		for r := curRow + dRow; r >= 0 && r < rows; r += dRow {
			for c := 0; c < cols; c++ {
				cand := r*cols + c
				if cand >= visible || s.slots[cand].channel == nil {
					continue
				}
				dist := c - curCol
				if dist < 0 {
					dist = -dist
				}
				if dist < bestDist {
					bestSlot, bestDist = cand, dist
				}
			}
			if bestSlot >= 0 {
				return bestSlot
			}
		}
	}
	if dCol != 0 {
		for c := curCol + dCol; c >= 0 && c < cols; c += dCol {
			for r := 0; r < rows; r++ {
				cand := r*cols + c
				if cand >= visible || s.slots[cand].channel == nil {
					continue
				}
				dist := r - curRow
				if dist < 0 {
					dist = -dist
				}
				if dist < bestDist {
					bestSlot, bestDist = cand, dist
				}
			}
			if bestSlot >= 0 {
				return bestSlot
			}
		}
	}
	return -1
}

// toggleSplitLayoutMode cycles through the five layouts in toolbar order.
func (a *app) toggleSplitLayoutMode() {
	s := a.splitState()
	idx := splitLayoutModeIndex(s.layoutMode)
	a.setSplitLayoutMode(splitLayoutModes[(idx+1)%len(splitLayoutModes)])
}

// splitDigitKeys maps slot 0..8 to the 1..9 keys.
var splitDigitKeys = [maxSplitSlots]ui.Key{ui.Key1, ui.Key2, ui.Key3, ui.Key4, ui.Key5, ui.Key6, ui.Key7, ui.Key8, ui.Key9}

// splitWindowGOOS, splitWindowMenuOwnsF11, splitWindowFullScreenToggle, and
// splitWindowFullScreenExit coordinate Split window fullscreen shortcuts across
// platforms and remain injectable for deterministic headless tests.
var (
	splitWindowGOOS       = func() string { return runtime.GOOS }
	splitWindowMenuOwnsF11 = func(a *app, goos string) bool {
		v, ok := windowManagers.Load(a)
		if !ok {
			return false
		}
		m, _ := v.(*windowManager)
		if m == nil {
			return false
		}
		return m.menuOwnsPlayerF11(goos)
	}
	splitWindowFullScreenToggle = func(a *app) bool {
		v, ok := windowManagers.Load(a)
		if !ok {
			return false
		}
		m, _ := v.(*windowManager)
		if m == nil {
			return false
		}
		return m.toggleSplitWindowFullScreen()
	}
	splitWindowFullScreenExit = func(a *app) bool {
		v, ok := windowManagers.Load(a)
		if !ok {
			return false
		}
		m, _ := v.(*windowManager)
		if m == nil {
			return false
		}
		return m.exitSplitWindowFullScreen()
	}
)

// closeSplitWindow asks window.go to close the native window when its hook is wired, and always
// tears down the slots so no relay or native player outlives the window.
func (a *app) closeSplitWindow() {
	a.dispatchMu.RLock()
	closeFn := a.closeSplitFn
	a.dispatchMu.RUnlock()
	if closeFn != nil {
		closeFn()
	}
	a.closeSplitRuntime()
}

// closeSplitRuntime stops and closes every slot's native player and relay session, retires the
// window generation so late startup callbacks cannot attach to any later window, and drops the
// state from splitStates. The startup token counter is intentionally not reset: a reopened
// runtime keeps allocating fresh tokens from the same process-wide sequence.
func (a *app) closeSplitRuntime() {
	// During app shutdown the process is about to exit: wait — bounded — for
	// every in-flight split native teardown (whether released by this close or
	// by an earlier pane/layout switch or window close) so process exit cannot
	// race a closing engine. A user closing the window outside shutdown still
	// returns to the UI thread immediately.
	if a.isShuttingDown() && a.hasDispatcher() {
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), splitNativeTeardownWaitLimit)
			waitSplitNativeTeardown(ctx)
			cancel()
		}()
	}
	v, ok := splitStates.LoadAndDelete(a)
	if !ok {
		return
	}
	s := v.(*splitWindowState)
	s.windowGen = nextSplitWindowGen()
	s.cancelPickerAllJobs()
	s.cancelPresetApplyJob()
	s.cancelPresetMutateJob()
	var surfaces []nativePlayerSurface
	for i := range s.slots {
		slot := &s.slots[i]
		slot.startID = 0
		// Unsubscribe synchronously so no snapshot can reach a dead window;
		// the engines themselves stop and close off the UI thread below.
		if surf := detachSplitSlotNativeSurface(slot); surf != nil {
			surfaces = append(surfaces, surf)
		}
		stopSplitSlotAuxResources(slot)
		slot.channel = nil
		slot.trustedLocalFile = false
		slot.browserCookies = nil
		slot.browserCookieKey = ""
		slot.loading = false
		slot.errMsg = ""
		slot.powerPaused = false
	}
	if len(surfaces) > 0 {
		// Headless runtimes (no UI thread to protect) release inline so the
		// caller observes a fully released window.
		a.teardownSplitNativeSurfaces(surfaces)
	}
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
	s.pickerSource = 0
	s.clearConfirmOpen = false
	s.zoomedSlot = -1
	s.pauseOthersOnZoom = false
	s.presetMenuOpen = false
	s.presetModalOpen = false
	s.presetModalName = ""
	s.presetModalID = ""
	s.presetModalErr = ""
	a.clearDeferredSplitAudioHandoff(s)
	s.pickerAll = nil
	s.pickerFiltered = nil
	s.pickerFilterValid = false
	s.pickerSourceKey = splitPickerSourceKey{}
	s.pickerSearchText = nil
	s.pickerFilterKey = ""
	a.restoreMainPlayerAudioAfterSplit(s)
	a.syncDesktopDisplayAwake()
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// restoreMainPlayerAudioAfterSplit unmutes the single player when the split
// window muted it, so emptying or closing the split never leaves silence.
// This is Split releasing its own automatic mute rather than a user unmute on
// the main player, so it must not call notifyMainPlayerUnmuted (which would
// force s.globalMuted = true whenever a replay or zoom-paused tile is still
// attached).
func (a *app) restoreMainPlayerAudioAfterSplit(s *splitWindowState) {
	if s == nil || !s.mutedMainPlayerBySplit {
		return
	}
	s.mutedMainPlayerBySplit = false
	if a.player.muted {
		a.player.muted = false
		a.notifyTrayStateChanged()
		a.applyPlayerEngineAudio(false, true)
	}
}

// seedSplitSlotFromCurrentPlayer fills slot 0 with the main player's channel metadata the first
// time the window opens. It deliberately does not start playback or disturb the main player.
func (a *app) seedSplitSlotFromCurrentPlayer() {
	s := a.splitState()
	if s.seeded {
		return
	}
	s.seeded = true
	if s.slots[0].channel != nil {
		return
	}
	ch := a.player.channel
	if ch == nil {
		return
	}
	slot := &s.slots[0]
	a.setSplitSlotChannel(slot, a.player.configID, ch, a.player.activeRoute)
	slot.trustedLocalFile = a.player.trustedLocalFile && a.player.activeRoute == 0
	a.captureSplitSlotBrowserCookies(slot, slot.routeChannel())
	s.activeSlot = 0
	if _, refused := a.splitSlotLocalOriginGate(a.findConfigByID(slot.configID), slot.routeChannel(), slot.configID, slot.streamURL, slot.isTrustedLocalRoute()); refused {
		a.refuseSplitLocalOrigin(s, 0)
	}
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// splitAspectIndex maps the app's aspect preference onto the native surface's framing index
// (0=自适应/contain, 1=16:9, 2=铺满/cover, 3=4:3), exactly as the single-player window's
// applyAspectPreference does, so a split tile frames its picture like the main player.
func splitAspectIndex(aspect string) int {
	switch strings.TrimSpace(aspect) {
	case "16:9":
		return 1
	case "铺满":
		return 2
	case "4:3":
		return 3
	default:
		return 0
	}
}

// splitLayoutSlotCount reports how many tiles the layout mode shows. It is the single source of
// truth for every active-slot bound in the window; unknown modes report 0.
func splitLayoutSlotCount(mode string) int {
	switch mode {
	case splitLayout2x1:
		return 2
	case splitLayoutMainSub, splitLayoutGrid:
		return 4
	case splitLayout3x2:
		return 6
	case splitLayout3x3:
		return 9
	}
	return 0
}

// splitSlotCompact reports whether slot idx should collapse secondary overlay actions into an
// overflow menu based on its layout width share at winW.
func splitSlotCompact(layoutMode string, idx int, winW float32) bool {
	switch layoutMode {
	case splitLayoutMainSub:
		return idx > 0 && winW < splitMainSubCompactWidth
	case splitLayout2x1:
		return winW < splitGrid2CompactWidth
	case splitLayout3x2, splitLayout3x3:
		return winW < splitGridDenseCompactWidth
	default:
		return winW < splitGridCompactWidth
	}
}

// splitRelaySessionCount reports how many visible tiles currently run an FFmpeg-backed relay
// session, so the toolbar can warn before six or nine transmuxers saturate the machine.
func splitRelaySessionCount(s *splitWindowState) int {
	if s == nil {
		return 0
	}
	count := 0
	for i := 0; i < splitLayoutSlotCount(s.layoutMode); i++ {
		if s.slots[i].relaySess != nil {
			count++
		}
	}
	return count
}

// splitPopulatedCount reports how many visible split slots currently hold a channel. Hidden
// capacity beyond the active layout is never counted.
func splitPopulatedCount(s *splitWindowState) int {
	if s == nil {
		return 0
	}
	visible := splitLayoutSlotCount(s.layoutMode)
	n := 0
	for i := 0; i < visible; i++ {
		if s.slots[i].channel != nil {
			n++
		}
	}
	return n
}

// splitI18nFormat returns a binding of one formatted translation, following
// the window's language.
func splitI18nFormat(w *windowSignals, format string, args ...any) func() string {
	return func() string { return i18n.Tf(string(w.appearance.resolvedLang.Get()), format, args...) }
}

// mountSplitToolbar builds the unified hidden-inset dark titlebar with the layout switcher,
// interactive audio-focus readout, calm mute pill, guarded clear-all control and preset anchor.
func splitToolbarBadge[V ui.StringValue](bg, iconColor s.Color, svg *ui.SVG, tip V) {
	ui.Box().
		Style(
			s.Width(24), s.Height(24), s.Radius(6),
			s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
			s.Background(bg),
		).
		Label(tip).
		Tooltip(tip).
		Children(func() {
			ui.Icon(svg).Style(s.FontSize(13), s.TextColor(iconColor))
		})
}

func splitToolbarPillWidth(narrow func() bool, padX float32) s.Attr {
	return s.Dynamic(func() s.Attr {
		if narrow() {
			return s.Width(26)
		}
		return s.PaddingX(padX)
	})
}

func splitToolbarNeutralPill(tk *theme.Tokens, hoverAlpha, pressAlpha float32, pressedFill s.Color) s.Attr {
	return s.Of(
		s.Background(tk.FillTertiary),
		s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.08)),
		s.Hover(s.Background(tk.FillSecondary), s.BorderColor(s.RGBA(255, 255, 255, hoverAlpha))),
		s.Pressed(s.Background(pressedFill), s.BorderColor(s.RGBA(255, 255, 255, pressAlpha))),
	)
}

func splitTileCard(gap, padBottom float32, body func()) {
	ui.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill),
		s.Align(s.Center), s.Justify(s.Center), s.Gap(gap),
		s.Padding(6, 10, padBottom, 10),
	).Children(body)
}

func (a *app) mountSplitToolbar(w *windowSignals, sw *splitWindowUI, st *splitWindowState) {
	tr := trFunc(w)
	lang := func() string { return string(w.appearance.resolvedLang.Get()) }
	barHeight := func() float32 { return max(resolvedTitleBarHeight(w.titleBar.Get()), 46) }
	insets := func() (float32, float32) {
		bar := w.titleBar.Get()
		left, right := titleBarEdgeInsets(lobeLangDirection(lang()), bar, true)
		return max(max(left, bar.Left)+8, 14), max(max(right, bar.Right)+8, 14)
	}
	availWidth := func() float32 {
		padL, padR := insets()
		return w.size.Get().Width - padL - padR
	}
	narrow := func() bool { return availWidth() < splitNarrowToolbarWidth }
	gap := func() float32 {
		if narrow() {
			return 6
		}
		return 10
	}

	var clearBtn, presetsBtn ui.Element
	ui.Row().
		Style(
			s.Width(s.Fill), s.NoShrink(true),
			s.Dynamic(func() s.Attr {
				padL, padR := insets()
				return s.Of(
					s.Height(barHeight()),
					s.Padding(0, padR, 0, padL),
					s.Gap(gap()),
					s.Align(s.Center),
					s.Background(s.Hex("#111215")),
				)
			}),
		).
		DragWindow().
		Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Shrink(1), s.MinWidth(0)).Children(func() {
				ui.Icon(lucide.Grid2X2()).Style(
					s.FontSize(15),
					s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
				)
				ui.Text(tr("多画面分屏")).Style(
					s.FontSize(13.5), s.FontWeight(600), s.SingleLine(true), s.Shrink(1), s.MinWidth(0),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
				)
			})

			// Five layouts fit as a segmented pill on wide windows. Below
			// splitLayoutMenuWidth they collapse into one dropdown so the audio
			// readout, presets, mute and clear controls never clip (BUG-066 class).
			ui.Show(func() bool { return availWidth() < splitLayoutMenuWidth }, func() {
				layoutBtn := ui.ButtonBase().
					Style(
						s.Height(24), s.PaddingX(8), s.Radius(999), s.Gap(5),
						s.Align(s.Center), s.NoShrink(true),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							return s.Of(
								s.Background(tk.FillTertiary),
								s.BorderWidth(1),
								s.BorderColor(s.RGBA(255, 255, 255, 0.08)),
							)
						}),
					).
					KeepFocus().
					Label(tr("分屏布局")).
					Tooltip(func() string {
						return i18n.T(lang(), "分屏布局") + " " + i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Get(), "(L)")
					})
				layoutBtn.Children(func() {
					ui.Icon(lucide.LayoutGrid()).Style(
						s.FontSize(13), s.NoShrink(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
					)
					ui.Text(func() string {
						// Read the window's projection, not the canonical field:
						// a menu, the L shortcut or a preset change publishes it,
						// and this label must follow.
						return i18n.T(lang(), splitLayoutTags[splitLayoutModeIndex(w.split.layoutMode.Get())])
					}).Style(
						s.FontSize(12), s.FontWeight(500), s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
					)
					ui.Icon(lucide.ChevronDown()).Style(
						s.FontSize(12), s.NoShrink(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
					)
				})
				layoutBtn.Menu(func(m *ui.Menu) {
					for i, mode := range splitLayoutModes {
						mode := mode
						m.Item(i18n.T(lang(), splitLayoutTags[i])).
							Radio(st.layoutMode == mode).
							OnClick(func() {
								st.clearConfirmOpen = false
								a.setSplitLayoutMode(mode)
							})
					}
				})
			}, func() {
				seg := action.Segmented(sw.layoutIdx, make([]string, len(splitLayoutTags)), action.SegmentedProps{
					Variant: action.SegmentedFilled,
					Size:    theme.Small,
					LabelAt: func(i int) string { return i18n.T(lang(), splitLayoutLabels[i]) },
				})
				seg.Style(s.NoShrink(true)).Label(tr("分屏布局"))
				seg.Tooltip(func() string {
					return i18n.T(lang(), "分屏布局") + " " + i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Get(), "(L)")
				})
			})

			ui.Box().Style(s.Grow(1), s.MinWidth(0))

			presetsBtn = ui.ButtonBase().
				Style(
					s.Height(24), s.Radius(999), s.Gap(5), s.Align(s.Center), s.NoShrink(true),
					s.Cursor(s.CursorPointer), splitToolbarPillWidth(narrow, 9),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if sw.presetMenuOpen.Get() {
							return s.Of(
								s.Background(splitPickerSelectedFill),
								s.BorderWidth(1), s.BorderColor(splitPickerSelectedBorder),
							)
						}
						return splitToolbarNeutralPill(tk, 0.12, 0.12, tk.FillSecondary)
					}),
				).
				KeepFocus().
				Label(tr("分屏预设")).
				Tooltip(func() string {
					return i18n.T(lang(), "分屏预设") + " " + i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Get(), "(P)")
				})
			presetsBtn.Children(func() {
				ui.Icon(lucide.BookmarkPlus()).Style(
					s.FontSize(13), s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if sw.presetMenuOpen.Get() {
							return s.TextColor(splitGlassActiveInk)
						}
						return s.TextColor(tk.TextSecondary)
					}),
				)
				ui.Show(func() bool { return !narrow() }, func() {
					ui.Text(tr("分屏预设")).Style(
						s.FontSize(12), s.FontWeight(500), s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
					)
				})
			})
			presetsBtn.OnClick(func() {
				st.clearConfirmOpen = false
				st.presetMenuOpen = !st.presetMenuOpen
				a.publishUI(changeSplitLayout)
			})

			ui.Show(func() bool { return splitLayoutSlotCount(w.split.layoutMode.Get()) >= 6 }, func() {
				// Subtle non-blocking badge: the high-density layout automatically
				// trades enhancement filters and decoder memory for stability.
				splitToolbarBadge(s.RGBA(96, 165, 250, 0.12), splitGlassActiveInk, lucide.MemoryStick(), tr("低内存解码模式已启用"))
			})
			ui.Show(func() bool { return sw.relaySessions.Get() >= 4 }, func() {
				splitToolbarBadge(s.RGBA(245, 158, 11, 0.14), splitMuteActiveIcon, lucide.TriangleAlert(), func() string {
					return i18n.Tf(lang(), "增强转发会话：%d（CPU 占用可能较高）", sw.relaySessions.Get())
				})
			})

			// Keep long translations inside the toolbar by giving the readout the only
			// flexible width in the row: it keeps its words and its Label, and gives up
			// letters and then the whole word under pressure instead of pushing 清空全部
			// past the edge (BUG-066).
			readout := ui.ButtonBase().
				Style(
					s.Height(24), s.PaddingX(8), s.Radius(999), s.Gap(5),
					s.Align(s.Center), s.NoShrink(false), s.MinWidth(0), s.Shrink(1),
					s.Dynamic(func() s.Attr {
						if sw.populated.Get() > 0 {
							return s.Cursor(s.CursorPointer)
						}
						return s.Cursor(s.CursorDefault)
					}),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if sw.liveAudio.Get() {
							return s.Of(
								s.Background(splitReadoutLiveFill),
								s.BorderWidth(1), s.BorderColor(splitReadoutLiveBorder),
								s.Hover(s.Background(splitReadoutLiveHover), s.BorderColor(splitReadoutLiveBorder)),
								s.Pressed(s.Background(splitReadoutLiveHover), s.BorderColor(splitReadoutLiveBorder)),
							)
						}
						if sw.populated.Get() > 0 {
							return splitToolbarNeutralPill(tk, 0.14, 0.14, tk.FillSecondary)
						}
						return s.Of(
							s.Background(tk.FillTertiary),
							s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.08)),
						)
					}),
				).
				KeepFocus().
				Disabled(func() bool { return sw.populated.Get() == 0 }).
				Label(splitAudioReadoutText(w, sw, st)).
				Tooltip(func() string {
					return i18n.T(lang(), "发声") + " " + i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Get(), "(1–9)")
				})
			readout.Children(func() {
				ui.Icon(func() *ui.SVG {
					if sw.liveAudio.Get() {
						return lucide.Volume2()
					}
					return lucide.VolumeX()
				}).Style(
					s.FontSize(13), s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						switch {
						case sw.liveAudio.Get():
							return s.TextColor(splitGlassActiveInk)
						case sw.populated.Get() > 0:
							return s.TextColor(tk.TextSecondary)
						default:
							return s.TextColor(tk.TextTertiary)
						}
					}),
				)
				ui.Text(splitAudioReadoutText(w, sw, st)).Style(
					s.FontSize(12), s.FontWeight(500), s.SingleLine(true), s.MinWidth(0), s.Shrink(1),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if sw.liveAudio.Get() {
							return s.TextColor(s.Hex("#FFFFFF"))
						}
						return s.TextColor(tk.TextSecondary)
					}),
				)
			})
			readout.OnClick(func() {
				st.clearConfirmOpen = false
				a.handleSplitAudioReadoutClick()
			})

			muteLabel := func() string {
				if sw.w.split.globalMuted.Get() {
					return i18n.T(lang(), "取消静音")
				}
				return i18n.T(lang(), "静音全部")
			}
			muteBtn := ui.ButtonBase().
				Style(
					s.Height(24), s.Radius(999), s.Gap(5), s.Align(s.Center), s.NoShrink(true),
					splitToolbarPillWidth(narrow, 10),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if sw.w.split.globalMuted.Get() {
							return s.Of(
								s.Background(splitMuteActiveFill),
								s.BorderWidth(1), s.BorderColor(splitMuteActiveBorder),
								s.Hover(s.Background(splitMuteActiveHover), s.BorderColor(splitMuteActiveBorder)),
								s.Pressed(s.Background(splitMuteActiveHover), s.BorderColor(splitMuteActiveBorder)),
							)
						}
						return splitToolbarNeutralPill(tk, 0.12, 0.14, tk.Fill)
					}),
				).
				KeepFocus().
				Label(muteLabel).
				Tooltip(func() string {
					return muteLabel() + " " + i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Get(), "(M)")
				})
			muteBtn.Children(func() {
				ui.Icon(func() *ui.SVG {
					if sw.w.split.globalMuted.Get() {
						return lucide.VolumeX()
					}
					return lucide.Volume2()
				}).Style(
					s.FontSize(13), s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if sw.w.split.globalMuted.Get() {
							return s.TextColor(splitMuteActiveIcon)
						}
						return s.TextColor(tk.TextSecondary)
					}),
				)
				ui.Show(func() bool { return !narrow() }, func() {
					ui.Text(muteLabel).Style(
						s.FontSize(12), s.FontWeight(500), s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr {
							if sw.w.split.globalMuted.Get() {
								return s.TextColor(s.Hex("#FFFFFF"))
							}
							return s.TextColor(tk.Text)
						}),
					)
				})
			})
			muteBtn.OnClick(func() {
				st.clearConfirmOpen = false
				a.toggleSplitGlobalMute()
			})

			clearBtn = ui.ButtonBase().
				Style(
					s.Height(24), s.Radius(999), s.Gap(4), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
					splitToolbarPillWidth(narrow, 8),
					s.Dynamic(func() s.Attr {
						if sw.populated.Get() > 0 {
							return s.Cursor(s.CursorPointer)
						}
						return s.Cursor(s.CursorDefault)
					}),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						switch {
						case sw.populated.Get() == 0:
							return s.Of(s.Background(s.Transparent), s.BorderWidth(1), s.BorderColor(s.Transparent))
						case sw.clearConfirm.Get():
							return s.Of(
								s.Background(splitDangerPillFill),
								s.BorderWidth(1), s.BorderColor(splitDangerPillBorder),
							)
						default:
							return s.Of(
								s.Background(s.Transparent),
								s.BorderWidth(1), s.BorderColor(s.Transparent),
								s.Hover(s.Background(tk.FillSecondary)),
								s.Pressed(s.Background(tk.FillSecondary)),
							)
						}
					}),
				).
				KeepFocus().
				Disabled(func() bool { return sw.populated.Get() == 0 }).
				Label(tr("清空全部")).
				Tooltip(tr("清空全部"))
			clearBtn.Children(func() {
				clearInk := func(tk *theme.Tokens) s.Color {
					switch {
					case sw.populated.Get() == 0:
						return tk.TextDisabled
					case sw.clearConfirm.Get():
						return s.Hex("#FFFFFF")
					default:
						return tk.Text
					}
				}
				ui.Icon(lucide.Trash2()).Style(
					s.FontSize(13), s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(clearInk(tk)) }),
				)
				ui.Show(func() bool { return !narrow() }, func() {
					ui.Text(tr("清空全部")).Style(
						s.FontSize(12), s.FontWeight(500), s.SingleLine(true),
						theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(clearInk(tk)) }),
					)
				})
			})
			clearBtn.OnClick(func() {
				if sw.populated.Get() == 0 {
					return
				}
				st.presetMenuOpen = false
				st.clearConfirmOpen = !st.clearConfirmOpen
				a.publishUI(changeSplitLayout)
			})
		})

	ui.Popover(clearBtn, sw.clearConfirm, func(panel ui.Element) {
		panel.Style(s.Padding(10, 12), s.Gap(8), s.MinWidth(180))
		ui.Column().Style(s.Gap(8)).Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
				ui.Icon(lucide.TriangleAlert()).Style(
					s.FontSize(14), s.NoShrink(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(splitGlassDangerInk) }),
				)
				ui.Text(tr("清空全部")).Style(
					s.FontSize(12.5), s.FontWeight(600), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
				)
			})
			ui.Row().Style(s.Width(s.Fill), s.Justify(s.End), s.Gap(6)).Children(func() {
				action.Button(tr("取消"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).KeepFocus().OnClick(func() {
					sw.clearConfirm.Set(false)
				})
				confirm := ui.ButtonBase().
					Style(
						s.Height(24), s.PaddingX(10), s.Radius(6),
						s.Align(s.Center), s.Justify(s.Center),
						s.Cursor(s.CursorPointer),
						s.Background(splitDangerPillFill),
						s.BorderWidth(1), s.BorderColor(splitDangerPillBorder),
						s.Hover(s.Background(splitDangerPillHover), s.BorderColor(splitDangerPillBorder)),
						s.Pressed(s.Background(splitDangerPillHover), s.BorderColor(splitDangerPillBorder)),
					).
					KeepFocus().
					Label(tr("清空"))
				confirm.Children(func() {
					ui.Text(tr("清空")).Style(s.FontSize(12), s.FontWeight(600), s.SingleLine(true), s.TextColor(s.Hex("#FFFFFF")))
				})
				confirm.OnClick(func() {
					sw.clearConfirm.Set(false)
					a.clearSplitSlots()
				})
			})
		})
	})

	a.mountSplitPresets(w, sw, st, presetsBtn)
	layout.Divider(layout.DividerProps{})
}

// splitAudioReadoutText is the toolbar's "当前发声" binding.
func splitAudioReadoutText(w *windowSignals, sw *splitWindowUI, st *splitWindowState) func() string {
	return func() string {
		_ = sw.liveAudio.Get()
		_ = sw.w.split.activeSlot.Get()
		if splitSlotAudible(st, st.activeSlot) {
			return i18n.Tf(string(w.appearance.resolvedLang.Get()), "当前发声：画面 %d", st.activeSlot+1)
		}
		return i18n.T(string(w.appearance.resolvedLang.Get()), "当前发声：无")
	}
}

// splitLayoutModes lists the toolbar dropdown/segment order: 2 tiles, 1+3, 2x2, 3x2 and 3x3.
// splitLayoutLabels are the settings-picker labels, splitLayoutTags the compact toolbar/preset
// tags, and all three arrays share an index so mode, label and index can never drift apart.
var splitLayoutModes = [5]string{
	splitLayout2x1, splitLayoutMainSub, splitLayoutGrid, splitLayout3x2, splitLayout3x3,
}

var splitLayoutLabels = [5]string{
	"2分屏", "主副分屏", "四宫格 (2×2)", "6分屏 (3×2)", "9分屏 (3×3)",
}

var splitLayoutTags = [5]string{
	"2分屏", "主副", "4分屏", "6分屏", "9分屏",
}

func splitLayoutModeIndex(mode string) int {
	for i, candidate := range splitLayoutModes {
		if candidate == mode {
			return i
		}
	}
	return 0
}

// splitLayoutTag resolves one layout's compact tag for the current language.
func splitLayoutTag(tr func(string) string, mode string) string {
	return tr(splitLayoutTags[splitLayoutModeIndex(mode)])
}

// mountSplitSurface lays out the zoomed single tile or the active layout's grid.
func (a *app) mountSplitSurface(w *windowSignals, sw *splitWindowUI, st *splitWindowState) {
	surface := ui.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.Padding(8), s.Gap(6),
		s.Background(s.Hex("#0B0C0E")),
	)
	surface.Children(func() {
		ui.Show(func() bool { return w.split.zoomedSlot.Get() >= 0 }, func() {
			ui.DynamicOn(func() int { return w.split.zoomedSlot.Get() }, func(idx int) {
				a.mountSplitSlotTile(w, sw, st, idx)
				// The bar floats over the zoomed tile, so it lives inside the
				// surface and its Absolute coordinates start below the toolbar.
				a.mountSplitZoomBar(w, sw, st)
			})
		}, func() {
			ui.DynamicOn(func() string { return w.split.layoutMode.Get() }, func(mode string) {
				a.mountSplitGrid(w, sw, st, mode)
			})
		})
	})
}

// mountSplitGrid mounts the active layout's tiles in reading order.
func (a *app) mountSplitGrid(w *windowSignals, sw *splitWindowUI, st *splitWindowState, mode string) {
	visible := splitLayoutSlotCount(mode)
	if visible <= 0 {
		return
	}
	switch mode {
	case splitLayoutMainSub:
		ui.Row().Style(s.Width(s.Fill), s.Grow(1), s.Gap(6)).Children(func() {
			ui.Column().Style(s.Grow(3), s.Height(s.Fill), s.Align(s.Stretch)).Children(func() {
				a.mountSplitSlotTile(w, sw, st, 0)
			})
			ui.Column().Style(s.Grow(1), s.Height(s.Fill), s.Gap(6), s.Align(s.Stretch)).Children(func() {
				for i := 1; i < visible; i++ {
					a.mountSplitSlotTile(w, sw, st, i)
				}
			})
		})
	default:
		cols, rows := 2, 2
		switch mode {
		case splitLayout2x1:
			cols, rows = 2, 1
		case splitLayout3x2:
			cols, rows = 3, 2
		case splitLayout3x3:
			cols, rows = 3, 3
		}
		a.mountSplitTileRows(w, sw, st, cols, rows)
	}
}

// mountSplitTileRows lays out rows x cols tiles in reading order.
func (a *app) mountSplitTileRows(w *windowSignals, sw *splitWindowUI, st *splitWindowState, cols, rows int) {
	ui.Column().Style(s.Width(s.Fill), s.Grow(1), s.Gap(6)).Children(func() {
		for row := 0; row < rows; row++ {
			base := row * cols
			ui.Row().Style(s.Width(s.Fill), s.Grow(1), s.Gap(6)).Children(func() {
				for col := 0; col < cols; col++ {
					a.mountSplitSlotTile(w, sw, st, base+col)
				}
			})
		}
	})
}

// mountSplitSlotTile mounts one live view with its overlay title, audio-focus marker, and
// compact controls. The audio-focus slot carries a calm cinema-blue border; every tile keeps
// the same 2px frame so moving focus never resizes the picture.
func (a *app) mountSplitSlotTile(w *windowSignals, sw *splitWindowUI, st *splitWindowState, idx int) {
	su := sw.slots[idx]
	tr := trFunc(w)
	tileTitle := splitI18nFormat(w, "画面 %d", idx+1)

	// Drag-swap: every visible tile is a drop target (empty tiles included), and
	// only populated tiles are drag sources. The 4-DIP drag threshold keeps plain
	// clicks and double-clicks intact. A drop moves the live slot structs, so
	// startID, surface, relay session and snapshot all travel with the picture
	// and neither stream restarts.
	attachInteractions := func(el ui.Element) {
		el.OnClick(func() {
			st.clearConfirmOpen = false
			if su.present.Peek() {
				a.focusSplitSlot(idx)
			} else {
				a.openSplitPicker(idx)
			}
		})
		el.OnPointer(func(ev ui.PointerEvent) {
			if ev.Kind == ui.PointerPress && ev.Clicks == 2 && su.present.Peek() {
				a.toggleSplitZoom(idx)
			}
		})
		// MyGo ends a value drag on any button's release, and the drop that
		// follows would swap the tiles. A press of another button during a
		// drag cancels that drop: only the primary button's release completes
		// a tile drag, and the next drag starts clean.
		el.ObserveInput(func(ev ui.InputEvent) {
			if (ev.Kind == ui.InputPointerDown || ev.Kind == ui.InputPointerUp) && ev.Button != 0 && sw.dragActive {
				sw.dragSuppressDrop = true
			}
		})
		el.OnDragging(func(dragging bool) {
			sw.dragActive = dragging
			if dragging {
				sw.dragSuppressDrop = false
			}
		})
		el.DragFrom(func() any {
			if w.split.zoomedSlot.Get() != -1 || !su.present.Get() {
				return nil
			}
			return splitSlotDragPayload{fromIdx: idx}
		})
		el.OnDrop(func(payload splitSlotDragPayload, _ ui.Point) {
			if payload.fromIdx != idx && !sw.dragSuppressDrop {
				a.swapSplitSlots(payload.fromIdx, idx)
			}
		})
		el.OnDragOver(func(payload splitSlotDragPayload, over bool) {
			if payload.fromIdx != idx {
				su.draggingOver.Set(over)
			}
		})
	}

	tile := ui.Box().
		Style(
			s.Grow(1), s.Height(s.Fill), s.Overflow(s.Clip), s.Radius(8),
			s.Background(s.Hex("#0F1116")), s.Cursor(s.CursorPointer),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				width, color := float32(2), splitTileIdleBorder
				if idx < splitLayoutSlotCount(w.split.layoutMode.Get()) &&
					w.split.activeSlot.Get() == idx && su.present.Get() {
					if w.split.globalMuted.Get() {
						color = splitTileMutedActiveBorder
					} else {
						color = splitTileActiveBorder
					}
				}
				if su.draggingOver.Get() {
					color = splitTileDropBorder
				} else if !su.present.Get() && su.hovered.Get() {
					color = splitTileEmptyHoverBorder
				}
				return s.Of(s.BorderWidth(width), s.BorderColor(color))
			}),
		).
		Label(tileTitle)
	tileSize := tile.Size()
	attachInteractions(tile)
	tile.OnHover(func(in bool) { su.hovered.Set(in) })
	tile.ContextMenu(func(m *ui.Menu) { a.buildSplitTileMenu(m, st, idx) })

	tile.Children(func() {
		ui.Show(func() bool { return su.draggingOver.Get() }, func() {
			ui.Box().Style(
				s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill),
				s.Background(splitTileDropFill),
			)
		})
		ui.DynamicOn(func() splitTileMode { return su.mode.Get() }, func(mode splitTileMode) {
			switch mode {
			case splitTileModeRelay:
				ui.DynamicOn(func() splitRelayVideoKey {
					return splitRelayVideoKey{vp: su.vp.Get(), aspect: su.aspect.Get()}
				}, func(key splitRelayVideoKey) {
					if key.vp == nil {
						return
					}
					aspect := a.settings.defaultAspect
					ratio := fixedPlayerAspectRatio(key.aspect)
					if ratio == 0 {
						ui.Video(key.vp).Fit(splitVideoFit(aspect)).
							Style(s.Width(s.Fill), s.Height(s.Fill))
						return
					}
					// Bounds are committed after layout; the size reader follows a
					// window resize or layout change, so the video fits its new tile.
					ui.Box().Style(
						s.Width(s.Fill), s.Height(s.Fill),
						s.Align(s.Center), s.Justify(s.Center),
					).Children(func() {
						ui.Video(key.vp).Fit(ui.FillBox).Style(s.Dynamic(func() s.Attr {
							b := tileSize.Get()
							w, h := fitPlayerAspect(max(0, b.Width-4), max(0, b.Height-4), ratio)
							return s.Of(s.Width(w), s.Height(h))
						}))
					})
				})
			case splitTileModeNative:
				ui.DynamicOn(func() splitNativeSurfaceKey {
					return splitNativeSurfaceKey{slot: idx, load: su.startID.Get()}
				}, func(key splitNativeSurfaceKey) {
					if surf := su.surf.Peek(); surf != nil {
						// The render key is the load identity, not the slot: a
						// drag-swap moves the surface to another tile without
						// replacing its native view.
						surf.Render("sp-native-"+strconv.FormatUint(key.load, 10), func() int {
							return su.aspect.Get()
						})
					}
					// MyGo routes pointer events over a native view through later
					// sibling hits, so this layer keeps every tile gesture alive.
					hit := ui.Box().Style(s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill))
					attachInteractions(hit)
				})
				ui.Show(func() bool { return su.buffering.Get() }, func() {
					ui.Column().Style(
						s.Position(s.Absolute), s.Width(s.Fill), s.Height(s.Fill),
						s.Align(s.Center), s.Justify(s.Center),
					).Children(func() {
						splitTileSpinner()
					})
				})
			case splitTileModeLoading:
				splitTileCard(8, 42, func() {
					splitTileSpinner()
					ui.Text(tr("正在连接...")).Style(
						s.FontSize(12), s.TextColor(s.RGBA(255, 255, 255, 0.72)),
					)
				})
			case splitTileModeError:
				splitTileCard(4, 42, func() {
					ui.Icon(lucide.TriangleAlert()).Style(
						s.FontSize(16), s.TextColor(s.RGBA(255, 120, 120, 0.85)),
					)
					ui.Text(func() string {
						return formatPlayerErrorSummary(su.errMsg.Get(), i18n.Translator(string(w.appearance.resolvedLang.Get())))
					}).Style(
						s.FontSize(11), s.TextColor(s.RGBA(255, 190, 190, 0.9)),
						s.TextAlign(s.Center), s.MaxWidth(260), s.MaxLines(2),
					)
					splitGlassButton(tr("重试"), false, func() { a.retrySplitSlotPlayback(idx) }).KeepFocus()
				})
			case splitTileModeEmpty:
				splitTileCard(6, 12, func() {
					ui.Icon(lucide.Tv()).Style(s.FontSize(22), s.TextColor(s.RGBA(255, 255, 255, 0.32)))
					ui.Text(tileTitle).Style(
						s.FontSize(12.5), s.FontWeight(500), s.SingleLine(true),
						s.TextColor(s.RGBA(255, 255, 255, 0.6)),
					)
					choose := splitGlassButton(tr("+ 选择频道"), true, func() { a.openSplitPicker(idx) }).KeepFocus()
					choose.Label(splitI18nFormat(w, "画面 %d 选择频道", idx+1))
				})
			default:
				// A metadata-only card, as when a slot was seeded from the main
				// player or a headless test attached a channel without a player.
				// Bottom padding clears the overlay bar so "播放" stays unobstructed.
				splitTileCard(4, 42, func() {
					ui.Icon(lucide.SquarePlay()).Style(
						s.FontSize(18), s.TextColor(s.RGBA(255, 255, 255, 0.42)),
					)
					ui.Text(su.title).Style(
						s.FontSize(12.5), s.FontWeight(600), s.SingleLine(true),
						s.TextColor(s.RGBA(255, 255, 255, 0.88)),
					)
					label := func() string {
						if su.ended.Get() {
							return i18n.T(string(w.appearance.resolvedLang.Get()), "立即播放")
						}
						return i18n.T(string(w.appearance.resolvedLang.Get()), "播放")
					}
					splitGlassButton(label, true, func() { a.playSplitSlotFromTile(idx) }).KeepFocus()
				})
			}
		})
		ui.Show(func() bool { return su.present.Get() }, func() {
			a.mountSplitSlotOverlay(w, sw, idx, tile)
		})
	})
}

// splitNativeSurfaceKey is the remount key of a tile's native surface: one
// physical slot and one load generation. A health tick on any other slot leaves
// it equal, so the surface is never recreated by unrelated telemetry.
type splitNativeSurfaceKey struct {
	slot int
	load uint64
}

// splitRelayVideoKey identifies one mounted relay picture: a new video player
// or framing remounts the video element, never another tile's update.
type splitRelayVideoKey struct {
	vp     *ui.VideoPlayer
	aspect int
}

// mountSplitSlotOverlay draws the tile chrome: unhovered playing tiles collapse to a slim
// bottom-left badge (channel name + audible dot) so video subtitles stay unobstructed, while
// hovered, keyboard-focused, or non-playing tiles reveal the full action bar.
func (a *app) mountSplitSlotOverlay(w *windowSignals, sw *splitWindowUI, idx int, tile ui.Element) {
	su := sw.slots[idx]
	tr := trFunc(w)
	lang := func() string { return string(w.appearance.resolvedLang.Get()) }
	audible := func() bool { return su.audible.Get() }
	badgeOnly := func() bool {
		return su.playing.Get() && !su.hovered.Get() && !tile.FocusWithin()
	}
	compact := func() bool {
		return splitSlotCompact(w.split.layoutMode.Get(), idx, w.size.Get().Width)
	}
	zoomed := func() bool { return w.split.zoomedSlot.Get() == idx }

	badge := ui.Row().
		Style(
			s.Position(s.Absolute), s.Left(8), s.Right(8), s.Bottom(8), s.MaxWidth(220),
			s.Padding(3, 8), s.Gap(6), s.Align(s.Center), s.Radius(6),
			s.Background(splitBadgePillFill),
		).
		Hidden(func() bool { return !badgeOnly() })
	badge.Children(func() {
		ui.Show(audible, func() {
			ui.Box().
				Style(s.Width(6), s.Height(6), s.Radius(3), s.NoShrink(true), s.Background(splitTileActiveBorder)).
				Label(tr("发声"))
		})
		ui.Text(su.title).Style(
			s.FontSize(11), s.FontWeight(500), s.SingleLine(true), s.Shrink(1), s.MinWidth(0),
			s.TextColor(splitGlassInk),
		)
	})

	swapTitle := splitI18nFormat(w, "将画面 %d 换到主画面", idx+1)
	singleTitle := splitI18nFormat(w, "在单屏播放画面 %d", idx+1)
	changeTitle := splitI18nFormat(w, "更换画面 %d 的频道", idx+1)
	zoomTitle := func() string {
		if zoomed() {
			return isolateParenthesizedHint(w.appearance.resolvedLang.Get(), i18n.T(lang(), "恢复分屏网格 (Esc)"), "(Esc)")
		}
		return i18n.T(lang(), "放大此画面 (Space)")
	}
	zoomIcon := func() *ui.SVG {
		if zoomed() {
			return lucide.Minimize2()
		}
		return lucide.Expand()
	}

	bar := ui.Row().
		Style(
			s.Position(s.Absolute), s.Left(0), s.Right(0), s.Bottom(0),
			s.Width(s.Fill), s.Padding(5, 8), s.Gap(4), s.Align(s.Center),
			s.Background(splitGlassBarFill),
		).
		Hidden(badgeOnly)
	bar.Children(func() {
		ui.Show(func() bool { return su.mode.Get() != splitTileModeIdle }, func() {
			ui.Text(su.title).Style(
				s.FontSize(11.5), s.FontWeight(500), s.Grow(1), s.MinWidth(0), s.SingleLine(true),
				s.TextColor(s.RGBA(255, 255, 255, 0.94)),
			)
		}, func() {
			// The idle card already renders the title centered above; skip repeating it here.
			ui.Box().Style(s.Grow(1), s.MinWidth(0))
		})
		// Audio state is already conveyed by the highlighted speaker icon, the
		// active tile border, and the top bar's 当前发声 readout.
		audioTitle := splitI18nFormat(w, "画面 %d 音频", idx+1)
		audioIcon := func() *ui.SVG {
			if audible() {
				return lucide.Volume2()
			}
			return lucide.VolumeX()
		}
		splitGlassIcon(audioIcon, audioTitle, func() string {
			return audioTitle() + " " + i18n.IsolateDisplayLTR(w.appearance.resolvedLang.Get(), "("+strconv.Itoa(idx+1)+")")
		}, audible, false, func() { a.toggleSplitSlotAudio(idx) }).KeepFocus()

		ui.Show(compact, func() {
			moreTitle := splitI18nFormat(w, "画面 %d 更多操作", idx+1)
			more := splitGlassIcon(lucide.Ellipsis(), moreTitle, moreTitle, func() bool { return false }, false, nil).KeepFocus()
			more.Menu(func(m *ui.Menu) {
				if zoomed() {
					m.Item(isolateParenthesizedHint(w.appearance.resolvedLang.Get(), i18n.T(lang(), "恢复分屏网格 (Esc)"), "(Esc)")).OnClick(func() {
						if cur, ok := a.lookupSplitState(); ok {
							a.exitSplitZoom(cur)
						}
					})
				} else {
					m.Item(i18n.T(lang(), "放大此画面 (Space)")).OnClick(func() { a.toggleSplitZoom(idx) })
				}
				if idx > 0 && w.split.zoomedSlot.Get() < 0 {
					m.Item(i18n.Tf(lang(), "将画面 %d 换到主画面", idx+1)).OnClick(func() { a.swapSplitSlotWithMain(idx) })
				}
				m.Item(i18n.Tf(lang(), "在单屏播放画面 %d", idx+1)).OnClick(func() { a.openSplitSlotInPlayer(idx) })
				m.Item(i18n.Tf(lang(), "更换画面 %d 的频道", idx+1)).OnClick(func() { a.openSplitPicker(idx) })
			})
		}, func() {
			ui.Show(func() bool {
				// Read the signal before any plain value short-circuits the
				// binding, or slot 0's Show would depend on nothing.
				gridShowing := w.split.zoomedSlot.Get() < 0
				return idx > 0 && gridShowing
			}, func() {
				splitGlassIcon(lucide.ArrowLeftRight(), swapTitle, swapTitle, func() bool { return false }, false, func() {
					a.swapSplitSlotWithMain(idx)
				}).KeepFocus()
			})
			splitGlassIcon(zoomIcon, zoomTitle, zoomTitle, zoomed, false, func() {
				a.toggleSplitZoom(idx)
			}).KeepFocus()
			splitGlassIcon(lucide.ExternalLink(), singleTitle, singleTitle, func() bool { return false }, false, func() {
				a.openSplitSlotInPlayer(idx)
			}).KeepFocus()
			splitGlassIcon(lucide.ListVideo(), changeTitle, changeTitle, func() bool { return false }, false, func() {
				a.openSplitPicker(idx)
			}).KeepFocus()
		})

		closeTitle := splitI18nFormat(w, "关闭画面 %d", idx+1)
		splitGlassIcon(lucide.X(), closeTitle, closeTitle, func() bool { return false }, true, func() {
			a.closeSplitSlot(idx)
		}).KeepFocus()
	})

}

// isolateParenthesizedHint wraps a trailing parenthesized shortcut badge such
// as "(Esc)" in an RTL-safe LTR isolate without altering LTR locales.
func isolateParenthesizedHint(lang i18n.Lang, label, hint string) string {
	if hint == "" || !strings.HasSuffix(label, " "+hint) {
		return label
	}
	return strings.TrimSuffix(label, " "+hint) + " " + i18n.IsolateDisplayLTR(lang, hint)
}

// buildSplitTileMenu fills a tile's right-click menu with its slot's actions. Items the slot
// cannot take, as Retry without a failure, are left out rather than shown disabled.
func (a *app) buildSplitTileMenu(m *ui.Menu, st *splitWindowState, idx int) {
	resolvedLang := i18n.ResolveLanguage(a.settings.language)
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	slot := &st.slots[idx]
	if slot.channel != nil {
		m.Item(tr("聚焦音频")).OnClick(func() { a.focusSplitSlot(idx) })
		if st.zoomedSlot == idx {
			m.Item(isolateParenthesizedHint(resolvedLang, tr("恢复分屏网格 (Esc)"), "(Esc)")).OnClick(func() { a.exitSplitZoom(st) })
		} else {
			m.Item(tr("放大此画面 (Space)")).OnClick(func() { a.toggleSplitZoom(idx) })
		}
		if idx > 0 && st.zoomedSlot < 0 {
			m.Item(tr("与主画面交换")).OnClick(func() { a.swapSplitSlotWithMain(idx) })
		}
		m.Item(tr("在单屏播放")).OnClick(func() { a.openSplitSlotInPlayer(idx) })
	}
	m.Item(tr("更换频道")).OnClick(func() { a.openSplitPicker(idx) })
	if slot.errMsg != "" {
		m.Item(tr("重试")).OnClick(func() { a.retrySplitSlotPlayback(idx) })
	}
	if slot.channel != nil {
		m.Separator()
		m.Item(tr("关闭画面")).OnClick(func() { a.closeSplitSlot(idx) })
	}
}

// clearSplitPickerQueryIfNonEmpty clears a non-empty picker search query and refreshes the
// filtered list, reporting whether a query was cleared.
func (a *app) clearSplitPickerQueryIfNonEmpty(w *windowSignals, sw *splitWindowUI, st *splitWindowState) bool {
	if st == nil || (w.split.pickerQuery.Peek() == "" && st.pickerQuery == "") {
		return false
	}
	st.pickerQuery = ""
	st.pickerSelected = -1
	st.pickerFilterValid = false
	w.split.pickerQuery.Set("")
	w.split.pickerSelectedKey.Set("")
	a.refreshSplitPickerEntries(sw)
	return true
}

// mountSplitPicker mounts the channel picker modal for pickerSlot with a virtualized list.
// The list chooses by stable channel key; a single click or Enter assigns the channel.
func (a *app) mountSplitPicker(w *windowSignals, sw *splitWindowUI, st *splitWindowState) {
	tr := trFunc(w)
	lang := func() string { return string(w.appearance.resolvedLang.Get()) }
	lobeModalKeyed("sp-picker-modal", sw.pickerOpen, func() {
		a.closeSplitPicker()
	}, func() {
		ui.Column().Style(s.Width(520), s.MaxWidth(560), s.Gap(10)).
			OverlayShortcut(0, ui.KeyEscape, func() {
				if a.clearSplitPickerQueryIfNonEmpty(w, sw, st) {
					return
				}
				a.closeSplitPicker()
			}).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text(tr("选择分屏频道")).Style(
					s.FontSize(15), s.FontWeight(600), s.Grow(1), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }),
				)
				ui.Text(func() string {
					return i18n.Tf(lang(), "画面 %d", w.split.pickerSlot.Get()+1)
				}).Style(
					s.FontSize(12), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
				)
				action.Button(tr("关闭"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).OnClick(func() { a.closeSplitPicker() })
			})

			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				search := field.SearchBar(w.split.pickerQuery, field.SearchBarProps{
					PlaceholderText: tr("搜索频道"),
					Variant:         field.InputOutlined,
					Size:            theme.Middle,
					OnSearch: func(string) {
						a.commitSplitPickerSelection(st)
					},
				})
				search.Label(tr("搜索频道")).AutoFocus()
				search.OnShortcut(0, ui.KeyDown, func() {
					if sw.pickerList != nil {
						sw.pickerList.Focus()
					}
				})
				search.OnShortcut(0, ui.KeyUp, func() {
					if sw.pickerList != nil {
						sw.pickerList.Focus()
					}
				})
				pickerAllTabLabel := func() string {
					_ = w.split.pickerEntries.Get()
					if len(a.splitPickerConfigs()) > 1 {
						return i18n.T(lang(), "全部频道")
					}
					return i18n.T(lang(), "当前配置")
				}
				action.Segmented(w.split.pickerSource, make([]string, 2), action.SegmentedProps{
					Variant: action.SegmentedFilled,
					Size:    theme.Small,
					LabelAt: func(i int) string {
						if i == 1 {
							return i18n.T(lang(), "收藏")
						}
						return pickerAllTabLabel()
					},
				}).Style(s.NoShrink(true)).Label(pickerAllTabLabel)
			})

			ui.Column().Style(s.Width(s.Fill), s.Height(240)).Children(func() {
				ui.Show(func() bool { return len(w.split.pickerEntries.Get()) == 0 }, func() {
					ui.Column().Style(
						s.Width(s.Fill), s.Height(s.Fill),
						s.Align(s.Center), s.Justify(s.Center),
					).Children(func() {
						ui.Text(tr("暂无频道")).Style(
							s.FontSize(12),
							theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }),
						)
					})
				})
				list := ui.List(w.split.pickerEntries, func(entry splitPickerEntry) string {
					return entry.listKey()
				}, func(entry splitPickerEntry, row ui.ListRow) {
					a.mountSplitPickerRow(w, sw, st, entry, row)
				})
				list.Select(w.split.pickerSelectedKey)
				list.OnActivate(func(entry splitPickerEntry) {
					if !a.splitPickerEntryLive(entry) {
						a.refreshSplitPickerEntries(sw)
						return
					}
					a.assignSplitSlotChannel(st.pickerSlot, entry.configID, entry.channel)
				})
				list.RowLabel(func(entry splitPickerEntry) string { return entry.channel.Name() })
				list.Style(s.Width(s.Fill), s.Height(s.Fill))
				sw.pickerList = list
			})

			ui.Row().Style(s.Width(s.Fill), s.Justify(s.End)).Children(func() {
				action.Button(tr("取消"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).OnClick(func() { a.closeSplitPicker() })
			})
		})
	})
}

// commitSplitPickerSelection assigns the currently highlighted picker row if valid.
func (a *app) commitSplitPickerSelection(s *splitWindowState) {
	if s == nil || s.pickerSlot < 0 {
		return
	}
	entries := s.pickerFiltered
	if !a.hasDispatcher() {
		entries = a.filteredSplitPickerEntries(s)
	}
	if s.pickerSelected < 0 || s.pickerSelected >= len(entries) {
		return
	}
	entry := entries[s.pickerSelected]
	if !a.splitPickerEntryLive(entry) {
		return
	}
	a.assignSplitSlotChannel(s.pickerSlot, entry.configID, entry.channel)
}

func (a *app) splitPickerEntryLive(entry splitPickerEntry) bool {
	if entry.configID == "" {
		return true
	}
	cfg := a.findConfigByID(entry.configID)
	return cfg != nil && !cfg.Archive
}

// mountSplitPickerRow mounts one channel row with a calm opaque dark-cinema
// highlight. The row's chosen state is read in bindings, so the list can move
// the highlight without remaking the row.
func (a *app) mountSplitPickerRow(w *windowSignals, sw *splitWindowUI, st *splitWindowState, entry splitPickerEntry, row ui.ListRow) {
	tr := trFunc(w)
	used := a.splitChannelSlotIndex(entry.channel)
	cell := ui.Row().
		Style(
			s.Width(s.Fill), s.Padding(7, 10), s.Gap(10),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				attrs := []s.Attr{
					s.Align(s.Center),
					s.Radius(tk.BorderRadius),
					s.Cursor(s.CursorPointer),
					s.BorderWidth(1),
				}
				if row.Selected() {
					attrs = append(attrs, s.Background(splitPickerSelectedFill), s.BorderColor(splitPickerSelectedBorder))
				} else {
					attrs = append(attrs,
						s.Background(s.Transparent), s.BorderColor(s.Transparent),
						s.Hover(s.Background(splitPickerHoverFill), s.BorderColor(splitPickerHoverBorder)),
						s.Pressed(s.Background(splitPickerSelectedFill), s.BorderColor(splitPickerHoverBorder)),
					)
				}
				return s.Of(attrs...)
			}),
		).
		Label(entry.channel.Name())
	cell.OnClick(func() {
		if !a.splitPickerEntryLive(entry) {
			a.refreshSplitPickerEntries(sw)
			return
		}
		w.split.pickerSelectedKey.Set(entry.listKey())
		a.assignSplitSlotChannel(st.pickerSlot, entry.configID, entry.channel)
	})
	cell.Children(func() {
		ui.Icon(lucide.Tv()).Style(
			s.FontSize(14), s.NoShrink(true),
			theme.Style(func(tk *theme.Tokens) s.Attr {
				if row.Selected() {
					return s.TextColor(splitGlassActiveInk)
				}
				return s.TextColor(tk.TextTertiary)
			}),
		)
		ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
			ui.Text(entry.channel.Name()).Style(
				s.FontSize(12.5), s.FontWeight(500), s.SingleLine(true),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					if row.Selected() {
						return s.TextColor(s.Hex("#FFFFFF"))
					}
					return s.TextColor(tk.Text)
				}),
			)
			subtitle := strings.TrimSpace(entry.channel.Group())
			if entry.showConfig && entry.configTitle != "" {
				if subtitle != "" {
					subtitle = entry.configTitle + " · " + subtitle
				} else {
					subtitle = entry.configTitle
				}
			}
			if subtitle != "" {
				ui.Text(subtitle).Style(
					s.FontSize(10.5), s.SingleLine(true),
					theme.Style(func(tk *theme.Tokens) s.Attr {
						if row.Selected() {
							return s.TextColor(s.RGBA(255, 255, 255, 0.78))
						}
						return s.TextColor(tk.TextDescription)
					}),
				)
			}
		})
		if used >= 0 {
			lobeTag(tr("使用中"), display.TagGray, display.TagOutlined).Style(s.NoShrink(true))
		}
	})
}

// splitChannelSlotIndex reports the slot already showing ch, or -1.
func (a *app) splitChannelSlotIndex(ch model.Channel) int {
	s, ok := a.lookupSplitState()
	if !ok {
		return -1
	}
	key := ch.Key()
	for i := 0; i < splitLayoutSlotCount(s.layoutMode); i++ {
		if s.slots[i].channel == nil {
			continue
		}
		if key != "" && s.slots[i].channel.Key() == key {
			return i
		}
		if s.slots[i].title == ch.Name() && s.slots[i].streamURL == strings.TrimSpace(ch.URL()) {
			return i
		}
	}
	return -1
}

func (a *app) splitPickerConfigSummaryAvailability() (hasAny, hasUnhydrated bool) {
	for _, cfg := range a.splitPickerConfigs() {
		if len(cfg.Channels) > 0 || a.store == nil || a.channelsLoaded[cfg.ID] {
			banned := groupSet(cfg.BanCategoryList)
			for _, ch := range cfg.Channels {
				if !banned[ch.Group()] {
					hasAny = true
					break
				}
			}
			continue
		}
		hasUnhydrated = true
		if cfg.ChannelCount > 0 {
			hasAny = true
		}
	}
	return hasAny, hasUnhydrated
}

// openSplitPicker opens the picker modal for slot idx and queues search auto-focus.
func (a *app) openSplitPicker(idx int) {
	s := a.splitState()
	if idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return
	}
	s.cancelPickerAllJobs()
	s.clearConfirmOpen = false
	s.presetMenuOpen = false
	s.pickerSlot = idx
	s.pickerQuery = ""
	s.pickerSelected = -1
	s.pickerSource = 0
	s.pickerAutoSwitchFav = false
	if a.hasDispatcher() {
		hasAny, hasUnhydrated := a.splitPickerConfigSummaryAvailability()
		if len(a.favorites) > 0 && !hasAny && !hasUnhydrated {
			s.pickerSource = 1
		} else if len(a.favorites) > 0 && hasUnhydrated {
			s.pickerAutoSwitchFav = true
		}
	} else if len(a.favorites) > 0 && len(a.filteredSplitPickerEntries(s)) == 0 {
		s.pickerSource = 1
	}
	s.pickerFilterValid = false
	a.publishUI(changeSplitLayout)
}

// closeSplitPicker closes the picker modal and clears its query.
func (a *app) closeSplitPicker() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	s.cancelPickerAllJobs()
	s.pickerAutoSwitchFav = false
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
	a.publishUI(changeSplitLayout)
}

// splitPickerConfigs returns all non-archived configs in display order: the active
// non-archived config first, followed by all other non-archived configs in a.configs order.
func (a *app) splitPickerConfigs() []*model.Config {
	out := make([]*model.Config, 0, len(a.configs))
	active := a.activeConfig()
	activeID := ""
	if active != nil && !active.Archive {
		out = append(out, active)
		activeID = active.ID
	}
	for _, cfg := range a.configs {
		if cfg == nil || cfg.Archive || cfg.ID == activeID {
			continue
		}
		out = append(out, cfg)
	}
	return out
}

// splitPickerSource identifies the selected tab and its current generation.
func (a *app) splitPickerSource(source int) splitPickerSourceKey {
	if source == 1 {
		return splitPickerSourceKey{source: source, favRev: a.favoritesRev, count: len(a.favorites)}
	}
	cfgs := a.splitPickerConfigs()
	if len(cfgs) == 0 {
		return splitPickerSourceKey{source: source}
	}
	var b strings.Builder
	activeID := ""
	if active := a.activeConfig(); active != nil && !active.Archive {
		activeID = active.ID
	}
	totalCount := 0
	readableConfigs := 0
	for _, cfg := range cfgs {
		if a.hydrateSplitConfigChannels(cfg) != splitHydrateOK {
			continue
		}
		readableConfigs++
		totalCount += len(cfg.Channels)
		b.WriteString(cfg.ID)
		b.WriteByte('\x1f')
		b.WriteString(cfg.Title)
		b.WriteByte('\x1f')
		b.WriteString(strconv.FormatInt(cfg.Rev, 10))
		b.WriteByte('\x1f')
		b.WriteString(strconv.FormatUint(a.configRevs[cfg.ID], 10))
		b.WriteByte('\x1f')
		b.WriteString(strconv.Itoa(len(cfg.Channels)))
		b.WriteByte('\x1f')
		b.WriteString(strconv.Itoa(len(cfg.BanCategoryList)))
		for _, g := range cfg.BanCategoryList {
			b.WriteByte('\x1f')
			b.WriteString(g)
		}
		b.WriteByte('\x1e')
	}
	return splitPickerSourceKey{
		source:      source,
		activeID:    activeID,
		configSig:   b.String(),
		configCount: readableConfigs,
		count:       totalCount,
	}
}

func (a *app) collectSplitPickerEntries(key splitPickerSourceKey) []splitPickerEntry {
	out := make([]splitPickerEntry, 0, key.count)
	if key.source == 1 {
		for i, fav := range a.favorites {
			out = append(out, splitPickerEntry{channel: fav.Channel, ordinal: i})
		}
		return out
	}
	cfgs := a.splitPickerConfigs()
	multiConfig := len(cfgs) > 1
	for _, cfg := range cfgs {
		if a.hydrateSplitConfigChannels(cfg) != splitHydrateOK {
			continue
		}
		banned := groupSet(cfg.BanCategoryList)
		showConfig := multiConfig && cfg.ID != key.activeID
		cfgTitle := strings.TrimSpace(cfg.Title)
		for i, ch := range cfg.Channels {
			if !banned[ch.Group()] {
				out = append(out, splitPickerEntry{
					configID:    cfg.ID,
					configTitle: cfgTitle,
					showConfig:  showConfig,
					channel:     ch,
					ordinal:     i,
				})
			}
		}
	}
	return out
}

// splitPickerReadySourceKey builds the source cache key from already-hydrated
// in-memory configs without performing any SQLite reads, and reports whether
// any non-archived config still awaits SQLite hydration.
func (a *app) splitPickerReadySourceKey(source int) (splitPickerSourceKey, bool) {
	if source == 1 {
		return splitPickerSourceKey{source: source, favRev: a.favoritesRev, count: len(a.favorites)}, false
	}
	cfgs := a.splitPickerConfigs()
	if len(cfgs) == 0 {
		return splitPickerSourceKey{source: source}, false
	}
	var b strings.Builder
	activeID := ""
	if active := a.activeConfig(); active != nil && !active.Archive {
		activeID = active.ID
	}
	totalCount := 0
	readableConfigs := 0
	hasUnhydrated := false
	for _, cfg := range cfgs {
		if len(cfg.Channels) == 0 && a.store != nil && !a.channelsLoaded[cfg.ID] {
			hasUnhydrated = true
			continue
		}
		readableConfigs++
		totalCount += len(cfg.Channels)
		b.WriteString(cfg.ID)
		b.WriteByte('\x1f')
		b.WriteString(cfg.Title)
		b.WriteByte('\x1f')
		b.WriteString(strconv.FormatInt(cfg.Rev, 10))
		b.WriteByte('\x1f')
		b.WriteString(strconv.FormatUint(a.configRevs[cfg.ID], 10))
		b.WriteByte('\x1f')
		b.WriteString(strconv.Itoa(len(cfg.Channels)))
		b.WriteByte('\x1f')
		b.WriteString(strconv.Itoa(len(cfg.BanCategoryList)))
		for _, g := range cfg.BanCategoryList {
			b.WriteByte('\x1f')
			b.WriteString(g)
		}
		b.WriteByte('\x1e')
	}
	return splitPickerSourceKey{
		source:      source,
		activeID:    activeID,
		configSig:   b.String(),
		configCount: readableConfigs,
		count:       totalCount,
	}, hasUnhydrated
}

// splitPickerCatalogKey snapshots the live non-archived config catalog structure
// (active config ID, config order, IDs, titles, revisions, and banned groups)
// independent of lazy channel-slice hydration so async picker hydration can detect
// any config archive, deletion, addition, reorder, or metadata edit on completion.
func (a *app) splitPickerCatalogKey() string {
	cfgs := a.splitPickerConfigs()
	if len(cfgs) == 0 {
		return ""
	}
	var b strings.Builder
	if active := a.activeConfig(); active != nil && !active.Archive {
		b.WriteString(active.ID)
	}
	b.WriteByte('\x1d')
	for _, cfg := range cfgs {
		b.WriteString(cfg.ID)
		b.WriteByte('\x1f')
		b.WriteString(strings.TrimSpace(cfg.Title))
		b.WriteByte('\x1f')
		b.WriteString(strconv.FormatInt(cfg.Rev, 10))
		for _, g := range cfg.BanCategoryList {
			b.WriteByte('\x1f')
			b.WriteString(g)
		}
		b.WriteByte('\x1e')
	}
	return b.String()
}

func buildSplitPickerSearchIndex(entries []splitPickerEntry) []splitPickerSearchText {
	searchText := make([]splitPickerSearchText, len(entries))
	for i := range entries {
		_ = entries[i].listKey()
		searchText[i] = splitPickerSearchText{
			pagesLoweredChannel: newPagesLoweredChannel(entries[i].channel),
			tvg:                 strings.ToLower(entries[i].channel.TvgName()),
		}
	}
	return searchText
}

func filterSplitPickerEntriesSlice(all []splitPickerEntry, searchText []splitPickerSearchText, rawQuery string) []splitPickerEntry {
	query := normalizedChannelQuery(rawQuery)
	if query == "" {
		return all
	}
	filtered := make([]splitPickerEntry, 0, min(len(all), 128))
	for i, text := range searchText {
		if text.matches(query) || strings.Contains(text.tvg, query) {
			filtered = append(filtered, all[i])
		}
	}
	return filtered
}

type splitPickerAsyncConfigSnapshot struct {
	target     configChannelLoad
	title      string
	showConfig bool
	banList    []string
	channels   []model.Channel
	needsRead  bool
	fresh      *model.Config
	err        error
}

// startSplitPickerAsyncJob hydrates uncached SQLite configs and filters large
// channel catalogs off the UI thread when a dispatcher is installed. Rapid
// typing cancels stale search passes via pickerGen while letting an already
// running SQLite hydration finish once and re-filter the newest query.
func (a *app) startSplitPickerAsyncJob(st *splitWindowState) {
	if st == nil || st.pickerSlot < 0 || a.isShuttingDown() {
		return
	}
	winGen := st.windowGen
	sourceTab := st.pickerSource
	rawQuery := st.pickerQuery
	expectedEpoch := a.storeEpoch.Load()

	readyKey, hasUnhydrated := a.splitPickerReadySourceKey(sourceTab)
	if sourceTab == 0 && hasUnhydrated && st.pickerHydrateActive &&
		st.pickerHydrateSource == sourceTab && st.pickerHydrateEpoch == expectedEpoch {
		return
	}
	st.cancelPickerSearchJob()
	pickerGen := st.pickerGen
	if !hasUnhydrated && st.pickerAll != nil && st.pickerSourceKey == readyKey && st.pickerSearchText != nil {
		baseAll := st.pickerAll
		baseSearch := st.pickerSearchText
		ctx, cancel := context.WithCancel(a.baseContext())
		st.pickerSearchCancel = cancel
		go func() {
			defer cancel()
			if ctx.Err() != nil || a.isShuttingDown() {
				return
			}
			filtered := filterSplitPickerEntriesSlice(baseAll, baseSearch, rawQuery)
			if ctx.Err() != nil || a.isShuttingDown() {
				return
			}
			a.dispatchUI(changeSplitLayout, func() {
				cur, ok := a.lookupSplitState()
				if !ok || cur != st || cur.windowGen != winGen || cur.pickerGen != pickerGen || cur.pickerSlot < 0 || a.isShuttingDown() {
					return
				}
				cur.pickerSearchCancel = nil
				cur.pickerFiltered = filtered
				cur.pickerFilterKey = rawQuery
				cur.pickerFilterValid = true
				cur.pickerResultsRev++
				a.publishUI(changeSplitLayout)
			})
		}()
		return
	}

	if sourceTab == 1 {
		favs := make([]model.Channel, len(a.favorites))
		for i := range a.favorites {
			favs[i] = a.favorites[i].Channel
		}
		ctx, cancel := context.WithCancel(a.baseContext())
		st.pickerSearchCancel = cancel
		go func() {
			defer cancel()
			if ctx.Err() != nil || a.isShuttingDown() {
				return
			}
			builtAll := make([]splitPickerEntry, len(favs))
			for i, ch := range favs {
				builtAll[i] = splitPickerEntry{channel: ch, ordinal: i}
			}
			builtSearch := buildSplitPickerSearchIndex(builtAll)
			filtered := filterSplitPickerEntriesSlice(builtAll, builtSearch, rawQuery)
			if ctx.Err() != nil || a.isShuttingDown() {
				return
			}
			a.dispatchUI(changeSplitLayout, func() {
				cur, ok := a.lookupSplitState()
				if !ok || cur != st || cur.windowGen != winGen || cur.pickerSlot < 0 || cur.pickerSource != 1 || a.isShuttingDown() {
					return
				}
				nowKey, _ := a.splitPickerReadySourceKey(1)
				if nowKey != readyKey {
					a.startSplitPickerAsyncJob(cur)
					return
				}
				cur.pickerAll = builtAll
				cur.pickerSourceKey = readyKey
				cur.pickerSearchText = builtSearch
				if cur.pickerQuery != rawQuery {
					a.startSplitPickerAsyncJob(cur)
					return
				}
				cur.pickerSearchCancel = nil
				cur.pickerFiltered = filtered
				cur.pickerFilterKey = rawQuery
				cur.pickerFilterValid = true
				cur.pickerResultsRev++
				a.publishUI(changeSplitLayout)
			})
		}()
		return
	}

	// If a SQLite hydration job for this same epoch and tab is already running,
	// let it finish and re-filter the latest pickerQuery upon completion.
	if st.pickerHydrateCancel != nil {
		st.pickerHydrateGen++
		st.pickerHydrateCancel()
		st.pickerHydrateCancel = nil
		st.pickerHydrateActive = false
	}

	startCatalogKey := a.splitPickerCatalogKey()
	cfgs := a.splitPickerConfigs()
	activeID := ""
	if active := a.activeConfig(); active != nil && !active.Archive {
		activeID = active.ID
	}
	multiConfig := len(cfgs) > 1
	snaps := make([]splitPickerAsyncConfigSnapshot, 0, len(cfgs))
	needsStore := false
	estCount := 0
	for _, cfg := range cfgs {
		needsRead := len(cfg.Channels) == 0 && a.store != nil && !a.channelsLoaded[cfg.ID]
		needsStore = needsStore || needsRead
		if needsRead {
			estCount += max(0, cfg.ChannelCount)
		} else {
			estCount += len(cfg.Channels)
		}
		snaps = append(snaps, splitPickerAsyncConfigSnapshot{
			target:     a.captureConfigChannelLoad(cfg),
			title:      strings.TrimSpace(cfg.Title),
			showConfig: multiConfig && cfg.ID != activeID,
			banList:    slices.Clone(cfg.BanCategoryList),
			channels:   cfg.Channels,
			needsRead:  needsRead,
		})
	}

	storePtr := a.store
	if needsStore {
		if a.storeRestorePending.Load() || a.isShuttingDown() || !a.beginStoreWrite() {
			return
		}
		if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
			a.endStoreWrite()
			return
		}
	}

	ctx, cancel := context.WithCancel(a.baseContext())
	var hydrateGen uint64
	if needsStore {
		st.pickerHydrateGen++
		hydrateGen = st.pickerHydrateGen
		st.pickerHydrateCancel = cancel
		st.pickerHydrateActive = true
		st.pickerHydrateEpoch = expectedEpoch
		st.pickerHydrateSource = sourceTab
	} else {
		st.pickerSearchCancel = cancel
	}

	go func() {
		if needsStore {
			defer a.endStoreWrite()
		}
		defer cancel()
		for i := range snaps {
			if ctx.Err() != nil || a.isShuttingDown() {
				return
			}
			if !snaps[i].needsRead {
				continue
			}
			fresh, err := a.readSplitConfigOffThread(storePtr, expectedEpoch, snaps[i].target.id)
			if err == nil {
				if fresh == nil || fresh.ID != snaps[i].target.id || fresh.Archive || fresh.Rev < snaps[i].target.rev {
					err = store.ErrConfigConflict
				} else {
					fresh.NormalizeDefaults()
					snaps[i].channels = fresh.Channels
					snaps[i].title = strings.TrimSpace(fresh.Title)
					snaps[i].banList = fresh.BanCategoryList
				}
			}
			snaps[i].fresh = fresh
			snaps[i].err = err
		}
		if ctx.Err() != nil || a.isShuttingDown() {
			return
		}
		builtAll := make([]splitPickerEntry, 0, estCount)
		for i := range snaps {
			snap := &snaps[i]
			if snap.needsRead && snap.err != nil {
				continue
			}
			banned := groupSet(snap.banList)
			for ord, ch := range snap.channels {
				if !banned[ch.Group()] {
					builtAll = append(builtAll, splitPickerEntry{
						configID:    snap.target.id,
						configTitle: snap.title,
						showConfig:  snap.showConfig,
						channel:     ch,
						ordinal:     ord,
					})
				}
			}
		}
		builtSearch := buildSplitPickerSearchIndex(builtAll)
		filtered := filterSplitPickerEntriesSlice(builtAll, builtSearch, rawQuery)
		if ctx.Err() != nil || a.isShuttingDown() {
			return
		}
		a.dispatchUI(changeSplitLayout, func() {
			cur, ok := a.lookupSplitState()
			if !ok || cur != st || cur.windowGen != winGen || a.isShuttingDown() {
				return
			}
			if needsStore {
				if cur.pickerHydrateGen != hydrateGen {
					return
				}
				cur.pickerHydrateActive = false
				cur.pickerHydrateCancel = nil
			} else if cur.pickerGen != pickerGen {
				return
			}
			hydratedMismatch := false
			if needsStore {
				if a.store != storePtr || a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
					return
				}
				for i := range snaps {
					snap := &snaps[i]
					cfg := a.findConfigByID(snap.target.id)
					if cfg == nil || cfg.Archive {
						hydratedMismatch = true
						continue
					}
					if !snap.needsRead {
						if !a.configChannelLoadCurrent(snap.target) {
							hydratedMismatch = true
						}
						continue
					}
					if a.channelsLoaded[snap.target.id] {
						hydratedMismatch = true
						continue
					}
					if snap.err != nil {
						if !a.configChannelLoadCurrent(snap.target) {
							hydratedMismatch = true
						}
						continue
					}
					if !a.configChannelLoadCurrent(snap.target) {
						hydratedMismatch = true
						continue
					}
					a.installConfigChannels(snap.target.id, snap.target.rev, snap.fresh)
				}
			}
			if cur.pickerSlot < 0 || cur.pickerSource != sourceTab {
				return
			}
			// Verify all snapshot configs still match the live non-archived catalog; if any
			// config was archived, deleted, added, reordered, or edited while the worker ran,
			// discard the stale snapshot and rebuild once from the current live state.
			currentCatalogKey := a.splitPickerCatalogKey()
			catalogChanged := hydratedMismatch || currentCatalogKey != startCatalogKey
			if !catalogChanged {
				for i := range snaps {
					cfg := a.findConfigByID(snaps[i].target.id)
					if cfg == nil || cfg.Archive {
						catalogChanged = true
						break
					}
					if !snaps[i].needsRead && !a.configChannelLoadCurrent(snaps[i].target) {
						catalogChanged = true
						break
					}
				}
			}
			if catalogChanged {
				cur.pickerAll = nil
				cur.pickerSearchText = nil
				if len(cur.pickerFiltered) > 0 {
					pruned := cur.pickerFiltered[:0]
					removed := false
					for _, entry := range cur.pickerFiltered {
						if a.splitPickerEntryLive(entry) {
							pruned = append(pruned, entry)
						} else {
							removed = true
						}
					}
					if removed {
						cur.pickerFiltered = pruned
						cur.pickerResultsRev++
						a.publishUI(changeSplitLayout)
					}
				}
				cur.pickerFilterKey = ""
				cur.pickerFilterValid = false
				a.startSplitPickerAsyncJob(cur)
				return
			}
			nowKey, stillUnhydrated := a.splitPickerReadySourceKey(sourceTab)
			if !stillUnhydrated || needsStore {
				cur.pickerAll = builtAll
				cur.pickerSourceKey = nowKey
				cur.pickerSearchText = builtSearch
			}
			if cur.pickerAutoSwitchFav && len(builtAll) == 0 && len(a.favorites) > 0 && cur.pickerQuery == "" {
				cur.pickerAutoSwitchFav = false
				cur.pickerSource = 1
				cur.pickerFilterValid = false
				a.publishUI(changeSplitLayout)
				a.startSplitPickerAsyncJob(cur)
				return
			}
			cur.pickerAutoSwitchFav = false
			if cur.pickerQuery != rawQuery {
				a.startSplitPickerAsyncJob(cur)
				return
			}
			cur.pickerSearchCancel = nil
			cur.pickerFiltered = filtered
			cur.pickerFilterKey = rawQuery
			cur.pickerFilterValid = true
			cur.pickerResultsRev++
			a.publishUI(changeSplitLayout)
		})
	}()
}

// filteredSplitPickerEntries caches the source and lowercased search text
// across query edits, and reuses the filtered list across idle frames.
func (a *app) filteredSplitPickerEntries(s *splitWindowState) []splitPickerEntry {
	source := a.splitPickerSource(s.pickerSource)
	if s.pickerAll == nil || s.pickerSourceKey != source {
		s.pickerAll = a.collectSplitPickerEntries(source)
		s.pickerSourceKey = source
		s.pickerSearchText = nil
		s.pickerFiltered = nil
		s.pickerFilterValid = false
	}
	if s.pickerFilterValid && s.pickerFilterKey == s.pickerQuery {
		return s.pickerFiltered
	}

	if s.pickerSearchText == nil && normalizedChannelQuery(s.pickerQuery) != "" {
		s.pickerSearchText = buildSplitPickerSearchIndex(s.pickerAll)
	}
	s.pickerFiltered = filterSplitPickerEntriesSlice(s.pickerAll, s.pickerSearchText, s.pickerQuery)
	s.pickerFilterKey = s.pickerQuery
	s.pickerFilterValid = true
	return s.pickerFiltered
}

// assignSplitSlotChannel assigns ch to slot idx, closes the picker, focuses that slot's audio,
// and starts its independent playback. The tile's previous playback is detached warm, so a
// channel change on a native tile reuses its engine instead of rebuilding it.
func (a *app) assignSplitSlotChannel(idx int, cfgID string, ch model.Channel) {
	a.assignSplitSlotChannelAtRoute(idx, cfgID, ch, 0, false)
}

func (a *app) assignSplitSlotChannelAtRoute(idx int, cfgID string, ch model.Channel, route int, trustedLocal bool) {
	a.assignSplitSlotChannelAtRouteWithCookies(idx, cfgID, ch, route, trustedLocal, nil)
}

func (a *app) assignSplitSlotChannelAtRouteWithCookies(idx int, cfgID string, ch model.Channel, route int, trustedLocal bool, jar *browserPlaybackCookieJar) {
	s := a.splitState()
	if idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) || ch == nil {
		return
	}
	detachSplitSlotPlayback(&s.slots[idx])
	slot := &s.slots[idx]
	a.setSplitSlotChannel(slot, cfgID, ch, route)
	slot.trustedLocalFile = trustedLocal
	if jar != nil {
		routeCh := slot.routeChannel()
		if key := browserHandoffChannelKey(routeCh); key != "" {
			slot.browserCookies = jar
			slot.browserCookieKey = key
		}
	}
	beginSplitAudioClaim(s, idx)
	s.cancelPickerAllJobs()
	s.pickerAutoSwitchFav = false
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
	a.startDetachedSplitSlotPlayback(s, idx)
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

func (a *app) setSplitSlotChannel(slot *splitSlot, cfgID string, ch model.Channel, route int) {
	cloned := ch.Clone()
	slot.channel = &cloned
	slot.configID = cfgID
	slot.trustedLocalFile = false
	slot.browserCookies = nil
	slot.browserCookieKey = ""
	slot.title = splitChannelTitle(a.settings.language, cloned)
	slot.routes = append([]model.Channel{cloned}, cloned.SubChannels()...)
	slot.activeRoute = min(max(route, 0), len(slot.routes)-1)
	slot.routeFailoverHops = 0
	slot.streamURL = strings.TrimSpace(slot.routeChannel().URL())
	slot.triedAltEngine = false
	slot.nativeFallbackToRelay = false
	slot.liveReconnects = 0
}

func (a *app) matchingBrowserHandoffCookies(ch model.Channel) *browserPlaybackCookieJar {
	if a == nil || ch == nil {
		return nil
	}
	jar := a.browserHandoffCookieJarFor(ch)
	if jar == nil {
		return nil
	}
	ex := a.playerExtra()
	identity := browserHandoffChannelIdentity(ch)
	if ex.browserCookieIdentity != "" && ex.browserCookieIdentity != identity {
		return nil
	}
	if ex.browserCookieRegJar == jar && ex.browserCookieRegIdentity != "" && ex.browserCookieRegIdentity != identity {
		return nil
	}
	return jar
}

func (a *app) captureSplitSlotBrowserCookies(slot *splitSlot, ch model.Channel) {
	if slot == nil || ch == nil {
		return
	}
	if jar := a.matchingBrowserHandoffCookies(ch); jar != nil {
		slot.browserCookies = jar
		slot.browserCookieKey = browserHandoffChannelKey(ch)
		return
	}
	slot.browserCookies = nil
	slot.browserCookieKey = ""
}

func (slot *splitSlot) browserHandoffCookieJarFor(ch model.Channel) *browserPlaybackCookieJar {
	if slot == nil || ch == nil || slot.browserCookies == nil || slot.browserCookieKey == "" {
		return nil
	}
	if slot.browserCookieKey != browserHandoffChannelKey(ch) {
		return nil
	}
	return slot.browserCookies
}

func (slot *splitSlot) isTrustedLocalRoute() bool {
	return slot != nil && slot.trustedLocalFile && slot.activeRoute == 0
}

func (slot *splitSlot) routeChannel() model.Channel {
	if len(slot.routes) != 0 {
		return slot.routes[slot.activeRoute]
	}
	return *slot.channel
}

// beginSplitAudioClaim marks slot idx's startup as wanting the window's audio
// focus. Every new claim advances the audio/focus revision before stamping it,
// so a channel the user selected later owns a strictly newer revision: when an
// older startup's delayed route verdict lands after the newer tile already took
// the focus, the older claim is stale and cannot steal the sound back. A claim
// is still honored only if no explicit mute or tile selection happens before it
// is consumed.
func beginSplitAudioClaim(s *splitWindowState, idx int) {
	s.audioRev++
	s.slots[idx].claimAudioOnStart = true
	s.slots[idx].claimAudioRev = s.audioRev
}

// splitSlotAudioClaimPending reports whether slot idx's startup may still take
// the audio focus: the claim was recorded at the current audio revision, so no
// newer mute toggle or explicit tile choice has superseded it.
func splitSlotAudioClaimPending(s *splitWindowState, idx int) bool {
	if s == nil || idx < 0 || idx >= len(s.slots) {
		return false
	}
	return s.slots[idx].claimAudioOnStart && s.slots[idx].claimAudioRev == s.audioRev
}

// noteSplitAudioChoice increments the audio/focus revision after an explicit
// mute toggle or tile selection. Every startup claim recorded before it is now
// stale, so when its route verdict finally lands it opens with the user's
// latest mute state and audio owner instead of taking the focus back.
func (a *app) noteSplitAudioChoice(s *splitWindowState) {
	if s == nil {
		return
	}
	s.audioRev++
}

func (a *app) claimSplitSlotAudio(s *splitWindowState, idx int) {
	slot := &s.slots[idx]
	if !slot.claimAudioOnStart {
		return
	}
	slot.claimAudioOnStart = false
	if slot.claimAudioRev != s.audioRev {
		// A newer mute toggle or explicit tile selection superseded this startup
		// while its route verdict was pending. Honor the latest choice: the tile
		// still starts, but the current focus state decides whether it is heard.
		a.applySplitAudioFocus()
		return
	}
	if s.zoomedSlot >= 0 && s.zoomedSlot != idx {
		// A background tile finishing its startup while another tile is zoomed
		// must not steal the sound from the picture on screen.
		a.applySplitAudioFocus()
		return
	}
	a.muteMainPlayerForSplit()
	s.globalMuted = false
	s.activeSlot = idx
	a.clearDeferredSplitAudioHandoff(s)
	a.applySplitAudioFocus()
}

// startSlotPlayback starts (or restarts) the native relay + video pipeline for slot idx.
func (a *app) startSlotPlayback(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return
	}
	if s.deferredAudioHandoff && s.deferredAudioHandoffIdx == idx {
		a.clearDeferredSplitAudioHandoff(s)
	}
	slot := &s.slots[idx]
	// Restarting the same tile keeps its native surface warm: the pipeline is
	// stopped in place and the next channel reopens the same engine.
	wakePosition := slot.wakePosition
	detachSplitSlotPlayback(slot)
	slot.wakePosition = wakePosition
	a.startDetachedSplitSlotPlayback(s, idx)
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

func (a *app) startDetachedSplitSlotPlayback(s *splitWindowState, idx int) {
	slot := &s.slots[idx]
	for {
		failure := a.prepareSplitSlotPlayback(s, idx)
		if failure == "" {
			return
		}
		if !advanceSplitSlotRoute(slot) {
			a.finishSplitSlotRouteFailure(s, idx, failure)
			return
		}
	}
}

var (
	splitLoopbackNoProxyOnce   sync.Once
	splitLoopbackNoProxyClient *http.Client
)

// splitLoopbackNoProxyHTTPClient returns a dedicated direct-only HTTP client
// (Proxy: nil) so probing or reading an app-owned local loopback relay URL
// never routes 127.0.0.1/localhost through HTTP_PROXY or a custom proxy.
func splitLoopbackNoProxyHTTPClient() *http.Client {
	splitLoopbackNoProxyOnce.Do(func() {
		var tr *http.Transport
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
			tr = base.Clone()
		} else {
			tr = &http.Transport{}
		}
		tr.Proxy = nil
		splitLoopbackNoProxyClient = &http.Client{Transport: tr}
	})
	return splitLoopbackNoProxyClient
}

// splitOwnsLocalRelayURL reports whether rawURL is the exact LocalURL of an
// active relay session or DLNA loopback guard/upload proxy owned by this app
// (including any live split-slot relay session).
func (a *app) splitOwnsLocalRelayURL(rawURL string) bool {
	if a == nil {
		return false
	}
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	if a.ownsLocalRelayURL(trimmed) {
		return true
	}
	if a.dlnaRecv != nil && a.dlnaRecv.OwnsUploadedMediaURL(trimmed) {
		return true
	}
	if s, ok := a.lookupSplitState(); ok && s != nil {
		for i := range s.slots {
			if sess := s.slots[i].relaySess; sess != nil && sess.LocalURL != "" && sess.LocalURL == trimmed {
				return true
			}
		}
	}
	return false
}

// prepareSplitSlotPlayback returns route setup errors before starting a pipeline.
func (a *app) prepareSplitSlotPlayback(s *splitWindowState, idx int) string {
	slot := &s.slots[idx]
	if slot.channel == nil {
		return ""
	}

	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	ch := slot.routeChannel()
	rawURL := splitSlotRawURL(slot)
	cfg := a.findConfigByID(slot.configID)
	stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken := a.stalkerParamsForChannel(cfg, ch)
	stalkerMediaType, stalkerSeries := stalkerMediaParamsForChannel(ch)
	hasStalkerLink := stalkerCmd != "" && stalkerPortal != "" && stalkerMAC != ""

	if hasStalkerLink {
		// Companion fusion legs (if any) still pass the local-origin gate; the
		// Stalker-minted URL itself is gated strictly as a network stream once
		// CreateLinkForMedia resolves it.
		for _, member := range []string{ch[model.KeyFusionVideo], ch[model.KeyFusionAudio]} {
			member = normalizePlaybackRawURL(member)
			if member != "" && !isBuiltInNetworkStreamURL(member) &&
				!a.allowsLocalFileOrigin(slot.configID, cfg, ch, member, false, stalkerCmd, localFileLaunchSplit, false) {
				a.refuseSplitLocalOrigin(s, idx)
				return ""
			}
		}
		return a.startSplitSlotStalkerPlayback(s, idx, cfg, ch, stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken, stalkerMediaType, stalkerSeries)
	}

	if _, refused := a.splitSlotLocalOriginGate(cfg, ch, slot.configID, rawURL, slot.isTrustedLocalRoute()); refused {
		a.refuseSplitLocalOrigin(s, idx)
		return ""
	}
	if rawURL == "" {
		return tr("播放地址为空")
	}
	if dlnaChannelHasCastProvenance(ch) {
		guardedURL, guard, ok := a.prepareDLNAReplayGuard(ch, rawURL)
		if !ok {
			return tr("播放失败") + ": " + redactDisplayURL(rawURL)
		}
		if guard != nil {
			if slot.dlnaReplayGuard != nil && slot.dlnaReplayGuard != guard {
				slot.dlnaReplayGuard.stop()
			}
			slot.dlnaReplayGuard = guard
			rawURL = guardedURL
		}
	}
	opts, optsErr := a.splitSlotStreamOptionsForRoute(cfg, ch, rawURL, slot)
	applySplitLowMemoryStreamOptions(s, &opts)
	if optsErr != nil {
		if slot.dlnaReplayGuard != nil {
			slot.dlnaReplayGuard.stop()
			slot.dlnaReplayGuard = nil
		}
		if errors.Is(optsErr, errSplitLocalOrigin) {
			a.refuseSplitLocalOrigin(s, idx)
			return ""
		}
		return tr("代理配置无效：") + optsErr.Error()
	}
	if !s.pollHealth {
		s.nextHealthCheck = time.Time{}
	}
	startID := nextSplitStartID()
	slot.startID = startID
	slot.loading = true
	slot.errMsg = ""
	// Each attempt begins with no engine evidence; startup records what it
	// actually reached so the one-shot engine fallback judges real modes.
	slot.lastRelayMode = ""
	if splitSlotPlaybackFn != nil {
		defer closeBrowserHandoffIdleConnections(opts.HTTPClient)
		// The hook stands in for a pipeline and may attach a relay-backed player.
		a.releaseSplitSlotNativeSurface(slot)
		a.claimSplitSlotAudio(s, idx)
		splitSlotPlaybackFn(a, idx, ch)
		a.applySplitAudioFocus()
		return ""
	}
	if a.tryStartSplitNativeSlot(s, idx, cfg, ch, rawURL, opts) {
		closeBrowserHandoffIdleConnections(opts.HTTPClient)
		return ""
	}
	a.startSplitSlotRelay(s, idx, opts)
	return ""
}

// startSplitSlotStalkerPlayback resolves a Stalker channel's CreateLinkForMedia
// target (off the UI thread when a dispatcher is installed) and opens the
// resolved stream natively with origin-scoped headers so portal credentials
// never leak to cross-origin CDNs.
func (a *app) startSplitSlotStalkerPlayback(
	s *splitWindowState,
	idx int,
	cfg *model.Config,
	ch model.Channel,
	stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken, stalkerMediaType, stalkerSeries string,
) string {
	slot := &s.slots[idx]
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	portalClient, clientErr := a.httpClientForChannel(cfg, ch)
	if clientErr != nil {
		return tr("代理配置无效：") + clientErr.Error()
	}
	_, _, portalHdrs := a.resolveChannelHeadersForTarget(cfg, ch, stalkerPortal)
	if !s.pollHealth {
		s.nextHealthCheck = time.Time{}
	}
	startID := nextSplitStartID()
	winGen := s.windowGen
	slot.startID = startID
	slot.loading = true
	slot.errMsg = ""
	slot.lastRelayMode = ""

	if splitSlotPlaybackFn != nil {
		defer closeBrowserHandoffIdleConnections(portalClient)
		a.releaseSplitSlotNativeSurface(slot)
		a.claimSplitSlotAudio(s, idx)
		splitSlotPlaybackFn(a, idx, ch)
		a.applySplitAudioFocus()
		return ""
	}

	timeout := time.Duration(max(2, int(a.settings.playTimeout)))*time.Second + 12*time.Second
	loadCtx, cancel := context.WithTimeout(a.baseContext(), timeout)
	slot.cancel = cancel

	resolve := func() (string, *source.StalkerClient, error) {
		sc := &source.StalkerClient{
			PortalURL: stalkerPortal,
			MAC:       stalkerMAC,
			Headers:   portalHdrs,
			Client:    portalClient,
		}
		if stalkerEndpoint != "" && stalkerToken != "" {
			sc.SeedSession(stalkerEndpoint, stalkerToken)
		}
		resolvedURL, err := sc.CreateLinkForMedia(loadCtx, stalkerCmd, stalkerMediaType, stalkerSeries)
		return resolvedURL, sc, err
	}

	if !a.hasDispatcher() {
		defer cancel()
		defer closeBrowserHandoffIdleConnections(portalClient)
		resolvedURL, sc, cErr := resolve()
		slot.cancel = nil
		if cErr != nil {
			return tr("Stalker 解析播放地址失败：") + cErr.Error()
		}
		return a.finishSplitStalkerResolvedOnUI(s, idx, cfg, ch, stalkerPortal, resolvedURL, sc, true)
	}

	go func() {
		defer cancel()
		defer closeBrowserHandoffIdleConnections(portalClient)
		resolvedURL, sc, cErr := resolve()
		if loadCtx.Err() == context.Canceled || a.isShuttingDown() {
			return
		}
		a.dispatchUI(changeSplitTiles|changeSplitLayout, func() {
			cur, ok := a.lookupSplitState()
			if !ok || cur.windowGen != winGen || a.isShuttingDown() {
				return
			}
			owner := splitStartupOwner(cur, startID)
			if owner < 0 {
				return
			}
			ownerSlot := &cur.slots[owner]
			ownerSlot.cancel = nil
			if cErr != nil {
				a.failSplitSlotRoute(owner, i18n.T(a.settings.language, "Stalker 解析播放地址失败：")+cErr.Error())
				return
			}
			curCfg := a.findConfigByID(ownerSlot.configID)
			if msg := a.finishSplitStalkerResolvedOnUI(cur, owner, curCfg, ownerSlot.routeChannel(), stalkerPortal, resolvedURL, sc, false); msg != "" {
				a.failSplitSlotRoute(owner, msg)
			}
		})
	}()
	a.publishUI(changeSplitTiles | changeSplitLayout)
	return ""
}

func (a *app) finishSplitStalkerResolvedOnUI(
	s *splitWindowState,
	idx int,
	cfg *model.Config,
	ch model.Channel,
	stalkerPortal, resolvedURL string,
	sc *source.StalkerClient,
	inline bool,
) string {
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	if sc != nil && cfg != nil && !cfg.Archive {
		_ = sc.SyncConfigMeta(cfg)
	}
	resolvedURL = normalizePlaybackRawURL(resolvedURL)
	if resolvedURL == "" {
		return tr("播放地址为空")
	}
	slot := &s.slots[idx]
	// A Stalker portal response is remote untrusted input: refuse any non-network
	// or local-file path regardless of local config provenance.
	if !isBuiltInNetworkStreamURL(resolvedURL) {
		a.refuseSplitLocalOrigin(s, idx)
		return ""
	}
	if _, refused := a.splitSlotLocalOriginGate(cfg, ch, slot.configID, resolvedURL, false); refused {
		a.refuseSplitLocalOrigin(s, idx)
		return ""
	}
	opts, optsErr := a.splitSlotStreamOptionsForResolvedStalker(cfg, ch, resolvedURL, stalkerPortal, slot)
	applySplitLowMemoryStreamOptions(s, &opts)
	if optsErr != nil {
		if errors.Is(optsErr, errSplitLocalOrigin) {
			a.refuseSplitLocalOrigin(s, idx)
			return ""
		}
		return tr("代理配置无效：") + optsErr.Error()
	}
	slot.streamURL = resolvedURL
	if a.tryStartSplitNativeSlot(s, idx, cfg, ch, resolvedURL, opts) {
		closeBrowserHandoffIdleConnections(opts.HTTPClient)
		return ""
	}
	if inline && (a.relaySrv == nil || !a.hasDispatcher()) {
		closeBrowserHandoffIdleConnections(opts.HTTPClient)
		return tr("播放运行时未就绪")
	}
	a.startSplitSlotRelay(s, idx, opts)
	return ""
}

// startSplitSlotRelay runs the RelayServer attempt for a slot whose native
// route was not taken. It may be reached inline from prepareSplitSlotPlayback
// or from the continuation of a deferred macOS proxy lookup, so it derives the
// startup token and window generation from the slot rather than from caller
// locals.
func (a *app) startSplitSlotRelay(s *splitWindowState, idx int, opts player.StreamOptions) {
	slot := &s.slots[idx]
	startID, winGen := slot.startID, s.windowGen
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	if a.relaySrv == nil || !a.hasDispatcher() {
		closeBrowserHandoffIdleConnections(opts.HTTPClient)
		a.finishSplitSlotRouteFailure(s, idx, tr("播放运行时未就绪"))
		return
	}
	a.releaseSplitSlotNativeSurface(slot)
	a.claimSplitSlotAudio(s, idx)
	// The slot's own fallback state decides which APTV Ch. 7.1 engine this
	// attempt uses; every other option still comes from the shared builder.
	// The system-fallback retry also pins the probe, so an extensionless HTTP
	// stream cannot escalate straight back into the FFmpeg engine it is
	// retrying away from.
	engine := a.splitEngineDecision(slot.triedAltEngine)
	opts.IsFinite = opts.IsFinite || (*slot.channel).IsMediaVOD()
	opts.ForceTransmux = engine.ForceTransmux
	opts.DisableProbeEscalation = engine.DisableProbeEscalation

	loadCtx, cancel := context.WithTimeout(a.baseContext(), opts.Timeout+12*time.Second)
	slot.cancel = cancel
	relaySrv := a.relaySrv
	go func() {
		defer cancel()
		defer closeBrowserHandoffIdleConnections(opts.HTTPClient)
		sess, err := relaySrv.StartSession(loadCtx, opts)
		a.dispatchUI(changeSplitTiles|changeSplitLayout, func() {
			a.finishSplitStartup(startID, winGen, sess, err)
		})
	}()
}

// splitNativeHasSystemProxyEnv and splitNativeEffectiveSystemProxy wrap the
// source proxy probes so tests can deterministically exercise macOS system
// proxy policy without depending on host network settings.
var (
	splitNativeHasSystemProxyEnv    = source.HasSystemProxyEnv
	splitNativeEffectiveSystemProxy = source.EffectiveSystemProxyForURLWithError
)

// splitNativeProxySessionSupported reports whether the in-process native engine
// can consume RelayServer's native proxy session. Both libmpv targets (Linux
// and Windows) and the macOS appleplayer surface (KSPlayer/AVPlayer) render
// through one.
func splitNativeProxySessionSupported(goos string) bool {
	return goos == "windows" || goos == "linux" || goos == "darwin"
}

// splitSlotNativeEligible reports whether one split tile may open rawURL in the
// platform's in-process native engine. Headless playback (disableVideoOpen) and
// windows with no live UI keep the relay path; a FusionSync pair needs the
// relay's audio/video fusion; a slot that already fell back after a native
// failure must never reopen natively. Windows, Linux, and macOS can open HTTP(S)
// streams through a slot-owned native proxy session.
func (a *app) splitSlotNativeEligible(slot *splitSlot, ch model.Channel, opts player.StreamOptions, needsProxy bool) bool {
	return a.splitSlotNativeEligibleForOS(runtime.GOOS, slot, ch, opts, needsProxy)
}

func splitOptsHasBrowserHandoffCookies(opts player.StreamOptions) bool {
	if opts.HTTPClient == nil {
		return false
	}
	_, ok := opts.HTTPClient.Transport.(*browserHandoffCookieTransport)
	return ok
}

func (a *app) splitSlotNativeEligibleForOS(goos string, slot *splitSlot, ch model.Channel, opts player.StreamOptions, needsProxy bool) bool {
	if a.disableVideoOpen || !a.isLiveUI() {
		return false
	}
	if slot != nil && (slot.nativeFallbackToRelay || a.splitEngineDecision(slot.triedAltEngine).RelayFallback) {
		return false
	}
	if isSplitFusionChannel(ch) || streamOptionsRequireRelay(opts) {
		return false
	}
	if needsProxy {
		return splitNativeProxySessionSupported(goos) && a.relaySrv != nil
	}
	if splitOptsHasBrowserHandoffCookies(opts) {
		return false
	}
	if (goos == "windows" || goos == "linux") && a.splitOwnsLocalRelayURL(opts.URL) {
		return true
	}
	return opts.ProxyURL == "" && !opts.DisableSystemProxy
}

// splitDarwinProxyLookupAsync runs one ambiguous macOS proxy-policy lookup off
// the UI thread. MyGo's resolver can spend several seconds evaluating a PAC
// script for a single URL, so the split window never waits for it inline while
// a dispatcher exists. Headless runtimes have no UI loop to protect, so they
// run it inline and stay deterministic; tests may replace it to observe the
// deferred path.
var splitDarwinProxyLookupAsync = func(fn func()) { go fn() }

// splitSlotDarwinProxyPolicyApplies reports whether deciding between direct
// playback and the native proxy session for this route requires the macOS
// system proxy resolver. Forced AVPlayer cannot consume the relay session, an
// app-owned relay URL is already local, and non-HTTP targets carry no system
// HTTP proxy policy.
func (a *app) splitSlotDarwinProxyPolicyApplies(goos, backendKind, plannedEngine, playTarget string, ownedRelay bool) bool {
	return goos == "darwin" &&
		strings.EqualFold(strings.TrimSpace(backendKind), backendKindAppleplayer) &&
		!strings.EqualFold(strings.TrimSpace(plannedEngine), player.EngineAVPlayer) &&
		!ownedRelay && isHTTPOrHTTPSURL(playTarget)
}

// splitSlotDarwinHasProxyPolicy resolves the macOS system/env proxy policy for
// one route. It may evaluate a PAC script, so UI-thread callers must first ask
// splitSlotNativeProxyPlan; the deferred path runs this on a worker.
func (a *app) splitSlotDarwinHasProxyPolicy(goos, backendKind, plannedEngine, playTarget string, ownedRelay bool) bool {
	if !a.splitSlotDarwinProxyPolicyApplies(goos, backendKind, plannedEngine, playTarget, ownedRelay) {
		return false
	}
	if splitNativeHasSystemProxyEnv() {
		return true
	}
	if p, pErr := splitNativeEffectiveSystemProxy(playTarget); pErr != nil || p != "" {
		return true
	}
	return false
}

// splitSlotNeedsNativeProxyWithPolicy applies the shared native-proxy policy
// with an already-resolved macOS system proxy verdict.
func (a *app) splitSlotNeedsNativeProxyWithPolicy(goos, backendKind, plannedEngine, rawURL string, opts player.StreamOptions, hasDarwinProxyPolicy bool) bool {
	if splitOptsHasBrowserHandoffCookies(opts) {
		return true
	}
	ownedRelay := a.splitOwnsLocalRelayURL(rawURL)
	return nativeProxyPolicyNeedsRelay(goos, backendKind, plannedEngine, rawURL, opts.ProxyURL, opts.DisableSystemProxy, opts.Headers, ownedRelay, hasDarwinProxyPolicy)
}

// splitSlotNativeProxyPlan resolves what the UI thread can know without the
// macOS system proxy resolver. needsProxy is final unless lookupNeeded is set:
// then only splitSlotDarwinHasProxyPolicy on a worker can decide between the
// direct engine and the native proxy session. A route whose relay requirement
// is already certain (custom proxy, disabled system proxy, extra headers,
// Windows' non-owned loopback, or HTTPS on appleplayer) never triggers the
// lookup, so its PAC script is never evaluated.
func (a *app) splitSlotNativeProxyPlan(goos, backendKind, plannedEngine, rawURL string, opts player.StreamOptions) (needsProxy, lookupNeeded bool) {
	if splitOptsHasBrowserHandoffCookies(opts) {
		return true, false
	}
	ownedRelay := a.splitOwnsLocalRelayURL(rawURL)
	if nativeProxyPolicyNeedsRelay(goos, backendKind, plannedEngine, rawURL, opts.ProxyURL, opts.DisableSystemProxy, opts.Headers, ownedRelay, false) {
		return true, false
	}
	if a.splitSlotDarwinProxyPolicyApplies(goos, backendKind, plannedEngine, rawURL, ownedRelay) {
		return false, true
	}
	return false, false
}

// beginSplitDarwinProxyLookup defers one ambiguous macOS proxy route to a
// cancellable worker. The tile's surface already exists but has not been
// opened. The worker checks the lookup context before publishing, and the
// continuation re-resolves the startup token, window generation and shutdown
// state before it may open the surface, so a replaced tile or a closed window
// is never resurrected.
func (a *app) beginSplitDarwinProxyLookup(s *splitWindowState, idx int, rawURL string, opts player.StreamOptions, backendKind, plannedEngine string) {
	slot := &s.slots[idx]
	startID, winGen := slot.startID, s.windowGen
	ownedRelay := a.splitOwnsLocalRelayURL(rawURL)
	ctx, cancel := context.WithCancel(a.baseContext())
	slot.cancel = cancel
	run := func() {
		defer cancel()
		hasPolicy := false
		if ctx.Err() == nil {
			hasPolicy = a.splitSlotDarwinHasProxyPolicy(runtime.GOOS, backendKind, plannedEngine, rawURL, ownedRelay)
		}
		if ctx.Err() != nil {
			return
		}
		a.dispatchUI(changeSplitTiles|changeSplitLayout, func() {
			a.finishSplitDarwinProxyLookup(startID, winGen, rawURL, opts, backendKind, plannedEngine, hasPolicy)
		})
	}
	if !a.hasDispatcher() {
		run()
		return
	}
	splitDarwinProxyLookupAsync(run)
}

// finishSplitDarwinProxyLookup continues a deferred native start on the UI
// thread. A stale token or window generation, a shutdown, or a slot that lost
// its channel or surface drops the result; otherwise the tile either opens on
// the native engine with the now-known proxy route or continues on the relay.
func (a *app) finishSplitDarwinProxyLookup(startID, winGen uint64, rawURL string, opts player.StreamOptions, backendKind, plannedEngine string, hasPolicy bool) {
	s, ok := a.lookupSplitState()
	if !ok || s.windowGen != winGen || a.isShuttingDown() {
		return
	}
	owner := splitStartupOwner(s, startID)
	if owner < 0 {
		return
	}
	slot := &s.slots[owner]
	surf := slot.nativeSurf
	if slot.channel == nil || surf == nil {
		return
	}
	slot.cancel = nil
	needsProxy := a.splitSlotNeedsNativeProxyWithPolicy(runtime.GOOS, backendKind, plannedEngine, rawURL, opts, hasPolicy)
	if !a.splitSlotNativeEligibleForOS(runtime.GOOS, slot, slot.routeChannel(), opts, needsProxy) {
		a.startSplitSlotRelay(s, owner, opts)
		return
	}
	openCfg := a.splitNativeOpenConfig(s, owner, surf, rawURL, opts)
	req := player.PlanNativeOpenRequest(openCfg)
	if !a.startSplitNativeOpen(s, owner, rawURL, opts, surf, openCfg, req, needsProxy, false) {
		a.startSplitSlotRelay(s, owner, opts)
	}
}

// tryStartSplitNativeSlot handles terminal origin refusals and attempts playback
// on the platform's native player. A channel change reuses a warm surface when
// possible. If the engine is unavailable, opening fails, or the channel is
// ineligible, the caller continues with relay playback. An ambiguous macOS
// proxy route is resolved by a worker after the surface exists but before it is
// opened, and reports as handled: the continuation either opens the surface or
// runs the relay startup itself.
func (a *app) tryStartSplitNativeSlot(s *splitWindowState, idx int, cfg *model.Config, ch model.Channel, rawURL string, opts player.StreamOptions) bool {
	if s == nil || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return false
	}
	slot := &s.slots[idx]
	if _, refused := a.splitSlotLocalOriginGate(cfg, ch, slot.configID, rawURL, slot.isTrustedLocalRoute()); refused {
		a.refuseSplitLocalOrigin(s, idx)
		return true
	}
	// Only explicit policy is certain before the surface exists; the platform
	// engine kind is resolved once openSplitNativeSlot has one.
	needsProxy, _ := a.splitSlotNativeProxyPlan(runtime.GOOS, "", "", rawURL, opts)
	if !a.splitSlotNativeEligible(slot, ch, opts, needsProxy) {
		// The warm surface cannot play this relay-backed channel: close it so the
		// relay's picture is what the tile renders.
		a.releaseSplitSlotNativeSurface(slot)
		return false
	}
	return a.openSplitNativeSlot(s, idx, rawURL, opts, needsProxy)
}

// splitLowMemoryProfile reports whether the active layout runs enough simultaneous streams to
// need the reduced decoder budget. Six and nine tiles land on the low-memory plan.
func splitLowMemoryProfile(s *splitWindowState) bool {
	return s != nil && splitLayoutSlotCount(s.layoutMode) >= 6
}

func applySplitLowMemoryStreamOptions(s *splitWindowState, opts *player.StreamOptions) {
	if !splitLowMemoryProfile(s) {
		return
	}
	opts.QualityEnhance = false
	opts.FrameInterp = false
	if opts.PreferredDPI == player.DPIMain {
		opts.PreferredDPI = player.DPILow
	}
	opts.MiniBufferTimeSec = min(opts.MiniBufferTimeSec, 3)
}

// splitNativeOpenConfig builds one tile's native open request. It is shared by
// the direct open and the continuation of a deferred macOS proxy lookup, so the
// audio focus and every APTV Ch. 7.1 policy field stay identical on both paths.
func (a *app) splitNativeOpenConfig(s *splitWindowState, idx int, surf nativePlayerSurface, rawURL string, opts player.StreamOptions) player.NativeOpenConfig {
	muted := a.slotMuted(idx)
	if !muted && (splitSlotShouldPauseBehindZoom(s, idx) || s.slots[idx].zoomPaused) {
		muted = true
	}
	if splitSlotAudioClaimPending(s, idx) && !splitSlotShouldPauseBehindZoom(s, idx) && !s.slots[idx].zoomPaused && (s.zoomedSlot < 0 || s.zoomedSlot == idx) {
		mainAudible := !a.player.muted && a.player.playing && a.activePlayerAttached()
		otherTileAudible := s.activeSlot != idx && splitSlotAudible(s, s.activeSlot)
		muted = mainAudible || otherTileAudible
	}
	lowMemory := splitLowMemoryProfile(s)
	preferredDPI := a.preferredDPIEnum()
	qualityEnhance := opts.QualityEnhance
	frameInterp := opts.FrameInterp
	miniBuffer := float64(a.settings.miniBufferTime)
	if lowMemory {
		// Dense grids trade enhancement filters and decoder memory for stability.
		// Only the unset "默认" preference is nudged to the fluent variant; an
		// explicit "高清优先" is never overridden.
		if preferredDPI == player.DPIMain {
			preferredDPI = player.DPILow
		}
		qualityEnhance = false
		frameInterp = false
		if miniBuffer > 3.0 {
			miniBuffer = 3.0
		}
	}
	liveStream := false
	if !opts.IsFinite {
		if idx >= 0 && idx < len(s.slots) && s.slots[idx].channel != nil {
			liveStream = splitSlotLiveSource(&s.slots[idx])
		} else {
			liveStream = splitLiveStreamURL(rawURL)
		}
	}
	// The tile's request is planned by the same APTV Ch. 7.1 policy as the
	// single-player window, so its HomePod audio advance, buffer window,
	// rate/volume clamps, and engine token (libmpv surfaces always plan mpv)
	// cannot drift from the main player's.
	return player.NativeOpenConfig{
		PlayURL:               rawURL,
		DefaultPlayer:         a.settings.defaultPlayer,
		BackendKind:           surf.BackendKind(),
		UserAgent:             opts.UserAgent,
		Referer:               opts.Referer,
		Headers:               opts.Headers,
		PreferredDPI:          string(preferredDPI),
		TimeoutSec:            int(a.settings.playTimeout),
		ForceAVSync:           a.settings.forceAVSync,
		HardwareDecode:        a.settings.hardwareDecode,
		SecondOpen:            a.settings.secondOpen,
		MiniBufferSec:         miniBuffer,
		AutoDeinterlace:       a.settings.autoDeinterlace,
		DeinterlaceDoubleRate: a.settings.deinterlaceDoubleRate,
		RTSPOverTCP:           a.settings.rtspOverTCP,
		HomePodMode:           a.settings.homePodMode,
		QualityEnhance:        qualityEnhance,
		FrameInterp:           frameInterp,
		AspectMode:            splitAspectIndex(a.settings.defaultAspect),
		AutoPlay:              !splitSlotShouldPauseBehindZoom(s, idx),
		Volume:                a.splitNativeVolume(),
		Muted:                 muted,
		Rate:                  a.splitNativeRate(),
		LowMemoryProfile:      lowMemory,
		LiveStream:            liveStream,
	}
}

func (a *app) openSplitNativeSlot(s *splitWindowState, idx int, rawURL string, opts player.StreamOptions, needsProxy bool) bool {
	slot := &s.slots[idx]
	surf := slot.nativeSurf
	createdSurf := false
	if surf == nil {
		created, err := newNativePlayerSurface()
		if err != nil {
			if created != nil {
				_ = created.Close()
			}
			return false
		}
		if created == nil {
			return false
		}
		surf = created
		createdSurf = true
	}
	openCfg := a.splitNativeOpenConfig(s, idx, surf, rawURL, opts)
	req := player.PlanNativeOpenRequest(openCfg)
	plannedNeedsProxy, lookupNeeded := a.splitSlotNativeProxyPlan(runtime.GOOS, surf.BackendKind(), req.Engine, rawURL, opts)
	if plannedNeedsProxy || needsProxy {
		needsProxy = true
	}
	if lookupNeeded && !needsProxy {
		// The route depends on the macOS system proxy resolver. Keep the
		// unopened surface on the slot so close/switch paths can release it,
		// and continue on the UI thread once a worker has the verdict; the PAC
		// script is never evaluated here.
		slot.nativeSurf = surf
		a.beginSplitDarwinProxyLookup(s, idx, rawURL, opts, surf.BackendKind(), req.Engine)
		return true
	}
	return a.startSplitNativeOpen(s, idx, rawURL, opts, surf, openCfg, req, needsProxy, createdSurf)
}

// splitSlotOpenKind classifies a split tile's native open from explicit
// metadata and transport protocol before any engine duration is consulted.
func splitSlotOpenKind(slot *splitSlot, rawURL string, opts player.StreamOptions) nativeLoadKind {
	if opts.IsFinite {
		return nativeLoadFinite
	}
	if slot != nil {
		if slot.channel != nil && (slot.routeChannel().IsMediaVOD() || (*slot.channel).IsMediaVOD()) {
			return nativeLoadFinite
		}
		if slot.isTrustedLocalRoute() {
			return nativeLoadFinite
		}
		if slot.channel != nil && slot.routeChannel().IsMediaLive() {
			return nativeLoadLive
		}
	}
	if nativeLiveTransportURL(rawURL) {
		return nativeLoadLive
	}
	if nativeFiniteMediaExtension(nativeStreamExtension(rawURL)) {
		return nativeLoadFinite
	}
	return nativeLoadUnknown
}

func splitInconclusiveMeansLive(slot *splitSlot, rawURL string) bool {
	if slot != nil && (slot.isTrustedLocalRoute() || (slot.channel != nil && (slot.routeChannel().IsMediaVOD() || (*slot.channel).IsMediaVOD()))) {
		return false
	}
	switch nativeStreamExtension(rawURL) {
	case ".m3u8", ".m3u":
		return true
	default:
		return false
	}
}

// splitPreOpenProbeState maps a pre-open probe verdict to the slot's
// initial nativeHLS state and LiveStream flag. Only definitive Live or Finite
// verdicts lock in the state; a timed-out or inconclusive pre-open probe keeps
// nativeHLSUnknown so post-open probing remains armed before any EOF reconnect.
func splitPreOpenProbeState(slot *splitSlot, rawURL string, result nativeHLSProbeResult) (nativeHLSState, bool) {
	switch result {
	case nativeHLSProbeLive:
		return nativeHLSLive, true
	case nativeHLSProbeFinite:
		return nativeHLSFinite, false
	default:
		return nativeHLSUnknown, splitInconclusiveMeansLive(slot, rawURL)
	}
}

// startSplitNativeOpen performs the actual open on an existing surface,
// optionally through the relay's native proxy session. Ambiguous HTTP feeds
// (untyped HLS/DASH/TS/extensionless streams) are probed before submitting Open
// ONLY when playback goes through our native proxy session (which shares the
// initial upstream response 1-shot so single-use playback URLs are never
// consumed twice). Direct non-proxied opens skip the pre-open GET and keep
// post-open probing armed instead.
func (a *app) startSplitNativeOpen(s *splitWindowState, idx int, rawURL string, opts player.StreamOptions, surf nativePlayerSurface, openCfg player.NativeOpenConfig, req player.BackendOpenRequest, needsProxy, createdSurf bool) bool {
	slot := &s.slots[idx]
	var sess *player.Session
	if needsProxy {
		if !splitNativeProxySessionSupported(runtime.GOOS) || a.relaySrv == nil {
			if createdSurf {
				_ = surf.Close()
			} else {
				a.releaseSplitSlotNativeSurface(slot)
			}
			return false
		}
		// The engine selects variants and applies these filters itself. With
		// preselection off, session creation performs no upstream I/O on the UI thread.
		proxyOpts := opts
		if strings.TrimSpace(proxyOpts.URL) == "" {
			proxyOpts.URL = rawURL
		}
		proxyOpts.AudioTrackIndex = 0
		proxyOpts.ExplicitAudioTrack = false
		proxyOpts.HLSPreselect = false
		proxyOpts.AudioDelayMs = 0
		proxyOpts.ForceTransmux = false
		proxyOpts.AutoDeinterlace = false
		proxyOpts.DeinterlaceDoubleRate = false
		proxyOpts.QualityEnhance = false
		proxyOpts.FrameInterp = false
		proxyOpts.ForceAVSync = false
		var err error
		sess, err = a.relaySrv.StartNativeProxySession(a.baseContext(), proxyOpts)
		if err != nil {
			if createdSurf {
				_ = surf.Close()
			}
			return false
		}
		// Transfer ownership to the slot only after its surface opens (or is parked for pre-open probe).
		defer func() {
			if slot.relaySess != sess {
				splitStopSessionFn(sess)
			}
		}()
		openCfg.PlayURL = sess.LocalURL
		openCfg.UserAgent = ""
		openCfg.Referer = ""
		openCfg.Headers = nil
	}

	openKind := splitSlotOpenKind(slot, rawURL, opts)
	resolvedState := nativeHLSUnknown
	switch openKind {
	case nativeLoadLive:
		resolvedState = nativeHLSLive
		openCfg.LiveStream = true
	case nativeLoadFinite:
		resolvedState = nativeHLSFinite
		openCfg.LiveStream = false
	default:
		if sess != nil && nativeHLSProbeCandidate(rawURL) {
			probe := nativeHLSProbe{
				client: splitLoopbackNoProxyHTTPClient(), url: openCfg.PlayURL, mediaURL: rawURL,
				ua: openCfg.UserAgent, headers: openCfg.Headers, preferredDPI: opts.PreferredDPI, ownedRelay: true,
			}
			if a.hasDispatcher() {
				slot.nativeSurf = surf
				slot.relaySess = sess
				slot.nativeHLS = nativeHLSChecking
				slot.nativeHLSProbe = nil
				startID, winGen := slot.startID, s.windowGen
				ctx, cancel := context.WithTimeout(a.baseContext(), nativePreOpenProbeTimeout)
				slot.cancel = cancel
				sess.BeginPreOpenProbe()
				go func() {
					defer cancel()
					defer sess.EndPreOpenProbe()
					result := probe.classify(ctx)
					sess.EndPreOpenProbe()
					a.dispatchUI(changeSplitTiles|changeSplitLayout, func() {
						a.finishSplitPreOpenProbe(startID, winGen, rawURL, opts, surf, sess, result)
					})
				}()
				a.publishUI(changeSplitTiles | changeSplitLayout)
				return true
			}
			ctx, cancel := context.WithTimeout(a.baseContext(), nativePreOpenProbeTimeout)
			sess.BeginPreOpenProbe()
			result := probe.classify(ctx)
			sess.EndPreOpenProbe()
			cancel()
			resolvedState, openCfg.LiveStream = splitPreOpenProbeState(slot, rawURL, result)
		} else {
			openCfg.LiveStream = splitSlotLiveSource(slot)
		}
	}

	req = player.PlanNativeOpenRequest(openCfg)
	return a.completeSplitNativeOpen(s, idx, rawURL, opts, surf, openCfg, req, sess, resolvedState)
}

func (a *app) finishSplitPreOpenProbe(startID, winGen uint64, rawURL string, opts player.StreamOptions, surf nativePlayerSurface, sess *player.Session, result nativeHLSProbeResult) {
	s, ok := a.lookupSplitState()
	if !ok || s.windowGen != winGen || a.isShuttingDown() {
		return
	}
	owner := splitStartupOwner(s, startID)
	if owner < 0 {
		return
	}
	slot := &s.slots[owner]
	if slot.channel == nil || slot.nativeSurf != surf || slot.nativeHLS != nativeHLSChecking {
		return
	}
	slot.cancel = nil
	// Recompute the open configuration from current slot, zoom, and audio state:
	// the viewer may have exited zoom or toggled audio focus while the probe ran.
	openCfg := a.splitNativeOpenConfig(s, owner, surf, rawURL, opts)
	if sess != nil {
		openCfg.PlayURL = sess.LocalURL
		openCfg.UserAgent = ""
		openCfg.Referer = ""
		openCfg.Headers = nil
	}
	resolvedState, liveStream := splitPreOpenProbeState(slot, rawURL, result)
	openCfg.LiveStream = liveStream
	req := player.PlanNativeOpenRequest(openCfg)
	if !a.completeSplitNativeOpen(s, owner, rawURL, opts, surf, openCfg, req, sess, resolvedState) {
		a.startSplitSlotRelay(s, owner, opts)
	}
}

func (a *app) completeSplitNativeOpen(s *splitWindowState, idx int, rawURL string, opts player.StreamOptions, surf nativePlayerSurface, openCfg player.NativeOpenConfig, req player.BackendOpenRequest, sess *player.Session, resolvedState nativeHLSState) bool {
	slot := &s.slots[idx]
	if err := openNativeSurfaceFromRequest(surf, req); err != nil {
		if sess != nil && slot.relaySess == sess {
			splitStopSessionFn(sess)
			slot.relaySess = nil
		}
		_ = surf.Close()
		slot.nativeSurf = nil
		slot.nativeHLS = nativeHLSUnknown
		slot.nativeHLSProbe = nil
		slot.aspectIdx = 0
		if a.settings.defaultPlayer == "系统播放器" && a.settings.enhancedSystemPlayer {
			slot.triedAltEngine = true
		}
		a.publishUI(changeSplitTiles | changeSplitLayout)
		return false
	}
	slot.nativeSurf = surf
	slot.relaySess = sess
	slot.nativeHLS = resolvedState
	slot.nativeHLSProbe = nil
	slot.aspectIdx = req.AspectMode
	slot.loading = false
	slot.errMsg = ""
	// claimSplitSlotAudio consumes a stale claim (applying the latest focus
	// state) as well as a current one, so the flag never lingers.
	if slot.claimAudioOnStart {
		a.claimSplitSlotAudio(s, idx)
	} else {
		a.applySplitAudioFocus()
	}
	if splitSlotShouldPauseBehindZoom(s, idx) {
		surf.SetMuted(true)
		surf.Pause()
		slot.liveProgress = splitLiveProgress{}
		slot.zoomPaused = true
		if !a.splitShouldHoldMainPlayerMute(s) {
			a.restoreMainPlayerAudioAfterSplit(s)
		}
	} else if a.applyDeferredSplitAudioHandoff(s) {
		a.applySplitAudioFocus()
	}
	// A reused surface was detached before this open; a leftover subscription can
	// therefore only be a stale closer, never the live one.
	if slot.nativeUnsub != nil {
		_ = slot.nativeUnsub.Close()
		slot.nativeUnsub = nil
	}
	if resolvedState == nativeHLSUnknown && !opts.IsFinite && (slot.channel == nil || !(*slot.channel).IsMediaVOD()) && a.hasDispatcher() && nativeHLSProbeCandidate(rawURL) {
		client := opts.HTTPClient
		ownedRelay := sess != nil || a.splitOwnsLocalRelayURL(openCfg.PlayURL)
		if ownedRelay {
			client = splitLoopbackNoProxyHTTPClient()
		}
		slot.nativeHLSProbe = &nativeHLSProbe{client: client, url: openCfg.PlayURL, mediaURL: rawURL, ua: openCfg.UserAgent, headers: openCfg.Headers, preferredDPI: opts.PreferredDPI, ownedRelay: ownedRelay}
	}
	slot.nativeUnsub = a.subscribeSplitNativeSlot(slot.startID, s.windowGen, surf)
	a.syncDesktopDisplayAwake()
	a.publishUI(changeSplitTiles | changeSplitLayout)
	return true
}

// splitNativeVolume is the volume a split tile's native surface plays at: the
// main player's volume, so the split window follows the app-wide volume just as
// the single-player window does. Audio focus still decides which tile is heard.
func (a *app) splitNativeVolume() float64 {
	if a.player.isDLNAReceived && a.player.hasSavedOrdinaryAudio {
		return min(1, max(0, a.player.savedOrdinaryVolume))
	}
	return min(1, max(0, a.player.volume))
}

// splitNativeRate is the speed a split tile opens at. Multi-view tiles always
// start at normal speed: the single player's rate index remembers its last VOD
// choice, and inheriting it made a live tile open at, say, 2x and stay
// permanently time-shifted. A user can still change a tile's speed through the
// player after handing that tile over.
func (a *app) splitNativeRate() float64 {
	return 1
}

// subscribeSplitNativeSlot routes one native surface's telemetry to its slot
// through a single coalesced UI dispatch: native engines push snapshots from
// their own threads, and a burst of them repaints once, on the UI thread, with
// the newest state. The dispatch is scoped to the split window, so four native
// tiles never invalidate the main grid, the settings window, or the player
// several times a second. Ownership is resolved by the startup token on every
// delivery because a swap moves the token — and the surface with it — to a
// different slot index.
func (a *app) subscribeSplitNativeSlot(startID, winGen uint64, surf nativePlayerSurface) io.Closer {
	var pending atomic.Bool
	var latest atomic.Pointer[player.BackendSnapshot]
	return surf.OnUpdate(func(snap player.BackendSnapshot) {
		latest.Store(&snap)
		if !pending.CompareAndSwap(false, true) {
			return
		}
		a.dispatchUI(changeSplitTiles|changeSplitLayout, func() {
			pending.Store(false)
			if newest := latest.Load(); newest != nil {
				a.applySplitNativeSnapshot(startID, winGen, surf, *newest)
			}
		})
	})
}

// applySplitNativeSnapshot stores one snapshot on the slot that owns startID,
// provided that slot still holds this exact surface and the window generation
// has not been replaced since the subscription was made. A "failed" snapshot is
// the engine's asynchronous verdict on the stream (a codec it cannot decode, a
// mid-stream engine fault), so it also routes the tile through its one relay
// fallback.
func (a *app) applySplitNativeSnapshot(startID, winGen uint64, surf nativePlayerSurface, snap player.BackendSnapshot) {
	cur, ok := a.lookupSplitState()
	if !ok || cur.windowGen != winGen {
		return
	}
	owner := splitStartupOwner(cur, startID)
	if owner < 0 {
		return
	}
	slot := &cur.slots[owner]
	if slot.nativeSurf != surf {
		return
	}
	if surf.BackendKind() == backendKindLibmpv {
		// libmpv can deliver an already queued snapshot to a listener added
		// during a warm reopen. Open resets the backend's cached snapshot.
		snap = surf.Snapshot()
	}
	wasPlaying := splitSlotActivelyPlaying(slot)
	wasEnded := splitSlotEnded(slot)
	slot.nativeSnap = snap
	a.publishUI(changeSplitTiles | changeSplitLayout)
	// A finite tile that just reached EOF must not keep audio exclusivity over
	// its live siblings. The transition test (rather than the current state)
	// keeps a deliberately refocused finished tile from stealing focus back.
	if !wasEnded && splitSlotEnded(slot) {
		a.reconcileSplitAudioOwnerAfterEnd(owner)
	} else if wasEnded && !splitSlotEnded(slot) && cur.deferredAudioHandoff && cur.deferredAudioHandoffIdx == owner {
		a.clearDeferredSplitAudioHandoff(cur)
	}
	nowPlaying := splitSlotActivelyPlaying(slot)
	if wasPlaying != nowPlaying {
		a.syncDesktopDisplayAwake()
	}
	if slot.powerPaused || a.isDesktopPowerSuspended() {
		// A tile paused for system sleep keeps its wake-reconnect contract: the
		// network loss sleep causes can surface as a "failed" or "ended" engine
		// snapshot, and acting on it would clear powerPaused, pin the tile to
		// the relay path and leave an error card where the wake handler expects
		// a tile to reconnect. The snapshot is recorded for diagnostics only.
		return
	}
	if wasPlaying && !nowPlaying && !a.splitShouldHoldMainPlayerMute(cur) {
		a.restoreMainPlayerAudioAfterSplit(cur)
	} else if !wasPlaying && nowPlaying && splitSlotAudible(cur, owner) {
		a.muteMainPlayerForSplit()
	}
	if snap.State == "failed" {
		a.handleSplitNativeSnapshotFailure(cur, owner, surf, snap)
		return
	}
	if probe := slot.nativeHLSProbe; probe != nil && (finiteNativeDuration(snap.DurationSec) > 0 || snap.State == "ended") {
		if a.applySplitSessionManifestLiveness(cur, owner, slot) {
			// Manifest evidence already observed from playback's proxied fetch.
		} else {
			slot.nativeHLSProbe = nil
			slot.nativeHLS = nativeHLSChecking
			ctx, cancel := context.WithTimeout(a.baseContext(), 3*time.Second)
			slot.cancel = cancel
			go func() {
				defer cancel()
				result, rejected := probe.classifyWithMeta(ctx)
				a.dispatchUI(changeSplitTiles|changeSplitLayout, func() { a.finishSplitNativeHLSProbeWithRejection(startID, winGen, result, rejected) })
			}()
		}
	}
	if nativeSnapshotPlaybackStarted(snap) {
		slot.routeFailoverHops = 0
	}
	if nativeSnapshotReady(snap) && slot.wakePosition > 0 {
		position := slot.wakePosition
		slot.wakePosition = 0
		surf.Seek(position.Seconds())
	}
	if !splitSlotFinite(slot) && slot.nativeHLS != nativeHLSChecking && slot.nativeHLSProbe == nil && (snap.State == "ended" || (!cur.pollHealth && nativeLiveStatePlaying(snap.State))) {
		cur.nextHealthCheck = time.Time{}
	}
}

func (a *app) applySplitSessionManifestLiveness(s *splitWindowState, owner int, slot *splitSlot) bool {
	if slot == nil || slot.relaySess == nil {
		return false
	}
	switch slot.relaySess.ManifestLiveness() {
	case player.ManifestLivenessLive:
		slot.nativeHLSProbe = nil
		slot.nativeHLS = nativeHLSLive
		if s != nil {
			s.nextHealthCheck = time.Time{}
		}
		return true
	case player.ManifestLivenessFinite:
		slot.nativeHLSProbe = nil
		slot.nativeHLS = nativeHLSFinite
		if splitSlotEnded(slot) {
			a.reconcileSplitAudioOwnerAfterEnd(owner)
		}
		return true
	default:
		return false
	}
}

func (a *app) finishSplitNativeHLSProbeWithRejection(startID, winGen uint64, result nativeHLSProbeResult, rejected bool) {
	s, ok := a.lookupSplitState()
	if !ok || s.windowGen != winGen {
		return
	}
	owner := splitStartupOwner(s, startID)
	if owner < 0 {
		return
	}
	slot := &s.slots[owner]
	if slot.nativeHLS != nativeHLSChecking {
		return // A suspended tile may still receive its canceled probe result.
	}
	slot.cancel = nil
	switch result {
	case nativeHLSProbeLive:
		slot.nativeHLS = nativeHLSLive
		s.nextHealthCheck = time.Time{}
	case nativeHLSProbeFinite:
		slot.nativeHLS = nativeHLSFinite
		if splitSlotEnded(slot) {
			a.reconcileSplitAudioOwnerAfterEnd(owner)
		}
	default:
		if a.applySplitSessionManifestLiveness(s, owner, slot) {
			return
		}
		if !(rejected && finiteNativeDuration(slot.nativeSnap.DurationSec) > 0) && splitInconclusiveMeansLive(slot, splitSlotRawURL(slot)) {
			slot.nativeHLS = nativeHLSLive
			s.nextHealthCheck = time.Time{}
		} else {
			slot.nativeHLS = nativeHLSFinite
			if splitSlotEnded(slot) {
				a.reconcileSplitAudioOwnerAfterEnd(owner)
			}
		}
	}
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// handleSplitNativeSnapshotFailure turns an asynchronous native decode failure
// into the tile's one relay fallback. The routing rule is the same policy the
// single player applies to a failed native open, so a cancelled or already
// relay-backed attempt never restarts. After the first fallback the slot is
// pinned to the relay path: a late failure report from the released engine can
// neither overwrite the relay's state nor start another attempt, which is what
// keeps a permanently failing stream from looping between engines.
func (a *app) handleSplitNativeSnapshotFailure(s *splitWindowState, idx int, surf nativePlayerSurface, snap player.BackendSnapshot) {
	slot := &s.slots[idx]
	if slot.nativeSurf != surf {
		return
	}
	failureErr := a.splitNativeSnapshotError(snap)
	failure := i18n.T(a.settings.language, "播放出错：") + failureErr.Error()
	switch snap.HTTPStatus {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		a.failSplitSlotRoute(idx, failure)
		return
	}
	if player.PermanentPlaybackFailure(failure) || !player.NativeFailureShouldFallbackToRelay(failureErr, surf.BackendKind(), slot.nativeFallbackToRelay) {
		a.failSplitSlotRoute(idx, failure)
		return
	}
	// Leave the failed native surface before planning its relay retry.
	slot.nativeFallbackToRelay = true
	if a.settings.defaultPlayer == "系统播放器" && a.settings.enhancedSystemPlayer {
		slot.triedAltEngine = true
	}
	a.releaseSplitSlotNativeSurface(slot)
	a.startSlotPlayback(idx)
}

// splitNativeSnapshotError is the error a "failed" snapshot stands for. An
// engine that reports failure without a message still yields a non-nil error,
// so the shared fallback rule treats it as a real failure rather than silence.
func (a *app) splitNativeSnapshotError(snap player.BackendSnapshot) error {
	msg := strings.TrimSpace(snap.Error)
	if msg == "" {
		msg = i18n.T(a.settings.language, "原生播放器已停止输出")
	}
	return errors.New(msg)
}

func (a *app) releaseSplitSlotNativeSurface(slot *splitSlot) {
	if surf := detachSplitSlotNativeSurface(slot); surf != nil {
		a.teardownSplitNativeSurfaces([]nativePlayerSurface{surf})
	}
}

// detachSplitSlotNativeSurface unsubscribes and detaches one slot's in-process
// surface without stopping or closing it, and returns the engine for the caller
// to release. The subscription closes synchronously so a snapshot emitted while
// the engine tears down can never reach a tile that no longer owns it.
func detachSplitSlotNativeSurface(slot *splitSlot) nativePlayerSurface {
	if slot == nil {
		return nil
	}
	if slot.nativeUnsub != nil {
		_ = slot.nativeUnsub.Close()
		slot.nativeUnsub = nil
	}
	surf := slot.nativeSurf
	slot.nativeSurf = nil
	slot.nativeSnap = player.BackendSnapshot{}
	slot.nativeHLSProbe = nil
	slot.nativeHLS = nativeHLSUnknown
	return surf
}

// teardownSplitNativeSurfaces releases detached native engines. The macOS
// appleplayer engine is main-thread-only and MyGo drops a RunOnMain posted after
// its event loop stops, so — exactly as the single player's window-close path
// does — it is stopped and closed synchronously here, on the UI thread, before a
// quit can exit the loop. libmpv's blocking Stop+Close would stall that thread
// for tens of milliseconds per tile, so those engines go to the tracked
// background worker; a headless runtime (no dispatcher to protect) tears
// everything down inline, which keeps every headless test deterministic.
func (a *app) teardownSplitNativeSurfaces(surfaces []nativePlayerSurface) {
	if len(surfaces) == 0 {
		return
	}
	teardown := func(engines []nativePlayerSurface) {
		for _, surf := range engines {
			if surf == nil {
				continue
			}
			surf.Stop()
			_ = surf.Close()
		}
	}
	if !a.hasDispatcher() {
		teardown(surfaces)
		return
	}
	blocking := make([]nativePlayerSurface, 0, len(surfaces))
	for _, surf := range surfaces {
		if surf == nil {
			continue
		}
		if isPlatformNativeViewSurface(surf) ||
			strings.EqualFold(strings.TrimSpace(surf.BackendKind()), backendKindAppleplayer) {
			surf.Stop()
			_ = surf.Close()
			continue
		}
		blocking = append(blocking, surf)
	}
	if len(blocking) == 0 {
		return
	}
	splitNativeTeardownWait.Add(1)
	splitTeardownSurfacesAsync(func() {
		defer splitNativeTeardownWait.Done()
		teardown(blocking)
	})
}

// detachSplitSlotPlayback stops one slot's playback in place while keeping its
// channel metadata, so the same tile can start the next channel. The native
// surface stays warm: the platform engines load a new stream through Open on the
// same process object (appleplayer tears down its layer, libmpv replaces the
// file), so reusing the surface avoids rebuilding the decode pipeline on every
// zap within a tile. A tile that should instead show its idle Play card goes
// through stopSplitSlotResources, which closes the surface for good.
func stopSplitSlotAuxResources(slot *splitSlot) {
	if slot.vp != nil {
		slot.vp.Close()
		slot.vp = nil
	}
	if slot.relaySess != nil {
		splitStopSessionFn(slot.relaySess)
		slot.relaySess = nil
	}
	if slot.cancel != nil {
		slot.cancel()
		slot.cancel = nil
	}
	if slot.dlnaReplayGuard != nil {
		slot.dlnaReplayGuard.stop()
		slot.dlnaReplayGuard = nil
	}
}

// detachSplitSlotPlayback stops one slot's active playback without clearing its channel.
// An existing native surface is kept alive and stopped so a fast restart or route switch
// can reuse it; full teardown releases it through stopSplitSlotResources, which closes
// the surface for good.
func detachSplitSlotPlayback(slot *splitSlot) {
	if slot == nil {
		return
	}
	slot.startID = 0
	slot.liveProgress = splitLiveProgress{}
	slot.relayEnded = false
	slot.powerPaused = false
	slot.zoomPaused = false
	slot.wakePosition = 0
	// The subscription closes before Stop so a snapshot emitted by the engine
	// while it tears down can never reach the tile that no longer owns it.
	if slot.nativeUnsub != nil {
		_ = slot.nativeUnsub.Close()
		slot.nativeUnsub = nil
	}
	if slot.nativeSurf != nil {
		slot.nativeSurf.Stop()
	}
	stopSplitSlotAuxResources(slot)
	slot.loading = false
	slot.errMsg = ""
	slot.nativeSnap = player.BackendSnapshot{}
	slot.nativeHLSProbe = nil
	slot.nativeHLS = nativeHLSUnknown
}

// splitNativeBuffering reports whether a native tile is still waiting for its
// first frames: the engine has no snapshot yet, or reports loading/buffering.
func splitNativeBuffering(slot *splitSlot) bool {
	if slot == nil || slot.nativeSurf == nil {
		return false
	}
	switch slot.nativeSnap.State {
	case "", "loading", "buffering":
		return true
	}
	return false
}

// splitEngineDecision builds the full engine plan for one split slot attempt.
// It delegates to the same planPlaybackEngine used by the main player, so the
// meanings of "自动 1" (fast System→Enhanced) and "自动 2" (Enhanced→System)
// cannot drift between the two windows. triedAltEngine means this slot is now
// on its second engine.
func (a *app) splitEngineDecision(triedAltEngine bool) playbackEngineDecision {
	triedEnhanced := triedAltEngine && (a.settings.defaultPlayer == "自动 1" ||
		(a.settings.defaultPlayer == "系统播放器" && a.settings.enhancedSystemPlayer))
	triedSystem := triedAltEngine && a.settings.defaultPlayer == "自动 2"
	return planPlaybackEngine(a.settings.defaultPlayer, triedEnhanced, triedSystem, false, a.settings.secondOpen)
}

// splitEnginePlan reports whether a split tile forces the enhanced FFmpeg relay.
func (a *app) splitEnginePlan(triedAltEngine bool) bool {
	return a.splitEngineDecision(triedAltEngine).ForceTransmux
}

var errSplitLocalOrigin = errors.New(remoteLocalPlaybackError)

func (a *app) refuseSplitLocalOrigin(s *splitWindowState, idx int) {
	slot := &s.slots[idx]
	slot.relayEnded = false
	slot.wakePosition = 0
	a.finishSplitSlotRouteFailure(s, idx, i18n.T(a.settings.language, remoteLocalPlaybackError))
}

// splitSlotLocalOriginGate checks every target before the tile hands it to an
// engine. allowLocal reports whether any authorized target needs local access.
func (a *app) splitSlotLocalOriginGate(cfg *model.Config, ch model.Channel, cfgID, rawURL string, trustedLocal bool) (allowLocal, refused bool) {
	check := func(u string) (local, ok bool) {
		u = normalizePlaybackRawURL(u)
		if u == "" || isBuiltInNetworkStreamURL(u) {
			return false, true
		}
		// Picker provenance authorizes the selected file only.
		trustedTarget := trustedLocal && u == channelRawURL(ch)
		allowed := a.allowsLocalFileOrigin(cfgID, cfg, ch, u, false, "", localFileLaunchSplit, trustedTarget)
		return allowed, allowed
	}
	allowLocal, ok := check(rawURL)
	if !ok {
		return false, true
	}
	for _, member := range []string{ch[model.KeyFusionVideo], ch[model.KeyFusionAudio]} {
		local, ok := check(member)
		if !ok {
			return false, true
		}
		allowLocal = allowLocal || local
	}
	return allowLocal, false
}

// splitSlotStreamOptions resolves the tile's HTTP identity and builds relay
// options using the main player's transport and engine settings.
func (a *app) splitSlotStreamOptions(cfg *model.Config, ch model.Channel, rawURL string) (player.StreamOptions, error) {
	return a.splitSlotStreamOptionsForRoute(cfg, ch, rawURL, nil)
}

func (a *app) splitSlotStreamOptionsForResolvedStalker(cfg *model.Config, ch model.Channel, resolvedURL, stalkerPortal string, slot *splitSlot) (player.StreamOptions, error) {
	opts, err := a.splitSlotStreamOptionsForTarget(cfg, ch, resolvedURL, stalkerPortal, true, slot)
	if err != nil {
		return player.StreamOptions{}, err
	}
	opts.AllowLocalFile = false
	return opts, nil
}

func (a *app) splitSlotStreamOptionsForRoute(cfg *model.Config, ch model.Channel, rawURL string, slot *splitSlot) (player.StreamOptions, error) {
	return a.splitSlotStreamOptionsForTarget(cfg, ch, rawURL, "", false, slot)
}

func (a *app) splitSlotStreamOptionsForTarget(cfg *model.Config, ch model.Channel, rawURL, stalkerPortal string, resolvedStalker bool, slot *splitSlot) (player.StreamOptions, error) {
	playURL, fusionAudioURL, fusion := fusionCastStreamURLs(ch)
	if !fusion || playURL == "" || resolvedStalker {
		playURL = normalizePlaybackRawURL(rawURL)
	}
	cfgID := ""
	if cfg != nil {
		cfgID = cfg.ID
	}
	if slot != nil {
		cfgID = slot.configID
	}
	trustedLocal := !resolvedStalker && slot.isTrustedLocalRoute()
	allowLocal, refused := a.splitSlotLocalOriginGate(cfg, ch, cfgID, playURL, trustedLocal)
	if refused {
		return player.StreamOptions{}, errSplitLocalOrigin
	}
	splitHeaderTarget := ch.URL()
	if (resolvedStalker || strings.TrimSpace(ch[model.KeyStalkerCmd]) == "") && strings.TrimSpace(playURL) != "" {
		splitHeaderTarget = playURL
	}
	ua, ref, hdrs := a.resolveChannelHeadersForTarget(cfg, ch, splitHeaderTarget)
	// resolveChannelHeadersForTarget scopes against splitHeaderTarget, and
	// scopePlaybackHeadersForTarget ensures a cross-origin Xtream target never
	// receives portal credentials or the portal Referer.
	ref, hdrs = a.scopePlaybackHeadersForTarget(cfg, ch, playURL, ref, hdrs)
	if resolvedStalker || strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" {
		portal := strings.TrimSpace(stalkerPortal)
		if portal == "" {
			_, portal, _, _, _ = a.stalkerParamsForChannel(cfg, ch)
		}
		portalOrigin := source.CanonicalOrigin(portal)
		resolvedOrigin := source.CanonicalOrigin(playURL)
		if portalOrigin == "" || resolvedOrigin == "" || resolvedOrigin != portalOrigin {
			hdrs = source.StripCredentialHeaders(player.FilterNominatedHeaders(hdrs))
			ref = ""
		}
	}
	var (
		proxyURL           string
		disableSystemProxy bool
		client             *http.Client
	)
	if a.splitOwnsLocalRelayURL(playURL) {
		// An app-owned local loopback relay/guard URL is already bound on
		// 127.0.0.1 and performs upstream proxy routing itself: never route the
		// local loopback leg through custom or system/env proxies.
		proxyURL = ""
		disableSystemProxy = true
		client = splitLoopbackNoProxyHTTPClient()
	} else {
		var proxyErr error
		proxyURL, proxyErr = a.resolveProxyURLForChannel(cfg, ch)
		if proxyErr != nil {
			return player.StreamOptions{}, proxyErr
		}
		var clientErr error
		client, clientErr = a.httpClientForChannel(cfg, ch)
		if clientErr != nil {
			return player.StreamOptions{}, clientErr
		}
		if jar := slot.browserHandoffCookieJarFor(ch); jar != nil {
			client = browserHandoffCookieTransportWithJar(client, jar, playURL)
		}
		proxyURL, disableSystemProxy = browserHandoffRelayProxyOptions(client, proxyURL, a.disableSystemProxyForChannel(cfg, ch))
	}
	audioDelay := 0
	if a.settings.homePodMode {
		audioDelay = -player.HomePodAudioDelayCompensationMs
	}
	var fusionOffset int
	if fusionAudioURL != "" {
		suffix := ""
		if slot != nil {
			suffix = fusionCalibrationRouteSuffix(slot.routes, slot.activeRoute, ch)
		}
		fusionOffset = a.savedFusionAudioOffsetMs(
			channelPreferenceEntryKey(cfgID, ch)+suffix, ch.Key()+suffix, channelDefaultFusionAudioOffsetMs(ch),
		)
	}
	return player.StreamOptions{
		URL:                   playURL,
		FusionAudioURL:        fusionAudioURL,
		FusionAudioOffsetMs:   fusionOffset,
		Headers:               hdrs,
		UserAgent:             ua,
		Referer:               ref,
		ProxyURL:              proxyURL,
		DisableSystemProxy:    disableSystemProxy,
		AllowLocalFile:        allowLocal,
		PreferredDPI:          a.preferredDPIEnum(),
		HLSPreselect:          a.settings.hlsVariantPreselect,
		ForceAVSync:           a.settings.forceAVSync,
		AudioDelayMs:          audioDelay,
		HardwareDecode:        a.settings.hardwareDecode,
		AutoDeinterlace:       a.settings.autoDeinterlace,
		QualityEnhance:        a.player.qualityEnhance,
		FrameInterp:           a.player.frameInterp,
		DeinterlaceDoubleRate: a.settings.deinterlaceDoubleRate,
		RTSPRedirect:          a.settings.rtspRedirect,
		RTSPOverTCP:           a.settings.rtspOverTCP,
		IsFinite:              allowLocal || ch.IsMediaVOD(),
		ForceTransmux:         a.splitEnginePlan(false),
		SecondOpen:            a.settings.secondOpen,
		MiniBufferTimeSec:     max(1, int(a.settings.miniBufferTime)),
		OptimizeMulticast:     a.settings.optimizeMulticast,
		Timeout:               time.Duration(max(2, int(a.settings.playTimeout))) * time.Second,
		HTTPClient:            client,
	}, nil
}

// finishSplitStartup delivers one asynchronous slot startup back to the UI thread. The startup
// token — not the slot index captured when it began — decides where the result goes: slots may
// have been swapped while the relay was starting, and the window itself may have been closed and
// reopened. A result nobody owns any more is stopped immediately so its relay never leaks.
func (a *app) finishSplitStartup(startID, winGen uint64, sess *player.Session, startErr error) {
	cur, ok := a.lookupSplitState()
	if !ok || cur.windowGen != winGen {
		if sess != nil {
			splitStopSessionFn(sess)
		}
		return
	}
	owner := splitStartupOwner(cur, startID)
	if owner < 0 {
		if sess != nil {
			splitStopSessionFn(sess)
		}
		return
	}
	slot := &cur.slots[owner]
	slot.cancel = nil
	if startErr != nil {
		// StartSession reports the engine it actually attempted, including a
		// probe-driven escalation to FFmpeg on an input that did not force the
		// transmuxer. The session is nil on error, so the error carries the
		// only evidence of which engine failed.
		failedMode := player.FailedRelayMode(startErr)
		if sess != nil {
			if failedMode == "" {
				failedMode = sess.RelayMode
			}
			splitStopSessionFn(sess)
		}
		slot.lastRelayMode = failedMode
		a.handleSplitSlotFailure(owner, failedMode, i18n.T(a.settings.language, "播放启动失败：")+startErr.Error())
		return
	}
	// The startup reached a running relay: its mode is the engine evidence the
	// one-shot fallback must judge, even when opening the native player fails.
	slot.lastRelayMode = sess.RelayMode

	// This slot now owns the completed startup; release anything a previous startup left behind.
	if slot.vp != nil {
		slot.vp.Close()
		slot.vp = nil
	}
	if slot.relaySess != nil {
		splitStopSessionFn(slot.relaySess)
		slot.relaySess = nil
	}

	openVideoURL := video.OpenURL
	if a.testOpenVideoURL != nil {
		openVideoURL = a.testOpenVideoURL
	}
	vp, vErr := openVideoURL(sess.LocalURL)
	if vErr != nil {
		splitStopSessionFn(sess)
		a.handleSplitSlotFailure(owner, sess.RelayMode, i18n.T(a.settings.language, "原生播放器打开失败：")+vErr.Error())
		return
	}
	slot.vp = vp
	slot.relaySess = sess
	slot.relayEnded = false
	slot.loading = false
	slot.errMsg = ""
	if !cur.pollHealth {
		cur.nextHealthCheck = time.Time{}
	}
	// The relay tile follows the app-wide volume exactly like a native tile;
	// without it a ui/video tile always played at its own default level.
	vp.SetVolume(a.splitNativeVolume())
	vp.SetMuted(a.slotMuted(owner))
	vp.SetRate(a.splitNativeRate())
	if splitSlotShouldPauseBehindZoom(cur, owner) {
		// Keep a tile whose async relay startup completed behind an active zoom
		// paused, muted, and marked zoomPaused so exiting zoom or turning off
		// background pause resumes it cleanly.
		vp.SetMuted(true)
		vp.Pause()
		slot.liveProgress = splitLiveProgress{}
		slot.zoomPaused = true
		if !a.splitShouldHoldMainPlayerMute(cur) {
			a.restoreMainPlayerAudioAfterSplit(cur)
		}
	} else {
		vp.Play()
		if a.applyDeferredSplitAudioHandoff(cur) {
			a.applySplitAudioFocus()
		}
	}
	a.syncDesktopDisplayAwake()
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// splitSlotRawURL returns the URL a slot's engine plan is built from.
func splitSlotRawURL(slot *splitSlot) string {
	if slot == nil {
		return ""
	}
	rawURL := strings.TrimSpace(slot.streamURL)
	if rawURL == "" && slot.channel != nil {
		ch := slot.routeChannel()
		rawURL = strings.TrimSpace(ch.URL())
		if rawURL == "" && isSplitFusionChannel(ch) {
			rawURL = strings.TrimSpace(ch[model.KeyFusionVideo])
		}
	}
	return rawURL
}

// splitSlotSystemWouldRepeatFFmpeg reports whether "自动 1"'s system retry would
// plan the identical FFmpeg relay the enhanced engine just failed on (RTSP/UDP
// style inputs, container-forced transmux, filters, or a transport error that
// prevents proving the plans differ), so the retry cannot possibly succeed.
func (a *app) splitSlotSystemWouldRepeatFFmpeg(slot *splitSlot) bool {
	rawURL := splitSlotRawURL(slot)
	if streamSchemeRequiresFFmpeg(rawURL) {
		return true
	}
	if slot == nil || slot.channel == nil {
		return true
	}
	ch := slot.routeChannel()
	opts, err := a.splitSlotStreamOptionsForRoute(a.findConfigByID(slot.configID), ch, rawURL, slot)
	defer closeBrowserHandoffIdleConnections(opts.HTTPClient)
	s, _ := a.lookupSplitState()
	applySplitLowMemoryStreamOptions(s, &opts)
	if err != nil {
		return true
	}
	// A local route always uses FFmpeg if it reaches the relay. A System
	// retry can still open it directly on an eligible native surface.
	if opts.AllowLocalFile {
		needsProxy, _ := a.splitSlotNativeProxyPlan(runtime.GOOS, "", "", rawURL, opts)
		return !a.splitSlotNativeEligible(slot, ch, opts, needsProxy)
	}
	opts.ForceTransmux = false
	opts.TranscodeVideo = false
	return player.NeedsFFmpegTransmux(opts)
}

// splitSlotEngineRetryable reports whether a failed slot has an untried second
// APTV Ch. 7.1 engine that is genuinely distinct from the failed attempt.
func (a *app) splitSlotEngineRetryable(slot *splitSlot, failedRelayMode string) bool {
	if slot == nil || slot.channel == nil || slot.triedAltEngine {
		return false
	}
	if failedRelayMode == "" {
		failedRelayMode = slot.lastRelayMode
	}
	switch a.settings.defaultPlayer {
	case "自动 2":
		// Enhanced → System. Skip when the system retry would rerun FFmpeg: a
		// scheme only FFmpeg can open, or a container/filters that force the
		// transmuxer even without ForceTransmux (same test as the main player's
		// systemFallbackWouldRepeatFFmpeg).
		return !a.splitSlotSystemWouldRepeatFFmpeg(slot)
	case "系统播放器":
		return a.settings.enhancedSystemPlayer && failedRelayMode != "ffmpeg-hls" &&
			(slot.relaySess == nil || slot.relaySess.RelayMode != "ffmpeg-hls")
	case "自动 1":
		// System → Enhanced. A first attempt that already ran through the FFmpeg
		// HLS relay was the Enhanced engine: StartSession probe-escalates a
		// non-forced input to FFmpeg whenever the media requires it, so retrying
		// the "alternate" engine would repeat the identical relay.
		if failedRelayMode == "ffmpeg-hls" {
			return false
		}
		if slot.relaySess != nil && slot.relaySess.RelayMode == "ffmpeg-hls" {
			return false
		}
		if failedRelayMode == "" && streamSchemeRequiresFFmpeg(splitSlotRawURL(slot)) {
			return false
		}
		return true
	default:
		return false
	}
}

// trySplitSlotEngineFallback retries the slot once on its second engine and
// reports whether a retry started. The caller keeps the terminal error when it
// returns false.
func (a *app) trySplitSlotEngineFallback(idx int, failedRelayMode string) bool {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= maxSplitSlots {
		return false
	}
	slot := &s.slots[idx]
	if !a.splitSlotEngineRetryable(slot, failedRelayMode) {
		return false
	}
	slot.triedAltEngine = true
	slot.errMsg = ""
	a.startSlotPlayback(idx)
	return true
}

// handleSplitSlotFailure applies the one-shot automatic engine fallback before
// surfacing the failure in the tile.
func (a *app) handleSplitSlotFailure(idx int, failedRelayMode, failure string) {
	if !player.PermanentPlaybackFailure(failure) && a.trySplitSlotEngineFallback(idx, failedRelayMode) {
		return
	}
	a.failSplitSlotRoute(idx, failure)
}

func (a *app) failSplitSlotRoute(idx int, failure string) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= maxSplitSlots {
		return
	}
	slot := &s.slots[idx]
	if advanceSplitSlotRoute(slot) {
		a.startSlotPlayback(idx)
		return
	}
	a.finishSplitSlotRouteFailure(s, idx, failure)
}

func advanceSplitSlotRoute(slot *splitSlot) bool {
	next, ok := nextPlaybackRoute(slot.activeRoute, slot.routeFailoverHops, len(slot.routes))
	if !ok {
		return false
	}
	slot.activeRoute = next
	slot.routeFailoverHops++
	slot.streamURL = strings.TrimSpace(slot.routeChannel().URL())
	slot.triedAltEngine = false
	slot.nativeFallbackToRelay = false
	slot.liveReconnects = 0
	return true
}

func (a *app) finishSplitSlotRouteFailure(s *splitWindowState, idx int, failure string) {
	slot := &s.slots[idx]
	// Rejecting a new, inactive tile during setup should leave selection alone.
	reconcileAudio := idx == s.activeSlot || slot.startID != 0 || s.mutedMainPlayerBySplit
	a.stopSplitSlotResources(idx)
	slot.claimAudioOnStart = false
	slot.errMsg = failure
	if reconcileAudio {
		if idx != s.deferredAudioHandoffIdx && s.deferredAudioHandoff && (s.globalMuted || splitZoomBlocksDeferredAudioHandoff(s, s.deferredAudioHandoffIdx)) {
			// A background failure while a deferred EOF handoff is waiting on global
			// mute or zoom background pause must not steal activeSlot away from the
			// finished zoomed tile onto the failed tile.
			if !a.splitShouldHoldMainPlayerMute(s) {
				a.restoreMainPlayerAudioAfterSplit(s)
			}
		} else {
			a.reconcileSplitAudioOwner(s)
		}
	}
	a.applySplitAudioFocus()
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// retrySplitSlotPlayback starts a fresh manual attempt, clearing the one-shot
// automatic fallback state — the alternate relay engine and the native-to-relay
// switch — so the user's retry begins from the primary engine. Only an audible
// tile takes the single player's audio focus.
func (a *app) retrySplitSlotPlayback(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return
	}
	// A restart that takes the sound is an explicit audio choice: it supersedes
	// any other startup still waiting on a delayed route verdict.
	if s.slots[idx].claimAudioOnStart || !a.slotMuted(idx) {
		a.noteSplitAudioChoice(s)
		beginSplitAudioClaim(s, idx)
	}
	s.slots[idx].resetRetryBudget()
	a.startSlotPlayback(idx)
}

func (slot *splitSlot) resetRetryBudget() {
	slot.routeFailoverHops = 0
	slot.triedAltEngine = false
	slot.nativeFallbackToRelay = false
	slot.liveReconnects = 0
}

// playSplitSlotFromTile starts an idle tile from its Play card. The user asked
// this tile to play, so it becomes the window's sound source: a stale global
// mute from an earlier handoff is cleared and the tile takes the audio focus
// before its pipeline starts, so the freshly attached player opens with the
// right mute state while every other tile is silenced. Starting a tile also
// mutes the single player, which may still be playing in its own window.
func (a *app) playSplitSlotFromTile(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return
	}
	// The Play card is an unconditional audio claim; retrySplitSlotPlayback
	// stamps it with a fresh revision before the pipeline starts.
	beginSplitAudioClaim(s, idx)
	a.retrySplitSlotPlayback(idx)
}

// reapSplitSlotRuntimeFailures checks the current generation of each attached tile
// on the UI thread. It reports whether the window should keep polling even if
// native snapshots and video frames stop arriving.
func (a *app) reapSplitSlotRuntimeFailures(s *splitWindowState, now time.Time, reduceMotion bool) bool {
	keepPolling := false
	for i := range s.slots {
		slot := &s.slots[i]
		if slot.startID == 0 || slot.channel == nil || slot.loading || slot.errMsg != "" || slot.powerPaused || slot.zoomPaused || a.isDesktopPowerSuspended() {
			// A tile paused for system sleep or by the zoom bar's background-pause
			// toggle is not watched for runtime failures: a deliberately paused
			// decoder must never look like a stalled stream and reconnect.
			continue
		}
		var state string
		var positionSec float64
		switch {
		case slot.nativeSurf != nil:
			snap := slot.nativeSnap
			if splitSlotFinite(slot) {
				slot.liveProgress = splitLiveProgress{}
				continue
			}
			// Keep a tile whose post-open liveness probe is still pending or
			// running from entering live EOF recovery before classification settles.
			if snap.State == "ended" && (slot.nativeHLS == nativeHLSChecking || slot.nativeHLSProbe != nil) {
				keepPolling = true
				continue
			}
			state, positionSec = snap.State, snap.PositionSec
			if splitNativeBuffering(slot) {
				state = "buffering"
			}
		case slot.relaySess != nil && slot.vp != nil:
			vp, sess := slot.vp, slot.relaySess
			// Sample process-running BEFORE handleSplitRelayTerminal reads
			// ExitErr/LiveEOFAfterEndList: if FFmpeg was still running before
			// the check and publishes its exit status mid-poll, keepPolling
			// stays true for one more tick; if it had already exited before the
			// check, handleSplitRelayTerminal is guaranteed to see the final
			// status published under sess.mu.
			relayRunningBefore := splitRelayProcessRunning(sess)
			if a.handleSplitRelayTerminal(i, slot, true) {
				keepPolling = keepPolling || slot.startID != 0
				continue
			}
			pausedOrHeld := !vp.Playing() || (reduceMotion && vp.Muted())
			// An FFmpeg live session can advertise a positive duration once it
			// writes ENDLIST. Let active tiles drain those segments before reloading,
			// and keep polling while FFmpeg was still running before
			// handleSplitRelayTerminal checked it so a racing exit is observed once.
			// Paused or Reduce-Motion-held tiles with a settled relay stop ticking.
			if splitSlotFinite(slot) && !sess.LiveEOFAfterEndList() {
				slot.liveProgress = splitLiveProgress{}
				if (!slot.relayEnded && !pausedOrHeld) || relayRunningBefore {
					keepPolling = true
				}
				continue
			}
			switch {
			case pausedOrHeld:
				state = "paused"
				if relayRunningBefore {
					keepPolling = true
				}
			case vp.Buffering() || !vp.Ready():
				state = "buffering"
				keepPolling = true
			default:
				state, positionSec = "playing", vp.Position().Seconds()
				keepPolling = true
			}
		default:
			continue
		}

		var interruption string
		switch {
		case state == "ended":
			interruption = "直播流已中断 (EOF)"
		case slot.livePlaybackStalled(now, state, positionSec):
			interruption = "连接直播源超时，请检查网络或尝试切换线路"
		}
		if interruption == "" {
			keepPolling = keepPolling || nativeLiveStatePlaying(state)
			continue
		}
		keepPolling = a.reconnectSplitLiveSlot(i, slot, interruption) || keepPolling
	}
	return keepPolling
}

var splitRelayProcessRunning = func(s *player.Session) bool {
	return s.RelayProcessRunning()
}

func (a *app) pollHiddenSplitRelayTerminals(s *splitWindowState) {
	for i := range s.slots {
		slot := &s.slots[i]
		if splitRelayPollCandidate(slot) {
			a.handleSplitRelayTerminal(i, slot, true)
		}
	}
}

func splitRelayPollCandidate(slot *splitSlot) bool {
	return slot.channel != nil && slot.startID != 0 && slot.vp != nil && !slot.loading &&
		slot.errMsg == "" && !slot.powerPaused && !slot.zoomPaused && !slot.relayEnded
}

func (a *app) handleSplitRelayTerminal(idx int, slot *splitSlot, pollDue bool) bool {
	vp := slot.vp
	if err := vp.Err(); err != nil {
		a.failSplitRelaySlot(idx, slot, i18n.T(a.settings.language, "播放出错：")+err.Error())
		return true
	}
	ended := vp.Ended() || ((splitSlotFinite(slot) || slot.relaySess.LiveEOFAfterEndList()) && relayVideoDurationElapsed(vp))
	endedChanged := ended != slot.relayEnded
	slot.relayEnded = ended
	if pollDue || (ended && endedChanged) {
		if err := slot.relaySess.ExitErr(); err != nil {
			a.failSplitRelaySlot(idx, slot, i18n.T(a.settings.language, "增强引擎异常退出：")+err.Error())
			return true
		}
		if ended && (!splitSlotFinite(slot) || slot.relaySess.LiveEOFAfterEndList()) {
			a.reconnectSplitLiveSlot(idx, slot, "直播流已中断 (EOF)")
			return true
		}
	}
	if endedChanged {
		// A finite tile that just reached EOF releases the audio focus it held,
		// so a live sibling is no longer muted behind a finished picture. A
		// user who refocuses the finished tile later is not moved again because
		// ended is already true.
		if ended && splitSlotFinite(slot) {
			a.reconcileSplitAudioOwnerAfterEnd(idx)
			if s, ok := a.lookupSplitState(); ok && !a.splitShouldHoldMainPlayerMute(s) {
				a.restoreMainPlayerAudioAfterSplit(s)
			}
		} else if !ended {
			if s, ok := a.lookupSplitState(); ok {
				if s.deferredAudioHandoff && s.deferredAudioHandoffIdx == idx {
					a.clearDeferredSplitAudioHandoff(s)
				}
				if splitSlotAudible(s, idx) {
					a.muteMainPlayerForSplit()
				}
			}
		}
		a.syncDesktopDisplayAwake()
	}
	if !ended && slot.routeFailoverHops != 0 && vp.Playing() && vp.Ready() && !vp.Buffering() {
		slot.routeFailoverHops = 0
	}
	return false
}

func (a *app) failSplitRelaySlot(idx int, slot *splitSlot, failure string) {
	a.handleSplitSlotFailure(idx, slot.relaySess.RelayMode, failure)
}

func (a *app) reconnectSplitLiveSlot(idx int, slot *splitSlot, reason string) bool {
	if slot.liveReconnects < splitLiveReconnectLimit {
		slot.liveReconnects++
		a.startSlotPlayback(idx)
		return true
	}
	// Once a native tile exhausts its live-reconnect budget, escalate once to
	// the Enhanced FFmpeg relay (matching the single player) when the relay
	// runtime is available.
	if slot.nativeSurf != nil && !slot.nativeFallbackToRelay && a.canFallbackToEnhancedPlayer() &&
		(splitSlotPlaybackFn != nil || (a.relaySrv != nil && a.hasDispatcher())) {
		slot.nativeFallbackToRelay = true
		if a.settings.defaultPlayer == "自动 1" || a.settings.defaultPlayer == "系统播放器" {
			slot.triedAltEngine = true
		}
		slot.liveReconnects = 0
		a.startSlotPlayback(idx)
		return true
	}
	a.failSplitSlotRoute(idx, i18n.T(a.settings.language, reason))
	return slot.errMsg == ""
}

// livePlaybackStalled uses the playhead so incoming bytes cannot hide a frozen
// picture. A reset or backward jump starts a new progress window, and brief
// bursts of progress cannot refill the budget after a reconnect.
func (slot *splitSlot) livePlaybackStalled(now time.Time, state string, positionSec float64) bool {
	progress := &slot.liveProgress
	if !nativeLiveStatePlaying(state) {
		*progress = splitLiveProgress{}
		return false
	}
	// A backend that reports NaN or an infinity as its position (mpv does while
	// an HLS demuxer has no timeline yet) must not become the anchor: every
	// later comparison against NaN is false, so the tile would look stalled
	// forever and reconnect every nativeLiveStallTimeout until it failed. The
	// sanitizer falls back to the previous anchor, or 0 for a fresh window.
	positionSec = nativeLiveSanitizePosition(positionSec, progress.positionSec)
	if progress.lastProgressAt.IsZero() {
		progress.positionSec = positionSec
		progress.lastProgressAt = now
		return false
	}
	elapsed := now.Sub(progress.lastProgressAt)
	if state == "buffering" || elapsed > 3*splitLivePollInterval {
		progress.healthySince = time.Time{}
	}
	if state == "playing" {
		switch {
		case positionSec > progress.positionSec+nativeLiveStallPositionEpsilon:
			if progress.healthySince.IsZero() {
				progress.healthySince = now
			}
			if now.Sub(progress.healthySince) >= splitLiveHealthWindow {
				slot.liveReconnects = 0
			}
			progress.positionSec = positionSec
			progress.lastProgressAt = now
		case positionSec < progress.positionSec-nativeLiveStallPositionEpsilon:
			*progress = splitLiveProgress{positionSec: positionSec, lastProgressAt: now}
		}
	}
	return now.Sub(progress.lastProgressAt) >= nativeLiveStallTimeout
}

// splitStartupOwner reports the slot whose in-flight startup carries startID, or -1. Slots move
// on swap, so ownership must be looked up on every completion instead of trusting a stale index.
func splitStartupOwner(s *splitWindowState, startID uint64) int {
	if s == nil || startID == 0 {
		return -1
	}
	for i := range s.slots {
		if s.slots[i].startID == startID {
			return i
		}
	}
	return -1
}

// stopSplitSlotResources stops the slot's native player and relay session and drops its startup
// token, so an in-flight startup callback can no longer find an owner and will stop its relay
// instead of attaching.
func (a *app) stopSplitSlotResources(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= maxSplitSlots {
		return
	}
	slot := &s.slots[idx]
	slot.startID = 0
	slot.liveProgress = splitLiveProgress{}
	slot.powerPaused = false
	slot.zoomPaused = false
	a.releaseSplitSlotNativeSurface(slot)
	stopSplitSlotAuxResources(slot)
	slot.loading = false
	a.syncDesktopDisplayAwake()
}

// focusSplitSlot makes idx the only audible slot. When global mute is active and idx is
// populated, focusing it clears global mute so the user can hear it immediately.
func (a *app) focusSplitSlot(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) || s.slots[idx].channel == nil {
		return
	}
	if s.zoomedSlot >= 0 && s.zoomedSlot != idx {
		// Focusing another tile while zoomed switches the zoomed picture, so the
		// audible tile is always the one on screen.
		a.enterSplitZoom(s, idx)
		return
	}
	// An explicit focus choice supersedes a pending EOF handoff and every
	// startup claim still waiting on a delayed route verdict.
	a.clearDeferredSplitAudioHandoff(s)
	a.noteSplitAudioChoice(s)
	unmuted := false
	if s.globalMuted {
		s.globalMuted = false
		unmuted = true
	}
	if s.activeSlot == idx && !unmuted {
		if splitAnySlotPlayingOrLoading(s) {
			a.muteMainPlayerForSplit()
		}
		return
	}
	s.activeSlot = idx
	if splitAnySlotPlayingOrLoading(s) {
		a.muteMainPlayerForSplit()
	}
	a.applySplitAudioFocus()
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// toggleSplitSlotAudio silences audio when idx is already the audible slot; otherwise it clears
// global mute and activates audio on idx.
func (a *app) toggleSplitSlotAudio(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) || s.slots[idx].channel == nil {
		return
	}
	// An explicit audio choice supersedes a pending EOF handoff and every
	// startup claim still waiting on a delayed route verdict.
	a.clearDeferredSplitAudioHandoff(s)
	a.noteSplitAudioChoice(s)
	if s.activeSlot == idx && !s.globalMuted {
		s.globalMuted = true
		a.applySplitAudioFocus()
		a.publishUI(changeSplitTiles | changeSplitLayout)
		return
	}
	if s.zoomedSlot >= 0 && s.zoomedSlot != idx {
		// Unmuting another tile while zoomed switches the zoomed picture so
		// the audible tile is always the one on screen.
		a.enterSplitZoom(s, idx)
		return
	}
	s.globalMuted = false
	s.activeSlot = idx
	if splitAnySlotPlayingOrLoading(s) {
		a.muteMainPlayerForSplit()
	}
	a.applySplitAudioFocus()
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// handleSplitAudioReadoutClick unmutes the split window when globally muted (preferring the
// active populated slot), or cycles audio focus to the next populated slot when already live.
func (a *app) handleSplitAudioReadoutClick() {
	s, ok := a.lookupSplitState()
	if !ok || splitPopulatedCount(s) == 0 {
		return
	}
	if s.globalMuted {
		s.globalMuted = false
		// A finite tile that ended while the window was silent left its handoff
		// here. Restoring sound from the readout applies it exactly like the
		// mute toggle; dropping it left the live sibling silent.
		a.applyDeferredSplitAudioHandoff(s)
		visible := splitLayoutSlotCount(s.layoutMode)
		target := s.activeSlot
		if target < 0 || target >= visible || s.slots[target].channel == nil {
			for i := 0; i < visible; i++ {
				if s.slots[i].channel != nil {
					target = i
					break
				}
			}
		}
		if target >= 0 && target < visible && s.slots[target].channel != nil {
			s.activeSlot = target
			if s.zoomedSlot >= 0 && s.zoomedSlot != target {
				// The newly audible tile must also be the picture on screen.
				a.enterSplitZoom(s, target)
			}
		}
		a.noteSplitAudioChoice(s)
		if splitAnySlotPlayingOrLoading(s) {
			a.muteMainPlayerForSplit()
		}
		a.applySplitAudioFocus()
		a.publishUI(changeSplitTiles | changeSplitLayout)
		return
	}
	visible := splitLayoutSlotCount(s.layoutMode)
	for step := 1; step <= visible; step++ {
		cand := (s.activeSlot + step) % visible
		if s.slots[cand].channel != nil {
			a.focusSplitSlot(cand)
			return
		}
	}
}

// slotMuted reports whether slot idx is silenced: every slot but the audio-focus
// slot is muted, global mute silences all of them, and a tile held paused behind
// a zoomed sibling stays muted until it resumes.
func (a *app) slotMuted(idx int) bool {
	s, ok := a.lookupSplitState()
	if !ok {
		return true
	}
	if idx < 0 || idx >= len(s.slots) {
		return true
	}
	return s.globalMuted || idx != s.activeSlot || splitSlotShouldPauseBehindZoom(s, idx) || s.slots[idx].zoomPaused
}

// splitSlotAudible reports whether slot idx is producing sound right now: it
// holds the audio focus, the window is not globally muted, a player is actually
// attached, and the tile is not showing an error. The toolbar readout and the
// tile audio badge both follow it, so a stopped or failed tile never claims to
// be the sound source.
func splitSlotAudible(s *splitWindowState, idx int) bool {
	if s == nil || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return false
	}
	slot := &s.slots[idx]
	if s.activeSlot != idx || s.globalMuted || slot.errMsg != "" {
		return false
	}
	return splitSlotActivelyPlaying(slot)
}

// muteMainPlayerForSplit silences the single player when it currently owns an
// audible picture, so a split tile starting playback never doubles the sound.
// Recording mutedMainPlayerBySplit ensures closing the split window or handing
// playback back to the single player restores sound instead of leaving silence.
func (a *app) muteMainPlayerForSplit() {
	if a.player.muted || !a.player.playing || (!a.activePlayerAttached() && !a.player.loading && !a.playerSleepProtected()) {
		return
	}
	if s, ok := a.lookupSplitState(); ok {
		s.mutedMainPlayerBySplit = true
	}
	a.player.muted = true
	a.applyPlayerAudio(false, true)
}

func (a *app) mainPlayerMutedBySplit() bool {
	s, ok := a.lookupSplitState()
	return ok && s.mutedMainPlayerBySplit
}

// notifyMainPlayerUnmuted clears split's auto-mute ownership when the user
// manually unmutes the main player, and silences any active or loading split
// tiles so both windows never produce sound simultaneously. An explicit
// unmute is an audio choice even when Split is already mute-flagged: any tile
// startup still waiting on a delayed route verdict must not clear that mute,
// take the focus, or re-mute the main player when its verdict finally lands.
func (a *app) notifyMainPlayerUnmuted() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	s.mutedMainPlayerBySplit = false
	if splitAnySlotAttached(s) || splitAnySlotLoading(s) || splitAnySlotClaimPending(s) {
		a.noteSplitAudioChoice(s)
		if !s.globalMuted {
			s.globalMuted = true
			a.applySplitAudioFocus()
		}
	}
}

// splitAnySlotClaimPending reports whether any tile began a startup whose audio
// claim has not been consumed yet, including a route verdict still queued on a
// worker. Such a startup could take the audio focus when it lands, so an
// explicit main-player unmute must supersede it even if the tile has not marked
// itself loading.
func splitAnySlot(s *splitWindowState, pred func(*splitSlot) bool) bool {
	if s == nil {
		return false
	}
	for i := range s.slots {
		if pred(&s.slots[i]) {
			return true
		}
	}
	return false
}

func splitAnySlotClaimPending(s *splitWindowState) bool {
	return splitAnySlot(s, func(slot *splitSlot) bool { return slot.channel != nil && slot.claimAudioOnStart })
}

func splitAnySlotLoading(s *splitWindowState) bool {
	return splitAnySlot(s, func(slot *splitSlot) bool { return slot.channel != nil && slot.loading })
}

// applySplitAudioFocus pushes the audio-focus model onto every attached native player, whether it
// is the relay-backed ui/video player or an in-process surface.
func (a *app) applySplitAudioFocus() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	for i := range s.slots {
		slot := &s.slots[i]
		if slot.vp != nil {
			slot.vp.SetVolume(a.splitNativeVolume())
			slot.vp.SetMuted(a.slotMuted(i))
		}
		if slot.nativeSurf != nil {
			slot.nativeSurf.SetVolume(a.splitNativeVolume())
			slot.nativeSurf.SetMuted(a.slotMuted(i))
		}
	}
}

// toggleSplitGlobalMute flips the window-wide mute and re-applies every slot's mute state.
// Unmuting makes a split tile audible again, so the single player is silenced
// first, exactly as focusing a tile does: two streams must never sound at once.
func (a *app) toggleSplitGlobalMute() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	s.globalMuted = !s.globalMuted
	// Muting or unmuting supersedes every startup claim still pending on a
	// delayed route verdict.
	a.noteSplitAudioChoice(s)
	if !s.globalMuted {
		// A finite tile that ended while muted left its handoff here; sound
		// returning must move focus to a live sibling.
		a.applyDeferredSplitAudioHandoff(s)
		if splitAnySlotPlayingOrLoading(s) {
			a.muteMainPlayerForSplit()
		}
	}
	a.applySplitAudioFocus()
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// clearDeferredSplitAudioHandoff drops a pending EOF handoff, usually because
// the user explicitly picked which tile should own the sound.
func (a *app) clearDeferredSplitAudioHandoff(s *splitWindowState) {
	if s == nil {
		return
	}
	s.deferredAudioHandoff = false
	s.deferredAudioHandoffIdx = 0
}

// applyDeferredSplitAudioHandoff transfers audio focus when sound returns after
// global mute or when zoom background pause releases siblings after the focused
// tile reached EOF. It only runs once both global mute and zoom background
// pause no longer block a handoff, and only while that same finished tile still
// owns the focus: an explicit focus choice or tile restart has already cleared
// the record, and the user's pick must survive unmuting/unzooming.
func (a *app) applyDeferredSplitAudioHandoff(s *splitWindowState) bool {
	if s == nil || !s.deferredAudioHandoff {
		return false
	}
	idx := s.deferredAudioHandoffIdx
	if s.globalMuted || splitZoomBlocksDeferredAudioHandoff(s, idx) {
		return false
	}
	if idx < 0 || idx >= maxSplitSlots || s.activeSlot != idx {
		a.clearDeferredSplitAudioHandoff(s)
		return false
	}
	prev := s.activeSlot
	a.reconcileSplitAudioOwner(s)
	if s.activeSlot != prev {
		a.clearDeferredSplitAudioHandoff(s)
		if !s.globalMuted && splitAnySlotPlayingOrLoading(s) {
			a.muteMainPlayerForSplit()
		}
		return true
	}
	// If another visible tile is currently reconnecting (e.g., a live relay or
	// native sibling that reached EOF while zoom-paused and is now restarting),
	// keep the handoff armed until that tile attaches and becomes audible.
	visible := splitLayoutSlotCount(s.layoutMode)
	for i := 0; i < visible; i++ {
		if i == idx {
			continue
		}
		if s.slots[i].channel != nil && s.slots[i].loading {
			return false
		}
	}
	a.clearDeferredSplitAudioHandoff(s)
	return false
}

// splitAnySlotAttached reports whether any tile currently has a player
// attached (relay-backed ui/video or an in-process native surface).
func splitAnySlotAttached(s *splitWindowState) bool {
	return splitAnySlot(s, func(slot *splitSlot) bool {
		return slot.channel != nil && (slot.vp != nil || slot.nativeSurf != nil)
	})
}

// splitAnySlotPlayingOrLoading reports whether any tile is currently playing or
// starting playback. Finished finite tiles keep their player surface attached
// for Replay, so audio ownership over the main player checks this rather than
// splitAnySlotAttached.
func splitAnySlotPlayingOrLoading(s *splitWindowState) bool {
	return splitAnySlot(s, func(slot *splitSlot) bool {
		return slot.channel != nil && (slot.loading || splitSlotActivelyPlaying(slot))
	})
}

func splitAnySlotPowerPaused(s *splitWindowState) bool {
	return splitAnySlot(s, func(slot *splitSlot) bool { return slot.channel != nil && slot.powerPaused })
}

// splitShouldHoldMainPlayerMute reports whether Split should keep its automatic
// mute on the main player: any tile is playing or loading, or the window is
// holding tiles paused across system sleep.
func (a *app) splitShouldHoldMainPlayerMute(s *splitWindowState) bool {
	return splitAnySlotPlayingOrLoading(s) || a.isDesktopPowerSuspended() || splitAnySlotPowerPaused(s)
}

// splitSlotActivelyPlaying reports whether one tile is presenting live video
// right now: attached, not failed, not ended and not paused for system sleep.
func splitSlotActivelyPlaying(slot *splitSlot) bool {
	if slot == nil || slot.channel == nil || slot.errMsg != "" || slot.powerPaused || slot.zoomPaused {
		return false
	}
	if slot.vp != nil {
		return !slot.relayEnded && !slot.vp.Ended()
	}
	if slot.nativeSurf != nil {
		if slot.loading {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(slot.nativeSnap.State)) {
		case "failed", "ended", "paused":
			return false
		}
		return true
	}
	return false
}

// splitSlotsActivelyPlaying reports whether any split tile is playing, so the
// display wake lock covers a split-only session with no single player open.
func (a *app) splitSlotsActivelyPlaying() bool {
	s, ok := a.lookupSplitState()
	return ok && splitAnySlot(s, splitSlotActivelyPlaying)
}

// splitVisibleSlotsActivelyPlaying reports whether any currently visible split
// tile is actively playing. While zoomed, only the zoomed tile is visible; in
// grid view, only slots within the active layout's visible slot count count.
func (a *app) splitVisibleSlotsActivelyPlaying() bool {
	s, ok := a.lookupSplitState()
	if !ok {
		return false
	}
	if s.zoomedSlot >= 0 {
		if s.zoomedSlot >= len(s.slots) {
			return false
		}
		return splitSlotActivelyPlaying(&s.slots[s.zoomedSlot])
	}
	visible := splitLayoutSlotCount(s.layoutMode)
	if visible > len(s.slots) {
		visible = len(s.slots)
	}
	for i := 0; i < visible; i++ {
		if splitSlotActivelyPlaying(&s.slots[i]) {
			return true
		}
	}
	return false
}

func splitSlotEnded(slot *splitSlot) bool {
	if !splitSlotFinite(slot) {
		return false
	}
	if slot.vp != nil {
		return slot.relayEnded || slot.vp.Ended()
	}
	return slot.nativeSurf != nil && slot.nativeSnap.State == "ended"
}

func splitSlotFinite(slot *splitSlot) bool {
	if slot == nil {
		return false
	}
	if slot.channel != nil && (slot.routeChannel().IsMediaVOD() || (*slot.channel).IsMediaVOD()) {
		return true
	}
	// Relay playback (ui.VideoPlayer + relaySess) already distinguishes finite
	// recordings from live streams via decoder duration and LiveEOFAfterEndList.
	// Scope the native sliding-window heuristic strictly to native playback.
	if slot.vp != nil {
		return !slot.relaySess.LiveEOFAfterEndList() && slot.vp.Duration() > 0
	}
	if slot.nativeSurf != nil {
		switch slot.nativeHLS {
		case nativeHLSFinite:
			return true
		case nativeHLSLive, nativeHLSChecking:
			return false
		}
		// Some native engines (libmpv in particular) report a positive duration
		// for a live HLS sliding window. That window is not a file length, so a
		// live native source must never be counted finite on its duration alone.
		if splitSlotLiveSource(slot) {
			return false
		}
		return finiteNativeDuration(slot.nativeSnap.DurationSec) > 0
	}
	return false
}

// splitSlotLiveSource reports whether the tile streams live: the channel is
// marked live, or the route is a network stream that is neither VOD nor a
// finite media file. A confirmed finite probe, a local file, a trusted local
// playlist and an explicit VOD channel all stay finite even when their engine
// duration is still unknown.
func splitSlotLiveSource(slot *splitSlot) bool {
	if slot == nil {
		return false
	}
	if slot.nativeHLS == nativeHLSFinite {
		return false
	}
	if slot.nativeHLS == nativeHLSLive {
		return true
	}
	if slot.channel == nil {
		return false
	}
	ch := slot.routeChannel()
	if ch.IsMediaLive() {
		return true
	}
	if ch.IsMediaVOD() || slot.isTrustedLocalRoute() {
		return false
	}
	return splitLiveStreamURL(splitSlotRawURL(slot))
}

// splitLiveStreamURL reports whether raw addresses a live network stream: a
// network URL whose path does not end in a finite media file extension. Local
// paths and per-scheme streams (rtsp, udp, rtmp...) count as live; anything the
// built-in player opens as a file or a progressive media URL does not.
func splitLiveStreamURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if !isBuiltInNetworkStreamURL(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(filepath.Ext(u.Path)) {
	case ".mp4", ".m4v", ".mov", ".mkv", ".webm", ".avi", ".mp3", ".flac", ".wav":
		return false
	}
	return true
}

// pauseSplitSlotsForSuspend marks playing and connecting tiles for a reconnect
// on wake. It reports whether any tile was marked.
func (a *app) pauseSplitSlotsForSuspend() bool {
	s, ok := a.lookupSplitState()
	if !ok {
		return false
	}
	paused := false
	for i := range s.slots {
		slot := &s.slots[i]
		zoomPaused := slot.zoomPaused
		connecting := slot.loading && slot.cancel != nil
		finite := splitSlotFinite(slot)
		liveEnded := slot.channel != nil && slot.errMsg == "" && slot.nativeSurf != nil &&
			!finite && strings.EqualFold(strings.TrimSpace(slot.nativeSnap.State), "ended")
		if slot.channel != nil && slot.errMsg == "" && slot.vp != nil && slot.vp.Ended() {
			liveEnded = !finite || slot.relaySess.LiveEOFAfterEndList()
		}
		if !connecting && slot.nativeHLS == nativeHLSChecking && slot.cancel != nil {
			slot.cancel()
			slot.cancel = nil
			slot.nativeHLS = nativeHLSUnknown
		}
		if slot.powerPaused || (!zoomPaused && !connecting && !splitSlotActivelyPlaying(slot) && !liveEnded) {
			continue
		}
		// Sleep owns the reconnect, including for siblings zoom already paused.
		// Set the flag before a native Pause can publish a snapshot.
		slot.powerPaused = true
		slot.zoomPaused = false
		paused = true
		if connecting {
			// Retire the startup before canceling it so a queued result cannot
			// attach a player or fail the tile while it waits for wake.
			slot.startID = 0
			slot.cancel()
			slot.cancel = nil
			// A startup parked in the pre-open HLS probe owns a relay session
			// and the loading flag. Zeroing startID makes the probe's
			// completion a no-op, so release the session and the loading state
			// here instead of leaking them until an unrelated teardown.
			if slot.relaySess != nil {
				splitStopSessionFn(slot.relaySess)
				slot.relaySess = nil
			}
			slot.loading = false
			slot.nativeHLS = nativeHLSUnknown
			continue
		}
		if finite && slot.wakePosition == 0 {
			if slot.vp != nil && !slot.relaySess.LiveEOFAfterEndList() {
				slot.wakePosition = max(0, slot.vp.Position())
			} else if slot.nativeSurf != nil {
				pos := nativeLiveSanitizePosition(slot.nativeSnap.PositionSec, 0)
				slot.wakePosition = max(0, time.Duration(pos*float64(time.Second)))
			}
		}
		if zoomPaused {
			continue
		}
		if slot.vp != nil {
			slot.vp.Pause()
		}
		if slot.nativeSurf != nil {
			slot.nativeSurf.Pause()
		}
	}
	a.publishUI(changeSplitTiles | changeSplitLayout)
	return paused
}

// splitHasPowerPausedSlots reports whether any tile waits for its wake
// reconnect.
func (a *app) splitHasPowerPausedSlots() bool {
	s, ok := a.lookupSplitState()
	if !ok {
		return false
	}
	for i := range s.slots {
		if s.slots[i].powerPaused {
			return true
		}
	}
	return false
}

// resumeSplitSlotsAfterSuspend opens a fresh pipeline for each eligible paused tile.
// Hidden tiles stay parked until they are shown or the zoom pause is turned off.
func (a *app) resumeSplitSlotsAfterSuspend() {
	if power := a.desktopMediaPower(); power != nil && (power.suspended || power.splitResume != nil) {
		return
	}
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	resumed := false
	for i := 0; i < splitLayoutSlotCount(s.layoutMode); i++ {
		slot := &s.slots[i]
		if !slot.powerPaused || (s.pauseOthersOnZoom && s.zoomedSlot >= 0 && i != s.zoomedSlot) {
			continue
		}
		slot.powerPaused = false
		if slot.channel == nil {
			continue
		}
		slot.liveReconnects = 0
		a.startSlotPlayback(i)
		resumed = true
	}
	if resumed {
		if !s.globalMuted && splitAnySlotPlayingOrLoading(s) {
			a.muteMainPlayerForSplit()
		}
		a.applySplitAudioFocus()
		a.syncDesktopDisplayAwake()
	}
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// swapSplitSlots exchanges two visible tiles in place. The whole splitSlot struct moves, so a
// live stream keeps its startup token, native surface, relay session and snapshot: the picture
// continues without a restart or a dropped frame. Audio focus, picker, zoom and deferred EOF
// handoff follow the tile they pointed at.
func (a *app) swapSplitSlots(from, to int) bool {
	s, ok := a.lookupSplitState()
	if !ok {
		return false
	}
	visible := splitLayoutSlotCount(s.layoutMode)
	if from == to || from < 0 || to < 0 || from >= visible || to >= visible {
		return false
	}
	s.slots[from], s.slots[to] = s.slots[to], s.slots[from]
	remap := func(idx int) int {
		switch idx {
		case from:
			return to
		case to:
			return from
		default:
			return idx
		}
	}
	s.activeSlot = remap(s.activeSlot)
	s.pickerSlot = remap(s.pickerSlot)
	s.zoomedSlot = remap(s.zoomedSlot)
	if s.deferredAudioHandoff {
		s.deferredAudioHandoffIdx = remap(s.deferredAudioHandoffIdx)
	}
	a.applySplitAudioFocus()
	a.publishUI(changeSplitTiles | changeSplitLayout)
	return true
}

// swapSplitSlotWithMain moves slot idx into the primary position (slot 0) and the primary view
// into idx, then moves audio focus to the primary view.
func (a *app) swapSplitSlotWithMain(idx int) {
	if idx <= 0 || !a.swapSplitSlots(idx, 0) {
		return
	}
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	s.activeSlot = 0
	a.clearDeferredSplitAudioHandoff(s)
	a.noteSplitAudioChoice(s)
	if s.zoomedSlot >= 0 && s.zoomedSlot != 0 && s.slots[0].channel != nil {
		// Moving focus to the primary slot while zoomed keeps the zoomed picture
		// aligned with the audible slot without disturbing global mute.
		s.zoomedSlot = 0
		if s.pauseOthersOnZoom {
			if a.resumeSplitZoomPausedSlot(s, 0) {
				a.syncDesktopDisplayAwake()
			}
			a.pauseSplitBackgroundSlots(s, 0)
		} else {
			a.resumeSplitZoomPausedSlots(s)
		}
		if !s.globalMuted && splitAnySlotPlayingOrLoading(s) {
			a.muteMainPlayerForSplit()
		}
		a.applySplitAudioFocus()
		a.resumeSplitSlotsAfterSuspend()
		a.publishUI(changeSplitTiles | changeSplitLayout)
		return
	}
	a.applySplitAudioFocus()
	// swapSplitSlots published before the primary focus moved: republish so
	// the unzoomed grid's active-slot marker follows the swap too.
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// closeSplitSlot releases one slot and reconciles the remaining audio owners. Closing the
// zoomed tile leaves zoom first so the user never stares at a giant empty placeholder.
func (a *app) closeSplitSlot(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return
	}
	if s.zoomedSlot == idx {
		a.exitSplitZoom(s)
	}
	if s.deferredAudioHandoff && s.deferredAudioHandoffIdx == idx {
		// The finished tile that was waiting for unmute is gone.
		a.clearDeferredSplitAudioHandoff(s)
	}
	a.stopSplitSlotResources(idx)
	s.slots[idx] = splitSlot{}
	if s.deferredAudioHandoff && (s.globalMuted || splitZoomBlocksDeferredAudioHandoff(s, s.deferredAudioHandoffIdx)) {
		// Closing an unrelated tile while the window is silent or zoomed with
		// background pause must neither move the finished tile's focus nor drop
		// its handoff: unmuting or exiting zoom still owes the user the live sibling.
		if !a.splitShouldHoldMainPlayerMute(s) {
			a.restoreMainPlayerAudioAfterSplit(s)
		}
	} else {
		a.reconcileSplitAudioOwner(s)
	}
	a.applySplitAudioFocus()
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// reconcileSplitAudioOwner prefers a playing or loading tile after an audio
// owner disappears. A tile parked for wake or by the zoom bar is the next
// candidate, since failover can resume it. Idle and failed tiles only retain
// the visual selection.
func (a *app) reconcileSplitAudioOwner(s *splitWindowState) {
	isLive := func(i int) bool {
		slot := &s.slots[i]
		return slot.channel != nil && (slot.loading || splitSlotActivelyPlaying(slot))
	}
	// A populated tile held by power sleep or by the zoom bar's background
	// pause can be woken again, so it may own the sound. Suspend clears a
	// probing tile's loading flag, so without this a wake reconnect failure
	// leaves the focus and zoom on the dead tile while a resumable sibling
	// waits behind it.
	isResumable := func(i int) bool {
		slot := &s.slots[i]
		return slot.channel != nil && slot.errMsg == "" && (slot.powerPaused || slot.zoomPaused)
	}
	if s.activeSlot < 0 || s.activeSlot >= len(s.slots) || !isLive(s.activeSlot) {
		next := -1
		for i := range s.slots {
			if isLive(i) {
				next = i
				break
			}
			if next < 0 && isResumable(i) {
				next = i
			}
		}
		if next < 0 {
			for i := range s.slots {
				if s.slots[i].channel != nil {
					next = i
					break
				}
			}
		}
		next = max(0, next)
		if next != s.activeSlot {
			s.activeSlot = next
			if s.zoomedSlot >= 0 && s.zoomedSlot != next && s.slots[next].channel != nil {
				// Keep the zoomed picture aligned with the newly audible tile so
				// a hidden background slot never plays sound behind an ended tile.
				s.zoomedSlot = next
				if s.slots[next].zoomPaused {
					if a.resumeSplitZoomPausedSlot(s, next) {
						a.syncDesktopDisplayAwake()
					}
				}
			}
			if s.slots[next].powerPaused {
				// The new audio owner was parked by system sleep. Resume it, or
				// the failover zooms onto a frozen tile that stays paused until
				// an unrelated zoom or wake event. The resume itself stays
				// gated on the system still being asleep.
				a.resumeSplitSlotsAfterSuspend()
			}
			// A new audio owner is itself an explicit choice: a startup claim
			// recorded before this handoff must not take the focus back later.
			a.noteSplitAudioChoice(s)
		}
	}
	if !a.splitShouldHoldMainPlayerMute(s) {
		a.restoreMainPlayerAudioAfterSplit(s)
	}
}

// reconcileSplitAudioOwnerAfterEnd hands audio focus to a live sibling when the
// tile that owned it reaches finite EOF. Without it a finished VOD tile kept
// every other playing tile muted for the rest of the window's life. A user's
// manual focus is only moved at the moment its own tile ends: refocusing the
// finished tile afterwards (to review it or open it in the player) is left
// alone because the slot is already marked ended on later snapshots.
//
// While the window is muted the handoff is deferred: moving the focus now would
// choose the next unmute's audible tile behind a silent window, so the EOF is
// recorded and applied when the user restores sound (or discarded when they
// pick a tile themselves).
func (a *app) reconcileSplitAudioOwnerAfterEnd(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= maxSplitSlots || s.activeSlot != idx {
		return
	}
	if splitZoomBlocksDeferredAudioHandoff(s, idx) || s.globalMuted {
		// While zoomed with background pause, every sibling is deliberately
		// paused: handing the sound to one would play nothing. While muted,
		// moving focus now would pick the next unmute's tile behind silence.
		// Record the EOF so returning to the grid / turning off background
		// pause / unmuting hands audio focus to a live sibling.
		s.deferredAudioHandoff = true
		s.deferredAudioHandoffIdx = idx
		if !a.splitShouldHoldMainPlayerMute(s) {
			a.restoreMainPlayerAudioAfterSplit(s)
		}
		return
	}
	prev := s.activeSlot
	a.reconcileSplitAudioOwner(s)
	if s.activeSlot != prev {
		a.applySplitAudioFocus()
	}
}

// clearSplitSlots empties every slot without closing the window. Like
// closeSplitRuntime it unsubscribes every native surface synchronously — so no
// snapshot can reach a cleared tile — and hands the blocking engine teardown to
// the async path when a UI thread is there to protect.
func (a *app) clearSplitSlots() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	s.zoomedSlot = -1
	var surfaces []nativePlayerSurface
	for i := range s.slots {
		if surf := detachSplitSlotNativeSurface(&s.slots[i]); surf != nil {
			surfaces = append(surfaces, surf)
		}
		a.stopSplitSlotResources(i)
		s.slots[i] = splitSlot{}
	}
	a.teardownSplitNativeSurfaces(surfaces)
	s.activeSlot = 0
	a.clearDeferredSplitAudioHandoff(s)
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
	s.clearConfirmOpen = false
	// No tile is left to own the sound: give it back to the single player.
	a.restoreMainPlayerAudioAfterSplit(s)
	a.syncDesktopDisplayAwake()
	a.publishUI(changeSplitLayout | changeSplitTiles)
}

// setSplitLayoutMode switches layouts and persists the preference. A layout change leaves zoom,
// and shrinking tears the now-hidden slots down before resuming the remaining tiles.
func (a *app) setSplitLayoutMode(mode string) {
	if splitLayoutSlotCount(mode) == 0 {
		return
	}
	s := a.splitState()
	prevCount := splitLayoutSlotCount(s.layoutMode)
	if s.layoutMode == mode && a.settings.splitLayoutMode == mode {
		return
	}
	a.applySplitLayoutModeLocked(s, mode)
	a.settings.splitLayoutMode = mode
	if err := a.persistUIState(); err != nil {
		a.setNotice(i18n.T(a.settings.language, "保存设置失败：")+err.Error(), true)
	}
	if splitLayoutSlotCount(mode) >= 6 && prevCount < 6 {
		a.announceSplitLowMemory(s)
	}
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// applySplitLayoutModeLocked applies a layout without persisting it. Shrink teardown is the
// invariant that keeps hidden slots from playing: every slot at or beyond the new visible
// count has its startup token cleared first (so in-flight callbacks can no longer find an
// owner), then its subscriptions close, its players and relay stop, and all released native
// engines are torn down in one batch. Picker, zoom, deferred audio handoff and audio owner are
// reconciled against the new count.
func (a *app) applySplitLayoutModeLocked(s *splitWindowState, mode string) bool {
	newCount := splitLayoutSlotCount(mode)
	if s == nil || newCount == 0 {
		return false
	}
	oldCount := splitLayoutSlotCount(s.layoutMode)
	if newCount >= oldCount {
		s.layoutMode = mode
		a.exitSplitZoom(s)
		a.syncDesktopDisplayAwake()
		a.publishUI(changeSplitTiles | changeSplitLayout)
		return true
	}
	var surfaces []nativePlayerSurface
	for i := newCount; i < maxSplitSlots; i++ {
		slot := &s.slots[i]
		slot.startID = 0
		if surf := detachSplitSlotNativeSurface(slot); surf != nil {
			surfaces = append(surfaces, surf)
		}
		stopSplitSlotAuxResources(slot)
		s.slots[i] = splitSlot{}
	}
	if len(surfaces) > 0 {
		a.teardownSplitNativeSurfaces(surfaces)
	}
	if s.pickerSlot >= newCount {
		a.closeSplitPicker()
	}
	if s.deferredAudioHandoff && s.deferredAudioHandoffIdx >= newCount {
		a.clearDeferredSplitAudioHandoff(s)
	}
	s.layoutMode = mode
	a.exitSplitZoom(s)
	if s.activeSlot >= newCount {
		a.reconcileSplitAudioOwner(s)
		a.applySplitAudioFocus()
	} else if !a.splitShouldHoldMainPlayerMute(s) {
		a.restoreMainPlayerAudioAfterSplit(s)
	}
	a.syncDesktopDisplayAwake()
	a.publishUI(changeSplitTiles | changeSplitLayout)
	return true
}

// announceSplitLowMemory shows the automatic low-memory notice once per split window.
func (a *app) announceSplitLowMemory(s *splitWindowState) {
	if s == nil || s.lowMemoryNoticeShown {
		return
	}
	s.lowMemoryNoticeShown = true
	a.setInfoNoticeFor(winScopeSplit, i18n.T(a.settings.language, "高密度分屏已自动启用低内存解码模式"))
}

func splitSlotPlayerStartPoint(slot *splitSlot) playerStartPoint {
	initial := playerStartPoint{route: slot.activeRoute}
	if splitSlotFinite(slot) {
		initial.finite = true
		initial.duration = slot.routeChannel().MediaDuration()
		if dur := finiteNativeDuration(slot.nativeSnap.DurationSec); slot.nativeSurf != nil && dur > 0 {
			initial.duration = dur
		} else if slot.vp != nil && !slot.relaySess.LiveEOFAfterEndList() && slot.vp.Duration() > 0 {
			initial.duration = slot.vp.Duration()
		}
		if !splitSlotEnded(slot) {
			switch {
			case slot.wakePosition > 0:
				initial.position = slot.wakePosition
			case slot.nativeSurf != nil:
				pos := nativeLiveSanitizePosition(slot.nativeSnap.PositionSec, 0)
				initial.position = time.Duration(pos * float64(time.Second))
			case slot.vp != nil:
				initial.position = max(0, slot.vp.Position())
			}
		}
	}
	return initial
}

// openSplitSlotInPlayer opens slot idx in the single-channel player with the other live slots
// as its playlist. The handoff is silent-safe: the tile's own playback stops in place while its
// channel metadata stays, so the tile falls back to its idle Play card, and every remaining
// tile is muted so the single player is the only sound source.
func (a *app) openSplitSlotInPlayer(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return
	}
	slot := &s.slots[idx]
	if slot.channel == nil {
		return
	}
	// Handing the zoomed picture to the single player returns the window to its
	// grid so the remaining tiles stay visible behind the handed-off idle tile.
	if s.zoomedSlot == idx {
		a.exitSplitZoom(s)
	}
	initial := splitSlotPlayerStartPoint(slot)
	trustedLocal := slot.isTrustedLocalRoute()
	handoffJar := slot.browserHandoffCookieJarFor(slot.routeChannel())
	handoffRouteCh := slot.routeChannel().Clone()
	a.stopSplitSlotResources(idx)
	if s.deferredAudioHandoff && s.deferredAudioHandoffIdx == idx {
		a.clearDeferredSplitAudioHandoff(s)
	}
	slot.loading = false
	slot.errMsg = ""
	s.globalMuted = true
	a.noteSplitAudioChoice(s)
	a.applySplitAudioFocus()
	if s.mutedMainPlayerBySplit {
		s.mutedMainPlayerBySplit = false
		if a.player.muted {
			a.player.muted = false
			a.applyPlayerAudio(false, true)
		}
	}
	playlist := make([]model.Channel, 0, maxSplitSlots)
	playlistCfgIDs := make([]string, 0, maxSplitSlots)
	playlistTrustedLocal := make([]bool, 0, maxSplitSlots)
	playIdx := 0
	for i := range s.slots {
		if s.slots[i].channel == nil {
			continue
		}
		if i == idx {
			playIdx = len(playlist)
		}
		playlist = append(playlist, s.slots[i].channel.Clone())
		playlistCfgIDs = append(playlistCfgIDs, s.slots[i].configID)
		playlistTrustedLocal = append(playlistTrustedLocal, s.slots[i].trustedLocalFile)
	}
	if handoffJar != nil {
		a.setBrowserHandoffCookies(handoffRouteCh, handoffJar)
	}
	if initial == (playerStartPoint{}) {
		a.openPlayerChannelWithProvenance(slot.configID, *slot.channel, playlist, playlistCfgIDs, playIdx, true, nil, trustedLocal, playlistTrustedLocal)
		a.publishUI(changeSplitTiles | changeSplitLayout)
		return
	}
	a.noteLaunchIntent()
	a.playerExtra().externalHandoffSeq++
	a.openPlayerChannelBuiltin(slot.configID, *slot.channel, playlist, playlistCfgIDs, playIdx, true, nil, trustedLocal, initial, playlistTrustedLocal...)
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// openChannelInSplit hands ch (from cfgID) to the split window from any other window: it fills
// the first empty slot, or replaces the audible slot when all four are live, focuses that slot's
// audio, starts its playback, and opens or refocuses the split window. pages.go, player_window.go
// and browser_window.go call it for their "在分屏中打开" action.
func (a *app) openChannelInSplit(ch model.Channel, cfgID string) {
	a.openChannelInSplitAtRoute(ch, cfgID, 0)
}

func (a *app) openChannelInSplitAtRoute(ch model.Channel, cfgID string, route int) {
	if ch == nil {
		return
	}
	s := a.splitState()
	visible := splitLayoutSlotCount(s.layoutMode)
	if visible == 0 {
		return
	}
	target := -1
	for i := 0; i < visible; i++ {
		if s.slots[i].channel == nil {
			target = i
			break
		}
	}
	if target < 0 {
		target = min(max(s.activeSlot, 0), visible-1)
	}
	trustedLocal := a.player.trustedLocalFile && a.player.channel != nil && route == 0 &&
		a.player.activeRoute == 0 && cfgID == a.player.configID &&
		ch.URL() == a.player.channel.URL() && ch.Key() == a.player.channel.Key()
	routes := append([]model.Channel{ch}, ch.SubChannels()...)
	routeIdx := min(max(route, 0), len(routes)-1)
	jar := a.matchingBrowserHandoffCookies(routes[routeIdx])
	if s.zoomedSlot >= 0 && s.zoomedSlot != target {
		// Opening into a background slot while another tile fills the surface
		// would start the channel behind the zoomed picture: invisible, and
		// without audio focus. Leave zoom first so the new tile is on screen
		// and its startup claim is honored.
		a.exitSplitZoom(s)
	}
	a.assignSplitSlotChannelAtRouteWithCookies(target, cfgID, ch, route, trustedLocal, jar)
	a.openSplitWindow()
}

// splitChannelTitle uses the channel's display name or the untitled placeholder.
func splitChannelTitle(_ string, ch model.Channel) string {
	return ch.Name()
}

// splitSlotActiveForReload reports whether slot currently owns an active or
// starting playback pipeline that should pick up a decoder/audio-pipeline
// setting change. Empty, idle (seeded-only), finished, errored, and suspend-paused slots
// are left untouched so editing Settings never starts playback on a tile the
// user did not start.
func splitSlotActiveForReload(slot *splitSlot) bool {
	if slot == nil || slot.channel == nil || slot.errMsg != "" || slot.powerPaused || slot.zoomPaused || splitSlotEnded(slot) {
		return false
	}
	return slot.loading || slot.nativeSurf != nil || slot.vp != nil || slot.relaySess != nil
}

// splitApplySettings propagates live Settings changes from prev to cur onto an
// already-open split window without creating split state when the window is
// closed and without interrupting playback unnecessarily.
//
// Layout, aspect ratio, volume, video-effect disable, and HomePod audio delay
// on engines that support live offset updates apply in place. Only active tiles
// whose decode/deinterlace/audio pipeline changed (hardware decode, deinterlace,
// double-rate, or HomePod on AVPlayer / relay tiles) reload.
func (a *app) splitApplySettings(prev, cur uiSettings) {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	if prev.splitLayoutMode != cur.splitLayoutMode &&
		splitLayoutSlotCount(cur.splitLayoutMode) != 0 {
		// Route Settings-driven layout changes through the shrink-safe helper so
		// any slots the new layout hides are stopped and torn down exactly as
		// they are from the toolbar.
		a.applySplitLayoutModeLocked(s, cur.splitLayoutMode)
		if splitLayoutSlotCount(cur.splitLayoutMode) >= 6 && splitLayoutSlotCount(prev.splitLayoutMode) < 6 {
			a.announceSplitLowMemory(s)
		}
	}
	if prev.playbackVolume != cur.playbackVolume {
		a.applySplitAudioFocus()
	}
	if prev.defaultAspect != cur.defaultAspect {
		want := splitAspectIndex(cur.defaultAspect)
		for i := range s.slots {
			slot := &s.slots[i]
			if slot.nativeSurf != nil && slot.aspectIdx != want {
				slot.nativeSurf.SetAspectMode(want)
				slot.aspectIdx = want
			}
		}
	}
	if !cur.videoEnhanceEnabled && (prev.videoEnhanceEnabled || prev.videoQualityEnhancement || prev.videoFrameInterpolation) {
		for i := range s.slots {
			if s.slots[i].nativeSurf != nil {
				_ = applyLiveVideoEffects(s.slots[i].nativeSurf, false, false)
			}
		}
	}

	decoderChanged := prev.hardwareDecode != cur.hardwareDecode ||
		prev.autoDeinterlace != cur.autoDeinterlace ||
		prev.deinterlaceDoubleRate != cur.deinterlaceDoubleRate ||
		prev.forceAVSync != cur.forceAVSync
	homePodChanged := prev.homePodMode != cur.homePodMode
	if !decoderChanged && !homePodChanged {
		a.publishUI(changeSplitTiles | changeSplitLayout)
		return
	}
	for i := range s.slots {
		slot := &s.slots[i]
		if !splitSlotActiveForReload(slot) {
			continue
		}
		needsReload := decoderChanged
		if homePodChanged && !needsReload {
			if slot.nativeSurf != nil {
				if applied, _ := applyLiveAudioDelay(slot.nativeSurf, 0, cur.homePodMode); !applied {
					needsReload = true
				}
			} else {
				needsReload = true
			}
		}
		if needsReload {
			// A decoder/engine change is a fresh start: clear the one-shot
			// fallbacks so the tile may try the newly selected engine instead of
			// staying pinned to the relay or to its second-engine attempt from an
			// earlier stream's failure.
			slot.nativeFallbackToRelay = false
			slot.triedAltEngine = false
			if slot.wakePosition == 0 {
				slot.wakePosition = splitSlotPlayerStartPoint(slot).position
			}
			slot.liveReconnects = 0
			a.startSlotPlayback(i)
		}
	}
	a.publishUI(changeSplitTiles | changeSplitLayout)
}

// splitWindowOpen reports whether a split-window runtime currently exists for this app.
func (a *app) splitWindowOpen() bool {
	_, ok := a.lookupSplitState()
	return ok
}
