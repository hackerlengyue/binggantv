package main

import (
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
)

type desktopNowPlaying interface {
	Set(mygo.NowPlayingInfo)
	Clear()
	OnCommand(func(mygo.MediaCommand, time.Duration)) func()
}

const desktopWakeLockReason = "binggantv video playback"

// Platforms with whole-app hiding can subscribe to its visibility changes.
var observeDesktopAppHidden func(func(bool)) func()

// desktopWindowOccluded reports whether the platform considers a window fully
// covered by another window, off screen or on another Space. desktop_media_power_darwin.go
// installs the AppKit query; platforms without an occlusion concept leave it nil.
var desktopWindowOccluded func(win *mygo.Window) bool

// observeDesktopWindowOcclusion subscribes to the platform's window occlusion
// notifications so a covered window releases the display wake lock at once
// instead of on the next throttled hidden-state check.
// desktop_media_power_darwin.go installs it; it stays nil elsewhere.
var observeDesktopWindowOcclusion func(changed func()) func()

// desktopMediaSwitchGuardWindow rejects timeline-specific OS media commands
// (MediaSeek) that arrive immediately after a live channel switch. MyGo
// v0.10.0's NowPlaying.OnCommand carries no per-track generation token
// (Windows SMTC agile delegates call b.post asynchronously, and macOS
// MPRemoteCommandCenter dispatches via runOnMain), so a Seek triggered for
// channel A can land in OnCommand right after channel B has been published.
// Play/Pause/Next/Previous remain responsive across switches while still being
// gated by loadReqID.
const desktopMediaSwitchGuardWindow = 250 * time.Millisecond

// desktopMediaStopSettleWindow is the wider native-delivery window that
// attributes a MediaStop to the load that was still being torn down. A Stop
// closes the player, so unlike Seek it cannot be verified against the current
// timeline: a Stop pressed for channel A and held in MyGo's asynchronous
// native queue can arrive well after channel B is published (and past the
// short switch guard) with no track token to tell the two apart. Until the new
// load has settled, such a Stop must not close channel B.
const desktopMediaStopSettleWindow = time.Second

// desktopMediaPlayerChanges covers every player projection a media command can
// touch: a command may pause, seek, stop or switch the channel, changing the
// chrome title, transport state, live guide and audio/subtitle tracks.
const desktopMediaPlayerChanges = changePlayerChrome | changePlayerTransport | changePlayerGuide | changePlayerCaptions

// desktopMediaPlaybackChanges is what parking or waking playback changes: the
// player's transport state and the split tiles paused for sleep.
const desktopMediaPlaybackChanges = changePlayerTransport | changeSplitTiles

type desktopPower interface {
	KeepAwake(string, bool) func()
	OnSuspend(func()) func()
	OnResume(func()) func()
}

// desktopPowerScreenLock is an optional extension implemented by mygo.Power for
// lock/unlock screen events so wake assertions downgrade while the screen is locked.
type desktopPowerScreenLock interface {
	OnLockScreen(func()) func()
	OnUnlockScreen(func()) func()
}

var _ desktopPowerScreenLock = mygo.Power

type desktopNetwork interface {
	Status() mygo.NetworkStatus
	OnChanged(func(mygo.NetworkStatus)) func()
}

type desktopMediaPowerHooks struct {
	nowPlaying     desktopNowPlaying
	power          desktopPower
	network        desktopNetwork
	refreshNetwork func()
	onAppHidden    func(func(bool)) func()
	afterFunc      func(time.Duration, func()) func()
	// playerHidden / splitHidden report whether the player or split window is
	// minimized or hidden. Nil uses the live window; tests inject them.
	playerHidden func() bool
	splitHidden  func() bool
	// windowOffScreen reports whether the live player or split window cannot
	// present its video: minimized, ordered out, or fully occluded. Nil falls
	// back to the MyGo window flags plus the platform occlusion query; tests
	// inject it to model windows without AppKit.
	windowOffScreen func(win *mygo.Window) bool
	// observeWindowOcclusion subscribes to native window occlusion changes;
	// nil on platforms without them.
	observeWindowOcclusion func(changed func()) func()
	// wakeReason overrides the KeepAwake assertion reason. Production defaults
	// to ASCII desktopWakeLockReason so Windows `powercfg /requests` stays clean.
	wakeReason string
	// now returns the current time for switch-guard evaluation; nil defaults to
	// time.Now. switchGuardWindow guards cross-switch MediaSeek races across
	// MyGo's native queue and enables the wider MediaStop settle window; zero
	// disables the time-based guards in legacy synchronous unit tests.
	now               func() time.Time
	switchGuardWindow time.Duration
}

// Position is published on a seek or when this metadata changes. MyGo advances
// the system timeline at the advertised rate between updates.
type desktopNowPlayingMetadata struct {
	title, artist, album string
	duration             time.Duration
	rate                 float64
	state                mygo.PlaybackState
	commands             mygo.MediaCommand
	loadReqID            uint64
	attached             bool
}

type desktopPlaybackResume struct {
	loadReqID uint64
	cancel    func()
}

type desktopSplitResume struct {
	cancel func()
}

type desktopHiddenRelayPoll struct {
	cancel func()
}

