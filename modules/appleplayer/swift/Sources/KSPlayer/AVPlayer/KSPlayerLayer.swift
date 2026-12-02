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
    @Published
    public var isPipActive = false {
        didSet {
            guard isPipActive != oldValue else { return }
            #if os(macOS)
            runOnMainThread { [weak self] in
                self?.updateDisplaySleepAssertion()
            }
            #endif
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
            KSLog("player is \(player)")
            // The replaced engine (e.g. after an engine fallback) must stop
            // reporting into this layer and release its decoder/network/audio
            // resources instead of running on in the background.
            if oldValue !== player {
                hasStartedPreparing = false
                seekGeneration &+= 1
                oldValue.delegate = nil
                oldValue.shutdown()
            }
            // A PiP window belongs to the old player's layer; swapping the
            // player without stopping it leaves an orphan floating window.
            if #available(tvOS 14.0, *), let oldController = oldValue.pipController,
               isPipActive || oldController.isPictureInPictureActive {
                oldController.stop(restoreUserInterface: false)
                isPipActive = false
            }
            state = .initialized
            runOnMainThread { [weak self] in
                guard let self else { return }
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
            if isAutoPlay || pendingSeekTime != nil {
                prepareToPlay()
            }
        }
    }

    public private(set) var url: URL {
        didSet {
            let firstPlayerType: MediaPlayerProtocol.Type
            if isWirelessRouteActive {
                // airplay的话，默认使用KSAVPlayer
                firstPlayerType = KSAVPlayer.self
            } else {
                firstPlayerType = Self.firstPlayerType(for: options)
            }
            if type(of: player) == firstPlayerType {
                if url == oldValue {
                    if isAutoPlay {
                        play()
                    }
                } else {
                    stop(resetPlaybackSettings: false)
                    player.replace(url: url, options: options)
                    if isAutoPlay {
                        prepareToPlay()
                    }
                }
            } else {
                stop(resetPlaybackSettings: false)
                player = firstPlayerType.init(url: url, options: options)
            }
        }
    }

    /// 播发器的几种状态

    public private(set) var state = KSPlayerState.initialized {
        willSet {
            if state != newValue {
                runOnMainThread { [weak self] in
                    guard let self else { return }
                    KSLog("playerStateDidChange - \(newValue)")
                    self.delegate?.player(layer: self, state: newValue)
                }
            }
        }
    }

    open func prepareToPlay() {
        hasStartedPreparing = true
        state = .preparing
        startTime = CACurrentMediaTime()
        bufferedCount = 0
        player.prepareToPlay()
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
    private(set) var holdsSleepAssertion = false
    private var sleepPreventionRequested = false
    private var playbackWindowHidden = false
    private weak var playbackWindow: NSWindow?
    @MainActor public var isPictureInPictureActive = false {
        didSet { updateDisplaySleepAssertion() }
    }
    #endif
    private var isWirelessRouteActive = false
    private var bufferedCount = 0
    private var pendingSeekTime: TimeInterval?
    private var seekGeneration: UInt64 = 0
    private var startTime: TimeInterval = 0
    public init(url: URL, isAutoPlay: Bool = KSOptions.isAutoPlay, options: KSOptions, delegate: KSPlayerLayerDelegate? = nil) {
        self.url = url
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
        self.options = options
        runOnMainThread {
            self.url = url
        }
    }

    public func set(urls: [URL], options: KSOptions) {
        self.options = options
        self.urls.removeAll()
        self.urls.append(contentsOf: urls)
        if let first = urls.first {
            runOnMainThread {
                self.url = first
            }
        }
    }

    private func setPlaybackSleepPrevention(_ enabled: Bool) {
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
                             NSWindow.willCloseNotification]
        for name in notifications {
            center.removeObserver(self, name: name, object: playbackWindow)
        }
        playbackWindow = window
        playbackWindowHidden = window?.isMiniaturized ?? true
        if let window {
            for name in notifications {
                center.addObserver(self, selector: #selector(playbackWindowChanged(_:)), name: name, object: window)
            }
        }
        updateDisplaySleepAssertion()
    }

    @MainActor @objc private func playbackWindowChanged(_ notification: Notification) {
        guard let window = notification.object as? NSWindow, window === playbackWindow else { return }
        playbackWindowHidden = notification.name != NSWindow.didDeminiaturizeNotification
        updateDisplaySleepAssertion()
    }

    @MainActor
    package func updateDisplaySleepAssertion() {
        let enabled = sleepPreventionRequested && (
            !playbackWindowHidden || isPictureInPictureActive || isPipActive ||
                player.pipController?.isPictureInPictureActive == true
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
            state = .preparing
            prepareToPlay()
        }
        if !needsPrepare, player.isReadyToPlay {
            if state == .playedToTheEnd {
                seekReadyPlayer(time: 0, autoPlay: false) { [weak self] finished in
                    if finished {
                        self?.player.play()
                    }
                }
            } else {
                player.play()
            }
            startPlaybackTimer()
        }
        if !needsPrepare {
            state = player.loadState == .playable ? .bufferFinished : .buffering
        } else if state == .preparing {
            // Only a still-pending prepare becomes buffering.
            state = .buffering
        }
        if options.registerRemoteControll {
            MPNowPlayingInfoCenter.default().playbackState = .playing
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPNowPlayingInfoPropertyElapsedPlaybackTime] = player.currentPlaybackTime
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPNowPlayingInfoPropertyPlaybackRate] = player.playbackRate
        }
        if #available(tvOS 14.0, *) {
            KSPictureInPictureController.mute()
        }
    }

    open func pause() {
        isAutoPlay = false
        seekGeneration &+= 1
        player.pause()
        pausePlaybackTimer()
        state = .paused
        if options.registerRemoteControll {
            MPNowPlayingInfoCenter.default().playbackState = .paused
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPNowPlayingInfoPropertyElapsedPlaybackTime] = player.currentPlaybackTime
            MPNowPlayingInfoCenter.default().nowPlayingInfo?[MPNowPlayingInfoPropertyPlaybackRate] = 0
        }
        setPlaybackSleepPrevention(false)
    }

    public func stop() {
        stop(resetPlaybackSettings: true)
    }

    private func stop(resetPlaybackSettings: Bool) {
        KSLog("stop Player")
        hasStartedPreparing = false
        seekGeneration &+= 1
        pendingSeekTime = nil
        stopPlaybackTimer()
        #if os(macOS)
        if isPipActive {
            isPipActive = false
        } else if #available(tvOS 14.0, *), let controller = player.pipController, controller.isPictureInPictureActive {
            controller.stop(restoreUserInterface: false)
        }
        #endif
        state = .initialized
        player.shutdown()
        bufferedCount = 0
        if resetPlaybackSettings {
            player.playbackRate = 1
            player.playbackVolume = 1
        }
        if options.registerRemoteControll {
            MPNowPlayingInfoCenter.default().nowPlayingInfo = nil
        }
        setPlaybackSleepPrevention(false)
    }

    open func seek(time: TimeInterval, autoPlay: Bool, completion: @escaping ((Bool) -> Void)) {
        guard time.isFinite else {
            completion(false)
            return
        }
        if player.isReadyToPlay, player.seekable {
            pendingSeekTime = nil
            seekReadyPlayer(time: time, autoPlay: autoPlay, completion: completion)
        } else {
            seekGeneration &+= 1
            isAutoPlay = autoPlay
            pendingSeekTime = time
            completion(false)
        }
    }

    private func seekReadyPlayer(time: TimeInterval, autoPlay: Bool, resumeOnFailure: Bool = false, completion: @escaping (Bool) -> Void) {
        seekGeneration &+= 1
        let generation = seekGeneration
        player.seek(time: time) { [weak self] finished in
            guard let self, self.seekGeneration == generation else {
                completion(false)
                return
            }
            if autoPlay, finished || resumeOnFailure {
                self.play()
            }
            completion(finished)
        }
    }
}

