import AVFoundation
import AppKit
import Testing
@testable import KSPlayer

private class RecordingPlayer: MediaPlayerProtocol {
    weak var delegate: MediaPlayerDelegate?
    var view: UIView? { nil }
    var playableTime: TimeInterval { 120 }
    var isReadyToPlay = false
    var playbackState: MediaPlaybackState = .idle
    var loadState: MediaLoadState = .idle
    var isPlaying: Bool { playbackState == .playing }
    var seekable = true
    var isMuted = false
    var allowsExternalPlayback = false
    var usesExternalPlaybackWhileExternalScreenIsActive = false
    var isExternalPlaybackActive: Bool { false }
    var playbackRate: Float = 1
    var playbackVolume: Float = 1
    var contentMode: UIViewContentMode = .scaleAspectFit
    var subtitleDataSouce: SubtitleDataSouce? { nil }
    var playbackCoordinator: AVPlaybackCoordinator { fatalError("Unused") }
    var pipController: KSPictureInPictureController? { nil }
    var dynamicInfo: DynamicInfo? { nil }
    var duration: TimeInterval { 120 }
    var fileSize: Double { 0 }
    var naturalSize: CGSize { .zero }
    var chapters: [Chapter] { [] }
    var currentPlaybackTime: TimeInterval = 0
    var preparations = 0
    var stopped = false
    var seeks: [TimeInterval] = []
    var failureOnPrepare: Error?
    var onPrepare: (@MainActor () -> Void)?

    required init(url: URL, options: KSOptions) {}
    func replace(url: URL, options: KSOptions) {}
    func prepareToPlay() {
        preparations += 1
        // The layer prepares from the main thread; delegate callbacks are
        // `@MainActor`, which this nonisolated protocol witness cannot call
        // without asserting that isolation.
        MainActor.assumeIsolated {
            if let failureOnPrepare {
                delegate?.finish(player: self, error: failureOnPrepare)
            }
            onPrepare?()
        }
    }
    func shutdown() { stopped = true }
    func play() { playbackState = .playing }
    func pause() { playbackState = .paused }
    func seek(time: TimeInterval, completion: @escaping (Bool) -> Void) {
        seeks.append(time)
        currentPlaybackTime = time
        completion(true)
    }
    func enterBackground() {}
    func enterForeground() {}
    func thumbnailImageAtCurrentTime() async -> CGImage? { nil }
    func tracks(mediaType: AVMediaType) -> [MediaPlayerTrack] { [] }
    func select(track: some MediaPlayerTrack) {}

    @MainActor func becomeReady() {
        isReadyToPlay = true
        loadState = .playable
        delegate?.readyToPlay(player: self)
    }
}

private final class BackupPlayer: RecordingPlayer {}

@MainActor
private final class PlaybackTickProbe: KSPlayerLayerDelegate {
    private(set) var timeUpdates = 0
    private(set) var states: [KSPlayerState] = []

    func player(layer _: KSPlayerLayer, state: KSPlayerState) { states.append(state) }
    func player(layer _: KSPlayerLayer, currentTime _: TimeInterval, totalTime _: TimeInterval) { timeUpdates += 1 }
    func player(layer _: KSPlayerLayer, finish _: Error?) {}
    func player(layer _: KSPlayerLayer, bufferedCount _: Int, consumeTime _: TimeInterval) {}
}

@MainActor
struct PlayerLayerRecoveryTests {
    private func makeLayer(autoplay: Bool) -> KSPlayerLayer {
        let options = KSOptions()
        options.registerRemoteControll = false
        options.firstPlayerTypeOverride = RecordingPlayer.self
        options.secondPlayerTypeOverride = BackupPlayer.self
        let url = URL(fileURLWithPath: "/unused.mp4")
        return KSPlayerLayer(url: url, isAutoPlay: autoplay, options: options)
    }