type desktopMediaPowerState struct {
	hooks       desktopMediaPowerHooks
	started     bool
	unsubscribe []func()
	metadata    desktopNowPlayingMetadata
	published   bool
	// publishedMu guards the cross-thread snapshot of the currently published
	// playback load so OS media-command callbacks can capture loadReqID without
	// racing UI-thread player state and reject stale commands after a switch.
	publishedMu         sync.Mutex
	publishedActive     bool
	publishedLoadReqID  uint64
	publishedSwitchedAt time.Time
	// publishedClearedAt records when published playback last transitioned to
	// cleared Now Playing. A load republished shortly after a clear arms the
	// Stop settle window at the republish, so a native Stop queued for the
	// session that just closed cannot close the newly reopened one.
	publishedClearedAt time.Time
	releaseDisplay     func()
	// wakeDisplay records whether releaseDisplay holds a display assertion
	// (screen stays on) or a system-only one (no idle sleep, screen may dim).
	wakeDisplay  bool
	suspended    bool
	screenLocked bool
	appHidden    bool
	resume       *desktopPlaybackResume
	// splitResume tracks the delayed reconnect of split tiles paused for sleep.
	splitResume     *desktopSplitResume
	hiddenRelayPoll *desktopHiddenRelayPoll
	online          bool

	// Now Playing labels are rebuilt from config and EPG lookups; playerView
	// publishes every frame, so they are cached per load / guide / programme.
	labels desktopNowPlayingLabels

	hiddenCheckedAt      time.Time
	hiddenCached         bool
	playerHiddenKnown    bool
	splitHiddenCheckedAt time.Time
	splitHiddenCached    bool
	splitHiddenKnown     bool
}

// desktopNowPlayingLabels caches the Now Playing album (owning playlist title)
// per load request and the current programme title per live guide until the
// programme boundary.
type desktopNowPlayingLabels struct {
	albumValid    bool
	albumReqID    uint64
	albumConfigID string
	// albumConfigRev / albumConfigFound are part of the album cache key: a rename
	// bumps the owning config's revision and a delete clears its lookup, so the
	// cached title must be rebuilt then, not kept for the load's lifetime
	// (BUG-072).
	albumConfigRev   uint64
	albumConfigFound bool
	album            string

	progValid bool
	progReqID uint64
	progEPG   *epg.LookupResult
	progSince time.Time
	progUntil time.Time
	progTitle string
}

// Entries belong to the app lifetime, including gaps between player windows.
// Initialization, playback updates and teardown run on the UI thread.
var desktopMediaPowerByApp sync.Map // *app -> *desktopMediaPowerState

func (a *app) desktopMediaPower() *desktopMediaPowerState {
	value, _ := desktopMediaPowerByApp.Load(a)
	state, _ := value.(*desktopMediaPowerState)
	return state
}

func defaultDesktopMediaPowerHooks(a *app) desktopMediaPowerHooks {
	var refresh func()
	if a != nil {
		refresh = a.refreshNetworkStatusAsync
	}
	return desktopMediaPowerHooks{
		nowPlaying:             mygo.NowPlaying,
		power:                  mygo.Power,
		network:                mygo.Network,
		refreshNetwork:         refresh,
		onAppHidden:            observeDesktopAppHidden,
		wakeReason:             desktopWakeLockReason,
		now:                    time.Now,
		switchGuardWindow:      desktopMediaSwitchGuardWindow,
		observeWindowOcclusion: observeDesktopWindowOcclusion,
		afterFunc: func(delay time.Duration, fn func()) func() {
			timer := time.AfterFunc(delay, fn)
			return func() { timer.Stop() }
		},
	}
}

func (a *app) initDesktopMediaAndPower() func() {
	if a == nil || !a.isLiveUI() {
		return func() {}
	}
	return a.initDesktopMediaAndPowerWithHooks(defaultDesktopMediaPowerHooks(a), func(start func()) {
		if mygo.App.IsReady() {
			start()
		} else {
			mygo.App.WhenReady(start)
		}
	})
}

