package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/glass"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/video"
	"github.com/lobehub/lobe-mygo/pkg/action"
	"github.com/lobehub/lobe-mygo/pkg/choice"
	"github.com/lobehub/lobe-mygo/pkg/display"
	"github.com/lobehub/lobe-mygo/pkg/feedback"
	"github.com/lobehub/lobe-mygo/pkg/field"
	"github.com/lobehub/lobe-mygo/pkg/layout"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/nav"
	"github.com/lobehub/lobe-mygo/pkg/theme"

	"binggantv/internal/dlna"
	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/source"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
)

var (
	aspectLabels = []string{"自适应", "16:9", "铺满", "4:3"}
	rateLabels   = []string{"0.5x", "0.75x", "1.0x", "1.25x", "1.5x", "2.0x"}
	rateValues   = []float64{0.5, 0.75, 1.0, 1.25, 1.5, 2.0}

	// playerEPGNow provides the wall clock for EPG calendar rendering, date
	// normalization, and midnight refresh scheduling. Tests override it to pin
	// deterministic timestamps.
	playerEPGNow = time.Now
)

const playerDefaultRateIdx = 2 // 1.0x

type playbackSeek struct {
	target, duration, from time.Duration
	appliedAt              time.Time
	// deferredAt records when the seek first waited for the initial HLS
	// liveness probe. The wait is bounded: a stream that never reports a
	// duration and never finishes classification must not pin a seek forever.
	deferredAt time.Time
	needsApply bool
}

const (
	playerSeekKeyframeGrace = time.Second
	playerSeekRejectTimeout = 3 * time.Second
	// nativeHLSProbeSeekHoldTimeout bounds how long a seek may wait for the
	// initial HLS VOD/live classification before it is discarded like any other
	// seek on a zero-duration stream. The probe itself times out after 3 s; the
	// margin covers scheduling and dispatch latency.
	nativeHLSProbeSeekHoldTimeout = 6 * time.Second
)

func (s *playbackSeek) timedOut(now time.Time) bool {
	return !s.needsApply && !s.appliedAt.IsZero() && now.Sub(s.appliedAt) >= playerSeekRejectTimeout
}

func (s *playbackSeek) reached(pos time.Duration, now time.Time) bool {
	if s.needsApply {
		return false
	}
	if s.timedOut(now) {
		return true
	}
	if s.target < s.from {
		return pos < s.from
	}
	// A forward seek can land on a keyframe short of the requested position.
	// Give the decoder time to settle, then follow a playhead that moved forward.
	return pos >= s.target || (pos > s.from && !s.appliedAt.IsZero() &&
		now.Sub(s.appliedAt) >= playerSeekKeyframeGrace)
}

// probeHoldExpired reports whether a seek deferred for the initial HLS
// liveness probe has waited past the bounded hold. An expired deferred seek
// must be discarded without ever reaching the backend, even when a cached
// duration would otherwise let the seek through.
func (s *playbackSeek) probeHoldExpired(now time.Time) bool {
	return s != nil && s.needsApply && !s.deferredAt.IsZero() &&
		now.Sub(s.deferredAt) >= nativeHLSProbeSeekHoldTimeout
}

// playerSeekInFlightAt reports whether a seek is still awaiting the backend at
// the given playhead: not yet applied, or applied but neither reached nor
// timed out. Callers that must observe the real playhead (catch-up near-end
// boundary detection) use this to defer while the UI still shows the
// optimistic seek target.
func (a *app) playerSeekInFlightAt(pos time.Duration, now time.Time) bool {
	seek := a.player.pendingSeek
	return seek != nil && !seek.reached(pos, now)
}

const playerControlsIdleTimeout = 3 * time.Second
const playerControlsExitDelay = 250 * time.Millisecond

const (
	relayLiveStallTimeout    = 10 * time.Second
	relayStallBudgetRecovery = 45 * time.Second
)

// playerVolumePersistDelay is the idle window after the last volume change
// before the value reaches SQLite, so a wheel flick or a slider drag writes
// once instead of on every frame.
const playerVolumePersistDelay = 400 * time.Millisecond

// FusionSync startup and calibration tuning (APTV Ch. 7.4).
const (
	// fusionSyncReadyTimeout bounds how long a split-audio fusion attach waits
	// for both players to report ready before starting degraded.
	fusionSyncReadyTimeout = 5 * time.Second
	// fusionCalStepMs is one short ← / → calibration tap.
	fusionCalStepMs = 100
	// fusionCalAccelAfter / fusionCalAccelStepMs implement hold acceleration: a
	// held arrow key steps 5x faster after the initial pause.
	fusionCalAccelAfter  = 1200 * time.Millisecond
	fusionCalAccelStepMs = 500
	// fusionCalHoldGap breaks a hold when no repeat arrives within it (OS key
	// repeat sits well under this), without treating a long hold as a new press.
	fusionCalHoldGap = 400 * time.Millisecond
)

// epgDayMeta is one entry of the APTV date calendar strip in the EPG drawer.
type epgDayMeta struct {
	key     string
	dayNum  string
	weekday string
}

// playerChannelListKey identifies a cached filtered playlist for the drawer.
type playerChannelListKey struct {
	length   int
	revision uint64
	first    *model.Channel
}

type playerEPGFilterKey struct {
	result  *epg.LookupResult
	length  int
	day     string
	allRows bool
	query   string
}

type epgRowTimeLabels struct {
	start string
	meta  string
	key   string
}

// dlnaCastSeekState holds the committed and pending DLNA cast timeline metadata
// on app (outside playerExtraState) so local player teardown in
// closePlayerSession never wipes an active or preparing TV cast's seek window.
type dlnaCastSeekState struct {
	finite        bool
	duration      time.Duration
	session       uint64
	ctrlID        uint64
	sourceURL     string
	trackURI      string
	trackAdvanced bool
	trackRev      uint64
	// trackGen names the identity of the track the cast is playing. It advances
	// when a cast commits and when the renderer advances to another track, but
	// never on a same-track duration correction. The Cast panel's structure key
	// carries it, so a track change remounts the seek slider (tearing down any
	// held drag) while 10:00 -> 10:01 keeps the slider and its drag in place.
	trackGen uint64
	// dragGen is trackGen as it stood when the current seek drag was pressed. A
	// change event from a drag begun on another track must never seek.
	dragGen     uint64
	minPosEpoch uint64
	rendererPos float64
	dragging    bool
	dragChanged bool
	queued      map[string]dlnaCastQueuedTrack
	pending     map[uint64]dlnaCastSeekMeta
}

// dlnaCastQueuedTrack records optional metadata for a URI queued via SetNext
// on the active cast session.
type dlnaCastQueuedTrack struct {
	finite   bool
	duration time.Duration
}

// dlnaCastSeekMeta is one cast request's staged timeline, keyed by its request
// ID until the controller confirms that cast is active.
type dlnaCastSeekMeta struct {
	finite    bool
	duration  time.Duration
	sourceURL string
}

type playerExtraState struct {
	playlistTrustedLocal []bool
	filterInputEl        ui.Element
	filterFocused        bool
	epgSearchQuery       string
	epgSearchEl          ui.Element
	epgCompanionSearchEl ui.Element

	// guideRev and subRev are generation counters projected into w.player so
	// EPG and caption consumers refresh without remounting the rest of the
	// chrome. They advance whenever the canonical guide or cue data changes.
	guideRev                   uint64
	subRev                     uint64
	adjustFocusPending         bool
	catchupEndedHandled        bool
	catchupEndedReqID          uint64
	catchupEndedVP             *ui.VideoPlayer
	chrome                     playerChromeState
	lastPointerWasInside       bool
	lastPointerX, lastPointerY float32
	keyWasDown                 bool
	shortExitTimeout           bool
	volumeDragging             bool
	volumeUnityStop            bool
	controlsHovered            bool
	hoverEligible              bool

	// Phase 3 polish: smooth 180 ms HUD/dock fade and the transient gesture OSD
	// shared by wheel volume, mute, speed and audio-delay changes.
	controlsFade  playerControlsFadeState
	gestureOSD    playerGestureOSD
	wheelVolAccum playerWheelVolumeAccumulator
	wheelChAccum  playerWheelChannelAccumulator

	// Tier-2 player controls: numeric channel zap, the floating picture/color
	// adjust card and the session-local A-B loop (seconds; negative A is
	// unset). None of it is persisted.
	channelZap           playerChannelZapBuffer
	channelZapTarget     playerChannelZapTarget
	channelZapError      string
	channelZapOK         bool
	channelZapErrorUntil time.Time
	videoAdjustOpen      bool
	abLoopA              float64
	abLoopB              float64

	canvasDismissedVideoAdjust bool

	// Loop handoff bookkeeping: one replay/advance per loadReqID, so a stream
	// that keeps reporting "ended" cannot spin the frame clock.
	singleLoopReqID   uint64
	singleLoopHandled bool
	listLoopReqID     uint64
	nativeLoopReqID   uint64
	nativeLoopFile    bool
	// A drawn menu builds on each pass until it is dismissed.
	openMenuActive bool
	gearMenuOpen   bool
	relayChrome    relayWindowChrome

	nativePictureRetained bool // Paused picture held while a replacement load starts.
	nativeHLSProbe        *nativeHLSProbe
	nativeHLSCancel       context.CancelFunc
	nativeHLS             nativeHLSState
	dlnaReplayGuard       *dlnaGuardProxy

	// Ephemeral browser→player session cookies. They belong to one handoff and
	// live only in memory: never in the channel, the playback history or a backup.
	browserCookies   *browserPlaybackCookieJar
	browserCookieKey string

	// Native in-process backend telemetry helpers (appleplayer / libmpv).
	nativeSpeedTracker  nativeSpeedTracker
	nativeStallDetector nativeLiveStallDetector
	nativeSubBridge     nativeSubtitleBridge
	subCuesGen          uint64 // Cue timing and slice changes. Translations leave the index intact.
	subCueIDs           []uint64
	subCueIDsFirst      *subtitle.Cue
	nextSubCueID        uint64
	// subCueInFlight publishes the live session's cue-translation in-flight
	// counter. Each session owns a separate atomic.Int32 allocation and a
	// worker captures the exact one that was live when it spawned, releasing
	// only that captured counter. resetPlayerSessionState swaps in a brand-new
	// counter, so a retired worker can never decrement the next session's
	// count at any goroutine interleaving: there is no read-check-then-decrement
	// window on a shared counter left to race.
	subCueInFlight              playerCueInFlightCounter
	nativePausedBeforeBuffering bool
	nativeFirstFrameShownReqID  uint64

	// Player-window aspect fit bookkeeping. channelFitGen advances only on an
	// explicit channel open/switch; fittedChannelFitGen records the selection
	// whose one opt-in aspect fit already ran, so reconnects, retries and
	// backend handovers can never resize the window again.
	channelFitGen       uint64
	fittedChannelFitGen uint64

	// probedSubtitleTracks retains FFprobe's own subtitle list (container
	// order) for the current load. applyNativeProbeMetrics merges the engine's
	// (possibly reordered) track list into metrics.SubtitleTracks, but FFmpeg
	// extraction ordinals index the container's subtitle streams, so the
	// retained copy is what embeddedSubtitleExtractIndex must resolve against.
	probedSubtitleTracks []player.TrackItem

	// Embedded-subtitle extraction bookkeeping. Native telemetry and FFprobe
	// can discover tracks in either order, and either list may be reordered.
	//
	// subEmbedGen invalidates callbacks (cue batches, failure restores) from a
	// superseded extraction: a stop, a track switch, or the restart that a
	// late FFprobe result triggers. subExtractIdx is the FFmpeg subtitle
	// ordinal the running extraction reads (-1 when none), so a late probe
	// that resolves the selected engine track to a different container
	// ordinal restarts the extractor instead of translating the wrong stream.
	// subExtractReq remembers that extraction's media request so the restart
	// reopens the exact same stream, headers, and proxy.
	subEmbedGen   uint64
	subExtractIdx int
	subExtractReq embeddedSubtitleExtractRequest
	// subEmbedFailureKey/Hit memoize an extraction request that ended with no
	// cues. The snapshot emitted by the native restore must not restart the
	// same request, or the restore/emit feedback would loop. The key carries
	// the FFmpeg subtitle ordinal that failed too: a probe that later resolves
	// the selected track to a different container ordinal is a different
	// request and must be allowed to retry. A user action that may retry
	// (track switch, translation toggle, new load) bumps subGen or loadReqID
	// and releases the memo.
	subEmbedFailureKey embeddedSubtitleFailureKey
	subEmbedFailureHit bool
	// subEmbedSelectKey/Issued memoize a native selection issued by the
	// fallback paths. macOS emits a snapshot for every SelectSubtitleTrack, so
	// re-issuing the same selection from that snapshot would loop; the key
	// carries the surface, engine, and backend track id so a KSPlayer →
	// AVPlayer handover (same load and menu index, different engine and id)
	// still gets its own selection, and mpv — which reports sid=auto as
	// Selected while sub-visibility is still off — gets the one call that
	// actually turns captions on.
	subEmbedSelectKey    embeddedSubtitleSelectionKey
	subEmbedSelectIssued bool
	// bitrateTracker smooths the native backend's raw video-bitrate estimate so
	// the HUD 码率 never jitters at snapshot cadence; displayBitrateBps is the
	// value both the HUD and the Info drawer read.
	bitrateTracker    nativeBitrateTracker
	displayBitrateBps int64

	// FusionSync drift measurement, refreshed by the live Step tick and shown by
	// the calibration card and the Info drawer. Cleared on channel switch and
	// whenever the fusion engine goes away.
	fusionDriftMs int
	// FusionSync calibration overlay bindings: the draft offset, the measured
	// drift and the save error render through these so a -100/+100/归零 click or
	// an arrow key updates the card in place.
	fusionCalDraftSig *ui.Signal[int]
	fusionDriftSig    *ui.Signal[int]
	fusionCalErrSig   *ui.Signal[string]
	// playerCompanionTelemetry/companionRev feed the Info and Cast companion
	// bodies: the revision advances whenever their snapshot changes.
	companionTelemetry playerCompanionTelemetry
	companionRev       uint64
	companionRevSig    *ui.Signal[uint64]
	// castBannerKey/castBannerSig gate only the Cast panel's warning/error
	// banners. They are separate from companionRev so a status text update
	// remounts the banners instead of the whole panel and its sliders.
	castBannerKey string
	castBannerSig *ui.Signal[string]
	// castStructKey/castStructSig mirror playerCastStructureKey (minus the
	// window-local resolvedLang) so every cast structural change — including a
	// same-duration trackGen advance, a device list rename/swap, a route
	// switch, or a preloadable change — wakes both the Cast companion window
	// and the in-window Cast modal without drifting behind companionRev or
	// playerChromeKey.
	castStructKey playerCastStructureKey
	castStructSig *ui.Signal[playerCastStructureKey]

	// Seek drag state: the slider owns the progress value while the pointer is
	// down, live seeks are throttled, and the final target commits on release.
	seekDragging bool
	seekDragAt   time.Time

	// Volume persistence debounce: applyPlayerAudio marks the dirty flag and the
	// render loop writes the persisted playback volume once the user stops
	// adjusting, instead of writing SQLite on every scroll tick / drag frame.
	volumePersistDirty bool
	volumePersistAt    time.Time
	volumePersistValue float64

	// Effective playback engine evidence for the Auto 2 FFmpeg dedupe.
	lastRelayMode     string
	lastTranscodeMode bool

	// A new playback request supersedes any pending default-IINA handoff.
	externalHandoffSeq          uint64
	testOffloadedExternalLaunch func(player.ExternalPlayerKind, string) error
	playbackRecoveryDeferred    bool
	routeSpeedCancel            context.CancelFunc
	// routeProbeRev advances when a manual route speed test starts or one of
	// its probes settles, so the chrome remounts and the drawer's latency
	// badges follow the probe manager.
	routeProbeRev uint64

	// Live playback stall detector: recovers when a live stream stops advancing
	// mid-playback (e.g. upstream stall or dropped CDN segment).
	liveStallPos         time.Duration
	liveStallSince       time.Time
	relayProgressSince   time.Time
	liveStallReqID       uint64
	lastStallReconnectAt time.Time
	liveStallReconnects  int
	// lastLiveEOFReconnectAt throttles the single clean reconnect performed when
	// a live native stream reports EOF, before the engine fallback ladder runs.
	lastLiveEOFReconnectAt time.Time

	// APTV Ch. 6.5 ChannelInfoView fixed-interval (1s) sliding-window network
	// speed sampler so the HUD readout updates calmly once per second instead
	// of jittering at 60 FPS on every video frame.
	speedSampler      netx.SpeedSampler
	speedSampleSess   *player.Session
	speedLastSampleAt time.Time
	speedDisplayBps   float64
	speedReadoutBps   float64
	speedReadoutText  string

	// FusionSync dual-ready startup gate: a split-audio fusion attach keeps both
	// players paused until each reports ready (or the timeout expires) so audio
	// never races ahead of the first decoded video frame.
	fusionSyncHoldActive        bool
	fusionSyncHoldSince         time.Time
	fusionAudioPausedAtVideoEOF bool
	fusionAudioStoppedAtEOF     bool

	// Floating FusionSync calibration overlay on the player canvas. The draft
	// offset is what ← / → adjust; only Enter commits it to the channel row.
	fusionCalOpen     bool
	fusionCalDraftMs  int
	fusionCalOrigMs   int
	fusionCalSaveErr  string
	fusionCalHoldAt   time.Time // first press of the current hold
	fusionCalHoldLast time.Time // most recent repeat, to detect a broken hold
	fusionCalHoldDir  int

	// Cached EPG day strip & effective stops, rebuilt only when the lookup changes.
	epgFilterKey       playerEPGFilterKey
	epgFilteredIndices []int
	epgCacheResult     *epg.LookupResult
	epgCacheLen        int
	epgCacheLang       i18n.Lang
	epgCacheZone       *time.Location
	epgRowTimes        []epgRowTimeLabels
	epgCacheToday      string
	lastLiveEPGRequest time.Time
	epgDays            []epgDayMeta
	epgEffStops        []time.Time
	// Programme indices bucketed by local day, so the drawer renders only the
	// selected day's rows instead of rescanning the whole guide every frame.
	epgDayBuckets map[string][]int
	// liveEPGResult is today's live guide, kept apart from epgResult (which
	// the drawer swaps to whatever DIYP day the user browses). The HUD, the
	// subtitle context and the desktop Now Playing card read the live one, so
	// browsing a past day never blanks the current programme.
	liveEPGResult *epg.LookupResult
	epgLiveDay    string
	// The displayed result of a date-specific lookup covers only this day,
	// even when it includes fragments of programmes from neighbouring days.
	epgFetchedDay string
	// epgSelectedDate pins a past civil day requested from a DIYP guide (zero =
	// today / the normal live lookup). DIYP returns one day per request, so the
	// drawer's backfill calendar must remember which day is loaded.
	epgSelectedDate time.Time
	// epgSourcesDIYPAvailable records whether the resolved EPG sources for the
	// current channel include a DIYP endpoint, so the drawer can always show
	// its backfill calendar without re-resolving sources on every frame.
	epgSourcesDIYPAvailable bool
	// epgRouteUsedDIYP sticks for the current channel/route once any lookup on
	// it actually returned a DIYP schedule. DIYP serves one day per request and
	// a past backfill day with no programmes reports UsedDIYP=false, so the
	// latest result alone would hide the seven-day strip (and with it the way
	// back to Today). Only a channel/route change resets this evidence.
	epgRouteUsedDIYP bool

	// Cached filtered channel list for the virtualized playlist drawer.
	playlistRev    uint64
	chListCacheKey playerChannelListKey
	chListVisible  []int
	chListFilter   string
	chListSearch   []pagesLoweredChannel

	// Floating subtitle position adjustment mode. Adjustments live in a draft
	// tied to the display mode the user started from; persisted settings only
	// change on Save, so Cancel never restores the wrong surface's coordinates.
	subAdjustMode            bool
	subAdjustDraftFullScreen bool
	subAdjustDraftX          float64
	subAdjustDraftY          float64

	// Translation failure surfaced alongside the original caption. Kept apart
	// from subStatus so an ASR line tick never wipes the warning.
	subTransError string

	// The cached primary route shares the channel map. Only a replacement map
	// or a changed subchannel payload requires rebuilding the route list.
	routeFailoverHops     int
	routeZeroProgressHops int
	routesCachePayload    string
	routesCachePtr        uintptr
	routesCache           []model.Channel

	// Tracks whether the current explicit audio track selection originated on
	// an in-process native surface so native-to-relay restarts revalidate the
	// ordinal against FFmpeg's input instead of silently muting 1-track streams.
	audioTrackFromNative bool

	// Decoder/engine settings snapshot for the current load so changing decoder
	// preferences clears nativeFallbackToRelay on reload.
	lastDecoderSettings    playerDecoderSettingsKey
	decoderSettingsTracked bool

	// Per-store-epoch cache for savedFusionAudioOffsetMs so repeated UI rebuilds
	// and route syncs do not query SQLite synchronously on the UI thread.
	fusionOffsetCacheStore *store.Store
	fusionOffsetCacheEpoch uint64
	fusionOffsetCache      map[string]fusionOffsetCacheEntry

	// First playhead sample of the current load, used to distinguish a route
	// that genuinely advances from one that merely keeps reporting the same
	// non-zero position. Failover budgets are only refilled after a later
	// sample on that same load moves past this baseline.
	progressBaseline      time.Duration
	progressBaselineReqID uint64
	progressBaselineSet   bool

	// Ephemeral browser handoff jar binding: the identity of the channel (and
	// the open) the jar was claimed for. A jar that was already claimed never
	// follows a later open, even one sharing the exact same stream URL.
	browserCookieIdentity string
	browserCookieSeen     *browserPlaybackCookieJar
	// browserCookieRegJar/browserCookieRegIdentity record the channel identity
	// a fresh jar was registered for. A distinct channel that happens to share
	// the stream URL (and fusion audio URL) must not claim it on its first open.
	browserCookieRegJar      *browserPlaybackCookieJar
	browserCookieRegIdentity string

	// browserHandoffFallback, when set, owns the built-in fallback of one
	// offloaded browser handoff: the router calls it with the launch outcome
	// and its own validation values instead of opening the fallback itself.
	browserHandoffFallback browserHandoffRouterFallback

	// In-flight player video screenshot capture guard (reset on completion,
	// error, and player window close).
	screenshotBusy      bool
	screenshotRequestID uint64
	screenshotCancel    context.CancelFunc

	// browserHandoffMuteWaits lists the pending browser handoff mute tokens
	// that wait for a player load's startup or terminal failure; the mutex
	// guards it because a launch callback may resolve a token off the thread
	// that registered it. browserHandoffLoadStarted is the last load that
	// confirmed startup, so a token registered after a synchronous attach still
	// resolves as a success.
	browserHandoffMuteMu      sync.Mutex
	browserHandoffMuteWaits   []browserHandoffMuteWait
	browserHandoffLoadStarted uint64

	// Tracks a pending libmpv EOF replay so an unloaded EOF file falls back to
	// reopening cleanly instead of remaining stuck at EOF.
	libmpvReplayPendingReqID uint64
	libmpvReplayAt           time.Time

	// Player sleep timer ("定时关闭"): stops playback cleanly once the deadline
	// expires or the active EPG programme ends.
	sleepTimerDeadline      time.Time
	sleepTimerAtProgramEnd  bool
	sleepTimerPresetMinutes int
	sleepTimerProgramStart  time.Time
	sleepTimerProgramTitle  string
	sleepTimerCancel        func()
	sleepTimerGeneration    uint64
}

type playerDecoderSettingsKey struct {
	defaultPlayer         string
	enhancedSystemPlayer  bool
	hardwareDecode        bool
	autoDeinterlace       bool
	deinterlaceDoubleRate bool
	forceAVSync           bool
	secondOpen            bool
}

type fusionOffsetCacheEntry struct {
	offset int
	found  bool
}

var (
	playerExtraMu    sync.Mutex
	playerExtraByApp = make(map[weak.Pointer[app]]*playerExtraState)

	// stopPlayerRelaySession ends a player relay from the UI thread. It defaults
	// to the non-blocking StopAsync so a channel switch never waits on FFmpeg
	// teardown; tests replace it to prove the UI path never calls Stop().
	stopPlayerRelaySession = func(s *player.Session) {
		if s != nil {
			s.StopAsync()
		}
	}

	// openEPGCalendarFile opens an exported .ics file with the OS calendar app.
	// Overridable in tests so unit tests never launch Calendar.app.
	openEPGCalendarFile = epg.OpenICSFile
)

func (a *app) playerExtra() *playerExtraState {
	wp := weak.Make(a)
	playerExtraMu.Lock()
	defer playerExtraMu.Unlock()
	st := playerExtraByApp[wp]
	if st == nil {
		st = &playerExtraState{abLoopA: -1, abLoopB: -1}
		playerExtraByApp[wp] = st
		runtime.AddCleanup(a, func(key weak.Pointer[app]) {
			playerExtraMu.Lock()
			delete(playerExtraByApp, key)
			playerExtraMu.Unlock()
		}, wp)
	}
	return st
}

// clearPlayerExtra retires the session's mutable player state. The state object
// survives and is reset in place: the player window and its companion windows
// may stay mounted across a session close (a DLNA-received session ending, an
// external-player handoff), and their shortcut closures and element refs are
// bound to the same *playerExtraState. Deleting the map entry here would leave
// every one of them writing into a detached copy while a fresh playerExtra()
// object drove the next session.
func (a *app) clearPlayerExtra() {
	wp := weak.Make(a)
	playerExtraMu.Lock()
	ex := playerExtraByApp[wp]
	playerExtraMu.Unlock()
	if ex == nil {
		return
	}
	// The relay window chrome belongs to the OS window, not the session: put
	// its opacity back before its bookkeeping is discarded.
	ex.relayChrome.restore(a.player.fullScreen)
	ex.resetPlayerSessionState()
	a.syncPlayerCastStructure()
}

// resetPlayerSessionState returns every per-session field to its starting
// value in place. Window-bound refs and signals (the channel-filter and EPG
// search elements, the FusionSync calibration bindings, and companionRevSig)
// are deliberately kept: mounted chrome still reads them, and replacing them
// would strand bindings that the retained windows hold. The revision counters
// that gate async work (guideRev, subRev, playlistRev, channelFitGen,
// externalHandoffSeq, routeProbeRev, subCuesGen, subEmbedGen, nextSubCueID,
// the cue-worker generation and sleepTimerGeneration) only ever move forward:
// zeroing one would let a callback or worker from the retired session look
// current again.
func (ex *playerExtraState) resetPlayerSessionState() {
	ex.playlistTrustedLocal = nil
	ex.filterFocused = false
	ex.epgSearchQuery = ""
	ex.adjustFocusPending = false
	ex.catchupEndedHandled = false
	ex.catchupEndedReqID = 0
	ex.catchupEndedVP = nil
	ex.chrome = playerChromeState{}
	ex.lastPointerWasInside = false
	ex.lastPointerX, ex.lastPointerY = 0, 0
	ex.keyWasDown = false
	ex.shortExitTimeout = false
	ex.volumeDragging = false
	ex.volumeUnityStop = false
	ex.controlsHovered = false
	ex.hoverEligible = false
	ex.controlsFade = playerControlsFadeState{}
	ex.gestureOSD = playerGestureOSD{}
	ex.wheelVolAccum = playerWheelVolumeAccumulator{}
	ex.wheelChAccum = playerWheelChannelAccumulator{}
	ex.channelZap = playerChannelZapBuffer{}
	ex.channelZapTarget = playerChannelZapTarget{}
	ex.channelZapError = ""
	ex.channelZapOK = false
	ex.channelZapErrorUntil = time.Time{}
	ex.videoAdjustOpen = false
	ex.abLoopA, ex.abLoopB = -1, -1
	ex.canvasDismissedVideoAdjust = false
	ex.singleLoopReqID = 0
	ex.singleLoopHandled = false
	ex.listLoopReqID = 0
	ex.nativeLoopReqID = 0
	ex.nativeLoopFile = false
	ex.openMenuActive = false
	ex.gearMenuOpen = false
	ex.relayChrome = relayWindowChrome{}
	ex.nativePictureRetained = false
	if ex.nativeHLSCancel != nil {
		ex.nativeHLSCancel()
		ex.nativeHLSCancel = nil
	}
	ex.nativeHLSProbe = nil
	ex.nativeHLS = nativeHLSState(0)
	if ex.dlnaReplayGuard != nil {
		ex.dlnaReplayGuard.stop()
		ex.dlnaReplayGuard = nil
	}
	ex.browserCookies = nil
	ex.browserCookieKey = ""
	ex.nativeSpeedTracker = nativeSpeedTracker{}
	ex.nativeStallDetector = nativeLiveStallDetector{}
	ex.nativeSubBridge = nativeSubtitleBridge{}
	ex.subCuesGen++
	ex.subCueIDs = nil
	ex.subCueIDsFirst = nil
	ex.nextSubCueID++
	// Retire the session's cue-translation slots wholesale: workers spawned by
	// this session hold the old counter and can only release into it.
	ex.subCueInFlight.retire()
	ex.nativePausedBeforeBuffering = false
	ex.nativeFirstFrameShownReqID = 0
	ex.probedSubtitleTracks = nil
	ex.subEmbedGen++
	ex.subExtractIdx = -1
	ex.subExtractReq = embeddedSubtitleExtractRequest{}
	ex.subEmbedFailureKey = embeddedSubtitleFailureKey{}
	ex.subEmbedFailureHit = false
	ex.subEmbedSelectKey = embeddedSubtitleSelectionKey{}
	ex.subEmbedSelectIssued = false
	ex.bitrateTracker = nativeBitrateTracker{}
	ex.displayBitrateBps = 0
	ex.fusionDriftMs = 0
	ex.companionTelemetry = playerCompanionTelemetry{}
	ex.seekDragging = false
	ex.seekDragAt = time.Time{}
	ex.volumePersistDirty = false
	ex.volumePersistAt = time.Time{}
	ex.volumePersistValue = 0
	ex.lastRelayMode = ""
	ex.lastTranscodeMode = false
	// A handoff or fallback spawned for the retired session must not match a
	// request queued after this reset.
	ex.externalHandoffSeq++
	ex.playbackRecoveryDeferred = false
	if ex.routeSpeedCancel != nil {
		ex.routeSpeedCancel()
		ex.routeSpeedCancel = nil
	}
	ex.liveStallPos = 0
	ex.liveStallSince = time.Time{}
	ex.relayProgressSince = time.Time{}
	ex.liveStallReqID = 0
	ex.lastStallReconnectAt = time.Time{}
	ex.liveStallReconnects = 0
	ex.lastLiveEOFReconnectAt = time.Time{}
	// netx.SpeedSampler carries a mutex: reset it in place rather than
	// assigning a zero value (which go vet rejects as a lock copy).
	ex.speedSampler.Reset()
	ex.speedSampleSess = nil
	ex.speedLastSampleAt = time.Time{}
	ex.speedDisplayBps = 0
	ex.speedReadoutBps = 0
	ex.speedReadoutText = ""
	ex.fusionSyncHoldActive = false
	ex.fusionSyncHoldSince = time.Time{}
	ex.fusionAudioPausedAtVideoEOF = false
	ex.fusionAudioStoppedAtEOF = false
	ex.fusionCalOpen = false
	ex.fusionCalDraftMs = 0
	ex.fusionCalOrigMs = 0
	ex.fusionCalSaveErr = ""
	ex.fusionCalHoldAt = time.Time{}
	ex.fusionCalHoldLast = time.Time{}
	ex.fusionCalHoldDir = 0
	ex.epgFilterKey = playerEPGFilterKey{}
	ex.epgFilteredIndices = nil
	ex.epgCacheResult = nil
	ex.epgCacheLen = 0
	ex.epgCacheLang = ""
	ex.epgCacheZone = nil
	ex.epgRowTimes = nil
	ex.epgCacheToday = ""
	ex.lastLiveEPGRequest = time.Time{}
	ex.epgDays = nil
	ex.epgEffStops = nil
	ex.epgDayBuckets = nil
	ex.liveEPGResult = nil
	ex.epgLiveDay = ""
	ex.epgFetchedDay = ""
	ex.epgSelectedDate = time.Time{}
	ex.epgSourcesDIYPAvailable = false
	ex.epgRouteUsedDIYP = false
	ex.invalidateChannelList()
	ex.subAdjustMode = false
	ex.subAdjustDraftFullScreen = false
	ex.subAdjustDraftX = 0
	ex.subAdjustDraftY = 0
	ex.subTransError = ""
	ex.routeFailoverHops = 0
	ex.routeZeroProgressHops = 0
	ex.routesCachePayload = ""
	ex.routesCachePtr = 0
	ex.routesCache = nil
	ex.audioTrackFromNative = false
	ex.lastDecoderSettings = playerDecoderSettingsKey{}
	ex.decoderSettingsTracked = false
	ex.fusionOffsetCacheStore = nil
	ex.fusionOffsetCacheEpoch = 0
	ex.fusionOffsetCache = nil
	ex.progressBaseline = 0
	ex.progressBaselineReqID = 0
	ex.progressBaselineSet = false
	ex.browserCookieIdentity = ""
	ex.browserCookieSeen = nil
	ex.browserCookieRegJar = nil
	ex.browserCookieRegIdentity = ""
	ex.browserHandoffFallback = nil
	ex.screenshotBusy = false
	ex.screenshotRequestID = 0
	if ex.screenshotCancel != nil {
		ex.screenshotCancel()
		ex.screenshotCancel = nil
	}
	ex.browserHandoffMuteMu.Lock()
	ex.browserHandoffMuteWaits = nil
	ex.browserHandoffLoadStarted = 0
	ex.browserHandoffMuteMu.Unlock()
	ex.libmpvReplayPendingReqID = 0
	ex.libmpvReplayAt = time.Time{}
	if ex.sleepTimerCancel != nil {
		ex.sleepTimerCancel()
		ex.sleepTimerCancel = nil
	}
	ex.sleepTimerDeadline = time.Time{}
	ex.sleepTimerAtProgramEnd = false
	ex.sleepTimerPresetMinutes = 0
	ex.sleepTimerProgramStart = time.Time{}
	ex.sleepTimerProgramTitle = ""
	// The generation is a monotonic stale-callback guard, never a value to
	// restart: an expiry callback armed before this reset must not match the
	// next session's timer even when that timer was just armed.
	ex.sleepTimerGeneration++
	// Advance the companion revision so a retained Info/Cast window repaints
	// the retired session instead of printing its last snapshot.
	ex.companionRev++
	if ex.companionRevSig != nil {
		ex.companionRevSig.Set(ex.companionRev)
	}
}

// playerCueInFlightCounter is the live session's cue-translation in-flight
// counter behind an atomic pointer. The counter is replaced, never reset in
// place: resetPlayerSessionState installs a brand-new atomic.Int32, and every
// worker releases the exact counter it captured when it spawned. The swap goes
// through the atomic pointer so a release queued on any goroutine can never
// observe a half-updated counter or touch another session's count.
type playerCueInFlightCounter struct {
	ptr atomic.Pointer[atomic.Int32]
}

// current returns the live counter, allocating the first one on demand so a
// zero-value playerExtraState reads zero without a constructor step. The
// compare-and-swap makes concurrent first reads share one counter.
func (c *playerCueInFlightCounter) current() *atomic.Int32 {
	if p := c.ptr.Load(); p != nil {
		return p
	}
	fresh := new(atomic.Int32)
	if c.ptr.CompareAndSwap(nil, fresh) {
		return fresh
	}
	return c.ptr.Load()
}

// Load reports the live session's in-flight count.
func (c *playerCueInFlightCounter) Load() int32 { return c.current().Load() }

// retire installs a brand-new zero counter, abandoning the old one to the
// workers that still hold it.
func (c *playerCueInFlightCounter) retire() { c.ptr.Store(new(atomic.Int32)) }

// currentSubCueInFlight returns the in-flight counter of the live session. A
// cue-translation worker must capture this pointer as it spawns and release
// that exact counter: a session close installs a fresh counter, so a worker
// retired at any point can only ever decrement its own session's count.
func (ex *playerExtraState) currentSubCueInFlight() *atomic.Int32 {
	return ex.subCueInFlight.current()
}

// releasePlayerCueTranslationWorker frees one cue-translation in-flight slot
// on the exact per-session counter the worker captured at spawn. A session
// close swapped in a new counter, so a retired worker never touches the next
// session's count; the compare-and-swap clamp keeps a double release from ever
// driving its own count negative.
func releasePlayerCueTranslationWorker(counter *atomic.Int32) {
	if counter == nil {
		return
	}
	for {
		n := counter.Load()
		if n <= 0 {
			return
		}
		if counter.CompareAndSwap(n, n-1) {
			return
		}
	}
}

// On macOS the relay video has no ApplePlayerView attached to the window.
type relayWindowChrome struct {
	window     *mygo.Window
	opacity    float32
	fullscreen bool
}

var applyRelayWindowChrome func(*mygo.Window, float32) bool

func (s *relayWindowChrome) sync(window *mygo.Window, opacity float32, fullscreen bool) {
	target := relayWindowChrome{window: window, opacity: opacity, fullscreen: fullscreen}
	if *s == target {
		return
	}
	if window != nil && (window.IsDestroyed() || !applyRelayWindowChrome(window, opacity)) {
		return
	}
	*s = target
}

func (s *relayWindowChrome) restore(fullscreen bool) {
	// The native surface can deduplicate a show request while the relay's
	// opacity and hidden state are still applied to the actual buttons.
	if s.window != nil && s.opacity < 1 {
		s.sync(s.window, 1, fullscreen)
	}
	*s = relayWindowChrome{}
}

// The UI clock owns the deadline. Input handlers may run between frames, so
// they signal activity and the next build timestamps it on that same clock.
type playerChromeState struct {
	deadline    time.Time
	interaction bool
	hidden      bool
	reqID       uint64
	fullscreen  bool
	native      bool
}

type playerChromeInput struct {
	ready, held, hovered, manual, outside bool
}

// update returns the time to the next visibility transition. A zero deadline
// means that auto-hide is suspended; releasing the last hold starts a full timeout.
func (s *playerChromeState) update(now time.Time, input playerChromeInput) time.Duration {
	interacted := s.interaction
	s.interaction = false
	switch {
	case !input.ready || input.held:
		s.deadline = time.Time{}
		s.hidden = false
	case input.manual:
		s.deadline = time.Time{}
		s.hidden = true
	case input.hovered:
		s.deadline = time.Time{}
		s.hidden = false
	default:
		if s.deadline.IsZero() || interacted {
			s.deadline = now.Add(playerControlsIdleTimeout)
		}
		if exit := now.Add(playerControlsExitDelay); input.outside && exit.Before(s.deadline) {
			s.deadline = exit
		}
		remaining := s.deadline.Sub(now)
		s.hidden = remaining <= 0
		return max(remaining, 0)
	}
	return 0
}

func (a *app) notePlayerInteraction() {
	a.playerExtra().chrome.interaction = true
}

// nativePlaybackEngineName names the built-in native playback backend shown in
// the capability pills and transport card, gated by the running OS.
func nativePlaybackEngineName() string {
	switch runtime.GOOS {
	case "darwin":
		return "AVPlayer"
	case "linux", "windows":
		return "libmpv"
	default:
		return "GStreamer"
	}
}

// nativePlayerEngineDisplayName returns just the engine name ("KSPlayer",
// "AVPlayer", "libmpv") from a backend snapshot, without the " · 硬解/软解"
// suffix. The Info drawer shows the decode mode in its own row, so the engine
// row must not repeat it.
func nativePlayerEngineDisplayName(engine string) string {
	name := strings.TrimSpace(engine)
	switch {
	case strings.EqualFold(name, "ksplayer"):
		return "KSPlayer"
	case strings.EqualFold(name, "avplayer"):
		return "AVPlayer"
	case strings.EqualFold(name, "mpv"), strings.EqualFold(name, "libmpv"):
		return "libmpv"
	default:
		return name
	}
}

func (a *app) subtitleFontSizesForFullscreen(isFullscreen bool) (main, orig float32) {
	mainRaw, origRaw := a.settings.subMainFontSize, a.settings.subOrigFontSize
	if isFullscreen {
		if a.settings.subMainFontSizeFullscreen > 0 {
			mainRaw = a.settings.subMainFontSizeFullscreen
		}
		if a.settings.subOrigFontSizeFullscreen > 0 {
			origRaw = a.settings.subOrigFontSizeFullscreen
		}
	}
	return float32(max(10, min(150, int(mainRaw)))), float32(max(10, min(150, int(origRaw))))
}

func clampFloatingSubtitleCenter(x, y float64) (float64, float64) {
	return min(0.9, max(0.1, x)), min(0.95, max(0.1, y))
}

// floatingSubtitleDefaultCenter returns the built-in center for a playback surface.
func floatingSubtitleDefaultCenter(fullScreen bool) (float64, float64) {
	if fullScreen {
		return 0.5, 0.88
	}
	return 0.5, 0.85
}

// floatingSubtitleCenter returns the floating caption center currently being
// edited, falling back to the stored value of the active playback surface when
// no position adjustment is in progress.
func (a *app) floatingSubtitleCenter() (float64, float64) {
	ex := a.playerExtra()
	if ex.subAdjustMode {
		return clampFloatingSubtitleCenter(ex.subAdjustDraftX, ex.subAdjustDraftY)
	}
	defX, defY := floatingSubtitleDefaultCenter(a.player.fullScreen)
	x, y := a.settings.subFloatCenterX, a.settings.subFloatCenterY
	if a.player.fullScreen {
		x, y = a.settings.subFloatFullCenterX, a.settings.subFloatFullCenterY
	}
	if x <= 0 {
		x = defX
	}
	if y <= 0 {
		y = defY
	}
	return clampFloatingSubtitleCenter(x, y)
}

func (a *app) setFloatingSubtitleCenter(x, y float64) {
	x, y = clampFloatingSubtitleCenter(x, y)
	if a.player.fullScreen {
		a.settings.subFloatFullCenterX = x
		a.settings.subFloatFullCenterY = y
		return
	}
	a.settings.subFloatCenterX = x
	a.settings.subFloatCenterY = y
}

// floatingSubtitlesActive reports whether captions render on the draggable
// floating surface: the saved preference, or an in-progress position adjustment
// previewing that surface without mutating the preference.
func (a *app) floatingSubtitlesActive() bool {
	return a.settings.subFloating || a.playerExtra().subAdjustMode
}

// beginSubtitlePositionAdjust enters the compact caption position adjust mode.
// The starting display surface is recorded with the draft, so a later Save
// writes the coordinates to the surface the user actually edited. The floating
// preference itself is untouched until Save commits it.
func (a *app) beginSubtitlePositionAdjust() {
	a.cancelFusionCalibrationOverlay()
	ex := a.playerExtra()
	x, y := a.floatingSubtitleCenter()
	ex.subAdjustMode = true
	ex.adjustFocusPending = true
	ex.subAdjustDraftFullScreen = a.player.fullScreen
	ex.subAdjustDraftX = x
	ex.subAdjustDraftY = y
	a.notePlayerInteraction()
}

// nudgeFloatingSubtitleCenter moves the floating caption by dx/dy fractions.
// While adjusting, only the draft moves; persisted settings stay untouched.
func (a *app) nudgeFloatingSubtitleCenter(dx, dy float64) {
	ex := a.playerExtra()
	if ex.subAdjustMode {
		ex.subAdjustDraftX, ex.subAdjustDraftY = clampFloatingSubtitleCenter(ex.subAdjustDraftX+dx, ex.subAdjustDraftY+dy)
		a.notePlayerInteraction()
		return
	}
	x, y := a.floatingSubtitleCenter()
	a.setFloatingSubtitleCenter(x+dx, y+dy)
	a.notePlayerInteraction()
}

// saveSubtitlePositionAdjust commits the draft to the surface the adjustment
// started on and leaves the mode. Saving an adjusted position is the explicit
// opt-in for floating captions, so the preference changes only here.
func (a *app) saveSubtitlePositionAdjust() {
	ex := a.playerExtra()
	x, y := clampFloatingSubtitleCenter(ex.subAdjustDraftX, ex.subAdjustDraftY)
	if ex.subAdjustDraftFullScreen {
		a.settings.subFloatFullCenterX = x
		a.settings.subFloatFullCenterY = y
	} else {
		a.settings.subFloatCenterX = x
		a.settings.subFloatCenterY = y
	}
	ex.subAdjustMode = false
	a.settings.subFloating = true
	_ = a.persistUIState()
	a.publishUI(changeSettings | changePlayerChrome)
}

// cancelSubtitlePositionAdjust discards the draft and leaves the mode. Persisted
// coordinates and the floating preference were never mutated, so both surfaces
// keep their saved positions and closing the player mid-adjust changes nothing.
func (a *app) cancelSubtitlePositionAdjust() {
	a.playerExtra().subAdjustMode = false
}

// resetFloatingSubtitlePosition restores the built-in center of the draft or
// saves it for the current surface when no adjustment is in progress.
func (a *app) resetFloatingSubtitlePosition() {
	ex := a.playerExtra()
	if ex.subAdjustMode {
		ex.subAdjustDraftX, ex.subAdjustDraftY = floatingSubtitleDefaultCenter(ex.subAdjustDraftFullScreen)
		a.notePlayerInteraction()
		return
	}
	defX, defY := floatingSubtitleDefaultCenter(a.player.fullScreen)
	a.setFloatingSubtitleCenter(defX, defY)
	_ = a.persistUIState()
	a.publishUI(changeSettings | changePlayerChrome)
}

// streamSchemeRequiresFFmpeg reports whether the URL scheme can only be played
// through the FFmpeg relay pipeline on every desktop backend.
func streamSchemeRequiresFFmpeg(raw string) bool {
	return player.StreamSchemeRequiresFFmpeg(raw)
}

type localFileLaunchContext uint8

const (
	localFileLaunchBuiltIn localFileLaunchContext = iota
	localFileLaunchDefaultExternal
	localFileLaunchExplicitExternal
	localFileLaunchSplit
)

const remoteLocalPlaybackError = "远程直播源不允许访问本地文件路径"

// isExternalRemoteStreamURL matches internal/player/external.go's remoteStreamPrefixes
// so every target LaunchExternalPlayer treats as a local file goes through the origin guard.
func isExternalRemoteStreamURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{
		"http://",
		"https://",
		"rtsp://",
		"rtsps://",
		"rtmp://",
		"rtmps://",
		"udp://",
		"rtp://",
		"mms://",
		"mmsh://",
		"mmst://",
		"srt://",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// isBuiltInNetworkStreamURL reports whether raw carries a network stream scheme
// supported by the built-in relay/FFmpeg pipeline (as opposed to file:// or bare local paths).
func isBuiltInNetworkStreamURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{
		"http://",
		"https://",
		"rtsp://",
		"rtsps://",
		"rtmp://",
		"rtmps://",
		"rtp://",
		"udp://",
		"mms://",
		"mmsh://",
		"mmst://",
		"srt://",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// builtInLocalPlaybackTargetAllowed reports whether the built-in player may
// open raw as a local file on goos. It wraps the player package's OS-explicit
// guard so the Windows share/namespace rules are regression-tested on every
// host instead of only on Windows.
func builtInLocalPlaybackTargetAllowed(raw, goos string) bool {
	return player.LocalPlaybackTargetAllowed(raw, goos)
}

// classifyExternalTarget mirrors internal/player/external.go's prepareExternalTarget
// classification: any non-empty target that is not an external remote stream URL
// (including file:// URLs and bare filesystem paths like /etc/passwd, C:\secret.mp4, or -foo)
// is classified as local. The guard is OS-explicit so POSIX paths such as
// `/\archive/clip.mp4` are not mistaken for Windows UNC spellings.
func classifyExternalTarget(rawURL string) (target string, isLocal bool) {
	norm := normalizePlaybackRawURL(rawURL)
	if norm == "" || !player.LocalPlaybackTargetAllowed(norm, runtime.GOOS) {
		return "", false
	}
	if isExternalRemoteStreamURL(norm) {
		return norm, false
	}
	if localPath, ok := fileURLToLocalPath(norm); ok {
		// A file:// URL naming a routable share host is not a local file: it
		// makes the player open a network share, which on Windows leaks the
		// signed-in user's NTLM hash to whoever answers for the name.
		if !player.LocalPlaybackTargetAllowed(localPath, runtime.GOOS) {
			return "", false
		}
		return localPath, true
	}
	if strings.HasPrefix(strings.ToLower(norm), "file://") {
		return "", false
	}
	return norm, true
}

func hasRemoteOrSnapshotProvenance(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	for _, k := range []string{
		model.KeyEntryID,
		model.KeyStalkerCmd,
		model.KeyStalkerPortal,
		model.KeyStalkerMAC,
		model.KeyXtreamServer,
		model.KeyXtreamUser,
		model.KeyXtreamPass,
		model.KeyStreamID,
		model.KeyMergeSourceID,
		model.KeySourceProxyID,
		model.KeySourceDirectProxy,
		model.KeySourceConfigID,
		model.KeySourceEntryID,
	} {
		if strings.TrimSpace(ch[k]) != "" {
			return true
		}
	}
	return false
}

func (a *app) favoriteLookupIndex() *pagesFavLookupIndex {
	n := len(a.favorites)
	if n == 0 {
		return nil
	}
	first, last := &a.favorites[0], &a.favorites[n-1]
	snap := pagesFavLookupKey{
		rev:      a.favoritesRev,
		count:    n,
		data:     unsafe.SliceData(a.favorites),
		firstKey: first.Key,
		lastKey:  last.Key,
		firstURL: channelRawURL(first.Channel),
		lastURL:  channelRawURL(last.Channel),
	}
	if first.Channel != nil {
		snap.firstSub = first.Channel[model.KeySubChannels]
	}
	if last.Channel != nil {
		snap.lastSub = last.Channel[model.KeySubChannels]
	}
	idx := &a.pagesExtra().favLookup
	if idx.valid && idx.key == snap {
		return idx
	}
	keys := make(map[string]struct{}, n*2)
	urls := make(map[string]struct{}, n*2)
	recordChan := func(cand model.Channel) {
		if cand == nil {
			return
		}
		if k := cand.Key(); k != "" {
			keys[k] = struct{}{}
		}
		if u := channelRawURL(cand); u != "" {
			urls[u] = struct{}{}
		}
	}
	for i := range a.favorites {
		fav := &a.favorites[i]
		if fav.Key != "" {
			keys[fav.Key] = struct{}{}
		}
		if fav.Channel != nil {
			recordChan(fav.Channel)
			if strings.TrimSpace(fav.Channel[model.KeySubChannels]) != "" {
				for _, sub := range fav.Channel.SubChannels() {
					recordChan(sub)
				}
			}
		}
	}
	idx.key = snap
	idx.keys = keys
	idx.urls = urls
	idx.valid = true
	return idx
}

func (a *app) isFavoriteChannel(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	key := ch.Key()
	if key != "" && a.favoriteKeys[key] {
		return true
	}
	idx := a.favoriteLookupIndex()
	if idx == nil {
		return false
	}
	if key != "" {
		if _, ok := idx.keys[key]; ok {
			return true
		}
	}
	if rawURL := channelRawURL(ch); rawURL != "" {
		if _, ok := idx.urls[rawURL]; ok {
			return true
		}
	}
	return false
}

func (a *app) isQuickPlayLocalVideoPath(localPath string) bool {
	target, ok := exactLocalPlaybackPath(localPath)
	if !ok || target == "" {
		return false
	}
	for _, rec := range a.localVideoHistory {
		if localPlaybackTargetMatches(rec.Path, target) {
			return true
		}
	}
	return false
}

func (a *app) isChannelInNonLocalConfig(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	rawURL := strings.TrimSpace(ch.URL())
	key := ch.Key()
	for _, cfg := range a.configs {
		if cfg == nil || cfg.Type == model.ConfigTypeLocal || cfg.Type == model.ConfigTypeBlank {
			continue
		}
		for _, item := range cfg.Channels {
			if rawURL != "" && strings.TrimSpace(item.URL()) == rawURL {
				return true
			}
			if key != "" && item.Key() == key {
				return true
			}
		}
	}
	return false
}

func (a *app) hasNonLocalRecentEntry(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	rawURL := strings.TrimSpace(ch.URL())
	key := ch.Key()
	for _, rec := range a.recentPlayed {
		matches := (key != "" && rec.Key == key) ||
			(rawURL != "" && rec.Channel != nil && strings.TrimSpace(rec.Channel.URL()) == rawURL)
		if !matches {
			continue
		}
		if strings.TrimSpace(rec.ConfigID) != "" {
			cfg := a.findConfigByID(rec.ConfigID)
			if cfg == nil || (cfg.Type != model.ConfigTypeLocal && cfg.Type != model.ConfigTypeBlank) {
				return true
			}
		}
	}
	return false
}

func isLocalVideoGroupTitle(group string) bool {
	trimmed := strings.TrimSpace(group)
	// Alternate labels can appear in saved channel records.
	switch trimmed {
	case "本地视频", "Local Video", "로컬 동영상", "本地視頻":
		return true
	}
	for _, lang := range i18n.SupportedLanguages() {
		if trimmed == i18n.TForLang(lang.Code, "本地视频") {
			return true
		}
	}
	return false
}

// normalizePlaybackRawURL applies the exact whitespace rule that built-in
// playback, external launchers, and ownership checks all share: network URLs
// are trimmed, file:// URLs preserve filename spaces, and raw local filesystem
// paths (absolute or relative, including whitespace-only POSIX filenames) are
// preserved verbatim.
func normalizePlaybackRawURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	trimmed := strings.TrimSpace(rawURL)
	if isBuiltInNetworkStreamURL(trimmed) {
		return trimmed
	}
	leftTrimmed := strings.TrimLeft(rawURL, " \t\r\n")
	if len(leftTrimmed) >= len("file://") && strings.EqualFold(leftTrimmed[:len("file://")], "file://") {
		return strings.TrimRight(leftTrimmed, "\r\n")
	}
	return rawURL
}

// channelRawURL reads ch[KeyURL] using normalizePlaybackRawURL so bare local
// paths and file:// URLs preserve significant filename spaces while network
// URLs stay trimmed identically to ch.URL().
func channelRawURL(ch model.Channel) string {
	if ch == nil {
		return ""
	}
	return normalizePlaybackRawURL(ch[model.KeyURL])
}

// exactLocalPlaybackPath resolves a local playback target to the exact path
// spelling that playback hands to the OS, without trimming significant
// filename whitespace or lexically collapsing ".." across symlinks.
func exactLocalPlaybackPath(raw string) (string, bool) {
	u := normalizePlaybackRawURL(raw)
	if u == "" {
		return "", false
	}
	if p, ok := fileURLToLocalPath(u); ok {
		return stripWindowsExtendedPrefix(normalizeWindowsLongLocalPath(p, runtime.GOOS)), true
	}
	if strings.HasPrefix(strings.ToLower(u), "file:") || isBuiltInNetworkStreamURL(u) {
		return "", false
	}
	return stripWindowsExtendedPrefix(normalizeWindowsLongLocalPath(u, runtime.GOOS)), true
}

func localPlaybackTargetMatches(candidate, target string) bool {
	c := normalizePlaybackRawURL(candidate)
	t := normalizePlaybackRawURL(target)
	if c == "" || t == "" {
		return false
	}
	cPath, cLocal := exactLocalPlaybackPath(c)
	tPath, tLocal := exactLocalPlaybackPath(t)
	if cLocal && tLocal {
		return cPath != "" && cPath == tPath
	}
	if cLocal != tLocal {
		return false
	}
	return c == t
}

func localConfigChannelOwnsTarget(entry model.Channel, rawURL string) bool {
	if entry == nil {
		return false
	}
	if localPlaybackTargetMatches(channelRawURL(entry), rawURL) {
		return true
	}
	if fv, fa, ok := fusionCastStreamURLs(entry); ok {
		if localPlaybackTargetMatches(fv, rawURL) ||
			localPlaybackTargetMatches(fa, rawURL) {
			return true
		}
	}
	for _, sub := range entry.SubChannels() {
		if localPlaybackTargetMatches(channelRawURL(sub), rawURL) {
			return true
		}
		if fv, fa, ok := fusionCastStreamURLs(sub); ok {
			if localPlaybackTargetMatches(fv, rawURL) ||
				localPlaybackTargetMatches(fa, rawURL) {
				return true
			}
		}
	}
	return false
}

func favoriteCheckTarget(ch model.Channel, rawURL string) string {
	if t := normalizePlaybackRawURL(rawURL); t != "" {
		return t
	}
	if ch == nil {
		return ""
	}
	if u := channelRawURL(ch); u != "" && !isBuiltInNetworkStreamURL(u) {
		return u
	}
	if fv, fa, ok := fusionCastStreamURLs(ch); ok {
		if fv != "" && !isBuiltInNetworkStreamURL(fv) {
			return fv
		}
		if fa != "" && !isBuiltInNetworkStreamURL(fa) {
			return fa
		}
	}
	for _, sub := range ch.SubChannels() {
		if u := channelRawURL(sub); u != "" && !isBuiltInNetworkStreamURL(u) {
			return u
		}
		if fv, fa, ok := fusionCastStreamURLs(sub); ok {
			if fv != "" && !isBuiltInNetworkStreamURL(fv) {
				return fv
			}
			if fa != "" && !isBuiltInNetworkStreamURL(fa) {
				return fa
			}
		}
	}
	if u := channelRawURL(ch); u != "" {
		return u
	}
	if fv := normalizePlaybackRawURL(ch[model.KeyFusionVideo]); fv != "" {
		return fv
	}
	return normalizePlaybackRawURL(ch[model.KeyFusionAudio])
}

func channelHasLocalTarget(ch model.Channel, rawURL string) bool {
	if t := normalizePlaybackRawURL(rawURL); t != "" {
		_, ok := exactLocalPlaybackPath(t)
		return ok
	}
	if ch == nil {
		return false
	}
	if _, ok := exactLocalPlaybackPath(channelRawURL(ch)); ok {
		return true
	}
	if fv, fa, ok := fusionCastStreamURLs(ch); ok {
		if _, ok := exactLocalPlaybackPath(fv); ok {
			return true
		}
		if _, ok := exactLocalPlaybackPath(fa); ok {
			return true
		}
	}
	for _, sub := range ch.SubChannels() {
		if _, ok := exactLocalPlaybackPath(channelRawURL(sub)); ok {
			return true
		}
		if fv, fa, ok := fusionCastStreamURLs(sub); ok {
			if _, ok := exactLocalPlaybackPath(fv); ok {
				return true
			}
			if _, ok := exactLocalPlaybackPath(fa); ok {
				return true
			}
		}
	}
	return false
}

// liveLocalConfigSnapshot returns the current local/blank configuration from
// the live SQLite store when a store is attached, preventing stale in-memory
// a.configs caches from authorizing local playback or DLNA casts during an
// asynchronous delete/edit before the UI callback updates a.configs.
func (a *app) liveLocalConfigSnapshot(ownerCfg *model.Config) (*model.Config, bool) {
	if ownerCfg == nil {
		return nil, false
	}
	if ownerCfg.Type != model.ConfigTypeLocal && ownerCfg.Type != model.ConfigTypeBlank {
		return nil, false
	}
	if a.store == nil {
		return ownerCfg, true
	}
	if a.storeRestorePending.Load() {
		return nil, false
	}
	fresh, err := a.store.GetConfig(ownerCfg.ID)
	if err != nil || fresh == nil {
		return nil, false
	}
	fresh.NormalizeDefaults()
	if fresh.Type != model.ConfigTypeLocal && fresh.Type != model.ConfigTypeBlank {
		return nil, false
	}
	return fresh, true
}

func verifyLocalConfigChannelsOwnFavorite(ownerCfg *model.Config, ch model.Channel, rawURL string) bool {
	if ownerCfg == nil || ch == nil {
		return false
	}
	if ownerCfg.Type != model.ConfigTypeLocal && ownerCfg.Type != model.ConfigTypeBlank {
		return false
	}
	if strings.TrimSpace(ch[model.KeyMergeSourceID]) != "" {
		return false
	}
	if source.IsDetachedSourceSnapshot(ownerCfg, ch) {
		return false
	}
	checkTarget := favoriteCheckTarget(ch, rawURL)
	if checkTarget == "" {
		return false
	}
	srcEntryID := strings.TrimSpace(ch[model.KeySourceEntryID])
	chKey := ch.Key()
	for _, entry := range ownerCfg.Channels {
		matched := false
		if srcEntryID != "" && entry.EntryID() == srcEntryID {
			matched = true
		}
		if !matched && chKey != "" {
			if entry.Key() == chKey || source.SnapshotChannelWithSource(entry, ownerCfg).RecomputeKey() == chKey {
				matched = true
			} else {
				for _, sub := range entry.SubChannels() {
					if sub.Key() == chKey || source.SnapshotChannelWithSource(sub, ownerCfg).RecomputeKey() == chKey {
						matched = true
						break
					}
				}
			}
		}
		if !matched {
			continue
		}
		if localConfigChannelOwnsTarget(entry, checkTarget) {
			return true
		}
	}
	return false
}

// verifyLocalConfigOwnsFavorite verifies against the live store that ownerCfg
// is an active local or blank configuration that still contains an entry
// matching ch's identity and referencing the exact local target rawURL.
func (a *app) verifyLocalConfigOwnsFavorite(ownerCfg *model.Config, ch model.Channel, rawURL string) bool {
	liveCfg, ok := a.liveLocalConfigSnapshot(ownerCfg)
	if !ok {
		return false
	}
	return verifyLocalConfigChannelsOwnFavorite(liveCfg, ch, rawURL)
}

// findLegacyFavoriteLocalConfigID upgrades pre-tag favorites (rows saved
// without KeySourceConfigID) by scanning live local/blank configurations in
// the store to verify active ownership of ch's exact local target. Detached,
// forged, or remote-only favorites always return "".
func (a *app) findLegacyFavoriteLocalConfigID(ch model.Channel, rawURL string) string {
	if ch == nil || strings.TrimSpace(ch[model.KeySourceConfigID]) != "" || strings.TrimSpace(ch[model.KeyMergeSourceID]) != "" {
		return ""
	}
	if !channelHasLocalTarget(ch, rawURL) {
		return ""
	}
	for _, cfg := range a.configs {
		if cfg == nil || (cfg.Type != model.ConfigTypeLocal && cfg.Type != model.ConfigTypeBlank) {
			continue
		}
		if a.verifyLocalConfigOwnsFavorite(cfg, ch, rawURL) {
			return cfg.ID
		}
	}
	return ""
}

// verifiedFavoriteLocalConfigID resolves a favorite's owning local/blank config
// ID only when it references a local target and that config still exists in
// the live store and still references the favorite's playback target.
func (a *app) verifiedFavoriteLocalConfigID(ch model.Channel) string {
	if ch == nil || !channelHasLocalTarget(ch, "") {
		return ""
	}
	if srcCfgID := strings.TrimSpace(ch[model.KeySourceConfigID]); srcCfgID != "" {
		ownerCfg := a.findConfigByID(srcCfgID)
		if !a.verifyLocalConfigOwnsFavorite(ownerCfg, ch, "") {
			return ""
		}
		return ownerCfg.ID
	}
	return a.findLegacyFavoriteLocalConfigID(ch, "")
}

func (a *app) allowsLocalFileOrigin(cfgID string, cfg *model.Config, ch model.Channel, rawURL string, isLookback bool, stalkerCmd string, launchCtx localFileLaunchContext, trustedLocal bool) bool {
	if isLookback || stalkerCmd != "" {
		return false
	}
	normRaw := normalizePlaybackRawURL(rawURL)
	if normRaw == "" || isBuiltInNetworkStreamURL(normRaw) {
		return false
	}
	if srcCfgID := strings.TrimSpace(ch[model.KeySourceConfigID]); srcCfgID != "" {
		ownerCfg := a.findConfigByID(srcCfgID)
		if cfg != nil && (ownerCfg == nil || cfg.ID != ownerCfg.ID) {
			return false
		}
		if cfg == nil && strings.TrimSpace(cfgID) != "" && strings.TrimSpace(cfgID) != srcCfgID {
			return false
		}
		return a.verifyLocalConfigOwnsFavorite(ownerCfg, ch, normRaw)
	}
	if cfg != nil {
		if (cfg.Type != model.ConfigTypeLocal && cfg.Type != model.ConfigTypeBlank) ||
			source.IsDetachedSourceSnapshot(cfg, ch) {
			return false
		}
		if a.isFavoriteChannel(ch) {
			return a.verifyLocalConfigOwnsFavorite(cfg, ch, normRaw)
		}
		if a.store != nil {
			liveCfg, ok := a.liveLocalConfigSnapshot(cfg)
			if !ok {
				return false
			}
			return verifyLocalConfigChannelsOwnFavorite(liveCfg, ch, normRaw)
		}
		if len(cfg.Channels) > 0 {
			return verifyLocalConfigChannelsOwnFavorite(cfg, ch, normRaw)
		}
		return true
	}
	// Missing/deleted config ID (e.g. stale Recently Played entry): fail closed.
	if strings.TrimSpace(cfgID) != "" {
		return false
	}
	localPath, isFileURL := fileURLToLocalPath(normRaw)
	// Explicit local-file provenance from Quick Play Local tab, picker, or OS OnOpenFile
	// authorizes opening this local file even if the user also favorited it.
	if isFileURL && trustedLocal && !hasRemoteOrSnapshotProvenance(ch) {
		return true
	}
	// Legacy favorites saved before source-config tagging may still play when
	// a live local/blank configuration currently owns the exact local target.
	if a.isFavoriteChannel(ch) {
		return a.findLegacyFavoriteLocalConfigID(ch, normRaw) != ""
	}
	// Bare local paths without a known local/blank config are never allowed.
	if !isFileURL {
		return false
	}
	if hasRemoteOrSnapshotProvenance(ch) || a.hasNonLocalRecentEntry(ch) {
		return false
	}
	// Explicit local video opened from Quick Play's local file picker/history.
	if a.isQuickPlayLocalVideoPath(localPath) {
		return true
	}
	// OS file opens and drops create standalone channels for the selected file.
	rawSubs := strings.TrimSpace(ch[model.KeySubChannels])
	if isLocalVideoGroupTitle(ch[model.KeyGroupTitle]) &&
		normRaw == channelRawURL(ch) &&
		(rawSubs == "" || rawSubs == "[]" || len(ch.SubChannels()) == 0) && !a.isChannelInNonLocalConfig(ch) {
		return true
	}
	switch launchCtx {
	case localFileLaunchDefaultExternal:
		// Preserve minimal headless unit-test fixtures (no store/configs/favorites/recents) that test default-IINA local handoff.
		return a.store == nil && len(a.configs) == 0 && len(a.favorites) == 0 && len(a.recentPlayed) == 0
	case localFileLaunchBuiltIn:
		return len(a.configs) == 0 && len(a.favorites) == 0
	default:
		return false
	}
}

// canLaunchExternalWithProxy enforces explicit channel/config proxy policy before handing off to external
// players. Any invalid or explicit channel/config/global proxy blocks the handoff.
func (a *app) canLaunchExternalWithProxy(cfg *model.Config, ch model.Channel) error {
	if ch == nil {
		return errors.New(a.trPlayer("缺少频道信息"))
	}
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, ch)
	if proxyErr != nil {
		return fmt.Errorf("%s%w", a.trPlayer("代理配置无效："), proxyErr)
	}
	if proxyURL != "" {
		return errors.New(a.trPlayer("该频道已配置专用代理，外部播放器无法强制经代理访问，请使用内置播放器"))
	}
	return nil
}

// externalLaunchHeaderError reports whether launching ch in an external player would lose a
// header the stream actually requires (APTV Ch. 7.9). Built-in playback sends the effective
// 4-layer headers (including any explicitly configured non-default global User-Agent override,
// global/config/channel custom headers, Referer, and explicit User-Agent clears). When the
// external launcher cannot forward custom headers, refuse external handoff so automatic
// default-player routing stays in the built-in player and manual launches surface a clear hint.
func (a *app) externalLaunchHeaderError(cfg *model.Config, ch model.Channel) error {
	return a.externalLaunchHeaderErrorForPlayer(cfg, ch, player.ExternalIINA)
}

func (a *app) externalLaunchHeaderErrorForPlayer(cfg *model.Config, ch model.Channel, kind player.ExternalPlayerKind) error {
	if ch == nil {
		return errors.New(a.trPlayer("缺少频道信息"))
	}
	if player.ExternalPlayerSupportsCustomHeaders(kind) {
		return nil
	}
	ua, referer, headers, uaCleared := a.resolveChannelHeadersWithClear(cfg, ch)
	requiresCustom := len(headers) > 0 ||
		referer != "" ||
		uaCleared ||
		(ua != "" && ua != defaultPlatformUserAgent())
	if requiresCustom {
		return errors.New(a.trPlayer("该频道已配置自定义请求头，外部播放器无法携带，请使用内置播放器"))
	}
	return nil
}

var externalMenuPlatform = runtime.GOOS

type externalPlayerMenuItem struct {
	kind         player.ExternalPlayerKind
	channelLabel string
	playerLabel  string
}

func externalPlayerMenuItems(platform string) []externalPlayerMenuItem {
	vlc := externalPlayerMenuItem{player.ExternalVLC, "用 VLC 打开", "使用 VLC 打开"}
	mpv := externalPlayerMenuItem{player.ExternalMPV, "用 mpv 打开", "使用 mpv 打开"}
	switch platform {
	case "darwin":
		return []externalPlayerMenuItem{
			{player.ExternalIINA, "用 IINA 打开", "使用 IINA 打开"},
			{player.ExternalInfuse, "用 Infuse 打开", "使用 Infuse 打开"},
			vlc,
		}
	case "windows":
		return []externalPlayerMenuItem{
			{player.ExternalPotPlayer, "用 PotPlayer 打开", "使用 PotPlayer 打开"},
			vlc,
			mpv,
		}
	case "linux":
		return []externalPlayerMenuItem{vlc, mpv}
	default:
		return []externalPlayerMenuItem{vlc}
	}
}

func (a *app) buildCurrentExternalPlayerMenu(m *ui.Menu) {
	if a.player.miniMode {
		return
	}
	m.Submenu(a.locText("外部播放器"), func(sub *ui.Menu) {
		for _, item := range externalPlayerMenuItems(externalMenuPlatform) {
			sub.Item(a.locText(item.playerLabel)).OnClick(func() {
				a.launchCurrentInExternal(item.kind)

			})
		}
	})
}

func (a *app) launchChannelInExternal(cfgID string, ch model.Channel, kind player.ExternalPlayerKind) {
	a.launchChannelInExternalWithTarget(cfgID, ch, channelRawURL(ch), false, kind)
}

func isSplitFusionChannel(ch model.Channel) bool {
	return ch.FusionIdentity() != ""
}

func (a *app) launchExternalPlayer(kind player.ExternalPlayerKind, target string) error {
	if a.testLaunchExternalPlayer != nil {
		return a.testLaunchExternalPlayer(kind, target)
	}
	return a.externalHandoffLauncher()(kind, target)
}

func (a *app) externalHandoffLauncher() func(player.ExternalPlayerKind, string) error {
	if launch := a.playerExtra().testOffloadedExternalLaunch; launch != nil {
		return launch
	}
	return player.LaunchExternalPlayer
}

// externalLaunchOffloads reports whether kind's launch must run off the UI
// thread: the launchers block while LaunchServices resolves and spawns the
// app, and live windows cannot afford that on the frame thread.
func (a *app) externalLaunchOffloads(kind player.ExternalPlayerKind) bool {
	if !a.isLiveUI() || !a.hasDispatcher() || a.testLaunchExternalPlayer != nil {
		return false
	}
	switch kind {
	case player.ExternalIINA, player.ExternalInfuse, player.ExternalVLC,
		player.ExternalPotPlayer, player.ExternalMPV:
		return true
	}
	return false
}

func (a *app) launchChannelInExternalWithTarget(cfgID string, policyCh model.Channel, targetURL string, isLookback bool, kind player.ExternalPlayerKind) {
	if policyCh == nil {
		return
	}
	if !isLookback && isSplitFusionChannel(policyCh) {
		a.setNotice(i18n.T(a.settings.language, "融合频道包含独立音视频流，外部播放器无法同步播放，请使用内置播放器"), true)
		return
	}
	cfg := a.findConfigByID(cfgID)
	stalkerCmd := ""
	if !isLookback {
		stalkerCmd, _, _, _, _ = a.stalkerParamsForChannel(cfg, policyCh)
	}
	rawTarget := normalizePlaybackRawURL(targetURL)
	target, isLocal := classifyExternalTarget(rawTarget)
	if target == "" {
		a.setNotice(i18n.T(a.settings.language, "当前频道缺少直连播放地址，请使用内置播放器播放"), true)
		return
	}
	if isLocal {
		trustedLocal := a.player.trustedLocalFile && a.player.activeRoute == 0 && a.player.channel != nil && !isLookback &&
			normalizePlaybackRawURL(a.activePlayerURL()) == rawTarget
		if !a.allowsLocalFileOrigin(cfgID, cfg, policyCh, rawTarget, isLookback, stalkerCmd, localFileLaunchExplicitExternal, trustedLocal) {
			a.setNotice(i18n.T(a.settings.language, "远程直播源不允许访问本地文件路径"), true)
			return
		}
	} else {
		if err := a.canLaunchExternalWithProxy(cfg, policyCh); err != nil {
			a.setNotice(err.Error(), true)
			return
		}
		if err := a.externalLaunchHeaderError(cfg, policyCh); err != nil {
			a.setNotice(err.Error(), true)
			return
		}
	}
	if !isLookback && stalkerCmd != "" {
		a.setNotice(i18n.T(a.settings.language, "当前 Stalker 频道需要动态解析播放地址，请使用内置播放器播放"), true)
		return
	}
	a.noteLaunchIntent()
	a.playerExtra().externalHandoffSeq++
	// Infuse (like IINA/VLC/PotPlayer/mpv) blocks the caller while macOS resolves
	// and spawns the app, so offload it off the UI thread on live windows. Without
	// a dispatcher (headless tests) the call stays inline so fixtures stay
	// deterministic.
	if a.externalLaunchOffloads(kind) {
		launch := a.externalHandoffLauncher()
		chSnap := policyCh.Clone()
		okNotice := playerExternalOpenNotice(a.settings.language, kind, chSnap.Name())
		failFormat := i18n.T(a.settings.language, "唤起 %s 失败：%v")
		epoch := a.storeEpoch.Load()
		go func() {
			err := launch(kind, target)
			a.dispatchUI(changeCatalog|changeNotices|changePlayerChrome, func() {
				if a.storeEpoch.Load() != epoch {
					return
				}
				if err != nil {
					a.setNotice(fmt.Sprintf(failFormat, kind, err), true)
					return
				}
				a.closePlayerWindowsForExternalHandoff()
				a.recordRecentlyPlayed(cfgID, chSnap)
				a.setNotice(okNotice, false)
			})
		}()
		return
	}
	if err := a.launchExternalPlayer(kind, target); err != nil {
		a.setNotice(fmt.Sprintf(i18n.T(a.settings.language, "唤起 %s 失败：%v"), kind, err), true)
		return
	}
	a.closePlayerWindowsForExternalHandoff()
	a.recordRecentlyPlayed(cfgID, policyCh)
	a.setNotice(playerExternalOpenNotice(a.settings.language, kind, policyCh.Name()), false)
}

func playerExternalOpenNotice(lang string, kind player.ExternalPlayerKind, title string) string {
	format := i18n.T(lang, "已在 %s 中打开「%s」")
	// The English template, also used as a fallback by other locales, reorders
	// the title and player name with unindexed placeholders.
	if format == "Opened “%s” in %s" {
		return fmt.Sprintf(format, title, kind)
	}
	return fmt.Sprintf(format, kind, title)
}

func (a *app) openChannelInPlayerFromConfig(cfgID string, ch model.Channel, playlist []model.Channel, idx int) bool {
	// The browser handoff registers its jar and opens its channel in the same
	// UI turn; binding the jar to this open lets the claim reject a distinct
	// channel that shares the stream URL.
	a.bindPendingBrowserHandoffCookies(ch)
	return a.openChannelInPlayerWithPlaylistConfigIDs(cfgID, ch, playlist, nil, idx)
}

func clampFusionAudioOffsetMs(ms int) int {
	if ms < -15000 {
		return -15000
	}
	if ms > 15000 {
		return 15000
	}
	return ms
}

func channelDefaultFusionAudioOffsetMs(ch model.Channel) int {
	if ch == nil {
		return 0
	}
	audDelay, _ := strconv.Atoi(strings.TrimSpace(ch[model.KeyAudioDelay]))
	vidDelay, _ := strconv.Atoi(strings.TrimSpace(ch[model.KeyVideoDelay]))
	return clampFusionAudioOffsetMs(audDelay - vidDelay)
}

// fusionCastStreamURLs resolves a channel's fused independent video/audio
// streams exactly as DLNA casting and the SetNext preload must treat them: the
// explicit fusion flag or a complete video+audio pair marks a fusion channel.
func fusionCastStreamURLs(ch model.Channel) (videoURL, audioURL string, ok bool) {
	if ch == nil {
		return "", "", false
	}
	videoURL = normalizePlaybackRawURL(ch[model.KeyFusionVideo])
	audioURL = normalizePlaybackRawURL(ch[model.KeyFusionAudio])
	if strings.TrimSpace(ch[model.KeyIsFusion]) != "1" && (videoURL == "" || audioURL == "") {
		return "", "", false
	}
	return videoURL, audioURL, true
}

// fusionCastAudioOffsetMsForConfig resolves the cast target's saved calibration
// using the main player's route keys only when the target is that same route.
func (a *app) fusionCastAudioOffsetMsForConfig(cfgID string, ch model.Channel) int {
	if ch == nil {
		return 0
	}
	key, legacy := channelPreferenceEntryKey(cfgID, ch), ch.Key()
	if cfgID == a.player.configID && a.player.activeRoute > 0 {
		if active := a.activeRouteChannel(); active != nil && ch.EntryID() == active.EntryID() &&
			source.RouteFingerprint(ch) == source.RouteFingerprint(active) {
			key = a.activeRouteFusionCalibrationKey(ch)
			legacy = a.activeRouteFusionCalibrationLegacyKey(ch)
		}
	}
	return a.savedFusionAudioOffsetMs(key, legacy, channelDefaultFusionAudioOffsetMs(ch))
}

func (a *app) savedFusionAudioOffsetMs(key, legacy string, fallback int) int {
	fallback = clampFusionAudioOffsetMs(fallback)
	if a.store == nil || a.storeRestorePending.Load() {
		return fallback
	}
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		return fallback
	}
	defer finish()
	if a.storeRestorePending.Load() {
		return fallback
	}
	useCache := a.hasDispatcher()
	var ex *playerExtraState
	epoch := a.storeEpoch.Load()
	if useCache {
		ex = a.playerExtra()
		if ex.fusionOffsetCacheStore != a.store || ex.fusionOffsetCacheEpoch != epoch {
			ex.fusionOffsetCacheStore = a.store
			ex.fusionOffsetCacheEpoch = epoch
			ex.fusionOffsetCache = nil
		}
	}
	for i, lookup := range [2]string{key, legacy} {
		if lookup == "" || (i == 1 && lookup == key) {
			continue
		}
		if useCache && ex.fusionOffsetCache != nil {
			if entry, cached := ex.fusionOffsetCache[lookup]; cached {
				if entry.found {
					return entry.offset
				}
				continue
			}
		}
		cal, ok, err := a.store.GetFusionCalibration(lookup)
		if err != nil {
			continue
		}
		offset := 0
		if ok {
			offset = clampFusionAudioOffsetMs(cal.AudioDelayMs)
		}
		if useCache {
			if ex.fusionOffsetCache == nil {
				ex.fusionOffsetCache = make(map[string]fusionOffsetCacheEntry)
			}
			ex.fusionOffsetCache[lookup] = fusionOffsetCacheEntry{offset: offset, found: ok}
		}
		if ok {
			return offset
		}
	}
	return fallback
}

// invalidateFusionOffsetCache drops the per-store-epoch calibration cache so
// the next savedFusionAudioOffsetMs read observes calibration rows written
// outside that read/write path, such as the renamed-channel migration the
// channel editor performs. Producing a new channel identity (open or switch)
// invalidates the cache, so a renamed channel can never stay pinned to the
// fallback offset cached under its pre-migration key.
func (a *app) invalidateFusionOffsetCache() {
	ex := a.playerExtra()
	ex.fusionOffsetCache = nil
}

func (a *app) openChannelInPlayerWithPlaylistConfigIDs(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int) bool {
	return a.openChannelInPlayerWithAutoplay(cfgID, ch, playlist, playlistCfgIDs, idx, true)
}

func (a *app) openChannelInPlayerWithAutoplay(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int, autoplay bool) bool {
	return a.openPlayerChannel(cfgID, ch, playlist, playlistCfgIDs, idx, autoplay, nil)
}

func (a *app) openTrustedLocalVideo(ch model.Channel, playlist []model.Channel, idx int) {
	// Every entry comes from the local picker history or an OS file drop.
	trusted := make([]bool, len(playlist))
	for i := range trusted {
		trusted[i] = true
	}
	a.openPlayerChannelWithProvenance("", ch, playlist, nil, idx, true, nil, true, trusted)
}

func (a *app) openPlayerChannel(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int, autoplay bool, received *dlna.ReceivedMedia) bool {
	return a.openPlayerChannelWithProvenance(cfgID, ch, playlist, playlistCfgIDs, idx, autoplay, received, false, nil)
}

// openPlayerChannelWithProvenance routes ch and reports whether it accepted the
// Play: true when an external launch was attempted or the built-in player took
// the channel, false when routing rejected it before either player opened. A
// browser handoff uses the result to resolve a mute token it could otherwise
// strand on a synchronous rejection.
func (a *app) openPlayerChannelWithProvenance(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int, autoplay bool, received *dlna.ReceivedMedia, trustedLocal bool, playlistTrustedLocal []bool) bool {
	if ch == nil {
		return false
	}
	intentGen := a.nextLaunchIntent()
	ex := a.playerExtra()
	ex.externalHandoffSeq++
	seq := ex.externalHandoffSeq
	cfgForExternal := a.findConfigByID(cfgID)
	stalkerCmdForExternal, _, _, _, _ := a.stalkerParamsForChannel(cfgForExternal, ch)
	if a.settings.defaultPlayer == "IINA" && isSplitFusionChannel(ch) {
		a.setInfoNotice(a.trPlayer("融合频道包含独立音视频流，已切换到内置播放器"))
	} else if a.settings.defaultPlayer == "IINA" && strings.TrimSpace(ch[model.KeyForceBuiltinPlayer]) != "1" &&
		!dlnaChannelHasCastProvenance(ch) &&
		a.hasDispatcher() && channelRawURL(ch) != "" && stalkerCmdForExternal == "" {
		cfg := cfgForExternal
		rawTarget := channelRawURL(ch)
		target, isLocal := classifyExternalTarget(rawTarget)
		if target == "" {
			a.setNotice(i18n.T(a.settings.language, "当前频道缺少直连播放地址，请使用内置播放器播放"), true)
			return false
		}
		var proxyBlockErr, headerErr error
		if isLocal {
			if !a.allowsLocalFileOrigin(cfgID, cfg, ch, rawTarget, false, stalkerCmdForExternal, localFileLaunchDefaultExternal, trustedLocal) {
				a.setNotice(i18n.T(a.settings.language, "远程直播源不允许访问本地文件路径"), true)
				return false
			}
		} else {
			proxyBlockErr = a.canLaunchExternalWithProxy(cfg, ch)
			if proxyBlockErr == nil {
				headerErr = a.externalLaunchHeaderError(cfg, ch)
			}
		}
		if proxyBlockErr != nil {
			a.setNotice(proxyBlockErr.Error(), true)
			// Fail closed on invalid proxy without launching external player; when a valid proxy is configured,
			// fall through to built-in player which enforces the channel's proxy policy.
			if _, pErr := a.resolveProxyURLForChannel(cfg, ch); pErr != nil {
				return false
			}
		} else if headerErr != nil {
			a.setNotice(headerErr.Error(), true)
		} else if a.externalLaunchOffloads(player.ExternalIINA) {
			if received == nil {
				a.supersedePendingDLNACast()
			}
			// IINA is spawned by LaunchServices, which can block for hundreds of
			// milliseconds while it resolves and starts the app. Offload the handoff
			// off the UI thread, and gate the built-in fallback behind a request
			// sequence so rapid channel clicks never reopen the channel that was
			// clicked before this one.
			spawnReqID := a.player.loadReqID
			launch := a.externalHandoffLauncher()
			// A browser handoff installs one fallback owner for exactly this
			// routing call; it is captured synchronously, like the launcher, and
			// replaces the generic fallback below so every guard is validated in
			// one place.
			fallback := a.externalHandoffFallback()
			chSnap := ch.Clone()
			okPrefix := i18n.T(a.settings.language, "已在 IINA 中打开「")
			okNotice := okPrefix + chSnap.Name() + playerClosingQuote(okPrefix)
			failPrefix := i18n.T(a.settings.language, "唤起 IINA 失败，已回退内置播放器：")
			playlistSnap := slices.Clone(playlist)
			playlistCfgIDsSnap := slices.Clone(playlistCfgIDs)
			playlistTrustedSnap := slices.Clone(playlistTrustedLocal)
			var receivedSnap *dlna.ReceivedMedia
			if received != nil {
				media := *received
				receivedSnap = &media
			}
			epoch := a.storeEpoch.Load()
			go func() {
				err := launch(player.ExternalIINA, target)
				a.dispatchUI(changeCatalog|changeNotices|changePlayerChrome, func() {
					if fallback != nil && err != nil {
						// The handoff owns its fallback: it validates the browser
						// ticket, intent, this routing sequence, the load and the
						// store epoch before it claims cookies or opens playback.
						fallback(err, seq, spawnReqID, epoch)
						return
					}
					if a.storeEpoch.Load() != epoch || a.playbackIntentGen.Load() != intentGen ||
						a.player.loadReqID != spawnReqID || a.playerExtra().externalHandoffSeq != seq {
						return
					}
					if err == nil {
						// The external app owns playback now: close the built-in
						// windows so no chrome stays bound to the retired session.
						closedWindows := a.closePlayerWindowsForExternalHandoff()
						if !closedWindows && a.player.sessionActive && a.isCurrentDLNAReceivedMedia() {
							a.closePlayerSession()
						}
						a.recordRecentlyPlayed(cfgID, chSnap)
						a.setNotice(okNotice, false)
						return
					}
					a.setNotice(failPrefix+err.Error(), true)
					a.openPlayerChannelBuiltin(cfgID, chSnap, playlistSnap, playlistCfgIDsSnap, idx, autoplay, receivedSnap, trustedLocal, playerStartPoint{}, playlistTrustedSnap...)
				})
			}()
			return true
		} else {
			if received == nil {
				a.supersedePendingDLNACast()
			}
			if err := a.launchExternalPlayer(player.ExternalIINA, target); err == nil {
				closedWindows := a.closePlayerWindowsForExternalHandoff()
				if !closedWindows && a.player.sessionActive && a.isCurrentDLNAReceivedMedia() {
					a.closePlayerSession()
				}
				a.recordRecentlyPlayed(cfgID, ch)
				okPrefix := i18n.T(a.settings.language, "已在 IINA 中打开「")
				a.setNotice(okPrefix+ch.Name()+playerClosingQuote(okPrefix), false)
				return true
			} else {
				a.setNotice(i18n.T(a.settings.language, "唤起 IINA 失败，已回退内置播放器：")+err.Error(), true)
			}
		}
	}

	a.openPlayerChannelBuiltin(cfgID, ch, playlist, playlistCfgIDs, idx, autoplay, received, trustedLocal, playerStartPoint{}, playlistTrustedLocal...)
	return true
}

// externalHandoffFallback returns the browser handoff that owns this routing
// call's offloaded fallback, if any. It is read synchronously on the UI thread
// while the launch is spawned, exactly like externalHandoffLauncher.
func (a *app) externalHandoffFallback() browserHandoffRouterFallback {
	return a.playerExtra().browserHandoffFallback
}

type playerStartPoint struct {
	route               int
	position, duration  time.Duration
	finite              bool
	replayFromBeginning bool
}

// openPlayerChannelBuiltin opens ch in the in-process player, replacing whatever
// session was active. It is the fallback shared by the synchronous IINA decision
// and by an offloaded IINA handoff that failed after the UI thread moved on.
func (a *app) openPlayerChannelBuiltin(cfgID string, ch model.Channel, playlist []model.Channel, playlistCfgIDs []string, idx int, autoplay bool, received *dlna.ReceivedMedia, trustedLocal bool, initial playerStartPoint, playlistTrustedLocal ...bool) {
	if ch == nil {
		return
	}
	// A user channel open is the only event that advances the opt-in window-fit
	// selection token; reconnects and fallbacks within this selection do not.
	a.notePlayerChannelSelectionForFit()
	if received == nil {
		a.setReceivedTransportState("STOPPED")
		a.supersedePendingDLNACast()
		a.restoreOrdinaryAudioFromDLNA()
	} else {
		a.saveOrdinaryAudioForDLNA()
	}
	a.saveActivePlaybackProgress()
	a.stopPlayerPlaybackHandles(a.settings.clearVideoOnSwitch)
	loadReqID := a.player.loadReqID
	previousMediaGen := a.player.dlnaMediaGen
	a.clearLivePlayerEPG()
	a.cancelDLNADiscovery()

	a.player.configID = cfgID
	a.player.channel = ch.Clone()
	a.claimBrowserHandoffCookiesForOpen(ch)
	a.player.playlist = playlist
	a.player.playlistConfigIDs = playlistCfgIDs
	a.playerExtra().playlistTrustedLocal = playlistTrustedLocal
	a.playerExtra().invalidateChannelList()
	a.player.playlistIdx = idx
	a.player.activeRoute = initial.route
	a.player.lookback = nil
	a.player.playing = autoplay
	a.player.sessionActive = true
	a.player.trustedLocalFile = trustedLocal
	a.player.isDLNAReceived = received != nil
	a.player.skipPlaybackProgress = received != nil
	a.player.dlnaMediaGen = 0
	a.player.dlnaCommandSeq = 0
	if received != nil {
		a.player.dlnaMediaGen = received.MediaGen
		a.player.dlnaCommandSeq = received.CommandSeq
	}
	if a.player.dlnaMediaGen != previousMediaGen && !a.hasDLNAPendingSeekFor(a.dlnaRecvGen, a.player.dlnaMediaGen) {
		a.resetDLNAReceivedPosition()
	}
	a.player.dlnaModalOpen = false
	a.player.channelFilter = ""
	a.player.dlnaScanErr = ""
	if a.player.dlnaStatus.State == "" || a.player.dlnaStatus.State == dlna.CastIdle {
		a.player.dlnaStatus.Error = ""
		a.player.dlnaStatus.Warning = ""
		a.clearDLNACastSeekMetadata()
	}
	a.player.epgDiagOpen = false
	a.player.epgSelectedDay = ""
	a.resetPlayerEPGDateSelection()
	a.resetPlayerRouteControls()
	a.resetPlayerSessionVideoControls()
	a.player.rateIdx = playerDefaultRateIdx
	a.restorePersistedChannelAudioTrack()
	a.playerExtra().seekDragging = false
	a.invalidateFusionOffsetCache()
	a.syncActiveRouteFusionOffset()
	a.resetPlaybackFallbackState()
	a.player.connectLatencyMs = 0
	a.player.volumePopoverOpen = false
	a.player.autoNextHops = 0
	a.player.applyPreferences(a.settings)
	if received != nil {
		a.player.volume = clampPlaybackVolume(a.player.volume, false)
	}
	if received != nil && received.HasRenderingState {
		a.player.volume = min(1, max(0, float64(received.Volume)/100.0))
		a.player.muted = received.Muted
		if s, ok := a.lookupSplitState(); ok {
			s.mutedMainPlayerBySplit = false
		}
	}
	if autoplay {
		a.claimMainPlayerAudio()
	}
	if a.settings.floatPlayer {
		a.player.pinned = true
	}
	if !a.settings.videoEnhanceKeep {
		a.player.qualityEnhance = false
		a.player.frameInterp = false
	}
	if a.settings.autoRealtimeSubtitle && a.player.subtitleMode < 2 {
		if a.settings.enableSubTranslation {
			a.player.subtitleMode = 3
		} else {
			a.player.subtitleMode = 2
		}
	}
	a.recordPlayerChannelVisit(cfgID, ch)

	a.dispatchMu.RLock()
	openFn := a.openPlayerFn
	a.dispatchMu.RUnlock()
	if openFn != nil {
		openFn()
	}
	if loadReqID != a.player.loadReqID {
		return // The window callback closed or replaced this load.
	}
	a.setPlayerWindowTitle(playerChannelWindowTitle(a.player.channel))
	a.syncSubtitleTranslator()

	route := a.player.activeRoute
	a.loadPlayerPlaybackAttempt(false, true, initial)
	if a.isLiveUI() && a.player.loadReqID == loadReqID && a.player.activeRoute == route {
		a.loadPlayerEPGAsync()
	}
}

func (a *app) recordPlayerChannelVisit(cfgID string, ch model.Channel) {
	if a.storeRestorePending.Load() {
		return
	}
	if strings.TrimSpace(ch.URL()) != "" || strings.TrimSpace(ch[model.KeyStalkerCmd]) != "" ||
		strings.TrimSpace(ch[model.KeyFusionVideo]) != "" {
		a.recordRecentlyPlayed(cfgID, ch)
	}
}

// playerChannelWindowTitle builds the native player window title for ch: the
// channel name followed by the app name, or "" when the channel has no own name
// so the window manager keeps its localized default.
func playerChannelWindowTitle(ch model.Channel) string {
	if ch == nil {
		return ""
	}
	name := strings.TrimSpace(ch[model.KeyName])
	if name == "" {
		name = strings.TrimSpace(ch[model.KeyTvgName])
	}
	if name == "" {
		return ""
	}
	return name + " — 饼干TV"
}

// applyPlayerChannelEPGEdit updates detached playback snapshots after a committed
// editor save. Preserve the playback route and any EPG fields the edit left alone.
func (a *app) applyPlayerChannelEPGEdit(cfgID string, original, updated model.Channel) {
	if !a.player.sessionActive {
		return
	}
	var changed []string
	for _, key := range [...]string{model.KeyTvgID, model.KeyTvgName, model.KeyTvgShift} {
		if original[key] != updated[key] {
			changed = append(changed, key)
		}
	}
	if len(changed) == 0 {
		return
	}
	entryID := original.EntryID()
	update := func(ch model.Channel) model.Channel {
		next := ch.Clone()
		routes := next.SubChannels()
		for _, key := range changed {
			copyChannelEPGField(next, updated, key)
			for _, route := range routes {
				if route != nil {
					copyChannelEPGField(route, updated, key)
				}
			}
		}
		if len(routes) != 0 {
			next.SetSubChannels(routes)
		}
		return next
	}
	playlist := a.player.playlist
	copied := false
	for i, ch := range playlist {
		owner := a.player.configID
		if i < len(a.player.playlistConfigIDs) {
			owner = a.player.playlistConfigIDs[i]
		}
		if owner == cfgID && ch != nil && ch.EntryID() == entryID {
			if !copied {
				playlist = slices.Clone(playlist)
				copied = true
			}
			playlist[i] = update(ch)
		}
	}
	if copied {
		a.player.playlist = playlist
		a.playerExtra().invalidateChannelList()
	}
	if a.player.configID == cfgID && a.player.channel != nil && a.player.channel.EntryID() == entryID {
		a.player.channel = update(a.player.channel)
		a.reloadLiveSettingsEPG()
	}
}

func (a *app) invalidatePendingEPG() {
	a.player.epgReqID++
	if a.player.epgCancel != nil {
		a.player.epgCancel()
		a.player.epgCancel = nil
	}
	a.player.epgLoading = false
}

// clearLivePlayerEPG discards the live guide and invalidates any queued lookup.
func (a *app) clearLivePlayerEPG() {
	a.clearProgrammeEndSleepTimer()
	a.invalidatePendingEPG()
	a.player.epgResult = nil
	a.player.epgSelectedDay = ""
	ex := a.playerExtra()
	ex.liveEPGResult = nil
	ex.epgLiveDay = ""
	ex.lastLiveEPGRequest = time.Time{}
	ex.epgFetchedDay = ""
	ex.epgSelectedDate = time.Time{}
	ex.epgCacheResult = nil
	ex.epgFilterKey = playerEPGFilterKey{}
	ex.epgFilteredIndices = nil
	ex.epgDays = nil
	ex.epgEffStops = nil
	ex.epgDayBuckets = nil
	ex.epgRowTimes = nil
	ex.epgSearchQuery = ""
	ex.guideRev++
}

func canonicalURLPrefix(rawURL string) (origin, prefix string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", ""
	}
	return source.CanonicalOrigin(rawURL), strings.TrimRight(u.EscapedPath(), "/")
}

// findLegacyXtreamOwner recovers the account of a merged route saved before
// Xtream account attributes were materialized.
func (a *app) findLegacyXtreamOwner(mergeCfg *model.Config, ch model.Channel) *model.Config {
	if mergeCfg == nil || ch == nil {
		return nil
	}
	chURL := strings.TrimSpace(ch.URL())
	chStreamID := strings.TrimSpace(ch[model.KeyStreamID])
	chKey := ch.Key()
	det := source.DetectURL(chURL)
	hasURLCredentials := det.Kind == source.URLKindXtreamChannel
	savedServer := strings.TrimSpace(ch[model.KeyXtreamServer])
	savedUser := strings.TrimSpace(ch[model.KeyXtreamUser])
	savedPass := strings.TrimSpace(ch[model.KeyXtreamPass])
	hasSavedServer := savedServer != ""
	hasCreds := hasURLCredentials || savedUser != "" || savedPass != ""
	credUser, credPass := det.Username, det.Password
	if savedUser != "" || savedPass != "" {
		credUser, credPass = savedUser, savedPass
	}
	mediaBase := chURL
	if hasSavedServer {
		mediaBase = savedServer
	} else if hasURLCredentials {
		mediaBase = det.ServerURL
	}
	allowHostOverride := hasURLCredentials && !hasSavedServer
	mediaOrigin, mediaPrefix := canonicalURLPrefix(mediaBase)
	mediaURL, _ := url.Parse(mediaBase)

	var byCredMatch, byHostMatch, byPrefixMatch, byKeyMatch *model.Config
	var credMatches, hostMatches, prefixMatches int
	seen := make(map[string]bool)
	for _, srcID := range mergeCfg.MergeSourceIDs {
		if seen[srcID] {
			continue
		}
		seen[srcID] = true
		src := a.findConfigByID(srcID)
		if src == nil || src.Type != model.ConfigTypeXtream {
			continue
		}
		server := strings.TrimSpace(src.RemoteURL)
		if server == "" || (hasCreds &&
			(strings.TrimSpace(src.Username) != credUser || strings.TrimSpace(src.Password) != credPass)) {
			continue
		}
		srvOrigin, srvPrefix := canonicalURLPrefix(server)
		if hasSavedServer && (mediaOrigin == "" || srvOrigin != mediaOrigin || srvPrefix != mediaPrefix) {
			continue
		}
		if len(src.Channels) == 0 && src.ChannelCount > 0 {
			a.ensureConfigChannelsLoaded(srcID)
		}
		for _, candidate := range src.Channels {
			if chURL != "" && strings.TrimSpace(candidate.URL()) == chURL {
				return src
			}
			if !hasCreds && byKeyMatch == nil && chStreamID != "" && chKey != "" &&
				strings.TrimSpace(candidate[model.KeyStreamID]) == chStreamID && candidate.Key() == chKey {
				byKeyMatch = src
			}
		}
		if mediaOrigin == "" || srvOrigin == "" {
			continue
		}
		if srvOrigin == mediaOrigin {
			if srvPrefix == mediaPrefix || (!hasURLCredentials && !hasSavedServer && strings.HasPrefix(mediaPrefix, srvPrefix+"/")) {
				prefixMatches++
				byPrefixMatch = src
			}
			continue
		}
		// A host or port override in server_info preserves the configured subpath
		// unless the server explicitly advertises another path. Only apply this
		// fallback when the server was inferred from the playback URL itself, never
		// when a saved KeyXtreamServer already named the panel origin explicitly.
		if !allowHostOverride || srvPrefix != mediaPrefix {
			continue
		}
		credMatches++
		byCredMatch = src
		serverURL, _ := url.Parse(server)
		if strings.EqualFold(serverURL.Hostname(), mediaURL.Hostname()) {
			hostMatches++
			byHostMatch = src
		}
	}
	if hasCreds {
		switch {
		case prefixMatches == 1:
			return byPrefixMatch
		case prefixMatches > 1:
			return nil
		case allowHostOverride && hostMatches == 1:
			return byHostMatch
		case allowHostOverride && credMatches == 1:
			return byCredMatch
		}
		return nil
	}
	if byKeyMatch != nil {
		return byKeyMatch
	}
	if prefixMatches == 1 {
		return byPrefixMatch
	}
	return nil
}

func (a *app) cancelDLNADiscovery() {
	a.player.dlnaScanReqID++
	if a.player.dlnaScanCancel != nil {
		a.player.dlnaScanCancel()
		a.player.dlnaScanCancel = nil
	}
	a.player.dlnaScanning = false
}

func (a *app) cancelDLNACommands() {
	if a.player.dlnaCmdCancel != nil {
		a.player.dlnaCmdCancel()
		a.player.dlnaCmdCancel = nil
		a.player.dlnaCmdCtx = nil
	}
	a.player.dlnaVolInFlight = false
	a.player.dlnaVolHasPending = false
	a.player.dlnaSeekInFlight = false
	a.player.dlnaSeekHasPending = false
	a.dlnaCastSeek.dragging = false
	a.dlnaCastSeek.dragChanged = false
	a.player.dlnaMuteInFlight = false
	a.player.dlnaMuteHasPending = false
}

// closePlayerSession tears down active media player, relay, probe, EPG, subtitle, and DLNA scan handles.
func (a *app) closePlayerSession() {
	// Explicit player close invalidates pending async playback intents (such as
	// an in-flight Quick Play probe) so they cannot reopen a closed player.
	a.noteLaunchIntent()
	a.clearPlayerSleepTimer()
	a.setReceivedTransportState("STOPPED")
	a.supersedePendingDLNACast()
	a.clearBrowserHandoffCookies()
	a.player.sessionActive = false
	a.syncDesktopPlaybackState()
	a.player.trustedLocalFile = false
	a.playerExtra().playlistTrustedLocal = nil
	a.cancelDLNACommands()
	a.saveActivePlaybackProgress()
	a.stopPlayerPlaybackHandles(true)
	if a.player.isDLNAReceived {
		a.restoreOrdinaryAudioFromDLNA()
	}
	a.player.isDLNAReceived = false
	a.player.skipPlaybackProgress = false
	a.player.dlnaMediaGen = 0
	a.player.dlnaCommandSeq = 0
	a.player.drawerOpen = false
	a.player.drawerTab = 0
	a.player.rateIdx = playerDefaultRateIdx
	a.player.subOffsetMs = 0
	a.player.channelFilter = ""
	a.player.epgDiagOpen = false
	a.player.dlnaScanErr = ""
	if a.player.dlnaStatus.State == "" || a.player.dlnaStatus.State == dlna.CastIdle {
		a.player.dlnaStatus.Error = ""
		a.player.dlnaStatus.Warning = ""
		a.clearDLNACastSeekMetadata()
	}
	a.clearLivePlayerEPG()
	a.cancelDLNADiscovery()
	// APTV Ch. 7.6: picture enhancement is a per-session choice unless the user
	// asked to keep it, so closing the player never leaks filters into the next
	// channel's decoder plan.
	if !a.settings.videoEnhanceKeep {
		a.player.qualityEnhance = false
		a.player.frameInterp = false
	}
	// A debounced volume change still waiting for its quiet period must reach
	// SQLite before the extra state (and its dirty flag) is discarded.
	if ex := a.playerExtra(); ex.volumePersistDirty {
		ex.volumePersistDirty = false
		a.settings.playbackVolume = ex.volumePersistValue
		a.saveUIState()
	}
	a.resetPlayerSessionVideoControls()
	a.clearPlayerExtra()
}

func (a *app) hasCurrentAttachedVideo() bool {
	return a.player.video != nil && a.player.videoReqID == a.player.loadReqID
}

func (a *app) isCurrentMediaFinite(dur time.Duration) bool {
	// A native load's open-time classification is authoritative: its engine may
	// report a live sliding window as a duration, which must never read finite.
	switch a.nativeLoadKind() {
	case nativeLoadLive:
		return false
	case nativeLoadFinite:
		return true
	}
	if a.player.isLocalFile || a.player.lookback != nil {
		return true
	}
	if ch := a.activeRouteChannel(); ch != nil && ch.IsMediaVOD() {
		return true
	}
	if a.nativeHLSHidesDuration() {
		return false
	}
	if a.player.relaySess != nil && a.player.relaySess.LiveEOFAfterEndList() {
		return false
	}
	return dur > 0 || a.effectivePlayerDuration() > 0
}

func (a *app) effectivePlayerDuration() time.Duration {
	if a.nativeHLSHidesDuration() {
		return 0
	}
	if dur := a.activePlayerDuration(); dur > 0 {
		return dur
	}
	if a.player.knownDuration > 0 {
		return a.player.knownDuration
	}
	if seek := a.player.pendingSeek; seek != nil && seek.duration > 0 {
		return seek.duration
	}
	return 0
}

func (a *app) hasCurrentRelaySession() bool {
	return a.player.videoReqID == a.player.loadReqID
}

func (a *app) stopPlayerDLNAReplayGuard() {
	if a == nil {
		return
	}
	ex := a.playerExtra()
	if ex.dlnaReplayGuard != nil {
		ex.dlnaReplayGuard.stop()
		ex.dlnaReplayGuard = nil
	}
}

func (a *app) setPlayerDLNAReplayGuard(p *dlnaGuardProxy) {
	if a == nil {
		if p != nil {
			p.stop()
		}
		return
	}
	ex := a.playerExtra()
	if ex.dlnaReplayGuard != nil && ex.dlnaReplayGuard != p {
		ex.dlnaReplayGuard.stop()
	}
	ex.dlnaReplayGuard = p
}

func (a *app) stopPlayerPlaybackHandles(closeVideo bool) {
	a.cancelDesktopPlaybackResume()
	a.stopPlayerDLNAReplayGuard()
	ex := a.playerExtra()
	a.cancelPlayerRoutesSpeedTest(ex)
	ex.playbackRecoveryDeferred = false
	// A handoff still waiting on this load is abandoned when the load is
	// replaced or stopped: it will never confirm startup or fail terminally.
	a.resolveBrowserHandoffMuteForLoad(a.player.loadReqID, true)
	a.cancelPlayerScreenshot()
	a.player.loadReqID++
	a.player.pendingSeek = nil
	a.player.knownDuration = 0
	if a.player.loadCancel != nil {
		a.player.loadCancel()
		a.player.loadCancel = nil
	}
	if a.player.probeCancel != nil {
		a.player.probeCancel()
		a.player.probeCancel = nil
	}
	a.resetNativePlayback(!closeVideo)
	a.stopPlayerSubtitles()
	a.resetDLNAReceivedPosition()
	a.player.activeProbeURL = ""
	if closeVideo {
		a.closeActiveVideosAndRelays()
	} else {
		ex.relayChrome.restore(a.player.fullScreen)
		if a.player.video != nil {
			a.player.video.Pause()
		}
		if a.player.fusionAudioVideo != nil {
			a.player.fusionAudioVideo.Pause()
			a.player.fusionAudioVideo.Close()
			a.player.fusionAudioVideo = nil
		}
		a.player.fusionAudioMounted = false
		a.player.fusionEngine = nil
		ex.fusionAudioPausedAtVideoEOF = false
		ex.fusionAudioStoppedAtEOF = false
		if a.player.relaySess != nil {
			// StopAsync detaches the old relay in under a millisecond and reaps its
			// FFmpeg process/temp dir off the UI thread; the synchronous Stop would
			// freeze channel switching for up to the relay's teardown timeout.
			stopPlayerRelaySession(a.player.relaySess)
			a.player.relaySess = nil
		}
		if a.player.fusionAudioRelaySess != nil {
			stopPlayerRelaySession(a.player.fusionAudioRelaySess)
			a.player.fusionAudioRelaySess = nil
		}
	}
	a.player.loading = false
	a.player.loadErr = ""
	a.player.metrics = nil
	a.playerExtra().probedSubtitleTracks = nil
	a.player.videoAttachedAt = time.Time{}
	a.player.videoStartPos = 0
	a.player.failoverHandled = false
	a.player.appliedResume = false
	if s := a.desktopMediaPower(); s != nil {
		s.syncHiddenRelayPoll(a)
	}
}

func (a *app) closeActiveVideosAndRelays() {
	a.playerExtra().relayChrome.restore(a.player.fullScreen)
	if a.player.video != nil {
		a.player.video.Close()
		a.player.video = nil
	}
	a.player.videoReqID = 0
	a.player.videoAttachedURL = ""
	a.player.activeProbeURL = ""
	if a.player.fusionAudioVideo != nil {
		a.player.fusionAudioVideo.Close()
		a.player.fusionAudioVideo = nil
	}
	a.player.fusionAudioMounted = false
	a.player.fusionEngine = nil
	a.playerExtra().fusionAudioPausedAtVideoEOF = false
	a.playerExtra().fusionAudioStoppedAtEOF = false
	if a.player.relaySess != nil {
		// UI-thread teardown must never block on FFmpeg shutdown: StopAsync cancels
		// the session synchronously and reaps its process/temp dir in the background.
		stopPlayerRelaySession(a.player.relaySess)
		a.player.relaySess = nil
	}
	if a.player.fusionAudioRelaySess != nil {
		stopPlayerRelaySession(a.player.fusionAudioRelaySess)
		a.player.fusionAudioRelaySess = nil
	}
}

// activeNativeSurface returns the in-process surface only while it is attached
// to the current load. A surface kept warm between channel switches is
// deliberately excluded: it holds no picture and must not swallow transport
// calls meant for the relay player.
func (a *app) activeNativeSurface() nativePlayerSurface {
	if a.player.nativeActive {
		return a.player.nativeSurf
	}
	return nil
}

// hasNativePlayer reports whether the in-process engine is the live picture
// path. a.player.video deliberately stays nil in that case, so every legacy
// check that expects a detached ui/video player keeps its old meaning.
func (a *app) hasNativePlayer() bool {
	return a.player.nativeActive && a.player.nativeSurf != nil
}

// activePlayerAttached reports any live picture path: the legacy GPU ui/video
// player or the in-process native surface.
func (a *app) activePlayerAttached() bool {
	return a.hasCurrentAttachedVideo() || a.hasNativePlayer()
}

// activePlayerReady reports whether the attached picture path has decoded and
// can show frames.
func (a *app) activePlayerReady() bool {
	if a.hasNativePlayer() {
		return nativeSnapshotReady(a.player.nativeSnap)
	}
	if a.hasCurrentAttachedVideo() {
		return a.player.video.Ready()
	}
	return false
}

func nativeSnapshotReady(snap player.BackendSnapshot) bool {
	switch strings.ToLower(strings.TrimSpace(snap.State)) {
	case "ready", "playing", "paused":
		return true
	}
	return false
}

// activePlayerHasShownFirstFrame reports whether the current playback load has
// already presented at least one video frame. Mid-playback rebuffers on native
// engines temporarily leave activePlayerReady() false while the first-frame
// latch remains set, so callers keep the HUD visible during a rebuffer.
func (a *app) activePlayerHasShownFirstFrame() bool {
	if a.hasNativePlayer() {
		return a.activePlayerReady() || a.playerExtra().nativeFirstFrameShownReqID == a.player.loadReqID
	}
	return a.activePlayerReady()
}

// activePlayerBuffering reports whether the attached path is filling its buffer.
//
// The snapshot's BufferingProgress is a residual reading: engines keep the last
// fill percentage after the buffer is satisfied, so a non-zero value alone does
// not mean "buffering right now". The engine state owns that decision — only an
// explicit "buffering" (or a snapshot that has not reported a usable state yet)
// may paint the centered spinner. Painting it over a stream that is already
// playing, paused, ended or failed left a permanent "正在缓冲 XX%" overlay on
// top of perfectly watchable video.
func (a *app) activePlayerBuffering() bool {
	if a.hasNativePlayer() {
		switch strings.ToLower(strings.TrimSpace(a.player.nativeSnap.State)) {
		case "buffering":
			return true
		case "", "loading":
			// No usable state yet: fall back to indeterminate progress so the
			// entry loader still reports a filling buffer.
			p := a.player.nativeSnap.BufferingProgress
			return p > 0 && p < 100
		default:
			// playing / ready / paused / ended / failed / idle.
			return false
		}
	}
	if a.hasCurrentAttachedVideo() {
		return a.player.video.Buffering()
	}
	return false
}

// activePlayerEnded reports whether the attached path reached its end.
func (a *app) activePlayerEnded() bool {
	if a.hasNativePlayer() {
		return strings.EqualFold(strings.TrimSpace(a.player.nativeSnap.State), "ended")
	}
	if a.hasCurrentAttachedVideo() {
		return a.player.video.Ended()
	}
	return false
}

// activePlayerPlaying reports whether the attached path is playing.
func (a *app) activePlayerPlaying() bool {
	if a.hasNativePlayer() {
		return strings.EqualFold(strings.TrimSpace(a.player.nativeSnap.State), "playing")
	}
	if a.hasCurrentAttachedVideo() {
		return a.player.video.Playing()
	}
	return a.player.playing
}

// activePlayerSize returns the decoded picture size of the attached path.
func (a *app) activePlayerSize() (int, int) {
	if a.hasNativePlayer() {
		if w, h := a.player.nativeSnap.Width, a.player.nativeSnap.Height; w > 0 && h > 0 {
			return w, h
		}
	}
	if a.hasCurrentAttachedVideo() {
		return a.player.video.Size()
	}
	return 0, 0
}

// finiteNativeDuration converts an engine duration, saturating before the
// rounded nanosecond count can overflow time.Duration.
func finiteNativeDuration(sec float64) time.Duration {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return 0
	}
	ns := sec * float64(time.Second)
	if ns >= float64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ns)
}

// activePlayerDuration returns the current media duration of the attached path.
func (a *app) activePlayerDuration() time.Duration {
	if a.hasNativePlayer() {
		if a.nativeHLSHidesDuration() {
			return 0
		}
		if dur := finiteNativeDuration(a.player.nativeSnap.DurationSec); dur > 0 {
			return dur
		}
	}
	if a.hasCurrentAttachedVideo() {
		if dur := a.player.video.Duration(); dur > 0 {
			return dur
		}
	}
	return 0
}

// activePlayerPosition returns the current playback position of the attached
// path.
func (a *app) activePlayerPosition() time.Duration {
	if a.hasNativePlayer() {
		pos := time.Duration(a.player.nativeSnap.PositionSec * float64(time.Second))
		if pos < 0 {
			pos = 0
		}
		return pos
	}
	if a.hasCurrentAttachedVideo() {
		return a.player.video.Position()
	}
	return 0
}

// detachNativePlayback stops the current stream and leaves the surface reusable.
func (a *app) detachNativePlayback() {
	a.resetNativePlayback(false)
}

func (a *app) resetNativePlayback(keepPicture bool) {
	if a.player.nativeUnsub != nil {
		_ = a.player.nativeUnsub.Close()
		a.player.nativeUnsub = nil
	}
	ex := a.playerExtra()
	if ex.nativeHLSCancel != nil {
		ex.nativeHLSCancel()
		ex.nativeHLSCancel = nil
	}
	ex.nativeHLS, ex.nativeHLSProbe = nativeHLSUnknown, nil
	ex.nativePictureRetained = keepPicture && (a.hasNativePlayer() || ex.nativePictureRetained)
	if surf := a.player.nativeSurf; surf != nil {
		if ex.nativePictureRetained {
			if a.player.nativeActive {
				surf.Pause()
			}
		} else {
			surf.Stop()
		}
	}
	a.player.nativeActive = false
	a.player.nativeSnap = player.BackendSnapshot{}
	ex.nativeFirstFrameShownReqID = 0
	ex.nativeSpeedTracker = nativeSpeedTracker{}
	ex.nativeStallDetector.Reset()
	ex.nativeSubBridge.Reset()
	ex.bitrateTracker.Reset()
	ex.displayBitrateBps = 0
	ex.fusionDriftMs = 0
	ex.seekDragging = false
}

// stopNativePlayerSurface detaches and closes the in-process surface for good.
// It is reached only when the player window closes or the app shuts down.
func (a *app) stopNativePlayerSurface() {
	a.detachNativePlayback()
	if surf := a.player.nativeSurf; surf != nil {
		_ = surf.Close()
		a.player.nativeSurf = nil
	}
}

// nativeSubtitleTrackID maps the menu index of an embedded subtitle track to
// the backend track id SelectSubtitleTrack expects. Callers must have a
// non-empty native track list.
func (a *app) nativeSubtitleTrackID(idx int) int {
	tracks := a.player.nativeSnap.SubtitleTracks
	if idx < 0 || idx >= len(tracks) {
		idx = 0
	}
	return tracks[idx].ID
}

// playerAudioTrackLabel renders one audio track as the player menus show it.
// Native engines report rich per-track metadata, so those rows use the detailed
// formatter; parsed probe tracks keep their DisplayName (round50 pins it).
func (a *app) playerAudioTrackLabel(m *player.StreamMetrics, idx int, fallback string) string {
	if a.hasNativePlayer() && idx >= 0 && idx < len(a.player.nativeSnap.AudioTracks) &&
		(m == nil || idx < len(m.AudioTracks)) {
		return formatAudioTrackLabel(a.player.nativeSnap.AudioTracks[idx], idx, i18n.ResolveLanguage(a.settings.language))
	}
	if m != nil && idx >= 0 && idx < len(m.AudioTracks) {
		return m.AudioTracks[idx].DisplayName(fallback)
	}
	return fallback
}

func (a *app) cancelSidecarImport() {
	a.player.sidecarImportSeq++
	if a.player.sidecarCancel != nil {
		a.player.sidecarCancel()
		a.player.sidecarCancel = nil
	}
}

// A completed translation may arrive after newer original lines. Replace a
// retained ID in place and ignore updates to lines already evicted.
func (a *app) applyLiveCaption(line subtitle.LiveSubtitleLine) {
	lines := a.player.subLiveLines
	found := slices.IndexFunc(lines, func(old subtitle.LiveSubtitleLine) bool { return old.ID == line.ID })
	if found >= 0 {
		lines[found] = line
	} else if len(lines) == 0 || line.ID > lines[len(lines)-1].ID {
		if len(lines) >= 3 {
			lines = slices.Delete(lines, 0, len(lines)-2)
		}
		a.player.subLiveLines = append(lines, line)
	}
}

func (a *app) beginSidecarImport() (context.Context, uint64) {
	a.cancelSidecarImport()
	ctx, cancel := context.WithCancel(a.baseContext())
	a.player.sidecarCancel = cancel
	return ctx, a.player.sidecarImportSeq
}

func (a *app) stopPlayerSubtitles() {
	a.cancelSidecarImport()
	a.player.subTransGen++
	if a.player.subEmbedCancel != nil {
		a.player.subEmbedCancel()
		a.player.subEmbedCancel = nil
	}
	ex := a.playerExtra()
	// Bump the extraction generation so cue batches or failure restores still
	// queued by the stopped extractor are dropped, and release the running
	// ordinal claim and its remembered request.
	ex.subEmbedGen++
	ex.subExtractIdx = -1
	ex.subExtractReq = embeddedSubtitleExtractRequest{}
	a.stopLiveASRCapture(true)
	a.replacePlayerSubtitleCues(nil)
	a.player.subFromEmbedded = false
	a.player.lastCueAttempt = subtitle.Cue{}
	a.player.lastCueTriedAt = time.Time{}
	// A stopped subtitle track takes its translation warning with it; the
	// pill must not linger over the next track or channel.
	ex.subTransError = ""
}

func (a *app) stopLiveASRCapture(clearLines bool) {
	if a.player.subASRCancel != nil {
		a.player.subASRCancel()
		a.player.subASRCancel = nil
	}
	a.player.subGen++
	a.player.subSession = nil
	a.player.subSessionFinite = false
	if clearLines {
		a.player.subLiveLines = nil
		a.player.subStatus = ""
		a.playerExtra().subTransError = ""
	}
}

func (a *app) currentPlaybackProgressID() (id, kind string) {
	id, kind, _ = a.playbackProgressIDs()
	return id, kind
}

func (a *app) playbackProgressIDs() (id, kind, legacyID string) {
	if lb := a.player.lookback; lb != nil && lb.CatchupURL != "" {
		if lb.ProgressID != "" {
			return lb.ProgressID, "catchup", ""
		}
		return "catchup:" + lb.CatchupURL, "catchup", ""
	}
	activeCh := a.activeRouteChannel()
	cfg := a.findConfigByID(a.player.configID)
	hdrID := ""
	if activeCh != nil {
		snapshot := source.SnapshotChannelWithSource(activeCh, cfg)
		hdrID = snapshot.RequestHeaderIdentity()
		if !a.player.isLocalFile {
			if mediaID, legacyMediaID := source.XtreamPlaybackMediaIDs(snapshot); mediaID != "" {
				id = "media:" + mediaID
				if legacyMediaID != "" {
					legacyID = "media:" + legacyMediaID
				}
				if hdrID != "" {
					id += "\x00" + hdrID
					if legacyID != "" {
						legacyID += "\x00" + hdrID
					}
				}
				return id, "network", legacyID
			}
		}
	}
	if fusion := activeCh.FusionIdentity(); fusion != "" {
		if a.player.isLocalFile {
			return fusion, "local", ""
		}
		if hdrID != "" {
			return fusion + "\x00" + hdrID, "network", ""
		}
		return fusion, "network", ""
	}
	if a.player.isLocalFile && a.player.localPath != "" {
		return "local:" + a.player.localPath, "local", ""
	}
	// Match the account requirements used to resolve a Stalker playback URL.
	cmd, portal, mac, _, _ := a.stalkerParamsForChannel(cfg, activeCh)
	if cmd != "" && portal != "" && mac != "" {
		base := "stalker:" + portal + "\x00" + strings.ToLower(mac) + "\x00" + cmd
		mediaType, seriesEp := stalkerMediaParamsForChannel(activeCh)
		if mediaType != "" && mediaType != "itv" {
			base += "\x00type=" + mediaType
		}
		if seriesEp != "" {
			base += "\x00series=" + seriesEp
		}
		return base, "network", ""
	}
	if u := a.activePlayerURL(); u != "" {
		if hdrID != "" {
			return "net:" + u + "\x00" + hdrID, "network", ""
		}
		return "net:" + u, "network", ""
	}
	return "", "", ""
}

func (a *app) pendingPlaybackProgress(id string) (model.PlaybackProgress, bool) {
	playerProgressMu.Lock()
	defer playerProgressMu.Unlock()
	if writer := playerProgressWriters[a]; writer != nil {
		if pending, ok := writer.pending[id]; ok && pending.epoch == a.storeEpoch.Load() {
			return pending.progress, true
		}
	}
	return model.PlaybackProgress{}, false
}

func readPlaybackProgress(st *store.Store, id, legacyID string, lb *player.LookBackSession) (model.PlaybackProgress, bool) {
	saved, ok, err := st.GetPlaybackProgress(id)
	if err != nil || ok {
		return saved, err == nil && ok
	}
	if legacyID != "" {
		saved, ok, err = st.GetPlaybackProgress(legacyID)
		if err != nil || !ok {
			return saved, false
		}
		// Move the shared legacy checkpoint so reaching the end on this
		// panel cannot revive it after the current checkpoint is cleared.
		if st.MigratePlaybackProgress(legacyID, id) == nil {
			saved, ok, err = st.GetPlaybackProgress(id)
			return saved, err == nil && ok
		}
		return saved, true
	}
	if lb == nil {
		return saved, false
	}
	legacyID = "catchup:" + lb.CatchupURL
	if legacyID == id {
		return saved, false
	}
	saved, ok, err = st.GetPlaybackProgress(legacyID)
	if err != nil {
		return saved, false
	}
	var matches []model.PlaybackProgress
	if lb.IsShift {
		for _, pattern := range legacyShiftProgressPatterns(legacyID) {
			rows, err := st.CatchupProgressByPrefix(pattern.prefix)
			if err != nil {
				continue
			}
			for _, row := range rows {
				timestamp, hasSuffix := strings.CutSuffix(strings.TrimPrefix(row.ID, pattern.prefix), pattern.suffix)
				if hasSuffix && isASCIIDigits(timestamp) {
					matches = append(matches, row)
				}
			}
		}
	}
	if !ok {
		for _, row := range matches {
			if !ok || row.UpdatedAt.After(saved.UpdatedAt) {
				saved, ok = row, true
			}
		}
	}
	if !ok {
		return saved, false
	}
	var duplicates []string
	for _, row := range matches {
		if row.ID != saved.ID {
			duplicates = append(duplicates, row.ID)
		}
	}
	if st.MigratePlaybackProgress(saved.ID, id, duplicates...) == nil {
		saved, ok, err = st.GetPlaybackProgress(id)
		return saved, err == nil && ok
	}
	return saved, true
}

type shiftProgressPattern struct {
	prefix string
	suffix string
}

func legacyShiftProgressPatterns(id string) []shiftProgressPattern {
	const param = "&lutc="
	base, fragment, hasFragment := strings.Cut(id, "#")
	idx := strings.LastIndex(base, param)
	if idx < 0 || !isASCIIDigits(base[idx+len(param):]) {
		return nil
	}
	prefix := base[:idx+len(param)]
	if !hasFragment {
		return []shiftProgressPattern{{prefix: prefix}}
	}
	patterns := []shiftProgressPattern{{prefix: prefix, suffix: "#" + fragment}}
	// Older URLs appended the shift parameters after the fragment.
	utc := max(strings.LastIndex(base[:idx], "?utc="), strings.LastIndex(base[:idx], "&utc="))
	if utc >= 0 {
		sep := "?"
		if strings.Contains(base[:utc], "?") || strings.Contains(fragment, "?") {
			sep = "&"
		}
		patterns = append(patterns, shiftProgressPattern{prefix: base[:utc] + "#" + fragment + sep + prefix[utc+1:]})
	}
	return patterns
}

func isASCIIDigits(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

var (
	playerProgressMu      sync.Mutex
	playerProgressWriters = make(map[*app]*playbackProgressWriter)
)

type playbackProgressWriter struct {
	pending map[string]playbackProgressWrite
}

type playbackProgressWrite struct {
	progress model.PlaybackProgress
	epoch    uint64
}

func writePlaybackProgress(st *store.Store, progress model.PlaybackProgress) {
	var err error
	if progress.PositionSec == 0 {
		err = st.DeletePlaybackProgress(progress.ID)
	} else {
		err = st.SavePlaybackProgress(progress)
	}
	if err != nil {
		log.Printf("kankan: persist playback progress: %v", err)
	}
}

func (a *app) persistPlaybackProgress(progress model.PlaybackProgress) {
	if a.storeRestorePending.Load() {
		return
	}
	st := a.store
	epoch := a.storeEpoch.Load()
	if !a.hasDispatcher() {
		finish, err := a.beginUIStoreBarrier("")
		if err != nil {
			return
		}
		defer finish()
		if !a.storeRestorePending.Load() && a.storeEpoch.Load() == epoch {
			writePlaybackProgress(st, progress)
		}
		return
	}
	playerProgressMu.Lock()
	writer := playerProgressWriters[a]
	if writer == nil {
		if !a.beginStoreWrite() {
			playerProgressMu.Unlock()
			return
		}
		writer = &playbackProgressWriter{
			pending: make(map[string]playbackProgressWrite),
		}
		playerProgressWriters[a] = writer
		go a.drainPlaybackProgress(st, writer)
	}
	writer.pending[progress.ID] = playbackProgressWrite{progress: progress, epoch: epoch}
	playerProgressMu.Unlock()
}

// Keep the latest value for each ID visible to reads until SQLite has applied it.
// One drain per app orders periodic saves with later saves and deletions, even
// across player window lifetimes.
func (a *app) drainPlaybackProgress(st *store.Store, writer *playbackProgressWriter) {
	defer a.endStoreWrite()

	pending := writer.pending
	playerProgressMu.Lock()
	for len(pending) != 0 {
		var entry playbackProgressWrite
		for _, entry = range pending {
			break
		}
		playerProgressMu.Unlock()
		func() {
			a.storeRestoreMu.RLock()
			defer a.storeRestoreMu.RUnlock()
			if !a.storeRestorePending.Load() && a.storeEpoch.Load() == entry.epoch {
				writePlaybackProgress(st, entry.progress)
			}
		}()
		playerProgressMu.Lock()
		if pending[entry.progress.ID] == entry {
			delete(pending, entry.progress.ID)
		}
	}
	delete(playerProgressWriters, a)
	playerProgressMu.Unlock()
}

func (a *app) saveActivePlaybackProgress() {
	a.captureActivePlaybackProgress(false)
}

func (a *app) captureActivePlaybackProgress(periodic bool) {
	if a.storeRestorePending.Load() || a.player.isDLNAReceived || a.player.skipPlaybackProgress || a.nativeHLSHidesDuration() {
		return
	}
	attached := a.activePlayerAttached()
	seek := a.player.pendingSeek
	if !a.settings.recordPlaybackProgress || a.store == nil || (!attached && seek == nil) {
		return
	}
	pos := a.currentPlayerPosition()
	dur := a.effectivePlayerDuration()
	id, kind := a.currentPlaybackProgressID()
	if id == "" {
		return
	}
	if seek == nil && a.player.resumeSec > 2 && !a.player.appliedResume {
		return
	}
	progress := model.PlaybackProgress{ID: id, Kind: kind, UpdatedAt: time.Now()}
	if pos <= 2*time.Second || (dur > 0 && dur-pos <= 5*time.Second) {
		a.player.resumeSec = 0
	} else if !attached || dur <= 10*time.Second {
		return
	} else {
		progress.PositionSec = pos.Seconds()
		progress.DurationSec = dur.Seconds()
	}
	a.persistPlaybackProgress(progress)
	// The bookmark is the resume source. Refresh the local history's copy at
	// explicit checkpoints, keeping periodic renders out of the settings table.
	if (!periodic || !a.hasDispatcher()) && a.player.isLocalFile && a.player.localPath != "" {
		a.updateLocalVideoPlaybackPosition(a.player.localPath, progress.PositionSec)
	}
}

// fileURLToLocalPath decodes a file:// URL with the player package's shared
// resolver, so the built-in player, the external launcher and the relay agree
// on the exact local path — including legacy literal-percent spellings such as
// `file:///tmp/100%.mp4` — for the host OS.
func fileURLToLocalPath(rawURL string) (string, bool) {
	return fileURLToLocalPathForOS(rawURL, runtime.GOOS)
}

// fileURLToLocalPathForOS is fileURLToLocalPath with an explicit target OS.
// The shared resolver owns file-URL decoding (literal-percent repair included)
// and the Windows share/namespace rules, so a target classified here opens the
// same path the relay and the external launcher validated.
func fileURLToLocalPathForOS(rawURL, goos string) (string, bool) {
	trimmed := strings.TrimRight(strings.TrimLeft(rawURL, " \t\r\n"), "\r\n")
	if len(trimmed) < len("file://") || !strings.EqualFold(trimmed[:len("file://")], "file://") {
		return "", false
	}
	path, err := player.ResolveMediaInputForOS(trimmed, goos)
	if err != nil {
		return "", false
	}
	return path, true
}

// nativeDecodeEligible reports whether the playback loader opens localPath with
// the native video decoder instead of the FFmpeg relay: a local MP4/M4V/MOV with
// no forced transmux, no video filters, and no audio delay/offset/track changes.
// The loader and the Auto 2 fallback planner share this exact rule so a retry
// that will use the native decoder is never mistaken for an identical FFmpeg
// replay and skipped.
func (a *app) nativeDecodeEligible(localPath string, forceTransmux bool) bool {
	if strings.TrimSpace(localPath) == "" || !isNativeVideoFileExt(localPath) || forceTransmux {
		return false
	}
	if a.settings.autoDeinterlace || a.settings.forceAVSync || a.player.qualityEnhance || a.player.frameInterp {
		return false
	}
	audioDelay := a.player.audioOffsetM
	if a.settings.homePodMode {
		audioDelay -= player.HomePodAudioDelayCompensationMs
	}
	return audioDelay == 0 && !a.player.audioTrackExplicit && a.player.audioTrackIdx == 0
}

func isNativeVideoFileExt(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".mp4", ".m4v", ".mov":
		return true
	default:
		return false
	}
}

func (a *app) preferredDPIEnum() player.PreferredDPI {
	return player.ParsePreferredDPI(a.settings.preferredDPI)
}

func (a *app) activeRouteChannel() model.Channel {
	routes := a.currentPlayerRoutes()
	if len(routes) == 0 {
		return a.player.channel
	}
	idx := a.player.activeRoute
	if idx < 0 || idx >= len(routes) {
		idx = 0
	}
	return routes[idx]
}

func (a *app) restartPlayerPlayback() {
	a.saveActivePlaybackProgress()
	a.loadPlayerPlayback(true)
}

// startPlayerPlayback opens the current channel/route/catchup stream via RelayServer + native GPU ui/video.
func (a *app) startPlayerPlayback() {
	a.loadPlayerPlayback(false)
}

func (a *app) loadPlayerPlayback(restarting bool) {
	a.loadPlayerPlaybackAttempt(restarting, false, playerStartPoint{})
}

func (a *app) loadPlayerPlaybackAttempt(restarting, alreadyDetached bool, initial playerStartPoint) {
	a.loadPlayerPlaybackRoutes(restarting, alreadyDetached, initial, -1)
}

// loadPlayerPlaybackRoutes tries synchronous setup failures in place. Only a
// route that gets past setup can start playback work and refresh the guide.
func (a *app) loadPlayerPlaybackRoutes(restarting, alreadyDetached bool, initial playerStartPoint, next int) {
	defer a.syncDesktopPlaybackState()
	switchedRoute := false
	hadEPG := a.player.epgResult != nil
	for {
		if next >= 0 {
			if !switchedRoute {
				switchedRoute = true
				a.resetPlayerRouteControls()
				a.clearLivePlayerEPG()
				a.player.epgSelectedDay = ""
				a.resetPlayerEPGDateSelection()
				a.resetPlayerEngineFallback()
			}
			a.player.activeRoute = next
			a.playerExtra().routeFailoverHops++
			a.playerExtra().routeZeroProgressHops++
			// Every candidate starts with clean audio controls. A wrap back to
			// the primary live route then re-applies its saved track; an
			// alternate route must never inherit an ordinal restored for a
			// previous candidate (route 0 can fail synchronously and hand the
			// failover on to route 1) — Codex Lane 5 #3.
			a.resetPlayerAudioTrackControls()
			if next == 0 {
				a.restorePersistedChannelAudioTrack()
			}
		}
		route := a.player.activeRoute
		failure := a.preparePlayerPlaybackAttempt(restarting, alreadyDetached, initial, switchedRoute)
		if failure == "" {
			if a.player.activeRoute != route {
				return
			}
			break
		}
		var ok bool
		next, ok = a.nextPlayerRoute()
		if !ok || a.playerSleepProtected() {
			if switchedRoute {
				a.syncActiveRouteFusionOffset()
			}
			if a.tryAutoPlayNextChannel() {
				return
			}
			a.enterTerminalPlaybackFailure(failure)
			return
		}
		// No pipeline started, but the rejected route may have seeded a
		// duration or seek target. Those values belong to that route.
		a.player.pendingSeek = nil
		a.player.knownDuration = 0
		a.player.appliedResume = false
		restarting, alreadyDetached, initial = false, true, playerStartPoint{}
	}
	if !switchedRoute || a.player.loadErr != "" {
		return
	}
	if a.player.loading {
		a.player.statusHint = i18n.Tf(a.settings.language, "当前线路异常，自动切换至线路 %d/%d...",
			a.player.activeRoute+1, len(a.currentPlayerRoutes()))
	}
	if a.isLiveUI() || (hadEPG && a.hasDispatcher()) {
		a.loadPlayerEPGAsync()
	}
}

func (a *app) preparePlayerPlaybackAttempt(restarting, alreadyDetached bool, initial playerStartPoint, switchedRoute bool) string {
	ch := a.player.channel
	if ch == nil {
		a.stopPlayerPlaybackHandles(true)
		a.player.isLocalFile = false
		a.player.localPath = ""
		return ""
	}
	rawURL := a.activePlayerURL()
	if a.player.lookback != nil && strings.TrimSpace(a.player.lookback.CatchupURL) != "" {
		rawURL = a.player.lookback.CatchupURL
	}
	rawURL = normalizePlaybackRawURL(rawURL)

	cfg := a.findConfigByID(a.player.configID)
	activeCh := a.activeRouteChannel()

	stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken := "", "", "", "", ""
	stalkerMediaType, stalkerSeries := "", ""
	if a.player.lookback == nil {
		stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken = a.stalkerParamsForChannel(cfg, activeCh)
		stalkerMediaType, stalkerSeries = stalkerMediaParamsForChannel(activeCh)
		if stalkerEndpoint != "" && source.CanonicalOrigin(stalkerEndpoint) != source.CanonicalOrigin(stalkerPortal) {
			stalkerEndpoint = ""
			stalkerToken = ""
		}
	}

	restartPos, restartDur := initial.position, initial.duration
	wasAppliedResume := a.player.appliedResume
	if restarting && a.isCurrentMediaFinite(0) {
		restartPos = a.currentPlayerPosition()
		restartDur = a.effectivePlayerDuration()
	}

	// Retain loaded sidecar cues while canceling subtitle work from the old player.
	cues, subStatus := a.player.subCues, a.player.subStatus
	preserveCues := a.hasImportedSubtitleCues() &&
		(initial.replayFromBeginning || (restarting && a.player.subASRCancel == nil))
	if !alreadyDetached {
		a.stopPlayerPlaybackHandles(a.settings.clearVideoOnSwitch)
	}
	if restartDur > 0 {
		a.player.knownDuration = restartDur
	} else if a.player.lookback == nil && activeCh != nil {
		if vodDur := activeCh.MediaDuration(); vodDur > 0 {
			a.player.knownDuration = vodDur
		}
	}
	if preserveCues {
		a.replacePlayerSubtitleCues(cues)
		a.player.subStatus = subStatus
	}
	reqID := a.player.loadReqID
	ex := a.playerExtra()
	decKey := a.currentPlayerDecoderSettingsKey()
	if !restarting {
		// A user-driven load (channel switch, route pick, DLNA receive) retries
		// the in-process engine; only the automatic restart chain that follows a
		// native failure stays pinned to the relay.
		a.player.nativeFallbackToRelay = false
		a.player.rateIdx = playerDefaultRateIdx
	} else if ex.decoderSettingsTracked && ex.lastDecoderSettings != decKey {
		// Decoder or engine preferences changed (e.g. hardware decode, deinterlace,
		// A/V sync, or default player): reset fallback latches so the native engine
		// gets a fresh attempt instead of staying pinned to the relay.
		a.resetPlayerEngineFallback()
	}
	ex.lastDecoderSettings = decKey
	ex.decoderSettingsTracked = true
	a.player.loadStartedAt = time.Now()
	a.player.loading = true
	a.player.loadErr = ""
	a.player.failoverHandled = false
	// A new attempt starts with no relay-engine evidence: the startup below
	// records the mode it actually reaches (session on success, RelayStartError
	// on a probe-escalated FFmpeg failure) before any fallback reads it.
	a.playerExtra().lastRelayMode = ""
	a.player.seekPos = 0
	a.player.resumeSec = 0
	receivedMedia := a.isCurrentDLNAReceivedMedia()
	if receivedMedia && a.hasDLNAPendingSeekFor(a.dlnaRecvGen, a.player.dlnaMediaGen) {
		a.queuePlayerSeek(*a.dlnaPendingSeek)
		a.applyPlayerSeek(a.player.pendingSeek, a.player.knownDuration)
		a.reportDLNAReceivedPosition(a.player.pendingSeek.target, a.player.knownDuration)
	} else {
		if restartPos > 0 {
			a.queuePlayerSeek(restartPos)
			a.applyPlayerSeek(a.player.pendingSeek, restartDur)
		}
		if receivedMedia && (restartPos > 0 || restartDur > 0) {
			a.reportDLNAReceivedPosition(restartPos, restartDur)
		}
	}

	refuseLocalOrigin := func() {
		a.player.isLocalFile = false
		a.player.localPath = ""
		if switchedRoute {
			a.syncActiveRouteFusionOffset()
		}
		a.enterTerminalPlaybackFailure(remoteLocalPlaybackError)
	}
	// Explicit picker/OS provenance belongs to the selected route only.
	trustedRoute := a.player.trustedLocalFile && a.player.activeRoute == 0
	allowLocalOrigin := a.allowsLocalFileOrigin(a.player.configID, cfg, activeCh, rawURL, a.player.lookback != nil, stalkerCmd, localFileLaunchBuiltIn, trustedRoute)
	rawIsLocal := rawURL != "" && !isBuiltInNetworkStreamURL(rawURL)
	isFile := rawIsLocal && allowLocalOrigin
	if rawIsLocal && !allowLocalOrigin && stalkerCmd == "" {
		refuseLocalOrigin()
		return ""
	}
	playTarget := rawURL
	if isFile {
		// The built-in backend is a player too: handing it a Windows SMB share
		// or an NT object-manager path leaks the signed-in user's NTLM hash
		// exactly like the external launcher. Validate the raw spelling and the
		// decoded path before either the native engine or video.Open sees it;
		// fileURLToLocalPath uses the player package's shared resolver, so the
		// decoded path is exactly the one the guard validated.
		if !builtInLocalPlaybackTargetAllowed(rawURL, runtime.GOOS) {
			refuseLocalOrigin()
			return ""
		}
		if path, ok := fileURLToLocalPath(rawURL); ok {
			playTarget = path
		}
		if !builtInLocalPlaybackTargetAllowed(playTarget, runtime.GOOS) {
			refuseLocalOrigin()
			return ""
		}
		playTarget = normalizeWindowsLongLocalPath(playTarget, runtime.GOOS)
	}

	splitFusion := a.player.lookback == nil && isSplitFusionChannel(activeCh)
	var fusionAudioURL string
	var fusionAudioLocal bool
	if a.player.lookback == nil && (splitFusion || strings.TrimSpace(activeCh[model.KeyIsFusion]) == "1") {
		routeIsLocal := isFile
		// Both members are playlist metadata. For a configless channel, an
		// authorized local route is also required before consulting local provenance.
		resolveFusionTarget := func(target string) (resolved string, local, ok bool) {
			target = normalizePlaybackRawURL(target)
			if isBuiltInNetworkStreamURL(target) {
				return target, false, true
			}
			trustedTarget := trustedRoute && target == rawURL
			if (cfg == nil && !routeIsLocal) || !a.allowsLocalFileOrigin(a.player.configID, cfg, activeCh, target, false, stalkerCmd, localFileLaunchBuiltIn, trustedTarget) {
				return "", false, false
			}
			// A local fusion member is an input FFmpeg opens directly, so it
			// must clear the same share/namespace guard as the main target.
			if !builtInLocalPlaybackTargetAllowed(target, runtime.GOOS) {
				return "", false, false
			}
			if path, ok := fileURLToLocalPath(target); ok {
				target = path
			}
			if !builtInLocalPlaybackTargetAllowed(target, runtime.GOOS) {
				return "", false, false
			}
			target = normalizeWindowsLongLocalPath(target, runtime.GOOS)
			return target, true, true
		}
		if fv := normalizePlaybackRawURL(activeCh[model.KeyFusionVideo]); fv != "" {
			var ok bool
			playTarget, isFile, ok = resolveFusionTarget(fv)
			if !ok {
				refuseLocalOrigin()
				return ""
			}
		}
		if fa := normalizePlaybackRawURL(activeCh[model.KeyFusionAudio]); fa != "" {
			var ok bool
			fusionAudioURL, fusionAudioLocal, ok = resolveFusionTarget(fa)
			if !ok {
				refuseLocalOrigin()
				return ""
			}
		}
	}
	localPath := ""
	if rawURL == "" && stalkerCmd == "" {
		a.player.isLocalFile = false
		a.player.localPath = ""
		return "播放地址为空"
	}
	if activeCh != nil && dlnaChannelHasCastProvenance(activeCh) && a.player.lookback == nil {
		guardedURL, guard, ok := a.prepareDLNAReplayGuard(activeCh, playTarget)
		if !ok {
			a.player.isLocalFile = false
			a.player.localPath = ""
			return a.trPlayer("播放失败") + ": " + redactDisplayURL(playTarget)
		}
		if guard != nil {
			a.setPlayerDLNAReplayGuard(guard)
			playTarget = guardedURL
		}
	}
	if isFile {
		localPath = playTarget
	}
	a.player.isLocalFile = isFile
	a.player.localPath = localPath
	// Validate before canceling background jobs or looking up resume data. A
	// playlist-level proxy error can affect every route in a merged channel.
	trHint := func(s string) string { return i18n.T(a.settings.language, s) }
	canOpen := !a.disableVideoOpen && a.isLiveUI()
	var proxyURL string
	var baseClient *http.Client
	var handoffJar *browserPlaybackCookieJar
	if canOpen {
		var err error
		proxyURL, err = a.resolveProxyURLForChannel(cfg, activeCh)
		if err != nil {
			a.stopPlayerDLNAReplayGuard()
			return trHint("代理配置无效：") + err.Error()
		}
		baseClient, err = a.httpClientForChannel(cfg, activeCh)
		if err != nil {
			a.stopPlayerDLNAReplayGuard()
			return trHint("代理配置无效：") + err.Error()
		}
		handoffJar = a.browserHandoffCookieJarFor(activeCh)
	}
	if switchedRoute {
		a.syncActiveRouteFusionOffset()
	}
	if !isFile && a.previewMgr != nil {
		// Release router/LAN bandwidth from in-flight background thumbnail or
		// latency captures before opening a live stream (e.g. 4K udpxy).
		a.previewMgr.CancelAll()
		a.clearManualPreviewKeys()
	}

	var lookupProgressID, lookupLegacyProgressID string
	progressEpoch := a.storeEpoch.Load()
	recordProgress := !a.player.isDLNAReceived && !a.player.skipPlaybackProgress && a.settings.recordPlaybackProgress && a.store != nil
	if initial.finite || (restarting && (restartPos > 0 || wasAppliedResume)) {
		a.player.appliedResume = true
		if recordProgress {
			a.player.resumeSec = restartPos.Seconds()
		}
	} else if recordProgress {
		if progID, _, legacyID := a.playbackProgressIDs(); progID != "" {
			if saved, ok := a.pendingPlaybackProgress(progID); ok {
				a.player.resumeSec = saved.PositionSec
			} else if !a.hasDispatcher() || a.disableVideoOpen {
				a.tryApplySavedPlaybackProgress(progID, legacyID, progressEpoch)
			} else {
				lookupProgressID = progID
				lookupLegacyProgressID = legacyID
			}
		}
	}

	// User-facing hints are localized at the source: the concatenated forms can
	// never match a translation key at render time (APTV Ch. 7.8).
	if a.player.lookback != nil {
		a.player.statusHint = trHint("正在加载回看：") + a.player.lookback.ProgramTitle
	} else if activeCh != nil && activeCh.IsMediaVOD() {
		a.player.statusHint = trHint("正在连接...")
	} else {
		a.player.statusHint = trHint("正在连接直播流...")
	}

	if !canOpen {
		a.player.loading = false
		if a.player.lookback != nil {
			a.player.statusHint = trHint("回看就绪：") + a.player.lookback.ProgramTitle
		} else {
			a.player.statusHint = trHint("播放就绪")
		}
		return ""
	}

	headerTarget := activeCh.URL()
	if stalkerCmd == "" && strings.TrimSpace(playTarget) != "" {
		headerTarget = playTarget
	}
	rawUA, rawRef, rawHdrs := a.resolveChannelHeadersForTarget(cfg, activeCh, headerTarget)
	ua, ref, hdrs := rawUA, rawRef, rawHdrs
	if stalkerCmd == "" {
		ref, hdrs = a.scopePlaybackHeadersForTarget(cfg, activeCh, playTarget, ref, hdrs)
	}
	engine := a.playerEngineDecision()
	forceTransmux, transcodeVideo, secondOpen := engine.ForceTransmux, engine.TranscodeVideo, engine.SecondOpen
	effectiveAudioDelay := a.player.audioOffsetM
	if a.settings.homePodMode {
		effectiveAudioDelay -= player.HomePodAudioDelayCompensationMs
	}
	// LookBackSession.IsFinite is the single authority on bounded catchup windows:
	// malformed windows (start == stop) and live-following sessions stay rolling,
	// even when a restart carries a positive DVR duration from the prior player.
	// Explicit browser-sniffed VOD channels also start as finite seekable media so
	// both native playback (skipping live-HLS probing) and FFmpeg relay keep seeking.
	isVOD := a.player.lookback == nil && activeCh != nil && activeCh.IsMediaVOD()
	isFinite := resolvePlaybackStreamFinite(a.player.lookback, time.Now(), initial.finite, isFile, isVOD, restarting, restartDur)
	if !isFinite {
		a.player.rateIdx = playerDefaultRateIdx
	}
	hwDecode := a.settings.hardwareDecode
	rtspTCP := a.settings.rtspOverTCP
	disableSysProxy := a.disableSystemProxyForChannel(cfg, activeCh)

	startFallback := func(loadCtx context.Context, cancel context.CancelFunc, opts player.StreamOptions, audioClient *http.Client, audioTrackIndex int, explicitAudioTrack, restoredAudioTrack bool) {
		client := opts.HTTPClient
		cleanup := func() {
			closeBrowserHandoffIdleConnections(client)
			closeBrowserHandoffIdleConnections(audioClient)
		}
		if a.settings.defaultPlayer == "系统播放器" && a.settings.enhancedSystemPlayer && a.player.nativeFallbackToRelay {
			opts.ForceTransmux = true
		}
		if isFile && !splitFusion && a.nativeDecodeEligible(localPath, opts.ForceTransmux) {
			defer cleanup()
			cancel()
			a.player.loadCancel = nil
			vp, err := video.Open(localPath)
			if err != nil {
				if a.player.playing && a.canFallbackToEnhancedPlayer() && !a.player.triedEnhancedFallback {
					a.player.triedEnhancedFallback = true
					a.player.statusHint = "原生解码失败，正在切换增强引擎..."
					a.loadPlayerPlayback(restarting)
					return
				}
				a.player.loading = false
				a.player.loadErr = trHint("打开本地视频失败：") + err.Error()
				a.player.statusHint = a.player.loadErr
				a.handlePlaybackFailure(reqID)
				return
			}
			a.attachVideoPlayer(vp, nil, nil, nil, localPath, ua, hdrs, proxyURL, hwDecode, rtspTCP, reqID)
			return
		}
		if isFile {
			opts.ForceTransmux = true
		}
		relaySrv := a.relaySrv
		openVideoURL := video.OpenURL
		if a.testOpenVideoURL != nil {
			openVideoURL = a.testOpenVideoURL
		}
		autoplay := a.player.playing

		go func() {
			defer cancel()
			defer cleanup()
			resolvedProbeTarget := playTarget
			mediaHdrs := hdrs
			if stalkerCmd != "" && stalkerPortal != "" && stalkerMAC != "" {
				sc := &source.StalkerClient{
					PortalURL: stalkerPortal,
					MAC:       stalkerMAC,
					Headers:   hdrs,
					Client:    client,
				}
				if stalkerEndpoint != "" && stalkerToken != "" {
					sc.SeedSession(stalkerEndpoint, stalkerToken)
				}
				resolvedURL, cErr := sc.CreateLinkForMedia(loadCtx, stalkerCmd, stalkerMediaType, stalkerSeries)
				if cErr != nil {
					a.dispatchUI(changePlayerChrome, func() {
						if a.player.loadReqID != reqID {
							return
						}
						a.player.loadCancel = nil
						a.player.loading = false
						if a.deferPausedStartupFailure(autoplay) {
							return
						}
						a.player.loadErr = cErr.Error()
						a.player.statusHint = trHint("Stalker 解析播放地址失败：") + cErr.Error()
						a.handlePlaybackFailure(reqID)
					})
					return
				}
				portalOrigin := source.CanonicalOrigin(stalkerPortal)
				resolvedOrigin := source.CanonicalOrigin(resolvedURL)
				if portalOrigin == "" || resolvedOrigin != portalOrigin {
					mediaHdrs = source.StripCredentialHeaders(hdrs)
					opts.Headers = mediaHdrs
					opts.Referer = ""
				}
				opts.URL = resolvedURL
				opts.AllowLocalFile = false
				resolvedProbeTarget = resolvedURL
			}

			var aOpts player.StreamOptions
			var companionAudioProbeHdrs map[string]string
			if fusionAudioURL != "" {
				aOpts = a.companionAudioStreamOptions(opts, audioClient, cfg, activeCh, fusionAudioURL, fusionAudioLocal, audioTrackIndex, explicitAudioTrack, rawRef, rawHdrs)
				companionAudioProbeHdrs = relayAudioProbeHeaders(aOpts.Headers, aOpts.Referer)
			}

			// A restored per-channel preference is not an in-session choice:
			// FFmpeg's optional `-map 0:a:<idx>?` silently drops the audio output
			// when the ordinal does not exist, so confirm the track through the
			// stream's own track list before the relay maps it. HLS variant
			// preselection changes the input FFmpeg opens (the chosen variant or
			// a mini-master instead of the master playlist), so the probe must
			// follow that selection too: the master's aggregate list can confirm
			// an ordinal the chosen variant lacks, muting the stream (Codex 6.2
			// Lane 5 #1). Probe failures fall back to default audio instead of
			// risking a muted stream (Codex Lane 5 #2). The UI state follows the
			// track actually played.
			relayAudioFellBack := false
			probeUA := opts.UserAgent
			probeHdrs := relayAudioProbeHeaders(opts.Headers, opts.Referer)
			probeRelayAudio := func(probeCtx context.Context, target string) (*player.StreamMetrics, error) {
				// Preselection can hand us a variant on another origin; the
				// master playlist's origin-scoped headers must not follow it
				// there (Codex 6.2 Lane 5 #1).
				hdrs := relayAudioProbeHeadersForTarget(probeHdrs, opts.URL, target)
				return player.ProbeStreamInfoWithProxyOpts(probeCtx, "", target, probeUA, hdrs, proxyURL, disableSysProxy, rtspTCP)
			}
			// The video leg of a fusion channel intentionally maps audio track 0
			// because the companion leg carries the audio; only the companion's
			// own validation may report the saved target as fallen back, or a
			// track the companion confirms would be shown as the video leg's 0
			// (Codex 6.2 Lane 5 #3).
			if restoredAudioTrack {
				relayAudioFellBack = validateRelayVideoAudioLeg(loadCtx, &opts, audioTrackIndex, fusionAudioURL, func(resolveCtx context.Context) (*player.HLSResolution, error) {
					return player.ResolveHLSPreselect(resolveCtx, client, opts.URL, opts.PreferredDPI, probeHdrs, probeUA)
				}, probeRelayAudio)
			}

			sess, err := relaySrv.StartSession(loadCtx, opts)
			var audioSess *player.Session
			var audioErr error
			if err == nil && fusionAudioURL != "" {
				// The companion is a different stream with its own track list:
				// a restored preference must be confirmed against it separately.
				// This is also the only leg whose outcome may mark the shared
				// target as fallen back.
				if restoredAudioTrack {
					if validateRestoredRelayAudioTrack(loadCtx, &aOpts, func(resolveCtx context.Context) (*player.HLSResolution, error) {
						return player.ResolveHLSPreselect(resolveCtx, aOpts.HTTPClient, aOpts.URL, opts.PreferredDPI, companionAudioProbeHdrs, probeUA)
					}, func(probeCtx context.Context, target string) (*player.StreamMetrics, error) {
						// The companion is its own origin: scope its probe
						// headers the same way as the primary leg.
						hdrs := relayAudioProbeHeadersForTarget(companionAudioProbeHdrs, aOpts.URL, target)
						return player.ProbeStreamInfoWithProxyOpts(probeCtx, "", target, probeUA, hdrs, proxyURL, disableSysProxy, rtspTCP)
					}) {
						relayAudioFellBack = true
					}
				}
				audioSess, audioErr = relaySrv.StartSession(loadCtx, aOpts)
				if audioErr == nil && audioSess.RelayMode == "hls-proxy" {
					audioErr = checkFusionAudioRelay(loadCtx, audioSess.LocalURL)
				}
			}
			// Runs on the UI thread when playback was superseded or failed to start:
			// StopAsync keeps a slow FFmpeg teardown off the frame that is switching.
			stopSessions := func() {
				if sess != nil {
					stopPlayerRelaySession(sess)
				}
				if audioSess != nil {
					stopPlayerRelaySession(audioSess)
				}
			}
			a.dispatchUI(changePlayerChrome, func() {
				if a.player.loadReqID != reqID {
					stopSessions()
					return
				}
				a.player.loadCancel = nil
				// Wake owns the next attempt for this parked live load. Drop any
				// queued startup result, including one that completed during sleep.
				if a.playerWakeReconnectPending() {
					stopSessions()
					a.player.loading = false
					return
				}
				if err != nil {
					stopSessions()
					a.player.loading = false
					if a.deferPausedStartupFailure(autoplay) {
						return
					}
					a.player.loadErr = err.Error()
					a.player.statusHint = trHint("播放启动失败：") + err.Error()
					// StartSession can escalate to FFmpeg after probing the media even
					// when ForceTransmux is false; record the engine it actually
					// attempted so the fallback never re-runs it as the "other" one.
					a.playerExtra().lastRelayMode = player.FailedRelayMode(err)
					a.handlePlaybackFailure(reqID)
					return
				}
				// StartSession succeeded: record the running engine before a later
				// audio-track or native-player failure can trigger a fallback.
				a.playerExtra().lastRelayMode = sess.RelayMode
				if audioErr != nil {
					stopSessions()
					if a.deferPausedStartupFailure(autoplay) {
						a.player.loading = false
						return
					}
					// The fusion track failed during its own startup; the mode it
					// attempted is the engine evidence for the fallback.
					a.playerExtra().lastRelayMode = player.FailedRelayMode(audioErr)
					a.failFusionAudioPlayback(reqID, "融合音轨启动失败", audioErr)
					return
				}
				vp, vErr := openVideoURL(sess.LocalURL)
				if vErr != nil {
					stopSessions()
					a.player.loading = false
					if a.deferPausedStartupFailure(autoplay) {
						return
					}
					a.player.loadErr = vErr.Error()
					a.player.statusHint = trHint("原生播放器打开失败：") + vErr.Error()
					a.handlePlaybackFailure(reqID)
					return
				}
				var audioVP *ui.VideoPlayer
				if audioSess != nil {
					var aErr error
					audioVP, aErr = openVideoURL(audioSess.LocalURL)
					if aErr != nil {
						vp.Close()
						stopSessions()
						if a.deferPausedStartupFailure(autoplay) {
							a.player.loading = false
							return
						}
						a.failFusionAudioPlayback(reqID, "融合音轨打开失败", aErr)
						return
					}
				}
				a.applyRelayAudioStartupResult(relayAudioFellBack, audioTrackIndex)
				a.attachVideoPlayerWithAudioHeaders(vp, audioVP, sess, audioSess, resolvedProbeTarget, ua, mediaHdrs, companionAudioProbeHdrs, proxyURL, hwDecode, rtspTCP, reqID)
			})
		}()
	}
	start := func() {
		timeoutSec := max(2, int(a.settings.playTimeout))
		loadCtx, cancel := context.WithTimeout(a.baseContext(), time.Duration(timeoutSec+12)*time.Second)
		a.player.loadCancel = cancel

		// Cookie scoping travels with each leg's transport. Create the guarded
		// pools after resume lookup and apply each leg's own origin policy.
		client := browserHandoffCookieTransportWithJar(baseClient, handoffJar, playTarget)
		var audioClient *http.Client
		if fusionAudioURL != "" {
			audioClient = browserHandoffCookieTransportWithJar(baseClient, handoffJar, fusionAudioURL)
		}
		audioTrackIndex, explicitAudioTrack, restoredAudioTrack := a.relayAudioTargetOrdinal()
		opts := player.StreamOptions{
			URL:                   playTarget,
			Headers:               hdrs,
			UserAgent:             ua,
			Referer:               ref,
			ProxyURL:              proxyURL,
			DisableSystemProxy:    disableSysProxy,
			AllowLocalFile:        isFile,
			PreferredDPI:          a.preferredDPIEnum(),
			HLSPreselect:          a.settings.hlsVariantPreselect,
			HardwareDecode:        hwDecode,
			AutoDeinterlace:       a.settings.autoDeinterlace,
			ForceAVSync:           a.settings.forceAVSync,
			QualityEnhance:        a.player.qualityEnhance,
			FrameInterp:           a.player.frameInterp,
			TranscodeVideo:        transcodeVideo,
			DeinterlaceDoubleRate: a.settings.deinterlaceDoubleRate,
			RTSPRedirect:          a.settings.rtspRedirect,
			RTSPOverTCP:           rtspTCP,
			AudioDelayMs:          effectiveAudioDelay,
			AudioTrackIndex:       audioTrackIndex,
			ExplicitAudioTrack:    explicitAudioTrack,
			IsFinite:              isFinite,
			ForceTransmux:         forceTransmux,
			SecondOpen:            secondOpen,
			// A "自动 2" system-fallback retry must stay on the System engine's
			// HTTP-proxy path: the probe would otherwise escalate an extensionless
			// HTTP stream straight back into the FFmpeg engine that just failed.
			DisableProbeEscalation: engine.DisableProbeEscalation,
			MiniBufferTimeSec:      max(1, int(a.settings.miniBufferTime)),
			OptimizeMulticast:      a.settings.optimizeMulticast,
			Timeout:                time.Duration(timeoutSec) * time.Second,
			HTTPClient:             client,
		}
		opts.ProxyURL, opts.DisableSystemProxy = browserHandoffRelayProxyOptions(client, opts.ProxyURL, opts.DisableSystemProxy)
		if fusionAudioURL != "" {
			opts.AudioTrackIndex = 0
			opts.ExplicitAudioTrack = false
		}
		fallback := func() {
			startFallback(loadCtx, cancel, opts, audioClient, audioTrackIndex, explicitAudioTrack, restoredAudioTrack)
		}
		// The in-process engine gets the first attempt when it can carry this
		// request. ForceTransmux still selects the downstream relay's engine.
		if a.nativePlaybackEligible(isFile, splitFusion, stalkerCmd, fusionAudioURL, engine, opts) &&
			a.startNativePlayerPlayback(loadCtx, cancel, reqID, opts, proxyURL, fallback) {
			closeBrowserHandoffIdleConnections(client)
			return
		}
		fallback()
	}
	if !isFile && lookupProgressID == "" {
		start()
		return ""
	}
	ctx, cancelLookup := context.WithCancel(a.baseContext())
	a.player.loadCancel = cancelLookup
	var lookback *player.LookBackSession
	if lb := a.player.lookback; lb != nil {
		snapshot := *lb
		lookback = &snapshot
	}
	st := a.store
	lookup := func() {
		var pos float64
		if lookupProgressID != "" && ctx.Err() == nil && a.beginStoreWrite() {
			// Legacy progress lookup may migrate the old ID in SQLite.
			func() {
				defer a.endStoreWrite()
				a.storeRestoreMu.RLock()
				defer a.storeRestoreMu.RUnlock()
				if a.storeRestorePending.Load() || a.storeEpoch.Load() != progressEpoch || ctx.Err() != nil {
					return
				}
				if saved, ok := readPlaybackProgress(st, lookupProgressID, lookupLegacyProgressID, lookback); ok {
					pos = saved.PositionSec
				}
			}()
		}
		var statErr error
		var dir bool
		if isFile && ctx.Err() == nil {
			var info os.FileInfo
			info, statErr = os.Stat(localPath)
			dir = info != nil && info.IsDir()
		}
		if ctx.Err() != nil {
			return
		}
		a.dispatchUI(changePlayerChrome, func() {
			if ctx.Err() != nil || a.player.loadReqID != reqID {
				return
			}
			cancelLookup()
			a.player.loadCancel = nil
			if statErr != nil {
				a.failPlayerRouteSetup(trHint("本地文件不存在：") + statErr.Error())
				return
			}
			if dir {
				a.failPlayerRouteSetup("本地路径是文件夹，不是视频文件")
				return
			}
			if pos > 2 && a.storeEpoch.Load() == progressEpoch {
				a.player.resumeSec = pos
			}
			start()
		})
	}
	if isFile {
		runFileMetadata(ctx, lookup)
	} else {
		go lookup()
	}
	return ""
}

func (a *app) tryApplySavedPlaybackProgress(id, legacyID string, epoch uint64) {
	// A synchronous resume lookup can write when it migrates a legacy ID.
	finish, err := a.beginUIStoreBarrier("")
	if err != nil {
		return
	}
	defer finish()
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != epoch {
		return
	}
	if saved, ok := readPlaybackProgress(a.store, id, legacyID, a.player.lookback); ok && saved.PositionSec > 2 {
		a.player.resumeSec = saved.PositionSec
	}
}

// A load opened for paused preloading can try another engine or route while
// staying silent. An explicit Pause during an active load defers its recovery.
func (a *app) deferPausedStartupFailure(autoplay bool) bool {
	ex := a.playerExtra()
	if !a.playerSleepProtected() && (a.player.playing || (!autoplay && !ex.playbackRecoveryDeferred)) {
		return false
	}
	ex.playbackRecoveryDeferred = true
	return true
}

// A passthrough session starts before it connects to its origin.
func checkFusionAudioRelay(ctx context.Context, localURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, localURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("音轨中继返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func (a *app) failFusionAudioPlayback(reqID uint64, message string, err error) {
	if a.player.loadReqID != reqID || a.player.failoverHandled {
		return
	}
	// Keep the video timeline available to the restart even with progress
	// recording disabled, or when a previous retry is still seeking.
	if a.isCurrentMediaFinite(0) {
		pos, dur := a.currentPlayerPosition(), a.effectivePlayerDuration()
		a.player.knownDuration = dur
		if pos > 0 {
			a.queuePlayerSeek(pos)
			a.player.pendingSeek.duration = dur
		}
	}
	a.closeActiveVideosAndRelays()
	a.player.loading = false
	a.player.loadErr = a.trPlayer(message) + localeColon(a.settings.language) + err.Error()
	a.player.statusHint = a.player.loadErr
	a.handlePlaybackFailure(reqID)
}

func (a *app) stalkerParamsForChannel(cfg *model.Config, activeCh model.Channel) (cmd, portal, mac, endpoint, token string) {
	if activeCh == nil {
		return "", "", "", "", ""
	}
	cmd = strings.TrimSpace(activeCh[model.KeyStalkerCmd])
	if cmd == "" {
		return "", "", "", "", ""
	}
	cfgPortal, cfgMAC, cfgEndpoint, cfgToken := "", "", "", ""
	if cfg != nil && cfg.Type == model.ConfigTypeStalker {
		cfgPortal = strings.TrimSpace(cfg.RemoteURL)
		cfgMAC = strings.TrimSpace(cfg.Password)
		if cfg.MetaData != nil {
			cfgEndpoint = strings.TrimSpace(cfg.MetaData["endpoint"])
			cfgToken = strings.TrimSpace(cfg.MetaData["token"])
		}
	}
	portal = cfgPortal
	mac = cfgMAC
	endpoint = cfgEndpoint
	token = cfgToken

	overrodeSession := false
	if p := strings.TrimSpace(activeCh[model.KeyStalkerPortal]); p != "" {
		if p != cfgPortal {
			overrodeSession = true
		}
		portal = p
	}
	if m := strings.TrimSpace(activeCh[model.KeyStalkerMAC]); m != "" {
		if playbackStalkerMAC(m) != playbackStalkerMAC(cfgMAC) {
			overrodeSession = true
		}
		mac = m
	}
	if ep := strings.TrimSpace(activeCh[model.KeyStalkerEndpt]); ep != "" {
		if ep != cfgEndpoint {
			overrodeSession = true
		}
		endpoint = ep
	}
	if overrodeSession {
		// Never pair a live config's session token with a saved channel snapshot's overridden
		// portal, MAC, or endpoint; let StalkerClient perform a fresh handshake instead.
		token = ""
	}
	if endpoint != "" && source.CanonicalOrigin(endpoint) != source.CanonicalOrigin(portal) {
		endpoint = ""
		token = ""
	}
	return cmd, portal, mac, endpoint, token
}

func playbackStalkerMAC(raw string) string {
	mac := normalizeStalkerMAC(raw)
	if len(mac) == 12 {
		if _, err := strconv.ParseUint(mac, 16, 48); err == nil {
			return mac[:2] + ":" + mac[2:4] + ":" + mac[4:6] + ":" + mac[6:8] + ":" + mac[8:10] + ":" + mac[10:]
		}
	}
	return mac
}

type videoPlayerFusionAdapter struct {
	*ui.VideoPlayer
	audioOnly bool
	mounted   *bool
}

func (v videoPlayerFusionAdapter) Ready() bool {
	if v.VideoPlayer.Ready() {
		return true
	}
	if v.audioOnly && v.mounted != nil && *v.mounted &&
		v.VideoPlayer.Err() == nil && !v.VideoPlayer.Buffering() &&
		(v.VideoPlayer.Position() > 0 || v.VideoPlayer.Duration() > 0) {
		return true
	}
	return false
}

func (v videoPlayerFusionAdapter) SetRate(r float64) {
	v.VideoPlayer.SetRate(r)
}

// streamOptionsRequireRelay reports features implemented by the FFmpeg relay
// that the native engines cannot apply to the input.
func streamOptionsRequireRelay(opts player.StreamOptions) bool {
	url := strings.ToLower(strings.TrimSpace(opts.URL))
	return opts.FrameInterp ||
		(opts.RTSPRedirect && strings.HasPrefix(url, "rtsp://")) ||
		(opts.OptimizeMulticast && (strings.HasPrefix(url, "udp://") || strings.HasPrefix(url, "rtp://")))
}

func (a *app) currentPlayerDecoderSettingsKey() playerDecoderSettingsKey {
	return playerDecoderSettingsKey{
		defaultPlayer:         a.settings.defaultPlayer,
		enhancedSystemPlayer:  a.settings.enhancedSystemPlayer,
		hardwareDecode:        a.settings.hardwareDecode,
		autoDeinterlace:       a.settings.autoDeinterlace,
		deinterlaceDoubleRate: a.settings.deinterlaceDoubleRate,
		forceAVSync:           a.settings.forceAVSync,
		secondOpen:            a.settings.secondOpen,
	}
}

// normalizeWindowsLongLocalPath adds the Windows extended-length prefix (`\\?\`)
// to absolute drive-letter local paths of 248+ characters so Win32 APIs and
// media decoders do not fail with MAX_PATH limits. URLs, non-Windows paths,
// relative paths, UNC/device paths, and already-prefixed paths are untouched.
func normalizeWindowsLongLocalPath(localPath, goos string) string {
	if goos != "windows" || localPath == "" {
		return localPath
	}
	if isBuiltInNetworkStreamURL(localPath) || strings.HasPrefix(strings.ToLower(localPath), "file://") {
		return localPath
	}
	if strings.HasPrefix(localPath, `\\?\`) || strings.HasPrefix(localPath, `\\.\`) || strings.HasPrefix(localPath, `\\`) {
		return localPath
	}
	if !isWindowsDrivePath(localPath) || len(localPath) < 3 || (localPath[2] != '\\' && localPath[2] != '/') {
		return localPath
	}
	norm := strings.ReplaceAll(localPath, "/", `\`)
	// Verbatim `\\?\` paths bypass Win32 dot-segment and separator normalization:
	// refuse to add the prefix when parent traversal segments are present, and
	// collapse empty and `.` components before checking length or prepending `\\?\`.
	parts := strings.Split(norm[3:], `\`)
	if slices.Contains(parts, "..") {
		return localPath
	}
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cleaned = append(cleaned, part)
	}
	norm = norm[:3] + strings.Join(cleaned, `\`)
	if len(norm) < 248 {
		return localPath
	}
	return `\\?\` + norm
}

// xtreamPortalContextForChannel reports whether cfg/ch belongs to an Xtream
// portal and returns that portal's canonical origin (or "" when the portal URL
// is missing or malformed).
func (a *app) xtreamPortalContextForChannel(cfg *model.Config, ch model.Channel) (string, bool) {
	if ch != nil {
		if srv := strings.TrimSpace(ch[model.KeyXtreamServer]); srv != "" {
			return source.CanonicalOrigin(srv), true
		}
	}
	if cfg != nil && cfg.Type == model.ConfigTypeXtream {
		if srv := strings.TrimSpace(cfg.RemoteURL); srv != "" {
			return source.CanonicalOrigin(srv), true
		}
		return "", true
	}
	if cfg != nil && cfg.Type == model.ConfigTypeMerge && ch != nil {
		if mergeSrcID := strings.TrimSpace(ch[model.KeyMergeSourceID]); mergeSrcID != "" {
			if src := a.findConfigByID(mergeSrcID); src != nil && src.Type == model.ConfigTypeXtream {
				if srv := strings.TrimSpace(src.RemoteURL); srv != "" {
					return source.CanonicalOrigin(srv), true
				}
				return "", true
			}
		}
	}
	return "", false
}

// scopePlaybackHeadersForTarget prevents portal-scoped credentials (such as
// Authorization and Cookie from an Xtream portal config) from being forwarded
// to a third-party direct_source / playback origin or non-HTTP scheme.
func (a *app) scopePlaybackHeadersForTarget(cfg *model.Config, ch model.Channel, targetURL, ref string, hdrs map[string]string) (string, map[string]string) {
	portalOrigin, isXtream := a.xtreamPortalContextForChannel(cfg, ch)
	if !isXtream || strings.TrimSpace(targetURL) == "" {
		return ref, hdrs
	}
	targetOrigin := source.CanonicalOrigin(targetURL)
	if portalOrigin != "" && targetOrigin != "" && targetOrigin == portalOrigin {
		return ref, hdrs
	}
	return "", source.StripCredentialHeaders(hdrs)
}

// scopeCompanionAudioHeaders derives the Referer and headers a FusionSync
// companion audio stream may send. Cross-origin companion audio must never
// inherit credentials, Connection-nominated headers, or Referer from an
// Xtream portal, a Stalker portal, or the primary video leg.
func (a *app) scopeCompanionAudioHeaders(cfg *model.Config, ch model.Channel, videoURL, audioURL, ref string, hdrs map[string]string) (string, map[string]string) {
	ref, hdrs = a.scopePlaybackHeadersForTarget(cfg, ch, audioURL, ref, hdrs)
	audioOrigin := source.CanonicalOrigin(audioURL)
	if stalkerCmd, stalkerPortal, _, _, _ := a.stalkerParamsForChannel(cfg, ch); stalkerCmd != "" {
		portalOrigin := source.CanonicalOrigin(stalkerPortal)
		if portalOrigin == "" || audioOrigin == "" || audioOrigin != portalOrigin {
			hdrs = source.StripCredentialHeaders(player.FilterNominatedHeaders(hdrs))
			ref = ""
		}
	}
	videoOrigin := source.CanonicalOrigin(videoURL)
	if audioOrigin == "" || videoOrigin == "" || audioOrigin != videoOrigin {
		hdrs = source.StripCredentialHeaders(player.FilterNominatedHeaders(hdrs))
		ref = ""
	}
	return ref, hdrs
}

// companionAudioStreamOptions derives origin-scoped StreamOptions for a
// FusionSync companion audio leg, including its own dial-guarded HTTP client
// and cross-origin-stripped headers/Referer.
func (a *app) companionAudioStreamOptions(
	videoOpts player.StreamOptions,
	audioClient *http.Client,
	cfg *model.Config,
	ch model.Channel,
	fusionAudioURL string,
	fusionAudioLocal bool,
	audioTrackIndex int,
	explicitAudioTrack bool,
	rawRef string,
	rawHdrs map[string]string,
) player.StreamOptions {
	aOpts := videoOpts
	aOpts.URL = fusionAudioURL
	aOpts.AllowLocalFile = fusionAudioLocal
	aOpts.IsFinite = aOpts.IsFinite || fusionAudioLocal
	aOpts.AudioDelayMs = 0
	aOpts.AutoDeinterlace = false
	aOpts.QualityEnhance = false
	aOpts.FrameInterp = false
	aOpts.DeinterlaceDoubleRate = false
	aOpts.AudioTrackIndex = audioTrackIndex
	aOpts.ExplicitAudioTrack = explicitAudioTrack
	if audioClient != nil {
		aOpts.HTTPClient = audioClient
	}
	aRef, aHdrs := a.scopeCompanionAudioHeaders(cfg, ch, videoOpts.URL, fusionAudioURL, rawRef, rawHdrs)
	aOpts.Referer = aRef
	aOpts.Headers = aHdrs
	return aOpts
}

// dlnaCastTargetHeaders scopes the headers a DLNA cast may send to targetURL.
// A live cast resolves the channel URL, but a catch-up cast plays
// lookback.CatchupURL instead: that archive can live on a different origin from
// the portal, so the same Xtream credential scoping must run against the
// archive URL rather than being skipped merely because a lookback is active.
func (a *app) dlnaCastTargetHeaders(cfg *model.Config, ch model.Channel, targetURL, ref string, hdrs map[string]string) (string, map[string]string) {
	return a.scopePlaybackHeadersForTarget(cfg, ch, targetURL, ref, hdrs)
}

// dlnaCastStalkerRoute carries the Stalker resolution parameters a cast worker
// needs after the UI thread has scoped the headers.
type dlnaCastStalkerRoute struct {
	cmd, portal, mac, endpoint, token string
	mediaType, series                 string
	needResolve                       bool
}

// dlnaCastHeaderScoping resolves the URL, referer and headers one cast target
// may send, plus the Stalker parameters its worker must resolve. A live cast
// may rewrite the URL through the Stalker probe resolution and scope portal
// credentials to the resolved origin; a catch-up cast plays
// lookback.CatchupURL instead, which can live on another origin, so its
// headers are scoped against that archive URL too. Local files keep theirs.
func (a *app) dlnaCastHeaderScoping(cfg *model.Config, ch model.Channel, rawURL, ref string, hdrs map[string]string, isLocal bool) (string, string, map[string]string, dlnaCastStalkerRoute) {
	var stalker dlnaCastStalkerRoute
	castHdrs := hdrs
	castRef := ref
	if a.player.lookback == nil && !isLocal {
		stalker.cmd, stalker.portal, stalker.mac, stalker.endpoint, stalker.token = a.stalkerParamsForChannel(cfg, ch)
		stalker.mediaType, stalker.series = stalkerMediaParamsForChannel(ch)
		if stalker.endpoint != "" && source.CanonicalOrigin(stalker.endpoint) != source.CanonicalOrigin(stalker.portal) {
			stalker.endpoint = ""
			stalker.token = ""
		}
		if stalker.cmd != "" {
			if resolved := strings.TrimSpace(a.player.activeProbeURL); a.activePlayerAttached() && resolved != "" && resolved != strings.TrimSpace(rawURL) {
				rawURL = resolved
				portalOrigin := source.CanonicalOrigin(stalker.portal)
				if portalOrigin == "" || source.CanonicalOrigin(rawURL) != portalOrigin {
					castHdrs = source.StripCredentialHeaders(hdrs)
					castRef = ""
				}
			} else if stalker.portal != "" && stalker.mac != "" {
				stalker.needResolve = true
			}
		} else {
			castRef, castHdrs = a.scopePlaybackHeadersForTarget(cfg, ch, rawURL, castRef, castHdrs)
		}
	} else if !isLocal {
		// A catch-up cast plays lookback.CatchupURL, which frequently lives on a
		// different origin than the channel portal. Scope the portal's
		// Authorization/Cookie/Referer against the archive URL exactly as a live
		// cast does, instead of leaking them to the third-party origin.
		castRef, castHdrs = a.dlnaCastTargetHeaders(cfg, ch, rawURL, castRef, castHdrs)
	}
	return rawURL, castRef, castHdrs, stalker
}

// ownsLocalRelayURL reports whether rawURL is the exact LocalURL of an active
// relay session owned by this app (never guessing from /proxy/ or /hls/ paths).
func (a *app) ownsLocalRelayURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	if a.player.relaySess != nil && a.player.relaySess.LocalURL != "" && trimmed == a.player.relaySess.LocalURL {
		return true
	}
	if a.player.fusionAudioRelaySess != nil && a.player.fusionAudioRelaySess.LocalURL != "" && trimmed == a.player.fusionAudioRelaySess.LocalURL {
		return true
	}
	return a.ownsDLNAGuardProxyURL(trimmed)
}

// nativeProxyPolicyNeedsRelay reports whether opening playTarget on backendKind
// with plannedEngine requires routing through Go's zero-FFmpeg loopback proxy:
//
//   - Any condition already required by player.NeedsNativeProxyRelay (custom
//     ProxyURL, DisableSystemProxy, URL userinfo, credentialed headers,
//     malformed HTTP(S) URLs).
//   - Windows: every HTTP(S) target not already owned by an active app relay
//     session, rather than exempting arbitrary loopback URLs merely shaped like
//     /proxy/ or /hls/.
//   - macOS KSPlayer: when KSPlayer can run (any engine other than forced
//     AVPlayer), FFmpeg's HLS demuxer drops tls_verify=1 on child playlist /
//     segment HTTPS fetches and KSPlayer's setHttpProxy() only mirrors the
//     macOS HTTP proxy / inherited http_proxy env instead of Go's netx proxy
//     policy (HTTPS/SOCKS/PAC/NO_PROXY). Routing HTTPS streams and any HTTP(S)
//     stream affected by system/env proxy policy through StartNativeProxySession
//     enforces strict TLS verification and Go proxy policy on every child request.
func nativeProxyPolicyNeedsRelay(goos, backendKind, plannedEngine, playTarget, proxyURL string, disableSysProxy bool, hdrs map[string]string, ownedRelay, hasProxyPolicy bool) bool {
	if player.NeedsNativeProxyRelayForOS(goos, playTarget, proxyURL, disableSysProxy, hdrs) {
		return true
	}
	trimmed := strings.TrimSpace(playTarget)
	if !isHTTPOrHTTPSURL(trimmed) {
		return false
	}
	if goos == "windows" || goos == "linux" {
		return !ownedRelay
	}
	if goos == "darwin" &&
		strings.EqualFold(strings.TrimSpace(backendKind), backendKindAppleplayer) &&
		!strings.EqualFold(strings.TrimSpace(plannedEngine), player.EngineAVPlayer) &&
		!ownedRelay {
		if strings.HasPrefix(strings.ToLower(trimmed), "https://") || hasProxyPolicy {
			return true
		}
	}
	return false
}

func (a *app) nativePlaybackEligible(isFile, splitFusion bool, stalkerCmd, fusionAudioURL string, engine playbackEngineDecision, opts player.StreamOptions) bool {
	if a.player.nativeFallbackToRelay || engine.RelayFallback || opts.TranscodeVideo || streamOptionsRequireRelay(opts) {
		return false
	}
	// An in-session explicit selection on the relay needs the relay's FFmpeg
	// track mapping. A restored per-channel preference or a track picked on a
	// native engine can be switched live once the native engine publishes its
	// track list (syncNativeAudioTrack), so those stay eligible for native.
	audioTrackNeedsRelay := opts.ExplicitAudioTrack ||
		(opts.AudioTrackIndex != 0 && !a.player.audioTrackRestored && !a.playerExtra().audioTrackFromNative)
	return fusionAudioURL == "" &&
		player.ShouldUseNativeBackend(a.disableVideoOpen, a.isLiveUI(), splitFusion, isFile, stalkerCmd) &&
		!audioTrackNeedsRelay
}

// startNativePlayerPlayback opens the in-process engine on the UI thread, or
// defers the decision when it needs a macOS system proxy lookup. A deferred
// attempt owns fallback as well as the native open.
func (a *app) startNativePlayerPlayback(loadCtx context.Context, cancel context.CancelFunc, reqID uint64, opts player.StreamOptions, proxyURL string, fallback func()) bool {
	if a.player.nativeFallbackToRelay || loadCtx.Err() != nil {
		return false
	}
	surf := a.player.nativeSurf
	if surf == nil {
		created, err := newNativePlayerSurface()
		if err != nil || created == nil {
			if created != nil {
				_ = created.Close()
			}
			if player.NativeFailureShouldFallbackToRelay(err, "", false) {
				a.player.nativeFallbackToRelay = true
			}
			return false
		}
		surf = created
		a.player.nativeSurf = surf
	}

	if !opts.IsFinite {
		a.player.rateIdx = playerDefaultRateIdx
	}
	openCfg := player.NativeOpenConfig{
		PlayURL:               opts.URL,
		DefaultPlayer:         a.settings.defaultPlayer,
		BackendKind:           surf.BackendKind(),
		UserAgent:             opts.UserAgent,
		Referer:               opts.Referer,
		Headers:               opts.Headers,
		PreferredDPI:          string(opts.PreferredDPI),
		TimeoutSec:            int(a.settings.playTimeout),
		ForceAVSync:           opts.ForceAVSync,
		HardwareDecode:        opts.HardwareDecode,
		SecondOpen:            opts.SecondOpen,
		MiniBufferSec:         float64(a.settings.miniBufferTime),
		AutoDeinterlace:       opts.AutoDeinterlace,
		DeinterlaceDoubleRate: opts.DeinterlaceDoubleRate,
		RTSPOverTCP:           opts.RTSPOverTCP,
		HomePodMode:           a.settings.homePodMode,
		AudioOffsetMs:         a.player.audioOffsetM,
		QualityEnhance:        opts.QualityEnhance,
		FrameInterp:           opts.FrameInterp,
	}
	plannedEngine := player.PlanNativeOpenRequest(openCfg).Engine
	ownedRelay := a.ownsLocalRelayURL(opts.URL)
	// The browser handoff's per-request cookies live on the playback client,
	// so its native engine must fetch through the loopback proxy too.
	needsProxy := clientHasBrowserHandoffCookies(opts.HTTPClient) ||
		nativeProxyPolicyNeedsRelay(runtime.GOOS, openCfg.BackendKind, plannedEngine,
			opts.URL, proxyURL, opts.DisableSystemProxy, opts.Headers, ownedRelay, false)
	open := func(useProxy bool) bool {
		return a.openNativePlayerPlayback(loadCtx, cancel, reqID, opts, proxyURL, surf, openCfg, useProxy, fallback)
	}
	if !needsProxy && runtime.GOOS == "darwin" &&
		strings.EqualFold(strings.TrimSpace(openCfg.BackendKind), backendKindAppleplayer) &&
		!strings.EqualFold(strings.TrimSpace(plannedEngine), player.EngineAVPlayer) &&
		!ownedRelay && isHTTPOrHTTPSURL(opts.URL) {
		if source.HasSystemProxyEnv() {
			return open(true)
		}
		if a.hasDispatcher() {
			a.deferNativePlayerProxyLookup(loadCtx, reqID, opts.URL, source.EffectiveSystemProxyForURLWithError, func(useProxy bool) {
				if !open(useProxy) {
					fallback()
				}
			})
			return true
		}
		// Headless callers have no UI dispatcher and stay synchronous.
		proxy, err := source.EffectiveSystemProxyForURLWithError(opts.URL)
		needsProxy = err != nil || proxy != ""
	}
	return open(needsProxy)
}

func clientHasBrowserHandoffCookies(client *http.Client) bool {
	if client == nil {
		return false
	}
	_, ok := client.Transport.(*browserHandoffCookieTransport)
	return ok
}

// deferNativePlayerProxyLookup keeps PAC evaluation off the UI thread. The
// resolver itself does not accept a context, so check the load on return before
// the continuation can touch the warm surface.
func (a *app) deferNativePlayerProxyLookup(ctx context.Context, reqID uint64, target string, lookup func(string) (string, error), finish func(bool)) {
	go func() {
		if ctx.Err() == context.Canceled {
			return
		}
		proxy, err := lookup(target)
		a.dispatchUI(changePlayerChrome, func() {
			if ctx.Err() == context.Canceled || a.player.loadReqID != reqID || a.isShuttingDown() {
				return
			}
			if a.playerWakeReconnectPending() {
				a.player.loading = false
				if cancel := a.player.loadCancel; cancel != nil {
					a.player.loadCancel = nil
					cancel()
				}
				return
			}
			finish(err != nil || proxy != "")
		})
	}()
}

// openNativePlayerPlayback runs on the UI thread. The current transport
// controls may have changed while the route was being resolved.
func (a *app) openNativePlayerPlayback(loadCtx context.Context, cancel context.CancelFunc, reqID uint64, opts player.StreamOptions, proxyURL string, surf nativePlayerSurface, openCfg player.NativeOpenConfig, needsProxy bool, fallback func()) bool {
	if loadCtx.Err() != nil {
		return false
	}
	var startedSess *player.Session
	if needsProxy {
		if a.relaySrv == nil {
			return false
		}
		proxyOpts := opts
		// Native engine selects HLS variants and applies audio delay in-process;
		// keeping HLSPreselect/AudioDelayMs off avoids blocking the UI thread on
		// upstream playlist pre-fetch or tripping FFmpeg-only proxy validation.
		// Audio-track options are likewise the native surface's job: the loopback
		// proxy is a byte pass-through, so a restored per-channel preference must
		// not disqualify the proxy (or the native path) for this stream.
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
		sess, err := a.relaySrv.StartNativeProxySession(loadCtx, proxyOpts)
		if err != nil {
			// The loopback proxy cannot carry this stream (non-HTTP scheme,
			// FFmpeg-only processing, ...): keep the surface warm but leave this
			// load to the relay.
			a.player.nativeFallbackToRelay = player.NativeFailureShouldFallbackToRelay(err, surf.BackendKind(), false)
			return false
		}
		a.player.relaySess = sess
		startedSess = sess
		openCfg.PlayURL = sess.LocalURL
		openCfg.UserAgent, openCfg.Referer, openCfg.Headers = "", "", nil
	}
	if loadCtx.Err() != nil {
		if startedSess != nil && a.player.relaySess == startedSess {
			stopPlayerRelaySession(startedSess)
			a.player.relaySess = nil
		}
		return false
	}

	// Classify the load once, from the app's own evidence, before the engine's
	// duration is allowed to mean anything. Ambiguous HTTP feeds are probed
	// before submitting Open ONLY when playback goes through our native proxy
	// session (which shares the initial upstream response 1-shot so single-use
	// playback URLs are never consumed twice). Direct non-proxied opens skip
	// the pre-open GET and leave post-open classification armed instead.
	nativeKind := a.nativeLoadKindForOpen(opts)
	if nativeKind == nativeLoadUnknown && startedSess != nil && nativeHLSProbeCandidate(opts.URL) {
		probe := nativeHLSProbe{
			client: http.DefaultClient, url: openCfg.PlayURL, mediaURL: opts.URL,
			ua: openCfg.UserAgent, headers: openCfg.Headers, preferredDPI: opts.PreferredDPI, ownedRelay: true,
		}
		if a.hasDispatcher() {
			ex := a.playerExtra()
			if ex.nativeHLSCancel != nil {
				ex.nativeHLSCancel()
			}
			probeCtx, probeCancel := context.WithTimeout(loadCtx, nativePreOpenProbeTimeout)
			ex.nativeHLSCancel = probeCancel
			ex.nativeHLS = nativeHLSChecking
			ex.nativeHLSProbe = nil
			startedSess.BeginPreOpenProbe()
			go func() {
				defer probeCancel()
				defer startedSess.EndPreOpenProbe()
				result := probe.classify(probeCtx)
				startedSess.EndPreOpenProbe()
				a.dispatchUI(changePlayerChrome, func() {
					if loadCtx.Err() != nil || a.player.loadReqID != reqID || a.player.nativeSurf != surf || a.isShuttingDown() || a.playerWakeReconnectPending() {
						// A pending wake reconnect owns this load: abandon the
						// probe's load completely (cancel its context, drop the
						// spinner, and arm the paused-startup deferral so the
						// reconnect's Play resumes instead of silently failing).
						if a.playerWakeReconnectPending() && a.player.loadReqID == reqID && !a.isShuttingDown() {
							cancel()
							a.player.loading = false
							a.playerExtra().playbackRecoveryDeferred = true
						}
						if a.player.relaySess == startedSess {
							stopPlayerRelaySession(startedSess)
							a.player.relaySess = nil
						}
						return
					}
					ex := a.playerExtra()
					ex.nativeHLSCancel = nil
					resolvedKind := preOpenProbeResultToLoadKind(result)
					if !a.finishNativePlayerOpen(loadCtx, cancel, reqID, opts, proxyURL, surf, openCfg, resolvedKind, needsProxy, startedSess) && fallback != nil {
						fallback()
					}
				})
			}()
			return true
		}
		probeCtx, probeCancel := context.WithTimeout(loadCtx, nativePreOpenProbeTimeout)
		startedSess.BeginPreOpenProbe()
		result := probe.classify(probeCtx)
		startedSess.EndPreOpenProbe()
		probeCancel()
		nativeKind = preOpenProbeResultToLoadKind(result)
	}
	return a.finishNativePlayerOpen(loadCtx, cancel, reqID, opts, proxyURL, surf, openCfg, nativeKind, needsProxy, startedSess)
}

const nativePreOpenProbeTimeout = 1500 * time.Millisecond

// preOpenProbeResultToLoadKind maps a pre-open probe verdict to a load kind.
// Only definitive Live or Finite results lock in the classification; a timed-out
// or inconclusive pre-open probe stays nativeLoadUnknown so post-open probing
// remains armed instead of freezing a transient timeout into a permanent verdict.
func preOpenProbeResultToLoadKind(result nativeHLSProbeResult) nativeLoadKind {
	switch result {
	case nativeHLSProbeLive:
		return nativeLoadLive
	case nativeHLSProbeFinite:
		return nativeLoadFinite
	default:
		return nativeLoadUnknown
	}
}

func (a *app) finishNativePlayerOpen(loadCtx context.Context, cancel context.CancelFunc, reqID uint64, opts player.StreamOptions, proxyURL string, surf nativePlayerSurface, openCfg player.NativeOpenConfig, nativeKind nativeLoadKind, needsProxy bool, startedSess *player.Session) bool {
	openCfg.AspectMode = a.player.aspectIdx
	openCfg.AutoPlay = a.player.playing
	openCfg.Volume = a.player.volume
	openCfg.Muted = a.player.muted
	openCfg.Rate = rateValues[a.player.rateIdx%len(rateValues)]
	openCfg.AllowVolumeBoost = a.settings.allowVolumeBoost
	openCfg.VideoTransform = a.player.videoTransform
	openCfg.VideoColor = a.player.videoColor
	openCfg.LoopFile = playerLoopFileEnabled(a.settings.loopMode, opts.IsFinite, a.player.lookback != nil)
	openCfg.ABLoopA, openCfg.ABLoopB = a.playerABLoopForOpen(opts.IsFinite)
	openCfg.LiveStream = a.nativeOpenLiveStream(nativeKind, opts.URL)
	req := player.PlanNativeOpenRequest(openCfg)
	if err := openNativeSurfaceFromRequest(surf, req); err != nil {
		if startedSess != nil && a.player.relaySess == startedSess {
			stopPlayerRelaySession(startedSess)
			a.player.relaySess = nil
		} else if sess := a.player.relaySess; sess != nil {
			stopPlayerRelaySession(sess)
			a.player.relaySess = nil
		}
		_ = surf.Close()
		if a.player.nativeSurf == surf {
			a.player.nativeSurf = nil
		}
		a.player.nativeActive = false
		a.playerExtra().nativePictureRetained = false
		a.player.nativeSnap = player.BackendSnapshot{}
		if player.NativeFailureShouldFallbackToRelay(err, surf.BackendKind(), false) {
			a.player.nativeFallbackToRelay = true
		}
		return false
	}
	if nativeKind == nativeLoadUnknown && a.hasDispatcher() && nativeHLSProbeCandidate(opts.URL) {
		client := opts.HTTPClient
		ownedRelay := needsProxy || a.ownsLocalRelayURL(openCfg.PlayURL)
		if needsProxy {
			// Use the same loopback route and origin-scoped cookies as playback.
			client = http.DefaultClient
		}
		a.playerExtra().nativeHLSProbe = &nativeHLSProbe{
			client: client, url: openCfg.PlayURL, mediaURL: opts.URL,
			ua: openCfg.UserAgent, headers: openCfg.Headers, preferredDPI: opts.PreferredDPI, ownedRelay: ownedRelay,
		}
	}
	ex := a.playerExtra()
	a.applyNativeLoadKind(ex, nativeKind)
	ex.nativeLoopReqID, ex.nativeLoopFile = reqID, req.LoopFile
	a.attachNativePlayer(surf, reqID, opts.URL, opts.UserAgent, opts.Headers, proxyURL, opts.HardwareDecode, opts.RTSPOverTCP)
	// The load context only bounded startup, so release its timer now.
	cancel()
	return true
}

type nativeHLSState uint8

const (
	nativeHLSUnknown nativeHLSState = iota
	nativeHLSChecking
	nativeHLSLive
	// nativeHLSFinite means the stream was confirmed finite: a bounded catch-up
	// archive, an explicit VOD, or an HLS playlist carrying #EXT-X-ENDLIST /
	// #EXT-X-PLAYLIST-TYPE:VOD. Its engine duration and seekbar are real.
	nativeHLSFinite
)

func (a *app) nativeHLSHidesDuration() bool {
	if !a.hasNativePlayer() {
		return false
	}
	switch a.playerExtra().nativeHLS {
	case nativeHLSChecking, nativeHLSLive:
		return true
	default:
		return false
	}
}

// nativeLoadKind is the single classification of one native load. libmpv
// reports the length of a live HLS/TS sliding window as a positive duration,
// so a duration alone can never decide whether a stream is finite. Finite
// loads (VOD, local files, bounded catch-up) may show a seekbar and resume
// where the user left off; live loads must show LIVE and never latch that
// window as a media length; unknown loads are ambiguous HLS/extensionless
// streams whose liveness the probe still has to settle.
type nativeLoadKind uint8

const (
	nativeLoadUnknown nativeLoadKind = iota
	nativeLoadFinite
	nativeLoadLive
)

// nativeLoadKind returns the classification recorded when the current native
// load was opened (applyNativeLoadKind). The relay path always reports
// unknown: its finite/live rules stay with the relay session.
func (a *app) nativeLoadKind() nativeLoadKind {
	if !a.hasNativePlayer() {
		return nativeLoadUnknown
	}
	switch a.playerExtra().nativeHLS {
	case nativeHLSLive:
		return nativeLoadLive
	case nativeHLSFinite:
		return nativeLoadFinite
	default:
		return nativeLoadUnknown
	}
}

// nativeLoadKindForOpen classifies a native open from the app's own evidence
// before any engine duration is trusted. The order matters: an explicit finite
// target (VOD/Series, local file, catch-up DVR timeline) always keeps its
// timeline, while explicit live channels and live transport protocols/streams
// classify live immediately at open.
func (a *app) nativeLoadKindForOpen(opts player.StreamOptions) nativeLoadKind {
	if opts.IsFinite || a.player.isLocalFile || a.player.lookback != nil {
		return nativeLoadFinite
	}
	mediaURL := strings.TrimSpace(opts.URL)
	if ch := a.activeRouteChannel(); ch != nil {
		if ch.IsMediaVOD() {
			return nativeLoadFinite
		}
		// A Stalker media type other than "itv" is a VOD/series entry even when
		// it predates the explicit media-mode field.
		if mt := strings.ToLower(strings.TrimSpace(ch[model.KeyStalkerMediaType])); mt != "" && mt != "itv" {
			return nativeLoadFinite
		}
		if ch.IsMediaLive() || a.nativeLiveCatalogChannel(ch, mediaURL) {
			return nativeLoadLive
		}
	}
	if nativeLiveTransportURL(mediaURL) {
		return nativeLoadLive
	}
	if nativeFiniteMediaExtension(nativeStreamExtension(mediaURL)) {
		return nativeLoadFinite
	}
	return nativeLoadUnknown
}

// nativeOpenLiveStream decides whether the native backend should enable initial
// live-stream cache buffering (mpv cache-pause-initial=yes). Confirmed live
// loads and rolling live-following catch-up sessions both benefit from initial
// buffering, while rolling catch-up still keeps its DVR timeline via
// nativeLoadFinite. When an HLS load timed out before Open (nativeLoadUnknown),
// non-VOD/non-DLNA/non-local .m3u8/.m3u streams still receive startup buffering
// while post-open classification remains armed to settle their timeline.
func (a *app) nativeOpenLiveStream(kind nativeLoadKind, mediaURL string) bool {
	if a.player.lookback != nil {
		return !a.player.lookback.IsFinite(time.Now())
	}
	if kind == nativeLoadLive {
		return true
	}
	if kind == nativeLoadFinite {
		return false
	}
	if a.player.isLocalFile || a.player.isDLNAReceived || a.isCurrentDLNAReceivedMedia() {
		return false
	}
	if ch := a.activeRouteChannel(); ch != nil && ch.IsMediaVOD() {
		return false
	}
	switch nativeStreamExtension(mediaURL) {
	case ".m3u8", ".m3u":
		return true
	default:
		return false
	}
}

// nativeLiveTransportURL reports whether rawURL uses an inherently live
// transport protocol (RTSP/UDP/RTP/RTMP/SRT/MMS/ICY). HTTP(S) .ts/.flv streams
// can be either bounded recordings or live delivery, so they are classified
// using HTTP length evidence rather than extension alone.
func nativeLiveTransportURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "rtsp", "rtsps", "udp", "rtp", "rtmp", "rtmps", "srt", "mms", "mmsh", "icy":
		return true
	}
	return false
}

// nativeLiveCatalogChannel reports whether an IPTV catalog entry is
// unambiguously live from portal metadata: an Xtream live stream or a Stalker
// live channel. HTTP .ts/.flv URLs in generic M3U playlists are left to the
// HTTP length probe so bounded MPEG-TS recordings keep duration and seeking.
func (a *app) nativeLiveCatalogChannel(ch model.Channel, mediaURL string) bool {
	if ch == nil || ch.IsMediaVOD() || a.player.isDLNAReceived || a.isCurrentDLNAReceivedMedia() {
		return false
	}
	if mt := strings.ToLower(strings.TrimSpace(ch[model.KeyStalkerMediaType])); mt != "" && mt != "itv" {
		return false
	}
	if !a.nativeIPTVCatalogChannel(ch) {
		return false
	}
	cfg := a.findConfigByID(a.player.configID)
	if cfg != nil && cfg.Type == model.ConfigTypeXtream && strings.TrimSpace(ch[model.KeyStreamID]) != "" {
		return true
	}
	return strings.TrimSpace(ch[model.KeyStalkerCmd]) != ""
}

// nativeIPTVCatalogChannel distinguishes an entry that came from a playlist or
// portal from a single address typed into Quick Play (or a kept video history
// entry), which carries no catalog identity.
func (a *app) nativeIPTVCatalogChannel(ch model.Channel) bool {
	if ch == nil {
		return false
	}
	if strings.TrimSpace(a.player.configID) != "" {
		return true
	}
	return strings.TrimSpace(ch[model.KeyStreamID]) != "" || strings.TrimSpace(ch[model.KeyStalkerCmd]) != ""
}

// nativeStreamExtension returns the lowercased path extension of an HTTP(S)
// media URL ("", ".m3u8", ".ts", ...). Non-HTTP URLs and unparsable values have
// no extension: their container is decided by the engine, not the address.
func nativeStreamExtension(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.ToLower(filepath.Ext(u.Path))
}

// nativeFiniteMediaExtension lists the container extensions that mean a finite
// recording. Everything else in a live-shaped load is left live: .ts/.flv
// transport streams, .m3u8/.mpd manifests and extensionless endpoints. The
// native HLS probe refuses those bodies, so a failed probe must never demote
// them to a fake VOD seekbar.
func nativeFiniteMediaExtension(ext string) bool {
	switch ext {
	case ".mp4", ".m4v", ".mov", ".mkv", ".webm", ".avi", ".mp3", ".flac", ".wav":
		return true
	default:
		return false
	}
}

// applyNativeLoadKind records the open-time classification. It runs before the
// surface attaches, so no snapshot can latch a live sliding-window duration as
// the media length, offer a seekbar, or fire a resume seek.
func (a *app) applyNativeLoadKind(ex *playerExtraState, kind nativeLoadKind) {
	switch kind {
	case nativeLoadLive:
		ex.nativeHLS = nativeHLSLive
		ex.nativeHLSProbe = nil
		// A live window's positive duration is the seekable DVR depth, not the
		// media length: never keep it as the timeline or as a resume target.
		a.player.knownDuration = 0
		a.player.pendingSeek = nil
	case nativeLoadFinite:
		ex.nativeHLS = nativeHLSFinite
		ex.nativeHLSProbe = nil
	default:
		ex.nativeHLS = nativeHLSUnknown
	}
}

// applyNativeLiveClassification turns the current load live: the seekbar,
// resume seek, progress checkpoint and loop are all driven off this one state.
func (a *app) applyNativeLiveClassification(ex *playerExtraState) {
	ex.nativeHLS = nativeHLSLive
	a.player.knownDuration = 0
	a.player.pendingSeek = nil
	a.applyPlayerLoopMode()
	a.applyPlayerABLoop(-1, -1)
}

// applyNativeFiniteClassification turns the current load finite: its engine
// duration, seekbar, loop and deferred resume seek become usable again.
func (a *app) applyNativeFiniteClassification(ex *playerExtraState) {
	ex.nativeHLS = nativeHLSFinite
	a.applyPlayerLoopMode()
}

// nativeHLSInconclusiveMeansLive decides what an unresolvable liveness probe
// means for this load. Only an IPTV portal channel with explicit live portal
// identity (StreamID, StalkerCmd, or media-mode=live) on an HLS playlist falls
// back to live on an inconclusive probe; generic M3U catalog entries, static
// DASH (.mpd), and other non-HLS responses never overwrite an existing playback
// duration on an inconclusive/rejected re-fetch.
func (a *app) nativeHLSInconclusiveMeansLive(mediaURL string) bool {
	if a.player.isLocalFile || a.player.lookback != nil ||
		a.player.isDLNAReceived || a.isCurrentDLNAReceivedMedia() {
		return false
	}
	ch := a.activeRouteChannel()
	if ch == nil || ch.IsMediaVOD() {
		return false
	}
	hasPortalLiveID := ch.IsMediaLive() ||
		strings.TrimSpace(ch[model.KeyStreamID]) != "" ||
		strings.TrimSpace(ch[model.KeyStalkerCmd]) != ""
	if !hasPortalLiveID {
		return false
	}
	switch nativeStreamExtension(mediaURL) {
	case ".m3u8", ".m3u":
		return true
	default:
		return false
	}
}

func nativeHLSProbeCandidate(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	switch strings.ToLower(filepath.Ext(u.Path)) {
	case ".mp4", ".m4v", ".m4s", ".mov", ".mkv", ".webm", ".avi", ".mp3", ".flac", ".wav":
		return false
	default:
		return true
	}
}

func (a *app) applySessionManifestLiveness(ex *playerExtraState) bool {
	if a.player.relaySess == nil {
		return false
	}
	switch a.player.relaySess.ManifestLiveness() {
	case player.ManifestLivenessLive:
		ex.nativeHLSProbe = nil
		a.applyNativeLiveClassification(ex)
		return true
	case player.ManifestLivenessFinite:
		ex.nativeHLSProbe = nil
		a.applyNativeFiniteClassification(ex)
		a.applyDeferredSeekIfReady()
		return true
	default:
		return false
	}
}

func (a *app) applyDeferredSeekIfReady() {
	if seek := a.player.pendingSeek; seek != nil && seek.needsApply {
		if seek.probeHoldExpired(time.Now()) {
			// The probe resolved after the bounded hold: the seek is already
			// stale and must never reach the backend.
			a.clearRejectedPendingSeek(seek)
			return
		}
		if a.activePlayerReady() {
			a.applyPlayerSeek(seek, a.effectivePlayerDuration())
		}
	}
}

func (a *app) maybeProbeNativeHLS(ex *playerExtraState) {
	if probe := ex.nativeHLSProbe; probe != nil && (a.player.nativeSnap.DurationSec > 0 || strings.EqualFold(strings.TrimSpace(a.player.nativeSnap.State), "ended")) {
		if a.applySessionManifestLiveness(ex) {
			return
		}
		ex.nativeHLSProbe = nil
		a.startNativeHLSProbe(ex, a.player.nativeSurf, a.player.loadReqID, *probe)
	}
}

type nativeHLSProbe struct {
	client *http.Client
	// url is the address the engine actually opens (the loopback relay when the
	// load is proxied); mediaURL keeps the original channel address so extension
	// evidence survives the proxy rewrite.
	url, mediaURL, ua string
	headers           map[string]string
	preferredDPI      player.PreferredDPI
	ownedRelay        bool
}

// nativeHLSProbeResult is the tri-state outcome of an initial liveness probe.
// Inconclusive is deliberately distinct from finite: a probe that could not
// read the playlist (network error, 403, timeout, non-HLS body) says nothing
// about the stream, and callers must not treat it as a VOD verdict.
type nativeHLSProbeResult uint8

const (
	nativeHLSProbeInconclusive nativeHLSProbeResult = iota
	nativeHLSProbeLive
	nativeHLSProbeFinite
)

var errNativeHLSProbeRestricted = errors.New("native HLS probe destination restricted")

// A native backend can report the length of its seekable live window as a
// duration. Inspect the playlist only when this would affect classification.
func (a *app) startNativeHLSProbe(ex *playerExtraState, surf nativePlayerSurface, reqID uint64, probe nativeHLSProbe) {
	ctx, cancel := context.WithTimeout(a.baseContext(), 3*time.Second)
	ex.nativeHLSCancel = cancel
	ex.nativeHLS = nativeHLSChecking
	go func() {
		defer cancel()
		result, rejected := probe.classifyWithMeta(ctx)
		a.dispatchUI(changePlayerChrome|changePlayerTransport, func() {
			a.applyNativeHLSProbeResultWithRejection(surf, reqID, probe.mediaURL, result, rejected)
		})
	}()
}

// applyNativeHLSProbeResult folds one probe outcome into the load. Stale
// callbacks (a newer load, another surface, or a detached player) are ignored.
func (a *app) applyNativeHLSProbeResult(surf nativePlayerSurface, reqID uint64, mediaURL string, result nativeHLSProbeResult) {
	a.applyNativeHLSProbeResultWithRejection(surf, reqID, mediaURL, result, false)
}

func (a *app) applyNativeHLSProbeResultWithRejection(surf nativePlayerSurface, reqID uint64, mediaURL string, result nativeHLSProbeResult, rejected bool) {
	if a.player.loadReqID != reqID || a.player.nativeSurf != surf || !a.player.nativeActive {
		return
	}
	ex := a.playerExtra()
	ex.nativeHLSCancel = nil
	switch {
	case result == nativeHLSProbeLive:
		a.applyNativeLiveClassification(ex)
		return
	case result == nativeHLSProbeInconclusive:
		if a.applySessionManifestLiveness(ex) {
			return
		}
		// A rejected re-fetch (such as HTTP 410 Gone on a single-use URL after
		// playback already fetched it and reported a duration) must never wipe
		// out the existing timeline or force EOF reconnect.
		if !(rejected && a.player.nativeSnap.DurationSec > 0) && a.nativeHLSInconclusiveMeansLive(mediaURL) {
			a.applyNativeLiveClassification(ex)
			return
		}
	}
	a.applyNativeFiniteClassification(ex)
	a.applyDeferredSeekIfReady()
}

func (p nativeHLSProbe) isLive(ctx context.Context) bool {
	return p.classify(ctx) == nativeHLSProbeLive
}

func (p nativeHLSProbe) classify(ctx context.Context) nativeHLSProbeResult {
	res, _ := p.classifyWithMeta(ctx)
	return res
}

func (p nativeHLSProbe) classifyWithMeta(ctx context.Context) (nativeHLSProbeResult, bool) {
	const maxPlaylistBytes = 4 << 20
	entry, err := url.Parse(strings.TrimSpace(p.url))
	if err != nil || entry.Opaque != "" {
		return nativeHLSProbeInconclusive, false
	}
	entryScheme := strings.ToLower(strings.TrimSpace(entry.Scheme))
	if entryScheme != "http" && entryScheme != "https" {
		return nativeHLSProbeInconclusive, false
	}
	entryHost := entry.Hostname()
	if source.NormalizeMediaHost(entryHost) == "" {
		return nativeHLSProbeInconclusive, false
	}
	relayOrigin := ""
	if p.ownedRelay {
		relayOrigin = source.CanonicalOrigin(entry.String())
		if relayOrigin == "" {
			return nativeHLSProbeInconclusive, false
		}
	}
	entryTier := classifyLogoHost(entryHost)
	if !p.ownedRelay && entryTier == logoHostUnreachable {
		return nativeHLSProbeInconclusive, false
	}
	publicOnly := !p.ownedRelay && !source.IsRestrictedMediaHost(entryHost)
	destinationAllowed := func(u *url.URL) bool {
		if u == nil || u.Opaque != "" {
			return false
		}
		scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
		if scheme != "http" && scheme != "https" {
			return false
		}
		host := u.Hostname()
		if source.NormalizeMediaHost(host) == "" {
			return false
		}
		if p.ownedRelay {
			return source.CanonicalOrigin(u.String()) == relayOrigin
		}
		if publicOnly {
			return !source.IsRestrictedMediaHost(host)
		}
		return logoHostAllowed(classifyLogoHost(host), entryTier)
	}
	if !destinationAllowed(entry) {
		return nativeHLSProbeInconclusive, false
	}
	client := source.SameOriginClient(p.client)
	prevCheck := client.CheckRedirect
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if next == nil || !destinationAllowed(next.URL) {
			return errNativeHLSProbeRestricted
		}
		if prevCheck != nil {
			if err := prevCheck(next, via); err != nil {
				return err
			}
		}
		if next == nil || !destinationAllowed(next.URL) {
			return errNativeHLSProbeRestricted
		}
		return nil
	}
	if publicOnly && !source.IsRestrictedDialGuarded(client) {
		client = source.WithRestrictedDialGuard(client)
		if source.IsRestrictedDialGuarded(client) {
			defer client.CloseIdleConnections()
		}
	}
	// Honor the Connection nomination computed from the original headers before
	// any credential strip removes Connection: the cross-origin variant leg
	// filters the header map, and without the carried set a nominated
	// User-Agent/Referer would be restored from the dedicated fallback fields.
	nominated := player.NominatedHeaders(p.headers)
	if nominatedHeaderPresent(nominated, "accept-encoding") {
		if disabled, changed := source.WithDisabledCompression(client); changed {
			client = disabled
			defer client.CloseIdleConnections()
		}
	}
	inspectTarget := func(target *url.URL, reqHeaders map[string]string, allowNonHLS bool) (string, *url.URL, nativeHLSProbeResult, bool, bool) {
		if !destinationAllowed(target) {
			return "", nil, nativeHLSProbeInconclusive, true, false
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return "", nil, nativeHLSProbeInconclusive, true, false
		}
		source.ForwardHLSDeliveryDirectives(req.URL, nil)
		player.ApplyRelayHeadersNominated(req, reqHeaders, p.ua, nominated)
		req.Header.Del("Range")
		if len(req.Header.Values("Accept-Encoding")) == 0 && !nominatedHeaderPresent(nominated, "accept-encoding") {
			// Negotiate gzip explicitly so net/http's transport does not
			// auto-decompress and erase the wire Content-Length before
			// classifyWithMeta captures it.
			if tr, ok := client.Transport.(*http.Transport); !ok || tr == nil || !tr.DisableCompression {
				req.Header.Set("Accept-Encoding", "gzip")
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", nil, nativeHLSProbeInconclusive, true, false
		}
		if resp.Request != nil && resp.Request.URL != nil && !destinationAllowed(resp.Request.URL) {
			_ = resp.Body.Close()
			return "", nil, nativeHLSProbeInconclusive, true, false
		}
		if resp.StatusCode != http.StatusOK {
			rejected := resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusForbidden ||
				resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound
			_ = resp.Body.Close()
			return "", nil, nativeHLSProbeInconclusive, true, rejected
		}
		// Capture wire Content-Length before gzip decompression clears it.
		wireLength := resp.ContentLength
		if netx.DecodeGzipResponse(resp) != nil {
			_ = resp.Body.Close()
			return "", nil, nativeHLSProbeInconclusive, true, false
		}
		defer resp.Body.Close()
		finalTarget := target
		if resp.Request != nil && resp.Request.URL != nil {
			finalTarget = resp.Request.URL
		}
		mediaType := ""
		if ct := strings.TrimSpace(resp.Header.Get("Content-Type")); ct != "" {
			if parsed, _, parseErr := mime.ParseMediaType(ct); parseErr == nil {
				mediaType = strings.ToLower(strings.TrimSpace(parsed))
			}
		}
		// Use upstream HTTP length evidence to separate bounded recordings
		// (explicit Content-Length >= 0) from unbounded live delivery (< 0).
		// When the loopback proxy parks an open stream during pre-open probing,
		// it passes the original upstream Content-Length in a loopback header.
		upstreamLength := resp.ContentLength
		if upstreamLength < 0 && wireLength >= 0 {
			upstreamLength = wireLength
		}
		if p.ownedRelay {
			if hdr := strings.TrimSpace(resp.Header.Get("X-Kankan-Upstream-Content-Length")); hdr != "" {
				if parsed, parseErr := strconv.ParseInt(hdr, 10, 64); parseErr == nil {
					upstreamLength = parsed
				}
			}
		}
		classifyByLength := func() nativeHLSProbeResult {
			if upstreamLength < 0 {
				return nativeHLSProbeLive
			}
			return nativeHLSProbeFinite
		}
		if allowNonHLS {
			if strings.TrimSpace(resp.Header.Get("Icy-Name")) != "" || strings.TrimSpace(resp.Header.Get("Icy-Metaint")) != "" {
				return "", finalTarget, nativeHLSProbeLive, true, false
			}
			switch mediaType {
			case "video/mp2t", "video/vnd.dlna.mpeg-tts", "application/x-mpegts", "video/x-flv", "flv-application/octet-stream":
				return "", finalTarget, classifyByLength(), true, false
			case "video/mp4", "video/x-matroska", "video/webm", "video/quicktime", "video/x-msvideo", "audio/mp4", "audio/flac", "audio/wav", "audio/x-wav":
				return "", finalTarget, nativeHLSProbeFinite, true, false
			}
		}
		// Read up to 3 MPEG-TS packets (564 bytes) so manifests (#EXTM3U / <MPD)
		// and container magic bytes (MPEG-TS, FLV, MP4, EBML) can be classified
		// without draining an infinite live stream.
		var prefix [564]byte
		n, readErr := io.ReadFull(resp.Body, prefix[:])
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return "", finalTarget, nativeHLSProbeInconclusive, true, false
		}
		raw := prefix[:n]
		head := bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
		trimmedHead := bytes.TrimLeft(head, " \t\r\n")
		if bytes.HasPrefix(trimmedHead, []byte("#EXTM3U")) {
			rest, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes+1-int64(len(raw))))
			if err != nil || len(raw)+len(rest) > maxPlaylistBytes {
				return "", finalTarget, nativeHLSProbeInconclusive, true, false
			}
			return string(head) + string(rest), finalTarget, nativeHLSProbeInconclusive, false, false
		}
		if !allowNonHLS {
			return "", finalTarget, nativeHLSProbeInconclusive, true, false
		}
		isDASH := mediaType == "application/dash+xml" ||
			strings.EqualFold(filepath.Ext(finalTarget.Path), ".mpd") ||
			bytes.Contains(head, []byte("<MPD")) ||
			bytes.Contains(head, []byte("<mpd"))
		if isDASH {
			const maxDASHProbeBytes = 64 << 10
			rest, err := io.ReadAll(io.LimitReader(resp.Body, maxDASHProbeBytes-int64(len(raw))))
			if err != nil {
				return "", finalTarget, nativeHLSProbeInconclusive, true, false
			}
			full := make([]byte, 0, len(head)+len(rest))
			full = append(full, head...)
			full = append(full, rest...)
			return "", finalTarget, parseDASHMPDProbeResult(full), true, false
		}
		if len(raw) >= 4 && raw[0] == 'F' && raw[1] == 'L' && raw[2] == 'V' && raw[3] == 1 {
			return "", finalTarget, classifyByLength(), true, false
		}
		if (len(raw) >= 377 && raw[0] == 0x47 && raw[188] == 0x47 && raw[376] == 0x47) ||
			(len(raw) >= 189 && raw[0] == 0x47 && raw[188] == 0x47 && upstreamLength < 0) {
			return "", finalTarget, classifyByLength(), true, false
		}
		switch nativeStreamExtension(p.mediaURL) {
		case ".ts", ".m2ts", ".mpegts", ".flv":
			return "", finalTarget, classifyByLength(), true, false
		}
		if (len(raw) >= 8 && string(raw[4:8]) == "ftyp") ||
			(len(raw) >= 4 && raw[0] == 0x1a && raw[1] == 0x45 && raw[2] == 0xdf && raw[3] == 0xa3) {
			return "", finalTarget, nativeHLSProbeFinite, true, false
		}
		return "", finalTarget, nativeHLSProbeInconclusive, true, false
	}
	headers := p.headers
	playlist, base, direct, hasDirect, rejected := inspectTarget(entry, headers, true)
	if hasDirect {
		return direct, rejected
	}
	if playlist == "" {
		return nativeHLSProbeInconclusive, rejected
	}
	master, err := player.ParseMasterPlaylist(playlist, base)
	if err != nil {
		return nativeHLSProbeInconclusive, false
	}
	if master != nil {
		variant, ok := player.SelectVariant(master, p.preferredDPI)
		if !ok {
			return nativeHLSProbeInconclusive, false
		}
		target, err := base.Parse(variant.URI)
		if err != nil || !destinationAllowed(target) {
			return nativeHLSProbeInconclusive, false
		}
		if origin := source.CanonicalOrigin(p.url); origin != source.CanonicalOrigin(base.String()) || origin != source.CanonicalOrigin(target.String()) {
			// Honor the Connection nomination before the credential strip
			// removes Connection itself; otherwise a nominated field would
			// survive onto the cross-origin variant request.
			headers = source.StripCredentialHeaders(player.FilterNominatedHeaders(headers))
			target.User = nil
		}
		playlist, _, _, _, rejected = inspectTarget(target, headers, false)
	}
	mediaPlaylist := false
	for line := range strings.SplitSeq(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "#EXT-X-ENDLIST" || line == "#EXT-X-PLAYLIST-TYPE:VOD" {
			return nativeHLSProbeFinite, false
		}
		mediaPlaylist = mediaPlaylist || strings.HasPrefix(line, "#EXT-X-TARGETDURATION:")
	}
	if !mediaPlaylist {
		// A body that parsed as HLS but neither ends nor declares target
		// durations cannot be classified either way.
		return nativeHLSProbeInconclusive, rejected
	}
	return nativeHLSProbeLive, false
}

func nominatedHeaderPresent(nominated map[string]struct{}, name string) bool {
	if _, ok := nominated[name]; ok {
		return true
	}
	for k := range nominated {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// parseDASHMPDProbeResult classifies an MPEG-DASH MPD manifest from its root
// MPD@type attribute: "dynamic" is a live presentation, while "static" (and an
// omitted type, which ISO/IEC 23009-1 defaults to static) is finite VOD.
func parseDASHMPDProbeResult(body []byte) nativeHLSProbeResult {
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nativeHLSProbeInconclusive
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if !strings.EqualFold(se.Name.Local, "MPD") {
			return nativeHLSProbeInconclusive
		}
		for _, attr := range se.Attr {
			if !strings.EqualFold(attr.Name.Local, "type") {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(attr.Value)) {
			case "dynamic":
				return nativeHLSProbeLive
			case "static", "":
				return nativeHLSProbeFinite
			default:
				return nativeHLSProbeInconclusive
			}
		}
		return nativeHLSProbeFinite
	}
}

func nativeSnapshotShowsFirstFrame(snap player.BackendSnapshot) bool {
	state := strings.ToLower(strings.TrimSpace(snap.State))
	switch state {
	case "ready", "playing":
		return true
	case "failed", "idle":
		return false
	}
	return (snap.Width > 0 && snap.Height > 0) || snap.PositionSec > 0
}

func noteNativeFirstFrame(ex *playerExtraState, reqID uint64, snap player.BackendSnapshot) {
	if ex == nil || reqID == 0 || ex.nativeFirstFrameShownReqID == reqID {
		return
	}
	if nativeSnapshotShowsFirstFrame(snap) {
		ex.nativeFirstFrameShownReqID = reqID
	}
}

// A backend can report playing before its first picture or audio samples.
func nativeSnapshotPlaybackStarted(snap player.BackendSnapshot) bool {
	return snap.State == "playing" &&
		((snap.Width > 0 && snap.Height > 0) || nativeLiveSanitizePosition(snap.PositionSec, 0) > 0)
}

// A stream can report dimensions or readiness before its clock moves.
// Preserve both the route failover budget and the one-pass playlist budget
// until playback actually advances so broken routes cannot cycle endlessly.
// The first playing playhead sample establishes this load's baseline; only a
// later sample that moves past it counts as progress. A failing route whose
// engine keeps reporting the same non-zero position therefore never refills
// the budgets on attach.
func (a *app) noteNativePlaybackProgress(snap player.BackendSnapshot) {
	if a.playerSleepProtected() || !strings.EqualFold(strings.TrimSpace(snap.State), "playing") {
		return
	}
	pos := time.Duration(nativeLiveSanitizePosition(snap.PositionSec, 0) * float64(time.Second))
	if !a.notePlaybackProgressSample(pos) {
		return
	}
	ex := a.playerExtra()
	ex.routeFailoverHops = 0
	ex.routeZeroProgressHops = 0
	a.player.autoNextHops = 0
}

// notePlaybackProgressSample records the first playhead sample of the current
// load and reports whether a later sample on that same load advanced past it.
func (a *app) notePlaybackProgressSample(pos time.Duration) (advanced bool) {
	if a.playerSleepProtected() {
		return false
	}
	ex := a.playerExtra()
	if !ex.progressBaselineSet || ex.progressBaselineReqID != a.player.loadReqID {
		ex.progressBaseline = pos
		ex.progressBaselineReqID = a.player.loadReqID
		ex.progressBaselineSet = true
		return false
	}
	return pos > ex.progressBaseline
}

// attachNativePlayer publishes one successfully opened native surface as the
// live picture path and starts its telemetry subscription. a.player.video is
// deliberately left nil: hasCurrentAttachedVideo keeps reporting false exactly
// as the existing tests expect on a non-ui/video path.
func (a *app) attachNativePlayer(surf nativePlayerSurface, reqID uint64, probeTarget, ua string, hdrs map[string]string, proxyURL string, hwDecode, rtspTCP bool) {
	defer a.syncDesktopPlaybackState()
	if surf == nil {
		return
	}
	if a.player.nativeUnsub != nil {
		_ = a.player.nativeUnsub.Close()
		a.player.nativeUnsub = nil
	}
	// A retained ui/video player from a !clearVideoOnSwitch switch is no longer
	// the picture path; close it instead of leaving a hidden GPU decoder alive.
	if a.player.video != nil {
		a.player.video.Close()
		a.player.video = nil
	}
	if a.player.fusionAudioVideo != nil {
		a.player.fusionAudioVideo.Close()
		a.player.fusionAudioVideo = nil
	}
	if a.player.fusionAudioRelaySess != nil {
		stopPlayerRelaySession(a.player.fusionAudioRelaySess)
		a.player.fusionAudioRelaySess = nil
	}

	ex := a.playerExtra()
	ex.nativePictureRetained = false
	ex.nativeFirstFrameShownReqID = 0
	ex.lastRelayMode = "native"
	ex.lastTranscodeMode = a.player.triedCompatTranscode
	ex.liveStallReqID = reqID
	ex.liveStallPos = 0
	ex.liveStallSince = time.Time{}
	ex.nativeSpeedTracker = nativeSpeedTracker{}
	ex.nativeStallDetector.Reset()
	ex.nativeSubBridge.Reset()
	ex.bitrateTracker.Reset()
	ex.displayBitrateBps = 0
	ex.catchupEndedHandled = false
	ex.catchupEndedReqID = 0
	ex.catchupEndedVP = nil
	ex.nativePausedBeforeBuffering = false
	ex.lastStallReconnectAt = time.Time{}
	ex.fusionSyncHoldActive = false
	ex.fusionAudioPausedAtVideoEOF = false
	ex.fusionAudioStoppedAtEOF = false

	a.player.nativeSurf = surf
	a.player.nativeActive = true
	a.player.nativeSnap = surf.Snapshot()
	a.maybeProbeNativeHLS(ex)
	noteNativeFirstFrame(ex, reqID, a.player.nativeSnap)
	a.noteNativePlaybackProgress(a.player.nativeSnap)
	a.player.videoReqID = 0
	a.player.videoAttachedURL = a.activePlayerURL()
	a.player.activeProbeURL = probeTarget
	a.player.fusionAudioMounted = false
	a.player.fusionEngine = nil
	a.player.videoAttachedAt = time.Now()
	a.player.videoStartPos = 0
	// Some engines reach ready inside Open; record the first-ready latency
	// here instead of waiting for the next OnUpdate tick.
	switch strings.ToLower(strings.TrimSpace(a.player.nativeSnap.State)) {
	case "ready", "playing":
		if !a.player.loadStartedAt.IsZero() {
			ms := time.Since(a.player.loadStartedAt).Milliseconds()
			if ms < 1 {
				ms = 1
			}
			a.player.connectLatencyMs = ms
		}
	}
	a.player.loading = false
	a.player.loadErr = ""
	a.confirmBrowserHandoffLoadStarted(reqID)
	a.player.loadCancel = nil

	if dur := a.activePlayerDuration(); dur > 0 {
		a.player.knownDuration = dur
	}
	effDur := a.effectivePlayerDuration()
	// The ASR capture must start where the picture resumes: a restart or
	// resume seek applied here would otherwise caption from 00:00.
	var startOffset time.Duration
	if seek := a.player.pendingSeek; seek != nil && seek.needsApply {
		a.applyPlayerSeek(seek, effDur)
		startOffset = seek.target
	}
	pos := a.currentPlayerPosition()
	if effDur > 0 {
		a.player.seekPos = min(1, max(0, pos.Seconds()/effDur.Seconds()))
	}
	if a.isCurrentDLNAReceivedMedia() {
		a.clearDLNAPendingSeekFor(a.dlnaRecvGen, a.player.dlnaMediaGen)
		a.reportDLNAReceivedPosition(pos, effDur)
	}

	rate := rateValues[a.player.rateIdx%len(rateValues)]
	surf.SetVolume(a.playerEngineVolume())
	surf.SetMuted(a.player.muted)
	surf.SetRate(rate)
	if a.player.playing {
		surf.Play()
	} else {
		surf.Pause()
	}
	a.syncNativeAudioTrack(surf, player.BackendSnapshot{}, a.player.nativeSnap)
	a.reapplyNativeSubtitleTrack(reqID, surf, player.BackendSnapshot{}, a.player.nativeSnap)

	if a.player.lookback != nil {
		a.player.statusHint = a.trPlayer("回看中：") + a.player.lookback.ProgramTitle
	} else {
		a.player.statusHint = formatNativeEngineBadge(a.player.nativeSnap.ActiveEngine, a.player.nativeSnap.HardwareDecode, a.trPlayer)
		if a.player.statusHint == "" {
			a.player.statusHint = a.trPlayer("原生播放器")
		}
	}

	a.subscribeNativePlayer(surf, reqID)
	if a.player.probeCancel != nil {
		a.player.probeCancel()
		a.player.probeCancel = nil
	}
	if a.shouldStartNativePlayerProbe() {
		a.startNativePlayerProbe(reqID, probeTarget, ua, hdrs, proxyURL, hwDecode, rtspTCP)
	}

	if a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 {
		if !a.player.playing {
			a.stopLiveASRCapture(false)
			return
		}
		asrURL, asrUA, asrHdrs, asrProxy, asrTrackIdx := a.currentSubtitleStreamTarget(probeTarget, true)
		a.startLiveSubtitleSessionWithProxy(asrURL, asrUA, asrHdrs, asrProxy, asrTrackIdx, reqID, startOffset)
	}
}

// subscribeNativePlayer routes one native surface's telemetry to the UI thread
// through a single coalesced dispatch: engines push snapshots from their own
// threads, and a burst repaints once with the newest state. The request id and
// the surface identity are both re-checked on the UI thread, so a channel
// switch, a fallback, or a replaced surface can never apply a stale snapshot.
func (a *app) subscribeNativePlayer(surf nativePlayerSurface, reqID uint64) {
	var pending atomic.Bool
	var latest atomic.Pointer[player.BackendSnapshot]
	a.player.nativeUnsub = surf.OnUpdate(func(snap player.BackendSnapshot) {
		snapshot := snap
		latest.Store(&snapshot)
		if !pending.CompareAndSwap(false, true) {
			return
		}
		a.dispatchUI(changePlayerChrome|changePlayerTransport, func() {
			pending.Store(false)
			newest := latest.Load()
			if newest == nil {
				return
			}
			a.applyNativeSnapshot(surf, reqID, *newest)
		})
	})
}

// applyNativeSnapshot stores one native snapshot and folds its telemetry into
// the HUD metrics. Failure and the >12 s live-stall watchdog are handled here
// because this is the exact point a new backend state becomes visible.
func (a *app) applyNativeSnapshot(surf nativePlayerSurface, reqID uint64, snap player.BackendSnapshot) {
	if reqID != a.player.loadReqID || a.player.nativeSurf != surf || !a.player.nativeActive {
		return
	}
	defer a.syncDesktopPlaybackState()
	prev := a.player.nativeSnap
	// Some engines drop their playhead and duration on a failed snapshot.
	// Keep the paused finite-stream checkpoint for the user's next Play.
	if snap.State == "failed" && !a.player.playing && a.isCurrentMediaFinite(0) {
		if snap.PositionSec <= 0 {
			snap.PositionSec = prev.PositionSec
		}
		if snap.DurationSec <= 0 {
			snap.DurationSec = prev.DurationSec
		}
	}
	a.player.nativeSnap = snap
	a.maybeProbeNativeHLS(a.playerExtra())
	a.applyPlayerLoopMode()
	a.player.metrics = mergeBackendMetrics(a.player.metrics, snap)
	a.syncNativeAudioTrack(surf, prev, snap)
	// The engine's own controls — the KSPlayer floating panel on macOS and
	// AVKit's Picture-in-Picture transport in particular — pause and resume
	// playback inside Swift and only report the new state through a snapshot.
	// Without folding that into a.player.playing, the dock keeps showing the
	// stale icon, togglePlayerPlayPause() flips the wrong way, live stall / EOF
	// recovery (canRecover) and the 10 s progress checkpoint stop running, Now
	// Playing lies and the display wake lock keeps the screen lit while the
	// engine sits paused.
	a.syncNativePlaybackIntent(surf, prev, snap)
	a.player.loading = snap.State == "loading" || snap.State == "idle"
	// A seek queued before the engine could decode (open-time resume, reconnect
	// restart, DLNA position) is deferred by applyPlayerSeek and lands here, on
	// the first snapshot the backend can honour it — "ready", "playing" or a
	// paused-open "paused" all count, since activePlayerReady covers them.
	// Applying it here is what keeps the load from restarting at 00:00.
	if seek := a.player.pendingSeek; seek != nil && seek.needsApply && a.activePlayerReady() {
		a.applyPlayerSeek(seek, a.effectivePlayerDuration())
	}
	if snap.State == "ready" || snap.State == "playing" {
		if a.player.connectLatencyMs == 0 && !a.player.loadStartedAt.IsZero() {
			ms := time.Since(a.player.loadStartedAt).Milliseconds()
			if ms < 1 {
				ms = 1
			}
			a.player.connectLatencyMs = ms
		}
		// Opt-in windowed ergonomics: when the user enabled auto-fit, snap the
		// player window to the exact video aspect ratio once for this channel
		// selection. Reconnects, retries, fallbacks and engine handovers keep
		// the same selection token and never resize the window again.
		if snap.Width > 0 && snap.Height > 0 {
			a.maybeFitPlayerWindowToVideoAspect(reqID, snap.Width, snap.Height)
		}
	}
	// An embedded subtitle track cannot be selected until the engine decoded
	// its first frame: Swift drops SelectSubtitleTrack behind isReadyToPlay, and
	// ffprobe (which drives the automatic pick) frequently finishes first. The
	// track list may also arrive a snapshot later than readiness, and an engine
	// handover (KSPlayer → AVPlayer) rebuilds the backend on its default track.
	// Re-apply the chosen embedded track on each of those transitions so a
	// feature-length track is never silently lost.
	a.reapplyNativeSubtitleTrack(reqID, surf, prev, snap)
	ex := a.playerExtra()
	noteNativeFirstFrame(ex, reqID, snap)
	a.noteNativePlaybackProgress(snap)
	ex.nativeSpeedTracker.Sample(time.Now(), reqID, a.preferredNativeSpeedBytes(snap))
	// Bitrate: prime from the probe's estimate, then smooth the engine's live
	// estimate on its one-second cadence so the HUD 码率 does not jitter at
	// snapshot rate. The smoothed value is what both the HUD and Info drawer read.
	if a.player.metrics != nil {
		ex.bitrateTracker.Seed(reqID, a.player.metrics.VideoBitrate)
	}
	if snap.BitrateBps > 0 {
		ex.displayBitrateBps = ex.bitrateTracker.Sample(reqID, snap.BitrateBps, time.Now())
	} else if ex.displayBitrateBps <= 0 && a.player.metrics != nil {
		ex.displayBitrateBps = a.player.metrics.VideoBitrate
	}
	if snap.State == "failed" && a.player.loadErr == "" {
		// Retain the failure for an explicit Play or the scheduled wake reload.
		if !a.player.playing || a.playerSleepProtected() {
			ex.playbackRecoveryDeferred = true
			return
		}
		errMsg := strings.TrimSpace(snap.Error)
		if errMsg == "" {
			errMsg = "原生播放器已停止输出"
		}
		// A fatal engine state also disqualifies the native path for the retry
		// this failure triggers: the escalated attempt must land on the relay,
		// not reopen the engine that just failed.
		a.player.nativeFallbackToRelay = true
		a.player.loadErr = errMsg
		a.player.statusHint = a.trPlayer("播放出错：") + a.trPlayer(errMsg)
		a.handlePlaybackFailure(reqID)
		return
	}
	if !a.advanceEndedNativeCatchup() {
		a.checkNativeLiveStall(reqID, snap, time.Now())
	}
}

// syncNativePlaybackIntent folds a backend-reported transport change back into
// a.player.playing. The macOS engines pause and resume from their own chrome
// (KSPlayer's floating Picture-in-Picture panel, AVKit's PiP controls) inside
// Swift, so the snapshot is the only evidence Go gets. Everything that keys off
// the play intent — the dock icon, togglePlayerPlayPause(), canRecover in the
// stall / EOF watchdogs, the 10 s progress checkpoint, Now Playing and the
// display wake lock — would otherwise keep describing the pre-PiP state.
//
// Two cases must NOT be touched:
//   - a load parked by system sleep (playerSleepProtected): wake owns that
//     transport, and folding a sleep-induced pause into a.player.playing would
//     tear down the wake reconnect contract;
//   - an open that never played (AutoPlay: false), where the engine moves
//     loading/idle → paused and no user intent changed.
func (a *app) syncNativePlaybackIntent(surf nativePlayerSurface, prev, snap player.BackendSnapshot) {
	if surf == nil || a.playerSleepProtected() || prev.State == snap.State {
		return
	}
	ex := a.playerExtra()
	pausedBeforeBuffering := ex.nativePausedBeforeBuffering
	switch snap.State {
	case "buffering", "ready":
		ex.nativePausedBeforeBuffering = pausedBeforeBuffering || prev.State == "paused"
		return
	default:
		ex.nativePausedBeforeBuffering = false
	}
	switch snap.State {
	case "paused":
		// A mid-playback pause comes from the engine's own controls. On macOS
		// those controls live in PiP, so an active PiP session qualifies even
		// when the snapshot skipped straight past "playing" (floating panel
		// shown while paused, then paused again after a short resume).
		// The deferred syncDesktopPlaybackState publishes the paused Now
		// Playing entry and drops the display wake lock.
		if a.player.playing && (prev.State == "playing" || snap.PiPActive || prev.PiPActive) {
			a.player.playing = false
			a.setReceivedTransportState("PAUSED_PLAYBACK")
			a.saveActivePlaybackProgress()
			if a.captionCaptureFollowsTransport() {
				a.stopLiveASRCapture(false)
			}
		}
	case "playing":
		if !a.player.playing && (prev.State == "paused" || pausedBeforeBuffering) {
			a.player.playing = true
			a.setReceivedTransportState("PLAYING")
			a.claimMainPlayerAudio()
			if a.captionCaptureFollowsTransport() {
				a.startCurrentLiveSubtitleSession(a.currentPlayerPosition())
			}
		}
	}
}

// reapplyNativeSubtitleTrack re-selects the user's embedded subtitle track when
// the engine becomes able to honour the call. The automatic pick runs as soon as
// ffprobe reports the track list, which usually beats the engine's first decoded
// frame; Swift drops SelectSubtitleTrack behind isReadyToPlay, so the selection
// was lost and no captions appeared. The same applies when the track list
// arrives one snapshot after readiness and after an engine handover.
func (a *app) reapplyNativeSubtitleTrack(reqID uint64, surf nativePlayerSurface, prev, snap player.BackendSnapshot) {
	if surf == nil || len(snap.SubtitleTracks) == 0 {
		return
	}
	if a.cueTranslationEnabled() {
		// Go extraction can start as soon as the track list arrives, even while the engine buffers.
		if snap.State != "failed" && snap.State != "ended" {
			a.autoSelectNativeEmbeddedSubtitle(len(snap.SubtitleTracks))
			// An extraction that already ended without cues may have raced this
			// snapshot's track list: hand the engine its track back now that
			// the backend ids are known. The failure memo keeps this from
			// re-entering the extraction it belongs to.
			a.restorePendingNativeSubtitleAfterExtractionFailure()
			// FFprobe can finish before this engine's first track list, so the
			// extraction started on the menu ordinal and no FFprobe data existed
			// to remap it. Now that both lists describe the same load, resolve
			// the selected track again and restart the extractor if it reads a
			// different container subtitle stream.
			a.correctEmbeddedSubtitleExtraction(reqID)
		}
		return
	}
	// The Go overlay owns the captions in AI caption / bilingual mode and for a
	// loaded sidecar file; selecting an engine track there would double them.
	if !a.activePlayerReady() || a.player.subtitleMode != 1 || a.player.subCues != nil || a.player.subFromEmbedded {
		return
	}
	becameReady := !nativeSnapshotReady(prev)
	tracksArrived := len(prev.SubtitleTracks) == 0
	engineHandover := !strings.EqualFold(strings.TrimSpace(prev.ActiveEngine), strings.TrimSpace(snap.ActiveEngine))
	if !tracksArrived && !becameReady && !engineHandover {
		return
	}
	// The menu index is an ordinal into the engine's own track list, so clamp it
	// against the live snapshot and read the backend id straight off it. The
	// snapshot is the only authority here: the probe's ffprobe stream index is
	// not a backend track id, and mergeBackendMetrics has already folded the
	// snapshot's own list (in this order) into a.player.metrics.
	applyNativeSubtitleDelay(surf, a.player.subOffsetMs)
	applyLiveSubtitleTrack(surf, a.nativeSubtitleTrackID(a.player.subTrackIdx))
}

// Native telemetry and ffprobe can discover tracks in either order. Starting
// the extractor claims subFromEmbedded synchronously, even before its first cue.
// A track change or new load releases that claim through stopPlayerSubtitles.
func (a *app) autoSelectNativeEmbeddedSubtitle(trackCount int) {
	if trackCount == 0 || a.player.subtitleMode != 1 || a.player.subCues != nil || a.player.subFromEmbedded {
		return
	}
	if a.player.subTrackIdx < 0 || a.player.subTrackIdx >= trackCount {
		a.player.subTrackIdx = 0
	}
	// An extraction that already ended without cues must not be restarted by
	// the snapshot its own native fallback emits. A user action that may retry
	// (track switch, translation toggle, new load) bumps subGen/loadReqID and
	// releases the memo.
	if a.embeddedSubtitleExtractionFailed() {
		return
	}
	target, ua, hdrs, proxyURL, _ := a.currentSubtitleStreamTarget(a.player.activeProbeURL, false)
	if target != "" {
		a.extractEmbeddedSubtitlesAsync(target, ua, hdrs, proxyURL, a.player.subTrackIdx, a.player.loadReqID, a.player.subGen)
	}
}

// checkNativeLiveStall runs the >12 s live-stall watchdog for one native
// snapshot. applyNativeSnapshot feeds it every fresh backend state, and the
// frame clock (updateNativePlaybackWatchdogs) feeds it the retained snapshot,
// so a backend that hangs completely silent — no more OnUpdate callbacks —
// still crosses the stall timeout and recovers instead of freezing forever.
// It reports whether it routed the session into failure handling.
func (a *app) checkNativeLiveStall(reqID uint64, snap player.BackendSnapshot, now time.Time) bool {
	if reqID != a.player.loadReqID || !a.player.nativeActive {
		return false
	}
	ex := a.playerExtra()
	if !a.player.playing || a.playerSleepProtected() || a.player.loadErr != "" || a.player.lookback != nil || a.player.isLocalFile ||
		a.isCurrentMediaFinite(0) || ex.nativeHLS == nativeHLSChecking || ex.fusionSyncHoldActive {
		return false
	}
	// Replenish the stall-reconnect budget once the stream has played smoothly
	// for 45 s since its last load, so long viewing sessions recover cleanly
	// across intermittent CDN hiccups instead of freezing permanently after 3.
	if ex.liveStallReconnects > 0 && strings.EqualFold(strings.TrimSpace(snap.State), "playing") &&
		!ex.nativeStallDetector.Stalled() && !a.player.loadStartedAt.IsZero() &&
		now.Sub(a.player.loadStartedAt) >= 45*time.Second {
		ex.liveStallReconnects = 0
	}
	if !ex.nativeStallDetector.ObserveSnapshot(now, reqID, snap) {
		return false
	}
	ex.nativeStallDetector.Reset()
	if ex.liveStallReconnects >= 3 {
		a.player.nativeFallbackToRelay = true
		a.player.loadErr = "直播流持续卡顿，自动重连失败"
		a.player.statusHint = a.player.loadErr
		a.handlePlaybackFailure(reqID)
		return true
	}
	if ex.lastStallReconnectAt.IsZero() || now.Sub(ex.lastStallReconnectAt) >= 15*time.Second {
		ex.lastStallReconnectAt = now
		ex.liveStallReconnects++
		a.player.statusHint = "直播流卡顿，正在自动重连..."
		a.dispatchUI(changePlayerChrome, func() {
			if a.player.loadReqID == reqID && a.player.nativeActive && a.player.playing && !a.playerSleepProtected() {
				a.restartPlayerPlayback()
			}
		})
	}
	return false
}

// shouldStartNativePlayerProbe reports whether attachNativePlayer should launch
// a sidecar ffprobe process. Live network streams skip it because opening a
// second simultaneous connection to the same live URL doubles LAN/udpxy load
// and can trip single-connection limits, while the native engine already
// reports resolution, FPS, codecs, bitrate, dynamic range, and tracks directly
// in BackendSnapshot.
func (a *app) shouldStartNativePlayerProbe() bool {
	return a.player.isLocalFile || a.player.lookback != nil
}

// startNativePlayerProbe probes the same source the relay path probes so the
// Channel Info HUD, Info drawer and embedded-subtitle extraction receive
// resolution, FPS, codec and track data even before the engine reports it.
func (a *app) startNativePlayerProbe(reqID uint64, probeTarget, ua string, hdrs map[string]string, proxyURL string, hwDecode, rtspTCP bool) {
	if !a.hasDispatcher() || strings.TrimSpace(probeTarget) == "" {
		return
	}
	sess := a.player.relaySess
	probeURL, probeUA, probeHdrs, probeProxy := probeTarget, ua, hdrs, proxyURL
	relayMode := "native"
	activeCfg := a.findConfigByID(a.player.configID)
	activeCh := a.activeRouteChannel()
	probeDisableSysProxy := a.disableSystemProxyForChannel(activeCfg, activeCh)
	if sess != nil && sess.LocalURL != "" && sess.RelayMode == "native-proxy" {
		// Probe the loopback proxy instead of opening a second simultaneous live
		// connection to the origin.
		probeURL = sess.LocalURL
		probeUA = ""
		probeHdrs = nil
		probeProxy = ""
		probeDisableSysProxy = true
	} else if a.isLocalRelayTarget(probeURL) {
		probeDisableSysProxy = true
	}
	probeCacheKey := ""
	if strings.TrimSpace(activeCh.URL()) != "" {
		probeCacheKey = a.channelProbeCacheKey(activeCfg, activeCh)
	}
	probeCtx, probeCancel := context.WithTimeout(a.baseContext(), 8*time.Second)
	a.player.probeCancel = probeCancel
	probeDone := a.trackSubprocessWorker()
	go func() {
		defer probeDone()
		defer probeCancel()
		m, _ := player.ProbeStreamInfoWithProxyOpts(probeCtx, "", probeURL, probeUA, probeHdrs, probeProxy, probeDisableSysProxy, rtspTCP)
		if m == nil {
			return
		}
		m.RelayMode = relayMode
		m.HardwareDecode = hwDecode
		resolutionCached := probeCacheKey != "" && m.Width > 0 && m.Height > 0 && a.previewMgr != nil
		if resolutionCached {
			a.previewMgr.SetResolution(probeCacheKey, m.Width, m.Height)
		}
		a.dispatchUI(changePlayerChrome|changeCatalog, func() {
			if resolutionCached && a.settings.showResolution {
				a.publishUI(changeCatalog)
			}
			a.applyNativeProbeMetrics(reqID, m)
		})
	}()
}

func (a *app) applyNativeProbeMetrics(reqID uint64, m *player.StreamMetrics) {
	if a.player.loadReqID != reqID || !a.player.nativeActive {
		return
	}
	// Keep FFprobe's own subtitle order before the merge below replaces
	// metrics.SubtitleTracks with the engine's (possibly reordered) list:
	// FFmpeg extracts by container subtitle ordinal, not engine menu ordinal.
	if m != nil {
		ex := a.playerExtra()
		ex.probedSubtitleTracks = append([]player.TrackItem(nil), m.SubtitleTracks...)
	}
	a.player.metrics = mergeBackendMetrics(m, a.player.nativeSnap)
	if a.player.metrics != nil {
		a.autoSelectNativeEmbeddedSubtitle(len(a.player.metrics.SubtitleTracks))
	}
	a.correctEmbeddedSubtitleExtraction(reqID)
}

// correctEmbeddedSubtitleExtraction restarts an in-flight extraction when the
// finished FFprobe list resolves the selected engine track to a different
// container ordinal than the one FFmpeg is reading. Native telemetry often
// beats the probe: the extractor then started with the menu ordinal, which the
// engine's list only approximated. Once the real FFprobe order arrives, keeping
// the running extraction would translate the wrong stream (for example French
// reported as engine ordinal 2 but stored by FFmpeg as subtitle ordinal 1).
// The same correction runs when the engine's own list arrives after FFprobe:
// it is the missing half of the mapping, and without it the extractor keeps
// reading the menu ordinal resolved against a list that did not exist yet.
func (a *app) correctEmbeddedSubtitleExtraction(reqID uint64) {
	if a.player.loadReqID != reqID {
		return
	}
	ex := a.playerExtra()
	if len(ex.probedSubtitleTracks) == 0 || a.player.subtitleMode != 1 || !a.cueTranslationEnabled() {
		return
	}
	if a.activeNativeSurface() == nil {
		return
	}
	wantIdx := a.embeddedSubtitleExtractIndex(a.player.subTrackIdx)
	if !a.player.subFromEmbedded {
		// No extraction is running. A provisional one may already have ended
		// without cues on an ordinal the newly arrived track list resolves
		// differently; that stale failure must not suppress the corrected run.
		a.retryEmbeddedSubtitleExtractionOnCorrectedOrdinal(reqID, wantIdx)
		return
	}
	if wantIdx < 0 {
		// The newly arrived probe list pairs no stream with the selected
		// native track (another language, or a conflicting title). The running
		// extraction is reading a different track: cancel it and hand the
		// engine its own captions back instead of leaving the wrong language
		// playing over them.
		a.cancelEmbeddedSubtitleExtractionForUnmatchedTrack(reqID)
		return
	}
	if wantIdx == ex.subExtractIdx {
		return
	}
	req := ex.subExtractReq
	target, ua, hdrs, proxyURL := req.mediaTarget, req.ua, req.hdrs, req.proxyURL
	if req.reqID != reqID || req.subGen != a.player.subGen || strings.TrimSpace(target) == "" {
		// The running extraction was not started through the remembered
		// request (or that request belongs to a superseded session): resolve
		// the live route instead of abandoning the correction.
		target, ua, hdrs, proxyURL, _ = a.currentSubtitleStreamTarget(a.player.activeProbeURL, false)
	}
	if strings.TrimSpace(target) == "" {
		return
	}
	// The running extractor reads the wrong subtitle stream; drop whatever it
	// published so the corrected run never mixes both tracks. Restarting
	// bumps the extraction generation, which also discards its queued batches
	// and failure restores. The discarded cues may still have a translation in
	// flight: bumping the translation generation makes its callback a no-op,
	// and clearing a warning the destroyed cues already published keeps a stale
	// "字幕翻译失败：..." pill from outliving the remap — including when the
	// corrected run ends without cues and hands the engine its captions back.
	a.replacePlayerSubtitleCues(nil)
	a.player.subTransGen++
	a.player.lastCueAttempt = subtitle.Cue{}
	a.player.lastCueTriedAt = time.Time{}
	ex.subTransError = ""
	a.extractEmbeddedSubtitlesAsync(target, ua, hdrs, proxyURL, a.player.subTrackIdx, reqID, a.player.subGen)
}

// cancelEmbeddedSubtitleExtractionForUnmatchedTrack stops an extraction whose
// container ordinal no probed stream pairs with the selected native track. A
// late FFprobe list can reveal that a provisional extraction (started on the
// menu ordinal before the probe arrived) is reading another language; leaving
// it running would draw those cues over the native captions it replaced. The
// generation bump invalidates the cancelled run's queued cue batches and
// failure restores, the cues it already published are dropped, and the engine
// gets its own track back.
func (a *app) cancelEmbeddedSubtitleExtractionForUnmatchedTrack(reqID uint64) {
	if a.player.loadReqID != reqID || !a.player.subFromEmbedded {
		return
	}
	if a.player.subEmbedCancel != nil {
		a.player.subEmbedCancel()
		a.player.subEmbedCancel = nil
	}
	ex := a.playerExtra()
	ex.subEmbedGen++
	ex.subExtractIdx = -1
	ex.subExtractReq = embeddedSubtitleExtractRequest{}
	ex.subEmbedFailureHit = false
	ex.subEmbedFailureKey = embeddedSubtitleFailureKey{}
	// The discarded provisional cues may still have a translation in flight.
	// Bumping the translation generation makes that callback a no-op, and
	// clearing any warning the destroyed cues already published keeps a stale
	// "字幕翻译失败：..." pill from outliving the cancelled extraction and
	// hanging over the native captions that take over.
	a.player.subTransGen++
	a.player.lastCueAttempt = subtitle.Cue{}
	a.player.lastCueTriedAt = time.Time{}
	ex.subTransError = ""
	a.player.subFromEmbedded = false
	a.replacePlayerSubtitleCues(nil)
	a.player.subStatus = ""
	// A selection issued before the engine can honour it would be dropped and
	// then suppressed by the selection memo, so wait for the ready snapshot
	// that retries this path instead.
	if surf := a.activeNativeSurface(); surf != nil && a.activePlayerReady() && len(a.player.nativeSnap.SubtitleTracks) > 0 {
		a.selectNativeSubtitleTrackOnce(surf, a.player.subTrackIdx, reqID, a.player.subGen)
	}
}

// retryEmbeddedSubtitleExtractionOnCorrectedOrdinal starts the translation
// extraction again when a provisional run failed on an ordinal that a late
// track list (FFprobe or the engine's own) has since resolved differently. The
// failure memo is scoped to the ordinal FFmpeg actually read: without this
// check a zero-cue memo recorded against the menu ordinal suppresses the
// corrected container ordinal, the overlay never starts, and translation never
// returns. A memo whose ordinal still matches keeps the engine's captions in
// charge, which is what stops the restore/emit feedback loop.
func (a *app) retryEmbeddedSubtitleExtractionOnCorrectedOrdinal(reqID uint64, wantIdx int) {
	ex := a.playerExtra()
	if wantIdx < 0 || !ex.subEmbedFailureHit || len(a.player.subCues) > 0 {
		return
	}
	key := ex.subEmbedFailureKey
	if key.reqID != reqID || key.subGen != a.player.subGen || key.trackIdx != a.player.subTrackIdx {
		return
	}
	if key.extractIdx == wantIdx {
		return
	}
	req := ex.subExtractReq
	target, ua, hdrs, proxyURL := req.mediaTarget, req.ua, req.hdrs, req.proxyURL
	if req.reqID != reqID || req.subGen != a.player.subGen || strings.TrimSpace(target) == "" {
		target, ua, hdrs, proxyURL, _ = a.currentSubtitleStreamTarget(a.player.activeProbeURL, false)
	}
	if strings.TrimSpace(target) == "" {
		return
	}
	// The corrected run supersedes the failed one: drop its memo (and the
	// native restore it scheduled) before the new extraction claims the
	// overlay, or the next snapshot would select the engine track on top.
	ex.subEmbedFailureHit = false
	ex.subEmbedFailureKey = embeddedSubtitleFailureKey{}
	a.extractEmbeddedSubtitlesAsync(target, ua, hdrs, proxyURL, a.player.subTrackIdx, reqID, a.player.subGen)
}

func (a *app) attachVideoPlayer(
	vp, audioVP *ui.VideoPlayer,
	sess, audioSess *player.Session,
	probeTarget, ua string,
	hdrs map[string]string,
	proxyURL string,
	hwDecode, rtspTCP bool,
	reqID uint64,
) {
	a.attachVideoPlayerWithAudioHeaders(vp, audioVP, sess, audioSess, probeTarget, ua, hdrs, nil, proxyURL, hwDecode, rtspTCP, reqID)
}

func (a *app) attachVideoPlayerWithAudioHeaders(
	vp, audioVP *ui.VideoPlayer,
	sess, audioSess *player.Session,
	probeTarget, ua string,
	hdrs, companionAudioHdrs map[string]string,
	proxyURL string,
	hwDecode, rtspTCP bool,
	reqID uint64,
) {
	defer a.syncDesktopPlaybackState()
	// A native→relay fallback must never leave a live native engine painting
	// under the ui/video player. Keep the surface warm and halt it.
	a.detachNativePlayback()
	a.closeActiveVideosAndRelays()
	{
		ex := a.playerExtra()
		ex.lastRelayMode = "native"
		if sess != nil {
			ex.lastRelayMode = sess.RelayMode
		}
		ex.lastTranscodeMode = a.player.triedCompatTranscode
		ex.liveStallReqID = reqID
		ex.liveStallPos = 0
		ex.liveStallSince = time.Time{}
		ex.relayProgressSince = time.Time{}
	}
	a.player.video = vp
	a.player.videoReqID = reqID
	a.player.videoAttachedURL = a.activePlayerURL()
	a.player.activeProbeURL = probeTarget
	a.player.fusionAudioVideo = audioVP
	a.player.fusionAudioMounted = false
	a.player.relaySess = sess
	a.player.fusionAudioRelaySess = audioSess
	a.player.videoAttachedAt = time.Now()
	a.player.videoStartPos = vp.Position()
	if !a.player.loadStartedAt.IsZero() {
		ms := time.Since(a.player.loadStartedAt).Milliseconds()
		if ms < 1 {
			ms = 1
		}
		a.player.connectLatencyMs = ms
	}
	a.player.loading = false
	a.player.loadErr = ""
	a.confirmBrowserHandoffLoadStarted(reqID)

	var startOffset time.Duration
	liveDur := vp.Duration()
	if liveDur > 0 {
		a.player.knownDuration = liveDur
	}
	effDur := a.effectivePlayerDuration()
	if seek := a.player.pendingSeek; seek != nil {
		if seek.needsApply {
			a.applyPlayerSeek(seek, effDur)
			startOffset = seek.target
		}
	}
	pos := a.currentPlayerPosition()
	if effDur > 0 {
		a.player.seekPos = min(1, max(0, pos.Seconds()/effDur.Seconds()))
	}
	if a.isCurrentDLNAReceivedMedia() {
		a.clearDLNAPendingSeekFor(a.dlnaRecvGen, a.player.dlnaMediaGen)
		a.reportDLNAReceivedPosition(pos, effDur)
	}

	rate := rateValues[a.player.rateIdx%len(rateValues)]
	vp.SetVolume(a.player.volume)
	vp.SetMuted(a.player.muted)
	vp.SetRate(rate)
	if audioVP != nil {
		vp.SetVolume(0)
		vp.SetMuted(false)
		audioVP.SetVolume(a.player.volume)
		audioVP.SetMuted(a.player.muted)
		audioVP.SetRate(rate)
		fe := player.NewFusionSyncEngine(
			videoPlayerFusionAdapter{VideoPlayer: vp},
			videoPlayerFusionAdapter{VideoPlayer: audioVP, audioOnly: true, mounted: &a.player.fusionAudioMounted},
		)
		fe.SetBaseRate(rate)
		fe.SetOffsetMs(a.player.audioOffsetM)
		fe.SetHomePodMode(a.settings.homePodMode)
		fe.SetTransportPlaying(a.player.playing)
		a.player.fusionEngine = fe
	}
	if audioVP != nil && a.player.playing {
		// APTV Ch. 7.4: a split-audio fusion channel starts both paths together.
		// Hold them paused until each reports ready (or the sync timeout) so the
		// independent audio track never runs ahead of the first video frame.
		a.beginFusionSyncHold()
	} else if a.player.playing {
		vp.Play()
	} else {
		vp.Pause()
		if audioVP != nil {
			audioVP.Pause()
		}
	}

	modeDesc := a.trPlayer("硬件原生解码")
	if sess != nil {
		switch sess.RelayMode {
		case "ffmpeg-hls":
			modeDesc = a.trPlayer("增强引擎 (FFmpeg HLS)")
		case "hls-proxy":
			modeDesc = a.trPlayer("系统引擎 (本地代理)")
		}
	}
	if a.player.fusionEngine != nil {
		modeDesc += " · FusionSync"
	}
	if a.player.lookback != nil {
		a.player.statusHint = a.trPlayer("回看中：") + a.player.lookback.ProgramTitle
	} else {
		a.player.statusHint = modeDesc
	}

	if a.hasDispatcher() {
		probeURL := probeTarget
		probeUA := ua
		probeHdrs := hdrs
		probeProxy := proxyURL
		relayMode := "direct"
		if sess != nil {
			relayMode = sess.RelayMode
		}
		activeCfg := a.findConfigByID(a.player.configID)
		activeCh := a.activeRouteChannel()
		disableSysProxy := a.disableSystemProxyForChannel(activeCfg, activeCh)
		probeDisableSysProxy := disableSysProxy
		if sess != nil && sess.LocalURL != "" && (sess.RelayMode == "hls-proxy" || (sess.RelayMode == "ffmpeg-hls" && !a.player.isLocalFile && !a.isCurrentMediaFinite(0))) {
			// Probe the active local relay (hls-proxy, or live non-finite ffmpeg-hls)
			// instead of opening a second simultaneous live connection to the origin.
			// Local files and finite archives keep probing the source so embedded
			// subtitle tracks stripped by -sn remain discoverable.
			probeURL = sess.LocalURL
			probeUA = ""
			probeHdrs = nil
			probeProxy = ""
			probeDisableSysProxy = true
		} else if a.isLocalRelayTarget(probeURL) {
			probeDisableSysProxy = true
		}
		probeCacheKey := ""
		if strings.TrimSpace(activeCh.URL()) != "" {
			probeCacheKey = a.channelProbeCacheKey(activeCfg, activeCh)
		}
		selectedAudioTrack := a.player.audioTrackIdx

		probeCtx, probeCancel := context.WithTimeout(a.baseContext(), 8*time.Second)
		a.player.probeCancel = probeCancel
		goProbeDone := a.trackSubprocessWorker()
		go func() {
			defer goProbeDone()
			defer probeCancel()
			var audioMetrics *player.StreamMetrics
			var probes sync.WaitGroup
			if audioSess != nil {
				scopedAudioHdrs := companionAudioHdrs
				if scopedAudioHdrs == nil {
					_, scopedAudioHdrs = a.scopeCompanionAudioHeaders(activeCfg, activeCh, probeTarget, audioSess.OriginalURL, "", hdrs)
				}
				probes.Go(func() {
					target, audioUA, audioHdrs, audioProxy := audioSess.OriginalURL, ua, scopedAudioHdrs, proxyURL
					disableAudioSysProxy := disableSysProxy
					if audioSess.RelayMode == "hls-proxy" && audioSess.LocalURL != "" {
						target, audioUA, audioHdrs, audioProxy = audioSess.LocalURL, "", nil, ""
						disableAudioSysProxy = true
					}
					audioMetrics, _ = player.ProbeStreamInfoWithProxyOpts(probeCtx, "", target, audioUA, audioHdrs, audioProxy, disableAudioSysProxy, rtspTCP)
				})
			}
			m, _ := player.ProbeStreamInfoWithProxyOpts(probeCtx, "", probeURL, probeUA, probeHdrs, probeProxy, probeDisableSysProxy, rtspTCP)
			probes.Wait()
			if m == nil && audioMetrics == nil {
				return
			}
			if m == nil {
				m = &player.StreamMetrics{}
			}
			if audioSess != nil {
				var tracks []player.TrackItem
				if audioMetrics != nil {
					tracks = audioMetrics.AudioTracks
				}
				m.SetAudioTracks(tracks, selectedAudioTrack)
			}
			m.RelayMode = relayMode
			m.HardwareDecode = hwDecode
			resolutionCached := probeCacheKey != "" && m.Width > 0 && m.Height > 0 && a.previewMgr != nil
			if resolutionCached {
				a.previewMgr.SetResolution(probeCacheKey, m.Width, m.Height)
			}
			a.dispatchUI(changePlayerChrome|changeCatalog, func() {
				if resolutionCached && a.settings.showResolution {
					a.publishUI(changeCatalog)
				}
				if a.player.loadReqID != reqID {
					return
				}
				a.player.metrics = m
				if a.player.subtitleMode == 1 && len(m.SubtitleTracks) > 0 && len(a.player.subCues) == 0 {
					a.extractEmbeddedSubtitlesAsync(probeURL, probeUA, probeHdrs, probeProxy, a.player.subTrackIdx, reqID, a.player.subGen)
				}
			})
		}()
	}

	if a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 {
		if !a.player.playing {
			a.stopLiveASRCapture(false)
			return
		}
		asrURL, asrUA, asrHdrs, asrProxy, asrTrackIdx := a.currentSubtitleStreamTarget(probeTarget, true)
		a.startLiveSubtitleSessionWithProxy(asrURL, asrUA, asrHdrs, asrProxy, asrTrackIdx, reqID, startOffset)
	}
}

func (a *app) isConfirmedAudioOnlyStream() bool {
	if a.player.relaySess != nil && a.player.relaySess.AudioOnly {
		return true
	}
	if a.player.metrics != nil {
		return strings.TrimSpace(a.player.metrics.VideoCodec) == "" && strings.TrimSpace(a.player.metrics.AudioCodec) != ""
	}
	if a.player.nativeActive &&
		strings.EqualFold(strings.TrimSpace(a.player.nativeSnap.State), "playing") &&
		a.player.nativeSnap.Width == 0 && a.player.nativeSnap.Height == 0 &&
		strings.TrimSpace(a.player.nativeSnap.VideoCodec) == "" &&
		strings.TrimSpace(a.player.nativeSnap.AudioCodec) != "" {
		return true
	}
	if a.player.isLocalFile && a.player.localPath != "" {
		switch strings.ToLower(filepath.Ext(a.player.localPath)) {
		case ".mp3", ".aac", ".flac", ".wav", ".m4a", ".ogg", ".opus", ".wma":
			return true
		}
	}
	return false
}

// shouldShowPlayerBufferingOverlay reports whether the centered buffering
// indicator should mount over an active video/audio surface. Confirmed
// audio-only streams are exempt from the missing-first-frame check so healthy
// radio playback never spins a 60 FPS GPU loader permanently; real buffering
// underruns during active play still show it, while paused/ended states hide it.
func (a *app) shouldShowPlayerBufferingOverlay() bool {
	if !a.player.playing || a.activePlayerEnded() || a.player.loadErr != "" {
		return false
	}
	if a.activePlayerBuffering() {
		return true
	}
	if a.isConfirmedAudioOnlyStream() {
		return false
	}
	return !a.activePlayerHasShownFirstFrame()
}

func (a *app) shouldScheduleNativePlayerTick() bool {
	return a.player.playing && !a.playerSleepProtected() && !a.activePlayerEnded() && a.player.loadErr == ""
}

// pollPlayerRelayFailure applies the current load's recovery policy on the UI thread.
func (a *app) pollPlayerRelayFailure(vp *ui.VideoPlayer, ended bool) bool {
	var audioErr error
	if audio := a.player.fusionAudioVideo; audio != nil {
		audioErr = audio.Err()
	}
	if audioErr == nil {
		audioErr = a.player.fusionAudioRelaySess.ExitErr()
	}
	vErr, exitErr := vp.Err(), a.player.relaySess.ExitErr()
	liveEnded := ended && a.player.lookback == nil && !a.player.isLocalFile &&
		a.player.relaySess != nil &&
		(a.player.relaySess.LiveEOFAfterEndList() || !a.isCurrentMediaFinite(vp.Duration()))
	if audioErr == nil && vErr == nil && exitErr == nil && !liveEnded {
		return false
	}
	if !a.player.playing || a.playerSleepProtected() {
		a.playerExtra().playbackRecoveryDeferred = true
		return true
	}
	if audioErr != nil {
		a.failFusionAudioPlayback(a.player.loadReqID, "融合音轨播放失败", audioErr)
		return true
	}
	switch {
	case vErr != nil:
		a.player.loadErr = vErr.Error()
		a.player.statusHint = a.trPlayer("播放出错：") + vErr.Error()
	case exitErr != nil:
		a.player.loadErr = a.trPlayer("增强引擎异常退出：") + exitErr.Error()
		a.player.statusHint = a.player.loadErr
	case liveEnded:
		a.player.loadErr = "直播流已中断 (EOF)"
		a.player.statusHint = a.player.loadErr
	}
	a.handlePlaybackFailure(a.player.loadReqID)
	return true
}

func (a *app) pollHiddenPlayerRelayTerminal() {
	vp := a.player.video
	// Settle any completed hidden-window seek (for example from a system Media
	// Seek) before evaluating EOF so pendingSeek cannot mask a subsequent EOF.
	_ = a.currentPlayerPosition()
	ended := a.desktopPlayerEnded() || (a.player.relaySess.LiveEOFAfterEndList() && relayVideoDurationElapsed(vp))
	if a.pollPlayerRelayFailure(vp, ended) {
		return
	}
	ex := a.playerExtra()
	if !ended {
		ex.singleLoopHandled = false
		return
	}
	if a.player.lookback != nil {
		if !ex.catchupEndedHandled || ex.catchupEndedReqID != a.player.loadReqID || ex.catchupEndedVP != vp {
			ex.catchupEndedHandled = true
			ex.catchupEndedReqID = a.player.loadReqID
			ex.catchupEndedVP = vp
			a.handleCatchupPlaybackEnded()
		}
		return
	}
	if a.isCurrentMediaFinite(a.effectivePlayerDuration()) {
		if switched, replayed := a.stepPlayerEndLoop(ex); switched || replayed {
			return
		}
	}
	a.pauseFusionAudioAtVideoEOF()
}

func (a *app) shouldScheduleRelayPlayerTick(vp *ui.VideoPlayer, liveDur time.Duration) bool {
	if vp == nil || a.playerSleepProtected() || a.player.loadErr != "" {
		return false
	}
	if a.playerExtra().fusionSyncHoldActive {
		return true
	}
	if !a.player.playing || vp.Ended() {
		return false
	}
	return a.player.drawerOpen || a.player.subtitleMode > 0 || a.isCurrentMediaFinite(liveDur) ||
		a.player.fusionEngine != nil || a.player.relaySess != nil || a.player.loading || vp.Buffering() || !vp.Ready()
}

func (a *app) firstFrameWatchdogDeadline() time.Duration {
	sec := max(2, int(a.settings.playTimeout)) + 2
	return time.Duration(sec) * time.Second
}

// playbackEngineDecision is the complete engine plan for one load attempt. It
// is shared by the main player and the split window so fallback semantics
// cannot drift between the two.
type playbackEngineDecision struct {
	RelayFallback  bool
	ForceTransmux  bool
	TranscodeVideo bool
	SecondOpen     bool
	// DisableProbeEscalation is set for the "自动 2" System-fallback retry: that
	// attempt exists to run the System engine, so the relay must not let its
	// HTTP probe silently escalate an extensionless stream to FFmpeg again.
	DisableProbeEscalation bool
}

// playerEngineDecision builds the full engine plan from the main player's
// fallback flags.
func (a *app) playerEngineDecision() playbackEngineDecision {
	return planPlaybackEngine(
		a.settings.defaultPlayer,
		a.player.triedEnhancedFallback,
		a.player.triedSystemFallback,
		a.player.triedCompatTranscode,
		a.settings.secondOpen,
	)
}

// planPlaybackEngine selects the legacy relay engine for both player windows.
// "自动 1" tries the system path first on the relay and "自动 2" tries enhanced
// transmux first; a "自动 2" System-fallback retry pins ForceTransmux off and
// DisableProbeEscalation on so the retry really opens the System HTTP-proxy
// path instead of planning (or probe-escalating into) the very FFmpeg command
// that just failed. The native path resolves its own engine from DefaultPlayer.
func planPlaybackEngine(defaultPlayer string, triedEnhancedFallback, triedSystemFallback, triedCompatTranscode, secondOpenSetting bool) playbackEngineDecision {
	autoSystemFallback := defaultPlayer == "自动 2" && triedSystemFallback &&
		!triedEnhancedFallback && !triedCompatTranscode
	decision := playbackEngineDecision{
		RelayFallback: triedEnhancedFallback || triedCompatTranscode,
		ForceTransmux: !autoSystemFallback && (defaultPlayer == "增强播放器" ||
			defaultPlayer == "自动 2" ||
			triedEnhancedFallback ||
			triedCompatTranscode),
		TranscodeVideo:         !autoSystemFallback && triedCompatTranscode,
		DisableProbeEscalation: autoSystemFallback,
	}
	decision.SecondOpen = secondOpenSetting && !decision.TranscodeVideo
	return decision
}

func (a *app) canFallbackToEnhancedPlayer() bool {
	return a.settings.defaultPlayer != "系统播放器" || a.settings.enhancedSystemPlayer
}

func (a *app) resetPlaybackFallbackState() {
	ex := a.playerExtra()
	ex.routeFailoverHops = 0
	ex.routeZeroProgressHops = 0
	a.resetPlayerEngineFallback()
}

// resolvePlaybackStreamFinite determines whether the relay/native stream options
// represent finite seekable media. When a LookBackSession is active,
// lookback.IsFinite(now) is authoritative even if a restart carries a positive
// DVR window duration from the previous player.
func resolvePlaybackStreamFinite(lookback *player.LookBackSession, now time.Time, initialFinite, isFile, isVOD, restarting bool, restartDur time.Duration) bool {
	if lookback != nil {
		return lookback.IsFinite(now)
	}
	if initialFinite || isFile || isVOD {
		return true
	}
	return restarting && restartDur > 0
}

func (a *app) resetLiveStallRecoveryBudget() {
	ex := a.playerExtra()
	ex.liveStallReconnects = 0
	ex.liveStallSince = time.Time{}
	ex.relayProgressSince = time.Time{}
	ex.lastStallReconnectAt = time.Time{}
}

func (a *app) resetPlayerEngineFallback() {
	a.player.triedEnhancedFallback = false
	a.player.triedSystemFallback = false
	a.player.triedCompatTranscode = false
	a.player.compatTranscodeExhausted = false
	// An explicit retry (R, the error buttons, an alternate route) may give the
	// in-process engine one more chance before falling back again.
	a.player.nativeFallbackToRelay = false
	ex := a.playerExtra()
	ex.nativeFirstFrameShownReqID = 0
	ex.liveStallReconnects = 0
	ex.liveStallSince = time.Time{}
	ex.relayProgressSince = time.Time{}
	ex.lastStallReconnectAt = time.Time{}
	ex.lastLiveEOFReconnectAt = time.Time{}
	ex.seekDragging = false
	ex.seekDragAt = time.Time{}
	ex.wheelVolAccum.Reset()
	ex.wheelChAccum.Reset()
}

func (a *app) handleNoVideoFrameEscalation(reqID uint64, reason string) {
	if a.player.loadReqID != reqID || a.player.failoverHandled {
		return
	}
	a.player.failoverHandled = true

	// A permanent source failure (dead link, auth refusal) is not a decode
	// problem: another engine would repeat the same rejected request.
	permanent := a.playerPermanentFailure()
	reason = a.trPlayer(reason)
	if !permanent {
		// Stage 1: If not yet running FFmpeg HLS transmux, escalate to FFmpeg Enhanced Engine (fMP4-HEVC / codec-aware).
		// A "自动 2" session that already fell back from Enhanced to System skips straight to compat
		// transcode: re-entering plain Enhanced would repeat the engine that already failed.
		if a.canFallbackToEnhancedPlayer() && !a.player.triedEnhancedFallback &&
			!(a.settings.defaultPlayer == "自动 2" && a.player.triedSystemFallback) &&
			(a.player.relaySess == nil || a.player.relaySess.RelayMode != "ffmpeg-hls") {
			a.player.triedEnhancedFallback = true
			a.player.statusHint = reason + a.trPlayer("，正在切换增强引擎重试...")
			a.resetLiveStallRecoveryBudget()
			a.restartPlayerPlayback()
			return
		}
		// Stage 1b: "自动 2" starts on the Enhanced engine. A no-frame failure while
		// that engine is running must try the distinct system engine once before
		// escalating to the heavier H.264 compatibility transcode. When the system
		// retry would plan the identical FFmpeg command, mark it tried and continue
		// with the remaining fallbacks instead of restarting for nothing.
		if a.settings.defaultPlayer == "自动 2" && !a.player.triedSystemFallback &&
			a.player.relaySess != nil && a.player.relaySess.RelayMode == "ffmpeg-hls" {
			if a.systemFallbackWouldRepeatFFmpeg() {
				a.player.triedSystemFallback = true
			} else {
				if a.player.triedCompatTranscode {
					a.player.compatTranscodeExhausted = true
				}
				a.player.triedSystemFallback = true
				a.player.triedEnhancedFallback = false
				a.player.triedCompatTranscode = false
				a.player.statusHint = reason + a.trPlayer("，正在切换系统引擎重试...")
				a.resetLiveStallRecoveryBudget()
				a.restartPlayerPlayback()
				return
			}
		}
		// Stage 2: Force H.264 yuv420p software-compatible transcoding with full probe (SecondOpen=false).
		if a.canFallbackToEnhancedPlayer() && !a.player.triedCompatTranscode && !a.player.compatTranscodeExhausted {
			a.player.triedEnhancedFallback = true
			a.player.triedCompatTranscode = true
			a.player.statusHint = reason + a.trPlayer("，正在切换兼容转码模式 (H.264)...")
			a.resetLiveStallRecoveryBudget()
			a.restartPlayerPlayback()
			return
		}
	}

	// Stage 3: Exhausted escalation on current route; fall back to normal failure routing (alternate route / error).
	a.player.failoverHandled = false
	if permanent {
		// No engine was retried, so the compat-transcode suffix would be a lie.
		if a.player.loadErr == "" {
			a.player.loadErr = reason
		}
	} else {
		a.player.loadErr = reason + a.trPlayer("（已尝试兼容转码，仍无法解码画面）")
	}
	a.player.statusHint = a.player.loadErr
	a.handlePlaybackFailure(reqID)
}

// playerPermanentFailure reports whether the current failure is definitive for
// the source itself (dead link, auth refusal, unknown host), so re-planning the
// same URL through another engine can only delay the visible error. The native
// snapshot's last HTTP status is included because a backend failure often
// carries the status but not the message the matcher looks for.
func (a *app) playerPermanentFailure() bool {
	if player.PermanentPlaybackFailure(a.player.loadErr) {
		return true
	}
	switch a.player.nativeSnap.HTTPStatus {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return true
	}
	return false
}

func (a *app) handlePlaybackFailure(reqID uint64) {
	if a.player.loadReqID != reqID || a.player.failoverHandled {
		return
	}
	if a.playerSleepProtected() {
		a.playerExtra().playbackRecoveryDeferred = true
		a.player.loadErr = ""
		a.player.statusHint = ""
		return
	}
	a.syncDesktopDisplayAwake()
	a.player.failoverHandled = true

	// A definitive source failure (404/403/401/410, unknown host) cannot be
	// fixed by re-planning the same URL through another engine: skip the engine
	// retry stages so a dead channel reaches the alternate route / next channel
	// / terminal error instead of starting relay after relay.
	permanent := a.playerPermanentFailure()
	if !permanent {
		lastRelayMode := a.playerExtra().lastRelayMode
		// 00. An asynchronous failure from the in-process native engine has not
		// run the relay pipeline yet. Escalate eligible modes (including "自动 2")
		// to the Enhanced FFmpeg relay without marking "自动 2"'s system-engine
		// retry slot spent or sending RTSP/non-HTTP inputs into the HTTP-only proxy.
		if lastRelayMode == "native" && (a.player.nativeActive || a.player.nativeFallbackToRelay) && a.canFallbackToEnhancedPlayer() && !a.player.triedEnhancedFallback {
			a.player.triedEnhancedFallback = true
			a.player.statusHint = "原生引擎异常，自动切换至增强引擎重试..."
			a.resetLiveStallRecoveryBudget()
			a.restartPlayerPlayback()
			return
		}
		// 0. "自动 2" starts the Enhanced engine, so a failure on that path falls
		// back to the system player once. When the system path would plan the same
		// FFmpeg command (UDP/RTSP/RTMP inputs, filters, audio delay, local files),
		// skip the unservable system retry without marking it spent and continue
		// with remaining fallbacks.
		if a.settings.defaultPlayer == "自动 2" && !a.player.triedSystemFallback &&
			(a.player.relaySess == nil || a.player.relaySess.RelayMode == "ffmpeg-hls") &&
			(lastRelayMode == "" || lastRelayMode == "ffmpeg-hls") {
			if !a.systemFallbackWouldRepeatFFmpeg() {
				if a.player.triedCompatTranscode {
					a.player.compatTranscodeExhausted = true
				}
				a.player.triedSystemFallback = true
				a.player.triedEnhancedFallback = false
				a.player.triedCompatTranscode = false
				a.player.statusHint = "增强引擎异常，自动切换至系统引擎重试..."
				a.resetLiveStallRecoveryBudget()
				a.restartPlayerPlayback()
				return
			}
		}
		// 0b. "自动 1" starts the fast native system player, so a failure there
		// falls back to the Enhanced engine once. If StartSession already probe-escalated
		// to ffmpeg-hls, skip repeating plain Enhanced and advance to compat transcode.
		if (a.settings.defaultPlayer == "自动 1" ||
			(a.settings.defaultPlayer == "系统播放器" && a.settings.enhancedSystemPlayer)) &&
			!a.player.triedEnhancedFallback &&
			(a.player.relaySess == nil || a.player.relaySess.RelayMode != "ffmpeg-hls") &&
			lastRelayMode != "ffmpeg-hls" {
			a.player.triedEnhancedFallback = true
			a.player.statusHint = "系统引擎异常，自动切换至增强引擎重试..."
			a.resetLiveStallRecoveryBudget()
			a.restartPlayerPlayback()
			return
		}
		// 0c. If an FFmpeg HLS relay failed before full H.264 compatibility
		// transcode — or "自动 2" fell back from Enhanced to System and that
		// System retry also failed — escalate once to H.264 compatibility
		// transcode (preserving permanent-error and exhaustion guards).
		auto2AfterSystem := a.settings.defaultPlayer == "自动 2" && a.player.triedSystemFallback
		if a.canFallbackToEnhancedPlayer() && !a.player.triedCompatTranscode && !a.player.compatTranscodeExhausted &&
			(auto2AfterSystem ||
				(a.player.relaySess != nil && a.player.relaySess.RelayMode == "ffmpeg-hls") ||
				lastRelayMode == "ffmpeg-hls") {
			a.player.triedEnhancedFallback = true
			a.player.triedCompatTranscode = true
			a.player.statusHint = "增强引擎异常，正在切换兼容转码模式 (H.264)..."
			a.resetLiveStallRecoveryBudget()
			a.restartPlayerPlayback()
			return
		}

	}

	if a.tryNextPlayerRoute() {
		return
	}

	// 2. If enabled, advance to next channel (bounded to one full playlist pass).
	if a.tryAutoPlayNextChannel() {
		return
	}

	// 3. Every automatic fallback is exhausted: clean up terminal playback state.
	errMsg := strings.TrimSpace(a.player.loadErr)
	if errMsg == "" {
		errMsg = a.trPlayer("所有线路均无法播放")
	}
	a.enterTerminalPlaybackFailure(errMsg)
}

func (a *app) tryAutoPlayNextChannel() bool {
	if a.playerSleepProtected() {
		return false
	}
	if a.player.playing && a.settings.autoPlayNext && len(a.player.playlist) > 1 && a.player.autoNextHops+1 < len(a.player.playlist) {
		a.player.autoNextHops++
		a.switchPlayerChannelInternal(1, false, true)
		return true
	}
	return false
}

// nextPlaybackRoute visits each route once, starting after the last attempt.
func nextPlaybackRoute(current, hops, count int) (int, bool) {
	if hops+1 >= count {
		return current, false
	}
	return (current + 1) % count, true
}

// A setup error belongs to the route. Retrying its engine cannot repair a
// missing file or invalid proxy, and each alternate must validate its own.
func (a *app) failPlayerRouteSetup(message string) {
	if !a.playerSleepProtected() {
		if a.tryNextPlayerRoute() {
			return
		}
		if a.tryAutoPlayNextChannel() {
			return
		}
	}
	a.enterTerminalPlaybackFailure(message)
}

func (a *app) tryNextPlayerRoute() bool {
	next, ok := a.nextPlayerRoute()
	if !ok {
		return false
	}
	a.saveActivePlaybackProgress()
	a.loadPlayerPlaybackRoutes(false, false, playerStartPoint{}, next)
	return true
}

func (a *app) nextPlayerRoute() (int, bool) {
	if a.player.lookback != nil {
		return 0, false
	}
	routes := a.currentPlayerRoutes()
	ex := a.playerExtra()
	if len(routes) > 0 && ex.routeZeroProgressHops >= len(routes) {
		return a.player.activeRoute, false
	}
	return nextPlaybackRoute(a.player.activeRoute, ex.routeFailoverHops, len(routes))
}

// systemFallbackWouldRepeatFFmpeg reports whether the "自动 1" system retry
// would be planned through the identical FFmpeg relay (UDP/RTSP/RTMP inputs,
// active video filters, audio delay/offsets, or local files), so running it
// again cannot possibly succeed where the enhanced engine just failed.
func (a *app) systemFallbackWouldRepeatFFmpeg() bool {
	if ex := a.playerExtra(); ex.lastRelayMode != "" && ex.lastRelayMode != "ffmpeg-hls" && ex.lastRelayMode != "native" {
		return false
	}
	target := strings.TrimSpace(a.activePlayerURL())
	allowLocal := a.player.isLocalFile
	if lb := a.player.lookback; lb != nil && strings.TrimSpace(lb.CatchupURL) != "" {
		target = lb.CatchupURL
	}
	if allowLocal && strings.TrimSpace(a.player.localPath) != "" {
		target = a.player.localPath
		// The "自动 1" system retry resets the enhanced/transcode fallback flags,
		// so an eligible local MP4/M4V/MOV opens through the native decoder. That
		// retry differs from the failed FFmpeg engine and must not be skipped.
		if a.nativeDecodeEligible(target, false) {
			return false
		}
	}
	audioDelay := a.player.audioOffsetM
	if a.settings.homePodMode {
		audioDelay -= player.HomePodAudioDelayCompensationMs
	}
	fusionAudio := ""
	if a.player.lookback == nil {
		if ch := a.activeRouteChannel(); ch != nil {
			fusionAudio = strings.TrimSpace(ch[model.KeyFusionAudio])
		}
	}
	if streamSchemeRequiresFFmpeg(target) {
		return true
	}
	return player.NeedsFFmpegTransmux(player.StreamOptions{
		URL:                target,
		AllowLocalFile:     allowLocal,
		AutoDeinterlace:    a.settings.autoDeinterlace,
		ForceAVSync:        a.settings.forceAVSync,
		QualityEnhance:     a.player.qualityEnhance,
		FrameInterp:        a.player.frameInterp,
		FusionAudioURL:     fusionAudio,
		AudioDelayMs:       audioDelay,
		AudioTrackIndex:    a.player.audioTrackIdx,
		ExplicitAudioTrack: a.player.audioTrackExplicit,
	})
}

// enterTerminalPlaybackFailure is the single cleanup path once every automatic
// fallback has been exhausted. It cancels probe/relay/subtitle jobs, closes the
// video and fusion audio players and relays, and reports STOPPED to an active
// DLNA receiver, while preserving the error, retry position, and channel
// context so the user can reconnect manually.
func (a *app) enterTerminalPlaybackFailure(errMsg string) {
	// A handoff whose accepted load never confirmed startup fails with this
	// load: resolve its pending mute token before the load sequence moves on.
	a.resolveBrowserHandoffMuteForLoad(a.player.loadReqID, true)
	if strings.TrimSpace(errMsg) != "" {
		a.player.loadErr = errMsg
		a.player.statusHint = errMsg
	}
	pos := a.currentPlayerPosition()
	dur := a.effectivePlayerDuration()
	finite := a.isCurrentMediaFinite(dur)
	a.player.loading = false
	// The transport is stopped on a terminal failure: leaving playing=true made
	// the dock show a Pause glyph and the auto-hide watchdog keep ticking on a
	// dead session.
	a.player.playing = false
	a.syncDesktopDisplayAwake()
	a.cancelPlayerScreenshot()
	a.player.loadReqID++
	if a.player.loadCancel != nil {
		a.player.loadCancel()
		a.player.loadCancel = nil
	}
	if a.player.probeCancel != nil {
		a.player.probeCancel()
		a.player.probeCancel = nil
	}
	a.stopPlayerSubtitles()
	a.setReceivedTransportState("STOPPED")
	a.closeActiveVideosAndRelays()
	a.detachNativePlayback()
	a.player.loading = false
	a.player.metrics = nil
	a.playerExtra().probedSubtitleTracks = nil
	a.player.videoAttachedAt = time.Time{}
	if finite && pos > 0 {
		// Keep the user's position so a manual reconnect resumes where the
		// failed playback stopped.
		a.player.pendingSeek = &playbackSeek{target: pos, duration: dur, needsApply: true}
	} else if !finite {
		a.player.pendingSeek = nil
	}
	a.syncDesktopNowPlaying()
}

func hasHeaderCredentials(hdrs map[string]string) bool {
	return source.HasCredentialHeaders(hdrs)
}

func (a *app) isLocalRelayTarget(rawURL string) bool {
	return a.ownsLocalRelayURL(rawURL)
}

// findEmbeddedSubtitleFFmpeg resolves the binary the embedded-subtitle
// extractor runs, and streamEmbeddedSubtitlesFn is the extractor entry point.
// Both are variables so tests can pin extractor availability and observe the
// resolved subtitle ordinal without launching a real FFmpeg process.
var (
	findEmbeddedSubtitleFFmpeg = player.FindFFmpeg
	streamEmbeddedSubtitlesFn  = subtitle.StreamEmbeddedSubtitlesWithOptions
)

// embeddedSubtitleExtractRequest is the media request of the running embedded
// subtitle extraction. correctEmbeddedSubtitleExtraction reuses it verbatim so
// the corrected-ordinal restart reopens the same stream with the same UA,
// headers, and proxy as the original run.
type embeddedSubtitleExtractRequest struct {
	mediaTarget string
	ua          string
	hdrs        map[string]string
	proxyURL    string
	trackIdx    int
	reqID       uint64
	subGen      uint64
}

// embeddedSubtitleFailureKey identifies one extraction request that ended
// without cues. The memo is scoped to the request (load, subtitle generation,
// menu track) and to the FFmpeg subtitle ordinal that actually failed: a
// provisional run can read the menu ordinal before either track list describes
// the container order, and its zero-cue memo must not suppress the retry on the
// corrected ordinal a late FFprobe or engine list resolves. The snapshot emitted
// by the native restore — and the FFprobe metrics that follow it — cannot
// re-enter the same failing extraction in a loop. User actions that may retry
// (track switch, translation toggle, new load) bump subGen or loadReqID and
// release the memo.
type embeddedSubtitleFailureKey struct {
	reqID      uint64
	subGen     uint64
	trackIdx   int
	extractIdx int
}

// embeddedSubtitleSelectionKey identifies one SelectSubtitleTrack call issued
// by the fallback paths. macOS emits a snapshot for every selection, so the
// same key must never be issued twice or the fallback would loop. The surface,
// engine, and backend track id are part of the key: a KSPlayer → AVPlayer
// handover keeps the same load and menu index but changes the engine and the
// track id it reports, and that replacement engine must be selected afresh.
type embeddedSubtitleSelectionKey struct {
	surface nativePlayerSurface
	reqID   uint64
	subGen  uint64
	trackID int
	engine  string
}

// embeddedSubtitleExtractionFailed reports whether the current load's
// generation already ran an extraction for the selected menu track — on the
// ordinal that track currently resolves to — and that run produced no cues. A
// memo recorded on a provisional ordinal stops matching as soon as a late
// FFprobe or engine list maps the selected track elsewhere, so the corrected
// extraction is allowed to start.
func (a *app) embeddedSubtitleExtractionFailed() bool {
	ex := a.playerExtra()
	if !ex.subEmbedFailureHit {
		return false
	}
	key := ex.subEmbedFailureKey
	if key.reqID != a.player.loadReqID || key.subGen != a.player.subGen || key.trackIdx != a.player.subTrackIdx {
		return false
	}
	return key.extractIdx == a.embeddedSubtitleExtractIndex(a.player.subTrackIdx)
}

// selectNativeSubtitleTrackOnce issues SelectSubtitleTrack(wantID) for the
// current load unless the same selection was already issued for this native
// surface, load, subtitle generation, engine, and backend track id. The
// engine's own Selected flag cannot stand in for this call: mpv reports
// sid=auto as Selected while sub-visibility is still off, and a KSPlayer →
// AVPlayer handover rebuilds the backend on its default track. The memo also
// breaks the macOS feedback loop, where every selection emits a snapshot.
func (a *app) selectNativeSubtitleTrackOnce(surf nativePlayerSurface, trackIdx int, reqID, subGen uint64) bool {
	if surf == nil {
		return false
	}
	wantID := a.nativeSubtitleTrackID(trackIdx)
	key := embeddedSubtitleSelectionKey{
		surface: surf,
		reqID:   reqID,
		subGen:  subGen,
		trackID: wantID,
		engine:  strings.ToLower(strings.TrimSpace(a.player.nativeSnap.ActiveEngine)),
	}
	ex := a.playerExtra()
	if ex.subEmbedSelectIssued && ex.subEmbedSelectKey == key {
		return false
	}
	// Record before applying: the engine may emit a snapshot synchronously
	// from SelectSubtitleTrack, and that snapshot re-enters this path.
	ex.subEmbedSelectIssued, ex.subEmbedSelectKey = true, key
	applyNativeSubtitleDelay(surf, a.player.subOffsetMs)
	applyLiveSubtitleTrack(surf, wantID)
	return true
}

// clearNativeSubtitleSelectionMemo forgets the last native subtitle selection
// issued by the fallback and restore paths. The memo exists to suppress the
// snapshot the engine emits for that selection, but it stops describing the
// engine once another path switches the captions off: a remapped retry can
// turn the same track off again for the same load and subtitle generation (see
// retryEmbeddedSubtitleExtractionOnCorrectedOrdinal), and if that retry also
// ends without cues, the restore must be allowed to issue the very same
// backend track id again instead of leaving the engine stuck on the off track.
func (a *app) clearNativeSubtitleSelectionMemo() {
	ex := a.playerExtra()
	ex.subEmbedSelectIssued = false
	ex.subEmbedSelectKey = embeddedSubtitleSelectionKey{}
}

func (a *app) extractEmbeddedSubtitlesAsync(mediaTarget, ua string, hdrs map[string]string, proxyURL string, trackIdx int, reqID, subGen uint64) {
	ffmpeg := findEmbeddedSubtitleFFmpeg("")
	// The menu ordinal points into the engine's own track list; FFmpeg takes
	// an ordinal into the container's subtitle streams, which the probe list
	// may describe with a different count or order. Resolve it before any path
	// below turns the engine's own captions off, so an unmatched selection can
	// still keep them.
	extractIdx := a.embeddedSubtitleExtractIndex(trackIdx)
	// A native engine can paint the embedded track itself. Extracting it as
	// well would draw every caption twice (engine + Go overlay), so the Go
	// path only extracts when it must render: no native surface, or a
	// translation that only the Go overlay can show.
	if surf := a.activeNativeSurface(); surf != nil {
		if !a.cueTranslationEnabled() {
			if a.activePlayerReady() && len(a.player.nativeSnap.SubtitleTracks) > 0 {
				// mpv reports sid=auto as Selected while sub-visibility is
				// still off, so the engine flag cannot replace our call. The
				// selection memo issues it once per load and handover instead
				// of re-selecting the track on every snapshot.
				a.selectNativeSubtitleTrackOnce(surf, trackIdx, reqID, subGen)
			}
			return
		}
		// The overlay can only replace the engine's captions when an extractor
		// and a media address exist. Select the off track only after both are
		// verified; otherwise the viewer would lose the working native track
		// and get nothing in its place (Lane N3B).
		if ffmpeg == "" || strings.TrimSpace(mediaTarget) == "" {
			a.player.subStatus = a.embeddedSubtitleUnavailableStatus(ffmpeg)
			if !a.activePlayerReady() || len(a.player.nativeSnap.SubtitleTracks) == 0 {
				// Nothing was selected yet, so nothing can loop; a later
				// snapshot retries once the engine can honour the selection.
				return
			}
			// Keep the native track selected instead of leaving the viewer
			// with no captions while the Go overlay cannot start. The
			// selection memo records the one call and suppresses the snapshot
			// it may emit, so the fallback does not loop.
			a.selectNativeSubtitleTrackOnce(surf, trackIdx, reqID, subGen)
			return
		}
		if extractIdx < 0 {
			// No probed stream pairs with the selected native track (for
			// example the engine track is French while FFprobe lists only
			// English). FFmpeg's positional fallback would translate the wrong
			// language and leave the selected native captions off, so keep the
			// engine's own track and never start the extractor. The selection
			// memo keeps this one call from looping on the snapshots it emits.
			if a.activePlayerReady() && len(a.player.nativeSnap.SubtitleTracks) > 0 {
				a.selectNativeSubtitleTrackOnce(surf, trackIdx, reqID, subGen)
			}
			return
		}
		// The engine's captions go off now, so the selection memo no longer
		// describes what it renders. Clearing it lets a later restore for the
		// same load and generation select the same track again after this
		// extraction (or a remapped retry of it) ends without cues.
		a.clearNativeSubtitleSelectionMemo()
		applyLiveSubtitleTrack(surf, subtitleTrackOffID)
	}
	if !a.hasDispatcher() {
		return
	}
	ctx, cancel := context.WithCancel(a.baseContext())
	if a.player.subEmbedCancel != nil {
		a.player.subEmbedCancel()
	}
	a.player.subEmbedCancel = cancel
	a.player.subFromEmbedded = true
	ex := a.playerExtra()
	// A new extraction supersedes every callback of the previous one (a stop,
	// a track switch, or the corrected-ordinal restart), even when subGen was
	// not bumped. Its failure memo belongs to the previous run too: keeping it
	// would let the pending native restore select the engine's track on top of
	// the extraction that just replaced it.
	ex.subEmbedGen++
	ex.subEmbedFailureHit = false
	ex.subEmbedFailureKey = embeddedSubtitleFailureKey{}
	embedGen := ex.subEmbedGen
	ex.subExtractIdx = extractIdx
	ex.subExtractReq = embeddedSubtitleExtractRequest{
		mediaTarget: mediaTarget,
		ua:          ua,
		hdrs:        hdrs,
		proxyURL:    proxyURL,
		trackIdx:    trackIdx,
		reqID:       reqID,
		subGen:      subGen,
	}
	dispatch := func(fn func()) {
		a.dispatchUI(changePlayerCaptions, func() {
			if a.playerExtra().subEmbedGen != embedGen {
				return
			}
			fn()
		})
	}
	relaySrv := a.relaySrv
	disableSysProxy := a.disableSystemProxyForChannel(a.findConfigByID(a.player.configID), a.activeRouteChannel())
	targetIsLocalRelay := a.isLocalRelayTarget(mediaTarget)
	batcher := newEmbeddedCueBatcher(func(batch []subtitle.Cue) {
		dispatch(func() {
			a.applyEmbeddedCueBatch(reqID, subGen, batch)
		})
	})
	// Count cues when the extractor emits them, before the batcher hands them
	// to the UI thread. A cue batch can be waiting in the UI queue when EOF
	// arrives; the EOF fallback must never restore the engine's own captions
	// then, or both renderers would draw captions at once.
	var extractedCues atomic.Int64
	onCue := func(cue subtitle.Cue) {
		extractedCues.Add(1)
		batcher.add(cue)
	}
	extractDone := a.trackSubprocessWorker()
	go func() {
		defer extractDone()
		defer cancel()
		defer batcher.stop()
		target := mediaTarget
		effUA := ua
		effHdrs := hdrs
		effProxy := proxyURL
		effDisableSysProxy := disableSysProxy || targetIsLocalRelay
		lower := strings.ToLower(strings.TrimSpace(target))
		if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) && hasHeaderCredentials(hdrs) {
			if relaySrv == nil {
				dispatch(func() {
					if a.player.loadReqID != reqID || a.player.subGen != subGen {
						return
					}
					if len(a.player.subCues) == 0 {
						a.player.subStatus = a.trPlayer("内嵌字幕提取失败：本地同源代理不可用")
					}
					a.restoreNativeSubtitleAfterExtractionFailure(reqID, subGen, extractIdx, false)
				})
				return
			}
			upSess, sErr := relaySrv.StartHTTPProxySession(ctx, player.StreamOptions{
				URL:                target,
				Headers:            hdrs,
				UserAgent:          ua,
				ProxyURL:           proxyURL,
				DisableSystemProxy: disableSysProxy,
				HLSPreselect:       false,
				Timeout:            10 * time.Second,
			})
			if sErr != nil {
				dispatch(func() {
					if a.player.loadReqID != reqID || a.player.subGen != subGen {
						return
					}
					if len(a.player.subCues) == 0 {
						a.player.subStatus = a.trPlayer("内嵌字幕提取失败：") + sErr.Error()
					}
					a.restoreNativeSubtitleAfterExtractionFailure(reqID, subGen, extractIdx, false)
				})
				return
			}
			defer upSess.Stop()
			target = upSess.LocalURL
			effUA = ""
			effHdrs = nil
			effProxy = ""
			effDisableSysProxy = true
		}
		err := streamEmbeddedSubtitlesFn(ctx, ffmpeg, target, effUA, effHdrs, effProxy, effDisableSysProxy, extractIdx, onCue)
		// EOF (or failure): publish whatever is still buffered before any
		// error text, so a partial track is never dropped.
		batcher.flush()
		hadCues := extractedCues.Load() > 0
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				dispatch(func() {
					if a.player.loadReqID != reqID || a.player.subGen != subGen {
						return
					}
					if len(a.player.subCues) == 0 && !hadCues {
						a.player.subStatus = a.trPlayer("内嵌字幕提取失败：") + err.Error()
					}
					a.restoreNativeSubtitleAfterExtractionFailure(reqID, subGen, extractIdx, hadCues)
				})
			}
		} else {
			// A clean EOF that produced no cues (for example a bitmap-only
			// track) is as unusable for the overlay as an error is. hadCues
			// keeps a batch that is still queued for the UI thread from
			// racing this decision.
			dispatch(func() {
				a.restoreNativeSubtitleAfterExtractionFailure(reqID, subGen, extractIdx, hadCues)
			})
		}
	}()
}

// probedSubtitleTracks returns FFprobe's subtitle list for the current load.
// The merged metrics list is only a fallback: once a native snapshot arrives,
// mergeBackendMetrics replaces metrics.SubtitleTracks with the engine's own
// (possibly reordered) list, which cannot describe FFmpeg's stream order.
func (a *app) probedSubtitleTracks() []player.TrackItem {
	if tracks := a.playerExtra().probedSubtitleTracks; len(tracks) > 0 {
		return tracks
	}
	if a.player.metrics != nil {
		return a.player.metrics.SubtitleTracks
	}
	return nil
}

// embeddedSubtitleExtractIndex maps the selected menu ordinal onto the
// subtitle-stream ordinal FFmpeg extracts (-map 0:s:<ordinal>). The menu
// ordinal indexes the engine's own track list; the probe list is the only
// description of FFmpeg's own ordering and may be missing, shorter, or sorted
// differently, so forwarding the menu ordinal blindly can extract the wrong
// track or an ordinal the stream does not have (Lane N3B).
//
// It returns -1 when the selected native track has no probed counterpart and
// the positional fallback would name a different track: extracting then would
// play another language while the engine's captions stay off, so the caller
// must keep the native track instead (Lane N3).
func (a *app) embeddedSubtitleExtractIndex(menuIdx int) int {
	if menuIdx < 0 {
		menuIdx = 0
	}
	probed := a.probedSubtitleTracks()
	native := a.activeNativeSubtitleTracks()
	if len(probed) == 0 {
		// Nothing to verify the engine's order against; its list is the best
		// available approximation of the container's subtitle order.
		if len(native) > 0 && menuIdx >= len(native) {
			return 0
		}
		return menuIdx
	}
	if menuIdx < len(native) {
		if match := matchEmbeddedSubtitleProbeIndex(probed, native, menuIdx, a.player.nativeSnap.ActiveEngine); match >= 0 {
			return match
		}
		// No id, title, or language pairs the selected track with a probed
		// stream. A positional fallback is only safe while the probed track at
		// that position does not name a different track; otherwise FFmpeg would
		// extract another language and the viewer would lose the selected
		// native captions.
		candidate := menuIdx
		if candidate >= len(probed) {
			// The selected ordinal does not exist in the probe list (shorter
			// list or an unmatchable order). Never hand FFmpeg an out-of-range
			// ordinal; the first subtitle stream is the only candidate.
			candidate = 0
		}
		if embeddedSubtitleProbeTrackConflicts(native[menuIdx], probed[candidate]) {
			return -1
		}
		return candidate
	}
	if menuIdx < len(probed) {
		return menuIdx
	}
	// The selected ordinal does not exist in the probe list (shorter list or
	// an unmatchable order). Never hand FFmpeg an out-of-range ordinal: the
	// first subtitle stream is the only safe fallback.
	return 0
}

// activeNativeSubtitleTracks returns the engine's track list only while its
// surface is attached to the current load. A warm-but-detached surface keeps
// the previous channel's list, which must not steer this load's extraction.
func (a *app) activeNativeSubtitleTracks() []player.BackendTrack {
	if a.activeNativeSurface() == nil {
		return nil
	}
	return a.player.nativeSnap.SubtitleTracks
}

// matchEmbeddedSubtitleProbeIndex finds the probed track that describes the
// same subtitle stream as native[idx]. An id can only identify the stream when
// both lists share one id space: the engine's ids must all exist among the
// probed container stream indexes, and an mpv-family engine never qualifies
// (libmpv numbers its subtitle tracks from 1, FFprobe reports container stream
// indexes, so an equal number there is a coincidence). Within such a shared id
// space the id is the strongest identity signal (KSPlayer ids are such stream
// indexes), so it is checked first: the engine may decorate a title (it
// appends "(hearing impaired)") and two streams may share a label, and only
// the id pairs the second duplicate with its own probed entry. The probed
// label must still agree with the id, and a probed title that conflicts with
// the engine's (after stripping engine decorations) rejects the id outright.
// When the ids do not decide, title and language metadata do: identical labels
// are resolved by occurrence, so selecting the second of two "English" tracks
// picks the second probed "English" track instead of the first.
func matchEmbeddedSubtitleProbeIndex(probed []player.TrackItem, native []player.BackendTrack, idx int, engine string) int {
	if idx < 0 || idx >= len(native) {
		return -1
	}
	selected := native[idx]
	name := strings.TrimSpace(selected.Name)
	language := normalizeSubtitleTrackLanguage(selected.Language)
	idTrusted := embeddedSubtitleIDsShareProbeStreamSpace(probed, native, engine)
	// The stream id wins over label order: a hearing-impaired suffix (or any
	// engine-side decoration) makes the title-only occurrence match pair the
	// selected track with the first same-named probed stream. A synthetic id
	// from an engine whose ids are not stream indexes cannot override the
	// labels, hence the shared-id-space guard and the agreement guard. Stream
	// index 0 is a real identity (both FFprobe and KSPlayer number streams from
	// 0); only the id-space guard can reject it, not a "greater than zero" test.
	if idTrusted && selected.ID >= 0 {
		if idMatch := embeddedSubtitleUniqueProbeIDMatch(probed, selected.ID); idMatch >= 0 &&
			embeddedSubtitleIDLabelAgrees(probed[idMatch], name, language) {
			return idMatch
		}
	}
	if name != "" && language != "" {
		if match := nthEmbeddedSubtitleProbeMatch(probed, native, idx,
			func(track player.BackendTrack) bool {
				return embeddedSubtitleTitleMatches(track.Name, name) &&
					subtitleTrackLanguagesMatch(track.Language, selected.Language)
			},
			func(track player.TrackItem) bool {
				return embeddedSubtitleTitleMatches(track.Title, name) &&
					subtitleTrackLanguagesMatch(track.Language, selected.Language)
			}); match >= 0 {
			return match
		}
	}
	if name != "" {
		// A matching title only names the same stream while the language tags
		// do not explicitly disagree: engines label two languages "Full" or
		// "Commentary" just as often as the container does, and pairing them by
		// title alone would extract another language over the selected
		// captions. Conflicting-language tracks are skipped on both sides so
		// the occurrence count still pairs like with like.
		if match := nthEmbeddedSubtitleProbeMatch(probed, native, idx,
			func(track player.BackendTrack) bool {
				return embeddedSubtitleTitleMatches(track.Name, name) &&
					!embeddedSubtitleLanguagesConflict(track.Language, selected.Language)
			},
			func(track player.TrackItem) bool {
				return embeddedSubtitleTitleMatches(track.Title, name) &&
					!embeddedSubtitleLanguagesConflict(track.Language, selected.Language)
			}); match >= 0 {
			return match
		}
	}
	// An exact backend id match is the strongest identity signal when the ids
	// really are stream indexes, so it comes before the coarse language guess.
	if idTrusted {
		if idMatch := embeddedSubtitleUniqueProbeIDMatch(probed, selected.ID); idMatch >= 0 &&
			embeddedSubtitleIDLabelAgrees(probed[idMatch], name, language) {
			return idMatch
		}
	}
	if language != "" {
		match := -1
		for i, track := range probed {
			if !subtitleTrackLanguagesMatch(track.Language, selected.Language) {
				continue
			}
			if embeddedSubtitleTitlesConflict(track.Title, name) {
				// A shared language alone does not name the stream: an engine
				// "Forced" track and a container "Full" track can both carry
				// "eng", and a unique language match must not extract the full
				// track over the forced one (or the reverse). Only a candidate
				// whose title does not contradict the selection may claim the
				// ordinal.
				continue
			}
			if match >= 0 {
				// Ambiguous (two tracks claim the language); a positional
				// fallback is safer than guessing.
				match = -1
				break
			}
			match = i
		}
		if match >= 0 {
			return match
		}
	}
	if idTrusted {
		for i, track := range probed {
			// Even a shared id cannot override explicit label evidence: a
			// conflicting title or language means the two lists describe
			// different streams, so falling back to the positional candidate is
			// safer than extracting this one.
			if track.Index == selected.ID && !embeddedSubtitleProbeTrackConflicts(selected, track) {
				return i
			}
		}
	}
	return -1
}

// embeddedSubtitleProbeTrackConflicts reports whether a probed track names a
// different stream than the selected engine track, which makes a positional
// extraction ordinal unsafe. Explicit language tags outrank titles: engines and
// containers both label tracks "Full" or "Commentary" in several languages, so
// a shared title over disagreeing non-empty languages still names a different
// stream. Only when the languages do not conflict does a title decide: an exact
// title match is the same stream, and a non-empty title that disagrees (after
// stripping engine decorations) is a conflict. A missing side is never evidence
// either way, so a metadata-less probed list still falls back to the positional
// ordinal.
func embeddedSubtitleProbeTrackConflicts(native player.BackendTrack, probed player.TrackItem) bool {
	if embeddedSubtitleLanguagesConflict(probed.Language, native.Language) {
		return true
	}
	name := strings.TrimSpace(native.Name)
	if embeddedSubtitleTitleMatches(probed.Title, name) {
		return false
	}
	return embeddedSubtitleTitlesConflict(probed.Title, name)
}

// embeddedSubtitleLanguagesConflict reports whether two language tags are both
// present and name different languages. A missing or placeholder tag ("und")
// on either side is never evidence of a conflict.
func embeddedSubtitleLanguagesConflict(probedLang, selectedLang string) bool {
	probedLang = normalizeSubtitleTrackLanguage(probedLang)
	selectedLang = normalizeSubtitleTrackLanguage(selectedLang)
	return probedLang != "" && selectedLang != "" && !subtitleTrackLanguagesMatch(probedLang, selectedLang)
}

// embeddedSubtitleIDsShareProbeStreamSpace reports whether the engine's backend
// track ids live in the same id space as FFprobe's container stream indexes, so
// an equal number identifies a stream. Three conditions must hold. The engine
// must not be libmpv (or its token): libmpv numbers subtitle tracks from 1
// while FFprobe reports container stream indexes, so equal numbers are a
// coincidence. The native list must look like container stream indexes: no
// negative id, and no id shared by two tracks, because two streams cannot share
// one container index — repeated ids (the unset default 0 on every track) mean
// the engine never populated them. And every id must appear among the probed
// indexes: a default 0 with no probed stream at index 0 must not claim the
// first probed track, while a real stream index 0 (with probed Index == 0)
// identifies its stream like any other positive id.
func embeddedSubtitleIDsShareProbeStreamSpace(probed []player.TrackItem, native []player.BackendTrack, engine string) bool {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case player.EngineMPV, "libmpv":
		return false
	}
	if len(native) == 0 || len(probed) == 0 {
		return false
	}
	seen := make(map[int]bool, len(native))
	for _, track := range native {
		if track.ID < 0 {
			return false
		}
		if seen[track.ID] {
			return false
		}
		seen[track.ID] = true
		found := false
		for _, candidate := range probed {
			if candidate.Index == track.ID {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// embeddedSubtitleTitleMatches reports whether an engine/probe title names the
// same track. An empty title on either side never matches.
func embeddedSubtitleTitleMatches(candidate, name string) bool {
	candidate = strings.TrimSpace(candidate)
	return candidate != "" && strings.EqualFold(candidate, name)
}

// nthEmbeddedSubtitleProbeMatch returns the probed ordinal of the same
// occurrence of the selected engine track: when the selected track is the k-th
// engine track that satisfies the predicate, the k-th probed track that
// satisfies it describes the same stream. This is what keeps two identically
// labelled tracks apart. A missing k-th probed match returns -1 so the caller
// can fall through to the id and positional checks.
func nthEmbeddedSubtitleProbeMatch(
	probed []player.TrackItem,
	native []player.BackendTrack,
	idx int,
	nativeMatch func(player.BackendTrack) bool,
	probedMatch func(player.TrackItem) bool,
) int {
	occurrence := 0
	for i := 0; i < idx && i < len(native); i++ {
		if nativeMatch(native[i]) {
			occurrence++
		}
	}
	for i, track := range probed {
		if !probedMatch(track) {
			continue
		}
		if occurrence == 0 {
			return i
		}
		occurrence--
	}
	return -1
}

// embeddedSubtitleUniqueProbeIDMatch returns the probed position whose stream
// index equals id, or -1 when no probed track (or more than one) does.
func embeddedSubtitleUniqueProbeIDMatch(probed []player.TrackItem, id int) int {
	match := -1
	for i, track := range probed {
		if track.Index != id {
			continue
		}
		if match >= 0 {
			return -1
		}
		match = i
	}
	return match
}

// embeddedSubtitleIDLabelAgrees reports whether a probed track's label is
// compatible with the engine track's: a shared title or language. An engine
// track with no label at all leaves the id as the only evidence. Explicit
// language tags that disagree veto the id even when the titles match, because
// libmpv numbers its subtitle tracks from 1 while FFprobe reports container
// stream indices, so an equal number across the two lists is a coincidence.
// A shared base title also agrees: KSPlayer decorates its own copy with
// "(hearing impaired)" while the container keeps the plain title, and when
// neither list carries a language tag that base pairing is the only label
// evidence that pairs the decorated engine track with its undecorated stream.
// Two non-empty titles that disagree even after stripping engine decorations
// still veto the id.
func embeddedSubtitleIDLabelAgrees(track player.TrackItem, name, language string) bool {
	if name == "" && language == "" {
		return true
	}
	if embeddedSubtitleLanguagesConflict(track.Language, language) {
		return false
	}
	if embeddedSubtitleTitleMatches(track.Title, name) {
		return true
	}
	if embeddedSubtitleBaseTitlesMatch(track.Title, name) {
		return true
	}
	if embeddedSubtitleTitlesConflict(track.Title, name) {
		return false
	}
	return language != "" && subtitleTrackLanguagesMatch(track.Language, language)
}

// embeddedSubtitleDecorations are the trailing parenthesized segments an engine
// appends to its own copy of a container title. KSPlayer appends
// "(hearing impaired)" with no separating space (FFmpegAssetTrack.swift); SDH,
// CC and "closed captions" are the usual spellings of the same accessibility
// disposition. Only these known decorations are stripped.
var embeddedSubtitleDecorations = map[string]bool{
	"hearing impaired": true,
	"sdh":              true,
	"cc":               true,
	"closed captions":  true,
}

// embeddedSubtitleBaseTitle strips a known engine-side decoration such as
// "(hearing impaired)" or "(SDH)" from a track title. KSPlayer decorates its
// own copy while FFprobe keeps the container title, so the decorated and plain
// spellings still name the same stream. KSPlayer appends "(hearing impaired)"
// with no separating space, so a trailing parenthesized segment is stripped
// whether or not a space precedes it, repeatedly for stacked decorations.
// A parenthesized segment that is not a known engine decoration belongs to the
// container title itself: "English (Commentary)", "English (Full)" and
// "English (Forced)" name distinct tracks and must keep distinguishing them.
func embeddedSubtitleBaseTitle(title string) string {
	title = strings.TrimSpace(title)
	for strings.HasSuffix(title, ")") {
		open := strings.LastIndex(title, "(")
		if open <= 0 {
			break
		}
		inner := strings.ToLower(strings.TrimSpace(title[open+1 : len(title)-1]))
		if !embeddedSubtitleDecorations[inner] {
			break
		}
		title = strings.TrimSpace(title[:open])
	}
	return title
}

// embeddedSubtitleBaseTitlesMatch reports whether two titles share a
// non-empty base title after stripping engine decorations. It pairs a
// decorated engine title with its plain container spelling even when the
// language tags are missing on both sides.
func embeddedSubtitleBaseTitlesMatch(a, b string) bool {
	a, b = embeddedSubtitleBaseTitle(a), embeddedSubtitleBaseTitle(b)
	return a != "" && b != "" && strings.EqualFold(a, b)
}

// embeddedSubtitleTitlesConflict reports whether two titles name different
// streams. A missing title on either side is never a conflict: the id then has
// no competing evidence.
func embeddedSubtitleTitlesConflict(a, b string) bool {
	a, b = embeddedSubtitleBaseTitle(a), embeddedSubtitleBaseTitle(b)
	return a != "" && b != "" && !strings.EqualFold(a, b)
}

func normalizeSubtitleTrackLanguage(raw string) string {
	lang := strings.ToLower(strings.TrimSpace(raw))
	switch lang {
	case "", "und", "unknown", "mul", "zxx":
		return ""
	}
	return lang
}

// subtitleTrackLanguagesMatch reports whether two language tags name the same
// language. Engines report ISO 639-1 ("en"), probes ISO 639-2 ("eng"), and
// either side may append a region ("en-US"); short tags therefore match long
// tags that extend them.
func subtitleTrackLanguagesMatch(a, b string) bool {
	a, b = normalizeSubtitleTrackLanguage(a), normalizeSubtitleTrackLanguage(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if len(a) < 2 || len(b) < 2 {
		return false
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// embeddedSubtitleUnavailableStatus explains why the translation overlay could
// not take over from the engine's own captions.
func (a *app) embeddedSubtitleUnavailableStatus(ffmpeg string) string {
	if ffmpeg == "" {
		return a.trPlayer("内嵌字幕提取失败：") + "FFmpeg"
	}
	return a.trPlayer("内嵌字幕提取失败：") + a.trPlayer("媒体地址不可用")
}

// restoreNativeSubtitleAfterExtractionFailure gives the engine its embedded
// caption track back when a translation extraction produced no usable cues.
// The extraction path selects the engine's off track up front so the Go
// overlay never draws on top of the engine's own captions; without this
// fallback a failed or empty extraction (bitmap-only track, blocked stream,
// extractor crash) would leave the viewer with no captions at all.
//
// hadCues is counted at extraction time. A cue batch can still be queued for
// the UI thread when EOF arrives, so consulting a.player.subCues alone would
// restore the engine's captions just before the overlay activates — leaving
// both renderers drawing. Any extracted cue keeps the overlay in charge.
// The restore is scoped to the load/subtitle generation that started the
// extraction and to the embedded-with-translation mode it belongs to, so a
// newer load, a sidecar import, or a mode change is never undone.
//
// The extractor's claim is released here even when the engine's track list has
// not arrived yet: the claim represents a running extraction, and leaving it
// set once the extraction ended without cues blocked the later snapshot from
// ever handing captions back. The failure memo keeps that snapshot from
// restarting the same failing extraction, and restorePendingNativeSubtitle
// performs the actual selection once the backend ids are known.
func (a *app) restoreNativeSubtitleAfterExtractionFailure(reqID, subGen uint64, extractIdx int, hadCues bool) {
	if hadCues {
		return
	}
	if a.player.loadReqID != reqID || a.player.subGen != subGen {
		return
	}
	if len(a.player.subCues) > 0 {
		return
	}
	if a.player.subtitleMode != 1 || !a.settings.enableSubTranslation {
		return
	}
	ex := a.playerExtra()
	a.player.subFromEmbedded = false
	ex.subExtractIdx = -1
	ex.subEmbedFailureKey = embeddedSubtitleFailureKey{reqID: reqID, subGen: subGen, trackIdx: a.player.subTrackIdx, extractIdx: extractIdx}
	ex.subEmbedFailureHit = true
	a.restorePendingNativeSubtitleAfterExtractionFailure()
}

// restorePendingNativeSubtitleAfterExtractionFailure issues the memoized native
// restore once the engine reports its track list. The extraction can finish
// with zero cues before the backend's first SubtitleTracks snapshot; the
// restore must then wait for the ids instead of leaving captions off. The
// selection memo makes it a one-time call per load and handover even when the
// engine emits a snapshot from the selection itself.
func (a *app) restorePendingNativeSubtitleAfterExtractionFailure() {
	ex := a.playerExtra()
	if !ex.subEmbedFailureHit {
		return
	}
	key := ex.subEmbedFailureKey
	if key.reqID != a.player.loadReqID || key.subGen != a.player.subGen || key.trackIdx != a.player.subTrackIdx {
		return
	}
	if a.player.subtitleMode != 1 || !a.settings.enableSubTranslation {
		return
	}
	surf := a.activeNativeSurface()
	if surf == nil || len(a.player.nativeSnap.SubtitleTracks) == 0 || !a.activePlayerReady() {
		// The list may be complete while the engine still drops selections
		// behind isReadyToPlay; a later snapshot retries.
		return
	}
	a.selectNativeSubtitleTrackOnce(surf, a.player.subTrackIdx, a.player.loadReqID, a.player.subGen)
}

// anyNativeSubtitleTrackSelected reports whether the engine renders any
// embedded subtitle track right now.
func (a *app) anyNativeSubtitleTrackSelected() bool {
	for _, track := range a.player.nativeSnap.SubtitleTracks {
		if track.Selected {
			return true
		}
	}
	return false
}

// playerSubtitleOpenDialog is the native picker the sidecar-subtitle import
// uses. It is a variable so a test can see the localized title and filter the
// user is shown without opening a real OS sheet.
var playerSubtitleOpenDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
	return mygo.Dialog.Open(opts)
}

func (a *app) importSidecarSubtitleAsync() {
	if !a.hasDispatcher() {
		return
	}
	win := a.currentPlayerWindow()
	reqID := a.player.loadReqID
	ctx, seq := a.beginSidecarImport()
	lang := a.settings.language
	dialogTitle := i18n.T(lang, "选择外挂字幕文件")
	dialogFilterName := i18n.T(lang, "字幕文件 (SRT / WebVTT / ASS)")
	go func() {
		paths, err := playerSubtitleOpenDialog(mygo.OpenDialogOptions{
			Parent: win,
			Title:  dialogTitle,
			Filters: []mygo.FileFilter{
				{Name: dialogFilterName, Extensions: []string{"srt", "vtt", "ass", "ssa"}},
			},
		})
		if err != nil || len(paths) == 0 {
			return
		}
		a.loadSidecarSubtitleFile(ctx, paths[0], reqID, seq)
	}()
}

const maxSidecarFileBytes = 16 << 20

var sidecarReaders = make(chan struct{}, 2)

func readSidecarFile(ctx context.Context, path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("subtitle path must be a regular file")
	}
	sizeErr := fmt.Errorf("subtitle file exceeds %d MiB", maxSidecarFileBytes>>20)
	if info.Size() > maxSidecarFileBytes {
		return nil, sizeErr
	}
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	defer stop()
	var raw bytes.Buffer
	chunk := make([]byte, 32<<10)
	for ctx.Err() == nil {
		n, err := f.Read(chunk)
		if raw.Len()+n > maxSidecarFileBytes {
			return nil, sizeErr
		}
		raw.Write(chunk[:n])
		if err == io.EOF {
			return raw.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, ctx.Err()
}

func (a *app) loadSidecarSubtitleFile(ctx context.Context, path string, reqID, seq uint64) {
	select {
	case sidecarReaders <- struct{}{}:
		defer func() { <-sidecarReaders }()
	case <-ctx.Done():
		return
	}
	if ctx.Err() != nil {
		return
	}
	raw, readErr := readSidecarFile(ctx, path)
	if ctx.Err() != nil {
		return
	}
	var cues []subtitle.Cue
	if readErr == nil {
		cues = subtitle.ParseAutoBytes(raw)
	}
	a.dispatchUI(changePlayerCaptions, func() {
		if a.player.loadReqID != reqID || a.player.sidecarImportSeq != seq {
			return
		}
		if readErr != nil {
			a.setNotice(a.trPlayer("读取字幕文件失败：")+readErr.Error(), true)
			return
		}
		if len(cues) == 0 {
			a.setNotice(i18n.T(a.settings.language, "未在字幕文件中解析到有效字幕条"), true)
			return
		}
		a.stopPlayerSubtitles()
		a.clearPlayerSubtitleOffset()
		a.replacePlayerSubtitleCues(cues)
		if a.player.subtitleMode == 0 || a.player.subtitleMode == 2 {
			a.player.subtitleMode = 1
		}
		a.syncSubtitleTranslator()
		// An external sidecar replaces embedded captions; keep the engine from
		// painting its own track underneath the Go overlay.
		applyLiveSubtitleTrack(a.activeNativeSurface(), subtitleTrackOffID)
		a.setNotice(i18n.Tf(a.settings.language, "已加载外挂字幕：%s（%d 条）", i18n.IsolateDisplayPath(filepath.Base(path)), len(cues)), false)
	})
}

// channelASRModel returns the persisted per-channel ASR model override (a model
// ID such as "cantonese"), or "" when the app-wide Settings choice applies.
// Backed by the persisted channel preference map from APTV-6.
func (a *app) channelASRModel(ch model.Channel) string {
	if ch == nil {
		return ""
	}
	return a.persistedChannelASRModel(ch.Key())
}

// setChannelASRModel scopes one ASR model ID to ch. An empty ID clears the
// override so the app-wide setting applies to this channel again.
func (a *app) setChannelASRModel(ch model.Channel, modelID string) {
	if ch == nil {
		return
	}
	a.setPersistedChannelASRModel(ch.Key(), modelID)
}

func (a *app) selectedASRModelID() string {
	// A per-channel pick from the player's subtitle menu wins over the global
	// Settings default, so one channel can use its own language model.
	if override := a.channelASRModel(a.player.channel); override != "" {
		return override
	}
	if strings.TrimSpace(a.settings.asrModelName) == "" {
		// Preserve the legacy recognition default for an uninitialized setting.
		return "mandarin"
	}
	return globalASRModelID(a.settings.asrModelName)
}

func globalASRModelID(name string) string {
	switch strings.TrimSpace(name) {
	case "中文流式":
		return "mandarin"
	case "英语流式":
		return "english"
	case "粤语":
		return "cantonese"
	case "日语":
		return "japanese"
	case "韩语":
		return "korean"
	case "西班牙语":
		return "spanish"
	case "德语":
		return "german"
	case "法语":
		return "french"
	default:
		return ""
	}
}

func (a *app) handleLiveTranslationError(reqID, subGen uint64, err error) {
	if err == nil {
		return
	}
	a.dispatchUI(changePlayerCaptions, func() {
		if a.player.loadReqID != reqID || a.player.subGen != subGen || !a.settings.validateTranslation {
			return
		}
		msg := i18n.T(a.settings.language, "字幕翻译异常：") + err.Error()
		// Kept in the extra state as well: the ASR line callback clears
		// subStatus on every new raw line, and the warning must stay visible
		// next to the untranslated original instead of blinking away.
		a.player.subStatus = msg
		a.playerExtra().subTransError = msg
	})
}

func (a *app) startLiveSubtitleSessionWithProxy(streamURL, ua string, hdrs map[string]string, proxyURL string, audioTrackIdx int, reqID uint64, startOffset time.Duration) {
	a.stopPlayerSubtitles()
	if streamURL == "" || !a.hasDispatcher() {
		return
	}
	modelID := a.selectedASRModelID()
	subGen := a.player.subGen
	a.syncSubtitleTranslator()
	var tr *subtitle.Translator
	if a.player.subtitleMode == 3 {
		tr = a.subTranslator
	}
	progTitle := ""
	if cur := a.currentLiveEPGProgramme(); cur != nil {
		progTitle = cur.Title
	}
	mediaCtx := subtitle.MediaContext{
		ChannelName:  a.player.channel.Name(),
		Category:     a.player.channel.Group(),
		ProgramTitle: progTitle,
	}
	disableSysProxy := a.disableSystemProxyForChannel(a.findConfigByID(a.player.configID), a.activeRouteChannel())
	if a.isLocalRelayTarget(streamURL) {
		disableSysProxy = true
	}

	finite := a.liveASRInputFiniteForStream(streamURL)
	audioStart, captionOffset := a.liveASRPlaybackOffsets(startOffset, finite)
	playbackRate := 1.0
	if finite {
		playbackRate = a.currentPlayerPlaybackRate()
	}

	sess := subtitle.NewLiveASRSession(subtitle.LiveASRConfig{
		ModelID:            modelID,
		StreamURL:          streamURL,
		IsFinite:           finite,
		StartOffset:        audioStart,
		PlaybackRate:       playbackRate,
		UserAgent:          ua,
		Headers:            hdrs,
		ProxyURL:           proxyURL,
		DisableSystemProxy: disableSysProxy,
		AudioTrackIndex:    audioTrackIdx,
		FFmpegPath:         player.FindFFmpeg(""),
		ChunkSeconds:       4,
		DisplayMode:        subtitle.ParseDisplayMode(a.settings.subDisplayMode),
		EnablePunctuation:  a.settings.enableSubPunctuation,
		Translator:         tr,
		Media:              mediaCtx,
		OnTranslationError: func(err error) {
			a.handleLiveTranslationError(reqID, subGen, err)
		},
	}, func(line subtitle.LiveSubtitleLine) {
		// ASR reports positions relative to its input. Captions are displayed
		// against the video playhead, even when the two streams are offset.
		if line.MediaEnd > 0 {
			line.MediaStart += captionOffset
			line.MediaEnd += captionOffset
		}
		a.dispatchUI(changePlayerCaptions, func() {
			if a.player.loadReqID != reqID || a.player.subGen != subGen {
				return
			}
			if line.Translated != "" && a.subTranslator != nil && line.TranslationGen != 0 && line.TranslationGen != a.subTranslator.ConfigVersion() {
				return
			}
			a.applyLiveCaption(line)
			if line.Translated != "" {
				// Translation recovered: retire the warning pill.
				a.playerExtra().subTransError = ""
			}
			a.player.subStatus = ""
		})
	})
	a.player.subSession = sess
	a.player.subSessionFinite = sess.IsFinite()
	// Keep the inert session handle for lifecycle compatibility (pinned by
	// round56_player_parity_test), but do not spawn capture or set subASRCancel
	// when no model is selected; active-capture checks gate on subASRCancel != nil.
	if modelID == "" {
		a.player.subStatus = a.trPlayer("未选择模型或模型未安装")
		a.setNotice(i18n.T(a.settings.language, "未选择模型或模型未安装"), true)
		return
	}
	ctx, cancel := context.WithCancel(a.baseContext())
	a.player.subASRCancel = cancel
	a.player.subStatus = a.trPlayer("AI 实时字幕监听中...")

	// Track the capture goroutine on the shutdown worker group so a graceful
	// quit joins whisper/FFmpeg subprocess reaping and temp-dir cleanup instead
	// of leaving the capture to die with the process.
	a.trackLiveASRWorker(func() error { return sess.Run(ctx) }, func(err error) {
		a.dispatchUI(changePlayerCaptions|changePlayerChrome, func() {
			if a.player.loadReqID != reqID || a.player.subGen != subGen {
				return
			}
			a.player.subStatus = a.liveASRErrorMessage(err)
		})
	})
}

// trackLiveASRWorker runs one live-ASR capture on a shutdown-tracked worker.
// The group is joined by app.shutdown() with the same bounded deadline as the
// ASR/scan workers launched from the settings surface (see main.go).
func (a *app) trackLiveASRWorker(run func() error, onError func(error)) {
	done := a.trackSubprocessWorker()
	go func() {
		defer done()
		err := run()
		if err == nil || errors.Is(err, context.Canceled) {
			return
		}
		if onError != nil {
			onError(err)
		}
	}()
}

func (a *app) liveASRErrorMessage(err error) string {
	tr := func(key string) string { return i18n.T(a.settings.language, key) }
	if errors.Is(err, subtitle.ErrASRBackendUnavailable) {
		message := err.Error()
		switch {
		case strings.Contains(message, "install FFmpeg or set FFmpegPath"):
			return tr("实时字幕错误：") + "FFmpeg executable not found"
		case errors.Is(err, exec.ErrNotFound),
			strings.Contains(message, "and set WhisperBinPath if needed"):
			return tr("本地语音识别未安装（可在设置中下载模型，或加载本地/内嵌字幕进行翻译）")
		}
	}
	return tr("实时字幕错误：") + tr(subtitle.FormatASRError(err))
}

func (a *app) loadPlayerEPGAsync() {
	a.loadPlayerEPGAsyncWithForce(false)
}

func (a *app) mergeEPGMembers(cfg *model.Config, ch model.Channel) ([]*model.Config, map[string]*model.Config) {
	if cfg == nil || cfg.Type != model.ConfigTypeMerge {
		return nil, nil
	}
	byID := make(map[string]*model.Config, len(cfg.MergeSourceIDs))
	members := make([]*model.Config, 0, len(cfg.MergeSourceIDs))
	ownerID := ch[model.KeyMergeSourceID]
	var owner *model.Config
	// Merges saved before route provenance was recorded still have the member playlists.
	routeURL, tvgID, fusion := ch.URL(), ch.TvgID(), ch.FusionIdentity()
	matchesRoute := func(candidate model.Channel) bool {
		return routeURL != "" && candidate.URL() == routeURL && candidate.TvgID() == tvgID && candidate.FusionIdentity() == fusion
	}
	for _, id := range cfg.MergeSourceIDs {
		member := a.findConfigByID(id)
		if member == nil || member.Archive || byID[id] != nil {
			continue
		}
		byID[id] = member
		if ownerID == "" && len(member.Channels) == 0 && member.ChannelCount > 0 {
			a.ensureConfigChannelsLoaded(id)
		}
		effective := a.withEffectiveEPGHeaders(member)
		if ownerID == "" {
			for _, candidate := range member.Channels {
				rawSubs := candidate[model.KeySubChannels]
				if matchesRoute(candidate) || (routeURL != "" && rawSubs != "" &&
					(strings.IndexByte(rawSubs, '\\') >= 0 || strings.Contains(rawSubs, routeURL)) &&
					slices.ContainsFunc(candidate.SubChannels(), matchesRoute)) {
					ownerID = id
					ch[model.KeyMergeSourceID] = id
					break
				}
			}
		}
		if id == ownerID {
			owner = effective
		} else {
			members = append(members, effective)
		}
	}
	if owner != nil {
		members = append([]*model.Config{owner}, members...)
	}
	return members, byID
}

// loadPlayerEPGAsyncWithForce fetches programmes in source priority order using resolved headers and proxy settings.
// loadPlayerEPGAsyncWithForce reloads today's guide, bypassing caches when
// forceRefresh is set.
func (a *app) loadPlayerEPGAsyncWithForce(forceRefresh bool) {
	a.loadPlayerEPGForDateAsync(time.Time{}, forceRefresh)
}

// loadPlayerEPGForDateAsync fetches the guide for one civil day. A zero (or
// today's) date keeps the normal "now" lookup; a past date asks the manager for
// that day so DIYP's one-day-per-request schedules stay reachable from the
// drawer's backfill calendar. The stale epgReqID guard still owns delivery.
func (a *app) loadPlayerEPGForDateAsync(date time.Time, forceRefresh bool) {
	norm := normalizePlayerEPGDate(date)
	a.playerExtra().epgSelectedDate = norm
	if norm.IsZero() {
		// Reloading today's guide clears any stale yesterday selection.
		a.player.epgSelectedDay = ""
	}
	a.loadPlayerEPGLookupAsync(date, forceRefresh)
}

// loadPlayerEPGLookupAsync runs one guide lookup off the UI thread. Every
// request-scoped client is cloned against a captured system-proxy snapshot so a
// settings change mid-flight can neither reroute nor lose the retry policy.
func (a *app) loadPlayerEPGLookupAsync(date time.Time, forceRefresh bool) {
	if (!a.settings.enableEPG && !forceRefresh && date.IsZero()) || a.epgMgr == nil || a.player.channel == nil || !a.hasDispatcher() {
		return
	}
	activeCh := a.activeRouteChannel()
	if activeCh == nil {
		activeCh = a.player.channel
	}
	if a.player.isLocalFile || activeCh.IsMediaVOD() || a.player.channel[model.KeySkipGlobalHeaders] == "1" {
		return
	}
	date = normalizePlayerEPGDate(date)
	if date.IsZero() {
		a.playerExtra().lastLiveEPGRequest = playerEPGNow()
	}
	a.invalidatePendingEPG()
	reqID := a.player.epgReqID
	ch := activeCh.Clone()
	sources := a.buildPlayerEPGSources(ch, forceRefresh)
	a.playerExtra().epgSourcesDIYPAvailable = playerEPGSourcesIncludeDIYP(sources)
	if len(sources) == 0 {
		a.applyPlayerEPGLookup(reqID, date, playerEPGNow(), &epg.LookupResult{})
		return
	}
	ctx, cancel := context.WithTimeout(a.baseContext(), 20*time.Second)
	a.player.epgCancel = cancel
	a.player.epgLoading = true

	go func() {
		defer cancel()
		for i := range sources {
			spec := &sources[i]
			if spec.TransportKey != "" || spec.ClientErr != nil {
				continue
			}
			snap := source.CaptureSystemProxySnapshot()
			rawURL := spec.URL
			spec.TransportKey = snap.TransportKey(rawURL)
			spec.CacheValid = func() bool { return snap.CacheValid(rawURL) }
			spec.NativeHops = snap.ObservedNativeHops
			spec.ValidateHops = snap.ValidateNativeHops
			// CloneClientWithProxy preserves the retryingRoundTripper policy while
			// pinning the captured proxy route, so transient guide failures still
			// retry on the snapshotted connection setup.
			clonedClient, closeClone := source.CloneClientWithProxy(spec.Client, snap.ProxyFunc())
			spec.Client = clonedClient
			defer closeClone()
		}
		now := playerEPGNow()
		var res epg.LookupResult
		if date.IsZero() {
			res = a.epgMgr.Lookup(ctx, nil, ch, sources, now)
		} else {
			res = a.epgMgr.LookupForDate(ctx, nil, ch, sources, now, date)
		}
		a.dispatchUI(changePlayerGuide, func() {
			a.applyPlayerEPGLookup(reqID, date, playerEPGNow(), &res)
		})
	}()
}

func (a *app) applyPlayerEPGLookup(reqID uint64, date, now time.Time, res *epg.LookupResult) {
	if a.player.epgReqID != reqID {
		return
	}
	a.player.epgLoading = false
	a.player.epgCancel = nil
	ex := a.playerExtra()
	failed := res != nil && res.Failed
	if date.IsZero() {
		liveDay := now.Local().Format(time.DateOnly)
		if ex.epgSelectedDate.IsZero() &&
			(a.player.epgSelectedDay == "" || a.player.epgSelectedDay == ex.epgLiveDay || (ex.epgLiveDay == "" && a.player.epgSelectedDay < liveDay)) {
			a.player.epgSelectedDay = liveDay
		}
		if !failed {
			ex.liveEPGResult = res
			ex.epgLiveDay = liveDay
		}
		if ex.epgSelectedDate.IsZero() {
			a.player.epgResult = res
			ex.epgFetchedDay = ""
		}
	} else {
		a.player.epgResult = res
		ex.epgFetchedDay = date.Format(time.DateOnly)
	}
	// Keep the calendar accessible even if the next DIYP day is empty.
	if res != nil {
		ex.epgRouteUsedDIYP = ex.epgRouteUsedDIYP || res.UsedDIYP
	}
	if date.IsZero() {
		if failed {
			a.checkPlayerSleepTimer(now)
		} else {
			a.refreshProgrammeEndSleepTimer(now)
		}
	}
	ex.guideRev++
	a.syncDesktopNowPlaying()
}

func nextPlayerEPGRefresh(last time.Time, intervalMinutes float64) time.Time {
	if last.IsZero() {
		return last
	}
	local := last.Local()
	midnight := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, local.Location())
	interval := time.Duration(max(30, int(intervalMinutes))) * time.Minute
	if due := last.Add(interval); due.Before(midnight) {
		return due
	}
	return midnight
}

// buildPlayerEPGSources resolves the active channel's EPG sources exactly as a
// lookup uses them: merge-member guides, effective request headers, one pooled
// transport per request scope and the force-refresh flag. It runs on the UI
// thread, performs no network I/O and starts no goroutine, so foreground cache
// freshness checks can reuse the same resolution as the async lookup. ch is
// expected to be a caller-owned clone; inherited Xtream credentials are
// materialized on it so the lookup keeps the guide's account context.
func (a *app) buildPlayerEPGSources(ch model.Channel, forceRefresh bool) []epg.SourceSpec {
	cfg := a.findConfigByID(a.player.configID)
	effCfg := a.withEffectiveEPGHeaders(cfg)
	var legacyOwner *model.Config
	stalkerCmd, _, _, _, _ := a.stalkerParamsForChannel(nil, ch)
	det := source.DetectURL(ch.URL())
	if cfg != nil && cfg.Type == model.ConfigTypeMerge && stalkerCmd == "" &&
		(strings.TrimSpace(ch[model.KeyStreamID]) != "" || det.Kind == source.URLKindXtreamChannel) &&
		strings.TrimSpace(ch[model.KeyXtreamServer]) == "" && strings.TrimSpace(ch[model.KeyXtreamUser]) == "" && strings.TrimSpace(ch[model.KeyXtreamPass]) == "" {
		legacyOwner = a.findLegacyXtreamOwner(cfg, ch)
		if legacyOwner != nil {
			ch[model.KeyXtreamServer] = strings.TrimSpace(legacyOwner.RemoteURL)
			ch[model.KeyXtreamUser] = strings.TrimSpace(legacyOwner.Username)
			ch[model.KeyXtreamPass] = strings.TrimSpace(legacyOwner.Password)
			if strings.TrimSpace(ch[model.KeyStreamID]) == "" {
				ch[model.KeyStreamID] = det.StreamID
			}
		}
	}
	members, memberConfigs := a.mergeEPGMembers(cfg, ch)
	if cfg != nil && cfg.Type == model.ConfigTypeMerge && stalkerCmd == "" &&
		epg.ParseXtreamTimezone(ch[model.KeyXtreamTimezone]) == nil &&
		(strings.TrimSpace(ch[model.KeyXtreamServer]) != "" || strings.TrimSpace(ch[model.KeyStreamID]) != "" || det.Kind == source.URLKindXtreamChannel) {
		tzOwner := legacyOwner
		if tzOwner == nil {
			if id := strings.TrimSpace(ch[model.KeyMergeSourceID]); id != "" {
				tzOwner = memberConfigs[id]
			}
		}
		if tzOwner == nil {
			tzOwner = a.findLegacyXtreamOwner(cfg, ch)
		}
		if tzOwner != nil && tzOwner.Type == model.ConfigTypeXtream {
			if tz := strings.TrimSpace(tzOwner.MetaData[source.XtreamTimezoneMetaKey]); tz != "" && epg.ParseXtreamTimezone(tz) != nil {
				ch[model.KeyXtreamTimezone] = tz
			} else if tz := epg.ExtractXtreamCatchupTimezone(tzOwner.CatchupSource); tz != "" && epg.ParseXtreamTimezone(tz) != nil {
				ch[model.KeyXtreamTimezone] = tz
			}
		}
	}
	sources := epg.BuildSourcePriorityWithMergeMembers(
		effCfg,
		ch,
		members,
		a.settings.epgDefaultURL,
		a.settings.epgBackupURL1,
		a.settings.epgBackupURL2,
		a.settings.epgBackupURL3,
	)
	if len(sources) == 0 {
		return nil
	}
	var globalHdrs map[string]string
	globalUA := defaultPlatformUserAgent()
	if ch[model.KeySkipGlobalHeaders] != "1" {
		globalHdrs = source.ParseCustomHeaders(a.settings.customHTTPHeaders)
		globalUA = a.resolveUA(a.settings.customUserAgent)
	}
	type requestScope struct {
		cfg        *model.Config
		configOnly bool
	}
	type requestTransport struct {
		client             *http.Client
		err                error
		proxyURL           string
		disableSystemProxy bool
	}
	transports := make(map[requestScope]requestTransport)
	for i := range sources {
		spec := &sources[i]
		scope := requestScope{cfg: cfg}
		route := ch
		switch {
		case spec.MergeMemberID != "":
			scope.cfg = memberConfigs[spec.MergeMemberID]
			if spec.MergeMemberID != ch[model.KeyMergeSourceID] {
				scope.configOnly = true
				route = nil
			}
		case spec.FromConfig && cfg != nil && cfg.Type == model.ConfigTypeMerge:
			scope.configOnly = true
			route = nil
		case !spec.FromConfig && spec.Kind == "xtream" && legacyOwner != nil:
			scope.cfg = legacyOwner
			ua, _, headers := a.resolveChannelHeaders(legacyOwner, ch)
			headers["User-Agent"] = ua
			spec.Headers = headers
		}
		if len(spec.Headers) == 0 {
			m := make(map[string]string, len(globalHdrs)+1)
			if globalUA != "" {
				m["User-Agent"] = globalUA
			}
			if !spec.FromConfig {
				for k, v := range globalHdrs {
					if strings.EqualFold(k, "User-Agent") {
						v = a.resolveUA(v)
					}
					m[k] = v
				}
			}
			spec.Headers = m
		}
		transport, ok := transports[scope]
		if !ok {
			transport.proxyURL, transport.err = a.resolveProxyURLForChannel(scope.cfg, route)
			if transport.err == nil {
				transport.client, transport.err = a.httpClientForChannel(scope.cfg, route)
			}
			transport.disableSystemProxy = a.disableSystemProxyForChannel(scope.cfg, route)
			transports[scope] = transport
		}
		spec.Client, spec.ClientErr = transport.client, transport.err
		spec.ForceRefresh = forceRefresh
		if transport.proxyURL != "" {
			spec.TransportKey = "proxy:" + transport.proxyURL
		} else if transport.disableSystemProxy {
			spec.TransportKey = "direct"
		}
	}
	return sources
}

// playerEPGSpecIsDIYP mirrors internal/epg's source-format inference: an
// explicit kind wins, an endpoint naming an XMLTV file (.xml/.gz/xmltv.php) is
// a guide, and every other endpoint is probed as DIYP. Only DIYP serves one
// civil day per request, which is why it needs the drawer's backfill calendar.
func playerEPGSpecIsDIYP(spec epg.SourceSpec) bool {
	switch strings.ToLower(strings.TrimSpace(spec.Kind)) {
	case "diyp":
		return true
	case "xmltv", "xtream":
		return false
	}
	raw := strings.TrimSpace(spec.URL)
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	p := strings.ToLower(strings.TrimSuffix(u.Path, "/"))
	if strings.HasSuffix(p, ".xml") || strings.HasSuffix(p, ".gz") ||
		strings.HasSuffix(p, ".xml.xz") || path.Base(p) == "xmltv.php" {
		return false
	}
	return true
}

func playerEPGSourcesIncludeDIYP(sources []epg.SourceSpec) bool {
	return slices.ContainsFunc(sources, playerEPGSpecIsDIYP)
}

// playerHasDIYPSource reports whether the drawer must offer the seven-day
// backfill calendar. Besides a source that classifies as DIYP, a winning
// lookup that actually returned a DIYP schedule counts too: an XML-looking
// endpoint can fall back to DIYP JSON, and its one-day-per-request schedule
// still needs the backfill strip even though the URL says XMLTV. The evidence
// sticks to the current channel/route (epgRouteUsedDIYP): a backfilled past
// day with zero programmes reports UsedDIYP=false and must not remove the
// strip that lets the user return to Today.
func (a *app) playerHasDIYPSource() bool {
	ex := a.playerExtra()
	if ex.epgRouteUsedDIYP {
		return true
	}
	if a.player.epgResult != nil && a.player.epgResult.UsedDIYP {
		return true
	}
	return ex.epgSourcesDIYPAvailable
}

// normalizePlayerEPGDate pins a requested civil day, treating today (and the
// zero value) as the normal live lookup.
func normalizePlayerEPGDate(date time.Time) time.Time {
	if date.IsZero() {
		return time.Time{}
	}
	loc := date.Location()
	if loc == nil {
		loc = time.Local
	}
	now := playerEPGNow().In(loc)
	day := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	if day.Equal(today) {
		return time.Time{}
	}
	return day
}

// playerEPGDayFromKey converts a drawer day key back to local midnight.
func playerEPGDayFromKey(key string) time.Time {
	day, err := time.ParseInLocation("2006-01-02", key, time.Local)
	if err != nil {
		return time.Time{}
	}
	return day
}

func (a *app) playerEPGSelectedDate() time.Time {
	return a.playerExtra().epgSelectedDate
}

func (a *app) setPlayerEPGSelectedDate(date time.Time) {
	a.playerExtra().epgSelectedDate = normalizePlayerEPGDate(date)
}

// resetPlayerEPGDateSelection forgets a DIYP backfill day, the source
// classification and the route's sticky DIYP evidence when the player
// switches channel or route.
func (a *app) resetPlayerEPGDateSelection() {
	ex := a.playerExtra()
	ex.epgSelectedDate = time.Time{}
	ex.epgSourcesDIYPAvailable = false
	ex.epgRouteUsedDIYP = false
	ex.epgSearchQuery = ""
}

func (a *app) currentLiveEPGProgramme() *epg.Programme {
	cur, _ := a.currentAndNextLiveEPG()
	return cur
}

func (a *app) currentAndNextLiveEPG() (*epg.Programme, *epg.Programme) {
	return a.currentAndNextLiveEPGAt(time.Now())
}

func (a *app) currentAndNextLiveEPGAt(now time.Time) (*epg.Programme, *epg.Programme) {
	res := a.liveEPGLookup()
	if res == nil || len(res.Programs) == 0 {
		return nil, nil
	}
	// Every EPG source sorts ascending by Start before LookupResult is built.
	return epg.FindNowNextSorted(res.Programs, now)
}

// liveEPGLookup returns today's live guide: the retained live lookup, or the
// displayed lookup while it is the live one (no past DIYP day selected or shown).
func (a *app) liveEPGLookup() *epg.LookupResult {
	ex := a.playerExtra()
	if ex.liveEPGResult != nil {
		return ex.liveEPGResult
	}
	if ex.epgSelectedDate.IsZero() && ex.epgFetchedDay == "" {
		return a.player.epgResult
	}
	return nil
}

func catchupConfigDefaults(cfg *model.Config, ch model.Channel) (mode, template string) {
	if cfg != nil && !source.IsDetachedSourceSnapshot(cfg, ch) {
		return cfg.Catchup, cfg.CatchupSource
	}
	return "", ""
}

func lookBackProgram(prog epg.Programme, inferredStop time.Time) player.LookBackProgram {
	end := prog.Stop
	if end.IsZero() {
		end = inferredStop
	}
	return player.LookBackProgram{Title: prog.Title, Start: prog.Start, End: end, HasXtreamClock: prog.HasXtreamClock}
}

func (a *app) startCatchupPlayback(prog epg.Programme) {
	a.startCatchupPlaybackWithEffectiveStop(prog, prog.Stop)
}

func (a *app) startCatchupPlaybackWithEffectiveStop(prog epg.Programme, effStop time.Time) bool {
	return a.startCatchupPlaybackWithMode(prog, effStop, true)
}

func (a *app) startCatchupPlaybackAuto(prog epg.Programme, effStop time.Time) bool {
	return a.startCatchupPlaybackWithMode(prog, effStop, false)
}

func (a *app) startCatchupPlaybackWithMode(prog epg.Programme, effStop time.Time, userInitiated bool) bool {
	ch := a.activeRouteChannel()
	if ch == nil {
		return false
	}
	cfg := a.findConfigByID(a.player.configID)
	cfgCatchup, cfgSource := catchupConfigDefaults(cfg, ch)
	now := time.Now()
	programme := lookBackProgram(prog, effStop)
	resolvedStop := programme.End
	u, ok := programme.CatchupURL(ch, cfgCatchup, cfgSource, a.settings.lookBackReplacePLTV)
	if !ok {
		a.setNotice(i18n.T(a.settings.language, "当前频道未配置回看规则 (catchup-source)"), true)
		return false
	}
	a.saveActivePlaybackProgress()
	a.applyPlayerABLoop(-1, -1)
	a.resetPlaybackFallbackState()
	a.player.autoNextHops = 0
	mode, template := ch.CatchupRule(cfgCatchup, cfgSource)
	progressID := catchupProgressID(ch, prog, mode, template)
	a.player.lookback = &player.LookBackSession{
		ChannelKey:          ch.Key(),
		ProgramTitle:        prog.Title,
		ProgramStart:        prog.Start,
		ProgramEnd:          resolvedStop,
		CatchupURL:          u,
		ProgressID:          progressID,
		IsShift:             mode == "shift" && template == "",
		FollowsLiveTimeline: resolvedStop.IsZero() || resolvedStop.After(now),
		FollowingPrograms:   a.followingCatchupPrograms(ch, prog, mode, template),
	}
	a.resetPlayerRouteControls()
	// Choosing a programme is an explicit play request; a prior terminal
	// failure left playing=false and the catchup attach would open paused.
	a.player.playing = true
	a.claimMainPlayerAudio()
	if userInitiated {
		a.notePlayerChannelSelectionForFit()
	} else {
		a.consumePlayerChannelSelectionForFit()
	}
	a.startPlayerPlayback()
	return true
}

// followingCatchupPrograms lists the guide programmes scheduled after prog so
// continuous catchup playback can roll forward from the session itself. Each
// queued entry carries its own canonical ProgressID captured from the exact
// guide programme (including explicit stop and description), so entries that
// share a start time and title never collide on auto-advance or guide refresh.
func (a *app) followingCatchupPrograms(ch model.Channel, prog epg.Programme, mode, template string) []player.LookBackProgram {
	if a.player.epgResult == nil || prog.Start.IsZero() {
		return nil
	}
	progs := a.player.epgResult.Programs
	out := make([]player.LookBackProgram, 0, len(progs))
	for i, p := range progs {
		if p.Start.IsZero() || !p.Start.After(prog.Start) {
			continue
		}
		lp := lookBackProgram(p, epg.EffectiveStopSorted(progs, i))
		lp.ProgressID = catchupProgressID(ch, p, mode, template)
		out = append(out, lp)
	}
	slices.SortStableFunc(out, func(x, y player.LookBackProgram) int { return x.Start.Compare(y.Start) })
	return out
}

// catchupProgressID builds the single stable playback-progress identity for a
// catchup programme. It keys off the guide's own explicit stop (0 when
// open-ended), title and description: distinct entries sharing a start time stay
// isolated, an open-ended entry keeps a stable ID when a later EPG refresh infers
// an effective stop, and both EPG-drawer entry and continuous auto-advance
// resolve the exact same progress row.
func catchupProgressID(ch model.Channel, prog epg.Programme, mode, template string) string {
	if ch == nil || prog.Start.IsZero() {
		return ""
	}
	route := ch.URL()
	if route == "" {
		route = ch.Key()
	}
	var stopUnix int64
	if !prog.Stop.IsZero() {
		stopUnix = prog.Stop.Unix()
	}
	return fmt.Sprintf(
		"catchup:programme:%q|%d|%d|%q|%q|%q|%q",
		route, prog.Start.Unix(), stopUnix,
		strings.TrimSpace(prog.Title), strings.TrimSpace(prog.Desc),
		mode, template,
	)
}

// catchupGuideProgramme resolves the guide entry a LookBackProgram was derived
// from, so auto-advance key building sees the guide's exact Programme fields
// (explicit stop and description) instead of an inferred stop. The LookBack
// schedule is the fallback when the guide no longer lists the programme.
func (a *app) catchupGuideProgramme(p player.LookBackProgram) epg.Programme {
	if a.player.epgResult != nil {
		var fallback *epg.Programme
		for i, prog := range a.player.epgResult.Programs {
			if prog.Start.IsZero() || !prog.Start.Equal(p.Start) {
				continue
			}
			if strings.TrimSpace(prog.Title) != strings.TrimSpace(p.Title) {
				continue
			}
			if !p.End.IsZero() && prog.Stop.Equal(p.End) {
				return prog
			}
			if fallback == nil {
				fallback = &a.player.epgResult.Programs[i]
			}
		}
		if fallback != nil {
			return *fallback
		}
	}
	return epg.Programme{Title: p.Title, Start: p.Start, Stop: p.End}
}

func (a *app) exitCatchupToLive() {
	a.exitCatchupToLiveWithMode(true)
}

func (a *app) exitCatchupToLiveAuto() {
	a.exitCatchupToLiveWithMode(false)
}

func (a *app) exitCatchupToLiveWithMode(userInitiated bool) {
	if a.player.lookback == nil {
		return
	}
	a.saveActivePlaybackProgress()
	a.player.lookback = nil
	a.applyPlayerABLoop(-1, -1)
	a.resetPlaybackFallbackState()
	a.resetPlayerRouteControls()
	a.player.rateIdx = playerDefaultRateIdx
	// Leaving catch-up returns to the channel's live stream: re-apply its saved
	// audio track before the reload builds the stream options.
	a.restorePersistedChannelAudioTrack()
	a.player.autoNextHops = 0
	a.player.playing = true
	a.claimMainPlayerAudio()
	if userInitiated {
		a.notePlayerChannelSelectionForFit()
	} else {
		a.consumePlayerChannelSelectionForFit()
	}
	a.startPlayerPlayback()
}

func (a *app) advanceEndedNativeCatchup() bool {
	if a.player.lookback == nil || !a.hasNativePlayer() || !a.activePlayerEnded() ||
		!a.player.playing || a.player.loadErr != "" || a.playerSleepProtected() {
		return false
	}
	ex := a.playerExtra()
	if ex.catchupEndedHandled && ex.catchupEndedReqID == a.player.loadReqID {
		return false
	}
	ex.catchupEndedHandled = true
	ex.catchupEndedReqID = a.player.loadReqID
	a.handleCatchupPlaybackEnded()
	return true
}

func (a *app) handleCatchupPlaybackEnded() {
	lb := a.player.lookback
	if lb == nil {
		return
	}
	now := time.Now()
	ch := a.activeRouteChannel()
	if ch == nil {
		ch = a.player.channel
	}
	cfg := a.findConfigByID(a.player.configID)
	cfgCatchup, cfgSource := catchupConfigDefaults(cfg, ch)
	if ch != nil {
		mode, template := ch.CatchupRule(cfgCatchup, cfgSource)
		next, switchedToLive, ok := lb.AdvanceToNextProgram(ch, cfgCatchup, cfgSource, a.settings.lookBackReplacePLTV, now)
		if ok {
			if switchedToLive {
				a.exitCatchupToLiveAuto()
				return
			}
			a.saveActivePlaybackProgress()
			// Each queued LookBackProgram carries its own canonical ProgressID
			// captured at queue time; only fall back to guide resolution when a
			// session was constructed without pre-populated queue IDs.
			if next.ProgressID == "" {
				next.ProgressID = catchupProgressID(ch, a.catchupGuideProgramme(player.LookBackProgram{
					Title: next.ProgramTitle,
					Start: next.ProgramStart,
					End:   next.ProgramEnd,
				}), mode, template)
			}
			a.player.lookback = next
			a.resetPlayerRouteControls()
			a.resetPlaybackFallbackState()
			a.player.autoNextHops = 0
			a.player.seekPos = 0
			a.consumePlayerChannelSelectionForFit()
			a.startPlayerPlayback()
			if a.isLiveUI() && a.player.loadErr == "" {
				a.loadPlayerEPGLookupAsync(time.Time{}, false)
			}
			return
		}
	}
	if lb.FollowsLiveTimeline || lb.ProgramEnd.IsZero() || !lb.ProgramEnd.Before(now) {
		a.exitCatchupToLiveAuto()
		return
	}
	if a.player.epgResult != nil && len(a.player.epgResult.Programs) > 0 {
		progs := a.player.epgResult.Programs
		bestIdx := -1
		for i, prog := range progs {
			if prog.Start.IsZero() || prog.Start.Before(lb.ProgramEnd) || prog.Start.After(now) {
				continue
			}
			if bestIdx < 0 || prog.Start.Before(progs[bestIdx].Start) {
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			next := progs[bestIdx]
			effStop := epg.EffectiveStop(progs, bestIdx)
			if a.startCatchupPlaybackAuto(next, effStop) {
				return
			}
		}
	}
	a.exitCatchupToLiveAuto()
}

// catchupLiveHandoverWindow is how close playback must be to the end of the
// current media before a live-following catchup hands over to the live edge.
const catchupLiveHandoverWindow = 15 * time.Second

// catchupNearEndAction resolves the next catch-up step at the near-end boundary
// (advance to a queued programme that already started, or hand over to live),
// applying the same readiness gate as catchupShouldHandOverToLive: an unknown
// duration, a paused viewer or a playhead still far from the edge yields None.
// An unresolved seek yields None too: its optimistic UI target says nothing
// about where the backend actually is.
func (a *app) catchupNearEndAction(vp *ui.VideoPlayer, pos time.Duration) player.LookBackNearEndAction {
	lb := a.player.lookback
	if lb == nil || !lb.FollowsLiveTimeline {
		return player.LookBackNearEndNone
	}
	if !a.player.playing {
		return player.LookBackNearEndNone
	}
	if a.playerSeekInFlightAt(pos, time.Now()) {
		return player.LookBackNearEndNone
	}
	dur := a.effectivePlayerDuration()
	if vp != nil {
		if d := vp.Duration(); d > 0 {
			dur = d
		}
	}
	if dur <= 0 || dur-pos > catchupLiveHandoverWindow {
		return player.LookBackNearEndNone
	}
	return lb.NearEndAction(time.Now(), true)
}

func (a *app) addEPGProgrammeToCalendarAsync(channelName string, prog epg.Programme, effStop time.Time) {
	if !a.hasDispatcher() {
		return
	}
	openFn := openEPGCalendarFile
	if openFn == nil {
		openFn = epg.OpenICSFile
	}
	go func() {
		path, err := epg.WriteProgrammeICSFile("", channelName, prog, effStop)
		if err != nil {
			a.dispatchUI(changeNotices, func() {
				a.setNotice(i18n.T(a.settings.language, "生成日历提醒失败：")+err.Error(), true)
			})
			return
		}
		if err := openFn(path); err != nil {
			_ = os.Remove(path)
			a.dispatchUI(changeNotices, func() {
				a.setNotice(i18n.T(a.settings.language, "打开系统日历失败：")+err.Error(), true)
			})
			return
		}
		a.dispatchUI(changeNotices, func() {
			lang := a.settings.language
			a.setNotice(i18n.T(lang, "已在日历中打开提醒")+localeColon(lang)+prog.Title, false)
		})
	}()
}

func localeColon(lang string) string {
	// French and Korean can arrive as system locales without an app dictionary.
	locale := strings.TrimSpace(lang)
	if locale == "" || locale == i18n.FollowSystem {
		locale = i18n.RuntimeSystemLocale()
	}
	if i := strings.IndexAny(locale, "-_.@"); i >= 0 {
		locale = locale[:i]
	}
	switch strings.ToLower(locale) {
	case "fr", "french", "français", "ko", "korean", "한국어":
		return ": "
	}
	switch i18n.ResolveLanguage(lang) {
	case i18n.LangZhHans, i18n.LangZhHant, i18n.LangZhHK, i18n.LangJa:
		return "："
	default:
		return ": "
	}
}

func (a *app) activeRouteFusionCalibrationKey(ch model.Channel) string {
	if ch == nil {
		ch = a.player.channel
	}
	if ch == nil {
		return ""
	}
	return a.activeRouteFusionCalibrationKeyWithBase(ch, channelPreferenceEntryKey(a.player.configID, ch))
}

func (a *app) activeRouteFusionCalibrationLegacyKey(ch model.Channel) string {
	if ch == nil {
		ch = a.player.channel
	}
	if ch == nil {
		return ""
	}
	return a.activeRouteFusionCalibrationKeyWithBase(ch, ch.Key())
}

func (a *app) activeRouteFusionCalibrationKeyWithBase(ch model.Channel, key string) string {
	if ch == nil || key == "" {
		return ""
	}
	if a.player.activeRoute > 0 {
		key += fusionCalibrationRouteSuffix(a.currentPlayerRoutes(), a.player.activeRoute, ch)
	}
	return key
}

func fusionCalibrationRouteSuffix(routes []model.Channel, idx int, ch model.Channel) string {
	if idx <= 0 || idx >= len(routes) || routes[idx] == nil {
		return ""
	}
	key := ch.Key()
	for i, route := range routes {
		if i != idx && route != nil && route.Key() == key {
			// Routes can share a channel key while using different playback settings.
			return ":" + source.RouteFingerprint(ch)
		}
	}
	return ""
}

func (a *app) syncActiveRouteFusionOffset() {
	ch := a.activeRouteChannel()
	if ch == nil {
		ch = a.player.channel
	}
	a.player.audioOffsetM = a.savedFusionAudioOffsetMs(
		a.activeRouteFusionCalibrationKey(ch), a.activeRouteFusionCalibrationLegacyKey(ch), channelDefaultFusionAudioOffsetMs(ch),
	)
}

func (a *app) saveFusionCalibrationOffset() error {
	err := a.persistFusionCalibrationOffset()
	ex := a.playerExtra()
	ex.fusionCalSaveErr = ""
	if err != nil {
		ex.fusionCalSaveErr = a.trPlayer("保存失败：") + err.Error()
	}
	a.syncFusionCalSignals()
	return err
}

func (a *app) persistFusionCalibrationOffset() error {
	if a.player.fusionEngine != nil {
		a.player.fusionEngine.SetOffsetMs(a.player.audioOffsetM)
		a.player.fusionEngine.SetHomePodMode(a.settings.homePodMode)
	}
	if a.store == nil {
		return errors.New(a.trPlayer("数据存储未初始化"))
	}
	ch := a.activeRouteChannel()
	key := a.activeRouteFusionCalibrationKey(ch)
	if key == "" {
		return errors.New(a.trPlayer("缺少频道信息"))
	}
	finish, err := a.beginUIStoreWrite("")
	if err != nil {
		return err
	}
	defer finish()
	// APTV Ch. 7.4 stores BOTH per-stream delays. The row is authoritative for
	// the audio offset FusionSync applies; the video delay is the channel's own
	// configured value, written so a backup round-trips the full A/V pair.
	videoDelay := 0
	if ch != nil {
		videoDelay, _ = strconv.Atoi(strings.TrimSpace(ch[model.KeyVideoDelay]))
	}
	err = a.store.SaveFusionCalibration(model.FusionCalibration{
		ChannelKey:   key,
		VideoDelayMs: videoDelay,
		AudioDelayMs: a.player.audioOffsetM,
		UpdatedAt:    time.Now(),
	})
	if err == nil {
		ex := a.playerExtra()
		epoch := a.storeEpoch.Load()
		if ex.fusionOffsetCacheStore != a.store || ex.fusionOffsetCacheEpoch != epoch || ex.fusionOffsetCache == nil {
			ex.fusionOffsetCacheStore = a.store
			ex.fusionOffsetCacheEpoch = epoch
			ex.fusionOffsetCache = make(map[string]fusionOffsetCacheEntry)
		}
		ex.fusionOffsetCache[key] = fusionOffsetCacheEntry{
			offset: clampFusionAudioOffsetMs(a.player.audioOffsetM),
			found:  true,
		}
	}
	return err
}

// beginFusionSyncHold arms the dual-ready startup gate for a split-audio fusion
// attach (APTV Ch. 7.4). Both players stay paused until stepFusionSyncStartup
// sees each report ready or the sync timeout elapses, so the audio track never
// races ahead of the first decoded video frame.
func (a *app) beginFusionSyncHold() {
	ex := a.playerExtra()
	ex.fusionSyncHoldActive = true
	ex.fusionSyncHoldSince = time.Now()
}

// fusionSyncRemaining reports the countdown the loader shows while the gate
// holds, and whether it is still holding.
func (a *app) fusionSyncRemaining() (time.Duration, bool) {
	ex := a.playerExtra()
	if !ex.fusionSyncHoldActive || ex.fusionSyncHoldSince.IsZero() {
		return 0, false
	}
	rem := fusionSyncReadyTimeout - time.Since(ex.fusionSyncHoldSince)
	if rem <= 0 {
		return 0, true
	}
	return rem, true
}

// stepFusionSyncStartup releases the dual-ready gate once video and audio both
// report ready, or after the sync timeout (degraded start). It reports whether
// the gate was released on this tick.
func (a *app) stepFusionSyncStartup(vp, audioVP *ui.VideoPlayer) bool {
	ex := a.playerExtra()
	if !ex.fusionSyncHoldActive {
		return false
	}
	if vp == nil || audioVP == nil {
		ex.fusionSyncHoldActive = false
		return false
	}
	videoReady := vp.Ready()
	audioReady := audioVP.Ready() || audioVP.Duration() > 0 || audioVP.Position() > 0
	timedOut := time.Since(ex.fusionSyncHoldSince) >= fusionSyncReadyTimeout
	if !(videoReady && audioReady) && !timedOut {
		return false
	}
	ex.fusionSyncHoldActive = false
	if a.player.playing && !vp.Ended() {
		ex.fusionAudioPausedAtVideoEOF = false
		vp.Play()
		if !audioVP.Ended() && !fusionAudioDurationElapsed(audioVP) && !ex.fusionAudioStoppedAtEOF {
			audioVP.Play()
			ex.fusionAudioStoppedAtEOF = false
		}
	}
	if timedOut && !(videoReady && audioReady) {
		a.player.statusHint = "音画同步超时，已强制起播"
	}
	return true
}

// openFusionCalibration opens the floating FusionSync calibration overlay on
// the player canvas with the current offset as its draft.
func (a *app) openFusionCalibration() {
	a.cancelSubtitlePositionAdjust()
	ex := a.playerExtra()
	if ex.fusionCalOpen {
		return
	}
	ex.fusionCalOrigMs = a.player.audioOffsetM
	ex.fusionCalSaveErr = ""
	ex.fusionCalOpen = true
	ex.adjustFocusPending = true
	ex.fusionCalDraftMs = a.player.audioOffsetM
	ex.fusionCalHoldAt = time.Time{}
	ex.fusionCalHoldLast = time.Time{}
	ex.fusionCalHoldDir = 0
	a.syncFusionCalSignals()
	a.notePlayerInteraction()
}

// fusionCalibrationStep applies one ← / → draft adjustment. Repeats of the same
// direction accelerate to 500ms steps once the key has been held past the
// acceleration threshold. Hold start and last repeat are tracked separately, so
// a continuous repeat stream shorter than fusionCalHoldGap keeps one hold alive
// even after it runs past the acceleration threshold.
func (a *app) fusionCalibrationStep(dir int, now time.Time, repeated bool) {
	ex := a.playerExtra()
	if !ex.fusionCalOpen || dir == 0 {
		return
	}
	if !repeated || ex.fusionCalHoldDir != dir || ex.fusionCalHoldLast.IsZero() || now.Sub(ex.fusionCalHoldLast) > fusionCalHoldGap {
		ex.fusionCalHoldAt = now
	}
	ex.fusionCalHoldLast = now
	ex.fusionCalHoldDir = dir
	step := fusionCalStepMs
	if now.Sub(ex.fusionCalHoldAt) >= fusionCalAccelAfter {
		step = fusionCalAccelStepMs
	}
	a.applyFusionCalibrationStep(dir*step, now)
}

func (a *app) applyFusionCalibrationStep(delta int, now time.Time) {
	ex := a.playerExtra()
	if !ex.fusionCalOpen {
		return
	}
	ex.fusionCalDraftMs = clampFusionAudioOffsetMs(ex.fusionCalDraftMs + delta)
	ex.gestureOSD.ShowAudioDelay(now, ex.fusionCalDraftMs, a.settings.language)
	if a.player.audioOffsetM != ex.fusionCalDraftMs {
		// Preview the draft now, including on engines that read it only at open.
		a.player.audioOffsetM = ex.fusionCalDraftMs
		a.applyPlayerAudioOffset(true)
	}
	a.syncFusionCalSignals()
	// The Info companion and any retained Info body print the offset.
	a.publishUI(changePlayerChrome)
}

// applyPlayerAudioOffset updates the active playback or reopens it when the
// current engine needs the delay in its open request. restartIfNeeded is only
// true when the offset actually moved, so saving an unchanged calibration
// never reloads playback even when the effective delay (offset minus HomePod
// compensation) is non-zero.
func (a *app) applyPlayerAudioOffset(restartIfNeeded bool) {
	if surf := a.activeNativeSurface(); surf != nil {
		if applied, _ := applyLiveAudioDelay(surf, a.player.audioOffsetM, a.settings.homePodMode); !applied && restartIfNeeded {
			a.restartPlayerPlayback()
		}
	} else if fusion := a.player.fusionEngine; fusion != nil {
		fusion.SetOffsetMs(a.player.audioOffsetM)
	} else if restartIfNeeded && a.player.channel != nil {
		a.restartPlayerPlayback()
	}
}

// saveFusionCalibrationOverlay commits the draft and persists the channel row.
func (a *app) saveFusionCalibrationOverlay() {
	ex := a.playerExtra()
	if !ex.fusionCalOpen {
		return
	}
	prevOffset := a.player.audioOffsetM
	a.player.audioOffsetM = clampFusionAudioOffsetMs(ex.fusionCalDraftMs)
	if err := a.saveFusionCalibrationOffset(); err != nil {
		a.publishUI(changePlayerChrome)
		return
	}
	ex.fusionCalOpen = false
	ex.fusionCalHoldAt = time.Time{}
	ex.fusionCalHoldLast = time.Time{}
	ex.fusionCalHoldDir = 0
	a.syncFusionCalSignals()
	// Restart only when the saved offset actually moved: a card opened and
	// saved unchanged must not reload playback.
	a.applyPlayerAudioOffset(a.player.audioOffsetM != prevOffset)
	a.publishUI(changePlayerChrome)
}

// cancelFusionCalibrationOverlay discards the draft and restores the persisted
// offset for the active route.
func (a *app) cancelFusionCalibrationOverlay() {
	ex := a.playerExtra()
	if !ex.fusionCalOpen {
		return
	}
	ex.fusionCalSaveErr = ""
	ex.fusionCalOpen = false
	ex.fusionCalHoldAt = time.Time{}
	ex.fusionCalHoldLast = time.Time{}
	ex.fusionCalHoldDir = 0
	prevOffset := a.player.audioOffsetM
	a.player.audioOffsetM = ex.fusionCalOrigMs
	a.applyPlayerAudioOffset(a.player.audioOffsetM != prevOffset)
	a.syncFusionCalSignals()
	a.publishUI(changePlayerChrome)
}

func (a *app) startDLNADiscoveryAsync() {
	a.cancelDLNADiscovery()
	scanID := a.player.dlnaScanReqID
	a.player.dlnaScanning = true
	a.player.dlnaScanErr = ""
	if !a.hasDispatcher() {
		a.player.dlnaScanning = false
		return
	}
	ctx, cancel := context.WithTimeout(a.baseContext(), 5*time.Second)
	a.player.dlnaScanCancel = cancel
	client := a.dlnaDirectHTTPClient()
	go func() {
		defer cancel()
		devs, err := dlna.Discover(ctx, client, 4*time.Second)
		a.dispatchUI(changePlayerChrome, func() {
			if a.player.dlnaScanReqID != scanID {
				return
			}
			a.player.dlnaScanning = false
			a.player.dlnaScanCancel = nil
			a.player.dlnaDevices = devs
			if err != nil && !errors.Is(err, context.Canceled) {
				a.player.dlnaScanErr = err.Error()
			}
		})
	}()
}

// dlnaCastRelayTarget is one channel's resolved cast preparation: the effective
// media URL plus the request headers, proxy and A/V settings the enhanced LAN
// relay must run with. The live cast and the SetNext preload both build it.
type dlnaCastRelayTarget struct {
	URL                 string
	Headers             map[string]string
	UserAgent           string
	Referer             string
	ProxyURL            string
	DisableSystemProxy  bool
	AllowLocalFile      bool
	IsFinite            bool
	FusionAudioURL      string
	FusionAudioOffsetMs int
	AudioTrackIndex     int
	ExplicitAudioTrack  bool
	Client              *http.Client
}

// dlnaCastUserAgentOverride applies the cast user-agent preference to the
// enhanced relay. channelUA is the User-Agent the channel/config itself
// requires and is never overwritten: the returned UA is only what the relay
// must send, and hasCustomCastUA reports that a factory-default override is not
// in effect. Callers snapshot all three on the UI thread before starting the
// cast worker so editing Settings can never race with a cast.
func (a *app) dlnaCastUserAgentOverride(channelUA string) (relayUA string, hasCustomCastUA bool) {
	castUA := strings.TrimSpace(a.settings.castUserAgent)
	hasCustomCastUA = castUA != "" && castUA != defaultCastUserAgent
	relayUA = channelUA
	if hasCustomCastUA {
		return a.resolveUA(castUA), true
	}
	if castUA == defaultCastUserAgent && (channelUA == "" || channelUA == defaultPlatformUserAgent()) {
		relayUA = defaultCastUserAgent
	}
	return relayUA, false
}

// dlnaCastNeedsRelay reports whether the renderer cannot fetch rawURL directly:
// a proxy, credential/custom headers, a channel-required User-Agent, local
// media, or a fused audio track all require the enhanced LAN relay.
// channelUA is the UA the channel/config itself demands; a cast User-Agent
// preference is deliberately NOT consulted here (and never read from live
// settings), so a custom cast UA alone cannot turn a plain HTTP direct cast
// into "needs relay" (APTV Ch. 9), while a genuine channel UA always does.
func (a *app) dlnaCastNeedsRelay(rawURL string, hdrs map[string]string, ref, channelUA, proxyURL string, disableSysProxy, allowLocal bool, fusionAudioURL string, client *http.Client) bool {
	return a.dlnaCastNeedsRelayCheck(rawURL, hdrs, ref, channelUA, proxyURL, disableSysProxy, allowLocal, fusionAudioURL, client, true)
}

// dlnaCastNeedsRelayCheck is dlnaCastNeedsRelay with the system proxy/PAC
// evaluation switchable. Resolving a PAC script is a synchronous, potentially
// slow lookup: UI-thread preload resolution asks for the requirement without
// it and the cast worker re-checks with it. Environment-configured proxies
// (HTTP_PROXY/HTTPS_PROXY/ALL_PROXY) are still detected synchronously, since
// those are plain variable reads and a proxied channel must be refused before
// the cast enters "preparing".
func (a *app) dlnaCastNeedsRelayCheck(rawURL string, hdrs map[string]string, ref, channelUA, proxyURL string, disableSysProxy, allowLocal bool, fusionAudioURL string, client *http.Client, checkSystemProxy bool) bool {
	if clientHasBrowserHandoffCookies(client) {
		return true
	}
	effSysProxy := ""
	if proxyURL == "" && !disableSysProxy {
		if checkSystemProxy {
			effSysProxy = source.EffectiveSystemProxyForURL(rawURL)
		} else {
			effSysProxy = staticSystemProxyForURL(rawURL)
		}
	}
	// Non-HTTP(S) transports (RTSP, RTMP, UDP, FTP, etc.) cannot be fetched
	// directly by DLNA TV renderers and always require the LAN relay.
	lowURL := strings.ToLower(strings.TrimSpace(rawURL))
	nonHTTP := lowURL != "" && !strings.HasPrefix(lowURL, "http://") && !strings.HasPrefix(lowURL, "https://")
	hasCustomHeaders := len(hdrs) > 0 || strings.TrimSpace(ref) != "" ||
		(channelUA != "" && channelUA != defaultPlatformUserAgent())
	return fusionAudioURL != "" || nonHTTP || proxyURL != "" || effSysProxy != "" || hasCustomHeaders || allowLocal
}

// staticSystemProxyForURL resolves only environment-configured system proxies
// for rawURL, honoring NO_PROXY, without ever running the native OS/PAC
// resolver: the dynamic resolver takes its environment branch whenever any
// standard proxy variable is set. The cast worker still re-runs the full
// policy off the UI thread, PAC included.
func staticSystemProxyForURL(rawURL string) string {
	if !source.HasSystemProxyEnv() {
		return ""
	}
	proxy, err := source.EffectiveSystemProxyForURLWithError(rawURL)
	if err != nil {
		return ""
	}
	return proxy
}

// dlnaCastRelayRequired decides whether the enhanced relay is mandatory. Any
// channel requirement keeps it mandatory, and an enhanced cast with its own
// custom User-Agent must not silently fall back to a direct renderer fetch
// that would drop that UA.
func dlnaCastRelayRequired(channelRequiresRelay, enhanced, hasCustomCastUA bool) bool {
	return channelRequiresRelay || (enhanced && hasCustomCastUA)
}

// dlnaCastAudioTarget resolves the audio ordinal an enhanced cast must ask
// FFmpeg for, plus whether it is an explicit in-session FFmpeg selection.
// A track picked on a native surface indexes that engine's track list, not the
// relay's input: relayAudioTargetOrdinal downgrades it to a restored target
// (explicit=false). Forwarding the raw native ordinal as ExplicitAudioTrack
// would map `-map 0:a:<idx>?` onto a missing track and silently mute the cast,
// so such a pick falls back to the cast's default audio. A fusion cast always
// carries its video leg's ordinal without an explicit override because the
// companion leg owns the audio.
func (a *app) dlnaCastAudioTarget(fusionAudio bool) (idx int, explicit bool) {
	if fusionAudio {
		return a.player.audioTrackIdx, false
	}
	if !a.player.audioTrackExplicit || a.player.audioTrackIdx < 0 {
		return 0, false
	}
	if target, explicit, _ := a.relayAudioTargetOrdinal(); explicit && target >= 0 {
		return target, true
	}
	return 0, false
}

// dlnaRelayStreamOptions converts a resolved cast target into the relay's
// StreamOptions with the app's cast-specific streaming settings.
func (a *app) dlnaRelayStreamOptions(t dlnaCastRelayTarget) player.StreamOptions {
	t.ProxyURL, t.DisableSystemProxy = browserHandoffRelayProxyOptions(t.Client, t.ProxyURL, t.DisableSystemProxy)
	return player.StreamOptions{
		URL:                 t.URL,
		Headers:             t.Headers,
		UserAgent:           t.UserAgent,
		Referer:             t.Referer,
		ProxyURL:            t.ProxyURL,
		DisableSystemProxy:  t.DisableSystemProxy,
		AllowLocalFile:      t.AllowLocalFile,
		RTSPRedirect:        a.settings.rtspRedirect,
		RTSPOverTCP:         a.settings.rtspOverTCP,
		FusionAudioURL:      t.FusionAudioURL,
		FusionAudioOffsetMs: t.FusionAudioOffsetMs,
		AudioTrackIndex:     t.AudioTrackIndex,
		ExplicitAudioTrack:  t.ExplicitAudioTrack,
		IsFinite:            t.IsFinite,
		ForceTransmux:       true,
		BindLAN:             true,
		SecondOpen:          a.settings.secondOpen,
		MiniBufferTimeSec:   max(1, int(a.settings.miniBufferTime)),
		OptimizeMulticast:   a.settings.optimizeMulticast,
		Timeout:             12 * time.Second,
		HTTPClient:          t.Client,
	}
}

// dlnaRelayFunc starts the enhanced LAN relay for one cast target. The full
// channel cast and the SetNext preload share it, so proxy, header and A/V
// options never diverge between casting and preloading.
func dlnaRelayFunc(lanSrv *player.RelayServer, opts player.StreamOptions, requireRelay bool, lang i18n.Lang) dlna.RelayFunc {
	return func(rCtx context.Context, targetURL string, _ map[string]string) (string, func(), error) {
		if lanSrv == nil {
			if requireRelay {
				return "", nil, dlna.ErrRelayRequired
			}
			return "", nil, errors.New(i18n.TForLang(lang, "增强投屏中继未启动"))
		}
		opts.URL = targetURL
		sess, err := lanSrv.StartSession(rCtx, opts)
		if err != nil {
			if requireRelay {
				return "", nil, fmt.Errorf("%w: %v", dlna.ErrRelayRequired, err)
			}
			return "", nil, err
		}
		return sess.LocalURL, sess.Stop, nil
	}
}

// localPathToCastFileURL encodes a verified local filesystem path as a file://
// URL for dlna.ResolveCastURL without lexically collapsing ".." segments or
// trimming significant trailing filename spaces. Relative paths are resolved
// against the current working directory directly; failure to resolve fails closed.
func localPathToCastFileURL(localPath string) (string, error) {
	return localPathToCastFileURLWithEnv(localPath, runtime.GOOS, os.Getwd, os.Getenv)
}

func localPathToCastFileURLWithWD(localPath, goos string, getwd func() (string, error)) (string, error) {
	return localPathToCastFileURLWithEnv(localPath, goos, getwd, nil)
}

func isWindowsDriveAbs(p string) bool {
	return isWindowsDrivePath(p) && len(p) >= 3 && (p[2] == '\\' || p[2] == '/')
}

func isWindowsUNCPrefix(p string) bool {
	return len(p) >= 2 && (p[0] == '\\' || p[0] == '/') && (p[1] == '\\' || p[1] == '/')
}

func windowsUNCVolume(p string) (string, bool) {
	if !isWindowsUNCPrefix(p) {
		return "", false
	}
	slashed := strings.ReplaceAll(p, `\`, "/")
	if strings.HasPrefix(slashed, "///") {
		return "", false
	}
	host, afterHost, hasSlash := strings.Cut(slashed[2:], "/")
	if !hasSlash || host == "" {
		return "", false
	}
	share, _, _ := strings.Cut(afterHost, "/")
	if share == "" {
		return "", false
	}
	return `\\` + host + `\` + share, true
}

func encodeWindowsAbsPathToFileURL(p string) (string, error) {
	if isWindowsUNCPrefix(p) {
		slashed := strings.ReplaceAll(p, `\`, "/")
		if strings.HasPrefix(slashed, "///") {
			return "", errors.New("无效的本地网络共享路径")
		}
		host, pathPart, hasSlash := strings.Cut(slashed[2:], "/")
		if !hasSlash || host == "" || pathPart == "" {
			return "", errors.New("无效的本地网络共享路径")
		}
		return (&url.URL{Scheme: "file", Host: host, Path: "/" + pathPart}).String(), nil
	}
	if isWindowsDriveAbs(p) {
		slashed := strings.ReplaceAll(p, `\`, "/")
		return (&url.URL{Scheme: "file", Path: "/" + slashed}).String(), nil
	}
	return "", errors.New("无法解析为有效的本地绝对路径")
}

func localPathToCastFileURLWithEnv(localPath, goos string, getwd func() (string, error), getenv func(string) string) (string, error) {
	p := localPath
	if goos == "windows" {
		p = stripWindowsExtendedPrefix(p)
	}
	if p == "" {
		return "", errors.New("本地文件路径为空")
	}
	if goos == "windows" {
		if isWindowsUNCPrefix(p) || isWindowsDriveAbs(p) {
			return encodeWindowsAbsPathToFileURL(p)
		}
		var wd string
		if getwd != nil {
			if rawWD, err := getwd(); err == nil && rawWD != "" {
				wd = stripWindowsExtendedPrefix(rawWD)
			}
		}
		// 1. Rooted path (\clip.mp4 or /clip.mp4): anchor on cwd's drive or UNC share.
		if strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/") {
			if isWindowsDrivePath(wd) {
				return encodeWindowsAbsPathToFileURL(wd[:2] + p)
			}
			if uncVol, ok := windowsUNCVolume(wd); ok {
				return encodeWindowsAbsPathToFileURL(uncVol + p)
			}
			return "", errors.New("无法确定根路径所属驱动器或共享目录")
		}
		// 2. Drive-relative path (C:clip.mp4): resolve against same-drive cwd or =X: env var.
		if isWindowsDrivePath(p) {
			drive := p[:2]
			rel := p[2:]
			driveDir := ""
			if isWindowsDriveAbs(wd) && strings.EqualFold(wd[:2], drive) {
				driveDir = wd
			} else if getenv != nil {
				if envDir := stripWindowsExtendedPrefix(getenv("=" + strings.ToUpper(drive))); isWindowsDriveAbs(envDir) && strings.EqualFold(envDir[:2], drive) {
					driveDir = envDir
				}
			}
			if driveDir == "" {
				return "", errors.New("无法解析驱动器相对路径的工作目录")
			}
			if rel == "" {
				return encodeWindowsAbsPathToFileURL(driveDir)
			}
			sep := `\`
			if strings.HasSuffix(driveDir, `\`) || strings.HasSuffix(driveDir, "/") {
				sep = ""
			}
			return encodeWindowsAbsPathToFileURL(driveDir + sep + rel)
		}
		// 3. Plain relative path (media\clip.mp4): anchor on absolute drive or UNC cwd.
		if wd == "" {
			return "", errors.New("无法解析本地文件工作目录")
		}
		if _, isUNC := windowsUNCVolume(wd); !isWindowsDriveAbs(wd) && !isUNC {
			return "", errors.New("无法解析本地文件工作目录")
		}
		sep := `\`
		if strings.HasSuffix(wd, `\`) || strings.HasSuffix(wd, "/") {
			sep = ""
		}
		return encodeWindowsAbsPathToFileURL(wd + sep + p)
	}
	if !strings.HasPrefix(p, "/") {
		if getwd == nil {
			return "", errors.New("无法解析本地文件工作目录")
		}
		wd, err := getwd()
		if err != nil || wd == "" || !strings.HasPrefix(wd, "/") {
			return "", fmt.Errorf("无法解析本地文件工作目录: %w", err)
		}
		if strings.HasSuffix(wd, "/") {
			p = wd + p
		} else {
			p = wd + "/" + p
		}
	}
	return (&url.URL{Scheme: "file", Path: p}).String(), nil
}

func (a *app) castToDLNADeviceAsync(dev dlna.Device) {
	ctrl := a.dlnaCtrl
	if ctrl == nil || !a.hasDispatcher() {
		return
	}
	activeRawURL := normalizePlaybackRawURL(a.activePlayerURL())
	rawURL := activeRawURL
	if a.player.lookback != nil && strings.TrimSpace(a.player.lookback.CatchupURL) != "" {
		rawURL = normalizePlaybackRawURL(a.player.lookback.CatchupURL)
	}
	activeCh := a.activeRouteChannel()
	fusionAudioURL := ""
	if a.player.lookback == nil {
		if fusionVideoURL, audioURL, ok := fusionCastStreamURLs(activeCh); ok {
			if fusionVideoURL != "" {
				rawURL = fusionVideoURL
			}
			fusionAudioURL = audioURL
		}
	}
	fusionAudioOffsetMs := a.player.audioOffsetM
	audioTrack, explicitAudio := a.dlnaCastAudioTarget(fusionAudioURL != "")
	title := a.player.channel.Name()
	cfg := a.findConfigByID(a.player.configID)
	stalkerCmd := ""
	if a.player.lookback == nil {
		stalkerCmd, _, _, _, _ = a.stalkerParamsForChannel(cfg, activeCh)
	}
	// Re-verify local file ownership against live store state before starting a
	// new DLNA relay so deleting or editing an owning local config immediately
	// revokes casting authorization for an already-open favorite or channel.
	trustedRoute := a.player.trustedLocalFile && a.player.activeRoute == 0
	isLocal := false
	refuseLocalCast := func() {
		a.player.isLocalFile = false
		a.player.localPath = ""
		a.player.dlnaStatus.Error = a.trPlayer(remoteLocalPlaybackError)
		a.setNotice(a.player.dlnaStatus.Error, true)
	}
	if rawURL != "" && stalkerCmd == "" && !isBuiltInNetworkStreamURL(rawURL) {
		trustedTarget := trustedRoute && rawURL == activeRawURL
		if !a.allowsLocalFileOrigin(a.player.configID, cfg, activeCh, rawURL, a.player.lookback != nil, stalkerCmd, localFileLaunchBuiltIn, trustedTarget) ||
			!builtInLocalPlaybackTargetAllowed(rawURL, runtime.GOOS) {
			refuseLocalCast()
			return
		}
		localPath := rawURL
		if path, ok := fileURLToLocalPath(rawURL); ok {
			localPath = path
		}
		if !builtInLocalPlaybackTargetAllowed(localPath, runtime.GOOS) {
			refuseLocalCast()
			return
		}
		localPath = normalizeWindowsLongLocalPath(localPath, runtime.GOOS)
		// Preserve the file:// URL scheme for dlna.ResolveCastURL while
		// encoding exact filename characters (trailing spaces, literal '%').
		castFileURL, castURLErr := localPathToCastFileURL(localPath)
		if castURLErr != nil {
			refuseLocalCast()
			return
		}
		rawURL = castFileURL
		isLocal = true
	}
	if fusionAudioURL != "" && !isBuiltInNetworkStreamURL(fusionAudioURL) {
		trustedAudio := trustedRoute && fusionAudioURL == activeRawURL
		if !a.allowsLocalFileOrigin(a.player.configID, cfg, activeCh, fusionAudioURL, a.player.lookback != nil, stalkerCmd, localFileLaunchBuiltIn, trustedAudio) ||
			!builtInLocalPlaybackTargetAllowed(fusionAudioURL, runtime.GOOS) {
			refuseLocalCast()
			return
		}
		if path, ok := fileURLToLocalPath(fusionAudioURL); ok {
			fusionAudioURL = path
		}
		if !builtInLocalPlaybackTargetAllowed(fusionAudioURL, runtime.GOOS) {
			refuseLocalCast()
			return
		}
		fusionAudioURL = normalizeWindowsLongLocalPath(fusionAudioURL, runtime.GOOS)
		isLocal = true
	}
	castHeaderTarget := activeCh.URL()
	if strings.TrimSpace(activeCh[model.KeyStalkerCmd]) == "" && strings.TrimSpace(rawURL) != "" {
		castHeaderTarget = rawURL
	}
	channelUA, ref, hdrs := a.resolveChannelHeadersForTarget(cfg, activeCh, castHeaderTarget)
	// Snapshot both UAs on the UI thread: channelUA states what the stream
	// itself requires and relayUA (plus the custom-override flag) is what the
	// enhanced relay sends. The cast worker must never read Settings later.
	relayUA, hasCustomCastUA := a.dlnaCastUserAgentOverride(channelUA)
	proxyURL, proxyErr := a.resolveProxyURLForChannel(cfg, activeCh)
	if proxyErr != nil {
		a.player.dlnaStatus.Error = a.trPlayer("代理配置无效：") + proxyErr.Error()
		a.setNotice(a.player.dlnaStatus.Error, true)
		return
	}
	client, clientErr := a.httpClientForChannel(cfg, activeCh)
	if clientErr != nil {
		a.player.dlnaStatus.Error = a.trPlayer("代理配置无效：") + clientErr.Error()
		a.setNotice(a.player.dlnaStatus.Error, true)
		return
	}
	client = a.browserHandoffCookieTransportForClient(client, activeCh)
	enhanced := a.player.dlnaEnhanced
	isFinite := isLocal || a.player.lookback.IsFinite(time.Now()) ||
		(a.player.lookback == nil && a.isCurrentMediaFinite(0))
	castDur := time.Duration(0)
	if isFinite {
		castDur = a.effectivePlayerDuration()
	}
	lanSrv := a.lanRelaySrv
	disableSysProxy := a.disableSystemProxyForChannel(cfg, activeCh)

	rawURL, castRef, castHdrs, stalker := a.dlnaCastHeaderScoping(cfg, activeCh, rawURL, ref, hdrs, isLocal)
	stalkerCmd, stalkerPortal, stalkerMAC := stalker.cmd, stalker.portal, stalker.mac
	stalkerEndpoint, stalkerToken := stalker.endpoint, stalker.token
	stalkerMediaType, stalkerSeries := stalker.mediaType, stalker.series
	needStalkerResolve := stalker.needResolve

	relayRequiredNotice := "当前频道需要经代理访问或发送自定义请求头，请开启「增强投屏」后再投屏"
	if fusionAudioURL != "" {
		relayRequiredNotice = "融合频道包含独立音视频流，请开启「增强投屏」后再投屏"
	}
	requiresRelay := func(effURL string, effHdrs map[string]string, effRef string) bool {
		return a.dlnaCastNeedsRelay(effURL, effHdrs, effRef, channelUA, proxyURL, disableSysProxy, isLocal, fusionAudioURL, client)
	}
	// Reject the clearly-undirect-castable cases before disturbing the renderer,
	// but without the system proxy/PAC lookup: resolving a PAC script is a
	// synchronous evaluation that must never run on the UI thread. The cast
	// worker below repeats the full check (PAC included) off-thread on the final
	// URL, so a proxy-only channel is still refused before anything is cast.
	if !enhanced && (fusionAudioURL != "" || !needStalkerResolve) &&
		a.dlnaCastNeedsRelayCheck(rawURL, castHdrs, castRef, channelUA, proxyURL, disableSysProxy, isLocal, fusionAudioURL, client, false) {
		closeBrowserHandoffIdleConnections(client)
		a.player.dlnaStatus.Error = relayRequiredNotice
		a.setNotice(a.trPlayer(relayRequiredNotice), true)
		return
	}
	// Build the relay's StreamOptions from UI-thread settings now, so the cast
	// worker only patches the URL/headers a Stalker resolution changes instead
	// of reading Settings concurrently with the user editing them.
	relayOptions := a.dlnaRelayStreamOptions(dlnaCastRelayTarget{
		URL:                 rawURL,
		Headers:             castHdrs,
		UserAgent:           relayUA,
		Referer:             castRef,
		ProxyURL:            proxyURL,
		DisableSystemProxy:  disableSysProxy,
		AllowLocalFile:      isLocal,
		IsFinite:            isFinite,
		FusionAudioURL:      fusionAudioURL,
		FusionAudioOffsetMs: fusionAudioOffsetMs,
		AudioTrackIndex:     audioTrack,
		ExplicitAudioTrack:  explicitAudio,
		Client:              client,
	})

	a.cancelDLNACommands()
	if a.player.dlnaCastCancel != nil {
		a.player.dlnaCastCancel()
		a.player.dlnaCastCancel = nil
	}
	castReqID := a.dlnaCastGen.Add(1)
	a.player.dlnaCastReqID = castReqID
	a.player.dlnaActiveCtrlID = 0
	castCtx, castCancel := context.WithTimeout(a.baseContext(), 20*time.Second)
	a.player.dlnaCastCancel = castCancel
	a.player.dlnaStatus = dlna.CastStatus{
		State:      dlna.CastPreparing,
		DeviceID:   dev.ID,
		DeviceName: dev.FriendlyName,
		Enhanced:   enhanced,
	}
	// A replacement cast's timeline is staged under its request ID and only
	// committed when the controller actually activates that cast. Until then
	// the still-playing previous cast keeps owning the DLNA seek metadata, so
	// cancelling or failing the replacement leaves its duration/position/
	// seekability intact. Staging every request separately also keeps a newer
	// request from discarding a timeline whose cast is already active.
	a.ensureDLNAPositionHook(ctrl)
	if a.dlnaCastSeek.pending == nil {
		a.dlnaCastSeek.pending = make(map[uint64]dlnaCastSeekMeta)
	}
	meta := dlnaCastSeekMeta{finite: isFinite, duration: castDur, sourceURL: rawURL}
	a.dlnaCastSeek.pending[castReqID] = meta
	if enhanced {
		a.acquireCastSleepLock(castReqID)
	}

	beforeCast := a.testBeforeDLNACast
	testRelayFactory := a.testDLNARelayFunc
	stalkerErrPrefix := a.trPlayer("Stalker 解析投屏地址失败：")
	lang := i18n.ResolveLanguage(a.settings.language)
	go func() {
		defer castCancel()
		defer closeBrowserHandoffIdleConnections(client)
		abortCast := func() bool {
			if a.dlnaCastGen.Load() != castReqID {
				a.dispatchUI(changePlayerChrome, func() { a.discardDLNACastPendingSeekMetadata(castReqID) })
				return true
			}
			err := castCtx.Err()
			if err == nil {
				return false
			}
			a.dispatchUI(changePlayerChrome, func() {
				a.discardDLNACastPendingSeekMetadata(castReqID)
				if a.dlnaCastGen.Load() != castReqID || a.player.dlnaCastReqID != castReqID {
					return
				}
				a.restoreDLNACastStatusAfterPreparation(ctrl, "")
				if errors.Is(err, context.DeadlineExceeded) {
					a.setNotice(a.trPlayer("连接超时"), true)
				}
			})
			return true
		}
		if beforeCast != nil {
			beforeCast(castReqID)
		}
		if abortCast() {
			return
		}
		effURL := rawURL
		effHdrs := castHdrs
		effRef := castRef
		if needStalkerResolve {
			sc := &source.StalkerClient{
				PortalURL: stalkerPortal,
				MAC:       stalkerMAC,
				Headers:   hdrs,
				Client:    client,
			}
			if stalkerEndpoint != "" && stalkerToken != "" {
				sc.SeedSession(stalkerEndpoint, stalkerToken)
			}
			resolvedURL, cErr := sc.CreateLinkForMedia(castCtx, stalkerCmd, stalkerMediaType, stalkerSeries)
			if abortCast() {
				return
			}
			if cErr != nil {
				message := stalkerErrPrefix + cErr.Error()
				a.dispatchUI(changePlayerChrome, func() {
					a.discardDLNACastPendingSeekMetadata(castReqID)
					if a.dlnaCastGen.Load() != castReqID || a.player.dlnaCastReqID != castReqID {
						return
					}
					a.restoreDLNACastStatusAfterPreparation(ctrl, message)
					a.setNotice(message, true)
				})
				return
			}
			effURL = resolvedURL
			portalOrigin := source.CanonicalOrigin(stalkerPortal)
			if portalOrigin == "" || source.CanonicalOrigin(effURL) != portalOrigin {
				effHdrs = source.StripCredentialHeaders(hdrs)
				effRef = ""
			}
		}
		requireRelay := (enhanced && relayOptions.ExplicitAudioTrack) ||
			dlnaCastRelayRequired(requiresRelay(effURL, effHdrs, effRef), enhanced, hasCustomCastUA)
		if !enhanced && requireRelay {
			if abortCast() {
				return
			}
			a.dispatchUI(changePlayerChrome, func() {
				a.discardDLNACastPendingSeekMetadata(castReqID)
				if a.dlnaCastGen.Load() != castReqID || a.player.dlnaCastReqID != castReqID {
					return
				}
				a.restoreDLNACastStatusAfterPreparation(ctrl, relayRequiredNotice)
				a.setNotice(a.trPlayer(relayRequiredNotice), true)
			})
			return
		}
		castRelayOptions := relayOptions
		castRelayOptions.URL = effURL
		castRelayOptions.Headers = effHdrs
		castRelayOptions.Referer = effRef
		relayFn := dlnaRelayFunc(lanSrv, castRelayOptions, requireRelay, lang)
		if testRelayFactory != nil {
			relayFn = testRelayFactory(castRelayOptions, requireRelay)
		}
		if abortCast() {
			return
		}
		err := ctrl.Cast(castCtx, dev, title, effURL, effHdrs, enhanced, relayFn)
		if err != nil && abortCast() {
			return
		}
		st := ctrl.Status()
		activeCtrlID := ctrl.ActiveCastID()
		a.dispatchUI(changePlayerChrome, func() {
			liveSt := ctrl.Status()
			if err == nil && liveSt.State == dlna.CastIdle {
				st = liveSt
				activeCtrlID = 0
			}
			// The controller confirms this request's cast as active when it is
			// still casting and the stable cast ID it activated is still the
			// active one. Commit the staged timeline even when a newer request
			// has been started or canceled in the meantime: the renderer is
			// still playing this cast, so its duration/position/seekability
			// must not be lost.
			confirmed := err == nil && activeCtrlID != 0 && ctrl.ActiveCastID() == activeCtrlID
			if confirmed {
				a.commitDLNACastPendingSeekMetadata(castReqID, activeCtrlID, st.StreamURL)
			} else {
				a.discardDLNACastPendingSeekMetadata(castReqID)
			}
			if a.dlnaCastGen.Load() != castReqID || a.player.dlnaCastReqID != castReqID {
				// A newer request owns the UI state now, but a confirmed cast
				// above still owns the DLNA seek timeline.
				if confirmed {
					if pos, ok := ctrl.LastPosition(activeCtrlID); ok {
						a.applyDLNAPositionUpdate(ctrl, activeCtrlID, pos)
					}
				}
				return
			}
			a.player.dlnaCastCancel = nil
			a.player.dlnaStatus = st
			if confirmed {
				a.player.dlnaActiveCtrlID = activeCtrlID
				a.player.dlnaMuted = false
				a.player.dlnaMuteConfirmed = false
				if pos, ok := ctrl.LastPosition(activeCtrlID); ok {
					a.applyDLNAPositionUpdate(ctrl, activeCtrlID, pos)
				}
			} else if st.State == dlna.CastCasting && activeCtrlID != 0 {
				// New cast failed while an older cast remained active on the controller.
				a.player.dlnaActiveCtrlID = activeCtrlID
			} else {
				a.player.dlnaActiveCtrlID = 0
			}
			// Release sleep inhibition whenever no enhanced relay remains active (including
			// replacing an older enhanced cast with a direct cast or a failed cast with no active enhanced relay).
			if !st.Enhanced || st.State != dlna.CastCasting {
				a.releaseCastSleepLock()
			}
			if st.State == dlna.CastIdle {
				a.clearDLNACastSeekMetadata()
			}
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					a.setNotice(i18n.T(a.settings.language, "投屏失败，请查看诊断详情"), true)
				}
			} else if st.State == dlna.CastCasting {
				castPrefix := i18n.T(a.settings.language, "已投屏至「")
				a.setNotice(castPrefix+dev.FriendlyName+playerClosingQuote(castPrefix), false)
			} else {
				a.setNotice(i18n.T(a.settings.language, "投屏设备已结束播放"), false)
			}
		})
	}()
}

// restoreDLNACastStatusAfterPreparation reconciles a failed preparation with
// the controller, including an external stop that arrived during preparation.
func (a *app) restoreDLNACastStatusAfterPreparation(ctrl *dlna.Controller, message string) {
	a.player.dlnaCastCancel = nil
	st := ctrl.Status()
	if message != "" {
		st.Error = message
	}
	a.player.dlnaStatus = st
	a.player.dlnaActiveCtrlID = ctrl.ActiveCastID()
	if st.State != dlna.CastCasting || !st.Enhanced {
		a.releaseCastSleepLock()
	}
	if st.State == dlna.CastIdle {
		a.clearDLNACastSeekMetadata()
	}
}

func (a *app) stopDLNACastAsync() {
	if a.player.dlnaStatus.State == dlna.CastStopping || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	a.cancelDLNACommands()
	if a.player.dlnaCastCancel != nil {
		a.player.dlnaCastCancel()
		a.player.dlnaCastCancel = nil
	}
	stopReqID := a.dlnaCastGen.Add(1)
	a.player.dlnaCastReqID = stopReqID
	a.player.dlnaActiveCtrlID = 0
	stopCtx, stopCancel := context.WithTimeout(a.baseContext(), 6*time.Second)
	a.player.dlnaCastCancel = stopCancel
	a.player.dlnaStatus.State = dlna.CastStopping
	a.player.dlnaStatus.Error = ""
	// The cast may already be active in the controller with its UI completion
	// queued. Keep its timeline until Stop confirms that it detached the cast.
	beforeStop := a.testBeforeDLNAStop
	go func() {
		defer stopCancel()
		if beforeStop != nil {
			beforeStop(stopReqID)
		}
		if a.dlnaCastGen.Load() != stopReqID {
			return
		}
		err := a.dlnaCtrl.Stop(stopCtx)
		next := a.dlnaCtrl.Status()
		activeCtrlID := a.dlnaCtrl.ActiveCastID()
		a.dispatchUI(changePlayerChrome, func() {
			if a.dlnaCastGen.Load() != stopReqID || a.player.dlnaCastReqID != stopReqID {
				return
			}
			a.player.dlnaCastCancel = nil
			a.player.dlnaStatus = next
			if next.State == dlna.CastCasting && activeCtrlID != 0 {
				a.player.dlnaActiveCtrlID = activeCtrlID
			} else {
				a.player.dlnaActiveCtrlID = 0
			}
			if next.State == dlna.CastIdle {
				a.clearDLNACastSeekMetadata()
			}
			// Keep the sleep/power assertion when Stop was canceled or timed out
			// before detaching and the controller restored an active enhanced cast;
			// otherwise release it so an idle or unreachable renderer never leaks.
			if next.State == dlna.CastCasting && activeCtrlID != 0 && next.Enhanced {
				a.acquireCastSleepLock(stopReqID)
			} else {
				a.releaseCastSleepLock()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				a.setNotice(err.Error(), true)
			}
		})
	}()
}

func (a *app) clearDLNACastSeekMetadata() {
	nextRev := a.dlnaCastSeek.trackRev + 1
	nextGen := a.dlnaCastSeek.trackGen + 1
	a.dlnaCastSeek = dlnaCastSeekState{trackRev: nextRev, trackGen: nextGen}
	a.player.dlnaSeekPos = 0
	a.player.dlnaSeekHasPending = false
}

// commitDLNACastPendingSeekMetadata publishes the staged timeline of the cast
// the controller has confirmed active. The staged entry is keyed by its request
// ID, so it survives newer requests being started or canceled in the meantime.
func (a *app) commitDLNACastPendingSeekMetadata(reqID, ctrlID uint64, streamURI ...string) {
	meta, ok := a.dlnaCastSeek.pending[reqID]
	if !ok {
		return
	}
	delete(a.dlnaCastSeek.pending, reqID)
	// A newer cast that already committed supersedes every older staged
	// request: their Cast calls can no longer be the controller's active cast.
	for id := range a.dlnaCastSeek.pending {
		if id < reqID {
			delete(a.dlnaCastSeek.pending, id)
		}
	}
	a.dlnaCastSeek.finite = meta.finite
	a.dlnaCastSeek.duration = meta.duration
	a.dlnaCastSeek.session = reqID
	a.dlnaCastSeek.ctrlID = ctrlID
	a.dlnaCastSeek.sourceURL = meta.sourceURL
	a.dlnaCastSeek.trackURI = ""
	if len(streamURI) > 0 {
		a.dlnaCastSeek.trackURI = strings.TrimSpace(streamURI[0])
	}
	a.dlnaCastSeek.trackAdvanced = false
	a.dlnaCastSeek.trackRev++
	a.dlnaCastSeek.trackGen++
	a.dlnaCastSeek.minPosEpoch = 0
	a.dlnaCastSeek.rendererPos = 0
	a.dlnaCastSeek.dragging = false
	a.dlnaCastSeek.dragChanged = false
	a.dlnaCastSeek.queued = nil
	a.player.dlnaSeekHasPending = false
	// AVTransport startup begins at 00:00:00 with no initial Seek; reflect the
	// renderer's actual start position instead of copying the local playhead.
	a.player.dlnaSeekPos = 0
}

// ensureDLNAPositionHook registers the controller's GetPositionInfo callback
// so the cast slider and seek window track the renderer's actual playback
// position and preloaded track transitions.
func (a *app) ensureDLNAPositionHook(ctrl *dlna.Controller) {
	if a == nil || ctrl == nil {
		return
	}
	ctrl.SetOnPositionUpdate(func(castID uint64, pos dlna.PositionInfo) {
		a.dispatchUI(changePlayerChrome|changePlayerTransport, func() {
			a.applyDLNAPositionUpdate(ctrl, castID, pos)
		})
	})
}

// recordDLNAQueuedTrack stores optional metadata for a preloaded SetNext URI
// under the active cast session.
func (a *app) recordDLNAQueuedTrack(ctrlID uint64, rendererURI string, finite bool, dur time.Duration) {
	key := dlna.NormalizeMediaURI(rendererURI)
	if a == nil || ctrlID == 0 || key == "" || a.dlnaCastSeek.session == 0 || a.dlnaCastSeek.ctrlID != ctrlID {
		return
	}
	if a.dlnaCastSeek.queued == nil {
		a.dlnaCastSeek.queued = make(map[string]dlnaCastQueuedTrack)
	}
	if len(a.dlnaCastSeek.queued) >= 8 {
		clear(a.dlnaCastSeek.queued)
	}
	a.dlnaCastSeek.queued[key] = dlnaCastQueuedTrack{finite: finite, duration: dur}
}

// applyDLNAPositionUpdate reconciles a polled renderer PositionInfo against
// the active cast session. When TrackURI advances to a preloaded or different
// track, the previous track's duration and local source fallback are dropped so
// seeking either uses the new track's duration or stays disabled until known.
func (a *app) applyDLNAPositionUpdate(ctrl *dlna.Controller, castID uint64, pos dlna.PositionInfo) {
	if a == nil || a.isShuttingDown() || a.dlnaCtrl != ctrl || castID == 0 {
		return
	}
	if a.player.dlnaStatus.State != dlna.CastCasting {
		return
	}
	if a.dlnaCastSeek.session == 0 || a.dlnaCastSeek.ctrlID != castID {
		return
	}
	// Ignore polls captured before a completed seek so an older pre-seek poll
	// dispatched after Seek finished cannot snap the slider backwards.
	if pos.Epoch > 0 && a.dlnaCastSeek.minPosEpoch > 0 && pos.Epoch < a.dlnaCastSeek.minPosEpoch {
		return
	}
	trackURI := strings.TrimSpace(pos.TrackURI)
	if strings.EqualFold(trackURI, "NOT_IMPLEMENTED") {
		trackURI = ""
	}
	curURI := strings.TrimSpace(a.dlnaCastSeek.trackURI)
	if trackURI != "" {
		if curURI == "" && ctrl != nil {
			curURI = strings.TrimSpace(ctrl.Status().StreamURL)
			a.dlnaCastSeek.trackURI = curURI
		}
		if curURI != "" && !dlna.SameMediaURI(trackURI, curURI) {
			a.dlnaCastSeek.trackURI = trackURI
			a.dlnaCastSeek.sourceURL = ""
			a.dlnaCastSeek.trackAdvanced = true
			a.dlnaCastSeek.trackRev++
			a.dlnaCastSeek.trackGen++
			a.dlnaCastSeek.minPosEpoch = 0
			a.dlnaCastSeek.duration = 0
			a.dlnaCastSeek.finite = false
			a.dlnaCastSeek.rendererPos = 0
			a.dlnaCastSeek.dragging = false
			a.dlnaCastSeek.dragChanged = false
			a.player.dlnaSeekHasPending = false
			a.player.dlnaSeekPos = 0
			normTrack := dlna.NormalizeMediaURI(trackURI)
			if q, ok := a.dlnaCastSeek.queued[normTrack]; ok {
				delete(a.dlnaCastSeek.queued, normTrack)
				if q.finite && q.duration > 0 {
					a.dlnaCastSeek.finite = true
					a.dlnaCastSeek.duration = q.duration
				}
			}
			if pos.TrackDuration > 0 {
				a.dlnaCastSeek.finite = true
				a.dlnaCastSeek.duration = pos.TrackDuration
			}
		} else if a.dlnaCastSeek.trackAdvanced {
			if pos.TrackDuration > 0 {
				a.dlnaCastSeek.finite = true
				a.dlnaCastSeek.duration = pos.TrackDuration
			}
		} else if a.dlnaCastSeek.finite && pos.TrackDuration > 0 {
			a.dlnaCastSeek.duration = pos.TrackDuration
		}
	} else if a.dlnaCastSeek.trackAdvanced && pos.TrackDuration > 0 {
		a.dlnaCastSeek.finite = true
		a.dlnaCastSeek.duration = pos.TrackDuration
	} else if a.dlnaCastSeek.finite && a.dlnaCastSeek.duration <= 0 && pos.TrackDuration > 0 {
		a.dlnaCastSeek.duration = pos.TrackDuration
	}

	if pos.PositionUnknown {
		// TrackURI and TrackDuration updates above still apply (and an actual
		// track change already reset rendererPos and dlnaSeekPos to 0). On the
		// same track, keep the existing slider/renderer position instead of
		// snapping to 0 when RelTime could not be measured.
		return
	}

	nextPos := 0.0
	if a.dlnaCastSeek.finite && a.dlnaCastSeek.duration > 0 {
		rel := max(time.Duration(0), pos.RelTime)
		nextPos = min(1, max(0, rel.Seconds()/a.dlnaCastSeek.duration.Seconds()))
	}
	a.dlnaCastSeek.rendererPos = nextPos
	if a.player.dlnaSeekInFlight || a.dlnaCastSeek.dragging {
		return
	}
	a.player.dlnaSeekPos = nextPos
}

// discardDLNACastPendingSeekMetadata drops one request's staged timeline when
// it never activated, leaving the still-active cast's metadata untouched.
func (a *app) discardDLNACastPendingSeekMetadata(reqID uint64) {
	delete(a.dlnaCastSeek.pending, reqID)
}

// activeDLNACastSeekWindow returns whether the active DLNA cast is seekable
// and its own media duration, isolated from the local player's current channel.
// Pending replacement metadata is deliberately invisible here: the window keeps
// describing the cast that is actually playing until the replacement activates.
func (a *app) activeDLNACastSeekWindow(fallbackIsVOD bool, fallbackDur time.Duration) (bool, time.Duration) {
	if a.dlnaCastSeek.session != 0 {
		// The committed timeline belongs to the cast the controller activated.
		// It is used independently of the latest dlnaCastReqID: a newer request
		// that is still preparing, or that was canceled or failed, must neither
		// hide it nor fall back to the local player's duration. A live cast
		// stays explicitly non-seekable even though its duration is zero.
		if !a.dlnaCastSeek.finite {
			return false, 0
		}
		if a.dlnaCastSeek.duration <= 0 && a.dlnaCastSeek.sourceURL != "" && a.activePlayerURL() == a.dlnaCastSeek.sourceURL {
			if d := ui.Untrack(a.effectivePlayerDuration); d > 0 {
				a.dlnaCastSeek.duration = d
			}
		}
		return a.dlnaCastSeek.duration > 0, a.dlnaCastSeek.duration
	}
	if a.dlnaCastSeek.duration > 0 {
		return a.dlnaCastSeek.finite, a.dlnaCastSeek.duration
	}
	return fallbackIsVOD && fallbackDur > 0, fallbackDur
}

func (a *app) queueDLNAVolumeAsync(v int) {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	castGen := a.dlnaCastGen.Load()
	if a.player.dlnaVolGen != castGen {
		a.player.dlnaVolGen = castGen
		a.player.dlnaVolInFlight = false
		a.player.dlnaVolHasPending = false
	}
	if a.player.dlnaVolInFlight {
		a.player.dlnaVolPending = v
		a.player.dlnaVolHasPending = true
		return
	}
	a.player.dlnaVolInFlight = true
	a.player.dlnaVolHasPending = false
	a.dispatchDLNAVolume(castGen, v)
}

func (a *app) dispatchDLNAVolume(castGen uint64, v int) {
	castReqID := a.player.dlnaCastReqID
	ctrlCastID := a.dlnaCtrl.ActiveCastID()
	if a.player.dlnaCmdCtx == nil {
		a.player.dlnaCmdCtx, a.player.dlnaCmdCancel = context.WithCancel(a.baseContext())
	}
	cmdCtx := a.player.dlnaCmdCtx
	go func() {
		ctx, cancel := context.WithTimeout(cmdCtx, 6*time.Second)
		defer cancel()
		ctx = dlna.WithExpectedCastID(ctx, ctrlCastID)
		var err error
		if a.dlnaCastGen.Load() == castGen && ctx.Err() == nil {
			err = a.dlnaCtrl.SetVolume(ctx, v)
		}
		a.dispatchUI(changePlayerChrome, func() {
			if a.player.dlnaVolGen != castGen {
				return
			}
			if err != nil && a.dlnaCastGen.Load() == castGen && a.player.dlnaCastReqID == castReqID && cmdCtx.Err() == nil {
				a.player.dlnaStatus.Error = a.trPlayer("调整投屏音量失败：") + err.Error()
				a.setNotice(a.player.dlnaStatus.Error, true)
			}
			if a.player.dlnaVolHasPending && a.player.dlnaStatus.State == dlna.CastCasting && a.dlnaCastGen.Load() == castGen {
				next := a.player.dlnaVolPending
				a.player.dlnaVolHasPending = false
				a.dispatchDLNAVolume(castGen, next)
				return
			}
			a.player.dlnaVolInFlight = false
		})
	}()
}

func (a *app) queueDLNASeekAsync(target time.Duration) {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	target = target.Truncate(time.Second)
	castGen := a.dlnaCastGen.Load()
	trackRev := a.dlnaCastSeek.trackRev
	if a.player.dlnaSeekGen != castGen {
		a.player.dlnaSeekGen = castGen
		a.player.dlnaSeekInFlight = false
		a.player.dlnaSeekHasPending = false
		a.player.dlnaSeekTrackRev = 0
		a.player.dlnaSeekPendingTrackRev = 0
	}
	if a.player.dlnaSeekInFlight {
		a.player.dlnaSeekPending = target
		a.player.dlnaSeekPendingTrackRev = trackRev
		a.player.dlnaSeekHasPending = true
		return
	}
	a.player.dlnaSeekInFlight = true
	a.player.dlnaSeekHasPending = false
	a.player.dlnaSeekTrackRev = trackRev
	a.dispatchDLNASeek(castGen, trackRev, target)
}

func (a *app) dispatchDLNASeek(castGen, trackRev uint64, target time.Duration) {
	castReqID := a.player.dlnaCastReqID
	ctrl := a.dlnaCtrl
	ctrlCastID := ctrl.ActiveCastID()
	expectedTrackURI := strings.TrimSpace(a.dlnaCastSeek.trackURI)
	if expectedTrackURI == "" && ctrl != nil {
		expectedTrackURI = strings.TrimSpace(ctrl.Status().StreamURL)
	}
	if a.player.dlnaCmdCtx == nil {
		a.player.dlnaCmdCtx, a.player.dlnaCmdCancel = context.WithCancel(a.baseContext())
	}
	cmdCtx := a.player.dlnaCmdCtx
	go func() {
		ctx, cancel := context.WithTimeout(cmdCtx, 6*time.Second)
		defer cancel()
		ctx = dlna.WithExpectedCastID(ctx, ctrlCastID)
		ctx = dlna.WithExpectedTrackURI(ctx, expectedTrackURI)
		var (
			err            error
			completedEpoch uint64
		)
		if a.dlnaCastGen.Load() == castGen && ctx.Err() == nil {
			err = ctrl.Seek(ctx, target)
			if err == nil {
				completedEpoch = ctrl.PositionEpoch()
			}
		}
		a.dispatchUI(changePlayerChrome, func() {
			if a.player.dlnaSeekGen != castGen {
				return
			}
			sameTrack := a.dlnaCastSeek.trackRev == trackRev
			if err == nil && completedEpoch > 0 && sameTrack && completedEpoch > a.dlnaCastSeek.minPosEpoch {
				a.dlnaCastSeek.minPosEpoch = completedEpoch
			}
			if err != nil && !errors.Is(err, dlna.ErrStaleTrack) && sameTrack && a.dlnaCastGen.Load() == castGen && a.player.dlnaCastReqID == castReqID && cmdCtx.Err() == nil {
				a.player.dlnaStatus.Error = a.trPlayer("投屏定位失败：") + err.Error()
				a.setNotice(a.player.dlnaStatus.Error, true)
			}
			if a.player.dlnaSeekHasPending && a.player.dlnaStatus.State == dlna.CastCasting && a.dlnaCastGen.Load() == castGen {
				next := a.player.dlnaSeekPending
				nextRev := a.player.dlnaSeekPendingTrackRev
				a.player.dlnaSeekHasPending = false
				if nextRev == a.dlnaCastSeek.trackRev {
					a.player.dlnaSeekTrackRev = nextRev
					a.dispatchDLNASeek(castGen, nextRev, next)
					return
				}
			}
			a.player.dlnaSeekInFlight = false
			if !sameTrack && !a.dlnaCastSeek.dragging {
				a.player.dlnaSeekPos = a.dlnaCastSeek.rendererPos
			}
		})
	}()
}

func (a *app) queueDLNAMuteAsync(muted bool) {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil || !a.hasDispatcher() {
		return
	}
	castGen := a.dlnaCastGen.Load()
	if a.player.dlnaMuteGen != castGen {
		a.player.dlnaMuteGen = castGen
		a.player.dlnaMuteInFlight = false
		a.player.dlnaMuteHasPending = false
		a.player.dlnaMuteConfirmed = !muted
	}
	if a.player.dlnaMuteInFlight {
		a.player.dlnaMutePending = muted
		a.player.dlnaMuteHasPending = true
		return
	}
	a.player.dlnaMuteInFlight = true
	a.player.dlnaMuteHasPending = false
	a.dispatchDLNAMute(castGen, muted)
}

func (a *app) dispatchDLNAMute(castGen uint64, muted bool) {
	castReqID := a.player.dlnaCastReqID
	ctrlCastID := a.dlnaCtrl.ActiveCastID()
	if a.player.dlnaCmdCtx == nil {
		a.player.dlnaCmdCtx, a.player.dlnaCmdCancel = context.WithCancel(a.baseContext())
	}
	cmdCtx := a.player.dlnaCmdCtx
	go func() {
		ctx, cancel := context.WithTimeout(cmdCtx, 6*time.Second)
		defer cancel()
		ctx = dlna.WithExpectedCastID(ctx, ctrlCastID)
		var err error
		if a.dlnaCastGen.Load() == castGen && ctx.Err() == nil {
			err = a.dlnaCtrl.SetMute(ctx, muted)
		}
		a.dispatchUI(changePlayerChrome, func() {
			if a.player.dlnaMuteGen != castGen {
				return
			}
			isCurrent := a.dlnaCastGen.Load() == castGen && a.player.dlnaCastReqID == castReqID && cmdCtx.Err() == nil
			if isCurrent {
				if err == nil {
					a.player.dlnaMuteConfirmed = muted
				} else {
					a.player.dlnaStatus.Error = a.trPlayer("投屏静音失败：") + err.Error()
					a.setNotice(a.player.dlnaStatus.Error, true)
					if !a.player.dlnaMuteHasPending {
						a.player.dlnaMuted = a.player.dlnaMuteConfirmed
					}
				}
			}
			if a.player.dlnaMuteHasPending && a.player.dlnaStatus.State == dlna.CastCasting && a.dlnaCastGen.Load() == castGen {
				next := a.player.dlnaMutePending
				a.player.dlnaMuteHasPending = false
				a.dispatchDLNAMute(castGen, next)
				return
			}
			a.player.dlnaMuteInFlight = false
		})
	}()
}

func (a *app) runDLNACommandAsync(label string, fn func(context.Context) error, cleanup func()) {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil || !a.hasDispatcher() {
		if cleanup != nil {
			cleanup()
		}
		return
	}
	castGen := a.dlnaCastGen.Load()
	castReqID := a.player.dlnaCastReqID
	ctrlCastID := a.dlnaCtrl.ActiveCastID()
	if a.player.dlnaCmdCtx == nil {
		a.player.dlnaCmdCtx, a.player.dlnaCmdCancel = context.WithCancel(a.baseContext())
	}
	cmdCtx := a.player.dlnaCmdCtx
	go func() {
		if cleanup != nil {
			defer cleanup()
		}
		ctx, cancel := context.WithTimeout(cmdCtx, 6*time.Second)
		defer cancel()
		ctx = dlna.WithExpectedCastID(ctx, ctrlCastID)
		if a.dlnaCastGen.Load() != castGen || ctx.Err() != nil {
			return
		}
		err := fn(ctx)
		if err != nil {
			a.dispatchUI(changePlayerChrome, func() {
				if a.dlnaCastGen.Load() != castGen || a.player.dlnaCastReqID != castReqID || cmdCtx.Err() != nil {
					return
				}
				a.player.dlnaStatus.Error = a.trPlayer(label) + a.trPlayer("失败：") + err.Error()
				a.setNotice(a.player.dlnaStatus.Error, true)
			})
		}
	}()
}

// isHTTPOrHTTPSURL reports whether raw is a plain HTTP(S) URL a renderer can
// fetch on its own.
func isHTTPOrHTTPSURL(raw string) bool {
	u := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

// refreshDLNACastStatus reconciles the cast UI when opening the device picker.
// The controller can still report the previous cast while the app prepares its replacement.
func (a *app) refreshDLNACastStatus() {
	state := a.player.dlnaStatus.State
	if a.dlnaCtrl == nil || state == dlna.CastStopping {
		return
	}
	st := a.dlnaCtrl.Status()
	if state == dlna.CastPreparing && (st.State != dlna.CastConnecting || (a.player.dlnaStatus.DeviceID != "" && st.DeviceID != a.player.dlnaStatus.DeviceID)) {
		return
	}
	a.player.dlnaStatus = st
}

// dlnaCastStateLabel names a cast state in the user's language.
func dlnaCastStateLabel(state dlna.CastState) string {
	switch state {
	case dlna.CastConnecting:
		return "正在连接..."
	case dlna.CastPreparing:
		return "准备中"
	case dlna.CastCasting:
		return "投屏中"
	case dlna.CastStopping:
		return "停止中"
	default:
		return "空闲"
	}
}

// activeCastDeviceIsOpenHome reports whether the device the cast runs on only
// offers an OpenHome Playlist service, which has no AVTransport SetNext queue.
func (a *app) activeCastDeviceIsOpenHome(deviceID string) bool {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return false
	}
	for _, dev := range a.player.dlnaDevices {
		if dev.ID != deviceID {
			continue
		}
		return dev.OpenHomePlaylistControlURL != "" && dev.AVTransportURL == ""
	}
	return false
}

// dlnaPreloadTarget is the resolved next-playlist cast target used by SetNext.
type dlnaPreloadTarget struct {
	title         string
	rawURL        string
	hdrs          map[string]string
	enhanced      bool
	requiresRelay bool
	isFinite      bool
	relayOptions  player.StreamOptions

	// Stalker entries mint their playback link at SetNext time, exactly as a
	// live cast does, and scope credential headers to the portal origin. The
	// pieces below let the preload repeat that resolution instead of sending
	// the portal placeholder URL to the renderer.
	needStalkerResolve bool
	stalkerCmd         string
	stalkerPortal      string
	stalkerMAC         string
	stalkerEndpoint    string
	stalkerToken       string
	stalkerMediaType   string
	stalkerSeries      string
	client             *http.Client

	// Header/proxy facts kept for the post-resolution relay requirement check.
	// channelUA is the channel/config requirement; the cast UA preference lives
	// only in relayOptions.UserAgent and hasCustomCastUA.
	ref             string
	channelUA       string
	hasCustomCastUA bool
	proxyURL        string
	disableSysProxy bool
	allowLocal      bool
	fusionAudioURL  string
}

// resolveDLNANextPreload resolves one playlist entry's own config, request
// headers, proxy and the exact relay options the normal enhanced cast would use
// for it. Preloading a proxy-only channel or a mixed-source playlist's next
// entry therefore goes through the relay with that entry's own configuration.
func (a *app) resolveDLNANextPreload(idx int) (dlnaPreloadTarget, error) {
	var t dlnaPreloadTarget
	if idx < 0 || idx >= len(a.player.playlist) {
		return t, errors.New(a.trPlayer("播放列表中没有可预载的下一频道"))
	}
	ch := a.player.playlist[idx]
	// The next entry owns its config: mixed-source playlists must not resolve
	// headers, proxy or relay options through the currently playing channel.
	// An explicitly stored empty ID marks a standalone entry (such as a recent
	// channel), and its normal switch also clears the config; only a playlist
	// without a per-entry ID slice falls back to the current channel's config.
	cfgID := a.player.configID
	if idx < len(a.player.playlistConfigIDs) {
		cfgID = strings.TrimSpace(a.player.playlistConfigIDs[idx])
	}
	cfg := a.findConfigByID(cfgID)

	// Resolve Stalker identity before checking for a blank URL so command-only
	// Stalker entries (whose stream URL is minted by CreateLink) are accepted.
	stalkerCmd, stalkerPortal, stalkerMAC, stalkerEndpoint, stalkerToken := a.stalkerParamsForChannel(cfg, ch)
	if stalkerEndpoint != "" && source.CanonicalOrigin(stalkerEndpoint) != source.CanonicalOrigin(stalkerPortal) {
		stalkerEndpoint, stalkerToken = "", ""
	}
	hasStalkerLink := stalkerCmd != "" && stalkerPortal != "" && stalkerMAC != ""

	t.rawURL = channelRawURL(ch)
	// A fusion entry preloads its fused video stream and relays the independent
	// audio track, exactly as casting that channel live would.
	fusionVideoURL, fusionAudioURL, isFusion := fusionCastStreamURLs(ch)
	if isFusion && fusionVideoURL != "" {
		t.rawURL = fusionVideoURL
	}
	if t.rawURL == "" && !hasStalkerLink {
		return t, errors.New(a.trPlayer("下一频道没有可用的播放地址"))
	}

	trusted := a.playerExtra().playlistTrustedLocal
	trustedEntry := idx < len(trusted) && trusted[idx]
	allowLocal := false
	if t.rawURL != "" && stalkerCmd == "" && !isBuiltInNetworkStreamURL(t.rawURL) {
		trustedTarget := trustedEntry && t.rawURL == channelRawURL(ch)
		if !a.allowsLocalFileOrigin(cfgID, cfg, ch, t.rawURL, false, stalkerCmd, localFileLaunchBuiltIn, trustedTarget) ||
			!builtInLocalPlaybackTargetAllowed(t.rawURL, runtime.GOOS) {
			return t, errors.New(a.trPlayer(remoteLocalPlaybackError))
		}
		localPath := t.rawURL
		if path, ok := fileURLToLocalPath(t.rawURL); ok {
			localPath = path
		}
		if !builtInLocalPlaybackTargetAllowed(localPath, runtime.GOOS) {
			return t, errors.New(a.trPlayer(remoteLocalPlaybackError))
		}
		localPath = normalizeWindowsLongLocalPath(localPath, runtime.GOOS)
		castFileURL, castURLErr := localPathToCastFileURL(localPath)
		if castURLErr != nil {
			return t, errors.New(a.trPlayer(remoteLocalPlaybackError))
		}
		t.rawURL = castFileURL
		allowLocal = true
	}
	if fusionAudioURL != "" && !isBuiltInNetworkStreamURL(fusionAudioURL) {
		trustedAudio := trustedEntry && fusionAudioURL == channelRawURL(ch)
		if !a.allowsLocalFileOrigin(cfgID, cfg, ch, fusionAudioURL, false, stalkerCmd, localFileLaunchBuiltIn, trustedAudio) ||
			!builtInLocalPlaybackTargetAllowed(fusionAudioURL, runtime.GOOS) {
			return t, errors.New(a.trPlayer(remoteLocalPlaybackError))
		}
		if path, ok := fileURLToLocalPath(fusionAudioURL); ok {
			fusionAudioURL = path
		}
		if !builtInLocalPlaybackTargetAllowed(fusionAudioURL, runtime.GOOS) {
			return t, errors.New(a.trPlayer(remoteLocalPlaybackError))
		}
		fusionAudioURL = normalizeWindowsLongLocalPath(fusionAudioURL, runtime.GOOS)
		allowLocal = true
	}

	t.title = ch.Name()
	preloadHeaderTarget := ch.URL()
	if stalkerCmd == "" && strings.TrimSpace(t.rawURL) != "" {
		preloadHeaderTarget = t.rawURL
	}
	channelUA, ref, hdrs := a.resolveChannelHeadersForTarget(cfg, ch, preloadHeaderTarget)
	if stalkerCmd == "" {
		ref, hdrs = a.scopePlaybackHeadersForTarget(cfg, ch, t.rawURL, ref, hdrs)
	}
	relayUA, hasCustomCastUA := a.dlnaCastUserAgentOverride(channelUA)
	t.hdrs = hdrs
	proxyURL, err := a.resolveProxyURLForChannel(cfg, ch)
	if err != nil {
		return t, fmt.Errorf("%s%w", a.trPlayer("代理配置无效："), err)
	}
	client, err := a.httpClientForChannel(cfg, ch)
	if err != nil {
		return t, fmt.Errorf("%s%w", a.trPlayer("代理配置无效："), err)
	}
	client = a.browserHandoffCookieTransportForClient(client, ch)
	disableSysProxy := a.disableSystemProxyForChannel(cfg, ch)
	t.enhanced = a.player.dlnaEnhanced
	// Resolve the requirement without the system proxy/PAC lookup here: this
	// runs on the UI thread when the user asks to preload. The preload worker
	// re-checks the final URL (see resolveDLNAPreloadLink) with the lookup on.
	t.requiresRelay = dlnaCastRelayRequired(
		a.dlnaCastNeedsRelayCheck(t.rawURL, hdrs, ref, channelUA, proxyURL, disableSysProxy, allowLocal, fusionAudioURL, client, false),
		t.enhanced, hasCustomCastUA,
	)
	t.ref, t.channelUA, t.hasCustomCastUA = ref, channelUA, hasCustomCastUA
	t.proxyURL, t.disableSysProxy, t.allowLocal = proxyURL, disableSysProxy, allowLocal
	t.fusionAudioURL = fusionAudioURL
	t.client = client
	// APTV Ch. 9: a Stalker entry's playlist URL is a command, not a stream.
	// Resolve it through CreateLink before SetNext so the renderer receives the
	// same minted link (and header scoping) a live cast of that channel would.
	if hasStalkerLink {
		t.needStalkerResolve = true
		t.stalkerCmd, t.stalkerPortal, t.stalkerMAC = stalkerCmd, stalkerPortal, stalkerMAC
		t.stalkerEndpoint, t.stalkerToken = stalkerEndpoint, stalkerToken
		t.stalkerMediaType, t.stalkerSeries = stalkerMediaParamsForChannel(ch)
	}
	t.isFinite = allowLocal || ch.IsMediaVOD()
	relayTarget := dlnaCastRelayTarget{
		URL:                t.rawURL,
		Headers:            hdrs,
		UserAgent:          relayUA,
		Referer:            ref,
		ProxyURL:           proxyURL,
		DisableSystemProxy: disableSysProxy,
		AllowLocalFile:     allowLocal,
		IsFinite:           t.isFinite,
		Client:             client,
	}
	if fusionAudioURL != "" {
		// Without the independent audio track the device would preload video
		// only, and a fusion entry could even be queued as a direct cast.
		relayTarget.FusionAudioURL = fusionAudioURL
		relayTarget.FusionAudioOffsetMs = a.fusionCastAudioOffsetMsForConfig(cfgID, ch)
	}
	t.relayOptions = a.dlnaRelayStreamOptions(relayTarget)
	return t, nil
}

// resolveDLNAPreloadLink finishes a preload target: Stalker entries mint their
// playback link through the same CreateLink call and header scoping the live
// cast uses; every other entry already carries its stream URL.
func (a *app) resolveDLNAPreloadLink(ctx context.Context, t *dlnaPreloadTarget) (castURL string, castHdrs map[string]string, requiresRelay bool, relayOptions player.StreamOptions, err error) {
	castURL, castHdrs = t.rawURL, t.hdrs
	castRef := t.ref
	requiresRelay, relayOptions = t.requiresRelay, t.relayOptions
	if t.needStalkerResolve {
		sc := &source.StalkerClient{
			PortalURL: t.stalkerPortal,
			MAC:       t.stalkerMAC,
			Headers:   t.hdrs,
			Client:    t.client,
		}
		if t.stalkerEndpoint != "" && t.stalkerToken != "" {
			sc.SeedSession(t.stalkerEndpoint, t.stalkerToken)
		}
		resolved, resolveErr := sc.CreateLinkForMedia(ctx, t.stalkerCmd, t.stalkerMediaType, t.stalkerSeries)
		if resolveErr != nil {
			return "", nil, false, relayOptions, resolveErr
		}
		castURL = resolved
		portalOrigin := source.CanonicalOrigin(t.stalkerPortal)
		if portalOrigin == "" || source.CanonicalOrigin(castURL) != portalOrigin {
			// Credentials and the portal Referer minted for the portal must never
			// travel to a CDN origin.
			castHdrs = source.StripCredentialHeaders(t.hdrs)
			castRef = ""
		}
	}
	// This function runs on the preload worker, never the UI thread: settle the
	// final relay requirement here, including the system proxy/PAC lookup that
	// resolveDLNANextPreload deliberately deferred so the click never blocks.
	requiresRelay = dlnaCastRelayRequired(
		a.dlnaCastNeedsRelay(castURL, castHdrs, castRef, t.channelUA, t.proxyURL, t.disableSysProxy, t.allowLocal, t.fusionAudioURL, t.client),
		t.enhanced, t.hasCustomCastUA,
	)
	relayOptions.URL = castURL
	relayOptions.Headers = castHdrs
	relayOptions.Referer = castRef
	return castURL, castHdrs, requiresRelay, relayOptions, nil
}

// preloadNextChannelToDLNA queues the next channel in the playlist on the active
// DLNA renderer, so the device can move on without waiting for a fresh cast.
func (a *app) preloadNextChannelToDLNA() {
	if a.player.dlnaStatus.State != dlna.CastCasting || a.dlnaCtrl == nil {
		a.setNotice(a.trPlayer("请先开始投屏，再预载下一频道"), true)
		return
	}
	n := len(a.player.playlist)
	if n < 2 {
		a.setNotice(a.trPlayer("播放列表中没有可预载的下一频道"), true)
		return
	}
	nextIdx := (a.player.playlistIdx + 1) % n
	target, err := a.resolveDLNANextPreload(nextIdx)
	if err != nil {
		a.setNotice(err.Error(), true)
		return
	}
	if target.requiresRelay && !target.enhanced && !target.needStalkerResolve {
		closeBrowserHandoffIdleConnections(target.client)
		notice := a.trPlayer("下一频道需要经代理访问或发送自定义请求头，请开启「增强投屏」后再预载")
		if target.relayOptions.FusionAudioURL != "" {
			notice = a.trPlayer("下一频道包含独立音视频流，请开启「增强投屏」后再预载")
		}
		a.setNotice(notice, true)
		return
	}
	requiresEnhancedMessage := a.trPlayer("下一频道需要特定的 header 才可以播放，请开启「增强投屏」后再预载")
	lang := i18n.ResolveLanguage(a.settings.language)
	ctrl := a.dlnaCtrl
	ctrlCastID := ctrl.ActiveCastID()
	a.ensureDLNAPositionHook(ctrl)
	a.runDLNACommandAsync("预载下一频道", func(ctx context.Context) error {
		castURL, castHdrs, requiresRelay, relayOptions, err := a.resolveDLNAPreloadLink(ctx, &target)
		if err != nil {
			return err
		}
		if requiresRelay && !target.enhanced {
			return errors.New(requiresEnhancedMessage)
		}
		relayFn := dlnaRelayFunc(a.lanRelaySrv, relayOptions, requiresRelay, lang)
		if err := ctrl.SetNext(ctx, target.title, castURL, castHdrs, target.enhanced, relayFn); err != nil {
			return err
		}
		queuedURI := strings.TrimSpace(ctrl.QueuedStreamURL())
		if queuedURI == "" {
			queuedURI = strings.TrimSpace(castURL)
		}
		a.dispatchUI(changePlayerChrome, func() {
			a.recordDLNAQueuedTrack(ctrlCastID, queuedURI, target.isFinite, 0)
		})
		return nil
	}, func() { closeBrowserHandoffIdleConnections(target.client) })
	a.setNotice(a.trPlayer("已请求投屏设备预载：")+target.title, false)
}

// isCurrentDLNAReceivedMedia reports whether the active player route is the
// media the DLNA receiver last accepted. HTTP(S) casts are opened through the
// loopback destination-guard proxy (127.0.0.1:<port>/p/<token>), so the route
// URL can differ from the renderer's raw URL: compare both spellings through
// the same predicate the receiver's SOAP handlers use.
func (a *app) isCurrentDLNAReceivedMedia() bool {
	return a.isCurrentDLNAReceivedOrGuardedMedia()
}

func (a *app) saveOrdinaryAudioForDLNA() {
	if !a.player.hasSavedOrdinaryAudio {
		a.player.savedOrdinaryVolume = a.player.volume
		a.player.savedOrdinaryMuted = a.player.muted
		if s, ok := a.lookupSplitState(); ok && s.mutedMainPlayerBySplit {
			a.player.savedOrdinaryMuted = false
		}
		a.player.hasSavedOrdinaryAudio = true
	}
}

func (a *app) restoreOrdinaryAudioFromDLNA() {
	if a.player.hasSavedOrdinaryAudio {
		a.player.volume = clampPlaybackVolume(a.player.savedOrdinaryVolume, a.settings.allowVolumeBoost)
		a.player.muted = a.player.savedOrdinaryMuted
		a.player.hasSavedOrdinaryAudio = false
	}
}

// A split-imposed mute ends when the main player takes audio focus again.
func (a *app) claimMainPlayerAudio() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	if s.mutedMainPlayerBySplit {
		a.player.muted = false
		a.applyPlayerAudio(false, true)
	} else if !a.player.muted {
		a.notifyMainPlayerUnmuted()
	} else {
		return
	}
	a.publishUI(changeSplitLayout | changeSplitTiles)
}

func (a *app) applyPlayerAudio(volumeChanged, muteChanged bool) {
	if volumeChanged && !a.player.isDLNAReceived {
		// Persist once the user stops adjusting instead of writing SQLite on
		// every slider frame or wheel tick; playerView flushes the dirty flag.
		ex := a.playerExtra()
		ex.volumePersistDirty = true
		ex.volumePersistAt = time.Now()
		ex.volumePersistValue = a.player.volume
		a.applySplitAudioFocus()
	}
	if muteChanged && !a.player.muted {
		a.notifyMainPlayerUnmuted()
	}
	if muteChanged {
		a.notifyTrayStateChanged()
	}
	a.applyPlayerEngineAudio(volumeChanged, muteChanged)
}

func (a *app) applyPlayerEngineAudio(volumeChanged, muteChanged bool) {
	if surf := a.activeNativeSurface(); surf != nil {
		if volumeChanged {
			surf.SetVolume(a.playerEngineVolume())
		}
		if muteChanged {
			surf.SetMuted(a.player.muted)
		}
		return
	}
	if !a.hasCurrentAttachedVideo() {
		return
	}
	audio := a.player.video
	if a.player.fusionAudioVideo != nil {
		audio = a.player.fusionAudioVideo
	}
	if volumeChanged {
		// The relay/ui.video path has no software gain stage.
		audio.SetVolume(min(1, a.player.volume))
	}
	if muteChanged {
		audio.SetMuted(a.player.muted)
	}
}

func (a *app) reportDLNAReceivedAudio(volumeChanged, muteChanged bool) {
	mediaGen := a.player.dlnaMediaGen
	if !a.isCurrentDLNAReceivedMedia() || a.dlnaRecv == nil || mediaGen == 0 {
		return
	}
	var volume *int
	var muted *bool
	if volumeChanged {
		value := dlnaVolumePercent(a.player.volume)
		volume = &value
	}
	if muteChanged {
		value := a.player.muted
		muted = &value
	}
	if volume == nil && muted == nil {
		return
	}
	a.dlnaRecv.UpdateRenderingForMedia(mediaGen, volume, muted, func() {
		a.dlnaPositionMu.Lock()
		defer a.dlnaPositionMu.Unlock()
		if mediaGen != a.dlnaActiveMediaGen {
			return
		}
		if volumeChanged {
			a.dlnaVolumeSeq++
		}
		if muteChanged {
			a.dlnaMuteSeq++
		}
	})
}

func (a *app) setReceivedTransportState(state string) {
	if a.player.sessionActive && a.player.dlnaMediaGen != 0 && a.isCurrentDLNAReceivedMedia() && a.dlnaRecv != nil {
		mediaGen := a.player.dlnaMediaGen
		cmdSeq := a.player.dlnaCommandSeq
		if a.dlnaDeferRecvState {
			a.dlnaDeferredRecvState = state
			a.dlnaDeferredRecvMediaGen = mediaGen
			a.dlnaDeferredRecvCmdSeq = cmdSeq
			return
		}
		a.writeDLNAReceivedTransportState(a.dlnaRecv, mediaGen, cmdSeq, state, false)
	}
}

func (a *app) setDLNAPendingSeek(recvGen, mediaGen uint64, pos time.Duration) {
	p := pos
	a.dlnaPendingSeek = &p
	a.dlnaPendingSeekRecvGen = recvGen
	a.dlnaPendingSeekMediaGen = mediaGen
}

func (a *app) clearDLNAPendingSeek() {
	a.dlnaPendingSeek = nil
	a.dlnaPendingSeekRecvGen = 0
	a.dlnaPendingSeekMediaGen = 0
}

func (a *app) clearDLNAPendingSeekFor(recvGen, mediaGen uint64) {
	if a.hasDLNAPendingSeekFor(recvGen, mediaGen) {
		a.clearDLNAPendingSeek()
	}
}

func (a *app) hasDLNAPendingSeekFor(recvGen, mediaGen uint64) bool {
	if a.dlnaPendingSeek == nil {
		return false
	}
	if a.dlnaPendingSeekRecvGen == 0 && a.dlnaPendingSeekMediaGen == 0 {
		return true
	}
	return a.dlnaPendingSeekRecvGen == recvGen && a.dlnaPendingSeekMediaGen == mediaGen
}

func (a *app) resetDLNAReceivedPosition() {
	a.dlnaPositionMu.Lock()
	defer a.dlnaPositionMu.Unlock()
	if a.player.dlnaMediaGen == a.dlnaActiveMediaGen && a.dlnaPendingSeekCount.Load() == 0 {
		a.resetDLNAReceivedPositionLocked()
	}
}

func (a *app) resetDLNAReceivedPositionLocked() {
	a.dlnaPosKnown.Store(false)
	a.dlnaPosNano.Store(0)
	a.dlnaDurNano.Store(0)
}

func (a *app) reportDLNAReceivedPosition(pos, dur time.Duration) {
	a.dlnaPositionMu.Lock()
	defer a.dlnaPositionMu.Unlock()
	if a.player.dlnaMediaGen == 0 || a.player.dlnaMediaGen != a.dlnaActiveMediaGen {
		return
	}
	if dur > 0 {
		a.dlnaDurNano.Store(int64(dur))
	}
	if a.dlnaPendingSeekCount.Load() == 0 {
		a.dlnaPosNano.Store(int64(pos))
		a.dlnaPosKnown.Store(true)
	}
}

func (a *app) startDLNAReceiver() {
	if a.dlnaRecvRunning {
		return
	}
	a.dlnaRecvGen++
	myGen := a.dlnaRecvGen
	if a.dlnaRecv == nil {
		a.dlnaRecv = &dlna.Receiver{
			FriendlyName: "饼干TV 桌面播放器",
		}
	}
	if a.dlnaRecv.PositionProvider == nil {
		a.dlnaRecv.PositionProvider = func() (time.Duration, time.Duration) {
			a.dlnaPositionMu.Lock()
			defer a.dlnaPositionMu.Unlock()
			if a.dlnaRecvActiveGen != myGen {
				return -1, 0
			}
			pos := time.Duration(a.dlnaPosNano.Load())
			dur := time.Duration(a.dlnaDurNano.Load())
			if pos == 0 && !a.dlnaPosKnown.Load() {
				return -1, dur
			}
			return pos, dur
		}
	}
	a.dlnaRecv.MediaPositionProvider = func(mediaGen uint64) (time.Duration, time.Duration) {
		a.dlnaPositionMu.Lock()
		defer a.dlnaPositionMu.Unlock()
		if a.dlnaRecvActiveGen != myGen || a.dlnaActiveMediaGen != mediaGen {
			return -1, 0
		}
		pos := time.Duration(a.dlnaPosNano.Load())
		dur := time.Duration(a.dlnaDurNano.Load())
		if pos == 0 && !a.dlnaPosKnown.Load() {
			return -1, dur
		}
		return pos, dur
	}
	a.dlnaRecv.MediaDurationProvider = func(mediaGen uint64) time.Duration {
		a.dlnaPositionMu.Lock()
		defer a.dlnaPositionMu.Unlock()
		if a.dlnaRecvActiveGen != myGen || a.dlnaActiveMediaGen != mediaGen {
			return 0
		}
		return time.Duration(a.dlnaDurNano.Load())
	}
	a.dlnaRecv.OnReceive = a.dlnaReceiverOnReceive(myGen)
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = myGen
	a.dlnaPositionMu.Unlock()
	addr, err := a.dlnaRecv.Start(a.baseContext())
	if addr != "" {
		a.dlnaRecvRunning = true
		a.dlnaRecvAddr = addr
		if err != nil {
			a.dlnaRecvErr = err.Error()
		} else {
			a.dlnaRecvErr = ""
		}
		a.setNotice(i18n.T(a.settings.language, "已开启局域网 DLNA 投屏接收 (")+addr+")", false)
		return
	}
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = 0
	a.dlnaPositionMu.Unlock()
	if err != nil {
		a.dlnaRecvErr = err.Error()
		a.setNotice(i18n.T(a.settings.language, "开启投屏接收失败：")+err.Error(), true)
	}
}

func (a *app) clearDLNAReceivedMedia(throughSeq ...uint64) {
	received := a.isCurrentDLNAReceivedMedia()
	if a.player.isDLNAReceived {
		a.restoreOrdinaryAudioFromDLNA()
	}
	a.player.isDLNAReceived = false
	a.player.dlnaMediaGen = 0
	a.player.dlnaCommandSeq = 0
	a.dlnaLastReceivedURL = ""
	a.dlnaLastReceivedTitle = ""
	a.clearDLNAPendingSeek()
	a.dlnaPositionMu.Lock()
	// SOAP resets already invalidated older seek and audio commands on receipt.
	// The UI cleanup can also run after a subsequent URI and seek arrive.
	if len(throughSeq) == 0 {
		a.dlnaVolumeSeq++
		a.dlnaMuteSeq++
	}
	if len(throughSeq) == 0 || a.dlnaSeekSeq == throughSeq[0] {
		a.dlnaSeekSeq++
		a.resetDLNAReceivedPositionLocked()
	}
	a.dlnaPositionMu.Unlock()
	if received {
		a.stopPlayerPlaybackHandles(true)
		a.player.skipPlaybackProgress = false
		a.player.playing = false
		a.player.channel = nil
		a.syncActiveRouteFusionOffset()
		a.player.sessionActive = false
		a.player.playlist = nil
		a.player.playlistConfigIDs = nil
		a.playerExtra().playlistTrustedLocal = nil
		a.playerExtra().invalidateChannelList()
		a.player.playlistIdx = 0
		a.player.configID = ""
		a.player.lookback = nil
		a.player.seekPos = 0
		a.syncDesktopPlaybackState()
	}
}

func (a *app) stopDLNAReceiver() {
	a.dlnaRecvGen++
	a.dlnaRecvRunning = false
	if a.player.isDLNAReceived {
		a.restoreOrdinaryAudioFromDLNA()
		a.applyPlayerAudio(true, true)
	}
	a.player.isDLNAReceived = false
	a.player.dlnaMediaGen = 0
	a.player.dlnaCommandSeq = 0
	a.dlnaLastReceivedURL = ""
	a.dlnaLastReceivedTitle = ""
	a.clearDLNAPendingSeek()
	a.dlnaPositionMu.Lock()
	a.dlnaRecvActiveGen = 0
	a.dlnaActiveMediaGen = 0
	a.dlnaActiveCommandSeq = 0
	a.dlnaSeekSeq++
	a.dlnaVolumeSeq++
	a.dlnaMuteSeq++
	dlnaPendingRenderings.Delete(a)
	a.resetDLNAReceivedPositionLocked()
	a.dlnaPositionMu.Unlock()
	a.stopDLNAGuardProxy()
	if a.dlnaRecv != nil {
		_ = a.dlnaRecv.Stop()
	}
	a.dlnaRecvAddr = ""
	a.dlnaRecvErr = ""
}

func (a *app) switchPlayerChannel(delta int, fromKeyboard bool) {
	a.switchPlayerChannelInternal(delta, fromKeyboard, false)
}

// Calibration, subtitle position drafts and track selections belong to the old route.
func (a *app) resetPlayerRouteControls() {
	a.clearProgrammeEndSleepTimer()
	ex := a.playerExtra()
	ex.fusionCalSaveErr = ""
	ex.fusionCalOpen = false
	ex.fusionCalDraftMs = 0
	ex.fusionDriftMs = 0
	a.syncFusionCalSignals()
	ex.subAdjustMode = false
	a.resetPlayerAudioTrackControls()
	a.player.subTrackIdx = 0
	a.clearPlayerSubtitleOffset()
}

// resetPlayerSessionVideoControls returns the picture geometry, color
// equalizer and A-B loop to neutral. They belong to one playback session, so a
// channel switch or a closed player never leaves the next stream rotated,
// tinted or trimmed by a loop the viewer armed for a different channel. The
// warm native surface is reset too, because it survives channel switches.
func (a *app) resetPlayerSessionVideoControls() {
	a.player.videoTransform = neutralPlayerVideoTransform()
	a.player.videoColor = player.VideoColor{}
	ex := a.playerExtra()
	ex.abLoopA, ex.abLoopB = -1, -1
	ex.channelZap.Reset()
	ex.channelZapError = ""
	ex.channelZapOK = false
	ex.videoAdjustOpen = false
	ex.singleLoopHandled = false
	ex.listLoopReqID = 0
	if surf := a.player.nativeSurf; surf != nil {
		surf.SetVideoTransform(a.player.videoTransform)
		surf.SetVideoColor(player.VideoColor{})
		surf.SetABLoop(-1, -1)
	}
}

// playerVideoControlsAvailable reports whether the active picture path can
// apply geometry/color adjustments. The relay fallback cannot, so its menu
// entries are disabled with an explanatory tooltip.
func (a *app) playerVideoControlsAvailable() bool {
	return a.activeNativeSurface() != nil
}

func (a *app) playerVideoControlsMenuState(tr func(string) string) (available bool, tooltip string) {
	if a.playerVideoControlsAvailable() {
		return true, ""
	}
	return false, tr("需原生播放引擎")
}

// applyPlayerVideoTransform stores and applies a session-local transform.
func (a *app) applyPlayerVideoTransform(t player.VideoTransform) {
	t = player.NormalizeVideoTransform(t)
	a.player.videoTransform = t
	if surf := a.activeNativeSurface(); surf != nil {
		surf.SetVideoTransform(t)
	}
}

// applyPlayerVideoColor stores and applies a session-local color equalizer.
func (a *app) applyPlayerVideoColor(c player.VideoColor) {
	c = player.ClampVideoColor(c)
	a.player.videoColor = c
	if surf := a.activeNativeSurface(); surf != nil {
		surf.SetVideoColor(c)
	}
}

// resetPlayerPictureAdjustments clears only the picture geometry and color
// equalizer, leaving the A-B loop alone ("重置全部" in the adjust card).
func (a *app) resetPlayerPictureAdjustments() {
	a.applyPlayerVideoTransform(neutralPlayerVideoTransform())
	a.applyPlayerVideoColor(player.VideoColor{})
}

// applyPlayerABLoop arms or clears the A-B loop in both the session state and
// the native engine. The relay fallback is handled by the frame clock.
func (a *app) applyPlayerABLoop(aSec, bSec float64) {
	ex := a.playerExtra()
	armed := playerABLoopArmed(aSec, bSec)
	if !armed {
		if math.IsNaN(aSec) || math.IsInf(aSec, 0) || aSec < 0 {
			aSec = -1
		}
		bSec = -1
	}
	ex.abLoopA, ex.abLoopB = aSec, bSec
	if surf := a.activeNativeSurface(); surf != nil {
		if !armed {
			aSec, bSec = -1, -1
		}
		surf.SetABLoop(aSec, bSec)
	}
}

func (a *app) playerABLoopForOpen(finite bool) (float64, float64) {
	ex := a.playerExtra()
	if finite && a.player.lookback == nil && playerABLoopArmed(ex.abLoopA, ex.abLoopB) {
		return ex.abLoopA, ex.abLoopB
	}
	return -1, -1
}

func (a *app) playerABLoopAvailable() bool {
	return a.player.lookback == nil && a.activePlayerAttached() && a.isCurrentMediaFinite(a.effectivePlayerDuration())
}

// setPlayerABLoopA stores the playhead as the loop start and drops an end that
// would no longer follow it.
func (a *app) setPlayerABLoopA() {
	if !a.playerABLoopAvailable() {
		return
	}
	ex := a.playerExtra()
	pos := a.currentPlayerPosition().Seconds()
	bSec := ex.abLoopB
	if bSec <= pos {
		bSec = -1
	}
	a.applyPlayerABLoop(pos, bSec)
}

// setPlayerABLoopB stores the playhead as the loop end. Without a start the
// request is ignored, matching the A-then-B interaction the menu documents.
func (a *app) setPlayerABLoopB() bool {
	ex := a.playerExtra()
	pos := a.currentPlayerPosition()
	if !a.playerABLoopAvailable() || !playerABLoopArmed(ex.abLoopA, pos.Seconds()) {
		return false
	}
	a.applyPlayerABLoop(ex.abLoopA, pos.Seconds())
	// The playhead may already have passed B when the engine installs it.
	a.seekPlayer(time.Duration(math.Round(ex.abLoopA*float64(time.Second))), a.effectivePlayerDuration(), false)
	return true
}

// applyPlayerLoopMode pushes the persisted loop mode onto the active engine.
// Single-item loop is only armed for finite, non-catch-up media; live streams
// keep their own end-of-stream recovery, and catch-up queues advance through
// their programme list.
func (a *app) applyPlayerLoopMode() {
	mode := playerLoopMode(a.settings.loopMode)
	finite := a.isCurrentMediaFinite(a.effectivePlayerDuration())
	enabled := playerLoopFileEnabled(mode, finite, a.player.lookback != nil)
	if surf := a.activeNativeSurface(); surf != nil {
		ex := a.playerExtra()
		if ex.nativeLoopReqID != a.player.loadReqID || ex.nativeLoopFile != enabled {
			ex.nativeLoopReqID, ex.nativeLoopFile = a.player.loadReqID, enabled
			surf.SetLoopFile(enabled)
		}
	}
}

// playerVolumeCeiling is the highest volume the current path can honor: 200%
// only when the user enabled the boost and the engine reports software gain.
func (a *app) playerVolumeCeiling() float64 {
	if a.settings.allowVolumeBoost && !a.player.isDLNAReceived &&
		a.hasNativePlayer() && a.player.nativeSnap.VolumeBoostSupported {
		return playerVolumeBoostMax
	}
	return 1
}

func (a *app) playerEngineVolume() float64 {
	return clampPlaybackVolume(a.player.volume, a.settings.allowVolumeBoost && !a.player.isDLNAReceived)
}

func (a *app) applyPlayerWheelChannel(now time.Time, deltaY float32) {
	if len(a.player.playlist) <= 1 {
		return
	}
	wheel := &a.playerExtra().wheelChAccum
	if dir := playerWheelChannelDirection(wheel.Apply(now, deltaY)); dir != 0 {
		lastStep := wheel.lastStepAt
		a.switchPlayerChannel(dir, true) // Honor the same reversal as the arrow keys.
		wheel.lastStepAt = lastStep
	}
}

// channelZapAllowed reports whether numeric channel entry may capture digits.
func (a *app) channelZapAllowed() bool {
	ex := a.playerExtra()
	if !a.player.sessionActive || a.player.miniMode || len(a.player.playlist) <= 1 ||
		a.player.channel == nil || a.player.lookback != nil || a.player.isLocalFile {
		return false
	}
	activeCh := a.activeRouteChannel()
	if activeCh == nil {
		activeCh = a.player.channel
	}
	return !activeCh.IsMediaVOD() &&
		!ex.fusionCalOpen && !ex.subAdjustMode && !a.player.dlnaModalOpen
}

// commitPlayerChannelZap resolves the buffered digits and switches channels.
// A miss leaves the "无对应频道" OSD visible for a moment without touching
// playback.
func (a *app) commitPlayerChannelZap(now time.Time, allowed bool) bool {
	ex := a.playerExtra()
	digits := ex.channelZap.digits
	ex.channelZap.Reset()
	if digits == "" || !allowed {
		return false
	}
	idx, _, ok := ex.resolveChannelZapTarget(a.player.playlist, digits)
	if !ok {
		ex.channelZapError = "无对应频道"
		ex.channelZapErrorUntil = now.Add(1200 * time.Millisecond)
		return false
	}
	ex.channelZapError = ""
	ex.channelZapErrorUntil = time.Time{}
	if idx == a.player.playlistIdx {
		return false
	}
	a.switchPlayerChannelInternal(idx-a.player.playlistIdx, false, false)
	return true
}

// stepPlayerSessionControls advances the per-frame Tier-2 playback state:
// numeric zap commit, the relay fallback's Go-managed A-B loop and the
// single/list end-of-media handoff. It reports whether it switched channels,
// so the caller refreshes its stale player locals.
func (a *app) stepPlayerSessionControls(ex *playerExtraState, now time.Time, zapAllowed bool) bool {
	if ex.channelZap.Active() {
		if !zapAllowed {
			ex.channelZap.Reset()
		} else if ex.channelZap.Due(now) {
			if a.commitPlayerChannelZap(now, true) {
				return true
			}
		}
	}
	if !a.player.sessionActive || a.player.channel == nil || a.playerSleepProtected() {
		return false
	}
	dur := a.effectivePlayerDuration()
	finite := a.isCurrentMediaFinite(dur)
	// The relay/ui.video fallback has no native A-B loop; the frame clock seeks
	// back to A. Native engines (libmpv properties and the Swift timer) own it.
	if a.hasCurrentAttachedVideo() && a.player.playing && finite && a.player.lookback == nil &&
		playerABLoopArmed(ex.abLoopA, ex.abLoopB) {
		if a.player.pendingSeek == nil && a.player.video.Position().Seconds() >= ex.abLoopB {
			a.seekPlayer(time.Duration(math.Round(ex.abLoopA*float64(time.Second))), dur, false)
			return false
		}
		if a.player.pendingSeek != nil {
			return false
		}
	}
	ended := a.activePlayerEnded()
	if !ended {
		ex.singleLoopHandled = false
		return false
	}
	if a.player.lookback != nil {
		return false
	}
	if a.player.playing && finite {
		switched, replayed := a.stepPlayerEndLoop(ex)
		if switched || replayed {
			return switched
		}
	}
	a.pauseFusionAudioAtVideoEOF()
	return false
}

func (a *app) pauseFusionAudioAtVideoEOF() {
	ex := a.playerExtra()
	audio := a.player.fusionAudioVideo
	wasPlaying := audio != nil && !audio.Ended() && audio.Playing()
	wasHeld := a.player.fusionEngine != nil && a.player.fusionEngine.Holding()
	if a.player.fusionEngine != nil {
		// Clear any active rate correction or drift hold without resuming the
		// companion audio track while video is parked at terminal EOF.
		a.player.fusionEngine.HandleVideoEOF()
	}
	if audio != nil && !audio.Ended() && audio.Playing() {
		audio.Pause()
		wasPlaying = true
	}
	if audio != nil && a.player.playing && (wasPlaying || wasHeld) {
		ex.fusionAudioPausedAtVideoEOF = true
	}
}

func (a *app) stepPlayerEndLoop(ex *playerExtraState) (switched, replayed bool) {
	switch playerLoopMode(a.settings.loopMode) {
	case "single":
		if ex.singleLoopHandled && ex.singleLoopReqID == a.player.loadReqID {
			return false, false
		}
		ex.singleLoopHandled = true
		ex.singleLoopReqID = a.player.loadReqID
		a.player.pendingSeek = nil
		a.replayPlayerFromBeginning()
		return false, true
	case "list":
		if len(a.player.playlist) <= 1 || ex.listLoopReqID == a.player.loadReqID {
			return false, false
		}
		ex.listLoopReqID = a.player.loadReqID
		a.switchPlayerChannelInternal(1, false, true)
		return true, false
	}
	return false, false
}

// resetPlayerAudioTrackControls clears the audio-track selection and the saved
// per-channel target. Every failover candidate calls it before it prepares, so
// an alternate route never inherits an ordinal restored for another candidate.
func (a *app) resetPlayerAudioTrackControls() {
	a.player.audioTrackIdx = 0
	a.player.audioTrackExplicit = false
	a.player.audioTrackRestored = false
	a.player.audioTrackDesiredIdx = -1
	a.player.audioTrackDesiredSet = false
	a.playerExtra().audioTrackFromNative = false
}

// restorePersistedChannelAudioTrack re-applies the channel's saved audio track
// ordinal after the route controls were reset for a transition back to primary
// live playback. The restored preference is deliberately not marked explicit:
// native engines apply it live, while a relay open validates it against the
// stream's own track list before mapping it. Alternate routes, catch-up
// sessions and DLNA-received media keep the in-session choice instead.
func (a *app) restorePersistedChannelAudioTrack() {
	ch := a.player.channel
	if ch == nil || a.player.isDLNAReceived || a.player.lookback != nil || a.player.activeRoute != 0 {
		return
	}
	idx, ok := a.persistedChannelAudioTrack(ch.Key())
	if !ok || idx < 0 {
		return
	}
	a.player.audioTrackIdx = idx
	a.player.audioTrackExplicit = false
	a.player.audioTrackRestored = true
	a.player.audioTrackDesiredIdx = idx
	a.player.audioTrackDesiredSet = true
}

func (a *app) switchPlayerChannelInternal(delta int, fromKeyboard, isAutoFailover bool) {
	if len(a.player.playlist) <= 1 {
		return
	}
	if fromKeyboard && a.settings.switchReversal {
		delta = -delta
	}
	n := len(a.player.playlist)
	next := (a.player.playlistIdx + delta) % n
	if next < 0 {
		next += n
	}
	if !isAutoFailover {
		if next == a.player.playlistIdx {
			return
		}
		a.noteLaunchIntent()
		// A user channel switch starts a new selection for the opt-in aspect
		// fit.
		a.notePlayerChannelSelectionForFit()
	} else {
		// Automatic playlist advance (auto-play-next failover or list loop) is
		// not a user channel selection: retire any unconsumed pending fit from
		// the previous channel so restoring the window later cannot resize to
		// the automatically-started channel.
		a.consumePlayerChannelSelectionForFit()
	}
	a.setReceivedTransportState("STOPPED")
	a.supersedePendingDLNACast()
	if a.player.isDLNAReceived {
		a.restoreOrdinaryAudioFromDLNA()
	}
	a.saveActivePlaybackProgress()
	a.player.isDLNAReceived = false
	a.player.skipPlaybackProgress = false
	a.player.dlnaMediaGen = 0
	a.player.dlnaCommandSeq = 0
	a.clearLivePlayerEPG()
	a.cancelDLNADiscovery()

	a.player.playlistIdx = next
	trusted := a.playerExtra().playlistTrustedLocal
	a.player.trustedLocalFile = next < len(trusted) && trusted[next]
	if next < len(a.player.playlistConfigIDs) {
		a.player.configID = a.player.playlistConfigIDs[next]
	}
	a.player.channel = a.player.playlist[next].Clone()
	// The ephemeral browser handoff jar belongs to the channel it was captured
	// for; any channel change drops it immediately (A -> B -> A never reuses
	// it), including a switch to a distinct channel sharing the same stream URL.
	a.dropBrowserHandoffCookiesForChannelChange()
	a.player.activeRoute = 0
	a.player.lookback = nil
	a.player.playing = true
	a.resetPlayerRouteControls()
	a.resetPlayerSessionVideoControls()
	a.player.rateIdx = playerDefaultRateIdx
	a.restorePersistedChannelAudioTrack()
	a.playerExtra().seekDragging = false
	a.player.epgDiagOpen = false
	a.setPlayerWindowTitle(playerChannelWindowTitle(a.player.channel))
	a.player.dlnaModalOpen = false
	a.player.channelFilter = ""
	a.player.dlnaScanErr = ""
	if a.player.dlnaStatus.State == "" || a.player.dlnaStatus.State == dlna.CastIdle {
		a.player.dlnaStatus.Error = ""
		a.player.dlnaStatus.Warning = ""
		a.clearDLNACastSeekMetadata()
	}
	a.player.epgSelectedDay = ""
	a.resetPlayerEPGDateSelection()
	a.invalidateFusionOffsetCache()
	a.syncActiveRouteFusionOffset()
	a.resetPlaybackFallbackState()
	a.player.connectLatencyMs = 0
	a.player.volumePopoverOpen = false
	if !isAutoFailover {
		a.player.autoNextHops = 0
	}
	a.player.applyPreferences(a.settings)
	if !a.settings.videoEnhanceKeep {
		a.player.qualityEnhance = false
		a.player.frameInterp = false
	}
	if a.settings.autoRealtimeSubtitle && a.player.subtitleMode < 2 {
		if a.settings.enableSubTranslation {
			a.player.subtitleMode = 3
		} else {
			a.player.subtitleMode = 2
		}
	}
	a.recordPlayerChannelVisit(a.player.configID, a.player.channel)
	if !isAutoFailover {
		a.claimMainPlayerAudio()
	}
	route := a.player.activeRoute
	a.startPlayerPlayback()
	if a.isLiveUI() && a.player.loadErr == "" && a.player.activeRoute == route {
		a.loadPlayerEPGAsync()
	}
}

func (a *app) currentPlayerRoutes() []model.Channel {
	ch := a.player.channel
	if ch == nil {
		return nil
	}
	payload := ch[model.KeySubChannels]
	chPtr := reflect.ValueOf(ch).Pointer()
	ex := a.playerExtra()
	if ex.routesCachePayload == payload && ex.routesCachePtr == chPtr && ex.routesCache != nil {
		return ex.routesCache
	}
	subs := ch.SubChannels()
	routes := make([]model.Channel, 0, 1+len(subs))
	routes = append(routes, ch)
	routes = append(routes, subs...)
	ex.routesCachePayload = payload
	ex.routesCachePtr = chPtr
	ex.routesCache = routes
	return routes
}

func (a *app) activePlayerURL() string {
	routes := a.currentPlayerRoutes()
	if len(routes) == 0 {
		return ""
	}
	idx := a.player.activeRoute
	if idx < 0 || idx >= len(routes) {
		idx = 0
	}
	return channelRawURL(routes[idx])
}

func fixedPlayerAspectRatio(index int) float32 {
	switch index {
	case 1:
		return 16.0 / 9.0
	case 3:
		return 4.0 / 3.0
	default:
		return 0
	}
}

func fitPlayerAspect(width, height, ratio float32) (float32, float32) {
	width = min(width, height*ratio)
	return width, width / ratio
}

func playerAspectLabel(lang, raw string) string {
	switch raw {
	case "自适应":
		return i18n.T(lang, "自适应")
	case "铺满":
		return i18n.T(lang, "铺满")
	default:
		return raw
	}
}

// subtitleProviderOptions mirrors the Settings 翻译服务 list in its persisted
// Chinese spelling; only the display label is translated.
var subtitleProviderOptions = []string{"免费翻译（Edge 通道）", "微软", "谷歌", "DeepL", "腾讯", "MTranServer", "LLM"}

// playerASRModelLabel names the ASR model the active channel will use.
func (a *app) playerASRModelLabel() string {
	if override := a.channelASRModel(a.player.channel); override != "" {
		return asrDisplayNameForID(override)
	}
	if name := strings.TrimSpace(a.settings.asrModelName); name != "" {
		return name
	}
	return "跟随设置"
}

// applySubtitleMenuChange persists a subtitle setting chosen during playback and
// re-arms the live session so provider/target/model changes take effect without
// leaving the player. Sorted cue caches are invalidated through the translator
// config version, so already translated lines are re-translated.
func (a *app) applySubtitleMenuChange(pos time.Duration) {
	_ = a.persistUIState()
	a.syncSubtitleTranslator()
	a.playerExtra().subTransError = ""
	a.publishUI(changeSettings | changePlayerCaptions | changePlayerChrome)
	if a.hasImportedSubtitleCues() {
		return
	}
	if a.player.subtitleMode >= 2 {
		a.startCurrentLiveSubtitleSession(pos)
	} else if a.player.subtitleMode == 1 && a.activeNativeSurface() != nil &&
		a.embeddedSubtitleTrackCount() > 0 &&
		(a.player.subCues == nil || a.player.subFromEmbedded) {
		// A native engine renders an embedded track itself unless translation
		// needs the Go overlay; a translation toggle must re-pick the single
		// renderer so captions never double up or go missing. The track count
		// resolves through embeddedSubtitleTrackCount so an engine-discovered
		// track list counts even when ffprobe metrics are nil or shorter.
		a.stopPlayerSubtitles()
		playURL := a.activePlayerURL()
		if a.player.lookback != nil {
			playURL = a.player.lookback.CatchupURL
		}
		target, ua, hdrs, pURL, _ := a.currentSubtitleStreamTarget(playURL, false)
		a.extractEmbeddedSubtitlesAsync(target, ua, hdrs, pURL, a.player.subTrackIdx, a.player.loadReqID, a.player.subGen)
	} else if a.player.subtitleMode == 1 && a.player.subCues != nil {
		// Embedded cues translate lazily on the next visible line; clearing the
		// retry memo makes that happen immediately for the current cue.
		a.player.lastCueAttempt = subtitle.Cue{}
		a.player.lastCueTriedAt = time.Time{}
	}
}

func (a *app) hasImportedSubtitleCues() bool {
	return len(a.player.subCues) > 0 && !a.player.subFromEmbedded
}

// setSubtitleTranslationMode applies 双语 / 仅译文 from the player menu.
func (a *app) setSubtitleTranslationMode(mode string, pos time.Duration) {
	a.settings.subTranslationMode = mode
	if a.settings.enableSubTranslation && a.player.subtitleMode != 2 {
		// Translation is already active: switching 双语 / 仅译文 only changes
		// how existing cues render, so keep cached cue and live translations
		// intact instead of resetting the translator or live session.
		_ = a.persistUIState()
		a.publishUI(changeSettings | changePlayerCaptions | changePlayerChrome)
		return
	}
	a.setSubtitleTranslationEnabled(true, pos)
}

// setSubtitleTranslationEnabled turns translation off (关闭) from the player
// menu, degrading a bilingual ASR session to plain realtime captions.
func (a *app) setSubtitleTranslationEnabled(enabled bool, pos time.Duration) {
	a.settings.enableSubTranslation = enabled
	if !enabled && a.player.subtitleMode == 3 {
		if a.hasImportedSubtitleCues() {
			a.player.subtitleMode = 1
		} else {
			a.player.subtitleMode = 2
		}
	}
	if enabled && a.player.subtitleMode == 2 {
		a.player.subtitleMode = 3
	}
	a.applySubtitleMenuChange(pos)
}

func (a *app) playerSubtitleLabel() string {
	tr := func(s string) string { return i18n.T(a.settings.language, s) }
	switch a.player.subtitleMode {
	case 1:
		return tr("字幕: 自动")
	case 2:
		return tr("字幕: 实时")
	case 3:
		return tr("字幕: 双语")
	default:
		return tr("字幕")
	}
}

func formatMediaDuration(d time.Duration) string {
	var buf [16]byte
	return string(appendMediaDuration(buf[:0], d))
}

func formatMediaTimeReadout(pos, duration time.Duration) string {
	var buf [40]byte
	text := appendMediaDuration(buf[:0], pos)
	text = append(text, " / "...)
	return string(appendMediaDuration(text, duration))
}

func appendMediaDuration(dst []byte, d time.Duration) []byte {
	secs := int64(max(0, d.Seconds()))
	hours := secs / 3600
	minutes := secs % 3600 / 60
	seconds := secs % 60
	if hours > 0 {
		dst = strconv.AppendInt(dst, hours, 10)
		dst = append(dst, ':')
	}
	return append(dst, byte('0'+minutes/10), byte('0'+minutes%10), ':',
		byte('0'+seconds/10), byte('0'+seconds%10))
}

func (a *app) isPlayerAtReplayableEOF() bool {
	if a.activePlayerEnded() {
		return true
	}
	if !a.player.playing {
		if dur := a.effectivePlayerDuration(); dur > 0 && a.currentPlayerPosition() >= dur {
			return true
		}
	}
	return false
}

func (a *app) togglePlayerPlayPause() {
	if a.player.channel == nil || !a.player.sessionActive {
		return
	}
	if a.player.loadErr != "" && !a.player.loading {
		a.reconnectPlayerPlayback()
		return
	}
	if a.isPlayerAtReplayableEOF() {
		a.performPlayerTransportAction(playerTransportReplay)
		return
	}
	a.setPlayerPlaying(!a.player.playing)
	if a.player.playing {
		a.setReceivedTransportState("PLAYING")
	} else {
		a.setReceivedTransportState("PAUSED_PLAYBACK")
	}
}

func (a *app) captionCaptureFollowsTransport() bool {
	return a.player.subtitleMode >= 2 && len(a.player.subCues) == 0
}

func (a *app) setPlayerPlaying(playing bool) {
	// Play during the settle delay takes over wake's reconnect immediately.
	// The old live decoder or its queued startup result may already be gone.
	if a.playerWakeReconnectPending() {
		if playing {
			a.reconnectDesktopPlayer(true)
			return
		}
		a.playerExtra().playbackRecoveryDeferred = true
	}
	a.cancelDesktopPlaybackResume()
	wasPlaying := a.player.playing
	a.player.playing = playing
	if !playing {
		a.syncDesktopDisplayAwake()
	}
	// An explicit play/pause supersedes the FusionSync dual-ready startup gate:
	// the user's intent wins over waiting for the audio side to report ready.
	ex := a.playerExtra()
	ex.fusionSyncHoldActive = false
	ex.fusionAudioPausedAtVideoEOF = false
	ex.nativePausedBeforeBuffering = false
	if playing {
		a.notePlayerInteraction()
		if a.playerExtra().playbackRecoveryDeferred {
			a.reconnectDesktopPlayer(true)
			return
		}
		a.claimMainPlayerAudio()
	}
	captureFollowsPlayback := a.captionCaptureFollowsTransport()
	if a.hasCurrentAttachedVideo() {
		if playing {
			pos := a.currentPlayerPosition()
			ended := a.player.video.Ended() || a.desktopPlayerEnded()
			if ended {
				pos = 0
				if !a.player.video.Ended() {
					a.player.video.Seek(0)
				}
			}
			if a.player.fusionEngine != nil {
				a.player.fusionEngine.SetTransportPlaying(true)
			}
			a.player.video.Play()
			if a.player.fusionAudioVideo != nil {
				if ended {
					a.player.fusionAudioVideo.Seek(a.fusionAudioPosition(0))
				}
				if ended || (!a.player.fusionAudioVideo.Ended() && !fusionAudioDurationElapsed(a.player.fusionAudioVideo) && !ex.fusionAudioStoppedAtEOF) {
					a.player.fusionAudioVideo.Play()
					ex.fusionAudioStoppedAtEOF = false
				}
			}
			if captureFollowsPlayback &&
				(!wasPlaying || ended || a.player.subSession == nil) {
				a.startCurrentLiveSubtitleSession(pos)
			}
		} else {
			if a.player.fusionEngine != nil {
				a.player.fusionEngine.SetTransportPlaying(false)
			}
			a.player.video.Pause()
			if a.player.fusionAudioVideo != nil {
				a.player.fusionAudioVideo.Pause()
			}
			a.saveActivePlaybackProgress()
		}
	} else if surf := a.activeNativeSurface(); surf != nil {
		if playing {
			pos := a.currentPlayerPosition()
			ended := a.activePlayerEnded()
			if ended {
				pos = 0
			}
			surf.Play()
			if captureFollowsPlayback &&
				(!wasPlaying || ended || a.player.subSession == nil) {
				a.startCurrentLiveSubtitleSession(pos)
			}
		} else {
			surf.Pause()
			a.saveActivePlaybackProgress()
		}
	}
	if !playing && captureFollowsPlayback {
		a.stopLiveASRCapture(false)
	}
	a.syncDesktopPlaybackState()
}

func (a *app) currentPlayerPosition() time.Duration {
	return a.currentPlayerPositionAt(time.Now())
}

func (a *app) currentPlayerPositionAt(now time.Time) time.Duration {
	seek := a.player.pendingSeek
	var pos time.Duration
	switch {
	case a.hasCurrentAttachedVideo():
		pos = a.player.video.Position()
	case a.hasNativePlayer():
		pos = a.activePlayerPosition()
	default:
		if seek != nil {
			return seek.target
		}
		return 0
	}
	if seek == nil {
		return pos
	}
	if seek.probeHoldExpired(now) {
		// The initial HLS probe never resolved a playable duration. Release the
		// deferred seek here as well as in applyPlayerSeek: an engine that
		// suppresses unchanged paused snapshots may never trigger another
		// apply while the seekbar stays pinned.
		a.clearRejectedPendingSeek(seek)
		return pos
	}
	if !seek.reached(pos, now) {
		return seek.target
	}
	dur := a.effectivePlayerDuration()
	if seek.timedOut(now) || seek.duration <= 0 || dur > 0 {
		if a.player.knownDuration <= 0 && dur > 0 {
			a.player.knownDuration = dur
		}
		if seek.from < pos && pos < seek.target {
			a.player.videoStartPos = pos
		}
		a.player.pendingSeek = nil
		if dur > 0 {
			a.player.seekPos = min(1, max(0, pos.Seconds()/dur.Seconds()))
		} else {
			a.player.seekPos = 0
		}
	}
	return pos
}

func nativeSnapshotCanSeek(snap player.BackendSnapshot) bool {
	if nativeSnapshotReady(snap) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(snap.State), "ended")
}

func (a *app) queuePlayerSeek(pos time.Duration) {
	a.player.pendingSeek = &playbackSeek{target: max(0, pos), needsApply: true}
	a.player.appliedResume = true
}

func (a *app) fusionAudioPosition(videoPos time.Duration) time.Duration {
	if engine := a.player.fusionEngine; engine != nil {
		return engine.TargetAudioPosition(videoPos)
	}
	offsetMs := a.player.audioOffsetM
	if a.settings.homePodMode {
		offsetMs -= player.HomePodAudioDelayCompensationMs
	}
	return max(0, videoPos-time.Duration(offsetMs)*time.Millisecond)
}

func (a *app) liveASRPlaybackOffsets(videoPos time.Duration, finite bool) (audioStart, captionOffset time.Duration) {
	if !finite {
		return 0, 0
	}
	audioStart = videoPos
	if a.player.fusionAudioVideo != nil {
		audioStart = a.fusionAudioPosition(videoPos)
	}
	return audioStart, videoPos - audioStart
}

func (a *app) clearRejectedPendingSeek(seek *playbackSeek) {
	if a.player.pendingSeek == seek {
		a.player.pendingSeek = nil
	}
	if dur := a.effectivePlayerDuration(); dur > 0 {
		pos := a.activePlayerPosition()
		if a.hasCurrentAttachedVideo() {
			pos = a.player.video.Position()
		}
		a.player.seekPos = min(1, max(0, pos.Seconds()/dur.Seconds()))
	} else {
		a.player.seekPos = 0
	}
}

var resumeVideoPlayer = func(vp *ui.VideoPlayer) {
	vp.Play()
}

func fusionAudioDurationElapsed(vp *ui.VideoPlayer) bool {
	if vp == nil || vp.Err() != nil || vp.Buffering() {
		return false
	}
	return videoDurationElapsedAt(vp.Position(), vp.Duration())
}

func videoTargetWithinDuration(vp *ui.VideoPlayer, target time.Duration) bool {
	if vp == nil || vp.Ended() {
		return false
	}
	return !videoDurationElapsedAt(target, vp.Duration())
}

func (a *app) applyPlayerSeek(seek *playbackSeek, dur time.Duration) {
	if seek == nil {
		return
	}
	if seek.probeHoldExpired(time.Now()) {
		// Checked before any engine branch: a cached duration must not let an
		// expired probe-deferred seek slip through to the backend, whether the
		// probe is still checking or its callback arrives late.
		a.clearRejectedPendingSeek(seek)
		return
	}
	if dur > 0 {
		seek.duration = dur
	} else {
		dur = seek.duration
	}
	if dur > 0 {
		seek.target = min(seek.target, dur)
		a.player.seekPos = seek.target.Seconds() / dur.Seconds()
	} else {
		a.player.seekPos = 0
	}
	if a.hasCurrentAttachedVideo() {
		if a.player.video.Err() != nil {
			a.clearRejectedPendingSeek(seek)
			return
		}
		// The system decoder may ignore a seek until its item is ready.
		if !a.player.video.Ready() && !a.player.video.Ended() {
			return
		}
		if dur <= 0 && !a.isCurrentMediaFinite(0) && !a.isCurrentDLNAReceivedMedia() {
			a.clearRejectedPendingSeek(seek)
			return
		}
		ex := a.playerExtra()
		video := a.player.video
		audio := a.player.fusionAudioVideo
		wasVideoEnded := video.Ended() ||
			(a.isCurrentMediaFinite(dur) && relayVideoDurationElapsed(video)) ||
			ex.fusionAudioPausedAtVideoEOF
		wasAudioStopped := audio != nil && (audio.Ended() ||
			fusionAudioDurationElapsed(audio) ||
			ex.fusionAudioPausedAtVideoEOF ||
			ex.fusionAudioStoppedAtEOF ||
			!audio.Playing())
		seek.from = video.Position()
		a.player.videoStartPos = seek.target
		video.Seek(seek.target)
		var audioTarget time.Duration
		if audio != nil {
			audioTarget = a.fusionAudioPosition(seek.target)
			audio.Seek(audioTarget)
		}
		videoWithin := videoTargetWithinDuration(video, seek.target)
		audioWithin := audio != nil && videoTargetWithinDuration(audio, audioTarget)
		if audio != nil {
			if audioWithin {
				ex.fusionAudioStoppedAtEOF = false
			} else if wasAudioStopped || audio.Ended() || fusionAudioDurationElapsed(audio) {
				// Seeking to or past a shorter companion audio track's end leaves
				// macOS AVFoundation paused at EOF while clearing MyGo's cached
				// Ended() state. Remember that audio still needs Play() once a
				// later seek brings the playhead back within the audio track.
				ex.fusionAudioStoppedAtEOF = true
			}
		}
		if a.player.playing && !ex.fusionSyncHoldActive && videoWithin {
			ex.fusionAudioPausedAtVideoEOF = false
			if wasVideoEnded {
				resumeVideoPlayer(video)
			}
			if audioWithin && (wasVideoEnded || wasAudioStopped) {
				resumeVideoPlayer(audio)
			}
		}
	} else if surf := a.activeNativeSurface(); surf != nil {
		if strings.EqualFold(strings.TrimSpace(a.player.nativeSnap.State), "failed") || a.player.loadErr != "" {
			a.clearRejectedPendingSeek(seek)
			return
		}
		ex := a.playerExtra()
		if ex.nativeHLS == nativeHLSChecking || (dur <= 0 && ex.nativeHLSProbe != nil) {
			// Keep needsApply set while the initial HLS liveness probe is
			// scheduled (the engine has not reported a duration yet, so the
			// probe has not started) or in flight. A paused or playing snapshot
			// with dur == 0 must not discard a seek queued for an unclassified
			// HLS VOD: the probe callback applies it once classification
			// resolves VOD/Unknown, and clears it when Live. A probe that never
			// runs (no duration ever arrives) is bounded so the seek cannot pin
			// the seekbar forever.
			if seek.deferredAt.IsZero() {
				seek.deferredAt = time.Now()
			}
			if time.Since(seek.deferredAt) < nativeHLSProbeSeekHoldTimeout {
				return
			}
			// Deadline reached without a classification: fall through to the
			// normal zero-duration rejection below.
		}
		if ex.nativeHLS == nativeHLSLive {
			a.clearRejectedPendingSeek(seek)
			return
		}
		seek.from = a.activePlayerPosition()
		a.player.videoStartPos = seek.target
		// A native engine silently drops a seek issued before it decoded its
		// first frame: libmpv has no file loaded yet, and KSPlayer/AVPlayer
		// guard select/seek on isReadyToPlay. Forwarding it anyway used to
		// clear needsApply, so a resume or restart seek queued at open time was
		// lost and playback started at 00:00 — while the pending seek kept
		// currentPlayerPosition pinned, freezing the seekbar and the captions
		// on a position the engine never reached. Keeping needsApply set defers
		// the seek to the first ready snapshot (applyNativeSnapshot applies it
		// there), and currentPlayerPosition keeps reporting the target in the
		// meantime instead of the engine's stale playhead.
		// An ended native backend (e.g. libmpv with keep-open=yes) can accept
		// a seek directly, so nativeSnapshotCanSeek permits "ended" too.
		if !nativeSnapshotCanSeek(a.player.nativeSnap) {
			return
		}
		if dur <= 0 && !a.isCurrentMediaFinite(0) && !a.isCurrentDLNAReceivedMedia() {
			// A DLNA renderer's SOAP Seek was already accepted and published, so
			// an attached received stream must forward the target even before its
			// local duration is known. Known-live native HLS is still rejected by
			// nativeHLSHidesDuration above.
			a.clearRejectedPendingSeek(seek)
			return
		}
		surf.Seek(seek.target.Seconds())
	} else {
		return
	}
	seek.appliedAt = time.Now()
	seek.needsApply = false
}

func (a *app) seekPlayerTo(pos, dur time.Duration) {
	a.clearPlayerABLoopOutside(pos)
	a.seekPlayer(pos, dur, true)
}

// A user seek outside the armed range exits the loop. Internal loop seeks
// use seekPlayer directly.
func (a *app) clearPlayerABLoopOutside(pos time.Duration) {
	ex := a.playerExtra()
	sec := pos.Seconds()
	if playerABLoopArmed(ex.abLoopA, ex.abLoopB) && (sec < ex.abLoopA || sec > ex.abLoopB) {
		a.applyPlayerABLoop(-1, -1)
	}
}

func (a *app) resumeSavedPlayback(pos, dur time.Duration, ready bool) time.Duration {
	if a.player.appliedResume || a.player.resumeSec <= 2 || !ready || a.nativeLoadKind() == nativeLoadLive {
		// A live window has no saved position: a checkpoint left over from an
		// earlier VOD play of the same channel must never seek the live feed.
		return pos
	}
	if a.player.resumeSec >= dur.Seconds()-5 {
		a.player.appliedResume = true
		return pos
	}
	resumePos := time.Duration(a.player.resumeSec * float64(time.Second))
	a.seekPlayerTo(resumePos, dur)
	a.player.statusHint = a.trPlayer("已从上次位置继续播放 (") + formatMediaDuration(resumePos) + ")"
	return resumePos
}

func (a *app) seekPlayer(pos, dur time.Duration, local bool) {
	// A seek queued while the engine is still loading must survive: applyPlayerSeek
	// defers it until readiness and only rejects a live seek once the engine can
	// actually honour it. Rejecting here dropped resume/restart and DLNA renderer
	// seeks that were issued before the local duration became known (Round70).
	a.queuePlayerSeek(pos)
	seek := a.player.pendingSeek
	a.applyPlayerSeek(seek, dur)
	if a.player.pendingSeek != seek {
		return
	}
	if a.isCurrentDLNAReceivedMedia() {
		if local {
			mediaGen := a.player.dlnaMediaGen
			if mediaGen != 0 && a.dlnaRecv != nil {
				a.dlnaRecv.SetPositionForMediaWithHook(mediaGen, seek.target, func() {
					a.dlnaPositionMu.Lock()
					defer a.dlnaPositionMu.Unlock()
					if mediaGen != a.dlnaActiveMediaGen {
						return
					}
					a.dlnaSeekSeq++
					a.dlnaPosNano.Store(int64(seek.target))
					a.dlnaPosKnown.Store(true)
					if dur > 0 {
						a.dlnaDurNano.Store(int64(dur))
					}
				})
			}
		} else {
			a.reportDLNAReceivedPosition(seek.target, dur)
		}
	}
	if a.isCurrentMediaFinite(dur) {
		a.player.subLiveLines = nil
		// While the seek slider is held, live seeks fire every 150 ms; each
		// would tear down and respawn the FFmpeg ASR capture. The release
		// commit (seekDragging already false) restarts it exactly once.
		if a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 && !a.playerExtra().seekDragging {
			if a.player.playing {
				a.startCurrentLiveSubtitleSession(seek.target)
			} else {
				a.stopLiveASRCapture(true)
			}
		}
	}
	a.publishDesktopNowPlaying(true)
	if s := a.desktopMediaPower(); s != nil && a.hiddenPlayerRelayPollCandidate(s) && a.desktopPlayerEnded() {
		a.pollHiddenPlayerRelayTerminal()
		a.publishDesktopNowPlaying(true)
	}
	a.syncDesktopDisplayAwake()
}

var (
	aptvCoral = s.Hex("#FF2D55")
	// aptvBoostAmber marks the 100%-200% volume boost range and the A-B loop
	// markers, so neither reads as the ordinary coral playback accent.
	aptvBoostAmber = s.Hex("#F59E0B")
	// Unified smoked Liquid Glass tokens shared by the top toolbar, Channel Info HUD,
	// bottom 3-pill dock, and volume capsule. Paired with soft top/bottom cinema
	// scrims so white ink stays WCAG-legible over bright frames without heavy black slabs.
	aptvCinemaGlassFill   = s.RGBA(14, 16, 22, 0.56)
	aptvCinemaGlassBorder = s.RGBA(255, 255, 255, 0.14)
	aptvGlassTint         = s.RGBA(14, 16, 22, 0.56)
)

const (
	playerDockIconSize = 30
	playerRightPillGap = 2
	playerRightPillPad = 5
)

// trPlayer localizes a player string into the current UI language. Player
// status and error values are built by background code that has no Context, so
// they must be translated where they are composed: a Chinese prefix glued to a
// dynamic value can never match a dictionary key at render time.
func (a *app) trPlayer(s string) string {
	return i18n.T(a.settings.language, s)
}

// playerClosingQuote returns the mark that closes the quote the localized
// prefix opens. Some notices are dictionary fragments that end on the opening
// mark the locale chose ("已在 IINA 中打开「" → "Opened in IINA “"), so their
// partner must follow that mark instead of assuming the Chinese 」: an English
// user otherwise reads Opened in IINA “Channel」. An unknown opening mark closes
// with nothing rather than with a mismatched glyph.
func playerClosingQuote(opening string) string {
	switch {
	case strings.HasSuffix(opening, "「"):
		return "」"
	case strings.HasSuffix(opening, "“"):
		return "”"
	case strings.HasSuffix(opening, "„"):
		return "“"
	case strings.HasSuffix(opening, "« "):
		return " »"
	case strings.HasSuffix(opening, "«"):
		return "»"
	case strings.HasSuffix(opening, "\""):
		return "\""
	}
	return ""
}

// playerDisclosureChevron returns the chevron that points the way a disclosure
// control opens in the reading direction of the element being built: forward is
// left in an Arabic (RTL) window, so the affordance never points backwards.
// aptvSliderMarks decorates the glass slider track. Unity is the 0..1 position
// of the 100% volume tick (0 disables it); ABStart/ABEnd/ABDuration draw the
// A-B loop band and ticks on the seek track.
type aptvSliderMarks struct {
	Unity      float64
	ABStart    float64
	ABEnd      float64
	ABDuration float64
}

// topBarIcon builds one transparent titlebar icon button. Its coral ink and
// highlight follow active live, and hover uses the native state so the chrome
// is never remounted for a pointer move.
func (m *playerMount) topBarIcon(key string, svg *ui.SVG, label string, active func() bool) ui.Element {
	b := ui.ButtonBase().Key(key).Style(
		s.Width(26), s.Height(22), s.Radius(11), s.Align(s.Center), s.Justify(s.Center), s.Cursor(s.CursorPointer),
		s.Hover(s.Background(s.RGBA(255, 255, 255, 0.14))),
		s.Dynamic(func() s.Attr {
			if active() {
				return s.Background(s.RGBA(255, 45, 85, 0.22))
			}
			return s.Attr{}
		}),
	).Label(label).Tooltip(label)
	b.Children(func() {
		ui.Icon(svg).Style(s.FontSize(13.5), s.TextColor(func() s.Color {
			if active() {
				return aptvCoral
			}
			return s.RGBA(255, 255, 255, 0.88)
		}))
	})
	return b
}

// glassIcon builds one smoked-glass dock icon button with an optional second
// accessible label and active highlight.
func (m *playerMount) glassIcon(key string, svg *ui.SVG, primaryLabel string, secondaryLabel func() string, tooltip string, active func() bool) ui.Element {
	return m.glassIconSVG(key, func() *ui.SVG { return svg }, primaryLabel, secondaryLabel, tooltip, active)
}

// glassIconSVG is glassIcon with a bound icon, so a value the chrome binds (the
// mute state's volume glyph) changes in place instead of remounting the dock.
func (m *playerMount) glassIconSVG(key string, svg func() *ui.SVG, primaryLabel string, secondaryLabel func() string, tooltip string, active func() bool) ui.Element {
	b := ui.ButtonBase()
	if key != "" {
		b.Key(key)
	}
	b.Style(
		s.Width(playerDockIconSize), s.Height(playerDockIconSize), s.Radius(15),
		s.Align(s.Center), s.Justify(s.Center), s.Cursor(s.CursorPointer),
		s.Hover(s.Background(s.RGBA(255, 255, 255, 0.14))),
		s.Dynamic(func() s.Attr {
			if active != nil && active() {
				return s.Background(aptvCoral.Alpha(0.24))
			}
			return s.Attr{}
		}),
	).Label(primaryLabel)
	if tooltip != "" {
		b.Tooltip(tooltip)
	}
	b.Children(func() {
		ic := ui.Icon(svg).Style(s.FontSize(15.5), s.TextColor(func() s.Color {
			if active != nil && active() {
				return aptvCoral
			}
			return s.RGBA(255, 255, 255, 0.92)
		}))
		if secondaryLabel != nil {
			ic.Label(secondaryLabel)
		}
	})
	return b
}

// cinemaActionPill builds one compact cinema action pill. The pressed and hover
// shades are style states, so the pill keeps its look without a remount.
func playerCinemaActionPill(label string, primary bool, onTap func()) ui.Element {
	b := ui.ButtonBase().Style(
		s.Direction(s.Horizontal), s.Align(s.Center), s.Justify(s.Center),
		s.Padding(8, 16), s.Radius(18), s.Cursor(s.CursorPointer),
	).Label(label)
	if primary {
		b.Style(
			s.Background(s.Hex("#D11F46")),
			s.Hover(s.Background(s.Hex("#DD2B50"))),
			s.Pressed(s.Background(s.Hex("#A81738"))),
		)
	} else {
		b.Style(
			s.Background(s.RGBA(255, 255, 255, 0.11)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.18)),
			s.Hover(s.Background(s.RGBA(255, 255, 255, 0.18)), s.BorderColor(s.RGBA(255, 255, 255, 0.24))),
			s.Pressed(s.Background(s.RGBA(255, 255, 255, 0.24)), s.BorderColor(s.RGBA(255, 255, 255, 0.28))),
		)
	}
	b.OnClick(onTap)
	b.Children(func() {
		ui.Text(label).Style(s.FontSize(13), s.FontWeight(500), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
	})
	return b
}

// playerCinemaTogglePill is playerCinemaActionPill with a bound active state:
// the rotate/flip toggles in the picture-adjust card repaint in place when the
// transform changes instead of waiting for the card to remount.
func playerCinemaTogglePill(label string, active func() bool, onTap func()) ui.Element {
	b := ui.ButtonBase().Style(
		s.Direction(s.Horizontal), s.Align(s.Center), s.Justify(s.Center),
		s.Padding(6, 10), s.Radius(18), s.Cursor(s.CursorPointer),
		s.Background(s.RGBA(255, 255, 255, 0.11)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.18)),
		s.Hover(s.Background(s.RGBA(255, 255, 255, 0.18)), s.BorderColor(s.RGBA(255, 255, 255, 0.24))),
		s.Pressed(s.Background(s.RGBA(255, 255, 255, 0.24)), s.BorderColor(s.RGBA(255, 255, 255, 0.28))),
		s.Dynamic(func() s.Attr {
			if active != nil && active() {
				return s.Background(aptvCoral.Alpha(0.28))
			}
			return s.Attr{}
		}),
	).Label(label)
	b.OnClick(func() {
		if onTap != nil {
			onTap()
		}
	})
	b.Children(func() {
		ui.Text(label).Style(s.FontSize(13), s.FontWeight(500), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
	})
	return b
}

// playerCinemaBluePill builds one small blue action pill (返回直播 and the
// FusionSync save action).
func playerCinemaBluePill(label string, active, disabled bool, onTap func()) ui.Element {
	cursor := s.CursorPointer
	fill := s.RGBA(255, 255, 255, 0.10)
	ink := s.Hex("#FFFFFF")
	switch {
	case disabled:
		cursor = s.CursorDefault
		fill = s.RGBA(255, 255, 255, 0.06)
		ink = ink.Alpha(0.65)
	case active:
		fill = s.Hex("#2563EB")
	}
	hoverFill := s.RGBA(255, 255, 255, 0.18)
	if disabled {
		hoverFill = s.RGBA(255, 255, 255, 0.06)
	} else if active {
		hoverFill = s.Hex("#3B82F6")
	}
	btn := ui.ButtonBase().Style(
		s.Height(22), s.Padding(0, 9), s.Radius(11), s.Align(s.Center), s.Justify(s.Center),
		s.Cursor(cursor), s.Background(fill),
		s.Hover(s.Background(hoverFill)),
	).Label(label).Disabled(disabled)
	btn.OnClick(func() {
		if !disabled && onTap != nil {
			onTap()
		}
	})
	btn.Children(func() {
		ui.Text(label).Style(s.FontSize(11.5), s.FontWeight(500), s.TextColor(ink), s.SingleLine(true))
	})
	return btn
}

// glassSlider builds one custom-painted player slider: a coral track with the
// optional 100% unity tick and A-B loop band. The slider writes value directly;
// callers commit user changes by comparing it with the model.
func (m *playerMount) glassSlider(value *ui.Signal[float64], lo, hi float64, label, tooltip string, marks *ui.Signal[aptvSliderMarks]) (ui.Element, *ui.Signal[bool]) {
	const trackPad = float32(4)
	const thumbW = float32(16)
	const thumbH = float32(12)
	hot := ui.NewSignal(false)
	pressed := ui.NewSignal(false)
	slider := ui.SliderBase(value, lo, hi).Style(
		s.Height(24), s.Padding(0, trackPad, 0, trackPad), s.Width(s.Fill), s.Cursor(s.CursorPointer),
	).Label(label).Direction(ui.LeftToRight)
	if tooltip != "" {
		slider.Tooltip(tooltip)
	}
	slider.OnHover(hot.Set)
	slider.OnPress(pressed.Set)
	slider.Draw(func(pt *ui.Painter, r ui.Rect) {
		frac := float32(0)
		if hi > lo {
			frac = float32(polishClamp01((value.Peek() - lo) / (hi - lo)))
		}
		ms := aptvSliderMarks{}
		if marks != nil {
			ms = marks.Peek()
		}
		pressing := pressed.Peek()
		x0 := r.X + trackPad
		w := max(float32(0), r.W-2*trackPad)
		cy := r.Y + r.H/2
		x := x0 + w*frac
		pt.Fill(ui.Rect{X: x0, Y: cy - 2, W: w, H: 4}, s.RGBA(255, 255, 255, 0.28), 2)
		if fillW := x - x0; fillW > 0 {
			unity := float32(ms.Unity)
			if unity <= 0 || unity >= 1 {
				unity = 0
			}
			if unity > 0 && frac > unity {
				pt.Fill(ui.Rect{X: x0, Y: cy - 2, W: w * unity, H: 4}, aptvCoral, 2)
				pt.Fill(ui.Rect{X: x0 + w*unity, Y: cy - 2, W: fillW - w*unity, H: 4}, aptvBoostAmber, 2)
			} else {
				pt.Fill(ui.Rect{X: x0, Y: cy - 2, W: fillW, H: 4}, aptvCoral, 2)
			}
		}
		if unity := float32(ms.Unity); unity > 0 && unity < 1 {
			xu := x0 + w*unity
			pt.Fill(ui.Rect{X: xu - 0.75, Y: cy - 6, W: 1.5, H: 12}, s.RGBA(255, 255, 255, 0.72), 0.75)
		}
		if ms.ABDuration > 0 && ms.ABEnd > ms.ABStart {
			aFrac := float32(polishClamp01(ms.ABStart / ms.ABDuration))
			bFrac := float32(polishClamp01(ms.ABEnd / ms.ABDuration))
			if bFrac > aFrac {
				pt.Fill(ui.Rect{X: x0 + w*aFrac, Y: cy - 3, W: w * (bFrac - aFrac), H: 6}, aptvBoostAmber.Alpha(0.28), 3)
			}
			for _, f := range []float32{aFrac, bFrac} {
				pt.Fill(ui.Rect{X: x0 + w*f - 1, Y: cy - 6, W: 2, H: 12}, aptvBoostAmber, 1)
			}
		}
		tw, th := thumbW, thumbH
		if hot.Peek() || pressing {
			tw += 2
			th += 1
		}
		tx := max(r.X, min(r.X+r.W-tw, x-tw/2))
		pt.Fill(ui.Rect{X: tx, Y: cy - th/2, W: tw, H: th}, s.Hex("#FFFFFF"), th/2)
	})
	ui.Effect(func() {
		value.Get()
		hot.Get()
		pressed.Get()
		if marks != nil {
			marks.Get()
		}
		slider.Repaint()
	})
	return slider, pressed
}

// phaseBadgeLabel returns the live/回看/本地播放/点播 pill label for the center
// transport capsule.
func (a *app) playerPhaseBadge() (label string, nonLive bool) {
	localPlay := a.player.isLocalFile
	vodPlay := false
	if !localPlay && a.player.lookback == nil {
		if routeCh := a.activeRouteChannel(); routeCh != nil && routeCh.IsMediaVOD() {
			vodPlay = true
		}
	}
	nonLive = localPlay || vodPlay
	label = a.trPlayer("直播")
	if a.player.lookback != nil {
		label = a.trPlayer("回看")
	} else if localPlay {
		label = a.trPlayer("本地播放")
	} else if vodPlay {
		label = a.trPlayer("点播")
	}
	return label, nonLive
}

// playerTransportAction is what the primary transport control does when the
// user activates it. It changes with the session state so the round Play button
// never lies: a failed channel offers reconnect, an ended programme replays.
type playerTransportAction int

const (
	playerTransportPlayPause playerTransportAction = iota
	playerTransportRetry
	playerTransportReplay
	playerTransportBusy
)

// playerTransportStateInfo is the icon + label + action triple shared by the
// bottom-left transport pill and the canvas context menu.
type playerTransportStateInfo struct {
	icon   *ui.SVG
	label  string
	action playerTransportAction
}

// playerTransportState derives the transport control's meaning from the
// current session: error → reconnect, ended → replay, loading/buffering →
// busy spinner, otherwise play/pause.
func (a *app) playerTransportState(tr func(string) string) playerTransportStateInfo {
	if a.player.loadErr != "" {
		return playerTransportStateInfo{icon: lucide.RotateCcw(), label: tr("重新连接"), action: playerTransportRetry}
	}
	if a.isPlayerAtReplayableEOF() {
		return playerTransportStateInfo{icon: lucide.RotateCcw(), label: tr("立即播放"), action: playerTransportReplay}
	}
	if (!a.activePlayerReady() || a.activePlayerBuffering()) && a.player.loading {
		return playerTransportStateInfo{icon: lucide.LoaderCircle(), label: tr("正在缓冲..."), action: playerTransportBusy}
	}
	if a.player.playing {
		return playerTransportStateInfo{icon: lucide.Pause(), label: tr("暂停"), action: playerTransportPlayPause}
	}
	return playerTransportStateInfo{icon: lucide.Play(), label: tr("播放"), action: playerTransportPlayPause}
}

// performPlayerTransportAction runs the transport control's current meaning.
func (a *app) performPlayerTransportAction(action playerTransportAction) {
	switch action {
	case playerTransportRetry:
		a.reconnectPlayerPlayback()
	case playerTransportReplay:
		a.replayPlayerFromBeginning()
	case playerTransportBusy:
		a.togglePlayerPlayPause()
	default:
		a.togglePlayerPlayPause()
	}
}

func (a *app) replayPlayerFromBeginning() {
	dur := a.effectivePlayerDuration()
	if surf := a.activeNativeSurface(); surf != nil {
		if dur > 0 {
			a.seekPlayerTo(0, dur)
		} else if a.activePlayerEnded() {
			surf.Seek(0)
		}
		if surf.BackendKind() == backendKindLibmpv && a.activePlayerEnded() {
			ex := a.playerExtra()
			ex.libmpvReplayPendingReqID = a.player.loadReqID
			ex.libmpvReplayAt = time.Now()
		}
		a.setPlayerPlaying(true)
		a.setReceivedTransportState("PLAYING")
		return
	}
	if dur > 0 {
		a.seekPlayerTo(0, dur)
	} else if a.hasCurrentAttachedVideo() && (a.player.video.Ended() || a.desktopPlayerEnded()) {
		a.player.video.Seek(0)
		if a.player.fusionAudioVideo != nil {
			a.player.fusionAudioVideo.Seek(a.fusionAudioPosition(0))
		}
	}
	a.setPlayerPlaying(true)
	a.setReceivedTransportState("PLAYING")
}

// retryWithEnhancedEngine reconnects through the FFmpeg enhanced engine. After
// 自动 2 already fell back from Enhanced to the system player — or the compat
// pass was exhausted — the retry escalates straight to compat transcoding
// instead of repeating the engine that just failed.
func (a *app) retryWithEnhancedEngine() {
	a.claimMainPlayerAudio()
	if a.player.triedEnhancedFallback || a.player.compatTranscodeExhausted ||
		(a.settings.defaultPlayer == "自动 2" && a.player.triedSystemFallback) {
		a.player.triedCompatTranscode = true
	}
	a.player.triedEnhancedFallback = true
	// A terminal failure parked the transport; an explicit engine retry is a
	// request to watch, so the new attach must autoplay.
	a.player.playing = true
	a.restartPlayerPlayback()
}

// reconnectPlayerPlayback is the single user-initiated reconnect path shared by
// the transport pill, the error overlay's 重新连接 button and the R shortcut.
// enterTerminalPlaybackFailure parks the transport (playing=false); without
// restoring it the restarted attach would open paused behind a Play glyph.
func (a *app) reconnectPlayerPlayback() {
	a.claimMainPlayerAudio()
	a.reloadPlayerAfterInterruption()
}

func (a *app) reloadPlayerAfterInterruption() {
	a.resetPlaybackFallbackState()
	a.player.autoNextHops = 0
	a.player.playing = true
	if a.playerWakeReconnectPending() {
		// Reload a parked live stream at its live edge.
		a.startPlayerPlayback()
		return
	}
	a.restartPlayerPlayback()
}

// formatPlayerErrorSummary turns verbose internal FFmpeg / loopback-proxy error
// text into a clean, concise user-facing line without exposing 127.0.0.1 URLs
// or hex pointers (matching APTV Ch. 7.8 dark error ergonomics).
func formatPlayerErrorSummary(raw string, tr func(string) string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return tr("抱歉，该频道无法播放")
	}
	low := strings.ToLower(trimmed)
	switch {
	case strings.Contains(low, "404 not found") || strings.Contains(low, "http 404"):
		return tr("直播源返回 404，频道可能已下线或链接已失效")
	case strings.Contains(low, "403 forbidden") || strings.Contains(low, "http 403"):
		return tr("直播源拒绝访问 (403)，可能需要特定请求头或地区权限")
	case strings.Contains(low, "401 unauthorized") || strings.Contains(low, "http 401"):
		return tr("直播源鉴权失败 (401)，请检查账号或请求头设置")
	case strings.Contains(low, "timed out") || strings.Contains(low, "timeout") || strings.Contains(low, "超时"):
		return tr("连接直播源超时，请检查网络或尝试切换线路")
	case strings.Contains(low, "connection refused") || strings.Contains(low, "no such host"):
		return tr("无法连接到直播源服务器，请检查网络或代理设置")
	}
	// Keep the first readable line after removing FFmpeg's diagnostic prefix
	// and stripping credentials and internal relay addresses.
	for ln := range strings.SplitSeq(trimmed, "\n") {
		ln = strings.TrimSpace(ln)
		if idx := strings.Index(ln, "] "); strings.HasPrefix(ln, "[") && idx > 0 &&
			strings.Contains(ln[:idx], "@ 0x") && !streamURLLikeScheme.MatchString(ln[:idx]) {
			ln = ln[idx+2:]
		}
		ln = stripStreamURLTokens(ln)
		if ln == "" {
			continue
		}
		if runes := []rune(ln); len(runes) > 140 {
			ln = string(runes[:137]) + "..."
		}
		return tr(ln)
	}
	return tr("连接失败")
}

var streamURLLikeScheme = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://`)
var streamURLHost = regexp.MustCompile(`(?i)^(?:\[[a-z0-9:.%_~-]+\]|[a-z0-9.-]+)(?::[0-9]+)?`)
var streamURLSensitiveQuery = regexp.MustCompile(`(?i)([?&#;](?:token|access_token|password|passwd|pass|pwd|key|apikey|api_key|auth|sig|signature|secret)=)[^&\s]+`)
var streamURLHeaderSecret = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization|set-cookie|cookie|x-api-key|api-key)([ \t]*:[ \t]*)[^\r\n]*`)
var streamURLBearerSecret = regexp.MustCompile(`(?i)\b(bearer|basic)[ \t]+[A-Za-z0-9._~+/-]*[0-9=+/][A-Za-z0-9._~+/=-]*`)
var streamURLBareUserinfo = regexp.MustCompile(`(^|[\s"'(\[])([^@\s:/?#"'<>]+:[^@\s/?#"'<>]+)@([^@\s]+)`)
var streamURLBareSecret = regexp.MustCompile(`(?i)(^|[\s;,&"'(<\[])((?:token|access_token|password|passwd|pass|pwd|key|apikey|api_key|auth|sig|signature|secret|cookie)=)[^&\s]+`)

// stripStreamURLTokens keeps only the public origin of a URL. Stream paths can
// contain account credentials too, and query parameter names vary by provider.
func stripStreamURLTokens(line string) string {
	// Header values and bare userinfo appear field-wise in FFmpeg diagnostics and
	// often carry no scheme or query, so scrub the whole line before projecting
	// URL fields down to their public origin.
	line = streamURLHeaderSecret.ReplaceAllString(line, "${1}${2}***")
	line = streamURLBearerSecret.ReplaceAllString(line, "${1} ***")
	line = streamURLBareUserinfo.ReplaceAllString(line, "${1}***@${3}")
	fields := strings.Fields(line)
	kept := fields[:0]
	for _, f := range fields {
		lower := strings.ToLower(f)
		if strings.Contains(lower, "127.0.0.1:") || strings.Contains(lower, "localhost:") || strings.Contains(lower, "[::1]:") {
			continue
		}
		scheme := streamURLLikeScheme.FindStringIndex(f)
		if scheme == nil {
			f = streamURLSensitiveQuery.ReplaceAllString(f, "$1***")
			f = streamURLBareSecret.ReplaceAllString(f, "${1}${2}***")
			kept = append(kept, f)
			continue
		}
		protocol := f[scheme[0]:scheme[1]]
		if strings.EqualFold(protocol, "file://") {
			continue
		}
		authority := f[scheme[1]:]
		if end := strings.IndexAny(authority, "/?#"); end >= 0 {
			authority = authority[:end]
		}
		// Quotes and parentheses can occur inside userinfo. Find its end
		// before looking for a host or interpreting surrounding punctuation.
		authority = authority[strings.LastIndexByte(authority, '@')+1:]
		origin := protocol + streamURLHost.FindString(authority)
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || strings.EqualFold(strings.TrimSuffix(u.Hostname(), "."), "localhost") {
			continue
		}
		if addr, err := netip.ParseAddr(u.Hostname()); err == nil && addr.Unmap().IsLoopback() {
			continue
		}
		prefix := strings.TrimRight(f[:scheme[0]], "'\"[(")
		kept = append(kept, prefix+origin)
	}
	return strings.Join(kept, " ")
}

func formatAPTVCompactBitrate(bps int64) string {
	var buf [32]byte
	switch {
	case bps <= 0:
		return "--"
	case bps < 1_000:
		return string(append(strconv.AppendInt(buf[:0], bps, 10), "bps"...))
	case bps >= 999_500:
		// Pick the unit after rounding so 999_500 renders as 1.00M.
		return string(append(strconv.AppendFloat(buf[:0], float64(bps)/1_000_000, 'f', 2, 64), 'M'))
	default:
		return string(append(strconv.AppendInt(buf[:0], (bps+500)/1000, 10), 'K'))
	}
}

func formatHUDResolution(width, height int, fps float64) string {
	var buf [48]byte
	text := buf[:0]
	if width > 0 && height > 0 {
		text = strconv.AppendInt(text, int64(width), 10)
		text = append(text, " × "...)
		text = strconv.AppendInt(text, int64(height), 10)
	}
	if fps > 0 {
		if len(text) > 0 {
			text = append(text, " · "...)
		}
		text = strconv.AppendFloat(text, fps, 'f', 0, 64)
		text = append(text, " FPS"...)
	}
	return string(text)
}

func (ex *playerExtraState) networkSpeedReadout(bps float64) string {
	if ex.speedReadoutText == "" || ex.speedReadoutBps != bps {
		ex.speedReadoutBps = bps
		ex.speedReadoutText = player.FormatNetworkSpeed(bps)
	}
	return ex.speedReadoutText
}

const playerSpeedSampleInterval = time.Second

// preferredNativeSpeedBytes picks one consistent cumulative byte counter for
// ex.nativeSpeedTracker: the loopback relay session whenever one is active,
// otherwise the native backend's own BytesRead counter. Feeding a single source
// prevents alternating between two divergent counters, which would trip the
// backwards-counter reset and collapse the HUD readout to 0 KB/s.
func (a *app) preferredNativeSpeedBytes(snap player.BackendSnapshot) int64 {
	if a.player.relaySess != nil {
		return a.player.relaySess.TotalBytes()
	}
	return snap.BytesRead
}

// currentPlayerDisplaySpeedBps samples the active relay's cumulative byte
// counter on a fixed 1-second cadence into a 5-second sliding window (matching
// APTV's ChannelInfoView) and returns the cached display value unchanged
// between ticks so the HUD never jitters at 60 FPS.
func (a *app) currentPlayerDisplaySpeedBps(now time.Time) float64 {
	ex := a.playerExtra()
	if a.hasNativePlayer() {
		return ex.nativeSpeedTracker.Sample(now, a.player.loadReqID, a.preferredNativeSpeedBytes(a.player.nativeSnap))
	}
	if !a.hasCurrentAttachedVideo() || a.player.relaySess == nil {
		if ex.speedSampleSess != nil {
			ex.speedSampler.Reset()
			ex.speedSampleSess = nil
			ex.speedLastSampleAt = time.Time{}
			ex.speedDisplayBps = 0
		}
		return 0
	}
	sess := a.player.relaySess
	if now.IsZero() {
		now = time.Now()
	}
	if ex.speedSampleSess != sess {
		ex.speedSampler.Reset()
		ex.speedSampleSess = sess
		ex.speedLastSampleAt = now
		ex.speedSampler.RecordTotal(sess.TotalBytes(), now)
		ex.speedDisplayBps = sess.BytesPerSecond()
		return ex.speedDisplayBps
	}
	if now.Sub(ex.speedLastSampleAt) >= playerSpeedSampleInterval {
		ex.speedSampler.RecordTotal(sess.TotalBytes(), now)
		ex.speedLastSampleAt = now
		ex.speedDisplayBps = ex.speedSampler.BytesPerSecond()
	}
	return ex.speedDisplayBps
}

func formatAPTVAudioLayout(m *player.StreamMetrics, tr func(string) string) string {
	if m == nil {
		return ""
	}
	layout := strings.ToLower(strings.TrimSpace(m.AudioLayout))
	switch {
	case layout == "mono" || (layout == "" && m.AudioChannels == 1):
		return "mono " + tr("声道")
	case layout == "stereo" || (layout == "" && m.AudioChannels == 2):
		return "2.0 " + tr("声道")
	case strings.HasPrefix(layout, "5.1") || (layout == "" && m.AudioChannels == 6):
		return "5.1 " + tr("声道")
	case strings.HasPrefix(layout, "7.1") || (layout == "" && m.AudioChannels == 8):
		return "7.1 " + tr("声道")
	case layout != "":
		return layout + " " + tr("声道")
	case m.AudioChannels > 0:
		return fmt.Sprintf("%d %s", m.AudioChannels, tr("声道"))
	default:
		return ""
	}
}

func formatAPTVEPGWeekday(wd time.Weekday, tr func(string) string) string {
	switch wd {
	case time.Sunday:
		return tr("周日")
	case time.Monday:
		return tr("周一")
	case time.Tuesday:
		return tr("周二")
	case time.Wednesday:
		return tr("周三")
	case time.Thursday:
		return tr("周四")
	case time.Friday:
		return tr("周五")
	default:
		return tr("周六")
	}
}

func formatAPTVDurationHuman(d time.Duration, tr func(string) string) string {
	if d <= 0 {
		return ""
	}
	mins := int(math.Round(d.Minutes()))
	if mins < 1 {
		mins = 1
	}
	h := mins / 60
	m := mins % 60
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%s：%dh %dm", tr("时长"), h, m)
	case h > 0:
		return fmt.Sprintf("%s：%dh", tr("时长"), h)
	default:
		return fmt.Sprintf("%s：%dm", tr("时长"), m)
	}
}

// nativeLiveEOFReconnect reports whether an ended native load is a live stream
// that should reconnect rather than a finished finite item. The load's
// classification decides it: a live sliding window ends at a manifest edge, a
// finite file ends because it is over, and an unclassified stream keeps the
// historical reconnect (only a probe still in flight defers it).
func (a *app) nativeLiveEOFReconnect() bool {
	if !a.activePlayerEnded() || a.player.lookback != nil || a.player.isLocalFile {
		return false
	}
	ex := a.playerExtra()
	return ex.nativeHLS != nativeHLSChecking && ex.nativeHLSProbe == nil && !a.isCurrentMediaFinite(0)
}

// updateNativePlaybackWatchdogs runs the native counterpart of the ui/video
// first-frame watchdog, resume handover, subtitle-follow and progress tick, and
// returns the duration the engine reported (zero for a rolling live stream).
// The live-stall reconnect is armed by applyNativeSnapshot; this frame clock
// also refreshes the Channel Info HUD's once-per-second speed readout.
func (a *app) updateNativePlaybackWatchdogs(ex *playerExtraState, pos time.Duration) time.Duration {
	if !a.hasNativePlayer() {
		return 0
	}
	liveDur := a.activePlayerDuration()
	if liveDur > 0 {
		a.player.knownDuration = liveDur
	}
	noteNativeFirstFrame(ex, a.player.loadReqID, a.player.nativeSnap)
	canRecover := a.player.playing && !a.playerSleepProtected()
	// Defensive failure handling: applyNativeSnapshot already routes a fresh
	// "failed" snapshot, but a load started while such a snapshot is still the
	// current one must not sit behind a watchdog that only tests ready/ended.
	// A sleeping machine's parked load is exempt: see applyNativeSnapshot.
	if a.player.loadErr == "" && strings.EqualFold(strings.TrimSpace(a.player.nativeSnap.State), "failed") {
		if !canRecover {
			ex.playbackRecoveryDeferred = true
			return liveDur
		}
		errMsg := strings.TrimSpace(a.player.nativeSnap.Error)
		if errMsg == "" {
			errMsg = "原生播放器已停止输出"
		}
		a.player.nativeFallbackToRelay = true
		a.player.loadErr = errMsg
		a.player.statusHint = a.trPlayer("播放出错：") + a.trPlayer(errMsg)
		a.handlePlaybackFailure(a.player.loadReqID)
		return liveDur
	}
	if a.advanceEndedNativeCatchup() {
		return liveDur
	}
	if ex.libmpvReplayPendingReqID == a.player.loadReqID {
		if !a.activePlayerEnded() || !a.player.playing {
			ex.libmpvReplayPendingReqID = 0
			ex.libmpvReplayAt = time.Time{}
		} else if surf := a.activeNativeSurface(); surf != nil && surf.BackendKind() == backendKindLibmpv &&
			!ex.libmpvReplayAt.IsZero() && time.Since(ex.libmpvReplayAt) >= 400*time.Millisecond {
			// If libmpv had unloaded the file at EOF so Seek(0) was rejected,
			// reload cleanly from the beginning instead of staying stuck at EOF.
			ex.libmpvReplayPendingReqID = 0
			ex.libmpvReplayAt = time.Time{}
			a.player.pendingSeek = nil
			a.player.resumeSec = 0
			a.player.appliedResume = true
			a.loadPlayerPlaybackAttempt(false, false, playerStartPoint{
				finite: a.isCurrentMediaFinite(liveDur), replayFromBeginning: true,
			})
			return liveDur
		}
	}
	liveEnded := a.nativeLiveEOFReconnect()
	// An engine that ends while the machine sleeps (or while wake's reconnect for
	// this load is still queued) must not reconnect or skip channels: wake's
	// timer reloads the parked stream once the network is back.
	if a.playerSleepProtected() {
		return liveDur
	}
	if !canRecover && liveEnded {
		ex.playbackRecoveryDeferred = true
	}
	if canRecover && a.player.loadErr == "" && liveEnded && !(ex.catchupEndedHandled && ex.catchupEndedReqID == a.player.loadReqID) {
		reqID := a.player.loadReqID
		ex.catchupEndedHandled = true
		ex.catchupEndedReqID = reqID
		switch {
		case ex.lastLiveEOFReconnectAt.IsZero() || time.Since(ex.lastLiveEOFReconnectAt) >= 15*time.Second:
			// One clean reconnect before spending the engine fallback ladder on a
			// stream that merely reached a manifest edge.
			ex.lastLiveEOFReconnectAt = time.Now()
			a.player.statusHint = "直播流已结束，正在重新连接..."
			a.restartPlayerPlayback()
		default:
			a.player.loadErr = "直播流已中断 (EOF)"
			a.handlePlaybackFailure(reqID)
		}
		return liveDur
	}
	// Boundary detection follows the backend playhead, never pos: the render
	// loop's pos is the optimistic pending-seek target, so a seek toward the
	// media edge must not advance the queue before the engine actually gets
	// there. catchupNearEndAction also yields None while that seek is in flight.
	playhead := a.activePlayerPosition()
	if action := a.catchupNearEndAction(nil, playhead); action != player.LookBackNearEndNone {
		switch action {
		case player.LookBackNearEndAdvance:
			// A queued programme has already started: advance into it instead of
			// waiting for this recording's EOF or yanking the viewer to live.
			if !ex.catchupEndedHandled || ex.catchupEndedReqID != a.player.loadReqID {
				ex.catchupEndedHandled = true
				ex.catchupEndedReqID = a.player.loadReqID
				a.handleCatchupPlaybackEnded()
				return liveDur
			}
		case player.LookBackNearEndLive:
			// Native catch-up follows the live timeline: hand over as soon as the
			// live edge is within the window instead of waiting for EOF.
			a.exitCatchupToLiveAuto()
			return liveDur
		}
	}
	if a.player.loadErr == "" && a.player.playing &&
		ex.nativeFirstFrameShownReqID != a.player.loadReqID &&
		!a.activePlayerReady() && !a.activePlayerEnded() &&
		!a.isConfirmedAudioOnlyStream() {
		if !a.player.videoAttachedAt.IsZero() && time.Since(a.player.videoAttachedAt) >= a.firstFrameWatchdogDeadline() {
			// The native engine produced no picture: its escalation restart
			// must run on the relay (enhanced engine), not reopen it.
			a.player.nativeFallbackToRelay = true
			a.handleNoVideoFrameEscalation(a.player.loadReqID, "首帧画面解码超时")
		}
	}
	if !a.hasNativePlayer() {
		return liveDur
	}
	// The stall watchdog also runs on the frame clock: a hung backend that
	// stops sending snapshots altogether never reaches applyNativeSnapshot.
	if a.checkNativeLiveStall(a.player.loadReqID, a.player.nativeSnap, time.Now()) || !a.hasNativePlayer() {
		return liveDur
	}
	if a.isCurrentDLNAReceivedMedia() {
		a.reportDLNAReceivedPosition(pos, a.effectivePlayerDuration())
	}
	if dur := a.effectivePlayerDuration(); dur > 0 {
		pos = a.resumeSavedPlayback(pos, dur, a.activePlayerReady())
		if a.player.subtitleMode >= 2 && len(a.player.subCues) == 0 && a.player.subSession != nil && a.player.subASRCancel != nil && !a.player.subSessionFinite && a.liveASRInputFinite() {
			if a.player.playing {
				a.startCurrentLiveSubtitleSession(pos)
			} else {
				a.stopLiveASRCapture(false)
			}
		}
		if a.player.playing && time.Since(a.player.lastSavedProgAt) > 10*time.Second && a.activePlayerPlaying() {
			a.player.lastSavedProgAt = time.Now()
			a.captureActivePlaybackProgress(true)
		}
	}
	return liveDur
}

// playerView renders the APTV-faithful video player: adaptive macOS titlebar with 3 coral-red actions
// (Cast / Info / Pin), pitch-black full-bleed GPU video canvas, frosted-glass top-right Channel Info HUD card,
// floating 3-pill Liquid Glass bottom dock with coral-red progress/volume sliders, fitting cleanly down to 640x400.
// playerBarHeight returns the transparent titlebar height the player chrome
// must inset by. A borderless fullscreen window reports zero, yet the floating
// top bar still occupies the standard 44 pt, so the chrome reserves that.
func playerBarHeight(bar ui.TitleBar, fullScreen bool) float32 {
	if bar.Height == 0 && fullScreen {
		return 44
	}
	return resolvedTitleBarHeight(bar)
}

type playerCaptionWindow interface {
	Minimize()
	IsMaximized() bool
	ToggleMaximize()
	Close()
}

// Contrast-tested buffering overlay colors: over pure white (#FFFFFF) frames,
// playerBufferingScrimBg composited behind status and speed labels exceeds
// WCAG AA 4.5:1 for both readouts.
var (
	playerBufferingScrimBg     = s.RGBA(12, 14, 18, 0.78)
	playerBufferingScrimBorder = s.RGBA(255, 255, 255, 0.14)
	playerBufferingStatusColor = s.RGBA(255, 255, 255, 0.94)
	playerBufferingSpeedColor  = s.RGBA(255, 255, 255, 0.82)
)

// playerCaptionSourceHook allows UI tests to inject Windows/Linux caption button
// layouts and a fake window handle without requiring a native OS window.
var playerCaptionSourceHook func(a *app) (mygo.WindowButtons, playerCaptionWindow)

// The hidden-titlebar API fixes native button visibility at window creation.
// On Windows and Linux the player draws the desktop's button layout inside
// the fading titlebar, including the Windows snap-layout hit target.
func playerCaptionButtons(buttons []string, win playerCaptionWindow, miniMode bool, tr func(string) string) {
	for _, button := range buttons {
		var label string
		var icon *ui.SVG
		var action func()
		switch button {
		case "minimize":
			label, icon, action = tr("最小化"), lucide.Minus(), win.Minimize
		case "maximize":
			if miniMode {
				continue
			}
			label, icon, action = tr("最大化"), lucide.Square(), win.ToggleMaximize
			if win.IsMaximized() {
				label, icon = tr("还原窗口"), lucide.Copy()
			}
		case "close":
			label, icon, action = tr("关闭窗口"), lucide.X(), win.Close
		default:
			continue
		}
		b := playerPolishGlassIcon("", icon, label, false)
		if button == "maximize" {
			b.MaximizeButton()
		}
		b.OnClick(action)
	}
}

// observeRelayLivePosition reports a stall once the playhead has stopped
// advancing for the timeout. Only sustained forward samples replenish retries.
func (ex *playerExtraState) observeRelayLivePosition(now time.Time, reqID uint64, pos time.Duration) bool {
	if ex.liveStallReqID != reqID || ex.liveStallSince.IsZero() {
		ex.liveStallReqID = reqID
		ex.liveStallPos = pos
		ex.liveStallSince = now
		ex.relayProgressSince = time.Time{}
		return false
	}
	gap := now.Sub(ex.liveStallSince)
	if pos == ex.liveStallPos {
		if gap >= relayLiveStallTimeout {
			ex.relayProgressSince = time.Time{}
			return true
		}
		return false
	}
	if pos < ex.liveStallPos || gap >= relayLiveStallTimeout {
		ex.relayProgressSince = time.Time{}
	} else if ex.relayProgressSince.IsZero() {
		ex.relayProgressSince = now
	} else if ex.liveStallReconnects > 0 && now.Sub(ex.relayProgressSince) >= relayStallBudgetRecovery {
		ex.liveStallReconnects = 0
	}
	ex.liveStallPos = pos
	ex.liveStallSince = now
	return false
}

type playerViewWindow struct {
	setPinned      func(bool)
	menuHandlesF11 func() bool
}

// playerChromeKey is the comparable projection of every model value the player
// chrome's structure branches on. The chrome subtree remounts only when this key
// changes, so transport ticks that only move position/duration/seekPos never
// rebuild the dock, the drawers or the native surface.
type playerChromeKey struct {
	loadReqID       uint64
	sessionActive   bool
	playing         bool
	loading         bool
	buffering       bool
	loadErr         string
	statusHint      string
	hasPicture      bool
	pictureNative   bool
	fullScreen      bool
	miniMode        bool
	drawerOpen      bool
	drawerTab       int
	volPopover      bool
	videoAdjust     bool
	fusionCal       bool
	subAdjust       bool
	dlnaOpen        bool
	showChannelInfo bool
	playlistMulti   bool
	lookback        bool
	localFile       bool
	vodMedia        bool
	subtitleMode    int
	enhanceEnabled  bool
	enhanceOn       bool
	screenshotBusy  bool
	pinned          bool
	sleepArmed      bool
	routeCount      int
	activeRoute     int
	routeProbeRev   uint64
	channelID       string
	channelName     string
	ended           bool
	configID        string
	floatingSubs    bool
	subLabel        string
	dlnaScanning    bool
	dlnaDeviceCount int
	dlnaState       string
	dlnaMuted       bool
	dlnaEnhanced    bool
	dlnaError       string
	dlnaWarning     string
	dlnaScanErr     string
	castSeekable    bool
	castDur         time.Duration
	dlnaRecvRunning bool
	dlnaRecvAddr    string
	dlnaRecvErr     string
	dlnaRecvBusy    bool
	titleBarH       int
	titleBar        ui.TitleBar
	streamURL       string
	videoTracks     int
	audioTracks     int
	paintControls   bool
	hideChrome      bool
	shownFirstFrame bool
	finite          bool
	// resolvedLang is the concrete UI language the chrome's labels were built
	// with. Under 跟随系统 an OS locale change moves it while the setting stays
	// put, and the key must change so the labels rebuild.
	resolvedLang i18n.Lang
}

// playerHUDKey is the comparable projection for the top-right Channel Info HUD
// card alone, isolated from playerChromeKey so live resolution, latency, or EPG
// updates never remount sliders, popovers, or drawer inputs.
type playerHUDKey struct {
	show           bool
	chName         string
	configID       string
	isLocalFile    bool
	attached       bool
	routeCount     int
	activeRoute    int
	hasMetrics     bool
	hudWidth       int
	hudHeight      int
	audioLayout    string
	dynamicRange   string
	hasBitrate     bool
	connectLatency int
	epgTitle       string
	epgNext        string
	guideRev       uint64
	compact        bool
	resolvedLang   i18n.Lang
}

// playerCompanionTelemetry is the comparable snapshot of everything the Info
// and Cast companion bodies print. Companion windows are static bodies, so a
// revision counter advances when this snapshot changes and the bodies remount
// on the new data instead of showing what they read when they opened.
type playerCompanionTelemetry struct {
	metrics           *player.StreamMetrics
	width, height     int
	fps               float64
	videoBitrate      int64
	displayBitrateBps int64
	videoCodec        string
	audioCodec        string
	dynamicRange      string
	audioChannels     int
	audioSampleRate   int
	videoTracks       int
	audioTracks       int
	audioTrackIdx     int
	audioOffsetM      int
	connectLatency    int
	nativeActive      bool
	hardwareDecode    bool
	nativeEngine      string
	relayMode         string
	routeCount        int
	channelKey        string
	channelName       string
	dlnaScanning      bool
	dlnaDevices       int
	dlnaState         string
	dlnaDeviceName    string
	dlnaMuted         bool
	dlnaEnhanced      bool
	dlnaError         string
	dlnaWarning       string
	dlnaScanErr       string
	castSeekable      bool
	castDur           time.Duration
	dlnaRecvRunning   bool
	dlnaRecvAddr      string
	dlnaRecvErr       string
	dlnaRecvBusy      bool
	// Playback telemetry the Info companion prints live: the network-speed
	// readout, dropped frames, FusionSync drift/calibration error and the
	// HomePod compensation toggle.
	speedStr         string
	nativeDropped    int
	fusionDriftMs    int
	fusionCalSaveErr string
	homePodMode      bool
	isVOD            bool
	localFile        bool
	loading          bool
	playing          bool
	ended            bool
}

// playerUISignals holds the window-local bindings the frame clock updates
// between chrome remounts.
type playerUISignals struct {
	chromeKey     *ui.Signal[playerChromeKey]
	hudKey        *ui.Signal[playerHUDKey]
	hudShownW     *ui.Signal[float32]
	surfaceKey    *ui.Signal[playerSurfaceKey]
	fade          *ui.Signal[float32]
	paintControls *ui.Signal[bool]
	chromeHidden  *ui.Signal[bool]
	pointerInside *ui.Signal[bool]
	menuOpen      *ui.Signal[bool]
	gearMenuOpen  *ui.Signal[bool]
	// canvasMenuOpen is the canvas context menu's shown state, as its
	// PopoverMenuButton reports it; canvasMenuX/Y is where the secondary
	// press opened it.
	canvasMenuOpen *ui.Signal[bool]
	canvasMenuX    *ui.Signal[float32]
	canvasMenuY    *ui.Signal[float32]
	// The dock and top-bar menu buttons' shown state. Every player menu is a
	// PopoverMenuButton bound to one of these signals, so openMenuActive and
	// menuOpen derive from them instead of an OnCleanup that never runs inside
	// a menu build.
	subMenuOpen    *ui.Signal[bool]
	enhMenuOpen    *ui.Signal[bool]
	sleepMenuOpen  *ui.Signal[bool]
	castMenuOpen   *ui.Signal[bool]
	seekPressed    *ui.Signal[bool]
	seekDragging   *ui.Signal[bool]
	volDragging    *ui.Signal[bool]
	filterFocused  *ui.Signal[bool]
	epgFocused     *ui.Signal[bool]
	caption        *ui.Signal[playerCaptionView]
	captionEmpty   *ui.Signal[bool]
	osdVisible     *ui.Signal[bool]
	osdLabel       *ui.Signal[string]
	osdAlpha       *ui.Signal[float32]
	osdKind        *ui.Signal[int]
	osdProgress    *ui.Signal[float64]
	zapDigits      *ui.Signal[string]
	zapPreview     *ui.Signal[string]
	zapBad         *ui.Signal[bool]
	zapProgress    *ui.Signal[float64]
	guideNow       *ui.Signal[time.Time]
	subtitleOn     *ui.Signal[bool]
	seekReadout    *ui.Signal[string]
	seekMarks      *ui.Signal[aptvSliderMarks]
	subCenterX     *ui.Signal[float32]
	subCenterY     *ui.Signal[float32]
	screenshotBusy *ui.Signal[bool]
	hudSpeed       *ui.Signal[string]
	hudBitrate     *ui.Signal[string]
	// Fine-grained readouts the chrome binds in place of remounting: the
	// volume bucket/mute icon, the sleep countdown text and the HUD spec line.
	volumeBucket  *ui.Signal[int]
	muted         *ui.Signal[bool]
	sleepText     *ui.Signal[string]
	hudResolution *ui.Signal[string]
	arrowMode     *ui.Signal[int]
	enterMode     *ui.Signal[int]
}

// playerCaptionView is the caption text the overlay shows between ticks, plus
// the mode it was projected under: changing 双语/仅译文 changes the key even
// when the visible lines happen to read the same.
type playerCaptionView struct {
	orig, trans, status, warning string
	mode                         string
}

// playerMount is one mounted player window: its window services, the chrome
// signals and the frame-clock state shared by the scheduled tick and the event
// handlers.
type playerMount struct {
	a              *app
	w              *windowSignals
	now            func() time.Time
	after          func(time.Duration, func()) func()
	keysDown       func() []ui.Key
	focusRoot      func()
	shortcutRepeat func() bool
	focusTakesText func() bool
	window         *playerViewWindow
	p              *playerSignals
	ui             playerUISignals
	tr             func(string) string
	trf            func(string) func() string
	// reduceMotion follows the window's motion preference, read from the
	// captured context by the frame clock so the gesture OSD and its fades
	// honour it without a remount.
	reduceMotion func() bool

	stopTick      func()
	stopSleep     func()
	sleepGen      uint64
	ticking       bool
	sleepDeadline time.Time

	frameNow      time.Time
	pointerInside bool
	pointerX      float32
	pointerY      float32
	pointerMoved  bool
	hoverEligible bool
	topBarHovered bool
	dockHovered   bool
	hudHovered    bool
	volBtnHovered bool
	volPopHovered bool
	// volSeamHovered is the tick-maintained hover state of the invisible
	// bridge between the Mute button and the volume capsule. It is recomputed
	// every tick so leaving the seam without leaving the window cannot keep
	// the popover open.
	volSeamHovered bool
	volDragging    bool
	seekDragging   bool
	menuWasOpen    bool
	paintControls  bool
	chromeHidden   bool
	fade           float32
	// fadeAnimating reports whether the dock fade moved on the last tick, so
	// the frame clock keeps its fast cadence until the fade settles.
	fadeAnimating bool

	lastPointerWasInside bool
	lastPointerX         float32
	lastPointerY         float32

	dockSideInset float32
	rightPillW    float32

	captionWait time.Duration
}

// playerSurfaceKey is the comparable identity of the picture element: the
// native surface (or relay video) mounted for one load generation.
type playerSurfaceKey struct {
	native nativePlayerSurface
	video  *ui.VideoPlayer
	fusion *ui.VideoPlayer
	show   bool
	reqID  uint64
	cover  bool
	fixed  int
}

// initPlayerSignals allocates the player signal group with the current model
// values so every consumer mounts with correct state.
func (a *app) initPlayerSignals(w *windowSignals) {
	p := &w.player
	ex := a.playerExtra()
	p.configID = ui.NewSignal(a.player.configID)
	p.statusHint = ui.NewSignal(a.player.statusHint)
	p.loadErr = ui.NewSignal(a.player.loadErr)
	p.channelFilter = ui.NewSignal(a.player.channelFilter)
	p.epgSelectedDay = ui.NewSignal(a.player.epgSelectedDay)
	p.channel = ui.NewSignalFunc(model.Channel(nil), func(a, b model.Channel) bool { return maps.Equal(a, b) })
	p.playlist = ui.NewSignalFunc(slices.Clone(a.player.playlist), nil)
	p.playlistConfigIDs = ui.NewSignalFunc(slices.Clone(a.player.playlistConfigIDs), nil)
	p.playlistIdx = ui.NewSignal(a.player.playlistIdx)
	p.activeRoute = ui.NewSignal(a.player.activeRoute)
	p.aspectIdx = ui.NewSignal(a.player.aspectIdx)
	p.rateIdx = ui.NewSignal(a.player.rateIdx)
	p.drawerTab = ui.NewSignal(a.player.drawerTab)
	p.audioOffsetM = ui.NewSignal(a.player.audioOffsetM)
	p.subtitleMode = ui.NewSignal(a.player.subtitleMode)
	p.subOffsetMs = ui.NewSignal(a.player.subOffsetMs)
	p.audioTrackIdx = ui.NewSignal(a.player.audioTrackIdx)
	p.subTrackIdx = ui.NewSignal(a.player.subTrackIdx)
	p.playing = ui.NewSignal(a.player.playing)
	p.muted = ui.NewSignal(a.player.muted)
	p.pinned = ui.NewSignal(a.player.pinned)
	p.fullScreen = ui.NewSignal(a.player.fullScreen)
	p.miniMode = ui.NewSignal(a.player.miniMode)
	p.drawerOpen = ui.NewSignal(a.player.drawerOpen)
	p.volumePopoverOpen = ui.NewSignal(a.player.volumePopoverOpen)
	p.controlsHidden = ui.NewSignal(a.player.controlsHidden)
	p.loading = ui.NewSignal(a.player.loading)
	p.epgLoading = ui.NewSignal(a.player.epgLoading)
	p.dlnaModalOpen = ui.NewSignal(a.player.dlnaModalOpen)
	p.sessionActive = ui.NewSignal(a.player.sessionActive)
	p.qualityEnhance = ui.NewSignal(a.player.qualityEnhance)
	p.frameInterp = ui.NewSignal(a.player.frameInterp)
	// The group mounts with the current transport once, as a snapshot.
	p.position = ui.NewSignal(ui.Untrack(a.currentPlayerPosition))
	p.duration = ui.NewSignal(ui.Untrack(a.effectivePlayerDuration))
	p.seekPos = ui.NewSignal(a.player.seekPos)
	p.volume = ui.NewSignal(a.player.volume)
	p.epgResult = ui.NewSignal(a.player.epgResult)
	p.sessionID = ui.NewSignal(a.player.loadReqID)
	p.guideRev = ui.NewSignal(ex.guideRev)
	p.captionRev = ui.NewSignal(ex.subRev)
}

// projectPlayerChrome copies the canonical player chrome state into the window
// signals. The player tree reads the model directly for structure and the
// signals for bindings; the companions subscribe to the same projections.
func (a *app) projectPlayerChrome(w *windowSignals) {
	p := &w.player
	ex := a.playerExtra()
	p.configID.Set(a.player.configID)
	p.statusHint.Set(a.player.statusHint)
	p.loadErr.Set(a.player.loadErr)
	p.channelFilter.Set(a.player.channelFilter)
	p.epgSelectedDay.Set(a.player.epgSelectedDay)
	p.channel.Set(a.player.channel)
	if !slices.EqualFunc(p.playlist.Peek(), a.player.playlist, func(a, b model.Channel) bool { return maps.Equal(a, b) }) {
		p.playlist.Set(slices.Clone(a.player.playlist))
	}
	if !slices.Equal(p.playlistConfigIDs.Peek(), a.player.playlistConfigIDs) {
		p.playlistConfigIDs.Set(slices.Clone(a.player.playlistConfigIDs))
	}
	p.playlistIdx.Set(a.player.playlistIdx)
	p.activeRoute.Set(a.player.activeRoute)
	p.aspectIdx.Set(a.player.aspectIdx)
	p.rateIdx.Set(a.player.rateIdx)
	p.drawerTab.Set(a.player.drawerTab)
	p.audioOffsetM.Set(a.player.audioOffsetM)
	p.subtitleMode.Set(a.player.subtitleMode)
	p.subOffsetMs.Set(a.player.subOffsetMs)
	p.audioTrackIdx.Set(a.player.audioTrackIdx)
	p.subTrackIdx.Set(a.player.subTrackIdx)
	p.playing.Set(a.player.playing)
	p.muted.Set(a.player.muted)
	p.pinned.Set(a.player.pinned)
	p.fullScreen.Set(a.player.fullScreen)
	p.miniMode.Set(a.player.miniMode)
	p.drawerOpen.Set(a.player.drawerOpen)
	p.volumePopoverOpen.Set(a.player.volumePopoverOpen)
	p.controlsHidden.Set(a.player.controlsHidden)
	p.loading.Set(a.player.loading)
	p.epgLoading.Set(a.player.epgLoading)
	p.dlnaModalOpen.Set(a.player.dlnaModalOpen)
	p.sessionActive.Set(a.player.sessionActive)
	p.qualityEnhance.Set(a.player.qualityEnhance)
	p.frameInterp.Set(a.player.frameInterp)
	p.volume.Set(a.player.volume)
	p.epgResult.Set(a.player.epgResult)
	p.sessionID.Set(a.player.loadReqID)
	p.guideRev.Set(ex.guideRev)
	p.captionRev.Set(ex.subRev)
	// Companion windows print a snapshot of the same model: advance their
	// revision when anything they show changed.
	a.syncPlayerCompanionTelemetry()
	// Cast warning/error banners follow their own generation so a status text
	// update remounts them alone, never the panel's sliders.
	a.syncPlayerCastBanners()
	a.syncPlayerCastStructure()
}

// projectPlayerTransport copies the frame clock's transport samples, which the
// info and cast companions show as running readouts.
func (a *app) projectPlayerTransport(w *windowSignals, clock func() time.Time) {
	p := &w.player
	now := clock()
	// A projection of the transport, not a computation: the attached
	// player's clock is read once here.
	p.position.Set(ui.Untrack(func() time.Duration { return a.currentPlayerPositionAt(now) }))
	p.duration.Set(ui.Untrack(a.effectivePlayerDuration))
	if !a.playerExtra().seekDragging {
		p.seekPos.Set(a.player.seekPos)
	}
	p.rateIdx.Set(a.player.rateIdx)
	p.playing.Set(a.player.playing)
	// Transport samples (speed, dropped frames, drift) are part of the
	// companions' snapshot: advance their revision from the same tick instead
	// of only when the chrome projection runs.
	a.syncPlayerCompanionTelemetry()
	a.syncPlayerCastStructure()
}

// projectPlayerGuide republishes the guide generation so the EPG drawer and
// companion windows refresh their rows without touching the player chrome.
func (a *app) projectPlayerGuide(w *windowSignals) {
	p := &w.player
	p.epgResult.Set(a.player.epgResult)
	p.epgLoading.Set(a.player.epgLoading)
	p.epgSelectedDay.Set(a.player.epgSelectedDay)
	p.guideRev.Set(a.playerExtra().guideRev)
}

// projectPlayerCaptions republishes the subtitle generation.
func (a *app) projectPlayerCaptions(w *windowSignals) {
	p := &w.player
	p.subtitleMode.Set(a.player.subtitleMode)
	p.subOffsetMs.Set(a.player.subOffsetMs)
	p.captionRev.Set(a.playerExtra().subRev)
}

// playerCompanionRevisionSignal returns the companion-body revision signal,
// creating it on first use. The signal is app-owned: the Info, EPG and Cast
// windows all read the same revision and remount their bodies together.
func (a *app) playerCompanionRevisionSignal() *ui.Signal[uint64] {
	ex := a.playerExtra()
	if ex.companionRevSig == nil {
		ex.companionRevSig = ui.NewSignal(ex.companionRev)
	}
	return ex.companionRevSig
}

// companionTelemetryNow snapshots the model values the companion bodies print.
func (a *app) companionTelemetryNow() playerCompanionTelemetry {
	var t playerCompanionTelemetry
	t.metrics = a.player.metrics
	if m := a.player.metrics; m != nil {
		t.width, t.height = m.Width, m.Height
		t.fps = m.FPS
		t.videoBitrate = m.VideoBitrate
		t.videoCodec, t.audioCodec = m.VideoCodec, m.AudioCodec
		t.dynamicRange = m.DynamicRange
		t.audioChannels, t.audioSampleRate = m.AudioChannels, m.AudioSampleRate
		t.videoTracks, t.audioTracks = len(m.SubtitleTracks), len(m.AudioTracks)
	}
	t.displayBitrateBps = a.playerExtra().displayBitrateBps
	t.audioTrackIdx = a.player.audioTrackIdx
	t.audioOffsetM = a.player.audioOffsetM
	t.connectLatency = int(a.player.connectLatencyMs)
	t.nativeActive = a.player.nativeActive && a.player.nativeSurf != nil
	t.hardwareDecode = a.player.nativeSnap.HardwareDecode
	t.nativeEngine = a.player.nativeSnap.ActiveEngine
	if a.player.relaySess != nil {
		t.relayMode = a.player.relaySess.RelayMode
	}
	routes := a.currentPlayerRoutes()
	t.routeCount = len(routes)
	if ch := a.player.channel; ch != nil {
		t.channelKey, t.channelName = ch.Key(), ch.Name()
	}
	t.dlnaScanning = a.player.dlnaScanning
	t.dlnaDevices = len(a.player.dlnaDevices)
	t.dlnaState = string(a.player.dlnaStatus.State)
	t.dlnaDeviceName = a.player.dlnaStatus.DeviceName
	t.dlnaMuted = a.player.dlnaMuted
	t.dlnaEnhanced = a.player.dlnaEnhanced
	t.dlnaError = a.player.dlnaStatus.Error
	t.dlnaWarning = a.player.dlnaStatus.Warning
	t.dlnaScanErr = a.player.dlnaScanErr
	t.dlnaRecvRunning = a.dlnaRecvRunning
	t.dlnaRecvAddr = a.dlnaRecvAddr
	t.dlnaRecvErr = a.dlnaRecvErr
	t.dlnaRecvBusy = a.dlnaRecvTransitioning()
	if ch := a.activeRouteChannel(); ch != nil && ch.IsMediaVOD() {
		t.isVOD = true
	}
	t.castSeekable, t.castDur = a.activeDLNACastSeekWindow(t.isVOD, ui.Untrack(a.effectivePlayerDuration))
	t.localFile = a.player.isLocalFile
	t.loading = a.player.loading
	t.playing = a.player.playing
	t.ended = a.activePlayerEnded()
	// The Info companion prints these too: a speed sample, a dropped-frame
	// count, FusionSync drift or a calibration failure changing must advance
	// the revision or the retained body would keep printing its first read.
	t.speedStr = "--"
	if a.activePlayerAttached() && !a.player.isLocalFile && (a.player.relaySess != nil || a.hasNativePlayer()) {
		t.speedStr = a.playerExtra().networkSpeedReadout(a.currentPlayerDisplaySpeedBps(time.Now()))
	}
	t.nativeDropped = a.player.nativeSnap.DroppedFrames
	t.fusionDriftMs = a.playerExtra().fusionDriftMs
	t.fusionCalSaveErr = a.playerExtra().fusionCalSaveErr
	t.homePodMode = a.settings.homePodMode
	return t
}

// syncPlayerCompanionTelemetry advances the companion revision when the
// snapshot the companion bodies print has changed.
func (a *app) syncPlayerCompanionTelemetry() {
	ex := a.playerExtra()
	if ex.companionRevSig == nil {
		return
	}
	next := a.companionTelemetryNow()
	if next == ex.companionTelemetry {
		return
	}
	ex.companionTelemetry = next
	ex.companionRev++
	ex.companionRevSig.Set(ex.companionRev)
}

// playerCompanionBodyKey is the companion body dynamic's key: the telemetry
// revision, the active channel/route and the resolved locale. Reading the
// projected signals keeps each part live without projecting the whole model.
func (a *app) playerCompanionBodyKey(w *windowSignals, extra uint64) string {
	rev := extra
	if ex := a.playerExtra(); ex.companionRevSig != nil {
		rev += ex.companionRevSig.Get()
	}
	lang := i18n.ResolveLanguage(a.settings.language)
	chKey, chName, route := "", "", 0
	if w != nil {
		if w.appearance.resolvedLang != nil {
			lang = w.appearance.resolvedLang.Get()
		}
		if w.player.channel != nil {
			if ch := w.player.channel.Get(); ch != nil {
				chKey, chName = ch.Key(), ch.Name()
			}
		}
		if w.player.activeRoute != nil {
			route = w.player.activeRoute.Get()
		}
	}
	return fmt.Sprintf("%d\x00%s\x00%s\x00%s\x00%d", rev, chKey, chName, lang, route)
}

// playerCastStructureKey is the comparable projection of everything that
// decides the Cast panel's structure: the sections it shows, its device rows,
// the controls' enabled state and the seek/volume sliders' presence. Warning,
// error, receiver-status and playback-telemetry text is deliberately absent:
// those render through the banner dynamic, so their updates never remount the
// panel and destroy a slider mid-drag. The cast duration is absent too: only
// whether a seek window exists is structural. A renderer reporting 10:00 as
// 10:01 (or any live duration correction) must update the readout in place,
// never tear the seek slider out from under a drag. The track generation is
// structural: a new cast or a renderer track advance starts a different track,
// so the slider remounts and a drag held from the old track cannot seek the
// new one.
type playerCastStructureKey struct {
	lang        i18n.Lang
	channelKey  string
	route       int
	scanning    bool
	devices     string
	state       string
	deviceName  string
	enhanced    bool
	muted       bool
	seekable    bool
	trackGen    uint64
	recvRunning bool
	recvAddr    string
	recvBusy    bool
	preloadable bool
}

// playerCastStructureNow snapshots the Cast panel's structural state. dur is
// the local playback duration the seek window falls back to.
func (a *app) playerCastStructureNow(lang i18n.Lang, dur time.Duration) playerCastStructureKey {
	st := a.player.dlnaStatus
	var devices strings.Builder
	for _, dev := range a.player.dlnaDevices {
		devices.WriteString(dev.ID)
		devices.WriteByte('\x01')
		devices.WriteString(dev.FriendlyName)
		devices.WriteByte('\x00')
	}
	seekable, _ := a.activeDLNACastSeekWindow(dur > 0, dur)
	k := playerCastStructureKey{
		lang:        lang,
		route:       a.player.activeRoute,
		scanning:    a.player.dlnaScanning,
		devices:     devices.String(),
		state:       string(st.State),
		deviceName:  st.DeviceName,
		enhanced:    a.player.dlnaEnhanced,
		muted:       a.player.dlnaMuted,
		seekable:    seekable,
		trackGen:    a.dlnaCastSeek.trackGen,
		recvRunning: a.dlnaRecvRunning,
		recvAddr:    a.dlnaRecvAddr,
		recvBusy:    a.dlnaRecvTransitioning(),
		preloadable: len(a.player.playlist) >= 2,
	}
	if a.player.channel != nil {
		k.channelKey = a.player.channel.Key()
	}
	return k
}

// playerCastStructureSignal returns the Cast panel's reactive structural key
// signal, creating it on first use. Both the Cast companion window and the
// in-window Cast modal read it so any structural change (including a
// same-duration trackGen advance) wakes and remounts them reliably.
func (a *app) playerCastStructureSignal() *ui.Signal[playerCastStructureKey] {
	ex := a.playerExtra()
	if ex.castStructSig == nil {
		ex.castStructKey = ui.Untrack(func() playerCastStructureKey {
			return a.playerCastStructureNow("", a.effectivePlayerDuration())
		})
		ex.castStructSig = ui.NewSignal(ex.castStructKey)
	}
	return ex.castStructSig
}

// syncPlayerCastStructure publishes the current cast structural key whenever
// any field in playerCastStructureKey changed.
func (a *app) syncPlayerCastStructure() {
	ex := a.playerExtra()
	if ex.castStructSig == nil {
		return
	}
	next := ui.Untrack(func() playerCastStructureKey {
		return a.playerCastStructureNow("", a.effectivePlayerDuration())
	})
	if next == ex.castStructKey {
		return
	}
	ex.castStructKey = next
	ex.castStructSig.Set(next)
}

// playerCastCompanionKey is the Cast companion body's key. It reads the
// reactive cast structure signal and the window's resolved language so every
// cast structural change wakes the dynamic while Channel Info telemetry and
// status text updates leave the retained panel (and any slider drag) intact.
func (a *app) playerCastCompanionKey(w *windowSignals) playerCastStructureKey {
	k := a.playerCastStructureSignal().Get()
	lang := i18n.ResolveLanguage(a.settings.language)
	if w != nil && w.appearance.resolvedLang != nil {
		lang = w.appearance.resolvedLang.Get()
	}
	k.lang = lang
	return k
}

// playerCastBannerSignal returns the Cast panel's banner generation, creating
// it on first use. Only the warning/error/status banner subtree keys on it.
func (a *app) playerCastBannerSignal() *ui.Signal[string] {
	ex := a.playerExtra()
	if ex.castBannerSig == nil {
		ex.castBannerKey = a.playerCastBannerKeyNow()
		ex.castBannerSig = ui.NewSignal(ex.castBannerKey)
	}
	return ex.castBannerSig
}

// syncPlayerCastBanners advances the banner generation when a banner's text or
// visibility changed. It reads no heavy telemetry, so it is cheap enough for
// every chrome projection.
func (a *app) syncPlayerCastBanners() {
	ex := a.playerExtra()
	if ex.castBannerSig == nil {
		return
	}
	next := a.playerCastBannerKeyNow()
	if next == ex.castBannerKey {
		return
	}
	ex.castBannerKey = next
	ex.castBannerSig.Set(next)
}

// playerCastBannerKeyNow is the content key of the Cast panel's banners: the
// cast warning/error, the discovery failure, the receiver error and the two
// notices that depend on the source URL and enhanced relay state.
func (a *app) playerCastBannerKeyNow() string {
	st := a.player.dlnaStatus
	var b strings.Builder
	b.WriteString(st.Warning)
	b.WriteByte('\x00')
	b.WriteString(st.Error)
	b.WriteByte('\x00')
	b.WriteString(a.player.dlnaScanErr)
	b.WriteByte('\x00')
	b.WriteString(a.dlnaRecvErr)
	b.WriteByte('\x00')
	if raw := a.activePlayerURL(); raw != "" && !a.player.dlnaEnhanced && !isHTTPOrHTTPSURL(raw) {
		b.WriteString("non-http")
	}
	b.WriteByte('\x00')
	if st.State != "" && st.State != dlna.CastIdle && st.Enhanced {
		b.WriteString("enhanced-relay")
	}
	return b.String()
}

// playerDLNAModalKey is the in-window cast modal's dynamic key: whether it
// shows, its fallback duration, and the panel's structural state. Warning and
// telemetry text is absent so those updates never remount it.
type playerDLNAModalKey struct {
	open     bool
	duration time.Duration
	cast     playerCastStructureKey
}

// dlnaModalKey wakes on chrome open/language/duration changes and on the
// reactive cast structure signal so any structural cast change (including a
// same-duration track advance) remounts the modal while warnings and live
// telemetry updates leave it mounted.
func (m *playerMount) dlnaModalKey() playerDLNAModalKey {
	k := m.ui.chromeKey.Get()
	dur := time.Duration(0)
	if m.w != nil && m.w.player.duration != nil {
		dur = m.w.player.duration.Get()
	}
	lang := k.resolvedLang
	if lang == "" {
		lang = i18n.ResolveLanguage(m.a.settings.language)
	}
	cast := m.a.playerCastStructureSignal().Get()
	seekable, _ := m.a.activeDLNACastSeekWindow(dur > 0, dur)
	cast.seekable = seekable
	cast.lang = lang
	return playerDLNAModalKey{
		open:     k.dlnaOpen,
		duration: dur,
		cast:     cast,
	}
}

// playerView renders the player window.
func (a *app) playerView(window *playerViewWindow) {
	a.mountWindowUI(windowPlayer, func(w *windowSignals) {
		a.mountPlayer(w, window)
	})()
}

// mountPlayer builds the retained player window: the native surface is its own
// dynamic keyed by surface/load identity, the chrome is a dynamic keyed by the
// chrome projection, and a visibility-gated frame clock runs the playback
// watchdogs and transport samples.
func (a *app) mountPlayer(w *windowSignals, window *playerViewWindow) {
	c := ui.Current()
	applyAPTVTheme(w, true)
	a.mountToastFor(w)
	a.initPlayerSignals(w)
	// The in-window cast modal renders warning/error banners through this
	// generation, so its sliders stay mounted while status text changes.
	a.playerCastBannerSignal()
	tr := func(key string) string { return i18n.T(a.settings.language, key) }
	m := &playerMount{
		a: a, w: w, window: window, p: &w.player,
		now:            c.Now,
		after:          c.After,
		keysDown:       c.KeysDown,
		focusRoot:      func() { c.Root().Focus(ui.FocusOptions{PreventScroll: true}) },
		shortcutRepeat: c.ShortcutRepeated,
		focusTakesText: c.FocusTakesText,
		tr:             tr, trf: trFunc(w), frameNow: c.Now(),
		reduceMotion: func() bool { return c.Preferences().ReduceMotion || c.Instant() },
	}
	m.ui = playerUISignals{
		// The first keys snapshot the attached player once, as the view is
		// made; the frame clock keeps them current afterwards.
		chromeKey:      ui.NewSignal(ui.Untrack(m.computeChromeKey)),
		hudKey:         ui.NewSignal(ui.Untrack(m.computeHUDKey)),
		hudShownW:      ui.NewSignal[float32](0),
		surfaceKey:     ui.NewSignal(ui.Untrack(m.surfaceKey)),
		fade:           ui.NewSignal[float32](1),
		paintControls:  ui.NewSignal(true),
		chromeHidden:   ui.NewSignal(false),
		pointerInside:  ui.NewSignal(false),
		menuOpen:       ui.NewSignal(false),
		gearMenuOpen:   ui.NewSignal(false),
		canvasMenuOpen: ui.NewSignal(false),
		canvasMenuX:    ui.NewSignal[float32](0),
		canvasMenuY:    ui.NewSignal[float32](0),
		subMenuOpen:    ui.NewSignal(false),
		enhMenuOpen:    ui.NewSignal(false),
		sleepMenuOpen:  ui.NewSignal(false),
		castMenuOpen:   ui.NewSignal(false),
		seekPressed:    ui.NewSignal(false),
		seekDragging:   ui.NewSignal(false),
		volDragging:    ui.NewSignal(false),
		filterFocused:  ui.NewSignal(false),
		epgFocused:     ui.NewSignal(false),
		caption:        ui.NewSignal(playerCaptionView{}),
		captionEmpty:   ui.NewSignal(true),
		osdVisible:     ui.NewSignal(false),
		osdLabel:       ui.NewSignal(""),
		osdAlpha:       ui.NewSignal[float32](0),
		osdKind:        ui.NewSignal(int(playerGestureOSDVolume)),
		osdProgress:    ui.NewSignal[float64](0),
		zapDigits:      ui.NewSignal(""),
		zapPreview:     ui.NewSignal(""),
		zapBad:         ui.NewSignal(false),
		zapProgress:    ui.NewSignal[float64](0),
		guideNow:       ui.NewSignal(c.Now()),
		subtitleOn:     ui.NewSignal(a.player.subtitleMode != 0),
		seekReadout:    ui.NewSignal(""),
		seekMarks:      ui.NewSignal(aptvSliderMarks{}),
		subCenterX:     ui.NewSignal[float32](0),
		subCenterY:     ui.NewSignal[float32](0),
		screenshotBusy: ui.NewSignal(false),
		hudSpeed:       ui.NewSignal(""),
		hudBitrate:     ui.NewSignal(""),
		volumeBucket:   ui.NewSignal(2),
		muted:          ui.NewSignal(a.player.muted),
		sleepText:      ui.NewSignal(""),
		hudResolution:  ui.NewSignal(""),
		arrowMode:      ui.NewSignal(0),
		enterMode:      ui.NewSignal(0),
	}
	c.SetMenuPresentation(ui.PopoverMenus)
	// Every menu button reports whether its menu shows through the same
	// bindings. Derive the session's open-menu gate from all of them: a
	// per-menu OnCleanup inside the build never runs (MyGo builds menus with
	// no owning element), so it could only ever leave the gate stuck open.
	ui.Watch(func() bool {
		return m.ui.gearMenuOpen.Get() || m.ui.canvasMenuOpen.Get() ||
			m.ui.subMenuOpen.Get() || m.ui.enhMenuOpen.Get() ||
			m.ui.sleepMenuOpen.Get() || m.ui.castMenuOpen.Get()
	}, func(open, _ bool) {
		m.a.playerExtra().openMenuActive = open
		m.ui.menuOpen.Set(open)
	})

	a.playerCastStructureSignal()
	a.watchWindowUI(w, changePlayerChrome, func() {
		a.projectPlayerChrome(w)
		m.syncChromeKey()
	})
	a.watchWindowUI(w, changePlayerTransport, func() {
		a.projectPlayerTransport(w, m.now)
		m.syncChromeKey()
	})
	a.watchWindowUI(w, changePlayerGuide, func() {
		a.projectPlayerGuide(w)
		m.syncChromeKey()
	})
	a.watchWindowUI(w, changePlayerCaptions, func() {
		a.projectPlayerCaptions(w)
		m.syncChromeKey()
		// Re-project the caption text now: switching 双语/仅译文 while paused
		// must hide the original lines without waiting for a playback tick.
		m.tickCaptions(m.now(), a.currentPlayerPositionAt(m.now()))
	})
	a.watchWindowUI(w, changeSettings, func() {
		m.syncChromeKey()
		m.tickCaptions(m.now(), a.currentPlayerPositionAt(m.now()))
	})
	// Under 跟随系统 a live OS locale change only publishes appearance; the
	// chrome and HUD keys carry the resolved language so their labels rebuild.
	a.watchWindowUI(w, changeAppearance, func() {
		m.syncChromeKey()
		m.tickCaptions(m.now(), a.currentPlayerPositionAt(m.now()))
	})
	a.watchWindowUI(w, changeCatalog, func() {
		m.syncChromeKey()
	})
	ui.Watch(w.titleBar.Get, func(_, _ ui.TitleBar) {
		m.syncChromeKey()
	})
	a.watchWindowUI(w, changeShortcuts, func() {})

	m.registerShortcuts()

	root := ui.Box().Key("player-root").Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Overflow(s.Clip), s.Background(s.Hex("#000000")),
	)
	m.bindRoot(root)
	root.Children(func() {
		ui.DynamicOn(func() playerSurfaceKey { return m.ui.surfaceKey.Get() }, func(k playerSurfaceKey) {
			m.buildSurface(k)
		})
		ui.DynamicOn(func() playerChromeKey { return m.ui.chromeKey.Get() }, func(k playerChromeKey) {
			m.buildChrome(k)
		})
		// The in-window cast modal is its own dynamic, keyed on cast structure
		// alone. Chrome remounts caused by cast warnings, errors or transport
		// updates leave its volume/seek sliders mounted so a drag survives.
		ui.DynamicOn(func() playerDLNAModalKey { return m.dlnaModalKey() }, func(k playerDLNAModalKey) {
			if !k.open {
				return
			}
			m.a.renderPlayerDLNAModal(k.duration > 0, k.duration)
		})
		// The picture's context menu: a menu button anchored where the
		// secondary press landed, so the chrome follows the menu's own open
		// state and the frame clock holds the controls while it shows.
		ui.Box().Key("pw-canvas-menu-anchor").Style(
			s.Position(s.Absolute),
			s.Left(func() float32 { return m.ui.canvasMenuX.Get() }),
			s.Top(func() float32 { return m.ui.canvasMenuY.Get() }),
			s.Width(1), s.Height(1), s.Opacity(0),
		).PassThrough(true).PopoverMenuButton(func(mm *ui.Menu) {
			m.a.buildPlayerCanvasMenu(mm)
		}, ui.PopoverMenuButtonOptions{Open: m.ui.canvasMenuOpen})
	})

	ui.Watch(func() bool {
		if w.hidden == nil {
			return false
		}
		return w.hidden.Get()
	}, func(hidden, _ bool) {
		if hidden {
			m.stopFrameClock()
		} else {
			m.startFrameClock()
		}
	})
	// The watch above runs its apply as it is made, which starts the frame
	// clock from a Watch apply rather than from the view body, where writing
	// the transport signals would be an owned write.
	m.scheduleSleepCheck()
	ui.OnCleanup(func() {
		m.stopFrameClock()
		if m.stopSleep != nil {
			m.stopSleep()
			m.stopSleep = nil
		}
		if isPlatformNativeViewSurface(m.a.player.nativeSurf) {
			m.a.saveActivePlaybackProgress()
			if surf := m.a.detachPlayerNativeSurface(); surf != nil {
				m.a.releasePlayerNativeSurface(surf)
			}
		}
	})
}

// stopFrameClock cancels the scheduled frame tick.
func (m *playerMount) stopFrameClock() {
	m.ticking = false
	if m.stopTick != nil {
		m.stopTick()
		m.stopTick = nil
	}
}

// bindRoot installs the pointer, wheel and focus handlers the frame clock and
// the chrome state machine read.
func (m *playerMount) bindRoot(root ui.Element) {
	root.OnHover(func(in bool) {
		m.pointerInside = in
		m.ui.pointerInside.Set(in)
		if !in {
			m.volPopHovered = false
			m.dockHovered = false
			m.topBarHovered = false
			m.hudHovered = false
		}
	})
	root.OnPointerMove(func(x, y float32) {
		m.pointerX, m.pointerY = x, y
		m.pointerMoved = true
		m.pointerInside = true
	})
	root.OnPointer(func(ev ui.PointerEvent) {
		switch ev.Kind {
		case ui.PointerPress:
			if ev.Button == 1 {
				m.ui.canvasMenuX.Set(ev.Window.X)
				m.ui.canvasMenuY.Set(ev.Window.Y)
				m.ui.canvasMenuOpen.Set(true)
				return
			}
			if ev.Button == 0 && ev.Clicks == 2 {
				m.handleCanvasDoubleClick()
			}
			if ev.Button == 0 {
				m.handleCanvasPress(ev)
			}
		case ui.PointerRelease:
			if ev.Button == 0 && ev.Clicks <= 1 {
				m.handleCanvasRelease(ev)
			}
		}
	})
	root.OnScroll(func(ev ui.ScrollEvent) bool {
		return m.handleRootScroll(ev)
	})
}

// handleCanvasPress notes a press over the picture.
func (m *playerMount) handleCanvasPress(ev ui.PointerEvent) {
	m.a.notePlayerInteraction()
	m.a.playerExtra().shortExitTimeout = false
}

// handleCanvasDoubleClick toggles fullscreen on a double click over the picture.
func (m *playerMount) handleCanvasDoubleClick() {
	a, ex := m.a, m.a.playerExtra()
	if a.player.drawerOpen || a.player.dlnaModalOpen || ex.fusionCalOpen || ex.subAdjustMode ||
		ex.videoAdjustOpen || ex.canvasDismissedVideoAdjust || a.player.loadErr != "" {
		return
	}
	a.notePlayerInteraction()
	a.togglePlayerFullScreen()
	m.afterChromeMutation()
}

// handleCanvasRelease dismisses the floating cards and closes the drawer for a
// release that landed outside the drawer.
func (m *playerMount) handleCanvasRelease(ev ui.PointerEvent) {
	a, ex := m.a, m.a.playerExtra()
	a.notePlayerInteraction()
	ex.canvasDismissedVideoAdjust = ex.videoAdjustOpen
	ex.videoAdjustOpen = false
	a.player.volumePopoverOpen = false
	a.player.controlsHidden = false
	if a.player.drawerOpen {
		bar := m.w.titleBar.Peek()
		drawerW, drawerRight := playerDrawerGeometryFor(m.w)
		barH := playerBarHeight(bar, a.player.fullScreen)
		win := m.w.size.Peek()
		drawer := ui.Rect{X: win.Width - drawerRight - drawerW, Y: barH + 4, W: drawerW, H: win.Height - barH - 72}
		if !drawer.Contains(ev.Window) {
			a.player.drawerOpen = false
		}
	}
	m.afterChromeMutation()
}

// handleRootScroll implements the wheel-volume / wheel-channel modes over the
// picture and leaves every other scroll to the tree below.
func (m *playerMount) handleRootScroll(ev ui.ScrollEvent) bool {
	a, ex := m.a, m.a.playerExtra()
	if ev.Momentum || m.menuWasOpen {
		return false
	}
	a.notePlayerInteraction()
	if !a.player.sessionActive || ex.fusionCalOpen || ex.subAdjustMode {
		return false
	}
	if a.player.miniMode || a.player.drawerOpen || a.player.dlnaModalOpen || a.player.loadErr != "" {
		return false
	}
	switch a.settings.mouseWheelMode {
	case "disabled":
		return false
	case "channel":
		a.applyPlayerWheelChannel(m.now(), ev.DY)
		return true
	}
	prevMuted := a.player.muted
	ceiling := a.playerVolumeCeiling()
	vol, muted, changed := ex.wheelVolAccum.ApplyBoosted(m.now(), a.player.volume, prevMuted, ev.DY, ceiling)
	if !changed {
		return true
	}
	a.player.volume = vol
	a.player.muted = muted || a.mainPlayerMutedBySplit()
	muteChanged := a.player.muted != prevMuted
	a.reportDLNAReceivedAudio(true, muteChanged)
	a.applyPlayerAudio(true, muteChanged)
	ex.gestureOSD.ShowVolume(m.now(), vol, a.player.muted, m.tr)
	m.p.volume.Set(vol)
	m.afterChromeMutation()
	return true
}

// surfaceKey computes the picture subtree's identity: the native surface or the
// relay video element of the current load, never the chrome or transport state.
func (m *playerMount) surfaceKey() playerSurfaceKey {
	a := m.a
	var k playerSurfaceKey
	surf := a.activeNativeSurface()
	if surf == nil && a.playerExtra().nativePictureRetained {
		surf = a.player.nativeSurf
	}
	if surf != nil {
		k.native = surf
		k.reqID = a.player.loadReqID
		k.show = a.player.loadErr == ""
		// The native surface paints its own aspect from the live binding: aspect
		// changes must update it in place, never tear down the NSView/libmpv
		// surface and mount a new one.
		return k
	}
	if a.player.video != nil && a.player.loadErr == "" {
		k.video = a.player.video
		k.reqID = a.player.loadReqID
		k.show = true
		k.cover = a.player.aspectIdx == 2
		k.fixed = fixedSurfaceAspect(a.player.aspectIdx)
		if a.activePlayerAttached() && a.player.fusionAudioVideo != nil {
			k.fusion = a.player.fusionAudioVideo
		}
	}
	return k
}

func fixedSurfaceAspect(aspectIdx int) int {
	if aspectIdx == 1 || aspectIdx == 3 {
		return aspectIdx
	}
	return 0
}

// buildSurface mounts the native surface or the relay video element once per
// load identity. The aspect is a binding, so an aspect change updates the
// surface in place without recreating it.
func (m *playerMount) buildSurface(k playerSurfaceKey) {
	a := m.a
	if !k.show {
		return
	}
	if k.native != nil {
		k.native.Render("pw-native-surface", func() int { return m.p.aspectIdx.Get() })
		return
	}
	if k.video == nil {
		return
	}
	fit := ui.Contain
	if k.cover {
		fit = ui.Cover
	}
	if k.fixed != 0 {
		ui.Box().Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
			ui.Video(k.video).Fit(ui.FillBox).Style(
				s.Width(func() float32 {
					win := m.w.size.Get()
					bw, _ := fitPlayerAspect(max(16, win.Width), max(9, win.Height), fixedPlayerAspectRatio(k.fixed))
					return bw
				}),
				s.Height(func() float32 {
					win := m.w.size.Get()
					_, bh := fitPlayerAspect(max(16, win.Width), max(9, win.Height), fixedPlayerAspectRatio(k.fixed))
					return bh
				}),
			).Key("pw-native-video")
		})
	} else {
		ui.Video(k.video).Fit(fit).Style(s.Width(s.Fill), s.Height(s.Fill)).Key("pw-native-video")
	}
	if k.fusion != nil {
		a.player.fusionAudioMounted = true
		ui.Video(k.fusion).Style(s.Position(s.Absolute), s.Top(0), s.Left(0), s.Opacity(0), s.Width(1), s.Height(1)).Key("pw-fusion-audio")
	}
}

// computeChromeKey projects the structural model state once. Both the frame
// clock and the change watches call it, so any mutation from any lane remounts
// only the affected chrome.
func (m *playerMount) computeChromeKey() playerChromeKey {
	a := m.a
	ex := a.playerExtra()
	var k playerChromeKey
	if m.w.appearance.resolvedLang != nil {
		k.resolvedLang = m.w.appearance.resolvedLang.Peek()
	}
	k.loadReqID = a.player.loadReqID
	k.sessionActive = a.player.sessionActive
	k.playing = a.player.playing
	k.loading = a.player.loading
	k.loadErr = a.player.loadErr
	k.statusHint = a.player.statusHint
	k.buffering = a.activePlayerBuffering()
	k.hasPicture = (a.player.video != nil || a.activeNativeSurface() != nil || ex.nativePictureRetained) && a.player.loadErr == ""
	k.pictureNative = a.activeNativeSurface() != nil
	k.fullScreen = a.player.fullScreen
	k.miniMode = a.player.miniMode
	k.drawerOpen = a.player.drawerOpen
	k.drawerTab = a.player.drawerTab
	k.volPopover = a.player.volumePopoverOpen
	k.videoAdjust = ex.videoAdjustOpen
	k.fusionCal = ex.fusionCalOpen
	k.subAdjust = ex.subAdjustMode
	k.dlnaOpen = a.player.dlnaModalOpen
	k.showChannelInfo = a.settings.showChannelInfo
	k.playlistMulti = len(a.player.playlist) > 1
	k.lookback = a.player.lookback != nil
	k.localFile = a.player.isLocalFile
	if ch := a.activeRouteChannel(); ch != nil && ch.IsMediaVOD() {
		k.vodMedia = true
	}
	k.subtitleMode = a.player.subtitleMode
	k.enhanceEnabled = a.settings.videoEnhanceEnabled
	k.enhanceOn = a.player.qualityEnhance || a.player.frameInterp
	k.screenshotBusy = ex.screenshotBusy
	k.pinned = a.player.pinned
	if _, ok := a.playerSleepTimerRemaining(m.frameNow); ok {
		k.sleepArmed = true
	}
	k.routeCount = len(a.currentPlayerRoutes())
	k.routeProbeRev = ex.routeProbeRev
	k.activeRoute = a.player.activeRoute
	if a.player.channel != nil {
		k.channelID = a.player.channel.Key()
		k.channelName = a.player.channel.Name()
	}
	k.ended = a.activePlayerEnded()
	k.configID = a.player.configID
	k.floatingSubs = a.floatingSubtitlesActive()
	k.subLabel = a.playerSubtitleLabel()
	k.dlnaScanning = a.player.dlnaScanning
	k.dlnaDeviceCount = len(a.player.dlnaDevices)
	k.dlnaState = string(a.player.dlnaStatus.State)
	k.dlnaMuted = a.player.dlnaMuted
	// Cast status text and the receiver's projected state are part of the
	// chrome's structure: a warning, an error, a scan failure, the enhanced
	// relay toggle and the cast seek window all print from a body that is only
	// rebuilt when this key changes.
	k.dlnaEnhanced = a.player.dlnaEnhanced
	k.dlnaError = a.player.dlnaStatus.Error
	k.dlnaWarning = a.player.dlnaStatus.Warning
	k.dlnaScanErr = a.player.dlnaScanErr
	k.dlnaRecvRunning = a.dlnaRecvRunning
	k.dlnaRecvAddr = a.dlnaRecvAddr
	k.dlnaRecvErr = a.dlnaRecvErr
	k.dlnaRecvBusy = a.dlnaRecvTransitioning()
	k.castSeekable, k.castDur = a.activeDLNACastSeekWindow(k.vodMedia, a.effectivePlayerDuration())
	bar := m.w.titleBar.Peek()
	k.titleBarH = int(playerBarHeight(bar, a.player.fullScreen))
	k.titleBar = bar
	k.streamURL = a.activePlayerURL()
	if a.player.metrics != nil {
		k.videoTracks = len(a.player.metrics.SubtitleTracks)
		k.audioTracks = len(a.player.metrics.AudioTracks)
	}
	k.paintControls = m.paintControls
	k.hideChrome = m.chromeHidden
	k.shownFirstFrame = a.activePlayerHasShownFirstFrame()
	k.finite = a.effectivePlayerDuration() > 0
	return k
}

// computeHUDKey projects the top-right Channel Info HUD's live metrics and EPG
// state independently of playerChromeKey.
func (m *playerMount) computeHUDKey() playerHUDKey {
	a, ex := m.a, m.a.playerExtra()
	var k playerHUDKey
	if m.w.appearance.resolvedLang != nil {
		k.resolvedLang = m.w.appearance.resolvedLang.Peek()
	}
	hasPicture := (a.player.video != nil || a.activeNativeSurface() != nil || ex.nativePictureRetained) && a.player.loadErr == ""
	hudReady := !a.player.loading && (!hasPicture || a.activePlayerHasShownFirstFrame())
	if !hudReady || !a.settings.showChannelInfo || a.player.channel == nil || a.player.loadErr != "" || a.player.miniMode || a.player.drawerOpen || !m.paintControls {
		return k
	}
	k.show = true
	k.chName = a.player.channel.Name()
	k.configID = a.player.configID
	k.isLocalFile = a.player.isLocalFile
	k.attached = a.activePlayerAttached()
	k.routeCount = len(a.currentPlayerRoutes())
	k.activeRoute = a.player.activeRoute
	k.connectLatency = int(a.player.connectLatencyMs)
	k.hasMetrics = a.player.metrics != nil
	if met := a.player.metrics; met != nil {
		k.hudWidth = met.Width
		k.hudHeight = met.Height
		k.audioLayout = formatAPTVAudioLayout(met, m.tr)
		k.dynamicRange = player.FormatDynamicRangeBadge(player.DynamicRangeKind(met.DynamicRange))
		k.hasBitrate = met.VideoBitrate > 0
	}
	if a.hasNativePlayer() && ex.displayBitrateBps > 0 {
		k.hasBitrate = true
	}
	k.guideRev = ex.guideRev
	if cur, next := a.currentAndNextLiveEPG(); cur != nil || next != nil {
		if cur != nil {
			if title, _, _, ok := liveCapsuleEPGProgressLocalized(cur, m.frameNow, m.tr); ok {
				k.epgTitle = title
			}
		}
		if next != nil {
			k.epgNext = strings.TrimSpace(next.Title)
		}
	}
	if winW := m.w.size.Peek().Width; winW > 0 && winW <= 760 {
		k.compact = true
	}
	return k
}

// syncChromeKey republishes the structural projection when it changed. It also
// republishes the picture's surface identity, the isolated HUD key, and the
// fine-grained readouts, so every watch and frame tick reaches each subtree
// without tearing down unrelated controls.
func (m *playerMount) syncChromeKey() {
	// The key snapshots the attached picture; the watch applies that call
	// this are not computations, so the reads must not be reported as
	// untracked.
	next := ui.Untrack(m.computeChromeKey)
	if next != m.ui.chromeKey.Peek() {
		m.ui.chromeKey.Set(next)
	}
	nextHUD := ui.Untrack(m.computeHUDKey)
	if nextHUD != m.ui.hudKey.Peek() {
		m.ui.hudKey.Set(nextHUD)
	}
	var hw float32
	if nextHUD.show {
		hw = 368
		if winW := m.w.size.Peek().Width; winW > 0 && winW <= 760 {
			hw = min(368, max(264, winW*0.48))
		}
	}
	if hw != m.ui.hudShownW.Peek() {
		m.ui.hudShownW.Set(hw)
	}
	m.syncSurfaceKey()
	m.syncReadoutSignals()
	m.a.syncPlayerCastStructure()
}

// syncSurfaceKey republishes the picture dynamic's identity. A native surface
// that attaches after the first mount (a delayed engine handoff) changes the
// key here, and the picture subtree mounts immediately.
func (m *playerMount) syncSurfaceKey() {
	next := ui.Untrack(m.surfaceKey)
	if next != m.ui.surfaceKey.Peek() {
		m.ui.surfaceKey.Set(next)
	}
}

// syncReadoutSignals projects the small values the chrome binds in place of a
// remount: the volume icon bucket and mute state, the sleep countdown text and
// the HUD's resolution/FPS line.
func (m *playerMount) syncReadoutSignals() {
	a := m.a
	bucket := 0
	switch {
	case a.player.muted || a.player.volume == 0:
		bucket = 0
	case a.player.volume < 0.5:
		bucket = 1
	default:
		bucket = 2
	}
	if bucket != m.ui.volumeBucket.Peek() {
		m.ui.volumeBucket.Set(bucket)
	}
	if a.player.muted != m.ui.muted.Peek() {
		m.ui.muted.Set(a.player.muted)
	}
	countdown := ""
	if rem, ok := a.playerSleepTimerRemaining(m.frameNow); ok {
		countdown = a.playerSleepTimerCountdown(rem)
	}
	if countdown != m.ui.sleepText.Peek() {
		m.ui.sleepText.Set(countdown)
	}
	var vw, vh int
	var fps float64
	if a.activePlayerAttached() {
		vw, vh = a.activePlayerSize()
	}
	if (vw <= 0 || vh <= 0) && a.player.metrics != nil {
		vw, vh = a.player.metrics.Width, a.player.metrics.Height
	}
	if a.player.metrics != nil {
		fps = a.player.metrics.FPS
	}
	spec := formatHUDResolution(vw, vh, fps)
	if spec != m.ui.hudResolution.Peek() {
		m.ui.hudResolution.Set(spec)
	}
}

// startFrameClock runs the playback watchdogs and the control fade while the
// window is visible, and stops when it is hidden.
func (m *playerMount) startFrameClock() {
	if m.ticking {
		return
	}
	m.ticking = true
	// The first tick runs from the visibility watch's apply, where player
	// signal reads would be reported as untracked; the clock's reads are a
	// snapshot.
	ui.Untrack(func() struct{} { m.runFrameTick(0); return struct{}{} })
}

func (m *playerMount) runFrameTick(_ uint64) {
	if !m.ticking {
		return
	}
	next := m.frameTick()
	if !m.ticking {
		return
	}
	m.stopTick = m.after(next, func() { m.runFrameTick(0) })
}

// frameTick runs the old per-frame playback work: session controls, watchdogs,
// chrome hold state and the transport samples. It never builds UI.
func (m *playerMount) frameTick() time.Duration {
	a, ex := m.a, m.a.playerExtra()
	now := m.now()
	m.frameNow = now
	next := playerPolishFrameInterval

	if m.w.hidden != nil && m.w.hidden.Get() {
		return next
	}
	menuWasOpen := ex.openMenuActive || m.ui.gearMenuOpen.Peek() || m.ui.canvasMenuOpen.Peek() ||
		m.ui.subMenuOpen.Peek() || m.ui.enhMenuOpen.Peek() ||
		m.ui.sleepMenuOpen.Peek() || m.ui.castMenuOpen.Peek()
	m.menuWasOpen = menuWasOpen
	if a.checkPlayerSleepTimer(now) {
		m.syncChromeKey()
	}
	if deadline := ex.sleepTimerDeadline; deadline != m.sleepDeadline {
		m.sleepDeadline = deadline
		m.scheduleSleepCheck()
	}
	if ex.volumePersistDirty {
		if time.Since(ex.volumePersistAt) >= playerVolumePersistDelay {
			ex.volumePersistDirty = false
			a.settings.playbackVolume = ex.volumePersistValue
			a.saveUIState()
		}
	}
	active := m.w.active.Get()
	pointerInside := m.pointerInside && active
	pointerWasInside := m.lastPointerWasInside
	pointerMoved := pointerInside && (!pointerWasInside || m.pointerMoved)
	m.pointerMoved = false
	m.lastPointerWasInside = pointerInside
	if pointerInside {
		ex.shortExitTimeout = false
	} else {
		ex.shortExitTimeout = ex.shortExitTimeout || pointerWasInside
		ex.controlsHovered = false
		if !ex.volumeDragging && (pointerWasInside || !active) {
			a.player.volumePopoverOpen = false
		}
	}
	hudToggleKey := ui.KeyUnknown
	if hudBind := a.shortcutReg().BindingFor("player.toggle_hud"); !hudBind.IsEmpty() && normalizeShortcutModifiers(hudBind.Mods) == 0 {
		hudToggleKey = hudBind.Key
	}
	keyDown := active && slices.ContainsFunc(m.keysDown(), func(k ui.Key) bool {
		return hudToggleKey == ui.KeyUnknown || k != hudToggleKey
	})
	if pointerMoved || keyDown && !ex.keyWasDown {
		ex.shortExitTimeout = false
		a.notePlayerInteraction()
	}
	ex.keyWasDown = keyDown

	if !a.player.drawerOpen || a.player.drawerTab != 3 {
		ex.filterFocused = false
	}
	// Mirror the real input focus into the shortcut/Escape gates, which read
	// the window-local signals: typing in the channel filter or the EPG search
	// must clear the query on Escape and block bare player shortcuts.
	if ex.filterFocused != m.ui.filterFocused.Peek() {
		m.ui.filterFocused.Set(ex.filterFocused)
	}
	if f := ex.isEPGSearchFocused(); f != m.ui.epgFocused.Peek() {
		m.ui.epgFocused.Set(f)
	}

	vp := a.player.video
	attached := a.activePlayerAttached()
	pos := a.currentPlayerPositionAt(now)
	if a.stepPlayerSessionControls(ex, now, m.zapAllowed()) {
		vp = a.player.video
		attached = a.activePlayerAttached()
		pos = a.currentPlayerPositionAt(now)
	}
	if attached && vp != nil && a.player.fusionAudioVideo != nil && ex.fusionSyncHoldActive {
		a.stepFusionSyncStartup(vp, a.player.fusionAudioVideo)
		next = minDuration(next, 120*time.Millisecond)
	}
	if a.hasNativePlayer() {
		a.updateNativePlaybackWatchdogs(ex, pos)
		pos = a.currentPlayerPositionAt(now)
	} else if attached {
		pos, vp, attached = m.tickRelayPlayback(now, pos, vp, attached)
		if attached && vp != nil {
			if seek := a.player.pendingSeek; seek != nil && seek.needsApply && vp.Ready() {
				a.applyPlayerSeek(seek, a.effectivePlayerDuration())
				pos = a.currentPlayerPositionAt(now)
			}
			if dur := a.effectivePlayerDuration(); dur > 0 {
				pos = a.resumeSavedPlayback(pos, dur, vp.Ready())
				if canRecover := a.player.playing && !a.playerSleepProtected(); canRecover && time.Since(a.player.lastSavedProgAt) > 10*time.Second && vp.Playing() {
					a.player.lastSavedProgAt = time.Now()
					a.captureActivePlaybackProgress(true)
				}
			}
		}
	}
	effDur := a.effectivePlayerDuration()
	if effDur > 0 && !ex.seekDragging {
		a.player.seekPos = min(1, max(0, pos.Seconds()/effDur.Seconds()))
	}
	a.syncDesktopPlaybackState()

	m.tickChrome(now, menuWasOpen, attached, pointerMoved)
	m.tickReadouts(now, pos, effDur)
	m.captionWait = 0
	m.tickCaptions(now, pos)
	if m.captionWait > 0 {
		next = minDuration(next, m.captionWait)
	}
	m.tickOSD(now)
	m.tickZap(now)
	m.tickGuideClock(now)
	m.updateModes()

	if seek := a.player.pendingSeek; seek != nil {
		var deadline time.Time
		switch {
		case !seek.appliedAt.IsZero():
			deadline = seek.appliedAt.Add(playerSeekRejectTimeout)
			if seek.target > seek.from {
				if grace := seek.appliedAt.Add(playerSeekKeyframeGrace); grace.After(now) && grace.Before(deadline) {
					deadline = grace
				}
			}
		case seek.needsApply && !seek.deferredAt.IsZero():
			deadline = seek.deferredAt.Add(nativeHLSProbeSeekHoldTimeout)
		}
		if wait := deadline.Sub(now); wait > 0 {
			next = minDuration(next, wait)
		}
	}
	if _, ok := a.playerSleepTimerRemaining(now); ok {
		next = minDuration(next, time.Second)
	}
	m.syncChromeKey()
	transportChanged := false
	if m.p.position.Peek() != pos {
		m.p.position.Set(pos)
		transportChanged = true
	}
	if m.p.duration.Peek() != effDur {
		m.p.duration.Set(effDur)
		transportChanged = true
	}
	if !ex.seekDragging && m.p.seekPos.Peek() != a.player.seekPos {
		m.p.seekPos.Set(a.player.seekPos)
		transportChanged = true
	}
	if m.p.playing.Peek() != a.player.playing {
		m.p.playing.Set(a.player.playing)
		transportChanged = true
	}
	if m.p.volume.Peek() != a.player.volume {
		m.p.volume.Set(a.player.volume)
	}
	if transportChanged {
		a.publishUI(changePlayerTransport)
	}
	// Keep the EPG refresh producer alive while the window is visible.
	if wait := a.tickPlayerLiveEPGAt(now); wait > 0 {
		next = minDuration(next, max(wait, 250*time.Millisecond))
	}
	// Park the frame clock at a slow cadence once playback is steady, so a
	// paused or idle player does not spin a 16 ms timer (and its transport
	// publishes) for nothing. Any fade, OSD, drag, menu, pending seek or cue
	// boundary keeps the fast cadence.
	if next < playerIdleFrameInterval && m.steadyIdle(menuWasOpen) {
		next = playerIdleFrameInterval
	}
	return next
}

// steadyIdle reports whether nothing on screen needs a fast repaint: no live or
// paused session is attached, and no fade, OSD, drag, menu, seek or cue
// boundary is live.
func (m *playerMount) steadyIdle(menuWasOpen bool) bool {
	a, ex := m.a, m.a.playerExtra()
	// A mounted channel session keeps the fast clock even while paused: the
	// keyboard modes (numeric zap, FusionSync calibration, subtitle nudging)
	// are frame-driven and read model state a handler may have just set, so a
	// parked clock would miss them for up to one idle interval. Once playback
	// ended, failed or no channel is attached, nothing is left to advance.
	if a.player.sessionActive && a.player.channel != nil && !a.activePlayerEnded() {
		return false
	}
	if m.fadeAnimating || a.player.loading || a.player.loadErr != "" ||
		a.activePlayerBuffering() || a.player.pendingSeek != nil {
		return false
	}
	// With no session and no picture attached, a stale playing flag (an idle
	// window keeps the default player state) has nothing to advance.
	if a.activePlayerAttached() && a.player.playing {
		return false
	}
	if m.ui.osdVisible.Peek() || ex.channelZap.Active() || menuWasOpen {
		return false
	}
	return !a.player.drawerOpen && !a.player.volumePopoverOpen && !ex.fusionCalOpen &&
		!ex.subAdjustMode && !ex.videoAdjustOpen && !ex.seekDragging && !ex.volumeDragging &&
		m.captionWait == 0
}

// updateModes publishes the small mode signals the conditional shortcut
// registrations follow.
func (m *playerMount) updateModes() {
	ex := m.a.playerExtra()
	arrow := 0
	enter := 0
	switch {
	case ex.subAdjustMode:
		arrow = 1
		enter = 2
	case ex.fusionCalOpen:
		arrow = 2
		enter = 1
	case ex.channelZap.Active():
		enter = 3
	}
	if arrow != m.ui.arrowMode.Peek() {
		m.ui.arrowMode.Set(arrow)
	}
	if enter != m.ui.enterMode.Peek() {
		m.ui.enterMode.Set(enter)
	}
}

// zapAllowed reports whether numeric channel entry may run now.
func (m *playerMount) zapAllowed() bool {
	ex := m.a.playerExtra()
	return m.w.active.Peek() && !ex.fusionCalOpen && !ex.subAdjustMode && m.a.channelZapAllowed()
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if b > 0 && b < a {
		return b
	}
	return a
}

// tickRelayPlayback runs the relay readiness, seek and stall watchdogs that the
// old view frame did inline, returning the refreshed playback handles.
func (m *playerMount) tickRelayPlayback(now time.Time, pos time.Duration, vp *ui.VideoPlayer, attached bool) (time.Duration, *ui.VideoPlayer, bool) {
	a, ex := m.a, m.a.playerExtra()
	if a.pollPlayerRelayFailure(vp, vp.Ended()) {
		return a.currentPlayerPositionAt(now), a.player.video, a.hasCurrentAttachedVideo()
	}
	canRecover := a.player.playing && !a.playerSleepProtected()
	action := player.LookBackNearEndNone
	if canRecover && a.player.lookback != nil {
		action = a.catchupNearEndAction(vp, vp.Position())
	}
	if canRecover && a.player.lookback != nil && (vp.Ended() || action != player.LookBackNearEndNone) {
		if !ex.catchupEndedHandled || ex.catchupEndedReqID != a.player.loadReqID || ex.catchupEndedVP != vp {
			ex.catchupEndedHandled = true
			ex.catchupEndedReqID = a.player.loadReqID
			ex.catchupEndedVP = vp
			if !vp.Ended() && action == player.LookBackNearEndLive {
				a.exitCatchupToLiveAuto()
			} else {
				a.handleCatchupPlaybackEnded()
			}
			return a.currentPlayerPositionAt(now), a.player.video, a.hasCurrentAttachedVideo()
		}
	} else if !vp.Ended() {
		ex.catchupEndedHandled = false
	}
	if attached && vp != nil {
		vpReady := vp.Ready()
		if a.testVideoReady != nil {
			vpReady = a.testVideoReady(vp)
		}
		if a.player.loadErr == "" && canRecover && !vpReady && !vp.Ended() &&
			(a.player.relaySess != nil || (a.player.isLocalFile && !a.disableVideoOpen)) &&
			!a.isConfirmedAudioOnlyStream() {
			actualPos := vp.Position()
			advancedNoFrame := a.player.pendingSeek == nil && actualPos >= a.player.videoStartPos+1800*time.Millisecond
			switch {
			case runtime.GOOS == "darwin" && a.player.relaySess != nil && a.player.relaySess.RelayMode == "hls-proxy" &&
				a.player.metrics != nil && strings.EqualFold(a.player.metrics.VideoCodec, "hevc"):
				a.handleNoVideoFrameEscalation(a.player.loadReqID, "检测到 HEVC-TS 仅音频流")
				return a.currentPlayerPositionAt(now), a.player.video, a.hasCurrentAttachedVideo()
			case advancedNoFrame:
				a.handleNoVideoFrameEscalation(a.player.loadReqID, "检测到仅音频无画面")
				return a.currentPlayerPositionAt(now), a.player.video, a.hasCurrentAttachedVideo()
			case !a.player.videoAttachedAt.IsZero() && time.Since(a.player.videoAttachedAt) >= a.firstFrameWatchdogDeadline():
				a.handleNoVideoFrameEscalation(a.player.loadReqID, "首帧画面解码超时")
				return a.currentPlayerPositionAt(now), a.player.video, a.hasCurrentAttachedVideo()
			}
		}
	}
	if attached && vp != nil {
		if vp == a.player.video {
			if !a.settings.autoFitPlayerWindow {
				a.consumePlayerChannelSelectionForFit()
			} else if a.autoFitPlayerWindowPending() {
				if w, h := a.activePlayerSize(); w > 0 && h > 0 {
					a.maybeFitPlayerWindowToRelayVideo(a.player.videoReqID, w, h)
				}
			}
		}
		if vp.Ready() && canRecover && vp.Playing() && !vp.Buffering() &&
			a.notePlaybackProgressSample(vp.Position()) {
			ex.routeFailoverHops = 0
			ex.routeZeroProgressHops = 0
			a.player.autoNextHops = 0
		}
		liveDur := vp.Duration()
		if liveDur > 0 {
			a.player.knownDuration = liveDur
		}
		if vp.Ready() && canRecover && !a.player.loading && a.player.loadErr == "" &&
			a.player.lookback == nil && !a.player.isLocalFile && liveDur == 0 &&
			a.player.relaySess != nil && !a.isCurrentMediaFinite(0) &&
			!ex.fusionSyncHoldActive {
			if ex.observeRelayLivePosition(now, a.player.loadReqID, vp.Position()) {
				if ex.liveStallReconnects >= 3 {
					ex.liveStallSince = now
					a.player.loadErr = "直播流持续卡顿，自动重连失败"
					a.player.statusHint = a.player.loadErr
					a.handlePlaybackFailure(a.player.loadReqID)
					return a.currentPlayerPositionAt(now), a.player.video, a.hasCurrentAttachedVideo()
				} else if ex.lastStallReconnectAt.IsZero() || now.Sub(ex.lastStallReconnectAt) >= 15*time.Second {
					ex.lastStallReconnectAt = now
					ex.liveStallReconnects++
					ex.liveStallSince = now
					a.player.statusHint = "直播流卡顿，正在自动重连..."
					a.restartPlayerPlayback()
					return a.currentPlayerPositionAt(now), a.player.video, a.hasCurrentAttachedVideo()
				}
			}
		} else {
			ex.relayProgressSince = time.Time{}
		}
		if a.isCurrentDLNAReceivedMedia() {
			a.reportDLNAReceivedPosition(pos, a.effectivePlayerDuration())
		}
		if a.player.fusionEngine != nil && a.player.playing {
			driftMs, _ := a.player.fusionEngine.Step()
			if next := int(math.Round(driftMs)); next != ex.fusionDriftMs {
				ex.fusionDriftMs = next
				// The calibration card and the Info drawer print this live.
				a.syncFusionCalSignals()
			}
		}
	}
	return pos, vp, attached
}

// dockInsetAt returns the dock's horizontal inset for a window width. On a
// wide window the dock is constrained to a harmonious span and centred; a
// narrow one keeps a fixed 16 DIP gutter. The frame clock uses the same rule as
// the build so the volume capsule's hover region follows a live resize.
func (m *playerMount) dockInsetAt(winW float32) float32 {
	a := m.a
	if winW <= 0 || a.player.miniMode {
		return 16
	}
	maxDockW := float32(660)
	// The duration only widens the dock; the window width is the reactive
	// input here, so the duration read must not enrol this binding.
	if ui.Untrack(a.effectivePlayerDuration) > 0 {
		maxDockW = 820
	}
	if winW > maxDockW+32 {
		return (winW - maxDockW) / 2
	}
	return 16
}

// tickChrome advances the controls fade state machine and publishes the
// bindings the dock and scrims fade with.
func (m *playerMount) tickChrome(now time.Time, menuWasOpen bool, attached, pointerMoved bool) {
	a, ex := m.a, m.a.playerExtra()
	ready := a.player.playing && !a.player.loading && a.player.loadErr == "" &&
		a.activePlayerReady() && a.activePlayerPlaying() && !a.activePlayerBuffering() && !ex.fusionSyncHoldActive
	newPresentation := ex.chrome.reqID != a.player.loadReqID || ex.chrome.fullscreen != a.player.fullScreen || ex.chrome.native != a.hasNativePlayer()
	if newPresentation {
		ex.chrome.reqID, ex.chrome.fullscreen, ex.chrome.native = a.player.loadReqID, a.player.fullScreen, a.hasNativePlayer()
		ex.chrome.deadline = time.Time{}
		ex.shortExitTimeout = false
		ex.controlsHovered = false
	}
	if !m.pointerInside || !ready || newPresentation {
		m.hoverEligible = false
	} else if pointerMoved {
		m.hoverEligible = true
	}
	if a.player.miniMode || a.player.controlsHidden || a.player.drawerOpen ||
		a.player.dlnaModalOpen || ex.subAdjustMode || ex.fusionCalOpen {
		ex.videoAdjustOpen = false
		a.player.volumePopoverOpen = false
	}
	holdsChrome := func(menu, draggingVolume bool) bool {
		return a.player.drawerOpen || a.player.dlnaModalOpen || a.player.volumePopoverOpen ||
			ex.fusionCalOpen || ex.subAdjustMode || ex.videoAdjustOpen || menu || ex.seekDragging || draggingVolume
	}
	held := holdsChrome(menuWasOpen, ex.volumeDragging)
	if !ready || holdsChrome(false, ex.volumeDragging) {
		a.player.controlsHidden = false
	}
	input := playerChromeInput{ready: ready, held: held, hovered: ex.controlsHovered,
		manual: a.player.controlsHidden, outside: ex.shortExitTimeout}
	ex.chrome.update(now, input)
	hideChrome := ex.chrome.hidden
	if hideChrome {
		m.hoverEligible = false
	}
	fade, animating := ex.controlsFade.Opacity(now, hideChrome)
	if !a.activePlayerAttached() {
		ex.controlsFade = playerControlsFadeState{}
		fade = 1
		animating = false
	}
	m.fade = fade
	m.fadeAnimating = animating
	m.chromeHidden = hideChrome
	paintControls := menuWasOpen || !playerControlsFadeSkip(fade, hideChrome)
	m.paintControls = paintControls
	m.ui.fade.Set(fade)
	m.ui.paintControls.Set(paintControls)
	m.ui.chromeHidden.Set(hideChrome)
	if m.volBtnHovered && m.pointerInside && !a.player.miniMode && !ex.videoAdjustOpen && !a.player.drawerOpen &&
		(pointerMoved || m.hoverEligible || a.player.volumePopoverOpen) && !a.player.volumePopoverOpen {
		a.player.volumePopoverOpen = true
		m.afterChromeMutation()
	}
	if a.player.volumePopoverOpen && m.pointerInside {
		win := m.w.size.Peek()
		// The dock's inset follows the live window width; re-centre it here so
		// the bridge region matches the seam built by the chrome.
		if win.Width > 0 {
			m.dockSideInset = m.dockInsetAt(win.Width)
		}
		left := win.Width - m.dockSideInset - m.rightPillW
		right := win.Width - m.dockSideInset
		// Recompute the seam hover every tick: it must clear as soon as the
		// pointer leaves the seam, or moving sideways onto the picture would
		// leave the capsule stuck open. The capsule's own hover handlers still
		// report their region through volPopHovered.
		m.volSeamHovered = m.pointerX >= left && m.pointerX <= right && m.pointerY >= win.Height-56 && m.pointerY <= win.Height-46
		if m.volSeamHovered {
			m.dockHovered = true
		}
	} else {
		m.volSeamHovered = false
	}
	if a.player.volumePopoverOpen && !m.volBtnHovered && !m.volPopHovered && !m.volSeamHovered && !m.volDragging &&
		(m.pointerInside || m.lastPointerWasInside || ex.shortExitTimeout) {
		a.player.volumePopoverOpen = false
	}
	nowHovered := m.pointerInside && ready && (m.hoverEligible || ex.volumeDragging || ex.seekDragging) &&
		(m.topBarHovered || m.dockHovered || m.hudHovered)
	if nowHovered != ex.controlsHovered || held != holdsChrome(menuWasOpen, m.volDragging) {
		ex.controlsHovered = nowHovered
	}
	ex.volumeDragging = m.volDragging
	ex.seekDragging = m.seekDragging
	pictureSurface := a.activeNativeSurface()
	if pictureSurface == nil && ex.nativePictureRetained {
		pictureSurface = a.player.nativeSurf
	}
	if ch, ok := pictureSurface.(nativeChromeHider); ok {
		ex.relayChrome.restore(a.player.fullScreen)
		ch.SetChromeHidden(hideChrome)
	} else if applyRelayWindowChrome != nil {
		ex.relayChrome.sync(a.currentPlayerWindow(), fade, a.player.fullScreen)
	}
}

// tickReadouts publishes the transport texts, slider marks and HUD values the
// chrome binds between remounts.
func (m *playerMount) tickReadouts(now time.Time, pos, effDur time.Duration) {
	a, ex := m.a, m.a.playerExtra()
	m.p.seekPos.Set(a.player.seekPos)
	m.p.volume.Set(a.player.volume)
	m.ui.seekReadout.Set(formatMediaTimeReadout(pos, effDur))
	var bitrateVal int64
	if a.player.metrics != nil {
		bitrateVal = a.player.metrics.VideoBitrate
	}
	if a.hasNativePlayer() && a.playerExtra().displayBitrateBps > 0 {
		bitrateVal = a.playerExtra().displayBitrateBps
	}
	bitrateText := ""
	if bitrateVal > 0 {
		bitrateText = formatAPTVCompactBitrate(bitrateVal)
	}
	m.ui.hudBitrate.Set(bitrateText)
	speedText := "0 KB/s"
	if attached := a.activePlayerAttached(); attached && !a.player.isLocalFile {
		if bps := a.currentPlayerDisplaySpeedBps(now); bps > 0 {
			speedText = a.playerExtra().networkSpeedReadout(bps)
		}
	}
	m.ui.hudSpeed.Set(speedText)
	marks := aptvSliderMarks{}
	if playerABLoopArmed(ex.abLoopA, ex.abLoopB) && effDur > 0 {
		marks.ABStart = ex.abLoopA
		marks.ABEnd = ex.abLoopB
		marks.ABDuration = effDur.Seconds()
	}
	// The dock's seek slider paints the A-B loop band and the volume unity
	// tick from this binding; nothing else writes it, so an armed loop would
	// otherwise never appear.
	if marks != m.ui.seekMarks.Peek() {
		m.ui.seekMarks.Set(marks)
	}
	if ex.screenshotBusy != m.ui.screenshotBusy.Peek() {
		m.ui.screenshotBusy.Set(ex.screenshotBusy)
	}
	m.ui.subtitleOn.Set(a.player.subtitleMode != 0)
	x, y := a.floatingSubtitleCenter()
	if float32(x) != m.ui.subCenterX.Peek() {
		m.ui.subCenterX.Set(float32(x))
	}
	if float32(y) != m.ui.subCenterY.Peek() {
		m.ui.subCenterY.Set(float32(y))
	}
}

// tickCaptions publishes the subtitle overlay text for the current position and
// keeps the cue lookups' repaint boundaries scheduled.
func (m *playerMount) tickCaptions(now time.Time, pos time.Duration) {
	a := m.a
	if a.player.subtitleMode == 0 {
		if !m.ui.captionEmpty.Peek() {
			m.ui.caption.Set(playerCaptionView{})
			m.ui.captionEmpty.Set(true)
		}
		return
	}
	view := m.playerCaptionAt(now, pos)
	if view != m.ui.caption.Peek() {
		m.ui.caption.Set(view)
	}
	m.ui.captionEmpty.Set(view.orig == "" && view.trans == "" && view.status == "" && view.warning == "")
}

// playerCaptionAt resolves the caption text at pos, scheduling the translation
// retries and cue boundaries through m.captionWait.
func (m *playerMount) playerCaptionAt(now time.Time, pos time.Duration) playerCaptionView {
	a, ex := m.a, m.a.playerExtra()
	var view playerCaptionView
	offsetMs := int64(a.player.subOffsetMs)
	if len(a.player.subLiveLines) > 0 {
		finite := a.liveASROverlayFinite()
		const captionHold = 12 * time.Second
		livePos := nativeSubtitleOffsetTime(pos, -offsetMs)
		for i := len(a.player.subLiveLines) - 1; i >= 0; i-- {
			line := a.player.subLiveLines[i]
			if finite {
				if line.MediaEnd == 0 || livePos < line.MediaStart || livePos-line.MediaEnd >= captionHold {
					continue
				}
			} else if !line.Timestamp.IsZero() {
				age := nativeSubtitleOffsetTime(now.Sub(line.Timestamp), -offsetMs)
				if age < 0 {
					m.captionWait = minDuration(m.captionWait, -age)
					continue
				}
				if age >= captionHold {
					break
				}
				m.captionWait = minDuration(m.captionWait, captionHold-age)
			}
			// "仅译文" shows the translation alone once it exists; until then
			// the bubble falls back to the original line.
			if a.settings.subTranslationMode == "仅译文" && line.Translated != "" {
				view.orig, view.trans = "", line.Translated
			} else {
				view.orig, view.trans = line.Original, line.Translated
			}
			break
		}
	}
	if view.orig == "" && view.trans == "" && len(a.player.subCues) > 0 {
		activeIndices, nextChange, hasNext := ex.nativeSubBridge.ActiveCues(a.player.subCues, ex.subCuesGen, pos, offsetMs)
		cuePlaying := a.player.playing && !a.playerSleepProtected() && a.player.loadErr == "" && !a.activePlayerEnded()
		if cuePlaying && !a.hasNativePlayer() && a.player.video != nil && ui.Untrack(func() bool { return a.player.video.Ended() }) {
			cuePlaying = false
		}
		if wait := nativeSubtitleRepaintDelay(cuePlaying, hasNext, pos, nextChange, a.player.rateIdx); wait > 0 {
			m.captionWait = minDuration(m.captionWait, wait)
		}
		cueIDs := ex.ensureSubCueIDs(a.player.subCues)
		reqID := a.player.loadReqID
		subGen := a.player.subGen
		transGen := a.player.subTransGen
		busyRetry := ex.nativeSubBridge.busyRetryPending &&
			ex.nativeSubBridge.transAttemptLoad == reqID &&
			ex.nativeSubBridge.transAttemptSub == subGen &&
			ex.nativeSubBridge.transAttemptGen == transGen
		ex.nativeSubBridge.syncTranslationState(reqID, subGen, transGen, a.player.lastCueAttempt, a.player.lastCueTriedAt)
		ex.nativeSubBridge.busyRetryPending = false
		if len(activeIndices) == 0 {
			ex.nativeSubBridge.setLastActiveCueIDs(nil)
			ex.subTransError = ""
		} else {
			activeIDs := make([]uint64, len(activeIndices))
			for i, idx := range activeIndices {
				id := cueIDs[idx]
				activeIDs[i] = id
				if a.player.subCues[idx].Translated != "" {
					ex.nativeSubBridge.clearCueTranslationError(id)
				}
			}
			ex.nativeSubBridge.setLastActiveCueIDs(activeIDs)
			ex.subTransError = ex.nativeSubBridge.activeCueTranslationError(activeIDs)
			view.orig, view.trans = joinActiveSubtitleCues(a.player.subCues, activeIndices, a.settings.subTranslationMode == "仅译文")
			if a.cueTranslationEnabled() && a.subTranslator != nil && a.hasDispatcher() {
				tmNow := now
				ex.nativeSubBridge.pruneCueTranslationAttempts(tmNow)
				tr := a.subTranslator
				inFlight := ex.currentSubCueInFlight()
				localAvail := maxCueTranslationInFlight - int(inFlight.Load())
				trAvail := tr.AvailableCapacity()
				budget := min(localAvail, trAvail)
				var mediaCtx subtitle.MediaContext
				mediaCtxReady := false
				deferredForCapacity := false
				hasUntranslated := false
				for i, idx := range activeIndices {
					cueIdx := idx
					cueID := activeIDs[i]
					cue := a.player.subCues[cueIdx]
					if cue.Translated != "" || cue.Text == "" {
						continue
					}
					hasUntranslated = true
					if !ex.nativeSubBridge.canAttemptCueTranslation(cueID, cue, tmNow, a.player.lastCueAttempt, a.player.lastCueTriedAt) {
						continue
					}
					if budget <= 0 {
						deferredForCapacity = true
						break
					}
					budget--
					ex.nativeSubBridge.markCueTranslationInFlight(reqID, subGen, transGen, cueID)
					inFlight.Add(1)
					a.player.lastCueAttempt = cue
					a.player.lastCueTriedAt = tmNow
					if !mediaCtxReady {
						mediaCtx = a.subtitleMediaContext()
						mediaCtxReady = true
					}
					textCopy := cue.Text
					cueStart := cue.Start
					ctxLines := a.sidecarTranslationContextLines(cueIdx)
					go func() {
						released := false
						releaseInFlight := func() {
							if !released {
								released = true
								releasePlayerCueTranslationWorker(inFlight)
							}
						}
						defer releaseInFlight()
						ctx, cancel := context.WithTimeout(a.baseContext(), 8*time.Second)
						defer cancel()
						res, err := translateSubtitleCueFn(ctx, tr, textCopy, ctxLines, mediaCtx)
						cancel()
						releaseInFlight()
						if err != nil {
							busy := errors.Is(err, subtitle.ErrTranslationBusy)
							a.dispatchUI(changePlayerCaptions, func() {
								if a.player.loadReqID != reqID || a.player.subGen != subGen || a.player.subTransGen != transGen {
									return
								}
								ex := a.playerExtra()
								ex.nativeSubBridge.clearCueTranslationInFlight(cueID)
								if busy {
									ex.nativeSubBridge.clearCueTranslationCooldown(cueID)
									if ex.nativeSubBridge.lastAttemptCueID == cueID &&
										len(ex.nativeSubBridge.transInFlight) == 0 &&
										len(ex.nativeSubBridge.transAttempts) == 0 &&
										len(ex.nativeSubBridge.transErrors) == 0 {
										a.player.lastCueAttempt = subtitle.Cue{}
										a.player.lastCueTriedAt = time.Time{}
										ex.nativeSubBridge.lastAttemptCueID = 0
									}
									ex.nativeSubBridge.busyRetryPending = true
									return
								}
								ex.nativeSubBridge.recordCueTranslationCooldown(reqID, subGen, transGen, cueID, time.Now())
								if a.settings.validateTranslation {
									ids := ex.ensureSubCueIDs(a.player.subCues)
									if findCueIndexByID(a.player.subCues, ids, cueIdx, cueID, cueStart) >= 0 {
										msg := i18n.T(a.settings.language, "字幕翻译失败：") + err.Error()
										ex.nativeSubBridge.recordCueTranslationError(reqID, subGen, transGen, cueID, msg)
										ex.subTransError = ex.nativeSubBridge.activeCueTranslationError(ex.nativeSubBridge.lastActiveIDs)
									}
								}
							})
							return
						}
						a.dispatchUI(changePlayerCaptions, func() {
							if a.player.loadReqID != reqID || a.player.subGen != subGen || a.player.subTransGen != transGen {
								return
							}
							ex := a.playerExtra()
							ex.nativeSubBridge.clearCueTranslationInFlight(cueID)
							if res == "" {
								ex.nativeSubBridge.recordCueTranslationCooldown(reqID, subGen, transGen, cueID, time.Now())
								return
							}
							ex.nativeSubBridge.clearCueTranslationCooldown(cueID)
							ex.nativeSubBridge.clearCueTranslationError(cueID)
							ids := ex.ensureSubCueIDs(a.player.subCues)
							if targetIdx := findCueIndexByID(a.player.subCues, ids, cueIdx, cueID, cueStart); targetIdx >= 0 {
								a.player.subCues[targetIdx].Translated = res
							}
							ex.subTransError = ex.nativeSubBridge.activeCueTranslationError(ex.nativeSubBridge.lastActiveIDs)
						})
					}()
				}
				if (deferredForCapacity || (busyRetry && hasUntranslated)) && inFlight.Load() == 0 && !a.playerSleepProtected() {
					m.captionWait = minDuration(m.captionWait, 250*time.Millisecond)
				}
			}
		}
	}
	view.status = a.player.subStatus
	if a.settings.validateTranslation {
		view.warning = ex.subTransError
	}
	// The display mode is part of the projection: switching to 仅译文 must
	// rebuild the overlay even while paused, with overlapping cues on screen.
	view.mode = fmt.Sprintf("%d|%s", a.player.subtitleMode, a.settings.subTranslationMode)
	return view
}

// tickOSD publishes the gesture OSD's label, fade and progress.
func (m *playerMount) tickOSD(now time.Time) {
	ex := m.a.playerExtra()
	osd := &ex.gestureOSD
	alpha := osd.Opacity(now)
	if m.reduceMotion != nil && m.reduceMotion() {
		// Reduced motion paints the pill at full opacity for its whole life;
		// the frame clock retires it when it expires.
		alpha = 1
	}
	active := osd.Active(now)
	if active != m.ui.osdVisible.Peek() {
		m.ui.osdVisible.Set(active)
	}
	if active {
		if osd.label != m.ui.osdLabel.Peek() {
			m.ui.osdLabel.Set(osd.label)
		}
		m.ui.osdAlpha.Set(alpha)
		if k := int(osd.kind); k != m.ui.osdKind.Peek() {
			m.ui.osdKind.Set(k)
		}
		m.ui.osdProgress.Set(osd.progress)
	}
}

// tickZap publishes the numeric channel-entry pill.
func (m *playerMount) tickZap(now time.Time) {
	a, ex := m.a, m.a.playerExtra()
	digits := ex.channelZap.digits
	errorText := ""
	if digits == "" {
		if ex.channelZapError == "" || !now.Before(ex.channelZapErrorUntil) {
			ex.channelZapError = ""
			if m.ui.zapDigits.Peek() != "" || m.ui.zapPreview.Peek() != "" {
				m.ui.zapDigits.Set("")
				m.ui.zapPreview.Set("")
				m.ui.zapBad.Set(false)
			}
			return
		}
		errorText = m.tr(ex.channelZapError)
	}
	preview := errorText
	bad := false
	if digits != "" {
		if _, name, ok := ex.resolveChannelZapTarget(a.player.playlist, digits); ok {
			preview = name
		} else {
			preview = m.tr("无对应频道")
			bad = true
		}
	} else {
		bad = true
	}
	m.ui.zapDigits.Set(digits)
	m.ui.zapPreview.Set(preview)
	m.ui.zapBad.Set(bad)
	m.ui.zapProgress.Set(ex.channelZap.CountdownRatio(now))
}

// tickGuideClock publishes the guide clock and refreshes the live row labels.
func (m *playerMount) tickGuideClock(now time.Time) {
	if now.Truncate(time.Second) != m.ui.guideNow.Peek().Truncate(time.Second) {
		m.ui.guideNow.Set(now)
	}
}

// scheduleSleepCheck keeps the sleep timer alive across hidden windows: it is
// an app-session timer, not a window-repaint producer.
func (m *playerMount) scheduleSleepCheck() {
	a := m.a
	deadline := a.playerExtra().sleepTimerDeadline
	if deadline.IsZero() {
		if m.stopSleep != nil {
			m.stopSleep()
			m.stopSleep = nil
		}
		return
	}
	wait := deadline.Sub(m.now())
	if wait < 0 {
		wait = 0
	}
	if m.stopSleep != nil {
		m.stopSleep()
	}
	m.sleepGen++
	gen := m.sleepGen
	m.stopSleep = m.after(wait+time.Millisecond, func() {
		if gen != m.sleepGen {
			return
		}
		m.stopSleep = nil
		if a.checkPlayerSleepTimer(m.now()) {
			a.publishUI(changePlayerChrome)
			m.syncChromeKey()
		}
		m.scheduleSleepCheck()
	})
}

// registerShortcuts binds every player action through A2's capture-aware
// registration, and the fixed chords through ui.Shortcut.
func (m *playerMount) registerShortcuts() {
	a := m.a
	// Handlers resolve the current extra state on every key press instead of
	// capturing the object once: closing a session resets that object in place,
	// and a re-created one must never leave these closures behind.
	ex := func() *playerExtraState { return a.playerExtra() }
	blocked := func() bool {
		// Read the menu bindings directly as well as the frame snapshot: a
		// shortcut arriving in the same frame a menu opened must not slip past
		// while the derived gate's Watch apply is still queued.
		menuOpen := m.menuWasOpen || m.ui.gearMenuOpen.Peek() || m.ui.canvasMenuOpen.Peek() ||
			m.ui.subMenuOpen.Peek() || m.ui.enhMenuOpen.Peek() ||
			m.ui.sleepMenuOpen.Peek() || m.ui.castMenuOpen.Peek()
		return menuOpen || ex().fusionCalOpen || a.player.dlnaModalOpen || m.focusTakesText() ||
			m.ui.filterFocused.Peek() || m.ui.epgFocused.Peek() ||
			ex().filterFocused || ex().isEPGSearchFocused()
	}
	shortcutBlocked := func() bool { return blocked() || ex().subAdjustMode }
	miniChrome := func() bool { return a.player.miniMode && !a.player.fullScreen }
	zapAllowed := func() bool { return m.zapAllowed() }
	onAction := func(id string, fn func()) { a.bindPlayerShortcut(m.w, blocked, id, fn) }
	onShortcut := func(mods ui.Modifiers, key ui.Key, fn func()) {
		ui.Shortcut(mods, key, func() {
			if blocked() {
				return
			}
			fn()
		})
	}
	onAction("player.play_pause", func() {
		if m.shortcutRepeat() || blocked() {
			return
		}
		a.notePlayerInteraction()
		a.togglePlayerPlayPause()
		m.afterChromeMutation()
	})
	switchChannelDir := func(dir int) {
		if m.shortcutRepeat() || blocked() || a.player.drawerOpen {
			return
		}
		a.notePlayerInteraction()
		a.switchPlayerChannel(dir, true)
		m.afterChromeMutation()
	}
	onAction("player.prev_channel", func() { switchChannelDir(-1) })
	onAction("player.next_channel", func() { switchChannelDir(1) })
	onAction("player.seek_backward", func() {
		if m.shortcutRepeat() || blocked() {
			return
		}
		a.notePlayerInteraction()
		if d := a.effectivePlayerDuration(); d > 0 && a.activePlayerAttached() {
			a.seekPlayerTo(max(0, a.currentPlayerPosition()-10*time.Second), d)
		}
	})
	onAction("player.seek_forward", func() {
		if m.shortcutRepeat() || blocked() {
			return
		}
		a.notePlayerInteraction()
		if d := a.effectivePlayerDuration(); d > 0 && a.activePlayerAttached() {
			a.seekPlayerTo(min(d, a.currentPlayerPosition()+10*time.Second), d)
		}
	})
	onAction("player.toggle_mute", func() {
		if m.shortcutRepeat() || blocked() || ex().subAdjustMode {
			return
		}
		a.notePlayerInteraction()
		a.player.muted = !a.player.muted
		a.reportDLNAReceivedAudio(false, true)
		a.applyPlayerAudio(false, true)
		ex().gestureOSD.ShowMute(m.now(), a.player.muted, m.tr)
		m.afterChromeMutation()
	})
	onAction("player.toggle_hud", func() {
		if m.shortcutRepeat() || ex().subAdjustMode || blocked() {
			return
		}
		if a.player.controlsHidden || ex().chrome.hidden {
			a.player.controlsHidden = false
			ex().chrome.hidden = false
			a.notePlayerInteraction()
		} else {
			a.player.controlsHidden = true
		}
		m.afterChromeMutation()
	})
	toggleFullScreenShortcut := func() {
		if m.shortcutRepeat() || blocked() || ex().subAdjustMode {
			return
		}
		a.notePlayerInteraction()
		a.togglePlayerFullScreen()
		m.afterChromeMutation()
	}
	onAction("player.toggle_fullscreen", toggleFullScreenShortcut)
	if (m.window == nil || m.window.menuHandlesF11 == nil || !m.window.menuHandlesF11()) &&
		a.playerFullscreenF11Available() && a.shortcutReg().BindingFor("player.toggle_fullscreen") != (ShortcutBinding{Key: ui.KeyF11}) {
		ui.Shortcut(0, ui.KeyF11, toggleFullScreenShortcut)
	}
	plusHandler := func() {
		if m.shortcutRepeat() || blocked() || ex().subAdjustMode {
			return
		}
		a.notePlayerInteraction()
		ceiling := a.playerVolumeCeiling()
		next, nextUnityStop := keyboardVolumeStep(a.player.volume, ceiling, ex().volumeUnityStop)
		ex().volumeUnityStop = nextUnityStop
		a.player.volume = max(0, next)
		unmuted := a.player.muted && !a.mainPlayerMutedBySplit()
		if unmuted {
			a.player.muted = false
		}
		a.reportDLNAReceivedAudio(true, unmuted)
		a.applyPlayerAudio(true, unmuted)
		ex().gestureOSD.ShowVolume(m.now(), a.player.volume, a.player.muted, m.tr)
		m.afterChromeMutation()
	}
	onAction("player.volume_up", plusHandler)
	if b := a.shortcutReg().BindingFor("player.volume_up"); b == (ShortcutBinding{Key: ui.KeyEqual}) {
		onShortcut(ui.Shift, ui.KeyEqual, plusHandler)
	}
	onAction("player.volume_down", func() {
		if m.shortcutRepeat() || blocked() || ex().subAdjustMode {
			return
		}
		a.notePlayerInteraction()
		ex().volumeUnityStop = false
		a.player.volume = max(0, a.player.volume-0.05)
		a.reportDLNAReceivedAudio(true, false)
		a.applyPlayerAudio(true, false)
		ex().gestureOSD.ShowVolume(m.now(), a.player.volume, a.player.muted, m.tr)
		m.afterChromeMutation()
	})
	ui.Shortcut(0, ui.KeyEscape, func() {
		if m.shortcutRepeat() {
			return
		}
		a.notePlayerInteraction()
		if ex().channelZap.Active() {
			ex().channelZap.Reset()
			ex().channelZapError = ""
			ex().channelZapErrorUntil = time.Time{}
			m.afterChromeMutation()
			return
		}
		if ex().fusionCalOpen {
			a.cancelFusionCalibrationOverlay()
			m.afterChromeMutation()
			return
		}
		if ex().subAdjustMode {
			a.cancelSubtitlePositionAdjust()
			m.afterChromeMutation()
			return
		}
		if a.player.volumePopoverOpen {
			a.player.volumePopoverOpen = false
		} else if ex().videoAdjustOpen {
			ex().videoAdjustOpen = false
		} else if (m.ui.filterFocused.Peek() || ex().filterFocused) && a.player.channelFilter != "" {
			a.player.channelFilter = ""
		} else if (m.ui.epgFocused.Peek() || ex().isEPGSearchFocused()) && ex().epgSearchQuery != "" {
			ex().epgSearchQuery = ""
		} else if a.player.dlnaModalOpen {
			a.player.dlnaModalOpen = false
			a.cancelDLNADiscovery()
		} else if a.player.drawerOpen {
			a.player.drawerOpen = false
		} else if a.player.controlsHidden {
			a.player.controlsHidden = false
		} else if a.player.fullScreen {
			a.togglePlayerFullScreen()
		}
		m.afterChromeMutation()
	})
	onAction("player.toggle_info", func() {
		if m.shortcutRepeat() || shortcutBlocked() || miniChrome() {
			return
		}
		a.notePlayerInteraction()
		if a.hasPlayerCompanionWindows() {
			a.openPlayerInfoWindow()
			return
		}
		if a.player.drawerOpen && a.player.drawerTab == 0 {
			a.player.drawerOpen = false
		} else {
			a.player.drawerTab = 0
			a.player.drawerOpen = true
		}
		m.afterChromeMutation()
	})
	onAction("player.toggle_epg", func() {
		if m.shortcutRepeat() || shortcutBlocked() || miniChrome() {
			return
		}
		a.notePlayerInteraction()
		if a.hasPlayerCompanionWindows() {
			a.openPlayerEPGWindow()
			return
		}
		if a.player.drawerOpen && a.player.drawerTab == 1 {
			a.player.drawerOpen = false
		} else {
			a.player.drawerTab = 1
			a.player.drawerOpen = true
		}
		m.afterChromeMutation()
	})
	onAction("player.toggle_channel_list", func() {
		if m.shortcutRepeat() || shortcutBlocked() || miniChrome() || len(a.player.playlist) < 2 {
			return
		}
		a.notePlayerInteraction()
		if a.player.drawerOpen && a.player.drawerTab == 3 {
			a.player.drawerOpen = false
		} else {
			a.player.drawerTab = 3
			a.player.drawerOpen = true
		}
		m.afterChromeMutation()
	})
	onAction("player.toggle_pip", func() {
		if m.shortcutRepeat() || shortcutBlocked() {
			return
		}
		a.notePlayerInteraction()
		a.togglePlayerPiP()
		m.afterChromeMutation()
	})
	onAction("player.toggle_pin", func() {
		if m.shortcutRepeat() || shortcutBlocked() {
			return
		}
		a.notePlayerInteraction()
		a.player.pinned = !a.player.pinned
		if m.window != nil && m.window.setPinned != nil {
			m.window.setPinned(a.player.pinned)
		}
		m.afterChromeMutation()
	})
	onAction("player.reconnect", func() {
		if m.shortcutRepeat() || shortcutBlocked() || a.player.channel == nil {
			return
		}
		a.notePlayerInteraction()
		a.reconnectPlayerPlayback()
	})
	ui.Shortcut(0, ui.KeyS, func() {
		if m.shortcutRepeat() || shortcutBlocked() || a.player.channel == nil {
			return
		}
		a.notePlayerInteraction()
		a.capturePlayerScreenshotAsync()
		m.afterChromeMutation()
	})
	for i, key := range []ui.Key{ui.Key0, ui.Key1, ui.Key2, ui.Key3, ui.Key4, ui.Key5, ui.Key6, ui.Key7, ui.Key8, ui.Key9} {
		digit := byte('0' + i)
		ui.Shortcut(0, key, func() {
			if m.shortcutRepeat() || !zapAllowed() {
				return
			}
			a.notePlayerInteraction()
			m.a.playerExtra().channelZap.AppendDigit(digit, m.now())
		})
	}
	ui.Shortcut(0, ui.KeyBackspace, func() {
		if m.shortcutRepeat() || !zapAllowed() || !m.a.playerExtra().channelZap.Active() {
			return
		}
		a.notePlayerInteraction()
		m.a.playerExtra().channelZap.Backspace(m.now())
	})
	ui.DynamicOn(func() int { return m.ui.enterMode.Get() }, func(mode int) {
		if mode == 0 {
			return
		}
		ui.Shortcut(0, ui.KeyEnter, func() {
			if m.shortcutRepeat() {
				return
			}
			switch mode {
			case 1:
				a.saveFusionCalibrationOverlay()
			case 2:
				a.saveSubtitlePositionAdjust()
			case 3:
				a.notePlayerInteraction()
				a.commitPlayerChannelZap(m.now(), zapAllowed())
			}
			m.afterChromeMutation()
		})
	})
	ui.DynamicOn(func() int { return m.ui.arrowMode.Get() }, func(mode int) {
		switch mode {
		case 1:
			nudge := func(dx, dy float64) {
				if m.shortcutRepeat() {
					return
				}
				a.notePlayerInteraction()
				a.nudgeFloatingSubtitleCenter(dx, dy)
				m.syncSubtitlePosition()
			}
			ui.Shortcut(0, ui.KeyUp, func() { nudge(0, -0.03) })
			ui.Shortcut(0, ui.KeyDown, func() { nudge(0, 0.03) })
			ui.Shortcut(0, ui.KeyLeft, func() { nudge(-0.03, 0) })
			ui.Shortcut(0, ui.KeyRight, func() { nudge(0.03, 0) })
		case 2:
			ui.Shortcut(0, ui.KeyLeft, func() {
				a.notePlayerInteraction()
				a.fusionCalibrationStep(-1, m.now(), m.shortcutRepeat())
			})
			ui.Shortcut(0, ui.KeyRight, func() {
				a.notePlayerInteraction()
				a.fusionCalibrationStep(1, m.now(), m.shortcutRepeat())
			})
		default:
			ui.Shortcut(0, ui.KeyLeft, func() {
				a.notePlayerInteraction()
				if !blocked() && a.activePlayerAttached() {
					if d := a.effectivePlayerDuration(); d > 0 {
						a.seekPlayerTo(max(0, a.currentPlayerPosition()-10*time.Second), d)
					}
				}
			})
			ui.Shortcut(0, ui.KeyRight, func() {
				a.notePlayerInteraction()
				if !blocked() && a.activePlayerAttached() {
					if d := a.effectivePlayerDuration(); d > 0 {
						a.seekPlayerTo(min(d, a.currentPlayerPosition()+10*time.Second), d)
					}
				}
			})
		}
	})
	// Picture shortcuts mutate the canonical transform outside the picture-adjust
	// card, so each publishes the chrome: the card re-projects its sliders and
	// toggles from the model instead of showing the values it opened with.
	rotateVideo := func() {
		if m.shortcutRepeat() || blocked() || !a.playerVideoControlsAvailable() {
			return
		}
		a.notePlayerInteraction()
		t := a.player.videoTransform
		t.RotateDeg = (player.NormalizeVideoTransform(t).RotateDeg + 90) % 360
		a.applyPlayerVideoTransform(t)
		m.afterChromeMutation()
	}
	ui.Shortcut(ui.Shift, ui.KeyR, rotateVideo)
	ui.Shortcut(ui.Shift, ui.KeyH, func() {
		if m.shortcutRepeat() || blocked() || !a.playerVideoControlsAvailable() {
			return
		}
		a.notePlayerInteraction()
		t := a.player.videoTransform
		t.FlipH = !t.FlipH
		a.applyPlayerVideoTransform(t)
		m.afterChromeMutation()
	})
	ui.Shortcut(ui.Shift, ui.KeyV, func() {
		if m.shortcutRepeat() || blocked() || !a.playerVideoControlsAvailable() {
			return
		}
		a.notePlayerInteraction()
		t := a.player.videoTransform
		t.FlipV = !t.FlipV
		a.applyPlayerVideoTransform(t)
		m.afterChromeMutation()
	})
	zoomStep := func(delta float64) {
		if m.shortcutRepeat() || blocked() || !a.playerVideoControlsAvailable() {
			return
		}
		a.notePlayerInteraction()
		t := a.player.videoTransform
		t.Zoom = player.NormalizeVideoTransform(t).Zoom + delta
		a.applyPlayerVideoTransform(t)
		m.afterChromeMutation()
	}
	ui.Shortcut(ui.Alt, ui.KeyEqual, func() { zoomStep(0.05) })
	ui.Shortcut(ui.Alt, ui.KeyMinus, func() { zoomStep(-0.05) })
	ui.Shortcut(ui.Alt, ui.Key0, func() {
		if m.shortcutRepeat() || blocked() || !a.playerVideoControlsAvailable() {
			return
		}
		a.notePlayerInteraction()
		t := a.player.videoTransform
		t.Zoom = 1
		a.applyPlayerVideoTransform(t)
		m.afterChromeMutation()
	})
	ui.Shortcut(ui.Shift, ui.KeyC, func() {
		if m.shortcutRepeat() || blocked() || !a.playerVideoControlsAvailable() || miniChrome() {
			return
		}
		a.notePlayerInteraction()
		a.setPlayerVideoAdjustOpen(!ex().videoAdjustOpen)
		a.player.volumePopoverOpen = false
		m.afterChromeMutation()
	})
	ui.Shortcut(0, ui.KeyL, func() {
		if m.shortcutRepeat() || blocked() {
			return
		}
		a.notePlayerInteraction()
		next := "off"
		switch playerLoopMode(a.settings.loopMode) {
		case "off":
			next = "single"
		case "single":
			next = "list"
		}
		a.settings.loopMode = next
		a.applyPlayerLoopMode()
		_ = a.persistUIState()
		loopLabels := map[string]string{"off": "关闭", "single": "单曲循环", "list": "列表循环"}
		ex().gestureOSD.Show(playerGestureOSDSpeed, m.tr("循环模式")+localeColon(a.settings.language)+m.tr(loopLabels[next]), 0, m.now())
	})
	ui.Shortcut(0, ui.KeyBracketLeft, func() {
		if m.shortcutRepeat() || blocked() || !a.playerABLoopAvailable() {
			return
		}
		a.notePlayerInteraction()
		a.setPlayerABLoopA()
		ex().gestureOSD.Show(playerGestureOSDSpeed, m.tr("已设置 A-B 起点 A"), 0, m.now())
		m.afterChromeMutation()
	})
	ui.Shortcut(0, ui.KeyBracketRight, func() {
		if m.shortcutRepeat() || blocked() {
			return
		}
		a.notePlayerInteraction()
		if a.setPlayerABLoopB() {
			ex().gestureOSD.Show(playerGestureOSDSpeed, m.tr("已设置 A-B 终点 B"), 0, m.now())
			m.afterChromeMutation()
		}
	})
	ui.Shortcut(0, ui.KeyBackslash, func() {
		if m.shortcutRepeat() || blocked() || ex().abLoopA < 0 {
			return
		}
		a.notePlayerInteraction()
		a.applyPlayerABLoop(-1, -1)
		ex().gestureOSD.Show(playerGestureOSDSpeed, m.tr("已清除 A-B 循环"), 0, m.now())
		m.afterChromeMutation()
	})
}

// beginMenu runs as a player menu starts building: a menu and the volume
// popover never share the chrome, so the popover closes. The open-menu gate
// itself is derived from the menu buttons' Open bindings in mountPlayer; an
// OnCleanup registered here would never run, because MyGo builds menus with no
// owning element.
func (m *playerMount) beginMenu() {
	if m.a.player.volumePopoverOpen {
		m.a.player.volumePopoverOpen = false
		m.afterChromeMutation()
	}
}

// afterChromeMutation publishes the player chrome after a handler changed the
// canonical model.
func (m *playerMount) afterChromeMutation() {
	m.syncChromeKey()
	m.a.publishUI(changePlayerChrome)
}

// resetDragState clears every pointer-drag and hover flag a remounting chrome
// subtree could otherwise leave behind.
func (m *playerMount) resetDragState() {
	ex := m.a.playerExtra()
	m.seekDragging = false
	m.volDragging = false
	m.dockHovered = false
	m.volBtnHovered = false
	m.volPopHovered = false
	m.volSeamHovered = false
	ex.seekDragging = false
	ex.volumeDragging = false
	if m.ui.seekDragging.Peek() {
		m.ui.seekDragging.Set(false)
	}
	if m.ui.volDragging.Peek() {
		m.ui.volDragging.Set(false)
	}
}

// syncSubtitlePosition mirrors the floating subtitle center into its bindings.
func (m *playerMount) syncSubtitlePosition() {
	x, y := m.a.floatingSubtitleCenter()
	m.ui.subCenterX.Set(float32(x))
	m.ui.subCenterY.Set(float32(y))
}

// tickPlayerLiveEPGAt loads the foreground guide when its refresh interval
// elapsed and returns how long until the next check. It replaces the old
// render-time tickPlayerLiveEPG poll with visibility-gated scheduled work.
func (a *app) tickPlayerLiveEPGAt(now time.Time) time.Duration {
	if !a.player.sessionActive || !a.player.playing ||
		!a.settings.enableEPG || a.epgMgr == nil || a.player.channel == nil ||
		!a.hasDispatcher() || a.player.channel[model.KeySkipGlobalHeaders] == "1" {
		return 5 * time.Second
	}
	ex := a.playerExtra()
	next := nextPlayerEPGRefresh(ex.lastLiveEPGRequest, a.settings.refreshInterval)
	if next.After(now) {
		return next.Sub(now)
	}
	if a.player.epgLoading {
		return time.Second
	}
	a.loadPlayerEPGLookupAsync(time.Time{}, true)
	return nextPlayerEPGRefresh(ex.lastLiveEPGRequest, a.settings.refreshInterval).Sub(now)
}

// buildChrome builds the player's overlay chrome for one structural state. The
// chrome subtree remounts when playerChromeKey changes; transport ticks only
// update the bindings inside it.
func (m *playerMount) buildChrome(k playerChromeKey) {
	a, ex := m.a, m.a.playerExtra()
	tr := m.tr
	now := m.frameNow
	paintControls := m.paintControls
	hudShown := false
	hudShownW := float32(0)
	_ = hudShown
	ch := a.player.channel
	chName := tr("未选择频道")
	if ch != nil {
		chName = ch.Name()
	}
	routes := a.currentPlayerRoutes()
	playURL := a.activePlayerURL()
	if a.player.lookback != nil {
		playURL = a.player.lookback.CatchupURL
	}
	_ = playURL
	bar := m.w.titleBar.Peek()
	barH := playerBarHeight(bar, a.player.fullScreen)
	vp := a.player.video
	attached := a.activePlayerAttached()
	// One-time snapshot of the attached picture as this chrome is built; the
	// frame clock follows it afterwards (ui.Untrack keeps the body from
	// following these player signals by accident).
	pos := ui.Untrack(func() time.Duration { return a.currentPlayerPositionAt(now) })
	effDur := ui.Untrack(a.effectivePlayerDuration)
	hasPicture := k.hasPicture
	focusPlayer := func() {
		m.focusRoot()
	}
	miniChrome := func() bool { return a.player.miniMode && !a.player.fullScreen }

	// Shared centered cinema buffering indicator (used during initial
	// connection, first-frame decode, and mid-playback rebuffering so there
	// is only one calm centered indicator and zero layout jump):
	// exact-centered spinner + concise caption + live network speed.
	renderCenteredBuffering := func(progressPct float64, overVideo bool) {
		var loadSpeedBps float64
		if !a.player.isLocalFile {
			loadSpeedBps = a.currentPlayerDisplaySpeedBps(m.frameNow)
		}
		bufLabel := playerBufferingStatusLabel(tr("正在缓冲"), progressPct)
		loader := ui.Column().Key("pw-entry-loader").Style(s.Align(s.Center), s.Justify(s.Center), s.Gap(6))
		statusColor := playerBufferingStatusColor
		speedColor := playerBufferingSpeedColor
		if overVideo {
			loader.Style(s.Padding(14, 20)).Style(s.Radius(14)).Style(s.Background(playerBufferingScrimBg)).Style(s.BorderWidth(1), s.BorderColor(playerBufferingScrimBorder))
		}
		loader.Children(func() {
			ui.Box().Style(s.Width(24), s.Height(24)).Style(s.Align(s.Center), s.Justify(s.Center)).Children(func() {
				feedback.Spin(feedback.SpinProps{Size: theme.Middle}, nil).Style(s.AlignSelf(s.Center)).Style(s.TextColor(s.RGBA(255, 255, 255, 0.92)))
			})
			ui.Text(bufLabel).Style(s.FontSize(12), s.FontWeight(500), s.TextColor(statusColor), s.TextAlign(s.Center), s.SingleLine(true))
			if !a.player.isLocalFile {
				spdText := "0 KB/s"
				if loadSpeedBps > 0 {
					spdText = ex.networkSpeedReadout(loadSpeedBps)
				}
				ui.Text(spdText).Style(s.FontSize(11), s.Font("monospace"), s.TextColor(speedColor), s.TextAlign(s.Center), s.SingleLine(true))
			}
		})
	}
	if !hasPicture {
		ui.Column().Key("pw-empty-state").Style(s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Gap(14),
			s.Padding(func() s.Edges {
				return s.Pad(playerBarHeight(m.w.titleBar.Get(), a.player.fullScreen)+16, 28, 88, 28)
			})).
			Children(func() {
				switch {
				case a.player.loading:
					renderCenteredBuffering(0, false)
				case a.player.loadErr != "":
					// APTV Ch. 7.8: minimalist cinema error state — headline,
					// one muted reason line and a single reconnect pill. The
					// channel name already lives in the top bar, and the heavier
					// engine / external-player escapes stay reachable from the
					// canvas and gear menus instead of a button wall.
					ui.Text(tr("抱歉，该频道无法播放")).Style(s.FontSize(15), s.FontWeight(500), s.TextColor(s.RGBA(255, 255, 255, 0.94)), s.SingleLine(true))
					ui.Text(formatPlayerErrorSummary(a.player.loadErr, tr)).Style(s.FontSize(12), s.TextColor(s.RGBA(255, 255, 255, 0.48)), s.MaxWidth(360), s.MaxLines(2), s.TextAlign(s.Center))
					playerCinemaActionPill(tr("重新连接"), true, func() {
						a.reconnectPlayerPlayback()
					})
				default:
					ui.Box().Style(s.Width(64), s.Height(64), s.Radius(32), s.Align(s.Center), s.Justify(s.Center), s.Background(s.RGBA(255, 255, 255, 0.10)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.18))).Children(func() {
						ic := lucide.Play()
						if a.player.playing {
							ic = lucide.Pause()
						}
						ui.Icon(ic).Style(s.FontSize(24), s.TextColor(s.Hex("#FFFFFF")))
					})
					ui.Text(chName).Style(s.FontSize(18), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
					if a.player.statusHint != "" && a.player.statusHint != tr("播放就绪") {
						ui.Text(stripStreamURLTokens(tr(a.player.statusHint))).Style(s.FontSize(12), s.TextColor(s.RGBA(255, 255, 255, 0.72)))
					}
				}
			})
	}

	// Subtle non-interactive top scrim so white title text and coral icons stay
	// legible over bright/cyan/red video frames and bright fullscreen content.
	if paintControls || a.player.loadErr != "" || a.player.drawerOpen {
		ui.Box().Key("pw-top-scrim").Style(s.Position(s.Absolute), s.Top(0), s.Left(0), s.Right(0), s.Height(barH+34), s.Opacity(func() float32 { return m.ui.fade.Get() })).PassThrough(true).
			Draw(func(pt *ui.Painter, r ui.Rect) {
				pt.FillGradient(r, ui.LinearGradient{
					Angle: 180,
					From:  s.RGBA(0, 0, 0, 0.70),
					To:    s.RGBA(0, 0, 0, 0),
				}, 0)
			})
	}

	// The buffering / dual-ready indicator paints after the scrim so it stays
	// crisp instead of being dimmed by the gradient behind it.
	// Initial connection, first-frame decode, and mid-playback rebuffering all
	// use the single centered indicator so there is no top-left duplicate.
	bufferingAtTop := false
	if hasPicture {
		if rem, holding := a.fusionSyncRemaining(); holding && a.player.fusionAudioVideo != nil {
			bufferingAtTop = true
			// APTV Ch. 7.4 dual-ready loader: keeps the picture honest about
			// why playback has not visibly started on either path yet.
			ui.Box().Style(s.Position(s.Absolute), s.Top(barH+8), s.Left(14), s.Radius(14), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 14}).Children(func() {
				ui.Row().Style(s.Padding(6, 12), s.Radius(14), s.Background(s.RGBA(18, 22, 28, 0.76)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.14)), s.Align(s.Center), s.Gap(8)).Children(func() {
					feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.AlignSelf(s.Center))
					secs := int(math.Ceil(rem.Seconds()))
					ui.Textf(tr("正在同步音画，还剩 %d 秒"), max(0, secs)).Style(s.FontSize(12), s.TextColor(s.Hex("#FFFFFF")))
				})
			})
		} else if ui.Untrack(a.shouldShowPlayerBufferingOverlay) {
			progressPct := 0.0
			if ui.Untrack(a.activePlayerBuffering) {
				progressPct = a.player.nativeSnap.BufferingProgress
			}
			ui.Column().Style(s.Position(s.Absolute), s.Top(0), s.Left(0), s.Right(0), s.Bottom(0), s.Align(s.Center), s.Justify(s.Center), s.Padding(barH+16, 28, 88, 28)).PassThrough(true).Children(func() {
				renderCenteredBuffering(progressPct, true)
			})
		}
	}

	// Top-right smoked-glass Channel Info HUD card.
	// Isolated in its own DynamicOn(hudKey) so resolution, latency, or EPG
	// updates repaint the HUD without remounting sliders or drawer inputs.
	ui.DynamicOn(func() playerHUDKey { return m.ui.hudKey.Get() }, func(hk playerHUDKey) {
		if !hk.show {
			return
		}
		curProg, nextProg := a.currentAndNextLiveEPG()
		winW := m.w.size.Peek().Width
		hudW := float32(368)
		if winW > 0 && winW <= 760 {
			hudW = min(368, max(264, winW*0.48))
		}
		var fps float64
		var vw, vh int
		if attached {
			px := ui.Untrack(func() [2]int { w, h := a.activePlayerSize(); return [2]int{w, h} })
			vw, vh = px[0], px[1]
		}
		if (vw <= 0 || vh <= 0) && a.player.metrics != nil {
			vw, vh = a.player.metrics.Width, a.player.metrics.Height
		}
		if a.player.metrics != nil {
			fps = a.player.metrics.FPS
		}
		resolution := formatHUDResolution(vw, vh, fps)
		audioLayoutStr := formatAPTVAudioLayout(a.player.metrics, tr)
		var bitrateVal int64
		if a.player.metrics != nil {
			bitrateVal = a.player.metrics.VideoBitrate
		}
		if a.hasNativePlayer() && ex.displayBitrateBps > 0 {
			// The engine reports a live estimate; the tracker smooths it over
			// the probe seed so the HUD does not jitter at poll rate.
			bitrateVal = ex.displayBitrateBps
		}
		dynamicRange := ""
		if a.player.metrics != nil {
			dynamicRange = player.FormatDynamicRangeBadge(player.DynamicRangeKind(a.player.metrics.DynamicRange))
		}
		hasMeta := resolution != "" || audioLayoutStr != "" || a.player.connectLatencyMs > 0 ||
			dynamicRange != ""
		hasHUDContent := hasMeta || len(routes) > 1 || curProg != nil || nextProg != nil || attached

		if hasHUDContent {
			hudOuter := ui.Box().Key("pw-info-hud").Style(s.Position(s.Absolute), s.Top(barH+14), s.Right(14), s.Width(hudW), s.Radius(16), s.Overflow(s.Clip), s.Opacity(func() float32 { return m.ui.fade.Get() })).Material(glass.Blur{Radius: 24})
			shieldPlayerChrome(hudOuter)
			hudOuter.OnHover(func(in bool) { m.hudHovered = in })
			hudOuter.Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(14, 16), s.Radius(16), s.Gap(10), s.Background(aptvCinemaGlassFill), s.BorderWidth(1), s.BorderColor(aptvCinemaGlassBorder)).Children(func() {
					compactHUD := hudW < 330

					// Zone 1: Channel identity + stream specs + live telemetry grouped tightly.
					ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
						// Row 1: crisp channel name + APTV-style adaptive logo (remote tvg-logo first,
						// then real on-disk station PNG; omitted cleanly when no real logo exists).
						cfgForLogo := a.findConfigByID(a.player.configID)
						logoCh := a.activeRouteChannel()
						if logoCh == nil {
							logoCh = a.player.channel
						}
						isChannelHUD := !a.player.isLocalFile && (a.player.configID != "" || (logoCh != nil && strings.TrimSpace(logoCh.TvgLogo()) != ""))
						row1MinH := float32(24)
						titleSize := float32(15)
						if isChannelHUD {
							row1MinH = 28
							titleSize = 15.5
						}
						ui.Row().Style(s.Width(s.Fill), s.MinHeight(row1MinH), s.Align(s.Center), s.Gap(12)).Children(func() {
							ui.Text(chName).Style(s.FontSize(titleSize), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
							if logoBmp := a.resolveChannelLogoBitmap(cfgForLogo, logoCh, chName, false); logoBmp != nil {
								bw, bh := logoBmp.Size()
								lw, lh, rad := playerHUDLogoMetrics(bw, bh, isChannelHUD)
								logoBox := ui.Row().Key("pw-hud-logo").Style(s.Width(lw), s.Height(lh)).Style(s.NoShrink(true), s.Align(s.Center), s.Justify(s.End))
								if rad > 0 {
									logoBox.Style(s.Radius(rad)).Style(s.Overflow(s.Clip))
								}
								logoBox.Children(func() {
									ui.Image(logoBmp).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
								})
							}
						})

						// Row 2: Resolution · FPS · Audio · SDR/HDR + color-coded latency pill.
						if resolution != "" || audioLayoutStr != "" || dynamicRange != "" || a.player.connectLatencyMs > 0 {
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
								ui.Row().Style(s.Grow(1), s.Shrink(1), s.MinWidth(0), s.Overflow(s.Clip), s.Align(s.Center), s.Gap(7)).Children(func() {
									if resolution != "" {
										ui.Text(func() string {
											spec := m.ui.hudResolution.Get()
											if spec == "" {
												spec = resolution
											}
											return i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), spec)
										}).Style(s.FontSize(12), s.FontWeight(500), s.TextColor(s.RGBA(255, 255, 255, 0.88)), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
									}
									if audioLayoutStr != "" {
										ui.Text(audioLayoutStr).Style(s.FontSize(11.5), s.TextColor(s.RGBA(255, 255, 255, 0.62)), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
									}
									if dynamicRange != "" {
										hdrInk := s.RGBA(255, 255, 255, 0.66)
										hdrBg := s.RGBA(255, 255, 255, 0.09)
										if !strings.EqualFold(dynamicRange, "SDR") {
											hdrInk = s.Hex("#FFC24B")
											hdrBg = s.RGBA(255, 184, 0, 0.16)
										}
										ui.Box().Style(s.Padding(2, 6), s.Radius(4), s.NoShrink(true), s.Background(hdrBg)).Children(func() {
											ui.Text(dynamicRange).Style(s.FontSize(10), s.FontWeight(600), s.TextColor(hdrInk), s.SingleLine(true))
										})
									}
								})
								if a.player.connectLatencyMs > 0 {
									ink := s.Hex("#4ADE80")
									switch {
									case a.player.connectLatencyMs > 900:
										ink = s.Hex("#F87171")
									case a.player.connectLatencyMs >= 300:
										ink = s.Hex("#FBBF24")
									}
									ui.Box().Style(s.Padding(2, 6), s.Radius(4), s.NoShrink(true), s.Background(ink.Alpha(0.16))).Children(func() {
										ui.Text(i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), fmt.Sprintf("%d ms", a.player.connectLatencyMs))).Style(s.FontSize(10.5), s.Font("monospace"), s.TextColor(ink), s.SingleLine(true))
									})
								}
							})
						}

						// Row 3: Live bitrate · download speed + clickable route switcher.
						ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
							ui.Row().Style(s.Grow(1), s.Shrink(1), s.MinWidth(0), s.Overflow(s.Clip), s.Align(s.Center), s.Gap(5)).Children(func() {
								if bitrateVal > 0 {
									if !compactHUD {
										ui.Text(tr("码率")).Style(s.FontSize(11), s.TextColor(s.RGBA(255, 255, 255, 0.54)), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
									}
									ui.Text(func() string { return m.ui.hudBitrate.Get() }).Style(s.FontSize(11), s.Font("monospace"), s.TextColor(s.RGBA(255, 255, 255, 0.82)), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
									if !a.player.isLocalFile {
										ui.Text("·").Style(s.FontSize(11), s.TextColor(s.RGBA(255, 255, 255, 0.45)), s.NoShrink(true), s.SingleLine(true))
									}
								}
								if !a.player.isLocalFile {
									if !compactHUD {
										ui.Text(tr("下载")).Style(s.FontSize(11), s.TextColor(s.RGBA(255, 255, 255, 0.54)), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
									}
									ui.Text(func() string { return m.ui.hudSpeed.Get() }).Style(s.FontSize(11), s.Font("monospace"), s.TextColor(s.RGBA(255, 255, 255, 0.82)), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
								}
							})

							ui.Row().Style(s.Align(s.Center), s.Gap(6), s.NoShrink(true)).Children(func() {
								routeStr := fmt.Sprintf("%d/%d %s", a.player.activeRoute+1, max(1, len(routes)), tr("线路"))
								if len(routes) > 1 {
									routeBtn := ui.ButtonBase().Key("pw-hud-routes").Style(s.Direction(s.Horizontal), s.Align(s.Center), s.Gap(1), s.Padding(1, 4), s.Radius(5), s.Cursor(s.CursorPointer)).Label(routeStr)
									routeBtn.Style(s.Hover(s.Background(s.RGBA(255, 255, 255, 0.14))))
									routeBtn.Children(func() {
										ui.Text(routeStr).Style(s.FontSize(10.5), s.TextColor(s.RGBA(255, 255, 255, 0.82)), s.SingleLine(true))
										ui.Icon(lobeDisclosureChevron()).Style(s.FontSize(11), s.TextColor(s.RGBA(255, 255, 255, 0.65)))
									})
									routeBtn.OnClick(func() {
										focusPlayer()
										a.notePlayerInteraction()
										a.player.drawerTab = 2
										a.player.drawerOpen = true
										m.afterChromeMutation()
									})
								} else {
									ui.Text(routeStr).Style(s.FontSize(10.5), s.TextColor(s.RGBA(255, 255, 255, 0.56)), s.NoShrink(true), s.SingleLine(true))
								}
							})
						})
					})

					// Zone 2: Minimal clickable Now Playing / Up Next EPG inset card.
					curTitle, _, _, curOK := liveCapsuleEPGProgressLocalized(curProg, m.frameNow, tr)
					nextTitle := ""
					if nextProg != nil {
						nextTitle = strings.TrimSpace(nextProg.Title)
					}
					if curOK || nextTitle != "" {
						epgCard := ui.ButtonBase().Key("pw-hud-epg").Style(s.Direction(s.Vertical), s.Width(s.Fill), s.Align(s.Stretch), s.Padding(9, 12), s.Radius(11), s.Gap(7), s.Cursor(s.CursorPointer)).Label(tr("查看节目单"))
						epgCard.Style(s.Background(s.RGBA(255, 255, 255, 0.055)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.075)),
							s.Hover(s.Background(s.RGBA(255, 255, 255, 0.095)), s.BorderColor(s.RGBA(255, 255, 255, 0.14))),
							s.Pressed(s.Background(s.RGBA(255, 255, 255, 0.095)), s.BorderColor(s.RGBA(255, 255, 255, 0.14))))
						epgCard.Children(func() {
							if curOK {
								ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
									ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(7)).Children(func() {
										ui.Box().Style(s.Width(6), s.Height(6)).Style(s.Radius(3), s.NoShrink(true), s.Background(aptvCoral))
										ui.Text(tr("正在播放")).Style(s.FontSize(11), s.FontWeight(500), s.TextColor(s.RGBA(255, 255, 255, 0.58)), s.NoShrink(true), s.SingleLine(true))
										ui.Text(curTitle).Style(s.FontSize(12.5), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
										if nextTitle == "" {
											ui.Icon(lobeDisclosureChevron()).Style(s.FontSize(11), s.TextColor(s.RGBA(255, 255, 255, 0.36)), s.NoShrink(true))
										}
									})
									if curProg != nil && !curProg.Start.IsZero() && !curProg.Stop.IsZero() && curProg.Stop.After(curProg.Start) {
										meter := ui.Box().Key("pw-hud-epg-meter").Style(s.Width(s.Fill), s.Height(2))
										meter.Draw(func(pt *ui.Painter, r ui.Rect) {
											rad := r.H / 2
											pt.Fill(r, s.RGBA(255, 255, 255, 0.14), rad)
											_, progress, _, _ := liveCapsuleEPGProgressLocalized(curProg, m.ui.guideNow.Peek(), tr)
											frac := float32(polishClamp01(progress))
											if frac > 0 {
												w := min(r.W, max(r.H, r.W*frac))
												pt.Fill(ui.Rect{X: r.X, Y: r.Y, W: w, H: r.H}, aptvCoral, rad)
											}
										})
										ui.Effect(func() {
											m.ui.guideNow.Get()
											meter.Repaint()
										})
									}
								})
							}
							if nextTitle != "" {
								ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(7)).Children(func() {
									ui.Box().Style(s.Width(6), s.Height(6)).Style(s.NoShrink(true))
									ui.Text(tr("即将播放")).Style(s.FontSize(11), s.FontWeight(500), s.TextColor(s.RGBA(255, 255, 255, 0.46)), s.NoShrink(true), s.SingleLine(true))
									ui.Text(nextTitle).Style(s.FontSize(11.5), s.FontWeight(500), s.TextColor(s.RGBA(255, 255, 255, 0.78)), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
									ui.Icon(lobeDisclosureChevron()).Style(s.FontSize(11), s.TextColor(s.RGBA(255, 255, 255, 0.36)), s.NoShrink(true))
								})
							}
						})
						epgCard.OnClick(func() {
							focusPlayer()
							a.notePlayerInteraction()
							if a.hasPlayerCompanionWindows() {
								a.openPlayerEPGWindow()
							} else {
								a.player.drawerTab = 1
								a.player.drawerOpen = true
								m.afterChromeMutation()
							}
						})
					}
				})
			})
		}
	})

	// Subtitle overlay (sits cleanly above the bottom Liquid Glass 3-pill dock).
	m.buildSubtitleOverlay()
	// Transient wheel-volume / speed / delay pill (Phase 3 gesture OSD).
	m.buildGestureOSD(barH+8, hudShownW, bufferingAtTop)

	// Floating horizontal Volume Capsule Popover above bottom-right pill (APTV 26-player-controls.png).
	// The transparent hover bridge starts exactly at the dock's top edge, and
	// the capsule is built after the dock (see below) so the pointer path from
	// the Mute button keeps it alive without overlapping the dock icons.
	// Floating 3-Pill Smoked Liquid Glass Bottom Dock:
	// [Play/Pause circle]  [Seek / Live capsule]  [Volume · Subtitle · Enhance · Settings capsule]
	// On wide windows without a VOD seekbar, constrain the dock span so the
	// live capsule floats harmoniously instead of stretching a 650px empty bar.
	dockWinW := m.w.size.Peek().Width
	rightPillIcons := 2
	if !a.player.miniMode {
		rightPillIcons += 2 // subtitle + screenshot
		if a.settings.videoEnhanceEnabled {
			rightPillIcons++
		}
	}
	rightPillW := float32(rightPillIcons*playerDockIconSize + (rightPillIcons-1)*playerRightPillGap + 2*playerRightPillPad)
	m.dockSideInset = m.dockInsetAt(dockWinW)
	// The hover bridge from the Mute button into the volume capsule spans the
	// right pill's width; the capsule is at least 156 wide, so the seam must be
	// too or a pointer travelling straight up leaves the bridge region.
	m.rightPillW = max(rightPillW, 156)
	dockInset := func() float32 {
		// A live binding, so resizing the window re-centres the dock without
		// remounting the chrome.
		return m.dockInsetAt(m.w.size.Get().Width)
	}
	if paintControls {
		// Subtle non-interactive bottom cinema scrim keeps smoked glass pills
		// effortlessly readable over white subtitles or bright video edges.
		ui.Box().Key("pw-bottom-scrim").Style(s.Position(s.Absolute), s.Bottom(0), s.Left(0), s.Right(0), s.Height(92), s.Opacity(func() float32 { return m.ui.fade.Get() })).PassThrough(true).
			Draw(func(pt *ui.Painter, r ui.Rect) {
				pt.FillGradient(r, ui.LinearGradient{
					Angle: 180,
					From:  s.RGBA(0, 0, 0, 0),
					To:    s.RGBA(0, 0, 0, 0.50),
				}, 0)
			})
		// The dock is a physical transport strip: play, seek and volume keep
		// their left-to-right order under an RTL locale.
		dockEl := ui.Row().Key("pw-overlay-dock").Style(s.Position(s.Absolute), s.Bottom(16), s.Left(dockInset), s.Right(dockInset), s.Align(s.Center), s.Gap(8), s.Opacity(func() float32 { return m.ui.fade.Get() })).Style(s.Direction(s.Horizontal)).Direction(ui.LeftToRight)
		shieldPlayerChrome(dockEl)
		dockEl.OnHover(func(in bool) { m.dockHovered = in })
		dockEl.Children(func() {
			// Pill 1: Circular transport button (38x38) whose icon and action
			// follow the session state (play/pause, reconnect, replay, busy).
			transport := ui.Untrack(func() playerTransportStateInfo { return a.playerTransportState(tr) })
			playPill := ui.ButtonBase().Key("pw-play").Style(s.Width(38), s.Height(38)).Style(s.Radius(19), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center), s.Cursor(s.CursorPointer), s.BorderWidth(1), s.BorderColor(aptvCinemaGlassBorder)).KeepFocus().
				Label(transport.label).Tooltip(transport.label).
				Material(glass.Glass{Style: glass.Clear, Tint: aptvGlassTint, Interactive: true})

			playPill.Children(func() {
				ui.Icon(transport.icon).Style(s.FontSize(17), s.TextColor(s.Hex("#FFFFFF")))
			})
			playPill.OnHover(func(in bool) {
				if !in {
					return
				}
				m.dockHovered = true
				if a.player.volumePopoverOpen {
					a.player.volumePopoverOpen = false
					m.afterChromeMutation()
				}
			})
			playPill.OnClick(func() {
				focusPlayer()
				a.notePlayerInteraction()
				a.performPlayerTransportAction(transport.action)
			})

			// Pill 2: Center Smoked Liquid Glass Seek / Live capsule (Grow 1, 38px height).
			ui.Row().Key("pw-center-pill").Style(s.Grow(1), s.MinWidth(0), s.Height(38), s.Radius(19), s.Padding(0, 14), s.Align(s.Center), s.Gap(8), s.BorderWidth(1), s.BorderColor(aptvCinemaGlassBorder)).Style(s.Direction(s.Horizontal)).
				Material(glass.Glass{Style: glass.Clear, Tint: aptvGlassTint}).
				Children(func() {
					renderDockChannelStep := func() {
						if len(a.player.playlist) <= 1 || a.player.miniMode {
							return
						}
						ui.Row().Style(s.Align(s.Center), s.Gap(2), s.NoShrink(true)).Children(func() {
							prevBtn := m.glassIcon("", lucide.SkipBack(), tr("上一频道"), nil, tr("上一频道"), nil)
							prevBtn.OnHover(func(in bool) {
								if !in {
									return
								}
								m.dockHovered = true
								if a.player.volumePopoverOpen {
									a.player.volumePopoverOpen = false
									m.afterChromeMutation()
								}
							})
							prevBtn.OnClick(func() {
								focusPlayer()
								a.notePlayerInteraction()
								a.switchPlayerChannel(-1, false)
							})
							nextBtn := m.glassIcon("", lucide.SkipForward(), tr("下一频道"), nil, tr("下一频道"), nil)
							nextBtn.OnHover(func(in bool) {
								if !in {
									return
								}
								m.dockHovered = true
								if a.player.volumePopoverOpen {
									a.player.volumePopoverOpen = false
									m.afterChromeMutation()
								}
							})
							nextBtn.OnClick(func() {
								focusPlayer()
								a.notePlayerInteraction()
								a.switchPlayerChannel(1, false)
							})
						})
					}
					if effDur > 0 {
						if len(a.player.playlist) > 1 && !a.player.miniMode {
							renderDockChannelStep()
							ui.Box().Style(s.Width(1), s.Height(14)).Style(s.NoShrink(true), s.Background(s.RGBA(255, 255, 255, 0.14)))
						}
						ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
							canSeek := !ex.fusionCalOpen && !ex.subAdjustMode
							sl, seekPressed := m.glassSlider(m.p.seekPos, 0, 1, tr("播放进度"), "", m.ui.seekMarks)
							sl.KeepFocus()
							if !canSeek {
								sl.Disabled(true)
							}
							hoverLabel := ui.NewSignal("")
							hoverX := ui.NewSignal[float32](0)
							sl.OnPointerMove(func(x, y float32) {
								// The innermost element following the pointer takes
								// its moves: root's own handler never sees a move
								// over this slider. Mirror the window point here so
								// the frame clock's hover checks (the volume bridge
								// seam) never keep reading stale coordinates.
								m.pointerX, m.pointerY = sl.LocalToWindow(x, y)
								m.pointerMoved = true
								m.pointerInside = true
								m.volSeamHovered = false
								b := sl.Bounds()
								if b.W <= 8 {
									hoverLabel.Set("")
									return
								}
								if _, label, _, ok := seekHoverTimestamp(x, 4, b.W-8, effDur); ok {
									hoverLabel.Set(label)
									hoverX.Set(x)
									return
								}
								hoverLabel.Set("")
							})
							sl.OnHover(func(in bool) {
								if !in {
									hoverLabel.Set("")
								}
							})
							ui.Show(func() bool { return hoverLabel.Get() != "" }, func() {
								tooltip := ui.Box().Key("pw-seek-hover-tip").Style(s.Position(s.Absolute), s.Left(func() float32 { return hoverX.Get() }), s.TranslatePercent(-50, 0)).Style(s.Translate(0, -32)).PassThrough(true)
								tooltip.Children(func() {
									ui.Box().Style(s.Radius(8), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 10}).Children(func() {
										ui.Row().Style(s.Padding(3, 8), s.Radius(8), s.Background(s.RGBA(18, 22, 28, 0.86)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.16))).Children(func() {
											ui.Text(func() string { return hoverLabel.Get() }).Style(s.FontSize(11), s.FontWeight(600), s.Font("monospace"), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
										})
									})
								})
							})
							ui.Watch(func() bool { return seekPressed.Get() }, func(down, was bool) {
								ex.seekDragging = down
								m.seekDragging = down
								m.ui.seekDragging.Set(down)
								if !was && down {
									if a.player.volumePopoverOpen {
										a.player.volumePopoverOpen = false
										m.afterChromeMutation()
									}
									return
								}
								if was && !down && canSeek && a.activePlayerAttached() {
									if dur := a.effectivePlayerDuration(); dur > 0 {
										a.seekPlayerTo(time.Duration(m.p.seekPos.Peek()*float64(dur)), dur)
									}
								}
							})
							// An unmount mid-drag (channel switch, mode change,
							// minimising) must never strand the dragging flags.
							ui.OnCleanup(func() { m.resetDragState() })
							ui.Watch(func() float64 { return m.p.seekPos.Get() }, func(cur, _ float64) {
								if !seekPressed.Peek() || !canSeek || !a.activePlayerAttached() {
									return
								}
								dur := a.effectivePlayerDuration()
								if dur <= 0 {
									return
								}
								dragPos := time.Duration(cur * float64(dur))
								if ex.seekDragAt.IsZero() || time.Since(ex.seekDragAt) >= 150*time.Millisecond {
									ex.seekDragAt = time.Now()
									a.seekPlayerTo(dragPos, dur)
								}
							})
						})
						ui.Text(func() string { return m.ui.seekReadout.Get() }).
							Style(s.FontSize(12.5), s.FontWeight(500), s.Font("monospace"), s.TextColor(s.Hex("#FFFFFF")), s.NoShrink(true), s.SingleLine(true))
					} else {
						localPlay := a.player.isLocalFile
						vodPlay := false
						if !localPlay && a.player.lookback == nil {
							if routeCh := a.activeRouteChannel(); routeCh != nil && routeCh.IsMediaVOD() {
								vodPlay = true
							}
						}
						nonLive := localPlay || vodPlay
						badgeLbl := tr("直播")
						if a.player.lookback != nil {
							badgeLbl = tr("回看")
						} else if localPlay {
							badgeLbl = tr("本地播放")
						} else if vodPlay {
							badgeLbl = tr("点播")
						}
						ui.Row().Style(s.Align(s.Center), s.Gap(6), s.NoShrink(true)).Children(func() {
							if !nonLive {
								ui.Box().Style(s.Width(7), s.Height(7)).Style(s.Radius(3.5), s.Background(aptvCoral))
							}
							ui.Text(badgeLbl).Style(s.FontSize(12.5), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
						})
						// Keep the live transport capsule rock-steady: channel prev/next buttons
						// stay anchored immediately beside ● 直播 instead of jumping left/right
						// whenever EPG data arrives; Now/Next programme progress lives in the
						// top-right channel info HUD card.
						renderDockChannelStep()
						if !nonLive {
							// Whisper-thin live progress rail bridges the transport icons
							// and LIVE tag so the center pill never reads as an empty slab.
							ui.Box().Style(s.Grow(1), s.MinWidth(16), s.Height(2), s.Radius(1), s.Background(s.RGBA(255, 255, 255, 0.16))).
								Draw(func(pt *ui.Painter, r ui.Rect) {
									pt.Fill(r, s.RGBA(255, 255, 255, 0.14), 1)
									tipW := min(r.W, float32(28))
									if tipW > 2 {
										pt.FillGradient(ui.Rect{X: r.X + r.W - tipW, Y: r.Y, W: tipW, H: r.H}, ui.LinearGradient{
											Angle: 90,
											From:  s.RGBA(255, 45, 85, 0.0),
											To:    s.RGBA(255, 45, 85, 0.85),
										}, 1)
									}
								})
						} else {
							ui.Spacer()
						}
						if !nonLive {
							ui.Box().Style(s.Padding(2, 7), s.Radius(999), s.NoShrink(true), s.Background(s.RGBA(255, 255, 255, 0.09)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.10))).Children(func() {
								ui.Text("LIVE").Style(s.FontSize(10), s.FontWeight(600), s.Font("monospace"), s.TextColor(s.RGBA(255, 255, 255, 0.86)), s.SingleLine(true))
							})
						}
					}
				})

			// Pill 3: Right Action Smoked Liquid Glass capsule (Volume · Subtitle · Enhance · Gear).
			ui.Toolbar(func() {
				ui.Row().Key("pw-right-pill").Style(s.Width(rightPillW), s.Height(38), s.Radius(19), s.Padding(0, playerRightPillPad), s.Align(s.Center), s.Gap(playerRightPillGap), s.NoShrink(true), s.BorderWidth(1), s.BorderColor(aptvCinemaGlassBorder)).Style(s.Direction(s.Horizontal)).KeepFocus().
					Material(glass.Glass{Style: glass.Clear, Tint: aptvGlassTint}).
					Children(func() {
						volBtn := m.glassIconSVG("", func() *ui.SVG {
							switch m.ui.volumeBucket.Get() {
							case 0:
								return lucide.VolumeX()
							case 1:
								return lucide.Volume1()
							default:
								return lucide.Volume2()
							}
						}, tr("静音"), func() string { return tr("音量") }, tr("音量"), func() bool { return m.ui.muted.Get() })
						volBtn.OnHover(func(in bool) {
							m.volBtnHovered = in
							if in {
								m.dockHovered = true
							}
						})
						volBtn.OnClick(func() {
							focusPlayer()
							a.notePlayerInteraction()
							a.player.muted = !a.player.muted
							ex.videoAdjustOpen = false
							if !a.player.miniMode {
								a.player.volumePopoverOpen = true
							}
							m.syncReadoutSignals()
							a.reportDLNAReceivedAudio(false, true)
							a.applyPlayerAudio(false, true)
						})

						if !a.player.miniMode {
							// Subtitle icon menu button (shows crisp CC glyph, preserves both accessible labels).
							subLbl := a.playerSubtitleLabel()
							subBtn := m.glassIcon("", lucide.Captions(), tr("字幕设置"), func() string { return subLbl }, subLbl, func() bool { return a.player.subtitleMode >= 2 })
							subBtn.OnHover(func(in bool) {
								if !in {
									return
								}
								m.dockHovered = true
								if a.player.volumePopoverOpen {
									a.player.volumePopoverOpen = false
									m.afterChromeMutation()
								}
							})
							subBtn.PopoverMenuButton(func(menu *ui.Menu) {
								m.beginMenu()
								sidecarSelected := a.hasImportedSubtitleCues() && (a.player.subtitleMode == 1 || a.player.subtitleMode == 3)
								embeddedSelected := a.player.subtitleMode == 1 && !sidecarSelected
								menu.Item(tr("关闭字幕")).Checked(a.player.subtitleMode == 0).OnClick(func() {
									if a.player.subtitleMode != 0 {
										a.clearPlayerSubtitleOffset()
									}
									a.player.subtitleMode = 0
									applyLiveSubtitleTrack(a.activeNativeSurface(), subtitleTrackOffID)
									a.stopPlayerSubtitles()

								})
								if a.player.metrics != nil && len(a.player.metrics.SubtitleTracks) > 0 {
									lang := i18n.ResolveLanguage(a.settings.language)
									labels := subtitleTrackMenuLabels(lang, a.player.metrics.SubtitleTracks, tr("内嵌字幕"))
									for i, label := range labels {
										selected := embeddedSelected && a.player.subTrackIdx == i
										menu.Item(label).Checked(selected).OnClick(func() {
											if !selected {
												a.clearPlayerSubtitleOffset()
											}
											a.player.subtitleMode = 1
											a.player.subTrackIdx = i
											a.stopPlayerSubtitles()
											// extractEmbeddedSubtitlesAsync picks exactly one
											// renderer: the native engine's own track, or (for
											// translation / non-native paths) the Go overlay.
											target, ua, hdrs, pURL, _ := a.currentSubtitleStreamTarget(playURL, false)
											a.extractEmbeddedSubtitlesAsync(target, ua, hdrs, pURL, i, a.player.loadReqID, a.player.subGen)

										})
									}
								} else {
									menu.Item(tr("自动内嵌字幕")).Checked(embeddedSelected).OnClick(func() {
										if !embeddedSelected {
											a.clearPlayerSubtitleOffset()
										}
										a.player.subtitleMode = 1
										a.stopPlayerSubtitles()

									})
								}
								if sidecarSelected {
									menu.Item(tr("外挂字幕")).Checked(true).Disabled(true)
								}
								menu.Separator()
								menu.Item(tr("内嵌显示")).Checked(!a.settings.subFloating).OnClick(func() {
									a.settings.subFloating = false
									_ = a.persistUIState()
									a.publishUI(changeSettings | changePlayerChrome)

								})
								menu.Item(tr("浮动显示")).Checked(a.settings.subFloating).OnClick(func() {
									a.settings.subFloating = true
									_ = a.persistUIState()
									a.publishUI(changeSettings | changePlayerChrome)

								})
								menu.Separator()
								menu.Item(tr("字幕位置微调")).Checked(ex.subAdjustMode).OnClick(func() {
									a.beginSubtitlePositionAdjust()

								})
								menu.Item(tr("重置位置")).OnClick(func() {
									a.resetFloatingSubtitlePosition()

								})
								a.buildPlayerSubtitleOffsetSubmenu(menu, m.frameNow)
								menu.Separator()
								menu.Item(tr("加载本地字幕 (.srt/.vtt/.ass)...")).OnClick(func() {
									a.importSidecarSubtitleAsync()

								})
								menu.Item(tr("AI 实时字幕")).Checked(a.player.subtitleMode == 2).OnClick(func() {
									if a.player.subtitleMode != 2 {
										a.clearPlayerSubtitleOffset()
									}
									if a.hasImportedSubtitleCues() {
										a.stopPlayerSubtitles()
									}
									a.player.subtitleMode = 2
									applyLiveSubtitleTrack(a.activeNativeSurface(), subtitleTrackOffID)
									a.startCurrentLiveSubtitleSession(pos)

								})
								bilingualSelected := a.player.subtitleMode == 3 && !sidecarSelected
								menu.Item(tr("AI 双语翻译字幕")).Checked(bilingualSelected).OnClick(func() {
									if !bilingualSelected {
										a.clearPlayerSubtitleOffset()
									}
									if a.hasImportedSubtitleCues() {
										a.stopPlayerSubtitles()
									}
									a.player.subtitleMode = 3
									applyLiveSubtitleTrack(a.activeNativeSurface(), subtitleTrackOffID)
									a.startCurrentLiveSubtitleSession(pos)

								})
								// APTV Ch. 8.5 & 8.6: translation controls are reachable
								// mid-playback, without a trip through Settings.
								menu.Separator()
								translationEnabled := a.player.subtitleMode == 3 || (a.player.subtitleMode != 2 && a.settings.enableSubTranslation)
								transModeLabel := tr(a.settings.subTranslationMode)
								if !translationEnabled {
									transModeLabel = tr("关闭")
								}
								menu.Submenu(tr("翻译模式")+localeColon(a.settings.language)+transModeLabel, func(sm *ui.Menu) {
									sm.Item(tr("关闭")).Checked(!translationEnabled).OnClick(func() {
										a.setSubtitleTranslationEnabled(false, pos)

									})
									for _, mode := range []string{"双语", "仅译文"} {
										sm.Item(tr(mode)).Checked(translationEnabled && a.settings.subTranslationMode == mode).OnClick(func() {
											a.setSubtitleTranslationMode(mode, pos)

										})
									}
								})
								menu.Submenu(tr("目标语言")+localeColon(a.settings.language)+tr(a.settings.subTargetLang), func(sm *ui.Menu) {
									for _, lang := range subtitleTargetLanguageOptions {
										sm.Item(tr(lang)).Checked(a.settings.subTargetLang == lang).OnClick(func() {
											a.settings.subTargetLang = lang
											a.applySubtitleMenuChange(pos)

										})
									}
								})
								menu.Submenu(tr("翻译服务商")+localeColon(a.settings.language)+tr(a.settings.subProvider), func(sm *ui.Menu) {
									for _, prov := range subtitleProviderOptions {
										sm.Item(tr(prov)).Checked(a.settings.subProvider == prov).OnClick(func() {
											a.settings.subProvider = prov
											a.applySubtitleMenuChange(pos)

										})
									}
								})
								menu.Submenu(tr("识别模型")+localeColon(a.settings.language)+tr(a.playerASRModelLabel()), func(sm *ui.Menu) {
									sm.Item(tr("跟随设置") + " (" + tr(a.settings.asrModelName) + ")").Checked(a.channelASRModel(a.player.channel) == "").OnClick(func() {
										a.setChannelASRModel(a.player.channel, "")
										a.applySubtitleMenuChange(pos)

									})
									for _, mdlID := range subtitle.BuiltinASRModelIDs() {
										sm.Item(tr(asrDisplayNameForID(mdlID))).Checked(a.channelASRModel(a.player.channel) == mdlID).OnClick(func() {
											a.setChannelASRModel(a.player.channel, mdlID)
											a.applySubtitleMenuChange(pos)

										})
									}
								})
							}, ui.PopoverMenuButtonOptions{Open: m.ui.subMenuOpen})

							// Enhance icon menu button (APTV Sparkles ✨ glyph).
							if a.settings.videoEnhanceEnabled {
								enhOn := a.player.qualityEnhance || a.player.frameInterp
								enhLabel := tr("增强")
								if enhOn {
									enhLabel = tr("增强") + " · " + tr("开")
								}
								enhBtn := m.glassIcon("", lucide.Sparkles(), tr("画面增强"), func() string { return enhLabel }, enhLabel, func() bool { return enhOn })
								enhBtn.OnHover(func(in bool) {
									if !in {
										return
									}
									m.dockHovered = true
									if a.player.volumePopoverOpen {
										a.player.volumePopoverOpen = false
										m.afterChromeMutation()
									}
								})
								enhBtn.PopoverMenuButton(func(menu *ui.Menu) {
									m.beginMenu()
									// Probe capability up front: unsupported filters are disabled
									// directly in the menu instead of letting the user check them
									// and then rejecting them with a post-click error toast.
									baseIn := a.settingsEnhanceCapabilityInput(runtime.GOOS)
									qualProbeIn := baseIn
									qualProbeIn.Enabled = true
									qualProbe := player.EvaluateQualityEnhanceStatus(qualProbeIn)
									qualUnsupported := qualProbe == player.EnhanceStatusUnsupported || qualProbe == player.EnhanceStatusNeedsNewerOS

									fpsProbeIn := baseIn
									fpsProbeIn.Enabled = true
									fpsProbe := player.EvaluateFrameInterpStatus(fpsProbeIn)
									fpsUnsupported := fpsProbe == player.EnhanceStatusUnsupported || fpsProbe == player.EnhanceStatusNeedsNewerOS

									qualLabel := tr("画质增强 (反交错/硬件超分)")
									if qualUnsupported {
										qualLabel += " · " + tr(qualProbe.Label())
									} else if a.player.qualityEnhance && qualProbe == player.EnhanceStatusFallback {
										qualLabel += " · " + tr(qualProbe.Label())
									}
									fpsLabel := tr("帧率增强（2x 倍帧）")
									if fpsUnsupported {
										fpsLabel += " · " + tr(fpsProbe.Label())
									} else if a.player.frameInterp && fpsProbe == player.EnhanceStatusFallback {
										fpsLabel += " · " + tr(fpsProbe.Label())
									}

									qualDisabled := qualUnsupported && !a.player.qualityEnhance
									menu.Item(qualLabel).Checked(a.player.qualityEnhance).Disabled(qualDisabled).OnClick(func() {
										if !qualDisabled {
											a.player.qualityEnhance = !a.player.qualityEnhance
											if a.player.qualityEnhance && qualProbe == player.EnhanceStatusFallback {
												if notice := player.EnhanceStatusNotice(player.EnhanceFilterQuality, qualProbe); notice != "" {
													a.setInfoNotice(tr(notice))
												}
											}
											if !applyLiveVideoEffects(a.activeNativeSurface(), a.player.qualityEnhance, a.player.frameInterp) {
												a.restartPlayerPlayback()
											}

										}
									})
									fpsDisabled := fpsUnsupported && !a.player.frameInterp
									menu.Item(fpsLabel).Checked(a.player.frameInterp).Disabled(fpsDisabled).OnClick(func() {
										if !fpsDisabled {
											a.player.frameInterp = !a.player.frameInterp
											if a.player.frameInterp && fpsProbe == player.EnhanceStatusFallback {
												if notice := player.EnhanceStatusNotice(player.EnhanceFilterFrameInterp, fpsProbe); notice != "" {
													a.setInfoNotice(tr(notice))
												}
											}
											if a.player.frameInterp || !applyLiveVideoEffects(a.activeNativeSurface(), a.player.qualityEnhance, a.player.frameInterp) {
												a.restartPlayerPlayback()
											}

										}
									})
								}, ui.PopoverMenuButtonOptions{Open: m.ui.enhMenuOpen})
							}

							// Video screenshot button (APTV Camera glyph, shortcut S).
							shotTip := tr("画面截图 (S)")
							if ex.screenshotBusy {
								shotTip = tr("正在截图...")
							}
							shotDisabled := ex.screenshotBusy || !a.canCapturePlayerScreenshot()
							shotBtn := m.glassIcon("", lucide.Camera(), tr("画面截图"), nil, shotTip, func() bool { return ex.screenshotBusy }).
								Disabled(shotDisabled)
							shotBtn.OnHover(func(in bool) {
								if !in {
									return
								}
								m.dockHovered = true
								if a.player.volumePopoverOpen {
									a.player.volumePopoverOpen = false
									m.afterChromeMutation()
								}
							})
							shotBtn.OnClick(func() {
								if !shotDisabled {
									focusPlayer()
									a.notePlayerInteraction()
									a.player.volumePopoverOpen = false
									a.capturePlayerScreenshotAsync()

								}
							})
						}

						// Real APTV Settings Gear (⚙) menu consolidating Aspect, Audio, Speed, EPG, Routes, Channels, Favorite, External, PiP, HUD, Fullscreen!
						gearBtn := m.glassIcon("", lucide.Settings(), tr("播放设置"), nil, tr("播放设置"), nil)
						gearBtn.OnHover(func(in bool) {
							if !in {
								return
							}
							m.dockHovered = true
							if a.player.volumePopoverOpen {
								a.player.volumePopoverOpen = false
								m.afterChromeMutation()
							}
						})
						gearBtn.PopoverMenuButton(func(menu *ui.Menu) {
							m.beginMenu()
							aspectLabel := playerAspectLabel(a.settings.language, aspectLabels[min(max(a.player.aspectIdx, 0), len(aspectLabels)-1)])
							videoOK, noNativeTip := a.playerVideoControlsMenuState(tr)
							menu.Submenu(tr("画面显示")+localeColon(a.settings.language)+aspectLabel, func(sm *ui.Menu) {
								for i, lbl := range aspectLabels {
									sm.Item(playerAspectLabel(a.settings.language, lbl)).Checked(a.player.aspectIdx == i).OnClick(func() {
										a.player.aspectIdx = i
										// Both render paths follow the bound signal: the
										// native surface repaints in place and the relay
										// video's cover/fixed framing remounts through the
										// chrome publication.
										m.p.aspectIdx.Set(i)
										if surf := a.activeNativeSurface(); surf != nil {
											surf.SetAspectMode(i)
										}
										a.publishUI(changePlayerChrome)

									})
								}
								sm.Separator()
								transform := player.NormalizeVideoTransform(a.player.videoTransform)
								sm.Item(tr("旋转 90° (Shift+R)")).Disabled(!videoOK).Tooltip(noNativeTip).OnClick(func() {
									if videoOK {
										transform.RotateDeg = (transform.RotateDeg + 90) % 360
										a.applyPlayerVideoTransform(transform)

									}
								})
								sm.Item(tr("水平翻转 (Shift+H)")).Checked(transform.FlipH).Disabled(!videoOK).Tooltip(noNativeTip).OnClick(func() {
									if videoOK {
										transform.FlipH = !transform.FlipH
										a.applyPlayerVideoTransform(transform)

									}
								})
								sm.Item(tr("垂直翻转 (Shift+V)")).Checked(transform.FlipV).Disabled(!videoOK).Tooltip(noNativeTip).OnClick(func() {
									if videoOK {
										transform.FlipV = !transform.FlipV
										a.applyPlayerVideoTransform(transform)

									}
								})
								zoomLabel := fmt.Sprintf("%d%%", int(math.Round(transform.Zoom*100)))
								sm.Submenu(tr("画面缩放")+localeColon(a.settings.language)+zoomLabel, func(zm *ui.Menu) {
									for _, preset := range playerZoomPresets {
										zm.Item(fmt.Sprintf("%d%%", int(math.Round(preset*100)))).Checked(math.Abs(transform.Zoom-preset) < 1e-9).Disabled(!videoOK).Tooltip(noNativeTip).OnClick(func() {
											if videoOK {
												transform.Zoom = preset
												a.applyPlayerVideoTransform(transform)

											}
										})
									}
								}).Disabled(!videoOK).Tooltip(noNativeTip)
								sm.Item(tr("画面与色彩调节… (Shift+C)")).Disabled(!videoOK).Tooltip(noNativeTip).OnClick(func() {
									if videoOK {
										a.setPlayerVideoAdjustOpen(true)
										a.player.volumePopoverOpen = false

									}
								})
							})
							audioLabel := tr("默认音轨")
							if a.player.metrics != nil && a.player.audioTrackIdx >= 0 && a.player.audioTrackIdx < len(a.player.metrics.AudioTracks) {
								audioLabel = a.playerAudioTrackLabel(a.player.metrics, a.player.audioTrackIdx, tr("音轨"))
							}
							menu.Submenu(tr("音频")+localeColon(a.settings.language)+audioLabel, func(sm *ui.Menu) {
								if a.player.metrics == nil || len(a.player.metrics.AudioTracks) == 0 {
									sm.Item(tr("默认音轨")).Checked(true)
									return
								}
								for i := range a.player.metrics.AudioTracks {
									label := a.playerAudioTrackLabel(a.player.metrics, i, tr("音轨"))
									sm.Item(label).Checked(a.player.audioTrackIdx == i).OnClick(func() {
										a.selectPlayerAudioTrack(i)

									})
								}
							})
							rateLabel := rateLabels[a.player.rateIdx%len(rateLabels)]
							menu.Submenu(tr("播放速度")+localeColon(a.settings.language)+rateLabel, func(sm *ui.Menu) {
								for i, lbl := range rateLabels {
									sm.Item(lbl).ID("speed-" + strconv.Itoa(i)).Checked(a.player.rateIdx == i).OnClick(func() {
										a.applyPlayerPlaybackRate(i, m.frameNow, pos, attached, vp, tr)

									})
								}
							}).ID("playback-speed")
							// Loop mode and A-B loop sit directly below 播放速度 and are
							// only meaningful for finite media (live streams have their
							// own continuous timeline).
							if (a.isCurrentMediaFinite(effDur) && a.player.lookback == nil) || !a.isLiveUI() {
								loopMode := playerLoopMode(a.settings.loopMode)
								loopLabels := map[string]string{"off": "关闭", "single": "单曲循环", "list": "列表循环"}
								menu.Submenu(tr("循环模式")+localeColon(a.settings.language)+tr(loopLabels[loopMode])+" (L)", func(lm *ui.Menu) {
									for _, mode := range []string{"off", "single", "list"} {
										lm.Item(tr(loopLabels[mode])).Checked(loopMode == mode).OnClick(func() {
											a.settings.loopMode = mode
											a.applyPlayerLoopMode()
											_ = a.persistUIState()

										})
									}
								})
								abRange := i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), playerABLoopRange(ex.abLoopA, ex.abLoopB))
								abLabel := tr("A-B 循环")
								if abRange != "" {
									abLabel += localeColon(a.settings.language) + abRange
								}
								menu.Submenu(abLabel, func(am *ui.Menu) {
									canLoop := a.playerABLoopAvailable()
									am.Item(tr("设为起点 A ([)")).Disabled(!canLoop).OnClick(func() {
										if canLoop {
											a.setPlayerABLoopA()
										}
									})
									am.Item(tr("设为终点 B (])")).Disabled(!canLoop || ex.abLoopA < 0).OnClick(func() {
										if canLoop && ex.abLoopA >= 0 {
											a.setPlayerABLoopB()
										}
									})
									am.Item(tr("清除 A-B 循环 (\\)")).Disabled(ex.abLoopA < 0).OnClick(func() {
										if ex.abLoopA >= 0 {
											a.applyPlayerABLoop(-1, -1)

										}
									})
									if abRange != "" {
										am.Separator()
										am.Item(abRange).Disabled(true)
									}
								})
							}
							a.buildPlayerSleepTimerSubmenu(menu, now)
							menu.Separator()
							if !miniChrome() || a.hasPlayerCompanionWindows() {
								menu.Item(tr("查看节目单")).OnClick(func() {
									if a.hasPlayerCompanionWindows() {
										a.openPlayerEPGWindow()
									} else if !miniChrome() {
										a.player.drawerTab = 1
										a.player.drawerOpen = true
									}

								})
							}
							if !miniChrome() && len(routes) > 1 {
								menu.Item(fmt.Sprintf("%s (%d)", tr("备选线路"), len(routes))).OnClick(func() {
									a.player.drawerTab = 2
									a.player.drawerOpen = true

								})
							}
							if !miniChrome() && len(a.player.playlist) > 1 {
								menu.Item(tr("频道列表")).Checked(a.player.drawerOpen && a.player.drawerTab == 3).OnClick(func() {
									if a.player.drawerOpen && a.player.drawerTab == 3 {
										a.player.drawerOpen = false
									} else {
										a.player.drawerTab = 3
										a.player.drawerOpen = true
									}

								})
							}
							if ch != nil {
								cfgForFav := a.findConfigByID(a.player.configID)
								isFav := a.isChannelFavorited(cfgForFav, ch)
								favLbl := tr("收藏")
								if isFav {
									favLbl = tr("取消收藏")
								}
								menu.Item(favLbl).Checked(isFav).OnClick(func() {
									_ = a.toggleFavoriteFromConfig(cfgForFav, ch)

								})
							}
							if a.player.loadErr != "" {
								// Mirrors the canvas menu: the error view itself keeps
								// one pill, the alternate engines live in the menus.
								menu.Item(tr("用增强引擎重试")).OnClick(func() {
									a.retryWithEnhancedEngine()

								})
							}
							menu.Separator()
							a.buildCurrentExternalPlayerMenu(menu)
							menu.Item(tr("多屏分屏")).OnClick(func() {
								a.openSplitWindow()

							})
							shotMenuDisabled := ex.screenshotBusy || !a.canCapturePlayerScreenshot()
							menu.Item(tr("画面截图 (S)")).Disabled(shotMenuDisabled).OnClick(func() {
								if !shotMenuDisabled {
									a.capturePlayerScreenshotAsync()

								}
							})
							menu.Separator()
							menu.Item(tr("迷你小窗 / 画中画")).Checked(a.player.miniMode || a.player.nativeSnap.PiPActive).OnClick(func() {
								a.togglePlayerPiP()

							})
							hudHidden := ex.chrome.hidden
							hudLbl := a.playerShortcutMenuLabel(tr, "隐藏控制栏 (H)", " (H)", "player.toggle_hud")
							if hudHidden {
								hudLbl = a.playerShortcutMenuLabel(tr, "显示控制栏 (H)", " (H)", "player.toggle_hud")
							}
							menu.Item(hudLbl).OnClick(func() {
								if hudHidden {
									a.player.controlsHidden = false
									ex.chrome.hidden = false
									a.notePlayerInteraction()
								} else {
									a.player.controlsHidden = true
								}

							})
							fsLbl := a.playerShortcutMenuLabel(tr, "全屏 (F)", " (F)", "player.toggle_fullscreen")
							if a.player.fullScreen {
								fsLbl = a.playerShortcutMenuLabel(tr, "退出全屏 (F)", " (F)", "player.toggle_fullscreen")
							}
							menu.Item(fsLbl).Checked(a.player.fullScreen).OnClick(func() {
								a.togglePlayerFullScreen()

							})
						}, ui.PopoverMenuButtonOptions{Open: m.ui.gearMenuOpen})
					})
			}).Key("pw-options").
				Label(tr("播放选项")).Style(s.NoShrink(true))
		})
	}
	// Completely transparent floating top titlebar over the full-bleed video canvas.
	// Keep outer titlebar layout LTR so Windows/Linux caption buttons (Min/Max/Close)
	// remain pinned to their physical OS edge in LTR order even under Arabic RTL,
	// while the inner title group honors the active locale direction.
	localeDir := lobeLangDirection(a.settings.language)
	// A right-to-left reading order mirrors a row, so reverse it back under
	// Arabic to keep the caption buttons on the physical right edge, in LTR
	// order, while the title group below carries the reading direction.
	topBarEl := ui.Row().Key("pw-top-bar").Style(s.Direction(s.Horizontal), s.Reverse(localeDir == ui.RightToLeft)).Style(s.Position(s.Absolute), s.Top(0), s.Left(0), s.Right(0), s.Height(max(barH, float32(30))), s.Align(s.Center), s.Padding(2, bar.Right+14, 0, max(bar.Left+12, 16)), s.Gap(8)).DragWindow()
	topBarEl.OnHover(func(in bool) { m.topBarHovered = in && paintControls })
	if paintControls || a.player.loadErr != "" || a.player.drawerOpen {
		topBarEl.Style(s.Opacity(func() float32 { return m.ui.fade.Get() }))
		topBarEl.Children(func() {
			var buttons mygo.WindowButtons
			var win playerCaptionWindow
			if playerCaptionSourceHook != nil {
				if !a.player.fullScreen {
					buttons, win = playerCaptionSourceHook(a)
				}
			} else if (runtime.GOOS == "windows" || runtime.GOOS == "linux") && !a.player.fullScreen && mygo.App.IsReady() {
				if w := a.currentPlayerWindow(); w != nil {
					win = w
					buttons = mygo.Theme.WindowButtons()
				}
			}
			if win != nil {
				playerCaptionButtons(buttons.Start, win, a.player.miniMode, tr)
			}
			ui.Row().Direction(localeDir).Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text(chName).Style(s.FontSize(13.5), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), ui.TextShadow(0, 1, 5, s.RGBA(0, 0, 0, 0.85)), s.MinWidth(0), s.Shrink(1), s.SingleLine(true))
				if a.player.lookback != nil {
					lobeTag(tr("回看"), display.TagError, display.TagSolid).Style(s.NoShrink(true))
				}
			})

			if rem, ok := a.playerSleepTimerRemaining(now); ok {
				label, countdown, sleepTip := a.playerSleepTimerPillLabels(rem)
				sleepPill := ui.ButtonBase().Key("pw-sleep-pill").Style(s.Height(24), s.Radius(12), s.Padding(0, 8), s.Gap(5), s.Align(s.Center), s.NoShrink(true), s.Cursor(s.CursorPointer), s.Background(aptvCinemaGlassFill), s.BorderWidth(1), s.BorderColor(aptvCinemaGlassBorder)).Direction(localeDir).KeepFocus().
					Label(sleepTip).Tooltip(sleepTip)
				sleepPill.OnHover(func(in bool) {
					if in {
						m.topBarHovered = true
					}
				})
				sleepPill.PopoverMenuButton(func(menu *ui.Menu) {
					m.beginMenu()
					a.buildPlayerSleepTimerMenuItems(menu, now)
				}, ui.PopoverMenuButtonOptions{Open: m.ui.sleepMenuOpen})
				sleepPill.Children(func() {
					ui.Icon(lucide.Moon()).Style(s.FontSize(11.5), s.TextColor(s.Hex("#FBBF24")), s.NoShrink(true))
					if label != "" {
						ui.Text(label).Style(s.FontSize(11), s.FontWeight(600), s.TextColor(s.RGBA(255, 255, 255, 0.92)), s.SingleLine(true))
					}
					ui.Text(func() string {
						if text := m.ui.sleepText.Get(); text != "" {
							return text
						}
						return countdown
					}).Style(s.FontSize(11), s.FontWeight(600), s.Font("monospace"), s.TextColor(s.RGBA(255, 255, 255, 0.92)), s.SingleLine(true))
				})
			}

			// Airy smoked Liquid Glass pill matches the HUD and bottom dock:
			// blur on the outer wrapper, translucent fill + hairline rim inside.
			ui.Box().Style(s.Radius(13), s.Overflow(s.Clip), s.NoShrink(true)).Material(glass.Blur{Radius: 20}).Children(func() {
				toolbarEl := ui.Toolbar(func() {
					if a.player.lookback != nil {
						playerCinemaBluePill(tr("返回直播"), true, false, nil).OnClick(func() {
							focusPlayer()
							a.noteLaunchIntent()
							a.exitCatchupToLive()
						})
					}
					if !a.player.miniMode {
						castEl := m.topBarIcon("pw-top-cast", lucide.Airplay(), tr("投电视"), func() bool { return a.player.dlnaModalOpen })
						openDLNA := func() {
							a.notePlayerInteraction()
							a.player.volumePopoverOpen = false
							a.refreshDLNACastStatus()
							a.startDLNADiscoveryAsync()
							if a.hasPlayerCompanionWindows() {
								a.openPlayerCastWindow()
							} else {
								a.player.dlnaModalOpen = true
							}
						}
						airPlaySurf := a.activeNativeSurface()
						if airPlaySurf != nil && airPlaySurf.SupportsAirPlay() {
							// macOS keeps both routes: the system AirPlay picker and
							// the app's DLNA casting, from one cast button. The menu
							// button owns the activation, so no OnClick runs over it.
							castEl.PopoverMenuButton(func(menu *ui.Menu) {
								m.beginMenu()
								menu.Item(tr("AirPlay 投屏")).OnClick(func() {
									a.player.volumePopoverOpen = false
									// Anchor the picker lazily, after layout: the
									// button's bounds are only known then, and a
									// resize between builds must not leave a stale
									// rect behind.
									if winSize := m.w.size.Peek(); winSize.Width > 0 && winSize.Height > 0 {
										a.player.nativeAirPlayRect = airPlayAnchorRect(winSize.Width, winSize.Height, castEl.Bounds())
									}
									if !triggerPlayerAirPlayOrDLNA(airPlaySurf, a.currentPlayerWindow(), a.player.nativeAirPlayRect, nil) {
										a.setNotice(tr("系统 AirPlay 暂不可用"), true)
									}

								})
								menu.Item(tr("DLNA 投电视")).OnClick(func() {
									openDLNA()

								})
							}, ui.PopoverMenuButtonOptions{Open: m.ui.castMenuOpen})
						} else {
							// Every non-AirPlay surface (and relay playback) opens
							// the DLNA picker on click, including keyboard and
							// assistive activation.
							castEl.OnClick(func() {
								focusPlayer()
								openDLNA()
							})
						}
						m.topBarIcon("pw-top-info", lucide.Info(), tr("简介"), func() bool { return a.player.drawerOpen && a.player.drawerTab == 0 }).OnClick(func() {
							focusPlayer()
							a.notePlayerInteraction()
							a.player.volumePopoverOpen = false
							if a.hasPlayerCompanionWindows() {
								a.openPlayerInfoWindow()
							} else {
								if a.player.drawerOpen && a.player.drawerTab == 0 {
									a.player.drawerOpen = false
								} else {
									a.player.drawerTab = 0
									a.player.drawerOpen = true
								}
							}

							m.afterChromeMutation()
						})
					}
					pinSvg := lucide.Pin()
					if a.player.pinned {
						pinSvg = lucide.PinOff()
					}
					m.topBarIcon("pw-top-pin", pinSvg, tr("窗口置顶"), func() bool { return a.player.pinned }).OnClick(func() {
						focusPlayer()
						a.player.pinned = !a.player.pinned
						if m.window != nil && m.window.setPinned != nil {
							m.window.setPinned(a.player.pinned)
						}

						m.afterChromeMutation()
					})
				}).Key("pw-top-toolbar").
					Label(tr("播放器窗口操作")).Style(s.NoShrink(true))
				toolbarEl.Style(s.Height(26)).Style(s.Radius(13)).Style(s.Padding(0, 4)).Style(s.Gap(1)).Style(s.Overflow(s.Clip)).KeepFocus().Style(s.Background(aptvCinemaGlassFill)).Style(s.BorderWidth(1), s.BorderColor(aptvCinemaGlassBorder))
			})
			if win != nil {
				playerCaptionButtons(buttons.End, win, a.player.miniMode, tr)
			}
		})
	}

	// Built after the dock so the bridge (and capsule) own the pointer where they overlap the
	// dock's top edge: hovering Mute opens the capsule and traveling straight up into it keeps it.
	if a.player.volumePopoverOpen && !ex.videoAdjustOpen && paintControls {
		// Cover the Mute button's top edge while letting clicks reach the dock.
		ui.Box().Key("pw-vol-seam").Style(s.Position(s.Absolute), s.Bottom(46), s.Right(dockInset), s.Width(m.rightPillW), s.Height(10)).PassThrough(true)
		volBridge := ui.Box().Key("pw-vol-popover").Style(s.Position(s.Absolute), s.Bottom(54), s.Right(dockInset), s.Width(m.rightPillW), s.Padding(0, 0, 6, 0), s.Opacity(func() float32 { return m.ui.fade.Get() })).KeepFocus().Direction(ui.LeftToRight)
		shieldPlayerChrome(volBridge)
		volBridge.OnHover(func(in bool) {
			m.volPopHovered = in
			if in {
				m.dockHovered = true
			}
		})
		volBridge.Children(func() {
			volPopEl := ui.Row().Style(s.Width(s.Fill), s.Height(34), s.Radius(17), s.Padding(0, 12), s.Gap(6), s.Align(s.Center), s.BorderWidth(1), s.BorderColor(aptvCinemaGlassBorder)).Material(glass.Glass{Style: glass.Clear, Tint: aptvGlassTint})

			volPopEl.OnHover(func(in bool) {
				m.volPopHovered = in
				if in {
					m.dockHovered = true
				}
			})
			volPopEl.Children(func() {
				volMax := a.playerVolumeCeiling()
				marks := aptvSliderMarks{}
				if volMax > 1 {
					marks.Unity = 1 / volMax
				}
				volTip := tr("音量")
				if a.settings.allowVolumeBoost && a.hasNativePlayer() && !a.player.nativeSnap.VolumeBoostSupported {
					volTip = tr("系统 AVPlayer 播放 HLS 时最高 100％，切换增强引擎支持 200％")
				}
				ui.Box().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
					volMarks := aptvSliderMarks{}
					if volMax > 1 {
						volMarks.Unity = 1 / volMax
					}
					volMarksSig := ui.NewSignal(volMarks)
					volSl, volPressed := m.glassSlider(m.p.volume, 0, volMax, volTip, volTip, volMarksSig)
					volSl.OnHover(func(in bool) {
						m.volPopHovered = in
						if in {
							m.dockHovered = true
						}
					})
					ui.Watch(func() bool { return volPressed.Get() }, func(down, _ bool) {
						m.volDragging = down
						m.ui.volDragging.Set(down)
						ex.volumeDragging = down
					})
					ui.OnCleanup(func() { m.resetDragState() })
					ui.Watch(func() float64 { return m.p.volume.Get() }, func(cur, _ float64) {
						cur = min(volMax, max(0, cur))
						if cur == a.player.volume {
							return
						}
						prevMuted := a.player.muted
						a.player.volume = cur
						unmuted := a.player.volume > 0 && a.player.muted && !a.mainPlayerMutedBySplit()
						if unmuted {
							a.player.muted = false
						}
						m.syncReadoutSignals()
						a.reportDLNAReceivedAudio(true, unmuted)
						a.applyPlayerAudio(true, unmuted)
						if a.player.muted != prevMuted {
							m.afterChromeMutation()
						}
					})
				})
				ui.Text(func() string {
					v := clampPlaybackVolume(m.p.volume.Get(), volMax > 1)
					return fmt.Sprintf("%d%%", int(math.Round(v*100)))
				}).Style(s.FontSize(10.5), s.FontWeight(600), s.Font("monospace"), s.TextColor(func() s.Color {
					if clampPlaybackVolume(m.p.volume.Get(), volMax > 1) > 1+1e-9 {
						return aptvBoostAmber
					}
					return s.RGBA(255, 255, 255, 0.82)
				}), s.NoShrink(true), s.SingleLine(true))
			})
		})
	}

	// Compact floating picture/color adjust card, built after the dock so
	// its sliders stay above the glass pills.
	if ex.videoAdjustOpen && paintControls {
		a.player.volumePopoverOpen = false
		m.buildVideoAdjustCard(dockInset, barH)
	}
	// The DLNA cast modal is mounted outside this chrome dynamic (see
	// mountPlayer), so a cast warning or telemetry update that remounts the
	// chrome cannot destroy its sliders mid-drag.
	// Non-blocking floating companion panel inside pw-canvas (below transparent top bar, above bottom controls).
	// Never render in-window drawers inside the compact mini window.
	if a.player.drawerOpen && !miniChrome() {
		m.buildCompanionPanel()
	}
	// Modal overlays paint last so nothing in the dock or the drawer can
	// cover them: the FusionSync calibration card (opened from the gear
	// menu, the FusionSync info card or its shortcut) and the subtitle
	// position adjust bar.
	if ex.subAdjustMode {
		m.buildSubtitleAdjustBar()
	}
	m.buildFusionCalibrationOverlay()
	// Numeric channel zap paints last: it is transient feedback that must
	// stay readable over every other surface.
	m.buildChannelZapOSD(barH, hudShownW, bufferingAtTop)
}

// subtitleBottomOffset is how far above the window's bottom edge the caption
// bubble floats: above the dock when controls show, above nothing otherwise.
func (m *playerMount) subtitleBottomOffset() float32 {
	w := m.w.size.Get().Width
	switch {
	case m.a.player.volumePopoverOpen || (m.ui.paintControls.Get() && w >= 420):
		return 98
	case m.ui.paintControls.Get():
		return 68
	}
	return 24
}

// subtitleInsets returns the space the caption is kept out of at each side,
// making room for the in-window drawer when it is open.
func (m *playerMount) subtitleInsets() (left, right float32) {
	left, right = 24, 24
	if m.a.player.drawerOpen {
		dw, dr := playerDrawerGeometryFor(m.w)
		left, right = 12, dw+dr+10
	}
	return left, right
}

// subtitleVerticalShare weights the empty space above the floating caption.
func (m *playerMount) subtitleVerticalShare() float32 {
	size := m.w.size.Get()
	if size.Height <= 0 {
		return 0
	}
	_, cy := m.ui.subCenterX.Get(), m.ui.subCenterY.Get()
	return min(1, max(0, cy*size.Height/max(1, size.Height-m.subtitleBottomOffset())))
}

// subtitleHorizontalShift moves the floating caption toward its saved center.
func (m *playerMount) subtitleHorizontalShift() float32 {
	size := m.w.size.Get()
	left, right := m.subtitleInsets()
	cx := m.ui.subCenterX.Get()
	width := max(0, size.Width-left-right)
	dx := cx*size.Width - left - width/2
	maxDX := max(float32(0), width/2-120)
	return min(maxDX, max(-maxDX, dx))
}

// subtitleBubbleMaxWidth bounds the floating caption inside the shift it may
// take, so it never runs under the drawer or off the window.
func (m *playerMount) subtitleBubbleMaxWidth() float32 {
	size := m.w.size.Get()
	left, right := m.subtitleInsets()
	width := max(0, size.Width-left-right)
	return max(0, width-2*float32(math.Abs(float64(m.subtitleHorizontalShift()))))
}

// buildSubtitleOverlay renders the caption overlay from the frame clock's
// caption projection. The bubble subtree remounts only when the caption text
// changes; its geometry follows the window and controls through bindings.
func (m *playerMount) buildSubtitleOverlay() {
	a := m.a
	if a.player.subtitleMode == 0 {
		return
	}
	renderCaptions := func() {
		ui.DynamicOn(func() playerCaptionView { return m.ui.caption.Get() }, func(v playerCaptionView) {
			if v.orig == "" && v.trans == "" {
				if v.status != "" {
					a.renderSubtitleStatusPill(v.status)
				}
			} else {
				a.renderSubtitleBubble(v.orig, v.trans)
			}
			if v.warning != "" {
				a.renderSubtitleTranslationWarningPill(v.warning)
			}
		})
	}
	if a.floatingSubtitlesActive() {
		ui.Column().Key("pw-sub-overlay").Style(
			s.Position(s.Absolute), s.Top(0),
			s.Left(func() float32 { l, _ := m.subtitleInsets(); return l }),
			s.Right(func() float32 { _, r := m.subtitleInsets(); return r }),
			s.Bottom(func() float32 { return m.subtitleBottomOffset() }),
			s.Align(s.Center),
		).PassThrough(true).Children(func() {
			ui.Box().Style(s.Grow(func() float32 { return m.subtitleVerticalShare() }))
			ui.Column().Style(
				s.MaxWidth(func() float32 { return m.subtitleBubbleMaxWidth() }),
				s.X(func() float32 { return m.subtitleHorizontalShift() }),
				s.Align(s.Center), s.Gap(4),
			).Children(renderCaptions)
			ui.Box().Style(s.Grow(func() float32 { return 1 - m.subtitleVerticalShare() }))
		})
		return
	}
	ui.Column().Key("pw-sub-overlay").Style(
		s.Position(s.Absolute),
		s.Bottom(func() float32 { return m.subtitleBottomOffset() }),
		s.Left(func() float32 { l, _ := m.subtitleInsets(); return l }),
		s.Right(func() float32 { _, r := m.subtitleInsets(); return r }),
		s.Align(s.Center), s.Gap(4),
	).PassThrough(true).Children(renderCaptions)
}

// gestureOSDPosition places the gesture pill below the titlebar, clear of the
// HUD and of the buffering capsule.
func (m *playerMount) gestureOSDPosition(topOffset, hudWidth float32, buffering bool) (top, right func() float32) {
	top = func() float32 {
		t := topOffset + 10
		if buffering {
			t += 54
		}
		return t
	}
	right = func() float32 {
		r := float32(14)
		hw := hudWidth
		if hw <= 0 {
			hw = m.ui.hudShownW.Get()
		}
		if hw > 0 && m.w.size.Get().Width < 2*hw+300 {
			r += hw + 8
		}
		return r
	}
	return top, right
}

// buildGestureOSD renders the transient wheel/speed/delay pill from the frame
// clock's OSD signals.
func (m *playerMount) buildGestureOSD(topOffset, hudWidth float32, buffering bool) {
	top, right := m.gestureOSDPosition(topOffset, hudWidth, buffering)
	ui.Show(func() bool { return m.ui.osdVisible.Get() }, func() {
		ui.Box().Style(
			s.Position(s.Absolute), s.Top(top), s.Left(14), s.Right(right),
			s.Align(s.Center), s.Justify(s.Center),
			s.Opacity(func() float32 { return m.ui.osdAlpha.Get() }),
		).PassThrough(true).Children(func() {
			ui.Box().Key("pw-gesture-osd").Style(s.MaxWidth(280), s.Radius(16), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 14}).Children(func() {
				ui.Row().Style(s.Height(30), s.Radius(15), s.Padding(0, 12), s.Gap(8), s.Align(s.Center), s.Background(s.RGBA(8, 10, 15, 0.82)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.14))).
					Role(ui.RoleStatus).Children(func() {
					ui.Icon(func() *ui.SVG {
						return playerGestureOSDIcon(playerGestureOSDKind(m.ui.osdKind.Get()), m.ui.osdProgress.Get())
					}).Style(s.FontSize(14), s.TextColor(s.Hex("#FFFFFF")), s.NoShrink(true))
					ui.Text(func() string { return m.ui.osdLabel.Get() }).Style(s.FontSize(12.5), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
					ui.Show(func() bool {
						return playerGestureOSDKind(m.ui.osdKind.Get()) == playerGestureOSDVolume
					}, func() {
						meter := ui.Box().Style(s.Width(64), s.Height(3), s.NoShrink(true))
						meter.Draw(func(pt *ui.Painter, r ui.Rect) {
							radius := r.H / 2
							pt.Fill(r, s.RGBA(255, 255, 255, 0.18), radius)
							frac := float32(polishClamp01(m.ui.osdProgress.Peek()))
							if frac <= 0 {
								return
							}
							w := min(r.W, max(r.H, r.W*frac))
							pt.Fill(ui.Rect{X: r.X, Y: r.Y, W: w, H: r.H}, aptvCoral, radius)
						})
						ui.Effect(func() {
							m.ui.osdProgress.Get()
							meter.Repaint()
						})
					})
				})
			})
		})
	})
}

// buildChannelZapOSD renders the numeric channel-entry pill from the frame
// clock's zap signals; errors linger after the buffer clears so the viewer
// sees why nothing switched.
func (m *playerMount) buildChannelZapOSD(topOffset, hudWidth float32, buffering bool) {
	top, right := m.gestureOSDPosition(topOffset, hudWidth, buffering)
	ui.Show(func() bool {
		return m.ui.zapDigits.Get() != "" || m.ui.zapPreview.Get() != ""
	}, func() {
		ui.Box().Style(
			s.Position(s.Absolute), s.Top(top), s.Left(14), s.Right(right),
			s.Align(s.Center), s.Justify(s.Center),
		).PassThrough(true).Children(func() {
			ui.Box().Key("pw-channel-zap").Style(s.MaxWidth(s.Percent(100)), s.Radius(16), s.Overflow(s.Clip)).Material(glass.Blur{Radius: 16}).Children(func() {
				ui.Row().Style(s.Padding(8, 14), s.Radius(16), s.Gap(12), s.Align(s.Center), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.16)),
					s.Background(func() s.Color {
						if m.ui.zapBad.Get() {
							return s.RGBA(42, 16, 22, 0.82)
						}
						return s.RGBA(18, 22, 28, 0.78)
					}),
				).Role(ui.RoleStatus).Children(func() {
					ui.Text(func() string {
						if d := m.ui.zapDigits.Get(); d != "" {
							return d
						}
						return "—"
					}).Style(s.FontSize(22), s.FontWeight(700), s.Font("monospace"), s.TextColor(s.Hex("#FFFFFF")), s.NoShrink(true), s.SingleLine(true))
					ui.Column().Style(s.Gap(4), s.MaxWidth(200), s.MinWidth(0), s.Shrink(1)).Children(func() {
						ui.Text(func() string { return m.ui.zapPreview.Get() }).Style(s.FontSize(11.5), s.FontWeight(500),
							s.TextColor(func() s.Color {
								if m.ui.zapBad.Get() {
									return s.Hex("#FCA5A5")
								}
								return s.RGBA(255, 255, 255, 0.78)
							}), s.SingleLine(true), s.Shrink(1), s.MinWidth(0))
						ui.Show(func() bool { return m.ui.zapDigits.Get() != "" }, func() {
							meter := ui.Box().Style(s.Width(96), s.Height(3), s.NoShrink(true))
							meter.Draw(func(pt *ui.Painter, r ui.Rect) {
								radius := r.H / 2
								pt.Fill(r, s.RGBA(255, 255, 255, 0.18), radius)
								frac := float32(polishClamp01(m.ui.zapProgress.Peek()))
								if frac <= 0 {
									return
								}
								w := min(r.W, max(r.H, r.W*frac))
								pt.Fill(ui.Rect{X: r.X, Y: r.Y, W: w, H: r.H}, aptvBoostAmber, radius)
							})
							ui.Effect(func() {
								m.ui.zapProgress.Get()
								meter.Repaint()
							})
						})
					})
				})
			})
		})
	})
}

// buildVideoAdjustCard renders the floating picture/color adjust card. Its
// sliders own window-local signals; user changes commit to the model.
func (m *playerMount) buildVideoAdjustCard(dockInset func() float32, barH float32) {
	m.a.renderPlayerVideoAdjustCardReactive(dockInset, barH, m.tr)
}

// buildCompanionPanel renders the in-window info/guide/routes/channel drawer.
func (m *playerMount) buildCompanionPanel() {
	m.a.renderPlayerCompanionPanel(m.w, m.a.currentPlayerRoutes())
}

// buildSubtitleAdjustBar renders the caption position adjust bar.
func (m *playerMount) buildSubtitleAdjustBar() {
	m.a.renderSubtitleAdjustBar()
}

// buildFusionCalibrationOverlay renders the FusionSync calibration card.
func (m *playerMount) buildFusionCalibrationOverlay() {
	m.a.renderFusionCalibrationOverlay()
}

func subtitleTrackMenuLabels(lang i18n.Lang, tracks []player.TrackItem, fallback string) []string {
	labels := make([]string, len(tracks))
	counts := make(map[string]int, len(tracks))
	for i, track := range tracks {
		label := nativeSubtitleTrackLabel(player.BackendTrack{Name: track.Title, Language: track.Language, Codec: track.Codec}, lang)
		if label == "" {
			label = fmt.Sprintf("%s #%d", fallback, track.Index+1)
		}
		labels[i] = label
		counts[label]++
	}
	for i, label := range labels {
		if counts[label] > 1 {
			labels[i] = fmt.Sprintf("%s #%d", label, i+1)
		}
	}
	return labels
}

func (a *app) closePlayerCompanionWindows() {
	a.dispatchMu.RLock()
	closeCompanions := a.closePlayerCompanionsFn
	a.dispatchMu.RUnlock()
	if closeCompanions != nil {
		closeCompanions()
	}
}

// closePlayerWindowsForExternalHandoff closes the built-in player and its
// companion windows after an external application took the channel, and reports
// whether a live player window was closed (the window's own close path then
// tears the session down). The player window's chrome and shortcuts are bound
// to the session's extra state; leaving it mounted would keep painting a
// session that no longer plays here. Headless runs bind no window hooks, so
// this reports false and does nothing.
func (a *app) closePlayerWindowsForExternalHandoff() bool {
	a.closePlayerCompanionWindows()
	win := a.currentPlayerWindow()
	if win == nil || win.IsDestroyed() {
		return false
	}
	win.Close()
	return true
}

func (ex *playerExtraState) isEPGSearchFocused() bool {
	return ex.epgSearchEl.Focused() || ex.epgSearchEl.FocusWithin() ||
		ex.epgCompanionSearchEl.Focused() || ex.epgCompanionSearchEl.FocusWithin()
}

// mountPlayerCompanionWindow builds one retained companion window (info, EPG
// or cast): theme, shortcuts, a live-guide refresh timer and the window body.
func (a *app) mountPlayerCompanionWindow(w *windowSignals, titleKey, scrollKey string, closeWindow func(), body func()) {
	if w.player.epgResult == nil {
		a.initPlayerSignals(w)
	}
	c := ui.Current()
	// applyAPTVTheme installs the window's reading direction from the resolved
	// locale (following the OS under 跟随系统); a second Direction effect here
	// would only pin it to the raw setting.
	applyAPTVTheme(w, true)
	a.mountToastFor(w)
	tr := trFunc(w)
	c.Root().Style(theme.Style(func(tk *theme.Tokens) s.Attr {
		return s.Background(tk.BgLayout)
	}))
	closeOnce := closeWindow
	ui.Shortcut(0, ui.KeyEscape, func() {
		if c.ShortcutRepeated() || (scrollKey == "pw-epg-win-scroll" &&
			a.playerExtra().epgSearchQuery != "" && a.playerExtra().isEPGSearchFocused()) {
			return
		}
		if closeOnce != nil {
			// A held Escape reaches the window's shortcut again before the
			// close takes effect; the companion closes once.
			fn := closeOnce
			closeOnce = nil
			fn()
		}
	})
	titleLabel := tr(titleKey)
	// Keep the guide refresh producer alive while a companion window is open:
	// the main player window may be hidden behind it. A hidden/minimized
	// companion parks the producer until it shows again.
	var stopTick func()
	var tick func()
	tick = func() {
		next := 250 * time.Millisecond
		if w.hidden == nil || !w.hidden.Peek() {
			if wait := a.tickPlayerLiveEPGAt(c.Now()); wait > next {
				next = wait
			}
		}
		stopTick = c.After(next, tick)
	}
	tick()
	ui.OnCleanup(func() {
		if stopTick != nil {
			stopTick()
			stopTick = nil
		}
	})
	// The watch runs its apply as it is made, projecting the player state from
	// a Watch apply rather than the view body, where signal writes are owned.
	a.watchWindowUI(w, changePlayerChrome|changePlayerTransport|changePlayerGuide|changePlayerCaptions|changeSettings, func() {
		a.projectPlayerChrome(w)
		a.projectPlayerTransport(w, c.Now)
		a.projectPlayerGuide(w)
		a.projectPlayerCaptions(w)
	})
	tk := lobeTokens()
	ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
		ui.Row().Key("pw-companion-top-bar").Style(
			s.Width(s.Fill),
			s.Height(func() float32 {
				bar := w.titleBar.Get()
				return max(bar.Height, bar.Bottom, 36)
			}),
			s.NoShrink(true), s.Align(s.Center),
			s.Padding(func() s.Edges {
				bar := w.titleBar.Get()
				return s.Pad(0, bar.Right+12, 0, bar.Left+12)
			}),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }),
		).DragWindow().Children(func() {
			ui.Text(func() string {
				// Every part is a projected signal, so a channel or route switch
				// and a live locale switch relabel the title in place.
				t := titleLabel()
				if w.appearance.resolvedLang != nil {
					w.appearance.resolvedLang.Get()
				}
				if name := projectedActiveChannelName(w); name != "" {
					t += " · " + name
				}
				return t
			}).Style(s.FontSize(13.5), s.FontWeight(600), s.TextColor(tk.TextHeading), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
		})
		layout.Divider(layout.DividerProps{}).Style(s.NoShrink(true))
		if scrollKey == "pw-epg-win-scroll" {
			ui.Column().Key(scrollKey).Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0)).Children(body)
			return
		}
		layout.ScrollArea(layout.ScrollAreaProps{}, func() {
			ui.Column().Style(s.Width(s.Fill), s.Padding(14, 16, 22, 16), s.Gap(12)).Children(body)
		}).Key(scrollKey).Style(s.Grow(1)).Style(s.Width(s.Fill)).Style(s.MinHeight(0))
	})
}

// playerInfoWindowView renders the independent channel information window.
func (a *app) playerInfoWindowView(closeWindow func()) {
	a.mountWindowUI(windowPlayerInfo, func(w *windowSignals) {
		a.mountPlayerInfo(w, closeWindow)
	})()
}

// mountPlayerInfo builds the retained channel-info companion window.
func (a *app) mountPlayerInfo(w *windowSignals, closeWindow func()) {
	a.playerCompanionRevisionSignal()
	a.mountPlayerCompanionWindow(w, "频道信息", "pw-info-win-scroll", closeWindow, func() {
		// The body prints resolution, codecs, bitrate, audio tracks, delay and
		// the active route: key it on the companion revision, the channel/route
		// and the resolved locale so all of those update live.
		ui.DynamicOn(func() string { return a.playerCompanionBodyKey(w, 0) }, func(_ string) {
			lang := i18n.ResolveLanguage(a.settings.language)
			if w != nil && w.appearance.resolvedLang != nil {
				lang = w.appearance.resolvedLang.Peek()
			}
			a.renderPlayerInfoBodyLang(true, lang)
		})
	})
}

// playerEPGWindowView renders the independent 节目单 companion window (APTV 26-player-epg.png).
func (a *app) playerEPGWindowView(closeWindow func()) {
	a.mountWindowUI(windowPlayerEPG, func(w *windowSignals) {
		a.mountPlayerEPG(w, closeWindow)
	})()
}

// mountPlayerEPG builds the retained 节目单 companion window.
func (a *app) mountPlayerEPG(w *windowSignals, closeWindow func()) {
	a.mountPlayerCompanionWindow(w, "节目单", "pw-epg-win-scroll", closeWindow, func() {
		a.renderPlayerEPGDrawerPadded(w, &a.playerExtra().epgCompanionSearchEl, 14, 16, 22, 16)
	})
}

// playerCastWindowView renders the independent 投电视 companion window (APTV 26-player-cast.png).
func (a *app) playerCastWindowView(closeWindow func()) {
	a.mountWindowUI(windowPlayerCast, func(w *windowSignals) {
		a.mountPlayerCast(w, closeWindow)
	})()
}

// mountPlayerCast builds the retained 投电视 companion window.
func (a *app) mountPlayerCast(w *windowSignals, closeWindow func()) {
	a.playerCompanionRevisionSignal()
	a.playerCastBannerSignal()
	a.playerCastStructureSignal()
	a.mountPlayerCompanionWindow(w, "投电视", "pw-cast-win-scroll", closeWindow, func() {
		// Scan, device list, cast state, volume and mute are all printed by
		// the body. Its key follows the companion revision for wake-ups but
		// carries only cast structure, so Channel Info telemetry (dropped
		// frames, the speed readout, FusionSync drift) and status text updates
		// repaint in place instead of remounting the panel and its sliders.
		ui.DynamicOn(func() playerCastStructureKey { return a.playerCastCompanionKey(w) }, func(_ playerCastStructureKey) {
			lang := i18n.ResolveLanguage(a.settings.language)
			if w != nil && w.appearance.resolvedLang != nil {
				lang = w.appearance.resolvedLang.Peek()
			}
			dur := a.effectivePlayerDuration()
			a.renderPlayerDLNABodyLang(dur > 0, dur, true, lang)
		})
	})
}

func (a *app) openPlayerEPGSettings() {
	if a.dismissSettingsTransientsForNavigation() {
		a.settingsCategoryID = "epg"
	}
	a.openSettingsWindow()
}

// watchPlayerDLNAReceiverSignal mirrors the receiver's asynchronous state into
// a mounted cast body's switch. Starting or stopping the receiver publishes
// changeSettings/changePlayerChrome from a worker's dispatched callback, so the
// slider follows the real state instead of only the user's optimistic flip.
func (a *app) watchPlayerDLNAReceiverSignal(sig *ui.Signal[bool]) {
	revSig := a.ensureRevisionSignal()
	ui.Watch(func() uiRevisions {
		return maskRevisions(revSig.Get(), changeSettings|changePlayerChrome)
	}, func(_, _ uiRevisions) {
		if on := a.dlnaRecvRunning; sig.Peek() != on {
			sig.Set(on)
		}
	})
}

// watchPlayerDLNAVolumeSignal mirrors the active cast's volume into a mounted
// cast body's slider, so a mute/volume change applied elsewhere repaints it.
func (a *app) watchPlayerDLNAVolumeSignal(sig *ui.Signal[float64]) {
	revSig := a.ensureRevisionSignal()
	ui.Watch(func() uiRevisions {
		return maskRevisions(revSig.Get(), changePlayerChrome|changePlayerTransport|changeSettings)
	}, func(_, _ uiRevisions) {
		if v := a.player.dlnaVolume; sig.Peek() != v {
			sig.Set(v)
		}
	})
}

// watchPlayerDLNASeekSignal projects the renderer's polled cast position into a
// mounted cast body's seek slider, holding off while the user drags it.
func (a *app) watchPlayerDLNASeekSignal(sig *ui.Signal[float64]) {
	revSig := a.ensureRevisionSignal()
	ui.Watch(func() uiRevisions {
		return maskRevisions(revSig.Get(), changePlayerChrome|changePlayerTransport)
	}, func(_, _ uiRevisions) {
		if a.dlnaCastSeek.dragging {
			return
		}
		if pos := a.player.dlnaSeekPos; sig.Peek() != pos {
			sig.Set(pos)
		}
	})
}

// watchPlayerDLNACastDurationSignal projects the active cast's duration into a
// mounted cast body's time readout. The duration is projected, never part of
// the panel's structure key: a renderer that reports 10:00 as 10:01 updates
// this text in place instead of remounting the body and clearing a seek drag.
func (a *app) watchPlayerDLNACastDurationSignal(sig *ui.Signal[time.Duration]) {
	revSig := a.ensureRevisionSignal()
	ui.Watch(func() uiRevisions {
		return maskRevisions(revSig.Get(), changePlayerChrome|changePlayerTransport)
	}, func(_, _ uiRevisions) {
		isVOD := false
		if ch := a.activeRouteChannel(); ch != nil && ch.IsMediaVOD() {
			isVOD = true
		}
		_, dur := a.activeDLNACastSeekWindow(isVOD, a.effectivePlayerDuration())
		if sig.Peek() != dur {
			sig.Set(dur)
		}
	})
}

func (a *app) toggleDLNAReceiverFromPlayer() {
	if a.dlnaRecvTransitioning() {
		return
	}
	a.toggleDLNAReceiverFromSettings()
	a.publishUI(changeSettings | changePlayerChrome)
}

// projectedActiveChannelName is the companion title's channel suffix, read
// from the projected channel/route signals so a switch repaints the title
// without touching the canonical model.
func projectedActiveChannelName(w *windowSignals) string {
	if w == nil || w.player.channel == nil {
		return ""
	}
	ch := w.player.channel.Get()
	if ch == nil {
		return ""
	}
	route := 0
	if w.player.activeRoute != nil {
		route = w.player.activeRoute.Get()
	}
	if route > 0 {
		if subs := ch.SubChannels(); route-1 < len(subs) {
			if name := strings.TrimSpace(subs[route-1].Name()); name != "" {
				return name
			}
		}
	}
	return ch.Name()
}

// playerDrawerGeometryFor computes the in-window drawer's width and right
// inset from the window's own size/titlebar readers, so a resize remounts the
// drawer at the right geometry without a frame poll.
func playerDrawerGeometryFor(w *windowSignals) (width, rightInset float32) {
	bar := w.titleBar.Peek()
	winW := float32(0)
	if w.size != nil {
		winW = w.size.Peek().Width
	}
	rightInset = 10
	if bar.Right > 0 && winW > 0 && winW <= 720 {
		rightInset = bar.Right + 8
	}
	width = 340
	if winW > 0 {
		width = min(width, max(0, winW-rightInset-12))
	}
	return width, rightInset
}

func playerDrawerGeometry(bar ui.TitleBar) (width, rightInset float32) {
	c := ui.Current()
	winW := c.Size().Peek().Width
	rightInset = 10
	if bar.Right > 0 && winW > 0 && winW <= 720 {
		rightInset = bar.Right + 8
	}
	width = 340
	if winW > 0 {
		width = min(width, max(0, winW-rightInset-12))
	}
	return width, rightInset
}

func (a *app) renderPlayerCompanionPanel(w *windowSignals, routes []model.Channel) {
	tk := lobeTokens()
	tr := i18n.Translator(a.settings.language)
	panelW, rightInset := playerDrawerGeometryFor(w)
	barH := playerBarHeight(w.titleBar.Peek(), a.player.fullScreen)
	tabs := [...]nav.TabItem{
		{Label: tr("信息")},
		{Label: tr("节目单")},
		{Label: tr("线路")},
		{Label: tr("频道")},
	}
	title := tabs[min(max(0, a.player.drawerTab), len(tabs)-1)].Label
	drawer := ui.Column().Key("pw-drawer")
	if a.player.drawerTab != 3 {
		drawer.KeepFocus()
	}
	drawer.Style(s.Position(s.Absolute)).Style(s.Top(barH+4)).Style(s.Right(rightInset)).Style(s.Bottom(68)).Style(s.Width(panelW)).Style(s.Radius(tk.BorderRadiusLG)).Style(s.Background(s.RGBA(16, 20, 27, 0.94))).Style(s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.12))).Style(s.Padding(12)).Style(s.Gap(10)).Style(s.Overflow(s.Clip)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
			ui.Text(title).Style(s.FontSize(14), s.FontWeight(600), s.TextColor(tk.TextHeading), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
			action.Button(tr("收起"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Key("pw-drawer-close").OnClick(func() {
				a.player.drawerOpen = false
				a.publishUI(changePlayerChrome)
			})
		})
		nav.Tabs(w.player.drawerTab, nav.TabsProps{
			Items:   tabs[:],
			Variant: nav.TabsRounded,
			Size:    theme.Small,
		}, nil).Key("pw-drawer-tabs").KeepFocus()
		ui.Watch(func() int { return w.player.drawerTab.Get() }, func(tab, _ int) {
			if a.player.drawerTab == tab {
				return
			}
			a.player.drawerTab = tab
			a.publishUI(changePlayerChrome)
		})
		if a.player.drawerTab == 3 {
			// The virtualized playlist owns its scrolling: wrapping it in a ScrollArea
			// would build (and measure) every row, defeating the list's virtualization.
			ui.Column().Key("pw-drawer-channels").Style(s.Grow(1), s.Width(s.Fill), s.MinHeight(0), s.Padding(4, 2)).Children(func() {
				a.renderPlayerChannelListDrawer(w)
			})
		} else if a.player.drawerTab == 1 {
			a.renderPlayerEPGDrawer(w)
		} else {
			layout.ScrollArea(layout.ScrollAreaProps{}, func() {
				ui.Column().Style(s.Width(s.Fill), s.Padding(4, 2)).Children(func() {
					switch a.player.drawerTab {
					case 2:
						a.renderPlayerRoutesDrawer(routes)
					default:
						a.playerCompanionRevisionSignal()
						ui.DynamicOn(func() string { return a.playerCompanionBodyKey(w, 0) }, func(_ string) {
							a.renderPlayerInfoDrawer()
						})
					}
				})
			}).Key("pw-drawer-scroll").Style(s.Grow(1)).Style(s.Width(s.Fill)).Style(s.MinHeight(0))
		}
	})
}

func (a *app) liveASRInputFinite() bool {
	if lb := a.player.lookback; lb != nil {
		return lb.IsFinite(time.Now())
	}
	return a.isCurrentMediaFinite(0)
}

// liveASRInputFiniteForStream returns the exact effective ASR timing mode for
// streamURL so offset and playback-rate calculation match LiveASRSession.IsFinite
// even for local media files before duration metadata loads.
func (a *app) liveASRInputFiniteForStream(streamURL string) bool {
	return subtitle.IsFiniteASRInput(streamURL, a.liveASRInputFinite())
}

// liveASROverlayFinite reports whether the subtitle overlay should select AI
// captions by finite media position rather than wall-clock age. It follows the
// active ASR session's actual timing mode so rolling catch-up (which runs ASR
// in live/wall-clock mode even though lookback != nil) renders wall-clock
// captions instead of rejecting zero MediaEnd lines.
func (a *app) liveASROverlayFinite() bool {
	if a.player.subSession != nil {
		return a.player.subSession.IsFinite()
	}
	return a.liveASRInputFinite()
}

func (a *app) currentPlayerPlaybackRate() float64 {
	if a.player.rateIdx >= 0 && a.player.rateIdx < len(rateValues) {
		return rateValues[a.player.rateIdx]
	}
	return rateValues[playerDefaultRateIdx]
}

func (a *app) applyPlayerPlaybackRate(rateIdx int, now time.Time, pos time.Duration, attached bool, vp *ui.VideoPlayer, tr func(string) string) {
	if rateIdx < 0 || rateIdx >= len(rateValues) {
		return
	}
	prevRateIdx := a.player.rateIdx
	a.notePlayerInteraction()
	a.player.rateIdx = rateIdx
	rate := rateValues[rateIdx]
	a.playerExtra().gestureOSD.ShowSpeed(now, rate, tr)
	if surf := a.activeNativeSurface(); surf != nil {
		surf.SetRate(rate)
	} else if attached && vp != nil {
		vp.SetRate(rate)
		if a.player.fusionAudioVideo != nil {
			a.player.fusionAudioVideo.SetRate(rate)
		}
		if a.player.fusionEngine != nil {
			a.player.fusionEngine.SetBaseRate(rate)
		}
	}
	if prevRateIdx != rateIdx {
		a.restartFiniteLiveSubtitleForRateChange(pos)
	}
	a.syncDesktopNowPlaying()
}

func (a *app) restartFiniteLiveSubtitleForRateChange(pos time.Duration) {
	if !a.player.playing || !a.captionCaptureFollowsTransport() || a.hasImportedSubtitleCues() {
		return
	}
	if a.player.subSession == nil || !a.player.subSession.IsFinite() {
		return
	}
	if a.player.subSession.PlaybackRate() == a.currentPlayerPlaybackRate() {
		return
	}
	a.startCurrentLiveSubtitleSession(pos)
}

func (a *app) startCurrentLiveSubtitleSession(pos time.Duration) {
	if a.hasImportedSubtitleCues() {
		return
	}
	if !a.player.playing {
		if len(a.player.subCues) > 0 {
			a.stopPlayerSubtitles()
		} else {
			a.cancelSidecarImport()
			a.stopLiveASRCapture(false)
		}
		return
	}
	playURL := a.activePlayerURL()
	if a.player.lookback != nil {
		playURL = a.player.lookback.CatchupURL
	}
	target, ua, hdrs, proxyURL, track := a.currentSubtitleStreamTarget(playURL, true)
	a.startLiveSubtitleSessionWithProxy(target, ua, hdrs, proxyURL, track, a.player.loadReqID, pos)
}

func (a *app) currentSubtitleStreamTarget(playURL string, forASR bool) (target, ua string, hdrs map[string]string, proxyURL string, audioTrackIdx int) {
	audioTrackIdx = a.player.audioTrackIdx
	if sess := a.player.relaySess; a.hasNativePlayer() && sess != nil && sess.RelayMode == "native-proxy" && sess.LocalURL != "" {
		return sess.LocalURL, "", nil, "", audioTrackIdx
	}
	if a.hasCurrentRelaySession() {
		if forASR && a.player.fusionAudioRelaySess != nil && a.player.fusionAudioRelaySess.LocalURL != "" {
			if a.player.fusionAudioRelaySess.RelayMode == "ffmpeg-hls" {
				return a.player.fusionAudioRelaySess.LocalURL, "", nil, "", 0
			}
			return a.player.fusionAudioRelaySess.LocalURL, "", nil, "", audioTrackIdx
		}
		if a.player.relaySess != nil && a.player.relaySess.LocalURL != "" {
			if a.player.relaySess.RelayMode == "hls-proxy" {
				return a.player.relaySess.LocalURL, "", nil, "", audioTrackIdx
			}
			if forASR && a.player.relaySess.RelayMode == "ffmpeg-hls" {
				return a.player.relaySess.LocalURL, "", nil, "", 0
			}
		}
	}
	target, ua, _, hdrs, proxyURL = a.currentUpstreamMediaTarget(playURL, forASR)
	return target, ua, hdrs, proxyURL, audioTrackIdx
}

func (a *app) currentUpstreamMediaTarget(playURL string, forASR bool) (target, ua, referer string, hdrs map[string]string, proxyURL string) {
	if a.player.isLocalFile && a.player.localPath != "" {
		return a.player.localPath, "", "", nil, ""
	}
	cfg := a.findConfigByID(a.player.configID)
	activeCh := a.activeRouteChannel()
	target = playURL
	isCompanionAudio := false
	videoURL := playURL
	if a.player.activeProbeURL != "" {
		videoURL = a.player.activeProbeURL
	} else if a.player.lookback == nil && activeCh != nil {
		if fv := strings.TrimSpace(activeCh[model.KeyFusionVideo]); fv != "" {
			videoURL = fv
		}
	}
	if !forASR {
		if a.player.activeProbeURL != "" {
			target = a.player.activeProbeURL
		} else if a.player.lookback == nil && activeCh != nil &&
			(strings.TrimSpace(activeCh[model.KeyIsFusion]) == "1" || (strings.TrimSpace(activeCh[model.KeyFusionVideo]) != "" && strings.TrimSpace(activeCh[model.KeyFusionAudio]) != "")) {
			if fv := strings.TrimSpace(activeCh[model.KeyFusionVideo]); fv != "" {
				target = fv
			}
		}
	} else if a.player.lookback == nil && activeCh != nil &&
		(strings.TrimSpace(activeCh[model.KeyIsFusion]) == "1" || (strings.TrimSpace(activeCh[model.KeyFusionVideo]) != "" && strings.TrimSpace(activeCh[model.KeyFusionAudio]) != "")) {
		if fa := strings.TrimSpace(activeCh[model.KeyFusionAudio]); fa != "" {
			target = fa
			isCompanionAudio = true
		}
	} else if a.player.activeProbeURL != "" {
		target = a.player.activeProbeURL
	}
	ua, referer, hdrs = a.resolveChannelHeaders(cfg, activeCh)
	if isCompanionAudio {
		referer, hdrs = a.scopeCompanionAudioHeaders(cfg, activeCh, videoURL, target, referer, hdrs)
	}
	if stalkerCmd, stalkerPortal, _, _, _ := a.stalkerParamsForChannel(cfg, activeCh); stalkerCmd != "" && stalkerPortal != "" {
		if source.CanonicalOrigin(target) != source.CanonicalOrigin(stalkerPortal) {
			referer = ""
			hdrs = source.StripCredentialHeaders(hdrs)
		}
	} else if !isCompanionAudio {
		referer, hdrs = a.scopePlaybackHeadersForTarget(cfg, activeCh, target, referer, hdrs)
	}
	var proxyErr error
	proxyURL, proxyErr = a.resolveProxyURLForChannel(cfg, activeCh)
	if proxyErr != nil {
		proxyURL = "://invalid-configured-proxy"
	}
	return target, ua, referer, hdrs, proxyURL
}

func (a *app) launchCurrentInExternal(kind player.ExternalPlayerKind) {
	ch := a.activeRouteChannel()
	if ch == nil {
		return
	}
	cfgID := a.player.configID
	if a.player.lookback != nil && a.player.lookback.CatchupURL != "" {
		a.launchChannelInExternalWithTarget(cfgID, ch, a.player.lookback.CatchupURL, true, kind)
		return
	}
	a.launchChannelInExternal(cfgID, ch, kind)
}

var translateSubtitleCueFn = translateSubtitleCue

// translateSubtitleCue translates a sidecar or embedded subtitle cue using
// "auto" source language so an unrelated global ASR model language never
// poisons cue translation. Uses TranslateWithSource when available on the
// translator and falls back to Translate cleanly.
func translateSubtitleCue(ctx context.Context, tr any, text string, contextLines []string, media subtitle.MediaContext) (string, error) {
	if tr == nil {
		return "", nil
	}
	if tws, ok := tr.(interface {
		TranslateWithSource(context.Context, string, []string, subtitle.MediaContext, string) (string, error)
	}); ok {
		return tws.TranslateWithSource(ctx, text, contextLines, media, "auto")
	}
	if tws, ok := tr.(interface {
		TranslateWithSource(context.Context, string, string) (string, error)
	}); ok {
		return tws.TranslateWithSource(ctx, text, "auto")
	}
	if t, ok := tr.(interface {
		Translate(context.Context, string, []string, subtitle.MediaContext) (string, error)
	}); ok {
		return t.Translate(ctx, text, contextLines, media)
	}
	return "", nil
}

func sanitizeHexColor(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "#") {
		return fallback
	}
	hex := s[1:]
	switch len(hex) {
	case 3, 4, 6, 8:
	default:
		return fallback
	}
	for i := 0; i < len(hex); i++ {
		b := hex[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')) {
			return fallback
		}
	}
	return s
}

// renderSubtitleBubble uses the live player's font sizes for the subtitle overlay.
func (a *app) renderSubtitleBubble(origText, transText string) {
	a.renderSubtitleBubbleWithFullscreen(origText, transText, a.player.fullScreen)
}

// applySubtitleBg paints one subtitle line's background with the configured
// background mode. Both the main and the bilingual Original line use it, so
// the Original track honours "transparent" and "blur" like the main line.
func (a *app) applySubtitleBg(box ui.Element, colorHex string, opacity float64) {
	bg := s.Hex(sanitizeHexColor(colorHex, "#000000")).
		Alpha(float32(max(0, min(1, opacity))))
	switch a.settings.subBgMode {
	case "transparent":
	case "blur":
		box.Style(s.Overflow(s.Clip)).Material(glass.Blur{Radius: 16}).Style(s.Background(bg))
	default:
		box.Style(s.Background(bg))
	}
}

// renderSubtitleBubbleWithFullscreen also serves the windowed Settings preview.
func (a *app) renderSubtitleBubbleWithFullscreen(origText, transText string, isFullscreen bool) {
	c := ui.Current()
	mainSize, origSize := a.subtitleFontSizesForFullscreen(isFullscreen)
	styleLine := func(text string, size float32, textColor string, bold bool, outlineWidth float64, outlineColor string) {
		line := ui.Text(text).Style(s.FontSize(size), s.TextColor(s.Hex(textColor)))
		if bold {
			// TODO(mygo 1.0): .Bold is an attribute now: put s.Bold(…) in the element's Style, given a signal or a function of the state
			line.Style(s.FontWeight(s.Bold))
		}
		if width := float32(max(0, min(5, outlineWidth))); width > 0 {
			// TODO(mygo 1.0): .TextShadow is an attribute now: put s.TextShadow(…) in the element's Style, given a signal or a function of the state
			line.Style(ui.TextShadow(0, 1, width*2, s.Hex(outlineColor)))
		}
	}

	bubble := ui.Column().Style(s.Align(s.Center), s.Gap(3))
	if winW := c.Size().Peek().Width; winW > 0 {
		// TODO(mygo 1.0): .MaxWidth is an attribute now: put s.MaxWidth(…) in the element's Style, given a signal or a function of the state
		bubble.Style(s.MaxWidth(max(240, winW-64)))
	}
	bubble.Children(func() {
		renderMain := func(text string, size float32) {
			if text == "" {
				return
			}
			mainLine := ui.Box().Key("sub-main-line").Style(s.Padding(4, 12), s.Radius(8))
			a.applySubtitleBg(mainLine, a.settings.subBgColor, a.settings.subBgOpacity)
			mainLine.Children(func() {
				styleLine(text, size, sanitizeHexColor(a.settings.subTextColor, "#FFFFFF"),
					a.settings.subMainBold, a.settings.subOutlineWidth, sanitizeHexColor(a.settings.subOutlineColor, "#000000"))
			})
		}
		renderOriginal := func(size float32) {
			if origText == "" {
				return
			}
			origLine := ui.Box().Key("sub-original-line").Style(s.Padding(3, 10), s.Radius(8))
			a.applySubtitleBg(origLine, a.settings.subOrigBgColor, a.settings.subOrigBgOpacity)
			origLine.Children(func() {
				styleLine(origText, size, sanitizeHexColor(a.settings.subOrigTextColor, "#D4D4D8"),
					a.settings.subOrigBold, a.settings.subOrigOutlineWidth, sanitizeHexColor(a.settings.subOrigOutlineColor, "#000000"))
			})
		}
		switch {
		case transText == "":
			renderMain(origText, mainSize)
		case a.settings.subTranslationMode == "仅译文":
			renderMain(transText, mainSize)
		case a.settings.subBilingualSwap:
			renderOriginal(mainSize)
			renderMain(transText, origSize)
		default:
			renderMain(transText, mainSize)
			renderOriginal(origSize)
		}
	})
}

func (a *app) renderSubtitleStatusPill(status string) {
	// TODO(mygo 1.0): .Background(s.Hex("#000000").Alpha(0.68)) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
	ui.Box().Style(s.MaxWidth(480), s.Padding(4, 12), s.Radius(6), s.Background(s.Hex("#000000").Alpha(0.68))).Children(func() {
		ui.Text(status).Style(s.FontSize(12), s.TextColor(s.Hex("#D4D4D8")))
	})
}

// translateSubtitleWarning translates known Chinese subtitle-error prefixes
// while keeping the dynamic backend error detail intact.
func translateSubtitleWarning(lang, msg string) string {
	for _, prefix := range []string{"字幕翻译失败：", "字幕翻译异常："} {
		if rest, ok := strings.CutPrefix(msg, prefix); ok {
			return i18n.T(lang, prefix) + rest
		}
	}
	return i18n.T(lang, msg)
}

// renderSubtitleTranslationWarningPill shows a non-blocking translation failure
// under the caption bubble (APTV Ch. 14.3). It never replaces the original
// subtitle line, so a provider outage still leaves readable captions on screen.
func (a *app) renderSubtitleTranslationWarningPill(msg string) {
	ui.Box().Key("pw-sub-trans-warn").Style(s.MaxWidth(480), s.Padding(3, 10), s.Radius(6), s.Background(s.RGBA(120, 53, 15, 0.86)), s.BorderWidth(1), s.BorderColor(s.RGBA(251, 191, 36, 0.55))).
		Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(5)).Children(func() {
				ui.Icon(lucide.TriangleAlert()).Style(s.FontSize(11), s.TextColor(s.Hex("#FDE68A")))
				ui.Text(translateSubtitleWarning(a.settings.language, msg)).Style(s.FontSize(11), s.TextColor(s.Hex("#FDE68A")), s.SingleLine(true))
			})
		})
}

// subtitleMediaContext builds the APTV Ch. 8.6 context block handed to a
// translation provider: channel, category and the current programme title.
func (a *app) subtitleMediaContext() subtitle.MediaContext {
	ctx := subtitle.MediaContext{}
	ch := a.activeRouteChannel()
	if ch == nil {
		ch = a.player.channel
	}
	if ch != nil {
		ctx.ChannelName = ch.Name()
		ctx.Category = ch.Group()
	}
	if cur := a.currentLiveEPGProgramme(); cur != nil {
		ctx.ProgramTitle = cur.Title
	}
	return ctx
}

// sidecarTranslationContextLines returns up to three cues immediately before
// the active one (by its index in subCues), so a provider can resolve
// pronouns and running dialogue.
func (a *app) sidecarTranslationContextLines(cueIdx int) []string {
	cues := a.player.subCues
	if cueIdx <= 0 || cueIdx >= len(cues) {
		return nil
	}
	start := max(0, cueIdx-3)
	out := make([]string, 0, cueIdx-start)
	for i := start; i < cueIdx; i++ {
		if text := strings.TrimSpace(cues[i].Text); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func nativeSubtitleRepaintDelay(playing bool, hasNext bool, pos, nextChange time.Duration, rateIdx int) time.Duration {
	if !playing || !hasNext || nextChange <= pos {
		return 0
	}
	rate := 1.0
	if rateIdx >= 0 && rateIdx < len(rateValues) {
		rate = rateValues[rateIdx]
	}
	return max(time.Millisecond, time.Duration(float64(nextChange-pos)/rate))
}

// playerSubtitleOverlayRepaint lets a test stand in for the standalone
// overlay's scheduled wake-up: the overlay calls it when a caption hold, a cue
// boundary or a translation retry comes due, so the test can rebuild its view
// as the immediate-mode frame did. It is nil in production, where the overlay
// rebuilds its own content.
var playerSubtitleOverlayRepaint func()

// renderPlayerSubtitleOverlay draws the caption overlay at pos and keeps its
// repaints scheduled in the retained engine: a caption hold, the next cue
// boundary or a translation retry rebuilds the content.
func (a *app) renderPlayerSubtitleOverlay(pos time.Duration, paintControls ...bool) {
	if a.player.subtitleMode == 0 {
		return
	}
	repaint := ui.NewSignal[uint64](0)
	var cancel func()
	schedule := func(wait time.Duration) {
		if wait <= 0 {
			return
		}
		if cancel != nil {
			cancel()
		}
		cancel = ui.Current().After(wait, func() {
			cancel = nil
			if playerSubtitleOverlayRepaint != nil {
				playerSubtitleOverlayRepaint()
				return
			}
			repaint.Set(repaint.Peek() + 1)
		})
	}
	ui.DynamicOn(func() uint64 { return repaint.Get() }, func(_ uint64) {
		ui.OnCleanup(func() {
			if cancel != nil {
				cancel()
				cancel = nil
			}
		})
		a.renderPlayerSubtitleOverlayAt(pos, paintControls, schedule)
	})
}

// renderPlayerSubtitleOverlayAt builds one repaint of the standalone overlay,
// reporting when the next repaint is due through schedule.
func (a *app) renderPlayerSubtitleOverlayAt(pos time.Duration, paintControls []bool, schedule func(time.Duration)) {
	c := ui.Current()
	ex := a.playerExtra()

	var wait time.Duration
	var origText, transText string
	offsetMs := int64(a.player.subOffsetMs)
	if len(a.player.subLiveLines) > 0 {
		finite := a.liveASROverlayFinite()
		const captionHold = 12 * time.Second
		livePos := nativeSubtitleOffsetTime(pos, -offsetMs)
		for i := len(a.player.subLiveLines) - 1; i >= 0; i-- {
			line := a.player.subLiveLines[i]
			if finite {
				if line.MediaEnd == 0 || livePos < line.MediaStart || livePos-line.MediaEnd >= captionHold {
					continue
				}
			} else if !line.Timestamp.IsZero() {
				age := nativeSubtitleOffsetTime(c.Now().Sub(line.Timestamp), -offsetMs)
				if age < 0 {
					wait = minDuration(wait, -age)
					continue
				}
				if age >= captionHold {
					break
				}
				wait = minDuration(wait, captionHold-age)
			}
			if a.settings.subTranslationMode == "仅译文" && line.Translated != "" {
				origText, transText = "", line.Translated
			} else {
				origText, transText = line.Original, line.Translated
			}
			break
		}
	}
	if origText == "" && transText == "" && len(a.player.subCues) > 0 {
		// Sorted multi-cue lookup: O(log N + k) per frame returns every active
		// cue in start-time (and input) order so overlapping dialogue stays
		// visible while scheduling repaints at each cue's start/end boundary
		// for both native and relay playback paths.
		activeIndices, nextChange, hasNext := ex.nativeSubBridge.ActiveCues(a.player.subCues, ex.subCuesGen, pos, offsetMs)
		cuePlaying := a.player.playing && !a.playerSleepProtected() && a.player.loadErr == "" && !a.activePlayerEnded()
		if cuePlaying && !a.hasNativePlayer() && a.player.video != nil && ui.Untrack(func() bool { return a.player.video.Ended() }) {
			cuePlaying = false
		}
		wait = minDuration(wait, nativeSubtitleRepaintDelay(cuePlaying, hasNext, pos, nextChange, a.player.rateIdx))
		cueIDs := ex.ensureSubCueIDs(a.player.subCues)
		reqID := a.player.loadReqID
		subGen := a.player.subGen
		transGen := a.player.subTransGen
		busyRetry := ex.nativeSubBridge.busyRetryPending &&
			ex.nativeSubBridge.transAttemptLoad == reqID &&
			ex.nativeSubBridge.transAttemptSub == subGen &&
			ex.nativeSubBridge.transAttemptGen == transGen
		ex.nativeSubBridge.syncTranslationState(reqID, subGen, transGen, a.player.lastCueAttempt, a.player.lastCueTriedAt)
		ex.nativeSubBridge.busyRetryPending = false
		if len(activeIndices) == 0 {
			ex.nativeSubBridge.setLastActiveCueIDs(nil)
			ex.subTransError = ""
		} else {
			activeIDs := make([]uint64, len(activeIndices))
			for i, idx := range activeIndices {
				id := cueIDs[idx]
				activeIDs[i] = id
				if a.player.subCues[idx].Translated != "" {
					ex.nativeSubBridge.clearCueTranslationError(id)
				}
			}
			ex.nativeSubBridge.setLastActiveCueIDs(activeIDs)
			ex.subTransError = ex.nativeSubBridge.activeCueTranslationError(activeIDs)
			origText, transText = joinActiveSubtitleCues(a.player.subCues, activeIndices, a.settings.subTranslationMode == "仅译文")
			if a.cueTranslationEnabled() && a.subTranslator != nil && a.hasDispatcher() {
				now := time.Now()
				ex.nativeSubBridge.pruneCueTranslationAttempts(now)
				tr := a.subTranslator
				inFlight := ex.currentSubCueInFlight()
				localAvail := maxCueTranslationInFlight - int(inFlight.Load())
				trAvail := tr.AvailableCapacity()
				budget := min(localAvail, trAvail)
				var mediaCtx subtitle.MediaContext
				mediaCtxReady := false
				deferredForCapacity := false
				hasUntranslated := false
				for i, idx := range activeIndices {
					cueIdx := idx
					cueID := activeIDs[i]
					cue := a.player.subCues[cueIdx]
					if cue.Translated != "" || cue.Text == "" {
						continue
					}
					hasUntranslated = true
					if !ex.nativeSubBridge.canAttemptCueTranslation(cueID, cue, now, a.player.lastCueAttempt, a.player.lastCueTriedAt) {
						continue
					}
					if budget <= 0 {
						deferredForCapacity = true
						break
					}
					budget--
					ex.nativeSubBridge.markCueTranslationInFlight(reqID, subGen, transGen, cueID)
					inFlight.Add(1)
					a.player.lastCueAttempt = cue
					a.player.lastCueTriedAt = now
					if !mediaCtxReady {
						// APTV Ch. 8.6: carry the channel/category/programme context and the
						// preceding dialogue so the provider can disambiguate the line.
						mediaCtx = a.subtitleMediaContext()
						mediaCtxReady = true
					}
					textCopy := cue.Text
					cueStart := cue.Start
					ctxLines := a.sidecarTranslationContextLines(cueIdx)
					go func() {
						released := false
						releaseInFlight := func() {
							if !released {
								released = true
								releasePlayerCueTranslationWorker(inFlight)
							}
						}
						defer releaseInFlight()
						ctx, cancel := context.WithTimeout(a.baseContext(), 8*time.Second)
						defer cancel()
						res, err := translateSubtitleCueFn(ctx, tr, textCopy, ctxLines, mediaCtx)
						cancel()
						// Release the in-flight slot strictly before queuing the UI
						// callback so the render triggered by dispatchTo never sees
						// this worker's slot still occupied and skips its busy timer.
						releaseInFlight()
						if err != nil {
							busy := errors.Is(err, subtitle.ErrTranslationBusy)
							// APTV Ch. 14.3: a failed sidecar translation must surface next
							// to the untranslated original instead of being discarded.
							// ErrTranslationBusy leaves the cue eligible without cooldown.
							a.dispatchUI(changePlayerCaptions, func() {
								if a.player.loadReqID != reqID || a.player.subGen != subGen || a.player.subTransGen != transGen {
									return
								}
								ex := a.playerExtra()
								ex.nativeSubBridge.clearCueTranslationInFlight(cueID)
								if busy {
									ex.nativeSubBridge.clearCueTranslationCooldown(cueID)
									if ex.nativeSubBridge.lastAttemptCueID == cueID &&
										len(ex.nativeSubBridge.transInFlight) == 0 &&
										len(ex.nativeSubBridge.transAttempts) == 0 &&
										len(ex.nativeSubBridge.transErrors) == 0 {
										a.player.lastCueAttempt = subtitle.Cue{}
										a.player.lastCueTriedAt = time.Time{}
										ex.nativeSubBridge.lastAttemptCueID = 0
									}
									ex.nativeSubBridge.busyRetryPending = true
									return
								}
								ex.nativeSubBridge.recordCueTranslationCooldown(reqID, subGen, transGen, cueID, time.Now())
								if a.settings.validateTranslation {
									ids := ex.ensureSubCueIDs(a.player.subCues)
									if findCueIndexByID(a.player.subCues, ids, cueIdx, cueID, cueStart) >= 0 {
										msg := i18n.T(a.settings.language, "字幕翻译失败：") + err.Error()
										ex.nativeSubBridge.recordCueTranslationError(reqID, subGen, transGen, cueID, msg)
										ex.subTransError = ex.nativeSubBridge.activeCueTranslationError(ex.nativeSubBridge.lastActiveIDs)
									}
								}
							})
							return
						}
						a.dispatchUI(changePlayerCaptions, func() {
							if a.player.loadReqID != reqID || a.player.subGen != subGen || a.player.subTransGen != transGen {
								return
							}
							ex := a.playerExtra()
							ex.nativeSubBridge.clearCueTranslationInFlight(cueID)
							if res == "" {
								ex.nativeSubBridge.recordCueTranslationCooldown(reqID, subGen, transGen, cueID, time.Now())
								return
							}
							ex.nativeSubBridge.clearCueTranslationCooldown(cueID)
							ex.nativeSubBridge.clearCueTranslationError(cueID)
							ids := ex.ensureSubCueIDs(a.player.subCues)
							if targetIdx := findCueIndexByID(a.player.subCues, ids, cueIdx, cueID, cueStart); targetIdx >= 0 {
								a.player.subCues[targetIdx].Translated = res
							}
							ex.subTransError = ex.nativeSubBridge.activeCueTranslationError(ex.nativeSubBridge.lastActiveIDs)
						})
					}()
				}
				if (deferredForCapacity || (busyRetry && hasUntranslated)) && inFlight.Load() == 0 && !a.playerSleepProtected() {
					wait = minDuration(wait, 250*time.Millisecond)
				}
			}
		}
	}

	translationError := ""
	if a.settings.validateTranslation {
		translationError = ex.subTransError
	}
	schedule(wait)
	if origText == "" && transText == "" && a.player.subStatus == "" && translationError == "" {
		return
	}

	winSize := c.Size().Peek()
	winW, winH := winSize.Width, winSize.Height
	controlsVisible := !ex.chrome.hidden
	if len(paintControls) > 0 {
		controlsVisible = paintControls[0]
	}
	bottomOffset := float32(24)
	switch {
	case a.player.volumePopoverOpen || (controlsVisible && winW >= 420):
		bottomOffset = 98
	case controlsVisible:
		bottomOffset = 68
	}
	leftInset, rightInset := float32(24), float32(24)
	if a.player.drawerOpen {
		drawerW, drawerRight := playerDrawerGeometry(c.TitleBar().Peek())
		rightInset = drawerW + drawerRight + 10
		leftInset = 12
	}
	renderCaptions := func() {
		if origText == "" && transText == "" && a.player.subStatus != "" {
			a.renderSubtitleStatusPill(a.player.subStatus)
			return
		}
		a.renderSubtitleBubble(origText, transText)
		if translationError != "" {
			a.renderSubtitleTranslationWarningPill(translationError)
		}
	}
	// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
	if a.floatingSubtitlesActive() {
		// Weight the space above and below the actual caption height so the
		// whole bubble stays above the dock even with large or wrapped text.
		cx, cy := a.floatingSubtitleCenter()
		width := max(0, winW-leftInset-rightInset)
		dx := float32(cx)*winW - leftInset - width/2
		maxDX := max(float32(0), width/2-120)
		dx = min(maxDX, max(-maxDX, dx))
		vertical := min(1, float32(cy)*winH/max(1, winH-bottomOffset))
		ui.Column().Key("pw-sub-overlay").Style(s.Position(s.Absolute), s.Top(0), s.Left(leftInset), s.Right(rightInset), s.Bottom(bottomOffset), s.Align(s.Center)).PassThrough(true).Children(func() {
			// TODO(mygo 1.0): .Grow(vertical) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Grow(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Box().Style(s.Grow(vertical))
			// TODO(mygo 1.0): .MaxWidth(width - 2*float32(math.Abs(float64(dx)))) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.MaxWidth(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			// TODO(mygo 1.0): transforms are attributes in 1.0 (s.X, s.Y, s.Scale, s.Rotate…, or s.Pose(s.Transform{…})), animated with ui.Animate(…); ui.Transforms([]s.Transform{…}) composes them in the order given, as the calls did
			ui.Column().Style(s.MaxWidth(width-2*float32(math.Abs(float64(dx)))), s.Align(s.Center), s.Gap(4)).Style(s.Translate(dx, 0)).
				Children(renderCaptions)
			// TODO(mygo 1.0): .Grow(1 - vertical) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Grow(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Box().Style(s.Grow(1 - vertical))
		})
	} else {
		ui.Column().Key("pw-sub-overlay").Style(s.Position(s.Absolute), s.Bottom(bottomOffset), s.Left(leftInset), s.Right(rightInset), s.Align(s.Center), s.Gap(4)).PassThrough(true).Children(renderCaptions)
	}
}

// shieldPlayerChrome makes a chrome container take primary presses so a click
// on its padding never reaches the canvas behind it. The canvas context menu is
// attached to the picture surface alone, so a secondary press on chrome finds
// no menu to open.
func shieldPlayerChrome(el ui.Element) ui.Element {
	return el.OnPress(func(bool) {})
}

// fusionCalSignals returns the calibration overlay's bindings, creating them
// from the current model on first use.
func (a *app) fusionCalSignals() (draft *ui.Signal[int], drift *ui.Signal[int], err *ui.Signal[string]) {
	ex := a.playerExtra()
	if ex.fusionCalDraftSig == nil {
		ex.fusionCalDraftSig = ui.NewSignal(ex.fusionCalDraftMs)
		ex.fusionDriftSig = ui.NewSignal(ex.fusionDriftMs)
		ex.fusionCalErrSig = ui.NewSignal(ex.fusionCalSaveErr)
	}
	return ex.fusionCalDraftSig, ex.fusionDriftSig, ex.fusionCalErrSig
}

// syncFusionCalSignals republishes the calibration draft, drift and error.
func (a *app) syncFusionCalSignals() {
	ex := a.playerExtra()
	draft, drift, errSig := a.fusionCalSignals()
	if draft.Peek() != ex.fusionCalDraftMs {
		draft.Set(ex.fusionCalDraftMs)
	}
	if drift.Peek() != ex.fusionDriftMs {
		drift.Set(ex.fusionDriftMs)
	}
	if errSig.Peek() != ex.fusionCalSaveErr {
		errSig.Set(ex.fusionCalSaveErr)
	}
}

func (a *app) renderFusionCalibrationOverlay() {
	c := ui.Current()
	ex := a.playerExtra()
	if !ex.fusionCalOpen || !isSplitFusionChannel(a.activeRouteChannel()) {
		return
	}
	tr := i18n.Translator(a.settings.language)
	draftSig, driftSig, errSig := a.fusionCalSignals()
	winW := c.Size().Peek().Width
	cardW := float32(430)
	if winW > 0 && winW < 560 {
		cardW = max(280, winW-32)
	}
	// The 42% black backdrop is deliberate: it is not pass-through, so a click
	// on the dock or the drawer behind the card cannot move playback while the
	// user is calibrating.
	shieldPlayerChrome(ui.Box().Key("pw-fusion-cal")).KeepFocus().Style(s.Position(s.Absolute), s.Top(0), s.Left(0), s.Right(0), s.Bottom(0), s.Align(s.Center), s.Justify(s.Center), s.Background(s.RGBA(0, 0, 0, 0.42))).Children(func() {
		ui.Column().Style(s.Width(cardW), s.Radius(18), s.Padding(16, 18), s.Gap(9), s.Background(s.RGBA(12, 16, 24, 0.94)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.18))).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Icon(lucide.SlidersHorizontal()).Style(s.FontSize(16), s.TextColor(aptvCoral))
				ui.Text(tr("音画同步校准 (FusionSync)")).Style(s.FontSize(14), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
			})
			// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
			ui.Show(func() bool { return errSig.Get() != "" }, func() {
				ui.Text(func() string { return errSig.Get() }).Style(s.FontSize(12), s.TextColor(aptvCoral))
			})
			ui.Text(func() string {
				return i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), player.FormatCalibrationOffset(draftSig.Get()))
			}).Style(s.FontSize(20), s.FontWeight(700), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
			// Measured drift, classified exactly as the Info drawer does. The
			// draft and drift are bound signals, so ←/→ or -100/+100/归零 update
			// the label immediately while the overlay stays mounted.
			ui.Text(func() string {
				draft := draftSig.Get()
				driftMs := time.Duration(driftSig.Get()) * time.Millisecond
				driftKind := player.FusionDriftUncalibrated
				if f := a.player.fusionEngine; f != nil {
					driftKind = player.ClassifyFusionDrift(f.Holding(), driftMs, draft, f.DriftThreshold())
				} else if draft != 0 && driftMs == 0 {
					driftKind = player.FusionDriftSynced
				}
				return player.FormatFusionDriftLabel(driftKind, driftMs, draft, tr)
			}).Style(s.FontSize(11.5), s.TextColor(s.RGBA(255, 255, 255, 0.72)))
			ui.Text(tr("左画面快按 → 键，右画面快按 ← 键")).Style(s.FontSize(12), s.TextColor(s.RGBA(255, 255, 255, 0.82)))
			ui.Text(tr("短按 100ms 精调 · 长按加速 · 回车保存")).Style(s.FontSize(11), s.TextColor(s.RGBA(255, 255, 255, 0.62)))
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
				// TODO(mygo 1.0): c.Key is gone: give an element its key with .Key(k), and keyed rows with ui.For
				action.Button("-100", action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Key("pw-fusion-cal-minus").OnClick(func() {
					a.applyFusionCalibrationStep(-fusionCalStepMs, c.Now())

				})
				action.Button("+100", action.ButtonProps{
					Variant: action.Default,
					Size:    theme.Small,
				}).Key("pw-fusion-cal-plus").OnClick(func() {
					a.applyFusionCalibrationStep(fusionCalStepMs, c.Now())

				})
				resetBtn := action.Button(tr("归零"), action.ButtonProps{
					Variant: action.Filled,
					Size:    theme.Small,
				}).Key("pw-fusion-cal-reset").Disabled(func() bool {
					return draftSig.Get() == 0 && errSig.Get() == ""
				})
				resetBtn.OnClick(func() {
					ex.fusionCalDraftMs = 0
					ex.fusionCalSaveErr = ""
					a.player.audioOffsetM = 0
					a.applyPlayerAudioOffset(true)
					a.syncFusionCalSignals()
					a.publishUI(changePlayerChrome)

				})
				action.Button(tr("取消 (Esc)"), action.ButtonProps{
					Variant: action.Text,
					Size:    theme.Small,
				}).Key("pw-fusion-cal-cancel").OnClick(func() {
					a.cancelFusionCalibrationOverlay()

				})
				// TODO(mygo 1.0): playerCinemaBluePill no longer takes a context: give the key to the element it makes with .Key
				playerCinemaBluePill(tr("保存 (Enter)"), true, false, nil).OnClick(func() {
					a.saveFusionCalibrationOverlay()
				})
			})
		})
	})
}

func (a *app) renderSubtitleAdjustBar() {
	c := ui.Current()
	tr := i18n.Translator(a.settings.language)
	winW := c.Size().Peek().Width
	ui.Box().Style(s.Position(s.Absolute), s.Bottom(124), s.Left(12), s.Right(12), s.Align(s.Center), s.Justify(s.Center)).PassThrough(true).Children(func() {
		shieldPlayerChrome(ui.Row().Key("pw-sub-adjust")).KeepFocus().Style(s.MaxWidth(s.Percent(100)), s.MinHeight(40), s.Radius(20), s.Padding(3, 6), s.Align(s.Center), s.Justify(s.Center), s.Gap(2), s.Wrap(true), s.Background(s.RGBA(14, 18, 26, 0.88)), s.BorderWidth(1), s.BorderColor(s.RGBA(255, 255, 255, 0.12))).Children(func() {
			// The caption nudge cluster is a directional control, not prose: its
			// ArrowLeft/ArrowRight buttons must keep the physical order they act in,
			// so an Arabic (RTL) window never shows a left arrow that moves the
			// caption right. Direction is pinned before the children are built.
			ui.Row().Key("pw-sub-adjust-dpad").Style(s.Direction(s.Horizontal)).Direction(ui.LeftToRight).Style(s.Align(s.Center), s.NoShrink(true)).Children(func() {
				playerPolishGlassIcon("", lucide.ArrowLeft(), tr("左移字幕"), false).OnClick(func() {
					a.nudgeFloatingSubtitleCenter(-0.03, 0)
				})
				playerPolishGlassIcon("", lucide.ArrowUp(), tr("上移字幕"), false).OnClick(func() {
					a.nudgeFloatingSubtitleCenter(0, -0.03)
				})
				playerPolishGlassIcon("", lucide.ArrowDown(), tr("下移字幕"), false).OnClick(func() {
					a.nudgeFloatingSubtitleCenter(0, 0.03)
				})
				playerPolishGlassIcon("", lucide.ArrowRight(), tr("右移字幕"), false).OnClick(func() {
					a.nudgeFloatingSubtitleCenter(0.03, 0)
				})
			})
			ui.Box().Style(s.Width(1), s.Height(18), s.NoShrink(true), s.Background(s.RGBA(255, 255, 255, 0.18)))
			// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
			if winW >= 680 {
				ui.Text(tr("方向键微调 · Enter 保存 · Esc 取消")).Style(s.FontSize(10.5), s.TextColor(s.RGBA(255, 255, 255, 0.72)), s.Shrink(1), s.MinWidth(0), s.SingleLine(true))
			}
			// TODO(mygo 1.0): c.Key is gone: give an element its key with .Key(k), and keyed rows with ui.For
			action.Button(tr("重置位置"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Key("pw-sub-adjust-reset").OnClick(func() {
				a.resetFloatingSubtitlePosition()

			})
			// TODO(mygo 1.0): playerCinemaBluePill no longer takes a context: give the key to the element it makes with .Key
			playerCinemaBluePill(tr("保存"), true, false, nil).OnClick(func() {
				a.saveSubtitlePositionAdjust()
			})
			action.Button(tr("取消"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Key("pw-sub-adjust-cancel").OnClick(func() {
				a.cancelSubtitlePositionAdjust()

			})
		})
	})
}

func (a *app) renderPlayerInfoDrawer() {
	a.renderPlayerInfoBody(false)
}

func (a *app) renderPlayerInfoBody(standalone bool) {
	a.renderPlayerInfoBodyLang(standalone, i18n.ResolveLanguage(a.settings.language))
}

func (a *app) renderPlayerInfoBodyLang(standalone bool, lang i18n.Lang) {
	c := ui.Current()
	tk := lobeTokens()
	tr := func(key string) string { return i18n.TForLang(lang, key) }
	attached := a.activePlayerAttached()
	// 播放内核 names the engine; 解码方式 only says hardware or software decode.
	// The two are separate rows, so neither repeats the other (AUDIT-3).
	engineStr := nativePlaybackEngineName()
	decodeMode := tr("加载中...")
	if a.hasNativePlayer() {
		decodeMode = tr("软解")
		if a.player.nativeSnap.HardwareDecode {
			decodeMode = tr("硬解")
		}
		if name := nativePlayerEngineDisplayName(a.player.nativeSnap.ActiveEngine); name != "" {
			engineStr = name
		}
	} else if attached {
		decodeMode = tr("软解")
		if a.settings.hardwareDecode && (a.player.relaySess == nil || !a.player.relaySess.TranscodesVideo) {
			decodeMode = tr("硬解")
		}
		if a.player.relaySess != nil && a.player.relaySess.RelayMode == "ffmpeg-hls" {
			engineStr = "FFmpeg HLS"
		}
	}

	resStr := "--"
	resCompact := ""
	if attached {
		if w, h := a.activePlayerSize(); w > 0 && h > 0 {
			resStr = fmt.Sprintf("%d × %d", w, h)
			resCompact = fmt.Sprintf("%dx%d", w, h)
		}
	}
	fpsStr := "--"
	fpsPill := ""
	bitrateStr := "--"
	videoCodecStr := "--"
	audioCodecStr := "--"
	audioLayoutStr := formatAPTVAudioLayout(a.player.metrics, tr)
	audioChannelsStr := "--"
	audioSampleRateStr := "--"
	dynamicRangeStr := ""
	if m := a.player.metrics; m != nil {
		if resStr == "--" && m.Width > 0 && m.Height > 0 {
			resStr = fmt.Sprintf("%d × %d", m.Width, m.Height)
			resCompact = fmt.Sprintf("%dx%d", m.Width, m.Height)
		}
		if m.FPS > 0 {
			fpsStr = fmt.Sprintf("%.2f FPS", m.FPS)
			fpsPill = fpsStr
		}
		if m.VideoBitrate > 0 {
			bitrateStr = player.FormatVideoBitrate(m.VideoBitrate)
		}
		if m.VideoCodec != "" {
			if codec := player.NormalizeCodecDisplay(m.VideoCodec); codec != "" {
				videoCodecStr = codec
			} else {
				videoCodecStr = strings.ToUpper(m.VideoCodec)
			}
		}
		if m.AudioCodec != "" {
			audioCodecStr = strings.ToUpper(m.AudioCodec)
		}
		if m.AudioChannels > 0 {
			audioChannelsStr = strconv.Itoa(m.AudioChannels)
		}
		if m.AudioSampleRate > 0 {
			audioSampleRateStr = fmt.Sprintf("%.2f kHz", float64(m.AudioSampleRate)/1000.0)
		}
		dynamicRangeStr = player.FormatDynamicRangeBadge(player.DynamicRangeKind(m.DynamicRange))
	}
	if a.hasNativePlayer() {
		// The backend's smoothed live estimate supersedes the probe's seed.
		if bps := a.playerExtra().displayBitrateBps; bps > 0 {
			bitrateStr = player.FormatVideoBitrate(bps)
		}
	}
	speedStr := "--"
	if attached && !a.player.isLocalFile && (a.player.relaySess != nil || a.hasNativePlayer()) {
		speedStr = a.playerExtra().networkSpeedReadout(a.currentPlayerDisplaySpeedBps(c.Now()))
	}

	rowPadV := float32(6)
	if standalone {
		rowPadV = 9
	}
	renderGroupedRows := func(title string, rows [][2]string) {
		ui.Column().Style(s.Width(s.Fill), s.Gap(5)).Children(func() {
			// TODO(mygo 1.0): .TextColor(tk.TextSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(title).Style(s.FontSize(12), s.FontWeight(600), s.TextColor(tk.TextSecondary))
			// TODO(mygo 1.0): .Background(tk.BgContainer) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			// TODO(mygo 1.0): .Border(tk.BorderSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Border(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Column().Style(s.Width(s.Fill), s.Radius(12), s.Background(tk.BgContainer), s.BorderWidth(1), s.BorderColor(tk.BorderSecondary)).Children(func() {
				for i, r := range rows {
					if i > 0 {
						// TODO(mygo 1.0): .Background(tk.BorderSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Box().Style(s.Width(s.Fill), s.Height(1), s.Padding(0, 12), s.Background(tk.BorderSecondary))
					}
					ui.Row().Style(s.Width(s.Fill), s.Padding(rowPadV, 12), s.Align(s.Center), s.Gap(12)).Children(func() {
						// TODO(mygo 1.0): .TextColor(tk.Text) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Text(r[0]).Style(s.FontSize(12), s.TextColor(tk.Text), s.Grow(1), s.NoShrink(true))
						// TODO(mygo 1.0): .TextColor(tk.TextSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Text(r[1]).Style(s.FontSize(12), s.TextColor(tk.TextSecondary), s.MinWidth(0), s.Shrink(1), s.SingleLine(true))
					})
				}
			})
		})
	}

	renderAudioDelayControls := func() {
		ch := a.activeRouteChannel()
		if ch == nil {
			return
		}
		splitFusion := isSplitFusionChannel(ch)
		ui.Column().Style(s.Width(s.Fill), s.Gap(5)).Children(func() {
			title := tr("音频延迟 (ms)")
			if splitFusion {
				title = tr("音画同步校准 (FusionSync)")
			}
			// TODO(mygo 1.0): .TextColor(tk.TextSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(title).Style(s.FontSize(12), s.FontWeight(600), s.TextColor(tk.TextSecondary))
			controls := ui.Column().Style(s.Width(s.Fill), s.Gap(7))
			if splitFusion {
				// TODO(mygo 1.0): .Padding is an attribute now: put s.Padding(…) in the element's Style, given a signal or a function of the state
				// TODO(mygo 1.0): .Border is an attribute now: put s.Border(…) in the element's Style, given a signal or a function of the state
				// TODO(mygo 1.0): .Background is an attribute now: put s.Background(…) in the element's Style, given a signal or a function of the state
				// TODO(mygo 1.0): .Radius is an attribute now: put s.Radius(…) in the element's Style, given a signal or a function of the state
				controls.Style(s.Radius(12)).Style(s.Background(tk.BgContainer)).Style(s.BorderWidth(1), s.BorderColor(tk.BorderSecondary)).Style(s.Padding(9, 12))
			}
			controls.Children(func() {
				effOffset := a.player.audioOffsetM
				if a.settings.homePodMode {
					effOffset -= player.HomePodAudioDelayCompensationMs
				}
				offsetLabel := i18n.IsolateDisplayLTR(lang, player.FormatCalibrationOffset(a.player.audioOffsetM))
				if a.settings.homePodMode {
					offsetLabel += fmt.Sprintf(tr("（含 HomePod -200ms，合计 %d ms）"), effOffset)
				}
				// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(offsetLabel).Style(s.FontSize(11.5), s.TextColor(tk.TextDescription))
				if splitFusion {
					driftMs := time.Duration(a.playerExtra().fusionDriftMs) * time.Millisecond
					driftKind := player.FusionDriftUncalibrated
					if f := a.player.fusionEngine; f != nil {
						driftKind = player.ClassifyFusionDrift(f.Holding(), driftMs, a.player.audioOffsetM, f.DriftThreshold())
					} else if a.player.audioOffsetM != 0 && driftMs == 0 {
						driftKind = player.FusionDriftSynced
					}
					// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(player.FormatFusionDriftLabel(driftKind, driftMs, a.player.audioOffsetM, tr)).Style(s.FontSize(11), s.TextColor(tk.TextDescription))
				}
				if message := a.playerExtra().fusionCalSaveErr; message != "" {
					// TODO(mygo 1.0): .TextColor(tk.Error) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(message).Style(s.FontSize(12), s.TextColor(tk.Error))
				}
				adjustOffset := func(delta int) {
					a.player.audioOffsetM = clampFusionAudioOffsetMs(a.player.audioOffsetM + delta)
					a.saveFusionCalibrationOffset()
					a.applyPlayerAudioOffset(true)
					a.playerExtra().gestureOSD.ShowAudioDelay(c.Now(), a.player.audioOffsetM, a.settings.language)
					// Republish so the Info companion (and the drawer) rebuild
					// the offset label and the reset button's state.
					a.publishUI(changePlayerChrome)
				}
				ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Wrap(true)).Children(func() {
					// TODO(mygo 1.0): c.Key is gone: give an element its key with .Key(k), and keyed rows with ui.For
					action.Button("-100", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("sync-minus").OnClick(func() {
						adjustOffset(-100)

					})
					action.Button("-25", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("sync-minus-25").OnClick(func() {
						adjustOffset(-25)

					})
					resetBtn := action.Button(tr("归零"), action.ButtonProps{
						Variant: action.Filled,
						Size:    theme.Small,
					}).Key("sync-reset").Disabled(a.player.audioOffsetM == 0 && a.playerExtra().fusionCalSaveErr == "")
					resetBtn.OnClick(func() {
						a.player.audioOffsetM = 0
						a.saveFusionCalibrationOffset()
						a.applyPlayerAudioOffset(true)
						a.playerExtra().gestureOSD.ShowAudioDelay(c.Now(), 0, a.settings.language)
						a.publishUI(changePlayerChrome)

					})
					action.Button("+25", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("sync-plus-25").OnClick(func() {
						adjustOffset(25)

					})
					action.Button("+100", action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("sync-plus").OnClick(func() {
						adjustOffset(100)

					})
				})
			})
		})
	}

	ui.Column().Style(s.Width(s.Fill), s.Gap(10)).Children(func() {
		// Centered APTV capability pill row (matching 26-player-info.png).
		var pills []string
		if resCompact != "" {
			pills = append(pills, i18n.IsolateDisplayLTR(lang, resCompact))
		}
		if fpsPill != "" {
			pills = append(pills, i18n.IsolateDisplayLTR(lang, fpsPill))
		}
		if audioLayoutStr != "" {
			pills = append(pills, audioLayoutStr)
		}
		if attached {
			pills = append(pills, engineStr)
		}
		if a.hasNativePlayer() {
			if dropped := formatDroppedFramesBadge(a.player.nativeSnap.DroppedFrames, tr); dropped != "" {
				pills = append(pills, dropped)
			}
		}
		if len(pills) > 0 {
			pillBg := s.Hex("#52525B")
			if tk.Dark {
				pillBg = s.Hex("#3F3F46")
			}
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
				for _, p := range pills {
					ui.Box().Style(s.Padding(3, 8), s.Radius(6), s.Background(pillBg)).Children(func() {
						ui.Text(p).Style(s.FontSize(11), s.FontWeight(600), s.TextColor(s.Hex("#FFFFFF")), s.SingleLine(true))
					})
				}
			})
		}

		videoRows := [][2]string{
			{tr("分辨率"), i18n.IsolateDisplayLTR(lang, resStr)},
			{tr("编码格式"), videoCodecStr},
			{tr("码率"), bitrateStr},
			{tr("帧率"), i18n.IsolateDisplayLTR(lang, fpsStr)},
		}
		if dynamicRangeStr != "" {
			videoRows = append(videoRows, [2]string{tr("动态范围"), dynamicRangeStr})
		}
		renderGroupedRows(tr("视频信息")+" 1", videoRows)

		if !standalone {
			renderAudioDelayControls()
		}

		audioRows := [][2]string{
			{tr("编码格式"), audioCodecStr},
		}
		if audioLayoutStr == "" {
			audioRows = append(audioRows, [2]string{tr("声道数"), audioChannelsStr})
		}
		audioRows = append(audioRows, [2]string{tr("采样率"), audioSampleRateStr})
		if audioLayoutStr != "" {
			audioRows = append(audioRows, [2]string{tr("声道"), audioLayoutStr})
		}
		renderGroupedRows(tr("音频信息")+" 1", audioRows)

		renderGroupedRows(tr("传输与线路"), [][2]string{
			{tr("实时网速"), speedStr},
			{tr("播放内核"), engineStr},
			{tr("解码方式"), decodeMode},
			{tr("当前线路"), fmt.Sprintf("%d / %d", a.player.activeRoute+1, max(1, len(a.currentPlayerRoutes())))},
		})

		// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
		if a.player.metrics != nil && len(a.player.metrics.AudioTracks) > 0 {
			ui.Column().Style(s.Width(s.Fill), s.Gap(5)).Children(func() {
				// TODO(mygo 1.0): .TextColor(tk.TextSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(tr("音频轨道")).Style(s.FontSize(12), s.FontWeight(600), s.TextColor(tk.TextSecondary))
				// TODO(mygo 1.0): .Background(tk.BgContainer) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				// TODO(mygo 1.0): .Border(tk.BorderSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Border(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Column().Style(s.Width(s.Fill), s.Radius(12), s.Background(tk.BgContainer), s.BorderWidth(1), s.BorderColor(tk.BorderSecondary), s.Padding(9, 12), s.Gap(6)).Children(func() {
					for i := range a.player.metrics.AudioTracks {
						trackName := a.playerAudioTrackLabel(a.player.metrics, i, tr("音轨"))
						row := ui.ButtonBase().Key("info-audio-track-"+strconv.Itoa(i)).Style(s.Direction(s.Horizontal), s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Padding(3, 4), s.Radius(6), s.Cursor(s.CursorPointer),
							s.Pressed(s.Background(tk.FillSecondary)),
							s.Hover(s.Background(tk.FillTertiary))).Label(trackName)
						row.Children(func() {
							// TODO(mygo 1.0): .TextColor(tk.Text) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
							ui.Text(trackName).Style(s.FontSize(12), s.TextColor(tk.Text), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
							if i == a.player.audioTrackIdx {
								lobeTag(tr("当前"), display.TagInfo, display.TagFilled)
							}
						})
						// TODO(mygo 1.0): Clicked() is gone: run the code in .OnClick(func() { … })
						row.OnClick(func() {
							if i != a.player.audioTrackIdx {
								a.selectPlayerAudioTrack(i)
								// Republish so the Info companion's "当前" tag
								// follows the choice even without a snapshot.
								a.publishUI(changePlayerChrome)
							}
						})
					}
				})
			})
		}

		if standalone {
			renderAudioDelayControls()
		}
	})
}

// cachedEPGDays returns the EPG date-calendar strip, per-programme effective stop
// times and the programme indices bucketed by local day, rebuilding them only when
// the lookup result, its size, the UI language or the current day changes. All are
// pure functions of the guide, so caching them removes a full guide rescan from
// every drawer frame: redraws iterate only the selected day's bucket.
func (a *app) cachedEPGDays(todayKey string, lang i18n.Lang, tr func(string) string) ([]epgDayMeta, []time.Time, map[string][]int) {
	res := a.player.epgResult
	if res == nil {
		return nil, nil, nil
	}
	ex := a.playerExtra()
	if ex.epgCacheResult == res && ex.epgCacheLen == len(res.Programs) &&
		ex.epgCacheLang == lang && ex.epgCacheZone == time.Local && ex.epgCacheToday == todayKey &&
		ex.epgDays != nil && ex.epgDayBuckets != nil {
		return ex.epgDays, ex.epgEffStops, ex.epgDayBuckets
	}

	progs := res.Programs
	effStops := make([]time.Time, len(progs))
	var curGroupStart, nextGroupStart time.Time
	for i := len(progs) - 1; i >= 0; i-- {
		st := progs[i].Start
		if !st.IsZero() && (curGroupStart.IsZero() || !st.Equal(curGroupStart)) {
			nextGroupStart = curGroupStart
			curGroupStart = st
		}
		if !progs[i].Stop.IsZero() {
			effStops[i] = progs[i].Stop
		} else if !st.IsZero() && !nextGroupStart.IsZero() && nextGroupStart.After(st) {
			effStops[i] = nextGroupStart
		}
	}

	// Bucket programme indices by local day once per guide so the render pass
	// never formats every programme's date merely to filter the selected day.
	dayList := make([]epgDayMeta, 0, 8)
	buckets := make(map[string][]int, 8)
	var undated []int
	for i, prog := range progs {
		if prog.Start.IsZero() {
			undated = append(undated, i)
			continue
		}
		for day := range epg.ProgrammeCivilDays(prog.Start, effStops[i], time.Local) {
			dk := day.Format(time.DateOnly)
			if len(buckets[dk]) == 0 {
				wd := formatAPTVEPGWeekday(day.Weekday(), tr)
				if dk == todayKey {
					wd = tr("今日")
				}
				dayList = append(dayList, epgDayMeta{key: dk, dayNum: day.Format("02"), weekday: wd})
			}
			buckets[dk] = append(buckets[dk], i)
		}
	}
	if len(undated) > 0 {
		for dk, idxs := range buckets {
			buckets[dk] = mergeSortedEPGIndices(idxs, undated)
		}
	}

	ex.epgFilterKey = playerEPGFilterKey{}
	ex.epgFilteredIndices = nil
	ex.epgCacheResult = res
	ex.epgCacheLen = len(progs)
	ex.epgCacheLang = lang
	ex.epgCacheZone = time.Local
	ex.epgRowTimes = make([]epgRowTimeLabels, len(progs))
	occurrences := make(map[string]int, len(progs))
	for i, p := range progs {
		base := fmt.Sprintf("%q/%d/%q", p.ChannelID, p.Start.UnixNano(), p.Title)
		occurrence := occurrences[base]
		occurrences[base]++
		ex.epgRowTimes[i].key = base + "/" + strconv.Itoa(occurrence)
	}
	ex.epgCacheToday = todayKey
	ex.epgDays = dayList
	ex.epgEffStops = effStops
	ex.epgDayBuckets = buckets
	return dayList, effStops, buckets
}

func (a *app) selectPlayerEPGDay(key, todayKey string, hasRows, diy bool) {
	if !diy {
		// An XMLTV guide already carries every day it covers: selecting one
		// just filters in place, and the drawer must republish so the new day's
		// rows actually replace the old ones.
		a.invalidatePendingEPG()
		a.player.epgSelectedDay = key
		a.playerExtra().guideRev++
		a.publishUI(changePlayerGuide)
		return
	}
	day := playerEPGDayFromKey(key)
	today := playerEPGDayFromKey(todayKey)
	outsideBackfill := !day.IsZero() && !today.IsZero() && (day.After(today) || day.Before(today.AddDate(0, 0, -epg.MaxEPGBackfillDays)))
	ex := a.playerExtra()
	res := a.player.epgResult
	switch {
	case key == todayKey && key == ex.epgLiveDay && ex.liveEPGResult != nil && len(ex.liveEPGResult.Programs) > 0:
		a.invalidatePendingEPG()
		a.player.epgResult = ex.liveEPGResult
		ex.epgFetchedDay = ""
		a.setPlayerEPGSelectedDate(time.Time{})
	case hasRows && (key == ex.epgFetchedDay || outsideBackfill || (ex.epgFetchedDay == "" && res != nil && !res.UsedDIYP)):
		a.invalidatePendingEPG()
		a.setPlayerEPGSelectedDate(day)
	default:
		a.loadPlayerEPGForDateAsync(day, false)
	}
	a.player.epgSelectedDay = key
	a.playerExtra().guideRev++
	a.publishUI(changePlayerGuide)
}

// mergeSortedEPGIndices merges two ascending programme-index slices into one.
func mergeSortedEPGIndices(a, b []int) []int {
	if len(b) == 0 {
		return a
	}
	out := make([]int, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] <= b[j] {
			out = append(out, a[i])
			i++
			continue
		}
		out = append(out, b[j])
		j++
	}
	out = append(out, a[i:]...)
	out = append(out, b[j:]...)
	return out
}

// mergePlayerEPGDIYPDateStrip extends the guide's own day entries with today
// and the six preceding civil days, oldest first. DIYP returns one day per
// request, so a past schedule that is not in the loaded guide still needs a
// chip; guide days outside the backfill window stay reachable too.
func mergePlayerEPGDIYPDateStrip(dayList []epgDayMeta, now time.Time, tr func(string) string) []epgDayMeta {
	loc := now.Location()
	if loc == nil {
		loc = time.Local
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	merged := slices.Clone(dayList)
	seen := make(map[string]bool, len(merged)+7)
	for _, dm := range merged {
		seen[dm.key] = true
	}
	for i := 6; i >= 0; i-- {
		day := today.AddDate(0, 0, -i)
		key := day.Format("2006-01-02")
		if seen[key] {
			continue
		}
		seen[key] = true
		weekday := formatAPTVEPGWeekday(day.Weekday(), tr)
		if i == 0 {
			weekday = tr("今日")
		}
		merged = append(merged, epgDayMeta{key: key, dayNum: day.Format("02"), weekday: weekday})
	}
	slices.SortFunc(merged, func(x, y epgDayMeta) int { return strings.Compare(x.key, y.key) })
	return merged
}

// normalizePlayerEPGSelectedDay keeps the drawer on a day the strip can show,
// preferring an explicitly fetched backfill day, then today, then any day that
// actually carries programmes.
func (a *app) normalizePlayerEPGSelectedDay(dayList []epgDayMeta, dayBuckets map[string][]int, todayKey string) {
	seen := make(map[string]bool, len(dayList))
	for _, dm := range dayList {
		seen[dm.key] = true
	}
	if key := a.player.epgSelectedDay; key != "" && seen[key] {
		return
	}
	if date := a.playerEPGSelectedDate(); !date.IsZero() {
		key := date.Format("2006-01-02")
		if seen[key] || len(dayBuckets[key]) > 0 {
			a.player.epgSelectedDay = key
			return
		}
		// The pinned historical day rolled off the strip (e.g. past midnight);
		// clear it so today's live guide takes over cleanly.
		a.playerExtra().epgSelectedDate = time.Time{}
	}
	if seen[todayKey] {
		a.player.epgSelectedDay = todayKey
		return
	}
	for _, dm := range dayList {
		if len(dayBuckets[dm.key]) > 0 {
			a.player.epgSelectedDay = dm.key
			return
		}
	}
	if len(dayList) > 0 {
		a.player.epgSelectedDay = dayList[0].key
		return
	}
	a.player.epgSelectedDay = todayKey
}

// renderPlayerEPGDays renders the APTV date-calendar strip. A DIYP guide
// always offers today plus the previous six days: clicking a day the loaded
// guide already covers only filters in place, while a missing day fetches that
// civil day through LookupForDate. XMLTV guides keep their data-driven strip.
// renderPlayerEPGDays builds the date strip. tk is kept for callers that still
// pass a token snapshot, but the strip resolves its colors through theme.Style
// so a live appearance flip re-inks it.
func (a *app) renderPlayerEPGDays(tk *theme.Tokens, dayList []epgDayMeta, dayBuckets map[string][]int, todayKey string, diy bool) {
	_ = tk
	a.normalizePlayerEPGSelectedDay(dayList, dayBuckets, todayKey)
	scroll := len(dayList) > epg.MaxEPGBackfillDays
	renderDays := func() {
		row := ui.Row().Style(s.Gap(4), s.Padding(2, 0))
		if !scroll {
			// TODO(mygo 1.0): .FillWidth is an attribute now: put s.FillWidth(…) in the element's Style, given a signal or a function of the state
			row.Style(s.Width(s.Fill))
		}
		row.Children(func() {
			for _, dm := range dayList {
				selected := a.player.epgSelectedDay == dm.key
				dayBtn := ui.ButtonBase().Key("epg-day-"+dm.key).Style(s.Direction(s.Vertical), s.Padding(7, 4, 7, 4), s.Radius(12), s.Align(s.Center), s.Justify(s.Center), s.Gap(2), s.Cursor(s.CursorPointer)).Label(dm.dayNum + " " + dm.weekday)
				if scroll {
					// TODO(mygo 1.0): .Width is an attribute now: put s.Width(…) in the element's Style, given a signal or a function of the state
					dayBtn.Style(s.Width(48))
				} else {
					// TODO(mygo 1.0): .MaxWidth is an attribute now: put s.MaxWidth(…) in the element's Style, given a signal or a function of the state
					// TODO(mygo 1.0): .MinWidth is an attribute now: put s.MinWidth(…) in the element's Style, given a signal or a function of the state
					// TODO(mygo 1.0): .Grow is an attribute now: put s.Grow(…) in the element's Style, given a signal or a function of the state
					dayBtn.Style(s.Grow(1)).Style(s.MinWidth(0)).Style(s.MaxWidth(64))
				}
				numColor := func(tk *theme.Tokens) s.Color {
					if selected {
						return s.Hex("#FFFFFF")
					}
					return tk.TextHeading
				}
				subColor := func(tk *theme.Tokens) s.Color {
					if selected {
						return s.Hex("#FFFFFF")
					}
					return tk.TextDescription
				}
				if selected {
					dayBtn.Style(s.Background(s.Hex("#D11F46")))
				} else {
					dayBtn.Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Hover(s.Background(tk.FillTertiary))
					}))
				}
				dayBtn.Children(func() {
					ui.Text(dm.dayNum).Style(s.FontSize(16), s.FontWeight(700), theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.TextColor(numColor(tk))
					}), s.SingleLine(true))
					ui.Text(dm.weekday).Style(s.FontSize(11), theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.TextColor(subColor(tk))
					}), s.SingleLine(true))
				})
				dayBtn.OnClick(func() {
					a.selectPlayerEPGDay(dm.key, todayKey, len(dayBuckets[dm.key]) > 0, diy)
				})
			}
		})
	}
	if scroll {
		// Longer guides keep every date reachable in the horizontal scroller
		// without drawing an overlay scrollbar over the weekday labels.
		ui.ScrollView().Style(s.Direction(s.Horizontal), s.Overflow(s.ScrollX), s.Width(s.Fill)).Key("epg-days-scroll").Scrollbars(false).Children(renderDays)
	} else {
		renderDays()
	}
}

func (a *app) renderPlayerEPGDrawer(w *windowSignals) {
	a.renderPlayerEPGDrawerPadded(w, &a.playerExtra().epgSearchEl, 0, 0, 0, 0)
}

func (a *app) renderPlayerEPGDrawerPadded(w *windowSignals, searchEl *ui.Element, padTop, padRight, padBottom, padLeft float32) {
	if w.player.epgResult == nil {
		a.initPlayerSignals(w)
		a.watchWindowUI(w, changePlayerGuide|changePlayerChrome, func() {
			a.projectPlayerGuide(w)
		})
	}
	c := ui.Current()
	// Colors resolve through theme.Style at paint time: a live light/dark flip
	// must re-ink this retained drawer, which a token snapshot cannot do.
	lang := i18n.ResolveLanguage(a.settings.language)
	tr := func(key string) string { return i18n.TForLang(lang, key) }
	ex := a.playerExtra()
	guide := ui.Column().Key("pw-epg-guide").Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill), s.Gap(10))
	// The search field and the diagnostics placement are window-local state;
	// the guide itself is canonical and remounts with its generation.
	searchSig := ui.NewSignal(ex.epgSearchQuery)
	diagAtFooter := ui.NewSignal(false)
	// Bumped by the footer's source-details button so the rebuilt footer card
	// scrolls itself into view once; a counter keeps the build body read-only.
	revealFooterDiag := ui.NewSignal[uint64](0)
	lastFooterReveal := uint64(0)
	ui.Watch(func() string { return searchSig.Get() }, func(q, _ string) {
		if ex.epgSearchQuery != q {
			ex.epgSearchQuery = q
		}
	})
	guide.Children(func() {
		// The search field lives outside the guide's dynamic subtree so a
		// keystroke filters the rows without remounting the input itself.
		ui.Show(func() bool {
			r := w.player.epgResult.Get()
			return (r != nil && len(r.Programs) > 0) || searchSig.Get() != ""
		}, func() {
			el := field.SearchBar(searchSig, field.SearchBarProps{
				Placeholder: tr("搜索节目..."),
				Variant:     field.InputFilled,
				Size:        theme.Small,
			})
			el.Key("epg-program-search")
			// The label follows the live resolved locale, so an OS/app language
			// switch relabels the mounted search field (the input itself stays
			// outside the rows' rebuild and never blurs mid-typing).
			el.Label(func() string {
				cur := i18n.ResolveLanguage(a.settings.language)
				if w != nil && w.appearance.resolvedLang != nil {
					cur = w.appearance.resolvedLang.Get()
				}
				return i18n.TForLang(cur, "搜索节目")
			})
			if searchEl != nil {
				el.Ref(searchEl)
			}
			// Escape clears an active query and is taken; with nothing to
			// clear it goes on to the window's shortcut, which closes the
			// companion, and a key repeat is left to the window as well.
			el.OnKey(func(k ui.KeyEvent) bool {
				if k.Mods != 0 || k.Key != ui.KeyEscape || ui.Current().ShortcutRepeated() || searchSig.Peek() == "" {
					return false
				}
				searchSig.Set("")
				return true
			})
		})
		ui.DynamicOn(func() string {
			curLang := i18n.ResolveLanguage(a.settings.language)
			if w != nil && w.appearance.resolvedLang != nil {
				curLang = w.appearance.resolvedLang.Get()
			}
			// The guide's own identity is part of the key: a lookup that
			// arrives without advancing guideRev (a reconnect that replaces
			// the result in place) still rebuilds the rows.
			res := w.player.epgResult.Get()
			resLen := 0
			if res != nil {
				resLen = len(res.Programs)
			}
			// The channel/route decide catch-up eligibility and the Add to
			// Calendar target, so a channel switch rebuilds the rows too.
			chKey, route := "", 0
			if ch := w.player.channel.Get(); ch != nil {
				chKey = ch.Key()
			}
			if w.player.activeRoute != nil {
				route = w.player.activeRoute.Get()
			}
			return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%t\x00%t\x00%p\x00%d\x00%t\x00%s\x00%d", curLang, searchSig.Get(), w.player.epgSelectedDay.Get(),
				w.player.guideRev.Get(), w.player.epgLoading.Get(), diagAtFooter.Get(), res, resLen,
				a.player.epgDiagOpen, chKey, route)
		}, func(_ string) {
			lang := i18n.ResolveLanguage(a.settings.language)
			if w != nil && w.appearance.resolvedLang != nil {
				lang = w.appearance.resolvedLang.Peek()
			}
			tr := func(key string) string { return i18n.TForLang(lang, key) }
			// Catch-up eligibility belongs to the channel the key tracks: it is
			// read inside the dynamic so a channel/route switch updates the
			// 回看/拷贝/加日历 actions together with the title.
			cfg := a.findConfigByID(a.player.configID)
			activeCh := a.activeRouteChannel()
			cfgCatchup, cfgSource := catchupConfigDefaults(cfg, activeCh)
			canCatchup := activeCh != nil && player.SupportsCatchup(activeCh, cfgCatchup, cfgSource)
			hasPrograms := a.player.epgResult != nil && len(a.player.epgResult.Programs) > 0
			now := playerEPGNow()
			curProg, _ := a.currentAndNextLiveEPGAt(now)
			hasFooter := hasPrograms && curProg != nil && curProg.Title != ""
			scrolledToLive := false
			pendingScroll := -1
			// The day strip and effective stops are cached per lookup so scrolling or
			// re-rendering the EPG drawer never rescans the whole guide.
			todayKey := now.Format("2006-01-02")
			dayList, effStops, dayBuckets := a.cachedEPGDays(todayKey, lang, tr)
			// DIYP returns one civil day per request, so its drawer always offers
			// the backfill calendar (today + the previous six days); XMLTV keeps
			// its data-driven strip and behavior. A lookup that fell back to DIYP
			// on an XML-looking URL counts as DIYP for the same reason.
			diy := a.playerHasDIYPSource()
			if diy {
				dayList = mergePlayerEPGDIYPDateStrip(dayList, now, tr)
			}
			if diy || len(dayList) > 1 {
				a.normalizePlayerEPGSelectedDay(dayList, dayBuckets, todayKey)
			}
			if a.player.epgSelectedDay != todayKey {
				pendingScroll = 0
			}
			var progs []epg.Programme
			var dayIndices []int
			var filteredIndices []int
			allRows := len(dayList) <= 1 && !diy
			dayTotalCount := 0
			rowCount := 0
			searchNorm := strings.ToLower(strings.TrimSpace(searchSig.Peek()))
			if hasPrograms {
				progs = a.player.epgResult.Programs
				dayIndices = dayBuckets[a.player.epgSelectedDay]
				dayTotalCount = len(dayIndices)
				if allRows {
					dayTotalCount = len(progs)
				}
				if searchNorm != "" {
					filteredIndices = ex.filteredEPGProgrammeIndices(a.player.epgSelectedDay, progs, dayIndices, allRows, searchNorm)
					rowCount = len(filteredIndices)
				} else {
					rowCount = dayTotalCount
				}
			}
			topDiagOpen := a.player.epgDiagOpen && (!diagAtFooter.Peek() || !hasFooter)
			header := func() {
				ui.Row().Style(s.Width(s.Fill), s.NoShrink(true), s.Align(s.Center), s.Gap(6)).Children(func() {
					statusText := tr("暂未获取到该频道的节目单")
					if a.player.epgLoading {
						feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.AlignSelf(s.Center))
						statusText = tr("正在拉取 EPG...")
					} else if hasPrograms && searchNorm != "" {
						statusText = fmt.Sprintf(tr("找到 %d / %d 档节目"), rowCount, dayTotalCount)
					} else if hasPrograms {
						statusText = fmt.Sprintf(tr("共 %d 档节目"), len(a.player.epgResult.Programs))
					}
					// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(statusText).Style(s.FontSize(12), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }), s.Grow(1), s.MinWidth(0))
					// TODO(mygo 1.0): c.Key is gone: give an element its key with .Key(k), and keyed rows with ui.For
					action.Button(tr("刷新"), action.ButtonProps{
						Variant: action.Filled,
						Size:    theme.Small,
					}).Key("epg-refresh-btn").Disabled(a.player.epgLoading).OnClick(func() {
						// Refresh the day being viewed: a DIYP backfill date must not
						// silently jump back to today.
						a.loadPlayerEPGForDateAsync(a.playerEPGSelectedDate(), true)

					})
					action.Button(tr("诊断"), action.ButtonProps{
						Variant: action.Text,
						Size:    theme.Small,
					}).Key("epg-diag-btn").OnClick(func() {
						a.player.epgDiagOpen = !a.player.epgDiagOpen || diagAtFooter.Peek()
						diagAtFooter.Set(false)
						if a.player.epgDiagOpen {
							pendingScroll = 0
						}
						a.playerExtra().guideRev++
						a.publishUI(changePlayerGuide)

					})
				})

				if diy || len(dayList) > 1 {
					a.renderPlayerEPGDays(lobeTokens(), dayList, dayBuckets, todayKey, diy)
				}

			}
			_ = scrolledToLive
			// Keep status/refresh/diagnostics controls and the date strip fixed
			// above the scrollable list so the vertical scrollbar never overlaps
			// the top-right actions or the rightmost day pill.
			headerWrap := ui.Column().Style(s.Width(s.Fill), s.NoShrink(true), s.Gap(10))
			if padTop > 0 || padRight > 0 || padLeft > 0 {
				// TODO(mygo 1.0): .Padding is an attribute now: put s.Padding(…) in the element's Style, given a signal or a function of the state
				headerWrap.Style(s.Padding(padTop, padRight, 0, padLeft))
			}
			headerWrap.Children(header)
			// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
			if !hasPrograms {
				layout.ScrollArea(layout.ScrollAreaProps{}, func() {
					emptyCol := ui.Column().Style(s.Width(s.Fill), s.Gap(10))
					if padRight > 0 || padBottom > 0 || padLeft > 0 {
						// TODO(mygo 1.0): .Padding is an attribute now: put s.Padding(…) in the element's Style, given a signal or a function of the state
						emptyCol.Style(s.Padding(0, padRight, padBottom, padLeft))
					}
					emptyCol.Children(func() {
						if topDiagOpen {
							a.renderEPGDiagnosticsCard()
						} else if !a.player.epgLoading {
							if summary := summarizeEPGFailure(a.player.epgResult); summary != "" {
								layout.Block(layout.BlockProps{
									Variant: layout.BlockOutlined,
								}).Key("epg-empty-err").Style(s.Width(s.Fill)).Style(s.Padding(12, 14)).Style(s.Gap(8)).Children(func() {
									// TODO(mygo 1.0): .TextColor(tk.Error) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
									ui.Text(tr("节目单拉取失败")).Style(s.FontSize(12.5), s.FontWeight(600), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Error) }))
									// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
									ui.Text(summary).Style(s.Width(s.Fill), s.FontSize(11.5), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
									ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
										action.Button(tr("诊断"), action.ButtonProps{
											Variant: action.Filled,
											Size:    theme.Small,
										}).Key("epg-empty-diag-btn").OnClick(func() {
											a.player.epgDiagOpen = true
											diagAtFooter.Set(false)
											a.playerExtra().guideRev++
											a.publishUI(changePlayerGuide)

										})
										action.Button(tr("EPG 设置"), action.ButtonProps{
											Variant: action.Default,
											Size:    theme.Small,
										}).Key("epg-empty-settings-btn").OnClick(func() {
											a.openPlayerEPGSettings()

										})
									})
								})
							}
						}
					})
				}).Style(s.Grow(1)).Style(s.Width(s.Fill)).Key("epg-empty-scroll")
				return
			}
			liveRow := displayedLiveEPGProgramme(progs, curProg, now)
			// Render only the selected day's cached bucket (optionally filtered by search);
			// the full guide is scanned once when the day metadata is built, never on each redraw.
			rowTimes := ex.epgRowTimes
			indexAt := func(row int) int {
				if searchNorm != "" {
					return filteredIndices[row]
				}
				if allRows {
					return row
				}
				return dayIndices[row]
			}
			diagOffset := 0
			if topDiagOpen {
				diagOffset = 1
			}
			if searchNorm == "" && !scrolledToLive && !a.player.epgDiagOpen {
				for row := range rowCount {
					i := indexAt(row)
					if &progs[i] == liveRow {
						pendingScroll = row + diagOffset
						scrolledToLive = true
						break
					}
				}
				if !a.player.epgLoading && rowCount > 0 {
					scrolledToLive = true
				}
			}
			footer := func() {
				// APTV bottom footer bar: 正在播放 + 查看节目单来源详情 (26-player-epg.png).
				// A reveal counter (outside the rebuilt body) tells the next
				// build to scroll the opened diagnostics card into view.
				revealFooterDiagnostics := false
				if n := revealFooterDiag.Peek(); n != lastFooterReveal {
					lastFooterReveal = n
					revealFooterDiagnostics = true
				}
				if hasFooter {
					// TODO(mygo 1.0): .Background(tk.FillTertiary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Column().Style(s.Width(s.Fill), s.Padding(10, 12), s.Radius(12), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.FillTertiary) }), s.Align(s.Center), s.Gap(8)).Children(func() {
						// TODO(mygo 1.0): .TextColor(tk.TextHeading) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Text(tr("正在播放")+localeColon(a.settings.language)+curProg.Title).Style(s.FontSize(12.5), s.FontWeight(700), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }))
						action.Button(tr("查看节目单来源详情"), action.ButtonProps{
							Variant: action.Filled,
							Size:    theme.Small,
						}).Key("epg-source-details-btn").OnClick(func() {
							a.player.epgDiagOpen = !a.player.epgDiagOpen || !diagAtFooter.Peek()
							diagAtFooter.Set(a.player.epgDiagOpen)
							if a.player.epgDiagOpen {
								revealFooterDiag.Set(revealFooterDiag.Peek() + 1)
							}
							a.playerExtra().guideRev++
							a.publishUI(changePlayerGuide)

						})
					})
				}
				if hasFooter && a.player.epgDiagOpen && diagAtFooter.Peek() {
					card := ui.Column().Style(s.Width(s.Fill))
					if revealFooterDiagnostics {
						card.ScrollIntoView(ui.ScrollIntoViewOptions{Align: s.Start})
					}
					card.Children(func() { a.renderEPGDiagnosticsCard() })
				}
			}
			emptyDay := rowCount == 0
			bodyRows := rowCount
			if emptyDay {
				bodyRows = 1
			}
			footerRow := diagOffset + bodyRows
			count := footerRow
			if hasFooter {
				count++
			}
			key := func(row int) string {
				if topDiagOpen && row == 0 {
					return "guide-top-diag"
				}
				if hasFooter && row == footerRow {
					return "guide-footer"
				}
				if emptyDay {
					return "guide-empty-day"
				}
				return rowTimes[indexAt(row-diagOffset)].key
			}
			listPadRight := max(padRight, float32(10))
			// Every row reserves one trailing status slot wide enough for the
			// widest localized state, so titles wrap at the same width and all
			// three labels end flush on the same trailing edge.
			statusSlotW := playerEPGStatusSlotWidth(tr)
			rows := make([]int, count)
			for i := range rows {
				rows[i] = i
			}
			progList := ui.List(rows, key, func(row int, _ ui.ListRow) {
				// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
				if topDiagOpen && row == 0 {
					ui.Column().Style(s.Width(s.Fill), s.Padding(0, 0, 10, 0)).Children(func() {
						a.renderEPGDiagnosticsCard()
					})
					return
				}
				// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
				if hasFooter && row == footerRow {
					ui.Column().Style(s.Width(s.Fill), s.Gap(8), s.Padding(10, 0, 0, 0)).Children(footer)
					return
				}
				if emptyDay {
					// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
					if searchNorm != "" {
						// TODO(mygo 1.0): .Background(tk.BgContainer) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						// TODO(mygo 1.0): .Border(tk.BorderSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Border(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Column().Key("epg-empty-search").Style(s.Width(s.Fill), s.Radius(12), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }), s.BorderWidth(1), theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }), s.Padding(20, 14), s.Gap(8), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
							// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
							ui.Textf(tr("未找到包含「%s」的节目"), strings.TrimSpace(searchSig.Peek())).
								Style(s.FontSize(12.5), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
							action.Button(tr("清除搜索"), action.ButtonProps{
								Variant: action.Default,
								Size:    theme.Small,
							}).Key("epg-search-clear").OnClick(func() {
								searchSig.Set("")

							})
						})
						return
					}
					msg := tr("暂未获取到该频道的节目单")
					if a.player.epgLoading {
						msg = tr("正在拉取 EPG...")
					}
					// TODO(mygo 1.0): .Background(tk.BgContainer) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					// TODO(mygo 1.0): .Border(tk.BorderSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Border(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Column().Key("epg-empty-day").Style(s.Width(s.Fill), s.Radius(12), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }), s.BorderWidth(1), theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }), s.Padding(20, 14), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
						// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Text(msg).Style(s.FontSize(12.5), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
					})
					return
				}
				progRow := row - diagOffset
				i := indexAt(progRow)
				prog := progs[i]
				effStop := effStops[i]
				isLive := &progs[i] == liveRow
				isPast := !effStop.IsZero() && !effStop.After(now)
				labels := &rowTimes[i]
				if labels.start == "" {
					labels.start = prog.Start.Local().Format("15:04")
					if !effStop.IsZero() {
						labels.meta = "→ " + effStop.Local().Format("15:04")
						if effStop.After(prog.Start) {
							labels.meta += " · " + formatAPTVDurationHuman(effStop.Sub(prog.Start), tr)
						}
					}
				}
				rowKey := rowTimes[i].key
				// TODO(mygo 1.0): .Background(tk.BgContainer) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				rowBox := ui.Column().Key("epg-prog-"+rowKey).Style(s.Width(s.Fill), theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgContainer) }), s.Padding(10, 12), s.Gap(5))
				isFirst := progRow == 0
				isLast := progRow == rowCount-1
				switch {
				case isFirst && isLast:
					// TODO(mygo 1.0): .Border is an attribute now: put s.Border(…) in the element's Style, given a signal or a function of the state
					// TODO(mygo 1.0): .Radius is an attribute now: put s.Radius(…) in the element's Style, given a signal or a function of the state
					rowBox.Style(s.Radius(12)).Style(s.BorderWidth(1), theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }))
				case isFirst:
					// TODO(mygo 1.0): .BorderColor is an attribute now: put s.BorderColor(…) in the element's Style, given a signal or a function of the state
					// TODO(mygo 1.0): .BorderWidth is an attribute now: put s.BorderWidth(…) in the element's Style, given a signal or a function of the state
					// TODO(mygo 1.0): .Radius is an attribute now: put s.Radius(…) in the element's Style, given a signal or a function of the state
					rowBox.Style(s.Radius(12, 12, 0, 0)).Style(s.BorderWidth(1, 1, 0, 1)).Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }))
				case isLast:
					// TODO(mygo 1.0): .BorderColor is an attribute now: put s.BorderColor(…) in the element's Style, given a signal or a function of the state
					// TODO(mygo 1.0): .BorderWidth is an attribute now: put s.BorderWidth(…) in the element's Style, given a signal or a function of the state
					// TODO(mygo 1.0): .Radius is an attribute now: put s.Radius(…) in the element's Style, given a signal or a function of the state
					rowBox.Style(s.Radius(0, 0, 12, 12)).Style(s.BorderWidth(1, 1, 1, 1)).Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }))
				default:
					// TODO(mygo 1.0): .BorderColor is an attribute now: put s.BorderColor(…) in the element's Style, given a signal or a function of the state
					// TODO(mygo 1.0): .BorderWidth is an attribute now: put s.BorderWidth(…) in the element's Style, given a signal or a function of the state
					rowBox.Style(s.BorderWidth(1, 1, 0, 1)).Style(theme.Style(func(tk *theme.Tokens) s.Attr { return s.BorderColor(tk.BorderSecondary) }))
				}
				rowBox.Children(func() {
					ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(10)).Children(func() {
						ui.Box().Style(s.Width(44), s.NoShrink(true)).Children(func() {
							// The start time's ink follows the row's live/past state
							// and the appearance: resolve both at paint time so a
							// live theme flip re-inks the mounted drawer.
							ui.Text(labels.start).Style(s.FontSize(13.5), s.FontWeight(700), s.Font("monospace"), theme.Style(func(tk *theme.Tokens) s.Attr {
								switch {
								case isLive:
									return s.TextColor(aptvCoral)
								case isPast:
									return s.TextColor(tk.TextDescription)
								}
								return s.TextColor(tk.TextSecondary)
							}), s.SingleLine(true))
						})
						ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(4)).Children(func() {
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Start), s.Gap(8)).Children(func() {
								// TODO(mygo 1.0): .TextColor(tk.TextHeading) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
								ui.Text(prog.Title).Style(s.FontSize(13), s.FontWeight(600), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextHeading) }), s.Grow(1), s.MinWidth(0))
								// TODO(mygo 1.0): .Width(statusSlotW) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Width(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
								ui.Row().Style(s.Width(statusSlotW), s.NoShrink(true), s.Align(s.Center), s.Justify(s.End), s.Gap(5)).Children(func() {
									status := tr("未播放")
									weight := 400
									// TODO(mygo 1.0): this switch runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
									switch {
									case isLive:
										status = tr("直播中")
										weight = 600
										ui.Box().Style(s.Width(5), s.Height(5)).Style(s.Radius(2.5), s.NoShrink(true), theme.Style(func(tk *theme.Tokens) s.Attr {
											return s.Background(playerEPGLiveStatusInkFor(tk))
										}))
									case isPast:
										status = tr("已播放")
									}
									ui.Text(status).Style(s.FontSize(11.5), s.FontWeight(s.Weight(weight)), theme.Style(func(tk *theme.Tokens) s.Attr {
										switch {
										case isLive:
											return s.TextColor(playerEPGLiveStatusInkFor(tk))
										case isPast:
											return s.TextColor(tk.TextDescription)
										}
										return s.TextColor(tk.TextSecondary)
									}), s.SingleLine(true))
								})
							})
							// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
							if labels.meta != "" {
								// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
								ui.Text(labels.meta).Style(s.FontSize(11), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }), s.SingleLine(true))
							}
							// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
							if prog.Desc != "" {
								// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
								ui.Text(prog.Desc).Style(s.FontSize(11), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
							}
							hasCatchupActions := canCatchup && !prog.Start.IsZero() && !prog.Start.After(now)
							hasCalAction := !isPast && !prog.Start.IsZero() && strings.TrimSpace(prog.Title) != ""
							// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
							if hasCatchupActions || hasCalAction {
								ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6), s.Wrap(true)).Children(func() {
									if hasCatchupActions {
										action.Button(tr("回看"), action.ButtonProps{
											Variant: action.Filled,
											Size:    theme.Small,
										}).Key("epg-replay-" + rowKey).OnClick(func() {
											if a.startCatchupPlaybackWithEffectiveStop(prog, effStop) {
												a.noteLaunchIntent()
											}

										})
										action.Button(tr("拷贝"), action.ButtonProps{
											Variant: action.Text,
											Size:    theme.Small,
										}).Key("epg-copy-" + rowKey).Tooltip(tr("拷贝回看链接")).OnClick(func() {
											if u, ok := lookBackProgram(prog, effStop).CatchupURL(activeCh, cfgCatchup, cfgSource, a.settings.lookBackReplacePLTV); ok {
												a.copyToClipboard(u, "已拷贝回看链接")
											}

										})
									}
									if hasCalAction {
										// A calendar-only row flushes its label with the
										// title and meta lines; beside 回看/拷贝 it keeps
										// its hover padding.
										padRight, padLeft := float32(6), float32(0)
										if c.Direction() == ui.RightToLeft {
											padRight, padLeft = 0, 6
										}
										if hasCatchupActions {
											padRight, padLeft = 6, 6
										}
										calBtn := ui.ButtonBase().Key("epg-cal-"+rowKey).Style(s.Padding(2, padRight, 2, padLeft), s.Radius(5), s.Cursor(s.CursorPointer), theme.Style(func(tk *theme.Tokens) s.Attr {
											return s.Hover(s.Background(tk.FillTertiary))
										})).Label(tr("加日历")).Tooltip(tr("添加到系统日历提醒"))
										calBtn.Children(func() {
											// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
											ui.Text(tr("加日历")).Style(s.FontSize(11), theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextDescription) }))
										})
										calBtn.OnClick(func() {
											chName := ""
											if activeCh != nil {
												chName = activeCh.Name()
											} else if a.player.channel != nil {
												chName = a.player.channel.Name()
											}
											a.addEPGProgrammeToCalendarAsync(chName, prog, effStop)
										})
									}
								})
							}
						})
					})
				})
			})
			progList.Style(s.Grow(1), s.Width(s.Fill), s.Padding(0, listPadRight, padBottom, padLeft))
			progList.Key("epg-programmes")
			if pendingScroll >= 0 {
				progList.ScrollTo(pendingScroll, s.Start)
			}
		})
	})
}

// playerEPGStatusSlotWidth returns the width every programme row reserves for
// its trailing status label: wide enough for the widest of the three localized
// states, so titles share one available width and every status ends flush on
// the same trailing edge.
func playerEPGStatusSlotWidth(tr func(string) string) float32 {
	measure := func(label string, weight int) float32 {
		return ui.ShapeText(label, s.Of(s.FontSize(11.5), s.FontWeight(s.Weight(weight))), 0).Width
	}
	// The live state adds a 5-DIP dot and a 5-DIP gap before its label.
	live := measure(tr("直播中"), 600) + 10
	past := measure(tr("已播放"), 400)
	upcoming := measure(tr("未播放"), 400)
	return float32(math.Ceil(float64(max(live, past, upcoming))))
}

// playerEPGLiveStatusInk is the "直播中" color that stays legible on the row
// background in both appearances: coral in dark, a deeper crimson in light.
func playerEPGLiveStatusInk() s.Color {
	return playerEPGLiveStatusInkFor(theme.Of())
}

// playerEPGLiveStatusInkFor resolves that ink from the tokens a reactive style
// evaluates with, so a live light/dark flip re-inks the mounted drawer.
func playerEPGLiveStatusInkFor(tk *theme.Tokens) s.Color {
	if tk != nil && tk.Dark {
		return aptvCoral
	}
	return s.Hex("#C51842")
}

func (ex *playerExtraState) filteredEPGProgrammeIndices(day string, progs []epg.Programme, dayIndices []int, allRows bool, query string) []int {
	key := playerEPGFilterKey{result: ex.epgCacheResult, length: ex.epgCacheLen, day: day, allRows: allRows, query: query}
	if ex.epgFilterKey != key {
		ex.epgFilterKey = key
		ex.epgFilteredIndices = filterEPGProgrammeIndices(progs, dayIndices, allRows, query)
	}
	return ex.epgFilteredIndices
}

// filterEPGProgrammeIndices filters the displayed day's programme indices by a
// lowercased substring query against Title and Desc.
func filterEPGProgrammeIndices(progs []epg.Programme, dayIndices []int, allRows bool, queryLower string) []int {
	if queryLower == "" {
		if allRows {
			out := make([]int, len(progs))
			for i := range progs {
				out[i] = i
			}
			return out
		}
		return dayIndices
	}
	matches := func(p epg.Programme) bool {
		return strings.Contains(strings.ToLower(p.Title), queryLower) ||
			strings.Contains(strings.ToLower(p.Desc), queryLower)
	}
	if allRows {
		out := make([]int, 0, min(len(progs), 16))
		for i, p := range progs {
			if matches(p) {
				out = append(out, i)
			}
		}
		return out
	}
	out := make([]int, 0, min(len(dayIndices), 16))
	for _, i := range dayIndices {
		if i >= 0 && i < len(progs) && matches(progs[i]) {
			out = append(out, i)
		}
	}
	return out
}

// summarizeEPGFailure returns a concise redacted error summary when every
// attempted EPG source failed, or "" when any source succeeded or no error
// occurred.
// The displayed guide may be a different lookup from the live guide. Resolve
// one row using the same overlap rule as the footer before comparing identity.
func displayedLiveEPGProgramme(programmes []epg.Programme, current *epg.Programme, now time.Time) *epg.Programme {
	row, _ := epg.FindNowNextSorted(programmes, now)
	if current == nil || row == nil || row.ChannelID != current.ChannelID ||
		!row.Start.Equal(current.Start) || row.Title != current.Title {
		return nil
	}
	return row
}

func summarizeEPGFailure(res *epg.LookupResult) string {
	if res == nil || len(res.Programs) > 0 {
		return ""
	}
	firstErr := ""
	failedCount := 0
	for _, att := range res.Attempts {
		if !att.Attempted {
			continue
		}
		if att.Success {
			return ""
		}
		failedCount++
		if firstErr == "" {
			msg := strings.TrimSpace(att.Error)
			if msg == "" {
				continue
			}
			if src := epg.RedactURL(att.SourceURL); src != "" {
				if u, err := url.Parse(src); err == nil && u.Host != "" {
					firstErr = u.Host + ": " + msg
					continue
				}
			}
			firstErr = msg
		}
	}
	if failedCount == 0 {
		return ""
	}
	return firstErr
}

func epgAttemptStateLabelForLang(lang string, loading bool, att epg.AttemptResult, matchedEarlier bool) string {
	tr := func(s string) string { return i18n.T(lang, s) }
	if loading {
		return tr("重新加载中")
	}
	if att.Attempted {
		if att.Success {
			state := fmt.Sprintf(tr("已加载 · 成功 (%d 档 · %dms)"), att.ProgramCount, att.Duration.Milliseconds())
			if att.FromCache {
				state += " · " + tr("缓存")
			}
			return state
		}
		if errMsg := strings.TrimSpace(att.Error); errMsg != "" {
			return tr("失败：") + errMsg
		}
		return tr("失败")
	}
	if matchedEarlier {
		return tr("跳过")
	}
	if errMsg := strings.TrimSpace(att.Error); errMsg != "" {
		return tr("跳过：") + errMsg
	}
	return tr("未尝试")
}

func (a *app) renderEPGDiagnosticsCard() {
	tk := lobeTokens()
	tr := i18n.Translator(a.settings.language)
	// TODO(mygo 1.0): c.Key is gone: give an element its key with .Key(k), and keyed rows with ui.For
	layout.Block(layout.BlockProps{
		Variant: layout.BlockOutlined,
	}).Key("card-epg-diag").Style(s.Width(s.Fill)).Style(s.Padding(10)).Style(s.Gap(8)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
			// TODO(mygo 1.0): .TextColor(tk.TextHeading) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(tr("EPG 加载诊断详情")).Style(s.FontSize(13), s.FontWeight(600), s.TextColor(tk.TextHeading), s.Grow(1), s.MinWidth(0))
			action.Button(tr("关闭"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Key("epg-diag-close").OnClick(func() {
				a.player.epgDiagOpen = false
				a.playerExtra().guideRev++
				a.publishUI(changePlayerGuide)

			})
		})
		// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
		if a.player.epgLoading {
			// TODO(mygo 1.0): .TextColor(tk.Info) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(tr("重新加载中...")).Style(s.FontSize(11.5), s.TextColor(tk.Info))
		}
		// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
		if a.player.epgResult == nil {
			if !a.player.epgLoading {
				// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(tr("暂无 EPG 诊断记录")).Style(s.FontSize(11.5), s.TextColor(tk.TextDescription))
			}
			return
		}
		// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
		if a.player.epgResult.MatchField != "" {
			// TODO(mygo 1.0): .TextColor(tk.Success) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Textf(tr("命中字段：%s = %s"), a.player.epgResult.MatchField, a.player.epgResult.MatchValue).
				Style(s.FontSize(11.5), s.TextColor(tk.Success))
		}
		matchedEarlier := false
		hasSucceededAttempt := false
		hasFailedAttempt := false
		// TODO(mygo 1.0): this loop runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
		for i, att := range a.player.epgResult.Attempts {
			state := epgAttemptStateLabelForLang(a.settings.language, a.player.epgLoading, att, matchedEarlier)
			stateColor := tk.TextDescription
			if a.player.epgLoading {
				stateColor = tk.Info
			} else if att.Attempted && att.Success {
				stateColor = tk.Success
				matchedEarlier = true
				hasSucceededAttempt = true
			} else if att.Attempted && !att.Success {
				stateColor = tk.Error
				hasFailedAttempt = true
			}
			layout.Block(layout.BlockProps{
				Variant: layout.BlockFilled,
			}).Key("epg-att-" + strconv.Itoa(i)).Style(s.Width(s.Fill)).Style(s.Padding(8, 10)).Style(s.Gap(4)).Children(func() {
				// TODO(mygo 1.0): .TextColor(tk.Text) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(epg.RedactURL(att.SourceURL)).Style(s.Width(s.Fill), s.FontSize(11.5), s.TextColor(tk.Text))
				// TODO(mygo 1.0): .TextColor(stateColor) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(state).Style(s.Width(s.Fill), s.FontSize(11.5), s.TextColor(stateColor))
			})
		}
		// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
		if !a.player.epgLoading && len(a.player.epgResult.Programs) == 0 && hasFailedAttempt && !hasSucceededAttempt {
			layout.Block(layout.BlockProps{
				Variant: layout.BlockFilled,
			}).Key("epg-diag-hints").Style(s.Width(s.Fill)).Style(s.Padding(8, 10)).Style(s.Gap(4)).Children(func() {
				// TODO(mygo 1.0): .TextColor(tk.Warning) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(tr("排查建议")).Style(s.FontSize(11.5), s.FontWeight(600), s.TextColor(tk.Warning))
				for _, hint := range []string{
					tr("1. 核对频道 tvg-id / tvg-name 与 EPG 节目单是否一致"),
					tr("2. 检查 EPG 地址可达性与网络代理配置"),
					tr("3. 核对系统时间与时区设置是否正确"),
					tr("4. 点击「刷新」强制重建 EPG 缓存"),
				} {
					// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(hint).Style(s.FontSize(10.5), s.TextColor(tk.TextDescription))
				}
			})
		}
	})
}

const (
	playerSubOffsetMinMs = -30000
	playerSubOffsetMaxMs = 30000
)

func clampPlayerSubOffsetMs(ms int) int {
	return min(playerSubOffsetMaxMs, max(playerSubOffsetMinMs, ms))
}

type nativeSubtitleDelaySetter interface {
	SetSubtitleDelayMs(int)
}

func applyNativeSubtitleDelay(surf nativePlayerSurface, ms int) {
	if setter, ok := surf.(nativeSubtitleDelaySetter); ok {
		setter.SetSubtitleDelayMs(ms)
	}
}

func (a *app) playerSubtitleOffsetAvailable() bool {
	surf := a.activeNativeSurface()
	if surf == nil || a.player.subtitleMode != 1 || a.hasImportedSubtitleCues() {
		return true
	}
	ex := a.playerExtra()
	nativeEmbedded := (ex.subEmbedSelectIssued && ex.subEmbedSelectKey.surface == surf &&
		ex.subEmbedSelectKey.reqID == a.player.loadReqID && ex.subEmbedSelectKey.subGen == a.player.subGen) ||
		(!a.cueTranslationEnabled() && a.embeddedSubtitleTrackCount() > 0)
	_, supported := surf.(nativeSubtitleDelaySetter)
	return !nativeEmbedded || supported
}

func (a *app) buildPlayerSubtitleOffsetSubmenu(m *ui.Menu, now time.Time) {
	tr := i18n.Translator(a.settings.language)
	avail := a.playerSubtitleOffsetAvailable()
	title := tr("字幕偏移")
	if avail && a.player.subOffsetMs != 0 {
		title = fmt.Sprintf(tr("字幕偏移 (%s)"), formatPlayerSubOffsetSeconds(a.player.subOffsetMs))
	}
	m.Submenu(title, func(sm *ui.Menu) {
		if !avail {
			sm.Item(tr("此播放器不支持内嵌字幕偏移")).Disabled(true)
			return
		}
		lang := i18n.ResolveLanguage(a.settings.language)
		for _, step := range []int{-500, -100, 0, 100, 500} {
			if step == 0 {
				sm.Item(tr("重置 (0s)")).Checked(a.player.subOffsetMs == 0).OnClick(func() {
					a.resetPlayerSubtitleOffset(now)

				})
				continue
			}
			label := i18n.IsolateDisplayLTR(lang, formatPlayerSubOffsetSeconds(step))
			sm.Item(label).OnClick(func() {
				a.adjustPlayerSubtitleOffset(step, now)

			})
		}
	})
}

func (a *app) adjustPlayerSubtitleOffset(deltaMs int, now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	a.notePlayerInteraction()
	a.player.subOffsetMs = clampPlayerSubOffsetMs(a.player.subOffsetMs + deltaMs)
	applyNativeSubtitleDelay(a.activeNativeSurface(), a.player.subOffsetMs)
	tr := i18n.Translator(a.settings.language)
	a.playerExtra().gestureOSD.ShowSubtitleOffset(now, a.player.subOffsetMs, tr)
}

func (a *app) clearPlayerSubtitleOffset() {
	a.player.subOffsetMs = 0
	applyNativeSubtitleDelay(a.activeNativeSurface(), 0)
}

func (a *app) resetPlayerSubtitleOffset(now time.Time) {
	if now.IsZero() {
		now = time.Now()
	}
	a.notePlayerInteraction()
	a.clearPlayerSubtitleOffset()
	tr := i18n.Translator(a.settings.language)
	a.playerExtra().gestureOSD.ShowSubtitleOffset(now, 0, tr)
}

func formatPlayerSleepCountdown(remaining time.Duration) string {
	if remaining <= 0 {
		return "00:00"
	}
	secs := int64(math.Ceil(remaining.Seconds()))
	hours := secs / 3600
	mins := (secs % 3600) / 60
	remSecs := secs % 60
	if hours > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hours, mins, remSecs)
	}
	return fmt.Sprintf("%02d:%02d", mins, remSecs)
}

func (a *app) playerSleepTimerCountdown(remaining time.Duration) string {
	return i18n.IsolateDisplayLTR(i18n.ResolveLanguage(a.settings.language), formatPlayerSleepCountdown(remaining))
}

func (a *app) playerSleepTimerPillLabels(remaining time.Duration) (label, countdown, tooltip string) {
	tr := i18n.Translator(a.settings.language)
	countdown = a.playerSleepTimerCountdown(remaining)
	if !a.player.miniMode {
		label = tr("定时")
	}
	return label, countdown, tr("定时关闭") + " · " + countdown
}

func (a *app) playerSleepTimerActive() bool {
	return !a.playerExtra().sleepTimerDeadline.IsZero()
}

func (a *app) playerSleepTimerRemaining(now time.Time) (time.Duration, bool) {
	ex := a.playerExtra()
	if ex.sleepTimerDeadline.IsZero() {
		return 0, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	rem := ex.sleepTimerDeadline.Sub(now)
	if rem < 0 {
		rem = 0
	}
	return rem, true
}

func (a *app) clearPlayerSleepTimer() {
	ex := a.playerExtra()
	if ex.sleepTimerCancel != nil {
		ex.sleepTimerCancel()
		ex.sleepTimerCancel = nil
	}
	ex.sleepTimerGeneration++
	ex.sleepTimerDeadline = time.Time{}
	ex.sleepTimerAtProgramEnd = false
	ex.sleepTimerPresetMinutes = 0
	ex.sleepTimerProgramStart = time.Time{}
	ex.sleepTimerProgramTitle = ""
}

func (a *app) armPlayerSleepTimer(deadline time.Time) {
	ex := a.playerExtra()
	if ex.sleepTimerCancel != nil {
		ex.sleepTimerCancel()
	}
	ex.sleepTimerDeadline = deadline
	ex.sleepTimerGeneration++
	generation := ex.sleepTimerGeneration
	clock := a.desktopMediaPower()
	ex.sleepTimerCancel = clock.scheduleAfterFunc(deadline.Sub(clock.now()), func() {
		a.dispatchUI(changePlayerChrome, func() {
			if a.isShuttingDown() || ex.sleepTimerGeneration != generation {
				return
			}
			if !a.checkPlayerSleepTimer(clock.now()) {
				// A wall-clock deadline from EPG can move farther away after a clock correction.
				a.armPlayerSleepTimer(deadline)
			}
		})
	})
}

func (a *app) clearProgrammeEndSleepTimer() {
	if a.playerExtra().sleepTimerAtProgramEnd {
		a.clearPlayerSleepTimer()
	}
}

func effectiveLiveProgrammeEnd(cur, next *epg.Programme) time.Time {
	if cur != nil {
		if !cur.Stop.IsZero() {
			return cur.Stop
		}
		if next != nil && next.Start.After(cur.Start) {
			return next.Start
		}
	}
	return time.Time{}
}

func (a *app) refreshProgrammeEndSleepTimer(now time.Time) {
	ex := a.playerExtra()
	if !ex.sleepTimerAtProgramEnd {
		return
	}
	if res := a.liveEPGLookup(); res != nil && res.Failed {
		a.checkPlayerSleepTimer(now)
		return
	}
	cur, next := a.currentAndNextLiveEPGAt(now)
	end := effectiveLiveProgrammeEnd(cur, next)
	if cur == nil || !cur.Start.Equal(ex.sleepTimerProgramStart) || cur.Title != ex.sleepTimerProgramTitle || !end.After(now) {
		if !a.checkPlayerSleepTimer(now) {
			a.clearPlayerSleepTimer()
		}
		return
	}
	if !end.Equal(ex.sleepTimerDeadline) {
		a.armPlayerSleepTimer(end)
	}
}

func (a *app) setPlayerSleepTimer(d time.Duration, now time.Time) {
	if d <= 0 {
		a.clearPlayerSleepTimer()
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	a.clearPlayerSleepTimer()
	ex := a.playerExtra()
	// The deadline must include time spent in system sleep, even on platforms
	// where the monotonic clock pauses while the machine is suspended.
	a.armPlayerSleepTimer(now.Add(d).Round(0))
	mins := int(math.Round(d.Minutes()))
	if d == time.Duration(mins)*time.Minute {
		ex.sleepTimerPresetMinutes = mins
	} else {
		ex.sleepTimerPresetMinutes = 0
	}
}

func (a *app) setPlayerSleepTimerAtProgramEnd(now time.Time) bool {
	if now.IsZero() {
		now = time.Now()
	}
	cur, next := a.currentAndNextLiveEPGAt(now)
	end := effectiveLiveProgrammeEnd(cur, next)
	if !end.After(now) {
		return false
	}
	ex := a.playerExtra()
	a.clearPlayerSleepTimer()
	ex.sleepTimerAtProgramEnd = true
	ex.sleepTimerProgramStart, ex.sleepTimerProgramTitle = cur.Start, cur.Title
	a.armPlayerSleepTimer(end)
	return true
}

// checkPlayerSleepTimer stops playback cleanly when the armed sleep timer
// reaches its deadline (or the active EPG programme finishes). It returns true
// when the timer fired.
func (a *app) checkPlayerSleepTimer(now time.Time) bool {
	ex := a.playerExtra()
	if ex.sleepTimerDeadline.IsZero() {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	if now.Before(ex.sleepTimerDeadline) {
		return false
	}
	a.clearPlayerSleepTimer()
	castState := a.player.dlnaStatus.State
	if a.player.dlnaCastCancel != nil || castState == dlna.CastPreparing ||
		castState == dlna.CastConnecting || castState == dlna.CastCasting {
		a.stopDLNACastAsync()
	}
	a.saveActivePlaybackProgress()
	a.player.playing = false
	if a.isCurrentDLNAReceivedMedia() {
		a.setReceivedTransportState("STOPPED")
	}
	a.stopPlayerPlaybackHandles(true)
	ex.playbackRecoveryDeferred = true
	a.syncDesktopPlaybackState()
	const noticeKey = "定时关闭已生效，已停止播放"
	a.player.statusHint = noticeKey
	a.setInfoNotice(a.trPlayer(noticeKey))
	return true
}

func (a *app) buildPlayerSleepTimerMenuItems(m *ui.Menu, now time.Time) {
	ex := a.playerExtra()
	tr := i18n.Translator(a.settings.language)
	active := a.playerSleepTimerActive()
	m.Item(tr("关闭定时")).Checked(!active).OnClick(func() {
		a.notePlayerInteraction()
		if active {
			a.clearPlayerSleepTimer()
			ex.gestureOSD.ShowSleepTimer(now, tr("已取消定时关闭"))
		}

	})
	m.Separator()
	presets := [...]struct {
		mins  int
		label string
	}{
		{15, tr("15 分钟")},
		{30, tr("30 分钟")},
		{60, tr("60 分钟")},
		{90, tr("90 分钟")},
	}
	for _, p := range presets {
		checked := active && !ex.sleepTimerAtProgramEnd && ex.sleepTimerPresetMinutes == p.mins
		m.Item(p.label).Checked(checked).OnClick(func() {
			a.notePlayerInteraction()
			a.setPlayerSleepTimer(time.Duration(p.mins)*time.Minute, now)
			ex.gestureOSD.ShowSleepTimer(now, fmt.Sprintf(tr("定时关闭 %s"), p.label))

		})
	}
	m.Separator()
	cur, next := a.currentAndNextLiveEPGAt(now)
	hasProgEnd := effectiveLiveProgrammeEnd(cur, next).After(now)
	m.Item(tr("当前节目结束后")).Checked(active && ex.sleepTimerAtProgramEnd).Disabled(!hasProgEnd).OnClick(func() {
		if hasProgEnd {
			a.notePlayerInteraction()
			if a.setPlayerSleepTimerAtProgramEnd(now) {
				if rem, ok := a.playerSleepTimerRemaining(now); ok {
					ex.gestureOSD.ShowSleepTimer(now, fmt.Sprintf(tr("定时关闭 %s"), a.playerSleepTimerCountdown(rem)))
				}
			}

		}
	})
}

func (a *app) buildPlayerSleepTimerSubmenu(m *ui.Menu, now time.Time) {
	tr := i18n.Translator(a.settings.language)
	title := tr("定时关闭")
	if rem, ok := a.playerSleepTimerRemaining(now); ok {
		title = tr("定时关闭") + localeColon(a.settings.language) + a.playerSleepTimerCountdown(rem)
	}
	m.Submenu(title, func(sm *ui.Menu) {
		a.buildPlayerSleepTimerMenuItems(sm, now)
	})
}

type playerRouteProbe struct {
	channel  model.Channel
	url, key string
}

func (a *app) playerRouteProbeTarget(cfg *model.Config, ch model.Channel) playerRouteProbe {
	streamURL := ch.URL()
	if videoURL, audioURL, fusion := fusionCastStreamURLs(ch); fusion && videoURL != "" && audioURL != "" {
		// A split Fusion route's video input is its primary latency target.
		streamURL = videoURL
	}
	if cmd, _, _, _, _ := a.stalkerParamsForChannel(cfg, ch); cmd != "" {
		// Catalog URLs can be placeholders. Only the active route has a
		// playback-resolved URL available for a latency probe.
		if a.player.lookback != nil || !maps.Equal(ch, a.activeRouteChannel()) {
			return playerRouteProbe{}
		}
		streamURL = strings.TrimSpace(a.player.activeProbeURL)
	}
	if streamURL == "" {
		return playerRouteProbe{}
	}
	return playerRouteProbe{channel: ch, url: streamURL, key: a.channelProbeCacheKeyForURL(cfg, ch, streamURL)}
}

func (a *app) cancelPlayerRoutesSpeedTest(ex *playerExtraState) {
	if ex.routeSpeedCancel == nil {
		return
	}
	ex.routeSpeedCancel()
	ex.routeSpeedCancel = nil
	if a.previewMgr != nil {
		a.previewMgr.PruneCanceledLatency()
	}
}

func (a *app) startPlayerRoutesSpeedTest(cfg *model.Config, targets []playerRouteProbe) {
	ex := a.playerExtra()
	a.cancelPlayerRoutesSpeedTest(ex)
	if a.previewMgr == nil {
		return
	}
	ctx, cancel := context.WithCancel(a.baseContext())
	ex.routeSpeedCancel = cancel
	unqueued := 0
	queued := 0
	for _, target := range targets {
		if target.key == "" {
			unqueued++
			continue
		}
		ua, ref, headers := a.probeHeadersForChannelURL(cfg, target.channel, target.url)
		if !a.requestPlayerRouteLatency(ctx, cfg, target.channel, target.key, target.url, ua, ref, headers, true) {
			unqueued++
			continue
		}
		queued++
	}
	if queued > 0 {
		// Repaint the badges as "测速中..." now; each probe repaints its
		// result when it settles.
		ex.routeProbeRev++
		a.publishUI(changePlayerChrome)
	}
	if unqueued > 0 {
		a.setInfoNoticeFor(winScopePlayer, fmt.Sprintf(a.trPlayer("有 %d 条线路未能加入测速队列"), unqueued))
	}
}

// requestPlayerRouteLatency probes one route of the player's routes drawer and
// republishes the player chrome as the probe settles, so its latency badge
// follows the probe manager. requestChannelLatency's completion only wakes the
// catalog cards, which leaves an open routes drawer showing stale badges.
func (a *app) requestPlayerRouteLatency(ctx context.Context, cfg *model.Config, ch model.Channel, key, streamURL, ua, referer string, headers map[string]string, force bool) bool {
	if a.previewMgr == nil {
		return false
	}
	client, err := a.httpClientForChannel(cfg, ch)
	if err != nil {
		return false
	}
	if referer != "" {
		probeHeaders := make(map[string]string, len(headers)+1)
		maps.Copy(probeHeaders, headers)
		probeHeaders["Referer"] = referer
		headers = probeHeaders
	}
	onDone := func(preview.LatencyEntry) {
		a.dispatchUIQuiet(func() uiChange {
			a.playerExtra().routeProbeRev++
			return changePlayerChrome
		})
	}
	if force {
		return a.previewMgr.RefreshLatency(ctx, client, key, streamURL, ua, headers, onDone)
	}
	a.previewMgr.RequestLatency(ctx, client, key, streamURL, ua, headers, onDone)
	return true
}

func (a *app) playerRouteLatencyBadge(cfg *model.Config, routeCh model.Channel, probeKey string, pending bool, tr func(string) string) (string, display.TagColor, bool) {
	if a.previewMgr == nil || probeKey == "" || !a.settings.showDelay || (cfg != nil && cfg.HideDelay) {
		return "", "", false
	}
	if pending {
		return tr("测速中..."), display.TagInfo, true
	}
	if label, color, ok := a.channelLatencyTagPropsKeyed(cfg, routeCh, probeKey); ok {
		return label, color, true
	}
	if entry, ok := a.previewMgr.GetLatency(probeKey); ok && !entry.Reachable {
		return tr("超时"), display.TagError, true
	}
	return "", "", false
}

func (a *app) renderPlayerRoutesDrawer(routes []model.Channel) {
	tk := lobeTokens()
	tr := i18n.Translator(a.settings.language)
	ui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
		if len(routes) == 0 {
			// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(tr("暂无可用线路")).Style(s.FontSize(13), s.TextColor(tk.TextDescription))
			return
		}
		cfg := a.findConfigByID(a.player.configID)
		delayEnabled := a.previewMgr != nil && a.settings.showDelay && (cfg == nil || !cfg.HideDelay)
		anyProbing := false
		targets := make([]playerRouteProbe, len(routes))
		pending := make([]bool, len(routes))
		if delayEnabled {
			for i, route := range routes {
				targets[i] = a.playerRouteProbeTarget(cfg, route)
				pending[i] = a.previewMgr.LatencyPending(targets[i].key)
				anyProbing = anyProbing || pending[i]
			}
		}
		ui.Row().Key("pw-routes-header").Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			// TODO(mygo 1.0): .TextColor(tk.TextSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Textf(tr("共 %d 条线路"), len(routes)).Style(s.FontSize(12), s.TextColor(tk.TextSecondary), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
			testLbl := tr("全部测速")
			if anyProbing {
				testLbl = tr("测速中...")
			}
			// TODO(mygo 1.0): c.Key is gone: give an element its key with .Key(k), and keyed rows with ui.For
			action.Button(testLbl, action.ButtonProps{
				Variant: action.Filled,
				Size:    theme.Small,
			}).Key("pw-routes-speedtest").Disabled(!delayEnabled || anyProbing).Style(s.NoShrink(true)).OnClick(func() {
				a.startPlayerRoutesSpeedTest(cfg, targets)
			})
		})
		for i, r := range routes {
			selected := i == a.player.activeRoute
			label := fmt.Sprintf(tr("线路 %d"), i+1)
			if i == 0 {
				label += tr("（主线路）")
			}
			// TODO(mygo 1.0): .Radius(tk.BorderRadiusLG) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Radius(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			// TODO(mygo 1.0): .Background(tk.FillTertiary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			row := ui.ButtonBase().Key("route-row-"+strconv.Itoa(i)).Style(s.Width(s.Fill), s.Justify(s.Start), s.Align(s.Center), s.Padding(10, 12), s.Gap(8), s.Radius(tk.BorderRadiusLG), s.Background(tk.FillTertiary)).Label(label).Disabled(selected)
			if selected {
				// TODO(mygo 1.0): .Border is an attribute now: put s.Border(…) in the element's Style, given a signal or a function of the state
				// TODO(mygo 1.0): .Background is an attribute now: put s.Background(…) in the element's Style, given a signal or a function of the state
				row.Style(s.Background(tk.InfoFillTertiary)).Style(s.BorderWidth(1), s.BorderColor(tk.InfoBorder))
			} else {
				row.Style(s.Cursor(s.CursorPointer), s.Hover(s.Background(tk.FillSecondary)))
			}
			row.Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
					// TODO(mygo 1.0): .TextColor(tk.Text) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(label).Style(s.FontSize(12.5), s.FontWeight(500), s.TextColor(tk.Text), s.SingleLine(true))
					// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(redactDisplayURL(r.URL())).Style(s.FontSize(10.5), s.TextColor(tk.TextDescription), s.SingleLine(true))
				})
				if latLabel, latColor, hasLat := a.playerRouteLatencyBadge(cfg, r, targets[i].key, pending[i], tr); hasLat {
					lobeTag(latLabel, latColor, display.TagFilled).Style(s.NoShrink(true))
				}
				// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
				if selected {
					lobeTag(tr("当前"), display.TagInfo, display.TagSolid).Style(s.NoShrink(true))
				} else {
					// TODO(mygo 1.0): .TextColor(tk.TextSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(tr("切换")).Style(s.FontSize(11.5), s.TextColor(tk.TextSecondary), s.NoShrink(true), s.SingleLine(true))
				}
			})
			row.OnClick(func() {
				a.saveActivePlaybackProgress()
				a.noteLaunchIntent()
				a.player.activeRoute = i
				a.resetPlayerRouteControls()
				a.syncActiveRouteFusionOffset()
				a.player.lookback = nil
				// Switching back to the primary route re-applies the live
				// channel's saved audio track.
				a.restorePersistedChannelAudioTrack()
				a.resetPlaybackFallbackState()
				a.player.autoNextHops = 0
				// Picking a route is an explicit request to play it, including
				// from the terminal error state that parked the transport.
				a.player.playing = true
				hadEPG := a.player.epgResult != nil
				a.clearLivePlayerEPG()
				a.player.epgSelectedDay = ""
				a.resetPlayerEPGDateSelection()
				a.claimMainPlayerAudio()
				a.startPlayerPlayback()
				if a.isLiveUI() || (hadEPG && a.hasDispatcher()) {
					a.loadPlayerEPGAsync()
				}
			})
		}
	})
}

// fitPlayerWindowToVideoAspect snaps a windowed (non-fullscreen, non-mini)
// player window to the exact video aspect ratio of the attached stream. It is
// only called through the opt-in per-selection gate, and reports whether an
// eligible window was available.
func (a *app) fitPlayerWindowToVideoAspect(videoW, videoH int) bool {
	if videoW <= 0 || videoH <= 0 || a.player.fullScreen || a.player.miniMode || a.player.aspectIdx != 0 {
		return false
	}
	win := playerFitWindowFor(a)
	if win == nil || win.IsFullScreen() || win.IsMaximized() || win.IsMinimized() {
		return false
	}
	fitPlayerWindowBoundsToVideo(win, connectedDisplayWorkAreas(), float64(videoW)/float64(videoH))
	return true
}

func (a *app) togglePlayerFullScreen() {
	a.dispatchMu.RLock()
	fn := a.togglePlayerFullScreenFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
		return
	}
	a.player.fullScreen = !a.player.fullScreen
}

func (a *app) togglePlayerMiniMode() {
	a.dispatchMu.RLock()
	fn := a.togglePlayerMiniModeFn
	a.dispatchMu.RUnlock()
	if fn != nil {
		fn()
		return
	}
	a.player.miniMode = !a.player.miniMode
	if a.player.miniMode {
		a.player.drawerOpen = false
	}
}

// togglePlayerPiP is the single PiP entry point for the P shortcut and both
// menu items: the native surface's real Picture-in-Picture when the platform
// offers it, the in-app floating mini window otherwise. A surface that is not
// ready yet also falls back, so the shortcut never dead-ends.
func (a *app) togglePlayerPiP() {
	// PiP and the in-app Mini window are alternative "small player" modes. In
	// Mini, the PiP shortcut/menu returns to the full window instead of
	// stacking a native PiP panel on top of the Mini window.
	if a.player.miniMode {
		a.togglePlayerMiniMode()
		return
	}
	outcome, err := triggerPlayerPiP(a.activeNativeSurface(), a.togglePlayerMiniMode)
	if outcome == pipOutcomeFailed {
		msg := a.trPlayer("当前引擎不支持画中画")
		if err != nil {
			msg += localeColon(a.settings.language) + err.Error()
		}
		a.setNotice(msg, true)
	}
}

func (ex *playerExtraState) invalidateChannelList() {
	ex.playlistRev++
	ex.channelZapTarget = playerChannelZapTarget{}
	ex.chListCacheKey = playerChannelListKey{}
	ex.chListVisible = nil
	ex.chListSearch = nil
}

func (ex *playerExtraState) playlistCacheKey(playlist []model.Channel) playerChannelListKey {
	key := playerChannelListKey{length: len(playlist), revision: ex.playlistRev}
	if len(playlist) > 0 {
		key.first = &playlist[0]
	}
	return key
}

// playerChannelListVisible returns the cached indices of the playlist channels
// matching the drawer filter. 10k-channel playlists stay cheap because the O(n)
// filter runs only when the playlist, its revision, or the filter changes, and
// the list builds only the rows in view.
func (a *app) playerChannelListVisible() []int {
	return a.playerChannelListVisibleFor(a.player.channelFilter)
}

// playerChannelListVisibleFor filters the playlist by the given query text.
// The channel drawer passes its live filter signal's value so the list follows
// typing without remounting the input.
func (a *app) playerChannelListVisibleFor(filter string) []int {
	ex := a.playerExtra()
	playlist := a.player.playlist
	key := ex.playlistCacheKey(playlist)
	if key != ex.chListCacheKey {
		ex.chListCacheKey = key
		ex.chListVisible = nil
		ex.chListSearch = nil
	}
	if ex.chListVisible != nil && ex.chListFilter == filter {
		return ex.chListVisible
	}

	query := normalizedChannelQuery(filter)
	var visible []int
	if query == "" {
		visible = make([]int, len(playlist))
		for i := range visible {
			visible[i] = i
		}
	} else {
		if ex.chListSearch == nil {
			ex.chListSearch = make([]pagesLoweredChannel, len(playlist))
			for i, item := range playlist {
				ex.chListSearch[i] = newPagesLoweredChannel(item)
			}
		}
		visible = make([]int, 0, min(128, len(playlist)))
		for i, item := range ex.chListSearch {
			if item.matches(query) {
				visible = append(visible, i)
			}
		}
	}
	ex.chListFilter = filter
	ex.chListVisible = visible
	return visible
}

// buildPlayerCanvasMenu is the desktop right-click menu on the video canvas
// (APTV Ch. 7.6). Every entry mirrors an existing control, so a mouse-only
// session never needs the bottom dock.
func (a *app) buildPlayerCanvasMenu(m *ui.Menu) {
	c := ui.Current()
	ex := a.playerExtra()
	tr := i18n.Translator(a.settings.language)
	a.player.volumePopoverOpen = false
	ts := ui.Untrack(func() playerTransportStateInfo { return a.playerTransportState(tr) })
	m.Item(ts.label).Checked(ts.action == playerTransportPlayPause && a.player.playing).OnClick(func() {
		a.performPlayerTransportAction(ts.action)

	})
	if a.player.loadErr != "" {
		// The minimalist error view keeps a single reconnect pill; the heavier
		// escape hatch lives here, one right-click away.
		m.Item(tr("用增强引擎重试")).OnClick(func() {
			a.retryWithEnhancedEngine()

		})
	}
	muteLbl := tr("静音")
	if a.player.muted {
		muteLbl = tr("取消静音")
	}
	m.Item(muteLbl).Checked(a.player.muted).OnClick(func() {
		a.player.muted = !a.player.muted
		a.reportDLNAReceivedAudio(false, true)
		a.applyPlayerAudio(false, true)

	})
	fsLbl := a.playerShortcutMenuLabel(tr, "全屏 (F)", " (F)", "player.toggle_fullscreen")
	if a.player.fullScreen {
		fsLbl = a.playerShortcutMenuLabel(tr, "退出全屏 (F)", " (F)", "player.toggle_fullscreen")
	}
	m.Item(fsLbl).Checked(a.player.fullScreen).OnClick(func() {
		a.togglePlayerFullScreen()

	})
	m.Item(tr("迷你小窗 / 画中画")).Checked(a.player.miniMode || a.player.nativeSnap.PiPActive).OnClick(func() {
		a.togglePlayerPiP()

	})
	a.buildPlayerSleepTimerSubmenu(m, c.Now())
	shotCtxDisabled := ex.screenshotBusy || !a.canCapturePlayerScreenshot()
	m.Item(tr("画面截图 (S)")).Disabled(shotCtxDisabled).OnClick(func() {
		if !shotCtxDisabled {
			a.capturePlayerScreenshotAsync()

		}
	})
	m.Separator()

	mini := a.player.miniMode && !a.player.fullScreen
	m.Item(tr("在分屏中打开")).OnClick(func() {
		if a.player.channel != nil {
			a.openChannelInSplitAtRoute(a.player.channel, a.player.configID, a.player.activeRoute)

		}
	})
	if !mini || a.hasPlayerCompanionWindows() {
		m.Item(tr("投屏")).Checked(a.player.dlnaModalOpen).OnClick(func() {
			a.refreshDLNACastStatus()
			a.startDLNADiscoveryAsync()
			if a.hasPlayerCompanionWindows() {
				a.openPlayerCastWindow()
			} else if !mini {
				a.player.dlnaModalOpen = true
			}

		})
		m.Item(tr("查看节目单")).OnClick(func() {
			if a.hasPlayerCompanionWindows() {
				a.openPlayerEPGWindow()
			} else if !mini {
				a.player.drawerTab = 1
				a.player.drawerOpen = true
			}

		})
		m.Item(tr("简介")).Checked(a.player.drawerOpen && a.player.drawerTab == 0).OnClick(func() {
			if a.hasPlayerCompanionWindows() {
				a.openPlayerInfoWindow()
			} else if !mini {
				if a.player.drawerOpen && a.player.drawerTab == 0 {
					a.player.drawerOpen = false
				} else {
					a.player.drawerTab = 0
					a.player.drawerOpen = true
				}
			}

		})
	}
	m.Separator()

	if ch := a.player.channel; ch != nil {
		cfg := a.findConfigByID(a.player.configID)
		isFav := a.isChannelFavorited(cfg, ch)
		favLbl := tr("收藏")
		if isFav {
			favLbl = tr("取消收藏")
		}
		m.Item(favLbl).Checked(isFav).OnClick(func() {
			if err := a.toggleFavoriteFromConfig(cfg, ch); err != nil {
				a.setNotice(err.Error(), true)
			}

		})
	}
	if streamURL := a.activePlayerURL(); streamURL != "" {
		m.Item(tr("复制播放地址")).OnClick(func() {
			a.copyToClipboard(streamURL, "已复制链接")

		})
	}
	a.buildCurrentExternalPlayerMenu(m)
	if ch := a.activeRouteChannel(); ch != nil && isSplitFusionChannel(ch) {
		m.Separator()
		m.Item(tr("音画同步校准")).Checked(a.playerExtra().fusionCalOpen).OnClick(func() {
			a.openFusionCalibration()

		})
	}
}

func (a *app) renderPlayerChannelListDrawer(w *windowSignals) {
	tk := lobeTokens()
	tr := i18n.Translator(a.settings.language)
	ex := a.playerExtra()
	ui.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Gap(8)).Children(func() {
		filterEl := lobeInput(w.player.channelFilter, func() string { return tr("筛选播放列表频道...") }, nil, nil)
		filterEl.Label(tr("筛选播放列表频道"))
		filterEl.Key("pw-ch-filter")
		filterEl.Ref(&ex.filterInputEl)
		filterEl.OnChange(func() {
			a.player.channelFilter = w.player.channelFilter.Peek()
		})
		ui.Effect(func() {
			ex.filterFocused = ex.filterInputEl.Focused() || ex.filterInputEl.FocusWithin()
		})
		// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
		if len(a.player.playlist) == 0 {
			// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(tr("暂无频道列表")).Style(s.FontSize(13), s.TextColor(tk.TextDescription))
			return
		}
		// The filter lives outside the list's own rebuild: typing narrows the
		// rows without remounting (and blurring) the input, so the empty state
		// follows the filter signal instead of the build-time value.
		ui.Show(func() bool {
			return len(a.playerChannelListVisibleFor(w.player.channelFilter.Get())) == 0
		}, func() {
			ui.Text(tr("未找到匹配频道")).Style(s.FontSize(12.5), s.TextColor(tk.TextDescription))
		})
		playlist := a.player.playlist
		chList := ui.List(func() []int {
			return a.playerChannelListVisibleFor(w.player.channelFilter.Get())
		}, func(idx int) string {
			if idx >= 0 && idx < len(playlist) {
				return playlist[idx].Key()
			}
			return ""
		}, func(idx int, _ ui.ListRow) {
			if idx < 0 || idx >= len(playlist) {
				return
			}
			item := playlist[idx]
			configID := a.player.configID
			if idx < len(a.player.playlistConfigIDs) {
				configID = strings.TrimSpace(a.player.playlistConfigIDs[idx])
			}
			cfg := a.findConfigByID(configID)
			selected := idx == a.player.playlistIdx
			// TODO(mygo 1.0): .Radius(tk.BorderRadiusLG) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Radius(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			// TODO(mygo 1.0): .Background(tk.FillTertiary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.Background(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			card := ui.ButtonBase().Key("pw-ch-row-"+strconv.Itoa(idx)).Style(s.Width(s.Fill), s.Justify(s.Start), s.Align(s.Center), s.Padding(8, 10), s.Gap(8), s.Radius(tk.BorderRadiusLG), s.Background(tk.FillTertiary)).Label(item.Name()).Disabled(selected)
			if selected {
				// TODO(mygo 1.0): .Border is an attribute now: put s.Border(…) in the element's Style, given a signal or a function of the state
				// TODO(mygo 1.0): .Background is an attribute now: put s.Background(…) in the element's Style, given a signal or a function of the state
				card.Style(s.Background(tk.InfoFillTertiary)).Style(s.BorderWidth(1), s.BorderColor(tk.InfoBorder))
			} else {
				card.Style(s.Cursor(s.CursorPointer), s.Hover(s.Background(tk.FillSecondary)))
			}
			card.Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
					// TODO(mygo 1.0): .TextColor(tk.Text) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(item.Name()).Style(s.FontSize(12.5), s.FontWeight(500), s.TextColor(tk.Text), s.SingleLine(true))
					// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
					if group := item.Group(); group != "" && a.settings.showGroup && (cfg == nil || !cfg.HideGroup()) {
						// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Text(group).Style(s.FontSize(10.5), s.TextColor(tk.TextDescription), s.SingleLine(true))
					}
				})
				// TODO(mygo 1.0): this if runs once, as the view is made: if it depends on state, use ui.Show, ui.For or ui.Dynamic
				if selected {
					label := tr("当前")
					if a.player.playing && a.player.loadErr == "" && !a.activePlayerEnded() {
						label = tr("播放中")
					}
					lobeTag(label, display.TagInfo, display.TagSolid).Style(s.NoShrink(true))
				} else {
					// TODO(mygo 1.0): .TextColor(tk.TextSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(tr("播放")).Style(s.FontSize(11.5), s.TextColor(tk.TextSecondary), s.NoShrink(true), s.SingleLine(true))
				}
			})
			card.OnClick(func() {
				a.switchPlayerChannel(idx-a.player.playlistIdx, false)
			})
		})
		// TODO(mygo 1.0): .Gap is an attribute now: put s.Gap(…) in the element's Style, given a signal or a function of the state
		// TODO(mygo 1.0): .Padding is an attribute now: put s.Padding(…) in the element's Style, given a signal or a function of the state
		// TODO(mygo 1.0): .FillWidth is an attribute now: put s.FillWidth(…) in the element's Style, given a signal or a function of the state
		// TODO(mygo 1.0): .MinHeight is an attribute now: put s.MinHeight(…) in the element's Style, given a signal or a function of the state
		// TODO(mygo 1.0): .Grow is an attribute now: put s.Grow(…) in the element's Style, given a signal or a function of the state
		chList.Style(s.Grow(1)).Style(s.MinHeight(0)).Style(s.Width(s.Fill)).Style(s.Padding(0, 10, 0, 0)).Style(s.Gap(6))
		chList.Key("pw-ch-list")
	})
}

func (a *app) renderPlayerDLNAModal(isVOD bool, dur time.Duration) {
	winW := ui.Current().Size().Peek().Width
	width := float32(460)
	if winW > 0 {
		width = min(width, max(0, winW-48))
	}
	open := ui.NewSignal(true)
	lobeModalKeyed("pw-dlna-modal", open, func() {
		a.dlnaCastSeek.dragging = false
		a.dlnaCastSeek.dragChanged = false
		a.cancelDLNADiscovery()
		a.player.dlnaModalOpen = false
		a.publishUI(changePlayerChrome)
	}, func() {
		ui.Column().Style(s.Width(width), s.Gap(10)).Children(func() {
			a.renderPlayerDLNABody(isVOD, dur, false)
		})
	})
}

func (a *app) renderPlayerDLNABody(isVOD bool, dur time.Duration, standalone bool) {
	a.renderPlayerDLNABodyLang(isVOD, dur, standalone, i18n.ResolveLanguage(a.settings.language))
}

func (a *app) renderPlayerDLNABodyLang(isVOD bool, dur time.Duration, standalone bool, lang i18n.Lang) {
	c := ui.Current()
	tk := lobeTokens()
	tr := func(key string) string { return i18n.TForLang(lang, key) }

	renderRescan := func() {
		// TODO(mygo 1.0): c.Key is gone: give an element its key with .Key(k), and keyed rows with ui.For
		action.Button(tr("重新搜索"), action.ButtonProps{
			Variant: action.Default,
			Size:    theme.Small,
		}).Key("pw-dlna-rescan").Disabled(a.player.dlnaScanning).OnClick(func() {
			a.startDLNADiscoveryAsync()

		})
	}
	if !standalone {
		ui.Row().Style(s.Align(s.Center), s.Gap(8), s.NoShrink(true)).Children(func() {
			// TODO(mygo 1.0): .TextColor(tk.TextHeading) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(tr("DLNA 投屏设备")).Style(s.FontSize(15), s.FontWeight(600), s.TextColor(tk.TextHeading), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
			renderRescan()
			action.Button(tr("关闭"), action.ButtonProps{
				Variant: action.Text,
				Size:    theme.Small,
			}).Key("pw-dlna-close").OnClick(func() {
				a.cancelDLNADiscovery()
				a.player.dlnaModalOpen = false
				a.publishUI(changePlayerChrome)

			})
		})
		layout.Divider(layout.DividerProps{})
	}

	st := a.player.dlnaStatus
	castActive := st.State != "" && st.State != dlna.CastIdle
	castSection := func(variant layout.BlockVariant, padY, padX float32) ui.Element {
		if standalone {
			return ui.Column().Style(s.Width(s.Fill))
		}
		return layout.Block(layout.BlockProps{Variant: variant}).Style(s.Width(s.Fill)).Style(s.Padding(padY, padX))
	}

	// 投屏选项 section: relay switch plus the live cast status and its transports.
	castOptionsBody := func() {
		castSection(layout.BlockFilled, 10, 12).Children(func() {
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
				// TODO(mygo 1.0): .TextColor(tk.Text) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(tr("增强投屏（中继转封装）")).Style(s.FontSize(13), s.FontWeight(500), s.TextColor(tk.Text), s.Grow(1), s.MinWidth(0))
				enhSig := ui.NewSignal(a.player.dlnaEnhanced)
				enhSw := choice.Switch(enhSig, choice.SwitchProps{})
				enhSw.Key("pw-dlna-enhanced").Label(tr("增强投屏（中继转封装）"))
				enhSw.OnChange(func() {
					a.player.dlnaEnhanced = enhSig.Peek()
					// The non-HTTP warning and the relay-owned notice are
					// projected into this body: republish so they follow.
					a.publishUI(changePlayerChrome)
				})
			})
		})

		if castActive {
			controlsDisabled := st.State != dlna.CastCasting || a.dlnaCtrl == nil
			if standalone {
				layout.Divider(layout.DividerProps{})
			}
			status := castSection(layout.BlockOutlined, 10, 12).Style(s.Gap(8))
			if !standalone {
				status.Style(s.Background(tk.InfoFillTertiary)).Style(s.BorderWidth(1), s.BorderColor(tk.InfoBorder))
			}
			status.Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
					// TODO(mygo 1.0): .TextColor(tk.TextHeading) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(tr("正在投屏：")+st.DeviceName).Style(s.FontSize(13), s.FontWeight(600), s.TextColor(tk.TextHeading), s.Grow(1), s.MinWidth(0))
					lobeTag(tr(dlnaCastStateLabel(st.State)), display.TagInfo, display.TagSolid)
				})
				ui.Row().Style(s.Gap(6), s.Align(s.Center), s.Wrap(true)).Children(func() {
					action.Button(tr("播放"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("dlna-play").Disabled(controlsDisabled).OnClick(func() {
						if !controlsDisabled {
							a.runDLNACommandAsync("投屏播放", a.dlnaCtrl.Play, nil)

						}
					})
					action.Button(tr("暂停"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("dlna-pause").Disabled(controlsDisabled).OnClick(func() {
						if !controlsDisabled {
							a.runDLNACommandAsync("投屏暂停", a.dlnaCtrl.Pause, nil)

						}
					})
					muteLabel := tr("静音")
					muteVariant := action.Default
					if a.player.dlnaMuted {
						muteLabel = tr("取消静音")
						muteVariant = action.Primary
					}
					action.Button(muteLabel, action.ButtonProps{
						Variant: muteVariant,
						Size:    theme.Small,
					}).Key("dlna-mute").Disabled(controlsDisabled).OnClick(func() {
						if !controlsDisabled {
							nextMuted := !a.player.dlnaMuted
							a.player.dlnaMuted = nextMuted
							a.queueDLNAMuteAsync(nextMuted)
							// The button label and the companion snapshot both
							// print the mute state.
							a.publishUI(changePlayerChrome)

						}
					})
					action.Button(tr("停止投屏"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("dlna-stop").Style(s.TextColor(tk.Error)).Disabled(st.State == dlna.CastStopping || a.dlnaCtrl == nil).OnClick(func() {
						a.stopDLNACastAsync()

					})
					// OpenHome renderers only expose a Playlist service, so SetNext has
					// no AVTransport queue to fill: preloading is disabled with an
					// explanation instead of failing silently on the device.
					openHome := a.activeCastDeviceIsOpenHome(st.DeviceID)
					preloadTip := tr("让投屏设备提前准备播放列表中的下一个频道")
					if openHome {
						preloadTip = tr("该设备使用 OpenHome 播放列表，暂不支持预载下一频道")
					}
					action.Button(tr("预载下一频道"), action.ButtonProps{
						Variant: action.Default,
						Size:    theme.Small,
					}).Key("dlna-preload-next").Tooltip(preloadTip).
						Disabled(controlsDisabled || len(a.player.playlist) < 2 || openHome).OnClick(func() {
						if !controlsDisabled && !openHome {
							a.preloadNextChannelToDLNA()

						}
					})
				})
				ui.Row().Style(s.Gap(8), s.Align(s.Center), s.Width(s.Fill)).Children(func() {
					// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(tr("音量")).Style(s.FontSize(11.5), s.TextColor(tk.TextDescription))
					ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
						volSig := ui.NewSignal(a.player.dlnaVolume)
						a.watchPlayerDLNAVolumeSignal(volSig)
						volSl := choice.Slider(volSig, choice.SliderProps{Min: 0, Max: 100, Disabled: controlsDisabled})
						volSl.Key("dlna-vol").Label(tr("音量"))
						volSl.OnChange(func() {
							if controlsDisabled {
								return
							}
							a.player.dlnaVolume = volSig.Peek()
							a.queueDLNAVolumeAsync(int(volSig.Peek()))
						})
					})
				})
				castSeekable, castDur := a.activeDLNACastSeekWindow(isVOD, dur)
				if castSeekable && castDur > 0 {
					ui.Row().Style(s.Gap(8), s.Align(s.Center), s.Width(s.Fill)).Children(func() {
						// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Text(tr("进度")).Style(s.FontSize(11.5), s.TextColor(tk.TextDescription))
						seekSig := ui.NewSignal(a.player.dlnaSeekPos)
						a.watchPlayerDLNASeekSignal(seekSig)
						// The duration is projected, not structural: a renderer
						// correcting 10:00 to 10:01 updates this readout (and the
						// seek target) without remounting the slider mid-drag.
						durSig := ui.NewSignal(castDur)
						a.watchPlayerDLNACastDurationSignal(durSig)
						ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
							// playerCastStructureKey carries trackGen, so every track
							// gets its own freshly mounted dlna-seek slider. Record the
							// generation this slider was mounted for: a change event
							// from a slider mounted for another track must never seek.
							mountedTrackGen := a.dlnaCastSeek.trackGen
							seekSl := choice.Slider(seekSig, choice.SliderProps{Min: 0, Max: 1, Disabled: controlsDisabled})
							seekSl.Key("dlna-seek").Label(tr("进度"))
							// The renderer's polled position projects into the slider;
							// while the user drags it, the projection must wait so the
							// thumb never fights the pointer.
							seekSl.OnPress(func(down bool) {
								a.dlnaCastSeek.dragging = down
								if down {
									a.dlnaCastSeek.dragGen = a.dlnaCastSeek.trackGen
								}
							})
							seekSl.OnChange(func() {
								if controlsDisabled {
									return
								}
								// A change belongs to the track this slider was mounted
								// for. Once the renderer advances, the track generation
								// changes and the panel remounts this slider; a change
								// event from the retired slider (a held pointer's move
								// before the new panel paints, or a recycled widget)
								// must never seek the new track.
								if mountedTrackGen != a.dlnaCastSeek.trackGen {
									return
								}
								// A held drag pressed on another track must not seek
								// either. Keyboard changes (the arrows, Home and End)
								// come with no press, so the mounted generation above
								// alone admits them; requiring a drag here would reject
								// them.
								if a.dlnaCastSeek.dragging && a.dlnaCastSeek.dragGen != a.dlnaCastSeek.trackGen {
									return
								}
								a.player.dlnaSeekPos = seekSig.Peek()
								// Seek against the live duration: it is not part of
								// the panel's key anymore, so the value captured at
								// mount may be a renderer report or two behind.
								_, liveDur := a.activeDLNACastSeekWindow(isVOD, dur)
								a.queueDLNASeekAsync(time.Duration(seekSig.Peek() * float64(liveDur)))
							})
							// Defense in depth: unmounting this slider mid-drag
							// (modal closed, panel remounted) can never strand the
							// drag gate and block renderer position polls forever.
							ui.OnCleanup(func() {
								a.dlnaCastSeek.dragging = false
								a.dlnaCastSeek.dragChanged = false
							})
						})
						ui.Text(func() string {
							d := durSig.Get()
							return formatMediaTimeReadout(time.Duration(seekSig.Get()*float64(d)), d)
						}).Style(s.FontSize(11.5), s.Font("monospace"), s.TextColor(tk.TextDescription), s.NoShrink(true), s.SingleLine(true))
					})
				} else {
					a.dlnaCastSeek.dragging = false
					a.dlnaCastSeek.dragChanged = false
				}
			})
		}
		// Proactive guidance before the user hits a failed cast: a non-HTTP source
		// cannot be pulled by a renderer, and the enhanced relay owns the stream
		// for as long as the cast runs. The banners key on their own generation:
		// a warning or error arriving while the user drags a slider remounts
		// this subtree alone.
		ui.DynamicOn(func() string { return a.playerCastBannerSignal().Get() }, func(_ string) {
			st := a.player.dlnaStatus
			castActive := st.State != "" && st.State != dlna.CastIdle
			if raw := a.activePlayerURL(); raw != "" && !a.player.dlnaEnhanced && !isHTTPOrHTTPSURL(raw) {
				feedback.Alert(tr("该频道不是 HTTP/HTTPS 流，投屏设备无法直接拉流，请开启「增强投屏」后重试"), feedback.AlertProps{Type: feedback.Warning})
			}
			if castActive && st.Enhanced {
				feedback.Alert(tr("增强投屏由本机中继转发，请保持应用运行；关闭应用会中断投屏"), feedback.AlertProps{Type: feedback.Info})
			}
			if st.Warning != "" {
				feedback.Alert(tr("提示：")+tr(st.Warning), feedback.AlertProps{Type: feedback.Warning})
			}
			if st.Error != "" {
				feedback.Alert(tr(st.Error), feedback.AlertProps{Type: feedback.Error})
			}
		})
	}

	// 局域网设备 section: discovery progress, empty state, or the device list.
	devicesBody := func() {
		if a.player.dlnaScanning {
			castSection(layout.BlockFilled, 16, 12).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Gap(8)).Children(func() {
					feedback.Spin(feedback.SpinProps{Size: theme.Small}, nil).Style(s.AlignSelf(s.Center))
					// TODO(mygo 1.0): .TextColor(tk.TextSecondary) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(tr("正在局域网搜索 UPnP / DLNA 投屏设备...")).Style(s.FontSize(12.5), s.TextColor(tk.TextSecondary))
				})
			})
		} else if len(a.player.dlnaDevices) == 0 {
			castSection(layout.BlockFilled, 16, 12).Children(func() {
				ui.Column().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Gap(4)).Children(func() {
					// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
					ui.Text(tr("未发现局域网 DLNA 设备")).Style(s.FontSize(13), s.TextColor(tk.TextDescription))
					ui.DynamicOn(func() string { return a.playerCastBannerSignal().Get() }, func(_ string) {
						if a.player.dlnaScanErr != "" {
							// TODO(mygo 1.0): .TextColor(tk.Error) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
							ui.Text(a.player.dlnaScanErr).Style(s.FontSize(11.5), s.TextColor(tk.Error))
						}
					})
				})
			})
		} else {
			castSection(layout.BlockFilled, 8, 10).Style(s.Gap(6)).Children(func() {
				for i, dev := range a.player.dlnaDevices {
					if i > 0 {
						layout.Divider(layout.DividerProps{})
					}
					ui.Row().Key("dlna-dev-"+dev.ID).Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8), s.Padding(4, 2)).Children(func() {
						ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
							ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(5)).Children(func() {
								// TODO(mygo 1.0): .TextColor(tk.Text) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
								ui.Text(dev.FriendlyName).Style(s.FontSize(12.5), s.FontWeight(500), s.TextColor(tk.Text), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
								if dev.OpenHomePlaylistControlURL != "" {
									lobeTag("OpenHome", display.TagInfo, display.TagOutlined)
								}
							})
							sub := strings.TrimSpace(dev.Manufacturer + " " + dev.ModelName)
							if sub == "" {
								sub = dev.AVTransportURL
							}
							if dev.OpenHomePlaylistControlURL != "" {
								if sub != "" {
									sub += " · "
								}
								sub += tr("OpenHome 播放列表设备")
							}
							// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
							ui.Text(sub).Style(s.FontSize(10.5), s.TextColor(tk.TextDescription), s.SingleLine(true))
						})
						action.Button(tr("投屏"), action.ButtonProps{
							Variant: action.Primary,
							Size:    theme.Small,
						}).Key("dlna-cast-" + dev.ID).Disabled(st.State == dlna.CastPreparing || st.State == dlna.CastConnecting || st.State == dlna.CastStopping).OnClick(func() {
							a.castToDLNADeviceAsync(dev)

						})
					})
				}
			})
		}
	}

	// 接收投屏 section: this machine acting as a DLNA renderer.
	receiverBody := func() {
		recvBusy := a.dlnaRecvTransitioning()
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Column().Style(s.Grow(1), s.Gap(2)).Children(func() {
				// TODO(mygo 1.0): .TextColor(tk.Text) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(tr("本机作为 DLNA 接收端")).Style(s.FontSize(13), s.FontWeight(500), s.TextColor(tk.Text))
				// The receiver's address/error text follows the banner
				// generation in place, so a status update never remounts the
				// switch or the cast sliders above it.
				ui.DynamicOn(func() string { return a.playerCastBannerSignal().Get() }, func(_ string) {
					desc := ""
					if a.dlnaRecvRunning {
						desc = tr("运行中：") + a.dlnaRecvAddr
						if a.dlnaRecvErr != "" {
							desc += " (" + a.dlnaRecvErr + ")"
						}
					} else if a.dlnaRecvErr != "" {
						desc = a.dlnaRecvErr
					}
					if desc != "" {
						// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
						ui.Text(desc).Style(s.FontSize(11), s.TextColor(tk.TextDescription))
					}
				})
			})
			recvSig := ui.NewSignal(a.dlnaRecvRunning)
			a.watchPlayerDLNAReceiverSignal(recvSig)
			recvSw := choice.Switch(recvSig, choice.SwitchProps{})
			recvSw.Key("pw-dlna-recv-sw").Label(tr("本机作为 DLNA 接收端")).Disabled(recvBusy)
			// OnChange, never OnClick: ChoiceBase owns OnClick to flip the bound
			// signal, so an OnClick here would overwrite that flip and leave the
			// switch frozen while the receiver started or stopped.
			recvSw.OnChange(func() {
				if recvSig.Peek() == a.dlnaRecvRunning {
					return
				}
				a.toggleDLNAReceiverFromPlayer()
			})
		})
		if a.dlnaRecvRunning && a.dlnaRecvAddr != "" {
			// APTV Ch. 9: a running receiver is only useful if senders can find
			// it, so surface its name and the upload endpoint with a copy action.
			recvName := tr("饼干TV")
			if a.dlnaRecv != nil && strings.TrimSpace(a.dlnaRecv.FriendlyName) != "" {
				recvName = strings.TrimSpace(a.dlnaRecv.FriendlyName)
			}
			uploadURL := "http://" + a.dlnaRecvAddr + "/media/upload"
			// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(tr("接收端名称：")+recvName).Style(s.FontSize(11), s.TextColor(tk.TextDescription), s.SingleLine(true))
			ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(6)).Children(func() {
				// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
				ui.Text(uploadURL).Style(s.FontSize(11), s.Font("monospace"), s.TextColor(tk.TextDescription), s.Grow(1), s.MinWidth(0), s.SingleLine(true))
				action.CopyButton(uploadURL, action.CopyButtonProps{Size: theme.Small})
			})
			// TODO(mygo 1.0): .TextColor(tk.TextDescription) became an attribute of a style made once, as the view runs once: if it changes, give the attribute a signal or a function reading signals, s.TextColor(func() … {…}), or the style s.Dynamic(func() s.Attr {…})
			ui.Text(tr("其他设备可向该地址 POST 媒体文件进行推送播放")).Style(s.FontSize(10.5), s.TextColor(tk.TextDescription), s.SingleLine(true))
		}
	}

	if standalone {
		lobeSettingsGroup(func() string { return tr("投屏") + " · " + tr("设置") }, func() {
			ui.Column().Style(s.Width(s.Fill), s.Gap(8), s.Padding(8)).Children(func() { castOptionsBody() })
		})
		lobeSettingsGroup(func() string { return tr("DLNA 投屏设备") }, func() {
			ui.Column().Style(s.Width(s.Fill), s.Gap(8), s.Padding(8)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Justify(s.End)).Children(renderRescan)
				devicesBody()
			})
		})
		lobeSettingsGroup(func() string { return tr("接收投屏") }, func() {
			ui.Column().Style(s.Width(s.Fill), s.Gap(8), s.Padding(8)).Children(func() { receiverBody() })
		})
		return
	}

	// Responsive list height: a 400px-tall window still shows the device list
	// without pushing the receiver switch off screen, while a tall window uses
	// the extra room instead of leaving it empty.
	winH := c.Size().Peek().Height
	listMaxH := float32(260)
	if winH > 0 {
		listMaxH = max(260, min(420, winH-180))
	}
	layout.ScrollArea(layout.ScrollAreaProps{}, func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(10), s.Padding(0, 4, 4, 0)).Children(func() {
			castOptionsBody()
			devicesBody()
			layout.Divider(layout.DividerProps{})
			receiverBody()
		})
	}).Key("pw-dlna-body-scroll").Style(s.Width(s.Fill)).Style(s.MaxHeight(listMaxH))
}

// playerHUDLogoMetrics computes APTV-style adaptive dimensions (width, height,
// corner radius) for a trimmed logo in the player Info HUD:
//   - TV channels (isChannel == true) render in natural visual balance beside the
//     15.5px channel title: wide wordmarks (aspect > 1.25) render borderless at 26px
//     tall (width 42..84px); square/circular badges render at 28x28 with 7px radius.
//   - Non-channel playback (local files / quick play) stays slightly smaller (20px tall
//     wide, 22x22 square) so generic icons remain understated.
func playerHUDLogoMetrics(bmpW, bmpH int, isChannel bool) (w, h, radius float32) {
	if bmpW <= 0 || bmpH <= 0 {
		if isChannel {
			return 28, 28, 7
		}
		return 22, 22, 6
	}
	ratio := float32(bmpW) / float32(bmpH)
	if isChannel {
		if ratio > 1.25 {
			h = 26
			w = max(42, min(84, h*ratio))
			return w, h, 0
		}
		return 28, 28, 7
	}
	if ratio > 1.25 {
		h = 20
		w = max(28, min(64, h*ratio))
		return w, h, 0
	}
	return 22, 22, 6
}