    @Test func firstPlayPreparesPausedPreloadExactlyOnce() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        layer.pause()
        #expect(engine.preparations == 0)
        layer.play()
        #expect(engine.preparations == 1)
        layer.pause()
        layer.play()
        #expect(engine.preparations == 1)
        engine.becomeReady()
        #expect(engine.isPlaying)
        layer.stop()
        layer.pause()
        layer.play()
        #expect(engine.preparations == 2)
    }

    @Test(arguments: [true, false])
    func fallbackSeeksBeforeResumingOnlyForSeekableMedia(seekable: Bool) throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let primary = try #require(layer.player as? RecordingPlayer)
        primary.seekable = seekable
        primary.becomeReady()
        primary.currentPlaybackTime = 42.5
        layer.finish(player: primary, error: CocoaError(.fileReadCorruptFile))

        let backup = try #require(layer.player as? BackupPlayer)
        #expect(primary.stopped)
        #expect(backup.preparations == 1)
        #expect(backup.seeks.isEmpty)
        backup.becomeReady()
        #expect(backup.seeks == (seekable ? [42.5] : []))
        #expect(backup.isPlaying)
    }

    @Test(arguments: [401, 403, 404, 410])
    func terminalHTTPFailureKeepsItsEngineAndStatus(status: Int) throws {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let primary = try #require(layer.player as? RecordingPlayer)
        let underlying = NSError(domain: "CoreMediaErrorDomain", code: -1,
                                 userInfo: ["NSDescription": "HTTP \(status): unavailable"])
        let error = NSError(domain: NSURLErrorDomain, code: NSURLErrorResourceUnavailable,
                            userInfo: [NSUnderlyingErrorKey: underlying])

        layer.finish(player: primary, error: error)

        #expect(layer.player === primary)
        #expect(layer.state == .error)
        #expect(PlaybackHTTPError.statusCode(for: error) == status)
    }

    @Test func stalePlayerCallbacksCannotChangeActivePlayback() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let primary = try #require(layer.player as? RecordingPlayer)
        layer.play()
        primary.becomeReady()
        layer.finish(player: primary, error: CocoaError(.fileReadCorruptFile))
        let backup = try #require(layer.player as? BackupPlayer)
        backup.becomeReady()
        try #require(layer.state == .bufferFinished)
        try #require(layer.holdsSleepAssertion)

        layer.changeBuffering(player: backup, progress: 85)
        layer.playBack(player: backup, loopCount: 3)
        primary.pause()
        layer.changeLoadState(player: primary)
        layer.changeBuffering(player: primary, progress: 20)
        layer.playBack(player: primary, loopCount: 4)
        #expect(layer.state == .bufferFinished)
        #expect(layer.holdsSleepAssertion)
        #expect(layer.bufferingProgress == 85)
        #expect(layer.loopCount == 3)

        backup.pause()
        layer.changeLoadState(player: backup)
        #expect(layer.state == .paused)
        #expect(!layer.holdsSleepAssertion)
    }

    @Test(arguments: [408, 429, 503])
    func retryableHTTPFailureAllowsFallback(status: Int) {
        let layer = makeLayer(autoplay: true)
        defer { layer.stop() }
        let error = NSError(domain: "PlaybackTest", code: -1, userInfo: [NSLocalizedDescriptionKey: "HTTP \(status)"])
        layer.finish(player: layer.player, error: error)
        #expect(layer.player is BackupPlayer)
    }

    @Test func displaySleepAssertionFollowsThePlaybackWindow() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let window = NSWindow(contentRect: .zero, styleMask: [.titled, .miniaturizable], backing: .buffered, defer: true)
        let unrelatedWindow = NSWindow(contentRect: .zero, styleMask: [.titled], backing: .buffered, defer: true)
        layer.setPlaybackWindow(window)
        layer.play()
        try #require(layer.holdsSleepAssertion)

        let center = NotificationCenter.default
        center.post(name: NSWindow.didMiniaturizeNotification, object: unrelatedWindow)
        #expect(layer.holdsSleepAssertion)
        center.post(name: NSWindow.didMiniaturizeNotification, object: window)
        #expect(!layer.holdsSleepAssertion)
        layer.play()
        #expect(!layer.holdsSleepAssertion)
        center.post(name: NSWindow.didDeminiaturizeNotification, object: window)
        #expect(layer.holdsSleepAssertion)
        layer.pause()
        #expect(!layer.holdsSleepAssertion)
        layer.play()
        #expect(layer.holdsSleepAssertion)
        center.post(name: NSWindow.willCloseNotification, object: window)
        #expect(!layer.holdsSleepAssertion)
    }

    @Test func pictureInPictureKeepsDisplayAwakeWhenPlaybackWindowIsMinimized() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let window = NSWindow(contentRect: .zero, styleMask: [.titled, .miniaturizable], backing: .buffered, defer: true)
        layer.setPlaybackWindow(window)
        layer.play()
        try #require(layer.holdsSleepAssertion)
        layer.isPictureInPictureActive = true
        NotificationCenter.default.post(name: NSWindow.didMiniaturizeNotification, object: window)
        #expect(layer.holdsSleepAssertion)
        layer.pause()
        #expect(!layer.holdsSleepAssertion)
        layer.play()
        #expect(layer.holdsSleepAssertion)
        layer.isPictureInPictureActive = false
        #expect(!layer.holdsSleepAssertion)
    }

    @Test func playbackTimerFollowsEngineDrivenPlayPauseInCommonModes() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        let engine = try #require(layer.player as? RecordingPlayer)

        layer.play()
        engine.becomeReady()
        try await waitFor("initial time ticks") { probe.timeUpdates > 0 }

        // A pause issued by the PiP window or the system changes the engine's
        // playback state without going through KSPlayerLayer.pause(). The tick
        // timer must stop all the same.
        engine.pause()
        layer.changeLoadState(player: engine)
        try #require(layer.state == .paused)
        // A sentinel timer proves the main run loop is still servicing timers
        // while playback ticks are frozen; otherwise the assertion below would
        // also pass on a stalled run loop.
        let sentinel = TimerTickBox()
        let sentinelTimer = Timer(timeInterval: 0.02, repeats: true) { _ in sentinel.tick() }
        RunLoop.main.add(sentinelTimer, forMode: .common)
        defer { sentinelTimer.invalidate() }
        try await waitFor("sentinel timer tick") { sentinel.count > 0 }
        let pausedTicks = probe.timeUpdates
        try await Task.sleep(for: .milliseconds(350))
        #expect(probe.timeUpdates == pausedTicks, "Engine-driven pause must stop time ticks")
        #expect(sentinel.count > 1, "The run loop must keep servicing timers while paused")

        // The matching engine-driven resume must restart them.
        engine.play()
        layer.changeLoadState(player: engine)
        #expect(layer.state == .bufferFinished)
        try await waitFor("time ticks after engine-driven resume") { probe.timeUpdates > pausedTicks }

        // Ticks must also fire while only a custom common run-loop mode runs
        // (drag, live resize, scrubbing); a `.default`-only timer would stall.
        let resumedTicks = probe.timeUpdates
        runTrackingMode { probe.timeUpdates > resumedTicks }
        #expect(probe.timeUpdates > resumedTicks, "Time ticks must fire in custom common run-loop modes")
    }

    @Test func synchronousPreparationFailureIsNotOverwrittenByBuffering() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.failureOnPrepare = terminalError(404)

        layer.play()

        // The engine reported the failure from inside prepareToPlay(); the
        // `.buffering` fallback that follows must not overwrite the error.
        #expect(layer.state == .error)
        #expect(!engine.isPlaying)
    }

    @Test func synchronousPreparationReadyIsNotOverwrittenByBuffering() throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let engine = try #require(layer.player as? RecordingPlayer)
        engine.onPrepare = { engine.becomeReady() }

        layer.play()

        // prepareToPlay() became ready (and started playback) synchronously;
        // the still-pending prepare must not fall back to `.buffering`.
        #expect(layer.state == .bufferFinished)
        #expect(engine.isPlaying)
    }

    @Test func queuedTimerStartCannotOutliveAnImmediatePause() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        let engine = try #require(layer.player as? RecordingPlayer)

        layer.play()
        engine.becomeReady()
        try await waitFor("initial time ticks") { probe.timeUpdates > 0 }
        layer.pause()
        try #require(layer.state == .paused)
        let pausedTicks = probe.timeUpdates

        // play() from a background thread queues its timer start onto the main
        // thread; the immediately following pause bumps the generation before
        // that queued start can run. The stale start must be a no-op.
        let layerBox = LayerBox(layer)
        let playedAndPaused = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            layerBox.layer.play()
            layerBox.layer.pause()
            playedAndPaused.signal()
        }
        // Block the main thread so neither queued main-actor body can run
        // between the play() and the pause().
        try #require(playedAndPaused.wait(timeout: .now() + 20) == .success)

        let sentinel = TimerTickBox()
        let sentinelTimer = Timer(timeInterval: 0.02, repeats: true) { _ in sentinel.tick() }
        RunLoop.main.add(sentinelTimer, forMode: .common)
        defer { sentinelTimer.invalidate() }
        try await waitFor("sentinel timer tick") { sentinel.count > 0 }
        try await Task.sleep(for: .milliseconds(350))
        #expect(probe.timeUpdates == pausedTicks, "A queued timer start must not outlive the pause that followed it")
        #expect(sentinel.count > 1, "The run loop must keep servicing timers")
    }

    @Test func queuedOffMainPauseCannotStopANewerMainThreadPlay() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        let engine = try #require(layer.player as? RecordingPlayer)

        layer.play()
        engine.becomeReady()
        try await waitFor("initial time ticks") { probe.timeUpdates > 0 }

        // An off-main pause bumps the timer generation and queues its timer
        // mutation onto the main actor. The main thread stays blocked, so the
        // queued closure cannot run yet.
        let layerBox = LayerBox(layer)
        let paused = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            layerBox.layer.pause()
            paused.signal()
        }
        try #require(paused.wait(timeout: .now() + 20) == .success)

        // A newer main-thread play bumps the generation again and restarts the
        // timer inline, before the older queued pause runs.
        layer.play()
        let sentinel = TimerTickBox()
        let sentinelTimer = Timer(timeInterval: 0.02, repeats: true) { _ in sentinel.tick() }
        RunLoop.main.add(sentinelTimer, forMode: .common)
        defer { sentinelTimer.invalidate() }
        try await waitFor("sentinel timer tick") { sentinel.count > 0 }
        // Let the queued pause run. A single post-play tick would still pass a
        // comparison against the pre-play count, so sample only after the
        // stale mutation had its chance, then require the timer to keep
        // ticking across a window several tick intervals long.
        try await Task.sleep(for: .milliseconds(250))
        let ticksBeforeWindow = probe.timeUpdates
        try await Task.sleep(for: .milliseconds(350))
        #expect(probe.timeUpdates > ticksBeforeWindow, "A queued off-main pause must not park the newer play's timer")
        #expect(sentinel.count > 1, "The run loop must keep servicing timers")
    }

    @Test func queuedOffMainStopCannotStopANewerMainThreadPlay() async throws {
        let layer = makeLayer(autoplay: false)
        defer { layer.stop() }
        let probe = PlaybackTickProbe()
        layer.delegate = probe
        let engine = try #require(layer.player as? RecordingPlayer)

        layer.play()
        engine.becomeReady()
        try await waitFor("initial time ticks") { probe.timeUpdates > 0 }

        let layerBox = LayerBox(layer)
        let stopped = DispatchSemaphore(value: 0)
        Thread.detachNewThread {
            layerBox.layer.stop()
            stopped.signal()
        }
        try #require(stopped.wait(timeout: .now() + 20) == .success)

        // The newer play reopens the engine; becoming ready resumes playback
        // and starts the timer inline, before the queued stop invalidates it.
        layer.play()
        engine.becomeReady()
        let sentinel = TimerTickBox()
        let sentinelTimer = Timer(timeInterval: 0.02, repeats: true) { _ in sentinel.tick() }
        RunLoop.main.add(sentinelTimer, forMode: .common)
        defer { sentinelTimer.invalidate() }
        try await waitFor("sentinel timer tick") { sentinel.count > 0 }
        // Drain the queued stop, then require the newer play's timer to keep
        // ticking: an invalidated timer freezes the count for the whole window.
        try await Task.sleep(for: .milliseconds(250))
        let ticksBeforeWindow = probe.timeUpdates
        try await Task.sleep(for: .milliseconds(350))
        #expect(probe.timeUpdates > ticksBeforeWindow, "A queued off-main stop must not invalidate the newer play's timer")
        #expect(sentinel.count > 1, "The run loop must keep servicing timers")
    }

    private func terminalError(_ status: Int) -> NSError {
        let underlying = NSError(domain: "CoreMediaErrorDomain", code: -1,
                                 userInfo: ["NSDescription": "HTTP \(status): unavailable"])
        return NSError(domain: NSURLErrorDomain, code: NSURLErrorResourceUnavailable,
                       userInfo: [NSUnderlyingErrorKey: underlying])
    }

    private func waitFor(_ description: String, until matches: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        while !matches() {
            try #require(ContinuousClock.now < deadline, "Timed out waiting for \(description)")
            try await Task.sleep(for: .milliseconds(10))
        }
    }

    private func runTrackingMode(until didTick: () -> Bool) {
        let mode = CFRunLoopMode(rawValue: "PlayerLayerRecoveryTests.playbackTracking" as CFString)
        CFRunLoopAddCommonMode(CFRunLoopGetMain(), mode)
        let deadline = ContinuousClock.now + .seconds(20)
        while !didTick(), ContinuousClock.now < deadline {
            if CFRunLoopRunInMode(mode, 0.05, false) == .finished { break }
        }
    }
}

private final class TimerTickBox: @unchecked Sendable {
    private let lock = NSLock()
    private var ticks = 0

    var count: Int { lock.withLock { ticks } }

    func tick() { lock.withLock { ticks += 1 } }
}

private final class LayerBox: @unchecked Sendable {
    let layer: KSPlayerLayer

    init(_ layer: KSPlayerLayer) {
        self.layer = layer
    }
}