func (a *app) initDesktopMediaAndPowerWithHooks(hooks desktopMediaPowerHooks, whenReady func(func())) func() {
	value, loaded := desktopMediaPowerByApp.LoadOrStore(a, &desktopMediaPowerState{hooks: hooks})
	state := value.(*desktopMediaPowerState)
	if !loaded {
		whenReady(func() {
			if a.desktopMediaPower() != state {
				return
			}
			state.online = hooks.network.Status().Online
			state.started = true
			state.unsubscribe = []func(){
				hooks.nowPlaying.OnCommand(func(cmd mygo.MediaCommand, position time.Duration) {
					receivedAt := state.now()
					targetReqID, active, switchedAt := state.currentPublishedLoad()
					if !active {
						return
					}
					switch cmd {
					case mygo.MediaStop:
						// A Stop that was queued for the previous load must not
						// close the channel that replaced it.
						if state.stopSettling(switchedAt, receivedAt) {
							return
						}
					case mygo.MediaSeek:
						if state.switchGuardActive(switchedAt, receivedAt) {
							return
						}
					}
					state.dispatch(a, desktopMediaPlayerChanges, func() {
						a.handleDesktopMediaCommandForLoad(cmd, position, targetReqID)
					})
				}),
				hooks.power.OnSuspend(func() {
					state.dispatch(a, desktopMediaPlaybackChanges, func() { state.suspend(a) })
				}),
				hooks.power.OnResume(func() {
					state.dispatch(a, desktopMediaPlaybackChanges, func() { state.wake(a) })
				}),
				hooks.network.OnChanged(func(status mygo.NetworkStatus) {
					// A network transition can touch any window: the status
					// indicators, notices, and playback recovery in the player
					// and split windows.
					state.dispatch(a, changeAll, func() { state.networkChanged(a, status) })
				}),
			}
			if locker, ok := hooks.power.(desktopPowerScreenLock); ok {
				state.unsubscribe = append(state.unsubscribe,
					locker.OnLockScreen(func() {
						state.dispatch(a, desktopMediaPlaybackChanges, func() { state.lockScreen(a) })
					}),
					locker.OnUnlockScreen(func() {
						state.dispatch(a, desktopMediaPlaybackChanges, func() { state.unlockScreen(a) })
					}),
				)
			}
			if hooks.onAppHidden != nil {
				state.unsubscribe = append(state.unsubscribe, hooks.onAppHidden(func(hidden bool) {
					state.appHidden = hidden
					state.hiddenCheckedAt, state.splitHiddenCheckedAt = time.Time{}, time.Time{}
					a.syncDesktopDisplayAwake()
				}))
			}
			if hooks.observeWindowOcclusion != nil {
				state.unsubscribe = append(state.unsubscribe, hooks.observeWindowOcclusion(func() {
					// AppKit posts occlusion changes on the main thread: a window
					// became fully covered, was uncovered, moved off screen or
					// switched Space. Drop the throttled hidden cache and
					// re-evaluate the wake level now instead of up to a second
					// later.
					state.hiddenCheckedAt, state.splitHiddenCheckedAt = time.Time{}, time.Time{}
					a.syncDesktopDisplayAwake()
				}))
			}
			a.syncDesktopPlaybackState()
		})
	}
	return func() {
		if a.desktopMediaPower() == state {
			a.shutdownDesktopMediaAndPower()
		}
	}
}

// dispatch runs fn on the UI thread for this state, publishing the uiChange
// domains fn may mutate once the batch drains.
func (s *desktopMediaPowerState) dispatch(a *app, changes uiChange, fn func()) {
	a.dispatchUI(changes, func() {
		if a.desktopMediaPower() == s && !a.isShuttingDown() {
			fn()
		}
	})
}

func (s *desktopMediaPowerState) now() time.Time {
	if s != nil && s.hooks.now != nil {
		return s.hooks.now()
	}
	return time.Now()
}

func (s *desktopMediaPowerState) setPublishedLoad(active bool, loadReqID uint64) {
	s.publishedMu.Lock()
	defer s.publishedMu.Unlock()
	if !active {
		if s.publishedActive {
			// Retain when Now Playing was last cleared: a session reopened
			// shortly afterwards must still reject the closed session's
			// delayed native Stop. Repeated no-op clears do not refresh it.
			s.publishedClearedAt = s.now()
		}
		s.publishedActive = false
		s.publishedLoadReqID = 0
		s.publishedSwitchedAt = time.Time{}
		return
	}
	now := s.now()
	switch {
	case s.publishedActive && s.publishedLoadReqID != 0 && s.publishedLoadReqID != loadReqID:
		s.publishedSwitchedAt = now
	case !s.publishedActive && !s.publishedClearedAt.IsZero() &&
		commandSettling(s.publishedClearedAt, now, s.stopSettleWindow()):
		// Playback was republished shortly after the previous session cleared
		// Now Playing. Arm the settle window at the republish so a Stop queued
		// for that session is ignored instead of closing this one.
		s.publishedSwitchedAt = now
	}
	s.publishedActive = true
	s.publishedLoadReqID = loadReqID
}

func (s *desktopMediaPowerState) currentPublishedLoad() (uint64, bool, time.Time) {
	s.publishedMu.Lock()
	defer s.publishedMu.Unlock()
	return s.publishedLoadReqID, s.publishedActive, s.publishedSwitchedAt
}

func (s *desktopMediaPowerState) switchGuardActive(switchedAt, receivedAt time.Time) bool {
	if s == nil {
		return false
	}
	return commandSettling(switchedAt, receivedAt, s.hooks.switchGuardWindow)
}

// stopSettleWindow is the native-delivery window applied to MediaStop. A
// non-positive switch guard disables the guard entirely (legacy synchronous
// hosts and unit tests), so the settle window follows it rather than arming
// on its own.
func (s *desktopMediaPowerState) stopSettleWindow() time.Duration {
	if s == nil || s.hooks.switchGuardWindow <= 0 {
		return 0
	}
	return desktopMediaStopSettleWindow
}

func (s *desktopMediaPowerState) stopSettling(switchedAt, receivedAt time.Time) bool {
	if s == nil {
		return false
	}
	return commandSettling(switchedAt, receivedAt, s.stopSettleWindow())
}

// commandSettling reports whether receivedAt falls inside the settle window
// that starts at a channel switch. Wall-clock jumps backwards (receivedAt
// before switchedAt) do not count as settling, so a Stop is never suppressed
// indefinitely by a clock correction.
func commandSettling(switchedAt, receivedAt time.Time, window time.Duration) bool {
	if window <= 0 || switchedAt.IsZero() {
		return false
	}
	elapsed := receivedAt.Sub(switchedAt)
	return elapsed >= 0 && elapsed < window
}

