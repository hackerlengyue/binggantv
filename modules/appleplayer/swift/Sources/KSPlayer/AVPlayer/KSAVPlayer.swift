import AVFoundation
import AVKit
#if canImport(UIKit)
import UIKit
#else
import AppKit

public typealias UIImage = NSImage
#endif
import Combine
import CoreGraphics
import os

#if !canImport(UIKit)
private final class NonAnimatingPlayerLayer: AVPlayerLayer {
    private static let disabledActions: [String: CAAction] = [
        "bounds": NSNull(),
        "position": NSNull(),
        "frame": NSNull(),
        "transform": NSNull(),
        "sublayerTransform": NSNull(),
        "contents": NSNull(),
        "contentsRect": NSNull(),
        "sublayers": NSNull(),
        "hidden": NSNull(),
        "opacity": NSNull(),
        "videoGravity": NSNull(),
    ]

    override func action(forKey _: String) -> CAAction? {
        nil
    }

    private static func disableRecursively(_ layer: CALayer) {
        layer.actions = disabledActions
        layer.removeAllAnimations()
        for sub in layer.sublayers ?? [] {
            disableRecursively(sub)
        }
    }

    override func addSublayer(_ layer: CALayer) {
        Self.disableRecursively(layer)
        super.addSublayer(layer)
        Self.disableRecursively(layer)
    }

    override func layoutSublayers() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        super.layoutSublayers()
        CATransaction.commit()
    }
}
#endif

public final class KSAVPlayerView: UIView {
    public let player = AVQueuePlayer()
    #if !canImport(UIKit)
    fileprivate let playerLayer: AVPlayerLayer = NonAnimatingPlayerLayer()
    #endif
    override public init(frame: CGRect) {
        super.init(frame: frame)
        #if !canImport(UIKit)
        wantsLayer = true
        layer?.backgroundColor = NSColor.black.cgColor
        layer?.masksToBounds = true
        playerLayer.backgroundColor = NSColor.black.cgColor
        playerLayer.masksToBounds = true
        playerLayer.videoGravity = .resizeAspect
        playerLayer.actions = [
            "bounds": NSNull(),
            "position": NSNull(),
            "frame": NSNull(),
            "sublayers": NSNull(),
            "contents": NSNull(),
            "hidden": NSNull(),
            "videoGravity": NSNull(),
        ]
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        playerLayer.frame = bounds
        CATransaction.commit()
        layer?.addSublayer(playerLayer)
        #endif
        playerLayer.player = player
        player.automaticallyWaitsToMinimizeStalling = false
    }

    #if !canImport(UIKit)
    override public func layout() {
        super.layout()
        if playerLayer.superlayer === layer {
            CATransaction.begin()
            CATransaction.setDisableActions(true)
            playerLayer.frame = bounds
            CATransaction.commit()
        }
    }
    #endif

    @available(*, unavailable)
    public required init?(coder _: NSCoder) {
        fatalError("init(coder:) has not been implemented")
    }

    override public var contentMode: UIViewContentMode {
        get {
            switch playerLayer.videoGravity {
            case .resize:
                return .scaleToFill
            case .resizeAspect:
                return .scaleAspectFit
            case .resizeAspectFill:
                return .scaleAspectFill
            default:
                return .scaleAspectFit
            }
        }
        set {
            switch newValue {
            case .scaleToFill:
                playerLayer.videoGravity = .resize
            case .scaleAspectFit:
                playerLayer.videoGravity = .resizeAspect
            case .scaleAspectFill:
                playerLayer.videoGravity = .resizeAspectFill
            case .center:
                playerLayer.videoGravity = .resizeAspect
            default:
                break
            }
        }
    }

    #if canImport(UIKit)
    override public class var layerClass: AnyClass { AVPlayerLayer.self }
    fileprivate var playerLayer: AVPlayerLayer {
        // swiftlint:disable force_cast
        layer as! AVPlayerLayer
        // swiftlint:enable force_cast
    }
    #endif
}

@MainActor
public class KSAVPlayer {
    private static let fallbackPlaybackError = NSError(
        domain: "AVMoviePlayer", code: -1,
        userInfo: [NSLocalizedDescriptionKey: "AVPlayer playback failed"]
    )

    private var cancellable: AnyCancellable?
    private var screenshotOutput: (item: AVPlayerItem, output: AVPlayerItemVideoOutput)?
    private var options: KSOptions {
        didSet {
            player.currentItem?.preferredForwardBufferDuration = options.preferredForwardBufferDuration
            cancellable = options.$preferredForwardBufferDuration.sink { [weak self] newValue in
                self?.player.currentItem?.preferredForwardBufferDuration = newValue
            }
        }
    }

    private let playerView = KSAVPlayerView()
    private var urlAsset: AVURLAsset
    private var shouldSeekTo = TimeInterval(0)
    private var playerLooper: AVPlayerLooper?
    private var statusObservation: NSKeyValueObservation?
    private var loadedTimeRangesObservation: NSKeyValueObservation?
    private var bufferEmptyObservation: NSKeyValueObservation?
    private var likelyToKeepUpObservation: NSKeyValueObservation?
    private var bufferFullObservation: NSKeyValueObservation?
    private var itemObservation: NSKeyValueObservation?
    private var timeControlObservation: NSKeyValueObservation?
    private var loopCountObservation: NSKeyValueObservation?
    private var loopStatusObservation: NSKeyValueObservation?
    private var mediaPlayerTracks = [AVMediaPlayerTrack]()
    private var alternateAudioTracks = [AVMediaSelectionTrack]()
    private var alternateSubtitleTracks = [AVMediaSelectionTrack]()
    private struct SeekState {
        var epoch: UInt64 = 0
        // Non-nil while seeking. Play and pause update the state to restore.
        var resumeState: MediaPlaybackState?
        // Active unsettled seek completion for `epoch`. Settled immediately
        // with `false` on supersession, invalidation, or `deinit`.
        var pendingCompletion: ((Bool) -> Void)?
    }

