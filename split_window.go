package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	splitGlassInk        = ui.RGBA(255, 255, 255, 0.94)
	splitGlassDangerInk  = ui.RGBA(255, 186, 186, 0.95)
	splitGlassActiveInk  = ui.Hex("#60A5FA")
	splitGlassHoverFill  = ui.RGBA(255, 255, 255, 0.16)
	splitGlassActiveFill = ui.RGBA(59, 130, 246, 0.22)
	splitGlassBarFill    = ui.RGBA(10, 12, 16, 0.80)
	splitBadgePillFill   = ui.RGBA(10, 12, 16, 0.72)

	// The tile call-to-action pills use the same fixed dark-glass palette as the
	// overlays so controls remain crisp over video frames.
	splitGlassFill           = ui.RGBA(255, 255, 255, 0.14)
	splitGlassFillHover      = ui.RGBA(255, 255, 255, 0.22)
	splitGlassBorder         = ui.RGBA(255, 255, 255, 0.16)
	splitGlassPrimaryFill    = ui.Hex("#2563EB")
	splitGlassPrimaryHover   = ui.Hex("#3B82F6")
	splitGlassPrimaryPressed = ui.Hex("#1D4ED8")
	splitGlassLoadingInk     = ui.RGBA(255, 255, 255, 0.85)
	// splitTileActiveBorder and splitTileIdleBorder frame the audio-focus and
	// idle tiles. Both focus states keep a 2px frame: the width never changes,
	// so moving focus cannot shrink the picture or resize the macOS NSView hosting it.
	splitTileActiveBorder      = ui.Hex("#3B82F6")
	splitTileMutedActiveBorder = ui.RGBA(59, 130, 246, 0.35)
	splitTileIdleBorder        = ui.RGBA(255, 255, 255, 0.09)
	splitTileEmptyHoverBorder  = ui.RGBA(255, 255, 255, 0.22)
	// splitTileDropBorder and splitTileDropFill highlight a tile a dragged channel would land on.
	splitTileDropBorder = ui.Hex("#60A5FA")
	splitTileDropFill   = ui.RGBA(96, 165, 250, 0.16)

	// Calm opaque dark-cinema highlights for picker rows and toolbar pills, avoiding
	// blinding white Accent/Primary fills in dark cinema mode.
	splitPickerSelectedFill   = ui.Hex("#1D3557")
	splitPickerSelectedBorder = ui.Hex("#3B82F6")
	splitPickerHoverFill      = ui.Hex("#172235")
	splitPickerHoverBorder    = ui.RGBA(59, 130, 246, 0.45)
	splitMuteActiveFill       = ui.Hex("#4A3214")
	splitMuteActiveHover      = ui.Hex("#5C3F19")
	splitMuteActiveBorder     = ui.RGBA(245, 158, 11, 0.55)
	splitMuteActiveIcon       = ui.Hex("#FCD34D")
	splitReadoutLiveFill      = ui.Hex("#172B4D")
	splitReadoutLiveHover     = ui.Hex("#1D3557")
	splitReadoutLiveBorder    = ui.RGBA(59, 130, 246, 0.55)
	splitDangerPillFill       = ui.Hex("#5B1D24")
	splitDangerPillHover      = ui.Hex("#73232D")
	splitDangerPillBorder     = ui.RGBA(248, 113, 113, 0.55)
)