func (a *app) handleDesktopMediaCommandForLoad(cmd mygo.MediaCommand, position time.Duration, expectedReqID uint64) {
	if !a.player.sessionActive || a.player.channel == nil {
		return
	}
	if a.player.loadReqID != expectedReqID {
		return
	}
	// MyGo v0.10 converts the system toggle into MediaPlay or MediaPause
	// before calling OnCommand and enables the toggle with those commands.
	switch cmd {
	case mygo.MediaPlay:
		switch {
		case a.player.loadErr != "":
			a.reconnectDesktopPlayer(true)
		case a.desktopPlayerEnded():
			a.performPlayerTransportAction(playerTransportReplay)
		case !a.player.playing:
			a.togglePlayerPlayPause()
		}
	case mygo.MediaPause:
		if a.player.playing || a.playerWakeReconnectPending() {
			a.setPlayerPlaying(false)
			a.setReceivedTransportState("PAUSED_PLAYBACK")
		}
	case mygo.MediaNext:
		a.switchPlayerChannel(1, false)
	case mygo.MediaPrevious:
		a.switchPlayerChannel(-1, false)
	case mygo.MediaStop:
		if win := a.currentPlayerWindow(); win != nil {
			win.Close()
		} else {
			a.closePlayerSession()
		}
	case mygo.MediaSeek:
		if a.player.loading {
			return
		}
		if dur := a.effectivePlayerDuration(); dur > 0 {
			a.seekPlayerTo(position, dur)
		}
	}
}

func (a *app) syncDesktopPlaybackState() {
	a.syncDesktopDisplayAwake()
	a.syncDesktopNowPlaying()
}

func (a *app) syncDesktopNowPlaying() {
	a.publishDesktopNowPlaying(false)
	a.notifyTrayStateChanged()
}

func (a *app) publishDesktopNowPlaying(seeked bool) {
	s := a.desktopMediaPower()
	if s == nil || !s.started {
		return
	}
	ch := a.player.channel
	if !a.player.sessionActive || ch == nil {
		s.clearNowPlaying()
		return
	}
	info := desktopNowPlayingMetadata{
		title:     ch.Name(),
		artist:    ch.Group(),
		album:     i18n.T(a.settings.language, desktopAppName),
		duration:  a.effectivePlayerDuration(),
		rate:      1,
		commands:  mygo.MediaPlay | mygo.MediaPause | mygo.MediaStop,
		loadReqID: a.player.loadReqID,
		attached:  a.activePlayerAttached(),
	}
	if a.isDesktopLivePlayback(info.duration) {
		if title := s.nowPlayingProgrammeTitle(a, time.Now()); title != "" {
			info.artist = title
		}
	}
	if album := s.nowPlayingAlbum(a); album != "" {
		info.album = album
	}
	if idx := a.player.rateIdx; idx >= 0 && idx < len(rateValues) {
		info.rate = rateValues[idx]
	}
	switch {
	case a.player.loadErr != "" || a.desktopPlayerEnded():
		info.state = mygo.PlaybackStopped
	case a.player.playing && !a.player.loading && !a.activePlayerBuffering() &&
		(!a.hasNativePlayer() || a.activePlayerPlaying()) &&
		!a.playerSleepProtected() && !a.playerExtra().fusionSyncHoldActive:
		info.state = mygo.PlaybackPlaying
	default:
		info.state = mygo.PlaybackPaused
	}
	if len(a.player.playlist) > 1 {
		info.commands |= mygo.MediaNext | mygo.MediaPrevious
	}
	var pos time.Duration
	if info.duration > 0 && !a.player.loading {
		info.commands |= mygo.MediaSeek
	}
	if s.published && s.metadata == info && !seeked {
		s.setPublishedLoad(true, info.loadReqID)
		return
	}
	if info.duration > 0 {
		pos = min(max(a.currentPlayerPosition(), 0), info.duration)
	}
	s.metadata, s.published = info, true
	s.hooks.nowPlaying.Set(mygo.NowPlayingInfo{
		Title: info.title, Artist: info.artist, Album: info.album,
		Duration: info.duration, Position: pos, Rate: info.rate,
		State: info.state, Commands: info.commands,
	})
	s.setPublishedLoad(true, info.loadReqID)
}

func (s *desktopMediaPowerState) clearNowPlaying() {
	s.setPublishedLoad(false, 0)
	if s.published {
		s.published = false
		s.hooks.nowPlaying.Clear()
	}
}

// nowPlayingAlbum returns the owning playlist's title for the current load,
// cached per load request, owning config and config revision. Playback with no
// owning config (Quick Play, a dropped local file) keeps the app name instead of
// borrowing whatever config the main window happens to show.
//
// The load request alone is not a sufficient key: renaming or deleting the
// playing channel's config leaves loadReqID untouched, so the cache would answer
// the first title for the rest of that load and the OS Now Playing panel would
// keep showing a name the user already changed (BUG-072).
func (s *desktopMediaPowerState) nowPlayingAlbum(a *app) string {
	l := &s.labels
	configID := strings.TrimSpace(a.player.configID)
	cfg := a.findConfigByID(configID)
	rev := a.configRevs[configID]
	if l.albumValid && l.albumReqID == a.player.loadReqID && l.albumConfigID == a.player.configID &&
		l.albumConfigRev == rev && l.albumConfigFound == (cfg != nil) {
		return l.album
	}
	album := ""
	if cfg != nil {
		album = strings.TrimSpace(cfg.Title)
	}
	l.albumValid, l.albumReqID, l.albumConfigID = true, a.player.loadReqID, a.player.configID
	l.albumConfigRev, l.albumConfigFound, l.album = rev, cfg != nil, album
	return album
}

