package main

import (
	"context"
	"errors"
	"fmt"
	"io"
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

	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/player"
)

// maxSplitSlots bounds the independent live views the split window may hold.
const maxSplitSlots = 4

// splitLayoutGrid / splitLayoutMainSub name APTV Ch. 14.1's SplitLayoutMode values. APTV declares
// mainSub first and grid second; splitLayoutModes keeps that order for the toolbar segment.
const (
	splitLayoutGrid    = "grid"
	splitLayoutMainSub = "mainSub"
)

// splitCompactOverlayWidth is the window width below which the mainSub layout's secondary tiles
// collapse swap, single and change into one overflow menu, so a narrow tile's title keeps room.
const splitCompactOverlayWidth = 1040

// The video tiles and their control bars stay dark in every app theme, so their controls use a
// fixed light-on-dark treatment rather than the theme's tokens: the Light theme's glyph color
// would be dark-on-dark over the picture.
var (
	splitGlassInk        = ui.RGBA(255, 255, 255, 0.94)
	splitGlassDangerInk  = ui.RGBA(255, 186, 186, 0.95)
	splitGlassHoverFill  = ui.RGBA(255, 255, 255, 0.16)
	splitGlassActiveFill = aptvCoral.Alpha(0.24)
	splitGlassBarFill    = ui.RGBA(10, 12, 16, 0.82)

	// The tile call-to-action pills use the same fixed dark-glass palette as the
	// overlays: a theme button over the black tile is a white box in Light mode
	// and an almost invisible dark pill in Dark mode.
	splitGlassFill           = ui.RGBA(255, 255, 255, 0.14)
	splitGlassFillHover      = ui.RGBA(255, 255, 255, 0.22)
	splitGlassBorder         = ui.RGBA(255, 255, 255, 0.16)
	splitGlassPrimaryFill    = ui.Hex("#D11F46")
	splitGlassPrimaryHover   = ui.Hex("#E02350")
	splitGlassPrimaryPressed = ui.Hex("#B81A3C")
	splitGlassLoadingInk     = ui.RGBA(255, 255, 255, 0.85)
	// splitTileIdleBorder frames a tile that does not hold the audio focus. Both
	// focus states keep a 2px frame: the width never changes, so moving focus
	// cannot shrink the picture or resize the macOS NSView hosting it.
	splitTileIdleBorder = ui.RGBA(255, 255, 255, 0.10)
)

// splitOverlayIconInk reports the glyph color an overlay control draws in its state: white by
// default, the accent for the audio-focus control, and a soft red for the close control.
func splitOverlayIconInk(active, danger bool) ui.Color {
	switch {
	case danger:
		return splitGlassDangerInk
	case active:
		return aptvCoral
	}
	return splitGlassInk
}

// splitVideoFit maps the default aspect preference onto the native video fit: "铺满" crops the
// stream to cover the tile, every other preference letterboxes it so a non-16:9 picture is never
// stretched.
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
// The active color is the window's fixed coral rather than the theme's primary:
// in Light mode the theme primary is a near-black gray that disappears on the
// black tile, while the coral keeps APTV's non-text contrast in both themes.
func splitTileBorder(active bool) (float32, ui.Color) {
	if active {
		return 2, aptvCoral
	}
	return 2, splitTileIdleBorder
}

// splitGlassButton draws one tile call to action as a dark-glass pill in the
// tiles' fixed light-on-dark palette. primary paints the coral call to action
// with white text.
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

