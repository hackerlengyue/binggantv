//
//  KSMEPlayer.swift
//  KSPlayer
//
//  Created by kintan on 2018/3/9.
//

import AVFoundation
import AVKit
#if canImport(UIKit)
import UIKit
#else
import AppKit
#endif

public class KSMEPlayer: NSObject {
    private var loopCount = 1
    private var playerItem: MEPlayerItem
    /// Kept so a retry can build a fresh item for the same source.
    private var url: URL
    public var isHardwareDecoding: Bool { playerItem.isHardwareDecoding }
    public let audioOutput: AudioOutput
    private var options: KSOptions
    private struct BufferingCountdown {
        let id = UUID()
        let completion: () -> Void
        var timer: Timer?

        func finish() {
            runOnMainThread {
                timer?.invalidate()
                completion()
            }
        }
    }

    private let bufferingCountdownLock = NSLock()
    private var bufferingCountdown: BufferingCountdown?
    public private(set) var videoOutput: (VideoOutput & UIView)? {
        didSet {
            oldValue?.invalidate()
            runOnMainThread {
                oldValue?.removeFromSuperview()
            }
        }
    }

    public private(set) var bufferingProgress = 0 {
        willSet {
            runOnMainThread { [weak self] in
                guard let self else { return }
                delegate?.changeBuffering(player: self, progress: newValue)
            }
        }
    }

    #if !os(macOS)
    private lazy var _pipController: Any? = {
        if #available(iOS 15.0, tvOS 15.0, macOS 12.0, *), let videoOutput {
            let contentSource = AVPictureInPictureController.ContentSource(sampleBufferDisplayLayer: videoOutput.displayLayer, playbackDelegate: self)
            let pip = KSPictureInPictureController(contentSource: contentSource)
            return pip
        } else {
            return nil
        }
    }()
    #endif

    @available(tvOS 14.0, *)
    public var pipController: KSPictureInPictureController? {
        #if os(macOS)
        // AVKit's sample-buffer host keeps the inline geometry during PiP.
        // The macOS player bridge moves this engine's renderer to an AppKit panel.
        nil
        #else
        _pipController as? KSPictureInPictureController
        #endif
    }

    private lazy var _playbackCoordinator: Any? = {
        if #available(macOS 12.0, iOS 15.0, tvOS 15.0, *) {
            let coordinator = AVDelegatingPlaybackCoordinator(playbackControlDelegate: self)
            coordinator.suspensionReasonsThatTriggerWaiting = [.stallRecovery]
            return coordinator
        } else {
            return nil
        }
    }()

    @available(macOS 12.0, iOS 15.0, tvOS 15.0, *)
    public var playbackCoordinator: AVPlaybackCoordinator {
        // swiftlint:disable force_cast
        _playbackCoordinator as! AVPlaybackCoordinator
        // swiftlint:enable force_cast
    }

    public private(set) var playableTime = TimeInterval(0)
    public weak var delegate: MediaPlayerDelegate?
    public private(set) var isReadyToPlay = false
    @MainActor private var stateAfterSeek = MediaPlaybackState.idle
    private enum PausedSeekPreview {
        case seeking
        case waitingForFrame
        case submitting
    }

    private let playbackIntent = PlaybackIntentSequence()
    /// Orders off-main `replace` calls against the `prepareToPlay` that
    /// depends on them. See `ReplacementSequencer`.
    private let replacementSequencer = ReplacementSequencer()
    /// Holds reentrant source commands until the replacement that a delegate
    /// callback interrupted has installed its asset. See `SourceCommandGate`.
    private let sourceCommandGate = SourceCommandGate()
    @MainActor private var appliedPlaybackIntent: UInt64 = 0
    @MainActor private var seekGeneration = 0
    @MainActor private var pausedSeekPreview: PausedSeekPreview?
    public var allowsExternalPlayback: Bool = false
    public var usesExternalPlaybackWhileExternalScreenIsActive: Bool = false

    public var playbackRate: Float = 1 {
        didSet {
            // NaN, zero and negative values wedge the render synchronizer and
            // make `atempo` fail to configure, so keep the last usable rate.
            guard playbackRate.isFinite, playbackRate > 0 else {
                KSLog("[player] ignoring invalid playbackRate \(playbackRate)")
                playbackRate = oldValue
                return
            }
            if audioOutput is AudioUnitPlayer {
                // FFmpeg's `atempo` filter accepts 0.5...100; normalize the
                // player rate to the same effective range so video, audio
                // output, `atempo`, and published `playbackRate` always agree.
                let effectiveRate = min(100, max(0.5, playbackRate))
                if playbackRate != effectiveRate {
                    playbackRate = effectiveRate
                }
            }
            playerItem.setVideoPlaybackRate(playbackRate)
            if playbackRate != audioOutput.playbackRate {
                audioOutput.playbackRate = playbackRate
                if audioOutput is AudioUnitPlayer {
                    options.updateAudioFilters { filters in
                        var filters = filters.filter {
                            !$0.hasPrefix("atempo=")
                        }
                        if playbackRate != 1 {
                            filters.append("atempo=\(playbackRate)")
                        }
                        return filters
                    }
                }
            }
        }
    }

    public private(set) var loadState = MediaLoadState.idle {
        didSet {
            if loadState != oldValue {
                playOrPause()
            }
        }
    }

    public private(set) var playbackState = MediaPlaybackState.idle {
        didSet {
            if playbackState != oldValue {
                playOrPause()
                if playbackState == .finished {
                    runOnMainThread { [weak self] in
                        guard let self else { return }
                        delegate?.finish(player: self, error: nil)
                    }
                }
            }
        }
    }

    public required convenience init(url: URL, options: KSOptions) {
        self.init(url: url, options: options, audioOutput: KSOptions.audioPlayerType.init())
    }

    init(url: URL, options: KSOptions, audioOutput: AudioOutput) {
        KSOptions.setAudioSession()
        self.url = url
        self.audioOutput = audioOutput
        playerItem = MEPlayerItem(url: url, options: options)
        if options.videoDisable {
            videoOutput = nil
        } else {
            videoOutput = KSOptions.videoPlayerType.init(options: options)
        }
        self.options = options
        super.init()
        playerItem.delegate = self
        audioOutput.renderSource = playerItem
        videoOutput?.renderSource = playerItem
        videoOutput?.displayLayerDelegate = self
        #if !os(macOS)
        NotificationCenter.default.addObserver(self, selector: #selector(audioRouteChange), name: AVAudioSession.routeChangeNotification, object: AVAudioSession.sharedInstance())
        if #available(tvOS 15.0, iOS 15.0, *) {
            NotificationCenter.default.addObserver(self, selector: #selector(spatialCapabilityChange), name: AVAudioSession.spatialPlaybackCapabilitiesChangedNotification, object: nil)
        }
        #endif
    }

    deinit {
        if let output = videoOutput as? MetalPlayView {
            output.invalidate()
        } else if let output = videoOutput {
            runOnMainThread { output.invalidate() }
        }
        finishBufferingCountdown()
        #if !os(macOS)
        try? AVAudioSession.sharedInstance().setPreferredOutputNumberOfChannels(2)
        #endif
        NotificationCenter.default.removeObserver(self)
        stopAudioOutput()
        playerItem.shutdown()
    }
}