// nowPlayingProgrammeTitle returns the live programme title, re-resolved only
// when the load, the live guide or the programme boundary changes.
func (s *desktopMediaPowerState) nowPlayingProgrammeTitle(a *app, now time.Time) string {
	// Guide times follow the wall clock, including when the clock moves back.
	now = now.Round(0)
	l := &s.labels
	res := a.liveEPGLookup()
	if l.progValid && l.progReqID == a.player.loadReqID && l.progEPG == res &&
		!now.Before(l.progSince) && now.Before(l.progUntil) {
		return l.progTitle
	}
	title := ""
	until := now.Add(time.Minute)
	if res != nil {
		cur, next := epg.FindNowNextSorted(res.Programs, now)
		if next != nil {
			until = next.Start
		}
		if cur != nil {
			title = strings.TrimSpace(cur.Title)
			if cur.Stop.After(now) && (next == nil || cur.Stop.Before(until)) {
				until = cur.Stop
			}
		}
	}
	l.progValid, l.progReqID, l.progEPG, l.progUntil, l.progTitle = true, a.player.loadReqID, res, until, title
	l.progSince = now
	return title
}

func (a *app) desktopPlayerActivelyPlaying() bool {
	return a.player.sessionActive && a.player.channel != nil && a.player.playing &&
		a.player.loadErr == "" && !a.desktopPlayerEnded()
}

// MyGo's macOS AVFoundation engine pauses a track as ended once currentTime
// reaches within 1 ms of duration (ui/video/avf_darwin.go). Match that margin
// so off-frame EOF detection and post-seek resumption agree with the backend.
const relayVideoEOFTolerance = time.Millisecond

func videoDurationElapsedAt(pos, duration time.Duration) bool {
	if duration <= 0 {
		return false
	}
	if pos >= duration {
		return true
	}
	return duration > relayVideoEOFTolerance && pos >= duration-relayVideoEOFTolerance
}

// VideoPlayer caches the system decoder's terminal state on frame builds. The
// engine's position is live off-frame, so check known finite media at its end.
func relayVideoDurationElapsed(vp *ui.VideoPlayer) bool {
	duration := vp.Duration()
	return duration > 0 && vp.Ready() && !vp.Buffering() && videoDurationElapsedAt(vp.Position(), duration)
}

func (a *app) desktopPlayerEnded() bool {
	return a.activePlayerEnded() ||
		(!a.hasNativePlayer() && a.hasCurrentAttachedVideo() && a.player.pendingSeek == nil &&
			a.isCurrentMediaFinite(0) && relayVideoDurationElapsed(a.player.video))
}

func (a *app) hiddenPlayerRelayPollCandidate(s *desktopMediaPowerState) bool {
	return a.player.sessionActive && a.player.channel != nil && a.player.playing && a.player.loadErr == "" &&
		!a.playerSleepProtected() && !a.hasNativePlayer() && a.hasCurrentAttachedVideo() &&
		!a.playerExtra().fusionSyncHoldActive && a.desktopPlayerWindowHidden(s)
}

func (s *desktopMediaPowerState) needsHiddenRelayPoll(a *app) bool {
	if !s.started || s.suspended || a.isShuttingDown() {
		return false
	}
	if a.hiddenPlayerRelayPollCandidate(s) && a.player.video.Playing() && !a.desktopPlayerEnded() {
		return true
	}
	if split, ok := a.lookupSplitState(); ok && a.desktopSplitWindowHidden(s) {
		for i := range split.slots {
			slot := &split.slots[i]
			if splitRelayPollCandidate(slot) && slot.vp.Playing() {
				return true
			}
		}
	}
	return false
}

func (s *desktopMediaPowerState) stopHiddenRelayPoll() {
	if poll := s.hiddenRelayPoll; poll != nil {
		s.hiddenRelayPoll = nil
		poll.cancel()
	}
}

// A one-shot timer keeps at most one check queued and stops as soon as the
// last eligible window is restored or its playback stops.
func (s *desktopMediaPowerState) syncHiddenRelayPoll(a *app) {
	if !s.needsHiddenRelayPoll(a) {
		s.stopHiddenRelayPoll()
		return
	}
	if s.hiddenRelayPoll != nil {
		return
	}
	poll := &desktopHiddenRelayPoll{}
	s.hiddenRelayPoll = poll
	poll.cancel = s.scheduleAfterFunc(time.Second, func() {
		a.dispatchUIQuiet(func() uiChange {
			if a.desktopMediaPower() != s || s.hiddenRelayPoll != poll || a.isShuttingDown() {
				return 0
			}
			s.hiddenRelayPoll = nil
			if a.hiddenPlayerRelayPollCandidate(s) {
				a.pollHiddenPlayerRelayTerminal()
			}
			if split, ok := a.lookupSplitState(); ok && !s.suspended && a.desktopSplitWindowHidden(s) {
				a.pollHiddenSplitRelayTerminals(split)
			}
			a.syncDesktopPlaybackState()
			return desktopMediaPlayerChanges | changeSplitTiles
		})
	})
}