// splitSlot is one live view of the split window. channel is nil while the slot is empty.
type splitSlot struct {
	channel   *model.Channel
	configID  string
	title     string
	streamURL string
	vp        *ui.VideoPlayer
	relaySess *player.Session
	// nativeSurf is the in-process playback engine (appleplayer on macOS, libmpv on
	// Linux/Windows) rendering this tile directly, instead of the relay-backed vp.
	// Exactly one of vp and nativeSurf is set while the tile plays.
	nativeSurf nativePlayerSurface
	// nativeUnsub releases nativeSurf's OnUpdate subscription. Closing it before the
	// surface keeps a late snapshot from reaching a tile that no longer owns it.
	nativeUnsub io.Closer
	// nativeSnap is the latest telemetry the native engine pushed. It is written on
	// the UI thread only, through the coalesced dispatch of subscribeSplitNativeSlot.
	nativeSnap player.BackendSnapshot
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

// splitPickerEntry is one selectable channel in the picker modal.
type splitPickerEntry struct {
	configID string
	channel  model.Channel
	ordinal  int // keeps list keys unique even when channel keys repeat
}

func (e splitPickerEntry) listKey() string {
	key := strings.TrimSpace(e.channel.Key())
	if key == "" {
		key = e.channel.Name()
	}
	return fmt.Sprintf("%s|%s|%d", e.configID, key, e.ordinal)
}

// splitWindowState is the per-app runtime of the multi-view split window. Slots are touched on
// the UI thread only; the state itself is reached through splitStates so window close/open races
// across goroutines never see a torn map.
type splitWindowState struct {
	layoutMode             string // splitLayoutGrid / splitLayoutMainSub
	activeSlot             int    // the only slot whose audio is unmuted (unless globalMuted)
	globalMuted            bool
	mutedMainPlayerBySplit bool // true when split muted the single player so close/handoff restores it
	slots                  [maxSplitSlots]splitSlot
	// windowGen identifies this window lifetime. It is allocated from a process-wide counter
	// so a runtime recreated after closeSplitRuntime can never match an older window's
	// generation, even though a fresh state starts with no slots.
	windowGen uint64

	pickerSlot     int // -1 while the picker is closed
	pickerQuery    string
	pickerSelected int // selected row in the picker list, -1 for none
	seeded         bool

	// Cached picker source & filter so a 10,000-channel config is not rescanned every frame.
	// pickerFilterValid is cleared whenever pickerAll is refreshed: the filter key alone cannot
	// detect a source change when the query is still "", so the filtered slice must rebuild.
	pickerAll         []splitPickerEntry
	pickerFiltered    []splitPickerEntry
	pickerFilterValid bool
	pickerSourceKey   string
	pickerFilterKey   string
}

// splitStates keys split-window runtime by app, avoiding an app struct field owned by main.go.
var splitStates sync.Map

// splitState returns this app's split-window state, creating it on first use.
func (a *app) splitState() *splitWindowState {
	if v, ok := splitStates.Load(a); ok {
		return v.(*splitWindowState)
	}
	mode := a.settings.splitLayoutMode
	if mode != splitLayoutGrid && mode != splitLayoutMainSub {
		mode = splitLayoutGrid
	}
	s := &splitWindowState{
		layoutMode:     mode,
		activeSlot:     0,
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
	_ = applyAPTVTheme(c, false, a.settings.appearance)
	tk := lobeTokens(c)
	c.Root().Background(tk.BgLayout)

	s := a.splitState()
	if !s.seeded {
		a.seedSplitSlotFromCurrentPlayer()
	}
	a.reapSplitSlotRuntimeFailures(s)
	a.bindSplitWindowShortcuts(c, s)

	ui.Column(c.Key("sp-root")).Fill().Children(func() {
		a.renderSplitToolbar(c, s)
		a.renderSplitSurface(c, s)
	})
	a.renderSplitPicker(c, s)
	a.flushToasts(c)
}

// bindSplitWindowShortcuts wires Esc, 1-4 audio focus, M global mute, L layout toggle, and Enter
// single-player in the window scope. Escape is a window shortcut rather than a focused-element
// poll so a focused tile button, the picker's search field, or a just-closed overlay never
// swallows it. L and Enter stand down while the picker is open, where Enter belongs to its list.
func (a *app) bindSplitWindowShortcuts(c *ui.Context, s *splitWindowState) {
	c.OnShortcut(0, ui.KeyEscape, func() {
		if s.pickerSlot >= 0 {
			a.closeSplitPicker()
			return
		}
		a.closeSplitWindow()
	})
	for i := 0; i < maxSplitSlots; i++ {
		slot := i
		c.OnShortcut(0, splitDigitKeys[slot], func() {
			// The open picker owns the keyboard: number keys type into its
			// search field instead of moving the background audio focus.
			if c.FocusTakesText() || s.pickerSlot >= 0 {
				return
			}
			a.focusSplitSlot(slot)
		})
	}
	c.OnShortcut(0, ui.KeyM, func() {
		if c.FocusTakesText() || s.pickerSlot >= 0 {
			return
		}
		a.toggleSplitGlobalMute()
	})
	c.OnShortcut(0, ui.KeyL, func() {
		if c.FocusTakesText() || s.pickerSlot >= 0 {
			return
		}
		a.toggleSplitLayoutMode()
	})
	c.OnShortcut(0, ui.KeyEnter, func() {
		if c.FocusTakesText() || s.pickerSlot >= 0 {
			return
		}
		a.openSplitSlotInPlayer(s.activeSlot)
	})
}

// toggleSplitLayoutMode flips between the 2x2 grid and the 1+3 primary/secondary layout.
func (a *app) toggleSplitLayoutMode() {
	s := a.splitState()
	if s.layoutMode == splitLayoutMainSub {
		a.setSplitLayoutMode(splitLayoutGrid)
		return
	}
	a.setSplitLayoutMode(splitLayoutMainSub)
}

// splitDigitKeys maps slot 0..3 to the 1..4 keys.
var splitDigitKeys = [maxSplitSlots]ui.Key{ui.Key1, ui.Key2, ui.Key3, ui.Key4}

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
	v, ok := splitStates.LoadAndDelete(a)
	if !ok {
		return
	}
	s := v.(*splitWindowState)
	s.windowGen = nextSplitWindowGen()
	for i := range s.slots {
		s.slots[i].startID = 0
		releaseSplitSlotNativeSurface(&s.slots[i])
		if s.slots[i].vp != nil {
			s.slots[i].vp.Close()
			s.slots[i].vp = nil
		}
		if s.slots[i].relaySess != nil {
			splitStopSessionFn(s.slots[i].relaySess)
			s.slots[i].relaySess = nil
		}
		if s.slots[i].cancel != nil {
			s.slots[i].cancel()
			s.slots[i].cancel = nil
		}
		s.slots[i].channel = nil
		s.slots[i].loading = false
		s.slots[i].errMsg = ""
	}
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
	s.pickerAll = nil
	s.pickerFiltered = nil
	s.pickerFilterValid = false
	s.pickerSourceKey = ""
	s.pickerFilterKey = ""
	if s.mutedMainPlayerBySplit {
		s.mutedMainPlayerBySplit = false
		if a.player.muted {
			a.player.muted = false
			a.applyPlayerAudio(false, true)
		}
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
	cloned := ch.Clone()
	streamURL := strings.TrimSpace(cloned.URL())
	if streamURL == "" {
		streamURL = strings.TrimSpace(a.activePlayerURL())
	}
	s.slots[0].channel = &cloned
	s.slots[0].configID = a.player.configID
	s.slots[0].title = splitChannelTitle(a.settings.language, cloned)
	s.slots[0].streamURL = streamURL
	s.slots[0].triedAltEngine = false
	s.slots[0].nativeFallbackToRelay = false
	s.activeSlot = 0
}

// renderSplitToolbar renders the layout switcher, mute-all, clear-all, and audio-focus readout.
func (a *app) renderSplitToolbar(c *ui.Context, s *splitWindowState) {
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	tk := lobeTokens(c)

	ui.Row(c.Key("sp-toolbar")).FillWidth().Shrink(0).Wrap().Padding(8, 12).Gap(8).
		AlignItems(ui.Center).Background(tk.BgElevated).Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
			ui.Icon(c, lucide.Grid2X2()).FontSize(16).TextColor(tk.TextHeading)
			ui.Text(c, tr("多画面分屏")).FontSize(14.5).FontWeight(600).TextColor(tk.TextHeading).SingleLine()
		})

		layoutIdx := splitLayoutModeIndex(s.layoutMode)
		layoutSeg := action.Segmented(c.Key("sp-layout-seg"), &layoutIdx, []string{tr(splitLayoutLabels[0]), tr(splitLayoutLabels[1])}, action.SegmentedProps{
			Variant: action.SegmentedFilled,
			Size:    theme.Small,
		}).Label(tr("分屏布局"))
		layoutSeg.Tooltip(tr("分屏布局") + " (L)")
		if layoutIdx != splitLayoutModeIndex(s.layoutMode) {
			a.setSplitLayoutMode(splitLayoutModes[layoutIdx])
		}

		ui.Box(c).Grow(1)

		muteVariant := action.Default
		if s.globalMuted {
			muteVariant = action.Primary
		}
		muteBtn := action.Button(c.Key("sp-mute-all"), tr("静音全部"), action.ButtonProps{
			Variant: muteVariant,
			Size:    theme.Small,
		})
		muteBtn.Tooltip(tr("静音全部") + " (M)")
		if muteBtn.Clicked() {
			a.toggleSplitGlobalMute()
		}
		if action.Button(c.Key("sp-clear-all"), tr("清空全部"), action.ButtonProps{
			Variant: action.Text,
			Size:    theme.Small,
		}).Clicked() {
			a.clearSplitSlots()
		}
		readoutText := i18n.T(a.settings.language, "当前发声：无")
		if splitSlotAudible(s, s.activeSlot) {
			readoutText = i18n.Tf(a.settings.language, "当前发声：画面 %d", s.activeSlot+1)
		}
		readout := ui.Text(c, readoutText).
			FontSize(12).TextColor(tk.TextDescription).SingleLine().Shrink(0)
		readout.Tooltip(tr("发声") + " (1–4)")
	})
	layout.Divider(c, layout.DividerProps{})
}