    private nonisolated let seekState = OSAllocatedUnfairLock(initialState: SeekState())
    /// Software gain for the 100%-200% volume boost on progressive/local
    /// media. HLS has no tap (AVFoundation bypasses it), so the gain is 1.
    private let volumeBoostGain = VolumeBoostGain()
    private var volumeBoostLoad: Task<Void, Never>?
    public private(set) var supportsSoftwareGain = false
    public var onSoftwareGainReady: (() -> Void)?
    public var softwareGain: Float {
        get { volumeBoostGain?.value ?? 1 }
        set { volumeBoostGain?.value = newValue }
    }
    /// Orders off-main `replace` calls against the `prepareToPlay` that
    /// depends on them. See `ReplacementSequencer`.
    private let replacementSequencer = ReplacementSequencer()
    /// Holds reentrant source commands until the replacement that a delegate
    /// callback interrupted has installed its asset. See `SourceCommandGate`.
    private let sourceCommandGate = SourceCommandGate()
    private var deliveringReplacedSeekCancellation = false
    private var error: Error? {
        didSet {
            if let error {
                delegate?.finish(player: self, error: error)
            }
        }
    }

    private lazy var _pipController: Any? = {
        if #available(tvOS 14.0, *) {
            let pip = KSPictureInPictureController(playerLayer: playerView.playerLayer)
            return pip
        } else {
            return nil
        }
    }()

    @available(tvOS 14.0, *)
    public var pipController: KSPictureInPictureController? {
        _pipController as? KSPictureInPictureController
    }

    public var naturalSize: CGSize = .zero
    public let dynamicInfo: DynamicInfo? = nil
    @available(macOS 12.0, iOS 15.0, tvOS 15.0, *)
    public var playbackCoordinator: AVPlaybackCoordinator {
        playerView.player.playbackCoordinator
    }

    public private(set) var bufferingProgress = 0 {
        didSet {
            delegate?.changeBuffering(player: self, progress: bufferingProgress)
        }
    }

    public weak var delegate: MediaPlayerDelegate?
    public private(set) var duration: TimeInterval = 0
    public private(set) var fileSize: Double = 0
    public private(set) var playableTime: TimeInterval = 0
    public let chapters: [Chapter] = []
    public var playbackRate: Float = 1 {
        didSet {
            if playbackState == .playing {
                player.rate = playbackRate
            }
        }
    }

    public var playbackVolume: Float = 1.0 {
        didSet {
            if player.volume != playbackVolume {
                player.volume = playbackVolume
            }
        }
    }

    public private(set) var loadState = MediaLoadState.idle {
        didSet {
            if loadState != oldValue {
                playOrPause()
                if loadState == .loading || loadState == .idle {
                    bufferingProgress = 0
                }
            }
        }
    }

    public private(set) var playbackState = MediaPlaybackState.idle {
        didSet {
            if playbackState != oldValue {
                playOrPause()
                if playbackState == .finished {
                    delegate?.finish(player: self, error: nil)
                }
            }
        }
    }

    public private(set) var isReadyToPlay = false {
        didSet {
            if isReadyToPlay != oldValue {
                if isReadyToPlay {
                    options.readyTime = CACurrentMediaTime()
                    delegate?.readyToPlay(player: self)
                }
            }
        }
    }

    #if os(xrOS)
    public var allowsExternalPlayback = false
    public var usesExternalPlaybackWhileExternalScreenIsActive = false
    public let isExternalPlaybackActive = false
    #else
    public var allowsExternalPlayback: Bool {
        get {
            player.allowsExternalPlayback
        }
        set {
            player.allowsExternalPlayback = newValue
        }
    }

    #if os(macOS)
    public var usesExternalPlaybackWhileExternalScreenIsActive = false
    #else
    public var usesExternalPlaybackWhileExternalScreenIsActive: Bool {
        get {
            player.usesExternalPlaybackWhileExternalScreenIsActive
        }
        set {
            player.usesExternalPlaybackWhileExternalScreenIsActive = newValue
        }
    }
    #endif

    public var isExternalPlaybackActive: Bool {
        player.isExternalPlaybackActive
    }
    #endif

    public required init(url: URL, options: KSOptions) {
        KSOptions.setAudioSession()
        urlAsset = AVURLAsset(url: url, options: options.avOptions)
        self.options = options
        itemObservation = player.observe(\.currentItem) { [weak self] player, _ in
            let item = player.currentItem
            runOnMainThread { [weak self] in
                guard let self, self.player.currentItem === item else { return }
                self.observer(playerItem: item)
            }
        }
        // The system PiP window (and Control Center) drive AVQueuePlayer
        // directly. Mirror that back into playbackState so KSPlayerLayer's
        // state, and the snapshot Go reads, follow a pause/play from PiP.
        timeControlObservation = player.observe(\.timeControlStatus) { [weak self] _, _ in
            // KVO can fire on any thread; playbackState drives MainActor
            // delegates, so settle the change on the main thread.
            runOnMainThread { [weak self] in
                guard let self, self.isReadyToPlay, self.seekState.withLock({ $0.resumeState == nil }) else { return }
                // Read the current status after the hop; a queued observation
                // may predate a pause or replacement of the item.
                switch self.player.timeControlStatus {
                case .playing:
                    if self.playbackState != .playing {
                        self.playbackState = .playing
                    }
                case .paused:
                    if self.playbackState == .playing {
                        self.playbackState = .paused
                    }
                case .waitingToPlayAtSpecifiedRate:
                    // A stall, not a user pause: keep the buffering state.
                    break
                @unknown default:
                    break
                }
            }
        }
    }

    deinit {
        // deinit is nonisolated: invalidate directly instead of calling the
        // main-actor helper. NSKeyValueObservation.invalidate is thread-safe.
        volumeBoostLoad?.cancel()
        itemObservation?.invalidate()
        timeControlObservation?.invalidate()
        statusObservation?.invalidate()
        loadedTimeRangesObservation?.invalidate()
        bufferEmptyObservation?.invalidate()
        likelyToKeepUpObservation?.invalidate()
        bufferFullObservation?.invalidate()
        loopCountObservation?.invalidate()
        loopStatusObservation?.invalidate()
        playerLooper?.disableLooping()
        cancellable?.cancel()
        if let screenshotOutput {
            runOnMainThread {
                screenshotOutput.item.remove(screenshotOutput.output)
            }
        }
        NotificationCenter.default.removeObserver(self)
        let pendingSeekCompletion = seekState.withLock { state -> ((Bool) -> Void)? in
            state.epoch &+= 1
            state.resumeState = nil
            defer { state.pendingCompletion = nil }
            return state.pendingCompletion
        }
        if let pendingSeekCompletion {
            runOnMainThread {
                pendingSeekCompletion(false)
            }
        }
    }
}