// splitOverlayIconInk reports the glyph color an overlay control draws in its state: white by
// default, cinema blue for the audio-focus control, and a soft red for the close control.
func splitOverlayIconInk(active, danger bool) ui.Color {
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

// splitGlassIcon draws one borderless overlay control with the light-on-dark treatment of
// player_window.go's aptvGlassIcon, so every icon stays crisp over the video in both themes.
func splitGlassIcon(c *ui.Context, svg *ui.SVG, label, tooltip string, active, danger bool) ui.Element {
	b := ui.ButtonBase(c).Size(24, 24).Radius(6).Center().Cursor(ui.CursorPointer).Label(label)
	if tooltip != "" {
		b.Tooltip(tooltip)
	}
	switch {
	case active:
		b.Background(splitGlassActiveFill)
	case b.Hovered():
		b.Background(splitGlassHoverFill)
	}
	b.Children(func() {
		ui.Icon(c, svg).FontSize(14).TextColor(splitOverlayIconInk(active, danger))
	})
	return b
}

// splitTileBorder reports a tile's frame width and color for its audio-focus
// state. The width is constant so switching focus never resizes the picture.
// The active color is the calm dark-cinema blue for crisp non-text contrast.
func splitTileBorder(active bool) (float32, ui.Color) {
	if active {
		return 2, splitTileActiveBorder
	}
	return 2, splitTileIdleBorder
}

// splitTileBorderForSlot reports a tile's constant 2px frame for its populated/muted focus state.
// Empty tiles stay on the idle border, globally muted active tiles soften the blue cue, and only
// a populated unmuted active tile draws the bright #3B82F6 focus frame.
func splitTileBorderForSlot(s *splitWindowState, idx int) (float32, ui.Color) {
	if s == nil || idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return splitTileBorder(false)
	}
	if s.activeSlot != idx || s.slots[idx].channel == nil {
		return splitTileBorder(false)
	}
	if s.globalMuted {
		return 2, splitTileMutedActiveBorder
	}
	return splitTileBorder(true)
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

// splitGlassButton draws one tile call to action as a dark-glass pill in the
// tiles' fixed light-on-dark palette. primary paints the cinema-blue call to
// action with white text.
func splitGlassButton(c *ui.Context, key, label string, primary bool) ui.Element {
	b := ui.ButtonBase(c.Key(key)).Row().Center().Padding(4, 12).Radius(999).
		Cursor(ui.CursorPointer).Label(label)
	switch {
	case primary && b.Pressed():
		b.Background(splitGlassPrimaryPressed).Border(1, splitGlassPrimaryPressed)
	case primary && b.Hovered():
		b.Background(splitGlassPrimaryHover).Border(1, splitGlassPrimaryHover)
	case primary:
		b.Background(splitGlassPrimaryFill).Border(1, splitGlassPrimaryFill)
	case b.Pressed():
		b.Background(splitGlassFillHover).Border(1, splitGlassBorder)
	case b.Hovered():
		b.Background(splitGlassFillHover).Border(1, splitGlassBorder)
	default:
		b.Background(splitGlassFill).Border(1, splitGlassBorder)
	}
	ink := splitGlassInk
	if primary {
		ink = ui.Hex("#FFFFFF")
	}
	b.Children(func() {
		ui.Text(c, label).FontSize(12).FontWeight(500).TextColor(ink).SingleLine()
	})
	return b
}

// splitTileSpinner draws a tile's loading indicator in the fixed bright
// light-on-dark ink; the theme's secondary text is dark in Light mode and
// would vanish over the black tile.
func splitTileSpinner(c *ui.Context) {
	feedback.Spin(c, feedback.SpinProps{Size: theme.Middle}, nil).AlignSelf(ui.Center).TextColor(splitGlassLoadingInk)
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
	configID string
	channel  model.Channel
	ordinal  int
	listID   string
}

func (e *splitPickerEntry) listKey() string {
	if e.listID == "" {
		key := strings.TrimSpace(e.channel.Key())
		if key == "" {
			key = e.channel.Name()
		}
		e.listID = e.configID + "|" + key + "|" + strconv.Itoa(e.ordinal)
	}
	return e.listID
}

type splitPickerSourceKey struct {
	source int
	config *model.Config
	rev    int64
	memRev uint64
	favRev uint64
	count  int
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

	pickerSlot         int // -1 while the picker is closed
	pickerQuery        string
	pickerSelected     int  // selected row in the picker list, -1 for none
	pickerSource       int  // 0 = active config, 1 = favorites
	pickerFocusSearch  bool // auto-focus search bar when opening picker
	pickerFocusList    bool // move focus to picker list when arrowing from search
	pickerScrollReset  bool
	pickerSearchHandle ui.Handle
	pickerListHandle   ui.Handle
	toolbarFocus       int  // FocusBind value for toolbar buttons to clear focus after activation
	clearConfirmOpen   bool // two-step confirmation popover for 清空全部
	seeded             bool

	// Cached picker source & filter so a 10,000-channel config is not rescanned every frame.
	// pickerFilterValid is cleared whenever pickerAll is refreshed: the filter key alone cannot
	// detect a source change when the query is still "", so the filtered slice must rebuild.
	pickerAll         []splitPickerEntry
	pickerFiltered    []splitPickerEntry
	pickerFilterValid bool
	pickerSourceKey   splitPickerSourceKey
	pickerSearchText  []splitPickerSearchText
	pickerFilterKey   string

	// Saved split presets are device-local (kv_settings "split_presets_v1", never
	// part of the v2 backup). presetsEpoch is the store epoch the cache was loaded
	// from, so a restore/reset refreshes the list instead of resurrecting old rows.
	presets       []splitPreset
	presetsLoaded bool
	presetsEpoch  uint64
	// presetMenuOpen owns the toolbar presets popover; presetModalOpen owns the
	// compact Save/Rename modal. presetModalMode, name and id describe its edit.
	presetMenuOpen   bool
	presetModalOpen  bool
	presetModalMode  splitPresetModalMode
	presetModalName  string
	presetModalID    string
	presetModalErr   string
	presetModalFocus bool
	// lowMemoryNoticeShown keeps the automatic low-memory notice to once per window.
	lowMemoryNoticeShown bool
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

// splitWindowView renders the independent multi-view live window. window.go opens it through
// windowManager.openSplit, which points its content at this method.
func (a *app) splitWindowView(c *ui.Context) {
	_ = applyAPTVTheme(c, true, "深色", a.settings.language)
	lobeApplyLangDirection(c, a.settings.language)
	c.Root().Background(ui.Hex("#0B0C0E"))

	s := a.splitState()
	a.reloadSplitPresetsIfNeeded(s)
	if !s.seeded {
		a.seedSplitSlotFromCurrentPlayer()
	}
	if splitLowMemoryProfile(s) {
		a.announceSplitLowMemory(s)
	}
	now := c.Now()
	if !now.Before(s.nextHealthCheck) {
		s.pollHealth = a.reapSplitSlotRuntimeFailures(s, now, c.Preferences().ReduceMotion)
		if s.pollHealth {
			s.nextHealthCheck = now.Add(splitLivePollInterval)
		} else {
			s.nextHealthCheck = time.Time{}
		}
	}
	if s.pollHealth {
		// A stalled backend can stop asking for frames and publishing snapshots.
		c.After(s.nextHealthCheck.Sub(now))
	}
	a.bindSplitWindowShortcuts(c, s)

	ui.Column(c.Key("sp-root")).Fill().Children(func() {
		a.renderSplitToolbar(c, s)
		a.renderSplitSurface(c, s)
	})
	a.renderSplitPicker(c, s)
	a.renderSplitPresetModal(c, s)
	a.flushToasts(c)
}

// bindSplitWindowShortcuts wires Escape (with its exact overlay precedence), 1-9 audio focus,
// M global mute, L layout cycle, P presets, Space/F zoom, and Enter single-player in the window
// scope. Escape is a window shortcut rather than a focused-element poll so a focused tile button,
// the picker's search field, or a just-closed overlay never swallows it. Every shortcut stands
// down while a text field or the picker owns the keyboard.
func (a *app) bindSplitWindowShortcuts(c *ui.Context, s *splitWindowState) {
	c.OnShortcut(0, ui.KeyEscape, func() {
		if c.ShortcutRepeated() {
			return
		}
		// Exact precedence: picker -> preset modal/popover -> clear confirm ->
		// zoom -> native fullscreen -> close window.
		if s.pickerSlot >= 0 {
			a.closeSplitPicker()
			return
		}
		if s.presetModalOpen {
			a.closeSplitPresetModal(s)
			return
		}
		if s.presetMenuOpen {
			s.presetMenuOpen = false
			return
		}
		if s.clearConfirmOpen {
			s.clearConfirmOpen = false
			return
		}
		if a.exitSplitZoom(s) {
			return
		}
		// Fullscreen is a layer above the tile layout: Escape leaves it before
		// it can close the whole multi-view window, matching the player.
		if splitWindowFullScreenExit(a) {
			return
		}
		a.closeSplitWindow()
	})
	visible := splitLayoutSlotCount(s.layoutMode)
	for i := 0; i < visible; i++ {
		slot := i
		c.OnShortcut(0, splitDigitKeys[slot], func() {
			if c.ShortcutRepeated() {
				return
			}
			// The open picker owns the keyboard: number keys type into its
			// search field instead of moving the background audio focus.
			if c.FocusTakesText() || s.pickerSlot >= 0 || s.presetModalOpen {
				return
			}
			if s.slots[slot].channel != nil {
				s.clearConfirmOpen = false
				s.presetMenuOpen = false
				if s.zoomedSlot >= 0 {
					// While zoomed, a number key switches the zoomed picture so
					// the sound never comes from a hidden tile.
					a.enterSplitZoom(s, slot)
				} else {
					a.focusSplitSlot(slot)
				}
			}
		})
	}
	c.OnShortcut(0, ui.KeyM, func() {
		if c.ShortcutRepeated() {
			return
		}
		if c.FocusTakesText() || s.pickerSlot >= 0 || s.presetModalOpen {
			return
		}
		s.clearConfirmOpen = false
		s.presetMenuOpen = false
		a.toggleSplitGlobalMute()
	})
	c.OnShortcut(0, ui.KeyL, func() {
		if c.ShortcutRepeated() {
			return
		}
		if c.FocusTakesText() || s.pickerSlot >= 0 || s.presetModalOpen {
			return
		}
		s.clearConfirmOpen = false
		s.presetMenuOpen = false
		a.toggleSplitLayoutMode()
	})
	c.OnShortcut(0, ui.KeyP, func() {
		if c.ShortcutRepeated() {
			return
		}
		if c.FocusTakesText() || s.pickerSlot >= 0 || s.presetModalOpen {
			return
		}
		s.clearConfirmOpen = false
		s.presetMenuOpen = !s.presetMenuOpen
	})
	zoomActive := func() bool {
		if c.FocusTakesText() || s.pickerSlot >= 0 || s.presetModalOpen || s.presetMenuOpen || s.clearConfirmOpen {
			return false
		}
		return true
	}
	for _, key := range []ui.Key{ui.KeySpace, ui.KeyF} {
		c.OnShortcut(0, key, func() {
			if c.ShortcutRepeated() || !zoomActive() {
				return
			}
			if active := s.activeSlot; active >= 0 && active < visible && s.slots[active].channel != nil {
				a.toggleSplitZoom(active)
			}
		})
	}
	c.OnShortcut(0, ui.KeyEnter, func() {
		if c.ShortcutRepeated() {
			return
		}
		if c.FocusTakesText() || s.pickerSlot >= 0 || s.clearConfirmOpen || s.presetModalOpen || s.presetMenuOpen {
			return
		}
		a.openSplitSlotInPlayer(s.activeSlot)
	})
}

// toggleSplitLayoutMode cycles through the five layouts in toolbar order.
func (a *app) toggleSplitLayoutMode() {
	s := a.splitState()
	idx := splitLayoutModeIndex(s.layoutMode)
	a.setSplitLayoutMode(splitLayoutModes[(idx+1)%len(splitLayoutModes)])
}

// splitDigitKeys maps slot 0..8 to the 1..9 keys.
var splitDigitKeys = [maxSplitSlots]ui.Key{ui.Key1, ui.Key2, ui.Key3, ui.Key4, ui.Key5, ui.Key6, ui.Key7, ui.Key8, ui.Key9}

// splitWindowFullScreenExit leaves the live split window's native fullscreen
// and reports whether it did, so Escape can mirror the single player: the
// first press leaves fullscreen, the next closes the window. Tests replace the
// hook to observe the order without a native window backend.
var splitWindowFullScreenExit = func(a *app) bool {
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
	var surfaces []nativePlayerSurface
	for i := range s.slots {
		slot := &s.slots[i]
		slot.startID = 0
		// Unsubscribe synchronously so no snapshot can reach a dead window;
		// the engines themselves stop and close off the UI thread below.
		if surf := detachSplitSlotNativeSurface(slot); surf != nil {
			surfaces = append(surfaces, surf)
		}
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
	s.pickerFocusSearch = false
	s.pickerFocusList = false
	s.toolbarFocus = splitFocusNone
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
}

// renderSplitToolbar renders the unified hidden-inset dark titlebar with the layout switcher,
// interactive audio-focus readout, calm mute pill, and guarded clear-all control.
func (a *app) renderSplitToolbar(c *ui.Context, s *splitWindowState) {
	tr := i18n.Translator(a.settings.language)
	tk := lobeTokens(c)
	bar := c.TitleBar()
	barH := max(resolvedTitleBarHeight(bar), 46)
	padL, padR := titleBarEdgeInsets(c, bar, true)
	padL = max(max(padL, bar.Left)+8, 14)
	padR = max(max(padR, bar.Right)+8, 14)
	winW, _ := c.Size()
	availW := winW - padL - padR
	narrow := availW < splitNarrowToolbarWidth
	gap := float32(10)
	if narrow {
		gap = 6
	}
	populated := splitPopulatedCount(s)
	if populated == 0 {
		s.clearConfirmOpen = false
	}

	var clearBtn, presetsBtn ui.Element
	ui.Row(c.Key("sp-toolbar")).FillWidth().Shrink(0).Height(barH).
		Padding(0, padR, 0, padL).Gap(gap).AlignItems(ui.Center).
		Background(ui.Hex("#111215")).DragWindow().Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(1).MinWidth(0).Children(func() {
			ui.Icon(c, lucide.Grid2X2()).FontSize(15).TextColor(tk.TextSecondary).Shrink(0)
			ui.Text(c, tr("多画面分屏")).FontSize(13.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine().Shrink(1).MinWidth(0)
		})

		// Five layouts fit as a segmented pill on wide windows. Below
		// splitLayoutMenuWidth they collapse into one dropdown so the audio
		// readout, presets, mute and clear controls never clip (BUG-066 class).
		currentLayout := splitLayoutModeIndex(s.layoutMode)
		if availW < splitLayoutMenuWidth {
			layoutBtn := ui.ButtonBase(c.Key("sp-layout-menu")).Row().Height(24).Padding(0, 8).
				Radius(999).Gap(5).AlignItems(ui.Center).Shrink(0).KeepFocus().
				Label(tr("分屏布局")).Tooltip(tr("分屏布局") + " (L)")
			layoutBtn.Background(tk.FillTertiary).Border(1, ui.RGBA(255, 255, 255, 0.08))
			layoutBtn.Children(func() {
				ui.Icon(c, lucide.LayoutGrid()).FontSize(13).TextColor(tk.TextSecondary).Shrink(0)
				ui.Text(c, tr(splitLayoutTags[currentLayout])).FontSize(12).FontWeight(500).TextColor(tk.Text).SingleLine()
				ui.Icon(c, lucide.ChevronDown()).FontSize(12).TextColor(tk.TextTertiary).Shrink(0)
			})
			layoutBtn.Menu(func(m *ui.Menu) {
				for i, mode := range splitLayoutModes {
					if m.Item(tr(splitLayoutTags[i])).Radio(s.layoutMode == mode).Chosen() {
						s.toolbarFocus = splitFocusNone
						s.clearConfirmOpen = false
						a.setSplitLayoutMode(mode)
					}
				}
			})
		} else {
			layoutLabels := make([]string, len(splitLayoutTags))
			for i := range splitLayoutTags {
				layoutLabels[i] = tr(splitLayoutTags[i])
			}
			layoutIdx := currentLayout
			layoutSeg := action.Segmented(c.Key("sp-layout-seg"), &layoutIdx, layoutLabels, action.SegmentedProps{
				Variant: action.SegmentedFilled,
				Size:    theme.Small,
			}).Label(tr("分屏布局")).Shrink(0).KeepFocus()
			layoutSeg.Tooltip(tr("分屏布局") + " (L)")
			if layoutIdx != currentLayout {
				s.toolbarFocus = splitFocusNone
				s.clearConfirmOpen = false
				a.setSplitLayoutMode(splitLayoutModes[layoutIdx])
			}
		}

		ui.Box(c).Grow(1).MinWidth(0)

		presetsBtn = ui.ButtonBase(c.Key("sp-presets-btn")).Row().Height(24).
			Radius(999).Gap(5).AlignItems(ui.Center).Shrink(0).KeepFocus().
			Cursor(ui.CursorPointer).Label(tr("分屏预设")).Tooltip(tr("分屏预设") + " (P)")
		if narrow {
			presetsBtn.Size(26, 24)
		} else {
			presetsBtn.Padding(0, 9)
		}
		if s.presetMenuOpen {
			presetsBtn.Background(splitPickerSelectedFill).Border(1, splitPickerSelectedBorder)
		} else if presetsBtn.Hovered() || presetsBtn.Pressed() {
			presetsBtn.Background(tk.FillSecondary).Border(1, ui.RGBA(255, 255, 255, 0.12))
		} else {
			presetsBtn.Background(tk.FillTertiary).Border(1, ui.RGBA(255, 255, 255, 0.08))
		}
		presetsBtn.Children(func() {
			ink := tk.TextSecondary
			if s.presetMenuOpen {
				ink = splitGlassActiveInk
			}
			ui.Icon(c, lucide.BookmarkPlus()).FontSize(13).TextColor(ink).Shrink(0)
			if !narrow {
				ui.Text(c, tr("分屏预设")).FontSize(12).FontWeight(500).TextColor(tk.Text).SingleLine()
			}
		})
		if presetsBtn.Clicked() {
			s.toolbarFocus = splitFocusNone
			s.clearConfirmOpen = false
			s.presetMenuOpen = !s.presetMenuOpen
		}

		if splitLayoutSlotCount(s.layoutMode) >= 6 {
			// Subtle non-blocking badge: the high-density layout automatically
			// trades enhancement filters and decoder memory for stability.
			ui.Box(c.Key("sp-lowmem")).Size(24, 24).Radius(6).Center().Shrink(0).
				Background(ui.RGBA(96, 165, 250, 0.12)).Label(tr("低内存解码模式已启用")).
				Tooltip(tr("低内存解码模式已启用")).Children(func() {
				ui.Icon(c, lucide.MemoryStick()).FontSize(13).TextColor(splitGlassActiveInk)
			})
		}
		if n := splitRelaySessionCount(s); n >= 4 {
			warning := i18n.Tf(a.settings.language, "增强转发会话：%d（CPU 占用可能较高）", n)
			ui.Box(c.Key("sp-relay-warn")).Size(24, 24).Radius(6).Center().Shrink(0).
				Background(ui.RGBA(245, 158, 11, 0.14)).Label(warning).Tooltip(warning).
				Children(func() {
					ui.Icon(c, lucide.TriangleAlert()).FontSize(13).TextColor(splitMuteActiveIcon)
				})
		}

		liveAudio := splitSlotAudible(s, s.activeSlot)
		readoutText := i18n.T(a.settings.language, "当前发声：无")
		if liveAudio {
			readoutText = i18n.Tf(a.settings.language, "当前发声：画面 %d", s.activeSlot+1)
		}
		readoutBtn := ui.ButtonBase(c.Key("sp-audio-readout")).Row().Height(24).Padding(0, 8).
			Radius(999).Gap(5).AlignItems(ui.Center).KeepFocus().
			FocusBind(&s.toolbarFocus, splitFocusReadout).
			Label(readoutText).Tooltip(tr("发声") + " (1–9)").Disabled(populated == 0)
		// Keep long translations inside the toolbar by giving the readout the only
		// flexible width in the row: it keeps its words and its Label, and gives up letters and
		// then the whole word under pressure instead of pushing 清空全部 past the edge (BUG-066).
		readoutBtn.MinWidth(0).Shrink(1)
		if populated > 0 {
			readoutBtn.Cursor(ui.CursorPointer)
		}
		readoutIcon := lucide.VolumeX()
		readoutIconInk := tk.TextTertiary
		readoutTextInk := tk.TextSecondary
		switch {
		case liveAudio:
			readoutIcon = lucide.Volume2()
			readoutIconInk = splitGlassActiveInk
			readoutTextInk = ui.Hex("#FFFFFF")
			if readoutBtn.Hovered() || readoutBtn.Pressed() {
				readoutBtn.Background(splitReadoutLiveHover).Border(1, splitReadoutLiveBorder)
			} else {
				readoutBtn.Background(splitReadoutLiveFill).Border(1, splitReadoutLiveBorder)
			}
		case populated > 0 && (readoutBtn.Hovered() || readoutBtn.Pressed()):
			readoutBtn.Background(tk.FillSecondary).Border(1, ui.RGBA(255, 255, 255, 0.14))
		default:
			readoutBtn.Background(tk.FillTertiary).Border(1, ui.RGBA(255, 255, 255, 0.08))
		}
		readoutBtn.Children(func() {
			ui.Icon(c, readoutIcon).FontSize(13).TextColor(readoutIconInk).Shrink(0)
			ui.Text(c, readoutText).FontSize(12).FontWeight(500).TextColor(readoutTextInk).
				SingleLine().MinWidth(0).Shrink(1)
		})
		if readoutBtn.Clicked() {
			s.toolbarFocus = splitFocusNone
			s.clearConfirmOpen = false
			a.handleSplitAudioReadoutClick()
		}

		muteLabel := tr("静音全部")
		muteIcon := lucide.Volume2()
		if s.globalMuted {
			muteLabel = tr("取消静音")
			muteIcon = lucide.VolumeX()
		}
		muteBtn := ui.ButtonBase(c.Key("sp-mute-all")).Row().Height(24).
			Radius(999).Gap(5).AlignItems(ui.Center).Shrink(0).KeepFocus().
			FocusBind(&s.toolbarFocus, splitFocusMute).
			Cursor(ui.CursorPointer).Label(muteLabel).Tooltip(muteLabel + " (M)")
		// Narrow windows collapse the mute pill to an icon-only button, the way 清空全部 already
		// collapses: the words live on in Label and Tooltip for assistive tech, while the row
		// keeps room for the title, the readout and the guarded clear control (BUG-066).
		if narrow {
			muteBtn.Size(26, 24)
		} else {
			muteBtn.Padding(0, 10)
		}
		muteIconInk := tk.TextSecondary
		muteTextInk := tk.Text
		if s.globalMuted {
			muteIconInk = splitMuteActiveIcon
			muteTextInk = ui.Hex("#FFFFFF")
			if muteBtn.Hovered() || muteBtn.Pressed() {
				muteBtn.Background(splitMuteActiveHover).Border(1, splitMuteActiveBorder)
			} else {
				muteBtn.Background(splitMuteActiveFill).Border(1, splitMuteActiveBorder)
			}
		} else {
			switch {
			case muteBtn.Pressed():
				muteBtn.Background(tk.Fill).Border(1, ui.RGBA(255, 255, 255, 0.14))
			case muteBtn.Hovered():
				muteBtn.Background(tk.FillSecondary).Border(1, ui.RGBA(255, 255, 255, 0.12))
			default:
				muteBtn.Background(tk.FillTertiary).Border(1, ui.RGBA(255, 255, 255, 0.08))
			}
		}
		muteBtn.Children(func() {
			ui.Icon(c, muteIcon).FontSize(13).TextColor(muteIconInk).Shrink(0)
			if !narrow {
				ui.Text(c, muteLabel).FontSize(12).FontWeight(500).TextColor(muteTextInk).SingleLine()
			}
		})
		if muteBtn.Clicked() {
			s.toolbarFocus = splitFocusNone
			s.clearConfirmOpen = false
			a.toggleSplitGlobalMute()
		}

		clearBtn = ui.ButtonBase(c.Key("sp-clear-all")).Row().Height(24).Radius(999).
			Gap(4).Center().Shrink(0).KeepFocus().
			FocusBind(&s.toolbarFocus, splitFocusClear).
			Label(tr("清空全部")).Tooltip(tr("清空全部")).Disabled(populated == 0)
		if narrow {
			clearBtn.Size(26, 24)
		} else {
			clearBtn.Padding(0, 8)
		}
		if populated > 0 {
			clearBtn.Cursor(ui.CursorPointer)
		}
		clearInk := tk.Text
		switch {
		case populated == 0:
			clearInk = tk.TextDisabled
			clearBtn.Background(ui.Transparent).Border(1, ui.Transparent)
		case s.clearConfirmOpen:
			clearInk = ui.Hex("#FFFFFF")
			clearBtn.Background(splitDangerPillFill).Border(1, splitDangerPillBorder)
		case clearBtn.Hovered() || clearBtn.Pressed():
			clearBtn.Background(tk.FillSecondary).Border(1, ui.Transparent)
		default:
			clearBtn.Background(ui.Transparent).Border(1, ui.Transparent)
		}
		clearBtn.Children(func() {
			ui.Icon(c, lucide.Trash2()).FontSize(13).TextColor(clearInk).Shrink(0)
			if !narrow {
				ui.Text(c, tr("清空全部")).FontSize(12).FontWeight(500).TextColor(clearInk).SingleLine()
			}
		})
		if clearBtn.Clicked() && populated > 0 {
			s.toolbarFocus = splitFocusNone
			s.presetMenuOpen = false
			s.clearConfirmOpen = !s.clearConfirmOpen
		}
	})
	if populated > 0 {
		ui.Popover(c.Key("sp-clear-popover"), clearBtn, &s.clearConfirmOpen, func() {
			ui.Column(c).Padding(10, 12).Gap(8).MinWidth(180).Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Icon(c, lucide.TriangleAlert()).FontSize(14).TextColor(splitGlassDangerInk).Shrink(0)
					ui.Text(c, tr("清空全部")).FontSize(12.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
				})
				ui.Row(c).FillWidth().Justify(ui.End).Gap(6).Children(func() {
					cancelBtn := action.Button(c.Key("sp-clear-cancel"), tr("取消"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).KeepFocus()
					if cancelBtn.Clicked() {
						s.toolbarFocus = splitFocusNone
						s.clearConfirmOpen = false
					}
					confirmBtn := ui.ButtonBase(c.Key("sp-clear-confirm")).Height(24).Padding(0, 10).
						Radius(tk.BorderRadiusSM).Center().Cursor(ui.CursorPointer).KeepFocus().Label(tr("清空"))
					if confirmBtn.Hovered() || confirmBtn.Pressed() {
						confirmBtn.Background(splitDangerPillHover).Border(1, splitDangerPillBorder)
					} else {
						confirmBtn.Background(splitDangerPillFill).Border(1, splitDangerPillBorder)
					}
					confirmBtn.Children(func() {
						ui.Text(c, tr("清空")).FontSize(12).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
					})
					if confirmBtn.Clicked() {
						s.toolbarFocus = splitFocusNone
						s.clearConfirmOpen = false
						a.clearSplitSlots()
					}
				})
			})
		})
	}
	a.renderSplitPresets(c, s, presetsBtn)
	layout.Divider(c, layout.DividerProps{})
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

// renderSplitSurface lays out the zoomed single tile or the active layout's grid.
func (a *app) renderSplitSurface(c *ui.Context, s *splitWindowState) {
	surface := ui.Column(c.Key("sp-surface")).FillWidth().Grow(1).Padding(8).Gap(6).
		Background(ui.Hex("#0B0C0E"))

	if s.zoomedSlot >= 0 {
		if s.zoomedSlot < splitLayoutSlotCount(s.layoutMode) && s.slots[s.zoomedSlot].channel != nil {
			surface.Children(func() {
				a.renderSplitSlotTile(c, s, s.zoomedSlot)
				// The bar floats over the zoomed tile, so it lives inside the
				// surface and its Absolute coordinates start below the toolbar.
				a.renderSplitZoomBar(c, s)
			})
			return
		}
		// The zoomed tile was cleared or the layout shrank under it.
		a.exitSplitZoom(s)
	}

	visible := splitLayoutSlotCount(s.layoutMode)
	if visible <= 0 {
		return
	}
	var dropFrom, dropTo int
	var dropped bool
	renderTile := func(idx int) {
		if from, ok := a.renderSplitSlotTile(c, s, idx); ok {
			dropFrom, dropTo, dropped = from, idx, true
		}
	}
	// Every layout mounts inside the one surface box: leaving the grids outside it
	// left sp-surface as an empty Grow(1) slab that took the top half of the
	// window and pushed the grid into the bottom half.
	surface.Children(func() {
		switch s.layoutMode {
		case splitLayoutMainSub:
			ui.Row(c.Key("sp-main-sub")).FillWidth().Grow(1).Gap(6).Children(func() {
				ui.Column(c).Grow(3).FillHeight().AlignItems(ui.Stretch).Children(func() {
					renderTile(0)
				})
				ui.Column(c).Grow(1).FillHeight().Gap(6).AlignItems(ui.Stretch).Children(func() {
					for i := 1; i < visible; i++ {
						renderTile(i)
					}
				})
			})
		case splitLayout2x1:
			renderSplitGrid(c, 2, 1, renderTile)
		case splitLayout3x2:
			renderSplitGrid(c, 3, 2, renderTile)
		case splitLayout3x3:
			renderSplitGrid(c, 3, 3, renderTile)
		default:
			renderSplitGrid(c, 2, 2, renderTile)
		}
	})
	// Swap only after every tile has mounted its original surface for this build.
	if dropped && a.swapSplitSlots(dropFrom, dropTo) {
		c.Invalidate()
	}
}

// renderSplitGrid lays out rows x cols tiles in reading order.
func renderSplitGrid(c *ui.Context, cols, rows int, renderTile func(int)) {
	ui.Column(c).FillWidth().Grow(1).Gap(6).Children(func() {
		for row := 0; row < rows; row++ {
			row := row
			ui.Row(c.Key("sp-grid-row-" + strconv.Itoa(row))).FillWidth().Grow(1).Gap(6).Children(func() {
				for col := 0; col < cols; col++ {
					renderTile(row*cols + col)
				}
			})
		}
	})
}

// renderSplitSlotTile renders one live view with its overlay title, audio-focus marker, and
// compact controls. The audio-focus slot carries a calm cinema-blue border; every tile keeps
// the same 2px frame so moving focus never resizes the picture.
func (a *app) renderSplitSlotTile(c *ui.Context, s *splitWindowState, idx int) (dropFrom int, dropped bool) {
	tr := i18n.Translator(a.settings.language)
	tk := lobeTokens(c)
	slot := &s.slots[idx]
	// VideoPlayer exposes terminal state on the UI thread without a separate
	// callback. Handle it on the frame that observes it. A tile paused for
	// system sleep is excluded: its relay connection dies with the network
	// while the machine is asleep, and that disconnect is not a playback
	// verdict — the wake handler reconnects it on a fresh attempt.
	if slot.startID != 0 && !slot.loading && slot.errMsg == "" && !slot.powerPaused &&
		slot.vp != nil && slot.relaySess != nil {
		if !a.handleSplitRelayTerminal(idx, slot, false) && slot.wakePosition > 0 {
			if slot.vp.Ready() {
				position := slot.wakePosition
				slot.wakePosition = 0
				slot.vp.Seek(position)
			} else {
				c.After(splitLivePollInterval)
			}
		}
	}
	id := strconv.Itoa(idx)

	borderWidth, borderColor := splitTileBorderForSlot(s, idx)

	tileTitle := fmt.Sprintf(tr("画面 %d"), idx+1)
	tile := ui.Box(c.Key("sp-tile-" + id)).Grow(1).FillHeight().Clip().
		Radius(tk.BorderRadiusLG).
		Background(ui.Hex("#0F1116")).Cursor(ui.CursorPointer).
		Label(tileTitle)
	tileHovered := tile.Hovered()
	tileFocused := tile.FocusWithin()

	// Drag-swap: every visible tile is a drop target (empty tiles included), and
	// only populated tiles are drag sources. The 4-DIP drag threshold keeps plain
	// clicks and double-clicks intact. A drop moves the live slot structs, so
	// startID, surface, relay session and snapshot all travel with the picture
	// and neither stream restarts.
	draggingOver := false
	if s.zoomedSlot < 0 {
		if slot.channel != nil {
			tile.Drag(splitSlotDragPayload{fromIdx: idx})
		}
		if payload, ok := ui.Drop[splitSlotDragPayload](tile); ok {
			dropFrom, dropped = payload.fromIdx, true
		}
		if payload, over := ui.DragOver[splitSlotDragPayload](tile); over && payload.fromIdx != idx {
			draggingOver = true
		}
	}
	if draggingOver {
		borderWidth, borderColor = 2, splitTileDropBorder
	} else if slot.channel == nil && tileHovered {
		borderColor = splitTileEmptyHoverBorder
	}
	tile.Border(borderWidth, borderColor)
	if tile.Clicked() {
		s.clearConfirmOpen = false
		if slot.channel != nil {
			a.focusSplitSlot(idx)
		} else {
			a.openSplitPicker(idx)
		}
	}
	if tile.DoubleClicked() && slot.channel != nil {
		a.toggleSplitZoom(idx)
	}
	tile.ContextMenu(func(m *ui.Menu) { a.buildSplitTileMenu(m, s, idx) })

	tile.Children(func() {
		if draggingOver {
			ui.Box(c).Absolute().Fill().Background(splitTileDropFill)
		}
		switch {
		case splitSlotEnded(slot):
			a.renderSplitSlotIdle(c, s, idx)
		case slot.vp != nil:
			a.renderSplitRelayVideo(c, tile, s.layoutMode, id, slot.vp)
		case slot.nativeSurf != nil && slot.errMsg == "":
			want := splitAspectIndex(a.settings.defaultAspect)
			if want != slot.aspectIdx {
				slot.nativeSurf.SetAspectMode(want)
				slot.aspectIdx = want
			}
			slot.nativeSurf.Render(c, "sp-native-"+id, want)
			// MyGo routes pointer events over a native view through later sibling hits.
			ui.Box(c).Absolute().Fill()
			if splitNativeBuffering(slot) {
				ui.Column(c).Absolute().Fill().Center().Children(func() {
					splitTileSpinner(c)
				})
			}
		case slot.loading:
			ui.Column(c).Fill().Center().Gap(8).Padding(6, 10, 42, 10).Children(func() {
				splitTileSpinner(c)
				ui.Text(c, tr("正在连接...")).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.72))
			})
		case slot.errMsg != "":
			a.renderSplitSlotError(c, s, idx)
		case slot.channel == nil:
			a.renderSplitSlotEmpty(c, idx, tileTitle, tr)
		default:
			a.renderSplitSlotIdle(c, s, idx)
		}
		if slot.channel != nil {
			a.renderSplitSlotOverlay(c, s, idx, tileHovered, tileFocused)
		}
	})
	return dropFrom, dropped
}