// MARK: - MediaPlayerDelegate

extension KSPlayerLayer: MediaPlayerDelegate {
    public func readyToPlay(player: some MediaPlayerProtocol) {
        guard player === self.player else { return }
        state = .readyToPlay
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
        let target = pendingSeekTime
        pendingSeekTime = nil
        if let target, player.seekable {
            seekReadyPlayer(time: target, autoPlay: isAutoPlay, resumeOnFailure: true) { _ in }
        } else if isAutoPlay {
            play()
        }
    }

    public func changeLoadState(player: some MediaPlayerProtocol) {
        guard player === self.player else { return }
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
        if player.playbackState == .playing, state == .paused {
            setPlaybackSleepPrevention(true)
            // Resume restarts the ticks the engine-driven pause stopped.
            if player.isReadyToPlay {
                startPlaybackTimer()
            }
            state = player.loadState == .playable ? .bufferFinished : .buffering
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
        guard player === self.player else { return }
        bufferingProgress = progress
    }

    public func playBack(player: some MediaPlayerProtocol, loopCount: Int) {
        guard player === self.player else { return }
        self.loopCount = loopCount
    }

    public func finish(player: some MediaPlayerProtocol, error: Error?) {
        guard player === self.player else { return }
        if let error {
            let item = (player as? KSAVPlayer)?.player.currentItem
            let status = PlaybackHTTPError.statusCode(for: error, item: item)
            let fallbackType: MediaPlayerProtocol.Type? = options.disableFallbackPlayer ? nil : (options.secondPlayerTypeOverride ?? KSOptions.secondPlayerType)
            if !PlaybackHTTPError.isTerminal(status), type(of: player) != fallbackType, let secondPlayerType = fallbackType {
                let position = player.currentPlaybackTime
                if pendingSeekTime == nil, player.seekable, position.isFinite, position > 0 {
                    pendingSeekTime = position
                }
                self.player = secondPlayerType.init(url: url, options: options)
                return
            }
            KSLog(error as CustomStringConvertible)
            setPlaybackSleepPrevention(false)
            pausePlaybackTimer()
            bufferedCount = 1
            // Deliver the error (message + HTTP status) before the `.error`
            // state transition, so the delegate never publishes a "failed"
            // snapshot with an empty error ahead of the real one.
            runOnMainThread { [weak self] in
                guard let self else { return }
                delegate?.player(layer: self, finish: error)
            }
            state = .error
            return
        }
        let duration = player.duration
        runOnMainThread { [weak self] in
            guard let self else { return }
            delegate?.player(layer: self, currentTime: duration, totalTime: duration)
        }
        state = .playedToTheEnd
        setPlaybackSleepPrevention(false)
        pausePlaybackTimer()
        bufferedCount = 1
        runOnMainThread { [weak self] in
            guard let self else { return }
            delegate?.player(layer: self, finish: nil)
        }
        nextPlayer()
    }
}

// MARK: - AVPictureInPictureControllerDelegate

@available(tvOS 14.0, *)
extension KSPlayerLayer: AVPictureInPictureControllerDelegate {
    public func pictureInPictureControllerDidStopPictureInPicture(_ controller: AVPictureInPictureController) {
        guard controller === player.pipController else { return }
        player.pipController?.stop(restoreUserInterface: false)
        isPipActive = false
    }

