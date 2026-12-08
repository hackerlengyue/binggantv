//
//  KSPlayerLayerView.swift
//  Pods
//
//  Created by kintan on 16/4/28.
//
//
import AVFoundation
import AVKit
import MediaPlayer
import os
#if canImport(UIKit)
import UIKit
#else
import AppKit
#endif

/**
 Player status emun
 - setURL:      set url
 - readyToPlay:    player ready to play
 - buffering:      player buffering
 - bufferFinished: buffer finished
 - playedToTheEnd: played to the End
 - error:          error with playing
 */
public enum KSPlayerState: CustomStringConvertible {
    case initialized
    case preparing
    case readyToPlay
    case buffering
    case bufferFinished
    case paused
    case playedToTheEnd
    case error
    public var description: String {
        switch self {
        case .initialized:
            return "initialized"
        case .preparing:
            return "preparing"
        case .readyToPlay:
            return "readyToPlay"
        case .buffering:
            return "buffering"
        case .bufferFinished:
            return "bufferFinished"
        case .paused:
            return "paused"
        case .playedToTheEnd:
            return "playedToTheEnd"
        case .error:
            return "error"
        }
    }

    public var isPlaying: Bool { self == .buffering || self == .bufferFinished }
}

@MainActor
public protocol KSPlayerLayerDelegate: AnyObject {
    func player(layer: KSPlayerLayer, state: KSPlayerState)
    func player(layer: KSPlayerLayer, currentTime: TimeInterval, totalTime: TimeInterval)
    func player(layer: KSPlayerLayer, finish error: Error?)
    func player(layer: KSPlayerLayer, bufferedCount: Int, consumeTime: TimeInterval)
}

open class KSPlayerLayer: NSObject {
    public weak var delegate: KSPlayerLayerDelegate?
    @Published
    public var bufferingProgress: Int = 0
    @Published
    public var loopCount: Int = 0
    /// Suppresses `isPipActive.didSet`'s controller start/stop action when
    /// clearing the flag after an explicit `stop(restoreUserInterface: false)`
    /// (teardown, player replacement, system stop/failure). `@Published`
    /// notifications and macOS sleep-assertion updates still run.
    private var suppressPipActiveObserverAction = false

    private func clearPipActiveWithoutControllerAction() {
        guard isPipActive else { return }
        let previous = suppressPipActiveObserverAction
        suppressPipActiveObserverAction = true
        isPipActive = false
        suppressPipActiveObserverAction = previous
    }