func (a *app) renderSplitRelayVideo(c *ui.Context, tile ui.Element, layoutMode, id string, vp *ui.VideoPlayer) {
	ratio := fixedPlayerAspectRatio(splitAspectIndex(a.settings.defaultAspect))
	if ratio == 0 {
		ui.Video(c.Key("sp-vid-"+id), vp).Fill().Fit(splitVideoFit(a.settings.defaultAspect))
		return
	}
	// Bounds are committed after layout. Request a second pass after a window
	// resize or layout change so the video fits the new tile.
	type tileLayout struct {
		width, height float32
		mode          string
	}
	prev := ui.Local(tile, "relay-layout", func() tileLayout { return tileLayout{} })
	w, h := c.Size()
	layout := tileLayout{w, h, layoutMode}
	if *prev != layout {
		*prev = layout
		c.After(0)
	}
	bounds := tile.LayoutBounds()
	w, h = fitPlayerAspect(max(0, bounds.W-4), max(0, bounds.H-4), ratio)
	ui.Box(c).Fill().Center().Children(func() {
		ui.Video(c.Key("sp-vid-"+id), vp).Size(w, h).Fit(ui.FillBox)
	})
}

// renderSplitSlotEmpty draws the dark placeholder and its choose-channel action.
func (a *app) renderSplitSlotEmpty(c *ui.Context, idx int, title string, tr func(string) string) {
	id := strconv.Itoa(idx)
	ui.Column(c).Fill().Center().Gap(6).Padding(8, 10, 12, 10).Children(func() {
		ui.Icon(c, lucide.Tv()).FontSize(22).TextColor(ui.RGBA(255, 255, 255, 0.32))
		ui.Text(c, title).
			FontSize(12.5).FontWeight(500).TextColor(ui.RGBA(255, 255, 255, 0.6)).SingleLine()
		choose := splitGlassButton(c, "sp-choose-"+id, tr("+ 选择频道"), true).KeepFocus()
		choose.Label(fmt.Sprintf(tr("画面 %d 选择频道"), idx+1))
		if choose.Clicked() {
			a.openSplitPicker(idx)
		}
	})
}