// splitLayoutModes lists the layout segment in APTV Ch. 14.1's SplitLayoutMode declaration order:
// mainSub (1+3 primary/secondary) first, grid (2x2) second. splitLayoutLabels carries the same
// order so the segment index, the mode it selects, and its label can never drift apart.
var splitLayoutModes = [2]string{splitLayoutMainSub, splitLayoutGrid}

var splitLayoutLabels = [2]string{"主副分屏", "四宫格"}

func splitLayoutModeIndex(mode string) int {
	if mode == splitLayoutGrid {
		return 1
	}
	return 0
}

// renderSplitSurface lays out the 2x2 grid or the 1+3 primary/secondary layout.
func (a *app) renderSplitSurface(c *ui.Context, s *splitWindowState) {
	surface := ui.Column(c.Key("sp-surface")).FillWidth().Grow(1).Padding(6).Gap(4).
		Background(ui.Hex("#000000"))

	if s.layoutMode == splitLayoutMainSub {
		surface.Children(func() {
			ui.Row(c.Key("sp-main-sub")).FillWidth().Grow(1).Gap(4).Children(func() {
				ui.Column(c).Grow(3).FillHeight().AlignItems(ui.Stretch).Children(func() {
					a.renderSplitSlotTile(c, s, 0)
				})
				ui.Column(c).Grow(1).FillHeight().Gap(4).AlignItems(ui.Stretch).Children(func() {
					for i := 1; i < maxSplitSlots; i++ {
						a.renderSplitSlotTile(c, s, i)
					}
				})
			})
		})
		return
	}

	surface.Children(func() {
		for row := 0; row < 2; row++ {
			ui.Row(c.Key("sp-grid-row-" + strconv.Itoa(row))).FillWidth().Grow(1).Gap(4).Children(func() {
				for col := 0; col < 2; col++ {
					a.renderSplitSlotTile(c, s, row*2+col)
				}
			})
		}
	})
}

// renderSplitSlotTile renders one live view with its overlay title, audio-focus marker, and
// compact controls. The audio-focus slot carries a coral border; every tile keeps the same 2px
// frame so moving focus never resizes the picture.
func (a *app) renderSplitSlotTile(c *ui.Context, s *splitWindowState, idx int) {
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	tk := lobeTokens(c)
	slot := &s.slots[idx]
	id := strconv.Itoa(idx)
	active := s.activeSlot == idx

	borderWidth, borderColor := splitTileBorder(active)

	tile := ui.Box(c.Key("sp-tile-"+id)).Grow(1).FillHeight().Clip().
		Radius(tk.BorderRadius).Border(borderWidth, borderColor).
		Background(ui.Hex("#0B0D10")).Cursor(ui.CursorPointer).
		Label(i18n.Tf(a.settings.language, "画面 %d", idx+1))
	if tile.Clicked() && slot.channel != nil {
		a.focusSplitSlot(idx)
	}
	tile.ContextMenu(func(m *ui.Menu) { a.buildSplitTileMenu(m, s, idx) })

	tile.Children(func() {
		switch {
		case slot.vp != nil:
			ui.Video(c.Key("sp-vid-"+id), slot.vp).Fill().Fit(splitVideoFit(a.settings.defaultAspect))
		case slot.nativeSurf != nil:
			want := splitAspectIndex(a.settings.defaultAspect)
			if want != slot.aspectIdx {
				slot.nativeSurf.SetAspectMode(want)
				slot.aspectIdx = want
			}
			slot.nativeSurf.Render(c, "sp-native-"+id, want)
			if splitNativeBuffering(slot) {
				ui.Column(c).Absolute().Fill().Center().Children(func() {
					splitTileSpinner(c)
				})
			}
		case slot.loading:
			ui.Column(c).Fill().Center().Gap(8).Children(func() {
				splitTileSpinner(c)
				ui.Text(c, tr("正在连接...")).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.72))
			})
		case slot.errMsg != "":
			a.renderSplitSlotError(c, s, idx)
		case slot.channel == nil:
			a.renderSplitSlotEmpty(c, s, idx)
		default:
			a.renderSplitSlotIdle(c, s, idx)
		}
		if slot.channel != nil {
			a.renderSplitSlotOverlay(c, s, idx)
		}
	})
}

// renderSplitSlotEmpty draws the dark placeholder and its choose-channel action.
func (a *app) renderSplitSlotEmpty(c *ui.Context, s *splitWindowState, idx int) {
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	id := strconv.Itoa(idx)
	ui.Column(c).Fill().Center().Gap(10).Padding(8).Children(func() {
		ui.Icon(c, lucide.Tv()).FontSize(26).TextColor(ui.RGBA(255, 255, 255, 0.32))
		ui.Text(c, i18n.Tf(a.settings.language, "画面 %d", idx+1)).
			FontSize(13).FontWeight(500).TextColor(ui.RGBA(255, 255, 255, 0.6)).SingleLine()
		choose := splitGlassButton(c, "sp-choose-"+id, tr("+ 选择频道"), true)
		choose.Label(i18n.Tf(a.settings.language, "画面 %d 选择频道", idx+1))
		if choose.Clicked() {
			a.openSplitPicker(idx)
		}
	})
}

// renderSplitSlotError draws a startup failure with a retry action. The tile keeps the raw
// error for fallback decisions, but renders the shared clean summary so internal FFmpeg and
// loopback-proxy text never reaches the picture and can never push the retry action off-tile.
func (a *app) renderSplitSlotError(c *ui.Context, s *splitWindowState, idx int) {
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	id := strconv.Itoa(idx)
	slot := &s.slots[idx]
	ui.Column(c).Fill().Center().Gap(8).Padding(10).Children(func() {
		ui.Icon(c, lucide.TriangleAlert()).FontSize(20).TextColor(ui.RGBA(255, 120, 120, 0.85))
		ui.Text(c, formatPlayerErrorSummary(slot.errMsg, tr)).
			FontSize(11.5).TextColor(ui.RGBA(255, 190, 190, 0.9)).Center().
			MaxWidth(260).MaxLines(2)
		if splitGlassButton(c, "sp-retry-"+id, tr("重试"), false).Clicked() {
			a.retrySplitSlotPlayback(idx)
		}
	})
}

// renderSplitSlotIdle draws a metadata-only card, as when a slot was seeded from the main
// player or a headless test attached a channel without a native player. Playback starts only
// when the user asks, so seeding never disturbs the main player.
func (a *app) renderSplitSlotIdle(c *ui.Context, s *splitWindowState, idx int) {
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	id := strconv.Itoa(idx)
	slot := &s.slots[idx]
	ui.Column(c).Fill().Center().Gap(6).Padding(10).Children(func() {
		ui.Icon(c, lucide.SquarePlay()).FontSize(22).TextColor(ui.RGBA(255, 255, 255, 0.42))
		ui.Text(c, slot.title).FontSize(13).FontWeight(600).TextColor(ui.RGBA(255, 255, 255, 0.88)).SingleLine()
		if splitGlassButton(c, "sp-play-"+id, tr("播放"), true).Clicked() {
			a.playSplitSlotFromTile(idx)
		}
	})
}