    @Published
    public var isPipActive = false {
        didSet {
            guard isPipActive != oldValue else { return }
            #if os(macOS)
            runOnMainThread { [weak self] in
                self?.updateDisplaySleepAssertion()
            }
            #endif
            guard !suppressPipActiveObserverAction else { return }
            if #available(tvOS 14.0, *) {
                guard let pipController = player.pipController else {
                    return
                }

                if isPipActive {
                    // 一定要async才不会pip之后就暂停播放
                    DispatchQueue.main.async { [weak self] in
                        guard let self, self.isPipActive, self.player.pipController === pipController else { return }
                        pipController.start(view: self)
                    }
                } else {
                    pipController.stop(restoreUserInterface: true)
                }
            }
        }
    }

    public private(set) var options: KSOptions

    public var player: MediaPlayerProtocol {
        didSet {
            let replacement = player
            let stopGeneration = self.stopGeneration.withLock { $0 }
            KSLog("player is \(player)")
            // The replaced engine (e.g. after an engine fallback) must stop
            // reporting into this layer and release its decoder/network/audio
            // resources instead of running on in the background.
            if oldValue !== player {
                hasStartedPreparing = false
                needsEOFRewind = false
                cancelEngineSeek()
                oldValue.delegate = nil
                oldValue.shutdown()
            }
            // A PiP window belongs to the old player's layer; swapping the
            // player without stopping it leaves an orphan floating window.
            if #available(tvOS 14.0, *), let oldController = oldValue.pipController,
               isPipActive || oldController.isPictureInPictureActive {
                oldController.stop(restoreUserInterface: false)
            }
            clearPipActiveWithoutControllerAction()
            runOnMainThread { [weak self] in
                guard let self else { return }
                self.interruptionResumeRecord = nil
                if let oldView = oldValue.view, let superview = oldView.superview, let view = player.view {
                    #if canImport(UIKit)
                    superview.insertSubview(view, belowSubview: oldView)
                    view.translatesAutoresizingMaskIntoConstraints = false
                    NSLayoutConstraint.activate([
                        view.topAnchor.constraint(equalTo: superview.topAnchor),
                        view.leadingAnchor.constraint(equalTo: superview.leadingAnchor),
                        view.bottomAnchor.constraint(equalTo: superview.bottomAnchor),
                        view.trailingAnchor.constraint(equalTo: superview.trailingAnchor),
                    ])
                    #else
                    view.translatesAutoresizingMaskIntoConstraints = true
                    view.autoresizingMask = [.width, .height]
                    view.frame = superview.bounds
                    superview.addSubview(view, positioned: .below, relativeTo: oldView)
                    #endif
                }
                oldValue.view?.removeFromSuperview()
            }
            // Carry the user's playback settings across an engine fallback:
            // resetting mute or the aspect mode here made a fallback visibly
            // jump back to unmuted, letterboxed playback.
            player.playbackRate = oldValue.playbackRate
            player.playbackVolume = oldValue.playbackVolume
            player.isMuted = oldValue.isMuted
            player.delegate = self
            player.contentMode = oldValue.contentMode
            state = .initialized
            runOnMainThread { [weak self] in
                guard let self, self.player === replacement, self.stopGeneration.withLock({ $0 == stopGeneration }),
                      self.state == .initialized, !self.hasStartedPreparing,
                      self.isAutoPlay || self.pendingSeekTime != nil else { return }
                if self.isAutoPlay, self.pendingSeekTime == nil {
                    self.prepareForPlay(intent: self.playbackIntent.current)
                } else {
                    self.prepareOnMainThread()
                }
            }
        }
    }

    public private(set) var url: URL {
        didSet {
            let newURL = url
            runOnMainThread { [weak self] in
                guard let self, self.url == newURL else { return }
                self.updatePlayer(previousURL: oldValue)
            }
        }
    }

    @MainActor
    private func updatePlayer(previousURL: URL, playsRetainedItem: Bool = true) {
        let firstPlayerType = isWirelessRouteActive ? KSAVPlayer.self : Self.firstPlayerType(for: options)
        if type(of: player) == firstPlayerType {
            if url == previousURL {
                if playsRetainedItem, isAutoPlay {
                    playOnMainThread(intent: appliedPlaybackIntent, rewindsAtEOF: true)
                }
            } else {
                tearDownPlayback(resetPlaybackSettings: false)
                player.replace(url: url, options: options)
                let generation = stopGeneration.withLock { $0 }
                state = .initialized
                if isAutoPlay, !hasStartedPreparing, stopGeneration.withLock({ $0 == generation }) {
                    prepareForPlay(intent: playbackIntent.current)
                }
            }
        } else {
            playbackIntent.submitRestart { [weak self] replacementIntent in
                guard let self else { return }
                self.applyReplacementIntent(replacementIntent)
                self.tearDownPlayback(resetPlaybackSettings: false)
                self.player = firstPlayerType.init(url: self.url, options: self.options)
            }
        }
    }

    /// 播发器的几种状态

    private struct InterruptionResumeRecord: Equatable {
        let pauseIntent: UInt64
        let source: PlaybackIntentSequence.Source
        let url: URL
    }

    /// Non-nil only while an audio interruption that paused active playback is
    /// in progress for this exact item and intent. `.ended(.shouldResume)` may
    /// resume playback only while all three tokens still match; a user pause,
    /// stop, seek, or item replacement invalidates it.
    @MainActor private var interruptionResumeRecord: InterruptionResumeRecord?

    public private(set) var state = KSPlayerState.initialized {
        didSet {
            let newState = state
            if oldValue != newState {
                runOnMainThread { [weak self] in
                    guard let self else { return }
                    KSLog("playerStateDidChange - \(newState)")
                    self.delegate?.player(layer: self, state: newState)
                }
            }
        }
    }

    open func prepareToPlay() {
        if Thread.isMainThread, MainActor.assumeIsolated({
            guard let intent = playPreparationIntent else { return false }
            playPreparationIntent = nil
            if playbackIntent.isCurrent(intent) { prepareOnMainThread() }
            return true
        }) {
            return
        }
        playbackIntent.submitRestart(bindsMedia: true) { [weak self] replacementIntent in
            guard let self else { return }
            self.applyReplacementIntent(replacementIntent)
            self.prepareOnMainThread()
        }
    }

    @MainActor
    private func prepareOnMainThread() {
        interruptionResumeRecord = nil
        guard !playbackIntent.isStopping else { return }
        cancelEngineSeek()
        needsEOFRewind = false
        let engine = player
        let generation = stopGeneration.withLock { $0 }
        hasStartedPreparing = true
        state = .preparing
        guard player === engine, stopGeneration.withLock({ $0 == generation }), !playbackIntent.isStopping else { return }
        startTime = CACurrentMediaTime()
        bufferedCount = 0
        engine.prepareToPlay()
    }

    private let playbackIntent: PlaybackIntentSequence
    @MainActor private var playPreparationIntent: UInt64?
    // Automatic work can use an applied intent only while it remains current.
    @MainActor private var appliedPlaybackIntent: UInt64 = 0

    @MainActor
    private func applyReplacementIntent(_ intent: UInt64?) {
        if let intent, playbackIntent.isCurrent(intent) {
            appliedPlaybackIntent = intent
        }
    }

    // The engine can read a queued layer command before main applies it.
    @MainActor
    func pendingPlaybackState(for engine: KSMEPlayer) -> MediaPlaybackState? {
        guard player === engine else { return nil }
        return playbackIntent.pendingState(after: appliedPlaybackIntent)
    }
    private var timer: Timer?
    /// Serialises the generation against off-main `play()`/`pause()` calls;
    /// timer mutation itself stays on the main thread.
    private let timerGenerationLock = NSLock()
    private var _timerGeneration: UInt64 = 0
    /// Monotonic generation for the playback tick timer. Pause, stop and every
    /// timer restart bump it, and a deferred `startPlaybackTimer()` whose
    /// generation is stale must not start ticking: otherwise a start queued
    /// from a background thread could outlive the pause/stop that followed it.
    private func timerGeneration() -> UInt64 {
        timerGenerationLock.withLock { _timerGeneration }
    }

    @discardableResult
    private func bumpTimerGeneration() -> UInt64 {
        timerGenerationLock.withLock {
            _timerGeneration &+= 1
            return _timerGeneration
        }
    }

    private func startPlaybackTimer() {
        let generation = bumpTimerGeneration()
        runOnMainThread { [weak self] in
            guard let self, self.timerGeneration() == generation else { return }
            if self.timer == nil {
                // `.scheduledTimer` adds the timer to the `.default` run-loop
                // mode only, so it stopped firing while a tracking loop (drag,
                // live resize, scrubbing) ran. Register in `.common` on the
                // main run loop instead.
                let timer = Timer(timeInterval: 0.1, repeats: true) { [weak self] _ in
                    MainActor.assumeIsolated {
                        guard let self, self.player.isReadyToPlay else { return }
                        self.delegate?.player(layer: self, currentTime: self.player.currentPlaybackTime, totalTime: self.player.duration)
                        if self.player.playbackState == .playing, self.player.loadState == .playable, self.state == .buffering {
                            // 一个兜底保护，正常不能走到这里
                            self.state = .bufferFinished
                        }
                    }
                }
                RunLoop.main.add(timer, forMode: .common)
                self.timer = timer
            }
            self.timer?.fireDate = .distantPast
        }
    }

    private func pausePlaybackTimer() {
        let generation = bumpTimerGeneration()
        runOnMainThread { [weak self] in
            // A play queued or run after this pause owns the timer now; an
            // off-main pause must not park it once the main thread drains.
            guard let self, self.timerGeneration() == generation else { return }
            self.timer?.fireDate = .distantFuture
        }
    }

    private func stopPlaybackTimer() {
        let generation = bumpTimerGeneration()
        runOnMainThread { [weak self] in
            // Same: a newer play has bumped the generation and may have
            // restarted the timer before this queued stop runs.
            guard let self, self.timerGeneration() == generation else { return }
            self.timer?.invalidate()
            self.timer = nil
        }
    }

    private var urls = [URL]()
    private var isAutoPlay: Bool
    // Pause changes playback intent even before this engine has been opened.
    private var hasStartedPreparing = false
    #if os(macOS)
    @MainActor package var managesDisplaySleep = true {
        didSet { updateDisplaySleepAssertion() }
    }
    private(set) var holdsSleepAssertion = false
    private var sleepPreventionRequested = false
    private(set) var playbackWindowHidden = false
    private var screenLocked = false
    private var appHidden = false
    private weak var playbackWindow: NSWindow?
    @MainActor public var isPictureInPictureActive = false {
        didSet { updateDisplaySleepAssertion() }
    }
    #endif
    private var isWirelessRouteActive = false
    private var bufferedCount = 0
    private var pendingSeekTime: TimeInterval?
    private var pendingSeekSubmission: UInt64?
    private var engineSeekSubmission: UInt64?
    private var needsEOFRewind = false
    @MainActor private var deferredEOFPlay: (seek: UInt64, intent: UInt64)?
    private var isTearingDown = false
    private var seekGeneration: UInt64 = 0
    private let stopGeneration = OSAllocatedUnfairLock(initialState: UInt64(0))
    private var startTime: TimeInterval = 0
    public init(url: URL, isAutoPlay: Bool = KSOptions.isAutoPlay, options: KSOptions, delegate: KSPlayerLayerDelegate? = nil) {
        self.url = url
        playbackIntent = PlaybackIntentSequence(initialMediaURL: url)
        self.options = options
        self.delegate = delegate
        player = Self.firstPlayerType(for: options).init(url: url, options: options)
        self.isAutoPlay = isAutoPlay
        super.init()
        player.playbackRate = options.startPlayRate
        if options.registerRemoteControll {
            registerRemoteControllEvent()
        }
        player.delegate = self
        player.contentMode = .scaleAspectFit
        if isAutoPlay {
            prepareToPlay()
        }
        #if canImport(UIKit)
        runOnMainThread { [weak self] in
            guard let self else { return }
            NotificationCenter.default.addObserver(self, selector: #selector(enterBackground), name: UIApplication.didEnterBackgroundNotification, object: nil)
            NotificationCenter.default.addObserver(self, selector: #selector(enterForeground), name: UIApplication.willEnterForegroundNotification, object: nil)
        }
        #if !os(xrOS)
        NotificationCenter.default.addObserver(self, selector: #selector(wirelessRouteActiveDidChange(notification:)), name: .MPVolumeViewWirelessRouteActiveDidChange, object: nil)
        #endif
        #endif
        #if !os(macOS)
        NotificationCenter.default.addObserver(self, selector: #selector(audioInterrupted), name: AVAudioSession.interruptionNotification, object: nil)
        #else
        runOnMainThread { [weak self] in
            guard let self else { return }
            self.appHidden = NSApp?.isHidden ?? false
            let center = NotificationCenter.default
            center.addObserver(self, selector: #selector(appVisibilityChanged(_:)), name: NSApplication.didHideNotification, object: nil)
            center.addObserver(self, selector: #selector(appVisibilityChanged(_:)), name: NSApplication.didUnhideNotification, object: nil)
            let distributed = DistributedNotificationCenter.default()
            distributed.addObserver(self, selector: #selector(screenLockChanged(_:)), name: Notification.Name("com.apple.screenIsLocked"), object: nil)
            distributed.addObserver(self, selector: #selector(screenLockChanged(_:)), name: Notification.Name("com.apple.screenIsUnlocked"), object: nil)
            self.updateDisplaySleepAssertion()
        }
        #endif
    }

    static func firstPlayerType(
        for options: KSOptions,
        immersivePlayerClass: () -> AnyClass? = { NSClassFromString("KSPlayer.KSMEPlayer") }
    ) -> MediaPlayerProtocol.Type {
        if options.display != .plane, let type = immersivePlayerClass() as? MediaPlayerProtocol.Type {
            return type
        }
        return options.firstPlayerTypeOverride ?? KSOptions.firstPlayerType
    }

    @available(*, unavailable)
    public required init?(coder _: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    deinit {
        #if os(macOS)
        if holdsSleepAssertion {
            DisplaySleepAssertion.release()
        }
        #endif
        timer?.invalidate()
        if #available(iOS 15.0, tvOS 15.0, macOS 12.0, *) {
            player.pipController?.contentSource = nil
        }
        NotificationCenter.default.removeObserver(self)
        #if os(macOS)
        DistributedNotificationCenter.default().removeObserver(self)
        #endif
        if options.registerRemoteControll {
            MPNowPlayingInfoCenter.default().nowPlayingInfo = nil
            MPRemoteCommandCenter.shared().playCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().pauseCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().togglePlayPauseCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().stopCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().nextTrackCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().previousTrackCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().changeRepeatModeCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().changePlaybackRateCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().skipForwardCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().skipBackwardCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().changePlaybackPositionCommand.removeTarget(nil)
            MPRemoteCommandCenter.shared().enableLanguageOptionCommand.removeTarget(nil)
        }
        options.playerLayerDeinit()
    }

    public func set(url: URL, options: KSOptions) {
        playbackIntent.submitMediaUpdate(url: url) { [weak self] replacementIntent in
            guard let self else { return }
            self.applyReplacementIntent(replacementIntent)
            self.options = options
            self.url = url
        }
    }

    public func set(urls: [URL], options: KSOptions) {
        playbackIntent.submitPlaylistCommand { [weak self] command in
            guard let self else { return }
            self.urls = urls
            self.playbackIntent.submitMediaUpdate(url: urls.first, playlistEdit: command) { replacementIntent in
                self.options = options
                if let first = urls.first {
                    self.applyReplacementIntent(replacementIntent)
                    if first == self.url {
                        self.updatePlayer(previousURL: first, playsRetainedItem: false)
                    } else {
                        self.url = first
                    }
                }
            }
        }
    }

    package func setPlaybackSleepPrevention(_ enabled: Bool) {
        runOnMainThread { [weak self] in
            #if os(macOS)
            guard let self else { return }
            self.sleepPreventionRequested = enabled
            self.updateDisplaySleepAssertion()
            #else
            guard self != nil else { return }
            UIApplication.shared.isIdleTimerDisabled = enabled
            #endif
        }
    }

    #if os(macOS)
    @MainActor
    public func setPlaybackWindow(_ window: NSWindow?) {
        let center = NotificationCenter.default
        let notifications = [NSWindow.didMiniaturizeNotification, NSWindow.didDeminiaturizeNotification,
                             NSWindow.willCloseNotification, NSWindow.didChangeOcclusionStateNotification]
        for name in notifications {
            center.removeObserver(self, name: name, object: playbackWindow)
        }
        playbackWindow = window
        if let window {
            playbackWindowHidden = Self.playbackWindowIsHidden(window)
            for name in notifications {
                center.addObserver(self, selector: #selector(playbackWindowChanged(_:)), name: name, object: window)
            }
        } else {
            playbackWindowHidden = true
        }
        updateDisplaySleepAssertion()
    }

    /// A window whose player is off screen — minimized, ordered out, or fully
    /// occluded — must not keep the display awake.
    @MainActor
    private static func playbackWindowIsHidden(_ window: NSWindow) -> Bool {
        window.isMiniaturized || !window.isVisible || !window.occlusionState.contains(.visible)
    }

    @MainActor @objc private func playbackWindowChanged(_ notification: Notification) {
        guard let window = notification.object as? NSWindow, window === playbackWindow else { return }
        if notification.name == NSWindow.willCloseNotification {
            // `willClose` fires while the window may still report itself visible.
            playbackWindowHidden = true
        } else {
            playbackWindowHidden = Self.playbackWindowIsHidden(window)
        }
        updateDisplaySleepAssertion()
    }

    @objc private func appVisibilityChanged(_ notification: Notification) {
        let hidden = notification.name == NSApplication.didHideNotification
        runOnMainThread { [weak self] in
            self?.setAppHiddenForDisplaySleep(hidden)
        }
    }

    @objc private func screenLockChanged(_ notification: Notification) {
        let locked = notification.name == Notification.Name("com.apple.screenIsLocked")
        runOnMainThread { [weak self] in
            self?.setScreenLockedForDisplaySleep(locked)
        }
    }

    @MainActor
    package func setAppHiddenForDisplaySleep(_ hidden: Bool) {
        appHidden = hidden
        updateDisplaySleepAssertion()
    }

    @MainActor
    package func setScreenLockedForDisplaySleep(_ locked: Bool) {
        screenLocked = locked
        updateDisplaySleepAssertion()
    }

    @MainActor
    package func updateDisplaySleepAssertion() {
        let pipVisible = isPictureInPictureActive || isPipActive ||
            player.pipController?.isPictureInPictureActive == true
        let enabled = managesDisplaySleep && sleepPreventionRequested && !screenLocked && (
            pipVisible || (!playbackWindowHidden && !appHidden)
        )
        guard enabled != holdsSleepAssertion else { return }
        if enabled {
            holdsSleepAssertion = DisplaySleepAssertion.acquire()
        } else {
            holdsSleepAssertion = false
            DisplaySleepAssertion.release()
        }
    }
    #endif

    open func play() {
        playbackIntent.submit(.playing) { [weak self] intent in
            guard let self else { return }
            self.playbackIntent.afterMediaUpdates { [weak self] in
                guard let self, self.playbackIntent.isCurrent(intent) else { return }
                self.appliedPlaybackIntent = intent
                self.playOnMainThread(intent: intent, rewindsAtEOF: true)
            }
        }
    }

    @MainActor
    private func prepareForPlay(intent: UInt64) {
        guard playbackIntent.isCurrent(intent), !playbackIntent.isStopping else { return }
        let previousIntent = playPreparationIntent
        playPreparationIntent = intent
        prepareToPlay()
        playPreparationIntent = previousIntent
    }

    @MainActor
    private func playOnMainThread(intent: UInt64, rewindsAtEOF: Bool = false) {
        interruptionResumeRecord = nil
        guard playbackIntent.isCurrent(intent), !playbackIntent.isStopping else { return }
        if rewindsAtEOF, needsEOFRewind {
            if let seek = playbackIntent.pendingSeek {
                deferredEOFPlay = (seek, intent)
                return
            }
            if state != .error, hasStartedPreparing, player.isReadyToPlay {
                seekReadyPlayer(time: 0, autoPlay: true, intent: intent) { _ in }
                return
            }
        }
        setPlaybackSleepPrevention(true)
        isAutoPlay = true
        // A retry after a mid-stream error or a stopped layer must reopen the
        // engine: `isReadyToPlay`/`loadState` still describe the failed item,
        // and playing it would only republish a stale `.bufferFinished`.
        let needsPrepare = state == .error || !hasStartedPreparing
        if needsPrepare {
            // Announce the pending prepare before the engine runs. A
            // `prepareToPlay()` that synchronously reports `.error` or ready
            // must win; the state below must not overwrite it afterwards.
            let generation = stopGeneration.withLock { $0 }
            // Dispatch through the override under the already-applied Play
            // intent. A newer queued Stop must still win over this prepare.
            prepareForPlay(intent: intent)
            guard stopGeneration.withLock({ $0 == generation }), playbackIntent.isCurrent(intent) else { return }
        }
        if !needsPrepare, player.isReadyToPlay {
            player.play()
            // Play records the engine's resume intent during a seek.
            // changeLoadState publishes playback when that intent takes effect.
            guard playbackIntent.isCurrent(intent), player.playbackState != .seeking else { return }
            startPlaybackTimer()
        }
        if !needsPrepare {
            state = player.loadState == .playable ? .bufferFinished : .buffering
        } else if state == .preparing {
            // Only a still-pending prepare becomes buffering.
            state = .buffering
        }
        guard playbackIntent.isCurrent(intent) else { return }
        updateRemotePlayingInfo()
        if #available(tvOS 14.0, *) {
            KSPictureInPictureController.mute()
        }
    }

    @MainActor
    private func updateRemotePlayingInfo() {
        guard options.registerRemoteControll else { return }
        let center = MPNowPlayingInfoCenter.default()
        center.playbackState = .playing
        center.nowPlayingInfo?[MPNowPlayingInfoPropertyElapsedPlaybackTime] = player.currentPlaybackTime
        center.nowPlayingInfo?[MPNowPlayingInfoPropertyPlaybackRate] = player.playbackRate
    }

    open func pause() {
        playbackIntent.submit(.paused) { [weak self] intent in
            self?.pauseOnMainThread(intent: intent)
        }
    }

    @MainActor
    private func pauseOnMainThread(intent: UInt64) {
        interruptionResumeRecord = nil
        appliedPlaybackIntent = intent
        isAutoPlay = false
        player.pause()
        guard playbackIntent.isCurrent(intent) else { return }
        pausePlaybackTimer()
        state = .paused
        guard playbackIntent.isCurrent(intent) else { return }
        if options.registerRemoteControll {
            MPNowPlayingInfoCenter.default().playbackState = .paused
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPNowPlayingInfoPropertyElapsedPlaybackTime] = player.currentPlaybackTime
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPNowPlayingInfoPropertyPlaybackRate] = 0
        }
        setPlaybackSleepPrevention(false)
    }

    func cancelPendingSourceCommands() {
        playbackIntent.invalidateSourceCommands()
    }

    public func stop() {
        playbackIntent.submit(.stopped) { [weak self] intent in
            guard let self else { return }
            self.appliedPlaybackIntent = intent
            self.tearDownPlayback(resetPlaybackSettings: true)
            self.state = .initialized
        }
    }

    @MainActor
    private func tearDownPlayback(resetPlaybackSettings: Bool) {
        isTearingDown = true
        defer { isTearingDown = false }
        KSLog("stop Player")
        interruptionResumeRecord = nil
        hasStartedPreparing = false
        needsEOFRewind = false
        stopGeneration.withLock { $0 &+= 1 }
        cancelEngineSeek()
        pendingSeekTime = nil
        pendingSeekSubmission = nil
        deferredEOFPlay = nil
        startTime = 0
        bufferedCount = 0
        stopPlaybackTimer()
        // PiP is not macOS-only: on iOS/tvOS an active picture-in-picture
        // window (and the controller/static that owns it) outlived the layer
        // forever because this teardown skipped it. Stop without UI
        // restoration so teardown/replacement never pops back or submits `play()`.
        if #available(tvOS 14.0, *), let controller = player.pipController,
           isPipActive || controller.isPictureInPictureActive {
            controller.stop(restoreUserInterface: false)
        }
        clearPipActiveWithoutControllerAction()
        player.shutdown()
        if resetPlaybackSettings {
            player.playbackRate = 1
            player.playbackVolume = 1
        }
        if options.registerRemoteControll {
            MPNowPlayingInfoCenter.default().nowPlayingInfo = nil
        }
        setPlaybackSleepPrevention(false)
    }

    private func cancelEngineSeek() {
        seekGeneration &+= 1
        if let engineSeekSubmission { playbackIntent.settleSeek(engineSeekSubmission) }
        engineSeekSubmission = nil
    }

    open func seek(time: TimeInterval, autoPlay: Bool, completion: @escaping ((Bool) -> Void)) {
        guard time.isFinite else {
            runOnMainThread { completion(false) }
            return
        }
        submitSeek(time: { _ in time }, autoPlay: autoPlay, completion: completion)
    }

    private func submitSeek(time: @escaping @MainActor (KSPlayerLayer) -> TimeInterval,
                            autoPlay: Bool? = nil, completion: @escaping (Bool) -> Void) {
        playbackIntent.submitMediaSeek { [weak self] request in
            guard let self else {
                completion(false)
                return
            }
            guard self.playbackIntent.isCurrent(request) else {
                self.rejectSeek(request.id, completion: completion)
                return
            }
            self.seekOnMainThread(time: time(self), autoPlay: autoPlay ?? self.options.isSeekedAutoPlay,
                                  submission: request.id, completion: completion)
        }
    }

    @MainActor
    private func seekOnMainThread(time: TimeInterval, autoPlay: Bool, submission: UInt64, completion: @escaping (Bool) -> Void) {
        guard time.isFinite, playbackIntent.currentSeek == submission,
              player.isReadyToPlay ? player.seekable : state != .error else {
            rejectSeek(submission, completion: completion)
            return
        }
        let intent = playbackIntent.applySeek(submission, autoPlay: autoPlay)
        if let intent {
            appliedPlaybackIntent = intent
        }
        if player.isReadyToPlay {
            pendingSeekTime = nil
            pendingSeekSubmission = nil
            seekReadyPlayer(time: time, autoPlay: autoPlay && intent != nil, intent: appliedPlaybackIntent,
                            submission: submission, completion: completion)
        } else {
            seekGeneration &+= 1
            if intent != nil {
                isAutoPlay = autoPlay
            }
            pendingSeekTime = time
            pendingSeekSubmission = submission
            completion(false)
        }
    }

    @MainActor
    private func rejectSeek(_ submission: UInt64, completion: (Bool) -> Void) {
        playbackIntent.settleSeek(submission)
        if let deferredEOFPlay, deferredEOFPlay.seek == submission {
            self.deferredEOFPlay = nil
            playOnMainThread(intent: deferredEOFPlay.intent, rewindsAtEOF: true)
        }
        completion(false)
    }

    @MainActor
    private func seekReadyPlayer(time: TimeInterval, autoPlay: Bool, intent: UInt64, submission: UInt64? = nil, resumeOnFailure: Bool = false, completion: @escaping (Bool) -> Void) {
        seekGeneration &+= 1
        let generation = seekGeneration
        engineSeekSubmission = submission
        let submittedSeek = submission ?? playbackIntent.currentSeek
        let source = playbackIntent.currentSource
        player.seek(time: time) { [weak self] finished in
            runOnMainThread { [weak self] in
                guard let self, self.seekGeneration == generation else {
                    completion(false)
                    return
                }
                self.engineSeekSubmission = nil
                if let submission { self.playbackIntent.settleSeek(submission) }
                let deferredIntent = self.deferredEOFPlay.flatMap { $0.seek == submission ? $0.intent : nil }
                if deferredIntent != nil { self.deferredEOFPlay = nil }
                guard self.playbackIntent.currentSeek == submittedSeek,
                      self.playbackIntent.currentSource == source else {
                    completion(false)
                    return
                }
                if finished { self.needsEOFRewind = false }
                if let deferredIntent, self.playbackIntent.isCurrent(deferredIntent) {
                    self.playOnMainThread(intent: deferredIntent, rewindsAtEOF: !finished)
                } else if autoPlay, finished || resumeOnFailure {
                    self.playOnMainThread(intent: intent)
                }
                if finished, submission != nil, self.state == .playedToTheEnd {
                    self.isAutoPlay = false
                    self.pausePlaybackTimer()
                    self.setPlaybackSleepPrevention(false)
                    self.state = .paused
                }
                completion(finished)
            }
        }
    }
}

// MARK: - MediaPlayerDelegate

extension KSPlayerLayer: MediaPlayerDelegate {
    public func readyToPlay(player: some MediaPlayerProtocol) {
        guard player === self.player, !isTearingDown, !playbackIntent.isStopping else { return }
        let generation = stopGeneration.withLock { $0 }
        state = .readyToPlay
        guard player === self.player, stopGeneration.withLock({ $0 == generation }), !playbackIntent.isStopping else { return }
        #if os(macOS)
        runOnMainThread { [weak self] in
            guard let self else { return }
            if let window = player.view?.window, options.automaticWindowResize {
                window.isMovableByWindowBackground = true
                let naturalSize = player.naturalSize
                if naturalSize.width > 0, naturalSize.height > 0 {
                    window.aspectRatio = naturalSize
                    var frame = window.frame
                    frame.size.height = frame.width * naturalSize.height / naturalSize.width
                    window.setFrame(frame, display: true)
                }
            }
        }
        #endif
        #if !os(macOS) && !os(tvOS)
        if #available(iOS 14.2, *) {
            if options.canStartPictureInPictureAutomaticallyFromInline {
                player.pipController?.canStartPictureInPictureAutomaticallyFromInline = true
            }
        }
        #endif
        if options.registerRemoteControll {
            updateNowPlayingInfo()
        }
        let submission = pendingSeekSubmission
        let target = submission == nil || submission == playbackIntent.currentSeek ? pendingSeekTime : nil
        pendingSeekTime = nil
        pendingSeekSubmission = nil
        let intent = appliedPlaybackIntent
        let shouldAutoPlay = isAutoPlay && playbackIntent.isCurrent(intent)
        if !shouldAutoPlay {
            player.pause()
        }
        if let target, player.seekable {
            seekReadyPlayer(time: target, autoPlay: shouldAutoPlay, intent: intent, submission: submission, resumeOnFailure: true) { _ in }
        } else {
            if let submission { playbackIntent.settleSeek(submission) }
            if shouldAutoPlay { playOnMainThread(intent: intent) }
        }
    }

    public func changeLoadState(player: some MediaPlayerProtocol) {
        guard player === self.player, !isTearingDown, !playbackIntent.isStopping else { return }
        guard player.playbackState != .seeking else { return }
        // A pause/play issued from the PiP window (KSMEPlayer) or by the
        // system controlling AVQueuePlayer changes the engine's playback state
        // without going through KSPlayerLayer.pause()/play(); reflect it so the
        // layer state (and the Go snapshot) follows.
        if player.playbackState == .paused {
            if state.isPlaying {
                // Stop the 10 Hz time ticks an engine-driven pause would
                // otherwise keep running for the rest of the session.
                pausePlaybackTimer()
                setPlaybackSleepPrevention(false)
                state = .paused
            }
            return
        }
        if player.playbackState == .playing, state == .paused || (state == .readyToPlay && isAutoPlay) {
            interruptionResumeRecord = nil
            setPlaybackSleepPrevention(true)
            // Resume restarts the ticks the engine-driven pause stopped.
            if player.isReadyToPlay {
                startPlaybackTimer()
            }
            let intent = playbackIntent.current
            state = player.loadState == .playable ? .bufferFinished : .buffering
            if playbackIntent.isCurrent(intent), player === self.player, player.playbackState == .playing {
                updateRemotePlayingInfo()
            }
        }
        if player.loadState == .playable, startTime > 0 {
            let diff = CACurrentMediaTime() - startTime
            runOnMainThread { [weak self] in
                guard let self else { return }
                delegate?.player(layer: self, bufferedCount: bufferedCount, consumeTime: diff)
            }
            if bufferedCount == 0 {
                var dic = ["firstTime": diff]
                if options.tcpConnectedTime > 0 {
                    dic["initTime"] = options.dnsStartTime - startTime
                    dic["dnsTime"] = options.tcpStartTime - options.dnsStartTime
                    dic["tcpTime"] = options.tcpConnectedTime - options.tcpStartTime
                    dic["openTime"] = options.openTime - options.tcpConnectedTime
                    dic["findTime"] = options.findTime - options.openTime
                } else {
                    dic["openTime"] = options.openTime - startTime
                }
                dic["findTime"] = options.findTime - options.openTime
                dic["readyTime"] = options.readyTime - options.findTime
                dic["readVideoTime"] = options.readVideoTime - options.readyTime
                dic["readAudioTime"] = options.readAudioTime - options.readyTime
                dic["decodeVideoTime"] = options.decodeVideoTime - options.readVideoTime
                dic["decodeAudioTime"] = options.decodeAudioTime - options.readAudioTime
                KSLog(dic)
            }
            bufferedCount += 1
            startTime = 0
        }
        guard state.isPlaying else { return }
        if player.loadState == .playable {
            state = .bufferFinished
        } else {
            if state == .bufferFinished {
                startTime = CACurrentMediaTime()
            }
            state = .buffering
        }
    }

    public func changeBuffering(player: some MediaPlayerProtocol, progress: Int) {
        guard player === self.player, !isTearingDown else { return }
        bufferingProgress = progress
    }

    public func playBack(player: some MediaPlayerProtocol, loopCount: Int) {
        guard player === self.player, !isTearingDown else { return }
        self.loopCount = loopCount
    }

    public func finish(player: some MediaPlayerProtocol, error: Error?) {
        guard player === self.player, !isTearingDown, !playbackIntent.isStopping else { return }
        if let error {
            let item = (player as? KSAVPlayer)?.player.currentItem
            let status = PlaybackHTTPError.statusCode(for: error, item: item)
            let fallbackType: MediaPlayerProtocol.Type? = options.disableFallbackPlayer ? nil : (options.secondPlayerTypeOverride ?? KSOptions.secondPlayerType)
            if !PlaybackHTTPError.isTerminal(status), type(of: player) != fallbackType, let secondPlayerType = fallbackType {
                let position = player.currentPlaybackTime
                if pendingSeekTime == nil, player.seekable, position.isFinite, position > 0 {
                    pendingSeekTime = position
                }
                let replacement = secondPlayerType.init(url: url, options: options)
                let stopGeneration = self.stopGeneration.withLock { $0 }
                self.player = replacement
                // Error recovery must open the replacement even when the
                // user paused startup and there is no seek to carry over.
                if self.player === replacement, self.stopGeneration.withLock({ $0 == stopGeneration }),
                   !hasStartedPreparing
                {
                    prepareOnMainThread()
                }
                return
            }
            KSLog(error as CustomStringConvertible)
            setPlaybackSleepPrevention(false)
            pausePlaybackTimer()
            bufferedCount = 1
            // Deliver the error (message + HTTP status) before the `.error`
            // state transition, so the delegate never publishes a "failed"
            // snapshot with an empty error ahead of the real one.
            let generation = stopGeneration.withLock { $0 }
            delegate?.player(layer: self, finish: error)
            guard player === self.player, stopGeneration.withLock({ $0 == generation }) else { return }
            state = .error
            return
        }
        guard playbackIntent.canRecordEOF else { return }
        needsEOFRewind = true
        guard playbackIntent.canFinishMedia else { return }
        let generation = stopGeneration.withLock { $0 }
        let intent = playbackIntent.current
        let seek = seekGeneration
        let submittedSeek = playbackIntent.currentSeek
        let source = playbackIntent.currentSource
        func isCurrent() -> Bool {
            player === self.player && stopGeneration.withLock { $0 == generation }
                && seekGeneration == seek && playbackIntent.currentSeek == submittedSeek
                && playbackIntent.isCurrent(intent) && playbackIntent.currentSource == source
                && playbackIntent.canFinishMedia
        }
        let duration = player.duration
        delegate?.player(layer: self, currentTime: duration, totalTime: duration)
        guard isCurrent() else { return }
        state = .playedToTheEnd
        guard isCurrent() else { return }
        delegate?.player(layer: self, finish: nil)
        guard isCurrent() else { return }
        setPlaybackSleepPrevention(false)
        pausePlaybackTimer()
        bufferedCount = 1
        playbackIntent.afterMediaUpdates {
            guard isCurrent() else { return }
            self.moveInPlaylist(by: 1, finishing: source)
        }
    }
}

// MARK: - AVPictureInPictureControllerDelegate

@available(tvOS 14.0, *)
extension KSPlayerLayer: AVPictureInPictureControllerDelegate {
    public func pictureInPictureControllerDidStartPictureInPicture(_ controller: AVPictureInPictureController) {
        guard controller === player.pipController else { return }
        player.pipController?.didStartPictureInPicture()
    }

    public func pictureInPictureControllerDidStopPictureInPicture(_ controller: AVPictureInPictureController) {
        guard controller === player.pipController else { return }
        player.pipController?.stop(restoreUserInterface: false)
        clearPipActiveWithoutControllerAction()
    }

    public func pictureInPictureController(_ controller: AVPictureInPictureController, failedToStartPictureInPictureWithError error: Error) {
        guard controller === player.pipController else { return }
        KSLog("Picture in Picture failed: \(error)")
        player.pipController?.stop(restoreUserInterface: false)
        clearPipActiveWithoutControllerAction()
    }

    public func pictureInPictureController(_ controller: AVPictureInPictureController, restoreUserInterfaceForPictureInPictureStopWithCompletionHandler completionHandler: @escaping (Bool) -> Void) {
        guard controller === player.pipController else {
            completionHandler(false)
            return
        }
        #if os(macOS)
        guard let window = player.view?.window else {
            completionHandler(false)
            return
        }
        if window.isMiniaturized {
            window.deminiaturize(nil)
        }
        window.makeKeyAndOrderFront(nil)
        #endif
        isPipActive = false
        completionHandler(true)
    }
}

// MARK: - private functions

extension KSPlayerLayer {
    private func updateNowPlayingInfo() {
        guard options.registerRemoteControll else { return }
        if MPNowPlayingInfoCenter.default().nowPlayingInfo == nil {
            MPNowPlayingInfoCenter.default().nowPlayingInfo = [MPMediaItemPropertyPlaybackDuration: player.duration]
        } else {
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPMediaItemPropertyPlaybackDuration] = player.duration
        }
        if MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPMediaItemPropertyTitle] == nil, let title = player.dynamicInfo?.metadata["title"] {
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPMediaItemPropertyTitle] = title
        }
        if MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPMediaItemPropertyArtist] == nil, let artist = player.dynamicInfo?.metadata["artist"] {
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPMediaItemPropertyArtist] = artist
        }
        var current: [MPNowPlayingInfoLanguageOption] = []
        var langs: [MPNowPlayingInfoLanguageOptionGroup] = []
        for track in player.tracks(mediaType: .audio) {
            if let lang = track.language {
                let audioLang = MPNowPlayingInfoLanguageOption(type: .audible, languageTag: lang, characteristics: nil, displayName: track.name, identifier: track.name)
                let audioGroup = MPNowPlayingInfoLanguageOptionGroup(languageOptions: [audioLang], defaultLanguageOption: nil, allowEmptySelection: false)
                langs.append(audioGroup)
                if track.isEnabled {
                    current.append(audioLang)
                }
            }
        }
        if !langs.isEmpty {
            MPRemoteCommandCenter.shared().enableLanguageOptionCommand.isEnabled = true
        }
        MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPNowPlayingInfoPropertyAvailableLanguageOptions] = langs
        MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPNowPlayingInfoPropertyCurrentLanguageOptions] = current
    }

    @MainActor
    private func moveInPlaylist(by offset: Int, finishing source: PlaybackIntentSequence.Source? = nil, navigation: PlaybackIntentSequence.PlaylistCommand? = nil) {
        guard let index = urls.firstIndex(of: url), urls.indices.contains(index + offset) else { return }
        let url = urls[index + offset]
        playbackIntent.submitMediaUpdate(url: url, finishing: source, navigation: navigation) { [weak self] replacementIntent in
            guard let self else { return }
            self.applyReplacementIntent(replacementIntent)
            self.isAutoPlay = navigation.map(self.playbackIntent.playlistAutoplay(for:)) ?? true
            // An inline Pause may already have run against the old item.
            let pauseIntent = !self.isAutoPlay && self.state == .paused ? self.appliedPlaybackIntent : nil
            self.url = url
            if let pauseIntent, self.url == url, self.playbackIntent.isCurrent(pauseIntent) {
                self.pauseOnMainThread(intent: pauseIntent)
            }
        }
    }

    func navigatePlaylist(by offset: Int) {
        playbackIntent.submitPlaylistCommand(navigating: true) { [weak self] command in
            self?.moveInPlaylist(by: offset, navigation: command)
        }
    }

    func seek(time: TimeInterval) {
        guard time.isFinite else { return }
        submitSeek(time: { _ in time }) { _ in }
    }

    func seek(relativeBy offset: TimeInterval) {
        guard offset.isFinite else { return }
        submitSeek(time: { $0.player.currentPlaybackTime + offset }) { _ in }
    }

    func handleRemoteStop() -> MPRemoteCommandHandlerStatus {
        stop()
        return .success
    }

    public func registerRemoteControllEvent() {
        let remoteCommand = MPRemoteCommandCenter.shared()
        remoteCommand.playCommand.addTarget { [weak self] _ in
            guard let self else {
                return .commandFailed
            }
            self.play()
            return .success
        }
        remoteCommand.pauseCommand.addTarget { [weak self] _ in
            guard let self else {
                return .commandFailed
            }
            self.pause()
            return .success
        }
        remoteCommand.togglePlayPauseCommand.addTarget { [weak self] _ in
            guard let self else {
                return .commandFailed
            }
            if self.state.isPlaying {
                self.pause()
            } else {
                self.play()
            }
            return .success
        }
        remoteCommand.stopCommand.addTarget { [weak self] _ in
            self?.handleRemoteStop() ?? .commandFailed
        }
        remoteCommand.nextTrackCommand.addTarget { [weak self] _ in
            guard let self else {
                return .commandFailed
            }
            self.navigatePlaylist(by: 1)
            return .success
        }
        remoteCommand.previousTrackCommand.addTarget { [weak self] _ in
            guard let self else {
                return .commandFailed
            }
            self.navigatePlaylist(by: -1)
            return .success
        }
        remoteCommand.changeRepeatModeCommand.addTarget { [weak self] event in
            guard let self, let event = event as? MPChangeRepeatModeCommandEvent else {
                return .commandFailed
            }
            self.options.isLoopPlay = event.repeatType != .off
            return .success
        }
        remoteCommand.changeShuffleModeCommand.isEnabled = false
        // remoteCommand.changeShuffleModeCommand.addTarget {})
        remoteCommand.changePlaybackRateCommand.supportedPlaybackRates = [0.5, 1, 1.5, 2]
        remoteCommand.changePlaybackRateCommand.addTarget { [weak self] event in
            guard let self, let event = event as? MPChangePlaybackRateCommandEvent else {
                return .commandFailed
            }
            self.player.playbackRate = event.playbackRate
            return .success
        }
        remoteCommand.skipForwardCommand.preferredIntervals = [15]
        remoteCommand.skipForwardCommand.addTarget { [weak self] event in
            guard let self, let event = event as? MPSkipIntervalCommandEvent else {
                return .commandFailed
            }
            self.seek(relativeBy: event.interval)
            return .success
        }
        remoteCommand.skipBackwardCommand.preferredIntervals = [15]
        remoteCommand.skipBackwardCommand.addTarget { [weak self] event in
            guard let self, let event = event as? MPSkipIntervalCommandEvent else {
                return .commandFailed
            }
            self.seek(relativeBy: -event.interval)
            return .success
        }
        remoteCommand.changePlaybackPositionCommand.addTarget { [weak self] event in
            guard let self, let event = event as? MPChangePlaybackPositionCommandEvent else {
                return .commandFailed
            }
            self.seek(time: event.positionTime)
            return .success
        }
        remoteCommand.enableLanguageOptionCommand.addTarget { [weak self] event in
            guard let self, let event = event as? MPChangeLanguageOptionCommandEvent else {
                return .commandFailed
            }
            let selectLang = event.languageOption
            if selectLang.languageOptionType == .audible,
               let trackToSelect = self.player.tracks(mediaType: .audio).first(where: { $0.name == selectLang.displayName })
            {
                self.player.select(track: trackToSelect)
            }
            return .success
        }
    }

    @objc private func enterBackground() {
        guard state.isPlaying, !player.isExternalPlaybackActive else {
            return
        }
        if #available(tvOS 14.0, *), player.pipController?.isPictureInPictureActive == true {
            return
        }

        if KSOptions.canBackgroundPlay {
            player.enterBackground()
            return
        }
        pause()
    }

    @objc private func enterForeground() {
        if KSOptions.canBackgroundPlay {
            player.enterForeground()
        }
    }

    #if canImport(UIKit) && !os(xrOS)
    @MainActor
    @objc private func wirelessRouteActiveDidChange(notification: Notification) {
        guard let volumeView = notification.object as? MPVolumeView, isWirelessRouteActive != volumeView.isWirelessRouteActive else { return }
        if volumeView.isWirelessRouteActive {
            if !player.allowsExternalPlayback {
                isWirelessRouteActive = true
            }
            player.usesExternalPlaybackWhileExternalScreenIsActive = true
        }
        isWirelessRouteActive = volumeView.isWirelessRouteActive
    }
    #endif
    func handleAudioInterruptionBegan() {
        runOnMainThread { [weak self] in
            self?.handleAudioInterruptionBeganOnMainThread()
        }
    }

    func handleAudioInterruptionEnded(shouldResume: Bool) {
        runOnMainThread { [weak self] in
            self?.handleAudioInterruptionEndedOnMainThread(shouldResume: shouldResume)
        }
    }

    @MainActor
    private func handleAudioInterruptionBeganOnMainThread() {
        // Only an interruption that actually stops active playback may resume
        // it later, and only if the same item and pause intent remain current.
        let pending = playbackIntent.pendingState(after: appliedPlaybackIntent)
        let wasPlaying = state.isPlaying && pending != .paused && pending != .stopped
        interruptionResumeRecord = nil
        guard wasPlaying else { return }
        let source = playbackIntent.currentSource
        let interruptedURL = url
        playbackIntent.submit(.paused) { [weak self] intent in
            guard let self else { return }
            self.pauseOnMainThread(intent: intent)
            guard self.playbackIntent.isCurrent(intent),
                  self.playbackIntent.currentSource == source,
                  self.url == interruptedURL
            else { return }
            self.interruptionResumeRecord = InterruptionResumeRecord(
                pauseIntent: intent,
                source: source,
                url: interruptedURL
            )
        }
    }

    @MainActor
    private func handleAudioInterruptionEndedOnMainThread(shouldResume: Bool) {
        let record = interruptionResumeRecord
        interruptionResumeRecord = nil
        guard shouldResume, let record else { return }
        playbackIntent.afterMediaUpdates { [weak self] in
            guard let self else { return }
            guard self.playbackIntent.isCurrent(record.pauseIntent),
                  self.playbackIntent.currentSource == record.source,
                  self.url == record.url,
                  !self.playbackIntent.isStopping
            else { return }
            self.play()
        }
    }

    #if !os(macOS)
    @objc private func audioInterrupted(notification: Notification) {
        guard let userInfo = notification.userInfo,
              let typeValue = userInfo[AVAudioSessionInterruptionTypeKey] as? UInt,
              let type = AVAudioSession.InterruptionType(rawValue: typeValue)
        else {
            return
        }
        switch type {
        case .began:
            handleAudioInterruptionBegan()

        case .ended:
            let shouldResume: Bool
            if let optionsValue = userInfo[AVAudioSessionInterruptionOptionKey] as? UInt {
                shouldResume = AVAudioSession.InterruptionOptions(rawValue: optionsValue).contains(.shouldResume)
            } else {
                shouldResume = false
            }
            handleAudioInterruptionEnded(shouldResume: shouldResume)

        default:
            break
        }
    }
    #endif
}