// MARK: - private functions

private extension KSMEPlayer {
    func stopAudioOutput() {
        audioOutput.renderSource = nil
        if let engine = audioOutput as? AudioEnginePlayer {
            engine.shutdown()
        } else {
            audioOutput.pause()
            audioOutput.flush()
        }
    }

    func playOrPause() {
        runOnMainThread { [weak self] in
            guard let self else { return }
            let isPaused = !(self.playbackState == .playing && self.loadState == .playable)
            self.playerItem.setVideoPlaybackRunning(!isPaused)
            if isPaused {
                self.audioOutput.pause()
                self.videoOutput?.pause()
            } else {
                self.audioOutput.play()
                self.videoOutput?.play()
            }
            self.delegate?.changeLoadState(player: self)
        }
    }

    @objc private func spatialCapabilityChange(notification _: Notification) {
        KSLog("[audio] spatialCapabilityChange")
        for track in tracks(mediaType: .audio) {
            (track as? FFmpegAssetTrack)?.audioDescriptor?.updateAudioFormat()
        }
    }

    #if !os(macOS)
    @objc private func audioRouteChange(notification: Notification) {
        KSLog("[audio] audioRouteChange")
        guard let reason = notification.userInfo?[AVAudioSessionRouteChangeReasonKey] as? UInt else {
            return
        }
//        let routeChangeReason = AVAudioSession.RouteChangeReason(rawValue: reason)
//        guard [AVAudioSession.RouteChangeReason.newDeviceAvailable, .oldDeviceUnavailable, .routeConfigurationChange].contains(routeChangeReason) else {
//            return
//        }
        for track in tracks(mediaType: .audio) {
            (track as? FFmpegAssetTrack)?.audioDescriptor?.updateAudioFormat()
        }
        audioOutput.flush()
    }
    #endif
}