    public func pictureInPictureController(_ controller: AVPictureInPictureController, failedToStartPictureInPictureWithError error: Error) {
        guard controller === player.pipController else { return }
        KSLog("Picture in Picture failed: \(error)")
        isPipActive = false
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

    private func nextPlayer() {
        if urls.count > 1, let index = urls.firstIndex(of: url), index < urls.count - 1 {
            isAutoPlay = true
            url = urls[index + 1]
        }
    }

    private func previousPlayer() {
        if urls.count > 1, let index = urls.firstIndex(of: url), index > 0 {
            isAutoPlay = true
            url = urls[index - 1]
        }
    }

    func seek(time: TimeInterval) {
        seek(time: time, autoPlay: options.isSeekedAutoPlay) { _ in
        }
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
            guard let self else {
                return .commandFailed
            }
            self.player.shutdown()
            return .success
        }
        remoteCommand.nextTrackCommand.addTarget { [weak self] _ in
            guard let self else {
                return .commandFailed
            }
            self.nextPlayer()
            return .success
        }
        remoteCommand.previousTrackCommand.addTarget { [weak self] _ in
            guard let self else {
                return .commandFailed
            }
            self.previousPlayer()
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
            self.seek(time: self.player.currentPlaybackTime + event.interval)
            return .success
        }
        remoteCommand.skipBackwardCommand.preferredIntervals = [15]
        remoteCommand.skipBackwardCommand.addTarget { [weak self] event in
            guard let self, let event = event as? MPSkipIntervalCommandEvent else {
                return .commandFailed
            }
            self.seek(time: self.player.currentPlaybackTime - event.interval)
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
            pause()

        case .ended:
            // An interruption ended. Resume playback, if appropriate.

            guard let optionsValue = userInfo[AVAudioSessionInterruptionOptionKey] as? UInt else { return }
            let options = AVAudioSession.InterruptionOptions(rawValue: optionsValue)
            if options.contains(.shouldResume) {
                play()
            }

        default:
            break
        }
    }
    #endif
}
