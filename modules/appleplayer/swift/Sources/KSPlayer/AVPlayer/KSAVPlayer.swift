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
        player.automaticallyWaitsToMinimizeStalling = true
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
            player.currentItem?.preferredForwardBufferDuration = options.avPlayerForwardBufferDuration
            cancellable = options.$avPlayerForwardBufferDuration.sink { [weak self] newValue in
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
    private var reasonForWaitingObservation: NSKeyValueObservation?
    private var loopCountObservation: NSKeyValueObservation?
    private var loopStatusObservation: NSKeyValueObservation?
    private var handoffSeekableObservation: NSKeyValueObservation?
    private var handoffSeekableFallbackTask: Task<Void, Never>?
    private var readyItemLoadTask: Task<Void, Never>?
    private var readyItemLoadGeneration: UInt64 = 0
    private struct PendingLooperHandoff {
        let token: UInt64
        weak var item: AVPlayerItem?
        var targetTime: TimeInterval
        var resumePlayback: Bool
        var seekInFlight: Bool = false
        /// Monotonic deadline anchored when the non-seekable fallback timer
        /// first arms so repeated deferred seeks never postpone fallback.
        var fallbackDeadline: ContinuousClock.Instant?
    }

    private var looperHandoffToken: UInt64 = 0
    private var pendingLooperHandoff: PendingLooperHandoff?
    /// Stored under a lock so nonisolated `deinit` can deterministically settle
    /// any pending handoff user seek completion with `false`.
    private nonisolated let pendingHandoffSeekCompletion = OSAllocatedUnfairLock<((Bool) -> Void)?>(initialState: nil)
    private var isSwitchingFromLooper = false
    /// Test hook to keep `AVPlayerLooper` attached through initial readiness so
    /// tests can exercise a mid-clip looper -> single-item subtitle handoff.
    var suppressAutoLooperDisableForTesting = false
    var isLooperHandoffPendingForTesting: Bool { pendingLooperHandoff != nil }
    var hasPendingHandoffSeekCompletionForTesting: Bool { pendingHandoffSeekCompletion.withLock { $0 != nil } }
    var makeReplacementItemForTesting: (() -> AVPlayerItem)?
    /// Bounded wait for a ready handoff item to publish `seekableTimeRanges`
    /// before releasing the handoff on non-seekable media.
    var handoffSeekableTimeoutForTesting: Duration = .milliseconds(500)
    /// Test hook to intercept main-actor execution of `timeControlStatus` /
    /// `reasonForWaitingToPlay` KVO handlers.
    private nonisolated let timeControlDispatchHook = OSAllocatedUnfairLock<((@escaping @MainActor () -> Void) -> Void)?>(initialState: nil)
    private nonisolated let itemObserverDispatchHook = OSAllocatedUnfairLock<((@escaping @MainActor () -> Void) -> Void)?>(initialState: nil)
    private var mediaPlayerTracks = [AVMediaPlayerTrack]()
    private var alternateAudioTracks = [AVMediaSelectionTrack]()
    private var alternateSubtitleTracks = [AVMediaSelectionTrack]()
    private weak var configuredItem: AVPlayerItem?
    private struct SubtitleOptionIdentity {
        let trackID: Int32
        let index: Int
        let name: String
        let languageCode: String?
        let option: AVMediaSelectionOption
    }

    private enum SubtitleSelectionIntent {
        case automatic
        case off
        case option(SubtitleOptionIdentity)
        case trackID(Int32)
        case itemTrack(Int32)
    }

    /// Persists the user's subtitle choice (specific track or explicit Off)
    /// across the lifetime of the loaded URL, including before subtitle track
    /// configuration finishes.
    private var subtitleSelectionIntent: SubtitleSelectionIntent = .automatic
    /// Last published legible subtitle identities keyed by allocated track ID
    /// for the current source, so selections issued during item configuration
    /// resolve to the intended track immediately when configuration completes.
    private var lastSubtitleOptionIdentities: [Int32: SubtitleOptionIdentity] = [:]
    private var manualLoopCount = 0
    /// Records an AVFoundation pause caused by buffer underrun while
    /// `automaticallyWaitsToMinimizeStalling` is false so refilling the buffer
    /// resumes playback instead of dropping into a user-paused state.
    private var pausedByBufferUnderrun = false
    /// Tracks an active buffering-related `.waitingToPlayAtSpecifiedRate`
    /// stall so `loadState` stays `.loading` until AVFoundation reports
    /// `.playing` or `.paused`.
    private var waitingForBuffer = false
    /// Latches a buffer-empty or stall signal synchronously on the AVFoundation
    /// callback thread so a quick empty->refill glitch before the main-thread hop
    /// is never mistaken for an explicit user pause.
    private nonisolated let observedUnderrun = OSAllocatedUnfairLock(initialState: false)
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
    public var onTracksReady: (() -> Void)?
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
            if #available(macOS 13.0, iOS 16.0, tvOS 16.0, *) {
                player.defaultRate = playbackRate
            }
            if playbackState == .playing, !isSwitchingFromLooper, pendingLooperHandoff == nil {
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
                delegate?.changeLoadState(player: self)
                if loadState == .loading || loadState == .idle {
                    bufferingProgress = 0
                }
            }
        }
    }

    public private(set) var playbackState = MediaPlaybackState.idle {
        didSet {
            if playbackState != oldValue {
                applyPlaybackStateToPlayer()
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
                guard let self else { return }
                let work: @MainActor () -> Void = { [weak self] in
                    guard let self, self.player.currentItem === item else { return }
                    self.observer(playerItem: item)
                }
                if let hook = self.itemObserverDispatchHook.withLock({ $0 }) {
                    hook(work)
                } else {
                    work()
                }
            }
        }
        // The system PiP window (and Control Center) drive AVQueuePlayer
        // directly. Mirror that back into playbackState so KSPlayerLayer's
        // state, and the snapshot Go reads, follow a pause/play from PiP.
        let dispatchTimeControlChange: @Sendable (KSAVPlayer) -> Void = { player in
            runOnMainThread { [weak player] in
                guard let player else { return }
                let work: @MainActor () -> Void = { [weak player] in
                    // Read the current status after the hop; a queued observation
                    // may predate a pause or replacement of the item.
                    player?.handleTimeControlStatusChange()
                }
                if let hook = player.timeControlDispatchHook.withLock({ $0 }) {
                    hook(work)
                } else {
                    work()
                }
            }
        }
        timeControlObservation = player.observe(\.timeControlStatus) { [weak self] _, _ in
            guard let self else { return }
            dispatchTimeControlChange(self)
        }
        reasonForWaitingObservation = player.observe(\.reasonForWaitingToPlay) { [weak self] _, _ in
            guard let self else { return }
            dispatchTimeControlChange(self)
        }
    }

    func setTimeControlDispatchForTesting(_ hook: ((@escaping @MainActor () -> Void) -> Void)?) {
        timeControlDispatchHook.withLock { $0 = hook }
    }

    func setItemObserverDispatchForTesting(_ hook: ((@escaping @MainActor () -> Void) -> Void)?) {
        itemObserverDispatchHook.withLock { $0 = hook }
    }

    deinit {
        // deinit is nonisolated: invalidate directly instead of calling the
        // main-actor helper. NSKeyValueObservation.invalidate is thread-safe.
        volumeBoostLoad?.cancel()
        readyItemLoadTask?.cancel()
        itemObservation?.invalidate()
        timeControlObservation?.invalidate()
        reasonForWaitingObservation?.invalidate()
        statusObservation?.invalidate()
        loadedTimeRangesObservation?.invalidate()
        bufferEmptyObservation?.invalidate()
        likelyToKeepUpObservation?.invalidate()
        bufferFullObservation?.invalidate()
        loopCountObservation?.invalidate()
        loopStatusObservation?.invalidate()
        handoffSeekableObservation?.invalidate()
        handoffSeekableFallbackTask?.cancel()
        playerLooper?.disableLooping()
        cancellable?.cancel()
        if let screenshotOutput {
            runOnMainThread {
                screenshotOutput.item.remove(screenshotOutput.output)
            }
        }
        NotificationCenter.default.removeObserver(self)
        let pendingHandoffCompletion = pendingHandoffSeekCompletion.withLock { slot -> ((Bool) -> Void)? in
            defer { slot = nil }
            return slot
        }
        let pendingSeekCompletion = seekState.withLock { state -> ((Bool) -> Void)? in
            state.epoch &+= 1
            state.resumeState = nil
            defer { state.pendingCompletion = nil }
            return state.pendingCompletion
        }
        if pendingHandoffCompletion != nil || pendingSeekCompletion != nil {
            runOnMainThread {
                pendingHandoffCompletion?(false)
                pendingSeekCompletion?(false)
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
                // Live enable or subtitle-bearing item: no AVPlayerLooper is
                // active, so seek back to the start on the same configured
                // AVPlayerItem and keep playing. Report a completed loop only
                // after the rewind seek actually finishes successfully.
                guard self.playerLooper == nil else { return }
                let loopingItem = self.player.currentItem
                self.seek(time: 0, accurate: true) { [weak self, weak loopingItem] finished in
                    guard let self, finished, self.options.isLoopPlay,
                          self.playerLooper == nil,
                          let loopingItem, self.player.currentItem === loopingItem
                    else { return }
                    self.manualLoopCount += 1
                    self.delegate?.playBack(player: self, loopCount: self.manualLoopCount)
                }
                self.play()
                return
            }
            pausedByBufferUnderrun = false
            waitingForBuffer = false
            observedUnderrun.withLock { $0 = false }
            self.playbackState = .finished
        }
    }

    @objc private nonisolated func playerItemPlaybackStalled(notification: Notification) {
        let item = notification.object as AnyObject?
        observedUnderrun.withLock { $0 = true }
        runOnMainThread { [weak self] in
            guard let self else { return }
            if let item, item !== self.player.currentItem {
                return
            }
            self.handlePlaybackStalled()
        }
    }

    func handlePlaybackStalled(
        isPlaybackBufferEmpty: Bool? = nil,
        isPlaybackLikelyToKeepUp: Bool? = nil,
        isPlaybackBufferFull: Bool? = nil
    ) {
        guard isReadyToPlay, playbackState == .playing, seekState.withLock({ $0.resumeState == nil }) else { return }
        guard !player.automaticallyWaitsToMinimizeStalling else { return }
        pausedByBufferUnderrun = true
        let item = player.currentItem
        let empty = isPlaybackBufferEmpty ?? item?.isPlaybackBufferEmpty ?? true
        let likely = isPlaybackLikelyToKeepUp ?? item?.isPlaybackLikelyToKeepUp ?? false
        let full = isPlaybackBufferFull ?? item?.isPlaybackBufferFull ?? false
        if !empty, likely || full {
            if loadState != .playable {
                loadState = .playable
            }
            resumeFromBufferUnderrunIfNeeded()
        } else if loadState != .loading {
            loadState = .loading
        }
    }

    private static func isBufferingWaitReason(_ reason: AVPlayer.WaitingReason?) -> Bool {
        guard let reason else { return true }
        return reason == .toMinimizeStalls
            || reason == .evaluatingBufferingRate
            || reason == .noItemToPlay
    }

    private var isWaitingForAVPlayerToResume: Bool {
        guard playbackState == .playing, player.automaticallyWaitsToMinimizeStalling else { return false }
        if waitingForBuffer {
            return true
        }
        return player.timeControlStatus == .waitingToPlayAtSpecifiedRate
            && Self.isBufferingWaitReason(player.reasonForWaitingToPlay)
    }

    func handleTimeControlStatusChange() {
        guard isReadyToPlay, !isSwitchingFromLooper, pendingLooperHandoff == nil,
              seekState.withLock({ $0.resumeState == nil })
        else { return }
        let item = player.currentItem
        applyTimeControlStatus(
            player.timeControlStatus,
            rate: player.rate,
            reasonForWaitingToPlay: player.reasonForWaitingToPlay,
            automaticallyWaitsToMinimizeStalling: player.automaticallyWaitsToMinimizeStalling,
            isPlaybackBufferEmpty: item?.isPlaybackBufferEmpty ?? false,
            isPlaybackLikelyToKeepUp: item?.isPlaybackLikelyToKeepUp ?? false,
            isPlaybackBufferFull: item?.isPlaybackBufferFull ?? false
        )
    }

    func applyTimeControlStatus(
        _ status: AVPlayer.TimeControlStatus,
        rate: Float,
        reasonForWaitingToPlay: AVPlayer.WaitingReason? = nil,
        automaticallyWaitsToMinimizeStalling: Bool,
        isPlaybackBufferEmpty: Bool,
        isPlaybackLikelyToKeepUp: Bool,
        isPlaybackBufferFull: Bool
    ) {
        guard isReadyToPlay, seekState.withLock({ $0.resumeState == nil }) else { return }
        switch status {
        case .playing:
            // `pause()` sets `rate == 0` before AVFoundation flips
            // `timeControlStatus`; ignore that transient mismatch so an
            // explicit pause is never undone by a lagging `.playing` status.
            guard rate > 0 else { return }
            waitingForBuffer = false
            pausedByBufferUnderrun = false
            observedUnderrun.withLock { $0 = false }
            if loadState != .playable {
                loadState = .playable
            }
            if playbackState != .playing {
                playbackState = .playing
            }
        case .paused:
            waitingForBuffer = false
            guard playbackState == .playing else { return }
            // `play()` sets `rate > 0` before AVFoundation flips
            // `timeControlStatus`; ignore that transient mismatch.
            guard rate == 0 else { return }
            let sawEmpty = observedUnderrun.withLock { $0 }
            if !automaticallyWaitsToMinimizeStalling,
               isPlaybackBufferEmpty || loadState != .playable || pausedByBufferUnderrun || sawEmpty
            {
                // With `automaticallyWaitsToMinimizeStalling == false`,
                // AVFoundation moves `timeControlStatus` to `.paused` when the
                // buffer empties. Keep `.playing` intent and report buffering
                // so refilling the buffer resumes playback automatically.
                pausedByBufferUnderrun = true
                observedUnderrun.withLock { $0 = false }
                if isPlaybackBufferEmpty || (!isPlaybackLikelyToKeepUp && !isPlaybackBufferFull) {
                    if loadState != .loading {
                        loadState = .loading
                    }
                } else {
                    if loadState != .playable {
                        loadState = .playable
                    }
                    resumeFromBufferUnderrunIfNeeded()
                }
                return
            }
            playbackState = .paused
            if !isPlaybackBufferEmpty, isPlaybackLikelyToKeepUp || isPlaybackBufferFull, loadState != .playable {
                loadState = .playable
            }
        case .waitingToPlayAtSpecifiedRate:
            // A stall, not a user pause: keep playing intent and report buffering.
            if playbackState == .paused, rate > 0 {
                playbackState = .playing
            }
            if playbackState == .playing,
               Self.isBufferingWaitReason(reasonForWaitingToPlay) || isPlaybackBufferEmpty
            {
                if automaticallyWaitsToMinimizeStalling {
                    waitingForBuffer = true
                }
                if loadState != .loading {
                    loadState = .loading
                }
            } else if playbackState == .playing, automaticallyWaitsToMinimizeStalling {
                waitingForBuffer = false
            }
        @unknown default:
            break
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
            readyItemLoadTask?.cancel()
            readyItemLoadGeneration &+= 1
            let generation = readyItemLoadGeneration
            readyItemLoadTask = Task { [weak self] in
                async let audibleGroup = try? await item.asset.loadMediaSelectionGroup(for: .audible)
                async let legibleGroup = try? await item.asset.loadMediaSelectionGroup(for: .legible)
                let (audible, legible) = await (audibleGroup, legibleGroup)
                guard !Task.isCancelled,
                      let self,
                      self.readyItemLoadGeneration == generation,
                      self.player.currentItem === item,
                      item.status == .readyToPlay else { return }
                self.readyItemLoadTask = nil
                self.updateReadyItem(item, audibleGroup: audible, legibleGroup: legible)
            }
        } else if item.status == .failed {
            readyItemLoadTask?.cancel()
            readyItemLoadTask = nil
            readyItemLoadGeneration &+= 1
            clearPendingLooperHandoff(settleUserSeekWith: false)
            error = item.error ?? Self.fallbackPlaybackError
        }
    }

    private func updateReadyItem(
        _ item: AVPlayerItem,
        audibleGroup: AVMediaSelectionGroup?,
        legibleGroup: AVMediaSelectionGroup?
    ) {
        options.findTime = CACurrentMediaTime()
        let itemTracks = item.tracks
        let hasLegibleSubtitles = !(legibleGroup?.options.filter(\.isPlayable).isEmpty ?? true)
        let hasSubtitleItemTracks = itemTracks.contains { $0.assetTrack?.mediaType == .subtitle }
        if playerLooper != nil, !suppressAutoLooperDisableForTesting,
           hasLegibleSubtitles || hasSubtitleItemTracks
        {
            // Apple warns that mutating AVPlayerLooper replica items (such as
            // media selection or track enabled state) can disrupt looping, and
            // `AVPlayerLooper.disableLooping()` removes its looper-owned items
            // from the queue. Replace the looper with a single standalone
            // AVPlayerItem before configuring subtitles so the single item
            // survives every EOF loop cleanly.
            switchFromLooperToSingleItem()
            return
        }
        mediaPlayerTracks = itemTracks.map { itemTrack in
            AVMediaPlayerTrack(track: itemTrack) { [weak self, weak item] track, enabled in
                guard let self, let item, self.player.currentItem === item, track.mediaType == .subtitle else { return }
                if enabled {
                    self.subtitleSelectionIntent = .itemTrack(track.trackID)
                } else if !item.tracks.contains(where: { $0.assetTrack?.mediaType == .subtitle && $0.isEnabled }) {
                    self.subtitleSelectionIntent = .off
                }
            }
        }
        configureAudioTracks(item: item, group: audibleGroup)
        configureSubtitleTracks(item: item, group: legibleGroup)
        configuredItem = item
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
        onTracksReady?()
        completeLooperHandoffIfNeeded(for: item)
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

    private func configureAudioTracks(item: AVPlayerItem, group: AVMediaSelectionGroup?) {
        let audioTracks = mediaPlayerTracks.filter { $0.mediaType == .audio }
        alternateAudioTracks.removeAll()
        // An HLS variant usually exposes only its current audio stream in
        // item.tracks. The audible group describes the renditions it can switch to.
        if audioTracks.count <= 1,
           let group,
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
        guard let group else {
            applySubtitleItemTrackIntent(to: item)
            return
        }
        let playableOptions = group.options.filter(\.isPlayable)
        guard !playableOptions.isEmpty else {
            applySubtitleItemTrackIntent(to: item)
            return
        }

        // Allocate high positive subtitle IDs and skip existing item and audio
        // IDs. The bridge uses negative IDs for Off.
        let usedTrackIDs = Set(mediaPlayerTracks.map(\.trackID) + alternateAudioTracks.map(\.trackID))
        var trackID = Int32.max - 0x10000
        var builtTracks = [AVMediaSelectionTrack]()
        builtTracks.reserveCapacity(playableOptions.count)
        for (index, option) in playableOptions.enumerated() {
            while trackID > 0, usedTrackIDs.contains(trackID) {
                trackID -= 1
            }
            guard trackID > 0 else { break }
            let track = AVMediaSelectionTrack(
                item: item, group: group, option: option, mediaType: .subtitle, trackID: trackID
            ) { [weak self] track, enabled in
                self?.handleSubtitleSelectionChanged(track: track, index: index, enabled: enabled)
            }
            builtTracks.append(track)
            lastSubtitleOptionIdentities[trackID] = SubtitleOptionIdentity(
                trackID: trackID,
                index: index,
                name: track.name,
                languageCode: track.languageCode,
                option: option
            )
            trackID -= 1
        }
        alternateSubtitleTracks = builtTracks

        switch subtitleSelectionIntent {
        case .automatic:
            if !options.autoSelectEmbedSubtitle, group.allowsEmptySelection {
                // Override AVPlayer's automatic selection for this group only.
                item.select(nil, in: group)
            }
        case .off:
            if group.allowsEmptySelection {
                item.select(nil, in: group)
            }
        case let .option(identity):
            if let matched = matchingSubtitleTrack(for: identity, in: builtTracks) {
                item.select(matched.option, in: group)
            } else if !options.autoSelectEmbedSubtitle, group.allowsEmptySelection {
                item.select(nil, in: group)
            }
        case let .trackID(requestedID):
            if let matchedIndex = builtTracks.firstIndex(where: { $0.trackID == requestedID }) {
                let matched = builtTracks[matchedIndex]
                item.select(matched.option, in: group)
                subtitleSelectionIntent = .option(SubtitleOptionIdentity(
                    trackID: matched.trackID,
                    index: matchedIndex,
                    name: matched.name,
                    languageCode: matched.languageCode,
                    option: matched.option
                ))
            } else if !options.autoSelectEmbedSubtitle, group.allowsEmptySelection {
                item.select(nil, in: group)
            }
        case .itemTrack:
            if !options.autoSelectEmbedSubtitle, group.allowsEmptySelection {
                item.select(nil, in: group)
            }
        }
    }

    private func handleSubtitleSelectionChanged(track: AVMediaSelectionTrack, index: Int, enabled: Bool) {
        guard track.mediaType == .subtitle, track.item === player.currentItem else { return }
        if enabled {
            subtitleSelectionIntent = .option(SubtitleOptionIdentity(
                trackID: track.trackID,
                index: index,
                name: track.name,
                languageCode: track.languageCode,
                option: track.option
            ))
        } else {
            subtitleSelectionIntent = .off
        }
    }

    private func matchingSubtitleTrack(
        for identity: SubtitleOptionIdentity,
        in tracks: [AVMediaSelectionTrack]
    ) -> AVMediaSelectionTrack? {
        if let exact = tracks.first(where: { $0.option == identity.option }) {
            return exact
        }
        if let byMetadata = tracks.first(where: {
            $0.trackID == identity.trackID &&
                $0.languageCode == identity.languageCode &&
                $0.name == identity.name
        }) {
            return byMetadata
        }
        let sameNameAndLang = tracks.enumerated().filter {
            $0.element.languageCode == identity.languageCode && $0.element.name == identity.name
        }
        if let sameIndex = sameNameAndLang.first(where: { $0.offset == identity.index }) {
            return sameIndex.element
        }
        if let firstNameAndLang = sameNameAndLang.first {
            return firstNameAndLang.element
        }
        return tracks.first(where: { $0.trackID == identity.trackID })
    }

    private func makePlayerItem() -> AVPlayerItem {
        let playerItem = AVPlayerItem(asset: urlAsset)
        if let peakBitRate = options.preferredPeakBitRate {
            playerItem.preferredPeakBitRate = peakBitRate
        }
        playerItem.preferredForwardBufferDuration = options.avPlayerForwardBufferDuration
        return playerItem
    }

    private func disableLooperKeepingCurrentItem() {
        guard playerLooper != nil else { return }
        loopCountObservation?.invalidate()
        loopCountObservation = nil
        loopStatusObservation?.invalidate()
        loopStatusObservation = nil
        playerLooper?.disableLooping()
        playerLooper = nil
        player.actionAtItemEnd = .pause
    }

    @discardableResult
    private func clearPendingLooperHandoffReturningCompletion() -> ((Bool) -> Void)? {
        looperHandoffToken &+= 1
        handoffSeekableObservation?.invalidate()
        handoffSeekableObservation = nil
        handoffSeekableFallbackTask?.cancel()
        handoffSeekableFallbackTask = nil
        pendingLooperHandoff = nil
        return pendingHandoffSeekCompletion.withLock { slot in
            defer { slot = nil }
            return slot
        }
    }

    private func clearPendingLooperHandoff(settleUserSeekWith result: Bool? = false) {
        let completion = clearPendingLooperHandoffReturningCompletion()
        if let result {
            completion?(result)
        }
    }

    /// Clamps `target` directly in `CMTime` into the nearest actual finite range
    /// in `rangeValues` so the returned `CMTime` is guaranteed to satisfy
    /// `CMTimeRangeContainsTime(selectedRange, result)` (never landing in a gap
    /// between disjoint ranges, and never rounding past an excluded upper bound
    /// even on sub-tick ranges). Returns `nil` when no valid finite seekable
    /// range exists.
    static func clampedSeekableCMTime(_ target: TimeInterval, in rangeValues: [NSValue]) -> CMTime? {
        clampedSeekableCMTime(target, in: rangeValues.map(\.timeRangeValue))
    }

    static func clampedSeekableCMTime(_ target: TimeInterval, in timeRanges: [CMTimeRange]) -> CMTime? {
        guard target.isFinite else { return nil }
        var validRanges: [CMTimeRange] = []
        validRanges.reserveCapacity(timeRanges.count)
        for range in timeRanges {
            guard range.isValid, !range.isIndefinite, !range.isEmpty else { continue }
            let start = range.start
            let end = range.end
            guard start.isNumeric, end.isNumeric,
                  start.seconds.isFinite, end.seconds.isFinite,
                  CMTimeCompare(end, start) > 0
            else { continue }
            validRanges.append(range)
        }
        guard !validRanges.isEmpty else { return nil }
        validRanges.sort { CMTimeCompare($0.start, $1.start) < 0 }

        func inclusiveUpperBound(for range: CMTimeRange) -> CMTime {
            let scale = max(max(range.start.timescale, range.duration.timescale), 600)
            let start = CMTimeConvertScale(range.start, timescale: scale, method: .roundTowardZero)
            let end = CMTimeConvertScale(range.end, timescale: scale, method: .roundTowardZero)
            if end.value > start.value {
                let candidate = CMTime(value: end.value - 1, timescale: scale)
                if CMTimeRangeContainsTime(range, time: candidate) {
                    return candidate
                }
            }
            return range.start
        }

        func clampTarget(_ seconds: TimeInterval, into range: CMTimeRange) -> CMTime {
            let scale = max(max(range.start.timescale, range.duration.timescale), 600)
            let raw = CMTime(seconds: seconds, preferredTimescale: scale)
            let upper = inclusiveUpperBound(for: range)
            guard raw.isValid, raw.isNumeric else { return range.start }
            let clamped = CMTimeMinimum(CMTimeMaximum(raw, range.start), upper)
            return CMTimeRangeContainsTime(range, time: clamped) ? clamped : range.start
        }

        for range in validRanges {
            if target >= range.start.seconds, target <= range.end.seconds {
                return clampTarget(target, into: range)
            }
        }

        var bestTime = validRanges[0].start
        var bestDistance = abs(target - bestTime.seconds)
        for range in validRanges {
            let upper = inclusiveUpperBound(for: range)
            for candidate in [range.start, upper] {
                let distance = abs(target - candidate.seconds)
                if distance < bestDistance {
                    bestDistance = distance
                    bestTime = candidate
                }
            }
        }
        return bestTime
    }

    /// Replaces an active AVPlayerLooper with a single standalone AVPlayerItem
    /// on the same asset so subtitle configuration never mutates looper
    /// replicas and EOF looping stays on the configured item. Defers seeking
    /// and playback resumption until the replacement item is ready and seekable
    /// so the current playhead is never lost to a premature seek or restart.
    private func switchFromLooperToSingleItem() {
        guard playerLooper != nil else { return }
        let currentTime = player.currentTime()
        let resumeSeconds: TimeInterval
        if currentTime.isNumeric, currentTime.seconds.isFinite, currentTime.seconds > 0 {
            resumeSeconds = currentTime.seconds
        } else if shouldSeekTo > 0 {
            resumeSeconds = shouldSeekTo
        } else {
            resumeSeconds = 0
        }
        let shouldResumePlayback = playbackState == .playing
        isSwitchingFromLooper = true
        defer { isSwitchingFromLooper = false }
        // Hold native playback paused until the replacement item reaches
        // `.readyToPlay` (and finishes seeking to `resumeSeconds`) so it never
        // starts playing from zero before the handoff seek lands.
        player.pause()
        disableLooperKeepingCurrentItem()
        player.removeAllItems()
        let standaloneItem = makeReplacementItemForTesting?() ?? makePlayerItem()
        let priorUserCompletion = clearPendingLooperHandoffReturningCompletion()
        looperHandoffToken &+= 1
        pendingLooperHandoff = PendingLooperHandoff(
            token: looperHandoffToken,
            item: standaloneItem,
            targetTime: resumeSeconds,
            resumePlayback: shouldResumePlayback
        )
        player.actionAtItemEnd = .pause
        player.replaceCurrentItem(with: standaloneItem)
        priorUserCompletion?(false)
    }

    private func completeLooperHandoffIfNeeded(for item: AVPlayerItem) {
        guard let handoff = pendingLooperHandoff,
              handoff.item === item,
              player.currentItem === item,
              !handoff.seekInFlight
        else { return }
        if handoff.targetTime <= 0 {
            let completion = clearPendingLooperHandoffReturningCompletion()
            if handoff.resumePlayback {
                startAVPlayerIfNeeded()
            } else {
                player.pause()
            }
            completion?(true)
            return
        }
        let token = handoff.token
        handoffSeekableObservation?.invalidate()
        handoffSeekableFallbackTask?.cancel()
        handoffSeekableFallbackTask = nil
        // Use `[.initial, .new]` and compute the clamped CMTime from a single
        // snapshot so a moving seekable window never cancels the observer
        // before losing its valid range.
        handoffSeekableObservation = item.observe(\.seekableTimeRanges, options: [.initial, .new]) { [weak self, weak item] _, _ in
            runOnMainThread { [weak self, weak item] in
                guard let self, let item,
                      self.player.currentItem === item,
                      let current = self.pendingLooperHandoff,
                      current.token == token,
                      current.item === item,
                      !current.seekInFlight,
                      let target = Self.clampedSeekableCMTime(current.targetTime, in: item.seekableTimeRanges)
                else { return }
                self.performLooperHandoffSeek(for: item, token: token, target: target)
            }
        }
        // If `.initial` did not already publish a valid seekable range, arm a
        // bounded fallback anchored to the original handoff deadline so
        // repeated deferred seeks cannot postpone fallback indefinitely.
        if let stillPending = pendingLooperHandoff,
           stillPending.token == token,
           stillPending.item === item,
           !stillPending.seekInFlight
        {
            let now = ContinuousClock.now
            let deadline = stillPending.fallbackDeadline ?? (now + handoffSeekableTimeoutForTesting)
            if stillPending.fallbackDeadline == nil {
                var updated = stillPending
                updated.fallbackDeadline = deadline
                pendingLooperHandoff = updated
            }
            let remaining = now.duration(to: deadline)
            if remaining <= .zero {
                let completion = clearPendingLooperHandoffReturningCompletion()
                if stillPending.resumePlayback {
                    startAVPlayerIfNeeded()
                } else {
                    player.pause()
                }
                completion?(false)
                return
            }
            handoffSeekableFallbackTask = Task { [weak self, weak item] in
                try? await Task.sleep(for: remaining)
                guard !Task.isCancelled else { return }
                await MainActor.run {
                    guard let self, let item,
                          self.player.currentItem === item,
                          let current = self.pendingLooperHandoff,
                          current.token == token,
                          current.item === item,
                          !current.seekInFlight
                    else { return }
                    let completion = self.clearPendingLooperHandoffReturningCompletion()
                    if current.resumePlayback {
                        self.startAVPlayerIfNeeded()
                    } else {
                        self.player.pause()
                    }
                    completion?(false)
                }
            }
        }
    }

    private func performLooperHandoffSeek(for item: AVPlayerItem, token: UInt64, target: CMTime) {
        guard var handoff = pendingLooperHandoff,
              handoff.token == token,
              handoff.item === item,
              player.currentItem === item,
              !handoff.seekInFlight,
              target.isValid, target.isNumeric
        else { return }
        handoffSeekableObservation?.invalidate()
        handoffSeekableObservation = nil
        handoffSeekableFallbackTask?.cancel()
        handoffSeekableFallbackTask = nil
        handoff.targetTime = target.seconds
        handoff.seekInFlight = true
        pendingLooperHandoff = handoff
        // Perform the handoff seek directly on AVQueuePlayer so external seek
        // delegates are not fired synchronously, and re-read the current
        // handoff token/resume intent when AVFoundation settles.
        player.seek(to: target, toleranceBefore: .zero, toleranceAfter: .zero) { [weak self, weak item] finished in
            runOnMainThread { [weak self, weak item] in
                guard let self, let item,
                      let current = self.pendingLooperHandoff,
                      current.token == token,
                      current.item === item,
                      self.player.currentItem === item
                else { return }
                let completion = self.clearPendingLooperHandoffReturningCompletion()
                if finished {
                    if current.resumePlayback {
                        self.startAVPlayerIfNeeded()
                    } else {
                        self.player.pause()
                    }
                } else {
                    // Never resume playback blindly from an un-sought position
                    // (e.g. 0) when AVFoundation reports a failed/cancelled seek.
                    self.player.pause()
                    if self.playbackState == .playing {
                        self.playbackState = .paused
                    }
                }
                completion?(finished)
            }
        }
    }

    private func hasSelectableSubtitles(for item: AVPlayerItem) -> Bool {
        if alternateSubtitleTracks.first?.item === item {
            return true
        }
        return item.tracks.contains { $0.assetTrack?.mediaType == .subtitle }
    }

    private func applySubtitleItemTrackIntent(to item: AVPlayerItem) {
        let subtitleItemTracks = item.tracks.filter { $0.assetTrack?.mediaType == .subtitle }
        guard !subtitleItemTracks.isEmpty else { return }
        switch subtitleSelectionIntent {
        case .automatic, .option:
            break
        case .off:
            for itemTrack in subtitleItemTracks {
                itemTrack.isEnabled = false
            }
        case let .itemTrack(trackID), let .trackID(trackID):
            for itemTrack in subtitleItemTracks {
                itemTrack.isEnabled = (itemTrack.assetTrack?.trackID == trackID)
            }
        }
    }

    static func bufferingProgressPercent(
        loadedTime: TimeInterval,
        itemPreferredForwardBufferDuration: TimeInterval,
        optionsPreferredForwardBufferDuration: TimeInterval
    ) -> Int {
        guard loadedTime.isFinite, loadedTime > 0 else { return 0 }
        let targetBuffer: TimeInterval
        if itemPreferredForwardBufferDuration.isFinite, itemPreferredForwardBufferDuration > 0 {
            targetBuffer = itemPreferredForwardBufferDuration
        } else if optionsPreferredForwardBufferDuration.isFinite, optionsPreferredForwardBufferDuration > 0 {
            targetBuffer = max(optionsPreferredForwardBufferDuration, 0.5)
        } else {
            targetBuffer = 0.5
        }
        guard targetBuffer.isFinite, targetBuffer > 0 else { return 0 }
        let percent = loadedTime * 100 / targetBuffer
        guard percent.isFinite else {
            return percent > 0 ? 100 : 0
        }
        return Int(min(max(percent, 0), 100))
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
            let rangeEnd = range.end.seconds
            guard rangeEnd.isFinite, rangeEnd > 0 else { return }
            playableTime = rangeEnd
            if duration.isFinite, duration > 0, playableTime >= duration {
                bufferingProgress = 100
            } else {
                let loadedTime = playableTime - currentPlaybackTime
                guard loadedTime.isFinite, loadedTime > 0 else { return }
                bufferingProgress = Self.bufferingProgressPercent(
                    loadedTime: loadedTime,
                    itemPreferredForwardBufferDuration: item.preferredForwardBufferDuration,
                    optionsPreferredForwardBufferDuration: options.preferredForwardBufferDuration
                )
            }
        } else {
            return
        }
        if bufferingProgress >= 100 {
            if isWaitingForAVPlayerToResume {
                return
            }
            if loadState != .playable {
                loadState = .playable
            }
            resumeFromBufferUnderrunIfNeeded()
        }
    }

    private func updateBufferState(item: AVPlayerItem) {
        applyBufferState(
            isPlaybackBufferEmpty: item.isPlaybackBufferEmpty,
            isPlaybackLikelyToKeepUp: item.isPlaybackLikelyToKeepUp,
            isPlaybackBufferFull: item.isPlaybackBufferFull
        )
    }

    func applyBufferState(
        isPlaybackBufferEmpty: Bool,
        isPlaybackLikelyToKeepUp: Bool,
        isPlaybackBufferFull: Bool
    ) {
        if isPlaybackBufferEmpty {
            if playbackState == .playing, !player.automaticallyWaitsToMinimizeStalling {
                pausedByBufferUnderrun = true
            }
            loadState = .loading
        } else if isPlaybackLikelyToKeepUp || isPlaybackBufferFull {
            if isWaitingForAVPlayerToResume {
                return
            }
            if loadState != .playable {
                loadState = .playable
            }
            resumeFromBufferUnderrunIfNeeded()
        }
    }

    private func applyPlaybackStateToPlayer() {
        if playbackState == .playing {
            if pendingLooperHandoff != nil {
                pendingLooperHandoff?.resumePlayback = true
            } else {
                startAVPlayerIfNeeded()
            }
        } else {
            if playbackState == .paused {
                pendingLooperHandoff?.resumePlayback = false
            }
            pausedByBufferUnderrun = false
            waitingForBuffer = false
            player.pause()
        }
        delegate?.changeLoadState(player: self)
    }

    private func startAVPlayerIfNeeded() {
        if #available(macOS 13.0, iOS 16.0, tvOS 16.0, *) {
            player.defaultRate = playbackRate
        }
        if player.automaticallyWaitsToMinimizeStalling {
            pausedByBufferUnderrun = false
            player.play()
            player.rate = playbackRate
        } else if loadState == .playable {
            pausedByBufferUnderrun = false
            player.play()
            player.rate = playbackRate
        } else {
            pausedByBufferUnderrun = true
        }
    }

    private func resumeFromBufferUnderrunIfNeeded() {
        // With `automaticallyWaitsToMinimizeStalling == true`, AVFoundation
        // resumes stalls on its own; never call `player.play()` from a buffer
        // refill callback because it could overwrite a system/PiP pause whose
        // `timeControlStatus` KVO has not yet reached the main actor.
        guard !player.automaticallyWaitsToMinimizeStalling,
              pausedByBufferUnderrun,
              playbackState == .playing
        else { return }
        pausedByBufferUnderrun = false
        guard player.timeControlStatus == .paused else { return }
        if #available(macOS 13.0, iOS 16.0, tvOS 16.0, *) {
            player.defaultRate = playbackRate
        }
        player.play()
        player.rate = playbackRate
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
        NotificationCenter.default.removeObserver(self, name: .AVPlayerItemPlaybackStalled, object: nil)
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
        handoffSeekableObservation?.invalidate()
        handoffSeekableObservation = nil
        handoffSeekableFallbackTask?.cancel()
        handoffSeekableFallbackTask = nil
    }

    private func observer(playerItem: AVPlayerItem?) {
        if let screenshotOutput, screenshotOutput.item !== playerItem {
            detachScreenshotOutput()
        }
        removeItemObservers()
        readyItemLoadTask?.cancel()
        readyItemLoadTask = nil
        readyItemLoadGeneration &+= 1
        if !isSwitchingFromLooper, pendingLooperHandoff?.item !== playerItem {
            clearPendingLooperHandoff(settleUserSeekWith: false)
        }
        pausedByBufferUnderrun = false
        waitingForBuffer = false
        observedUnderrun.withLock { $0 = false }
        configuredItem = nil
        isReadyToPlay = false
        mediaPlayerTracks.removeAll()
        alternateAudioTracks.removeAll()
        alternateSubtitleTracks.removeAll()
        loadVolumeBoostTracks(for: playerItem)
        guard let playerItem else { return }
        NotificationCenter.default.addObserver(self, selector: #selector(moviePlayDidEnd), name: .AVPlayerItemDidPlayToEndTime, object: playerItem)
        NotificationCenter.default.addObserver(self, selector: #selector(playerItemFailedToPlayToEndTime), name: .AVPlayerItemFailedToPlayToEndTime, object: playerItem)
        NotificationCenter.default.addObserver(self, selector: #selector(playerItemPlaybackStalled), name: .AVPlayerItemPlaybackStalled, object: playerItem)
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
        bufferEmptyObservation = playerItem.observe(\.isPlaybackBufferEmpty, options: [.initial, .new]) { [weak self] item, change in
            if change.newValue == true {
                self?.observedUnderrun.withLock { $0 = true }
            }
            changeHandler(item, change)
        }
        likelyToKeepUpObservation = playerItem.observe(\.isPlaybackLikelyToKeepUp, options: [.initial, .new], changeHandler: changeHandler)
        bufferFullObservation = playerItem.observe(\.isPlaybackBufferFull, options: [.initial, .new], changeHandler: changeHandler)
    }
}

/// A `Sendable` handle for one image generation request. `AVAssetImageGenerator`
/// is not `Sendable`, so the task's cancellation handler reaches it through
/// this wrapper instead of sharing the generator itself.
private final class CancellableImageGenerator: @unchecked Sendable {
    private let generator: AVAssetImageGenerator

    init(_ generator: AVAssetImageGenerator) {
        self.generator = generator
    }

    func generate(at time: CMTime, completion: @escaping @Sendable (Result<CGImage, Error>) -> Void) {
        generator.generateCGImageAsynchronously(for: time) { image, _, error in
            if let image {
                completion(.success(image))
            } else if let error {
                completion(.failure(error))
            } else {
                completion(.failure(CancellationError()))
            }
        }
    }

    func cancel() {
        generator.cancelAllCGImageGeneration()
    }
}

/// Single-resume state box shared by `imageCancellably`'s continuation, its
/// generator completion handler and its cancellation handler. The awaiting
/// task is resumed exactly once: by the generated image, by the generator's
/// error, or by cancellation — whichever happens first.
private final class ImageCancellationRequest: @unchecked Sendable {
    private struct State {
        var continuation: CheckedContinuation<CGImage, Error>?
        var cancelled = false
        var settled = false
    }

    private let state = OSAllocatedUnfairLock(initialState: State())

    /// Stores the awaiting continuation. Returns false when cancellation won
    /// the race, in which case the caller must resume its continuation with
    /// `CancellationError` and submit no generator work.
    func install(_ continuation: CheckedContinuation<CGImage, Error>) -> Bool {
        state.withLock { state in
            guard !state.cancelled, !state.settled else {
                state.settled = true
                return false
            }
            state.continuation = continuation
            return true
        }
    }

    /// Resolves the request with the generator's result, unless it was already
    /// settled by cancellation.
    func finish(_ result: Result<CGImage, Error>) {
        let continuation = state.withLock { state -> CheckedContinuation<CGImage, Error>? in
            guard !state.settled else { return nil }
            state.settled = true
            defer { state.continuation = nil }
            return state.continuation
        }
        continuation?.resume(with: result)
    }

    /// Marks the request cancelled and returns the continuation to resume when
    /// the awaiting task has not been unwound yet.
    func cancel() -> CheckedContinuation<CGImage, Error>? {
        state.withLock { state in
            state.cancelled = true
            guard !state.settled else { return nil }
            state.settled = true
            defer { state.continuation = nil }
            return state.continuation
        }
    }

    var isCancelled: Bool {
        state.withLock { $0.cancelled }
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
            } else if let handoff = pendingLooperHandoff, handoff.targetTime > 0 {
                return handoff.targetTime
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
        let result = try? await imageCancellably(using: generator, at: time)
        guard !Task.isCancelled, player.currentItem === item else { return nil }
        return result
    }

    /// Generates a frame while cancelling the Objective-C image generator as
    /// soon as the Swift task is cancelled (channel switch, close, timeout),
    /// so abandoned `AVAssetImageGenerator` work never outlives the request.
    ///
    /// `AVAssetImageGenerator`'s async `image(at:)` waits for the asset to
    /// finish loading before it returns, even after
    /// `cancelAllCGImageGeneration()`. On the live player's shared
    /// `AVURLAsset` a stalled resource loader would keep the task suspended
    /// long after its caller moved on, so this submits the completion-handler
    /// API directly and unwinds the awaiting task from the cancellation
    /// handler: the generator is cancelled and the caller resumes at once
    /// without touching `AVURLAsset.cancelLoading()` on the shared asset.
    @MainActor
    package func imageCancellably(using generator: AVAssetImageGenerator, at time: CMTime) async throws -> CGImage? {
        // A task cancelled before this point must submit no work at all.
        try Task.checkCancellation()
        let handle = CancellableImageGenerator(generator)
        let request = ImageCancellationRequest()
        let image: CGImage = try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<CGImage, Error>) in
                guard request.install(continuation) else {
                    // Cancellation won before the continuation was stored, so
                    // the cancellation handler could not resume it. Unwind here
                    // without ever submitting generator work.
                    continuation.resume(throwing: CancellationError())
                    return
                }
                handle.generate(at: time) { result in
                    request.finish(result)
                }
                // Cancellation may have raced the submission above and already
                // unwound the awaiting task. Cancel the work just submitted so
                // it does not outlive the request on the generator.
                if request.isCancelled {
                    handle.cancel()
                }
            }
        } onCancel: {
            let continuation = request.cancel()
            handle.cancel()
            continuation?.resume(throwing: CancellationError())
        }
        return image
    }

    private func detachScreenshotOutput() {
        if let screenshotOutput {
            screenshotOutput.item.remove(screenshotOutput.output)
            self.screenshotOutput = nil
        }
    }

    public func seek(time: TimeInterval, completion: @escaping ((Bool) -> Void)) {
        seek(time: time, accurate: options.isAccurateSeek, completion: completion)
    }

    private func seek(time: TimeInterval, accurate: Bool, completion: @escaping ((Bool) -> Void)) {
        if time.isFinite,
           !sourceCommandGate.isMutatingOnCurrentThread,
           !deliveringReplacedSeekCancellation,
           playbackState != .stopped,
           let handoff = pendingLooperHandoff,
           !handoff.seekInFlight,
           let handoffItem = handoff.item,
           player.currentItem === handoffItem,
           handoffItem.status != .readyToPlay || Self.clampedSeekableCMTime(max(time, 0), in: handoffItem.seekableTimeRanges) == nil
        {
            // Keep an explicit user seek readiness-gated while the looper
            // handoff's replacement item is still preparing or awaiting a
            // seekable range, instead of issuing an ungated native seek.
            let target = max(time, 0)
            looperHandoffToken &+= 1
            let token = looperHandoffToken
            pendingLooperHandoff = PendingLooperHandoff(
                token: token,
                item: handoffItem,
                targetTime: target,
                resumePlayback: handoff.resumePlayback,
                seekInFlight: false,
                fallbackDeadline: handoff.fallbackDeadline
            )
            let previousUserCompletion = pendingHandoffSeekCompletion.withLock { slot -> ((Bool) -> Void)? in
                defer { slot = completion }
                return slot
            }
            previousUserCompletion?(false)
            guard pendingLooperHandoff?.token == token,
                  player.currentItem === handoffItem
            else { return }
            if handoffItem.status == .readyToPlay {
                completeLooperHandoffIfNeeded(for: handoffItem)
            }
            return
        }
        seek(time: time, performSeek: { time, completion in
            let tolerance: CMTime = accurate ? .zero : .positiveInfinity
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
        // Take any superseded handoff seek completion without invoking it yet;
        // reserve this seek's epoch FIRST so if that completion synchronously
        // submits a newer seek, replaces the source, or shuts down, this older
        // seek aborts cleanly instead of overwriting the newer command.
        let supersededHandoffCompletion = clearPendingLooperHandoffReturningCompletion()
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
        supersededHandoffCompletion?(false)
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
                // Do not blindly resume `.playing` if AVFoundation reports a
                // failed/cancelled seek (`finished == false`).
                self.playbackState = finished ? resumeState : (resumeState == .playing ? .paused : resumeState)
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
        var cancelledHandoffSeek: ((Bool) -> Void)?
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
            cancelledHandoffSeek = self.clearPendingLooperHandoffReturningCompletion()
            self.shouldSeekTo = 0
            self.pausedByBufferUnderrun = false
            self.waitingForBuffer = false
            self.observedUnderrun.withLock { $0 = false }
            self.manualLoopCount = 0
            self.playbackState = .idle
            self.isReadyToPlay = false
            self.loadState = .idle
            self.bufferingProgress = 0
            let playerItem = self.makePlayerItem()
            // Let AVPlayer wait in `.waitingToPlayAtSpecifiedRate` on buffer
            // underruns rather than dropping `timeControlStatus` to `.paused`
            // (which is reserved for explicit user / PiP pauses).
            self.player.automaticallyWaitsToMinimizeStalling = true
            self.options.openTime = CACurrentMediaTime()
            self.replaceCurrentItem(playerItem: playerItem)
            self.player.volume = self.playbackVolume
        }
        cancelledHandoffSeek?(false)
        cancelledSeek?(false)
    }

    /// setLoopPlay updates the loop preference live. Enabling relies on the
    /// did-play-to-end fallback when no AVPlayerLooper exists yet; disabling
    /// must tear an existing looper down or it would keep repeating.
    public func setLoopPlay(_ enabled: Bool) {
        options.isLoopPlay = enabled
        guard !enabled else { return }
        disableLooperKeepingCurrentItem()
    }

    private func loadVolumeBoostTracks(for item: AVPlayerItem?) {
        volumeBoostLoad?.cancel()
        readyItemLoadTask?.cancel()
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
        let isSeeking = seekState.withLock { state in
            guard state.resumeState != nil else { return false }
            state.resumeState = .playing
            return true
        }
        guard !isSeeking else { return }
        if pendingLooperHandoff != nil {
            pendingLooperHandoff?.resumePlayback = true
            if playbackState != .playing {
                playbackState = .playing
            }
            return
        }
        if playbackState != .playing {
            playbackState = .playing
        } else {
            startAVPlayerIfNeeded()
        }
    }

    public func pause() {
        KSLog("pause \(self)")
        pausedByBufferUnderrun = false
        waitingForBuffer = false
        observedUnderrun.withLock { $0 = false }
        if pendingLooperHandoff != nil {
            pendingLooperHandoff?.resumePlayback = false
        }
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
        let cancelledHandoffSeek = clearPendingLooperHandoffReturningCompletion()
        shouldSeekTo = 0
        pausedByBufferUnderrun = false
        waitingForBuffer = false
        observedUnderrun.withLock { $0 = false }
        subtitleSelectionIntent = .automatic
        lastSubtitleOptionIdentities.removeAll()
        manualLoopCount = 0
        isReadyToPlay = false
        configuredItem = nil
        playbackState = .stopped
        loadState = .idle
        mediaPlayerTracks.removeAll()
        alternateAudioTracks.removeAll()
        loadVolumeBoostTracks(for: nil)
        readyItemLoadTask?.cancel()
        readyItemLoadTask = nil
        readyItemLoadGeneration &+= 1
        urlAsset.cancelLoading()
        // Detach synchronously: the currentItem KVO hop that would otherwise
        // remove these runs later on the main queue.
        removeItemObservers()
        replaceCurrentItem(playerItem: nil)
        guard cancelledSeek != nil || cancelledHandoffSeek != nil else { return nil }
        return { finished in
            cancelledHandoffSeek?(finished)
            cancelledSeek?(finished)
        }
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
        guard let item = player.currentItem else { return [] }
        if mediaType == .audio {
            // Wait until configureAudioTracks finishes for this item before
            // exposing tracks; otherwise a pre-observer item cutover would
            // return the previous item's stale renditions/tracks.
            guard configuredItem === item else { return [] }
            if !alternateAudioTracks.isEmpty {
                guard alternateAudioTracks.first?.item === item else { return [] }
                return alternateAudioTracks
            }
        }
        if mediaType == .subtitle {
            if alternateSubtitleTracks.first?.item === item {
                return alternateSubtitleTracks
            }
            // Wait until configureSubtitleTracks finishes for this item before
            // exposing raw AVPlayerItemTracks, which use different IDs and flags.
            guard configuredItem === item else { return [] }
        }
        if configuredItem === item, !mediaPlayerTracks.isEmpty {
            return mediaPlayerTracks.filter { $0.mediaType == mediaType }
        }
        if mediaType == .audio || mediaType == .subtitle {
            return []
        }
        return item.tracks.filter { $0.assetTrack?.mediaType == mediaType }.map { AVMediaPlayerTrack(track: $0) }
    }

    public func select(track: some MediaPlayerTrack) {
        _ = selectTrackIfCurrent(track, requireConfigured: false)
    }

    /// Applies `track` only if it belongs to `player.currentItem` (and, when
    /// `requireConfigured` is true, that item has finished track configuration).
    /// Returns `true` when the selection was actually applied, `false` if dropped.
    @discardableResult
    public func selectTrackIfCurrent(_ track: some MediaPlayerTrack, requireConfigured: Bool = true) -> Bool {
        guard let item = player.currentItem else { return false }
        if requireConfigured, configuredItem !== item {
            return false
        }
        if let rendition = track as? AVMediaSelectionTrack {
            guard rendition.item === item else { return false }
            rendition.isEnabled = true
            return true
        } else if let track = track as? AVMediaPlayerTrack, track.isPlayable,
                  item.tracks.contains(where: { $0 === track.itemTrack }) {
            for itemTrack in item.tracks where itemTrack.assetTrack?.mediaType == track.mediaType {
                itemTrack.isEnabled = (itemTrack === track.itemTrack)
            }
            if track.mediaType == .subtitle {
                subtitleSelectionIntent = .itemTrack(track.trackID)
            }
            return true
        }
        return false
    }

    /// Source-scoped subtitle disable that always records the user's Off intent
    /// immediately — even before `prepareToPlay()` or `configureSubtitleTracks`
    /// finishes — and applies it right away when the current item is configured.
    public func selectSubtitleOff() {
        subtitleSelectionIntent = .off
        guard let item = player.currentItem, configuredItem === item else { return }
        if playerLooper != nil {
            guard hasSelectableSubtitles(for: item) else { return }
            switchFromLooperToSingleItem()
            return
        }
        if let first = alternateSubtitleTracks.first, first.item === item {
            if first.group.allowsEmptySelection {
                item.select(nil, in: first.group)
            }
            return
        }
        for itemTrack in item.tracks where itemTrack.assetTrack?.mediaType == .subtitle {
            itemTrack.isEnabled = false
        }
    }

    /// Source-scoped subtitle selection that always records the user's intent
    /// immediately — even before `prepareToPlay()` or while
    /// `tracks(mediaType: .subtitle)` is temporarily empty during
    /// `configureSubtitleTracks` — and applies it immediately if configured or
    /// as soon as configuration completes.
    public func selectSubtitle(trackID: Int32) {
        if trackID < 0 {
            selectSubtitleOff()
            return
        }
        if let item = player.currentItem, configuredItem === item {
            if playerLooper != nil {
                if let cachedIdentity = lastSubtitleOptionIdentities[trackID] {
                    subtitleSelectionIntent = .option(cachedIdentity)
                } else {
                    subtitleSelectionIntent = .trackID(trackID)
                }
                guard hasSelectableSubtitles(for: item) else { return }
                switchFromLooperToSingleItem()
                return
            }
            if let match = alternateSubtitleTracks.first(where: { $0.trackID == trackID && $0.item === item }) {
                match.isEnabled = true
                return
            }
            if let match = mediaPlayerTracks.first(where: { $0.mediaType == .subtitle && $0.trackID == trackID && $0.isPlayable }) {
                select(track: match)
                return
            }
        }
        if let cachedIdentity = lastSubtitleOptionIdentities[trackID] {
            subtitleSelectionIntent = .option(cachedIdentity)
        } else {
            subtitleSelectionIntent = .trackID(trackID)
        }
    }
}

