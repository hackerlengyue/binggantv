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
    private var stateBeforeSeek = MediaPlaybackState.idle
    private var seekGeneration = 0
    public var allowsExternalPlayback: Bool = false
    public var usesExternalPlaybackWhileExternalScreenIsActive: Bool = false

    public var playbackRate: Float = 1 {
        didSet {
            playerItem.setVideoPlaybackRate(playbackRate)
            if playbackRate != audioOutput.playbackRate {
                audioOutput.playbackRate = playbackRate
                if audioOutput is AudioUnitPlayer {
                    var audioFilters = options.audioFilters.filter {
                        !$0.hasPrefix("atempo=")
                    }
                    if playbackRate != 1 {
                        audioFilters.append("atempo=\(playbackRate)")
                    }
                    options.audioFilters = audioFilters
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

    public required init(url: URL, options: KSOptions) {
        KSOptions.setAudioSession()
        self.url = url
        audioOutput = KSOptions.audioPlayerType.init()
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
        finishBufferingCountdown()
        #if !os(macOS)
        try? AVAudioSession.sharedInstance().setPreferredOutputNumberOfChannels(2)
        #endif
        NotificationCenter.default.removeObserver(self)
        stopAudioOutput()
        videoOutput?.invalidate()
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

    func sourceDidChange(_ item: MEPlayerItem, loadingState: LoadingState) {
        runOnMainThread { [weak self, weak item] in
            guard let self, let item, self.playerItem === item, !item.isClosed() else { return }
            self.updateLoadingState(loadingState)
        }
    }

    @MainActor
    private func updateLoadingState(_ loadingState: LoadingState) {
        if loadingState.isEndOfFile {
            playableTime = duration
        } else {
            playableTime = currentPlaybackTime + loadingState.loadedTime
        }
        if loadState == .playable {
            if !loadingState.isEndOfFile, loadingState.isStarved, options.preferredForwardBufferDuration != 0 {
                loadState = .loading
                if playbackState == .playing {
                    bufferingProgress = 0
                }
            }
        } else {
            // For VOD/files, show a preview frame immediately while buffering.
            // For live streams, wait until playback is ready and A/V PTS are
            // aligned so the first frame does not appear early and jitter/freeze
            // for ~1 s while waiting for audio or B-frame reordering.
            if loadingState.isFirst, !options.isLiveStream {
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

    public var isPlaying: Bool { playbackState == .playing }

    @MainActor
    public var naturalSize: CGSize {
        options.display == .plane ? playerItem.naturalSize : KSOptions.sceneSize
    }

    public var isExternalPlaybackActive: Bool { false }

    public var view: UIView? { videoOutput }

    public func replace(url: URL, options: KSOptions) {
        KSLog("replaceUrl \(self)")
        shutdown()
        self.url = url
        playerItem = MEPlayerItem(url: url, options: options)
        if options.videoDisable {
            videoOutput = nil
        } else if videoOutput == nil {
            videoOutput = KSOptions.videoPlayerType.init(options: options)
            videoOutput?.displayLayerDelegate = self
        }
        self.options = options
        playerItem.delegate = self
        playerItem.setVideoPlaybackRate(playbackRate)
        audioOutput.flush()
        audioOutput.renderSource = playerItem
        videoOutput?.renderSource = playerItem
        videoOutput?.options = options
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
        runOnMainThread { [weak self] in
            guard let self else {
                completion(false)
                return
            }
            self.seekOnMainThread(time: time, completion: completion)
        }
    }

    @MainActor
    private func seekOnMainThread(time: TimeInterval, completion: @escaping (Bool) -> Void) {
        guard time.isFinite else {
            completion(false)
            return
        }
        let time = max(time, 0)
        // Remember what to return to: a failed seek, or a seek issued while
        // paused, must not leave the engine stuck in `.seeking` (which also
        // blocks changeLoadState from updating the layer).
        if playbackState != .seeking {
            // Restoring `.finished` would re-fire finish(); a sought-back
            // ended stream is simply paused until play() is called.
            stateBeforeSeek = playbackState == .finished ? .paused : playbackState
        }
        seekGeneration &+= 1
        let generation = seekGeneration
        let restoreState = stateBeforeSeek
        let item = playerItem
        let seekTime = time >= duration && options.isLoopPlay ? 0 : time
        playbackState = .seeking
        bufferingProgress = 0
        guard playerItem === item, generation == seekGeneration else {
            completion(false)
            return
        }
        item.seek(time: seekTime) { [weak self, weak item] result in
            runOnMainThread { [weak self, weak item] in
                guard let self, let item, self.playerItem === item, !item.isClosed(),
                      generation == self.seekGeneration else {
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
                if self.playbackState == .seeking {
                    self.playbackState = restoreState
                }
                completion(result)
            }
        }
    }

    public func prepareToPlay() {
        KSLog("prepareToPlay \(self)")
        options.prepareTime = CACurrentMediaTime()
        runOnMainThread { [weak self] in
            guard let self else { return }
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
            self.seekGeneration &+= 1
            self.stateBeforeSeek = .idle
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
        KSLog("play \(self)")
        playbackState = .playing
        // Resume starts a fresh display-FPS window measured from now, not from
        // the last frame shown before the pause.
        playerItem.resetVideoDisplayFPS()
        if #available(iOS 15.0, tvOS 15.0, macOS 12.0, *) {
            pipController?.invalidatePlaybackState()
        }
    }

    public func pause() {
        KSLog("pause \(self)")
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
        KSLog("shutdown \(self)")
        seekGeneration &+= 1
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
    public var contentMode: UIViewContentMode {
        get {
            view?.contentMode ?? .center
        }
        set {
            view?.contentMode = newValue
        }
    }

    public func thumbnailImageAtCurrentTime() async -> CGImage? {
        videoOutput?.pixelBuffer?.cgImage()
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
        playerItem.assetTracks.compactMap { track -> MediaPlayerTrack? in
            if track.mediaType == mediaType {
                return track
            } else if mediaType == .subtitle {
                return track.closedCaptionsTrack
            }
            return nil
        }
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