extension KSMEPlayer: MEPlayerDelegate {
    func sourceDidOpened(_ item: MEPlayerItem) {
        // Called on the open thread: UI-facing state (isReadyToPlay read by the
        // snapshot poll, videoOutput owned by the view hierarchy) is only
        // touched on the main thread.
        runOnMainThread { [weak self, weak item] in
            guard let self, let item, self.playerItem === item, !item.isClosed() else { return }
            options.readyTime = CACurrentMediaTime()
            let hasVideoTrack = !tracks(mediaType: .video).isEmpty
            let audioDescriptor = tracks(mediaType: .audio).first { $0.isEnabled }.flatMap {
                $0 as? FFmpegAssetTrack
            }?.audioDescriptor
            self.isReadyToPlay = true
            if !hasVideoTrack {
                self.videoOutput = nil
            }
            if let audioDescriptor {
                KSLog("[audio] audio type: \(audioOutput) prepare audioFormat )")
                audioOutput.prepare(audioFormat: audioDescriptor.audioFormat)
            }
            if let controlTimebase = videoOutput?.displayLayer.controlTimebase, options.startPlayTime > 1 {
                // startPlayTime comes from the caller; a non-finite value used
                // to trap the Int64 conversion on the main thread.
                let start = options.startPlayTime.isFinite ? options.startPlayTime.rounded() : 0
                CMTimebaseSetTime(controlTimebase, time: CMTimeMake(value: clampToInt64(start), timescale: 1))
            }
            delegate?.readyToPlay(player: self)
        }
    }

    func sourceDidFailed(_ item: MEPlayerItem, error: NSError) {
        runOnMainThread { [weak self, weak item] in
            guard let self, let item, self.playerItem === item, !item.isClosed() else { return }
            self.delegate?.finish(player: self, error: error)
        }
    }

    func sourceDidFinished(_ item: MEPlayerItem) {
        runOnMainThread { [weak self, weak item] in
            guard let self, let item, self.playerItem === item, !item.isClosed() else { return }
            if self.options.isLoopPlay {
                self.loopCount += 1
                if let renderer = self.audioOutput as? AudioRendererPlayer {
                    // Stop pulling audio before the item hands off to its
                    // next loop queue. Resume after the handoff on main.
                    renderer.pause()
                    renderer.flush()
                }
                self.delegate?.playBack(player: self, loopCount: self.loopCount)
                DispatchQueue.main.async { [weak self, weak item] in
                    guard let self, let item, self.playerItem === item, !item.isClosed(),
                          self.playbackState == .playing, self.loadState == .playable else { return }
                    self.audioOutput.play()
                    self.videoOutput?.play()
                }
            } else {
                self.playbackState = .finished
            }
        }
    }

    @MainActor
    func hasPendingVideoFrame(for item: MEPlayerItem) -> Bool {
        playerItem === item && (videoOutput as? MetalPlayView)?.hasPendingPlaybackFrame == true
    }

    func sourceDidChange(_ item: MEPlayerItem, loadingState: LoadingState) {
        runOnMainThread { [weak self, weak item] in
            guard let self, let item, self.playerItem === item, !item.isClosed() else { return }
            self.updateLoadingState(loadingState)
        }
    }

    @MainActor
    func setVideoOutputForTesting(_ output: (VideoOutput & UIView)?) {
        videoOutput = output
    }

    @MainActor
    func applyLoadingStateForTesting(_ loadingState: LoadingState) {
        updateLoadingState(loadingState)
    }

    @MainActor
    private func updateLoadingState(_ loadingState: LoadingState) {
        if loadingState.isEndOfFile {
            playableTime = duration
        } else {
            playableTime = currentPlaybackTime + loadingState.loadedTime
        }
        // Capacity updates retry presentation while the display link is paused.
        // Keep the frame queued during backpressure so it can be retried.
        let item = playerItem
        let hasPendingPreview = pausedSeekPreview != nil
        if pausedSeekPreview == .waitingForFrame, let videoOutput, let frame = item.nextVideoPreviewFrame {
            let generation = seekGeneration
            pausedSeekPreview = .submitting
            let isCurrent: @MainActor () -> Bool = { [weak self] in
                guard let self else { return false }
                return self.seekGeneration == generation && self.pausedSeekPreview == .submitting
            }
            let complete: @MainActor (VideoSubmissionResult) -> Void = { [weak self] result in
                guard let self, isCurrent() else { return }
                if result == .discarded {
                    item.discardVideoPreviewFrame(frame)
                }
                self.pausedSeekPreview = result == .presented ? nil : .waitingForFrame
            }
            if let metalOutput = videoOutput as? MetalPlayView {
                metalOutput.submitPausedSeekFrame(frame, isCurrent: isCurrent, completion: complete)
            } else {
                videoOutput.presentPausedSeekFrame(frame, isCurrent: isCurrent) {
                    complete($0 ? .presented : .backpressure)
                }
            }
        }
        guard playerItem === item, !item.isClosed() else { return }
        if !hasPendingPreview {
            (videoOutput as? MetalPlayView)?.retryPreloadFrame()
            guard playerItem === item, !item.isClosed() else { return }
        }
        if loadState == .playable {
            if !loadingState.isEndOfFile, loadingState.isStarved, options.preferredForwardBufferDuration != 0 {
                loadState = .loading
                if playbackState == .playing {
                    bufferingProgress = 0
                }
            }
        } else {
            // Render the very first decoded video frame immediately for both
            // VOD and live streams so channel zapping shows the first IDR frame
            // without holding a black screen while the forward buffer fills.
            if loadingState.isFirst, playbackState != .seeking, !hasPendingPreview {
                if videoOutput?.pixelBuffer == nil {
                    videoOutput?.readNextFrame()
                }
            }
            var progress = 100
            if loadingState.isPlayable {
                loadState = .playable
            } else {
                if loadingState.progress.isInfinite {
                    progress = 100
                } else if loadingState.progress.isNaN {
                    progress = 0
                } else {
                    // `Int(loadingState.progress)` traps outside Int's range; a
                    // corrupt buffer estimate can exceed it.
                    let clamped = min(100.0, max(0.0, loadingState.progress))
                    progress = Int(exactly: clamped.rounded(.towardZero)) ?? 100
                }
            }
            if playbackState == .playing {
                bufferingProgress = progress
            }
        }
        if duration == 0, playbackState == .playing, loadState == .playable {
            if let rate = options.liveAdaptivePlaybackRate(loadingState: loadingState) {
                playbackRate = rate
            }
        }
    }