extension KSAVPlayer {
    public var player: AVQueuePlayer { playerView.player }
    public var playerLayer: AVPlayerLayer { playerView.playerLayer }
    @objc private nonisolated func moviePlayDidEnd(notification: Notification) {
        // AVFoundation may post on a background thread; playbackState drives
        // MainActor delegates.
        let item = notification.object as AnyObject?
        let receipt = seekState.withLock { (epoch: $0.epoch, wasSeeking: $0.resumeState != nil) }
        runOnMainThread { [weak self] in
            guard let self else { return }
            if let item, item !== self.player.currentItem {
                return
            }
            // A seek may have started or completed while EOF waited for main.
            guard !receipt.wasSeeking, self.seekState.withLock({ $0.epoch == receipt.epoch }) else { return }
            if self.options.isLoopPlay {
                // Live enable: no AVPlayerLooper was created when the item was
                // installed, so seek back to the start and keep playing.
                guard self.playerLooper == nil else { return }
                self.seek(time: 0) { _ in }
                self.play()
                return
            }
            self.playbackState = .finished
        }
    }

    @objc private func playerItemFailedToPlayToEndTime(notification: Notification) {
        let item = notification.object as AnyObject?
        let userInfo = notification.userInfo
        runOnMainThread { [weak self] in
            guard let self else { return }
            if let item, item !== self.player.currentItem {
                return
            }
            self.handleFailedToPlayToEndTime(userInfo: userInfo)
        }
    }

    private func handleFailedToPlayToEndTime(userInfo: [AnyHashable: Any]?) {
        var playError: Error?
        if let userInfo {
            if let error = userInfo["error"] as? Error {
                playError = error
            } else if let error = userInfo[AVPlayerItemFailedToPlayToEndTimeErrorKey] as? NSError {
                playError = error
            } else if let errorCode = (userInfo["error"] as? NSNumber)?.intValue {
                playError = NSError(domain: "AVMoviePlayer", code: errorCode, userInfo: nil)
            }
        }
        error = playError ?? player.currentItem?.error ?? Self.fallbackPlaybackError
    }

    private func updateStatus(item: AVPlayerItem) {
        if item.status == .readyToPlay {
            Task { [weak self] in
                let legibleGroup = try? await item.asset.loadMediaSelectionGroup(for: .legible)
                guard let self, self.player.currentItem === item, item.status == .readyToPlay else { return }
                self.updateReadyItem(item, legibleGroup: legibleGroup)
            }
        } else if item.status == .failed {
            error = item.error ?? Self.fallbackPlaybackError
        }
    }

    private func updateReadyItem(_ item: AVPlayerItem, legibleGroup: AVMediaSelectionGroup?) {
        options.findTime = CACurrentMediaTime()
        let itemTracks = item.tracks
        mediaPlayerTracks = itemTracks.map {
            AVMediaPlayerTrack(track: $0)
        }
        configureAudioTracks(item: item)
        configureSubtitleTracks(item: item, group: legibleGroup)
        let playableVideo = mediaPlayerTracks.first {
            $0.mediaType == .video && $0.isPlayable
        }
        if let playableVideo {
            naturalSize = playableVideo.naturalSize
        } else if !mediaPlayerTracks.contains(where: { $0.mediaType == .video }),
                  (!alternateAudioTracks.isEmpty || mediaPlayerTracks.contains(where: { $0.mediaType == .audio && $0.isPlayable }))
        {
            // Audio-only stream (radio, audio HLS): nothing to show, but
            // perfectly playable. Unplayable video still errors so the
            // layer can fall back to the FFmpeg engine.
            naturalSize = .zero
        } else {
            error = NSError(errorCode: .videoTracksUnplayable)
            return
        }
        duration = Self.finiteDuration(item.duration.seconds)
        fileSize = Self.estimatedFileSize(
            bitRate: mediaPlayerTracks.reduce(Float.zero) { $0 + $1.estimatedDataRate },
            duration: duration
        )
        updateBufferState(item: item)
        updatePlayableDuration(item: item)
        isReadyToPlay = true
    }

    /// An indefinite / invalid `CMTime` (live HLS, an opening stream) yields a
    /// NaN or negative duration. Report 0 so the UI shows a live stream instead
    /// of `nan` and the progress math stays finite.
    static func finiteDuration(_ seconds: TimeInterval) -> TimeInterval {
        guard seconds.isFinite, seconds > 0 else { return 0 }
        return seconds
    }

    static func estimatedFileSize(bitRate: Float, duration: TimeInterval) -> Double {
        guard bitRate.isFinite, bitRate > 0, duration.isFinite, duration > 0 else { return 0 }
        return Double(bitRate) * duration / 8
    }

    private func configureAudioTracks(item: AVPlayerItem) {
        let audioTracks = mediaPlayerTracks.filter { $0.mediaType == .audio }
        alternateAudioTracks.removeAll()
        // An HLS variant usually exposes only its current audio stream in
        // item.tracks. The audible group describes the renditions it can switch to.
        if audioTracks.count <= 1,
           let group = item.asset.mediaSelectionGroup(forMediaCharacteristic: .audible),
           let tracks = AVMediaSelectionTrack.audioRenditions(item: item, group: group) {
            alternateAudioTracks = tracks
        } else {
            let enabledPlayable = audioTracks.indices.filter { audioTracks[$0].isPlayable && audioTracks[$0].isEnabled }
            let selected: Int?
            if enabledPlayable.count > 1 {
                selected = enabledPlayable.first { audioTracks[$0].isEnabledInAsset } ?? enabledPlayable.first
            } else if enabledPlayable.isEmpty {
                selected = fallbackAudioTrackIndex(audioTracks.map { ($0.isPlayable, $0.isEnabled, $0.isEnabledInAsset) })
            } else {
                selected = nil
            }
            if let selected {
                for index in audioTracks.indices {
                    audioTracks[index].isEnabled = index == selected
                }
            }
        }
    }