// renderSplitSlotError draws a startup failure with a retry action. Bottom padding clears the
// overlay action bar so "重试" stays 100% unobstructed even on short mainSub secondary tiles at
// MinHeight = 460px.
func (a *app) renderSplitSlotError(c *ui.Context, s *splitWindowState, idx int) {
	tr := i18n.Translator(a.settings.language)
	id := strconv.Itoa(idx)
	slot := &s.slots[idx]
	ui.Column(c).Fill().Center().Gap(4).Padding(6, 10, 42, 10).Children(func() {
		ui.Icon(c, lucide.TriangleAlert()).FontSize(16).TextColor(ui.RGBA(255, 120, 120, 0.85))
		ui.Text(c, formatPlayerErrorSummary(slot.errMsg, tr)).
			FontSize(11).TextColor(ui.RGBA(255, 190, 190, 0.9)).Center().
			MaxWidth(260).MaxLines(2)
		if splitGlassButton(c, "sp-retry-"+id, tr("重试"), false).KeepFocus().Clicked() {
			a.retrySplitSlotPlayback(idx)
		}
	})
}

// renderSplitSlotIdle draws a metadata-only card, as when a slot was seeded from the main
// player or a headless test attached a channel without a native player. Bottom padding clears
// the overlay bar so "播放" stays unobstructed even at MinHeight = 460px.
func (a *app) renderSplitSlotIdle(c *ui.Context, s *splitWindowState, idx int) {
	tr := i18n.Translator(a.settings.language)
	id := strconv.Itoa(idx)
	slot := &s.slots[idx]
	ui.Column(c).Fill().Center().Gap(4).Padding(6, 10, 42, 10).Children(func() {
		ui.Icon(c, lucide.SquarePlay()).FontSize(18).TextColor(ui.RGBA(255, 255, 255, 0.42))
		ui.Text(c, slot.title).FontSize(12.5).FontWeight(600).TextColor(ui.RGBA(255, 255, 255, 0.88)).SingleLine()
		label := tr("播放")
		if splitSlotEnded(slot) {
			label = tr("立即播放")
		}
		if splitGlassButton(c, "sp-play-"+id, label, true).KeepFocus().Clicked() {
			a.playSplitSlotFromTile(idx)
		}
	})
}