    func sourceDidChange(oldBitRate: Int64, newBitrate: Int64) {
        KSLog("oldBitRate \(oldBitRate) change to newBitrate \(newBitrate)")
    }
}

extension KSMEPlayer: MediaPlayerProtocol {
    public var chapters: [Chapter] {
        playerItem.chapters
    }

    public var subtitleDataSouce: SubtitleDataSouce? { self }
    public var playbackVolume: Float {
        get {
            audioOutput.volume
        }
        set {
            audioOutput.volume = newValue
        }
    }

    /// setSoftwareGain applies the 100%-200% boost in the audio output's PCM
    /// path (hardware volume stays <= 1.0). Outputs without a gain stage ignore
    /// it, which is also why the snapshot reports the capability.
    public func setSoftwareGain(_ gain: Float) {
        let clamped = gain.isFinite ? max(1, min(2, gain)) : 1
        if let engine = audioOutput as? AudioEnginePlayer {
            engine.softwareGain = clamped
        } else if let renderer = audioOutput as? AudioRendererPlayer {
            renderer.softwareGain = clamped
        }
    }

    public var isPlaying: Bool { playbackState == .playing }

    @MainActor
    public var naturalSize: CGSize {
        options.display == .plane ? playerItem.naturalSize : KSOptions.sceneSize
    }

    public var isExternalPlaybackActive: Bool { false }

    public var view: UIView? { videoOutput }

    public func replace(url: URL, options: KSOptions) {
        KSLog("replaceUrl \(self)")
        // Reserve the replacement id and lifecycle token at submission time,
        // before the gate. A delegate callback can reenter here while the main
        // thread is replacing; deferring only the application keeps this call's
        // order. A newer replacement submitted afterwards from a worker then
        // already owns a newer reservation, so this older command becomes a
        // no-op when the gate drains instead of overriding the newer source.
        let reservation = playbackIntent.reserveReplacement(replacementSequencer)
        if sourceCommandGate.deferIfMutating({ [weak self] in
            self?.applyReservedReplacement(reservation, url: url, options: options)
        }) {
            return
        }
        applyReservedReplacement(reservation, url: url, options: options)
    }

    private func applyReservedReplacement(_ reservation: PlaybackIntentSequence.ReplacementReservation,
                                          url: URL, options: KSOptions) {
        playbackIntent.submitReplacement(reservation) { [weak self] intent in
            guard let self else { return }
            guard self.replacementSequencer.shouldApplyReplacement(reservation.replacement) else { return }
            if let intent { self.appliedPlaybackIntent = intent }
            self.replaceOnMainThread(url: url, options: options)
            if self.replacementSequencer.completeReplacement(reservation.replacement) {
                // A prepare submitted behind this replacement waited for it;
                // prepare the asset that is actually installed.
                self.prepareToPlayOnMainThread()
            }
        }
    }

    @MainActor
    private func replaceOnMainThread(url: URL, options: KSOptions) {
        sourceCommandGate.performMutation {
            self.shutdownOnMainThread()
            self.url = url
            self.playerItem = MEPlayerItem(url: url, options: options)
            if options.videoDisable {
                self.videoOutput = nil
            } else if self.videoOutput == nil {
                self.videoOutput = KSOptions.videoPlayerType.init(options: options)
                self.videoOutput?.displayLayerDelegate = self
            }
            self.options = options
            self.playerItem.delegate = self
            self.playerItem.setVideoPlaybackRate(self.playbackRate)
            self.audioOutput.flush()
            self.audioOutput.renderSource = self.playerItem
            self.videoOutput?.renderSource = self.playerItem
            self.videoOutput?.options = options
        }
    }