    private func configureSubtitleTracks(item: AVPlayerItem, group: AVMediaSelectionGroup?) {
        alternateSubtitleTracks.removeAll()
        guard let group else { return }
        let playableOptions = group.options.filter(\.isPlayable)
        guard !playableOptions.isEmpty else { return }

        if !options.autoSelectEmbedSubtitle, group.allowsEmptySelection {
            // Override AVPlayer's automatic selection for this group only.
            item.select(nil, in: group)
        }

        // Allocate high positive subtitle IDs and skip existing item and audio
        // IDs. The bridge uses negative IDs for Off.
        let usedTrackIDs = Set(mediaPlayerTracks.map(\.trackID) + alternateAudioTracks.map(\.trackID))
        var trackID = Int32.max - 0x10000
        for option in playableOptions {
            while trackID > 0, usedTrackIDs.contains(trackID) {
                trackID -= 1
            }
            guard trackID > 0 else { break }
            alternateSubtitleTracks.append(AVMediaSelectionTrack(
                item: item, group: group, option: option, mediaType: .subtitle, trackID: trackID
            ))
            trackID -= 1
        }
    }

    func updatePlayableDuration(item: AVPlayerItem) {
        let duration = item.duration.seconds
        let currentTime = item.currentTime()
        let ranges = item.loadedTimeRanges.map(\.timeRangeValue)
        // AVFoundation time ranges exclude their end, so a playhead that
        // reaches EOF before readiness can be outside a fully loaded range.
        let fullyBuffered = duration.isFinite && duration > 0 && ranges.contains {
            let end = $0.end.seconds
            return $0.isValid && $0.start.seconds <= 0 && end.isFinite && end > 0 && end + 1.0 / 600 >= duration
        }
        if fullyBuffered {
            playableTime = duration
            bufferingProgress = 100
        } else if let range = ranges.first(where: { CMTimeRangeContainsTime($0, time: currentTime) }) {
            playableTime = range.end.seconds
            guard playableTime > 0 else { return }
            if duration.isFinite, duration > 0, playableTime >= duration {
                bufferingProgress = 100
            } else {
                let loadedTime = playableTime - currentPlaybackTime
                guard loadedTime > 0 else { return }
                bufferingProgress = Int(min(loadedTime * 100 / item.preferredForwardBufferDuration, 100))
            }
        } else {
            return
        }
        if bufferingProgress >= 100 {
            loadState = .playable
        }
    }

    private func updateBufferState(item: AVPlayerItem) {
        if item.isPlaybackBufferEmpty {
            loadState = .loading
        } else if item.isPlaybackLikelyToKeepUp || item.isPlaybackBufferFull {
            loadState = .playable
        }
    }

    private func playOrPause() {
        if playbackState == .playing {
            if loadState == .playable {
                player.play()
                player.rate = playbackRate
            }
        } else {
            player.pause()
        }
        delegate?.changeLoadState(player: self)
    }

    private func replaceCurrentItem(playerItem: AVPlayerItem?) {
        detachScreenshotOutput()
        let hadLooper = playerLooper != nil
        loopCountObservation?.invalidate()
        loopCountObservation = nil
        loopStatusObservation?.invalidate()
        loopStatusObservation = nil
        playerLooper?.disableLooping()
        playerLooper = nil

        alternateSubtitleTracks.removeAll()
        player.currentItem?.cancelPendingSeeks()
        guard let playerItem else {
            player.removeAllItems()
            return
        }

        // The looper restores this value when the current replica finishes.
        player.actionAtItemEnd = .pause
        if options.isLoopPlay {
            playerLooper = AVPlayerLooper(player: player, templateItem: playerItem)
            loopCountObservation = playerLooper?.observe(\.loopCount) { [weak self] playerLooper, _ in
                let loopCount = playerLooper.loopCount
                runOnMainThread { [weak self] in
                    guard let self, self.playerLooper === playerLooper else { return }
                    self.delegate?.playBack(player: self, loopCount: loopCount)
                }
            }
            loopStatusObservation = playerLooper?.observe(\.status) { [weak self] playerLooper, _ in
                guard playerLooper.status == .failed else { return }
                let loopError = playerLooper.error
                runOnMainThread { [weak self] in
                    guard let self, self.playerLooper === playerLooper else { return }
                    self.error = loopError ?? Self.fallbackPlaybackError
                }
            }
        } else {
            if hadLooper {
                player.removeAllItems()
            }
            player.replaceCurrentItem(with: playerItem)
        }
    }

    /// Drops every per-item observation synchronously, so nothing from the
    /// old item can reach the delegate after shutdown()/deinit.
    private func removeItemObservers() {
        NotificationCenter.default.removeObserver(self, name: .AVPlayerItemDidPlayToEndTime, object: nil)
        NotificationCenter.default.removeObserver(self, name: .AVPlayerItemFailedToPlayToEndTime, object: nil)
        statusObservation?.invalidate()
        statusObservation = nil
        loadedTimeRangesObservation?.invalidate()
        loadedTimeRangesObservation = nil
        bufferEmptyObservation?.invalidate()
        bufferEmptyObservation = nil
        likelyToKeepUpObservation?.invalidate()
        likelyToKeepUpObservation = nil
        bufferFullObservation?.invalidate()
        bufferFullObservation = nil
    }