// renderSplitSlotOverlay draws the bottom control bar: title, audio badge, and per-slot actions.
// The bar sits on the dark picture in every theme, so its controls draw the fixed light-on-dark
// treatment of splitGlassIcon rather than theme tokens. Narrow secondary tiles in the mainSub
// layout collapse swap, single and change into one overflow menu so the title keeps its room.
func (a *app) renderSplitSlotOverlay(c *ui.Context, s *splitWindowState, idx int) {
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	id := strconv.Itoa(idx)
	slot := &s.slots[idx]
	audible := splitSlotAudible(s, idx)
	winW, _ := c.Size()
	compact := s.layoutMode == splitLayoutMainSub && idx > 0 && winW < splitCompactOverlayWidth

	swapTitle := i18n.Tf(a.settings.language, "将画面 %d 换到主画面", idx+1)
	singleTitle := i18n.Tf(a.settings.language, "在单屏播放画面 %d", idx+1)
	changeTitle := i18n.Tf(a.settings.language, "更换画面 %d 的频道", idx+1)

	ui.Row(c.Key("sp-bar-"+id)).Absolute().Left(0).Right(0).Bottom(0).FillWidth().
		Padding(4, 6).Gap(2).AlignItems(ui.Center).
		Background(splitGlassBarFill).Children(func() {
		ui.Text(c, slot.title).FontSize(11.5).FontWeight(500).
			TextColor(ui.RGBA(255, 255, 255, 0.94)).Grow(1).MinWidth(0).SingleLine()
		// A compact bar shows the audio state through its icon alone: the badge would take the
		// width the title needs on a narrow secondary tile.
		if audible && !compact {
			ui.Box(c).Padding(1, 6).Radius(999).Shrink(0).Background(splitGlassPrimaryFill).Children(func() {
				ui.Text(c, tr("发声")).FontSize(9.5).FontWeight(600).TextColor(ui.Hex("#FFFFFF")).SingleLine()
			})
		}

		audioIcon := lucide.VolumeX()
		if audible {
			audioIcon = lucide.Volume2()
		}
		audioTitle := i18n.Tf(a.settings.language, "画面 %d 音频", idx+1)
		if splitGlassIcon(c, audioIcon, audioTitle, fmt.Sprintf("%s (%d)", audioTitle, idx+1), audible, false).Clicked() {
			a.focusSplitSlot(idx)
		}

		if compact {
			moreTitle := i18n.Tf(a.settings.language, "画面 %d 更多操作", idx+1)
			more := splitGlassIcon(c, lucide.Ellipsis(), moreTitle, moreTitle, false, false)
			more.Menu(func(m *ui.Menu) {
				if idx > 0 {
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
			if idx > 0 {
				if splitGlassIcon(c, lucide.ArrowLeftRight(), swapTitle, swapTitle, false, false).Clicked() {
					a.swapSplitSlotWithMain(idx)
				}
			}
			if splitGlassIcon(c, lucide.Maximize2(), singleTitle, singleTitle, false, false).Clicked() {
				a.openSplitSlotInPlayer(idx)
			}
			if splitGlassIcon(c, lucide.ListVideo(), changeTitle, changeTitle, false, false).Clicked() {
				a.openSplitPicker(idx)
			}
		}

		closeTitle := i18n.Tf(a.settings.language, "关闭画面 %d", idx+1)
		if splitGlassIcon(c, lucide.X(), closeTitle, closeTitle, false, true).Clicked() {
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
		if idx > 0 {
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
func (a *app) renderSplitPicker(c *ui.Context, s *splitWindowState) {
	if s.pickerSlot < 0 {
		return
	}
	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	tk := lobeTokens(c)

	open := true
	lobeModalKeyed(c, "sp-picker-modal", &open, func() {
		ui.Column(c).Width(520).MaxWidth(560).Gap(10).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("选择分屏频道")).FontSize(15).FontWeight(600).TextColor(tk.TextHeading).Grow(1).SingleLine()
				ui.Text(c, i18n.Tf(a.settings.language, "画面 %d", s.pickerSlot+1)).
					FontSize(12).TextColor(tk.TextDescription).SingleLine()
				if action.Button(c.Key("sp-picker-close"), tr("关闭"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).Clicked() {
					a.closeSplitPicker()
				}
			})

			field.SearchBar(c.Key("sp-picker-search"), &s.pickerQuery, field.SearchBarProps{
				Placeholder: tr("搜索频道"),
				Variant:     field.InputOutlined,
				Size:        theme.Middle,
			}).Label(tr("搜索频道"))

			entries := a.filteredSplitPickerEntries(s)
			ui.Column(c.Key("sp-picker-list-box")).FillWidth().Height(240).Children(func() {
				if len(entries) == 0 {
					ui.Column(c).Fill().Center().Children(func() {
						ui.Text(c, tr("暂无频道")).FontSize(12).TextColor(tk.TextDescription)
					})
					return
				}
				ls := ui.Local(c.Root(), "sp-picker-list-state", func() ui.ListState { return ui.ListState{} })
				ls.Selected = &s.pickerSelected
				lv := ui.List(c.Key("sp-picker-list"), ls, len(entries))
				lv.ItemKey(func(i int) any { return entries[i].listKey() })
				lv.Rows(func(row ui.ListRow) {
					a.renderSplitPickerRow(c, entries[row.Index], row)
				})
				lv.Fill()
				if (lv.Changed() || lv.Submitted()) && s.pickerSelected >= 0 && s.pickerSelected < len(entries) {
					entry := entries[s.pickerSelected]
					a.assignSplitSlotChannel(s.pickerSlot, entry.configID, entry.channel)
				}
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

// renderSplitPickerRow renders one channel row; the list chooses it and the caller assigns it.
func (a *app) renderSplitPickerRow(c *ui.Context, entry splitPickerEntry, row ui.ListRow) {
	tk := lobeTokens(c)
	used := a.splitChannelSlotIndex(entry.channel)
	cell := ui.Box(c.Key("sp-picker-row-"+strconv.Itoa(row.Index))).FillWidth().Row().
		Padding(7, 10).Gap(10).AlignItems(ui.Center).Radius(tk.BorderRadius).Label(entry.channel.Name())
	switch {
	case row.Pressed():
		cell.Background(tk.FillSecondary)
	case row.Hovered() || row.Selected():
		cell.Background(tk.FillQuaternary)
	}
	cell.Children(func() {
		ui.Icon(c, lucide.Tv()).FontSize(14).TextColor(tk.TextTertiary).Shrink(0)
		ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
			ui.Text(c, entry.channel.Name()).FontSize(12.5).FontWeight(500).TextColor(tk.Text).SingleLine()
			if group := strings.TrimSpace(entry.channel.Group()); group != "" {
				ui.Text(c, group).FontSize(10.5).TextColor(tk.TextDescription).SingleLine()
			}
		})
		if used >= 0 {
			lobeTag(c, i18n.T(a.settings.language, "使用中"), display.TagGray, display.TagOutlined)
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
	for i := range s.slots {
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

// openSplitPicker opens the picker modal for slot idx.
func (a *app) openSplitPicker(idx int) {
	if idx < 0 || idx >= maxSplitSlots {
		return
	}
	s := a.splitState()
	s.pickerSlot = idx
	s.pickerQuery = ""
	s.pickerSelected = -1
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
}

// splitPickerSourceKey changes whenever the active config's channels or, when the picker falls
// back to favorites (no config, or a config with no channels), the favorites do. The favorites
// side must be part of the key even when a config exists: an emptied config renders favorites,
// and a favorites edit there would otherwise leave the picker on stale entries.
func (a *app) splitPickerSourceKey() string {
	favKey := fmt.Sprintf("fav|%d|%d", a.favoritesRev, len(a.favorites))
	cfg := a.activeConfig()
	if cfg == nil || len(cfg.Channels) == 0 {
		return favKey
	}
	rev := a.configRevs[cfg.ID]
	return fmt.Sprintf("%s|%d|%d|%s", cfg.ID, rev, len(cfg.Channels), favKey)
}

// collectSplitPickerEntries lists the active config's channels, falling back to favorites.
func (a *app) collectSplitPickerEntries() []splitPickerEntry {
	var out []splitPickerEntry
	if cfg := a.activeConfig(); cfg != nil {
		out = make([]splitPickerEntry, 0, len(cfg.Channels))
		for _, ch := range cfg.Channels {
			out = append(out, splitPickerEntry{configID: cfg.ID, channel: ch, ordinal: len(out)})
		}
	}
	if len(out) == 0 {
		out = make([]splitPickerEntry, 0, len(a.favorites))
		for _, fav := range a.favorites {
			out = append(out, splitPickerEntry{configID: "", channel: fav.Channel, ordinal: len(out)})
		}
	}
	return out
}

// filteredSplitPickerEntries caches both the source list and its query filter, so rebuilding the
// window never rescans 10,000 channels for an unchanged picker. A source refresh invalidates the
// filter outright: the query can stay "" across a reopen, so comparing filter keys alone would
// keep showing the previous config's channels.
func (a *app) filteredSplitPickerEntries(s *splitWindowState) []splitPickerEntry {
	sourceKey := a.splitPickerSourceKey()
	if s.pickerAll == nil || s.pickerSourceKey != sourceKey {
		s.pickerAll = a.collectSplitPickerEntries()
		s.pickerSourceKey = sourceKey
		s.pickerFiltered = nil
		s.pickerFilterValid = false
		s.pickerFilterKey = ""
	}
	query := strings.ToLower(strings.TrimSpace(s.pickerQuery))
	if !s.pickerFilterValid || s.pickerFilterKey != query {
		if query == "" {
			s.pickerFiltered = s.pickerAll
		} else {
			filtered := make([]splitPickerEntry, 0, len(s.pickerAll))
			for _, entry := range s.pickerAll {
				name := strings.ToLower(entry.channel.Name())
				group := strings.ToLower(entry.channel.Group())
				tvg := strings.ToLower(entry.channel.TvgName())
				if strings.Contains(name, query) || strings.Contains(group, query) || strings.Contains(tvg, query) {
					filtered = append(filtered, entry)
				}
			}
			s.pickerFiltered = filtered
		}
		s.pickerFilterKey = query
		s.pickerFilterValid = true
	}
	return s.pickerFiltered
}

// assignSplitSlotChannel assigns ch to slot idx, closes the picker, focuses that slot's audio,
// and starts its independent playback. The tile's previous playback is detached warm, so a
// channel change on a native tile reuses its engine instead of rebuilding it.
func (a *app) assignSplitSlotChannel(idx int, cfgID string, ch model.Channel) {
	if idx < 0 || idx >= maxSplitSlots || ch == nil {
		return
	}
	s := a.splitState()
	detachSplitSlotPlayback(&s.slots[idx])
	cloned := ch.Clone()
	slot := &s.slots[idx]
	slot.channel = &cloned
	slot.configID = cfgID
	slot.title = splitChannelTitle(a.settings.language, cloned)
	slot.streamURL = strings.TrimSpace(cloned.URL())
	slot.loading = false
	slot.errMsg = ""
	slot.triedAltEngine = false
	slot.nativeFallbackToRelay = false
	// A user-chosen channel becomes the window's sound source: silence the main
	// player (which may be playing in its own window) and clear a stale mute-all
	// left by an earlier handoff, so exactly one player is heard.
	a.muteMainPlayerForSplit()
	s.globalMuted = false
	s.activeSlot = idx
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
	a.applySplitAudioFocus()
	a.startSlotPlayback(idx)
}

// startSlotPlayback starts (or restarts) the native relay + video pipeline for slot idx.
func (a *app) startSlotPlayback(idx int) {
	if idx < 0 || idx >= maxSplitSlots {
		return
	}
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	slot := &s.slots[idx]
	// Restarting the same tile keeps its native surface warm: the pipeline is
	// stopped in place and the next channel reopens the same engine.
	detachSplitSlotPlayback(slot)
	if slot.channel == nil {
		return
	}
	startID := nextSplitStartID()
	winGen := s.windowGen
	slot.startID = startID
	slot.loading = true
	slot.errMsg = ""
	// Each attempt begins with no engine evidence; startup records what it
	// actually reached so the one-shot engine fallback judges real modes.
	slot.lastRelayMode = ""

	if splitSlotPlaybackFn != nil {
		// The hook stands in for the real pipeline and may attach a relay-backed
		// player, which a warm native surface would hide.
		releaseSplitSlotNativeSurface(slot)
		splitSlotPlaybackFn(a, idx, *slot.channel)
		a.applySplitAudioFocus()
		return
	}

	tr := func(text string) string { return i18n.T(a.settings.language, text) }
	ch := *slot.channel
	rawURL := strings.TrimSpace(slot.streamURL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(ch.URL())
	}
	if rawURL == "" {
		slot.loading = false
		slot.errMsg = tr("播放地址为空")
		releaseSplitSlotNativeSurface(slot)
		return
	}
	if strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" {
		slot.loading = false
		slot.errMsg = tr("分屏暂不支持动态解析频道")
		releaseSplitSlotNativeSurface(slot)
		return
	}
	cfg := a.findConfigByID(slot.configID)
	// A platform native engine opens the stream in-process, so the tile needs
	// neither the relay server nor a dispatcher. A platform without one, a
	// channel that needs a custom proxy, or a FusionSync pair keeps the existing
	// relay + ui/video path below untouched.
	if a.tryStartSplitNativeSlot(s, idx, cfg, ch, rawURL) {
		return
	}
	// The tile now takes the relay pipeline; a surface kept warm from its previous
	// native stream cannot show the relay's picture, so close it first.
	releaseSplitSlotNativeSurface(slot)
	if a.relaySrv == nil || !a.hasDispatcher() {
		slot.loading = false
		slot.errMsg = tr("播放运行时未就绪")
		return
	}
	opts, optsErr := a.splitSlotStreamOptions(cfg, ch, rawURL)
	if optsErr != nil {
		slot.loading = false
		slot.errMsg = tr("代理配置无效：") + optsErr.Error()
		return
	}
	// The slot's own fallback state decides which APTV Ch. 7.1 engine this
	// attempt uses; every other option still comes from the shared builder.
	// The system-fallback retry also pins the probe, so an extensionless HTTP
	// stream cannot escalate straight back into the FFmpeg engine it is
	// retrying away from.
	engine := a.splitEngineDecision(slot.triedAltEngine)
	opts.ForceTransmux = engine.ForceTransmux
	opts.DisableProbeEscalation = engine.DisableProbeEscalation

	loadCtx, cancel := context.WithTimeout(a.baseContext(), opts.Timeout+12*time.Second)
	slot.cancel = cancel
	relaySrv := a.relaySrv

	go func() {
		defer cancel()
		sess, err := relaySrv.StartSession(loadCtx, opts)
		a.dispatchTo(winScopeSplit, func() {
			a.finishSplitStartup(startID, winGen, sess, err)
		})
	}()
}

// splitSlotNativeEligible reports whether one split tile may open rawURL in the
// platform's in-process native engine. Headless playback (disableVideoOpen) and
// windows with no live UI keep the relay path; a FusionSync pair needs the
// relay's audio/video fusion; a slot that already fell back after a native
// failure must never reopen natively; and any channel whose HTTP identity the
// native engines cannot reproduce keeps the relay pipeline, which owns that
// HTTP client: a custom proxy, a system-proxy bypass, or origin-scoped
// credential headers (see player.NeedsNativeProxyRelay). The relay path is the
// behavior every one of those channels had before the native engine existed.
func (a *app) splitSlotNativeEligible(slot *splitSlot, cfg *model.Config, ch model.Channel, rawURL string) bool {
	if a.disableVideoOpen || !a.isLiveUI() {
		return false
	}
	if slot != nil && slot.nativeFallbackToRelay {
		return false
	}
	if isSplitFusionChannel(ch) {
		return false
	}
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	if proxyErr != nil || proxyURL != "" {
		return false
	}
	disableSystemProxy := a.disableSystemProxyForChannel(cfg, ch)
	if disableSystemProxy {
		return false
	}
	_, _, headers := a.resolveChannelHeaders(cfg, ch)
	if player.NeedsNativeProxyRelay(rawURL, proxyURL, disableSystemProxy, headers) {
		return false
	}
	return true
}

// tryStartSplitNativeSlot opens one slot on the platform's native player and
// reports whether that engine took the tile. A surface kept warm by the tile's
// previous stream is reused, so a channel change reloads the same engine
// instead of tearing down and rebuilding the decode pipeline. On every failure
// — no engine for the platform, an Open error, or an ineligible channel — the
// failed surface is closed and the caller continues with the relay + ui/video
// flow, so the fallback is invisible apart from the engine that ends up
// playing.
func (a *app) tryStartSplitNativeSlot(s *splitWindowState, idx int, cfg *model.Config, ch model.Channel, rawURL string) bool {
	if s == nil || idx < 0 || idx >= maxSplitSlots {
		return false
	}
	slot := &s.slots[idx]
	if !a.splitSlotNativeEligible(slot, cfg, ch, rawURL) {
		// The warm surface cannot play this relay-backed channel: close it so the
		// relay's picture is what the tile renders.
		releaseSplitSlotNativeSurface(slot)
		return false
	}
	surf := slot.nativeSurf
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
	}
	ua, ref, hdrs := a.resolveChannelHeaders(cfg, ch)
	// The tile's request is planned by the same APTV Ch. 7.1 policy as the
	// single-player window, so its HomePod audio advance, buffer window,
	// rate/volume clamps, and engine token (libmpv surfaces always plan mpv)
	// cannot drift from the main player's.
	req := player.PlanNativeOpenRequest(player.NativeOpenConfig{
		PlayURL:               rawURL,
		DefaultPlayer:         a.settings.defaultPlayer,
		BackendKind:           surf.BackendKind(),
		UserAgent:             ua,
		Referer:               ref,
		Headers:               hdrs,
		HardwareDecode:        a.settings.hardwareDecode,
		SecondOpen:            a.settings.secondOpen,
		MiniBufferSec:         float64(max(1, int(a.settings.miniBufferTime))),
		AutoDeinterlace:       a.settings.autoDeinterlace,
		DeinterlaceDoubleRate: a.settings.deinterlaceDoubleRate,
		RTSPOverTCP:           a.settings.rtspOverTCP,
		HomePodMode:           a.settings.homePodMode,
		AudioOffsetMs:         a.player.audioOffsetM,
		QualityEnhance:        a.player.qualityEnhance,
		FrameInterp:           a.player.frameInterp,
		AspectMode:            splitAspectIndex(a.settings.defaultAspect),
		AutoPlay:              true,
		Volume:                a.splitNativeVolume(),
		Muted:                 a.slotMuted(idx),
		Rate:                  a.splitNativeRate(),
	})
	if err := openNativeSurfaceFromRequest(surf, req); err != nil {
		_ = surf.Close()
		slot.nativeSurf = nil
		slot.aspectIdx = 0
		return false
	}
	slot.nativeSurf = surf
	slot.aspectIdx = req.AspectMode
	// A reused surface was detached before this open; a leftover subscription can
	// therefore only be a stale closer, never the live one.
	if slot.nativeUnsub != nil {
		_ = slot.nativeUnsub.Close()
		slot.nativeUnsub = nil
	}
	slot.nativeUnsub = a.subscribeSplitNativeSlot(slot.startID, s.windowGen, surf)
	slot.loading = false
	slot.errMsg = ""
	// The request already carries this tile's mute state; applying the window's
	// audio focus again keeps every other tile consistent if focus moved while
	// the engine was opening.
	a.applySplitAudioFocus()
	return true
}

// splitNativeVolume is the volume a split tile's native surface plays at: the
// main player's volume, so the split window follows the app-wide volume just as
// the single-player window does. Audio focus still decides which tile is heard.
func (a *app) splitNativeVolume() float64 {
	return min(1, max(0, a.player.volume))
}

// splitNativeRate is the speed a split tile opens at: the single player's
// current rate selection, matching how the tile follows its volume. An index
// outside the table reports 0, which the engine policy resolves to normal
// speed, so a corrupted preference can never panic a tile open.
func (a *app) splitNativeRate() float64 {
	if a.player.rateIdx < 0 || a.player.rateIdx >= len(rateValues) {
		return 0
	}
	return rateValues[a.player.rateIdx]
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
	slot.nativeSnap = snap
	if snap.State == "failed" {
		a.handleSplitNativeSnapshotFailure(cur, owner, surf, snap)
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
	if !player.NativeFailureShouldFallbackToRelay(failureErr, surf.BackendKind(), slot.nativeFallbackToRelay) {
		// No relay attempt is warranted. A tile that already fell back keeps
		// whatever the relay reported instead of the abandoned engine's error.
		if !slot.nativeFallbackToRelay {
			slot.loading = false
			slot.errMsg = i18n.T(a.settings.language, "播放出错：") + failureErr.Error()
		}
		return
	}
	// Mark the slot before restarting: startSlotPlayback consults the flag, so
	// even a synchronous relay failure cannot reopen the native engine.
	slot.nativeFallbackToRelay = true
	releaseSplitSlotNativeSurface(slot)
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

// releaseSplitSlotNativeSurface detaches and closes one slot's in-process
// surface. The update subscription closes first so no snapshot can land while
// the engine stops; Stop followed by Close mirrors the single-player teardown.
// The slot then holds no surface at all, which is what the closing paths need.
func releaseSplitSlotNativeSurface(slot *splitSlot) {
	if slot == nil {
		return
	}
	if slot.nativeUnsub != nil {
		_ = slot.nativeUnsub.Close()
		slot.nativeUnsub = nil
	}
	if slot.nativeSurf != nil {
		slot.nativeSurf.Stop()
		_ = slot.nativeSurf.Close()
		slot.nativeSurf = nil
	}
	slot.nativeSnap = player.BackendSnapshot{}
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
	slot.startID = 0
	slot.loading = false
	slot.errMsg = ""
	slot.nativeSnap = player.BackendSnapshot{}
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
	triedEnhanced := triedAltEngine && a.settings.defaultPlayer == "自动 1"
	triedSystem := triedAltEngine && a.settings.defaultPlayer == "自动 2"
	return planPlaybackEngine(a.settings.defaultPlayer, triedEnhanced, triedSystem, false, a.settings.secondOpen)
}

// splitEnginePlan reports whether a split tile forces the enhanced FFmpeg relay.
func (a *app) splitEnginePlan(triedAltEngine bool) bool {
	return a.splitEngineDecision(triedAltEngine).ForceTransmux
}

// splitSlotStreamOptions resolves one slot's HTTP identity and builds its relay options. It
// mirrors player_window.go's live-playback options, including the transport/decode switches, so
// a split tile negotiates RTSP and deinterlacing exactly like the main player.
//
// APTV Ch. 7.1 defines the automatic engines by which one runs first: "自动 1" starts the
// enhanced engine (FFmpeg transmux) and falls back to the system player, while "自动 2" starts
// the system player and falls back to the enhanced engine. Only 增强播放器 and 自动 1 therefore
// force the transmux relay on the first attempt; startSlotPlayback applies the per-slot
// splitEnginePlan so a failed tile can retry on its second engine.
func (a *app) splitSlotStreamOptions(cfg *model.Config, ch model.Channel, rawURL string) (player.StreamOptions, error) {
	ua, ref, hdrs := a.resolveChannelHeaders(cfg, ch)
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	if proxyErr != nil {
		return player.StreamOptions{}, proxyErr
	}
	client, clientErr := a.httpClientForChannel(cfg, ch)
	if clientErr != nil {
		return player.StreamOptions{}, clientErr
	}
	return player.StreamOptions{
		URL:                   rawURL,
		Headers:               hdrs,
		UserAgent:             ua,
		Referer:               ref,
		ProxyURL:              proxyURL,
		DisableSystemProxy:    a.disableSystemProxyForChannel(cfg, ch),
		AllowLocalFile:        false,
		PreferredDPI:          a.preferredDPIEnum(),
		HardwareDecode:        a.settings.hardwareDecode,
		AutoDeinterlace:       a.settings.autoDeinterlace,
		DeinterlaceDoubleRate: a.settings.deinterlaceDoubleRate,
		RTSPRedirect:          a.settings.rtspRedirect,
		RTSPOverTCP:           a.settings.rtspOverTCP,
		IsFinite:              false,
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
	slot.loading = false
	slot.errMsg = ""
	vp.SetMuted(a.slotMuted(owner))
	vp.Play()
}

// splitSlotRawURL returns the URL a slot's engine plan is built from.
func splitSlotRawURL(slot *splitSlot) string {
	if slot == nil {
		return ""
	}
	rawURL := strings.TrimSpace(slot.streamURL)
	if rawURL == "" && slot.channel != nil {
		rawURL = strings.TrimSpace(slot.channel.URL())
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
	opts, err := a.splitSlotStreamOptions(a.findConfigByID(slot.configID), *slot.channel, rawURL)
	if err != nil {
		return true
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
	if a.trySplitSlotEngineFallback(idx, failedRelayMode) {
		return
	}
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= maxSplitSlots {
		return
	}
	slot := &s.slots[idx]
	slot.loading = false
	slot.errMsg = failure
}

// retrySplitSlotPlayback starts a fresh manual attempt, clearing the one-shot
// automatic fallback state — the alternate relay engine and the native-to-relay
// switch — so the user's retry begins from the primary engine. Starting a tile
// silences the single player first: two streams must never sound at once.
func (a *app) retrySplitSlotPlayback(idx int) {
	if idx < 0 || idx >= maxSplitSlots {
		return
	}
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	a.muteMainPlayerForSplit()
	s.slots[idx].triedAltEngine = false
	s.slots[idx].nativeFallbackToRelay = false
	a.startSlotPlayback(idx)
}

// playSplitSlotFromTile starts an idle tile from its Play card. The user asked
// this tile to play, so it becomes the window's sound source: a stale global
// mute from an earlier handoff is cleared, and the single player is muted.
func (a *app) playSplitSlotFromTile(idx int) {
	if s, ok := a.lookupSplitState(); ok {
		s.globalMuted = false
	}
	a.retrySplitSlotPlayback(idx)
}

// reapSplitSlotRuntimeFailures turns a slot's runtime decode/relay failure into
// an automatic engine fallback (once) or the tile's terminal error. It runs on
// the UI thread from the window frame, mirroring the main player's per-frame
// vp.Err()/relay ExitErr checks.
func (a *app) reapSplitSlotRuntimeFailures(s *splitWindowState) {
	if s == nil {
		return
	}
	for i := range s.slots {
		slot := &s.slots[i]
		if slot.channel == nil || slot.loading || slot.errMsg != "" || slot.relaySess == nil {
			continue
		}
		var failure string
		if slot.vp != nil {
			if err := slot.vp.Err(); err != nil {
				failure = i18n.T(a.settings.language, "播放出错：") + err.Error()
			}
		}
		if failure == "" {
			if err := slot.relaySess.ExitErr(); err != nil {
				failure = i18n.T(a.settings.language, "增强引擎异常退出：") + err.Error()
			}
		}
		if failure == "" {
			continue
		}
		if a.trySplitSlotEngineFallback(i, slot.relaySess.RelayMode) {
			continue
		}
		slot.errMsg = failure
		slot.loading = false
		a.stopSplitSlotResources(i)
	}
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
	releaseSplitSlotNativeSurface(slot)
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
	slot.loading = false
}

// focusSplitSlot makes idx the only audible slot (unless global mute is on).
func (a *app) focusSplitSlot(idx int) {
	if idx < 0 || idx >= maxSplitSlots {
		return
	}
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	if s.activeSlot == idx {
		return
	}
	s.activeSlot = idx
	a.applySplitAudioFocus()
}

// slotMuted reports whether slot idx is silenced: every slot but the audio-focus slot is muted,
// and global mute silences all of them.
func (a *app) slotMuted(idx int) bool {
	s, ok := a.lookupSplitState()
	if !ok {
		return true
	}
	return s.globalMuted || idx != s.activeSlot
}

// splitSlotAudible reports whether slot idx is producing sound right now: it
// holds the audio focus, the window is not globally muted, a player is actually
// attached, and the tile is not showing an error. The toolbar readout and the
// tile audio badge both follow it, so a stopped or failed tile never claims to
// be the sound source.
func splitSlotAudible(s *splitWindowState, idx int) bool {
	if s == nil || idx < 0 || idx >= maxSplitSlots {
		return false
	}
	slot := &s.slots[idx]
	if s.activeSlot != idx || s.globalMuted || slot.errMsg != "" {
		return false
	}
	return slot.vp != nil || slot.nativeSurf != nil
}

// muteMainPlayerForSplit silences the single player when it currently owns an
// audible picture, so a split tile starting playback never doubles the sound.
// Recording mutedMainPlayerBySplit ensures closing the split window or handing
// playback back to the single player restores sound instead of leaving silence.
func (a *app) muteMainPlayerForSplit() {
	if a.player.muted || !a.player.playing || !a.activePlayerAttached() {
		return
	}
	if s, ok := a.lookupSplitState(); ok {
		s.mutedMainPlayerBySplit = true
	}
	a.player.muted = true
	a.applyPlayerAudio(false, true)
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
			slot.vp.SetMuted(a.slotMuted(i))
		}
		if slot.nativeSurf != nil {
			slot.nativeSurf.SetVolume(a.splitNativeVolume())
			slot.nativeSurf.SetMuted(a.slotMuted(i))
		}
	}
}

// toggleSplitGlobalMute flips the window-wide mute and re-applies every slot's mute state.
func (a *app) toggleSplitGlobalMute() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	s.globalMuted = !s.globalMuted
	a.applySplitAudioFocus()
}

// swapSplitSlotWithMain moves slot idx into the primary position (slot 0) and the primary view
// into idx, then moves audio focus to the primary view.
func (a *app) swapSplitSlotWithMain(idx int) {
	if idx <= 0 || idx >= maxSplitSlots {
		return
	}
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	s.slots[0], s.slots[idx] = s.slots[idx], s.slots[0]
	s.activeSlot = 0
	a.applySplitAudioFocus()
}

// closeSplitSlot releases one slot and moves the audio focus to another live slot, or to slot 0.
func (a *app) closeSplitSlot(idx int) {
	if idx < 0 || idx >= maxSplitSlots {
		return
	}
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	a.stopSplitSlotResources(idx)
	s.slots[idx] = splitSlot{}
	if s.activeSlot == idx {
		next := 0
		for i := range s.slots {
			if s.slots[i].channel != nil {
				next = i
				break
			}
		}
		s.activeSlot = next
	}
	a.applySplitAudioFocus()
}

// clearSplitSlots empties every slot without closing the window.
func (a *app) clearSplitSlots() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	for i := range s.slots {
		a.stopSplitSlotResources(i)
		s.slots[i] = splitSlot{}
	}
	s.activeSlot = 0
	s.pickerSlot = -1
	s.pickerQuery = ""
	s.pickerSelected = -1
}

// setSplitLayoutMode switches grid / mainSub and persists the preference.
func (a *app) setSplitLayoutMode(mode string) {
	if mode != splitLayoutGrid && mode != splitLayoutMainSub {
		return
	}
	s := a.splitState()
	if s.layoutMode == mode && a.settings.splitLayoutMode == mode {
		return
	}
	s.layoutMode = mode
	a.settings.splitLayoutMode = mode
	if err := a.persistUIState(); err != nil {
		a.setNotice(i18n.T(a.settings.language, "保存设置失败：")+err.Error(), true)
	}
}

// openSplitSlotInPlayer opens slot idx in the single-channel player with the other live slots
// as its playlist. The handoff is silent-safe: the tile's own playback stops in place while its
// channel metadata stays, so the tile falls back to its idle Play card, and every remaining
// tile is muted so the single player is the only sound source.
func (a *app) openSplitSlotInPlayer(idx int) {
	s, ok := a.lookupSplitState()
	if !ok || idx < 0 || idx >= maxSplitSlots {
		return
	}
	slot := &s.slots[idx]
	if slot.channel == nil {
		return
	}
	a.stopSplitSlotResources(idx)
	slot.loading = false
	slot.errMsg = ""
	s.globalMuted = true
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
	}
	a.openChannelInPlayerWithPlaylistConfigIDs(slot.configID, slot.channel.Clone(), playlist, playlistCfgIDs, playIdx)
}

// openChannelInSplit hands ch (from cfgID) to the split window from any other window: it fills
// the first empty slot, or replaces the audible slot when all four are live, focuses that slot's
// audio, starts its playback, and opens or refocuses the split window. pages.go, player_window.go
// and browser_window.go call it for their "在分屏中打开" action.
func (a *app) openChannelInSplit(ch model.Channel, cfgID string) {
	if ch == nil {
		return
	}
	s := a.splitState()
	target := -1
	for i := range s.slots {
		if s.slots[i].channel == nil {
			target = i
			break
		}
	}
	if target < 0 {
		target = s.activeSlot
	}
	a.assignSplitSlotChannel(target, cfgID, ch)
	a.openSplitWindow()
}

// splitChannelTitle picks a readable slot title from a channel's metadata.
func splitChannelTitle(lang string, ch model.Channel) string {
	if name := strings.TrimSpace(ch.Name()); name != "" {
		return name
	}
	if tvg := strings.TrimSpace(ch.TvgName()); tvg != "" {
		return tvg
	}
	if tvg := strings.TrimSpace(ch.TvgID()); tvg != "" {
		return tvg
	}
	if raw := strings.TrimSpace(ch.URL()); raw != "" {
		return raw
	}
	return i18n.T(lang, "频道")
}

// splitWindowOpen reports whether a split-window runtime currently exists for this app.
func (a *app) splitWindowOpen() bool {
	_, ok := a.lookupSplitState()
	return ok
}