    public var currentPlaybackTime: TimeInterval {
        get {
            playerItem.currentPlaybackTime
        }
        set {
            seek(time: newValue) { _ in }
        }
    }

    public var duration: TimeInterval { playerItem.duration }

    public var fileSize: Double { playerItem.fileSize }

    public var seekable: Bool { playerItem.seekable }

    public var dynamicInfo: DynamicInfo? {
        playerItem.dynamicInfo
    }

    public func seek(time: TimeInterval, completion: @escaping ((Bool) -> Void)) {
        seek(time: time, performSeek: { item, time, completion in
            item.seek(time: time, discardPreroll: true, completion: completion)
        }, completion: completion)
    }

    func seek(time: TimeInterval,
              performSeek: @escaping (MEPlayerItem, TimeInterval, @escaping (Bool) -> Void) -> Void,
              completion: @escaping (Bool) -> Void) {
        guard time.isFinite else {
            runOnMainThread { completion(false) }
            return
        }
        let request = playbackIntent.submitSeek()
        runOnMainThread { [weak self] in
            guard let self, self.playbackIntent.isCurrent(request) else {
                completion(false)
                return
            }
            self.seekOnMainThread(time: time, request: request, performSeek: performSeek, completion: completion)
        }
    }

    @MainActor
    private func seekOnMainThread(time: TimeInterval, request: PlaybackIntentSequence.SeekRequest,
                                  performSeek: (MEPlayerItem, TimeInterval, @escaping (Bool) -> Void) -> Void,
                                  completion: @escaping (Bool) -> Void) {
        let time = max(time, 0)
        // Remember what to return to: a failed seek, or a seek issued while
        // paused, must not leave the engine stuck in `.seeking` (which also
        // blocks changeLoadState from updating the layer).
        if playbackState != .seeking {
            // Restoring `.finished` would re-fire finish(); a sought-back
            // ended stream is simply paused until play() is called.
            stateAfterSeek = playbackState == .finished ? .paused : playbackState
        }
        seekGeneration &+= 1
        let generation = seekGeneration
        pausedSeekPreview = .seeking
        (videoOutput as? MetalPlayView)?.discardPendingPlaybackFrame()
        let item = playerItem
        let duration = duration
        let seekTime = options.isLoopPlay && duration > 0 && time >= duration ? 0 : time
        playbackState = .seeking
        bufferingProgress = 0
        guard playerItem === item, seekGeneration == generation,
              playbackIntent.isCurrent(request, includingDuringPendingStop: true) else {
            completion(false)
            return
        }
        // A seek can settle paused even when it began playing. Establish
        // the cutoff before decoding starts, for both preview and resume.
        performSeek(item, seekTime) { [weak self, weak item] result in
            runOnMainThread { [weak self, weak item] in
                guard let self, let item, self.playerItem === item, !item.isClosed(),
                      self.seekGeneration == generation,
                      self.playbackIntent.isCurrent(request, includingDuringPendingStop: true) else {
                    completion(false)
                    return
                }
                if result {
                    self.audioOutput.flush()
                    if let controlTimebase = self.videoOutput?.displayLayer.controlTimebase {
                        let position = self.currentPlaybackTime
                        if position.isFinite {
                            CMTimebaseSetTime(controlTimebase, time: CMTimeMake(value: clampToInt64(max(0, position)), timescale: 1))
                        }
                    }
                }
                let layerIntent = (self.delegate as? KSPlayerLayer)?.pendingPlaybackState(for: self)
                guard layerIntent != .stopped else {
                    // The completion can supersede the queued Stop with Play.
                    // Leave .seeking now because this request has settled.
                    self.pausedSeekPreview = nil
                    self.playbackState = .paused
                    completion(false)
                    return
                }
                let engineIntent = self.playbackIntent.pendingState(after: self.appliedPlaybackIntent)
                let nextState = layerIntent ?? (engineIntent == .stopped ? nil : engineIntent) ?? self.stateAfterSeek
                let needsPreview = result && self.videoOutput != nil
                    && (nextState == .paused || nextState == .idle)
                self.pausedSeekPreview = needsPreview ? .waitingForFrame : nil
                self.playbackState = nextState
                if #available(iOS 15.0, tvOS 15.0, macOS 12.0, *) {
                    self.pipController?.invalidatePlaybackState()
                }
                completion(result)
            }
        }
    }

    public func prepareToPlay() {
        KSLog("prepareToPlay \(self)")
        // Reserve the command at call time, before the gate: a reentrant
        // prepare deferred during a replacement must stay older than a worker
        // shutdown submitted before the callback returns.
        let submission = replacementSequencer.submitPrepare()
        let apply: @MainActor () -> Void = { [weak self] in
            guard let self else { return }
            // Reject the stale prepare before touching `playbackIntent`: its
            // restart would otherwise clear the newer shutdown's stop intent
            // even though this prepare never runs.
            guard self.replacementSequencer.beginPrepare(submission) else { return }
            self.playbackIntent.submitRestart(afterSequence: submission) { [weak self] _ in
                guard let self, self.replacementSequencer.isCurrentPrepare(submission) else { return }
                self.prepareToPlayOnMainThread()
            }
        }
        if sourceCommandGate.deferIfMutating(apply) { return }
        runOnMainThread(block: apply)
    }

    @MainActor
    private func prepareToPlayOnMainThread() {
        sourceCommandGate.performMutation {
            self.options.prepareTime = CACurrentMediaTime()
            // A retry after a mid-stream error or a shutdown retires the old
            // item instead of reopening it. Its serial operation queue may
            // still be blocked in a failed reader pushing into a full track
            // queue, so reopening it would wait behind that reader forever.
            // Replacing it also makes the `source === playerItem` identity
            // checks reject every queued callback from the retired attempt.
            if self.playerItem.hasStarted {
                self.retirePlayerItemForRetry()
            }
            // Reset the playback intent before ready/loading state: a stale
            // `.playing` used to make the replacement resume on its own even
            // when the caller only issued a paused seek.
            self.invalidateSeek()
            self.stateAfterSeek = .idle
            self.playbackState = .idle
            self.isReadyToPlay = false
            self.loadState = .idle
            self.bufferingProgress = 0
            self.playerItem.prepareToPlay()
        }
    }

    /// Drops the current item and installs a pristine replacement, mirroring
    /// `replace(url:options:)` without touching the video output.
    private func retirePlayerItemForRetry() {
        let retired = playerItem
        retired.delegate = nil
        // Assert the interrupt flag and wake every blocked track so the old
        // reader cannot keep this item's queue busy.
        retired.shutdown()
        let replacement = MEPlayerItem(url: url, options: options)
        replacement.delegate = self
        replacement.setVideoPlaybackRate(playbackRate)
        playerItem = replacement
        audioOutput.flush()
        audioOutput.renderSource = replacement
        videoOutput?.renderSource = replacement
        videoOutput?.options = options
    }

    public func play() {
        playbackIntent.submit(.playing) { [weak self] intent in
            guard let self else { return }
            self.appliedPlaybackIntent = intent
            self.playOnMainThread()
        }
    }

    @MainActor
    private func playOnMainThread() {
        KSLog("play \(self)")
        if playbackState == .seeking {
            stateAfterSeek = .playing
            return
        }
        pausedSeekPreview = nil
        playbackState = .playing
        // Resume starts a fresh display-FPS window measured from now, not from
        // the last frame shown before the pause.
        playerItem.resetVideoDisplayFPS()
        if #available(iOS 15.0, tvOS 15.0, macOS 12.0, *) {
            pipController?.invalidatePlaybackState()
        }
    }

    public func pause() {
        playbackIntent.submit(.paused) { [weak self] intent in
            guard let self else { return }
            self.appliedPlaybackIntent = intent
            self.pauseOnMainThread()
        }
    }

    @MainActor
    private func pauseOnMainThread() {
        KSLog("pause \(self)")
        // A replacement installs a fresh item while the engine is still
        // `.stopped`. A pause that follows it (queued Next then Pause) must
        // settle the engine `.paused` so it matches the layer. A shut-down
        // item stays stopped: pausing it must not resurrect the engine.
        guard playbackState != .stopped || !playerItem.isClosed() else { return }
        if playbackState == .seeking {
            stateAfterSeek = .paused
            return
        }
        playbackState = .paused
        // The display counter ages while paused: restart the measured-FPS
        // window so the first second after resume is not reported as a low or
        // zero frame rate.
        playerItem.resetVideoDisplayFPS()
        if #available(iOS 15.0, tvOS 15.0, macOS 12.0, *) {
            pipController?.invalidatePlaybackState()
        }
    }

    public func shutdown() {
        // Reserve the shutdown and its stop intent at call time, before the
        // gate. A reentrant shutdown deferred during a replacement is older
        // than a worker replacement or prepare submitted before the callback
        // returns, so its deferred application must be a no-op.
        let reservation = playbackIntent.reserveShutdown(replacementSequencer)
        let apply: @MainActor () -> Void = { [weak self] in
            guard let self else { return }
            self.playbackIntent.submitShutdown(reservation, self.replacementSequencer) { [weak self] in
                guard let self else { return }
                self.appliedPlaybackIntent = reservation.intent
                self.sourceCommandGate.performMutation { self.shutdownOnMainThread() }
            }
        }
        if sourceCommandGate.deferIfMutating(apply) { return }
        runOnMainThread(block: apply)
    }

    @MainActor
    private func shutdownOnMainThread() {
        KSLog("shutdown \(self)")
        invalidateSeek()
        (videoOutput as? MetalPlayView)?.discardPendingPlaybackFrame()
        stopAudioOutput()
        playbackState = .stopped
        loadState = .idle
        isReadyToPlay = false
        loopCount = 0
        playerItem.shutdown()
        options.prepareTime = 0
        options.dnsStartTime = 0
        options.tcpStartTime = 0
        options.tcpConnectedTime = 0
        options.openTime = 0
        options.findTime = 0
        options.readyTime = 0
        options.readAudioTime = 0
        options.readVideoTime = 0
        options.decodeAudioTime = 0
        options.decodeVideoTime = 0
        if KSOptions.isClearVideoWhereReplace {
            videoOutput?.flush()
        }
        finishBufferingCountdown()
    }

    @MainActor
    private func invalidateSeek() {
        seekGeneration &+= 1
        pausedSeekPreview = nil
    }

    @MainActor
    public var contentMode: UIViewContentMode {
        get {
            view?.contentMode ?? .center
        }
        set {
            view?.contentMode = newValue
        }
    }

    @MainActor
    public func thumbnailImageAtCurrentTime() async -> CGImage? {
        // Replacement installs and removes the video view on the main actor.
        dispatchPrecondition(condition: .onQueue(.main))
        guard let buffer = videoOutput?.pixelBuffer else { return nil }
        return await buffer.cgImageOffMainActor()
    }

    public func enterBackground() {}

    public func enterForeground() {}

    public var isMuted: Bool {
        get {
            audioOutput.isMuted
        }
        set {
            audioOutput.isMuted = newValue
        }
    }

    public func activeVideoTrack() -> (any MediaPlayerTrack)? {
        let video = playerItem.assetTracks.lazy.filter { $0.mediaType == .video }
        return video.first(where: { $0.isEnabled }) ?? video.first
    }

    public func tracks(mediaType: AVFoundation.AVMediaType) -> [MediaPlayerTrack] {
        let tracks = playerItem.assetTracks
        var result: [MediaPlayerTrack] = tracks.filter { $0.mediaType == mediaType }
        if mediaType == .subtitle {
            if let sharedCC = playerItem.sharedClosedCaptionsTrack {
                result.append(sharedCC)
            } else {
                let hasEnabledVideo = tracks.contains { $0.mediaType == .video && $0.isEnabled }
                var seen = Set<ObjectIdentifier>()
                for track in tracks where track.mediaType == .video && (!hasEnabledVideo || track.isEnabled) {
                    if let cc = track.closedCaptionsTrack, seen.insert(ObjectIdentifier(cc)).inserted {
                        result.append(cc)
                    }
                }
            }
        }
        return result
    }

    public func select(track: some MediaPlayerTrack) {
        if playerItem.select(track: track) {
            audioOutput.flush()
        }
    }
}