    private func observer(playerItem: AVPlayerItem?) {
        if let screenshotOutput, screenshotOutput.item !== playerItem {
            detachScreenshotOutput()
        }
        removeItemObservers()
        mediaPlayerTracks.removeAll()
        alternateAudioTracks.removeAll()
        alternateSubtitleTracks.removeAll()
        loadVolumeBoostTracks(for: playerItem)
        guard let playerItem else { return }
        NotificationCenter.default.addObserver(self, selector: #selector(moviePlayDidEnd), name: .AVPlayerItemDidPlayToEndTime, object: playerItem)
        NotificationCenter.default.addObserver(self, selector: #selector(playerItemFailedToPlayToEndTime), name: .AVPlayerItemFailedToPlayToEndTime, object: playerItem)
        statusObservation = playerItem.observe(\.status, options: [.initial, .new]) { [weak self] item, _ in
            runOnMainThread { [weak self] in
                guard let self, self.player.currentItem === item else { return }
                self.updateStatus(item: item)
            }
        }
        loadedTimeRangesObservation = playerItem.observe(\.loadedTimeRanges) { [weak self] item, _ in
            runOnMainThread { [weak self] in
                guard let self, self.player.currentItem === item else { return }
                // 计算缓冲进度
                self.updatePlayableDuration(item: item)
            }
        }

        let changeHandler: @Sendable (AVPlayerItem, NSKeyValueObservedChange<Bool>) -> Void = { [weak self] item, _ in
            runOnMainThread { [weak self] in
                guard let self, self.player.currentItem === item else { return }
                self.updateBufferState(item: item)
            }
        }
        bufferEmptyObservation = playerItem.observe(\.isPlaybackBufferEmpty, changeHandler: changeHandler)
        likelyToKeepUpObservation = playerItem.observe(\.isPlaybackLikelyToKeepUp, options: [.initial, .new], changeHandler: changeHandler)
        bufferFullObservation = playerItem.observe(\.isPlaybackBufferFull, options: [.initial, .new], changeHandler: changeHandler)
    }
}

extension KSAVPlayer: @preconcurrency MediaPlayerProtocol, @preconcurrency MediaPlayback {
    public var subtitleDataSouce: SubtitleDataSouce? { nil }
    public var isPlaying: Bool { player.rate > 0 ? true : playbackState == .playing }
    public var view: UIView? { playerView }
    public var currentPlaybackTime: TimeInterval {
        get {
            if shouldSeekTo > 0 {
                return TimeInterval(shouldSeekTo)
            } else {
                // 防止卡主
                return isReadyToPlay ? player.currentTime().seconds : 0
            }
        }
        set {
            seek(time: newValue) { _ in
            }
        }
    }

    public var numberOfBytesTransferred: Int64 {
        guard let playerItem = player.currentItem, let accesslog = playerItem.accessLog(), let event = accesslog.events.first else {
            return 0
        }
        return event.numberOfBytesTransferred
    }

    @MainActor
    public func thumbnailImageAtCurrentTime() async -> CGImage? {
        guard let item = player.currentItem, isReadyToPlay, !Task.isCancelled else {
            return nil
        }

        let output: AVPlayerItemVideoOutput
        if let screenshotOutput, screenshotOutput.item === item {
            output = screenshotOutput.output
        } else {
            detachScreenshotOutput()
            output = AVPlayerItemVideoOutput(pixelBufferAttributes: [
                kCVPixelBufferPixelFormatTypeKey as String: kCVPixelFormatType_32BGRA,
            ])
            item.add(output)
            screenshotOutput = (item, output)
        }

        // The first request can arrive before the newly attached output has a
        // frame. Give playback a few frame intervals to supply one for live HLS.
        for attempt in 0...15 {
            guard !Task.isCancelled, player.currentItem === item else { return nil }
            if let buffer = output.copyPixelBuffer(forItemTime: item.currentTime(), itemTimeForDisplay: nil),
               let image = await buffer.cgImageOffMainActor() {
                return player.currentItem === item ? image : nil
            }
            guard !Task.isCancelled, player.currentItem === item else { return nil }
            if player.rate == 0 || attempt == 15 { break }
            do {
                try await Task.sleep(for: .milliseconds(20))
            } catch {
                return nil
            }
        }

        let time = item.currentTime()
        guard time.isNumeric else { return nil }
        let generator = item.asset.createImageGenerator()
        generator.appliesPreferredTrackTransform = true
        let result = try? await generator.image(at: time)
        guard !Task.isCancelled, player.currentItem === item else { return nil }
        return result?.image
    }

    private func detachScreenshotOutput() {
        if let screenshotOutput {
            screenshotOutput.item.remove(screenshotOutput.output)
            self.screenshotOutput = nil
        }
    }

    public func seek(time: TimeInterval, completion: @escaping ((Bool) -> Void)) {
        seek(time: time, performSeek: { time, completion in
            let tolerance: CMTime = options.isAccurateSeek ? .zero : .positiveInfinity
            // A NaN or absurd time makes an invalid CMTime here and AVPlayer
            // then never calls the completion handler.
            let target = CMTime(seconds: time, preferredTimescale: 600)
            guard target.isValid, target.isNumeric else {
                completion(false)
                return
            }
            player.seek(to: target, toleranceBefore: tolerance, toleranceAfter: tolerance,
                        completionHandler: completion)
        }, completion: completion)
    }

    func seek(time: TimeInterval, performSeek: (TimeInterval, @escaping @Sendable (Bool) -> Void) -> Void,
              completion: @escaping (Bool) -> Void) {
        guard time.isFinite else {
            KSLog("ignoring invalid seek time \(time)")
            completion(false)
            return
        }
        // Reject seeks started reentrantly while a source mutation is tearing
        // down or swapping state, or after teardown (`playbackState == .stopped`).
        guard !sourceCommandGate.isMutatingOnCurrentThread, !deliveringReplacedSeekCancellation,
              playbackState != .stopped else {
            completion(false)
            return
        }
        let time = max(time, 0)
        shouldSeekTo = time
        // Restoring `.finished` would re-fire finish(); a sought-back
        // ended item is paused until play() is called. Never save `.seeking`
        // as a resume target.
        let resumeState: MediaPlaybackState = (playbackState == .finished || playbackState == .seeking) ? .paused : playbackState
        let (epoch, superseded) = seekState.withLock { state -> (UInt64, ((Bool) -> Void)?) in
            let previous = state.pendingCompletion
            state.resumeState = state.resumeState ?? resumeState
            state.epoch &+= 1
            state.pendingCompletion = completion
            return (state.epoch, previous)
        }
        // Settle any superseded seek immediately outside the lock so callers
        // never wait on a held or dropped backend callback.
        superseded?(false)
        guard seekState.withLock({ $0.epoch == epoch }) else {
            return
        }
        playbackState = .seeking
        runOnMainThread { [weak self] in
            self?.bufferingProgress = 0
        }
        // State and buffering delegates can submit a newer seek synchronously.
        // Any superseding seek or invalidation already took and settled our completion.
        guard seekState.withLock({ $0.epoch == epoch }) else {
            return
        }
        performSeek(time) { [weak self] finished in
            runOnMainThread { [weak self] in
                guard let self else {
                    // `deinit` already settled any unsettled seek completion.
                    return
                }
                // Only the latest, still-unsettled epoch may settle the state
                // and invoke the completion. Late callbacks for superseded or
                // invalidated epochs are ignored.
                let settled = self.seekState.withLock { state -> (MediaPlaybackState, (Bool) -> Void)? in
                    guard state.epoch == epoch,
                          let resumeState = state.resumeState,
                          let pendingCompletion = state.pendingCompletion
                    else { return nil }
                    state.resumeState = nil
                    state.pendingCompletion = nil
                    return (resumeState, pendingCompletion)
                }
                guard let (resumeState, pendingCompletion) = settled else {
                    return
                }
                self.shouldSeekTo = 0
                self.playbackState = resumeState
                pendingCompletion(finished)
            }
        }
    }

    public func prepareToPlay() {
        KSLog("prepareToPlay \(self)")
        // Reserve at call time, before the gate, so a reentrant prepare
        // deferred during a replacement stays older than a worker shutdown.
        let submission = replacementSequencer.submitPrepare()
        let apply: @MainActor () -> Void = { [weak self] in
            guard let self, self.replacementSequencer.beginPrepare(submission) else { return }
            self.prepareOnMainThread()
        }
        if sourceCommandGate.deferIfMutating(apply) { return }
        runOnMainThread(block: apply)
    }

    @MainActor
    private func prepareOnMainThread() {
        var cancelledSeek: ((Bool) -> Void)?
        sourceCommandGate.performMutation {
            self.options.prepareTime = CACurrentMediaTime()
            // A retry after a mid-stream error must forget the failed item's
            // ready/loading state and any pending seek before the replacement
            // item starts loading; otherwise the layer would report the new
            // attempt as `.bufferFinished` and never fire `readyToPlay` again.
            // The stale playback intent is reset first: a `.playing` left over
            // from the failed item made the replacement start on its own even
            // when the retry only issued a paused seek.
            cancelledSeek = self.takeInvalidatedSeekCompletion()
            self.shouldSeekTo = 0
            self.playbackState = .idle
            self.isReadyToPlay = false
            self.loadState = .idle
            self.bufferingProgress = 0
            let playerItem = AVPlayerItem(asset: self.urlAsset)
            if let peakBitRate = self.options.preferredPeakBitRate {
                playerItem.preferredPeakBitRate = peakBitRate
            }
            playerItem.preferredForwardBufferDuration = self.options.preferredForwardBufferDuration
            // AVPlayer uses a shared A/V timebase. Wait for the item to have
            // sufficient media data before advancing it in forced sync mode.
            self.player.automaticallyWaitsToMinimizeStalling = self.options.forceAVSync
            self.options.openTime = CACurrentMediaTime()
            self.replaceCurrentItem(playerItem: playerItem)
            self.player.volume = self.playbackVolume
        }
        cancelledSeek?(false)
    }

    /// setLoopPlay updates the loop preference live. Enabling relies on the
    /// did-play-to-end fallback when no AVPlayerLooper exists yet; disabling
    /// must tear an existing looper down or it would keep repeating.
    public func setLoopPlay(_ enabled: Bool) {
        options.isLoopPlay = enabled
        guard !enabled else { return }
        loopCountObservation?.invalidate()
        loopCountObservation = nil
        loopStatusObservation?.invalidate()
        loopStatusObservation = nil
        playerLooper?.disableLooping()
        playerLooper = nil
        player.actionAtItemEnd = .pause
    }

    private func loadVolumeBoostTracks(for item: AVPlayerItem?) {
        volumeBoostLoad?.cancel()
        volumeBoostLoad = nil
        supportsSoftwareGain = false
        let ext = urlAsset.url.pathExtension.lowercased()
        guard let item, let gain = volumeBoostGain, ext != "m3u8", ext != "m3u",
              options.formatName != "hls" else { return }
        volumeBoostLoad = Task { [weak self] in
            if let asset = item.asset as? AVURLAsset,
               let variants = try? await asset.load(.variants), !variants.isEmpty {
                return
            }
            let tracks = try? await item.asset.loadTracks(withMediaType: .audio)
            guard !Task.isCancelled, let self, self.player.currentItem === item else { return }
            self.volumeBoostLoad = nil
            guard let tracks, !tracks.isEmpty else { return }
            var parameters: [AVMutableAudioMixInputParameters] = []
            for track in tracks {
                guard let tap = VolumeBoostTap(gain: gain) else { return }
                let parameter = AVMutableAudioMixInputParameters(track: track)
                parameter.audioTapProcessor = tap.audioTap
                parameters.append(parameter)
            }
            let mix = AVMutableAudioMix()
            mix.inputParameters = parameters
            item.audioMix = mix
            self.supportsSoftwareGain = true
            self.onSoftwareGainReady?()
        }
    }

    public func play() {
        KSLog("play \(self)")
        setPlaybackStateOrResume(.playing)
    }

    public func pause() {
        KSLog("pause \(self)")
        setPlaybackStateOrResume(.paused)
    }

    private func setPlaybackStateOrResume(_ playbackState: MediaPlaybackState) {
        let isSeeking = seekState.withLock { state in
            guard state.resumeState != nil else { return false }
            state.resumeState = playbackState
            return true
        }
        if !isSeeking { self.playbackState = playbackState }
    }

    /// Invalidates any pending seek and returns its completion handler so the
    /// caller can invoke it AFTER source mutation and state teardown complete.
    private func takeInvalidatedSeekCompletion() -> ((Bool) -> Void)? {
        shouldSeekTo = 0
        return seekState.withLock { state -> ((Bool) -> Void)? in
            state.epoch &+= 1
            state.resumeState = nil
            defer { state.pendingCompletion = nil }
            return state.pendingCompletion
        }
    }

    public func shutdown() {
        KSLog("shutdown \(self)")
        // Reserve at call time, before the gate. A reentrant shutdown deferred
        // during a replacement must lose to a worker replacement or prepare
        // submitted after it; its deferred application simply no-ops.
        let submission = replacementSequencer.submitShutdown()
        let apply: @MainActor () -> Void = { [weak self] in
            guard let self, self.replacementSequencer.shouldApplyShutdown(submission) else { return }
            var cancelledSeek: ((Bool) -> Void)?
            self.sourceCommandGate.performMutation {
                cancelledSeek = self.shutdownOnMainThread()
            }
            cancelledSeek?(false)
        }
        if sourceCommandGate.deferIfMutating(apply) { return }
        runOnMainThread(block: apply)
    }

    private func shutdownOnMainThread() -> ((Bool) -> Void)? {
        let cancelledSeek = takeInvalidatedSeekCompletion()
        shouldSeekTo = 0
        isReadyToPlay = false
        playbackState = .stopped
        loadState = .idle
        mediaPlayerTracks.removeAll()
        alternateAudioTracks.removeAll()
        loadVolumeBoostTracks(for: nil)
        urlAsset.cancelLoading()
        // Detach synchronously: the currentItem KVO hop that would otherwise
        // remove these runs later on the main queue.
        removeItemObservers()
        replaceCurrentItem(playerItem: nil)
        return cancelledSeek
    }

    public func replace(url: URL, options: KSOptions) {
        // Reserve the replacement id at submission time, before the gate, so a
        // reentrant request deferred during a replacement keeps its older id.
        // A worker that submits a newer source before the callback returns
        // then owns the newest id, and the older deferred request is a no-op.
        let submission = replacementSequencer.submitReplacement()
        let apply: @MainActor () -> Void = { [weak self] in
            guard let self, self.replacementSequencer.shouldApplyReplacement(submission) else { return }
            let cancelledSeek = self.replaceOnMainThread(url: url, options: options)
            if self.replacementSequencer.completeReplacement(submission) {
                // A prepare submitted behind this replacement waited for it;
                // run it now against the asset that is actually installed.
                self.prepareOnMainThread()
            }
            if let cancelledSeek {
                // A queued prepare may already have put the replacement in
                // .idle. A seek from the old completion still belongs to the
                // replaced item.
                let wasDeliveringCancellation = self.deliveringReplacedSeekCancellation
                self.deliveringReplacedSeekCancellation = true
                defer { self.deliveringReplacedSeekCancellation = wasDeliveringCancellation }
                cancelledSeek(false)
            }
        }
        if sourceCommandGate.deferIfMutating(apply) {
            return
        }
        runOnMainThread(block: apply)
    }

    @MainActor
    private func replaceOnMainThread(url: URL, options: KSOptions) -> ((Bool) -> Void)? {
        var cancelledSeek: ((Bool) -> Void)?
        sourceCommandGate.performMutation {
            KSLog("replaceUrl \(self)")
            cancelledSeek = self.shutdownOnMainThread()
            self.urlAsset = AVURLAsset(url: url, options: options.avOptions)
            self.options = options
        }
        return cancelledSeek
    }

    public var contentMode: UIViewContentMode {
        get {
            playerView.contentMode
        }
        set {
            playerView.contentMode = newValue
        }
    }

    public func enterBackground() {
        playerView.playerLayer.player = nil
    }

    public func enterForeground() {
        playerView.playerLayer.player = playerView.player
    }

    public var seekable: Bool {
        !(player.currentItem?.seekableTimeRanges.isEmpty ?? true)
    }

    public var isMuted: Bool {
        get {
            player.isMuted
        }
        set {
            player.isMuted = newValue
        }
    }

    public func activeVideoTrack() -> (any MediaPlayerTrack)? {
        if mediaPlayerTracks.isEmpty {
            let tracks = tracks(mediaType: .video)
            return tracks.first(where: { $0.isEnabled }) ?? tracks.first
        }
        let video = mediaPlayerTracks.lazy.filter { $0.mediaType == .video }
        return video.first(where: { $0.isEnabled }) ?? video.first
    }

    public func tracks(mediaType: AVFoundation.AVMediaType) -> [MediaPlayerTrack] {
        if mediaType == .audio, !alternateAudioTracks.isEmpty {
            return alternateAudioTracks
        }
        if mediaType == .subtitle, let item = player.currentItem, alternateSubtitleTracks.first?.item === item {
            return alternateSubtitleTracks
        }
        if !mediaPlayerTracks.isEmpty {
            return mediaPlayerTracks.filter { $0.mediaType == mediaType }
        }
        return player.currentItem?.tracks.filter { $0.assetTrack?.mediaType == mediaType }.map { AVMediaPlayerTrack(track: $0) } ?? []
    }

    public func select(track: some MediaPlayerTrack) {
        guard let item = player.currentItem else { return }
        if let rendition = track as? AVMediaSelectionTrack {
            guard rendition.item === item else { return }
            rendition.isEnabled = true
        } else if let track = track as? AVMediaPlayerTrack, track.isPlayable,
                  item.tracks.contains(where: { $0 === track.itemTrack }) {
            for itemTrack in item.tracks where itemTrack.assetTrack?.mediaType == track.mediaType {
                itemTrack.isEnabled = (itemTrack === track.itemTrack)
            }
        }
    }
}

func fallbackAudioTrackIndex(_ tracks: [(playable: Bool, selected: Bool, isDefault: Bool)]) -> Int? {
    guard !tracks.contains(where: { $0.playable && $0.selected }) else { return nil }
    return tracks.firstIndex { $0.playable && $0.isDefault } ?? tracks.firstIndex { $0.playable }
}

private final class AVMediaSelectionTrack: MediaPlayerTrack {
    private(set) weak var item: AVPlayerItem?
    private let option: AVMediaSelectionOption
    private let group: AVMediaSelectionGroup
    let trackID: Int32
    let name: String
    let languageCode: String?
    @MainActor
    var formatDescription: CMFormatDescription? {
        guard mediaType == .audio, isEnabled, let item else { return nil }
        // AVFoundation presents the current HLS rendition through the enabled
        // item track. Read it on demand because switching can replace the track.
        for track in item.tracks where track.isEnabled {
            if let assetTrack = track.assetTrack, assetTrack.mediaType == .audio,
               let format = assetTrack.formatDescriptions.first {
                return (format as! CMFormatDescription)
            }
        }
        return nil
    }
    let mediaType: AVFoundation.AVMediaType
    var nominalFrameRate: Float = 0
    let naturalSize = CGSize.zero
    let bitRate: Int64 = 0
    let bitDepth: Int32 = 0
    let isImageSubtitle = false
    let rotation: Int16 = 0
    let dovi: DOVIDecoderConfigurationRecord? = nil
    let fieldOrder: FFmpegFieldOrder = .unknown
    var description: String { name }

    @MainActor
    var isEnabled: Bool {
        get { item?.currentMediaSelection.selectedMediaOption(in: group) == option }
        set {
            if newValue {
                item?.select(option, in: group)
            } else if isEnabled, group.allowsEmptySelection {
                item?.select(nil, in: group)
            }
        }
    }

    @MainActor
    static func audioRenditions(item: AVPlayerItem, group: AVMediaSelectionGroup) -> [AVMediaSelectionTrack]? {
        let options = group.options.filter(\.isPlayable)
        guard options.count > 1 else { return nil }
        let tracks = options.enumerated().map { index, option in
            AVMediaSelectionTrack(item: item, group: group, option: option, mediaType: .audio, trackID: Int32.max - Int32(clamping: index))
        }
        if !tracks.contains(where: { $0.isEnabled }) {
            let preferred = tracks.first { $0.option == group.defaultOption } ?? tracks[0]
            preferred.isEnabled = true
        }
        return tracks
    }

    init(item: AVPlayerItem, group: AVMediaSelectionGroup, option: AVMediaSelectionOption, mediaType: AVFoundation.AVMediaType, trackID: Int32) {
        self.item = item
        self.group = group
        self.option = option
        self.mediaType = mediaType
        self.trackID = trackID
        name = option.displayName
        languageCode = option.extendedLanguageTag ?? option.locale?.language.languageCode?.identifier
    }
}

extension AVFoundation.AVMediaType {
    var mediaCharacteristic: AVMediaCharacteristic {
        switch self {
        case .video:
            return .visual
        case .audio:
            return .audible
        case .subtitle:
            return .legible
        default:
            return .easyToRead
        }
    }
}

extension AVAssetTrack {
    func toMediaPlayerTrack() {}
}

class AVMediaPlayerTrack: MediaPlayerTrack {
    let formatDescription: CMFormatDescription?
    let description: String
    private let track: AVPlayerItemTrack
    var itemTrack: AVPlayerItemTrack { track }
    var isEnabledInAsset: Bool { track.assetTrack?.isEnabled ?? false }
    private let preferredTransform: CGAffineTransform
    var nominalFrameRate: Float
    let trackID: Int32
    let rotation: Int16
    let bitDepth: Int32
    let bitRate: Int64
    let estimatedDataRate: Float
    let name: String
    let languageCode: String?
    let mediaType: AVFoundation.AVMediaType
    let isImageSubtitle = false
    var dovi: DOVIDecoderConfigurationRecord?
    let fieldOrder: FFmpegFieldOrder = .unknown
    var isPlayable: Bool

    /// naturalSize is the display size: applying the track's preferred
    /// transform swaps width and height for the 90°/270° rotations of
    /// portrait phone streams, so Auto mode never center-crops them.
    var naturalSize: CGSize {
        let base: CGSize
        if let formatDescription, formatDescription.naturalSize.width > 0, formatDescription.naturalSize.height > 0 {
            base = formatDescription.naturalSize
        } else {
            base = track.assetTrack?.naturalSize ?? .zero
        }
        guard base.width > 0, base.height > 0 else { return base }
        let transformed = base.applying(preferredTransform)
        return CGSize(width: abs(transformed.width), height: abs(transformed.height))
    }

    @MainActor
    var isEnabled: Bool {
        get {
            track.isEnabled
        }
        set {
            track.isEnabled = newValue
        }
    }

    init(track: AVPlayerItemTrack) {
        self.track = track
        trackID = track.assetTrack?.trackID ?? 0
        mediaType = track.assetTrack?.mediaType ?? .video
        languageCode = track.assetTrack?.languageCode
        name = languageCode ?? ""
        // 0 means "the container did not declare a rate": Go then keeps the
        // ffprobe rate instead of a fabricated 24 fps.
        nominalFrameRate = track.assetTrack?.nominalFrameRate ?? 0
        // `estimatedDataRate` is a Float that AVFoundation reports as infinity
        // for an unbounded rendition, so it goes through the same clamp as
        // every other engine-reported number.
        estimatedDataRate = track.assetTrack?.estimatedDataRate ?? 0
        bitRate = clampToInt64(Double(estimatedDataRate))
        let transform = track.assetTrack?.preferredTransform ?? .identity
        preferredTransform = transform
        // AVFoundation can report a non-finite transform for a broken asset.
        let degrees = atan2(Double(transform.b), Double(transform.a)) * 180 / Double.pi
        if degrees.isFinite {
            let normalised = (Int(degrees.rounded()) % 360 + 360) % 360
            rotation = Int16(clamping: normalised)
        } else {
            rotation = 0
        }
        #if os(xrOS)
        isPlayable = false
        #else
        isPlayable = track.assetTrack?.isPlayable ?? false
        #endif
        // swiftlint:disable force_cast
        if let first = track.assetTrack?.formatDescriptions.first {
            formatDescription = (first as! CMFormatDescription)
        } else {
            formatDescription = nil
        }
        bitDepth = formatDescription?.bitDepth ?? 0
        // swiftlint:enable force_cast
        description = (formatDescription?.mediaSubType ?? .boxed).rawValue.string
        #if os(xrOS)
        Task {
            isPlayable = await (try? track.assetTrack?.load(.isPlayable)) ?? false
        }
        #endif
    }

    func load() {}
}

public extension AVAsset {
    func createImageGenerator() -> AVAssetImageGenerator {
        let imageGenerator = AVAssetImageGenerator(asset: self)
        imageGenerator.requestedTimeToleranceBefore = .zero
        imageGenerator.requestedTimeToleranceAfter = .zero
        return imageGenerator
    }

    func thumbnailImage(currentTime: CMTime, handler: @escaping (CGImage?) -> Void) {
        let imageGenerator = createImageGenerator()
        imageGenerator.requestedTimeToleranceBefore = .zero
        imageGenerator.requestedTimeToleranceAfter = .zero
        imageGenerator.generateCGImagesAsynchronously(forTimes: [NSValue(time: currentTime)]) { _, cgImage, _, _, _ in
            if let cgImage {
                handler(cgImage)
            } else {
                handler(nil)
            }
        }
    }
}