// renderSplitSlotOverlay draws the tile chrome: unhovered playing tiles collapse to a slim
// bottom-left badge (channel name + audible dot) so video subtitles stay unobstructed, while
// hovered, keyboard-focused, or non-playing tiles reveal the full action bar.
func (a *app) renderSplitSlotOverlay(c *ui.Context, s *splitWindowState, idx int, tileHovered, tileFocused bool) {
	tr := i18n.Translator(a.settings.language)
	id := strconv.Itoa(idx)
	slot := &s.slots[idx]
	audible := splitSlotAudible(s, idx)
	isPlaying := splitSlotActivelyPlaying(slot) && !slot.loading
	isIdle := splitSlotEnded(slot) || (slot.channel != nil && slot.vp == nil && slot.nativeSurf == nil && !slot.loading && slot.errMsg == "")

	winW, _ := c.Size()
	compact := splitSlotCompact(s.layoutMode, idx, winW)
	badgeOnly := isPlaying && !tileHovered && !tileFocused
	if badgeOnly {
		ui.Row(c.Key("sp-badge-"+id)).Absolute().Left(8).Right(8).Bottom(8).MaxWidth(220).
			Padding(3, 8).Gap(6).AlignItems(ui.Center).Radius(6).
			Background(splitBadgePillFill).Children(func() {
			if audible {
				ui.Box(c).Size(6, 6).Radius(3).Background(splitTileActiveBorder).Shrink(0).Label(tr("发声"))
			}
			ui.Text(c, slot.title).FontSize(11).FontWeight(500).
				TextColor(splitGlassInk).SingleLine().Shrink(1).MinWidth(0)
		})
		if !compact {
			return
		}
		// Keep the compact menu owner built to receive a native menu choice
		// even if the pointer has already left the tile.
	}

	swapTitle := fmt.Sprintf(tr("将画面 %d 换到主画面"), idx+1)
	singleTitle := fmt.Sprintf(tr("在单屏播放画面 %d"), idx+1)
	changeTitle := fmt.Sprintf(tr("更换画面 %d 的频道"), idx+1)
	zoomed := s.zoomedSlot == idx
	zoomTitle := tr("放大此画面 (Space)")
	zoomIcon := lucide.Expand()
	if zoomed {
		zoomTitle = tr("恢复分屏网格 (Esc)")
		zoomIcon = lucide.Minimize2()
	}

	ui.Row(c.Key("sp-bar-"+id)).Hidden(badgeOnly).Absolute().Left(0).Right(0).Bottom(0).FillWidth().
		Padding(5, 8).Gap(4).AlignItems(ui.Center).
		Background(splitGlassBarFill).Children(func() {
		if isIdle {
			// The idle card already renders slot.title centered above; skip repeating it here.
			ui.Box(c).Grow(1).MinWidth(0)
		} else {
			ui.Text(c, slot.title).FontSize(11.5).FontWeight(500).
				TextColor(ui.RGBA(255, 255, 255, 0.94)).Grow(1).MinWidth(0).SingleLine()
		}
		// Audio state is already conveyed by the highlighted speaker icon below,
		// the active tile border, and the top bar's 当前发声 readout.

		audioIcon := lucide.VolumeX()
		if audible {
			audioIcon = lucide.Volume2()
		}
		audioTitle := fmt.Sprintf(tr("画面 %d 音频"), idx+1)
		if splitGlassIcon(c, audioIcon, audioTitle, fmt.Sprintf("%s (%d)", audioTitle, idx+1), audible, false).KeepFocus().Clicked() {
			a.toggleSplitSlotAudio(idx)
		}

		if compact {
			moreTitle := fmt.Sprintf(tr("画面 %d 更多操作"), idx+1)
			more := splitGlassIcon(c, lucide.Ellipsis(), moreTitle, moreTitle, false, false).KeepFocus()
			more.Menu(func(m *ui.Menu) {
				if m.Item(zoomTitle).Chosen() {
					a.toggleSplitZoom(idx)
				}
				if idx > 0 && s.zoomedSlot < 0 {
					if m.Item(swapTitle).Chosen() {
						a.swapSplitSlotWithMain(idx)
					}
				}
				if m.Item(singleTitle).Chosen() {
					a.openSplitSlotInPlayer(idx)
				}
				if m.Item(changeTitle).Chosen() {
					a.openSplitPicker(idx)
				}
			})
		} else {
			if idx > 0 && s.zoomedSlot < 0 {
				if splitGlassIcon(c, lucide.ArrowLeftRight(), swapTitle, swapTitle, false, false).KeepFocus().Clicked() {
					a.swapSplitSlotWithMain(idx)
				}
			}
			if splitGlassIcon(c, zoomIcon, zoomTitle, zoomTitle, zoomed, false).KeepFocus().Clicked() {
				a.toggleSplitZoom(idx)
			}
			if splitGlassIcon(c, lucide.ExternalLink(), singleTitle, singleTitle, false, false).KeepFocus().Clicked() {
				a.openSplitSlotInPlayer(idx)
			}
			if splitGlassIcon(c, lucide.ListVideo(), changeTitle, changeTitle, false, false).KeepFocus().Clicked() {
				a.openSplitPicker(idx)
			}
		}

		closeTitle := i18n.Tf(a.settings.language, "关闭画面 %d", idx+1)
		if splitGlassIcon(c, lucide.X(), closeTitle, closeTitle, false, true).KeepFocus().Clicked() {
			a.closeSplitSlot(idx)
		}
	})
}