@available(tvOS 14.0, *)
extension KSMEPlayer: AVPictureInPictureSampleBufferPlaybackDelegate {
    public func pictureInPictureController(_: AVPictureInPictureController, setPlaying playing: Bool) {
        // Route through KSPlayerLayer when it is the delegate: calling play()
        // here alone leaves the layer state (and the snapshot Go reads) on
        // "playing" after the user pauses from the PiP window.
        if let layer = delegate as? KSPlayerLayer {
            if playing {
                layer.play()
            } else {
                layer.pause()
            }
            return
        }
        if playing {
            play()
        } else {
            pause()
        }
    }

    public func pictureInPictureControllerTimeRangeForPlayback(_: AVPictureInPictureController) -> CMTimeRange {
        // Handle live streams.
        if duration == 0 {
            return CMTimeRange(start: .negativeInfinity, duration: .positiveInfinity)
        }
        return CMTimeRange(start: 0, end: duration)
    }

    public func pictureInPictureControllerIsPlaybackPaused(_: AVPictureInPictureController) -> Bool {
        !isPlaying
    }

    public func pictureInPictureController(_: AVPictureInPictureController, didTransitionToRenderSize _: CMVideoDimensions) {}

    public func pictureInPictureController(_: AVPictureInPictureController, skipByInterval skipInterval: CMTime) async {
        seek(time: currentPlaybackTime + skipInterval.seconds) { _ in }
    }