// desktopWakeRequirement decides the wake assertion the current playback
// needs: a visible playing window or native PiP keeps the display on; while
// the screen is locked or every playing video window is minimized/hidden, keep
// just the system awake so the display may turn off; when nothing is playing,
// release the assertion.
func (a *app) desktopWakeRequirement(s *desktopMediaPowerState) (keep, display bool) {
	splitAnyPlaying := a.splitSlotsActivelyPlaying()
	splitVisiblePlaying := a.splitVisibleSlotsActivelyPlaying()
	playerPlaying := a.desktopPlayerActivelyPlaying()
	if !splitAnyPlaying && !playerPlaying {
		return false, false
	}
	if s != nil && (s.screenLocked || s.appHidden) {
		return true, false
	}
	if splitVisiblePlaying && !a.desktopSplitWindowHidden(s) {
		return true, true
	}
	if playerPlaying && (!a.desktopPlayerWindowHidden(s) || (a.hasNativePlayer() && a.player.nativeSnap.PiPActive)) {
		return true, true
	}
	return true, false
}

// desktopWindowOffScreen reports whether win cannot present its video:
// minimized, ordered out, or — on macOS — fully covered by another window, off
// screen or on another Space. AppKit keeps `NSWindow.isVisible` true in all
// three cases and only clears the occlusion .visible bit, so the platform
// query must be consulted too. Tests replace the whole query through the
// windowOffScreen hook.
func (s *desktopMediaPowerState) desktopWindowOffScreen(win *mygo.Window) bool {
	if win == nil || win.IsDestroyed() {
		return false
	}
	if s != nil && s.hooks.windowOffScreen != nil {
		return s.hooks.windowOffScreen(win)
	}
	if win.IsMinimized() || !win.IsVisible() {
		return true
	}
	return desktopWindowOccluded != nil && desktopWindowOccluded(win)
}

// desktopPlayerWindowHidden reports whether the player window is minimized,
// hidden or fully occluded. The platform query is throttled to once a second
// because the player publishes playback state every frame; occlusion
// notifications reset the cache when the window server reports a change.
func (a *app) desktopPlayerWindowHidden(s *desktopMediaPowerState) bool {
	if s.appHidden {
		return true
	}
	if s.hooks.playerHidden != nil {
		return s.hooks.playerHidden()
	}
	now := time.Now()
	if !s.hiddenCheckedAt.IsZero() && now.Sub(s.hiddenCheckedAt) < time.Second {
		return s.hiddenCached
	}
	s.hiddenCheckedAt = now
	win := a.currentPlayerWindow()
	if win == nil || win.IsDestroyed() {
		if s.playerHiddenKnown {
			return s.hiddenCached
		}
		s.hiddenCached = false
		return false
	}
	s.hiddenCached = s.desktopWindowOffScreen(win)
	return s.hiddenCached
}

// desktopSplitWindowHidden reports whether the multi-view split window is
// minimized, hidden or fully occluded.
func (a *app) desktopSplitWindowHidden(s *desktopMediaPowerState) bool {
	if s.appHidden {
		return true
	}
	if s.hooks.splitHidden != nil {
		return s.hooks.splitHidden()
	}
	now := time.Now()
	if !s.splitHiddenCheckedAt.IsZero() && now.Sub(s.splitHiddenCheckedAt) < time.Second {
		return s.splitHiddenCached
	}
	s.splitHiddenCheckedAt = now
	win := a.currentSplitWindow()
	if win == nil || win.IsDestroyed() {
		if s.splitHiddenKnown {
			return s.splitHiddenCached
		}
		s.splitHiddenCached = false
		return false
	}
	s.splitHiddenCached = s.desktopWindowOffScreen(win)
	return s.splitHiddenCached
}

func (a *app) notifyDesktopSplitWindowHidden(hidden bool) {
	if a == nil {
		return
	}
	s := a.desktopMediaPower()
	if s == nil {
		return
	}
	s.splitHiddenCached = hidden
	s.splitHiddenKnown = true
	s.splitHiddenCheckedAt = time.Now()
	a.syncDesktopDisplayAwake()
}

func (a *app) notifyDesktopPlayerWindowHidden(hidden bool) {
	if a == nil {
		return
	}
	s := a.desktopMediaPower()
	if s == nil {
		return
	}
	s.hiddenCached = hidden
	s.playerHiddenKnown = true
	s.hiddenCheckedAt = time.Now()
	a.syncDesktopDisplayAwake()
}

func (s *desktopMediaPowerState) lockScreen(a *app) {
	if s.screenLocked {
		return
	}
	s.screenLocked = true
	a.syncDesktopDisplayAwake()
}

func (s *desktopMediaPowerState) unlockScreen(a *app) {
	if !s.screenLocked {
		return
	}
	s.screenLocked = false
	a.syncDesktopDisplayAwake()
}

func (a *app) syncDesktopDisplayAwake() {
	s := a.desktopMediaPower()
	if s == nil || !s.started {
		return
	}
	s.syncHiddenRelayPoll(a)
	keep, display := a.desktopWakeRequirement(s)
	if s.suspended || !keep {
		s.releaseWakeLock()
		return
	}
	if s.releaseDisplay != nil && s.wakeDisplay == display {
		return
	}
	reason := s.hooks.wakeReason
	if reason == "" {
		reason = desktopWakeLockReason
	}
	// Acquire the new level before dropping the old one so playback is never
	// briefly unprotected while switching between display and system-only.
	prev := s.releaseDisplay
	s.releaseDisplay = s.hooks.power.KeepAwake(reason, display)
	s.wakeDisplay = display
	if prev != nil {
		prev()
	}
}

func (s *desktopMediaPowerState) releaseWakeLock() {
	if release := s.releaseDisplay; release != nil {
		s.releaseDisplay = nil
		release()
	}
}