// buildSplitTileMenu fills a tile's right-click menu with its slot's actions. Items the slot
// cannot take, as Retry without a failure, are left out rather than shown disabled.
func (a *app) buildSplitTileMenu(m *ui.Menu, s *splitWindowState, idx int) {
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	slot := &s.slots[idx]
	if slot.channel != nil {
		if m.Item(tr("聚焦音频")).Chosen() {
			a.focusSplitSlot(idx)
		}
		if s.zoomedSlot == idx {
			if m.Item(tr("恢复分屏网格 (Esc)")).Chosen() {
				a.exitSplitZoom(s)
			}
		} else if m.Item(tr("放大此画面 (Space)")).Chosen() {
			a.toggleSplitZoom(idx)
		}
		if idx > 0 && s.zoomedSlot < 0 {
			if m.Item(tr("与主画面交换")).Chosen() {
				a.swapSplitSlotWithMain(idx)
			}
		}
		if m.Item(tr("在单屏播放")).Chosen() {
			a.openSplitSlotInPlayer(idx)
		}
	}
	if m.Item(tr("更换频道")).Chosen() {
		a.openSplitPicker(idx)
	}
	if slot.errMsg != "" {
		if m.Item(tr("重试")).Chosen() {
			a.retrySplitSlotPlayback(idx)
		}
	}
	if slot.channel != nil {
		m.Separator()
		if m.Item(tr("关闭画面")).Chosen() {
			a.closeSplitSlot(idx)
		}
	}
}