    public func pictureInPictureControllerShouldProhibitBackgroundAudioPlayback(_: AVPictureInPictureController) -> Bool {
        false
    }
}

@available(macOS 12.0, iOS 15.0, tvOS 15.0, *)
extension KSMEPlayer: AVPlaybackCoordinatorPlaybackControlDelegate {
    public func playbackCoordinator(_: AVDelegatingPlaybackCoordinator, didIssue playCommand: AVDelegatingPlaybackCoordinatorPlayCommand, completionHandler: @escaping () -> Void) {
        guard playCommand.expectedCurrentItemIdentifier == (playbackCoordinator as? AVDelegatingPlaybackCoordinator)?.currentItemIdentifier else {
            completionHandler()
            return
        }
        DispatchQueue.main.async { [weak self] in
            guard let self else {
                return
            }
            if self.playbackState != .playing {
                self.play()
            }
            completionHandler()
        }
    }

    public func playbackCoordinator(_: AVDelegatingPlaybackCoordinator, didIssue pauseCommand: AVDelegatingPlaybackCoordinatorPauseCommand, completionHandler: @escaping () -> Void) {
        guard pauseCommand.expectedCurrentItemIdentifier == (playbackCoordinator as? AVDelegatingPlaybackCoordinator)?.currentItemIdentifier else {
            completionHandler()
            return
        }
        DispatchQueue.main.async { [weak self] in
            guard let self else {
                return
            }
            if self.playbackState != .paused {
                self.pause()
            }
            completionHandler()
        }
    }