func (s *desktopMediaPowerState) cancelResume() {
	if resume := s.resume; resume != nil {
		s.resume = nil
		if resume.cancel != nil {
			resume.cancel()
		}
	}
	if resume := s.splitResume; resume != nil {
		s.splitResume = nil
		if resume.cancel != nil {
			resume.cancel()
		}
	}
}

func (a *app) cancelDesktopPlaybackResume() {
	if s := a.desktopMediaPower(); s != nil {
		if resume := s.resume; resume != nil {
			s.resume = nil
			if resume.cancel != nil {
				resume.cancel()
			}
		}
	}
}

// isDesktopPowerSuspended reports whether system sleep has parked playback.
// The state fields are only ever touched on the UI thread (suspend/wake arrive
// through state.dispatch), so this is a plain read and needs no extra lock; the
// sync.Map lookup is safe from any goroutine, and a missing state (headless
// app) simply reports false.
func (a *app) isDesktopPowerSuspended() bool {
	if a == nil {
		return false
	}
	s := a.desktopMediaPower()
	return s != nil && s.suspended
}

// playerSleepProtected reports whether the single player's current load is
// parked by system sleep and still owned by wake's delayed reconnect: the
// machine is asleep, or it just woke and the reconnect for that same load is
// still pending. Failure detection checks this so the network drop that follows
// a sleep can never trip the relay fallback, advance loadReqID, or auto-skip
// channels while the machine cannot reach the network — wake's timer reloads
// the parked load instead.
func (a *app) playerSleepProtected() bool {
	return a.isDesktopPowerSuspended() || a.playerWakeReconnectPending()
}

func (a *app) playerWakeReconnectPending() bool {
	if a == nil {
		return false
	}
	s := a.desktopMediaPower()
	return s != nil && s.resume != nil && s.resume.loadReqID == a.player.loadReqID
}

func (s *desktopMediaPowerState) suspend(a *app) {
	if s.suspended {
		return
	}
	// A second sleep can arrive while the live player is still paused for
	// the first wake. Keep the load parked under a fresh timer identity.
	reconnectOnWake := a.playerWakeReconnectPending()
	s.cancelResume()
	s.suspended = true
	s.stopHiddenRelayPoll()
	s.releaseWakeLock()
	live := a.isDesktopLivePlayback(a.effectivePlayerDuration())
	// A live EOF can arrive just before suspend, before the frame watchdog
	// sees it. The play intent still belongs to this channel; pause explicitly
	// so EOF never invokes replay instead of parking the load for wake.
	if a.player.sessionActive && a.player.channel != nil && a.player.playing &&
		a.player.loadErr == "" && (live || !a.activePlayerEnded()) {
		a.setPlayerPlaying(false)
		a.setReceivedTransportState("PAUSED_PLAYBACK")
		reconnectOnWake = live
	}
	if reconnectOnWake {
		s.resume = &desktopPlaybackResume{loadReqID: a.player.loadReqID}
	}
	// Split tiles are live streams too: pause them for sleep and reconnect
	// them on wake, like the single player.
	a.pauseSplitSlotsForSuspend()
}

// scheduleAfterFunc arms the wake reconnect delay through the injectable hook,
// falling back to time.AfterFunc when the hook is nil. Every wake timer goes
// through here so a partially populated hook set degrades to a plain timer
// instead of panicking on a nil call.
func (s *desktopMediaPowerState) scheduleAfterFunc(delay time.Duration, fn func()) func() {
	if s != nil && s.hooks.afterFunc != nil {
		return s.hooks.afterFunc(delay, fn)
	}
	timer := time.AfterFunc(delay, fn)
	return func() { timer.Stop() }
}

func (s *desktopMediaPowerState) wake(a *app) {
	if !s.suspended {
		return
	}
	s.suspended = false
	if !a.checkPlayerSleepTimer(s.now()) && a.playerSleepTimerActive() {
		a.armPlayerSleepTimer(a.playerExtra().sleepTimerDeadline)
	}
	a.syncDesktopDisplayAwake()
	if a.splitHasPowerPausedSlots() {
		resume := &desktopSplitResume{}
		s.splitResume = resume
		resume.cancel = s.scheduleAfterFunc(800*time.Millisecond, func() {
			s.dispatch(a, changeSplitTiles, func() {
				if s.splitResume != resume {
					return
				}
				s.splitResume = nil
				a.resumeSplitSlotsAfterSuspend()
			})
		})
	}
	if resume := s.resume; resume != nil {
		resume.cancel = s.scheduleAfterFunc(800*time.Millisecond, func() {
			s.dispatch(a, desktopMediaPlayerChanges, func() {
				if s.resume != resume || a.checkPlayerSleepTimer(s.now()) {
					return
				}
				// Suspend classified this load before the backend could report
				// a stale seekable duration. The new load clears the resume.
				if a.player.loadReqID == resume.loadReqID && !a.player.playing && a.player.sessionActive &&
					a.player.channel != nil {
					a.reconnectDesktopPlayer(false)
				} else {
					s.resume = nil
				}
			})
		})
	}
}

func (a *app) isDesktopLivePlayback(duration time.Duration) bool {
	return !a.isCurrentMediaFinite(duration)
}