func fallbackAudioTrackIndex(_ tracks: [(playable: Bool, selected: Bool, isDefault: Bool)]) -> Int? {
    guard !tracks.contains(where: { $0.playable && $0.selected }) else { return nil }
    return tracks.firstIndex { $0.playable && $0.isDefault } ?? tracks.firstIndex { $0.playable }
}

private final class AVMediaSelectionTrack: MediaPlayerTrack {
    private(set) weak var item: AVPlayerItem?
    let option: AVMediaSelectionOption
    let group: AVMediaSelectionGroup
    private let onSelectionChanged: ((AVMediaSelectionTrack, Bool) -> Void)?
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
                onSelectionChanged?(self, true)
            } else if isEnabled, group.allowsEmptySelection {
                item?.select(nil, in: group)
                onSelectionChanged?(self, false)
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

    init(
        item: AVPlayerItem,
        group: AVMediaSelectionGroup,
        option: AVMediaSelectionOption,
        mediaType: AVFoundation.AVMediaType,
        trackID: Int32,
        onSelectionChanged: ((AVMediaSelectionTrack, Bool) -> Void)? = nil
    ) {
        self.item = item
        self.group = group
        self.option = option
        self.mediaType = mediaType
        self.trackID = trackID
        self.onSelectionChanged = onSelectionChanged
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
    private let onEnabledChange: ((AVMediaPlayerTrack, Bool) -> Void)?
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
            onEnabledChange?(self, newValue)
        }
    }

    init(track: AVPlayerItemTrack, onEnabledChange: ((AVMediaPlayerTrack, Bool) -> Void)? = nil) {
        self.track = track
        self.onEnabledChange = onEnabledChange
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