    public func playbackCoordinator(_: AVDelegatingPlaybackCoordinator, didIssue seekCommand: AVDelegatingPlaybackCoordinatorSeekCommand) async {
        guard seekCommand.expectedCurrentItemIdentifier == (playbackCoordinator as? AVDelegatingPlaybackCoordinator)?.currentItemIdentifier else {
            return
        }
        let seekTime = fmod(seekCommand.itemTime.seconds, duration)
        if abs(currentPlaybackTime - seekTime) < CGFLOAT_EPSILON {
            return
        }
        seek(time: seekTime) { _ in }
    }

    public func playbackCoordinator(_: AVDelegatingPlaybackCoordinator, didIssue bufferingCommand: AVDelegatingPlaybackCoordinatorBufferingCommand, completionHandler: @escaping () -> Void) {
        guard bufferingCommand.expectedCurrentItemIdentifier == (playbackCoordinator as? AVDelegatingPlaybackCoordinator)?.currentItemIdentifier else {
            completionHandler()
            return
        }
        scheduleBufferingCountdown(dueDate: bufferingCommand.completionDueDate, completionHandler: completionHandler)
    }
}

extension KSMEPlayer {
    func scheduleBufferingCountdown(dueDate: Date?, completionHandler: @escaping () -> Void) {
        // Publish the completion before dispatching to main so shutdown can
        // finish it even if the timer has not been installed yet.
        let countdown = BufferingCountdown(completion: completionHandler)
        let previous = bufferingCountdownLock.withLock {
            let previous = bufferingCountdown
            bufferingCountdown = countdown
            return previous
        }
        previous?.finish()
        let id = countdown.id
        runOnMainThread { [weak self] in
            guard let self else { return }
            guard self.loadState != .playable, !self.playerItem.isClosed(), let dueDate else {
                self.finishBufferingCountdown(id: id)
                return
            }
            self.bufferingCountdownLock.withLock {
                guard self.bufferingCountdown?.id == id else { return }
                let timer = Timer(timeInterval: max(0, dueDate.timeIntervalSinceNow), repeats: false) { [weak self] _ in
                    self?.finishBufferingCountdown(id: id)
                }
                self.bufferingCountdown?.timer = timer
                RunLoop.main.add(timer, forMode: .common)
            }
        }
    }

    private func finishBufferingCountdown(id: UUID? = nil) {
        let finished = bufferingCountdownLock.withLock {
            let current = bufferingCountdown
            guard id == nil || current?.id == id else { return nil as BufferingCountdown? }
            bufferingCountdown = nil
            return current
        }
        finished?.finish()
    }
}

extension KSMEPlayer: DisplayLayerDelegate {
    public func change(displayLayer: AVSampleBufferDisplayLayer) {
        #if !os(macOS)
        if #available(iOS 15.0, tvOS 15.0, macOS 12.0, *) {
            // A mid-stream format change rebuilds the display layer and with it
            // the PiP content source. Stop an active PiP session first: the
            // floating window would otherwise keep a layer that is no longer
            // attached to the view.
            if let existing = pipController, existing.isPictureInPictureActive {
                existing.stop(restoreUserInterface: false)
            }
            let contentSource = AVPictureInPictureController.ContentSource(sampleBufferDisplayLayer: displayLayer, playbackDelegate: self)
            _pipController = KSPictureInPictureController(contentSource: contentSource)
            // 更改contentSource会直接crash
//            pipController?.contentSource = contentSource
        }
        #endif
    }
}

public extension KSMEPlayer {
    func startRecord(url: URL) {
        playerItem.startRecord(url: url)
    }

    func stoptRecord() {
        playerItem.stopRecord()
    }
}