func (a *app) reconnectDesktopPlayer(userInitiated bool) {
	if userInitiated {
		a.claimMainPlayerAudio()
	} else if s, ok := a.lookupSplitState(); ok && !a.player.muted && !s.globalMuted {
		// The split may have started while the main player was offline or asleep.
		i := s.activeSlot
		if i >= 0 && i < len(s.slots) && (splitSlotAudible(s, i) || s.slots[i].loading) {
			s.mutedMainPlayerBySplit = true
			a.player.muted = true
			a.applyPlayerAudio(false, true)
		}
	}
	a.reloadPlayerAfterInterruption()
	if a.player.loadErr == "" {
		a.setReceivedTransportState("PLAYING")
	}
}

func (s *desktopMediaPowerState) networkChanged(a *app, status mygo.NetworkStatus) {
	if a != nil && a.dlnaRecv != nil {
		a.dlnaRecv.RefreshInterfaces()
	}
	if s.online == status.Online {
		return
	}
	s.online = status.Online
	// Tests and headless hosts may only populate the power/now-playing hooks.
	// Like scheduleAfterFunc, a missing hook degrades to a no-op instead of a
	// nil-call panic on every network transition.
	if s.hooks.refreshNetwork != nil {
		s.hooks.refreshNetwork()
	}
	if !s.online {
		a.setBackgroundNotice(i18n.T(a.settings.language, "网络连接已断开"), true)
		return
	}
	a.setBackgroundNotice(i18n.T(a.settings.language, "网络已恢复"), false)
	// Match split-tile recovery: a permanent refusal (HTTP 401/403/404/410,
	// unsupported protocol, proxy policy, local-origin refusal) cannot be
	// fixed by another network connection, and an in-flight load owns its own
	// error state. Only retry a failed live load that may be transient.
	if !a.playerSleepProtected() && !a.playerExtra().playbackRecoveryDeferred && a.player.sessionActive && a.player.channel != nil &&
		!a.player.loading && a.player.loadErr != "" && !permanentPlaybackRecoveryFailure(a.player.loadErr) &&
		a.isDesktopLivePlayback(a.effectivePlayerDuration()) {
		a.reconnectDesktopPlayer(false)
	}
	if !a.isDesktopPowerSuspended() {
		a.reconnectFailedSplitSlotsAfterNetworkRecovery()
	}
}

func (a *app) reconnectFailedSplitSlotsAfterNetworkRecovery() {
	s, ok := a.lookupSplitState()
	if !ok {
		return
	}
	for i := range s.slots {
		slot := &s.slots[i]
		if slot.channel == nil || slot.errMsg == "" || slot.loading || slot.powerPaused || splitSlotFinite(slot) ||
			permanentPlaybackRecoveryFailure(slot.errMsg) {
			continue
		}
		slot.resetRetryBudget()
		a.startSlotPlayback(i)
	}
}

// permanentNetworkRecoveryHTTPMarkers matches explicit HTTP 401/403/404/410
// client refusals (including bare "HTTP 403" from fusion audio relays and HLS
// preselection). DNS lookup failures ("no such host", etc.) are deliberately
// excluded here because an offline -> online network switch can reach a working
// resolver on the new network.
var permanentNetworkRecoveryHTTPMarkers = []string{
	"server returned 401", "server returned 403", "server returned 404", "server returned 410",
	"http error 401", "http error 403", "http error 404", "http error 410",
	"http 401", "http 403", "http 404", "http 410",
	"status 401", "status 403", "status 404", "status 410",
	"status=401", "status=403", "status=404", "status=410",
	"status: 401", "status: 403", "status: 404", "status: 410",
	"401 unauthorized", "403 forbidden", "404 not found", "410 gone",
}

func containsHTTPStatusMarker(lowerText, marker string) bool {
	offset := 0
	for {
		idx := strings.Index(lowerText[offset:], marker)
		if idx < 0 {
			return false
		}
		end := offset + idx + len(marker)
		if end == len(lowerText) || lowerText[end] < '0' || lowerText[end] > '9' {
			return true
		}
		offset += idx + 1
	}
}

// permanentPlaybackRecoveryFailure reports whether a stored playback error
// describes a refusal that another network connection or automatic retry
// cannot fix. Both the single player and split tiles share it so an offline ->
// online transition never re-attempts a stream the origin already rejected,
// while still allowing DNS failures from a previous network to recover.
func permanentPlaybackRecoveryFailure(message string) bool {
	if strings.TrimSpace(message) == "" {
		return false
	}
	lower := strings.ToLower(message)
	for _, marker := range permanentNetworkRecoveryHTTPMarkers {
		if containsHTTPStatusMarker(lower, marker) {
			return true
		}
	}
	// Relay validation errors keep their original text inside the localized
	// startup failure. The local-origin refusal itself is stored translated.
	if strings.Contains(message, "不支持的流媒体协议或地址格式") ||
		strings.Contains(message, "代理设置不支持非 HTTP/HTTPS 协议流（禁止回退直连）") {
		return true
	}
	for _, lang := range i18n.SupportedLanguages() {
		if message == i18n.TForLang(lang.Code, remoteLocalPlaybackError) {
			return true
		}
	}
	return false
}

func (a *app) shutdownDesktopMediaAndPower() {
	value, loaded := desktopMediaPowerByApp.LoadAndDelete(a)
	if !loaded {
		return
	}
	s := value.(*desktopMediaPowerState)
	s.cancelResume()
	s.stopHiddenRelayPoll()
	s.releaseWakeLock()
	s.clearNowPlaying()
	for _, off := range s.unsubscribe {
		off()
	}
}