// renderSplitPicker renders the channel picker modal for pickerSlot with a virtualized list.
// Arrow keys move pickerSelected without committing; only explicit pointer clicks or Enter
// (Submitted) assign the channel. A scoped ui.Themed suppresses MyGo's default #EEEEEE row fill
// so rows render with an opaque dark-cinema highlight.
func (a *app) renderSplitPicker(c *ui.Context, s *splitWindowState) {
	if s.pickerSlot < 0 {
		return
	}
	tr := i18n.Translator(a.settings.language)
	tk := lobeTokens(c)

	open := true
	lobeModalKeyed(c, "sp-picker-modal", &open, func() {
		ui.Column(c).Width(520).MaxWidth(560).Gap(10).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("选择分屏频道")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
				ui.Text(c, fmt.Sprintf(tr("画面 %d"), s.pickerSlot+1)).
					FontSize(12).TextColor(tk.TextDescription).SingleLine()
				if action.Button(c.Key("sp-picker-close"), tr("关闭"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).Clicked() {
					a.closeSplitPicker()
				}
			})

			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				prevQuery := s.pickerQuery
				var searchInput ui.Element
				ui.Column(c).Grow(1).MinWidth(0).Children(func() {
					searchInput = field.SearchBar(c.Key("sp-picker-search"), &s.pickerQuery, field.SearchBarProps{
						Placeholder: tr("搜索频道"),
						Variant:     field.InputOutlined,
						Size:        theme.Middle,
						OnSearch: func(string) {
							a.commitSplitPickerSelection(s)
						},
					}).Label(tr("搜索频道")).Bind(&s.pickerSearchHandle)
				})
				if s.pickerQuery != prevQuery {
					s.pickerSelected = -1
					s.pickerScrollReset = true
				}
				if s.pickerFocusSearch {
					s.pickerFocusSearch = false
					searchInput.Focus()
				}
				searchInput.OnShortcut(0, ui.KeyDown, func() {
					list := a.filteredSplitPickerEntries(s)
					if len(list) == 0 {
						return
					}
					if s.pickerSelected < 0 || s.pickerSelected >= len(list) {
						s.pickerSelected = 0
					} else if s.pickerSelected < len(list)-1 {
						s.pickerSelected++
					}
					s.pickerFocusList = true
				})
				searchInput.OnShortcut(0, ui.KeyUp, func() {
					list := a.filteredSplitPickerEntries(s)
					if len(list) == 0 {
						return
					}
					if s.pickerSelected <= 0 || s.pickerSelected >= len(list) {
						s.pickerSelected = len(list) - 1
					} else {
						s.pickerSelected--
					}
					s.pickerFocusList = true
				})

				prevSource := s.pickerSource
				action.Segmented(c.Key("sp-picker-source"), &s.pickerSource, []string{tr("当前配置"), tr("收藏")}, action.SegmentedProps{
					Variant: action.SegmentedFilled,
					Size:    theme.Small,
				}).Label(tr("当前配置")).Shrink(0)
				if s.pickerSource != prevSource {
					s.pickerSelected = -1
					s.pickerFilterValid = false
					s.pickerScrollReset = true
				}
			})

			entries := a.filteredSplitPickerEntries(s)
			ui.Column(c.Key("sp-picker-list-box")).FillWidth().Height(240).Children(func() {
				if len(entries) == 0 {
					ui.Column(c).Fill().Center().Children(func() {
						ui.Text(c, tr("暂无频道")).FontSize(12).TextColor(tk.TextDescription)
					})
					return
				}
				origTheme := c.Theme()
				listTheme := *origTheme
				listTheme.Accent = ui.Transparent
				// Non-zero RGB with alpha 0 prevents MyGo's inactiveAccent() from falling back
				// to an opaque gray fill when the window is unfocused.
				listTheme.InactiveAccent = ui.Color{R: 1, A: 0}
				listTheme.SurfaceHover = ui.Transparent
				listTheme.SurfacePressed = ui.Transparent
				listTheme.AccentText = origTheme.Text
				ui.Themed(c.Key("sp-picker-list-theme"), &listTheme).Background(ui.Transparent).Fill().Children(func() {
					ls := ui.Local(c.Root(), "sp-picker-list-state", func() ui.ListState { return ui.ListState{} })
					if s.pickerScrollReset {
						ls.ScrollTo(0, ui.Start)
						s.pickerScrollReset = false
					}
					ls.Selected = &s.pickerSelected
					if s.pickerFocusList {
						ls.Choose(s.pickerSelected)
						ls.ScrollIntoView(s.pickerSelected)
					}
					lv := ui.List(c.Key("sp-picker-list"), ls, len(entries))
					lv.Bind(&s.pickerListHandle)
					lv.ItemKey(func(i int) any { return entries[i].listKey() })
					clickedIdx := -1
					lv.Rows(func(row ui.ListRow) {
						if a.renderSplitPickerRow(c, origTheme, entries[row.Index], row, row.Index == s.pickerSelected) {
							clickedIdx = row.Index
						}
					})
					lv.Fill()
					if s.pickerFocusList {
						s.pickerFocusList = false
						lv.Focus()
					}
					if clickedIdx >= 0 && clickedIdx < len(entries) {
						entry := entries[clickedIdx]
						a.assignSplitSlotChannel(s.pickerSlot, entry.configID, entry.channel)
					} else if lv.Submitted() && s.pickerSelected >= 0 && s.pickerSelected < len(entries) {
						entry := entries[s.pickerSelected]
						a.assignSplitSlotChannel(s.pickerSlot, entry.configID, entry.channel)
					}
				})
			})

			ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
				if action.Button(c.Key("sp-picker-cancel"), tr("取消"), action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Clicked() {
					a.closeSplitPicker()
				}
			})
		})
	})
	if !open {
		a.closeSplitPicker()
	}
}

// commitSplitPickerSelection assigns the currently highlighted picker row if valid.
func (a *app) commitSplitPickerSelection(s *splitWindowState) {
	if s == nil || s.pickerSlot < 0 {
		return
	}
	entries := a.filteredSplitPickerEntries(s)
	if s.pickerSelected < 0 || s.pickerSelected >= len(entries) {
		return
	}
	entry := entries[s.pickerSelected]
	a.assignSplitSlotChannel(s.pickerSlot, entry.configID, entry.channel)
}

// renderSplitPickerRow renders one channel row with a calm opaque dark-cinema highlight and
// reports whether it received an explicit primary pointer click.
func (a *app) renderSplitPickerRow(c *ui.Context, origTheme *ui.Theme, entry splitPickerEntry, row ui.ListRow, selected bool) bool {
	used := a.splitChannelSlotIndex(entry.channel)
	clicked := false
	ui.Themed(c.Key("sp-picker-row-theme-"+strconv.Itoa(row.Index)), origTheme).Background(ui.Transparent).FillWidth().Children(func() {
		tk := lobeTokens(c)
		isSelected := selected || row.Selected()
		cell := ui.Box(c.Key("sp-picker-row-"+strconv.Itoa(row.Index))).FillWidth().Row().
			Padding(7, 10).Gap(10).AlignItems(ui.Center).Radius(tk.BorderRadius).
			Cursor(ui.CursorPointer).Label(entry.channel.Name())
		titleInk := tk.Text
		groupInk := tk.TextDescription
		iconInk := tk.TextTertiary
		switch {
		case isSelected:
			cell.Background(splitPickerSelectedFill).Border(1, splitPickerSelectedBorder)
			titleInk = ui.Hex("#FFFFFF")
			groupInk = ui.RGBA(255, 255, 255, 0.78)
			iconInk = splitGlassActiveInk
		case row.Pressed():
			cell.Background(splitPickerSelectedFill).Border(1, splitPickerHoverBorder)
			titleInk = ui.Hex("#FFFFFF")
		case row.Hovered():
			cell.Background(splitPickerHoverFill).Border(1, splitPickerHoverBorder)
			titleInk = ui.Hex("#FFFFFF")
		default:
			cell.Border(1, ui.Transparent)
		}
		if cell.RowClicked() {
			clicked = true
		}
		cell.Children(func() {
			ui.Icon(c, lucide.Tv()).FontSize(14).TextColor(iconInk).Shrink(0)
			ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
				ui.Text(c, entry.channel.Name()).FontSize(12.5).FontWeight(500).TextColor(titleInk).SingleLine()
				if group := strings.TrimSpace(entry.channel.Group()); group != "" {
					ui.Text(c, group).FontSize(10.5).TextColor(groupInk).SingleLine()
				}
			})
			if used >= 0 {
				lobeTag(c, i18n.T(a.settings.language, "使用中"), display.TagGray, display.TagOutlined)
			}
		})
	})
	return clicked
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

// openSplitPicker opens the picker modal for slot idx and queues search auto-focus.
func (a *app) openSplitPicker(idx int) {
	s := a.splitState()
	if idx < 0 || idx >= splitLayoutSlotCount(s.layoutMode) {
		return
	}
	s.clearConfirmOpen = false
	s.presetMenuOpen = false
	s.pickerSlot = idx
	s.pickerQuery = ""
	s.pickerSelected = -1
	s.pickerSource = 0
	if len(a.favorites) > 0 && len(a.filteredSplitPickerEntries(s)) == 0 {
		s.pickerSource = 1
	}
	s.pickerFocusSearch = true
	s.pickerFocusList = false
	s.pickerScrollReset = true
	s.pickerFilterValid = false
}

// closeSplitPicker closes the picker modal and clears its query.
func (a *app) closeSplitPicker() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
	s.pickerFocusSearch = false
	s.pickerFocusList = false
}

// splitPickerSource identifies the selected tab and its current generation.
func (a *app) splitPickerSource(source int) splitPickerSourceKey {
	if source == 1 {
		return splitPickerSourceKey{source: source, favRev: a.favoritesRev, count: len(a.favorites)}
	}
	if cfg := a.activeConfig(); cfg != nil {
		return splitPickerSourceKey{
			source: source, config: cfg, rev: cfg.Rev, memRev: a.configRevs[cfg.ID],
			count: len(cfg.Channels),
		}
	}
	return splitPickerSourceKey{source: source}
}

func (a *app) collectSplitPickerEntries(key splitPickerSourceKey) []splitPickerEntry {
	out := make([]splitPickerEntry, 0, key.count)
	if cfg := key.config; cfg != nil {
		banned := groupSet(cfg.BanCategoryList)
		for i, ch := range cfg.Channels {
			if !banned[ch.Group()] {
				out = append(out, splitPickerEntry{configID: cfg.ID, channel: ch, ordinal: i})
			}
		}
	} else if key.source == 1 {
		for i, fav := range a.favorites {
			out = append(out, splitPickerEntry{channel: fav.Channel, ordinal: i})
		}
	}
	return out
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

	query := normalizedChannelQuery(s.pickerQuery)
	if query == "" {
		s.pickerFiltered = s.pickerAll
	} else {
		if s.pickerSearchText == nil {
			s.pickerSearchText = make([]splitPickerSearchText, len(s.pickerAll))
			for i, entry := range s.pickerAll {
				s.pickerSearchText[i] = splitPickerSearchText{
					pagesLoweredChannel: newPagesLoweredChannel(entry.channel),
					tvg:                 strings.ToLower(entry.channel.TvgName()),
				}
			}
		}
		filtered := make([]splitPickerEntry, 0, min(len(s.pickerAll), 128))
		for i, text := range s.pickerSearchText {
			if text.matches(query) || strings.Contains(text.tvg, query) {
				filtered = append(filtered, s.pickerAll[i])
			}
		}
		s.pickerFiltered = filtered
	}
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
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
	a.startDetachedSplitSlotPlayback(s, idx)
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
	if _, refused := a.splitSlotLocalOriginGate(cfg, ch, slot.configID, rawURL, slot.isTrustedLocalRoute()); refused {
		a.refuseSplitLocalOrigin(s, idx)
		return ""
	}
	switch {
	case strings.TrimSpace(ch[model.KeyStalkerCmd]) != "":
		return tr("分屏暂不支持动态解析频道")
	case rawURL == "":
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
		a.dispatchTo(winScopeSplit, func() {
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
	if (goos == "windows" || goos == "linux") && a.ownsLocalRelayURL(opts.URL) {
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
	ownedRelay := a.ownsLocalRelayURL(rawURL)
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
	ownedRelay := a.ownsLocalRelayURL(rawURL)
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
	ownedRelay := a.ownsLocalRelayURL(rawURL)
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
		a.dispatchTo(winScopeSplit, func() {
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
				client: http.DefaultClient, url: openCfg.PlayURL, mediaURL: rawURL,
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
					a.dispatchTo(winScopeSplit, func() {
						a.finishSplitPreOpenProbe(startID, winGen, rawURL, opts, surf, sess, result)
					})
				}()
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
		ownedRelay := sess != nil || a.ownsLocalRelayURL(openCfg.PlayURL)
		if sess != nil {
			client = http.DefaultClient
		}
		slot.nativeHLSProbe = &nativeHLSProbe{client: client, url: openCfg.PlayURL, mediaURL: rawURL, ua: openCfg.UserAgent, headers: openCfg.Headers, preferredDPI: opts.PreferredDPI, ownedRelay: ownedRelay}
	}
	slot.nativeUnsub = a.subscribeSplitNativeSlot(slot.startID, s.windowGen, surf)
	a.syncDesktopDisplayAwake()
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
		a.dispatchTo(winScopeSplit, func() {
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
				a.dispatchTo(winScopeSplit, func() { a.finishSplitNativeHLSProbeWithRejection(startID, winGen, result, rejected) })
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

func (a *app) finishSplitNativeHLSProbe(startID, winGen uint64, result nativeHLSProbeResult) {
	a.finishSplitNativeHLSProbeWithRejection(startID, winGen, result, false)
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
		if strings.EqualFold(strings.TrimSpace(surf.BackendKind()), backendKindAppleplayer) {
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

func (a *app) splitSlotStreamOptionsForRoute(cfg *model.Config, ch model.Channel, rawURL string, slot *splitSlot) (player.StreamOptions, error) {
	playURL, fusionAudioURL, fusion := fusionCastStreamURLs(ch)
	if !fusion || playURL == "" {
		playURL = normalizePlaybackRawURL(rawURL)
	}
	cfgID := ""
	if cfg != nil {
		cfgID = cfg.ID
	}
	if slot != nil {
		cfgID = slot.configID
	}
	allowLocal, refused := a.splitSlotLocalOriginGate(cfg, ch, cfgID, playURL, slot.isTrustedLocalRoute())
	if refused {
		return player.StreamOptions{}, errSplitLocalOrigin
	}
	splitHeaderTarget := ch.URL()
	if strings.TrimSpace(ch[model.KeyStalkerCmd]) == "" && strings.TrimSpace(playURL) != "" {
		splitHeaderTarget = playURL
	}
	ua, ref, hdrs := a.resolveChannelHeadersForTarget(cfg, ch, splitHeaderTarget)
	// resolveChannelHeadersForTarget scopes against splitHeaderTarget, and
	// scopePlaybackHeadersForTarget ensures a cross-origin Xtream target never
	// receives portal credentials or the portal Referer.
	ref, hdrs = a.scopePlaybackHeadersForTarget(cfg, ch, playURL, ref, hdrs)
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	if proxyErr != nil {
		return player.StreamOptions{}, proxyErr
	}
	client, clientErr := a.httpClientForChannel(cfg, ch)
	if clientErr != nil {
		return player.StreamOptions{}, clientErr
	}
	if jar := slot.browserHandoffCookieJarFor(ch); jar != nil {
		client = browserHandoffCookieTransportWithJar(client, jar, playURL)
	}
	proxyURL, disableSystemProxy := browserHandoffRelayProxyOptions(client, proxyURL, a.disableSystemProxyForChannel(cfg, ch))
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
func splitAnySlotClaimPending(s *splitWindowState) bool {
	if s == nil {
		return false
	}
	for i := range s.slots {
		if s.slots[i].channel != nil && s.slots[i].claimAudioOnStart {
			return true
		}
	}
	return false
}

func splitAnySlotLoading(s *splitWindowState) bool {
	if s == nil {
		return false
	}
	for i := range s.slots {
		if s.slots[i].channel != nil && s.slots[i].loading {
			return true
		}
	}
	return false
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
	if s == nil {
		return false
	}
	for i := range s.slots {
		if s.slots[i].channel != nil && (s.slots[i].vp != nil || s.slots[i].nativeSurf != nil) {
			return true
		}
	}
	return false
}

// splitAnySlotPlayingOrLoading reports whether any tile is currently playing or
// starting playback. Finished finite tiles keep their player surface attached
// for Replay, so audio ownership over the main player checks this rather than
// splitAnySlotAttached.
func splitAnySlotPlayingOrLoading(s *splitWindowState) bool {
	if s == nil {
		return false
	}
	for i := range s.slots {
		slot := &s.slots[i]
		if slot.channel != nil && (slot.loading || splitSlotActivelyPlaying(slot)) {
			return true
		}
	}
	return false
}

func splitAnySlotPowerPaused(s *splitWindowState) bool {
	if s == nil {
		return false
	}
	for i := range s.slots {
		if s.slots[i].channel != nil && s.slots[i].powerPaused {
			return true
		}
	}
	return false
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
	if !ok {
		return false
	}
	for i := range s.slots {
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
		return
	}
	a.applySplitAudioFocus()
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
}

// reconcileSplitAudioOwner prefers a playing or loading tile after an audio
// owner disappears. Idle and failed tiles only retain the visual selection.
func (a *app) reconcileSplitAudioOwner(s *splitWindowState) {
	isLive := func(i int) bool {
		slot := &s.slots[i]
		return slot.channel != nil && (slot.loading || splitSlotActivelyPlaying(slot))
	}
	if s.activeSlot < 0 || s.activeSlot >= len(s.slots) || !isLive(s.activeSlot) {
		next := -1
		for i := range s.slots {
			if isLive(i) {
				next = i
				break
			}
			if next < 0 && s.slots[i].channel != nil {
				next = i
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
	s.pickerFocusSearch = false
	s.pickerFocusList = false
	s.clearConfirmOpen = false
	// No tile is left to own the sound: give it back to the single player.
	a.restoreMainPlayerAudioAfterSplit(s)
	a.syncDesktopDisplayAwake()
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
		return true
	}
	var surfaces []nativePlayerSurface
	for i := newCount; i < maxSplitSlots; i++ {
		slot := &s.slots[i]
		slot.startID = 0
		if surf := detachSplitSlotNativeSurface(slot); surf != nil {
			surfaces = append(surfaces, surf)
		}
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
		return
	}
	a.noteLaunchIntent()
	a.playerExtra().externalHandoffSeq++
	a.openPlayerChannelBuiltin(slot.configID, *slot.channel, playlist, playlistCfgIDs, playIdx, true, nil, trustedLocal, initial, playlistTrustedLocal...)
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
}

// splitWindowOpen reports whether a split-window runtime currently exists for this app.
func (a *app) splitWindowOpen() bool {
	_, ok := a.lookupSplitState()
	return ok
}
